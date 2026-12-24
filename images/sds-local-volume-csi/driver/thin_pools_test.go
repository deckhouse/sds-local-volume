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

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/logger"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/internal"
	"github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

// outsideSpecLVG is a group whose pool is on the node but not in the spec.
func outsideSpecLVG(name, node string) *v1alpha1.LVMVolumeGroup {
	lvg := classRefLVG(name, node)
	lvg.Spec.ThinPools = nil
	return lvg
}

func classPVC() *corev1.PersistentVolumeClaim {
	class := "fast"
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "data"},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
}

// pvcRequest is a request for a new volume of a class on lvg-n1 and lvg-n2. A
// node makes it late binding with the pod on that node.
func pvcRequest(node string) *csi.CreateVolumeRequest {
	request := groupsRequest()
	request.Parameters[pvcNamespaceKey] = "app"
	request.Parameters[pvcNameKey] = "data"
	if node != "" {
		request.Parameters[internal.BindingModeKey] = internal.BindingModeWFFC
		request.AccessibilityRequirements = &csi.TopologyRequirement{
			Preferred: []*csi.Topology{{Segments: map[string]string{internal.TopologyKey: node}}},
		}
	}
	return request
}

func fromVolume(request *csi.CreateVolumeRequest, name string) *csi.CreateVolumeRequest {
	request.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{
		Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: name},
	}}
	return request
}

func fromSnapshot(request *csi.CreateVolumeRequest, name string) *csi.CreateVolumeRequest {
	request.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{
		Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: name},
	}}
	return request
}

func TestCreateVolumeRefusesAThinPoolOutsideTheSpec(t *testing.T) {
	source := existingLLV("lvg-n1")
	source.Name = "pvc-source"
	snapshot := &v1alpha1.LVMLogicalVolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{Name: "snap"},
		Spec:       v1alpha1.LVMLogicalVolumeSnapshotSpec{ActualSnapshotNameOnTheNode: "snap", LVMLogicalVolumeName: "pvc-source"},
		Status: &v1alpha1.LVMLogicalVolumeSnapshotStatus{
			Phase: internal.LLVSStatusCreated, NodeName: "n1", ActualVGNameOnTheNode: "lsc-x", Size: resource.MustParse("64Mi"),
		},
	}
	noPVC := pvcRequest("")
	delete(noPVC.Parameters, pvcNameKey)
	delete(noPVC.Parameters, pvcNamespaceKey)
	otherPVC := pvcRequest("")
	otherPVC.Parameters[pvcNameKey] = "gone"

	const n1, n2 = "lvg-n1/data", "lvg-n2/data"
	for _, tc := range []struct {
		name     string
		request  *csi.CreateVolumeRequest
		n2InSpec bool
		code     codes.Code
		contains []string
	}{
		{name: "immediate", request: pvcRequest(""), code: codes.FailedPrecondition, contains: []string{"LocalStorageClass fast:", n1, n2}},
		{name: "late binding", request: pvcRequest("n1"), code: codes.FailedPrecondition, contains: []string{"LocalStorageClass fast:", n1}},
		{name: "late binding, another node is usable", request: pvcRequest("n1"), n2InSpec: true, code: codes.ResourceExhausted, contains: []string{"LocalStorageClass fast:", n1}},
		{name: "clone", request: fromVolume(pvcRequest(""), "pvc-source"), n2InSpec: true, code: codes.FailedPrecondition, contains: []string{"LocalStorageClass fast:", "source volume pvc-source", n1, "data are not affected"}},
		{name: "restore", request: fromSnapshot(pvcRequest(""), "snap"), n2InSpec: true, code: codes.FailedPrecondition, contains: []string{"LocalStorageClass fast:", "source snapshot snap", n1, "data are not affected"}},
		{name: "class with fileDevices", request: classRefRequest("pvc-1"), code: codes.FailedPrecondition, contains: []string{"LocalStorageClass files:", n1}},
		{name: "no metadata of the PVC", request: noPVC, code: codes.FailedPrecondition, contains: []string{"volume pvc-1", n1}},
		{name: "the PVC is gone", request: otherPVC, code: codes.FailedPrecondition, contains: []string{"PersistentVolumeClaim app/gone", n1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			second := outsideSpecLVG("lvg-n2", "n2")
			if tc.n2InSpec {
				second = classRefLVG("lvg-n2", "n2")
			}
			cl := newCleanupTestClient(t, outsideSpecLVG("lvg-n1", "n1"), second, classPVC(), classWithGroups("lvg-n1"), source.DeepCopy(), snapshot.DeepCopy())
			d := &Driver{log: logger.NewNop(), cl: cl}

			_, err := d.CreateVolume(context.Background(), tc.request)
			require.Error(t, err)
			assert.Equal(t, tc.code, status.Code(err), "%v", err)
			for _, s := range tc.contains {
				assert.ErrorContains(t, err, s)
			}
			err = cl.Get(context.Background(), client.ObjectKey{Name: "pvc-1"}, &v1alpha1.LVMLogicalVolume{})
			assert.True(t, kerrors.IsNotFound(err), "no volume must be left behind: %v", err)
		})
	}
}

// A class goes on working on its groups whose pools are in the spec.
func TestCreateVolumeUsesTheGroupsWithThePoolInTheSpec(t *testing.T) {
	for _, tc := range []struct{ name, node string }{{name: "immediate"}, {name: "late binding", node: "n2"}} {
		t.Run(tc.name, func(t *testing.T) {
			d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t,
				outsideSpecLVG("lvg-n1", "n1"), withFreeSpace(classRefLVG("lvg-n2", "n2"), "1Gi"), classPVC())}
			resp, err := d.CreateVolume(context.Background(), pvcRequest(tc.node))
			require.NoError(t, err)
			assert.Equal(t, "n2", resp.Volume.AccessibleTopology[0].Segments[internal.TopologyKey])
		})
	}

	// Two groups on one node: the first one has its pool outside the spec.
	d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, outsideSpecLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n1"))}
	_, err := d.CreateVolume(context.Background(), pvcRequest("n1"))
	require.NoError(t, err)
	llv := &v1alpha1.LVMLogicalVolume{}
	require.NoError(t, d.cl.Get(context.Background(), client.ObjectKey{Name: "pvc-1"}, llv))
	assert.Equal(t, "lvg-n2", llv.Spec.LVMVolumeGroupName)

	// The usable group is full: the error also says why the other one is not used.
	d = &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, outsideSpecLVG("lvg-n1", "n1"), withFreeSpace(classRefLVG("lvg-n2", "n2"), "0"))}
	_, err = d.CreateVolume(context.Background(), pvcRequest(""))
	assert.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
	assert.ErrorContains(t, err, "lvg-n1/data")
}

func TestCreateVolumeOfAThickClassIgnoresThinPools(t *testing.T) {
	lvg := outsideSpecLVG("lvg-n1", "n1")
	lvg.Status.VGFree = resource.MustParse("10Gi")
	request := pvcRequest("")
	request.Parameters[internal.LvmTypeKey] = internal.LVMTypeThick
	request.Parameters[internal.LVMVolumeGroupKey] = "- name: lvg-n1\n"
	d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, lvg)}
	_, err := d.CreateVolume(context.Background(), request)
	require.NoError(t, err)
}

// Volumes made before the pool left the spec, or before the update, are not
// affected: a repeated creation is answered, and they are extended and deleted.
func TestExistingVolumeInAThinPoolOutsideTheSpec(t *testing.T) {
	ctx := context.Background()
	llv := existingLLV("lvg-n1")
	llv.Status.ActualSize = resource.MustParse("128Mi")
	cl := newCleanupTestClient(t, outsideSpecLVG("lvg-n1", "n1"), llv)
	d := &Driver{log: logger.NewNop(), cl: cl}

	resp, err := d.CreateVolume(ctx, pvcRequest("n1"))
	require.NoError(t, err)
	assert.Equal(t, "data", resp.Volume.VolumeContext[internal.ThinPoolNameKey])

	// The node has grown the volume to 256Mi by the time the driver polls it.
	stored := &v1alpha1.LVMLogicalVolume{}
	grown := ctxClient(t, func(obj client.Object) {
		if got, ok := obj.(*v1alpha1.LVMLogicalVolume); ok && got.Spec.Size == "256Mi" {
			got.Status.ActualSize = resource.MustParse("256Mi")
		}
	}, outsideSpecLVG("lvg-n1", "n1"), existingLLV("lvg-n1"))
	expanded, err := (&Driver{log: logger.NewNop(), cl: grown}).ControllerExpandVolume(ctx, &csi.ControllerExpandVolumeRequest{
		VolumeId: "pvc-1", CapacityRange: &csi.CapacityRange{RequiredBytes: 256 << 20},
	})
	require.NoError(t, err)
	assert.Equal(t, int64(256<<20), expanded.CapacityBytes)
	require.NoError(t, grown.Get(ctx, client.ObjectKey{Name: "pvc-1"}, stored))
	assert.Equal(t, "256Mi", stored.Spec.Size)

	_, err = d.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: "pvc-1"})
	require.NoError(t, err)
	err = cl.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &v1alpha1.LVMLogicalVolume{})
	assert.True(t, kerrors.IsNotFound(err), "%v", err)
}

// LVM creates a clone and a restored volume in the pool of the source, so a class
// on another pool of the group does not help. Once the pool is back in the spec,
// the same request succeeds, and the source stays as it was all along.
func TestSourceInAThinPoolOutsideTheSpec(t *testing.T) {
	ctx := context.Background()
	newObjects := func() (*v1alpha1.LVMVolumeGroup, *v1alpha1.LVMLogicalVolume, *v1alpha1.LVMLogicalVolumeSnapshot) {
		source := existingLLV("lvg-n1")
		source.Name = "pvc-source"
		return outsideSpecLVG("lvg-n1", "n1"), source, &v1alpha1.LVMLogicalVolumeSnapshot{
			ObjectMeta: metav1.ObjectMeta{Name: "snap"},
			Spec:       v1alpha1.LVMLogicalVolumeSnapshotSpec{ActualSnapshotNameOnTheNode: "snap", LVMLogicalVolumeName: "pvc-source"},
			Status: &v1alpha1.LVMLogicalVolumeSnapshotStatus{
				Phase: internal.LLVSStatusCreated, NodeName: "n1", ActualVGNameOnTheNode: "lsc-x", Size: resource.MustParse("64Mi"),
			},
		}
	}
	for name, from := range map[string]func(*csi.CreateVolumeRequest) *csi.CreateVolumeRequest{
		"clone":   func(r *csi.CreateVolumeRequest) *csi.CreateVolumeRequest { return fromVolume(r, "pvc-source") },
		"restore": func(r *csi.CreateVolumeRequest) *csi.CreateVolumeRequest { return fromSnapshot(r, "snap") },
	} {
		t.Run(name+" through a class on another pool", func(t *testing.T) {
			lvg, source, snapshot := newObjects()
			lvg.Spec.ThinPools = []v1alpha1.LVMVolumeGroupThinPoolSpec{{Name: "other"}}
			d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, lvg, source, snapshot, classPVC())}
			request := from(pvcRequest(""))
			request.Parameters[internal.LVMVolumeGroupKey] = "- name: lvg-n1\n  thin:\n    poolName: other\n"
			_, err := d.CreateVolume(ctx, request)
			assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
			assert.ErrorContains(t, err, "lvg-n1/data")
			err = d.cl.Get(ctx, client.ObjectKey{Name: "pvc-1"}, &v1alpha1.LVMLogicalVolume{})
			assert.True(t, kerrors.IsNotFound(err), "%v", err)
		})
		t.Run(name+" after the pool is back", func(t *testing.T) {
			lvg, source, snapshot := newObjects()
			d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, lvg, source, snapshot, classPVC())}
			var before v1alpha1.LVMLogicalVolume
			var snapBefore v1alpha1.LVMLogicalVolumeSnapshot
			require.NoError(t, d.cl.Get(ctx, client.ObjectKeyFromObject(source), &before))
			require.NoError(t, d.cl.Get(ctx, client.ObjectKeyFromObject(snapshot), &snapBefore))

			_, err := d.CreateVolume(ctx, from(pvcRequest("")))
			assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)

			stored := &v1alpha1.LVMVolumeGroup{}
			require.NoError(t, d.cl.Get(ctx, client.ObjectKeyFromObject(lvg), stored))
			stored.Spec.ThinPools = []v1alpha1.LVMVolumeGroupThinPoolSpec{{Name: "data"}}
			require.NoError(t, d.cl.Update(ctx, stored))
			resp, err := d.CreateVolume(ctx, from(pvcRequest("")))
			require.NoError(t, err)
			assert.Equal(t, "data", resp.Volume.VolumeContext[internal.ThinPoolNameKey])

			var after v1alpha1.LVMLogicalVolume
			var snapAfter v1alpha1.LVMLogicalVolumeSnapshot
			require.NoError(t, d.cl.Get(ctx, client.ObjectKeyFromObject(source), &after))
			require.NoError(t, d.cl.Get(ctx, client.ObjectKeyFromObject(snapshot), &snapAfter))
			assert.Equal(t, before, after)
			assert.Equal(t, snapBefore, snapAfter)
		})
	}

	// The source volume is deleted: the pool of the class is the best guess.
	lvg, _, snapshot := newObjects()
	d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, lvg, snapshot, classPVC())}
	_, err := d.CreateVolume(ctx, fromSnapshot(pvcRequest(""), "snap"))
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	assert.ErrorContains(t, err, "source snapshot snap")
}

// An earlier call creates the volume after this one has found none. A refusal
// would make external-provisioner forget the volume.
func TestCreateVolumeAnswersFromAVolumeThatAppearsBeforeTheRefusal(t *testing.T) {
	source := existingLLV("lvg-n1")
	source.Name = "pvc-source"
	for name, request := range map[string]*csi.CreateVolumeRequest{
		"immediate":    pvcRequest(""),
		"late binding": pvcRequest("n1"),
		"clone":        fromVolume(pvcRequest(""), "pvc-source"),
	} {
		t.Run(name, func(t *testing.T) {
			appearing := existingLLV("lvg-n1")
			if request.VolumeContentSource != nil {
				appearing.Spec.Source = &v1alpha1.LVMLogicalVolumeSource{Kind: sourceVolumeKindVolume, Name: "pvc-source"}
			}
			created := false
			cl := interceptor.NewClient(newCleanupTestClient(t, outsideSpecLVG("lvg-n1", "n1"), outsideSpecLVG("lvg-n2", "n2"), source.DeepCopy(), classPVC()), interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if _, ok := list.(*v1alpha1.LVMVolumeGroupList); ok && !created {
						created = true
						require.NoError(t, c.Create(ctx, appearing))
					}
					return c.List(ctx, list, opts...)
				},
			})
			resp, err := (&Driver{log: logger.NewNop(), cl: cl}).CreateVolume(context.Background(), request)
			require.NoError(t, err)
			assert.True(t, created)
			assert.Equal(t, "n1", resp.Volume.AccessibleTopology[0].Segments[internal.TopologyKey])
		})
	}
}
