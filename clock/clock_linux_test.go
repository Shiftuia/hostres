//go:build linux

package clock

import (
	"errors"
	"runtime"
	"testing"
	"time"
)

func TestLinuxBootSchedulerSingleGoroutineAndOrder(t *testing.T) {
	c := Real()
	// Warm up the singleton scheduler once before measuring baseline goroutines.
	warm := c.TimerAt(c.Boot() + 5*time.Millisecond)
	<-warm.C()

	baseGoroutines := runtime.NumGoroutine()
	base := c.Boot()

	const total = 100
	timers := make([]Timer, total)
	for i := range total {
		// Stagger deadlines between 15ms and 65ms.
		d := time.Duration(15+(i%50)) * time.Millisecond
		timers[i] = c.TimerAt(base + d)
	}

	during := runtime.NumGoroutine()
	if delta := during - baseGoroutines; delta > 4 {
		t.Fatalf("goroutines grew by %d for %d active timers (base=%d during=%d); want O(1) single-goroutine scheduler",
			delta, total, baseGoroutines, during)
	}

	// Cancel every odd timer; even timers must fire, odd timers must never fire.
	for i := 1; i < total; i += 2 {
		timers[i].Stop()
	}
	for i := 0; i < total; i += 2 {
		select {
		case <-timers[i].C():
		case <-time.After(2 * time.Second):
			t.Fatalf("timer %d did not fire", i)
		}
	}
	for i := 1; i < total; i += 2 {
		select {
		case <-timers[i].C():
			t.Fatalf("stopped timer %d fired", i)
		default:
		}
	}
}

func TestLinuxBootSchedulerFallbackNeverPanics(t *testing.T) {
	s := newBootScheduler(bootNow, func() (int, int, error) {
		return -1, -1, errors.New("injected timerfd_create failure")
	})
	defer s.close()

	if s.useTimerfd {
		t.Fatal("expected fallback mode when timerfd_create fails")
	}

	// Already-due timer fires at once.
	imm := s.timerAt(bootNow())
	select {
	case <-imm.C():
	case <-time.After(time.Second):
		t.Fatal("immediate fallback timer did not fire")
	}

	// Future timers fire in order; stopped timer never fires.
	base := bootNow()
	tLate := s.timerAt(base + 45*time.Millisecond)
	tEarly := s.timerAt(base + 15*time.Millisecond)
	tStopped := s.timerAt(base + 25*time.Millisecond)
	tStopped.Stop()

	select {
	case <-tEarly.C():
	case <-time.After(2 * time.Second):
		t.Fatal("early fallback timer did not fire")
	}
	select {
	case <-tLate.C():
	case <-time.After(2 * time.Second):
		t.Fatal("late fallback timer did not fire")
	}
	select {
	case <-tStopped.C():
		t.Fatal("stopped fallback timer fired")
	default:
	}
}
