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

package hooks_common

import (
	"testing"

	"github.com/deckhouse/module-sdk/pkg/registry"
)

func TestNodeLabelCleanup(t *testing.T) {
	hooks := registry.Registry().ModuleHooks()
	if len(hooks) != 1 || hooks[0].Config.OnAfterDeleteHelm == nil || hooks[0].Config.OnAfterDeleteHelm.Order <= 10 {
		t.Fatal("expected node label cleanup after the finalizer hook")
	}
	for _, tc := range []struct {
		key, value string
		want       bool
	}{
		{"storage.deckhouse.io/sds-local-volume-node", "", true},
		{"storage.deckhouse.io/sds-local-volume-node", "manual", false},
		{"storage.deckhouse.io/sds-local-volume-need-manual-eviction", "", true},
		{"storage.deckhouse.io/sds-local-volume-need-manual-eviction", "manual", false},
		{"topology.sds-local-volume-csi/node", "worker", true},
		{"topology.sds-local-volume-csi/node", "other-node", false},
		{"storage.deckhouse.io/sds-replicated-volume-node", "", false},
		{"topology.kubernetes.io/zone", "a", false},
	} {
		if got := ownsNodeLabel("worker", tc.key, tc.value); got != tc.want {
			t.Errorf("%s=%q: got %t, want %t", tc.key, tc.value, got, tc.want)
		}
	}
}
