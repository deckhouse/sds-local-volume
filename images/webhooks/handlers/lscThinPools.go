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

package handlers

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/slok/kubewebhook/v2/pkg/model"

	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

// reviewThinPools is newThinPoolsOutsideSpec for an admission request.
func reviewThinPools(ar *model.AdmissionReview, lsc *slv.LocalStorageClass, lvgs []snc.LVMVolumeGroup) ([]string, error) {
	var oldLSC *slv.LocalStorageClass
	if ar.Operation == model.OperationUpdate {
		oldLSC = &slv.LocalStorageClass{}
		if err := json.Unmarshal(ar.OldObjectRaw, oldLSC); err != nil {
			return nil, fmt.Errorf("unable to decode the old LocalStorageClass: %w", err)
		}
	}
	return newThinPoolsOutsideSpec(oldLSC, lsc, lvgs)
}

// newThinPoolsOutsideSpec returns "<lvg>/<pool>", sorted, for every thin pool
// that lsc takes, oldLSC did not, and spec.thinPools of the LVMVolumeGroup does
// not list. oldLSC is nil for a class being created.
//
// Only what the update adds counts: a class that already uses such a pool must
// stay editable, and its controller must be able to update it.
func newThinPoolsOutsideSpec(oldLSC, lsc *slv.LocalStorageClass, lvgs []snc.LVMVolumeGroup) ([]string, error) {
	var outside []string
	for i := range lvgs {
		lvg := &lvgs[i]
		used, err := thinPoolsTakenFrom(lsc, lvg)
		if err != nil {
			return nil, err
		}
		if len(used) == 0 {
			continue
		}
		before, err := thinPoolsTakenFrom(oldLSC, lvg)
		if err != nil {
			return nil, err
		}
		for _, pool := range used {
			inSpec := slices.ContainsFunc(lvg.Spec.ThinPools, func(tp snc.LVMVolumeGroupThinPoolSpec) bool { return tp.Name == pool })
			if !inSpec && !slices.Contains(before, pool) {
				outside = append(outside, lvg.Name+"/"+pool)
			}
		}
	}
	slices.Sort(outside)
	return slices.Compact(outside), nil
}

// thinPoolsTakenFrom returns the thin pools of lvg that lsc takes, whether its
// entries name lvg or select it by labels.
func thinPoolsTakenFrom(lsc *slv.LocalStorageClass, lvg *snc.LVMVolumeGroup) ([]string, error) {
	if lsc == nil || lsc.Spec.LVM == nil {
		return nil, nil
	}
	var pools []string
	for _, entry := range lsc.Spec.LVM.LVMVolumeGroups {
		if entry.Thin == nil {
			continue
		}
		selects, err := entrySelects(entry, lvg)
		if err != nil {
			return nil, err
		}
		if selects {
			pools = append(pools, entry.Thin.PoolName)
		}
	}
	return pools, nil
}
