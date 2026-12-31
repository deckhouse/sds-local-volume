---
title: "The sds-local-volume module: usage"
description: "The sds-local-volume module usage: volume cleanup, node configuration, data migration, and snapshots."
weight: 5
---

## Volume cleanup on deletion

{{< alert level="warning" >}}
Volume cleanup is available only in commercial editions of Deckhouse.
{{< /alert >}}

When files are deleted, the operating system does not physically delete the content but only marks the corresponding blocks as "free". If a new volume receives physical blocks previously used by another volume, data from the previous user may remain in them.

### Data leakage scenario example

1. User #1 placed files in a volume requested from StorageClass 1 on node 1 (in "Block" or "Filesystem" mode).
1. User #1 deleted the files and the volume.
1. The physical blocks that the volume occupied become "free" but are not overwritten.
1. User #2 requested a new volume from StorageClass 1 on node 1 in "Block" mode.
1. There is a risk that some or all blocks previously occupied by user #1 will be allocated to user #2 again.
1. In this case, user #2 may recover user #1's data.

### Thick volumes

To prevent data leakage through thick volumes, the `volumeCleanup` parameter is provided, which allows you to select a method for cleaning the volume before deleting the PersistentVolume (PV).

Possible values:

- Parameter not set: No additional actions are performed when deleting the volume. Data may remain accessible to the next user.

- `RandomFillSinglePass`: The volume is overwritten with random data once before deletion. **Not recommended** for solid-state drives, as it reduces the drive's lifespan.

- `RandomFillThreePass`: The volume is overwritten with random data three times before deletion. **Not recommended** for solid-state drives, as it reduces the drive's lifespan.

- `Discard`: All blocks of the volume are marked as free using the `discard` system call before deletion. Use this option only for solid-state drives.

Most modern solid-state drives guarantee that a block marked with `discard` will not return previous data when read. This makes the `Discard` option the most effective way to prevent leaks when using solid-state drives.

However, clearing a cell is a relatively long operation, so it is performed by the device in the background. In addition, many drives cannot clear individual cells, only groups — pages. Because of this, not all drives guarantee immediate unavailability of freed data. In addition, not all drives that guarantee this keep their promise.

Do not use a device if it does not guarantee Deterministic TRIM (DRAT), Deterministic Read Zero after TRIM (RZAT) and is not verified.

### Thin volumes

When a thin volume block is freed via `discard` from the guest operating system, this command is forwarded to the device. When using a hard disk or lack of `discard` support from the solid-state drive, data may remain on the thin pool until such a block is reused.

Users are provided access only to thin volumes, not to the thin pool itself. They can only get a volume from the pool. For thin volumes, the thin pool block is zeroed when reused, which prevents leaks between clients. This is guaranteed by the `thin_pool_zero=1` setting in LVM.

## Migrating data between PVCs

Use the following script to transfer data from one PVC to another:

1. Copy the script to a file `migrate.sh` on any master node.

1. Use the script with parameters: `migrate.sh NAMESPACE SOURCE_PVC_NAME DESTINATION_PVC_NAME`

```shell
#!/bin/bash

ns=$1
src=$2
dst=$3

if [[ -z $3 ]]; then
  echo "You must give as args: namespace source_pvc_name destination_pvc_name"
  exit 1
fi

echo "Creating job yaml"
cat > migrate-job.yaml << EOF
apiVersion: batch/v1
kind: Job
metadata:
  name: migrate-pv-$src
  namespace: $ns
spec:
  template:
    spec:
      containers:
      - name: migrate
        image: debian
        command: [ "/bin/bash", "-c" ]
        args:
          -
            apt-get update && apt-get install -y rsync &&
            ls -lah /src_vol /dst_vol &&
            df -h &&
            rsync -avPS --delete /src_vol/ /dst_vol/ &&
            ls -lah /dst_vol/ &&
            du -shxc /src_vol/ /dst_vol/
        volumeMounts:
        - mountPath: /src_vol
          name: src
          readOnly: true
        - mountPath: /dst_vol
          name: dst
      restartPolicy: Never
      volumes:
      - name: src
        persistentVolumeClaim:
          claimName: $src
      - name: dst
        persistentVolumeClaim:
          claimName: $dst
  backoffLimit: 1
EOF

kubectl create -f migrate-job.yaml
kubectl -n $ns get jobs -o wide
kubectl_completed_check=0

echo "Waiting for data migration to be completed"
while [[ $kubectl_completed_check -eq 0 ]]; do
   kubectl -n $ns get pods | grep migrate-pv-$src
   sleep 5
   kubectl_completed_check=`kubectl -n $ns get pods | grep migrate-pv-$src | grep "Completed" | wc -l`
done
echo "Data migration completed"
```

## Creating volume snapshots

{{< alert level="warning" >}}
The ability to work with volume snapshots is available only in commercial editions of Deckhouse Kubernetes Platform and only when using LVM-thin volumes.

Volume snapshots require the [storage-foundation](/modules/storage-foundation/) module.
{{< /alert >}}

For detailed information about snapshots, see the [Kubernetes documentation](https://kubernetes.io/docs/concepts/storage/volume-snapshots/).

To create a volume snapshot, follow these steps:

1. To create a volume snapshot, run the following command with the necessary parameters:

   ```shell
   d8 k apply -f -<<EOF
   apiVersion: snapshot.storage.k8s.io/v1
   kind: VolumeSnapshot
   metadata:
     name: my-snapshot
     namespace: <namespace-name> # Namespace name where the PVC is located
   spec:
     volumeSnapshotClassName: sds-local-volume-snapshot-class
     source:
       persistentVolumeClaimName: <pvc-name> # Name of the PVC for which the snapshot is created
   EOF
   ```

   > **Warning:** the `sds-local-volume-snapshot-class` class is created automatically. The `deletionPolicy` parameter is set to `Delete`, so `VolumeSnapshotContent` is deleted when the associated `VolumeSnapshot` is deleted.

1. Check the snapshot status:

   ```shell
   d8 k get volumesnapshot
   ```

   The command outputs a list of all snapshots and their current status.

## Using an existing snapshot (static VolumeSnapshotContent)

{{< alert level="warning" >}}
The scenario is available in the same editions as volume snapshots and only for LVM-thin volumes.
{{< /alert >}}

A VolumeSnapshot can be bound to a snapshot that already exists through a VolumeSnapshotContent created by hand (a pre-provisioned snapshot in terms of the [Kubernetes documentation](https://kubernetes.io/docs/concepts/storage/volume-snapshots/)). This brings back a snapshot that the `Retain` policy kept after its VolumeSnapshot was deleted.

How the module handles such a VolumeSnapshotContent:

- The snapshot handle (`spec.source.snapshotHandle`) is the name of the [LVMLogicalVolumeSnapshot](/modules/sds-node-configurator/cr.html#lvmlogicalvolumesnapshot) resource. For a snapshot taken through a VolumeSnapshot, it is the `status.snapshotHandle` field of its VolumeSnapshotContent.
- The handle is checked: the VolumeSnapshot becomes `readyToUse: true` only when an LVMLogicalVolumeSnapshot with this name exists and is in the `Created` phase, and its `restoreSize` is the `status.size` of the LVMLogicalVolumeSnapshot. If there is no such LVMLogicalVolumeSnapshot, the error is shown in `status.error` of the VolumeSnapshotContent and the VolumeSnapshot does not become ready.
- A volume is restored on the snapshot's node (`status.nodeName` of the LVMLogicalVolumeSnapshot), in the same LVMVolumeGroup and thin pool. The PVC must use a Thin StorageClass that selects the snapshot's pool in that LVMVolumeGroup and request at least `restoreSize`. The pool name is recorded in `status.actualThinPoolNameOnTheNode` of the LVMLogicalVolumeSnapshot.
- `deletionPolicy` decides what happens to the snapshot when the VolumeSnapshotContent is deleted. With `Delete`, the LVMLogicalVolumeSnapshot and the logical volume on the node are deleted together with it. With `Retain`, they are kept: delete the LVMLogicalVolumeSnapshot with `d8 k delete lvmlogicalvolumesnapshot <name>` once the snapshot is no longer needed. While the LVMLogicalVolumeSnapshot exists, an LVMLogicalVolume of the volume it was taken from that is deleted by hand, after `reclaimPolicy: Retain` kept it, stays until the snapshot is deleted. Deleting the PVC of that volume with `reclaimPolicy: Delete` removes its logical volume, and the snapshot can still be restored.

To keep a snapshot and bind a new VolumeSnapshot to it, follow these steps:

1. Before deleting the VolumeSnapshot, switch its VolumeSnapshotContent to `Retain` (the `sds-local-volume-snapshot-class` class creates them with `Delete`) and get the snapshot handle:

   ```shell
   CONTENT=$(d8 k -n <namespace-name> get volumesnapshot <snapshot-name> -o jsonpath='{.status.boundVolumeSnapshotContentName}')
   d8 k patch volumesnapshotcontent "$CONTENT" --type merge -p '{"spec":{"deletionPolicy":"Retain"}}'
   d8 k get volumesnapshotcontent "$CONTENT" -o jsonpath='{.status.snapshotHandle}'
   ```

   Once the VolumeSnapshot and the VolumeSnapshotContent are deleted, the LVMLogicalVolumeSnapshot stays. The handle of a snapshot that is already retained is the name of its LVMLogicalVolumeSnapshot:

   ```shell
   d8 k get lvmlogicalvolumesnapshot
   ```

1. Create a VolumeSnapshotContent with the handle and a VolumeSnapshot bound to it:

   ```shell
   d8 k apply -f -<<EOF
   apiVersion: snapshot.storage.k8s.io/v1
   kind: VolumeSnapshotContent
   metadata:
     name: my-snapshot-content
   spec:
     deletionPolicy: Retain
     driver: local.csi.storage.deckhouse.io
     source:
       snapshotHandle: <llvs-name> # Name of the LVMLogicalVolumeSnapshot
     volumeSnapshotRef:
       name: my-snapshot
       namespace: <namespace-name> # Namespace of the VolumeSnapshot below
   ---
   apiVersion: snapshot.storage.k8s.io/v1
   kind: VolumeSnapshot
   metadata:
     name: my-snapshot
     namespace: <namespace-name>
   spec:
     source:
       volumeSnapshotContentName: my-snapshot-content
   EOF
   ```

1. Check that the snapshot is ready and has a size:

   ```shell
   d8 k -n <namespace-name> get volumesnapshot my-snapshot
   ```

   The `READYTOUSE` column must be `true` and `RESTORESIZE` must not be empty.

1. Restore a volume from it:

   ```shell
   d8 k apply -f -<<EOF
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata:
     name: my-restored-pvc
     namespace: <namespace-name>
   spec:
     accessModes:
       - ReadWriteOnce
     storageClassName: <storage-class-name> # Thin StorageClass that includes the LVMVolumeGroup of the snapshot
     resources:
       requests:
         storage: <size> # Not less than restoreSize of the VolumeSnapshot
     dataSourceRef:
       apiGroup: snapshot.storage.k8s.io
       kind: VolumeSnapshot
       name: my-snapshot
   EOF
   ```

## Setting StorageClass as default

Add the `storageclass.kubernetes.io/is-default-class: "true"` annotation to the corresponding StorageClass resource:

```shell
d8 k annotate storageclasses.storage.k8s.io <storageClassName> storageclass.kubernetes.io/is-default-class=true
```

## Selecting nodes for module operation

The module uses nodes that have the labels specified in the `nodeSelector` field in the module settings. To do this:

1. To display the module settings, run the command:

   ```shell
   d8 k edit mc sds-local-volume
   ```

   Example output:

   ```console
   apiVersion: deckhouse.io/v1alpha1
   kind: ModuleConfig
   metadata:
     name: sds-local-volume
   spec:
     enabled: true
     settings:
       dataNodes:
         nodeSelector:
           my-custom-label-key: my-custom-label-value
     version: 2
   status:
     message: ""
     version: 2
   ```

1. Run the command to view labels in the `nodeSelector` field:

   ```shell
   d8 k get mc sds-local-volume -o=jsonpath={.spec.settings.dataNodes.nodeSelector}
   ```

   Example output:

   ```console
   nodeSelector:
     my-custom-label-key: my-custom-label-value
   ```

1. The module selects nodes that have all the specified labels. Modify the `nodeSelector` field to change the list of nodes.

   > **Warning:** you can specify any number of labels in the `nodeSelector` field. All specified labels must be present on the node. The module starts the `csi-node` pod only on nodes that have all the specified labels.

1. After adding labels, verify that the `csi-node` pods are running on the nodes:

   ```shell
   d8 k -n d8-sds-local-volume get pod -owide
   ```

## Removing a node from module management

To remove a node from module management, remove the labels specified in the `nodeSelector` field in the module settings. To do this:

1. Run the command to view labels in `nodeSelector`:

   ```shell
   d8 k get mc sds-local-volume -o=jsonpath={.spec.settings.dataNodes.nodeSelector}
   ```

   Example output:

   ```console
   nodeSelector:
     my-custom-label-key: my-custom-label-value
   ```

1. Remove the specified labels from the node:

   ```shell
   d8 k label node %node-name% %label-from-selector%-
   ```

   > **Warning:** to remove a label, add a minus sign after the label key instead of the value.

1. Verify that the `csi-node` pod is removed from the node:

   ```shell
   d8 k -n d8-sds-local-volume get po -owide
   ```

If the `csi-node` pod remains on the node after removing labels:

1. Verify that the labels are actually removed from the node:

   ```shell
   d8 k get node <node-name> --show-labels
   ```

1. Ensure that the node has no [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resources that are used in [LocalStorageClass](cr.html#localstorageclass) resources. For more details, see [Checking dependent LVMVolumeGroup resources on a node](#checking-dependent-lvmvolumegroup-resources-on-a-node).

{{< alert level="warning" >}}
Note that [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) and [LocalStorageClass](cr.html#localstorageclass) resources that prevent the node from being removed from module management will display the `storage.deckhouse.io/sds-local-volume-candidate-for-eviction` label.

The node itself will have the `storage.deckhouse.io/sds-local-volume-need-manual-eviction` label. While it does, the controller exports `sds_local_volume_node_manual_eviction_required{node="<node-name>"}`, and after 15 minutes the `D8SdsLocalVolumeNodeNeedsManualEviction` alert fires with the steps to resolve it.
{{< /alert >}}

## Creating thin storage

1. Get a list of available [BlockDevice](/modules/sds-node-configurator/cr.html#blockdevice) resources in the cluster:

   ```shell
   d8 k get bd
   ```

   Example output:

   ```console
   NAME                                           NODE       CONSUMABLE   SIZE           PATH
   dev-ef4fb06b63d2c05fb6ee83008b55e486aa1161aa   worker-0   false        100Gi          /dev/nvme1n1
   dev-7e4df1ddf2a1b05a79f9481cdf56d29891a9f9d0   worker-1   false        100Gi          /dev/nvme1n1
   dev-53d904f18b912187ac82de29af06a34d9ae23199   worker-2   false        100Gi          /dev/nvme1n1
   ```

1. Create an [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resource for the `worker-0` node:

   ```shell
   d8 k apply -f - <<EOF
   apiVersion: storage.deckhouse.io/v1alpha1
   kind: LVMVolumeGroup
   metadata:
    name: "vg-2-on-worker-0"
   spec:
     type: Local
     local:
       nodeName: "worker-0"
     blockDeviceSelector:
       matchExpressions:
         - key: kubernetes.io/metadata.name
           operator: In
           values:
             - dev-ef4fb06b63d2c05fb6ee83008b55e486aa1161aa
     actualVGNameOnTheNode: "vg-2"
     thinPools:
     - name: thindata
       size: 100Gi
   EOF
   ```

1. Wait for the [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resource to transition to the `Ready` state:

   ```shell
   d8 k get lvg vg-2-on-worker-0 -w
   ```

   After transitioning to the `Ready` state, an LVM volume group named `vg-2` and a thin pool named `thindata` will be created on the `worker-0` node from the block device `/dev/nvme1n1`.

1. Create an [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resource for the `worker-1` node:

   ```shell
   d8 k apply -f - <<EOF
   apiVersion: storage.deckhouse.io/v1alpha1
   kind: LVMVolumeGroup
   metadata:
     name: "vg-2-on-worker-1"
   spec:
     type: Local
     local:
       nodeName: "worker-1"
     blockDeviceSelector:
       matchExpressions:
         - key: kubernetes.io/metadata.name
           operator: In
           values:
             - dev-7e4df1ddf2a1b05a79f9481cdf56d29891a9f9d0
     actualVGNameOnTheNode: "vg-2"
     thinPools:
     - name: thindata
       size: 100Gi
   EOF
   ```

1. Wait for the [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resource to transition to the `Ready` state:

   ```shell
   d8 k get lvg vg-2-on-worker-1 -w
   ```

   After transitioning to the `Ready` state, an LVM volume group named `vg-2` and a thin pool named `thindata` will be created on the `worker-1` node from the block device `/dev/nvme1n1`.

1. Create an [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resource for the `worker-2` node:

   ```shell
   d8 k apply -f - <<EOF
   apiVersion: storage.deckhouse.io/v1alpha1
   kind: LVMVolumeGroup
   metadata:
     name: "vg-2-on-worker-2"
   spec:
     type: Local
     local:
       nodeName: "worker-2"
     blockDeviceSelector:
       matchExpressions:
         - key: kubernetes.io/metadata.name
           operator: In
           values:
             - dev-53d904f18b912187ac82de29af06a34d9ae23199
     actualVGNameOnTheNode: "vg-2"
     thinPools:
     - name: thindata
       size: 100Gi
   EOF
   ```

1. Wait for the [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resource to transition to the `Ready` state:

   ```shell
   d8 k get lvg vg-2-on-worker-2 -w
   ```

   After transitioning to the `Ready` state, an LVM volume group named `vg-2` and a thin pool named `thindata` will be created on the `worker-2` node from the block device `/dev/nvme1n1`.

1. Create a [LocalStorageClass](./cr.html#localstorageclass) resource:

   ```shell
   d8 k apply -f -<<EOF
   apiVersion: storage.deckhouse.io/v1alpha1
   kind: LocalStorageClass
   metadata:
     name: local-storage-class
   spec:
     lvm:
       lvmVolumeGroups:
        - name: vg-2-on-worker-0
          thin:
            poolName: thindata
        - name: vg-2-on-worker-1
          thin:
            poolName: thindata
        - name: vg-2-on-worker-2
          thin:
            poolName: thindata
       type: Thin
     reclaimPolicy: Delete
     volumeBindingMode: WaitForFirstConsumer
   EOF
   ```

   Instead of naming each LVMVolumeGroup, an `lvmVolumeGroups` entry can select them by labels with `labelSelector`. The controller resolves such an entry into every matching LVMVolumeGroup and keeps it up to date as matching LVMVolumeGroups are added, removed, or relabeled. Each entry must set exactly one of `name` or `labelSelector`, and the whole list must use one kind consistently (either all names or all selectors, not a mix). The per-entry `thin.poolName` is applied to all LVMVolumeGroups selected by that entry:

   ```shell
   d8 k apply -f -<<EOF
   apiVersion: storage.deckhouse.io/v1alpha1
   kind: LocalStorageClass
   metadata:
     name: local-storage-class
   spec:
     lvm:
       lvmVolumeGroups:
         - labelSelector:
             matchLabels:
               storage.deckhouse.io/pool: local
           thin:
             poolName: thindata
       type: Thin
     reclaimPolicy: Delete
     volumeBindingMode: WaitForFirstConsumer
   EOF
   ```

   > An empty `labelSelector` (`labelSelector: {}`, with neither `matchLabels` nor `matchExpressions`) follows the standard Kubernetes rule and matches **every** LVMVolumeGroup in the cluster. Set at least one `matchLabels` or `matchExpressions` requirement unless you deliberately want to select all of them.
   >
   > Name-based entries must list each LVMVolumeGroup at most once. Overlapping `labelSelector` entries that resolve to the same LVMVolumeGroup are collapsed into one StorageClass parameter entry when they agree on `thin.poolName`; if they disagree on the thin pool, the LocalStorageClass fails with an ambiguous-selection error.
   >
   > When the set of matched LVMVolumeGroups changes (an LVMVolumeGroup is added, removed, or relabeled), the controller updates the managed StorageClass by recreating it, because StorageClass parameters are immutable. There is a brief window during which the StorageClass does not exist. Already-bound PersistentVolumes are unaffected; with `volumeBindingMode: WaitForFirstConsumer` (the default) new provisioning is deferred until Pod scheduling, so the window is normally invisible. With `Immediate` binding, a PersistentVolumeClaim created exactly in that window may see its provisioning retried.

1. Wait for the [LocalStorageClass](cr.html#localstorageclass) resource to transition to the `Created` state:

   ```shell
   d8 k get lsc local-storage-class -w
   ```

1. Verify that the corresponding StorageClass is created:

   ```shell
   d8 k get sc local-storage-class
   ```

You can now create PVCs, specifying the StorageClass named `local-storage-class`.

## Storage on file devices without disks

When the nodes have no spare disks, a LocalStorageClass can keep its storage in a file on the node's filesystem. Only `spec.fileDevices` is needed — no LVMVolumeGroup or LVMVolumeGroupSet:

```shell
d8 k apply -f - <<EOF
apiVersion: storage.deckhouse.io/v1alpha1
kind: LocalStorageClass
metadata:
  name: local-file
spec:
  reclaimPolicy: Delete
  volumeBindingMode: WaitForFirstConsumer
  fileDevices:
    sizeLimit: 40%
    nodeSelector:
      matchLabels:
        node-role.kubernetes.io/worker: ""
EOF
```

- `sizeLimit` is the most the file may take on the filesystem of each node: a share (`40%`) or a size (`200Gi`). The file starts small (4Gi by default) and grows as the volumes fill it, never into the free-space reserve of sds-node-configurator (`fileDevicesMinFreeSpacePercent`). It can only be increased.
- `nodeSelector` picks the nodes; only the nodes of the module (`dataNodes`) are used. Without it, every node of the module gets storage.

The controller creates an LVMVolumeGroupSet named `lsc-<id>` (in `status.lvmVolumeGroupSetName`), which creates an LVMVolumeGroup with a thin pool on a file device on every selected node, and a StorageClass that refers to the class. The LVMVolumeGroups new volumes go to are in `status.lvmVolumeGroups` and follow the nodes: a node that starts matching the selector gets storage, and new volumes can be placed on it, even when the class already has volumes. The class is `Ready` once one of its LVMVolumeGroups is.

A node that stops matching the selector keeps its LVMVolumeGroup and its volumes; new volumes do not go there, and the `Ready` condition names it (`LVMVolumeGroupsOutsideSelector`).

When the class is deleted (once no PersistentVolume or unbound PersistentVolumeClaim uses its StorageClass), the controller deletes the StorageClass and the LVMVolumeGroupSet, deletes the LVMVolumeGroups that hold no volumes — their files are removed — and lets go of the ones that still hold the data of `Retain` volumes: their class labels are removed, the annotations `storage.deckhouse.io/local-storage-class-name` and `storage.deckhouse.io/local-storage-class-uid` say whose they were, and they are left for the administrator.

For thick volumes, disks mixed with files, several file devices or another directory, describe an LVMVolumeGroupSet with `fileDevices` yourself and use a LocalStorageClass with `spec.lvm`. Several classes with file devices on one node share its filesystem; one such class per node is recommended.

## Checking dependent LVMVolumeGroup resources on a node

Follow these steps:

1. Display [LocalStorageClass](cr.html#localstorageclass) resources:

   ```shell
   d8 k get lsc
   ```

1. Check the list of used [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resources in each [LocalStorageClass](cr.html#localstorageclass).

   Display the contents of all [LocalStorageClass](cr.html#localstorageclass) resources:

   ```shell
   d8 k get lsc -oyaml
   ```

   Or display the contents of a specific resource:

   ```shell
   d8 k get lsc <lsc-name> -oyaml
   ```

   Example of a [LocalStorageClass](cr.html#localstorageclass) resource:

   ```yaml
   apiVersion: v1
   items:
   - apiVersion: storage.deckhouse.io/v1alpha1
     kind: LocalStorageClass
     metadata:
       finalizers:
       - storage.deckhouse.io/local-storage-class-controller
       name: test-sc
     spec:
       fsType: ext4
       lvm:
         lvmVolumeGroups:
         - name: test-vg
         type: Thick
       reclaimPolicy: Delete
       volumeBindingMode: WaitForFirstConsumer
     status:
       conditions:
       - lastTransitionTime: "2025-01-01T00:00:00Z"
         message: the LocalStorageClass is in the Created phase
         observedGeneration: 1
         reason: Reconciled
         status: "True"
         type: Ready
       observedGeneration: 1
       phase: Created
   kind: List
   ```

   `status.conditions` is the field to read: the `Ready` condition reports
   whether the controller has fully reconciled the resource, and its
   `observedGeneration` tells you which version of the spec that verdict is
   about. When it trails `metadata.generation`, the controller has not yet
   processed your latest change.

   `status.phase` is the coarse `Created`/`Failed` summary of the same
   reconcile pass, kept for compatibility. The two are written together, but
   they are not always the same answer: the phase has no value for a resource
   that is being deleted, so a LocalStorageClass stuck in `Terminating`
   reports `Ready=False` with reason `Deleting` while its phase stays at
   `Created`.

   The `spec.lvm.lvmVolumeGroups` field lists the used [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resources.

1. Display the list of [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resources:

   ```shell
   d8 k get lvg
   ```

   Example output:

   ```console
   NAME                 THINPOOLS   CONFIGURATION APPLIED   PHASE   NODE                   SIZE     ALLOCATED SIZE   VG    AGE
   vg0-on-astra-1-8     0/0         True                    Ready   astra-1-8              5116Mi   0                vg0   180d
   vg0-on-master-0      0/0         True                    Ready   p-master-0             5116Mi   0                vg0   182d
   vg0-on-redos-murom   0/0         True                    Ready   redos-murom            5116Mi   0                vg0   32d
   vg0-on-worker-1      0/0         True                    Ready   p-worker-1             5116Mi   0                vg0   225d
   vg0-on-worker-2      0/0         True                    Ready   p-worker-2             5116Mi   0                vg0   225d
   vg1-on-redos-murom   1/1         True                    Ready   redos-murom            3068Mi   3008Mi           vg1   32d
   vg1-on-worker-1      1/1         True                    Ready   p-worker-1             3068Mi   3068Mi           vg1   190d
   vg1-on-worker-2      1/1         True                    Ready   p-worker-2             3068Mi   3068Mi           vg1   190d
   ```

1. Verify that the node has no [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resources that are used in [LocalStorageClass](cr.html#localstorageclass) resources.

   Before removing a node from module management, delete dependent resources manually to avoid losing control over created volumes.
