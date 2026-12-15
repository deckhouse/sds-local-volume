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
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/deckhouse/sds-common-lib/conditions"
	"github.com/deckhouse/sds-common-lib/inuse"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	"github.com/deckhouse/sds-local-volume/images/controller/pkg/config"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

// boundPV is a PersistentVolume that keeps a StorageClass in use regardless of
// its reclaim policy.
func boundPV(name, storageClassName string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			StorageClassName:              storageClassName,
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeBound},
	}
}

// unboundPVC is a PersistentVolumeClaim that keeps a StorageClass in use even
// before any PersistentVolume has bound to it.
func unboundPVC(namespace, name, storageClassName string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &storageClassName},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
	}
}

// newInUseTestClient builds a fake client with the schemes the in-use guard
// tests need: PersistentVolumes and PersistentVolumeClaims alongside the usual
// LocalStorageClass, StorageClass and LVMVolumeGroup types.
func newInUseTestClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := apiruntime.NewScheme()
	for _, add := range []func(*apiruntime.Scheme) error{slv.AddToScheme, snc.AddToScheme, storagev1.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatalf("adding scheme: %v", err)
		}
	}
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&slv.LocalStorageClass{}).
		WithObjects(objs...).
		Build()
}

// reconcileLSC runs one RunEventReconcile pass against the LocalStorageClass
// named testLSCName and returns the object as the reconcile left it in memory.
// Unlike readLSC, it does not fail the test if the object is gone afterward:
// a completed delete pass is a valid outcome here.
func reconcileLSC(t *testing.T, cl client.Client) (*slv.LocalStorageClass, error) {
	t.Helper()
	ctx := context.Background()

	current := &slv.LocalStorageClass{}
	if err := cl.Get(ctx, client.ObjectKey{Name: testLSCName}, current); err != nil {
		t.Fatalf("reading the LocalStorageClass before reconciling: %v", err)
	}

	scList := &storagev1.StorageClassList{}
	if err := cl.List(ctx, scList); err != nil {
		t.Fatalf("listing StorageClasses: %v", err)
	}

	_, err := RunEventReconcile(ctx, cl, cl, testLogger(t), scList, current, nil)
	return current, err
}

func assertReadyInUse(t *testing.T, got *slv.LocalStorageClass, wantInMessage string) {
	t.Helper()
	if got.Status == nil {
		t.Fatal("the status was not published")
	}
	ready := conditions.Get(got.Status.Conditions, slv.ConditionTypeReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != conditions.ReasonInUse {
		t.Fatalf("Ready = %+v, want False/%s", ready, conditions.ReasonInUse)
	}
	if !strings.Contains(ready.Message, wantInMessage) {
		t.Errorf("Ready.Message = %q, want it to name %q", ready.Message, wantInMessage)
	}
}

// Deleting the LocalStorageClass must not take the StorageClass away from a
// volume that still uses it: the finalizer stays on both objects, and nothing
// but a timer retries, since no watch follows the PersistentVolume going away.
func TestReconcileDelete_BlockedByBoundPV(t *testing.T) {
	lvgA := lvgOnNode("lvg-a", "node-1")
	cl := newInUseTestClient(t, &lvgA, thickLSC("lvg-a"))

	if _, err := reconcileLSC(t, cl); err != nil {
		t.Fatalf("creating: %v", err)
	}

	pv := boundPV("pv-1", testLSCName)
	if err := cl.Create(context.Background(), pv); err != nil {
		t.Fatalf("creating the PersistentVolume: %v", err)
	}

	lsc := readLSC(t, cl)
	if err := cl.Delete(context.Background(), lsc); err != nil {
		t.Fatalf("deleting the LocalStorageClass: %v", err)
	}

	got, err := reconcileLSC(t, cl)
	if err == nil {
		t.Fatal("expected the delete to be blocked by the bound PersistentVolume")
	}
	if !inuse.IsInUse(err) {
		t.Errorf("err = %v, want an *inuse.Error", err)
	}
	assertReadyInUse(t, got, "pv-1")
	if !slices.Contains(got.Finalizers, LocalStorageClassFinalizerName) {
		t.Errorf("the finalizer was removed while the StorageClass is still in use: %v", got.Finalizers)
	}

	if err := cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, &storagev1.StorageClass{}); err != nil {
		t.Fatalf("the StorageClass was removed while still in use: %v", err)
	}

	// Once the PersistentVolume is gone, the next pass completes the delete on
	// its own.
	if err := cl.Delete(context.Background(), pv); err != nil {
		t.Fatalf("deleting the PersistentVolume: %v", err)
	}
	if _, err := reconcileLSC(t, cl); err != nil {
		t.Fatalf("delete once unused: %v", err)
	}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, &storagev1.StorageClass{}); !apierrors.IsNotFound(err) {
		t.Errorf("the StorageClass survived the delete: %v", err)
	}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, &slv.LocalStorageClass{}); !apierrors.IsNotFound(err) {
		t.Errorf("the LocalStorageClass survived the delete: %v", err)
	}
}

// An unbound PersistentVolumeClaim blocks the delete the same way a bound
// PersistentVolume does: nothing yet names it in spec.storageClassName of a
// PersistentVolume, but the volume is still about to be provisioned into it.
func TestReconcileDelete_BlockedByUnboundPVC(t *testing.T) {
	lvgA := lvgOnNode("lvg-a", "node-1")
	cl := newInUseTestClient(t, &lvgA, thickLSC("lvg-a"))

	if _, err := reconcileLSC(t, cl); err != nil {
		t.Fatalf("creating: %v", err)
	}

	pvc := unboundPVC("default", "pvc-1", testLSCName)
	if err := cl.Create(context.Background(), pvc); err != nil {
		t.Fatalf("creating the PersistentVolumeClaim: %v", err)
	}

	lsc := readLSC(t, cl)
	if err := cl.Delete(context.Background(), lsc); err != nil {
		t.Fatalf("deleting the LocalStorageClass: %v", err)
	}

	got, err := reconcileLSC(t, cl)
	if err == nil {
		t.Fatal("expected the delete to be blocked by the unbound PersistentVolumeClaim")
	}
	if !inuse.IsInUse(err) {
		t.Errorf("err = %v, want an *inuse.Error", err)
	}
	assertReadyInUse(t, got, "default/pvc-1")

	if err := cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, &storagev1.StorageClass{}); err != nil {
		t.Fatalf("the StorageClass was removed while still in use: %v", err)
	}

	if err := cl.Delete(context.Background(), pvc); err != nil {
		t.Fatalf("deleting the PersistentVolumeClaim: %v", err)
	}
	if _, err := reconcileLSC(t, cl); err != nil {
		t.Fatalf("delete once unused: %v", err)
	}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, &storagev1.StorageClass{}); !apierrors.IsNotFound(err) {
		t.Errorf("the StorageClass survived the delete: %v", err)
	}
}

// A parameter change that would force the StorageClass to be recreated (here,
// an LVMVolumeGroups list that adds a second group) must not go through while
// a PersistentVolume uses the class: the parameters are immutable, so applying
// it means delete+create, and that would orphan the volume mid-recreate.
func TestReconcileUpdate_RecreateBlockedByBoundPV(t *testing.T) {
	lvgA := lvgOnNode("lvg-a", "node-1")
	lvgB := lvgOnNode("lvg-b", "node-2")
	cl := newInUseTestClient(t, &lvgA, &lvgB, thickLSC("lvg-a"))

	if _, err := reconcileLSC(t, cl); err != nil {
		t.Fatalf("creating: %v", err)
	}

	pv := boundPV("pv-1", testLSCName)
	if err := cl.Create(context.Background(), pv); err != nil {
		t.Fatalf("creating the PersistentVolume: %v", err)
	}

	lsc := readLSC(t, cl)
	lsc.Spec.LVM.LVMVolumeGroups = append(lsc.Spec.LVM.LVMVolumeGroups, slv.LocalStorageClassLVG{Name: "lvg-b"})
	if err := cl.Update(context.Background(), lsc); err != nil {
		t.Fatalf("adding lvg-b to the class: %v", err)
	}

	got, err := reconcileLSC(t, cl)
	if err == nil {
		t.Fatal("expected the recreate to be blocked by the bound PersistentVolume")
	}
	if !inuse.IsInUse(err) {
		t.Errorf("err = %v, want an *inuse.Error", err)
	}
	assertReadyInUse(t, got, "pv-1")

	sc := &storagev1.StorageClass{}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, sc); err != nil {
		t.Fatalf("reading the StorageClass: %v", err)
	}
	currentLVGs, err := getLVGFromSCParams(sc)
	if err != nil {
		t.Fatalf("getLVGFromSCParams: %v", err)
	}
	if len(currentLVGs) != 1 || currentLVGs[0].Name != "lvg-a" {
		t.Fatalf("StorageClass LVMVolumeGroups = %+v, want it untouched at [lvg-a]: recreating it would drop a volume still in use", currentLVGs)
	}

	// Once the PersistentVolume is gone, the next pass recreates the
	// StorageClass with the new LVMVolumeGroups list on its own.
	if err := cl.Delete(context.Background(), pv); err != nil {
		t.Fatalf("deleting the PersistentVolume: %v", err)
	}
	if _, err := reconcileLSC(t, cl); err != nil {
		t.Fatalf("recreate once unused: %v", err)
	}
	if err := cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, sc); err != nil {
		t.Fatalf("reading the recreated StorageClass: %v", err)
	}
	currentLVGs, err = getLVGFromSCParams(sc)
	if err != nil {
		t.Fatalf("getLVGFromSCParams: %v", err)
	}
	if len(currentLVGs) != 2 {
		t.Errorf("StorageClass LVMVolumeGroups = %+v, want both lvg-a and lvg-b now that nothing blocks the recreate", currentLVGs)
	}
}

// requeueAfterForError is the only thing standing between an in-use wait and a
// tight relist loop: nothing but this timer notices a PersistentVolume or an
// unbound PersistentVolumeClaim going away, so it must use the longer interval
// configured for that case rather than the regular one.
func TestRequeueAfterForError(t *testing.T) {
	// Bare counts of seconds, the same way config.NewConfig sets them: call
	// sites multiply by time.Second themselves.
	cfg := config.Options{
		RequeueStorageClassInterval: 10,
		RequeueInUseInterval:        60,
	}

	for _, tc := range []struct {
		name string
		err  error
		want time.Duration
	}{
		{"no error", nil, cfg.RequeueStorageClassInterval * time.Second},
		{"plain error", errors.New("boom"), cfg.RequeueStorageClassInterval * time.Second},
		{"in-use error", &inuse.Error{Resource: "StorageClass test"}, cfg.RequeueInUseInterval * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := requeueAfterForError(cfg, tc.err); got != tc.want {
				t.Errorf("requeueAfterForError = %v, want %v", got, tc.want)
			}
		})
	}
}
