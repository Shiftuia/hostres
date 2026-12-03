//go:build linux

package inotify

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Shiftuia/hostres/internal/livewait"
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
	case <-livewait.After():
		t.Fatal("timed out waiting for modify event")
	}

	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	deadline := livewait.After()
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

// R6-4: Overflow or a full events channel must trigger the reliable Rescan signal.
func TestR6_4_RescanSignalOnOverflowAndFullChannel(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "cgroup.events")
	if err := os.WriteFile(f, []byte("populated 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	if err := w.Add("cgroup.events"); err != nil {
		t.Fatal(err)
	}

	// Fill the buffered events channel completely, then trigger another event so it cannot fit.
	for range cap(w.events) {
		w.events <- struct {
			Path    string
			Removed bool
		}{Path: "dummy"}
	}
	if err := os.WriteFile(f, []byte("populated 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-w.Rescan():
	case <-livewait.After():
		t.Fatal("expected Rescan signal when events channel was full")
	}

	// Direct overflow signal also triggers Rescan without blocking.
	w.signalRescan()
	select {
	case <-w.Rescan():
	default:
		t.Fatal("expected Rescan signal from signalRescan()")
	}
}
