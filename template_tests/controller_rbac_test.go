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
	"slices"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/releaseutil"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

// The fake client of the unit tests and envtest's admin both let every
// request through, so a verb missing from the roles of the controller shows
// only on a cluster. These are the requests the controller (with the webhook
// handlers it serves) makes.
func TestControllerRolesCoverItsRequests(t *testing.T) {
	type need struct{ group, resource, verb string }
	every := func(group string, resources []string, verbs ...string) []need {
		var out []need
		for _, r := range resources {
			for _, v := range verbs {
				out = append(out, need{group, r, v})
			}
		}
		return out
	}
	const slv, snap = "storage.deckhouse.io", "snapshot.storage.k8s.io"
	var cluster []need
	cluster = append(cluster, every(slv, []string{"localstorageclasses"}, "get", "list", "watch", "update", "patch")...)
	cluster = append(cluster, every(slv, []string{"localstorageclasses/status"}, "update", "patch")...)
	// Owner references with blockOwnerDeletion, under OwnerReferencesPermissionEnforcement.
	cluster = append(cluster, every(slv, []string{"localstorageclasses/finalizers"}, "update")...)
	cluster = append(cluster, every(slv, []string{"lvmvolumegroupsets"}, "get", "list", "watch", "create", "update", "delete")...)
	cluster = append(cluster, every(slv, []string{"lvmvolumegroups"}, "get", "list", "watch", "create", "update", "delete")...)
	cluster = append(cluster, every(slv, []string{"lvmlogicalvolumes", "lvmlogicalvolumesnapshots"}, "get", "list", "watch", "patch")...)
	cluster = append(cluster, every(snap, []string{"volumesnapshotcontents"}, "get", "list", "watch")...)
	cluster = append(cluster, every("storage.k8s.io", []string{"storageclasses"}, "get", "list", "watch", "create", "update", "patch", "delete")...)
	cluster = append(cluster, every("", []string{"nodes", "persistentvolumes"}, "get", "list", "watch", "patch", "update")...)
	cluster = append(cluster, every("", []string{"persistentvolumeclaims"}, "get", "list")...)
	cluster = append(cluster, every("", []string{"pods"}, "get")...)
	cluster = append(cluster, every("", []string{"events"}, "create", "patch")...)
	cluster = append(cluster, every("events.k8s.io", []string{"events"}, "create", "patch")...)
	var namespaced []need
	namespaced = append(namespaced, every("", []string{"secrets"}, "get", "list", "watch")...)
	namespaced = append(namespaced, every("", []string{"pods"}, "get", "list", "watch", "update")...)
	namespaced = append(namespaced, every("coordination.k8s.io", []string{"leases"}, "get", "list", "watch", "create", "update", "delete")...)

	clusterRole, role := renderControllerRoles(t)
	for _, n := range cluster {
		if !grants(clusterRole.Rules, n.group, n.resource, n.verb) {
			t.Errorf("the ClusterRole %s does not grant %s on %s.%s", clusterRole.Name, n.verb, n.resource, n.group)
		}
	}
	for _, n := range namespaced {
		if !grants(role.Rules, n.group, n.resource, n.verb) {
			t.Errorf("the Role %s does not grant %s on %s.%s", role.Name, n.verb, n.resource, n.group)
		}
	}
}

func grants(rules []rbacv1.PolicyRule, group, resource, verb string) bool {
	for _, r := range rules {
		if (slices.Contains(r.APIGroups, group) || slices.Contains(r.APIGroups, "*")) &&
			(slices.Contains(r.Resources, resource) || slices.Contains(r.Resources, "*")) &&
			(slices.Contains(r.Verbs, verb) || slices.Contains(r.Verbs, "*")) {
			return true
		}
	}
	return false
}

func renderControllerRoles(t *testing.T) (*rbacv1.ClusterRole, *rbacv1.Role) {
	t.Helper()
	c, err := loader.LoadDir("..")
	if err != nil {
		t.Fatal(err)
	}
	const file = "templates/controller/rbac-for-us.yaml"
	c.Templates = slices.DeleteFunc(c.Templates, func(f *chart.File) bool {
		return f.Name != file && !strings.HasPrefix(f.Name, "templates/_")
	})
	values, err := chartutil.ReadValuesFile("testdata/full-values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	renderValues, err := chartutil.ToRenderValues(c, values, chartutil.ReleaseOptions{
		Name: c.Name(), Namespace: "d8-sds-local-volume", IsInstall: true,
	}, chartutil.DefaultCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := engine.Render(c, renderValues)
	if err != nil {
		t.Fatal(err)
	}
	var clusterRole *rbacv1.ClusterRole
	var role *rbacv1.Role
	for _, manifest := range releaseutil.SplitManifests(rendered[c.Name()+"/"+file]) {
		var meta struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(manifest), &meta); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(meta.Metadata.Name, ":controller") && meta.Metadata.Name != "controller" {
			continue
		}
		switch meta.Kind {
		case "ClusterRole":
			clusterRole = &rbacv1.ClusterRole{}
			if err := yaml.Unmarshal([]byte(manifest), clusterRole); err != nil {
				t.Fatal(err)
			}
		case "Role":
			role = &rbacv1.Role{}
			if err := yaml.Unmarshal([]byte(manifest), role); err != nil {
				t.Fatal(err)
			}
		}
	}
	if clusterRole == nil || role == nil {
		t.Fatalf("no ClusterRole or Role of the controller in %s", file)
	}
	return clusterRole, role
}
