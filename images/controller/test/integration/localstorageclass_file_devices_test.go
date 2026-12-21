//go:build integration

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

package integration

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	v1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	"github.com/deckhouse/sds-local-volume/images/controller/pkg/controller"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

const (
	celExactlyOne       = "Exactly one of 'lvm' or 'fileDevices' must be set."
	celNoSwitch         = "Switching a class between 'lvm' and 'fileDevices' is not allowed."
	celSizeLimitGrows   = "'fileDevices.sizeLimit' can only be increased."
	celSizeLimitAtLeast = "'fileDevices.sizeLimit' must be at least 1Gi."
)

func fdClass(name, sizeLimit string) *slv.LocalStorageClass {
	return &slv.LocalStorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: slv.LocalStorageClassSpec{
			ReclaimPolicy:     "Delete",
			VolumeBindingMode: "WaitForFirstConsumer",
			FSType:            "ext4",
			FileDevices:       &slv.LocalStorageClassFileDevicesSpec{SizeLimit: sizeLimit},
		},
	}
}

var _ = Describe("LocalStorageClass with fileDevices", func() {
	DescribeTable("CEL on create",
		func(ctx SpecContext, lsc *slv.LocalStorageClass, messages ...string) {
			expectAdmission(createCelLSC(ctx, lsc), messages...)
		},
		Entry("a share", fdClass("cel-fd-share", "40%")),
		Entry("an absolute size", fdClass("cel-fd-abs", "200Gi")),
		Entry("below 1Gi", fdClass("cel-fd-small", "512Mi"), celSizeLimitAtLeast),
		Entry("a share above 90%", fdClass("cel-fd-91", "91%"), "spec.fileDevices.sizeLimit"),
		Entry("lvm and fileDevices", func() *slv.LocalStorageClass {
			l := fdClass("cel-fd-both", "40%")
			l.Spec.LVM = celLSC("x").Spec.LVM
			return l
		}(), celExactlyOne),
		Entry("neither", func() *slv.LocalStorageClass {
			l := fdClass("cel-fd-none", "40%")
			l.Spec.FileDevices = nil
			return l
		}(), celExactlyOne),
	)

	DescribeTable("CEL on update",
		func(ctx SpecContext, lsc *slv.LocalStorageClass, mutate func(*slv.LocalStorageClass), messages ...string) {
			Expect(createCelLSC(ctx, lsc)).To(Succeed())
			expectAdmission(patchCelLSC(ctx, lsc, mutate), messages...)
		},
		Entry("a share raised", fdClass("cel-fd-up-share", "40%"),
			func(l *slv.LocalStorageClass) { l.Spec.FileDevices.SizeLimit = "50%" }),
		Entry("a share lowered", fdClass("cel-fd-down-share", "40%"),
			func(l *slv.LocalStorageClass) { l.Spec.FileDevices.SizeLimit = "30%" }, celSizeLimitGrows),
		Entry("a size lowered", fdClass("cel-fd-down-abs", "200Gi"),
			func(l *slv.LocalStorageClass) { l.Spec.FileDevices.SizeLimit = "100Gi" }, celSizeLimitGrows),
		Entry("a share to a size is left to the nodes", fdClass("cel-fd-form", "40%"),
			func(l *slv.LocalStorageClass) { l.Spec.FileDevices.SizeLimit = "1Ti" }),
		Entry("switched to lvm", fdClass("cel-fd-to-lvm", "40%"),
			func(l *slv.LocalStorageClass) {
				l.Spec.FileDevices = nil
				l.Spec.LVM = celLSC("x").Spec.LVM
			}, celNoSwitch),
	)

	It("creates its LVMVolumeGroupSet and a StorageClass that refers to the class", func(ctx SpecContext) {
		lsc := fdClass("it-fd", "40%")
		Expect(k8sClient.Create(ctx, lsc)).To(Succeed())

		var setName string
		Eventually(func(ctx SpecContext) (string, error) {
			got := &slv.LocalStorageClass{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: lsc.Name}, got); err != nil || got.Status == nil {
				return "", err
			}
			setName = got.Status.LVMVolumeGroupSetName
			return setName, nil
		}).WithContext(ctx).WithTimeout(eventuallyTimeout).WithPolling(eventuallyInterval).Should(HavePrefix("lsc-"))

		set := &snc.LVMVolumeGroupSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: setName}, set)).To(Succeed())
		Expect(set.Spec.LVGTemplate.FileDevices).To(HaveLen(1))
		Expect(set.Spec.LVGTemplate.FileDevices[0].SizeLimit).To(Equal("40%"))
		Expect(set.Spec.LVGTemplate.FileDevices[0].Allocation).To(Equal("OnDemand"))

		Eventually(func(ctx SpecContext) (map[string]string, error) {
			sc := &v1.StorageClass{}
			err := k8sClient.Get(ctx, client.ObjectKey{Name: lsc.Name}, sc)
			return sc.Parameters, err
		}).WithContext(ctx).WithTimeout(eventuallyTimeout).WithPolling(eventuallyInterval).Should(And(
			HaveKeyWithValue(slv.StorageClassLocalStorageClassParameter, lsc.Name),
			HaveKeyWithValue("local.csi.storage.deckhouse.io/lvm-type", controller.LVMThinType),
			Not(HaveKey("local.csi.storage.deckhouse.io/lvm-volume-groups")),
		))

		Expect(k8sClient.Delete(ctx, lsc)).To(Succeed())
		Eventually(func(ctx SpecContext) bool {
			err := k8sClient.Get(ctx, client.ObjectKey{Name: setName}, &snc.LVMVolumeGroupSet{})
			return client.IgnoreNotFound(err) == nil && err != nil
		}).WithContext(ctx).WithTimeout(eventuallyTimeout).WithPolling(eventuallyInterval).Should(BeTrue(), "the set goes with the class")
	})
})
