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
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

// thinPoolsOutsideSpec returns "<lvg>/<pool>", sorted, for every thin pool of
// the class that spec.thinPools of its LVMVolumeGroup does not list.
// sds-node-configurator reports every thin pool of the volume group in the
// status, but extends only those in the spec.
func thinPoolsOutsideSpec(lvgList *snc.LVMVolumeGroupList, effectiveLVGs []slv.LocalStorageClassLVG) []string {
	pools := make(map[string]string, len(effectiveLVGs))
	for _, lvg := range effectiveLVGs {
		if lvg.Thin != nil {
			pools[lvg.Name] = lvg.Thin.PoolName
		}
	}

	var outside []string
	for i := range lvgList.Items {
		lvg := &lvgList.Items[i]
		pool, ok := pools[lvg.Name]
		if ok && !slices.Contains(specThinPoolNames(lvg), pool) {
			outside = append(outside, lvg.Name+"/"+pool)
		}
	}
	slices.Sort(outside)
	return outside
}

// specThinPoolNames returns the names in spec.thinPools of lvg, sorted.
func specThinPoolNames(lvg *snc.LVMVolumeGroup) []string {
	names := make([]string, 0, len(lvg.Spec.ThinPools))
	for _, tp := range lvg.Spec.ThinPools {
		names = append(names, tp.Name)
	}
	slices.Sort(names)
	return names
}

// lscNamesThinLVG reports whether lsc takes a thin pool of the LVMVolumeGroup
// it lists by name.
func lscNamesThinLVG(lsc *slv.LocalStorageClass, lvgName string) bool {
	if lsc.Spec.LVM == nil {
		return false
	}
	return slices.ContainsFunc(lsc.Spec.LVM.LVMVolumeGroups, func(entry slv.LocalStorageClassLVG) bool {
		return entry.Thin != nil && entry.Name == lvgName
	})
}

// classesOfLVG returns a request for every class that a change of lvg may
// concern: the classes with a label selector, the class that created lvg, and
// those that take a thin pool of lvg by name.
func classesOfLVG(lvg *snc.LVMVolumeGroup, lscs []slv.LocalStorageClass) []reconcile.Request {
	// The map runs for the old and the new object of an update, so a group that
	// loses the class label still reaches its class.
	classUID := lvg.Labels[slv.LocalStorageClassUIDLabel]
	reqs := make([]reconcile.Request, 0, len(lscs))
	for i := range lscs {
		lsc := &lscs[i]
		ofClass := classUID != "" && string(lsc.UID) == classUID
		if !lscUsesLabelSelector(lsc) && !ofClass && !lscNamesThinLVG(lsc, lvg.Name) {
			continue
		}
		reqs = append(reqs, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: lsc.Namespace, Name: lsc.Name},
		})
	}
	return reqs
}

// lvgChangesClasses passes the LVMVolumeGroup events a class may depend on.
// Only Create/Delete and label changes affect selector membership, and only the
// pool names in the spec affect the warning about them; the frequent
// status-only updates the agent writes are ignored, otherwise every
// LVMVolumeGroup heartbeat would re-reconcile the LocalStorageClasses.
func lvgChangesClasses() predicate.TypedFuncs[*snc.LVMVolumeGroup] {
	return predicate.TypedFuncs[*snc.LVMVolumeGroup]{
		CreateFunc: func(event.TypedCreateEvent[*snc.LVMVolumeGroup]) bool { return true },
		DeleteFunc: func(event.TypedDeleteEvent[*snc.LVMVolumeGroup]) bool { return true },
		UpdateFunc: func(e event.TypedUpdateEvent[*snc.LVMVolumeGroup]) bool {
			if !reflect.DeepEqual(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) ||
				!slices.Equal(specThinPoolNames(e.ObjectOld), specThinPoolNames(e.ObjectNew)) {
				return true
			}
			// A group of a class with fileDevices joins or leaves the groups
			// new volumes go to as it becomes Ready or goes away.
			_, ofClass := e.ObjectNew.Labels[slv.LocalStorageClassUIDLabel]
			return ofClass && (e.ObjectOld.Status.Phase != e.ObjectNew.Status.Phase ||
				(e.ObjectOld.DeletionTimestamp == nil) != (e.ObjectNew.DeletionTimestamp == nil))
		},
		GenericFunc: func(event.TypedGenericEvent[*snc.LVMVolumeGroup]) bool { return false },
	}
}
