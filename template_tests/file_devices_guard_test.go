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
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/releaseutil"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"

	"github.com/deckhouse/sds-common-lib/crdtest"
)

const classUIDLabel = "storage.deckhouse.io/local-storage-class-uid"

var (
	setGVR = schema.GroupVersionResource{Group: "storage.deckhouse.io", Version: "v1alpha1", Resource: "lvmvolumegroupsets"}
	lvgGVR = schema.GroupVersionResource{Group: "storage.deckhouse.io", Version: "v1alpha1", Resource: "lvmvolumegroups"}
)

// The set and the groups a LocalStorageClass with fileDevices keeps can be
// changed through the class only: a larger sizeLimit put on them by hand could
// not be taken back.
func TestFileDevicesGuardPolicies(t *testing.T) {
	env, err := crdtest.Start(crdtest.Options{
		CRDPaths:          []string{"../crds", "../images/controller/test/integration/crds"},
		KubernetesVersion: "1.30.x",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	ctx := context.Background()
	admin, err := kubernetes.NewForConfig(env.Config)
	if err != nil {
		t.Fatal(err)
	}
	users := []string{
		"ordinary-user",
		"system:serviceaccount:d8-sds-local-volume:controller",
		"system:serviceaccount:d8-sds-node-configurator:controller",
	}
	subjects := make([]rbacv1.Subject, 0, len(users))
	for _, u := range users {
		subjects = append(subjects, rbacv1.Subject{Kind: "User", Name: u})
	}
	if _, err := admin.RbacV1().ClusterRoleBindings().Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "file-devices-guard-test"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   subjects,
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, obj := range renderFileDevicesGuard(t) {
		switch o := obj.(type) {
		case *admissionv1.ValidatingAdmissionPolicy:
			_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, o, metav1.CreateOptions{})
		case *admissionv1.ValidatingAdmissionPolicyBinding:
			_, err = admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, o, metav1.CreateOptions{})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	user := dynamicAs(t, env.Config, "ordinary-user")
	controller := dynamicAs(t, env.Config, "system:serviceaccount:d8-sds-local-volume:controller")
	snc := dynamicAs(t, env.Config, "system:serviceaccount:d8-sds-node-configurator:controller")

	set := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.deckhouse.io/v1alpha1", "kind": "LVMVolumeGroupSet",
		"metadata": map[string]any{"name": "lsc-3fa9c0d27e", "labels": map[string]any{classUIDLabel: "uid-1"}},
		"spec": map[string]any{
			"strategy":     "PerNode",
			"nodeSelector": map[string]any{"matchLabels": map[string]any{"role": "worker"}},
			"lvmVolumeGroupTemplate": map[string]any{
				"type": "Local", "actualVGNameOnTheNode": "lsc-3fa9c0d27e",
				"fileDevices": []any{map[string]any{"name": "data", "directory": "/var/lib/deckhouse/sds/file-devices", "sizeLimit": "40%", "allocation": "OnDemand"}},
				"thinPools":   []any{map[string]any{"name": "data", "size": "100%", "allocationLimit": "150%"}},
			},
		},
	}}
	set, err = controller.Resource(setGVR).Create(ctx, set, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("controller CREATE of a set: %v", err)
	}

	raise := func(o *unstructured.Unstructured, path ...string) *unstructured.Unstructured {
		c := o.DeepCopy()
		fds, _, _ := unstructured.NestedSlice(c.Object, path...)
		fds[0].(map[string]any)["sizeLimit"] = "50%"
		_ = unstructured.SetNestedSlice(c.Object, fds, path...)
		return c
	}

	// The policy takes a moment to be picked up. Probed with a dry run: a raise
	// let through before then could not be taken back.
	deadline := time.Now().Add(20 * time.Second)
	var denial error
	for {
		_, denial = user.Resource(setGVR).Update(ctx, raise(set, "spec", "lvmVolumeGroupTemplate", "fileDevices"), metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}})
		if denial != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("an ordinary user raised the sizeLimit of a class's set")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(denial.Error(), "kept by a LocalStorageClass") {
		t.Fatalf("unexpected denial: %v", denial)
	}

	set, _ = controller.Resource(setGVR).Get(ctx, set.GetName(), metav1.GetOptions{})
	relabelled := set.DeepCopy()
	relabelled.SetLabels(map[string]string{classUIDLabel: "uid-2"})
	if _, err := user.Resource(setGVR).Update(ctx, relabelled, metav1.UpdateOptions{}); err == nil {
		t.Error("an ordinary user moved a set to another class")
	}
	annotated := set.DeepCopy()
	annotated.SetAnnotations(map[string]string{"example.com/key": "value"})
	if set, err = user.Resource(setGVR).Update(ctx, annotated, metav1.UpdateOptions{}); err != nil {
		t.Errorf("an annotation is refused: %v", err)
	}
	if set, err = controller.Resource(setGVR).Update(ctx, raise(set, "spec", "lvmVolumeGroupTemplate", "fileDevices"), metav1.UpdateOptions{}); err != nil {
		t.Fatalf("the module's controller is refused: %v", err)
	}

	unmanaged := set.DeepCopy()
	unmanaged.SetName("plain")
	unmanaged.SetResourceVersion("")
	unmanaged.SetLabels(nil)
	unmanaged.SetAnnotations(nil)
	unmanaged, err = user.Resource(setGVR).Create(ctx, unmanaged, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := user.Resource(setGVR).Update(ctx, raise(unmanaged, "spec", "lvmVolumeGroupTemplate", "fileDevices"), metav1.UpdateOptions{}); err != nil {
		t.Errorf("a set of no class is refused: %v", err)
	}

	lvg := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "storage.deckhouse.io/v1alpha1", "kind": "LVMVolumeGroup",
		"metadata": map[string]any{"name": "lsc-3fa9c0d27e-0", "labels": map[string]any{classUIDLabel: "uid-1"}},
		"spec": map[string]any{
			"type": "Local", "local": map[string]any{"nodeName": "n1"}, "actualVGNameOnTheNode": "lsc-3fa9c0d27e",
			"fileDevices": []any{map[string]any{"name": "data", "directory": "/var/lib/deckhouse/sds/file-devices", "sizeLimit": "40%", "allocation": "OnDemand"}},
			"thinPools":   []any{map[string]any{"name": "data", "size": "100%", "allocationLimit": "150%"}},
		},
	}}
	lvg, err = snc.Resource(lvgGVR).Create(ctx, lvg, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("sds-node-configurator CREATE of a group: %v", err)
	}
	if _, err := user.Resource(lvgGVR).Update(ctx, raise(lvg, "spec", "fileDevices"), metav1.UpdateOptions{}); err == nil {
		t.Error("an ordinary user raised the sizeLimit of a class's group")
	}
	if lvg, err = snc.Resource(lvgGVR).Update(ctx, raise(lvg, "spec", "fileDevices"), metav1.UpdateOptions{}); err != nil {
		t.Errorf("sds-node-configurator copying the template is refused: %v", err)
	}
	released := lvg.DeepCopy()
	released.SetLabels(nil)
	if _, err := user.Resource(lvgGVR).Update(ctx, raise(released, "spec", "fileDevices"), metav1.UpdateOptions{}); err == nil {
		t.Error("an ordinary user took a group out of its class and raised its sizeLimit at once")
	}
	if _, err := user.Resource(lvgGVR).Update(ctx, released, metav1.UpdateOptions{}); err == nil {
		t.Error("an ordinary user took a group out of its class")
	}
	if _, err := controller.Resource(lvgGVR).Update(ctx, released, metav1.UpdateOptions{}); err != nil {
		t.Errorf("the module's controller letting go of a group is refused: %v", err)
	}
}

func dynamicAs(t *testing.T, cfg *rest.Config, name string) dynamic.Interface {
	t.Helper()
	c := rest.CopyConfig(cfg)
	c.Impersonate.UserName = name
	cl, err := dynamic.NewForConfig(c)
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

func renderFileDevicesGuard(t *testing.T) []any {
	t.Helper()
	c, err := loader.LoadDir("..")
	if err != nil {
		t.Fatal(err)
	}
	const file = "templates/controller/file-devices-guard.yaml"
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
	var out []any
	for _, manifest := range releaseutil.SplitManifests(rendered[c.Name()+"/"+file]) {
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(manifest), &meta); err != nil {
			t.Fatal(err)
		}
		switch meta.Kind {
		case "ValidatingAdmissionPolicy":
			p := &admissionv1.ValidatingAdmissionPolicy{}
			if err := yaml.Unmarshal([]byte(manifest), p); err != nil {
				t.Fatal(err)
			}
			out = append(out, p)
		case "ValidatingAdmissionPolicyBinding":
			b := &admissionv1.ValidatingAdmissionPolicyBinding{}
			if err := yaml.Unmarshal([]byte(manifest), b); err != nil {
				t.Fatal(err)
			}
			out = append(out, b)
		}
	}
	if len(out) != 4 {
		t.Fatalf("rendered %d policies and bindings, want 4", len(out))
	}
	return out
}
