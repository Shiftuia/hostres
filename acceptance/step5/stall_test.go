package acceptance_test

// writer_stall. Two deterministic stalls: the test holds the store's writer lock
// (through the public store.Write) while the daemon's writer waits for it, and the test blocks an admission
// meminfo read inside a writer turn. In both only the fake clock moves while the writer is blocked.
//
// The stall seam is the writer lock itself plus writerWaiting, which sees the daemon's writer goroutine inside
// store.Write. The daemon needs no test hook, and the store keeps the method set step 3 pins.

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/store"
)

const writerLoopFn = modulePath + "/daemon.(*Daemon).writerLoop"

// writerWaiting reports whether the daemon's writer goroutine is inside store.Write. While the test holds the
// writer lock, that goroutine can only be waiting for it, and stays so until the test lets go.
func writerWaiting() bool {
	buf := make([]byte, 1<<22)
	n := runtime.Stack(buf, true)
	for g := range strings.SplitSeq(string(buf[:n]), "\n\n") {
		if strings.Contains(g, writerLoopFn+"(") && strings.Contains(g, fakehost.StoreWriteFn+"(") {
			return true
		}
	}
	return false
}

// stallWriter makes one admin switch write wait d on the writer lock, then lets it commit.
func (h *harness) stallWriter(d time.Duration) {
	h.t.Helper()
	held, release, holderDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		holderDone <- h.st.Write(context.Background(), func(store.Tx) error {
			close(held)
			<-release
			return nil
		})
	}()
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	<-held
	done := make(chan error, 1)
	go func() {
		r, err := h.try(h.adm, "POST", "/v1/admin/switches", "",
			map[string]any{"key": "pause_bg", "value": 1, "actor": "cli", "reason_code": "test"})
		if err == nil && r.status != http.StatusOK {
			h.t.Errorf("switch set across the stall: %v", r)
		}
		done <- err
	}()
	eventually(h.t, "the daemon's writer waits for the writer lock", writerWaiting)
	select {
	case err := <-done:
		h.t.Fatalf("the switch write finished while the test held the writer lock (err %v)", err)
	default:
	}
	h.clk.Advance(d)
	close(release)
	released = true
	must(h.t, <-holderDone)
	select {
	case err := <-done:
		must(h.t, err)
	case <-time.After(livenessLimit):
		h.t.Fatal("the stalled switch write did not answer")
	}
}

func (h *harness) expiresAtMs(s sess) int64 {
	h.t.Helper()
	return h.dbInt("SELECT expires_at_ms FROM sessions WHERE id = ?", s.id)
}

func (h *harness) stalls() []map[string]any {
	h.t.Helper()
	return eventsOf(h.events(), "writer_stall")
}

// wantStalls requires n writer_stall events once a later writer turn has been answered: the extension is
// applied before any later work.
func (h *harness) wantStalls(n int) []map[string]any {
	h.t.Helper()
	if r := h.setSwitch("pause_bg", 0); r.status != http.StatusOK {
		h.t.Fatalf("switch: %v", r)
	}
	got := h.stalls()
	if len(got) != n {
		h.t.Fatalf("%d writer_stall events, want %d: %v", len(got), n, got)
	}
	return got
}

func wantStall(t *testing.T, ev map[string]any, stallMs, sessions int64) {
	t.Helper()
	p, _ := ev["payload"].(map[string]any)
	gotMs, _ := p["stall_ms"].(json.Number).Int64()
	gotN, _ := p["sessions_extended"].(json.Number).Int64()
	if ev["severity"] != "warning" || gotMs != stallMs || gotN != sessions {
		t.Fatalf("writer_stall %v, want warning with stall_ms %d and sessions_extended %d", ev, stallMs, sessions)
	}
}

func TestWriterStallExtendsActiveSessions(t *testing.T) {
	for _, m := range []opts{slotsMode(), cgroupMode()} {
		t.Run(string(m.mode), func(t *testing.T) {
			h := newHarness(t, m)
			short := h.open("adhoc", 10, false)
			long := h.open("adhoc", 600, false)
			closed := h.open("adhoc", 600, false)
			h.do(h.cli, "POST", "/v1/sessions/"+closed.id+"/close", closed.secret, "session-close.schema.json",
				map[string]any{"outcome": "success"}, "session.schema.json")
			lease := h.submit(short, leaseReq("L", "work", 2, 0, "none"))
			h.awaitLeaseState(lease, "granted")
			shortExp, longExp, closedExp := h.expiresAtMs(short), h.expiresAtMs(long), h.expiresAtMs(closed)

			h.stallWriter(30 * time.Second) // three times short's TTL

			ev := h.wantStalls(1)[0]
			wantStall(t, ev, 30_000, 2)
			if got := h.expiresAtMs(short); got != shortExp+30_000 {
				t.Fatalf("short session expires_at moved by %d ms, want 30000", got-shortExp)
			}
			if got := h.expiresAtMs(long); got != longExp+30_000 {
				t.Fatalf("long session expires_at moved by %d ms, want 30000", got-longExp)
			}
			if got := h.expiresAtMs(closed); got != closedExp {
				t.Fatal("a closed session was extended")
			}
			// The live deadline moved too: opened at t, TTL 10 s, stall 30 s, so it ends at t + 40 s.
			h.clk.Advance(10*time.Second - time.Millisecond)
			if r := h.heartbeat(long); r.status != http.StatusOK { // a writer turn, so due work has run
				t.Fatalf("heartbeat: %v", r)
			}
			if got := h.sessionState(short.id); got != "active" {
				t.Fatalf("session %s 1 ms before its extended deadline", got)
			}
			h.wantLease(lease, "granted")
			h.clk.Advance(time.Millisecond)
			eventually(t, "expiry at the extended deadline", func() bool {
				return h.sessionState(short.id) == "expired/ttl_elapsed"
			})
			h.wantStalls(1)
			n, _ := h.metrics()["alerts"].(map[string]any)["writer_stall"].(json.Number)
			if n.String() != "1" {
				t.Fatalf("metrics alerts.writer_stall = %q, want 1", n)
			}
		})
	}
}

// A heartbeat sent after the old deadline passed during a stall finds its session alive.
func TestWriterStallNoSessionExpires(t *testing.T) {
	h := newHarness(t, slotsMode())
	a := h.open("adhoc", 10, false)
	b := h.open("adhoc", 10, false)
	h.stallWriter(time.Hour)
	for _, s := range []sess{a, b} {
		if r := h.heartbeat(s); r.status != http.StatusOK {
			t.Fatalf("heartbeat after the stall: %v (no session expires because of the stall, FR-8)", r)
		}
	}
	wantStall(t, h.wantStalls(1)[0], 3_600_000, 2)
	if n := len(eventsOf(h.events(), "session_expired")); n != 0 {
		t.Fatalf("%d sessions expired because of the stall", n)
	}
}

// only a stall longer than 1 s counts.
func TestWriterStallThreshold(t *testing.T) {
	h := newHarness(t, slotsMode())
	s := h.open("adhoc", 600, false)
	exp := h.expiresAtMs(s)
	h.stallWriter(time.Second)
	h.wantStalls(0) // 1000 ms is not longer than 1 s
	if got := h.expiresAtMs(s); got != exp {
		t.Fatalf("a 1000 ms stall moved expires_at by %d ms", got-exp)
	}
	h.stallWriter(1001 * time.Millisecond)
	wantStall(t, h.wantStalls(1)[0], 1001, 1)
	if got := h.expiresAtMs(s); got != exp+1001 {
		t.Fatalf("expires_at moved by %d ms, want 1001", got-exp)
	}
}

// Blocked writer time includes a host read that hangs inside the writer turn, not only the lock wait.
func TestWriterStallInAHostRead(t *testing.T) {
	h := newHarness(t, slotsMode())
	s := h.open("adhoc", 10, false)
	exp := h.expiresAtMs(s)
	gate := h.host.GateProcRead("meminfo")
	t.Cleanup(gate.Release)
	done := make(chan error, 1)
	go func() {
		r, err := h.try(h.cli, "POST", "/v1/leases", s.secret, leaseReq("L", "work", 1, 100, "none"))
		if err == nil && r.status != http.StatusCreated {
			t.Errorf("submit across the stall: %v", r)
		}
		done <- err
	}()
	select {
	case <-gate.Entered:
	case <-time.After(livenessLimit):
		t.Fatal("the submit's pass did not read meminfo")
	}
	h.clk.Advance(25 * time.Second)
	gate.Release()
	must(t, <-done)
	wantStall(t, h.wantStalls(1)[0], 25_000, 1)
	if got := h.expiresAtMs(s); got != exp+25_000 {
		t.Fatalf("expires_at moved by %d ms, want 25000", got-exp)
	}
	if r := h.heartbeat(s); r.status != http.StatusOK {
		t.Fatalf("heartbeat after the stall: %v", r)
	}
}

// Idle time is not a stall: the clock moving between writer turns extends nothing.
func TestWriterIdleTimeIsNoStall(t *testing.T) {
	h := newHarness(t, slotsMode())
	s := h.open("adhoc", 600, false)
	short := h.open("adhoc", 10, false)
	h.clk.Advance(100 * time.Second)
	eventually(t, "ordinary expiry", func() bool { return h.sessionState(short.id) == "expired/ttl_elapsed" })
	if r := h.heartbeat(s); r.status != http.StatusOK {
		t.Fatalf("heartbeat: %v", r)
	}
	h.clk.Advance(500 * time.Second)
	if r := h.heartbeat(s); r.status != http.StatusOK {
		t.Fatalf("heartbeat: %v", r)
	}
	if n := len(h.stalls()); n != 0 {
		t.Fatalf("%d writer_stall events from idle time, want none", n)
	}
}
