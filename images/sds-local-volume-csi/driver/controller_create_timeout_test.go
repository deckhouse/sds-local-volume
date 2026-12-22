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
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/logger"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/internal"
	"github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

// ctxClient is a fake client that, unlike the bare one, refuses to work with an
// expired context, as the API client does. onGet runs after every successful read.
func ctxClient(t *testing.T, onGet func(client.Object), objs ...client.Object) client.WithWatch {
	t.Helper()
	scheme := apiruntime.NewScheme()
	require.NoError(t, slv.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				err := c.Get(ctx, key, obj, opts...)
				if err == nil && onGet != nil {
					onGet(obj)
				}
				return err
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return c.Update(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return c.Delete(ctx, obj, opts...)
			},
		}).Build()
}

func groupsRequest() *csi.CreateVolumeRequest {
	request := classRefRequest("pvc-1")
	delete(request.Parameters, slv.StorageClassLocalStorageClassParameter)
	request.Parameters[internal.LVMVolumeGroupKey] = "- name: lvg-n1\n  thin:\n    poolName: data\n- name: lvg-n2\n  thin:\n    poolName: data\n"
	return request
}

func withFreeSpace(lvg *v1alpha1.LVMVolumeGroup, free string) *v1alpha1.LVMVolumeGroup {
	lvg.Status.ThinPools[0].AvailableSpace = resource.MustParse(free)
	return lvg
}

// The node is slower than the call. The volume stays, and the next call answers
// from it although another node has more free space by then.
func TestCreateVolumeTimeoutLeavesTheVolumeForTheNextCall(t *testing.T) {
	cl := ctxClient(t, nil, withFreeSpace(classRefLVG("lvg-n1", "n1"), "10Gi"), withFreeSpace(classRefLVG("lvg-n2", "n2"), "5Gi"))
	d := &Driver{log: logger.NewNop(), cl: cl}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := d.CreateVolume(ctx, groupsRequest())
	assert.Equal(t, codes.DeadlineExceeded, status.Code(err), "%v", err)

	llv := &v1alpha1.LVMLogicalVolume{}
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Name: "pvc-1"}, llv))
	assert.Nil(t, llv.DeletionTimestamp)
	assert.Equal(t, "lvg-n1", llv.Spec.LVMVolumeGroupName)

	llv.Status = &v1alpha1.LVMLogicalVolumeStatus{Phase: "Created", ActualSize: resource.MustParse("64Mi")}
	require.NoError(t, cl.Update(context.Background(), llv))
	lvg := &v1alpha1.LVMVolumeGroup{}
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Name: "lvg-n1"}, lvg))
	require.NoError(t, cl.Update(context.Background(), withFreeSpace(lvg, "1Gi")))

	resp, err := d.CreateVolume(context.Background(), groupsRequest())
	require.NoError(t, err)
	assert.Equal(t, "n1", resp.Volume.AccessibleTopology[0].Segments[internal.TopologyKey])
}

// The node reports a failure in the last moment of the call: the volume is
// deleted although the context of the call is gone. This also holds for a volume
// an earlier call left.
func TestCreateVolumeDeletesAFailedVolume(t *testing.T) {
	failed := existingLLV("lvg-n1")
	failed.Status = &v1alpha1.LVMLogicalVolumeStatus{Phase: "Failed", Reason: "no space"}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reads := 0
	cl := ctxClient(t, func(obj client.Object) {
		if _, ok := obj.(*v1alpha1.LVMLogicalVolume); ok {
			if reads++; reads == 2 {
				cancel()
			}
		}
	}, classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2"), failed)
	d := &Driver{log: logger.NewNop(), cl: cl}

	_, err := d.CreateVolume(ctx, groupsRequest())
	require.ErrorContains(t, err, "no space")
	require.Error(t, ctx.Err())
	getErr := cl.Get(context.Background(), client.ObjectKey{Name: "pvc-1"}, &v1alpha1.LVMLogicalVolume{})
	assert.True(t, kerrors.IsNotFound(getErr), "%v", getErr)
}

// An API error during the wait says nothing about the volume, so it stays and
// the sidecar is told to repeat the call.
func TestCreateVolumeKeepsTheVolumeOnAnAPIError(t *testing.T) {
	scheme := apiruntime.NewScheme()
	require.NoError(t, slv.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	created, broken := false, true
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2")).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				created = true
				return c.Create(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*v1alpha1.LVMLogicalVolume); ok && created && broken {
					broken = false
					return kerrors.NewInternalError(context.DeadlineExceeded)
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).Build()
	d := &Driver{log: logger.NewNop(), cl: cl}

	_, err := d.CreateVolume(context.Background(), groupsRequest())
	assert.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Name: "pvc-1"}, &v1alpha1.LVMLogicalVolume{}))
}

// The agent also reports Failed when it cannot extend a volume that exists. A
// repeated call must never delete such a volume.
func TestCreateVolumeNeverDeletesAVolumeThatWasCreated(t *testing.T) {
	alive := existingLLV("lvg-n1")
	alive.Status = &v1alpha1.LVMLogicalVolumeStatus{Phase: "Failed", Reason: "unable to extend", ActualSize: resource.MustParse("64Mi")}
	alive.Finalizers = []string{"storage.deckhouse.io/sds-local-volume-csi"}
	cl := ctxClient(t, nil, classWithGroups("lvg-n1"), classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2"), alive)
	d := &Driver{log: logger.NewNop(), cl: cl}

	for name, request := range map[string]*csi.CreateVolumeRequest{"plain class": groupsRequest(), "class with fileDevices": classRefRequest("pvc-1")} {
		_, err := d.CreateVolume(context.Background(), request)
		assert.Equal(t, codes.Unavailable, status.Code(err), "%s: %v", name, err)
		require.ErrorContains(t, err, "unable to extend")
		llv := &v1alpha1.LVMLogicalVolume{}
		require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Name: "pvc-1"}, llv), name)
		assert.Nil(t, llv.DeletionTimestamp, name)
		assert.Equal(t, alive.Finalizers, llv.Finalizers, name)
	}
}

// The rollback failed: the code makes the provisioner repeat the call, and the
// next one finishes the deletion.
func TestCreateVolumeRepeatsAFailedRollback(t *testing.T) {
	failed := existingLLV("lvg-n1")
	failed.Status = &v1alpha1.LVMLogicalVolumeStatus{Phase: "Failed", Reason: "no space"}
	broken := true
	cl := interceptor.NewClient(ctxClient(t, nil, classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2"), failed), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if broken {
				broken = false
				return kerrors.NewInternalError(context.DeadlineExceeded)
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	d := &Driver{log: logger.NewNop(), cl: cl}

	_, err := d.CreateVolume(context.Background(), groupsRequest())
	assert.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	require.ErrorContains(t, err, "no space")

	_, err = d.CreateVolume(context.Background(), groupsRequest())
	require.ErrorContains(t, err, "no space")
	getErr := cl.Get(context.Background(), client.ObjectKey{Name: "pvc-1"}, &v1alpha1.LVMLogicalVolume{})
	assert.True(t, kerrors.IsNotFound(getErr), "%v", getErr)
}

// The first call rounds the size up to whole extents without checking the limit,
// so a repeat must accept the same volume, but nothing larger.
func TestCreateVolumeRepeatAcceptsTheRoundedSize(t *testing.T) {
	d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2"))}
	request := groupsRequest()
	request.CapacityRange = &csi.CapacityRange{RequiredBytes: 62 << 20, LimitBytes: 62 << 20}
	for range 2 {
		resp, err := d.CreateVolume(context.Background(), request)
		require.NoError(t, err)
		assert.Equal(t, int64(64<<20), resp.Volume.CapacityBytes)
	}

	request.CapacityRange = &csi.CapacityRange{RequiredBytes: 32 << 20, LimitBytes: 62 << 20}
	_, err := d.CreateVolume(context.Background(), request)
	assert.Equal(t, codes.AlreadyExists, status.Code(err), "%v", err)
}

// The agent retries a failed creation. The volume comes to life after the driver
// saw Failed: whichever step of the rollback that precedes, the volume stays.
func TestCreateVolumeKeepsAVolumeCreatedDuringTheRollback(t *testing.T) {
	ctx := context.Background()
	revive := func(c client.Client) {
		llv := &v1alpha1.LVMLogicalVolume{}
		require.NoError(t, c.Get(ctx, client.ObjectKey{Name: "pvc-1"}, llv))
		llv.Status.Phase, llv.Status.Reason, llv.Status.ActualSize = "Created", "", resource.MustParse("64Mi")
		require.NoError(t, c.Update(ctx, llv))
	}
	isVolume := func(obj client.Object) bool { _, ok := obj.(*v1alpha1.LVMLogicalVolume); return ok }

	for _, before := range []string{"read", "update", "delete"} {
		failed := existingLLV("lvg-n1")
		failed.Finalizers = []string{"storage.deckhouse.io/sds-local-volume-csi"}
		failed.Status = &v1alpha1.LVMLogicalVolumeStatus{Phase: "Failed", Reason: "no space"}
		base := ctxClient(t, nil, classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2"), failed)
		reads := 0
		cl := interceptor.NewClient(base, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if isVolume(obj) {
					if reads++; reads == 3 && before == "read" {
						revive(base)
					}
				}
				return c.Get(ctx, key, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if before == "update" {
					revive(base)
				}
				return c.Update(ctx, obj, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				if before == "delete" {
					revive(base)
				}
				return c.Delete(ctx, obj, opts...)
			},
		})

		_, err := (&Driver{log: logger.NewNop(), cl: cl}).CreateVolume(ctx, groupsRequest())
		assert.Equal(t, codes.Unavailable, status.Code(err), "%s: %v", before, err)
		llv := &v1alpha1.LVMLogicalVolume{}
		require.NoError(t, base.Get(ctx, client.ObjectKey{Name: "pvc-1"}, llv), before)
		assert.Nil(t, llv.DeletionTimestamp, before)
		assert.Equal(t, failed.Finalizers, llv.Finalizers, before)

		resp, err := (&Driver{log: logger.NewNop(), cl: base}).CreateVolume(ctx, groupsRequest())
		require.NoError(t, err, before)
		assert.Equal(t, "n1", resp.Volume.AccessibleTopology[0].Segments[internal.TopologyKey])
	}
}

// The driver stopped between the deletion and the removal of its finalizer.
func TestCreateVolumeFinishesAnInterruptedRollback(t *testing.T) {
	ctx := context.Background()
	failed := existingLLV("lvg-n1")
	failed.Finalizers = []string{"storage.deckhouse.io/sds-local-volume-csi"}
	failed.Status = &v1alpha1.LVMLogicalVolumeStatus{Phase: "Failed", Reason: "no space"}
	cl := ctxClient(t, nil, classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2"), failed)
	require.NoError(t, cl.Delete(ctx, failed))

	_, err := (&Driver{log: logger.NewNop(), cl: cl}).CreateVolume(ctx, groupsRequest())
	assert.Equal(t, codes.Unavailable, status.Code(err), "%v", err)
	getErr := cl.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &v1alpha1.LVMLogicalVolume{})
	assert.True(t, kerrors.IsNotFound(getErr), "%v", getErr)
}
