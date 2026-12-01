//go:build realproc && linux

package realproc_test

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const leaseMemoryPayloadArg = "--lease-memory-payload"

func TestRealLeaseMemoryOOM(t *testing.T) {
	h := newHarness(t)
	payload, err := os.Executable()
	must(t, err)
	checkpoint := filepath.Join(h.dir, "memory-touched")
	cmd := h.hostresRun("--mem", "128", "--", payload, leaseMemoryPayloadArg, checkpoint)
	var output strings.Builder
	cmd.Stdout, cmd.Stderr = &output, &output
	gate, err := cmd.StdinPipe()
	must(t, err)
	must(t, cmd.Start())
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = gate.Close()
		select {
		case <-done:
			return
		default:
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(wait):
			t.Error("hostres run did not exit during cleanup")
		}
	})
	await := func(what string, ready func() bool) {
		t.Helper()
		h.eventually(wait, what, func() bool {
			select {
			case <-done:
				t.Fatalf("hostres run exited before %s: %v\n%s", what, runErr, output.String())
			default:
			}
			return ready()
		})
	}
	await("lease submission", func() bool { return h.dbInt("SELECT count(*) FROM leases") == 1 })
	l := h.lastLease()
	await("lease confirmation", func() bool { return h.confirmed(l.id) })
	checkFile := func(file, want string) {
		t.Helper()
		if got, err := cgroupFile(l.slice, file); err != nil || got != want {
			t.Fatalf("%s = %q (%v), want %q", file, got, err, want)
		}
	}
	checkFile("memory.max", strconv.Itoa(192<<20))
	checkFile("memory.swap.max", "0")
	checkFile("memory.swap.current", "0")

	// Sample the live slice with anonymous pages resident above MemoryHigh, before the OOM ends it.
	_, err = gate.Write([]byte{1})
	must(t, err)
	await("memory pressure checkpoint", func() bool { return exists(checkpoint) })
	checkFile("memory.swap.max", "0")
	checkFile("memory.swap.current", "0")
	_, err = gate.Write([]byte{1})
	must(t, err)
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("hostres run did not exit after exceeding MemoryMax")
	}
	if runErr == nil {
		t.Errorf("hostres run exited successfully after exceeding MemoryMax\n%s", output.String())
	}
	h.eventually(wait, "released after OOM", func() bool { return h.state(l.id) == "released/client_release" })
	if got := h.dbString("SELECT outcome FROM leases WHERE id = ?", l.id); got != "failure" {
		t.Errorf("terminal outcome = %q, want failure", got)
	}
	if got := h.dbInt("SELECT coalesce(mem_max_events, 0) FROM usage_receipts WHERE lease_id = ?", l.id); got < 1 {
		t.Errorf("receipt recorded %d memory.max events, want at least one", got)
	}
	if got := h.dbInt("SELECT coalesce(mem_oom_kills, 0) FROM usage_receipts WHERE lease_id = ?", l.id); got < 1 {
		t.Errorf("receipt recorded %d lease OOM kills, want at least one", got)
	}
}

func runLeaseMemoryPayload(checkpoint string) error {
	const (
		checkpointBytes = 160 << 20
		totalBytes      = 256 << 20
	)
	memory, err := syscall.Mmap(-1, 0, totalBytes, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Munmap(memory) }()
	pageSize := os.Getpagesize()
	touchPages := func(pages []byte) error {
		var gate [1]byte
		if _, err := io.ReadFull(os.Stdin, gate[:]); err != nil {
			return err
		}
		for offset := 0; offset < len(pages); offset += pageSize {
			pages[offset] = 1
		}
		return nil
	}
	if err := touchPages(memory[:checkpointBytes]); err != nil {
		return err
	}
	if err := os.WriteFile(checkpoint, nil, 0o600); err != nil {
		return err
	}
	return touchPages(memory[checkpointBytes:])
}
