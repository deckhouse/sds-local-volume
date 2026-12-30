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
	"fmt"
	"sync"
	"time"
)

// maxHoldWait bounds how long a CSI call waits for a portion that is already in
// the kernel. A portion normally takes well under a second; one that takes longer
// than this is most likely stuck on the disk, and the caller has to retry.
const maxHoldWait = 30 * time.Second

// gate keeps the trim and the CSI calls that unmount or grow a filesystem apart.
//
// A portion holds a descriptor on the staging mount, which makes umount answer
// EBUSY, and on kernels up to 6.1 FITRIM may hit a BUG_ON in ext4 while the
// filesystem is being grown. So such a call takes a hold on its volume: no new
// portion starts under a hold, and the one in progress is waited for.
type gate struct {
	mu    sync.Mutex
	holds map[string]int
	// running is the volume of the portion in progress, done is closed at its end.
	running string
	done    chan struct{}
}

func newGate() *gate {
	return &gate{holds: map[string]int{}}
}

// begin claims the volume for one portion. It fails when the volume is held.
func (g *gate) begin(volumeID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.holds[volumeID] > 0 || g.done != nil {
		return false
	}
	g.running, g.done = volumeID, make(chan struct{})
	return true
}

func (g *gate) end() {
	g.mu.Lock()
	defer g.mu.Unlock()
	close(g.done)
	g.running, g.done = "", nil
}

// hold stops new portions on the volume and waits for the one in progress. The
// caller must call release once it is done; on an error nothing is held.
func (g *gate) hold(ctx context.Context, volumeID string) (release func(), err error) {
	g.mu.Lock()
	g.holds[volumeID]++
	var done chan struct{}
	if g.running == volumeID {
		done = g.done
	}
	g.mu.Unlock()

	release = sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.holds[volumeID]--; g.holds[volumeID] == 0 {
			delete(g.holds, volumeID)
		}
	})
	if done == nil {
		return release, nil
	}

	timer := time.NewTimer(maxHoldWait)
	defer timer.Stop()
	select {
	case <-done:
		return release, nil
	case <-timer.C:
		err = fmt.Errorf("the filesystem of volume %s is being trimmed for longer than %s", volumeID, maxHoldWait)
	case <-ctx.Done():
		err = fmt.Errorf("waiting for the trim of volume %s: %w", volumeID, ctx.Err())
	}
	release()
	return nil, err
}
