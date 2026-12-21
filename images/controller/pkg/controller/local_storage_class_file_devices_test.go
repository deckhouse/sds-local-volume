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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/conditions"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

const fdUID = types.UID("6f1c0a2e-uid")

func fdLSC() *slv.LocalStorageClass {
	return &slv.LocalStorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: testLSCName, UID: fdUID},
		Spec: slv.LocalStorageClassSpec{
			ReclaimPolicy:     "Delete",
			VolumeBindingMode: "WaitForFirstConsumer",
			FSType:            "ext4",
			FileDevices: &slv.LocalStorageClassFileDevicesSpec{
				SizeLimit:    "40%",
				NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "worker"}},
			},
		},
	}
}

func fdNode(name string, csi bool, labels map[string]string) *corev1.Node {
	l := map[string]string{}
	for k, v := range labels {
		l[k] = v
	}
	if csi {
		l[slv.CSINodeLabel] = ""
	}
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: l}}
}

func fdLVG(name, node, phase string) *snc.LVMVolumeGroup {
	return &snc.LVMVolumeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{
			slv.LocalStorageClassUIDLabel: string(fdUID),
			slv.ManagedByLabel:            slv.ManagedByLocalStorageClass,
		}},
		Spec:   snc.LVMVolumeGroupSpec{ActualVGNameOnTheNode: "lsc-x", Local: snc.LVMVolumeGroupLocalSpec{NodeName: node}},
		Status: snc.LVMVolumeGroupStatus{Phase: phase},
	}
}

func fdReconcile(t *testing.T, cl client.Client) *slv.LocalStorageClass {
	t.Helper()
	_, err := reconcileLSC(t, cl)
	require.NoError(t, err)
	got := &slv.LocalStorageClass{}
	err = cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, got)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return got
}

func fdReady(t *testing.T, lsc *slv.LocalStorageClass) *metav1.Condition {
	t.Helper()
	require.NotNil(t, lsc.Status)
	ready := conditions.Get(lsc.Status.Conditions, slv.ConditionTypeReady)
	require.NotNil(t, ready)
	return ready
}

func TestFileDevicesClassCreatesItsSetAndAStorageClassThatRefersToIt(t *testing.T) {
	ctx := context.Background()
	cl := newInUseTestClient(t, fdLSC(),
		fdNode("n1", true, map[string]string{"role": "worker"}),
		fdNode("n3", true, nil))

	got := fdReconcile(t, cl)
	name := fileDevicesName(got)
	assert.True(t, strings.HasPrefix(name, "lsc-") && len(name) == len("lsc-")+10, "lsc-<10 hex>: %s", name)

	set := &snc.LVMVolumeGroupSet{}
	require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: name}, set))
	assert.Equal(t, map[string]string{"role": "worker"}, set.Spec.NodeSelector.MatchLabels, "the class's selector as it is")
	assert.Equal(t, []metav1.LabelSelectorRequirement{{Key: slv.CSINodeLabel, Operator: metav1.LabelSelectorOpIn, Values: []string{""}}},
		set.Spec.NodeSelector.MatchExpressions, "narrowed to the module's nodes")
	assert.Equal(t, string(fdUID), set.Labels[slv.LocalStorageClassUIDLabel])
	assert.Equal(t, testLSCName, set.Annotations[slv.LocalStorageClassNameAnnotation])
	assert.True(t, metav1.IsControlledBy(set, got))
	tpl := set.Spec.LVGTemplate
	assert.Equal(t, name, tpl.ActualVGNameOnTheNode)
	assert.Equal(t, string(fdUID), tpl.Metadata.Labels[slv.LocalStorageClassUIDLabel])
	require.Len(t, tpl.FileDevices, 1)
	assert.Equal(t, "40%", tpl.FileDevices[0].SizeLimit)
	assert.Equal(t, "OnDemand", tpl.FileDevices[0].Allocation)
	assert.Equal(t, []snc.LVMVolumeGroupThinPoolSpec{{Name: "data", Size: "100%", AllocationLimit: "150%"}}, tpl.ThinPools)

	sc := &storagev1.StorageClass{}
	require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: testLSCName}, sc))
	assert.Equal(t, testLSCName, sc.Parameters[slv.StorageClassLocalStorageClassParameter])
	assert.NotContains(t, sc.Parameters, LVMVolumeGroupsParamKey)
	assert.Equal(t, LVMThinType, sc.Parameters[LVMTypeParamKey])

	assert.Equal(t, name, got.Status.LVMVolumeGroupSetName)
	assert.Empty(t, got.Status.LVMVolumeGroups)
	ready := fdReady(t, got)
	assert.Equal(t, metav1.ConditionFalse, ready.Status, "nothing can be placed yet")
	assert.Equal(t, conditions.ReasonPending, ready.Reason)
}

func TestFileDevicesClassListsItsReadyGroupsOnItsNodes(t *testing.T) {
	cl := newInUseTestClient(t, fdLSC(),
		fdNode("n1", true, map[string]string{"role": "worker"}),
		fdNode("n2", false, map[string]string{"role": "worker"}),
		fdNode("n3", true, nil),
		fdNode("n4", true, map[string]string{"role": "worker"}),
		fdLVG("lvg-a", "n1", snc.PhaseReady),
		fdLVG("lvg-b", "n3", snc.PhaseReady),
		fdLVG("lvg-c", "n4", snc.PhasePending),
	)

	got := fdReconcile(t, cl)
	assert.Equal(t, []slv.LocalStorageClassLVG{{Name: "lvg-a", Thin: &slv.LocalStorageClassLVMThinPoolSpec{PoolName: "data"}}}, got.Status.LVMVolumeGroups,
		"Ready, of the class, on a selected node")
	ready := fdReady(t, got)
	assert.Equal(t, metav1.ConditionTrue, ready.Status)
	assert.Equal(t, slv.ConditionReasonLVMVolumeGroupsOutsideSelector, ready.Reason)
	assert.Contains(t, ready.Message, "lvg-b (n3)")
	assert.Contains(t, ready.Message, "nodes n2")

	// A second pass changes nothing.
	sc := &storagev1.StorageClass{}
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, sc))
	again := fdReconcile(t, cl)
	sc2 := &storagev1.StorageClass{}
	require.NoError(t, cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, sc2))
	assert.Equal(t, sc.ResourceVersion, sc2.ResourceVersion, "the StorageClass is not recreated")
	assert.Equal(t, got.Status.LVMVolumeGroups, again.Status.LVMVolumeGroups)
}

func TestFileDevicesClassBringsItsSetBack(t *testing.T) {
	ctx := context.Background()
	cl := newInUseTestClient(t, fdLSC(), fdNode("n1", true, map[string]string{"role": "worker"}))
	got := fdReconcile(t, cl)

	set := &snc.LVMVolumeGroupSet{}
	require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: fileDevicesName(got)}, set))
	set.Spec.LVGTemplate.FileDevices[0].SizeLimit = "10Gi"
	set.Spec.NodeSelector = nil
	require.NoError(t, cl.Update(ctx, set))

	fdReconcile(t, cl)
	require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: fileDevicesName(got)}, set))
	assert.Equal(t, "40%", set.Spec.LVGTemplate.FileDevices[0].SizeLimit)
	require.Len(t, set.Spec.NodeSelector.MatchExpressions, 1)
	assert.Equal(t, slv.CSINodeLabel, set.Spec.NodeSelector.MatchExpressions[0].Key)

	// A directory sds-node-configurator filled in is not taken away.
	set.Spec.LVGTemplate.FileDevices[0].Directory = "/var/lib/deckhouse/sds/file-devices"
	require.NoError(t, cl.Update(ctx, set))
	rv := set.ResourceVersion
	fdReconcile(t, cl)
	require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: fileDevicesName(got)}, set))
	assert.Equal(t, rv, set.ResourceVersion)
}

func TestFileDevicesClassRefusesASetOfAnotherClass(t *testing.T) {
	lsc := fdLSC()
	foreign := desiredFileDevicesSet(lsc)
	foreign.Labels[slv.LocalStorageClassUIDLabel] = "someone-else"
	foreign.OwnerReferences = nil
	cl := newInUseTestClient(t, lsc, foreign, fdNode("n1", true, map[string]string{"role": "worker"}))

	_, err := reconcileLSC(t, cl)
	require.Error(t, err)
	got := readLSC(t, cl)
	assert.Equal(t, FailedStatusPhase, got.Status.Phase)
}

// Deleting a class with fileDevices takes down its set, deletes the groups that
// hold nothing and lets go of the ones that still hold volumes.
func TestFileDevicesClassDeletion(t *testing.T) {
	ctx := context.Background()
	settleNow(t)
	lsc := fdLSC()
	now := metav1.Now()
	lsc.DeletionTimestamp = &now
	lsc.Finalizers = []string{LocalStorageClassFinalizerName}
	set := desiredFileDevicesSet(lsc)
	sc := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: testLSCName, Finalizers: []string{LocalStorageClassFinalizerName}},
		Provisioner: LocalStorageClassProvisioner,
		Parameters:  map[string]string{slv.StorageClassLocalStorageClassParameter: testLSCName},
	}
	empty := fdLVG("lvg-empty", "n1", snc.PhaseReady)
	used := fdLVG("lvg-used", "n2", snc.PhaseReady)
	pool := fdLVG("lvg-pool", "n3", snc.PhaseReady)
	pool.Status.ThinPools = []snc.LVMVolumeGroupThinPoolStatus{{Name: "data", AllocatedSize: resource.MustParse("1Gi")}}
	llv := &snc.LVMLogicalVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"}, Spec: snc.LVMLogicalVolumeSpec{LVMVolumeGroupName: "lvg-used"}}
	other := fdLVG("lvg-other", "n4", snc.PhaseReady)
	other.Labels[slv.LocalStorageClassUIDLabel] = "another-class"

	cl := newInUseTestClient(t, lsc, set, sc, empty, used, pool, llv, other)
	got := fdReconcile(t, cl)
	require.NotNil(t, got, "the first pass only asks the set to go")
	for i := 0; i < 5 && got != nil; i++ {
		got = fdReconcile(t, cl)
	}
	assert.Nil(t, got, "the finalizer is removed and the class is gone")

	assert.True(t, apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Name: set.Name}, &snc.LVMVolumeGroupSet{})), "the set is deleted")
	assert.True(t, apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Name: "lvg-empty"}, &snc.LVMVolumeGroup{})), "the empty group is deleted")
	for _, name := range []string{"lvg-used", "lvg-pool"} {
		kept := &snc.LVMVolumeGroup{}
		require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: name}, kept), "%s is kept", name)
		assert.NotContains(t, kept.Labels, slv.LocalStorageClassUIDLabel, name)
		assert.NotContains(t, kept.Labels, slv.ManagedByLabel, name)
		assert.Equal(t, testLSCName, kept.Annotations[slv.LocalStorageClassNameAnnotation], name)
		assert.Equal(t, string(fdUID), kept.Annotations[slv.LocalStorageClassUIDAnnotation], name)
	}
	kept := &snc.LVMVolumeGroup{}
	require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: "lvg-other"}, kept), "another class's group is not touched")
	assert.Equal(t, "another-class", kept.Labels[slv.LocalStorageClassUIDLabel])
}

func TestClassLVGsOfAFileDevicesClass(t *testing.T) {
	lsc := fdLSC()
	lsc.Status = &slv.LocalStorageClassStatus{LVMVolumeGroups: []slv.LocalStorageClassLVG{{Name: "lvg-a", Thin: &slv.LocalStorageClassLVMThinPoolSpec{PoolName: "data"}}}}
	got, thin, err := classLVGs(lsc, &snc.LVMVolumeGroupList{})
	require.NoError(t, err)
	assert.True(t, thin)
	assert.Equal(t, "lvg-a", got[0].Name)
	lvgs := []snc.LVMVolumeGroup{*fdLVG("lvg-a", "n1", snc.PhaseReady), *fdLVG("lvg-outside", "n9", snc.PhasePending), {ObjectMeta: metav1.ObjectMeta{Name: "foreign"}}}
	assert.ElementsMatch(t, []string{"lvg-a", "lvg-outside"}, dependentLVGNames(lsc, lvgs),
		"every group of the class, listed for new volumes or not")

	lsc.Status = nil
	got, _, err = classLVGs(lsc, &snc.LVMVolumeGroupList{})
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Equal(t, []string{"lvg-outside"}, dependentLVGNames(lsc, lvgs[1:]))
}

// A class that asks for another value of the module's label selects no node; it
// is not given every node of the module instead.
func TestFileDevicesSelectorKeepsTheClassCondition(t *testing.T) {
	lsc := fdLSC()
	lsc.Spec.FileDevices.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{slv.CSINodeLabel: "other"}}
	sel, err := metav1.LabelSelectorAsSelector(fileDevicesNodeSelector(lsc))
	require.NoError(t, err)
	assert.False(t, sel.Matches(labelsOf(fdNode("n1", true, nil))))
	assert.False(t, sel.Matches(labelsOf(fdNode("n2", false, map[string]string{slv.CSINodeLabel: "other"}))))

	lsc.Spec.FileDevices.NodeSelector = nil
	sel, err = metav1.LabelSelectorAsSelector(fileDevicesNodeSelector(lsc))
	require.NoError(t, err)
	assert.True(t, sel.Matches(labelsOf(fdNode("n1", true, nil))))
	assert.False(t, sel.Matches(labelsOf(fdNode("n2", false, nil))))
}

func labelsOf(n *corev1.Node) labels.Set { return labels.Set(n.Labels) }

// A set that does not go at once (a finalizer) keeps everything else waiting:
// while it is there, sds-node-configurator may create a group again.
func TestFileDevicesClassDeletionWaitsForTheSet(t *testing.T) {
	ctx := context.Background()
	settleNow(t)
	lsc := fdLSC()
	now := metav1.Now()
	lsc.DeletionTimestamp = &now
	lsc.Finalizers = []string{LocalStorageClassFinalizerName}
	set := desiredFileDevicesSet(lsc)
	set.Finalizers = []string{"example.com/hold"}
	empty := fdLVG("lvg-empty", "n1", snc.PhaseReady)

	cl := newInUseTestClient(t, lsc, set, empty)
	for range 3 {
		got := fdReconcile(t, cl)
		require.NotNil(t, got, "the class waits for its set")
		ready := fdReady(t, got)
		assert.Equal(t, conditions.ReasonDeleting, ready.Reason)
	}
	require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: "lvg-empty"}, &snc.LVMVolumeGroup{}), "no group is touched while the set is there")

	stored := &snc.LVMVolumeGroupSet{}
	require.NoError(t, cl.Get(ctx, client.ObjectKey{Name: set.Name}, stored))
	stored.Finalizers = nil
	require.NoError(t, cl.Update(ctx, stored))

	got := fdReconcile(t, cl)
	for i := 0; i < 5 && got != nil; i++ {
		got = fdReconcile(t, cl)
	}
	assert.Nil(t, got)
	assert.True(t, apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Name: "lvg-empty"}, &snc.LVMVolumeGroup{})))
}

func settleNow(t *testing.T) {
	t.Helper()
	prev := releaseSettleTime
	releaseSettleTime = 0
	t.Cleanup(func() { releaseSettleTime = prev })
}

// A group a set reconcile still in flight creates after the set went is taken
// down by the class: the class stays until its storage has been gone a while.
func TestFileDevicesClassDeletionWaitsForLateGroups(t *testing.T) {
	ctx := context.Background()
	lsc := fdLSC()
	now := metav1.Now()
	lsc.DeletionTimestamp = &now
	lsc.Finalizers = []string{LocalStorageClassFinalizerName}
	cl := newInUseTestClient(t, lsc)

	got := fdReconcile(t, cl)
	require.NotNil(t, got, "the class waits for its storage to stay gone")
	assert.Contains(t, got.Annotations, slv.FileDevicesReleasedAtAnnotation)

	late := fdLVG("lvg-late", "n1", snc.PhasePending)
	require.NoError(t, cl.Create(ctx, late))
	got = fdReconcile(t, cl)
	require.NotNil(t, got)
	assert.NotContains(t, got.Annotations, slv.FileDevicesReleasedAtAnnotation, "the time starts over")
	assert.True(t, apierrors.IsNotFound(cl.Get(ctx, client.ObjectKey{Name: "lvg-late"}, &snc.LVMVolumeGroup{})), "the late group is taken down")

	settleNow(t)
	for i := 0; i < 5 && got != nil; i++ {
		got = fdReconcile(t, cl)
	}
	assert.Nil(t, got)
}
