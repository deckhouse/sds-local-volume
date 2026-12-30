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
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHoldKeepsPortionsAway(t *testing.T) {
	g := newGate()
	first, err := g.hold(t.Context(), "a")
	require.NoError(t, err)
	second, err := g.hold(t.Context(), "a")
	require.NoError(t, err)

	assert.False(t, g.begin("a"))
	first()
	first()
	assert.False(t, g.begin("a"), "the second hold is still there")
	second()
	assert.True(t, g.begin("a"))
	assert.False(t, g.begin("b"), "one portion at a time")
	g.end()
	assert.Empty(t, g.holds)
}

func TestHoldWaitsForThePortion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		require.True(t, g.begin("a"))
		time.AfterFunc(3*time.Second, g.end)

		start := time.Now()
		release, err := g.hold(t.Context(), "b")
		require.NoError(t, err)
		release()
		assert.Zero(t, time.Since(start), "a portion on another volume is not waited for")

		release, err = g.hold(t.Context(), "a")
		require.NoError(t, err)
		assert.Equal(t, 3*time.Second, time.Since(start))
		release()
	})
}

func TestHoldGivesUpOnAHungPortion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGate()
		require.True(t, g.begin("a"))

		start := time.Now()
		_, err := g.hold(t.Context(), "a")
		require.Error(t, err)
		assert.Equal(t, maxHoldWait, time.Since(start))

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err = g.hold(ctx, "a")
		require.ErrorIs(t, err, context.DeadlineExceeded)

		assert.Empty(t, g.holds, "a failed hold is not left behind")
	})
}
