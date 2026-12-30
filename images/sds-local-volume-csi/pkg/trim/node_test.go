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

package trim

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testDriver = "local.csi.storage.deckhouse.io"

func stagingOf(volumeID string) string {
	sum := sha256.Sum256([]byte(volumeID))
	return "/var/lib/kubelet/plugins/kubernetes.io/csi/" + testDriver + "/" + hex.EncodeToString(sum[:]) + "/globalmount"
}

// testNode describes one mounted device; the zero value of a field is replaced
// with what a healthy thin volume has.
type testNode struct {
	line  string // the whole mountinfo line
	attrs map[string]string
	pool  string // dm/uuid of the device under the volume
	extra bool   // a second device under the volume
}

func (tn testNode) build(t *testing.T) *node {
	t.Helper()
	root := t.TempDir()
	n := newNode(testDriver)
	n.mountInfo = filepath.Join(root, "mountinfo")
	n.sysfs = root
	require.NoError(t, os.WriteFile(n.mountInfo, []byte(tn.line+"\n"), 0o600))

	vg, lv := strings.Repeat("v", 32), strings.Repeat("l", 32)
	attrs := map[string]string{
		"dm/uuid":                 "LVM-" + vg + lv,
		"dm/name":                 "my--vg-pvc--1",
		"dm/suspended":            "0",
		"ro":                      "0",
		"size":                    "2097152",
		"queue/discard_max_bytes": "65536",
	}
	for k, v := range tn.attrs {
		attrs[k] = v
	}
	if tn.pool == "" {
		tn.pool = "LVM-" + vg + strings.Repeat("p", 32) + "-tpool"
	}
	attrs["slaves/dm-1/dm/uuid"] = tn.pool
	if tn.extra {
		attrs["slaves/dm-2/dm/uuid"] = tn.pool
	}
	for name, value := range attrs {
		if value == "absent" {
			continue
		}
		p := filepath.Join(root, "dev/block/253:7", name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
		require.NoError(t, os.WriteFile(p, []byte(value+"\n"), 0o600))
	}
	return n
}

func mountLine(root, path, options, fsType, superOptions string) string {
	return fmt.Sprintf("42 1 253:7 %s %s %s shared:5 - %s /dev/mapper/my--vg-pvc--1 %s", root, path, options, fsType, superOptions)
}

func TestVolumes(t *testing.T) {
	staging := stagingOf("pvc-1")
	good := mountLine("/", staging, "rw,relatime", "ext4", "rw")
	want := volume{id: "pvc-1", path: staging, dev: "253:7", fsType: "ext4", size: 1 << 30}
	xfs := want
	xfs.fsType = "xfs"

	n := testNode{line: good}.build(t)
	got, err := n.volumes()
	require.NoError(t, err)
	assert.Equal(t, []volume{want}, got)
	byID, err := n.mount(42)
	require.NoError(t, err)
	assert.Equal(t, want, byID)
	_, err = n.mount(43)
	require.ErrorIs(t, err, errSkip)

	got, err = testNode{line: mountLine("/", staging, "rw", "xfs", "rw")}.build(t).volumes()
	require.NoError(t, err)
	assert.Equal(t, []volume{xfs}, got)

	// A suspended device stays in the list, so that its slot is not lost.
	n = testNode{line: good, attrs: map[string]string{"dm/suspended": "1"}}.build(t)
	got, err = n.volumes()
	require.NoError(t, err)
	assert.Equal(t, []volume{want}, got)
	_, err = n.mount(42)
	require.ErrorIs(t, err, errNotNow)

	otherVG := "LVM-" + strings.Repeat("w", 32) + strings.Repeat("p", 32) + "-tpool"
	for name, tn := range map[string]testNode{
		"mount of a pod":        {line: mountLine("/", "/var/lib/kubelet/pods/u/volumes/kubernetes.io~csi/pvc-1/mount", "rw", "ext4", "rw")},
		"another driver":        {line: mountLine("/", strings.Replace(staging, testDriver, "replicated.csi.storage.deckhouse.io", 1), "rw", "ext4", "rw")},
		"another volume":        {line: mountLine("/", stagingOf("pvc-2"), "rw", "ext4", "rw")},
		"a part of a volume":    {line: mountLine("/dir", staging, "rw", "ext4", "rw")},
		"another filesystem":    {line: mountLine("/", staging, "rw", "btrfs", "rw")},
		"read-only mount":       {line: mountLine("/", staging, "ro,relatime", "ext4", "rw")},
		"read-only filesystem":  {line: mountLine("/", staging, "rw", "ext4", "ro")},
		"read-only device":      {line: good, attrs: map[string]string{"ro": "1"}},
		"no discards":           {line: good, attrs: map[string]string{"queue/discard_max_bytes": "0"}},
		"not device-mapper":     {line: good, attrs: map[string]string{"dm/uuid": "absent"}},
		"not LVM":               {line: good, attrs: map[string]string{"dm/uuid": "mpath-360002ac0000000000000000000000001"}},
		"internal LVM device":   {line: good, attrs: map[string]string{"dm/uuid": "LVM-" + strings.Repeat("v", 32) + strings.Repeat("l", 32) + "-cow"}},
		"unreadable size":       {line: good, attrs: map[string]string{"size": "many"}},
		"thick on a partition":  {line: good, pool: "\n"},
		"thick on multipath":    {line: good, pool: "mpath-360002ac0000000000000000000000001"},
		"pool of another group": {line: good, pool: otherVG},
		"two devices under it":  {line: good, extra: true},
	} {
		t.Run(name, func(t *testing.T) {
			n := tn.build(t)
			got, err := n.volumes()
			require.NoError(t, err)
			assert.Empty(t, got)
			_, err = n.mount(42)
			assert.ErrorIs(t, err, errSkip)
		})
	}
}

func TestLVName(t *testing.T) {
	assert.Equal(t, "pvc-1-2", lvName("a--b-pvc--1--2"))
	assert.Equal(t, "pvc", lvName("vg-pvc"))
	assert.Empty(t, lvName("vg"))
	assert.Empty(t, lvName("vg-pool-tpool"))
}

func TestOpenMountNamesItsMount(t *testing.T) {
	p, err := openMount("/proc")
	require.NoError(t, err)
	defer p.close()
	id, err := p.mountID()
	require.NoError(t, err)
	_, err = newNode(testDriver).mount(id)
	require.ErrorIs(t, err, errSkip)
	assert.Contains(t, err.Error(), "/proc is not a staging mount")
}
