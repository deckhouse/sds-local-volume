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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	mountutils "k8s.io/mount-utils"

	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/internal"
)

const (
	defaultMountInfo = "/proc/self/mountinfo"
	defaultSysfs     = "/sys"

	// lvUUIDLength is the length of the device-mapper UUID of a logical volume
	// that is visible to users: "LVM-", 32 characters of the volume group and 32
	// of the volume. LVM's internal devices have a suffix after it.
	lvUUIDLength = 4 + 32 + 32
	lvUUIDPrefix = "LVM-"
	// thinPoolSuffix is that suffix for the device thin volumes are mapped to.
	thinPoolSuffix = "-tpool"

	sectorSize = 512
)

// errSkip marks a volume the trim must leave alone.
var errSkip = errors.New("not trimmed")

// errNotNow marks a volume that may be trimmed, but not at the moment.
var errNotNow = errors.New("not trimmed now")

// stagingPath matches the path kubelet stages a volume of a CSI driver at. The
// directory is the SHA-256 of the volume ID.
func stagingPath(driverName string) *regexp.Regexp {
	return regexp.MustCompile(`^/var/lib/kubelet/plugins/kubernetes\.io/csi/` + regexp.QuoteMeta(driverName) + `/([0-9a-f]{64})/globalmount$`)
}

// volume is a mounted filesystem on a thin volume of the driver.
type volume struct {
	id   string
	path string
	// dev is the major:minor number of the device.
	dev    string
	fsType string
	// size is the size of the device in bytes.
	size uint64
}

// node reads what is mounted on the node and what is under it.
type node struct {
	mountInfo string
	sysfs     string
	staging   *regexp.Regexp
}

func newNode(driverName string) *node {
	return &node{mountInfo: defaultMountInfo, sysfs: defaultSysfs, staging: stagingPath(driverName)}
}

// volumes returns the filesystems that may be trimmed. Anything it is not sure
// about is left out.
func (n *node) volumes() ([]volume, error) {
	mounts, err := mountutils.ParseMountInfo(n.mountInfo)
	if err != nil {
		return nil, fmt.Errorf("read the mounts: %w", err)
	}
	// Mounts may be stacked on one path. Only the last one is reachable by it.
	byPath := map[string]mountutils.MountInfo{}
	for _, m := range mounts {
		if n.staging.MatchString(m.MountPoint) {
			byPath[m.MountPoint] = m
		}
	}
	var out []volume
	for _, m := range byPath {
		v, err := n.volume(m)
		if err != nil && !errors.Is(err, errNotNow) {
			continue
		}
		out = append(out, v)
	}
	return out, nil
}

// mount returns the volume mounted by the mount with the given ID, which is how
// the kernel names the mount an open descriptor belongs to.
func (n *node) mount(id int) (volume, error) {
	mounts, err := mountutils.ParseMountInfo(n.mountInfo)
	if err != nil {
		return volume{}, fmt.Errorf("read the mounts: %w", err)
	}
	i := slices.IndexFunc(mounts, func(m mountutils.MountInfo) bool { return m.ID == id })
	if i < 0 {
		return volume{}, fmt.Errorf("%w: mount %d is gone", errSkip, id)
	}
	return n.volume(mounts[i])
}

// volume checks that the mount is a writable ext4 or xfs of a thin volume of the
// driver. It returns the volume together with errNotNow when the only obstacle
// is a temporary one.
func (n *node) volume(m mountutils.MountInfo) (volume, error) {
	match := n.staging.FindStringSubmatch(m.MountPoint)
	if match == nil || m.Root != "/" {
		return volume{}, fmt.Errorf("%w: %s is not a staging mount of the driver", errSkip, m.MountPoint)
	}
	if m.FsType != internal.FSTypeExt4 && m.FsType != internal.FSTypeXfs {
		return volume{}, fmt.Errorf("%w: %s is %s", errSkip, m.MountPoint, m.FsType)
	}
	if slices.Contains(m.MountOptions, "ro") || slices.Contains(m.SuperOptions, "ro") {
		return volume{}, fmt.Errorf("%w: %s is read-only", errSkip, m.MountPoint)
	}

	v := volume{path: m.MountPoint, dev: fmt.Sprintf("%d:%d", m.Major, m.Minor), fsType: m.FsType}
	dir := filepath.Join(n.sysfs, "dev/block", v.dev)

	uuid, err := readAttr(dir, "dm/uuid")
	if err != nil {
		return volume{}, err
	}
	if len(uuid) != lvUUIDLength || !strings.HasPrefix(uuid, lvUUIDPrefix) {
		return volume{}, fmt.Errorf("%w: device %s is not a logical volume", errSkip, v.dev)
	}
	if err := checkThin(dir, uuid); err != nil {
		return volume{}, err
	}
	name, err := readAttr(dir, "dm/name")
	if err != nil {
		return volume{}, err
	}
	// The driver names the logical volume after the volume ID, and kubelet names
	// the staging directory after the hash of the same ID.
	v.id = lvName(name)
	if sum := sha256.Sum256([]byte(v.id)); v.id == "" || hex.EncodeToString(sum[:]) != match[1] {
		return volume{}, fmt.Errorf("%w: device %s (%s) is not the volume staged at %s", errSkip, v.dev, name, m.MountPoint)
	}

	if ro, err := readUint(dir, "ro"); err != nil || ro != 0 {
		return volume{}, errors.Join(fmt.Errorf("%w: device %s is read-only", errSkip, v.dev), err)
	}
	if limit, err := readUint(dir, "queue/discard_max_bytes"); err != nil || limit == 0 {
		return volume{}, errors.Join(fmt.Errorf("%w: device %s does not take discards", errSkip, v.dev), err)
	}
	sectors, err := readUint(dir, "size")
	if err != nil {
		return volume{}, err
	}
	v.size = sectors * sectorSize

	// I/O to a suspended device waits for it to be resumed.
	if suspended, err := readUint(dir, "dm/suspended"); err != nil || suspended != 0 {
		return v, errors.Join(fmt.Errorf("%w: device %s is suspended", errNotNow, v.dev), err)
	}
	return v, nil
}

// checkThin checks that the only device under the logical volume is a thin pool
// of the same volume group.
func checkThin(dir, uuid string) error {
	slaves, err := os.ReadDir(filepath.Join(dir, "slaves"))
	if err != nil {
		return fmt.Errorf("%w: %w", errSkip, err)
	}
	if len(slaves) != 1 {
		return fmt.Errorf("%w: %d devices under the logical volume", errSkip, len(slaves))
	}
	pool, err := readAttr(filepath.Join(dir, "slaves", slaves[0].Name()), "dm/uuid")
	if err != nil {
		return err
	}
	const vgPart = len(lvUUIDPrefix) + 32
	if !strings.HasSuffix(pool, thinPoolSuffix) || !strings.HasPrefix(pool, uuid[:vgPart]) {
		return fmt.Errorf("%w: not a thin volume", errSkip)
	}
	return nil
}

// lvName returns the name of the logical volume from the device-mapper name,
// where a single hyphen separates it from the volume group and the hyphens of
// both are doubled. An empty string means the name does not look like that.
func lvName(dmName string) string {
	const hyphen = "\x00"
	parts := strings.Split(strings.ReplaceAll(dmName, "--", hyphen), "-")
	if len(parts) != 2 {
		return ""
	}
	return strings.ReplaceAll(parts[1], hyphen, "-")
}

func readAttr(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return "", fmt.Errorf("%w: %w", errSkip, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func readUint(dir, name string) (uint64, error) {
	s, err := readAttr(dir, name)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %w", errSkip, name, err)
	}
	return n, nil
}
