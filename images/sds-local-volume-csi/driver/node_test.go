/*
Copyright 2026 Flant JSC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/deckhouse/sds-common-lib/logger"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/internal"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/pkg/utils"
)

type fakeNodeStore struct {
	utils.NodeStoreManager
	pathExists  bool
	resizeErr   error
	resizeCalls int
	// onCall runs at the start of Unstage and ResizeFS.
	onCall func()
}

func (f *fakeNodeStore) Unstage(string) error {
	if f.onCall != nil {
		f.onCall()
	}
	return nil
}

func (f *fakeNodeStore) PathExists(string) (bool, error) {
	return f.pathExists, nil
}

func (f *fakeNodeStore) ResizeFS(string) error {
	f.resizeCalls++
	if f.onCall != nil {
		f.onCall()
	}
	return f.resizeErr
}

func TestNodeExpandVolume(t *testing.T) {
	blockCap := &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}}
	mountCap := &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}}

	cases := []struct {
		name        string
		capability  *csi.VolumeCapability
		store       *fakeNodeStore
		wantCode    codes.Code
		wantResizes int
	}{
		{"block device present", blockCap, &fakeNodeStore{pathExists: true}, codes.OK, 0},
		{"block device missing", blockCap, &fakeNodeStore{}, codes.NotFound, 0},
		{"filesystem resized", mountCap, &fakeNodeStore{}, codes.OK, 1},
		{"filesystem without capability resized", nil, &fakeNodeStore{}, codes.OK, 1},
		{"nothing mounted at the path", mountCap, &fakeNodeStore{resizeErr: fmt.Errorf("%w at /target", utils.ErrNotMounted)}, codes.NotFound, 1},
		{"resize fails", mountCap, &fakeNodeStore{resizeErr: errors.New("resize2fs failed")}, codes.Internal, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := &Driver{log: logger.NewNop(), storeManager: c.store}
			_, err := d.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{
				VolumeId:         "pvc-1",
				VolumePath:       "/target",
				VolumeCapability: c.capability,
			})
			assert.Equal(t, c.wantCode, status.Code(err))
			assert.Equal(t, c.wantResizes, c.store.resizeCalls)
		})
	}
}

type fakeTrimmer struct {
	err  error
	held map[string]bool
}

func (f *fakeTrimmer) Hold(_ context.Context, volumeID string) (func(), error) {
	if f.err != nil {
		return nil, f.err
	}
	f.held[volumeID] = true
	return func() { delete(f.held, volumeID) }, nil
}

func TestTrimIsHeldWhileUnmountingAndResizing(t *testing.T) {
	calls := map[string]func(*Driver) error{
		"NodeUnstageVolume": func(d *Driver) error {
			_, err := d.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{VolumeId: "pvc-1", StagingTargetPath: "/staging"})
			return err
		},
		"NodeExpandVolume": func(d *Driver) error {
			_, err := d.NodeExpandVolume(context.Background(), &csi.NodeExpandVolumeRequest{VolumeId: "pvc-1", VolumePath: "/target"})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			trimmer := &fakeTrimmer{held: map[string]bool{}}
			called := 0
			store := &fakeNodeStore{onCall: func() {
				called++
				assert.True(t, trimmer.held["pvc-1"], "the trim is not held")
			}}
			d := &Driver{log: logger.NewNop(), storeManager: store, inFlight: internal.NewInFlight(logger.NewNop())}
			d.SetTrimmer(trimmer)

			assert.NoError(t, call(d))
			assert.Equal(t, 1, called)
			assert.Empty(t, trimmer.held, "the hold is not released")

			trimmer.err = errors.New("busy")
			assert.Equal(t, codes.Aborted, status.Code(call(d)))
			assert.Equal(t, 1, called, "the filesystem is touched without a hold")

			// The failed call must not leave the volume marked as in progress.
			trimmer.err = nil
			assert.NoError(t, call(d))
		})
	}
}
