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

import (
	"fmt"
	"strings"
)

// ThinPoolsOutsideSpecMessage describes thin pools, given as "<lvg>/<pool>",
// that are on the nodes but not in spec.thinPools of their LVMVolumeGroups. It
// is shared by the webhook, the LocalStorageClass status and the CSI driver, so
// all of them say the same.
func ThinPoolsOutsideSpecMessage(pools []string) string {
	if len(pools) == 0 {
		return ""
	}
	return fmt.Sprintf(
		"thin pools (LVMVolumeGroup/pool) %s are not in spec.thinPools of their LVMVolumeGroups: "+
			"no new volumes are created in such pools, because sds-node-configurator does not extend them and they can run out of space; "+
			"add the pools to spec.thinPools of the LVMVolumeGroups or use pools that are there",
		strings.Join(pools, ", "))
}
