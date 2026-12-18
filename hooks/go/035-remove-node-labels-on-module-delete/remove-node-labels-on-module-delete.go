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
	"context"
	"fmt"

	"github.com/deckhouse/module-sdk/pkg"
	"github.com/deckhouse/module-sdk/pkg/registry"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"github.com/deckhouse/sds-common-lib/kubeclient"
	"github.com/deckhouse/sds-common-lib/modulehooks"
)

var _ = registry.RegisterFunc(&pkg.HookConfig{
	OnAfterDeleteHelm: &pkg.OrderedConfig{Order: 20},
}, handlerRemoveNodeLabelsOnModuleDelete)

var nodeLabels = modulehooks.NodeLabels{
	"storage.deckhouse.io/sds-local-volume-need-manual-eviction": "",
	"storage.deckhouse.io/sds-local-volume-node":                 "",
}

func handlerRemoveNodeLabelsOnModuleDelete(ctx context.Context, _ *pkg.HookInput) error {
	cl, err := kubeclient.New(clientgoscheme.AddToScheme)
	if err != nil {
		return fmt.Errorf("initialize Kubernetes client: %w", err)
	}
	return modulehooks.RemoveNodeLabels(ctx, cl, ownsNodeLabel)
}

func ownsNodeLabel(nodeName, key, value string) bool {
	if key == "topology.sds-local-volume-csi/node" {
		return value == nodeName
	}
	return nodeLabels.Owns(nodeName, key, value)
}
