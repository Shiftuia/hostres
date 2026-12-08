package acceptance_test

// The daemon's fake clock (deterministic time): wall and boot clock move only by Advance, and a timer
// fires only when an Advance reaches its deadline.

import (
	"sync"
	"time"

	"github.com/Shiftuia/hostres/clock"
)

// Fake clock start: wall 2026-11-29T08:00:00Z, boot clock 1 h after boot.
var t0Wall = time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)

const t0Boot = time.Hour

type fakeClock struct {
	mu     sync.Mutex
	wall   time.Time
	boot   time.Duration
	timers map[*fakeTimer]struct{}
}

var _ clock.Clock = (*fakeClock)(nil)

func newFakeClock() *fakeClock {
	return &fakeClock{wall: t0Wall, boot: t0Boot, timers: map[*fakeTimer]struct{}{}}
}

type fakeTimer struct {
	c        *fakeClock
	deadline time.Duration
	ch       chan struct{}
	done     bool
}

func (ft *fakeTimer) C() <-chan struct{} { return ft.ch }

func (ft *fakeTimer) Stop() {
	ft.c.mu.Lock()
	defer ft.c.mu.Unlock()
	if !ft.done {
		ft.done = true
		delete(ft.c.timers, ft)
	}
}

func (c *fakeClock) Wall() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *fakeClock) Boot() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot
}

func (c *fakeClock) TimerAt(deadline time.Duration) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	ft := &fakeTimer{c: c, deadline: deadline, ch: make(chan struct{})}
	if deadline <= c.boot {
		ft.done = true
		close(ft.ch)
		return ft
	}
	c.timers[ft] = struct{}{}
	return ft
}

// Advance moves both clocks forward by d and fires the timers that are due.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
	c.boot += d
	for ft := range c.timers {
		if ft.deadline <= c.boot {
			ft.done = true
			close(ft.ch)
			delete(c.timers, ft)
		}
	}
}

// AdvanceToTimerWithin moves both clocks to the earliest armed timer due within d and fires it; with no such
// timer it moves nothing and reports false. A wait for a retry that is not armed yet polls this instead of
// moving the clock blindly, so no unrelated deadline (a session TTL) is crossed while it waits.
func (c *fakeClock) AdvanceToTimerWithin(d time.Duration) bool {
	c.mu.Lock()
	limit := c.boot + d
	next, found := time.Duration(0), false
	for ft := range c.timers {
		if ft.deadline <= limit && (!found || ft.deadline < next) {
			next, found = ft.deadline, true
		}
	}
	step := next - c.boot
	c.mu.Unlock()
	if !found {
		return false
	}
	c.Advance(step)
	return true
}
