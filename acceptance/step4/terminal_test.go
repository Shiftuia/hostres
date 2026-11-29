package acceptance_test

// S-11 in cgroup mode, the draining paths included: every transition from a holding state to a terminal one
// carries usage equal to the lease view's, read once from the slice; a failed commit of that transition leaves
// nothing visible; no other transition carries usage.

import (
	"net/http"
	"testing"
	"time"
)

// TestS11TerminalEventsCarryUsage: S-11 steps 1–2 with draining (steps 3–4 are step 3's and unchanged).
// Spec: docs/SPEC.md (Leases), S-11; FR-26, FR-65, FR-87, FR-91.
func TestS11TerminalEventsCarryUsage(t *testing.T) {
	u := usage{cpuUsec: 2_500_000, peak: 1 << 30, high: 3, max: 0, oomKill: 0, cpuPSI: 900, memPSI: 40}

	// drainingLease: L granted and confirmed, its unit running, then released by the client: draining.
	drainingLease := func(t *testing.T, h *harness, s sess) (string, string) {
		l := h.acquire(s, leaseReq("L", "work", 2, 1024, "none"))
		L := str(t, l, "lease_id")
		slice := h.placeIn(l, "faro-run.service")
		if code, _ := h.runExec(grantEnv(t, l, ""), "cli"); code != 0 {
			t.Fatalf("confirm: exit %d", code)
		}
		r := h.release(s, L, "success")
		if r.obj["state"] != "draining" || r.obj["usage"] != nil {
			t.Fatalf("release with a populated slice: %v, want a draining receipt with usage null", r)
		}
		h.host.setUsage(slice, u)
		return L, slice
	}

	t.Run("granted → released (client release, empty slice)", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		f := h.open("faro", 600)
		l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
		L := str(t, l, "lease_id")
		h.host.setUsage(str(t, l, "grant", "slice"), u)
		snap := h.snapshotTables()
		failMark, beforeFail := h.host.mark(), h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		h.releaseExpectCrash(f, L, "success")
		h.awaitFatal()
		h.assertNotServing()
		h.assertNoActivityAfter(failMark, beforeFail)
		if h.snapshotTables() != snap {
			t.Fatal("a failed terminal commit left state, receipt or event visible")
		}
		h.restartAfterCrash(time.Second)
		if r := h.release(f, L, "success"); r.status != http.StatusOK || r.obj["state"] != "released" {
			t.Fatalf("release on fresh daemon: %v", r)
		}
		measuredUsage(t, checkTerminalEvent(t, h, f, L, "lease_released", "granted")["usage"], u)
	})

	t.Run("draining → released (the slice empties)", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		f := h.open("faro", 600)
		L, slice := drainingLease(t, h, f)
		snap := h.snapshotTables()
		failMark, beforeFail := h.host.mark(), h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		h.host.unitExits(slice, "faro-run.service")
		h.awaitFatal()
		h.assertNotServing()
		h.assertNoActivityAfter(failMark, beforeFail)
		if h.snapshotTables() != snap {
			t.Fatal("a failed terminal commit left state, receipt or event visible")
		}
		h.restartAfterCrash(time.Second)
		reclaimed := h.awaitPhaseB()
		wantNoReclaimedLeaseEnds(t, reclaimed)
		h.awaitState(f, L, "released")
		wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(h.eventsSince(beforeFail), "lease_released", L), "steady-state drain release"))
		measuredUsage(t, checkTerminalEvent(t, h, f, L, "lease_released", "draining")["usage"], u)
	})

	t.Run("draining → expired (session expiry, as S-2b)", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 300)
		l := h.acquire(f, leaseReq("L", "work", 2, 0, "none"))
		L := str(t, l, "lease_id")
		slice := h.placeIn(l, "faro-run.service")
		if code, _ := h.runExec(grantEnv(t, l, ""), "cli"); code != 0 {
			t.Fatalf("confirm: exit %d", code)
		}
		h.clk.Advance(301 * time.Second)
		wantState(t, h.getLease(f, L), "draining", "session_expired")
		h.host.setUsage(slice, u)
		h.host.unitExits(slice, "faro-run.service")
		h.awaitState(f, L, "expired")
		measuredUsage(t, checkTerminalEvent(t, h, f, L, "lease_expired", "draining")["usage"], u)
	})

	t.Run("granted → expired(host_reboot)", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		L := str(t, h.acquire(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		h.reboot(time.Minute)
		lv := checkTerminalEvent(t, h, f, L, "lease_expired", "granted")
		wantState(t, lv, "expired", "host_reboot")
		resetUsage(t, lv["usage"])
	})

	t.Run("draining → revoked (operator revoke)", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		f := h.open("faro", 600)
		L, _ := drainingLease(t, h, f)
		snap := h.snapshotTables()
		failMark, beforeFail := h.host.mark(), h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		h.revokeExpectCrash(L)
		h.awaitFatal()
		h.assertNotServing()
		h.assertNoActivityAfter(failMark, beforeFail)
		if h.snapshotTables() != snap {
			t.Fatal("a failed revoke left state, receipt or event visible")
		}
		h.restartAfterCrash(time.Second)
		if r := h.revoke(L); r.status != http.StatusOK || r.obj["state"] != "revoked" {
			t.Fatalf("revoke of a draining lease on fresh daemon: %v", r)
		}
		lv := checkTerminalEvent(t, h, f, L, "lease_revoked", "draining")
		measuredUsage(t, lv["usage"], u) // read from the still populated slice, which is never stopped
	})

	t.Run("step 2: no other transition carries usage", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		g := h.open("video-studio", 600)
		W := str(t, h.acquire(g, leaseReq("W", "work", 12, 0, "none")), "lease_id")
		Q1 := str(t, h.submitOK(f, leaseReq("Q1", "work", 1, 0, "none")), "lease_id")
		ok2xx(t, h.release(f, Q1, "abandoned"), "cancel Q1")                     // queued → cancelled
		h.submitOK(f, leaseReq("Q2", "work", 1, 0, "none", "wait_timeout_s", 0)) // queued → timed_out
		Q3 := str(t, h.submitOK(f, leaseReq("Q3", "work", 1, 0, "none")), "lease_id")
		ok2xx(t, h.revoke(Q3), "revoke Q3")                                              // queued → revoked
		wantErr(t, h.submit(f, leaseReq("Q4", "work", 13, 0, "none")), "lease_rejected") // → rejected
		h.placeIn(h.getLease(g, W), "hs-render-1.scope")
		if r := h.release(g, W, "success"); r.obj["state"] != "draining" { // granted → draining
			t.Fatalf("release of W: %v", r)
		}
		for _, e := range h.allEvents() {
			switch e["kind"] {
			case "lease_cancelled", "lease_timed_out", "lease_revoked", "lease_rejected", "lease_draining", "lease_queued", "lease_granted":
				if has(e, "payload", "usage") {
					t.Fatalf("%s carries usage: %s", e["kind"], dump(e))
				}
			}
		}
	})
}
