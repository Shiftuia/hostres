//go:build linux

package inotify

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatcherModifyAndRemove(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "res.slice")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(sub, "cgroup.events")
	if err := os.WriteFile(f, []byte("populated 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	w, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()

	if err := w.Add("res.slice/cgroup.events"); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(f, []byte("populated 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-w.Events():
		if ev.Path != "res.slice/cgroup.events" || ev.Removed {
			t.Fatalf("got %+v, want modify event", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for modify event")
	}

	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-w.Events():
			if ev.Path == "res.slice/cgroup.events" && ev.Removed {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for remove event")
		}
	}
}
