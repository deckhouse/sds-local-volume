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

package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/deckhouse/sds-common-lib/logger"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/internal"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/pkg/utils"
	"github.com/deckhouse/sds-local-volume/lib/go/common/pkg/feature"
	"github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

const (
	sourceVolumeKindSnapshot = "LVMLogicalVolumeSnapshot"
	sourceVolumeKindVolume   = "LVMLogicalVolume"
	LVMVolumeCleanupParamKey = "local.csi.storage.deckhouse.io/lvm-volume-cleanup"
)

// alignToLVGExtentOrStatusErr rounds size up to the extent boundary of the given
// LVG. The node always provisions whole extents, so every size that ends up in
// LVMLogicalVolume.Spec.Size or in a response capacity has to go through this
// first, otherwise it drifts from the LV that actually exists.
//
// The returned error is already a gRPC status and is meant to be handed straight
// back to the caller of the RPC.
func alignToLVGExtentOrStatusErr(log logger.Logger, size resource.Quantity, lvg *v1alpha1.LVMVolumeGroup) (resource.Quantity, error) {
	aligned, err := utils.AlignSizeToExtent(size, utils.SafeExtentSize(lvg.Status.ExtentSize))
	if err != nil {
		log.Error("unable to align the size to the LVM extent", logger.Err(err), slog.String("size", size.String()))
		return resource.Quantity{}, status.Errorf(codes.Internal, "error aligning size to extent: %s", err.Error())
	}

	return aligned, nil
}

// checkFreeSpace rejects with ResourceExhausted an extent-aligned request that
// does not fit into the LVMVolumeGroup picked by Immediate binding.
//
// It repeats the check the agent makes before lvcreate: the aligned size against
// VGFree for a thick volume and against AvailableSpace of the thin pool for a
// thin one. Overprovisioning is already in AvailableSpace, which is the pool
// size times allocationLimit minus what the pool has handed out, so a thin
// request bigger than it is refused by the agent as well. Without the check here
// every provisioner retry created an LVMLogicalVolume, waited for the agent to
// fail it and deleted it again.
//
// With WaitForFirstConsumer the node is chosen by the scheduler, which has
// already accounted for the space, so nothing is checked.
//
// The check is deliberately performed on the aligned size: a request that fits
// only before rounding would pass here and then fail on the node with a far less
// obvious "not enough space", after CreateVolume had already blocked waiting for
// the LV.
func checkFreeSpace(bindingMode, lvmType string, alignedSize resource.Quantity, lvg *v1alpha1.LVMVolumeGroup, thinPoolName string) error {
	if bindingMode != internal.BindingModeI {
		return nil
	}

	switch lvmType {
	case internal.LVMTypeThick:
		if alignedSize.Value() > lvg.Status.VGFree.Value() {
			return status.Errorf(codes.ResourceExhausted, "requested size %s is greater than the free space of the volume group: %s",
				alignedSize.String(), lvg.Status.VGFree.String())
		}
	case internal.LVMTypeThin:
		thinPool, err := utils.GetLVMThinPoolStatus(*lvg, thinPoolName)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		if alignedSize.Value() > thinPool.AvailableSpace.Value() {
			return status.Errorf(codes.ResourceExhausted, "requested size %s is greater than the available space of thin pool %s: %s (pool size %s with allocationLimit %s, %s already allocated)",
				alignedSize.String(), thinPoolName, thinPool.AvailableSpace.String(), thinPool.ActualSize.String(), thinPool.AllocationLimit, thinPool.AllocatedSize.String())
		}
	}

	return nil
}

// errOnLVG names the LVMVolumeGroup and its node in an error of a volume
// operation. The error text ends up in the PVC event, and without the node it is
// not clear where to look for the agent log. The error is wrapped, so a gRPC
// status or a context error inside keeps its code.
func errOnLVG(lvg *v1alpha1.LVMVolumeGroup, err error) error {
	return fmt.Errorf("LVMVolumeGroup %s on node %s: %w", lvg.Name, lvg.Spec.Local.NodeName, err)
}

// resolveCapacityBytes returns the capacity to report for a created or resized
// volume: the size that actually exists on the node rather than the size that
// was asked for.
//
// The node provisions whole extents, and on the content-source paths the size
// may have been derived from a source whose Spec.Size predates extent alignment,
// so the requested value is not what the caller ends up with.
//
// llv is expected to carry a status — WaitForStatusUpdate only returns once it
// does — but the fallback keeps a nil status from turning into a panic inside a
// gRPC handler. The second return value reports whether the status was present,
// so callers can log the anomaly.
func resolveCapacityBytes(llv *v1alpha1.LVMLogicalVolume, fallback resource.Quantity) (int64, bool) {
	if llv != nil && llv.Status != nil {
		return llv.Status.ActualSize.Value(), true
	}

	return fallback.Value(), false
}

func (d *Driver) CreateVolume(ctx context.Context, request *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	traceID := uuid.New().String()

	// Named + With replace the "[CreateVolume][traceID:...][volumeID:...]" prefix
	// that used to be interpolated into every message of this RPC.
	log := d.log.Named("CreateVolume").With("traceID", traceID)

	log.Trace("start", "request", request.String())

	if request.Parameters[internal.TypeKey] != internal.Lvm {
		return nil, status.Error(codes.InvalidArgument, "Unsupported Storage Class type")
	}

	if len(request.Name) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume Name cannot be empty")
	}
	volumeID := request.Name
	if request.VolumeCapabilities == nil {
		return nil, status.Error(codes.InvalidArgument, "Volume Capability cannot de empty")
	}
	if err := validateVolumeCapabilities(request.VolumeCapabilities); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// volumeID is only known once the request has been validated, so it joins the
	// logger here rather than above.
	log = log.With("volumeID", volumeID)

	BindingMode := request.Parameters[internal.BindingModeKey]
	log.Info("storage class binding mode", "bindingMode", BindingMode)

	LvmType := request.Parameters[internal.LvmTypeKey]
	log.Info("storage class LVM type", "lvmType", LvmType)

	// A call that timed out leaves its volume behind, and the free space and the
	// groups of the class change by the next one, so a repeated CreateVolume must
	// answer with where the volume is, not with where a new one would go now.
	if resp, done, err := d.existingVolume(ctx, log, request); done {
		return resp, err
	}

	lvgsParam := request.Parameters[internal.LVMVolumeGroupKey]
	if className := request.Parameters[slv.StorageClassLocalStorageClassParameter]; className != "" {
		// A StorageClass of a class with fileDevices names the class: its
		// groups change as nodes come and go, and are in the class status.
		var err error
		lvgsParam, err = utils.LVMVolumeGroupsOfLocalStorageClass(ctx, d.cl, className)
		if err != nil {
			log.Error("unable to read the LVMVolumeGroups of the LocalStorageClass", logger.Err(err), slog.String("localStorageClass", className))
			return nil, status.Errorf(codes.Unavailable, "unable to read the LVMVolumeGroups of the LocalStorageClass %s: %v", className, err)
		}
		if lvgsParam == "" {
			log.Warn("the LocalStorageClass has no Ready LVMVolumeGroups yet", slog.String("localStorageClass", className))
			return nil, status.Errorf(codes.Unavailable, "the LocalStorageClass %s has no Ready LVMVolumeGroups yet", className)
		}
	}

	if len(lvgsParam) == 0 {
		err := errors.New("no LVMVolumeGroups specified in a storage class's parameters")
		log.Error("no LVMVolumeGroups were found for the request", logger.Err(err), slog.String("request", request.String()))
		return nil, status.Errorf(codes.InvalidArgument, "no LVMVolumeGroups specified in a storage class's parameters")
	}

	storageClassLVGs, storageClassLVGParametersMap, err := utils.GetStorageClassLVGsAndParameters(ctx, d.cl, log, lvgsParam)
	if err != nil {
		log.Error("unable to get the storage class LVMVolumeGroups", logger.Err(err))
		return nil, status.Errorf(codes.Internal, "error during GetStorageClassLVGs")
	}

	usableLVGs, outsideLVGs, outsideSpec := splitByThinPoolSpec(storageClassLVGs, storageClassLVGParametersMap, LvmType)

	contiguous := utils.IsContiguous(request, LvmType)
	log.Info("resolved contiguous", "contiguous", contiguous)

	// TODO: Consider refactoring the naming strategy for llvName and lvName.
	// Currently, we use the same name for llvName (the name of the LVMLogicalVolume resource in Kubernetes)
	// and lvName (the name of the LV in LVM on the node) because the PV name is unique within the cluster,
	// preventing name collisions. This approach simplifies matching between nodes and Kubernetes by maintaining
	// the same name in both contexts. Future consideration should be given to optimizing this logic to enhance
	// code readability and maintainability.
	llvName := volumeID
	lvName := volumeID
	log.Info("resolved LVMLogicalVolume name", "llvName", llvName)

	llvSize := resource.NewQuantity(request.CapacityRange.GetRequiredBytes(), resource.BinarySI)
	log.Info("resolved LVMLogicalVolume size", "llvSize", llvSize.String())

	var selectedLVG *v1alpha1.LVMVolumeGroup
	var preferredNode string
	var sourceVolume *v1alpha1.LVMLogicalVolumeSource
	var sourcePool string

	if request.VolumeContentSource != nil {
		// The node clones and restores with `lvcreate -s`, which exists for thin
		// volumes only. A Thick LVMLogicalVolume carrying a Source is created by the
		// agent as an empty LV and the source is silently ignored, so the user would
		// end up with a Bound PVC holding no data. Reject the combination here to
		// turn that into a synchronous error.
		if LvmType != internal.LVMTypeThin {
			err := fmt.Errorf("volume content source is supported for %s volumes only, got %s", internal.LVMTypeThin, LvmType)
			log.Error("unsupported LVM type for a volume with a content source", logger.Err(err), slog.String("lvmType", LvmType))
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}

		sourceVolume = &v1alpha1.LVMLogicalVolumeSource{}
		switch s := request.VolumeContentSource.Type.(type) {
		case *csi.VolumeContentSource_Snapshot:
			sourceVolume.Kind = sourceVolumeKindSnapshot
			sourceVolume.Name = s.Snapshot.SnapshotId

			sourceVol, err := d.getSnapshotForRestore(ctx, sourceVolume.Name)
			if err != nil {
				log.Error("unable to get the source LVMLogicalVolumeSnapshot", logger.Err(err), slog.String("sourceName", sourceVolume.Name))
				return nil, status.Errorf(codes.NotFound, "error getting LVMLogicalVolumeSnapshot %s: %s", sourceVolume.Name, err.Error())
			}

			if sourceVol.Status == nil || sourceVol.Status.Phase != internal.LLVSStatusCreated {
				log.Error("the source LVMLogicalVolumeSnapshot is not in the Created phase", slog.String("sourceName", sourceVolume.Name))
				return nil, status.Errorf(codes.FailedPrecondition, "LVMLogicalVolumeSnapshot %s is not in Created phase", sourceVolume.Name)
			}

			selectedLVG, err = utils.SelectLVGByActualNameOnTheNode(storageClassLVGs, sourceVol.Status.NodeName, sourceVol.Status.ActualVGNameOnTheNode)
			if err != nil {
				log.Error("the source LVMVolumeGroup is not among the storage class LVMVolumeGroups", logger.Err(err), slog.String("vgName", sourceVol.Status.ActualVGNameOnTheNode), slog.String("nodeName", sourceVol.Status.NodeName))
				return nil, status.Errorf(codes.FailedPrecondition, "error getting LVMVolumeGroup %s: %s", sourceVol.Status.ActualVGNameOnTheNode, err.Error())
			}

			if _, ok := storageClassLVGParametersMap[selectedLVG.Name]; !ok {
				log.Error("the volume must use the same storage class as its source", slog.String("lvgName", selectedLVG.Name))
				return nil, status.Errorf(codes.InvalidArgument, "should use the same storage class as source")
			}

			if llvSize.Value() == 0 {
				*llvSize = sourceVol.Status.Size
			} else {
				alignedLlvSize, alignErr := alignToLVGExtentOrStatusErr(log, *llvSize, selectedLVG)
				if alignErr != nil {
					return nil, alignErr
				}
				*llvSize = alignedLlvSize
				if llvSize.Value() < sourceVol.Status.Size.Value() {
					return nil, status.Error(codes.OutOfRange, "requested size is smaller than the size of the source")
				}
			}

			sourcePool, err = d.thinPoolOfSnapshot(ctx, log, sourceVol)
			if err != nil {
				return nil, err
			}
			preferredNode = sourceVol.Status.NodeName
		case *csi.VolumeContentSource_Volume:
			sourceVolume.Kind = sourceVolumeKindVolume
			sourceVolume.Name = s.Volume.VolumeId

			sourceVol, err := utils.GetLVMLogicalVolume(ctx, d.cl, sourceVolume.Name, "")
			if err != nil {
				log.Error("unable to get the source LVMLogicalVolume", logger.Err(err), slog.String("sourceName", sourceVolume.Name))
				return nil, status.Errorf(codes.NotFound, "error getting LVMLogicalVolume %s: %s", sourceVolume.Name, err.Error())
			}

			if sourceVol.Spec.Type != internal.LVMTypeThin {
				return nil, status.Errorf(codes.InvalidArgument, "Source LVMLogicalVolume '%s' is not of 'Thin' type", sourceVol.Name)
			}

			sourceSizeQty, err := resource.ParseQuantity(sourceVol.Spec.Size)
			if err != nil {
				log.Error("unable to parse the source volume size", logger.Err(err), slog.String("size", sourceVol.Spec.Size))
				return nil, status.Errorf(codes.Internal, "error parsing quantity: %v", err)
			}

			selectedLVG, err = utils.SelectLVGByName(storageClassLVGs, sourceVol.Spec.LVMVolumeGroupName)
			if err != nil {
				log.Error("unable to select the LVMVolumeGroup by name", logger.Err(err), slog.String("lvgName", sourceVol.Spec.LVMVolumeGroupName))
				return nil, status.Errorf(codes.Internal, "error getting LVMVolumeGroup %s: %s", sourceVol.Spec.LVMVolumeGroupName, err.Error())
			}

			if _, ok := storageClassLVGParametersMap[selectedLVG.Name]; !ok {
				log.Error("the volume must use the same storage class as its source", slog.String("lvgName", selectedLVG.Name))
				return nil, status.Errorf(codes.InvalidArgument, "should use the same storage class as source")
			}

			if llvSize.Value() == 0 {
				*llvSize = sourceSizeQty
			} else {
				alignedLlvSize, alignErr := alignToLVGExtentOrStatusErr(log, *llvSize, selectedLVG)
				if alignErr != nil {
					return nil, alignErr
				}
				*llvSize = alignedLlvSize
				if llvSize.Value() < sourceSizeQty.Value() {
					return nil, status.Error(codes.OutOfRange, "requested size is smaller than the size of the source")
				}
			}

			if sourceVol.Spec.Thin != nil {
				sourcePool = sourceVol.Spec.Thin.PoolName
			}
			preferredNode = selectedLVG.Spec.Local.NodeName
		default:
			log.Error("unsupported volume content source", slog.String("type", fmt.Sprintf("%T", s)))
			return nil, status.Errorf(codes.InvalidArgument, "unsupported volume content source type %T", s)
		}
	} else {
		switch BindingMode {
		case internal.BindingModeI:
			log.Info("immediate binding, selecting a node", "bindingMode", internal.BindingModeI)
			if len(usableLVGs) == 0 && len(outsideSpec) > 0 {
				return d.refuseThinPools(ctx, log, request, false, outsideSpec...)
			}
			selectedNodeName, freeSpace, err := utils.GetNodeWithMaxFreeSpace(usableLVGs, storageClassLVGParametersMap, LvmType)
			if err != nil {
				if len(outsideSpec) > 0 {
					err = fmt.Errorf("%w; not used: %s", err, slv.ThinPoolsOutsideSpecMessage(outsideSpec))
				}
				log.Error("unable to select the node with the most free space", logger.Err(err))
				if errors.Is(err, utils.ErrNoFreeSpace) {
					return nil, status.Error(codes.ResourceExhausted, err.Error())
				}
				return nil, status.Errorf(codes.Internal, "error selecting the node with max free space: %s", err.Error())
			}

			preferredNode = selectedNodeName
			log.Info("selected a node", "nodeName", selectedNodeName, "freeSpace", freeSpace.String())
		case internal.BindingModeWFFC:
			log.Info("late binding, taking the preferred node from the request", "bindingMode", internal.BindingModeWFFC)
			if len(request.AccessibilityRequirements.Preferred) != 0 {
				t := request.AccessibilityRequirements.Preferred[0].Segments
				preferredNode = t[internal.TopologyKey]
			}
		}

		log.Trace("selecting an LVMVolumeGroup", "preferredNode", preferredNode)
		// Of several groups on the node, one a volume can be created in goes first.
		selectedLVG, err = utils.SelectLVG(slices.Concat(usableLVGs, outsideLVGs), preferredNode)
		log.Info("selected an LVMVolumeGroup", "lvg", fmt.Sprintf("%+v", selectedLVG))
		if err != nil {
			log.Error("unable to select an LVMVolumeGroup", logger.Err(err), slog.String("preferredNode", preferredNode))
			return nil, status.Errorf(codes.Internal, "error during SelectLVG: %v", err)
		}

		// Align the requested size to the LVM extent boundary so that Spec.Size and
		// the reported capacity match the size the node actually provisions. The
		// snapshot/volume content-source branches above already align; without this
		// the plain path stores an unaligned size (e.g. 35Mi) that drifts from the
		// extent-rounded LV on the node.
		alignedLlvSize, alignErr := alignToLVGExtentOrStatusErr(log, *llvSize, selectedLVG)
		if alignErr != nil {
			return nil, alignErr
		}
		*llvSize = alignedLlvSize

		// Checked only now, on the aligned size: the node provisions whole extents
		// and it is the aligned size that has to fit.
		if fitErr := checkFreeSpace(BindingMode, LvmType, *llvSize, selectedLVG, storageClassLVGParametersMap[selectedLVG.Name]); fitErr != nil {
			log.Error("the volume does not fit into the LVMVolumeGroup", logger.Err(fitErr), slog.String("alignedSize", llvSize.String()))
			return nil, errOnLVG(selectedLVG, fitErr)
		}
	}

	log = log.With("lvg", selectedLVG.Name, "node", selectedLVG.Spec.Local.NodeName)

	if sourceVolume != nil {
		requestedPool := storageClassLVGParametersMap[selectedLVG.Name]
		if sourcePool == "" {
			sourcePool = requestedPool
		}
		if sourceVolume.Kind == sourceVolumeKindSnapshot && sourcePool != requestedPool {
			return d.refuseSnapshotPoolMismatch(ctx, log, request, selectedLVG, sourceVolume.Name, sourcePool, requestedPool)
		}
		if !thinPoolInSpec(selectedLVG, sourcePool) {
			return d.refuseSourceThinPool(ctx, log, request, sourceVolume, selectedLVG.Name+"/"+sourcePool)
		}
	}
	if slices.Contains(outsideSpec, thinPoolRef(selectedLVG.Name, storageClassLVGParametersMap)) {
		// The scheduler extender of an older sds-node-configurator does not know
		// about the rule. When the class has other groups, the code makes
		// external-provisioner give the choice of the node back to the scheduler.
		// The data of a source cannot be used on another node.
		elsewhere := sourceVolume == nil && len(usableLVGs) > 0
		return d.refuseThinPools(ctx, log, request, elsewhere, thinPoolRef(selectedLVG.Name, storageClassLVGParametersMap))
	}

	volumeCleanup := request.Parameters[LVMVolumeCleanupParamKey]
	if !feature.VolumeCleanupEnabled() && volumeCleanup != "" {
		return nil, errors.New("volume cleanup is not supported in your edition")
	}

	llvSpec := utils.GetLLVSpec(
		log,
		lvName,
		*selectedLVG,
		storageClassLVGParametersMap,
		LvmType,
		*llvSize,
		contiguous,
		sourceVolume,
		volumeCleanup,
	)

	log.Info("built the LVMLogicalVolume spec", "spec", fmt.Sprintf("%+v", llvSpec))

	log.Trace("creating the LVMLogicalVolume")
	_, err = utils.CreateLVMLogicalVolume(ctx, d.cl, log, llvName, llvSpec)
	if err != nil {
		if kerrors.IsAlreadyExists(err) {
			log.Info("the LVMLogicalVolume already exists, skipping creation", "llvName", llvName)
			// A concurrent call for the same volume may have placed it elsewhere:
			// answer from where it is.
			if resp, done, err := d.existingVolume(ctx, log, request); done {
				return resp, err
			}
		} else {
			log.Error("unable to create the LVMLogicalVolume", logger.Err(err), slog.String("llvName", llvName))
			return nil, errOnLVG(selectedLVG, err)
		}
	}
	log.Trace("created the LVMLogicalVolume")

	log.Trace("waiting for the LVMLogicalVolume status")

	createdLLV, err := d.waitForVolume(ctx, log, request.Name, *llvSize, selectedLVG, volumeCleanup)
	if err != nil {
		return nil, err
	}

	capacityBytes, fromStatus := resolveCapacityBytes(createdLLV, *llvSize)
	if !fromStatus {
		log.Warn("the LVMLogicalVolume has no status after a successful wait, reporting the aligned requested size", "llvName", request.Name, "alignedSize", llvSize.String())
	}

	volumeCtx := make(map[string]string, len(request.Parameters))
	for k, v := range request.Parameters {
		volumeCtx[k] = v
	}

	volumeCtx[internal.SubPath] = request.Name
	volumeCtx[internal.VGNameKey] = selectedLVG.Spec.ActualVGNameOnTheNode
	if llvSpec.Type == internal.LVMTypeThin {
		volumeCtx[internal.ThinPoolNameKey] = llvSpec.Thin.PoolName
	} else {
		volumeCtx[internal.ThinPoolNameKey] = ""
	}

	log.Info("volume created successfully", "volumeContext", fmt.Sprintf("%+v", volumeCtx))

	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			CapacityBytes: capacityBytes,
			VolumeId:      request.Name,
			VolumeContext: volumeCtx,
			ContentSource: request.VolumeContentSource,
			AccessibleTopology: []*csi.Topology{
				{Segments: map[string]string{
					internal.TopologyKey: preferredNode,
				}},
			},
		},
	}, nil
}

// rollbackTimeout bounds the deletion of what a failed call created. The context
// of the call may be about to expire, so the deletion does not depend on it.
const rollbackTimeout = 10 * time.Second

// waitForVolume waits for the node to create the volume and deletes it only when
// the node reports that it failed to create it (see utils.ErrLLVFailed). A wait that ended for any other reason leaves the
// volume in place and returns a code external-provisioner treats as "still in
// progress": it repeats the call even if the PVC is gone, and existingVolume
// picks the volume up. Deleting it instead would start a slow volume over on
// every attempt.
func (d *Driver) waitForVolume(ctx context.Context, log logger.Logger, name string, size resource.Quantity, lvg *v1alpha1.LVMVolumeGroup, volumeCleanup string) (*v1alpha1.LVMLogicalVolume, error) {
	llv, attempts, err := utils.WaitForStatusUpdate(ctx, d.cl, log, name, "", size, utils.SafeExtentSize(lvg.Status.ExtentSize))
	if err == nil {
		log.Trace("the LVMLogicalVolume became ready", "attempts", attempts)
		return llv, nil
	}

	if !errors.Is(err, utils.ErrLLVFailed) {
		log.Warn("the LVMLogicalVolume is not ready yet, leaving it for the next call", logger.Err(err), slog.String("llvName", name))
		return nil, errOnLVG(lvg, waitInterrupted(ctx, err))
	}

	log.Error("the node failed to create the LVMLogicalVolume, deleting it", logger.Err(err), slog.String("llvName", name))
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	if deleteErr := utils.RollbackLVMLogicalVolume(rollbackCtx, d.cl, log, name, volumeCleanup); deleteErr != nil {
		log.Error("unable to delete the failed LVMLogicalVolume", logger.Err(deleteErr), slog.String("llvName", name))
		return nil, errOnLVG(lvg, rollbackPending(err, deleteErr))
	}
	return nil, errOnLVG(lvg, err)
}

// rollbackPending reports a failure whose rollback failed too. Its code makes the
// sidecars repeat the call, and the next one deletes what is left; a final code
// would let them forget it.
func rollbackPending(err, deleteErr error) error {
	return status.Errorf(codes.Unavailable, "%v; unable to delete it: %v", err, deleteErr)
}

// waitInterrupted gives err, which ended a wait before the node reported
// anything final, a code that makes the sidecars repeat the call.
func waitInterrupted(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return status.Error(status.FromContextError(ctxErr).Code(), err.Error())
	}
	return status.Error(codes.Unavailable, err.Error())
}

// existingVolume answers a repeated CreateVolume whose LVMLogicalVolume an
// earlier call created: from that volume, its LVMVolumeGroup and its node.
// done is false when there is no such volume yet.
func (d *Driver) existingVolume(ctx context.Context, log logger.Logger, request *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, bool, error) {
	llv, err := utils.GetLVMLogicalVolume(ctx, d.cl, request.Name, "")
	if kerrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, true, status.Errorf(codes.Unavailable, "unable to get the LVMLogicalVolume %s: %v", request.Name, err)
	}
	if llv.DeletionTimestamp != nil {
		// A rollback interrupted between the deletion and the finalizer.
		if utils.NeverCreated(llv) {
			if err := utils.RollbackLVMLogicalVolume(ctx, d.cl, log, request.Name, request.Parameters[LVMVolumeCleanupParamKey]); err != nil {
				log.Error("unable to finish the deletion of the failed LVMLogicalVolume", logger.Err(err), slog.String("llvName", request.Name))
			}
		}
		return nil, true, status.Errorf(codes.Unavailable, "the LVMLogicalVolume %s of an earlier attempt is being deleted", request.Name)
	}
	lvg, err := utils.GetLVMVolumeGroup(ctx, d.cl, llv.Spec.LVMVolumeGroupName)
	if err != nil {
		return nil, true, status.Errorf(codes.Unavailable, "unable to get the LVMVolumeGroup %s of the LVMLogicalVolume %s: %v", llv.Spec.LVMVolumeGroupName, request.Name, err)
	}
	size, err := resource.ParseQuantity(llv.Spec.Size)
	if err != nil {
		return nil, true, status.Errorf(codes.Internal, "the size %q of the LVMLogicalVolume %s: %v", llv.Spec.Size, request.Name, err)
	}
	if err := sameVolumeRequest(request, llv, size, lvg); err != nil {
		return nil, true, status.Errorf(codes.AlreadyExists, "the volume %s exists and does not match the request: %v", request.Name, err)
	}
	log.Info("the LVMLogicalVolume exists from an earlier call, answering from it", "lvg", lvg.Name, "node", lvg.Spec.Local.NodeName)

	created, err := d.waitForVolume(ctx, log, request.Name, size, lvg, request.Parameters[LVMVolumeCleanupParamKey])
	if err != nil {
		return nil, true, err
	}
	capacityBytes, _ := resolveCapacityBytes(created, size)

	volumeCtx := make(map[string]string, len(request.Parameters)+3)
	for k, v := range request.Parameters {
		volumeCtx[k] = v
	}
	volumeCtx[internal.SubPath] = request.Name
	volumeCtx[internal.VGNameKey] = lvg.Spec.ActualVGNameOnTheNode
	volumeCtx[internal.ThinPoolNameKey] = ""
	if llv.Spec.Thin != nil {
		volumeCtx[internal.ThinPoolNameKey] = llv.Spec.Thin.PoolName
	}
	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			CapacityBytes: capacityBytes,
			VolumeId:      request.Name,
			VolumeContext: volumeCtx,
			ContentSource: request.VolumeContentSource,
			AccessibleTopology: []*csi.Topology{
				{Segments: map[string]string{internal.TopologyKey: lvg.Spec.Local.NodeName}},
			},
		},
	}, true, nil
}

// sameVolumeRequest checks that the existing volume llv of size satisfies
// request: a CreateVolume for an existing name succeeds only for a compatible
// request.
func sameVolumeRequest(request *csi.CreateVolumeRequest, llv *v1alpha1.LVMLogicalVolume, size resource.Quantity, lvg *v1alpha1.LVMVolumeGroup) error {
	node := lvg.Spec.Local.NodeName
	// The volume has to be where the request allows; where it prefers does not
	// matter.
	if requisite := request.GetAccessibilityRequirements().GetRequisite(); len(requisite) > 0 {
		allowed := false
		for _, top := range requisite {
			if top.GetSegments()[internal.TopologyKey] == node {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("it is on the node %s, which the request does not allow", node)
		}
	}
	if r := request.GetCapacityRange(); r != nil {
		if req := r.GetRequiredBytes(); req > 0 && size.Value() < req {
			return fmt.Errorf("it is %s, %d bytes are required", size.String(), req)
		}
		if lim := r.GetLimitBytes(); lim > 0 {
			// The first call does not check the limit after rounding the required
			// size up to whole extents. A repeat accepts what that call created,
			// otherwise a PVC whose first call timed out would never bind.
			created, err := utils.AlignSizeToExtent(*resource.NewQuantity(r.GetRequiredBytes(), resource.BinarySI), utils.SafeExtentSize(lvg.Status.ExtentSize))
			if err != nil {
				return err
			}
			if size.Value() > lim && size.Cmp(created) != 0 {
				return fmt.Errorf("it is %s, at most %d bytes are allowed", size.String(), lim)
			}
		}
	}
	var wantKind, wantName string
	if src := request.GetVolumeContentSource(); src != nil {
		switch s := src.Type.(type) {
		case *csi.VolumeContentSource_Snapshot:
			wantKind, wantName = sourceVolumeKindSnapshot, s.Snapshot.GetSnapshotId()
		case *csi.VolumeContentSource_Volume:
			wantKind, wantName = sourceVolumeKindVolume, s.Volume.GetVolumeId()
		}
	}
	var haveKind, haveName string
	if llv.Spec.Source != nil {
		haveKind, haveName = llv.Spec.Source.Kind, llv.Spec.Source.Name
	}
	if haveKind != wantKind || haveName != wantName {
		return fmt.Errorf("it was created from %q %q, the request is for %q %q", haveKind, haveName, wantKind, wantName)
	}
	return nil
}

func (d *Driver) DeleteVolume(ctx context.Context, request *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	traceID := uuid.New().String()
	log := d.log.Named("DeleteVolume").With("traceID", traceID, "volumeID", request.VolumeId)

	log.Info("start")
	if len(request.VolumeId) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID cannot be empty")
	}

	volumeCleanup := func() string {
		localStorageClass, err := utils.GetLSCBeforeLLVDelete(ctx, d.cl, log, request.VolumeId)
		if err == nil && localStorageClass != nil && localStorageClass.Spec.LVM != nil {
			return localStorageClass.Spec.LVM.VolumeCleanup
		}
		return ""
	}()

	if volumeCleanup != "" && !feature.VolumeCleanupEnabled() {
		return nil, status.Error(codes.FailedPrecondition, "volumeCleanup is not supported in your edition")
	}

	err := utils.DeleteLVMLogicalVolume(ctx, d.cl, log, request.VolumeId, volumeCleanup)
	if kerrors.IsNotFound(err) {
		log.Info("the LVMLogicalVolume does not exist, nothing to delete")
		return &csi.DeleteVolumeResponse{}, nil
	}
	if err != nil {
		log.Error("unable to delete the LVMLogicalVolume", logger.Err(err))
		return nil, deleteAPIError(err)
	}

	llv, err := utils.GetLVMLogicalVolume(ctx, d.cl, request.VolumeId, "")
	if kerrors.IsNotFound(err) {
		log.Info("volume deleted successfully")
		return &csi.DeleteVolumeResponse{}, nil
	}
	if err != nil {
		log.Error("unable to check that the LVMLogicalVolume is gone", logger.Err(err))
		return nil, deleteAPIError(err)
	}

	var phase, reason string
	if llv.Status != nil {
		phase, reason = llv.Status.Phase, llv.Status.Reason
	}
	msg := deletionPendingMessage("LVMLogicalVolume", llv.Name, phase, reason, llv.Finalizers)
	log.Info("the LVMLogicalVolume is still being deleted", "reason", msg)
	return nil, status.Error(codes.Aborted, msg)
}

func (d *Driver) ControllerPublishVolume(_ context.Context, request *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	d.log.Named("ControllerPublishVolume").Info("called")
	return &csi.ControllerPublishVolumeResponse{
		PublishContext: map[string]string{
			d.publishInfoVolumeName: request.VolumeId,
		},
	}, nil
}

func (d *Driver) ControllerUnpublishVolume(_ context.Context, _ *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	d.log.Named("ControllerUnpublishVolume").Info("called")
	// todo called Immediate
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

func (d *Driver) ValidateVolumeCapabilities(ctx context.Context, request *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	log := d.log.Named("ValidateVolumeCapabilities").With("volumeID", request.GetVolumeId())
	log.Info("called")

	volumeID := request.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume id cannot be empty")
	}

	if _, err := utils.GetLVMLogicalVolume(ctx, d.cl, volumeID, ""); err != nil {
		if kerrors.IsNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "volume %s not found", volumeID)
		}
		log.Error("unable to get the LVMLogicalVolume", logger.Err(err))
		return nil, status.Errorf(codes.Internal, "error getting LVMLogicalVolume: %s", err.Error())
	}

	if err := validateVolumeCapabilities(request.GetVolumeCapabilities()); err != nil {
		return &csi.ValidateVolumeCapabilitiesResponse{Message: err.Error()}, nil
	}

	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeContext:      request.GetVolumeContext(),
			VolumeCapabilities: request.GetVolumeCapabilities(),
			Parameters:         request.GetParameters(),
		},
	}, nil
}

func (d *Driver) ListVolumes(_ context.Context, _ *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	d.log.Named("ListVolumes").Info("called")
	return nil, nil
}

func (d *Driver) GetCapacity(_ context.Context, _ *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	d.log.Named("GetCapacity").Info("called")
	return nil, status.Error(codes.Unimplemented, "storage capacity tracking is not supported")
}

func (d *Driver) ControllerGetCapabilities(_ context.Context, _ *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	d.log.Named("ControllerGetCapabilities").Info("called")

	var capabilities = []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_CLONE_VOLUME,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
	}

	if feature.SnapshotsEnabled() {
		capabilities = append(capabilities, csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT)
		capabilities = append(capabilities, listSnapshotsCapabilities...)
	}

	csiCaps := make([]*csi.ControllerServiceCapability, len(capabilities))

	for i, capability := range capabilities {
		csiCaps[i] = &csi.ControllerServiceCapability{
			Type: &csi.ControllerServiceCapability_Rpc{
				Rpc: &csi.ControllerServiceCapability_RPC{
					Type: capability,
				},
			},
		}
	}

	return &csi.ControllerGetCapabilitiesResponse{
		Capabilities: csiCaps,
	}, nil
}

func (d *Driver) ControllerExpandVolume(ctx context.Context, request *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	traceID := uuid.New().String()

	log := d.log.Named("ControllerExpandVolume").With("traceID", traceID, "volumeID", request.GetVolumeId())

	log.Trace("start", "request", request.String())

	volumeID := request.GetVolumeId()
	if len(volumeID) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume id cannot be empty")
	}

	llv, err := utils.GetLVMLogicalVolume(ctx, d.cl, volumeID, "")
	if err != nil {
		log.Error("unable to get the LVMLogicalVolume", logger.Err(err))
		return nil, status.Errorf(codes.Internal, "error getting LVMLogicalVolume: %s", err.Error())
	}

	lvg, err := utils.GetLVMVolumeGroup(ctx, d.cl, llv.Spec.LVMVolumeGroupName)
	if err != nil {
		log.Error("unable to get the LVMVolumeGroup", logger.Err(err), slog.String("lvgName", llv.Spec.LVMVolumeGroupName))
		return nil, status.Errorf(codes.Internal, "error getting LVMVolumeGroup: %v", err)
	}

	log = log.With("lvg", lvg.Name, "node", lvg.Spec.Local.NodeName)

	requestCapacity := resource.NewQuantity(request.CapacityRange.GetRequiredBytes(), resource.BinarySI)
	log.Trace("requested capacity", "requestCapacity", requestCapacity.String())

	alignedRequestCapacity, err := alignToLVGExtentOrStatusErr(log, *requestCapacity, lvg)
	if err != nil {
		return nil, err
	}

	nodeExpansionRequired := request.GetVolumeCapability().GetBlock() == nil
	log.Info("resolved node expansion requirement", "nodeExpansionRequired", nodeExpansionRequired)

	if llv.Status.ActualSize.Value() >= alignedRequestCapacity.Value() {
		log.Warn("the actual size already covers the aligned request, skipping the resize", "actualSize", llv.Status.ActualSize.String(), "alignedRequestSize", alignedRequestCapacity.String(), "nodeExpansionRequired", nodeExpansionRequired, "capacityBytes", llv.Status.ActualSize.Value())
		return &csi.ControllerExpandVolumeResponse{
			CapacityBytes:         llv.Status.ActualSize.Value(),
			NodeExpansionRequired: nodeExpansionRequired,
		}, nil
	}

	if llv.Spec.Type == internal.LVMTypeThick {
		lvgFreeSpace := utils.GetLVMVolumeGroupFreeSpace(*lvg)

		if lvgFreeSpace.Value() < (alignedRequestCapacity.Value() - llv.Status.ActualSize.Value()) {
			log.Error("the requested size exceeds the free space of the LVMVolumeGroup", slog.String("alignedRequestSize", alignedRequestCapacity.String()), slog.String("lvgFreeSpace", lvgFreeSpace.String()))
			return nil, errOnLVG(lvg, status.Errorf(codes.Internal, "requested size: %s is greater than the capacity of the LVMVolumeGroup: %s", alignedRequestCapacity.String(), lvgFreeSpace.String()))
		}
	}

	log.Info("resizing the LVMLogicalVolume", "requestedSize", requestCapacity.String(), "actualSize", llv.Status.ActualSize.String())
	err = utils.ExpandLVMLogicalVolume(ctx, d.cl, llv, requestCapacity.String())
	if err != nil {
		log.Error("unable to update the LVMLogicalVolume", logger.Err(err))
		return nil, errOnLVG(lvg, status.Errorf(codes.Internal, "error updating LVMLogicalVolume: %v", err))
	}

	updatedLLV, attemptCounter, err := utils.WaitForStatusUpdate(ctx, d.cl, log, llv.Name, llv.Namespace, *requestCapacity, utils.SafeExtentSize(lvg.Status.ExtentSize))
	if err != nil {
		log.Error("the resized LVMLogicalVolume did not become ready", logger.Err(err))
		return nil, errOnLVG(lvg, err)
	}
	log.Info("the LVMLogicalVolume was resized", "attempts", attemptCounter)

	capacityBytes, fromStatus := resolveCapacityBytes(updatedLLV, alignedRequestCapacity)
	if !fromStatus {
		log.Warn("the LVMLogicalVolume has no status after a successful wait, reporting the aligned requested size", "llvName", llv.Name, "alignedSize", alignedRequestCapacity.String())
	}

	log.Info("volume expanded successfully")

	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         capacityBytes,
		NodeExpansionRequired: nodeExpansionRequired,
	}, nil
}

func (d *Driver) ControllerGetVolume(_ context.Context, _ *csi.ControllerGetVolumeRequest) (*csi.ControllerGetVolumeResponse, error) {
	d.log.Named("ControllerGetVolume").Info("called")
	return &csi.ControllerGetVolumeResponse{}, nil
}

func (d *Driver) ControllerModifyVolume(_ context.Context, _ *csi.ControllerModifyVolumeRequest) (*csi.ControllerModifyVolumeResponse, error) {
	d.log.Named("ControllerModifyVolume").Info("called")
	return &csi.ControllerModifyVolumeResponse{}, nil
}
