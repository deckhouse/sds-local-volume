---
title: "The sds-local-volume module: FAQ"
description: "The sds-local-volume module FAQ"
weight: 6
---

## When to use LVM and when to use LVM-thin?

Use LVM (Thick) if you need maximum performance comparable to the drive's performance. LVM (Thick) is easier to configure.

Use LVM-thin if you need to use overprovisioning. LVM-thin performance is lower than LVM.

{{< alert level="warning" >}}
How far a thin pool can be overprovisioned is set by the `allocationLimit` field of the thin pool in the [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resource: the total size of the volumes and snapshots in the pool may not exceed the pool size multiplied by this value. The default is `150%`, which allows overprovisioning. Set `100%` to turn it off: a volume, an expansion or a snapshot that does not fit is then refused instead of being created. For details, see [How does allocationLimit of a thin pool work, and can I change it?](/modules/sds-node-configurator/faq.html#how-does-allocationlimit-of-a-thin-pool-work-and-can-i-change-it).

With a limit above `100%`, monitor the free space in the pool, for example with the `sds_node_configurator_lvm_thin_pool_used_percent` and `sds_node_configurator_lvm_thin_pool_metadata_used_percent` metrics. If there is no free space in the pool, module degradation and data loss may occur.
{{< /alert >}}

## Why can't I create a PVC on the selected node?

Check that the `csi-node` pod is running on the selected node:

```shell
d8 k -n d8-sds-local-volume get po -owide
```

If the pod is missing, ensure that the node has all the labels specified in the `nodeSelector` field in the module settings. For more details, see [Why are the sds-local-volume component service pods not created on the desired node?](#why-are-the-sds-local-volume-component-service-pods-not-created-on-the-desired-node).

## Why does a PVC with the ReadWriteMany access mode stay in the Pending state?

The module supports only the `ReadWriteOnce` access mode, because a volume is a logical volume on the disks of a single node. The `ReadWriteOncePod`, `ReadWriteMany` and `ReadOnlyMany` modes are refused when the volume is created. The PVC stays in the `Pending` state, and its events contain `ProvisioningFailed` with the rejected access mode:

```shell
d8 k -n <namespace> describe pvc <pvc-name>
```

Set `ReadWriteOnce` in `spec.accessModes` of the PVC and create it again. The access mode of an existing PVC cannot be changed. Volumes that were created earlier with another access mode are not affected by the check.

## Why did the csi-node pod remain on the node after removing labels?

The node likely has [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) resources that are used in [LocalStorageClass](cr.html#localstorageclass) resources.

Delete the dependent resources manually to avoid losing control over the created volumes. For instructions on checking dependent resources, see the [Checking dependent LVMVolumeGroup resources on a node](./usage.html#checking-dependent-lvmvolumegroup-resources-on-a-node) section.

## Why are the sds-local-volume component service pods not created on the desired node?

The issue is likely related to node labels. The module uses nodes that have the labels specified in the `nodeSelector` field in the module settings.

1. Run the command to view labels in `nodeSelector`:

   ```shell
   d8 k get mc sds-local-volume -o=jsonpath={.spec.settings.dataNodes.nodeSelector}
   ```

   Example output:

   ```console
   nodeSelector:
     my-custom-label-key: my-custom-label-value
   ```

1. Check the selectors that the module uses in the `d8-sds-local-volume-controller-config` secret:

   ```shell
   d8 k -n d8-sds-local-volume get secret d8-sds-local-volume-controller-config -o jsonpath='{.data.config}' | base64 --decode
   ```

   Example output:

   ```console
   nodeSelector:
     kubernetes.io/os: linux
     my-custom-label-key: my-custom-label-value
   ```

   The output should include all labels from the module's `data.nodeSelector` settings, as well as `kubernetes.io/os: linux`.

1. Check the labels on the node:

   ```shell
   d8 k get node <node-name> --show-labels
   ```

1. Add the missing labels to the node:

   ```shell
   d8 k label node <node-name> my-custom-label-key=my-custom-label-value
   ```

1. If the labels are present, check for the `storage.deckhouse.io/sds-local-volume-node=` label on the node. If the label is missing, check the controller status:

   ```shell
   d8 k -n d8-sds-local-volume get po -l app=sds-local-volume-controller
   d8 k -n d8-sds-local-volume logs -l app=sds-local-volume-controller
   ```

## How do I take a node with volumes out of the cluster?

A volume of the module is a logical volume on the disks of one node, and its snapshots are kept on the same node. The module does not move volumes to other nodes, so a volume is available only while its node is in the cluster. The data of the volume is lost when the server of the node is reinstalled, when its disks are wiped or reused, and when the virtual machine of the node is deleted with its disks.

Draining and rebooting a node keep the data. A Pod with a volume on the node can run only on that node, so after a drain it stays `Pending` until the node is uncordoned.

To take a node with volumes out of the cluster, do the following:

1. List the PersistentVolumes of the module on the node and the PersistentVolumeClaims bound to them:

   ```shell
   d8 k get pv -o json | jq -r --arg node <node-name> '.items[] | select(.spec.csi.driver == "local.csi.storage.deckhouse.io") | select(any(.spec.nodeAffinity.required.nodeSelectorTerms[]?.matchExpressions[]?; .key == "topology.sds-local-volume-csi/node" and (.values | index($node)))) | [.metadata.name, (.spec.claimRef.namespace // "") + "/" + (.spec.claimRef.name // ""), .status.phase] | @tsv'
   ```

1. Copy the data of the volumes you need off the node: with the tools of the application, such as database replication, or by restoring it from a backup on another node.

   To copy a volume as files, stop the application that writes to it first. The script from [Migrating data between PVCs](usage.html#migrating-data-between-pvcs) mounts both PersistentVolumeClaims in one Pod on the node of the source volume. Its destination PersistentVolumeClaim must therefore belong to a StorageClass whose volumes can be used on that node and are not kept on it alone, such as a StorageClass of the `sds-replicated-volume` module. To move the data to a volume of this module on another node, copy it twice: to such a PersistentVolumeClaim, and then from it to the new volume.

1. Delete the PersistentVolumeClaims of the volumes on the node while the node is still in the cluster. With `reclaimPolicy: Delete` the module removes their logical volumes. With `reclaimPolicy: Retain` the PersistentVolumes and the logical volumes stay: reclaim them as described in [How do I reclaim the space of a volume created with reclaimPolicy: Retain?](#how-do-i-reclaim-the-space-of-a-volume-created-with-reclaimpolicy-retain).
1. Check that no logical volumes or snapshots are left on the node, as described in [What do I check before taking a node out of the cluster?](/modules/sds-node-configurator/faq.html#what-do-i-check-before-taking-a-node-out-of-the-cluster) in the `sds-node-configurator` documentation.
1. Take the node out of the cluster as described in [How do I take a node with volume data out of the cluster?](/modules/node-manager/faq.html#how-do-i-take-a-node-with-volume-data-out-of-the-cluster) in the `node-manager` documentation.

## How do I reclaim the space of a volume created with reclaimPolicy: Retain?

With `reclaimPolicy: Retain`, deleting a PersistentVolumeClaim leaves both the PersistentVolume and the data in place: reclaiming the storage is a deliberate administrative step. Deleting the PersistentVolume is not that step — it removes the Kubernetes object, while the logical volume stays allocated in the volume group and is described by an [LVMLogicalVolume](/modules/sds-node-configurator/cr.html#lvmlogicalvolume) resource with the same name as the PersistentVolume.

To free the space, delete that resource:

```shell
d8 k delete lvmlogicalvolume <persistent-volume-name>
```

The module removes its own finalizer, `sds-node-configurator` runs `lvremove`, and the space returns to the volume group. This is irreversible: the data is destroyed.

The data is erased before the logical volume is removed exactly as `LocalStorageClass.spec.lvm.volumeCleanup` said when the volume was created — the value is recorded in `spec.volumeCleanup` of the resource. A later change to the LocalStorageClass is not picked up here, because there is no PersistentVolume left to resolve the class through. Check it, and set it, before deleting:

```shell
d8 k get llv <persistent-volume-name> -o jsonpath='{.spec.volumeCleanup}'
d8 k patch llv <persistent-volume-name> --type=merge -p '{"spec":{"volumeCleanup":"RandomFillSinglePass"}}'
```

To find the volumes whose PersistentVolume is already gone, and the space they hold:

```shell
d8 k get lvmlogicalvolume -o custom-columns=NAME:.metadata.name,VG:.spec.lvmVolumeGroupName,TYPE:.spec.type,SIZE:.status.actualSize,PHASE:.status.phase
d8 k get pv
```

Read the size per the type: for a `Thick` volume it is the space held in the volume group, for a `Thin` one it is the virtual size, which says nothing about what the thin pool consumes. Deleting thin volumes to reclaim the number in that column will free less than it promises.

The same information is available in the monitoring stack: the `sds_local_volume_orphaned_lvm_logical_volume_count` and `sds_local_volume_orphaned_lvm_logical_volume_allocated_bytes` metrics, the "SDS Local Volume" Grafana dashboard, and the `D8SdsLocalVolumeOrphanedLVMLogicalVolumes` alert.

If a volume is meant to outlive its PersistentVolume, say so instead of silencing that alert:

```shell
d8 k annotate lvmlogicalvolume <name> storage.deckhouse.io/retain-acknowledged=true
```

An acknowledged volume is reported as `state="retained"`, which no alert reads, so the alert goes back to meaning "something is leaking that nobody has looked at". The annotation protects nothing: a deletion is still unblocked normally when one is asked for.

If the deletion does not complete, the module is keeping its finalizer, and it reports why per volume in the `reason` label of `sds_local_volume_orphaned_lvm_logical_volume_allocated_bytes{state="blocked"}` — the "Which volumes are leaking" table on the dashboard shows it as the "Reason" column. The same reasons are in the controller log:

```shell
d8 k -n d8-sds-local-volume logs deploy/controller -c controller | grep -E "refusing to unblock|keeping the finalizer"
```

The reasons are:

- `snapshots_present` — the logical volume still has snapshots taken from it. Delete them first, with `d8 k delete lvmlogicalvolumesnapshot <name>`: the module unblocks a snapshot deletion on the same rule it unblocks a volume one, so this does not hang;
- `agent_finalizer_absent` — no `sds-node-configurator` agent has taken ownership of the resource, so deleting it would leave the logical volume on the node with nothing pointing at it. Check the node and its [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup);
- `persistent_volume_exists` — a PersistentVolume still refers to the volume, by name or by CSI volume handle, so the volume may still be in use. The `driver` field in the log says whether it is a PersistentVolume of this module or merely one whose name collides;
- `successor_in_place` — the name is now held by a different object than the one the module looked at, because `external-provisioner` reused the volume ID on a retry. Nothing to do: the object now holding the name is considered on its own terms on the next pass, and this reason disappears with it;
- `api_error` or `removal_failed` — the module could not confirm the reclaim, or could not write the finalizer off. Unlike the reasons above these are faults in the module rather than properties of the volume, and `D8SdsLocalVolumeCSIFinalizerRemovalErrors` fires for the second one.

Snapshots are collected on the same rule and reported the same way, in `sds_local_volume_orphaned_lvm_logical_volume_snapshot_count` and `sds_local_volume_orphaned_lvm_logical_volume_snapshot_used_bytes`, with one reason of their own: `volume_snapshot_content_exists` means a VolumeSnapshotContent still refers to the snapshot, so the snapshot is live and only the resource underneath it was deleted. Delete the VolumeSnapshot instead and let storage-foundation take the rest down.

A deletion that carries no finalizer of this module any more, and still carries the `sds-node-configurator` one, is counted in `sds_local_volume_awaiting_agent_count`. Every deletion passes through that state, and a volume with `spec.volumeCleanup` set is written over completely before `lvremove` runs, so time in this series is normal rather than a fault: `D8SdsLocalVolumeLVMLogicalVolumeDeletionStuck` fires only after two hours of it. The series also counts resources this module never owned — the absence of its finalizer cannot tell "already unblocked" from "never ours" — and no orphan metric covers any of them, for the same reason.

The delay between asking for a volume to be deleted and the module removing its finalizer exists so that an in-flight `DeleteVolume` call gets to remove it first. It is 30 seconds by default and is set by the `llvOrphanGracePeriod` module setting.

## How much of a volume is reserved for the superuser?

Nothing, by default: the module formats ext4 with `-m 0`, so the whole volume is available to the workload.

Where the classic 5% ext4 reserve is wanted — for example to keep a filesystem writable for a privileged process after a workload has filled it — annotate the `LocalStorageClass` with the percentage to reserve:

```shell
d8 k annotate localstorageclass <lsc-name> storage.deckhouse.io/ext4-reserved-percent=5
```

The value is a whole number of percent between 0 and 50; an invalid one is rejected by the validating webhook.

The reserve applies only to volumes created after the annotation was set — filesystems that already exist keep the reserve they were created with. Only the ext filesystems keep blocks for the superuser: with `fsType: xfs` the annotation is ignored, and the webhook returns a warning saying so.

Changing the annotation makes the controller recreate the StorageClass, because `parameters` of an existing StorageClass are immutable in Kubernetes. Existing volumes and PVCs are not affected.

## Why does the `D8SdsLocalVolumeLocalStorageClassNotReady` alert fire?

The `Ready` condition of a LocalStorageClass has not been `True` for 15 minutes. Read the condition to see which of the three causes applies:

```shell
d8 k get lsc <lsc-name> -o jsonpath='{.status.conditions[?(@.type=="Ready")]}'
```

- `reason: ReconcileFailed` — the controller could not bring the class to its spec, and the message says why. Fix the spec or the LVMVolumeGroups it refers to; the controller retries on its own.
- `reason: Deleting` — the class was asked to be deleted, and a finalizer of another controller still holds it. The module has already deleted its StorageClass. Look for the cause on the side of the controller that owns the finalizer rather than removing the finalizer by hand.
- `reason: InUse` — the class was deleted, or changed in a way that requires recreating its StorageClass, while PersistentVolumes or unbound PersistentVolumeClaims of the class still exist; the message lists them. The controller keeps the StorageClass and checks again every minute. Delete or migrate the listed volumes, or revert the change; the operation completes on its own once nothing uses the class.

If the command prints nothing, the controller has not been able to write the status of the class. The controller log says why:

```shell
d8 k -n d8-sds-local-volume logs deploy/controller -c controller --tail=200 | grep <lsc-name>
```

The Events of the class tell when the condition changed and what it said before: the controller records a `Warning` Event when `Ready` turns `False` and a `Normal` one when it turns `True` again, with the reason of the condition. The class is cluster-scoped, so its Events are in the `default` namespace, and the API server keeps them for an hour by default:

```shell
d8 k describe lsc <lsc-name>
```

A class whose LVMVolumeGroups are partly on nodes without the module's CSI node stays `Ready` with `reason: LVMVolumeGroupsOutsideCSINodes` and does not trigger the alert. The same goes for `reason: ThinPoolsOutsideSpec`, see [below](#why-does-a-localstorageclass-report-thinpoolsoutsidespec).

## Why does a LocalStorageClass report `ThinPoolsOutsideSpec`?

The class uses a thin pool that exists on the node but is not listed in `spec.thinPools` of its [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup), for example a pool created by hand. The `status.thinPools` field lists every thin pool of the volume group, but sds-node-configurator extends only the pools in the spec. A pool outside it can run out of data or metadata space.

A new class with such a pool is rejected, and so is adding such a pool to an existing class. A class that already uses one stays `Ready`, and its volumes can still be mounted, extended, snapshotted and deleted, but no new volumes are created in such a pool, clones and volumes restored from snapshots included. If the class has other LVMVolumeGroups whose pools are in the spec, new volumes are created there.

A PersistentVolumeClaim that would need such a pool stays `Pending`. The LVMVolumeGroup and the pool are named in the Events of the claim or, if the scheduler has already rejected the node, in the Events of the pod.

With `volumeBindingMode: WaitForFirstConsumer` the scheduler skips nodes with such a pool only if the installed version of sds-node-configurator supports this. With an older version it can choose such a node again even if other nodes of the class are suitable: update sds-node-configurator, add the pool to the spec or restrict the pod to the suitable nodes.

The pools are also listed in the message of the `Ready` condition, in the `<LVMVolumeGroup>/<pool>` form:

```shell
d8 k get lsc <lsc-name> -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}'
```

Snapshots of volumes in such a pool cannot be restored, and its volumes cannot be cloned, until the pool is in `spec.thinPools`. LVM creates the new volume in the source pool. To restore a snapshot, use a StorageClass that selects the snapshot's pool in its LVMVolumeGroup. The snapshots, the volumes and their data are not affected: sds-node-configurator does not remove a pool that holds volumes or snapshots.

The CSI driver reads the snapshot's pool from `status.actualThinPoolNameOnTheNode` of the LVMLogicalVolumeSnapshot, even if the source volume has been deleted. If the field is empty, the driver uses the source volume's pool only when it can reliably determine it. When the driver knows the snapshot's pool and it differs from the StorageClass pool, it rejects the restore and names the required pool in a PVC event. A pending PVC keeps using the StorageClass it was created with, and that StorageClass does not pick up a new pool while the PVC exists. Delete the pending PVC and create it again with a StorageClass that selects the required pool.

If the driver cannot determine the pool, sds-node-configurator checks the request. Starting with the sds-node-configurator release that enforces matching pools for restores, a mismatch discovered by the agent after admission sets the LVMLogicalVolume to `Failed` and names both pools in `status.reason`.

Do one of the following:

- Add the pool to `spec.thinPools` of the LVMVolumeGroup, with a size not less than the current one. The warning goes away on its own, and pending volumes are created on the next attempt.
- Create a class on a pool from the spec, copy the data to its volumes with the tools of the application or the file system, and delete the old class. Restoring a snapshot does not move data to another pool. If you still need the snapshots, add their pool to `spec.thinPools` and use a class that selects it when restoring.

## Where do I see the state of the module and its volumes?

Open the "SDS Local Volume" Grafana dashboard. The "LocalStorageClass", "Node" and "Volume group" variables at the top narrow it down; everything is selected by default. A panel that ignores a variable says so in its description. The rows go from the general state to the details:

- "Health": the LocalStorageClasses and LVMVolumeGroups that are not `Ready`, the LVMLogicalVolumes in a phase other than `Created`, the `Pending` PersistentVolumeClaims, and how full the thin pools (data and metadata) and the volume groups are. The lines at 85% and 95% are the thresholds of the sds-node-configurator alerts.
- "Capacity by LocalStorageClass": the space left for new volumes and the fullest PersistentVolumeClaims, see [How do I see how much space a LocalStorageClass has left?](#how-do-i-see-how-much-space-a-localstorageclass-has-left).
- "Performance": IOPS, throughput and average latency of the busiest and the slowest volumes, and the same per node and volume group. The row is empty when node-exporter does not report the names of logical volumes, as on Deckhouse Kubernetes Platform 1.76 and earlier: without them the disk metrics cannot be matched to PersistentVolumes.
- "CSI operations": the errors the CSI driver returned, the volume operations that failed on the nodes, and how long the CSI calls take. `Aborted` on `DeleteVolume` and `DeleteSnapshot` is not a fault by itself: the driver answers so until sds-node-configurator has removed the logical volume.

The rows below describe the LVMLogicalVolumes, the volumes left without a PersistentVolume, the snapshots being deleted, and the module's controller.

The dashboard is installed with the module when the `prometheus` module is enabled.

## How do I see how much space a LocalStorageClass has left?

Open the "SDS Local Volume" Grafana dashboard, pick the class in the "LocalStorageClass" variable at the top, and read the "Capacity by LocalStorageClass" row:

- For a `Thick` class: the size of its volume groups, their free space, and the share used. The share counts everything in the volume groups, thin pools and volumes of other classes on the same LVMVolumeGroups included.
- For a `Thin` class: the size of its thin pools, the size allocated to volumes, the allocation limit, the space free by `allocationLimit`, the space physically free in the pools, and the share of the pools filled with data. The space free by `allocationLimit` is the pool size multiplied by `allocationLimit` of the thin pool in the LVMVolumeGroup (150% by default), less the requested sizes of the volumes already in the pool, counted per thin pool. It is what new volumes of the class can still be given — the same figure the module checks when it creates a volume — so overprovisioning is taken into account. It says nothing about the data the pool can still hold: watch the share filled with data, because a thin pool that fills up stops every volume in it.
- The "Volume groups and thin pools of the class" table shows the same figures per node and LVMVolumeGroup, and the shares of the data and the metadata used in each thin pool.
- "Filesystem usage by LocalStorageClass" and "Fullest PersistentVolumeClaims" show how full the filesystems on the mounted volumes are. Block volumes are not included.
- "LVMVolumeGroups without capacity data" counts the LVMVolumeGroups of the class (thin pools for a `Thin` class) that sds-node-configurator reports no capacity for: the LVMVolumeGroup does not exist, its volume group or thin pool has not been created yet, or the agent on its node is not running. The totals leave them out.

The capacity comes from the sds-node-configurator metrics `sds_node_configurator_lvg_vg_size_bytes`, `sds_node_configurator_lvg_vg_free_bytes` and `sds_node_configurator_lvg_thin_pool_*_bytes`, which are labeled by LVMVolumeGroup. The module ties them to classes with the `sds_local_volume_local_storage_class_lvg_info` metric: `1` for every LVMVolumeGroup a class provisions on, with the labels `storage_class`, `lvg_name` and `thin_pool` (empty for a `Thick` class). `labelSelector` entries are resolved the same way as for the StorageClass, and the series follow changes to the class and to the labels of the LVMVolumeGroups; a deleted class stops being exported.

To use the metric in your own queries, pick one class and join on `lvg_name`, adding `thin_pool` for a `Thin` class. For example, the free space of a `Thick` class:

```text
sum(
  sds_node_configurator_lvg_vg_free_bytes
  * on (lvg_name) group_left (storage_class)
  max by (storage_class, lvg_name) (sds_local_volume_local_storage_class_lvg_info{storage_class="<lsc-name>", thin_pool=""})
)
```

Pick the class first: one LVMVolumeGroup can be used by several classes, and the join fails when the right-hand side has more than one series per LVMVolumeGroup. `max by` keeps the join working while the controller changes its leader.

## Why does a thin pool run out of space while the space free by allocationLimit is still large, and how much is physically free?

A `Thin` class has two different figures of free space, and snapshots affect them differently.

- The space free by `allocationLimit` is the pool size multiplied by `allocationLimit`, less `allocatedSize`: the sum of the sizes of all thin logical volumes in the pool. A snapshot and a volume restored from a snapshot are thin logical volumes too, and each counts at the full size of its source, although it shares the unchanged blocks with it. The module's components check this figure when they hand out space: the CSI controller for a volume with `Immediate` binding, the scheduler extender with `WaitForFirstConsumer`, and the agent when it takes a snapshot, which is refused when the size of its source is larger than the space free by `allocationLimit`. It is a budget for new volumes, not a measure of the disk.
- The physically free space is `actualSize` less `usedSize` of the thin pool in the `status.thinPools` of the [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup). `usedSize` is the part of the pool filled with data, as the pool reports it to LVM: a block counts once however many volumes, snapshots and restored volumes share it. Every block that a snapshot keeps after the source was overwritten or deleted is counted, and a block written to a restored volume takes new space. This is the space the pool can still hold; when it reaches zero, every volume in the pool stops.

So a pool with many snapshots can show little space free by `allocationLimit` and a lot of physically free space, and, the other way round, a pool with a large `allocationLimit` can be physically full while the limit shows free space.

To see both figures for a class, open the "Capacity by LocalStorageClass" row of the "SDS Local Volume" dashboard: "Thin: free by allocationLimit" and "Thin: free on disk" are next to each other, and the table has the "Free on disk" column per thin pool. For a query of your own, join the series of the class as described above:

The same figures are in the `status.capacity` of the LocalStorageClass, summed over the thin pools of the class and listed per pool in `status.capacity.pools`; `freeOnDisk` and `freeByAllocationLimit` are also printed by `d8 k get localstorageclass -o wide`. The status is written by the module's controller for a `Thin` class only. It is refreshed when a figure moves by more than 1% of the pool size, when the pools of the class change, or every 5 minutes, and `status.capacity.updatedAt` tells when that last happened, so it can trail the LVMVolumeGroup by that much. The LVMVolumeGroup figures come from the sds-node-configurator agent, which reads LVM at least every 30 seconds and publishes `usedSize` of a thin pool when it moves by 1% of the pool, so `status.capacity.used` can trail the data on disk by about a minute and by up to about 2% of the pool. Older sds-node-configurator releases refresh `usedSize` only after a block device event on the node, such as creating or deleting a volume or a snapshot, or a restart of the agent. `poolsWithoutData` counts the thin pools of the class that the LVMVolumeGroup status has no figures for; the totals leave them out.

```text
sum(
  clamp_min(sds_node_configurator_lvg_thin_pool_actual_size_bytes - sds_node_configurator_lvg_thin_pool_used_size_bytes, 0)
  * on (lvg_name, thin_pool) group_left (storage_class)
  max by (storage_class, lvg_name, thin_pool) (sds_local_volume_local_storage_class_lvg_info{storage_class="<lsc-name>", thin_pool!=""})
)
```

Keep in mind:

- `usedSize` is calculated from the data percentage of the pool that LVM reports, so it is approximate. It does not include the metadata of the pool: a pool whose metadata is full stops as well, so check "Thin pools: metadata used" in the "Health" row of the dashboard when the data is far from full and the volumes still fail.
- Deleting a PVC, a VolumeSnapshot or a restored volume does not return the space at once: a block is freed when no logical volume uses it, and the figures follow the next LVMVolumeGroup status update. See [What happens to snapshots and restored volumes when one of them is deleted?](#what-happens-to-snapshots-and-restored-volumes-when-one-of-them-is-deleted).
- Deleting files inside a volume returns their blocks to the pool only at the next trim, by default within 24 hours. Until then the pool counts the blocks as written and `usedSize` stays high. See [When does the space of deleted files return to the thin pool?](#when-does-the-space-of-deleted-files-return-to-the-thin-pool).
- Deleting a snapshot frees only the blocks that no other snapshot, restored volume or the source volume still uses.
- The figures are per thin pool and per node. The physically free space of a class is the sum over its pools, but a volume lives in one pool: it cannot use the space of another node.

## When does the space of deleted files return to the thin pool?

Deleting a file only marks its blocks as free in the filesystem. The thin pool learns that they are not needed from a discard request. The module sends these requests itself: the `csi-node` component periodically trims every mounted ext4 and xfs filesystem on a `Thin` volume, as the `fstrim` command does. By default each volume is trimmed once in 24 hours.

Change the interval (`10m` at least) or turn the trim off in the module settings:

```yaml
apiVersion: deckhouse.io/v1alpha1
kind: ModuleConfig
metadata:
  name: sds-local-volume
spec:
  enabled: true
  version: 2
  settings:
    thinVolumeTrim:
      enabled: true
      interval: 12h
```

Keep in mind:

- A snapshot keeps the blocks it shares with the volume. They return to the pool after the file is deleted, the volume is trimmed and every snapshot and restored volume that uses them is deleted. Trimming a volume with snapshots takes no data space, but may take a little of the metadata space of the pool.
- Only whole chunks of the thin pool return. Space freed in small pieces between used blocks may stay allocated.
- The module does not trim block volumes (`volumeMode: Block`): it does not know what is on them. The space is returned by whoever uses the volume. For a virtual machine disk, enable discard for the disk and run `fstrim` (for example, `fstrim.timer`) in the guest OS.
- Volumes mounted read-only and volumes not mounted on any node are not trimmed.
- To return the space right now, run `fstrim -v <path>` on the node for the mount path of the volume.
- If a volume constantly rewrites large amounts of data and the pool cannot wait for the next trim, add `discard` to `spec.mountOptions` of its PersistentVolume. The option takes effect at the next mount of the volume on the node, that is, after all Pods with this volume are stopped and started again. The filesystem then sends a discard request with every deletion, which may slow deletions down.

The trim is reported by these metrics of `csi-node`:

- `sds_local_volume_csi_trim_runs_total`: finished trims by `result`: `success`, `unsupported` (the volume does not accept discard requests) or `error`;
- `sds_local_volume_csi_trim_failing_volumes`: mounted volumes whose last trim failed;
- `sds_local_volume_csi_trim_hung`: `1` when a trim request has been running for more than 10 minutes.

The volume is named in the `csi-node` log on the node.

## Why does a VolumeSnapshot of a volume not become ready?

Volume snapshots are available only in commercial editions of Deckhouse Kubernetes Platform and only for LVM-thin volumes. A snapshot that cannot be taken does not wait without a status: the reason is in `status.error` of the VolumeSnapshot and in its `Warning` events.

```shell
d8 k -n <namespace> get volumesnapshot <name> -o jsonpath='{.status.error.message}'
```

- In Community Edition the module deploys neither its VolumeSnapshotClass `sds-local-volume-snapshot-class` nor a snapshotter, and its StorageClasses do not name a VolumeSnapshotClass in the `storage.deckhouse.io/volumesnapshotclass` annotation. A VolumeSnapshot without `volumeSnapshotClassName` gets `Failed to set default snapshot class with error cannot find default snapshot class` (event reason `SetDefaultSnapshotClassFailed`), and one that names the class gets `Failed to get snapshot class with error volumesnapshotclass.snapshot.storage.k8s.io "sds-local-volume-snapshot-class" not found` (event reason `GetSnapshotClassFailed`). Do not create a VolumeSnapshotClass for the `local.csi.storage.deckhouse.io` driver yourself: nothing in Community Edition takes its snapshots, and they would wait without a status again.
- In a commercial edition a snapshot of a `Thick` volume gets an error that ends with `Source LVMLogicalVolume '<name>' is not of 'Thin' type`.

## How do I delete VolumeSnapshots that hang in Community Edition?

Before the module stopped deploying its VolumeSnapshotClass in Community Edition, a VolumeSnapshot of its volume got a VolumeSnapshotContent that nothing processed, and both stayed without a status. After the update such a VolumeSnapshot reports `Failed to get snapshot class` and is never taken. Delete it:

```shell
d8 k -n <namespace> delete volumesnapshot <name> --wait=false
```

storage-foundation deletes its VolumeSnapshotContent, but only a snapshotter removes the `snapshot.storage.kubernetes.io/volumesnapshotcontent-bound-protection` finalizer from a VolumeSnapshotContent, and Community Edition has none. The VolumeSnapshotContent stays in `Terminating`, and the VolumeSnapshot stays with it. List such VolumeSnapshotContents of the module:

```shell
d8 k get volumesnapshotcontent -o jsonpath='{range .items[?(@.spec.driver=="local.csi.storage.deckhouse.io")]}{.metadata.name}{"\t"}{.metadata.deletionTimestamp}{"\t"}{.status.snapshotHandle}{"\t"}{.metadata.finalizers}{"\n"}{end}'
```

Take only those with a deletion time and with no snapshot handle: nothing was created on the node for them, so removing the finalizer loses no data. Leave a VolumeSnapshotContent that has a snapshot handle alone: its snapshot exists on the node, and only the CSI driver can delete it. If the finalizer above is the only one in the list, remove it:

```shell
d8 k patch volumesnapshotcontent <name> --type=merge -p '{"metadata":{"finalizers":null}}'
```

If the list holds other finalizers too, remove only this one, for example with `d8 k edit volumesnapshotcontent <name>`.

Once the VolumeSnapshotContent is gone, storage-foundation removes the remaining finalizer of the VolumeSnapshot, and the VolumeSnapshot is deleted. The `snapshot.storage.kubernetes.io/pvc-as-source-protection` finalizer on the source PVC is removed by storage-foundation as well, once no unfinished VolumeSnapshot of that PVC is left.

## What happens to snapshots and restored volumes when one of them is deleted?

Snapshots and restores are available for LVM-thin volumes only, and all of them stay in the thin pool and on the node of the source volume. To restore a snapshot, use a StorageClass that selects the snapshot's pool in its LVMVolumeGroup. If the pool is missing from `spec.thinPools`, add it first; see [Why does a LocalStorageClass report `ThinPoolsOutsideSpec`?](#why-does-a-localstorageclass-report-thinpoolsoutsidespec)

- A volume restored from a snapshot is a thin snapshot of that snapshot: it shares the unchanged blocks with the snapshot and the source, and only the blocks written later take new space in the pool (copy-on-write).
- Any order of deletion is allowed. Deleting the PVC of the source with `reclaimPolicy: Delete` removes its logical volume, and its snapshots can still be restored. A VolumeSnapshot can be deleted while a volume restored from it exists. A restored volume can be snapshotted and restored in turn.
- A block of the pool is freed when no logical volume — the source, a snapshot or a restored volume — uses it any more. `allocationLimit` and the space free by it count every snapshot and every restored volume at the full size of its source, although they share the data with it.
