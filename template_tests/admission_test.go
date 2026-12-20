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

	admissionv1 "k8s.io/api/admissionregistration/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"helm.sh/helm/v3/pkg/releaseutil"
	"sigs.k8s.io/yaml"

	"github.com/deckhouse/sds-common-lib/crdtest"
)

const provisioner = "local.csi.storage.deckhouse.io"

func TestStorageClassAdmissionPolicy(t *testing.T) {
	env, err := crdtest.Start(crdtest.Options{CRDPaths: []string{"../crds"}, KubernetesVersion: "1.30.x"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	admin, err := kubernetes.NewForConfig(env.Config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.RbacV1().ClusterRoleBindings().Create(context.Background(), &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "storage-class-admission-test"},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects: []rbacv1.Subject{
			{Kind: "User", Name: "ordinary-user"},
			{Kind: "User", Name: "system:serviceaccount:d8-sds-local-volume:controller"},
			{Kind: "User", Name: "system:serviceaccount:d8-system:deckhouse"},
			{Kind: "User", Name: "dhctl"},
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	policy, binding := renderAdmission(t)
	ctx := context.Background()
	if _, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	user := impersonate(t, env.Config, "ordinary-user")
	controller := impersonate(t, env.Config, "system:serviceaccount:d8-sds-local-volume:controller")
	deckhouse := impersonate(t, env.Config, "system:serviceaccount:d8-system:deckhouse")
	dhctl := impersonate(t, env.Config, "dhctl")
	foreign := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "other-provisioner"}, Provisioner: "example.com/driver"}
	if _, err := user.StorageV1().StorageClasses().Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatalf("unrelated provisioner denied: %v", err)
	}
	foreign.Annotations = map[string]string{"example.com/key": "value"}
	if _, err := user.StorageV1().StorageClasses().Update(ctx, foreign, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("unrelated provisioner UPDATE denied: %v", err)
	}
	if err := user.StorageV1().StorageClasses().Delete(ctx, foreign.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("unrelated provisioner DELETE denied: %v", err)
	}

	blocked := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "must-not-create"}, Provisioner: provisioner}
	deadline := time.Now().Add(20 * time.Second)
	var denial error
	for {
		_, denial = user.StorageV1().StorageClasses().Create(ctx, blocked, metav1.CreateOptions{})
		if denial != nil {
			break
		}
		if err := controller.StorageV1().StorageClasses().Delete(ctx, blocked.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("policy never denied an ordinary user's StorageClass CREATE")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(denial.Error(), "Direct modifications") {
		t.Fatalf("unexpected CREATE denial: %v", denial)
	}

	own := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "managed"}, Provisioner: provisioner}
	own, err = controller.StorageV1().StorageClasses().Create(ctx, own, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("controller CREATE denied: %v", err)
	}
	own.Annotations = map[string]string{"example.com/key": "value"}
	own, err = user.StorageV1().StorageClasses().Update(ctx, own, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("annotation-only UPDATE denied: %v", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*storagev1.StorageClass)
	}{
		{"labels", func(sc *storagev1.StorageClass) { sc.Labels = map[string]string{"example.com/key": "value"} }},
		{"finalizers", func(sc *storagev1.StorageClass) { sc.Finalizers = []string{"example.com/keep"} }},
		{"parameters", func(sc *storagev1.StorageClass) { sc.Parameters = map[string]string{"key": "value"} }},
		{"provisioner", func(sc *storagev1.StorageClass) { sc.Provisioner = "example.com/driver" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := own.DeepCopy()
			tc.change(changed)
			if _, err := user.StorageV1().StorageClasses().Update(ctx, changed, metav1.UpdateOptions{}); err == nil {
				t.Fatal("ordinary user changed a protected field")
			}
		})
	}
	if err := user.StorageV1().StorageClasses().Delete(ctx, own.Name, metav1.DeleteOptions{}); err == nil {
		t.Fatal("ordinary user deleted a managed StorageClass")
	}
	own.Labels = map[string]string{"example.com/key": "value"}
	own, err = deckhouse.StorageV1().StorageClasses().Update(ctx, own, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("Deckhouse exemption denied: %v", err)
	}
	// dhctl destroy deletes every StorageClass after it has removed the
	// webhooks but not the admission policies; Deckhouse's own policies let
	// the dhctl user through, and this one must as well.
	destroyed := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "destroyed"}, Provisioner: provisioner}
	if _, err := controller.StorageV1().StorageClasses().Create(ctx, destroyed, metav1.CreateOptions{}); err != nil {
		t.Fatalf("controller CREATE denied: %v", err)
	}
	if err := dhctl.StorageV1().StorageClasses().Delete(ctx, destroyed.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("dhctl DELETE denied: %v", err)
	}
	if err := controller.StorageV1().StorageClasses().Delete(ctx, own.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("controller DELETE denied: %v", err)
	}
}

func impersonate(t *testing.T, cfg *rest.Config, name string) kubernetes.Interface {
	t.Helper()
	copy := rest.CopyConfig(cfg)
	copy.Impersonate.UserName = name
	client, err := kubernetes.NewForConfig(copy)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func renderAdmission(t *testing.T) (*admissionv1.ValidatingAdmissionPolicy, *admissionv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	c, err := loader.LoadDir("..")
	if err != nil {
		t.Fatal(err)
	}
	c.Templates = slices.DeleteFunc(c.Templates, func(file *chart.File) bool {
		return file.Name != "templates/controller/controller.yaml" && !strings.HasPrefix(file.Name, "templates/_")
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
	var policy *admissionv1.ValidatingAdmissionPolicy
	var binding *admissionv1.ValidatingAdmissionPolicyBinding
	for _, manifest := range releaseutil.SplitManifests(rendered[c.Name()+"/templates/controller/controller.yaml"]) {
		var metadata metav1.TypeMeta
		if err := yaml.Unmarshal([]byte(manifest), &metadata); err != nil {
			t.Fatal(err)
		}
		switch metadata.Kind {
		case "ValidatingAdmissionPolicy":
			if policy != nil {
				t.Fatal("more than one StorageClass policy")
			}
			policy = &admissionv1.ValidatingAdmissionPolicy{}
			if err := yaml.Unmarshal([]byte(manifest), policy); err != nil {
				t.Fatal(err)
			}
		case "ValidatingAdmissionPolicyBinding":
			if binding != nil {
				t.Fatal("more than one StorageClass binding")
			}
			binding = &admissionv1.ValidatingAdmissionPolicyBinding{}
			if err := yaml.Unmarshal([]byte(manifest), binding); err != nil {
				t.Fatal(err)
			}
		}
	}
	if policy == nil || binding == nil {
		t.Fatalf("rendered policy = %v, binding = %v", policy != nil, binding != nil)
	}
	return policy, binding
}
