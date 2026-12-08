package acceptance_test

// bind_peer=true. The daemon takes the peer from the socket,
// reads its start ticks from ProcFS and watches it through the PidWatcher port.

import (
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
)

// exitPeer ends the test process as the daemon's PidWatcher sees it and moves the clock by the 1 s peer-exit bound.
func (h *harness) exitPeer() {
	h.host.ExitPid(fakehost.SelfPID)
	h.clk.Advance(time.Second)
}

func (h *harness) awaitSession(s sess, want string) {
	h.t.Helper()
	eventually(h.t, "session "+want, func() bool { return h.sessionState(s.id) == want })
}

// wantOneExpiry checks the one session_expired event of s and its reason.
func (h *harness) wantOneExpiry(s sess, reason string) {
	h.t.Helper()
	var n int
	for _, e := range eventsOf(h.events(), "session_expired") {
		if e["session_id"] != s.id {
			continue
		}
		n++
		p, _ := e["payload"].(map[string]any)
		if p["end_reason"] != reason || p["bind_peer"] != true {
			h.t.Fatalf("session_expired payload %v, want end_reason %s and bind_peer true", p, reason)
		}
	}
	if n != 1 {
		h.t.Fatalf("%d session_expired events, want exactly one", n)
	}
}

func (h *harness) wantSessionEnded(s sess, reason string) {
	h.t.Helper()
	r := h.heartbeat(s)
	if r.status != http.StatusGone || r.obj["code"] != "session_ended" || r.obj["session_end_reason"] != reason {
		h.t.Fatalf("heartbeat of an ended session: %v, want 410 session_ended (%s)", r, reason)
	}
}

func TestPeerBoundOpen(t *testing.T) {
	for _, m := range []opts{slotsMode(), cgroupMode()} {
		t.Run(string(m.mode), func(t *testing.T) {
			h := newHarness(t, m)
			s := h.open("adhoc", 60, true)
			if got := h.dbInt("SELECT bind_peer FROM sessions WHERE id = ?", s.id); got != 1 {
				t.Fatalf("stored bind_peer = %d", got)
			}
			if pid, ticks := h.dbInt("SELECT peer_pid FROM sessions WHERE id = ?", s.id),
				h.dbInt("SELECT peer_start_ticks FROM sessions WHERE id = ?", s.id); pid != int64(fakehost.SelfPID) || ticks != fakehost.SelfTicks {
				t.Fatalf("stored peer (%d, %d), want the socket caller (%d, %d) from SO_PEERCRED/SO_PEERPIDFD and ProcFS",
					pid, ticks, fakehost.SelfPID, fakehost.SelfTicks)
			}
			if !slices.Contains(h.host.PidOpens(), fakehost.PidOpen{Pid: fakehost.SelfPID, Ticks: fakehost.SelfTicks}) {
				t.Fatalf("PidWatcher.Open calls %v, want one for (%d, %d)", h.host.PidOpens(), fakehost.SelfPID, fakehost.SelfTicks)
			}
			opened := eventsOf(h.events(), "session_opened")
			if len(opened) != 1 || opened[0]["payload"].(map[string]any)["bind_peer"] != true {
				t.Fatalf("session_opened events %v, want one with bind_peer true", opened)
			}
			if r := h.heartbeat(s); r.status != http.StatusOK {
				t.Fatalf("heartbeat of a live peer-bound session: %v", r)
			}
		})
	}
	t.Run("tenant rule still applies", func(t *testing.T) {
		h := newHarness(t, slotsMode())
		body := openBody("client-a", 60, true)
		body["tenant_token"] = clientCToken
		if r := h.openRaw(body); r.status != http.StatusUnauthorized {
			t.Fatalf("bind_peer open with a wrong tenant token: %v, want 401 (FR-2)", r)
		}
		s := h.open("client-a", 60, true)
		if got := h.sessionState(s.id); got != "active" {
			t.Fatalf("session %s", got)
		}
	})
}

// A peer that cannot be verified opens no session (fail closed).
func TestPeerVerificationFailsClosed(t *testing.T) {
	cases := map[string]func(*harness){
		"pidfd refuses the process": func(h *harness) { h.host.ExitPid(fakehost.SelfPID) },
		"start ticks differ": func(h *harness) {
			h.host.SetPidTicks(fakehost.SelfPID, fakehost.SelfTicks+1)
		},
		"proc stat unreadable": func(h *harness) {
			h.host.SetProc(strconv.Itoa(fakehost.SelfPID)+"/stat", nil)
		},
	}
	for name, breakPeer := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, slotsMode())
			breakPeer(h)
			r := h.openRaw(openBody("adhoc", 60, true))
			if r.status < 400 || r.obj["code"] == nil {
				t.Fatalf("open with an unverifiable peer: %v, want an error", r)
			}
			if f, _ := r.obj["field_errors"].([]any); len(f) == 1 {
				if fe, _ := f[0].(map[string]any); fe["keyword"] == "unsupported" {
					t.Fatalf("bind_peer is still rejected as unsupported (D-070 ends in step 5): %v", r)
				}
			}
			if n := h.dbInt("SELECT count(*) FROM sessions"); n != 0 {
				t.Fatalf("%d session rows after a refused open", n)
			}
			// Control: an unbound session still opens.
			h.open("adhoc", 60, false)
		})
	}
}

func TestPeerExitSlots(t *testing.T) {
	h := newHarness(t, slotsMode())
	bound := h.open("adhoc", 600, true)
	other := h.open("adhoc", 600, false) // same process, not bound
	held := h.submit(bound, leaseReq("held", "work", 12, 0, "none"))
	waiting := h.submit(bound, leaseReq("waiting", "work", 1, 0, "none"))
	next := h.submit(other, leaseReq("next", "work", 4, 0, "none"))
	h.wantLease(held, "granted")
	h.wantLease(next, "queued")

	h.exitPeer()
	h.awaitSession(bound, "expired/peer_exited")
	h.awaitLeaseState(held, "expired/session_expired")
	h.awaitLeaseState(waiting, "cancelled/session_expired")
	h.awaitLeaseState(next, "granted")
	h.wantOneExpiry(bound, "peer_exited")
	h.wantSessionEnded(bound, "peer_exited")
	if got := h.sessionState(other.id); got != "active" {
		t.Fatalf("the unbound session of the same process is %s, want active", got)
	}
}

func TestPeerExitCgroup(t *testing.T) {
	h := newHarness(t, cgroupMode())
	bound := h.open("adhoc", 600, true)
	empty := h.submit(bound, leaseReq("empty", "work", 2, 0, "none"))
	busy := h.submit(bound, leaseReq("busy", "work", 10, 0, "none"))
	waiting := h.submit(bound, leaseReq("waiting", "work", 1, 0, "none"))
	h.awaitLeaseState(empty, "granted")
	h.awaitLeaseState(busy, "granted")
	h.host.PlaceUnit(leaseSlice("work", busy), "payload.service")

	h.exitPeer()
	h.awaitSession(bound, "expired/peer_exited")
	h.awaitLeaseState(empty, "expired/session_expired")
	h.awaitLeaseState(waiting, "cancelled/session_expired")
	h.awaitLeaseState(busy, "draining/session_expired") // populated: charged until the slice empties
	h.host.UnitExits(leaseSlice("work", busy), "payload.service")
	h.awaitLeaseState(busy, "expired/session_expired")
	h.wantOneExpiry(bound, "peer_exited")
}

// Peer binding does not replace the TTL, and the first reason is final.
func TestPeerBindingAndTTL(t *testing.T) {
	t.Run("TTL first", func(t *testing.T) {
		h := newHarness(t, slotsMode())
		s := h.open("adhoc", 10, true)
		witness := h.open("adhoc", 600, true)
		h.clk.Advance(10 * time.Second)
		h.awaitSession(s, "expired/ttl_elapsed")
		h.exitPeer()
		h.awaitSession(witness, "expired/peer_exited") // the exit has reached the writer
		h.wantSessionEnded(s, "ttl_elapsed")
		h.wantOneExpiry(s, "ttl_elapsed")
	})
	t.Run("closed first", func(t *testing.T) {
		h := newHarness(t, slotsMode())
		s := h.open("adhoc", 60, true)
		witness := h.open("adhoc", 600, true)
		r := h.do(h.cli, "POST", "/v1/sessions/"+s.id+"/close", s.secret, "session-close.schema.json",
			map[string]any{"outcome": "success"}, "session.schema.json")
		if r.status != http.StatusOK {
			t.Fatalf("close: %v", r)
		}
		h.exitPeer()
		h.awaitSession(witness, "expired/peer_exited") // the exit has reached the writer
		if got := h.sessionState(s.id); got != "closed/client_close" {
			t.Fatalf("session %s", got)
		}
		for _, e := range eventsOf(h.events(), "session_expired") {
			if e["session_id"] == s.id {
				t.Fatalf("session_expired after a close: %v", e)
			}
		}
	})
}

// startup reopens the pidfd from pid and start ticks.
func TestPeerBoundRestart(t *testing.T) {
	t.Run("live peer keeps its session and is watched again", func(t *testing.T) {
		h := newHarness(t, slotsMode())
		s := h.open("adhoc", 60, true)
		id := h.submit(s, leaseReq("L", "work", 2, 0, "none"))
		h.stop()
		before := len(h.host.PidOpens())
		h.clk.Advance(time.Second)
		h.start()
		if got := h.host.PidOpens()[before:]; !slices.Contains(got, fakehost.PidOpen{Pid: fakehost.SelfPID, Ticks: fakehost.SelfTicks}) {
			t.Fatalf("PidWatcher.Open calls of the restart %v, want (%d, %d)", got, fakehost.SelfPID, fakehost.SelfTicks)
		}
		if r := h.heartbeat(s); r.status != http.StatusOK {
			t.Fatalf("heartbeat after restart: %v", r)
		}
		h.wantLease(id, "granted")
		h.exitPeer()
		h.awaitSession(s, "expired/peer_exited")
		h.awaitLeaseState(id, "expired/session_expired")
		h.wantOneExpiry(s, "peer_exited")
	})
	t.Run("peer gone while the daemon was down", func(t *testing.T) {
		h := newHarness(t, slotsMode())
		s := h.open("adhoc", 60, true)
		id := h.submit(s, leaseReq("L", "work", 2, 0, "none"))
		h.stop()
		h.host.ExitPid(fakehost.SelfPID)
		h.start()
		h.clk.Advance(time.Second)
		h.awaitSession(s, "expired/peer_exited")
		h.awaitLeaseState(id, "expired/session_expired")
	})
}

// peer expiry waits for phase B, both for a peer verified in phase A and exiting afterwards.
func TestPeerExitDuringRecovery(t *testing.T) {
	h := newHarness(t, cgroupMode())
	s := h.open("adhoc", 600, true)
	id := h.submit(s, leaseReq("L", "work", 2, 0, "none"))
	h.awaitLeaseState(id, "granted")
	h.stop()
	h.host.SetDown(true)
	h.clk.Advance(time.Second)
	h.start()

	h.exitPeer()
	// The exit is recorded durably and its ending waits for phase B; an ending before phase B also stops the wait.
	eventually(t, "the peer exit recorded", func() bool {
		return h.dbInt("SELECT count(*) FROM sessions WHERE id = ? AND (state != 'active' OR pending_end_reason IS NOT NULL)", s.id) == 1
	})
	h.wantLease(id, "granted")
	if got := h.sessionState(s.id); got != "active" {
		t.Fatalf("session %s before phase B, want the expiry deferred", got)
	}
	if got := h.dbString("SELECT coalesce(pending_end_reason, '') FROM sessions WHERE id = ?", s.id); got != "peer_exited" {
		t.Fatalf("pending_end_reason %q before phase B, want peer_exited", got)
	}
	h.restoreDBus()
	h.clk.Advance(time.Second)
	h.awaitSession(s, "expired/peer_exited")
	h.awaitLeaseState(id, "expired/session_expired")
	h.wantOneExpiry(s, "peer_exited")
}
