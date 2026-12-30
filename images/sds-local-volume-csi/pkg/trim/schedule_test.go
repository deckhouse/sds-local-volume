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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestSlotsDoNotDependOnTheStart(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	for _, interval := range []time.Duration{10 * time.Minute, 24 * time.Hour, 999 * time.Hour} {
		period := slotPeriod(interval)
		assert.Less(t, period, interval)

		slot := lastSlot("node", "pvc-1", interval, now)
		assert.False(t, slot.After(now))
		assert.Less(t, now.Sub(slot), period)
		assert.True(t, slot.Equal(lastSlot("node", "pvc-1", interval, slot)))
		assert.True(t, slot.Equal(lastSlot("node", "pvc-1", interval, slot.Add(period-1))))
		assert.True(t, slot.Add(period).Equal(lastSlot("node", "pvc-1", interval, slot.Add(period))))
	}
}

func TestSlotsAreSpread(t *testing.T) {
	const interval, volumes, buckets = 24 * time.Hour, 2400, 24
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	var count [buckets]int
	for i := range volumes {
		age := now.Sub(lastSlot("node", fmt.Sprintf("pvc-%d", i), interval, now))
		count[int64(age)*buckets/int64(slotPeriod(interval))]++
	}
	for i, n := range count {
		assert.InDelta(t, volumes/buckets, n, 50, "bucket %d", i)
	}
	assert.NotEqual(t, lastSlot("a", "pvc-1", interval, now), lastSlot("b", "pvc-1", interval, now))
}
