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
	"context"
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/deckhouse/sds-common-lib/logger"
	"github.com/deckhouse/sds-common-lib/monitoring"
)

const gib = 1 << 30

type call struct {
	path          string
	start, length uint64
	at            time.Time
}

// fakeKernel stands for the mounts of a node and for the FITRIM call.
type fakeKernel struct {
	mu      sync.Mutex
	mounted map[string]volume // by path
	calls   []call
	opened  int
	last    string // the path opened last
	// onTrim runs inside the call and may block.
	onTrim func(call) error
}

func (k *fakeKernel) volumes() ([]volume, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []volume
	for _, v := range k.mounted {
		out = append(out, v)
	}
	return out, nil
}

func (k *fakeKernel) open(path string) (pinned, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.mounted[path]; !ok {
		return nil, unix.ENOENT
	}
	k.opened++
	k.last = path
	return &fakeMount{k: k, path: path}, nil
}

func (k *fakeKernel) set(v volume) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.mounted[v.path] = v
}

func (k *fakeKernel) made() []call {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]call(nil), k.calls...)
}

type fakeMount struct {
	k    *fakeKernel
	path string
}

func (m *fakeMount) mountID() (int, error)          { return 42, nil }
func (m *fakeMount) portion(string) (uint64, error) { return gib, nil }

func (m *fakeMount) trim(start, length uint64) error {
	c := call{path: m.path, start: start, length: length, at: time.Now()}
	m.k.mu.Lock()
	m.k.calls = append(m.k.calls, c)
	m.k.mu.Unlock()
	if m.k.onTrim != nil {
		return m.k.onTrim(c)
	}
	return nil
}

func (m *fakeMount) close() {
	m.k.mu.Lock()
	defer m.k.mu.Unlock()
	m.k.opened--
}

type fixture struct {
	*Trimmer
	k       *fakeKernel
	scraped func() string
}

func newFixture(t *testing.T, interval time.Duration, volumes ...volume) *fixture {
	t.Helper()
	st := monitoring.NewStorage()
	tr, err := New(logger.NewNop(), st, testDriver, "node", interval)
	require.NoError(t, err)
	k := &fakeKernel{mounted: map[string]volume{}}
	for _, v := range volumes {
		k.set(v)
	}
	tr.volumes, tr.open = k.volumes, k.open
	tr.mount = func(int) (volume, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		return k.mounted[k.last], nil
	}
	return &fixture{Trimmer: tr, k: k, scraped: func() string {
		w := httptest.NewRecorder()
		st.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		return w.Body.String()
	}}
}

func vol(id string, size uint64) volume {
	return volume{id: id, path: "/staging/" + id, dev: "253:7", fsType: "ext4", size: size}
}

func TestTrimGoesOverTheWholeDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := vol("pvc-1", 2*gib+1)
		f := newFixture(t, time.Hour, v)
		f.k.onTrim = func(call) error {
			time.Sleep(time.Second)
			return nil
		}
		r, err := f.trim(t.Context(), &pass{vol: v})
		require.NoError(t, err)
		assert.Equal(t, resultSuccess, r)
		calls := f.k.made()
		require.Len(t, calls, 3)
		for i, c := range calls {
			assert.Equal(t, uint64(i)*gib, c.start)
			assert.Equal(t, uint64(gib), c.length)
			if i > 0 {
				assert.Equal(t, (1+restFactor)*time.Second, c.at.Sub(calls[i-1].at), "the rest after a portion")
			}
		}
		assert.Zero(t, f.k.opened)
	})
}

func TestTrimResults(t *testing.T) {
	for _, c := range []struct {
		name string
		errs []error
		want result
	}{
		{"filesystem smaller than the device", []error{nil, unix.EINVAL}, resultSuccess},
		{"no support in the device", []error{unix.EOPNOTSUPP}, resultUnsupported},
		{"no support in the filesystem", []error{unix.ENOTTY}, resultUnsupported},
		{"chunk is too large", []error{unix.EINVAL}, resultUnsupported},
		{"remounted read-only", []error{nil, unix.EROFS}, resultUnsupported},
		{"disk error", []error{nil, unix.EIO}, resultError},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				v := vol("pvc-1", 3*gib)
				f := newFixture(t, time.Hour, v)
				f.k.onTrim = func(call) error { return c.errs[len(f.k.made())-1] }
				r, _ := f.trim(t.Context(), &pass{vol: v})
				assert.Equal(t, c.want, r)
				assert.Len(t, f.k.made(), len(c.errs))
				assert.Zero(t, f.k.opened)
			})
		})
	}
}

// Whatever the outcome is, a volume is trimmed once per slot.
func TestFailuresAreNotRepeatedBeforeTheNextSlot(t *testing.T) {
	for _, errno := range []error{nil, unix.EOPNOTSUPP, unix.ENOTTY, unix.EIO} {
		synctest.Test(t, func(t *testing.T) {
			f := newFixture(t, 24*time.Hour, vol("pvc-1", gib))
			f.k.onTrim = func(call) error { return errno }
			ctx, cancel := context.WithCancel(t.Context())
			go f.Run(ctx)
			time.Sleep(10*slotPeriod(24*time.Hour) + 2*scanPeriod)
			cancel()
			synctest.Wait()
			n := len(f.k.made())
			assert.GreaterOrEqual(t, n, 10)
			assert.LessOrEqual(t, n, 12)

			failing := "sds_local_volume_csi_trim_failing_volumes 0"
			if errors.Is(errno, unix.EIO) {
				failing = "sds_local_volume_csi_trim_failing_volumes 1"
			}
			assert.Contains(t, f.scraped(), failing)
		})
	}
}

func TestAnotherVolumeAtThePathIsNotTrimmed(t *testing.T) {
	v := vol("pvc-1", 3*gib)
	for name, change := range map[string]func(*volume){
		"device": func(v *volume) { v.dev = "253:8" },
		"volume": func(v *volume) { v.id = "pvc-2" },
		"type":   func(v *volume) { v.fsType = "xfs" },
		"size":   func(v *volume) { v.size += gib },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFixture(t, time.Hour, v)
				f.k.onTrim = func(call) error {
					other := v
					change(&other)
					f.k.set(other)
					return nil
				}
				r, err := f.trim(t.Context(), &pass{vol: v})
				assert.Equal(t, resultPostponed, r)
				require.ErrorIs(t, err, errSkip)
				assert.Len(t, f.k.made(), 1, "no portion after the change")
				assert.Zero(t, f.k.opened)
			})
		})
	}
}

func TestHoldStopsTheTrimAfterThePortion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := vol("pvc-1", 3*gib)
		f := newFixture(t, time.Hour, v)
		f.k.onTrim = func(call) error {
			time.Sleep(2 * time.Second)
			return nil
		}
		done := make(chan result)
		go func() {
			r, _ := f.trim(t.Context(), &pass{vol: v})
			done <- r
		}()
		time.Sleep(time.Second)
		release, err := f.Hold(t.Context(), v.id)
		require.NoError(t, err)
		assert.Zero(t, f.k.opened, "the descriptor would keep the filesystem busy")
		assert.Equal(t, resultPostponed, <-done)
		assert.Len(t, f.k.made(), 1)
		release()
	})
}

func TestHungCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, 10*time.Minute, vol("pvc-1", gib))
		wake := make(chan struct{})
		f.k.onTrim = func(call) error {
			<-wake
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		finished := make(chan struct{})
		go func() {
			f.Run(ctx)
			close(finished)
		}()
		time.Sleep(10*time.Minute + scanPeriod)
		require.Len(t, f.k.made(), 1)
		assert.Contains(t, f.scraped(), "sds_local_volume_csi_trim_hung 0")

		time.Sleep(5 * time.Hour)
		assert.Contains(t, f.scraped(), "sds_local_volume_csi_trim_hung 1")
		assert.Len(t, f.k.made(), 1, "no more calls while one hangs")

		start := time.Now()
		release, err := f.Hold(t.Context(), "pvc-2")
		require.NoError(t, err)
		release()
		assert.Zero(t, time.Since(start), "other volumes are not affected")
		_, err = f.Hold(t.Context(), "pvc-1")
		require.Error(t, err)

		wake <- struct{}{}
		synctest.Wait()
		assert.Contains(t, f.scraped(), "sds_local_volume_csi_trim_hung 0")

		// The driver does not wait for a hung call to stop.
		time.Sleep(10*time.Minute + scanPeriod)
		require.Len(t, f.k.made(), 2)
		cancel()
		<-finished
		close(wake)
	})
}

func TestCancelStopsNewPortions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := vol("pvc-1", 100*gib)
		f := newFixture(t, time.Hour, v)
		ctx, cancel := context.WithCancel(t.Context())
		f.k.onTrim = func(call) error {
			time.Sleep(time.Second)
			return nil
		}
		time.AfterFunc(1500*time.Millisecond, cancel)
		r, _ := f.trim(ctx, &pass{vol: v})
		assert.Equal(t, resultPostponed, r)
		assert.Len(t, f.k.made(), 1)
	})
}

// The driver lives for less than the interval every time, and the volume is
// still trimmed about once per slot.
func TestShortLivedDriver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval, days = 24 * time.Hour, 10
		k := &fakeKernel{mounted: map[string]volume{}}
		k.set(vol("pvc-1", gib))
		for start := time.Now(); time.Since(start) < days*interval; {
			f := newFixture(t, interval, vol("pvc-1", gib))
			f.k.mu.Lock()
			f.k.calls = k.made()
			f.k.mu.Unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Minute)
			f.Run(ctx)
			cancel()
			k.calls = f.k.made()
			time.Sleep(10 * time.Minute)
		}
		assert.GreaterOrEqual(t, len(k.calls), days-1)
		// A start within an hour after the slot repeats the trim.
		assert.LessOrEqual(t, len(k.calls), 3*(days+1))
	})
}

func TestUpdate(t *testing.T) {
	f := newFixture(t, time.Hour)
	now := time.Now()
	a, b := vol("a", gib), vol("b", gib)

	f.update([]volume{a}, now, now.Add(-time.Minute))
	assert.Equal(t, now.Add(-time.Minute), f.states["a"].handled, "slots missed before the start are looked at")
	f.update([]volume{a, b}, now, time.Time{})
	assert.Equal(t, now, f.states["b"].handled, "a new volume waits for its slot")

	later := now.Add(3 * time.Hour)
	f.update([]volume{b}, later, time.Time{})
	assert.NotContains(t, f.states, "a", "volumes that are gone are forgotten")
	assert.Equal(t, now, f.states["b"].handled)
}

func TestNextTakesTheVolumeThatWaitedLongest(t *testing.T) {
	f := newFixture(t, time.Hour)
	now := time.Now()
	a, b, c := vol("a", gib), vol("b", gib), vol("c", gib)
	f.states = map[string]*state{
		"a": {handled: now.Add(-3 * time.Hour)},
		"b": {handled: now.Add(-4 * time.Hour)},
		"c": {handled: now.Add(-5 * time.Hour), notBefore: now.Add(time.Second)},
	}
	got, ok := f.next([]volume{a, b, c}, now)
	require.True(t, ok)
	assert.Equal(t, "b", got.id)
	_, ok = f.next([]volume{c}, now)
	assert.False(t, ok)
}

func starts(calls []call) []uint64 {
	var out []uint64
	for _, c := range calls {
		out = append(out, c.start/gib)
	}
	return out
}

func TestPassWrapsAround(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := vol("pvc-1", 5*gib)
		f := newFixture(t, time.Hour, v)
		r, err := f.trim(t.Context(), &pass{vol: v, seed: 8})
		require.NoError(t, err)
		assert.Equal(t, resultSuccess, r)
		assert.Equal(t, []uint64{3, 4, 0, 1, 2}, starts(f.k.made()))

		// The filesystem ends after two portions, before the start of the pass.
		f = newFixture(t, time.Hour, v)
		f.k.onTrim = func(c call) error {
			if c.start >= 2*gib {
				return unix.EINVAL
			}
			return nil
		}
		r, err = f.trim(t.Context(), &pass{vol: v, seed: 8})
		require.NoError(t, err)
		assert.Equal(t, resultSuccess, r)
		assert.Equal(t, []uint64{3, 0, 1, 2}, starts(f.k.made()))
	})
}

func TestPostponedPassGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		v := vol("pvc-1", 4*gib)
		f := newFixture(t, time.Hour, v)
		p := &pass{vol: v}
		held := make(chan func(), 1)
		f.k.onTrim = func(call) error {
			if len(f.k.made()) == 2 {
				// A hold waits for the portion, so it is taken aside.
				go func() {
					release, err := f.Hold(t.Context(), v.id)
					assert.NoError(t, err)
					held <- release
				}()
				time.Sleep(time.Second)
			}
			return nil
		}
		r, _ := f.trim(t.Context(), p)
		assert.Equal(t, resultPostponed, r)
		(<-held)()
		r, _ = f.trim(t.Context(), p)
		assert.Equal(t, resultSuccess, r)
		assert.Equal(t, []uint64{0, 1, 2, 3}, starts(f.k.made()))
	})
}

// A pass over the volume takes longer than the driver ever lives.
func TestShortLivedDriverReachesTheWholeVolume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const portions = 40
		seen := map[uint64]bool{}
		for range 24 * 60 {
			f := newFixture(t, 24*time.Hour, vol("pvc-1", portions*gib))
			f.k.onTrim = func(call) error {
				time.Sleep(30 * time.Second)
				return nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Minute)
			f.Run(ctx)
			cancel()
			synctest.Wait()
			for _, i := range starts(f.k.made()) {
				seen[i] = true
			}
			time.Sleep(10 * time.Minute)
		}
		assert.Len(t, seen, portions)
	})
}

func TestRestBetweenVolumes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, time.Hour, vol("pvc-1", gib), vol("pvc-2", gib))
		f.k.onTrim = func(call) error {
			time.Sleep(10 * time.Second)
			return nil
		}
		now := time.Now()
		f.states = map[string]*state{"pvc-1": {handled: now.Add(-3 * time.Hour)}, "pvc-2": {handled: now.Add(-2 * time.Hour)}}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		f.Run(ctx)
		calls := f.k.made()
		require.GreaterOrEqual(t, len(calls), 2)
		assert.NotEqual(t, calls[0].path, calls[1].path)
		assert.Equal(t, (1+restFactor)*10*time.Second, calls[1].at.Sub(calls[0].at))
	})
}
