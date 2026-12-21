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

package utils

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	apiruntime "k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/deckhouse/sds-common-lib/logger"
	slv "github.com/deckhouse/sds-local-volume/api/v1alpha1"
	snc "github.com/deckhouse/sds-node-configurator/api/v1alpha1"
)

func TestLVMVolumeGroupsOfLocalStorageClass(t *testing.T) {
	ctx := context.Background()
	scheme := apiruntime.NewScheme()
	require.NoError(t, slv.AddToScheme(scheme))
	require.NoError(t, snc.AddToScheme(scheme))
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&slv.LocalStorageClass{
			ObjectMeta: metav1.ObjectMeta{Name: "files"},
			Status: &slv.LocalStorageClassStatus{LVMVolumeGroups: []slv.LocalStorageClassLVG{
				{Name: "lsc-3fa9c0d27e-0", Thin: &slv.LocalStorageClassLVMThinPoolSpec{PoolName: "data"}},
				{Name: "lsc-3fa9c0d27e-1", Thin: &slv.LocalStorageClassLVMThinPoolSpec{PoolName: "data"}},
			}},
		},
		&slv.LocalStorageClass{ObjectMeta: metav1.ObjectMeta{Name: "fresh"}},
		&snc.LVMVolumeGroup{ObjectMeta: metav1.ObjectMeta{Name: "lsc-3fa9c0d27e-1"}},
		&snc.LVMVolumeGroup{ObjectMeta: metav1.ObjectMeta{Name: "other"}},
	).Build()

	param, err := LVMVolumeGroupsOfLocalStorageClass(ctx, cl, "files")
	require.NoError(t, err)
	lvgs, pools, err := GetStorageClassLVGsAndParameters(ctx, cl, logger.NewNop(), param)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"lsc-3fa9c0d27e-0": "data", "lsc-3fa9c0d27e-1": "data"}, pools,
		"the same shape as the StorageClass parameter")
	require.Len(t, lvgs, 1, "only the groups that exist")
	assert.Equal(t, "lsc-3fa9c0d27e-1", lvgs[0].Name)

	param, err = LVMVolumeGroupsOfLocalStorageClass(ctx, cl, "fresh")
	require.NoError(t, err)
	assert.Empty(t, param, "a class with no groups yet")

	_, err = LVMVolumeGroupsOfLocalStorageClass(ctx, cl, "gone")
	assert.Error(t, err)
}
