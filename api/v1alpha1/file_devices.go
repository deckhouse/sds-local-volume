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

package v1alpha1

const (
	// StorageClassLocalStorageClassParameter is the StorageClass parameter that
	// names, in place of the list of LVMVolumeGroups, the LocalStorageClass whose
	// status.lvmVolumeGroups lists them. The StorageClass of a class with
	// fileDevices carries it: its list changes as nodes come and go, and the
	// parameters of a StorageClass cannot.
	StorageClassLocalStorageClassParameter = "local.csi.storage.deckhouse.io/local-storage-class"

	// LocalStorageClassUIDLabel marks the LVMVolumeGroupSet of a class with
	// fileDevices and the LVMVolumeGroups it creates with the UID of the class.
	// The same key as sds-node-configurator's v1alpha1.LocalStorageClassUIDLabel,
	// which keeps a set from taking over a group of another class.
	LocalStorageClassUIDLabel = "storage.deckhouse.io/local-storage-class-uid"

	// ManagedByLabel and ManagedByLocalStorageClass mark the LVMVolumeGroupSet
	// and the LVMVolumeGroups of a class with fileDevices.
	ManagedByLabel             = "storage.deckhouse.io/managed-by"
	ManagedByLocalStorageClass = "local-storage-class"

	// LocalStorageClassNameAnnotation carries the name of the class on its
	// LVMVolumeGroupSet and LVMVolumeGroups (a name may be longer than a label
	// value can be); on a group the class let go of, with the UID, it records
	// whose it was.
	LocalStorageClassNameAnnotation = "storage.deckhouse.io/local-storage-class-name"
	// LocalStorageClassUIDAnnotation keeps the UID of the class on a group it
	// let go of, after the label is removed.
	LocalStorageClassUIDAnnotation = "storage.deckhouse.io/local-storage-class-uid"

	// FileDevicesReleasedAtAnnotation is set on a class with fileDevices being
	// deleted when its LVMVolumeGroupSet and groups are found gone, to the time
	// (RFC 3339) they were; the class goes only once they have stayed gone for a
	// while.
	FileDevicesReleasedAtAnnotation = "storage.deckhouse.io/file-devices-released-at"
)
