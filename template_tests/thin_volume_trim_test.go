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

package templatetests

import (
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/releaseutil"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
)

// The trim runs only where the variable is set: in the node plugin, and only
// while the setting is on.
func TestThinVolumeTrimInterval(t *testing.T) {
	const name = "THIN_VOLUME_TRIM_INTERVAL"
	for _, c := range []struct {
		enabled bool
		want    string
	}{{true, "90m"}, {false, ""}} {
		workloads := renderCSI(t, map[string]interface{}{"enabled": c.enabled, "interval": "90m"})
		if strings.Contains(workloads["Deployment"], name) {
			t.Errorf("enabled=%t: the CSI controller has %s", c.enabled, name)
		}
		var ds appsv1.DaemonSet
		if err := yaml.Unmarshal([]byte(workloads["DaemonSet"]), &ds); err != nil {
			t.Fatal(err)
		}
		if ds.Name != "csi-node" {
			t.Fatalf("the DaemonSet is %q", ds.Name)
		}
		got := ""
		for _, container := range ds.Spec.Template.Spec.Containers {
			for _, env := range container.Env {
				if env.Name == name && container.Name == "node" {
					got = env.Value
				}
			}
		}
		if got != c.want {
			t.Errorf("enabled=%t: %s is %q, want %q", c.enabled, name, got, c.want)
		}
	}
}

// renderCSI returns the CSI workloads by kind.
func renderCSI(t *testing.T, trim map[string]interface{}) map[string]string {
	t.Helper()
	c, err := loader.LoadDir("..")
	if err != nil {
		t.Fatal(err)
	}
	values, err := chartutil.ReadValuesFile("testdata/full-values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	values["sdsLocalVolume"].(map[string]interface{})["thinVolumeTrim"] = trim
	// Without the registrar image the library renders no DaemonSet.
	digests := map[string]interface{}{"modulesImages": map[string]interface{}{"digests": map[string]interface{}{
		"common": map[string]interface{}{"csiNodeDriverRegistrar130": "sha256:" + strings.Repeat("0", 64)},
	}}}
	values["global"] = chartutil.CoalesceTables(digests, values["global"].(map[string]interface{}))
	renderValues, err := chartutil.ToRenderValues(c, values, chartutil.ReleaseOptions{
		Name: c.Name(), Namespace: "d8-sds-local-volume", IsInstall: true,
	}, chartutil.DefaultCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	const file = "templates/csi/controller.yaml"
	rendered, err := engine.Render(c, renderValues)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, manifest := range releaseutil.SplitManifests(rendered[c.Name()+"/"+file]) {
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := yaml.Unmarshal([]byte(manifest), &meta); err != nil {
			t.Fatal(err)
		}
		if meta.Kind == "Deployment" || meta.Kind == "DaemonSet" {
			out[meta.Kind] = manifest
		}
	}
	return out
}
