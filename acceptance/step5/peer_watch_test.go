package acceptance_test

// Pinned rule 11, the watch's lifetime: every pidfd PidWatcher.Open hands out is released once its session ends,
// however it ends, so a long-lived client that opens and closes sessions holds none of them; and a watcher that
// stops on its own (Failed) ends the daemon through Fatal() rather than leaving peer exits unseen (INV-2).

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func (h *harness) closeSession(s sess) {
	h.t.Helper()
	r := h.do(h.cli, "POST", "/v1/sessions/"+s.id+"/close", s.secret, "session-close.schema.json",
		map[string]any{"outcome": "success"}, "session.schema.json")
	if r.status != http.StatusOK {
		h.t.Fatalf("close: %v", r)
	}
}

// openWatched opens a bound session and returns it with the index of the pidfd handle its open took.
func (h *harness) openWatched(ttl int) (sess, int) {
	h.t.Helper()
	before := h.host.PidHandleCount()
	s := h.open("adhoc", ttl, true)
	if got := h.host.PidHandleCount(); got != before+1 {
		h.t.Fatalf("%d successful PidWatcher.Open calls for one bound open, want 1", got-before)
	}
	if r := h.heartbeat(s); r.status != http.StatusOK {
		h.t.Fatalf("heartbeat of a live peer-bound session: %v", r)
	}
	if h.host.PidReleased(before) {
		h.t.Fatal("the pidfd of an active peer-bound session was released")
	}
	return s, before
}

func (h *harness) awaitReleased(i int, why string) {
	h.t.Helper()
	eventually(h.t, "pidfd released after "+why, func() bool { return h.host.PidReleased(i) })
}

func TestPeerWatchReleasedWhenSessionEnds(t *testing.T) {
	ends := []struct {
		name string
		end  func(h *harness, s sess)
	}{
		{"client close", func(h *harness, s sess) {
			h.closeSession(s)
			h.awaitSession(s, "closed/client_close")
		}},
		{"ttl elapsed", func(h *harness, s sess) {
			h.clk.Advance(10 * time.Second)
			h.awaitSession(s, "expired/ttl_elapsed")
		}},
		{"peer exit", func(h *harness, s sess) {
			h.exitPeer()
			h.awaitSession(s, "expired/peer_exited")
		}},
	}
	for _, m := range []opts{slotsMode(), cgroupMode()} {
		for _, e := range ends {
			t.Run(string(m.mode)+"/"+e.name, func(t *testing.T) {
				h := newHarness(t, m)
				s, i := h.openWatched(10)
				e.end(h, s)
				h.awaitReleased(i, e.name)
			})
		}
	}
	t.Run("watch reopened by a restart", func(t *testing.T) {
		h := newHarness(t, slotsMode())
		s, _ := h.openWatched(60)
		h.stop()
		before := h.host.PidHandleCount()
		h.start()
		if got := h.host.PidHandleCount(); got != before+1 {
			t.Fatalf("%d successful PidWatcher.Open calls at restart for one live bound session, want 1", got-before)
		}
		if h.host.PidReleased(before) {
			t.Fatal("the pidfd reopened at startup was released while its session is active")
		}
		h.closeSession(s)
		h.awaitReleased(before, "close of a session watched since the restart")
	})
}

// The defect's reachable case: one client process that opens and closes bound sessions repeatedly. Only the
// session that is still active holds a pidfd at the end, whatever the number of sessions before it.
func TestRepeatedPeerSessionsHoldNoPidfds(t *testing.T) {
	h := newHarness(t, slotsMode())
	long, first := h.openWatched(600)
	for range 100 {
		s := h.open("adhoc", 600, true)
		h.closeSession(s)
	}
	eventually(t, "only the active session's pidfd held", func() bool { return h.host.PidsHeld(0) == 1 })
	if h.host.PidReleased(first) {
		t.Fatal("the active session's pidfd was released by the closes of other sessions")
	}
	if r := h.heartbeat(long); r.status != http.StatusOK {
		t.Fatalf("heartbeat of the long-lived bound session: %v", r)
	}
	h.closeSession(long)
	eventually(t, "no pidfd held after the last close", func() bool { return h.host.PidsHeld(0) == 0 })
}

// A failed watcher sees no more peer exits: the daemon exits through Fatal() with the watcher's error, ends no
// session for it, and the next start watches the peers again.
func TestPidWatcherFailureEndsDaemon(t *testing.T) {
	for _, m := range []opts{slotsMode(), cgroupMode()} {
		t.Run(string(m.mode), func(t *testing.T) {
			h := newHarness(t, m)
			s := h.open("adhoc", 600, true)
			injected := errors.New("fake pidfd: poll: invalid argument")
			h.host.FailPids(injected)
			select {
			case err := <-h.d.Fatal():
				if !errors.Is(err, injected) {
					t.Fatalf("Fatal() = %v, want it to wrap the watcher's error %v", err, injected)
				}
			case <-time.After(livenessLimit):
				t.Fatal("a failed PidWatcher did not end the daemon through Fatal()")
			}
			h.stop()
			before := h.host.PidHandleCount()
			h.start()
			if got := h.sessionState(s.id); got != "active" {
				t.Fatalf("session %s after the watcher failed, want active (the failure is no peer exit)", got)
			}
			if r := h.heartbeat(s); r.status != http.StatusOK {
				t.Fatalf("heartbeat after the restart: %v", r)
			}
			if got := h.host.PidHandleCount(); got != before+1 {
				t.Fatalf("%d successful PidWatcher.Open calls at restart, want 1 for the live bound session", got-before)
			}
			h.exitPeer()
			h.awaitSession(s, "expired/peer_exited")
		})
	}
}
