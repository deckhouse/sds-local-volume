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
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/deckhouse/sds-common-lib/inuse"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
)

func readSC(t *testing.T, f *csiNodesFixture) *storagev1.StorageClass {
	t.Helper()
	sc := &storagev1.StorageClass{}
	if err := f.cl.Get(context.Background(), client.ObjectKey{Name: testLSCName}, sc); err != nil {
		t.Fatalf("reading the StorageClass: %v", err)
	}
	return sc
}

// The module hook strips the finalizers on disable. A Ready class whose
// StorageClass matches it is a "none" pass, and that pass has to put both
// finalizers back.
func TestRunEventReconcileRestoresFinalizersOnNonePass(t *testing.T) {
	ctx := context.Background()
	node := nodeWithLabels("node-1", map[string]string{slv.CSINodeLabel: ""})
	lvg := lvgOnNode("lvg-a", "node-1")
	f := newCSINodesFixture(t, interceptor.Funcs{}, node, &lvg, thickLSC("lvg-a"))

	if _, err := f.reconcile(); err != nil {
		t.Fatalf("create pass: %v", err)
	}

	lsc := readLSC(t, f.cl)
	lsc.Finalizers = nil
	if err := f.cl.Update(ctx, lsc); err != nil {
		t.Fatalf("stripping the LocalStorageClass finalizer: %v", err)
	}
	sc := readSC(t, f)
	sc.Finalizers = nil
	if err := f.cl.Update(ctx, sc); err != nil {
		t.Fatalf("stripping the StorageClass finalizer: %v", err)
	}

	lsc = readLSC(t, f.cl)
	scList := &storagev1.StorageClassList{}
	if err := f.cl.List(ctx, scList); err != nil {
		t.Fatalf("listing StorageClasses: %v", err)
	}
	rec, err := identifyReconcileFunc(scList, lsc, lsc.Spec.LVM.LVMVolumeGroups, nil)
	if err != nil {
		t.Fatalf("identifyReconcileFunc: %v", err)
	}
	if rec != "none" {
		t.Fatalf("reconcile type = %q, want none", rec)
	}

	if _, err := f.reconcile(); err != nil {
		t.Fatalf("none pass: %v", err)
	}

	if got := readLSC(t, f.cl); !slices.Contains(got.Finalizers, LocalStorageClassFinalizerName) {
		t.Errorf("LocalStorageClass finalizers = %v, want %s", got.Finalizers, LocalStorageClassFinalizerName)
	}
	if got := readSC(t, f); !slices.Contains(got.Finalizers, LocalStorageClassFinalizerName) {
		t.Errorf("StorageClass finalizers = %v, want %s", got.Finalizers, LocalStorageClassFinalizerName)
	}
}

// A terminating object must never get the finalizer back.
func TestEnsureFinalizersSkipTerminatingObjects(t *testing.T) {
	ctx := context.Background()
	now := metav1.Now()
	lsc := thickLSC("lvg-a")
	lsc.DeletionTimestamp = &now
	lsc.Finalizers = []string{"other/finalizer"}
	sc := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: testLSCName, DeletionTimestamp: &now, Finalizers: []string{"other/finalizer"}},
		Provisioner: LocalStorageClassProvisioner,
	}
	f := newCSINodesFixture(t, interceptor.Funcs{}, lsc, sc)

	cur := readLSC(t, f.cl)
	if err := ensureFinalizer(ctx, f.cl, cur); err != nil {
		t.Fatalf("ensureFinalizer: %v", err)
	}
	if err := ensureStorageClassFinalizer(ctx, f.cl, &storagev1.StorageClassList{}, thickLSC("lvg-a")); err != nil {
		t.Fatalf("ensureStorageClassFinalizer: %v", err)
	}
	if got := readLSC(t, f.cl); slices.Contains(got.Finalizers, LocalStorageClassFinalizerName) {
		t.Errorf("terminating LocalStorageClass got the finalizer: %v", got.Finalizers)
	}
	if got := readSC(t, f); slices.Contains(got.Finalizers, LocalStorageClassFinalizerName) {
		t.Errorf("terminating StorageClass got the finalizer: %v", got.Finalizers)
	}
}

// A class whose LVMVolumeGroups changed needs its StorageClass recreated, which
// a PersistentVolume still using it forbids. The update pass then fails on every
// retry, and the finalizers must be back in place regardless.
func TestRunEventReconcileRestoresFinalizersWhenUpdateIsBlockedByInUse(t *testing.T) {
	ctx := context.Background()
	node := nodeWithLabels("node-1", map[string]string{slv.CSINodeLabel: ""})
	lvgA, lvgB := lvgOnNode("lvg-a", "node-1"), lvgOnNode("lvg-b", "node-1")
	f := newCSINodesFixture(t, interceptor.Funcs{}, node, &lvgA, &lvgB, thickLSC("lvg-a"))

	if _, err := f.reconcile(); err != nil {
		t.Fatalf("create pass: %v", err)
	}
	if err := f.cl.Create(ctx, boundPV("pv-1", testLSCName)); err != nil {
		t.Fatalf("creating the PersistentVolume: %v", err)
	}

	lsc := readLSC(t, f.cl)
	lsc.Finalizers = nil
	lsc.Spec.LVM.LVMVolumeGroups = append(lsc.Spec.LVM.LVMVolumeGroups, slv.LocalStorageClassLVG{Name: "lvg-b"})
	if err := f.cl.Update(ctx, lsc); err != nil {
		t.Fatalf("changing the LocalStorageClass: %v", err)
	}
	sc := readSC(t, f)
	sc.Finalizers = nil
	if err := f.cl.Update(ctx, sc); err != nil {
		t.Fatalf("stripping the StorageClass finalizer: %v", err)
	}

	got, err := f.reconcile()
	if err == nil || !inuse.IsInUse(err) {
		t.Fatalf("RunEventReconcile error = %v, want an in-use error", err)
	}
	if !slices.Contains(got.Finalizers, LocalStorageClassFinalizerName) {
		t.Errorf("LocalStorageClass finalizers = %v, want %s", got.Finalizers, LocalStorageClassFinalizerName)
	}
	if gotSC := readSC(t, f); !slices.Contains(gotSC.Finalizers, LocalStorageClassFinalizerName) {
		t.Errorf("StorageClass finalizers = %v, want %s", gotSC.Finalizers, LocalStorageClassFinalizerName)
	}
}
