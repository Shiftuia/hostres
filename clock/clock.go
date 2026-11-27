// Package clock provides the wall and boot clocks used by the hostres daemon and client
// (ADR-0001 §2 Clock, §15). Decisions and timers always run on the boot clock; Wall is for
// display timestamps and *_at_ms records only.
package clock

import (
	"sync"
	"time"
)

// Timer fires once the boot clock reaches its deadline.
type Timer interface {
	C() <-chan struct{} // closed once the boot clock reaches the deadline
	Stop()              // after Stop the channel is never closed (unless it already was)
}

// Clock provides separate wall and boot clocks plus boot-clock timers.
type Clock interface {
	Wall() time.Time                      // wall clock: display and *_at_ms columns only
	Boot() time.Duration                  // boot clock (CLOCK_BOOTTIME / CLOCK_MONOTONIC on macOS): decisions
	TimerAt(deadline time.Duration) Timer // fires once Boot() >= deadline; at once if already reached
}

// Real returns the host's real Clock implementation.
func Real() Clock {
	return realClock{}
}

type realClock struct{}

func (realClock) Wall() time.Time {
	return time.Now().UTC()
}

func (realClock) Boot() time.Duration {
	return bootNow()
}

func (c realClock) TimerAt(deadline time.Duration) Timer {
	ch := make(chan struct{})
	now := c.Boot()
	if deadline <= now {
		close(ch)
		return closedTimer{ch: ch}
	}
	rt := &realTimer{
		clk:      c,
		deadline: deadline,
		ch:       ch,
	}
	rt.mu.Lock()
	rt.armLocked(deadline - now)
	rt.mu.Unlock()
	return rt
}

type closedTimer struct {
	ch <-chan struct{}
}

func (t closedTimer) C() <-chan struct{} { return t.ch }
func (closedTimer) Stop()                {}

type realTimer struct {
	clk      realClock
	deadline time.Duration
	ch       chan struct{}

	mu   sync.Mutex
	t    *time.Timer
	done bool
}

func (rt *realTimer) armLocked(d time.Duration) {
	if d <= 0 {
		rt.done = true
		close(rt.ch)
		return
	}
	rt.t = time.AfterFunc(d, rt.onFire)
}

func (rt *realTimer) onFire() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.done {
		return
	}
	now := rt.clk.Boot()
	if now >= rt.deadline {
		rt.done = true
		close(rt.ch)
		return
	}
	rt.armLocked(rt.deadline - now)
}

func (rt *realTimer) C() <-chan struct{} {
	return rt.ch
}

func (rt *realTimer) Stop() {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.done {
		return
	}
	rt.done = true
	if rt.t != nil {
		rt.t.Stop()
	}
}
