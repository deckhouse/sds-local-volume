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
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/logger"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/internal"
	"github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

func classRefLVG(name, node string) *v1alpha1.LVMVolumeGroup {
	return &v1alpha1.LVMVolumeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LVMVolumeGroupSpec{ActualVGNameOnTheNode: "lsc-x", Local: v1alpha1.LVMVolumeGroupLocalSpec{NodeName: node},
			ThinPools: []v1alpha1.LVMVolumeGroupThinPoolSpec{{Name: "data"}}},
		Status: v1alpha1.LVMVolumeGroupStatus{
			Phase:      v1alpha1.PhaseReady,
			Nodes:      []v1alpha1.LVMVolumeGroupNode{{Name: node}},
			ExtentSize: resource.MustParse("4Mi"),
			ThinPools: []v1alpha1.LVMVolumeGroupThinPoolStatus{{
				Name: "data", ActualSize: resource.MustParse("10Gi"), AvailableSpace: resource.MustParse("10Gi"), Ready: true,
			}},
		},
	}
}

func classRefRequest(name string) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:               name,
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 64 << 20},
		VolumeCapabilities: []*csi.VolumeCapability{mountCapability(csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER)},
		Parameters: map[string]string{
			internal.TypeKey:                           internal.Lvm,
			internal.LvmTypeKey:                        internal.LVMTypeThin,
			internal.BindingModeKey:                    internal.BindingModeI,
			slv.StorageClassLocalStorageClassParameter: "files",
		},
	}
}

func classWithGroups(groups ...string) *slv.LocalStorageClass {
	lsc := &slv.LocalStorageClass{ObjectMeta: metav1.ObjectMeta{Name: "files"}, Status: &slv.LocalStorageClassStatus{}}
	for _, g := range groups {
		lsc.Status.LVMVolumeGroups = append(lsc.Status.LVMVolumeGroups,
			slv.LocalStorageClassLVG{Name: g, Thin: &slv.LocalStorageClassLVMThinPoolSpec{PoolName: "data"}})
	}
	return lsc
}

// The groups of a class with fileDevices change between two calls for the same
// volume. A repeated call answers with where the volume is.
func TestCreateVolumeOfAClassAnswersARepeatedCallFromTheVolume(t *testing.T) {
	llv := &v1alpha1.LVMLogicalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"},
		Spec: v1alpha1.LVMLogicalVolumeSpec{
			ActualLVNameOnTheNode: "pvc-1", Type: internal.LVMTypeThin, Size: "64Mi",
			LVMVolumeGroupName: "lvg-n1", Thin: &v1alpha1.LVMLogicalVolumeThinSpec{PoolName: "data"},
		},
		Status: &v1alpha1.LVMLogicalVolumeStatus{Phase: "Created", ActualSize: resource.MustParse("64Mi")},
	}
	// The class now places new volumes on n2 only.
	d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, classWithGroups("lvg-n2"),
		classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2"), llv)}

	resp, err := d.CreateVolume(context.Background(), classRefRequest("pvc-1"))
	require.NoError(t, err)
	assert.Equal(t, "n1", resp.Volume.AccessibleTopology[0].Segments[internal.TopologyKey])
	assert.Equal(t, "lsc-x", resp.Volume.VolumeContext[internal.VGNameKey])
	assert.Equal(t, "data", resp.Volume.VolumeContext[internal.ThinPoolNameKey])

	// Even a class with no Ready group left.
	d = &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, classWithGroups(), classRefLVG("lvg-n1", "n1"), llv)}
	resp, err = d.CreateVolume(context.Background(), classRefRequest("pvc-1"))
	require.NoError(t, err)
	assert.Equal(t, "n1", resp.Volume.AccessibleTopology[0].Segments[internal.TopologyKey])
}

func TestCreateVolumeOfAClassWithoutGroupsIsRetried(t *testing.T) {
	d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, classWithGroups())}
	_, err := d.CreateVolume(context.Background(), classRefRequest("pvc-2"))
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
}

func TestCreateVolumeOfAClassPlacesOnItsGroups(t *testing.T) {
	d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, classWithGroups("lvg-n2"), classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2"))}
	resp, err := d.CreateVolume(context.Background(), classRefRequest("pvc-3"))
	require.NoError(t, err)
	assert.Equal(t, "n2", resp.Volume.AccessibleTopology[0].Segments[internal.TopologyKey])
}

func existingLLV(lvg string) *v1alpha1.LVMLogicalVolume {
	return &v1alpha1.LVMLogicalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-1"},
		Spec: v1alpha1.LVMLogicalVolumeSpec{
			ActualLVNameOnTheNode: "pvc-1", Type: internal.LVMTypeThin, Size: "64Mi",
			LVMVolumeGroupName: lvg, Thin: &v1alpha1.LVMLogicalVolumeThinSpec{PoolName: "data"},
		},
		Status: &v1alpha1.LVMLogicalVolumeStatus{Phase: "Created", ActualSize: resource.MustParse("64Mi")},
	}
}

// A request for an existing name is answered from the volume only when the
// volume satisfies it.
func TestCreateVolumeOfAClassRefusesAnIncompatibleRepeat(t *testing.T) {
	d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, classWithGroups("lvg-n1"), classRefLVG("lvg-n1", "n1"), existingLLV("lvg-n1"))}

	bigger := classRefRequest("pvc-1")
	bigger.CapacityRange.RequiredBytes = 1 << 30
	_, err := d.CreateVolume(context.Background(), bigger)
	assert.Equal(t, codes.AlreadyExists, status.Code(err), "a larger size: %v", err)

	fromSnapshot := classRefRequest("pvc-1")
	fromSnapshot.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: "snap-1"}}}
	_, err = d.CreateVolume(context.Background(), fromSnapshot)
	assert.Equal(t, codes.AlreadyExists, status.Code(err), "another source: %v", err)
}

// Two calls for the same volume overlap: the other one created the volume on
// n2 between this one choosing n1 and creating it. The answer is n2.
func TestCreateVolumeOfAClassAnswersFromAVolumeACallInParallelCreated(t *testing.T) {
	scheme := apiruntime.NewScheme()
	require.NoError(t, slv.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(classWithGroups("lvg-n1"), classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2")).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*v1alpha1.LVMLogicalVolume); ok {
					if err := c.Create(ctx, existingLLV("lvg-n2")); err != nil {
						return err
					}
					return kerrors.NewAlreadyExists(schema.GroupResource{Group: "storage.deckhouse.io", Resource: "lvmlogicalvolumes"}, obj.GetName())
				}
				return c.Create(ctx, obj, opts...)
			},
		}).Build()
	d := &Driver{log: logger.NewNop(), cl: cl}

	resp, err := d.CreateVolume(context.Background(), classRefRequest("pvc-1"))
	require.NoError(t, err)
	assert.Equal(t, "n2", resp.Volume.AccessibleTopology[0].Segments[internal.TopologyKey])
}

func TestCreateVolumeOfAClassChecksTheTopologyOfARepeat(t *testing.T) {
	d := &Driver{log: logger.NewNop(), cl: newCleanupTestClient(t, classWithGroups("lvg-n1", "lvg-n2"),
		classRefLVG("lvg-n1", "n1"), classRefLVG("lvg-n2", "n2"), existingLLV("lvg-n1"))}
	on := func(node string) *csi.Topology {
		return &csi.Topology{Segments: map[string]string{internal.TopologyKey: node}}
	}

	elsewhere := classRefRequest("pvc-1")
	elsewhere.AccessibilityRequirements = &csi.TopologyRequirement{Requisite: []*csi.Topology{on("n2")}}
	_, err := d.CreateVolume(context.Background(), elsewhere)
	assert.Equal(t, codes.AlreadyExists, status.Code(err), "only n2 is allowed: %v", err)

	allowed := classRefRequest("pvc-1")
	allowed.AccessibilityRequirements = &csi.TopologyRequirement{Requisite: []*csi.Topology{on("n2"), on("n1")}, Preferred: []*csi.Topology{on("n2")}}
	resp, err := d.CreateVolume(context.Background(), allowed)
	require.NoError(t, err, "n1 is allowed, n2 only preferred")
	assert.Equal(t, "n1", resp.Volume.AccessibleTopology[0].Segments[internal.TopologyKey])
}
