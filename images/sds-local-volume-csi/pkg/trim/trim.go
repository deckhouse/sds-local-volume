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

// Package trim returns the space freed in the filesystems on thin volumes to
// their thin pools.
//
// Deleting a file only marks its blocks free in the filesystem: the thin pool
// learns about it from a discard. The Trimmer periodically asks the kernel to
// discard the free space of every ext4 and xfs the driver has staged on a thin
// volume, with the FITRIM call fstrim(8) uses.
//
// FITRIM cannot be cancelled from inside a process and may block on a disk that
// does not answer. So a filesystem is trimmed in portions, one at a time on the
// node, each in a goroutine of its own. The CSI calls never wait for more than
// the portion on their own volume, see gate.
package trim

import (
	"context"
	"errors"
	"fmt"
	"time"

	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"golang.org/x/sys/unix"

	"github.com/deckhouse/sds-common-lib/logger"
)

const (
	// scanPeriod is how often the mounts are read.
	scanPeriod = time.Minute
	// hungAfter is when a portion is reported as hung.
	hungAfter = 10 * time.Minute
	// After a portion the trim rests for restFactor times as long as the portion
	// took, so it is in the kernel for a quarter of the time at most, whatever
	// the interval is.
	restFactor = 3
	minRest    = 50 * time.Millisecond
	maxRest    = 10 * time.Minute
)

type result string

const (
	resultSuccess     result = "success"
	resultUnsupported result = "unsupported"
	resultError       result = "error"
	// resultPostponed is a trim that did not finish and starts over later.
	resultPostponed result = "postponed"
)

// state is what the Trimmer remembers about a volume.
type state struct {
	// handled is the time up to which the slots of the volume are dealt with.
	handled time.Time
	// notBefore postpones a volume that could not be trimmed at the moment.
	notBefore time.Time
	// seen is when the volume was last found mounted.
	seen   time.Time
	failed bool
	// pass is the postponed trim to go on with.
	pass *pass
}

// Trimmer trims the filesystems of one node.
type Trimmer struct {
	log      logger.Logger
	metrics  *metrics
	nodeName string
	interval time.Duration
	gate     *gate

	volumes func() ([]volume, error)
	mount   func(id int) (volume, error)
	open    func(path string) (pinned, error)

	states map[string]*state
}

// New returns a Trimmer of the volumes driverName has staged on the node.
func New(log logger.Logger, st metricsstorage.Storage, driverName, nodeName string, interval time.Duration) (*Trimmer, error) {
	if interval < slotShiftDivisor {
		return nil, fmt.Errorf("invalid trim interval %s", interval)
	}
	m, err := newMetrics(st)
	if err != nil {
		return nil, err
	}
	n := newNode(driverName)
	return &Trimmer{
		log:      log.Named("trim"),
		metrics:  m,
		nodeName: nodeName,
		interval: interval,
		gate:     newGate(),
		volumes:  n.volumes,
		mount:    n.mount,
		open:     openMount,
		states:   map[string]*state{},
	}, nil
}

// Hold keeps the trim away from the volume until release is called. It waits for
// the portion in progress on this volume, if there is one, but not for longer
// than maxHoldWait.
func (t *Trimmer) Hold(ctx context.Context, volumeID string) (release func(), err error) {
	return t.gate.hold(ctx, volumeID)
}

// Run trims the filesystems until ctx is cancelled. A portion that is in the
// kernel at that moment is not waited for: it ends with the process.
func (t *Trimmer) Run(ctx context.Context) {
	t.log.Info("trimming the filesystems on thin volumes", "interval", t.interval.String())
	missedSince := time.Now().Add(-lookback(t.interval))
	for ctx.Err() == nil {
		volumes, err := t.volumes()
		if err != nil {
			t.log.Error("unable to list the volumes", logger.Err(err))
		} else {
			now := time.Now()
			t.update(volumes, now, missedSince)
			// A volume mounted after the start has not missed anything.
			missedSince = time.Time{}
			if v, ok := t.next(volumes, now); ok {
				t.handle(ctx, v)
				continue
			}
		}
		sleep(ctx, scanPeriod)
	}
}

// update brings the states in line with the mounted volumes. A volume seen for
// the first time is trimmed from its next slot on, or from missedSince if set.
func (t *Trimmer) update(volumes []volume, now, missedSince time.Time) {
	for _, v := range volumes {
		s := t.states[v.id]
		if s == nil {
			s = &state{handled: now}
			if !missedSince.IsZero() {
				s.handled = missedSince
			}
			t.states[v.id] = s
		}
		s.seen = now
	}
	failing := 0
	for id, s := range t.states {
		// The state of an unmounted volume is kept for a while: one that is
		// mounted only now and then is trimmed on the next mount if it has
		// missed its slot.
		if now.Sub(s.seen) > 2*t.interval {
			delete(t.states, id)
			continue
		}
		if s.failed && s.seen.Equal(now) {
			failing++
		}
	}
	t.metrics.failing(failing)
}

// next returns the due volume that was dealt with the longest ago, so that no
// volume is left out when the node cannot keep up with the interval.
func (t *Trimmer) next(volumes []volume, now time.Time) (volume, bool) {
	var best volume
	var bestHandled, bestSlot time.Time
	for _, v := range volumes {
		s := t.states[v.id]
		slot := lastSlot(t.nodeName, v.id, t.interval, now)
		if !slot.After(s.handled) || now.Before(s.notBefore) {
			continue
		}
		if best.id == "" || s.handled.Before(bestHandled) || s.handled.Equal(bestHandled) && slot.Before(bestSlot) {
			best, bestHandled, bestSlot = v, s.handled, slot
		}
	}
	return best, best.id != ""
}

// handle trims the volume and records the outcome.
func (t *Trimmer) handle(ctx context.Context, v volume) {
	log := t.log.With("volumeID", v.id, "fsType", v.fsType)
	start := time.Now()
	s := t.states[v.id]
	if s.pass == nil || s.pass.vol != v {
		slot := lastSlot(t.nodeName, v.id, t.interval, start)
		s.pass = &pass{vol: v, seed: passSeed(v.id, slot)}
	}
	r, err := t.trim(ctx, s.pass)
	if ctx.Err() != nil {
		return
	}
	if r == resultPostponed {
		s.notBefore = time.Now().Add(scanPeriod)
		log.Debug("the trim is postponed", "reason", fmt.Sprint(err))
		return
	}
	// The slot is used up whatever the result is: a failed trim is repeated in
	// the next one, not over and over.
	s.pass = nil
	s.handled = start
	s.failed = r == resultError
	t.metrics.finished(r)
	took := time.Since(start).Round(time.Millisecond).String()
	switch r {
	case resultError:
		log.Error("unable to trim the filesystem", logger.Err(err))
	case resultUnsupported:
		log.Debug("the filesystem cannot be trimmed", "reason", fmt.Sprint(err))
	default:
		log.Info("the filesystem is trimmed", "took", took)
	}
}

// pass is one trim of a whole filesystem. It starts at a portion that depends on
// the slot and wraps around at the end of the device: if the driver never lives
// long enough to finish a pass over a large volume, the parts it does get to are
// different every time.
type pass struct {
	vol  volume
	seed uint64
	// length is the size of a portion, first is the portion the pass starts at,
	// and count is the number of portions. They are set by the first portion.
	length, first, count uint64
	// done is how many portions are behind.
	done uint64
}

// index returns the number of the portion to trim next.
func (p *pass) index() uint64 {
	return (p.first + p.done) % p.count
}

// trim continues the pass until it is complete or cannot go on.
func (t *Trimmer) trim(ctx context.Context, p *pass) (result, error) {
	for {
		began := time.Now()
		err := t.portion(ctx, p)
		// The rest follows the last portion too: the next volume may be due.
		rested := sleep(ctx, min(max(restFactor*time.Since(began), minRest), maxRest))
		switch {
		case err == nil:
			p.done++
		case errors.Is(err, unix.EINVAL) && p.count > 0 && p.index() > 0:
			// The device is larger than the filesystem: go on from the start of
			// the device, or finish if the pass has been there.
			p.done += p.count - p.index()
		case errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTTY), errors.Is(err, unix.EINVAL),
			errors.Is(err, unix.EROFS):
			// EINVAL at the start of the device: the chunk of the thin pool is
			// larger than the filesystem can free at once.
			return resultUnsupported, err
		case errors.Is(err, errSkip), errors.Is(err, errNotNow), errors.Is(err, unix.ENOENT),
			errors.Is(err, context.Canceled):
			return resultPostponed, err
		default:
			return resultError, err
		}
		if p.done >= p.count {
			return resultSuccess, nil
		}
		if !rested {
			return resultPostponed, ctx.Err()
		}
	}
}

// portion trims one portion in a goroutine of its own and waits for it. If the
// call hangs, so does the trim of the whole node: there is never more than one
// such goroutine.
func (t *Trimmer) portion(ctx context.Context, p *pass) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !t.gate.begin(p.vol.id) {
		return fmt.Errorf("%w: the volume is being unmounted or resized", errNotNow)
	}
	// The goroutine works on a copy: it may outlive the wait for it. The buffer
	// lets it finish when nobody waits any more.
	type outcome struct {
		pass pass
		err  error
	}
	cur, done := *p, make(chan outcome, 1)
	go func() {
		defer t.gate.end()
		err := t.trimPortion(&cur)
		done <- outcome{cur, err}
	}()

	timer := time.NewTimer(hungAfter)
	defer timer.Stop()
	for {
		select {
		case o := <-done:
			t.metrics.hung(false)
			*p = o.pass
			return o.err
		case <-timer.C:
			t.metrics.hung(true)
			t.log.Error("a trim call does not return, nothing else is trimmed on the node until it does",
				"volumeID", p.vol.id, "device", p.vol.dev, "after", hungAfter.String())
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// trimPortion opens the staging mount, makes sure it is still the same device
// and still a thin volume of the driver, and trims one portion.
func (t *Trimmer) trimPortion(p *pass) error {
	v := p.vol
	m, err := t.open(v.path)
	if err != nil {
		return err
	}
	defer m.close()

	id, err := m.mountID()
	if err != nil {
		return fmt.Errorf("%w: %w", errSkip, err)
	}
	cur, err := t.mount(id)
	if err != nil {
		return err
	}
	// The size is compared as well: after a resize the pass starts over.
	if cur != v {
		return fmt.Errorf("%w: another filesystem is mounted at %s, or its size has changed", errSkip, v.path)
	}
	if p.count == 0 {
		length, err := m.portion(v.fsType)
		if err != nil {
			return err
		}
		if v.size == 0 {
			return fmt.Errorf("%w: device %s is empty", errSkip, v.dev)
		}
		p.length, p.count = length, (v.size-1)/length+1
		p.first = p.seed % p.count
	}
	return m.trim(p.index()*p.length, p.length)
}

// sleep returns false when ctx is cancelled first.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
