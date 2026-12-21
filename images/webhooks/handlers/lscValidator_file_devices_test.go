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
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/deckhouse/sds-common-lib/logger"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
)

func TestValidateFileDevicesClass(t *testing.T) {
	scheme := apiruntime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1", Labels: map[string]string{slv.CSINodeLabel: "", "role": "worker"}}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n2", Labels: map[string]string{"role": "db"}}},
	).Build()
	class := func(sel *metav1.LabelSelector) *slv.LocalStorageClass {
		return &slv.LocalStorageClass{ObjectMeta: metav1.ObjectMeta{Name: "files"}, Spec: slv.LocalStorageClassSpec{
			FileDevices: &slv.LocalStorageClassFileDevicesSpec{SizeLimit: "40%", NodeSelector: sel},
		}}
	}
	run := func(lsc *slv.LocalStorageClass) (bool, string, []string) {
		res, err := validateFileDevicesClass(context.Background(), logger.NewNop(), cl, lsc, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res.Valid, res.Message, res.Warnings
	}

	if valid, _, warnings := run(class(nil)); !valid || len(warnings) != 0 {
		t.Errorf("every node of the module: valid=%v warnings=%v", valid, warnings)
	}
	if valid, _, warnings := run(class(&metav1.LabelSelector{MatchLabels: map[string]string{"role": "worker"}})); !valid || len(warnings) != 0 {
		t.Errorf("a selector with a node of the module: valid=%v warnings=%v", valid, warnings)
	}
	if valid, _, warnings := run(class(&metav1.LabelSelector{MatchLabels: map[string]string{"role": "db"}})); !valid || len(warnings) != 1 || !strings.Contains(warnings[0], "selects no node") {
		t.Errorf("a selector with no node of the module is admitted with a warning: valid=%v warnings=%v", valid, warnings)
	}
	bad := class(&metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: "Bogus"}}})
	if valid, msg, _ := run(bad); valid || !strings.Contains(msg, "nodeSelector") {
		t.Errorf("an invalid selector is refused: valid=%v msg=%q", valid, msg)
	}
	both := class(nil)
	both.Spec.LVM = &slv.LocalStorageClassLVMSpec{Type: "Thin"}
	if valid, _, _ := run(both); valid {
		t.Error("lvm and fileDevices together are refused")
	}
}
