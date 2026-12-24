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

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/deckhouse/sds-common-lib/capacity"
)

// LocalStorageClass is a Kubernetes Custom Resource that defines a configuration for a Kubernetes StorageClass.
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Cluster,shortName=lsc
// +kubebuilder:subresource:status
// +kubebuilder:metadata:labels={"heritage=deckhouse","module=sds-local-volume","backup.deckhouse.io/cluster-config=true"}
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status"
// +kubebuilder:printcolumn:name="Free on disk",type="string",JSONPath=".status.capacity.freeOnDisk",priority=1
// +kubebuilder:printcolumn:name="Free by limit",type="string",JSONPath=".status.capacity.freeByAllocationLimit",priority=1
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.reason",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="The age of this resource"
// +crd-enricher:crd:minimal=true
// +crd-enricher:crd:preserveUnknownFields=false
type LocalStorageClass struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              LocalStorageClassSpec    `json:"spec"`
	Status            *LocalStorageClassStatus `json:"status,omitempty"`
}

// LocalStorageClassList contains a list of empty block device
// +kubebuilder:object:root=true
type LocalStorageClassList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`
	Items           []LocalStorageClass `json:"items"`
}

// Defines a Kubernetes StorageClass configuration.
// +kubebuilder:validation:XValidation:rule="has(self.lvm) != has(self.fileDevices)",message="Exactly one of 'lvm' or 'fileDevices' must be set."
// +kubebuilder:validation:XValidation:rule="has(self.fileDevices) == has(oldSelf.fileDevices)",message="Switching a class between 'lvm' and 'fileDevices' is not allowed."
type LocalStorageClassSpec struct {
	// StorageClass reclaim policy. Possible values:
	//
	// - `Delete`: If the PersistentVolumeClaim is deleted, the PersistentVolume and its associated storage are also deleted
	// - `Retain`: If the PersistentVolumeClaim is deleted, the PersistentVolume and its associated storage remain
	// +kubebuilder:validation:Enum=Delete;Retain
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	ReclaimPolicy string `json:"reclaimPolicy"`

	// StorageClass binding mode. Possible values:
	//
	// - `Immediate`: Creates a PersistentVolume immediately after the PersistentVolumeClaim is created
	// - `WaitForFirstConsumer`: Creates a PersistentVolume only after a Pod that uses the PersistentVolumeClaim is created
	// +kubebuilder:validation:Enum=Immediate;WaitForFirstConsumer
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	VolumeBindingMode string `json:"volumeBindingMode"`

	// LVM configuration: the class provisions on LVMVolumeGroups that exist already. Exactly one of `lvm` and `fileDevices` is set.
	// +optional
	LVM *LocalStorageClassLVMSpec `json:"lvm,omitempty"`

	// Storage on file devices that the class creates itself: on every selected node, a file on the node's filesystem
	// that grows as volumes fill it, up to `sizeLimit`, with a thin pool on it. The controller creates and keeps an
	// LVMVolumeGroupSet for it (its name is in `status.lvmVolumeGroupSetName`), and the StorageClass refers to the class
	// rather than listing LVMVolumeGroups: the groups new volumes go to are in `status.lvmVolumeGroups` and follow the
	// nodes. Exactly one of `lvm` and `fileDevices` is set, and a class cannot be switched between them.
	//
	// For thick volumes, disks mixed with files, several file devices or another directory, describe an
	// LVMVolumeGroupSet and use `lvm`.
	// +optional
	FileDevices *LocalStorageClassFileDevicesSpec `json:"fileDevices,omitempty"`

	// StorageClass file system type.
	// +optional
	// +kubebuilder:validation:Enum=ext4;xfs
	// +kubebuilder:default=ext4
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	FSType string `json:"fsType,omitempty"`
}

// +kubebuilder:validation:XValidation:rule=`(self.type == "Thin" && !has(self.thick)) || self.type != "Thin"`,message="Field spec.lvm.thick is forbidden for Thin type."
// +kubebuilder:validation:XValidation:rule=`(!has(self.thick) || !has(self.thick.contiguous) || (has(self.thick.contiguous) && self.thick.contiguous == oldSelf.thick.contiguous))`,message="Field 'contiguous' is immutable and cannot be added if not specified at creation."
// +kubebuilder:validation:XValidation:rule=`(!has(oldSelf.thick) || has(self.thick) || !has(oldSelf.thick.contiguous))`,message="Field 'thick' cannot be removed if 'thick.contiguous' is specified."
// +kubebuilder:validation:XValidation:rule=`self.lvmVolumeGroups.all(g, has(g.name) != has(g.labelSelector))`,message="Each spec.lvm.lvmVolumeGroups entry must set exactly one of name or labelSelector."
// +kubebuilder:validation:XValidation:rule=`self.lvmVolumeGroups.all(g, has(g.name)) || self.lvmVolumeGroups.all(g, has(g.labelSelector))`,message="spec.lvm.lvmVolumeGroups must use either name entries or labelSelector entries, not a mix."
// +kubebuilder:validation:XValidation:rule=`self.type != "Thin" || self.lvmVolumeGroups.all(g, has(g.thin) && has(g.thin.poolName) && size(g.thin.poolName) > 0)`,message="Field thin.poolName is required for every spec.lvm.lvmVolumeGroups entry when type is Thin."
// +kubebuilder:validation:XValidation:rule=`self.type != "Thick" || self.lvmVolumeGroups.all(g, !has(g.thin))`,message="Field thin is forbidden for spec.lvm.lvmVolumeGroups entries when type is Thick."
type LocalStorageClassLVMSpec struct {
	// Provisioning type of the LVM Logical Volumes (LV) created for PersistentVolumes (PV).
	// +kubebuilder:validation:Enum=Thick;Thin
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	Type string `json:"type"`

	// Settings for Logical Volumes in a LVMVolumeGroup resource.
	// +optional
	// +kubebuilder:validation:XValidation:rule=`(!has(oldSelf.contiguous) || has(self.contiguous))`,message="Field 'contiguous' cannot be removed."
	// +kubebuilder:validation:XValidation:rule=`(!has(self.contiguous) || (has(self.contiguous) && self.contiguous == oldSelf.contiguous))`,message="Field 'contiguous' is immutable and cannot be added if not specified at creation."
	Thick *LocalStorageClassLVMThickSpec `json:"thick,omitempty"`

	// Volume cleanup method after the PersistentVolume is deleted.
	// If this parameter is not set, there's no guarantee that the data will be completely deleted.
	//
	// Allowed values:
	//
	// - `RandomFillSinglePass`: The volume will be overwritten with random data once before deletion. This option is not recommended for solid-state drives (SSDs), as overwriting reduces the drive's lifespan.
	// - `RandomFillThreePass`: The volume will be overwritten with random data three times before deletion. This option is also not recommended for SSDs, as overwriting reduces the drive's lifespan.
	// - `Discard`: Before deletion, all blocks of the volume will be marked as free using the `discard` system call. This option is applicable only to SSDs.
	// +optional
	// +kubebuilder:validation:Enum=RandomFillThreePass;RandomFillSinglePass;Discard
	VolumeCleanup string `json:"volumeCleanup,omitempty"`

	// List of entries selecting the LVMVolumeGroup resources where PersistentVolumes will be created.
	//
	// Each entry selects LVMVolumeGroups either by name (`name`) or by labels (`labelSelector`). Exactly one of the two must be set per entry, and the whole list must use one kind consistently — either all `name` entries or all `labelSelector` entries, not a mix. A `labelSelector` entry is resolved by the controller into every matching LVMVolumeGroup and kept in sync as LVMVolumeGroups are added, removed or relabeled. Name-based entries must list each LVMVolumeGroup at most once. Overlapping `labelSelector` entries that resolve to the same LVMVolumeGroup are collapsed when they agree on `thin.poolName` and rejected when they disagree.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	LVMVolumeGroups []LocalStorageClassLVG `json:"lvmVolumeGroups"`
}

// File devices a LocalStorageClass creates itself.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.sizeLimit) || self.sizeLimit.endsWith('%') || oldSelf.sizeLimit.endsWith('%') || quantity(self.sizeLimit).compareTo(quantity(oldSelf.sizeLimit)) >= 0",message="'fileDevices.sizeLimit' can only be increased."
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.sizeLimit) || !self.sizeLimit.endsWith('%') || !oldSelf.sizeLimit.endsWith('%') || int(self.sizeLimit.substring(0, size(self.sizeLimit) - 1)) >= int(oldSelf.sizeLimit.substring(0, size(oldSelf.sizeLimit) - 1))",message="'fileDevices.sizeLimit' can only be increased."
type LocalStorageClassFileDevicesSpec struct {
	// The most the file device may take on the filesystem of each selected node: an absolute size in binary units
	// (`200Gi`, at least 1Gi) or a share of that filesystem (`40%`, 1%–90%). The file starts small and grows as the
	// class's volumes fill it, within this limit and the module's free-space reserve (`fileDevicesMinFreeSpacePercent` of
	// sds-node-configurator). It can only be increased; a change between an absolute size and a share is checked on
	// each node.
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[0-9]+(Mi|Gi|Ti|Pi|Ei)$|^([1-9]|[1-8][0-9]|90)%$`
	// +kubebuilder:validation:XValidation:rule="self.endsWith('%') || quantity(self).compareTo(quantity('1Gi')) >= 0",message="'fileDevices.sizeLimit' must be at least 1Gi."
	SizeLimit string `json:"sizeLimit"`

	// The nodes to create the storage on. Only nodes of the module (`dataNodes`) are used; nodes that match but are not
	// among them are named in the `Ready` condition. Unset: every node of the module.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
}

// Current state of the StorageClass.
type LocalStorageClassStatus struct {
	// StorageClass current state. Possible values:
	//
	// - `Failed`: The controller received incorrect resource configuration or errors occurred during the operation
	// - `Created`: All operations completed successfully
	// +kubebuilder:validation:Enum=Failed;Created
	Phase string `json:"phase,omitempty"`

	// Additional information about the current state of the StorageClass.
	Reason string `json:"reason,omitempty"`

	// The value of `metadata.generation` the controller has last acted on. When it trails
	// `metadata.generation`, the controller has not yet processed the latest spec, and the
	// conditions below still describe the previous one.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// The latest observations of the resource state. Condition type: `Ready`.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +crd-enricher:unset:items.description
	// +crd-enricher:raw:items.properties.type.description="Condition type. `Ready` is `True` once the StorageClass is in place and the LVMVolumeGroups resolve, and `False` when a reconcile pass failed (`reason: ReconcileFailed`) or the resource is being deleted (`reason: Deleting`), and `False` with `reason: InUse` while deleting or recreating the StorageClass waits for the volumes and unbound PersistentVolumeClaims listed in the message. A class with LVMVolumeGroups on nodes without the module's CSI node stays `True` with `reason: LVMVolumeGroupsOutsideCSINodes` and the groups listed in the message: volumes cannot be used on those groups. A class with thin pools that are not in `spec.thinPools` of their LVMVolumeGroups stays `True` with `reason: ThinPoolsOutsideSpec` and the pools listed in the message: existing volumes in those pools go on working, new ones are not created there. A class with `fileDevices` is `False` with `reason: Pending` until one of its LVMVolumeGroups is Ready, and stays `True` with `reason: LVMVolumeGroupsOutsideSelector` (groups on nodes it no longer selects) or `reason: NodesOutsideDataNodes` (selected nodes that do not run the module), named in the message. Until the controller's first pass over the resource the condition is absent rather than `Unknown`."
	// +crd-enricher:raw:items.properties.status.description=Current status of the condition.
	// +crd-enricher:raw:items.properties.observedGeneration.description=The value of `metadata.generation` this condition was set against.
	// +crd-enricher:raw:items.properties.lastTransitionTime.description="Timestamp of the last status transition for this condition. It is not bumped\nwhen only the reason or the message changes."
	// +crd-enricher:raw:items.properties.reason.description="Machine-readable reason for the current status, suitable for log filtering\nand alerting."
	// +crd-enricher:raw:items.properties.message.description=Human-readable explanation of the current status.
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Space of the thin pools the class provisions on, summed over the pools. Set for a `Thin` class only, and
	// refreshed when a figure moves by more than 1% of the pool size or every 5 minutes, so it can trail the
	// LVMVolumeGroup status by that much.
	// +optional
	// +crd-enricher:unset:properties.quota
	// +crd-enricher:unset:properties.freeByQuota
	// +crd-enricher:unset:properties.heldBySnapshots
	// +crd-enricher:unset:properties.heldByDeleted
	// +crd-enricher:raw:required=[allocated,freeByAllocationLimit,freeOnDisk,size,updatedAt,used]
	// +crd-enricher:raw:properties.size.description="Total size of the thin pools."
	// +crd-enricher:raw:properties.used.description="Data written into the thin pools. A block shared by a volume, its snapshots and the volumes restored from them is counted once."
	// +crd-enricher:raw:properties.freeOnDisk.description="Space physically free in the thin pools: size less the data written into them. It leaves out the metadata of the pools."
	// +crd-enricher:raw:properties.allocated.description="Sum of the sizes of the volumes, snapshots and restored volumes in the thin pools. A snapshot and a restored volume count at the full size of their source."
	// +crd-enricher:raw:properties.freeByAllocationLimit.description="Space new volumes can still be given: the pool size times `allocationLimit` less the allocated size, summed over the pools, a pool past its limit counting as zero."
	// +crd-enricher:raw:properties.updatedAt.description="When the figures were written."
	Capacity *LocalStorageClassCapacity `json:"capacity,omitempty"`

	// Name of the LVMVolumeGroupSet the controller keeps for a class with `fileDevices`.
	// +optional
	LVMVolumeGroupSetName string `json:"lvmVolumeGroupSetName,omitempty"`

	// The LVMVolumeGroups new volumes of a class with `fileDevices` go to: the Ready groups of its LVMVolumeGroupSet on
	// nodes the class still selects. The StorageClass of such a class refers to the class instead of listing them, and
	// the scheduler and the CSI driver read the list from here. Existing volumes do not depend on it.
	// +optional
	// +kubebuilder:validation:MaxItems=1024
	LVMVolumeGroups []LocalStorageClassLVG `json:"lvmVolumeGroups,omitempty"`
}

// Thin pool space of a LocalStorageClass.
type LocalStorageClassCapacity struct {
	capacity.Capacity `json:",inline"`
	// Number of thin pools of the class that the LVMVolumeGroup status reports no figures for. The totals leave them out.
	// +optional
	PoolsWithoutData int32 `json:"poolsWithoutData,omitempty"`
	// Figures per thin pool.
	// +optional
	// +listType=map
	// +listMapKey=lvmVolumeGroup
	Pools []LocalStorageClassPoolCapacity `json:"pools,omitempty"`
}

// Thin pool space of one LVMVolumeGroup used by a LocalStorageClass.
type LocalStorageClassPoolCapacity struct {
	// Name of the LVMVolumeGroup.
	// +kubebuilder:validation:MaxLength=253
	LVMVolumeGroup string `json:"lvmVolumeGroup"`
	// Name of the thin pool.
	// +kubebuilder:validation:MaxLength=253
	ThinPool string `json:"thinPool"`
	// Size of the thin pool.
	Size resource.Quantity `json:"size"`
	// Data written into the thin pool.
	Used resource.Quantity `json:"used"`
	// Space physically free in the thin pool.
	FreeOnDisk resource.Quantity `json:"freeOnDisk"`
	// Space new volumes can still be given in the thin pool.
	FreeByAllocationLimit resource.Quantity `json:"freeByAllocationLimit"`
}

// +kubebuilder:validation:XValidation:rule=`has(self.name) != has(self.labelSelector)`,message="Exactly one of name or labelSelector must be set."
type LocalStorageClassLVG struct {
	// LVMVolumeGroup resource name. Mutually exclusive with `labelSelector`.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`

	// The selector subtree is a vendored metav1.LabelSelector, so every description
	// under it comes from apimachinery unless overridden here. The four overrides
	// below restore, verbatim, the text the hand-written manifest carried: the
	// upstream wording opens each sentence with the name of the Go field and adds
	// "This array is replaced during a strategic merge patch", which means nothing
	// for a field of a CRD. items.description has no curated original -- the
	// hand-written manifest had no such key -- and cannot be removed with raw:, so
	// it is pinned to our own sentence and translated in doc-ru.
	//
	// Kept detached from the doc comment below by a blank line on purpose: plain
	// text touching the field is its doc comment, and controller-gen renders that
	// into the CRD description.

	// Label selector that selects one or more LVMVolumeGroup resources by their labels. Mutually exclusive with `name`.
	// +optional
	// +crd-enricher:raw:properties.matchLabels.description="Map of {key,value} pairs. A single {key,value} in the matchLabels map is equivalent to an element of matchExpressions, whose key field is \"key\", the operator is \"In\", and the values array contains only \"value\"."
	// +crd-enricher:raw:properties.matchExpressions.description=List of label selector requirements. The requirements are ANDed.
	// +crd-enricher:raw:properties.matchExpressions.items.description=A label selector requirement -- a key, an operator and, for some operators, a list of values.
	// +crd-enricher:raw:properties.matchExpressions.items.properties.operator.description=operator represents a key's relationship to a set of values. Valid operators are In, NotIn, Exists and DoesNotExist.
	// +crd-enricher:raw:properties.matchExpressions.items.properties.values.description=values is an array of string values. If the operator is In or NotIn, the values array must be non-empty. If the operator is Exists or DoesNotExist, the values array must be empty.
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`

	// Thin pool used for the LVMVolumeGroups selected by this entry. Required when `type` is `Thin`, forbidden when `type` is `Thick`.
	// +optional
	Thin *LocalStorageClassLVMThinPoolSpec `json:"thin,omitempty"`
}

type LocalStorageClassLVMThinPoolSpec struct {
	// Thin pool name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^.*$`
	PoolName string `json:"poolName"`
}

type LocalStorageClassLVMThickSpec struct {
	// If `true`, the Logical Volume will be created with the contiguous flag.
	//
	// > Note: This flag should be used with caution because it may lead to poor scheduling of pods using the PersistentVolume. Our scheduler checks the free space in VG and selects nodes with the most free space for pods. However, it cannot determine the maximum amount of sequential free space available. Consequently, there may be situations where a pod is scheduled to a node, but the volume cannot be created due to insufficient contiguous free space. If such a situation arises, manual intervention will be required.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Value is immutable."
	Contiguous *bool `json:"contiguous,omitempty"`
}
