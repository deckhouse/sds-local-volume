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
	"encoding/binary"
	"time"
)

// Every volume has its own slots, a fixed distance apart, at an offset that
// depends only on the node and the volume. So the trims of a node, and of the
// nodes among themselves, are spread over the interval, and a restart of the
// driver neither moves them nor starts them all at once.
//
// The slots are a little closer than the interval: with exactly 24 hours between
// them, a node restarted every night at the time of a slot would never trim that
// volume. This way the slot moves by an hour a day.
const slotShiftDivisor = 24

func slotPeriod(interval time.Duration) time.Duration {
	return interval - interval/slotShiftDivisor
}

// lookback is how far back a driver that has just started looks for slots it may
// have missed while it was down or did not finish.
func lookback(interval time.Duration) time.Duration {
	return interval / slotShiftDivisor
}

// lastSlot returns the latest slot of the volume that is not after now.
func lastSlot(node, volumeID string, interval time.Duration, now time.Time) time.Time {
	period := int64(slotPeriod(interval))
	sum := sha256.Sum256([]byte(node + "\x00" + volumeID))
	offset := int64(binary.BigEndian.Uint64(sum[:8]) % uint64(period))
	n := now.UnixNano()
	return time.Unix(0, n-(n-offset)%period)
}

// passSeed picks the place on the volume the trim of the slot starts at.
func passSeed(volumeID string, slot time.Time) uint64 {
	sum := sha256.Sum256(binary.BigEndian.AppendUint64([]byte(volumeID+"\x00"), uint64(slot.UnixNano())))
	return binary.BigEndian.Uint64(sum[:8])
}
