//go:build !linux

package clock

import (
	"sync"
	"time"
)

// processStart anchors the monotonic boot clock on non-Linux clients via time.Now's monotonic reading.
var processStart = time.Now()

func bootNow() time.Duration {
	d := time.Since(processStart)
	if d < 0 {
		return 0
	}
	return d
}

func timerAtBoot(deadline time.Duration) Timer {
	now := bootNow()
	if deadline <= now {
		ch := make(chan struct{})
		close(ch)
		return closedTimer{ch: ch}
	}
	t := &stdTimer{ch: make(chan struct{})}
	t.timer = time.AfterFunc(deadline-now, func() {
		t.mu.Lock()
		if !t.done {
			t.done = true
			close(t.ch)
		}
		t.mu.Unlock()
	})
	return t
}

type stdTimer struct {
	ch    chan struct{}
	timer *time.Timer
	mu    sync.Mutex
	done  bool
}

func (t *stdTimer) C() <-chan struct{} { return t.ch }

func (t *stdTimer) Stop() {
	t.mu.Lock()
	if !t.done {
		t.done = true
		t.timer.Stop()
	}
	t.mu.Unlock()
}
