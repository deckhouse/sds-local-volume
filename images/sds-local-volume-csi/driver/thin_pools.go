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
	"fmt"
	"log/slog"
	"slices"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/deckhouse/sds-common-lib/logger"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/internal"
	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/pkg/utils"
	"github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

// Parameters external-provisioner adds to a request with --extra-create-metadata.
const (
	pvcNameKey      = "csi.storage.k8s.io/pvc/name"
	pvcNamespaceKey = "csi.storage.k8s.io/pvc/namespace"
)

// thinPoolRef returns "<lvg>/<pool>" for the thin pool the class takes from the
// LVMVolumeGroup.
func thinPoolRef(lvgName string, pools map[string]string) string {
	return lvgName + "/" + pools[lvgName]
}

func thinPoolInSpec(lvg *v1alpha1.LVMVolumeGroup, pool string) bool {
	return slices.ContainsFunc(lvg.Spec.ThinPools, func(tp v1alpha1.LVMVolumeGroupThinPoolSpec) bool { return tp.Name == pool })
}

// splitByThinPoolSpec separates the LVMVolumeGroups of a class whose thin pool
// is not in spec.thinPools: sds-node-configurator does not extend such a pool, so
// no new volumes go there. refs lists these pools as "<lvg>/<pool>", sorted.
// Every group of a Thick class is usable.
func splitByThinPoolSpec(lvgs []v1alpha1.LVMVolumeGroup, pools map[string]string, lvmType string) (usable, outside []v1alpha1.LVMVolumeGroup, refs []string) {
	if lvmType != internal.LVMTypeThin {
		return lvgs, nil, nil
	}
	for _, lvg := range lvgs {
		if thinPoolInSpec(&lvg, pools[lvg.Name]) {
			usable = append(usable, lvg)
			continue
		}
		outside = append(outside, lvg)
		refs = append(refs, thinPoolRef(lvg.Name, pools))
	}
	slices.Sort(refs)
	return usable, outside, refs
}

// refuseThinPools returns the error of a new volume that would go to thin pools
// outside the spec. With elsewhere, the class has groups on which the volume can
// be created.
//
// The codes are final for external-provisioner: it forgets the volume or moves it
// to another node. An earlier call that timed out may have created the volume
// since this one started, so it is looked up again and answered if it is there.
func (d *Driver) refuseThinPools(ctx context.Context, log logger.Logger, request *csi.CreateVolumeRequest, elsewhere bool, refs ...string) (*csi.CreateVolumeResponse, error) {
	if resp, done, err := d.existingVolume(ctx, log, request); done {
		return resp, err
	}
	code := codes.FailedPrecondition
	if elsewhere {
		code = codes.ResourceExhausted
	}
	err := status.Errorf(code, "%s: %s", d.describeClass(ctx, log, request), slv.ThinPoolsOutsideSpecMessage(refs))
	log.Error("the volume would go to a thin pool outside the spec", logger.Err(err))
	return nil, err
}

// thinPoolOfSnapshot returns the thin pool the snapshot is in: the one of the
// volume it was taken from. It is empty when that volume is deleted, since the
// snapshot itself does not record the pool.
func (d *Driver) thinPoolOfSnapshot(ctx context.Context, log logger.Logger, llvs *v1alpha1.LVMLogicalVolumeSnapshot) (string, error) {
	llv, err := utils.GetLVMLogicalVolume(ctx, d.cl, llvs.Spec.LVMLogicalVolumeName, "")
	if kerrors.IsNotFound(err) {
		log.Warn("the volume of the snapshot is deleted, taking the thin pool of the class for the one of the snapshot", slog.String("llvsName", llvs.Name))
		return "", nil
	}
	if err != nil {
		return "", status.Errorf(codes.Unavailable, "unable to get the LVMLogicalVolume %s of the snapshot %s: %v", llvs.Spec.LVMLogicalVolumeName, llvs.Name, err)
	}
	if llv.Spec.Thin == nil {
		return "", nil
	}
	return llv.Spec.Thin.PoolName, nil
}

// refuseSourceThinPool returns the error of a clone or a restored volume whose
// source is in a thin pool outside the spec. Unlike a new volume, it cannot use
// another pool, so the error says that the pool has to be returned to the spec.
// Like refuseThinPools, it answers from the volume if there is one by now.
func (d *Driver) refuseSourceThinPool(ctx context.Context, log logger.Logger, request *csi.CreateVolumeRequest, source *v1alpha1.LVMLogicalVolumeSource, ref string) (*csi.CreateVolumeResponse, error) {
	if resp, done, err := d.existingVolume(ctx, log, request); done {
		return resp, err
	}
	what := "volume"
	if source.Kind == sourceVolumeKindSnapshot {
		what = "snapshot"
	}
	err := status.Errorf(codes.FailedPrecondition,
		"%s: the source %s %s is in the thin pool (LVMVolumeGroup/pool) %s, which is not in spec.thinPools of its LVMVolumeGroup. "+
			"A %s can be restored or cloned only within its thin pool, and no new volumes are created in a pool outside the spec. "+
			"The %s and its data are not affected: add the pool to spec.thinPools of the LVMVolumeGroup with a size not less than the current one, and the volume will be created",
		d.describeClass(ctx, log, request), what, source.Name, ref, what, what)
	log.Error("the source is in a thin pool outside the spec", logger.Err(err))
	return nil, err
}

// describeClass names the LocalStorageClass of the request for an error. A
// request does not carry the name, so it is read from the PVC; a failure to read
// it must not hide the error itself.
func (d *Driver) describeClass(ctx context.Context, log logger.Logger, request *csi.CreateVolumeRequest) string {
	if name := request.Parameters[slv.StorageClassLocalStorageClassParameter]; name != "" {
		return "LocalStorageClass " + name
	}
	key := client.ObjectKey{Namespace: request.Parameters[pvcNamespaceKey], Name: request.Parameters[pvcNameKey]}
	if key.Name == "" {
		return "the LocalStorageClass of the volume " + request.Name
	}
	pvc := &corev1.PersistentVolumeClaim{}
	err := d.cl.Get(ctx, key, pvc)
	if err == nil && pvc.Spec.StorageClassName != nil && *pvc.Spec.StorageClassName != "" {
		return "LocalStorageClass " + *pvc.Spec.StorageClassName
	}
	if err != nil {
		log.Warn("unable to get the PersistentVolumeClaim to name its class", logger.Err(err), slog.String("pvc", key.String()))
	}
	return fmt.Sprintf("the LocalStorageClass of the PersistentVolumeClaim %s", key)
}
