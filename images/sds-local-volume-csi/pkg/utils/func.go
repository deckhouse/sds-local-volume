/*
Copyright 2025 Flant JSC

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

package utils

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/logger"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/internal"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

const (
	LLVStatusCreated            = "Created"
	LLVSStatusCreated           = "Created"
	LLVStatusFailed             = "Failed"
	LLVSStatusFailed            = "Failed"
	LLVTypeThin                 = "Thin"
	KubernetesAPIRequestLimit   = 3
	KubernetesAPIRequestTimeout = 1
	SDSLocalVolumeCSIFinalizer  = "storage.deckhouse.io/sds-local-volume-csi"
)

func CreateLVMLogicalVolumeSnapshot(
	ctx context.Context,
	kc client.Client,
	log logger.Logger,
	name string,
	lvmLogicalVolumeSnapshotSpec snc.LVMLogicalVolumeSnapshotSpec,
) (*snc.LVMLogicalVolumeSnapshot, error) {
	llvs := &snc.LVMLogicalVolumeSnapshot{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			OwnerReferences: []metav1.OwnerReference{},
			Finalizers:      []string{SDSLocalVolumeCSIFinalizer},
		},
		Spec: lvmLogicalVolumeSnapshotSpec,
	}

	log.Trace("built the LVMLogicalVolumeSnapshot", "llvs", fmt.Sprintf("%+v", llvs))

	return llvs, kc.Create(ctx, llvs)
}

func DeleteLVMLogicalVolumeSnapshot(ctx context.Context, kc client.Client, log logger.Logger, lvmLogicalVolumeSnapshotName string) error {
	var err error

	log.Trace("Trying to find LVMLogicalVolumeSnapshot")
	llvs, err := GetLVMLogicalVolumeSnapshot(ctx, kc, lvmLogicalVolumeSnapshotName, "")
	if err != nil {
		return fmt.Errorf("get LVMLogicalVolumeSnapshot %s: %w", lvmLogicalVolumeSnapshotName, err)
	}

	log.Trace("found the LVMLogicalVolumeSnapshot", "llvs", fmt.Sprintf("%+v", llvs), "status", fmt.Sprintf("%+v", llvs.Status))
	log.Trace("removing the finalizer if present", "finalizer", SDSLocalVolumeCSIFinalizer)

	removed, err := removeLLVSFinalizerIfExist(ctx, kc, log, llvs, SDSLocalVolumeCSIFinalizer)
	if err != nil {
		return fmt.Errorf("remove finalizers from DeleteLVMLogicalVolumeSnapshot %s: %w", lvmLogicalVolumeSnapshotName, err)
	}
	if removed {
		log.Trace("removed the finalizer from the LVMLogicalVolumeSnapshot", "finalizer", SDSLocalVolumeCSIFinalizer, "llvsName", lvmLogicalVolumeSnapshotName)
	} else {
		log.Warn("the finalizer was not present on the LVMLogicalVolumeSnapshot", "finalizer", SDSLocalVolumeCSIFinalizer, "llvsName", lvmLogicalVolumeSnapshotName)
	}

	log.Trace("Trying to delete LVMLogicalVolumeSnapshot")
	err = kc.Delete(ctx, llvs)
	if kerrors.IsNotFound(err) {
		return nil
	}
	return err
}

func removeLLVSFinalizerIfExist(ctx context.Context, kc client.Client, log logger.Logger, llvs *snc.LVMLogicalVolumeSnapshot, finalizer string) (bool, error) {
	for attempt := 0; attempt < KubernetesAPIRequestLimit; attempt++ {
		removed := false
		for i, val := range llvs.Finalizers {
			if val == finalizer {
				llvs.Finalizers = slices.Delete(llvs.Finalizers, i, i+1)
				removed = true
				break
			}
		}

		if !removed {
			return false, nil
		}

		log.Trace("removing the finalizer from the LVMLogicalVolumeSnapshot", "finalizer", finalizer, "llvsName", llvs.Name)
		err := kc.Update(ctx, llvs)
		if err == nil {
			return true, nil
		}

		if !kerrors.IsConflict(err) {
			return false, fmt.Errorf("[removeLLVSFinalizerIfExist] error updating LVMLogicalVolumeSnapshot %s: %w", llvs.Name, err)
		}

		if attempt < KubernetesAPIRequestLimit-1 {
			log.Trace("conflict while updating the LVMLogicalVolumeSnapshot, retrying", "llvsName", llvs.Name)
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			default:
				time.Sleep(KubernetesAPIRequestTimeout * time.Second)
				freshLLVS, getErr := GetLVMLogicalVolumeSnapshot(ctx, kc, llvs.Name, "")
				if getErr != nil {
					return false, fmt.Errorf("[removeLLVSFinalizerIfExist] error getting LVMLogicalVolumeSnapshot %s after update conflict: %w", llvs.Name, getErr)
				}
				// Update the llvs struct with fresh data (without changing pointers because we need the new resource version outside of this function)
				*llvs = *freshLLVS
			}
		}
	}

	return false, fmt.Errorf("after %d attempts of removing finalizer %s from LVMLogicalVolumeSnapshot %s, last error: %w", KubernetesAPIRequestLimit, finalizer, llvs.Name, nil)
}

// ErrLLVFailed and ErrLLVSFailed mean that the node reported the Failed phase for
// an object it has never created. The phase alone does not say that: the agent
// also sets it when it fails to extend a volume that holds data. The size in the
// status is written on the first success and stays, so it tells the two apart.
var (
	ErrLLVFailed  = errors.New("failed to create the logical volume of LVMLogicalVolume")
	ErrLLVSFailed = errors.New("failed to create LVM logical volume on node for LVMLogicalVolumeSnapshot")
)

func WaitForLLVSStatusUpdate(
	ctx context.Context,
	kc client.Client,
	log logger.Logger,
	lvmLogicalVolumeSnapshotName string,
) (int, error) {
	var attemptCounter int
	log.Info("Waiting for LVM Logical Volume Snapshot status update")
	for {
		attemptCounter++
		select {
		case <-ctx.Done():
			log.Warn("context done. Failed to wait for LVM Logical Volume Snapshot status update")
			return attemptCounter, ctx.Err()
		default:
			time.Sleep(500 * time.Millisecond)
		}

		llvs, err := GetLVMLogicalVolumeSnapshot(ctx, kc, lvmLogicalVolumeSnapshotName, "")
		if err != nil {
			return attemptCounter, err
		}

		if attemptCounter%10 == 0 {
			log.Info("polling the LVMLogicalVolumeSnapshot", "attempt", attemptCounter, "llvs", fmt.Sprintf("%+v", llvs))
		}

		if llvs.Status != nil {
			log.Trace("polled the LVMLogicalVolumeSnapshot", "attempt", attemptCounter, "status", fmt.Sprintf("%+v", llvs.Status), "llvs", fmt.Sprintf("%+v", llvs))

			if llvs.DeletionTimestamp != nil {
				return attemptCounter, fmt.Errorf("failed to create LVM logical volume snapshot on node for LVMLogicalVolumeSnapshot %s, reason: LVMLogicalVolumeSnapshot is being deleted", lvmLogicalVolumeSnapshotName)
			}

			if llvs.Status.Phase == LLVSStatusFailed {
				if !llvs.Status.Size.IsZero() {
					return attemptCounter, fmt.Errorf("LVMLogicalVolumeSnapshot %s exists and is in the Failed phase, reason: %s", lvmLogicalVolumeSnapshotName, llvs.Status.Reason)
				}
				return attemptCounter, fmt.Errorf("%w %s, reason: %s", ErrLLVSFailed, lvmLogicalVolumeSnapshotName, llvs.Status.Reason)
			}

			if llvs.Status.Phase == LLVSStatusCreated {
				log.Trace("the LVMLogicalVolumeSnapshot is created but its size does not match the request yet, waiting", "attempt", attemptCounter)
				return attemptCounter, nil
			}
			log.Trace("the LVMLogicalVolumeSnapshot is not in the Created phase yet, waiting", "attempt", attemptCounter)
		}
	}
}

func GetLVMLogicalVolumeSnapshot(ctx context.Context, kc client.Client, lvmLogicalVolumeSnapshotName, namespace string) (*snc.LVMLogicalVolumeSnapshot, error) {
	var llvs snc.LVMLogicalVolumeSnapshot

	err := kc.Get(ctx, client.ObjectKey{
		Name:      lvmLogicalVolumeSnapshotName,
		Namespace: namespace,
	}, &llvs)

	return &llvs, err
}

func GetLSCBeforeLLVDelete(ctx context.Context, cl client.Client, log logger.Logger, volumeID string) (*slv.LocalStorageClass, error) {
	log.Info("fetching the PersistentVolume", "volumeID", volumeID)
	var pv corev1.PersistentVolume
	if err := cl.Get(ctx, client.ObjectKey{Name: volumeID}, &pv); err != nil {
		if kerrors.IsNotFound(err) {
			log.Error("the PersistentVolume was not found", logger.Err(err), slog.String("volumeID", volumeID))
			return nil, status.Errorf(codes.NotFound, "PersistentVolume %s not found: %v", volumeID, err)
		}
		log.Error("unable to fetch the PersistentVolume", logger.Err(err), slog.String("volumeID", volumeID))
		return nil, status.Errorf(codes.Internal, "Failed to fetch PersistentVolume %s: %v", volumeID, err)
	}

	log.Info("fetched the PersistentVolume", "volumeID", volumeID)

	storageClassName := pv.Spec.StorageClassName
	if storageClassName == "" {
		log.Error("the PersistentVolume has no StorageClassName defined", slog.String("volumeID", volumeID))
		return nil, status.Error(codes.InvalidArgument, "PersistentVolume does not have a StorageClassName defined")
	}
	log.Info("resolved the PersistentVolume storage class", "volumeID", volumeID, "storageClassName", storageClassName)

	log.Info("fetching the LocalStorageClass", "storageClassName", storageClassName)

	var localStorageClass slv.LocalStorageClass

	err := cl.Get(ctx, client.ObjectKey{Name: storageClassName}, &localStorageClass)
	if err != nil {
		if kerrors.IsNotFound(err) {
			log.Error("the LocalStorageClass was not found", logger.Err(err), slog.String("storageClassName", storageClassName))
		} else {
			log.Error("unable to fetch the LocalStorageClass", logger.Err(err), slog.String("storageClassName", storageClassName))
			return nil, status.Errorf(codes.Internal, "Failed to fetch LocalStorageClass: %v", err)
		}
	} else {
		log.Info("fetched the LocalStorageClass", "storageClassName", storageClassName)
	}

	return &localStorageClass, nil
}

func CreateLVMLogicalVolume(ctx context.Context, kc client.Client, log logger.Logger, name string, lvmLogicalVolumeSpec snc.LVMLogicalVolumeSpec) (*snc.LVMLogicalVolume, error) {
	var err error
	llv := &snc.LVMLogicalVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name:            name,
			OwnerReferences: []metav1.OwnerReference{},
			Finalizers:      []string{SDSLocalVolumeCSIFinalizer},
		},
		Spec: lvmLogicalVolumeSpec,
	}

	log.Trace("built the LVMLogicalVolume", "llv", fmt.Sprintf("%+v", llv))

	err = kc.Create(ctx, llv)
	return llv, err
}

func DeleteLVMLogicalVolume(ctx context.Context, kc client.Client, log logger.Logger, lvmLogicalVolumeName, volumeCleanup string) error {
	var err error

	log.Trace("Trying to find LVMLogicalVolume")
	llv, err := GetLVMLogicalVolume(ctx, kc, lvmLogicalVolumeName, "")
	if err != nil {
		return fmt.Errorf("get LVMLogicalVolume %s: %w", lvmLogicalVolumeName, err)
	}

	if llv.DeletionTimestamp == nil {
		if volumeCleanup != "" {
			llv.Spec.VolumeCleanup = &volumeCleanup
		} else {
			llv.Spec.VolumeCleanup = nil
		}
		err = kc.Update(ctx, llv)
		if err != nil {
			return fmt.Errorf("update LVMLogicalVolume %s: %w", lvmLogicalVolumeName, err)
		}
	}

	log.Trace("found the LVMLogicalVolume", "llv", fmt.Sprintf("%+v", llv), "status", fmt.Sprintf("%+v", llv.Status))
	log.Trace("removing the finalizer if present", "finalizer", SDSLocalVolumeCSIFinalizer)

	removed, err := removeLLVFinalizerIfExist(ctx, kc, log, llv, SDSLocalVolumeCSIFinalizer)
	if err != nil {
		return fmt.Errorf("remove finalizers from LVMLogicalVolume %s: %w", lvmLogicalVolumeName, err)
	}
	if removed {
		log.Trace("removed the finalizer from the LVMLogicalVolume", "finalizer", SDSLocalVolumeCSIFinalizer, "llvName", lvmLogicalVolumeName)
	} else {
		log.Warn("the finalizer was not present on the LVMLogicalVolume", "finalizer", SDSLocalVolumeCSIFinalizer, "llvName", lvmLogicalVolumeName)
	}

	log.Trace("Trying to delete LVMLogicalVolume")
	err = kc.Delete(ctx, llv)
	if kerrors.IsNotFound(err) {
		return nil
	}
	return err
}

// NeverCreated reports that the node failed to create the volume and has not
// created it since (see ErrLLVFailed).
func NeverCreated(llv *snc.LVMLogicalVolume) bool {
	return llv.Status != nil && llv.Status.Phase == LLVStatusFailed && llv.Status.ActualSize.IsZero()
}

// RollbackLVMLogicalVolume deletes a volume the node failed to create. The agent
// keeps retrying a failed creation, so the volume can come to life at any moment:
// the deletion is bound to the very revision that was checked, and the finalizer
// is removed only after the API server has accepted it.
func RollbackLVMLogicalVolume(ctx context.Context, kc client.Client, log logger.Logger, name, volumeCleanup string) error {
	llv, err := GetLVMLogicalVolume(ctx, kc, name, "")
	if kerrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get LVMLogicalVolume %s: %w", name, err)
	}
	if !NeverCreated(llv) {
		return fmt.Errorf("LVMLogicalVolume %s is no longer a failed creation", name)
	}

	if llv.DeletionTimestamp == nil {
		if volumeCleanup != "" {
			llv.Spec.VolumeCleanup = &volumeCleanup
		} else {
			llv.Spec.VolumeCleanup = nil
		}
		if err := kc.Update(ctx, llv); err != nil {
			return fmt.Errorf("update LVMLogicalVolume %s: %w", name, err)
		}
		// The update returns the stored object, a status written in between included.
		if !NeverCreated(llv) {
			return fmt.Errorf("LVMLogicalVolume %s is no longer a failed creation", name)
		}
		err := kc.Delete(ctx, llv, client.Preconditions{UID: &llv.UID, ResourceVersion: &llv.ResourceVersion})
		if err != nil && !kerrors.IsNotFound(err) {
			return fmt.Errorf("delete LVMLogicalVolume %s: %w", name, err)
		}
	}

	if _, err := removeLLVFinalizerIfExist(ctx, kc, log, llv, SDSLocalVolumeCSIFinalizer); err != nil && !kerrors.IsNotFound(err) {
		return fmt.Errorf("remove the finalizer from LVMLogicalVolume %s: %w", name, err)
	}
	return nil
}

// WaitForStatusUpdate polls the LVMLogicalVolume until the node agent reports it
// Created with an ActualSize that covers the extent-aligned llvSize, and returns
// that very object. Callers need the resulting size, so returning the resource
// they waited for saves them a second GET and closes the window in which the
// status could change between the wait and the re-read.
func WaitForStatusUpdate(ctx context.Context, kc client.Client, log logger.Logger, lvmLogicalVolumeName, namespace string, llvSize, extentSize resource.Quantity) (*snc.LVMLogicalVolume, int, error) {
	var attemptCounter int
	log.Info("Waiting for LVM Logical Volume status update")

	alignedSize, err := AlignSizeToExtent(llvSize, extentSize)
	if err != nil {
		return nil, 0, fmt.Errorf("unable to align size: %w", err)
	}

	for {
		attemptCounter++
		select {
		case <-ctx.Done():
			log.Warn("context done. Failed to wait for LVM Logical Volume status update")
			return nil, attemptCounter, ctx.Err()
		default:
			time.Sleep(500 * time.Millisecond)
		}

		llv, err := GetLVMLogicalVolume(ctx, kc, lvmLogicalVolumeName, namespace)
		if err != nil {
			return nil, attemptCounter, err
		}

		if attemptCounter%10 == 0 {
			log.Info("polling the LVMLogicalVolume", "attempt", attemptCounter, "llv", fmt.Sprintf("%+v", llv), "alignedSize", alignedSize.String())
		}

		if llv.Status != nil {
			log.Trace("polled the LVMLogicalVolume", "attempt", attemptCounter, "status", fmt.Sprintf("%+v", llv.Status), "llv", fmt.Sprintf("%+v", llv))

			if llv.DeletionTimestamp != nil {
				return nil, attemptCounter, fmt.Errorf("failed to create the logical volume of LVMLogicalVolume %s, reason: LVMLogicalVolume is being deleted", lvmLogicalVolumeName)
			}

			if llv.Status.Phase == LLVStatusFailed {
				if !llv.Status.ActualSize.IsZero() {
					return nil, attemptCounter, fmt.Errorf("LVMLogicalVolume %s exists and is in the Failed phase, reason: %s", lvmLogicalVolumeName, llv.Status.Reason)
				}
				return nil, attemptCounter, fmt.Errorf("%w %s, reason: %s", ErrLLVFailed, lvmLogicalVolumeName, llv.Status.Reason)
			}

			if llv.Status.Phase == LLVStatusCreated {
				if llv.Status.ActualSize.Value() >= alignedSize.Value() {
					return llv, attemptCounter, nil
				}
				log.Trace("the LVMLogicalVolume is created but its size does not match the request yet, waiting", "attempt", attemptCounter)
			} else {
				log.Trace("the LVMLogicalVolume is not in the Created phase yet, waiting", "attempt", attemptCounter)
			}
		}
	}
}

func GetLVMLogicalVolume(ctx context.Context, kc client.Client, lvmLogicalVolumeName, namespace string) (*snc.LVMLogicalVolume, error) {
	var llv snc.LVMLogicalVolume

	err := kc.Get(ctx, client.ObjectKey{
		Name:      lvmLogicalVolumeName,
		Namespace: namespace,
	}, &llv)

	return &llv, err
}

func AlignSizeToExtent(size, extentSize resource.Quantity) (resource.Quantity, error) {
	sizeBytes := size.Value()
	extentBytes := extentSize.Value()
	if extentBytes <= 0 {
		return resource.Quantity{}, fmt.Errorf("extent size must be positive, got %d", extentBytes)
	}
	aligned := sizeBytes / extentBytes * extentBytes
	if aligned < sizeBytes {
		if aligned > math.MaxInt64-extentBytes {
			return resource.Quantity{}, fmt.Errorf("size %d rounded up to a multiple of the extent size %d does not fit into int64", sizeBytes, extentBytes)
		}
		aligned += extentBytes
	}
	return *resource.NewQuantity(aligned, resource.BinarySI), nil
}

var lvmDefaultExtentSize = resource.MustParse("4Mi")

// SafeExtentSize returns extentSize if positive, otherwise falls back to 4Mi
// (the default LVM physical extent size). This prevents errors when the
// sds-node-configurator discoverer has not yet populated ExtentSize in the
// LVMVolumeGroup status.
func SafeExtentSize(extentSize resource.Quantity) resource.Quantity {
	if extentSize.Value() > 0 {
		return extentSize
	}
	return lvmDefaultExtentSize
}

// ErrNoFreeSpace is returned by GetNodeWithMaxFreeSpace when no Ready
// LVMVolumeGroup of the storage class has any space left for a new volume.
var ErrNoFreeSpace = errors.New("no free space left in any Ready LVMVolumeGroup of the storage class")

// GetNodeWithMaxFreeSpace picks the node of the Ready LVMVolumeGroup with the
// most free space. An LVMVolumeGroup that is not Ready is skipped: Immediate
// binding does not go through the scheduler extender, which is what keeps such
// groups out of WaitForFirstConsumer placement.
//
// The free space is the one the agent checks a new volume against: VGFree for a
// thick volume and AvailableSpace of the thin pool for a thin one. When none of
// the Ready groups has any, the error wraps ErrNoFreeSpace and lists what each
// of them has left.
func GetNodeWithMaxFreeSpace(lvgs []snc.LVMVolumeGroup, storageClassLVGParametersMap map[string]string, lvmType string) (nodeName string, freeSpace resource.Quantity, err error) {
	if len(lvgs) == 0 {
		return "", resource.Quantity{}, errors.New("none of the LVMVolumeGroups of the storage class was found")
	}

	var maxFreeSpace int64
	var notReady, exhausted []string
	for _, lvg := range lvgs {
		if lvg.Status.Phase != snc.PhaseReady {
			notReady = append(notReady, fmt.Sprintf("%s (%s)", lvg.Name, lvgPhase(lvg)))
			continue
		}

		switch lvmType {
		case internal.LVMTypeThick:
			freeSpace = lvg.Status.VGFree
			exhausted = append(exhausted, fmt.Sprintf("%s (VGFree %s)", lvg.Name, freeSpace.String()))
		case internal.LVMTypeThin:
			thinPoolName, ok := storageClassLVGParametersMap[lvg.Name]
			if !ok {
				return "", freeSpace, fmt.Errorf("thin pool name for lvg %s not found in storage class parameters: %+v", lvg.Name, storageClassLVGParametersMap)
			}
			thinPool, tpErr := GetLVMThinPoolStatus(lvg, thinPoolName)
			if tpErr != nil {
				return "", freeSpace, fmt.Errorf("get free space for thin pool %s in lvg %s: %w", thinPoolName, lvg.Name, tpErr)
			}
			freeSpace = thinPool.AvailableSpace
			exhausted = append(exhausted, fmt.Sprintf("%s (thin pool %s: available %s, allocationLimit %s)", lvg.Name, thinPoolName, freeSpace.String(), thinPool.AllocationLimit))
		}

		if freeSpace.Value() > maxFreeSpace {
			nodeName = lvg.Status.Nodes[0].Name
			maxFreeSpace = freeSpace.Value()
		}
	}

	if len(notReady) == len(lvgs) {
		return "", resource.Quantity{}, fmt.Errorf("none of the LVMVolumeGroups of the storage class is Ready: %s", strings.Join(notReady, ", "))
	}

	if nodeName == "" {
		msg := strings.Join(exhausted, ", ")
		if len(notReady) > 0 {
			msg += "; not Ready: " + strings.Join(notReady, ", ")
		}
		return "", resource.Quantity{}, fmt.Errorf("%w: %s", ErrNoFreeSpace, msg)
	}

	return nodeName, *resource.NewQuantity(maxFreeSpace, resource.BinarySI), nil
}

func lvgPhase(lvg snc.LVMVolumeGroup) string {
	if lvg.Status.Phase == "" {
		return "no phase"
	}
	return lvg.Status.Phase
}

func GetLVMVolumeGroup(ctx context.Context, kc client.Client, lvgName string) (*snc.LVMVolumeGroup, error) {
	lvg := &snc.LVMVolumeGroup{}

	if err := kc.Get(
		ctx,
		client.ObjectKey{Name: lvgName, Namespace: ""},
		lvg,
	); err != nil {
		return nil, err
	}

	return lvg, nil
}

func GetLVMVolumeGroupFreeSpace(lvg snc.LVMVolumeGroup) (vgFreeSpace resource.Quantity) {
	vgFreeSpace = lvg.Status.VGSize
	vgFreeSpace.Sub(lvg.Status.AllocatedSize)
	return vgFreeSpace
}

func GetLVMThinPoolFreeSpace(lvg snc.LVMVolumeGroup, thinPoolName string) (thinPoolFreeSpace resource.Quantity, err error) {
	thinPool, err := GetLVMThinPoolStatus(lvg, thinPoolName)
	if err != nil {
		return thinPoolFreeSpace, err
	}

	return thinPool.AvailableSpace, nil
}

// GetLVMThinPoolStatus returns the status the agent reports for a thin pool of
// the LVMVolumeGroup.
func GetLVMThinPoolStatus(lvg snc.LVMVolumeGroup, thinPoolName string) (*snc.LVMVolumeGroupThinPoolStatus, error) {
	for i := range lvg.Status.ThinPools {
		if lvg.Status.ThinPools[i].Name == thinPoolName {
			return &lvg.Status.ThinPools[i], nil
		}
	}

	return nil, fmt.Errorf("thin pool %s not found in the status of LVMVolumeGroup %s", thinPoolName, lvg.Name)
}

func ExpandLVMLogicalVolume(ctx context.Context, kc client.Client, llv *snc.LVMLogicalVolume, newSize string) error {
	llv.Spec.Size = newSize
	return kc.Update(ctx, llv)
}

// LVMVolumeGroupsOfLocalStorageClass returns status.lvmVolumeGroups of the
// LocalStorageClass name in the form of the lvm-volume-groups StorageClass
// parameter, or "" when it lists none.
func LVMVolumeGroupsOfLocalStorageClass(ctx context.Context, kc client.Client, name string) (string, error) {
	lsc := &slv.LocalStorageClass{}
	if err := kc.Get(ctx, client.ObjectKey{Name: name}, lsc); err != nil {
		return "", err
	}
	if lsc.Status == nil || len(lsc.Status.LVMVolumeGroups) == 0 {
		return "", nil
	}
	list := make(LVMVolumeGroups, 0, len(lsc.Status.LVMVolumeGroups))
	for _, g := range lsc.Status.LVMVolumeGroups {
		var lvg VolumeGroup
		lvg.Name = g.Name
		if g.Thin != nil {
			lvg.Thin.PoolName = g.Thin.PoolName
		}
		list = append(list, lvg)
	}
	out, err := yaml.Marshal(list)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func GetStorageClassLVGsAndParameters(
	ctx context.Context,
	kc client.Client,
	log logger.Logger,
	storageClassLVGParametersString string,
) (storageClassLVGs []snc.LVMVolumeGroup, storageClassLVGParametersMap map[string]string, err error) {
	var storageClassLVGParametersList LVMVolumeGroups
	err = yaml.Unmarshal([]byte(storageClassLVGParametersString), &storageClassLVGParametersList)
	if err != nil {
		log.Error("unmarshal yaml lvmVolumeGroup", logger.Err(err))
		return nil, nil, err
	}

	storageClassLVGParametersMap = make(map[string]string, len(storageClassLVGParametersList))
	for _, v := range storageClassLVGParametersList {
		storageClassLVGParametersMap[v.Name] = v.Thin.PoolName
	}
	log.Info("parsed the storage class LVMVolumeGroup parameters", "parameters", fmt.Sprintf("%+v", storageClassLVGParametersMap))

	lvgs, err := GetLVGList(ctx, kc)
	if err != nil {
		return nil, nil, err
	}

	for _, lvg := range lvgs.Items {
		log.Trace("processing an LVMVolumeGroup", "lvg", fmt.Sprintf("%+v", lvg))

		_, ok := storageClassLVGParametersMap[lvg.Name]
		if ok {
			log.Info("matched an LVMVolumeGroup from the storage class", "lvgName", lvg.Name)
			if len(lvg.Status.Nodes) > 0 {
				log.Info("resolved the LVMVolumeGroup node", "nodeName", lvg.Status.Nodes[0].Name)
			}
			storageClassLVGs = append(storageClassLVGs, lvg)
		} else {
			log.Trace("skipping an LVMVolumeGroup that is not in the storage class", "lvgName", lvg.Name)
		}
	}

	return storageClassLVGs, storageClassLVGParametersMap, nil
}

func GetLVGList(ctx context.Context, kc client.Client) (*snc.LVMVolumeGroupList, error) {
	listLvgs := &snc.LVMVolumeGroupList{}
	return listLvgs, kc.List(ctx, listLvgs)
}

func GetLLVSpec(
	log logger.Logger,
	lvName string,
	selectedLVG snc.LVMVolumeGroup,
	storageClassLVGParametersMap map[string]string,
	lvmType string,
	llvSize resource.Quantity,
	contiguous bool,
	source *snc.LVMLogicalVolumeSource,
	volumeCleanup string,
) snc.LVMLogicalVolumeSpec {
	lvmLogicalVolumeSpec := snc.LVMLogicalVolumeSpec{
		ActualLVNameOnTheNode: lvName,
		Type:                  lvmType,
		Size:                  llvSize.String(),
		LVMVolumeGroupName:    selectedLVG.Name,
		Source:                source,
	}

	switch lvmType {
	case internal.LVMTypeThin:
		lvmLogicalVolumeSpec.Thin = &snc.LVMLogicalVolumeThinSpec{
			PoolName: storageClassLVGParametersMap[selectedLVG.Name],
		}
		log.Info("resolved the thin pool", "thinPoolName", lvmLogicalVolumeSpec.Thin.PoolName)
	case internal.LVMTypeThick:
		if contiguous {
			lvmLogicalVolumeSpec.Thick = &snc.LVMLogicalVolumeThickSpec{
				Contiguous: &contiguous,
			}
		}

		log.Info("resolved thick contiguous", "contiguous", contiguous)
	}

	if volumeCleanup != "" {
		lvmLogicalVolumeSpec.VolumeCleanup = &volumeCleanup
	}

	log.Info("resolved volume cleanup", "volumeCleanup", volumeCleanup)

	return lvmLogicalVolumeSpec
}

// SelectLVG returns the LVMVolumeGroup of the storage class on the node. It
// refuses one that is not Ready: with WaitForFirstConsumer the scheduler
// extender keeps such groups out of placement, but it is registered with
// failurePolicy Ignore, so a node can still be chosen without it.
func SelectLVG(storageClassLVGs []snc.LVMVolumeGroup, nodeName string) (*snc.LVMVolumeGroup, error) {
	for i := 0; i < len(storageClassLVGs); i++ {
		if len(storageClassLVGs[i].Status.Nodes) == 0 {
			continue
		}
		if storageClassLVGs[i].Status.Nodes[0].Name == nodeName {
			if storageClassLVGs[i].Status.Phase != snc.PhaseReady {
				return nil, fmt.Errorf("[SelectLVG] LVMVolumeGroup %s on node %s is not Ready (%s)", storageClassLVGs[i].Name, nodeName, lvgPhase(storageClassLVGs[i]))
			}
			return &storageClassLVGs[i], nil
		}
	}
	return nil, fmt.Errorf("[SelectLVG] no LVMVolumeGroup found for node %s", nodeName)
}

func SelectLVGByName(storageClassLVGs []snc.LVMVolumeGroup, name string) (*snc.LVMVolumeGroup, error) {
	for i := 0; i < len(storageClassLVGs); i++ {
		if storageClassLVGs[i].Name == name {
			return &storageClassLVGs[i], nil
		}
	}
	return nil, fmt.Errorf("[SelectLVG] no LVMVolumeGroup found with name %s", name)
}

func SelectLVGByActualNameOnTheNode(storageClassLVGs []snc.LVMVolumeGroup, nodeName string, actualNameOnTheNode string) (*snc.LVMVolumeGroup, error) {
	for i := 0; i < len(storageClassLVGs); i++ {
		if storageClassLVGs[i].Spec.Local.NodeName == nodeName &&
			storageClassLVGs[i].Spec.ActualVGNameOnTheNode == actualNameOnTheNode {
			return &storageClassLVGs[i], nil
		}
	}
	return nil, fmt.Errorf("[SelectLVG] no LVMVolumeGroup found with actualNameOnTheNode %s on node %s", actualNameOnTheNode, nodeName)
}

func removeLLVFinalizerIfExist(ctx context.Context, kc client.Client, log logger.Logger, llv *snc.LVMLogicalVolume, finalizer string) (bool, error) {
	for attempt := 0; attempt < KubernetesAPIRequestLimit; attempt++ {
		removed := false
		for i, val := range llv.Finalizers {
			if val == finalizer {
				llv.Finalizers = slices.Delete(llv.Finalizers, i, i+1)
				removed = true
				break
			}
		}

		if !removed {
			return false, nil
		}

		log.Trace("removing the finalizer from the LVMLogicalVolume", "finalizer", finalizer, "llvName", llv.Name)
		err := kc.Update(ctx, llv)
		if err == nil {
			return true, nil
		}

		if !kerrors.IsConflict(err) {
			return false, fmt.Errorf("[removeLLVFinalizerIfExist] error updating LVMLogicalVolume %s: %w", llv.Name, err)
		}

		if attempt < KubernetesAPIRequestLimit-1 {
			log.Trace("conflict while updating the LVMLogicalVolume, retrying", "llvName", llv.Name)
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			default:
				time.Sleep(KubernetesAPIRequestTimeout * time.Second)
				freshLLV, getErr := GetLVMLogicalVolume(ctx, kc, llv.Name, "")
				if getErr != nil {
					return false, fmt.Errorf("[removeLLVFinalizerIfExist] error getting LVMLogicalVolume %s after update conflict: %w", llv.Name, getErr)
				}
				// Update the llv struct with fresh data (without changing pointers because we need the new resource version outside of this function)
				*llv = *freshLLV
			}
		}
	}

	return false, fmt.Errorf("after %d attempts of removing finalizer %s from LVMLogicalVolume %s, last error: %w", KubernetesAPIRequestLimit, finalizer, llv.Name, nil)
}

func IsContiguous(request *csi.CreateVolumeRequest, lvmType string) bool {
	if lvmType == internal.LVMTypeThin {
		return false
	}

	val, exist := request.Parameters[internal.LVMVThickContiguousParamKey]
	if exist {
		return val == "true"
	}

	return false
}
