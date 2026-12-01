//go:build realproc && linux

package realproc_test

import (
	"context"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Shiftuia/hostres/adapters/systemd"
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
	wantDBusMemoryHigh(t, l.slice, math.MaxUint64)
	checkFile("memory.high", "max")
	checkFile("memory.max", strconv.Itoa(192<<20))
	checkFile("memory.swap.max", "0")
	checkFile("memory.swap.current", "0")

	// Confirm that resident tmpfs data is not using swap before allowing the write to exceed the ceiling.
	_, err = gate.Write([]byte{1})
	must(t, err)
	await("tmpfs write checkpoint", func() bool { return exists(checkpoint) })
	checkFile("memory.swap.max", "0")
	checkFile("memory.swap.current", "0")
	deadline := time.Now().Add(30 * time.Second)
	_, err = gate.Write([]byte{1})
	must(t, err)
	h.eventually(time.Until(deadline), "a recorded oom_kill during the over-limit tmpfs write", func() bool {
		return h.dbInt("SELECT coalesce((SELECT mem_oom_kills FROM usage_receipts WHERE lease_id = ?), 0)", l.id) > 0
	})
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
}

func wantDBusMemoryHigh(t *testing.T, slice string, want uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	conn, err := systemd.DialUser(ctx)
	must(t, err)
	defer conn.Close()
	props, err := conn.GetUnitProperties(ctx, slice)
	must(t, err)
	if got := props["MemoryHigh"]; got != want {
		t.Fatalf("D-Bus MemoryHigh = %v (%T), want uint64(%d)", got, got, want)
	}
}

func runLeaseMemoryPayload(checkpoint string) error {
	const (
		checkpointMiB = 96
		totalMiB      = 480
	)
	// memfd uses the kernel's tmpfs without relying on the host's /dev/shm mount size.
	fd, err := unix.MemfdCreate("lease-tmpfs", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), "lease-tmpfs")
	defer func() { _ = file.Close() }()
	block := make([]byte, 1<<20)
	writeMiB := func(count int) error {
		var gate [1]byte
		if _, err := io.ReadFull(os.Stdin, gate[:]); err != nil {
			return err
		}
		for range count {
			if _, err := file.Write(block); err != nil {
				return err
			}
		}
		return nil
	}
	if err := writeMiB(checkpointMiB); err != nil {
		return err
	}
	if err := os.WriteFile(checkpoint, nil, 0o600); err != nil {
		return err
	}
	return writeMiB(totalMiB - checkpointMiB)
}
