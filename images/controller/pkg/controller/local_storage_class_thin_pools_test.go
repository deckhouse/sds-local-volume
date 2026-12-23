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

package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/deckhouse/sds-common-lib/conditions"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

func assertReady(t *testing.T, lsc *slv.LocalStorageClass, wantReason, wantInMessage string) {
	t.Helper()
	if lsc.Status == nil || lsc.Status.Phase != CreatedStatusPhase {
		t.Fatalf("status = %+v, want phase %s", lsc.Status, CreatedStatusPhase)
	}
	ready := conditions.Get(lsc.Status.Conditions, slv.ConditionTypeReady)
	if ready == nil || ready.Status != metav1.ConditionTrue || ready.Reason != wantReason || !strings.Contains(ready.Message, wantInMessage) {
		t.Fatalf("Ready = %+v, want True, reason %s, message with %q", ready, wantReason, wantInMessage)
	}
}

// A class keeps working when its thin pool is not in spec.thinPools of the
// group, says so in its status, and stops saying so once the pool is in the
// spec, without any change to the class itself.
func TestRunEventReconcileWarnsAboutThinPoolsOutsideSpec(t *testing.T) {
	ctx := context.Background()
	node := nodeWithLabels("node-1", map[string]string{slv.CSINodeLabel: ""})
	lvg := lvgOnNode("lvg-a", "node-1")
	lvg.Spec.ThinPools = []snc.LVMVolumeGroupThinPoolSpec{{Name: "pool"}}
	lvg.Status.ThinPools = []snc.LVMVolumeGroupThinPoolStatus{{Name: "pool"}}
	lsc := thickLSC()
	lsc.Spec.LVM.Type = LVMThinType
	lsc.Spec.LVM.LVMVolumeGroups = []slv.LocalStorageClassLVG{{Name: "lvg-a", Thin: &slv.LocalStorageClassLVMThinPoolSpec{PoolName: "pool"}}}
	f := newCSINodesFixture(t, interceptor.Funcs{}, node, &lvg, lsc)

	setSpecPools := func(pools ...snc.LVMVolumeGroupThinPoolSpec) {
		t.Helper()
		current := &snc.LVMVolumeGroup{}
		if err := f.cl.Get(ctx, client.ObjectKey{Name: "lvg-a"}, current); err != nil {
			t.Fatalf("getting the LVMVolumeGroup: %v", err)
		}
		current.Spec.ThinPools = pools
		if err := f.cl.Update(ctx, current); err != nil {
			t.Fatalf("updating the LVMVolumeGroup: %v", err)
		}
	}
	reconcile := func() *slv.LocalStorageClass {
		t.Helper()
		got, err := f.reconcile()
		if err != nil {
			t.Fatalf("RunEventReconcile: %v", err)
		}
		return got
	}

	assertReady(t, reconcile(), conditions.ReasonReconciled, "")

	setSpecPools()
	assertReady(t, reconcile(), slv.ConditionReasonThinPoolsOutsideSpec, "lvg-a/pool")

	setSpecPools(snc.LVMVolumeGroupThinPoolSpec{Name: "pool"})
	assertReady(t, reconcile(), conditions.ReasonReconciled, "")
}

// Volumes that cannot be used at all are the worse of the two warnings, so it
// gives the reason; the message has both.
func TestLVMNote(t *testing.T) {
	if got := lvmNote("", ""); got.message != "" || got.reason != "" {
		t.Errorf("lvmNote without warnings = %+v, want empty", got)
	}
	if got := lvmNote("", "pools"); got.reason != slv.ConditionReasonThinPoolsOutsideSpec || got.message != "pools" {
		t.Errorf("lvmNote with pools = %+v", got)
	}
	if got := lvmNote("nodes", "pools"); got.reason != slv.ConditionReasonLVMVolumeGroupsOutsideCSINodes || got.message != "nodes; pools" {
		t.Errorf("lvmNote with both = %+v", got)
	}
}

func TestLSCNamesThinLVG(t *testing.T) {
	thick := thickLSC("lvg-a")
	if lscNamesThinLVG(thick, "lvg-a") {
		t.Error("a thick class does not depend on the thin pools of its group")
	}
	thin := thickLSC("lvg-a")
	thin.Spec.LVM.LVMVolumeGroups[0].Thin = &slv.LocalStorageClassLVMThinPoolSpec{PoolName: "pool"}
	if !lscNamesThinLVG(thin, "lvg-a") || lscNamesThinLVG(thin, "lvg-b") {
		t.Error("want the class matched by the group it names, and by no other")
	}
	if lscNamesThinLVG(&slv.LocalStorageClass{}, "lvg-a") {
		t.Error("a class without lvm names no group")
	}
}

// The warning follows spec.thinPools of the group without a change to the
// class, so a change of the pool names has to get through the watch, and the
// heartbeats of the agent must not.
func TestLVGChangesClasses(t *testing.T) {
	group := func(change func(*snc.LVMVolumeGroup)) *snc.LVMVolumeGroup {
		lvg := lvgOnNode("lvg-a", "node-1")
		lvg.Labels = map[string]string{"tier": "fast"}
		lvg.Spec.ThinPools = []snc.LVMVolumeGroupThinPoolSpec{{Name: "a"}, {Name: "b"}}
		if change != nil {
			change(&lvg)
		}
		return &lvg
	}
	for _, tc := range []struct {
		name   string
		change func(*snc.LVMVolumeGroup)
		want   bool
	}{
		{"nothing", nil, false},
		{"pool removed", func(l *snc.LVMVolumeGroup) { l.Spec.ThinPools = l.Spec.ThinPools[:1] }, true},
		{"pool added", func(l *snc.LVMVolumeGroup) {
			l.Spec.ThinPools = append(l.Spec.ThinPools, snc.LVMVolumeGroupThinPoolSpec{Name: "c"})
		}, true},
		{"pools reordered", func(l *snc.LVMVolumeGroup) { slices.Reverse(l.Spec.ThinPools) }, false},
		{"allocationLimit changed", func(l *snc.LVMVolumeGroup) { l.Spec.ThinPools[0].AllocationLimit = "200%" }, false},
		{"labels changed", func(l *snc.LVMVolumeGroup) { l.Labels = nil }, true},
		{"status only", func(l *snc.LVMVolumeGroup) {
			l.Status.Phase = snc.PhaseReady
			l.Status.VGFree = resource.MustParse("1Gi")
			l.Status.ThinPools = []snc.LVMVolumeGroupThinPoolStatus{{Name: "a"}, {Name: "by-hand"}}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := lvgChangesClasses().Update(event.TypedUpdateEvent[*snc.LVMVolumeGroup]{ObjectOld: group(nil), ObjectNew: group(tc.change)})
			if got != tc.want {
				t.Errorf("Update = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestClassesOfLVG(t *testing.T) {
	class := func(name string, entry slv.LocalStorageClassLVG) slv.LocalStorageClass {
		lsc := thickLSC()
		lsc.Name = name
		lsc.Spec.LVM.LVMVolumeGroups = []slv.LocalStorageClassLVG{entry}
		return *lsc
	}
	pool := &slv.LocalStorageClassLVMThinPoolSpec{PoolName: "pool"}
	created := slv.LocalStorageClass{ObjectMeta: metav1.ObjectMeta{Name: "file-devices", UID: "uid-1"}}
	created.Spec.FileDevices = &slv.LocalStorageClassFileDevicesSpec{}
	lscs := []slv.LocalStorageClass{
		class("thin-by-name", slv.LocalStorageClassLVG{Name: "lvg-a", Thin: pool}),
		class("thin-other-group", slv.LocalStorageClassLVG{Name: "lvg-b", Thin: pool}),
		class("thick-by-name", slv.LocalStorageClassLVG{Name: "lvg-a"}),
		class("selector", slv.LocalStorageClassLVG{LabelSelector: &metav1.LabelSelector{}}),
		created,
	}
	lvg := lvgOnNode("lvg-a", "node-1")
	lvg.Labels = map[string]string{slv.LocalStorageClassUIDLabel: "uid-1"}

	var got []string
	for _, req := range classesOfLVG(&lvg, lscs) {
		got = append(got, req.Name)
	}
	if want := []string{"thin-by-name", "selector", "file-devices"}; !slices.Equal(got, want) {
		t.Errorf("classesOfLVG = %v, want %v", got, want)
	}
}
