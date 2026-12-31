---
title: "Модуль sds-local-volume: использование"
description: "Использование модуля sds-local-volume: очистка томов, настройка узлов, миграция данных и создание снимков."
weight: 5
---

## Очистка томов при удалении

{{< alert level="warning" >}}
Возможность очистки томов доступна только в коммерческих редакциях Deckhouse.
{{< /alert >}}

При удалении файлов операционная система не удаляет содержимое физически, а лишь помечает соответствующие блоки как «свободные». Если новый том получает физические блоки, ранее использовавшиеся другим томом, в них могут остаться данные предыдущего пользователя.

### Пример сценария утечки данных

1. Пользователь №1 разместил файлы в томе, запрошенном из StorageClass 1 на узле 1 (в режиме «Block» или «Filesystem»).
1. Пользователь №1 удалил файлы и том.
1. Физические блоки, которые занимал том, становятся «свободными», но не затертыми.
1. Пользователь №2 запросил новый том из StorageClass 1 на узле 1 в режиме «Block».
1. Существует риск, что часть или все блоки, ранее занимаемые пользователем №1, будут снова выделены пользователю №2.
1. В этом случае пользователь №2 может восстановить данные пользователя №1.

### Thick-тома

Для предотвращения утечек данных через thick-тома предусмотрен параметр `volumeCleanup`, который позволяет выбрать метод очистки тома перед удалением PersistentVolume (PV).

Возможные значения:

- параметр не задан — дополнительные действия при удалении тома не выполняются. Данные могут остаться доступными следующему пользователю;

- `RandomFillSinglePass` — том перезаписывается случайными данными один раз перед удалением. **Не рекомендуется** для твердотельных накопителей, так как уменьшает ресурс накопителя;

- `RandomFillThreePass` — том перезаписывается случайными данными три раза перед удалением. **Не рекомендуется** для твердотельных накопителей, так как уменьшает ресурс накопителя;

- `Discard` — все блоки тома отмечаются как свободные с использованием системного вызова `discard` перед удалением. Используйте эту опцию только для твердотельных накопителей.

Большинство современных твердотельных накопителей гарантирует, что помеченный `discard` блок при чтении не вернет предыдущие данные. Это делает опцию `Discard` самым эффективным способом предотвращения утечек при использовании твердотельных накопителей.

Однако очистка ячейки — относительно долгая операция, поэтому выполняется устройством в фоне. К тому же многие диски не могут очищать индивидуальные ячейки, а только группы — страницы. Из-за этого не все накопители гарантируют немедленную недоступность освобожденных данных. К тому же не все накопители, гарантирующие это, держат обещание.

Не используйте устройство, если оно не гарантирует Deterministic TRIM (DRAT), Deterministic Read Zero after TRIM (RZAT) и не является проверенным.

### Thin-тома

При освобождении блока thin-тома через `discard` гостевой операционной системы эта команда пересылается на устройство. В случае использования жесткого диска или отсутствия поддержки `discard` со стороны твердотельного накопителя данные могут остаться на thin pool до нового использования такого блока.

Пользователям предоставляется доступ только к thin-томам, а не к самому thin pool. Они могут получить только том из пула. Для thin-томов производится зануление блока thin pool при новом использовании, что предотвращает утечки между клиентами. Это гарантируется настройкой `thin_pool_zero=1` в LVM.

## Миграция данных между PVC

Используйте следующий скрипт для переноса данных из одного PVC в другой:

1. Скопируйте скрипт в файл `migrate.sh` на любом master-узле.

1. Используйте скрипт с параметрами: `migrate.sh NAMESPACE SOURCE_PVC_NAME DESTINATION_PVC_NAME`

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

## Создание снимков томов

{{< alert level="warning" >}}
Возможность работы со снимками томов доступна только в коммерческих редакциях Deckhouse Kubernetes Platform и только при использовании LVM-thin томов.

Для работы со снимками томов требуется модуль [storage-foundation](/modules/storage-foundation/).
{{< /alert >}}

Подробную информацию о снимках см. в [документации Kubernetes](https://kubernetes.io/docs/concepts/storage/volume-snapshots/).

Для того чтобы создать снимок тома, выполните следующие действия:

1. Для того чтобы создать снимок тома, выполните следующую команду с необходимыми параметрами:

   ```shell
   d8 k apply -f -<<EOF
   apiVersion: snapshot.storage.k8s.io/v1
   kind: VolumeSnapshot
   metadata:
     name: my-snapshot
     namespace: <namespace-name> # Имя пространства имен, где находится PVC
   spec:
     volumeSnapshotClassName: sds-local-volume-snapshot-class
     source:
       persistentVolumeClaimName: <pvc-name> # Имя PVC, для которого создается снимок
   EOF
   ```

   > **Внимание:** класс `sds-local-volume-snapshot-class` создается автоматически. Параметр `deletionPolicy` установлен в `Delete`, поэтому `VolumeSnapshotContent` удаляется при удалении связанного `VolumeSnapshot`.

1. Проверьте статус снимка:

   ```shell
   d8 k get volumesnapshot
   ```

   Команда выводит список всех снимков и их текущий статус.

## Использование существующего снимка (статический VolumeSnapshotContent)

{{< alert level="warning" >}}
Сценарий доступен в тех же редакциях, что и снимки томов, и только для LVM-thin томов.
{{< /alert >}}

VolumeSnapshot можно привязать к уже существующему снимку через VolumeSnapshotContent, созданный вручную (в [документации Kubernetes](https://kubernetes.io/docs/concepts/storage/volume-snapshots/) такой снимок называется pre-provisioned — заранее подготовленный). Так можно вернуть в работу снимок, который политика `Retain` сохранила после удаления его VolumeSnapshot.

Как модуль обрабатывает такой VolumeSnapshotContent:

- Идентификатор снимка (`spec.source.snapshotHandle`) — это имя ресурса [LVMLogicalVolumeSnapshot](/modules/sds-node-configurator/cr.html#lvmlogicalvolumesnapshot). Для снимка, созданного через VolumeSnapshot, он записан в поле `status.snapshotHandle` его VolumeSnapshotContent.
- Идентификатор проверяется: VolumeSnapshot переходит в `readyToUse: true`, только если LVMLogicalVolumeSnapshot с таким именем существует и находится в фазе `Created`, а его `restoreSize` равен `status.size` этого LVMLogicalVolumeSnapshot. Если такого LVMLogicalVolumeSnapshot нет, ошибка отображается в `status.error` у VolumeSnapshotContent, и VolumeSnapshot не становится готовым.
- Том из снимка восстанавливается на узле снимка (`status.nodeName` у LVMLogicalVolumeSnapshot), в той же LVMVolumeGroup и в том же тонком пуле. PVC должен использовать Thin StorageClass, который выбирает пул снимка в этой LVMVolumeGroup, и запрашивать размер не меньше `restoreSize`. Имя пула записано в `status.actualThinPoolNameOnTheNode` у LVMLogicalVolumeSnapshot.
- `deletionPolicy` определяет, что происходит со снимком при удалении VolumeSnapshotContent. При `Delete` LVMLogicalVolumeSnapshot и логический том на узле удаляются вместе с ним. При `Retain` они сохраняются: когда снимок станет не нужен, удалите LVMLogicalVolumeSnapshot командой `d8 k delete lvmlogicalvolumesnapshot <name>`. Пока LVMLogicalVolumeSnapshot существует, LVMLogicalVolume тома, с которого он снят, удаляемый вручную после того, как его сохранила политика `reclaimPolicy: Retain`, остаётся до удаления снимка. Удаление PVC этого тома при `reclaimPolicy: Delete` удаляет его логический том, а снимок по-прежнему можно восстановить.

Чтобы сохранить снимок и привязать к нему новый VolumeSnapshot, выполните следующие действия:

1. До удаления VolumeSnapshot переключите его VolumeSnapshotContent на `Retain` (класс `sds-local-volume-snapshot-class` создает их с `Delete`) и получите идентификатор снимка:

   ```shell
   CONTENT=$(d8 k -n <namespace-name> get volumesnapshot <snapshot-name> -o jsonpath='{.status.boundVolumeSnapshotContentName}')
   d8 k patch volumesnapshotcontent "$CONTENT" --type merge -p '{"spec":{"deletionPolicy":"Retain"}}'
   d8 k get volumesnapshotcontent "$CONTENT" -o jsonpath='{.status.snapshotHandle}'
   ```

   После удаления VolumeSnapshot и VolumeSnapshotContent ресурс LVMLogicalVolumeSnapshot остается. Идентификатор уже сохраненного снимка — имя его LVMLogicalVolumeSnapshot:

   ```shell
   d8 k get lvmlogicalvolumesnapshot
   ```

1. Создайте VolumeSnapshotContent с этим идентификатором и привязанный к нему VolumeSnapshot:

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
       snapshotHandle: <llvs-name> # Имя LVMLogicalVolumeSnapshot
     volumeSnapshotRef:
       name: my-snapshot
       namespace: <namespace-name> # Пространство имен VolumeSnapshot ниже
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

1. Проверьте, что снимок готов и у него есть размер:

   ```shell
   d8 k -n <namespace-name> get volumesnapshot my-snapshot
   ```

   В столбце `READYTOUSE` должно быть `true`, столбец `RESTORESIZE` не должен быть пустым.

1. Восстановите из него том:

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
     storageClassName: <storage-class-name> # Thin StorageClass, в который входит LVMVolumeGroup снимка
     resources:
       requests:
         storage: <size> # Не меньше restoreSize у VolumeSnapshot
     dataSourceRef:
       apiGroup: snapshot.storage.k8s.io
       kind: VolumeSnapshot
       name: my-snapshot
   EOF
   ```

## Назначение StorageClass по умолчанию

Добавьте аннотацию `storageclass.kubernetes.io/is-default-class: "true"` в соответствующий ресурс StorageClass:

```shell
d8 k annotate storageclasses.storage.k8s.io <storageClassName> storageclass.kubernetes.io/is-default-class=true
```

## Выбор узлов для работы модуля

Модуль использует узлы, которые имеют метки, указанные в поле `nodeSelector` в настройках модуля. Сделать это можно следующим образом:

1. Для отображения настроек модуля выполните команду:

   ```shell
   d8 k edit mc sds-local-volume
   ```

   Пример вывода:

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

1. Выполните команду для просмотра меток в поле `nodeSelector`:

   ```shell
   d8 k get mc sds-local-volume -o=jsonpath={.spec.settings.dataNodes.nodeSelector}
   ```

   Пример вывода:

   ```console
   nodeSelector:
     my-custom-label-key: my-custom-label-value
   ```

1. Модуль выбирает узлы, которые имеют все указанные метки. Измените поле `nodeSelector`, чтобы изменить список узлов.

   > **Внимание:** в поле `nodeSelector` можно указать любое количество меток. Все указанные метки должны присутствовать на узле. Модуль запускает под `csi-node` только на узлах, которые имеют все указанные метки.

1. После добавления меток проверьте, что поды `csi-node` запущены на узлах:

   ```shell
   d8 k -n d8-sds-local-volume get pod -owide
   ```

## Вывод узла из-под управления модуля

Чтобы вывести узел из-под управления модуля, снимите метки, указанные в поле `nodeSelector` в настройках модуля. Для этого:

1. Выполните команду для просмотра меток в `nodeSelector`:

   ```shell
   d8 k get mc sds-local-volume -o=jsonpath={.spec.settings.dataNodes.nodeSelector}
   ```

   Пример вывода:

   ```console
   nodeSelector:
     my-custom-label-key: my-custom-label-value
   ```

1. Снимите указанные метки с узла:

   ```shell
   d8 k label node %node-name% %label-from-selector%-
   ```

   > **Внимание:** для снятия метки добавьте знак минуса после ключа метки вместо значения.

1. Проверьте, что pod `csi-node` удален с узла:

   ```shell
   d8 k -n d8-sds-local-volume get po -owide
   ```

Если под `csi-node` остался на узле после снятия меток:

1. Проверьте, что метки действительно сняты с узла:

   ```shell
   d8 k get node <node-name> --show-labels
   ```

1. Убедитесь, что на узле нет ресурсов [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup), которые используются в ресурсах [LocalStorageClass](cr.html#localstorageclass). Подробнее см. [Проверка зависимых ресурсов LVMVolumeGroup на узле](#проверка-зависимых-ресурсов-lvmvolumegroup-на-узле).

{{< alert level="warning" >}}
Обратите внимание, что на ресурсах [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) и [LocalStorageClass](cr.html#localstorageclass), из-за которых не удается вывести узел из-под управления модуля, будет отображена метка `storage.deckhouse.io/sds-local-volume-candidate-for-eviction`.

На самом узле будет присутствовать метка `storage.deckhouse.io/sds-local-volume-need-manual-eviction`. Пока она есть, контроллер экспортирует `sds_local_volume_node_manual_eviction_required{node="<имя-узла>"}`, а через 15 минут срабатывает алерт `D8SdsLocalVolumeNodeNeedsManualEviction` с шагами для устранения.
{{< /alert >}}

## Создание thin-хранилища

1. Получите список доступных ресурсов [BlockDevice](/modules/sds-node-configurator/cr.html#blockdevice) в кластере:

   ```shell
   d8 k get bd
   ```

   Пример вывода:

   ```console
   NAME                                           NODE       CONSUMABLE   SIZE           PATH
   dev-ef4fb06b63d2c05fb6ee83008b55e486aa1161aa   worker-0   false        100Gi          /dev/nvme1n1
   dev-7e4df1ddf2a1b05a79f9481cdf56d29891a9f9d0   worker-1   false        100Gi          /dev/nvme1n1
   dev-53d904f18b912187ac82de29af06a34d9ae23199   worker-2   false        100Gi          /dev/nvme1n1
   ```

1. Создайте ресурс [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) для узла `worker-0`:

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

1. Дождитесь перехода ресурса [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) в состояние `Ready`:

   ```shell
   d8 k get lvg vg-2-on-worker-0 -w
   ```

   После перехода в состояние `Ready` на узле `worker-0` из блочного устройства `/dev/nvme1n1` создана группа томов LVM с именем `vg-2` и thin pool с именем `thindata`.

1. Создайте ресурс [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) для узла `worker-1`:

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

1. Дождитесь перехода ресурса [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) в состояние `Ready`:

   ```shell
   d8 k get lvg vg-2-on-worker-1 -w
   ```

   После перехода в состояние `Ready` на узле `worker-1` из блочного устройства `/dev/nvme1n1` создана группа томов LVM с именем `vg-2` и thin pool с именем `thindata`.

1. Создайте ресурс [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) для узла `worker-2`:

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

1. Дождитесь перехода ресурса [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) в состояние `Ready`:

   ```shell
   d8 k get lvg vg-2-on-worker-2 -w
   ```

   После перехода в состояние `Ready` на узле `worker-2` из блочного устройства `/dev/nvme1n1` создана группа томов LVM с именем `vg-2` и thin pool с именем `thindata`.

1. Создайте ресурс [LocalStorageClass](./cr.html#localstorageclass):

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

   Вместо указания каждого LVMVolumeGroup по имени запись `lvmVolumeGroups` может отбирать их по лейблам с помощью `labelSelector`. Контроллер вычисляет (resolve — разрешает) такую запись в каждый подходящий LVMVolumeGroup и поддерживает её в актуальном состоянии при добавлении, удалении или перелейблировании (изменении лейблов) подходящих LVMVolumeGroup. В каждой записи должно быть задано ровно одно из полей `name` или `labelSelector`, и весь список должен использовать один тип записей (либо только имена, либо только селекторы, без смешивания). Указанный в записи `thin.poolName` применяется ко всем отобранным этой записью LVMVolumeGroup:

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

   > Пустой `labelSelector` (`labelSelector: {}`, без `matchLabels` и `matchExpressions`) следует стандартному правилу Kubernetes и отбирает **все** LVMVolumeGroup в кластере. Задавайте хотя бы одно требование `matchLabels` или `matchExpressions`, если только вы намеренно не хотите отобрать их все.
   >
   > В name-based записях каждый LVMVolumeGroup может быть указан не более одного раза. Пересекающиеся записи с `labelSelector`, которые разрешаются в один и тот же LVMVolumeGroup, сворачиваются в одну запись параметра StorageClass, если у них совпадает `thin.poolName`; если thin pool различается, LocalStorageClass переходит в Failed с ошибкой неоднозначного выбора.
   >
   > При изменении набора отобранных LVMVolumeGroup (LVMVolumeGroup добавлен, удалён или перелейблирован) контроллер обновляет управляемый StorageClass пересозданием, так как параметры StorageClass неизменяемы (immutable). Есть короткое окно, когда StorageClass отсутствует. На уже привязанные PersistentVolume это не влияет; при `volumeBindingMode: WaitForFirstConsumer` (значение по умолчанию) provisioning откладывается до планирования пода, поэтому окно обычно незаметно. При режиме `Immediate` для PersistentVolumeClaim, созданного ровно в это окно, provisioning может быть повторён (retry).

1. Дождитесь перехода ресурса [LocalStorageClass](cr.html#localstorageclass) в состояние `Created`:

   ```shell
   d8 k get lsc local-storage-class -w
   ```

1. Проверьте, что создан соответствующий StorageClass:

   ```shell
   d8 k get sc local-storage-class
   ```

Теперь можно создавать PVC, указывая StorageClass с именем `local-storage-class`.

## Хранилище на файловых устройствах без дисков

Если на узлах нет свободных дисков, LocalStorageClass может держать хранилище в файле на файловой системе узла. Нужен только блок `spec.fileDevices` — без LVMVolumeGroup и LVMVolumeGroupSet:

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

- `sizeLimit` — сколько файл может занять на файловой системе каждого узла: доля (`40%`) или размер (`200Gi`). Файл создаётся небольшим (по умолчанию 4Gi) и растёт по мере заполнения томами, никогда не заходя в резерв свободного места sds-node-configurator (`fileDevicesMinFreeSpacePercent`). Значение можно только увеличивать.
- `nodeSelector` выбирает узлы; используются только узлы модуля (`dataNodes`). Если не задан, хранилище получают все узлы модуля.

Контроллер создаёт LVMVolumeGroupSet с именем `lsc-<id>` (оно в `status.lvmVolumeGroupSetName`), который на каждом выбранном узле создаёт LVMVolumeGroup с thin pool на файловом устройстве, и StorageClass со ссылкой на класс. LVMVolumeGroups для новых томов перечислены в `status.lvmVolumeGroups` и следуют за узлами: узел, который начал подходить под селектор, получает хранилище, и новые тома могут размещаться на нём, даже если у класса уже есть тома. Класс готов (`Ready`), когда готова хотя бы одна его LVMVolumeGroup.

Узел, переставший подходить под селектор, сохраняет свою LVMVolumeGroup и тома; новые тома туда не попадают, а условие `Ready` его называет (`LVMVolumeGroupsOutsideSelector`).

При удалении класса (когда его StorageClass не использует ни один PersistentVolume и ни один несвязанный PersistentVolumeClaim) контроллер удаляет StorageClass и LVMVolumeGroupSet, удаляет LVMVolumeGroups без томов — их файлы удаляются — и отвязывает те, в которых остались данные томов с `Retain`: с них снимаются метки класса, аннотации `storage.deckhouse.io/local-storage-class-name` и `storage.deckhouse.io/local-storage-class-uid` сообщают, чьи они были, а дальше ими распоряжается администратор.

Для thick-томов, сочетания дисков с файлами, нескольких файловых устройств или другого каталога опишите LVMVolumeGroupSet с `fileDevices` сами и используйте LocalStorageClass со `spec.lvm`. Несколько классов с файловыми устройствами на одном узле делят его файловую систему; рекомендуется один такой класс на узел.

## Проверка зависимых ресурсов LVMVolumeGroup на узле

Выполните следующие шаги:

1. Отобразите ресурсы [LocalStorageClass](cr.html#localstorageclass):

   ```shell
   d8 k get lsc
   ```

1. Проверьте список используемых ресурсов [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup) в каждом [LocalStorageClass](cr.html#localstorageclass).

   Отобразите содержимое всех ресурсов [LocalStorageClass](cr.html#localstorageclass):

   ```shell
   d8 k get lsc -oyaml
   ```

   Или отобразите содержимое конкретного ресурса:

   ```shell
   d8 k get lsc <lsc-name> -oyaml
   ```

   Пример ресурса [LocalStorageClass](cr.html#localstorageclass):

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

   Читать следует `status.conditions`: условие `Ready` показывает, полностью ли
   контроллер привёл ресурс к желаемому состоянию, а его `observedGeneration` —
   к какой версии спецификации относится этот вердикт. Если значение отстаёт от
   `metadata.generation`, контроллер ещё не обработал последнее изменение.

   Поле `status.phase` — это грубая сводка того же прохода reconcile в терминах
   `Created`/`Failed`, оставленная для обратной совместимости. Оба поля
   записываются вместе, но это не всегда один и тот же ответ: у `phase` нет
   значения для удаляемого ресурса, поэтому LocalStorageClass, застрявший в
   состоянии `Terminating`, сообщает `Ready=False` с причиной `Deleting`, а его
   `phase` остаётся `Created`.

   В поле `spec.lvm.lvmVolumeGroups` указаны используемые ресурсы [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup).

1. Отобразите список ресурсов [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup):

   ```shell
   d8 k get lvg
   ```

   Пример вывода:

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

1. Проверьте, что на узле нет ресурсов [LVMVolumeGroup](/modules/sds-node-configurator/cr.html#lvmvolumegroup), которые используются в ресурсах [LocalStorageClass](cr.html#localstorageclass).

   Перед выводом узла из-под управления модуля удалите зависимые ресурсы вручную, чтобы не потерять контроль над созданными томами.
