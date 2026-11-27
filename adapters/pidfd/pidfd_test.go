//go:build linux

package pidfd

import (
	"os"
	"testing"
)

func TestWatcherSelfAndMismatch(t *testing.T) {
	w, err := New(os.DirFS("/proc"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()

	pid := os.Getpid()
	ticks, err := readStartTicks(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	ch, err := w.Open(pid, ticks)
	if err != nil {
		t.Fatalf("Open(self): %v", err)
	}
	select {
	case <-ch:
		t.Fatal("self exited unexpectedly")
	default:
	}
	if _, err := w.Open(pid, ticks+1); err == nil {
		t.Fatal("expected mismatch error for wrong start ticks")
	}
}
