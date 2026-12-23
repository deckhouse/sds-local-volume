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

package handlers

import (
	"encoding/json"
	"testing"

	"github.com/slok/kubewebhook/v2/pkg/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

func thinEntry(lvg, pool string) slv.LocalStorageClassLVG {
	return slv.LocalStorageClassLVG{Name: lvg, Thin: &slv.LocalStorageClassLVMThinPoolSpec{PoolName: pool}}
}

func thinSelectorEntry(pool string, lbls map[string]string) slv.LocalStorageClassLVG {
	return slv.LocalStorageClassLVG{
		LabelSelector: &metav1.LabelSelector{MatchLabels: lbls},
		Thin:          &slv.LocalStorageClassLVMThinPoolSpec{PoolName: pool},
	}
}

func TestNewThinPoolsOutsideSpec(t *testing.T) {
	fast := map[string]string{"tier": "fast"}
	group := func(name string, lbls map[string]string) snc.LVMVolumeGroup {
		lvg := lvgWithPools(lbls, "in-spec")
		lvg.Name = name
		// The agent reports every thin pool of the volume group.
		lvg.Status.ThinPools = []snc.LVMVolumeGroupThinPoolStatus{{Name: "in-spec"}, {Name: "by-hand"}}
		return *lvg
	}
	lvgs := []snc.LVMVolumeGroup{group("lvg-b", fast), group("lvg-a", fast), group("lvg-c", nil)}

	for _, tc := range []struct {
		name     string
		old, new []slv.LocalStorageClassLVG
		want     []string
	}{
		{"create with a pool from the spec", nil, []slv.LocalStorageClassLVG{thinEntry("lvg-a", "in-spec")}, nil},
		{"create with a pool that is only in the status", nil, []slv.LocalStorageClassLVG{thinEntry("lvg-a", "by-hand")}, []string{"lvg-a/by-hand"}},
		{"create with a selector", nil, []slv.LocalStorageClassLVG{thinSelectorEntry("by-hand", fast)}, []string{"lvg-a/by-hand", "lvg-b/by-hand"}},
		{"update of a class that already uses the pool", []slv.LocalStorageClassLVG{thinEntry("lvg-a", "by-hand")}, []slv.LocalStorageClassLVG{thinEntry("lvg-a", "by-hand")}, nil},
		{"update adds another group with such a pool", []slv.LocalStorageClassLVG{thinEntry("lvg-a", "by-hand")}, []slv.LocalStorageClassLVG{thinEntry("lvg-a", "by-hand"), thinEntry("lvg-c", "by-hand")}, []string{"lvg-c/by-hand"}},
		{"update moves a group to such a pool", []slv.LocalStorageClassLVG{thinEntry("lvg-a", "in-spec")}, []slv.LocalStorageClassLVG{thinEntry("lvg-a", "by-hand")}, []string{"lvg-a/by-hand"}},
		{"update replaces names with a selector of the same groups", []slv.LocalStorageClassLVG{thinEntry("lvg-a", "by-hand"), thinEntry("lvg-b", "by-hand")}, []slv.LocalStorageClassLVG{thinSelectorEntry("by-hand", fast)}, nil},
		{"thick class", nil, []slv.LocalStorageClassLVG{{Name: "lvg-a"}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var old *slv.LocalStorageClass
			if tc.old != nil {
				c := thinClass("class", tc.old...)
				old = &c
			}
			updated := thinClass("class", tc.new...)
			got, err := newThinPoolsOutsideSpec(old, &updated, lvgs)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// The class as the API server sends it: the old object is raw JSON. An update
// of a class that already uses a pool outside the spec, the one the controller
// makes to its finalizers included, must pass.
func TestReviewThinPools(t *testing.T) {
	lvg := lvgWithPools(nil, "in-spec")
	lvg.Name = "lvg-a"
	lvgs := []snc.LVMVolumeGroup{*lvg}

	old := thinClass("class", thinEntry("lvg-a", "by-hand"))
	raw, err := json.Marshal(old)
	require.NoError(t, err)

	updated := old.DeepCopy()
	updated.Finalizers = []string{"storage.deckhouse.io/local-storage-class-controller"}
	got, err := reviewThinPools(&model.AdmissionReview{Operation: model.OperationUpdate, OldObjectRaw: raw}, updated, lvgs)
	require.NoError(t, err)
	assert.Empty(t, got)

	good := thinClass("class", thinEntry("lvg-a", "in-spec"))
	goodRaw, err := json.Marshal(good)
	require.NoError(t, err)
	got, err = reviewThinPools(&model.AdmissionReview{Operation: model.OperationUpdate, OldObjectRaw: goodRaw}, updated, lvgs)
	require.NoError(t, err)
	assert.Equal(t, []string{"lvg-a/by-hand"}, got)

	got, err = reviewThinPools(&model.AdmissionReview{Operation: model.OperationCreate}, updated, lvgs)
	require.NoError(t, err)
	assert.Equal(t, []string{"lvg-a/by-hand"}, got)

	_, err = reviewThinPools(&model.AdmissionReview{Operation: model.OperationUpdate, OldObjectRaw: []byte("{")}, updated, lvgs)
	assert.Error(t, err)
}
