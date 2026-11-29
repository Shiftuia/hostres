// Package clock provides the wall and boot clocks used by the hostres daemon and client
// (docs/ARCHITECTURE.md §4, §9). Decisions and timers always run on the boot clock (Linux
// CLOCK_BOOTTIME; monotonic time.Now on non-Linux clients); Wall is for display timestamps
// and *_at_ms records only.
package clock

import "time"

// Timer fires once the boot clock reaches its deadline.
type Timer interface {
	C() <-chan struct{} // closed once the boot clock reaches the deadline
	Stop()              // after Stop the channel is never closed (unless it already was)
}

// Clock provides separate wall and boot clocks plus boot-clock timers.
type Clock interface {
	Wall() time.Time                      // wall clock: display and *_at_ms columns only
	Boot() time.Duration                  // boot clock (Linux CLOCK_BOOTTIME): decisions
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

func (realClock) TimerAt(deadline time.Duration) Timer {
	return timerAtBoot(deadline)
}

type closedTimer struct {
	ch <-chan struct{}
}

func (t closedTimer) C() <-chan struct{} { return t.ch }
func (closedTimer) Stop()                {}
