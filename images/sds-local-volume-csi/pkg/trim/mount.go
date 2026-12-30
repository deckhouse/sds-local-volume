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
	"fmt"
	"os"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/deckhouse/sds-local-volume/images/sds-local-volume-csi/internal"
)

const (
	fitrim = 0xc0185879 // _IOWR('X', 121, struct fstrim_range)
	// xfsGeometryV1 is the first version of the call, which every kernel has.
	xfsGeometryV1 = 0x80705864 // _IOR('X', 100, struct xfs_fsop_geom_v1)

	// ext4Portion is a multiple of the ext4 block group, 128 MiB with 4 KiB
	// blocks: kernels up to 6.1 mark a group as trimmed even if the range covered
	// only a part of it. The driver formats the volumes itself and never with
	// bigalloc, whose groups may be larger; on such a filesystem a part of the
	// free space would be left for later trims.
	ext4Portion = 1 << 30
)

type fstrimRange struct {
	start, length, minLength uint64
}

type xfsGeometry struct {
	blockSize, rtExtentSize, agBlocks, agCount uint32
	_                                          [24]uint32
}

// pinned is an open staging mount. While it is open, the filesystem cannot be
// unmounted and the device number cannot go to another device.
type pinned interface {
	// mountID is the ID of the mount in mountinfo.
	mountID() (int, error)
	// portion is how much of the filesystem to trim at a time.
	portion(fsType string) (uint64, error)
	// trim discards the free space in the range. The minimum extent is left to
	// the kernel: it takes the discard granularity of the device, which is the
	// chunk of the thin pool.
	trim(start, length uint64) error
	close()
}

type mountFD int

func openMount(path string) (pinned, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return mountFD(fd), nil
}

func (fd mountFD) close() {
	_ = unix.Close(int(fd))
}

func (fd mountFD) mountID() (int, error) {
	info, err := os.ReadFile(fmt.Sprintf("/proc/self/fdinfo/%d", int(fd)))
	if err != nil {
		return 0, err
	}
	for line := range strings.Lines(string(info)) {
		if value, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			return strconv.Atoi(strings.TrimSpace(value))
		}
	}
	return 0, fmt.Errorf("no mnt_id in the descriptor information")
}

// portion returns an allocation group for xfs: kernels up to 6.6 discard a free
// extent whole in every range it overlaps, and an extent never crosses groups.
func (fd mountFD) portion(fsType string) (uint64, error) {
	if fsType != internal.FSTypeXfs {
		return ext4Portion, nil
	}
	var geometry xfsGeometry
	if err := ioctl(int(fd), xfsGeometryV1, unsafe.Pointer(&geometry)); err != nil {
		return 0, fmt.Errorf("read the xfs geometry: %w", err)
	}
	size := uint64(geometry.agBlocks) * uint64(geometry.blockSize)
	if size == 0 {
		return 0, fmt.Errorf("the xfs geometry has an empty allocation group")
	}
	return size, nil
}

func (fd mountFD) trim(start, length uint64) error {
	return ioctl(int(fd), fitrim, unsafe.Pointer(&fstrimRange{start: start, length: length}))
}

func ioctl(fd int, request uintptr, arg unsafe.Pointer) error {
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), request, uintptr(arg)); errno != 0 {
		return errno
	}
	return nil
}
