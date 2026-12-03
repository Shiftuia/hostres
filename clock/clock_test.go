package clock_test

import (
	"testing"
	"time"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/internal/livewait"
)

func TestRealClockMonotonicAndTimers(t *testing.T) {
	c := clock.Real()
	b1 := c.Boot()
	w1 := c.Wall()
	if w1.IsZero() {
		t.Fatal("Wall returned zero time")
	}

	// Already-reached deadline fires immediately.
	immediate := c.TimerAt(b1)
	select {
	case <-immediate.C():
	case <-time.After(time.Second):
		t.Fatal("immediate TimerAt did not close at once")
	}
	immediate.Stop()

	// Future deadline fires after waiting.
	fut := c.TimerAt(c.Boot() + 20*time.Millisecond)
	select {
	case <-fut.C():
	case <-livewait.After():
		t.Fatal("future TimerAt did not fire")
	}
	if b2 := c.Boot(); b2 < b1 {
		t.Fatalf("Boot went backward: %v < %v", b2, b1)
	}

	// Stopped timer never fires.
	stopped := c.TimerAt(c.Boot() + 30*time.Millisecond)
	stopped.Stop()
	select {
	case <-stopped.C():
		t.Fatal("stopped timer fired")
	case <-time.After(60 * time.Millisecond):
	}
}
