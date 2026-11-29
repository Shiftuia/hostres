package acceptance_test

// Amendments 4a5 (review 0011) and 4a7 (review 0012, D-093).
//   - T-1: in 3f (prep_test.go), the cleanup hold charges capacity; it is not a global EnforcementDown.
//   - T-2: a cleanup that cannot stop the slice (populated, unreadable, StopUnit failing). R7-2: release the
//     hold, report orphan_slice, keep the capacity charged, and alert while the cleanup keeps failing.
//   - 4a7 / D-093: crash-only on failed writer commits (replacing the old rollback tests from T-3 / R7-1).
//   - 4a7 / review 0012 blocker 1: a populated orphan keeps its capacity charge across restart and failed stops.
//   - 4a7 / review 0012 finding 6: periodic reinspection keeps throttle growth when a drain empties in the same pass.
//   - T-4: a try-once preparation that fails closed under a hold; a preparation that waits behind a cleanup stop.
//   - R7-3: the memory.events baseline survives a rescan, so the throttle alert is not lost.

import (
	"net/http"
	"testing"
	"time"
)

// hear undoes setDeaf: later timers fire again. The writer re-arms its timer after every command, so the next
// call gives it a live one.
func (c *fakeClock) hear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deaf = false
}

// noForeignEnforcementWait: no queued lease other than except waits enforcement_unavailable. The cleanup hold is
// not a global EnforcementDown (README pinned rule 18).
func noForeignEnforcementWait(t testing.TB, h *harness, except string) {
	t.Helper()
	for _, lv := range list(t, h.status(), "leases") {
		if lv["lease_id"] == except || lv["state"] != "queued" {
			continue
		}
		for _, r := range reasonNames(t, lv) {
			if r == "enforcement_unavailable" {
				t.Fatalf("lease %v waits enforcement_unavailable: the cleanup hold must not act as a global EnforcementDown", lv["lease_id"])
			}
		}
	}
}

// awaitNthCall waits until n calls of op on unit after mark have returned.
func (f *fakeHost) awaitNthCall(t testing.TB, mark uint64, op, unit string, n int) {
	t.Helper()
	limit := time.NewTimer(livenessLimit)
	defer limit.Stop()
	for {
		f.mu.Lock()
		got := 0
		for _, c := range f.calls {
			if c.seq > mark && c.op == op && c.unit == unit && c.done {
				got++
			}
		}
		ch := f.changed
		f.mu.Unlock()
		if got >= n {
			return
		}
		select {
		case <-ch:
		case <-limit.C:
			t.Fatalf("%d of %d %s(%s) calls after mark %d within %v", got, n, op, unit, mark, livenessLimit)
		}
	}
}

// failClosed prepares L (work, 4 tokens) beside W (6 tokens) on a lost reply whose inspection never answers, so
// the preparation fails closed at its 10 s bound (README pinned rule 9). before runs once the slice exists and
// before the bound. It returns L, its slice and the ledger mark of its start.
func failClosed(t *testing.T, h *harness, g, v sess, plan jobPlan, before func(slice string)) (string, string, uint64) {
	t.Helper()
	h.acquire(g, leaseReq("W", "work", 6, 0, "none"))
	inspectGate := make(chan struct{})
	plan.loseReply, plan.inspectGate = true, inspectGate
	h.host.queuePlan(plan)
	mark := h.host.mark()
	sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
	L, start := h.startedPrep(mark, v, "L", "work")
	if before != nil {
		before(start.unit)
	}
	h.clk.Advance(8 * time.Second)
	h.host.awaitCall(t, start.seq, "GetUnitProperties", start.unit, false)
	h.clk.Advance(2 * time.Second)
	recv(t, sub, "submit L")
	h.awaitReason(v, L, "enforcement_unavailable")
	close(inspectGate) // later inspections of the slice answer again
	return L, start.unit, start.seq
}

// TestUnstoppableCleanup: T-2 and R7-2. The cleanup of a failed preparation finds a slice it must not or cannot
// stop. Spec: review 0011 R7-2, docs/SPEC.md FR-18/FR-73, FR-62, docs/ARCHITECTURE.md §6; FR-62;
// README pinned rules 18, 19.
func TestUnstoppableCleanup(t *testing.T) {
	// The prod probe precedes L's CPU reservation. It can use one of the two free tokens
	// as soon as the hold releases, while the orphan still accounts for L's four tokens.
	holdReleased := func(t *testing.T, h *harness, g sess, slice string) {
		t.Helper()
		h.acquire(g, leaseReq("N2", "prod", 1, 0, "none"))
		if c := h.chargedTokens(); c != 11 {
			t.Fatalf("charged tokens %d, want 11: the orphan keeps L's 4 tokens charged (W 6 + L 4 + N2 1)", c)
		}
		listed := false
		for _, u := range list(t, h.status(), "unleased_slices") {
			listed = listed || u["unit"] == slice
		}
		if !listed {
			t.Fatalf("status.unleased_slices does not list the orphaned slice %s", slice)
		}
	}
	noSuccessfulStop := func(t *testing.T, h *harness, mark uint64, slice string) {
		t.Helper()
		for _, c := range h.host.callsSince(mark, "StopUnit", slice) {
			if c.done && c.err == nil {
				t.Fatalf("the slice %s was stopped although its emptiness was not confirmed", slice)
			}
		}
	}
	orphanEvent := func(t *testing.T, h *harness, before int64, slice string) map[string]any {
		t.Helper()
		o := h.waitEvent(before, "orphan_slice for "+slice, func(e map[string]any) bool {
			return e["kind"] == "orphan_slice" && get(e, "payload", "unit") == slice
		})
		if o["severity"] != "warning" {
			t.Fatalf("orphan_slice severity %v, want warning", o["severity"])
		}
		return o
	}

	t.Run("the slice is populated", func(t *testing.T) {
		h := newHarness(t)
		g, v := h.open("video-studio", 600), h.open("variants", 600)
		before := h.maxEventSeq()
		_, slice, mark := failClosed(t, h, g, v, jobPlan{}, func(slice string) {
			h.host.placeUnit(slice, "stray.scope") // systemd-run --slice=<L's slice> by a same-uid process
		})
		o := orphanEvent(t, h, before, slice)
		if get(o, "payload", "populated") != true {
			t.Fatalf("orphan_slice %s, want populated true", dump(o))
		}
		holdReleased(t, h, g, slice)
		noSuccessfulStop(t, h, mark, slice) // the fake also fails the test on any StopUnit of a populated slice
	})

	t.Run("cgroup.events is unreadable", func(t *testing.T) {
		h := newHarness(t)
		g, v := h.open("video-studio", 600), h.open("variants", 600)
		before := h.maxEventSeq()
		_, slice, mark := failClosed(t, h, g, v, jobPlan{}, func(slice string) {
			h.host.setUnreadable(slice, "cgroup.events")
		})
		orphanEvent(t, h, before, slice)
		holdReleased(t, h, g, slice)
		noSuccessfulStop(t, h, mark, slice)
		ee := h.waitEvent(before, "an enforcement_error (alert) for the slice whose emptiness cannot be read", func(e map[string]any) bool {
			return e["kind"] == "enforcement_error" && get(e, "payload", "unit") == slice &&
				(get(e, "payload", "operation") == "read_cgroup" || get(e, "payload", "operation") == "stop_unit")
		})
		if ee["severity"] != "alert" {
			t.Fatalf("enforcement_error severity %v, want alert", ee["severity"])
		}
	})

	t.Run("StopUnit keeps failing", func(t *testing.T) {
		h := newHarness(t)
		g, v := h.open("video-studio", 600), h.open("variants", 600)
		before := h.maxEventSeq()
		h.host.setFailStop(true)
		L, slice, mark := failClosed(t, h, g, v, jobPlan{}, nil)
		h.host.awaitNthCall(t, mark, "StopUnit", slice, 1)
		for i := 2; i <= 4; i++ { // the cleanup retries every 5 s; the hold stays while it fails
			h.clk.Advance(5 * time.Second)
			h.host.awaitNthCall(t, mark, "StopUnit", slice, i)
		}
		ee := h.waitEvent(before, "enforcement_error stop_unit for the failing cleanup", func(e map[string]any) bool {
			return e["kind"] == "enforcement_error" && get(e, "payload", "operation") == "stop_unit" && get(e, "payload", "unit") == slice
		})
		if ee["severity"] != "alert" {
			t.Fatalf("enforcement_error severity %v, want alert", ee["severity"])
		}
		n2 := h.submitOK(g, leaseReq("N2", "prod", 1, 0, "none"))
		N2 := str(t, n2, "lease_id")
		wantState(t, n2, "queued", "") // no other preparation while the cleanup is unconfirmed
		wantReason(t, primary(t, n2), "grant_preparing", "", 0, L)
		noForeignEnforcementWait(t, h, L)
		h.host.setFailStop(false)
		h.clk.Advance(5 * time.Second)
		h.host.awaitStopped(t, mark, slice)
		h.awaitState(g, N2, "granted")
	})
}

// TestCrashOnlyFailedCommit: D-093 (amendment 4a7, replacing the old rollback tests from 4a5).
// Whenever a writer commit to SQLite fails:
//   - (a) Daemon.Run returns a non-nil fatal error within livenessLimit, stops serving, and issues no grant,
//     preparation, or stop after the failure;
//   - (b) a fresh daemon on the same database and host state reconstructs the right state.
//
// Covers every scenario of the old rollback tests: preparation in flight, cleanup in flight, a populated orphan,
// an unreadable orphan, repeated StopUnit failures with an alert pending, and try-once with a hold.
// Spec: D-093, review 0012 findings 2–5; README rule 20.
func TestCrashOnlyFailedCommit(t *testing.T) {
	t.Run("preparation in flight", func(t *testing.T) {
		t.Parallel()
		h := newStoppedHarness(t)
		h.clk.setDeaf()
		h.start()
		v := h.open("variants", 600)
		s2 := h.open("faro", 10)
		gate := make(chan struct{})
		h.host.queuePlan(jobPlan{gate: gate})
		mark := h.host.mark()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
		L, start := h.startedPrep(mark, v, "L", "work")
		h.clk.Advance(11 * time.Second) // s2 is past its TTL; deaf clock leaves it pending
		failMark, beforeFail := h.host.mark(), h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		close(gate) // the preparation finishes into the failing commit

		// (a) Crash-only.
		h.awaitFatal()
		recvCrash(t, sub, "submit L")
		h.assertNotServing()
		h.assertNoActivityAfter(failMark, beforeFail)
		if s := h.dbString("SELECT state FROM leases WHERE id = ?", L); s != "queued" {
			t.Fatalf("L is %s in DB after failed commit, want queued", s)
		}
		if _, ok := h.host.unitProps(start.unit); !ok {
			t.Fatalf("leftover slice %s was stopped after failed commit", start.unit)
		}

		// (b) Fresh daemon on the same DB and host state.
		h.clk.hear()
		h.restartAfterCrash(time.Second)
		h.awaitState(v, L, "granted")
		h.acquire(v, leaseReq("M", "work", 1, 0, "none")) // preparation slot is free
		// s2 was still active in DB at the crash; phase A gave it a fresh 10 s TTL, so it expires after 11 s.
		h.clk.Advance(11 * time.Second)
		wantErr(t, h.heartbeat(s2), "session_ended")
		if hl := h.health(); str(t, hl, "status") != "ok" {
			t.Fatalf("health on fresh daemon: %s, want ok", dump(hl))
		}
	})

	t.Run("cleanup in flight", func(t *testing.T) {
		t.Parallel()
		h := newStoppedHarness(t)
		h.clk.setDeaf()
		h.start()
		g := h.open("video-studio", 600)
		v := h.open("variants", 600)
		h.acquire(g, leaseReq("W", "work", 6, 0, "none"))
		s2 := h.open("faro", 10)
		stopGate := make(chan struct{})
		h.host.setFailSet(true) // wrong props cannot be corrected: preparation fails closed into cleanup hold
		h.host.queuePlan(jobPlan{wrongProps: true, stopGate: stopGate})
		mark := h.host.mark()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
		L, start := h.startedPrep(mark, v, "L", "work")
		recv(t, sub, "submit L")
		h.awaitReason(v, L, "enforcement_unavailable")
		h.host.awaitCall(t, start.seq, "StopUnit", start.unit, false) // cleanup StopUnit held
		h.host.setFailSet(false)
		h.clk.Advance(11 * time.Second) // s2 is past its TTL; deaf clock leaves it pending
		failMark, beforeFail := h.host.mark(), h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		close(stopGate) // cleanup StopUnit returns and its completion hits the failing commit
		h.host.awaitStopped(t, start.seq, start.unit)

		// (a) Crash-only.
		h.awaitFatal()
		h.assertNotServing()
		h.assertNoActivityAfter(failMark, beforeFail)

		// (b) Fresh daemon on the same DB and host state: no hold survives, L and N2 are granted.
		h.clk.hear()
		h.restartAfterCrash(time.Second)
		h.awaitState(v, L, "granted")
		h.acquire(g, leaseReq("N2", "work", 1, 0, "none"))
		if c := h.chargedTokens(); c != 11 {
			t.Fatalf("charged tokens %d on fresh daemon, want 11 (W 6 + L 4 + N2 1)", c)
		}
		h.clk.Advance(11 * time.Second)
		wantErr(t, h.heartbeat(s2), "session_ended")
		if hl := h.health(); str(t, hl, "status") != "ok" {
			t.Fatalf("health on fresh daemon: %s, want ok", dump(hl))
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(h *harness, slice string)
	}{
		{
			name:   "populated orphan",
			mutate: func(h *harness, slice string) { h.host.placeUnit(slice, "stray.scope") },
		},
		{
			name:   "unreadable orphan",
			mutate: func(h *harness, slice string) { h.host.setUnreadable(slice, "cgroup.events") },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			g, v := h.open("video-studio", 600), h.open("variants", 600)
			h.acquire(g, leaseReq("W", "work", 6, 0, "none"))
			inspectGate := make(chan struct{})
			h.host.queuePlan(jobPlan{loseReply: true, inspectGate: inspectGate})
			mark := h.host.mark()
			sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
			_, start := h.startedPrep(mark, v, "L", "work")
			tc.mutate(h, start.unit)
			h.clk.Advance(8 * time.Second)
			h.host.awaitCall(t, start.seq, "GetUnitProperties", start.unit, false)
			failMark, beforeFail := h.host.mark(), h.maxEventSeq()
			h.st.FailNextCommit(errInjected)
			h.clk.Advance(2 * time.Second) // 10 s bound ends: prep finishes with orphan into failing commit

			// (a) Crash-only.
			h.awaitFatal()
			recvCrash(t, sub, "submit L")
			h.assertNotServing()
			h.assertNoActivityAfter(failMark, beforeFail)
			close(inspectGate)
			h.host.setPlan(start.unit, jobPlan{})

			// (b) Fresh daemon on the same DB and host state: phase B reports orphan_slice, keeps L's 4 tokens
			// charged, never stops the orphan slice, and allows prod N2 (1 token) to be granted.
			restartMark, beforeRestart := h.host.mark(), h.maxEventSeq()
			h.restartAfterCrash(time.Second)
			o := h.waitEvent(beforeRestart, "orphan_slice for "+start.unit, func(e map[string]any) bool {
				return e["kind"] == "orphan_slice" && get(e, "payload", "unit") == start.unit
			})
			if o["severity"] != "warning" {
				t.Fatalf("orphan_slice severity %v, want warning", o["severity"])
			}
			listed := false
			for _, u := range list(t, h.status(), "unleased_slices") {
				listed = listed || u["unit"] == start.unit
			}
			if !listed {
				t.Fatalf("status.unleased_slices does not list orphan %s after restart", start.unit)
			}
			h.acquire(g, leaseReq("N2", "prod", 1, 0, "none"))
			if c := h.chargedTokens(); c != 11 {
				t.Fatalf("charged tokens %d on fresh daemon, want 11 (W 6 + orphan L 4 + N2 1)", c)
			}
			for _, c := range h.host.callsSince(restartMark, "StopUnit", start.unit) {
				if c.done && c.err == nil {
					t.Fatalf("orphan slice %s was stopped on fresh daemon", start.unit)
				}
			}
		})
	}

	t.Run("repeated StopUnit failures with an alert pending", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		g, v := h.open("video-studio", 600), h.open("variants", 600)
		h.host.setFailStop(true)
		L, slice, mark := failClosed(t, h, g, v, jobPlan{}, nil)
		h.host.awaitNthCall(t, mark, "StopUnit", slice, 1)
		h.clk.Advance(5 * time.Second)
		h.host.awaitNthCall(t, mark, "StopUnit", slice, 2)
		stopGate := make(chan struct{})
		h.host.setPlan(slice, jobPlan{stopGate: stopGate})
		mark2 := h.host.mark()
		h.clk.Advance(5 * time.Second)
		h.host.awaitCall(t, mark2, "StopUnit", slice, false) // 3rd StopUnit parked before failing into alert commit
		failMark, beforeFail := h.host.mark(), h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		close(stopGate)

		// (a) Crash-only when the alert commit fails.
		h.awaitFatal()
		h.assertNotServing()
		h.assertNoActivityAfter(failMark, beforeFail)

		// (b) Fresh daemon once StopUnit recovers: phase B stops the empty leftover slice and grants L and N2.
		h.host.setPlan(slice, jobPlan{})
		h.host.setFailStop(false)
		restartMark := h.host.mark()
		h.restartAfterCrash(time.Second)
		h.host.awaitStopped(t, restartMark, slice)
		h.awaitState(v, L, "granted")
		h.acquire(g, leaseReq("N2", "prod", 1, 0, "none"))
		if c := h.chargedTokens(); c != 11 {
			t.Fatalf("charged tokens %d on fresh daemon, want 11 (W 6 + L 4 + N2 1)", c)
		}
		if hl := h.health(); str(t, hl, "status") != "ok" {
			t.Fatalf("health on fresh daemon: %s, want ok", dump(hl))
		}
	})

	t.Run("try-once with a hold", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t)
		g, v := h.open("video-studio", 600), h.open("variants", 600)
		h.acquire(g, leaseReq("W", "work", 6, 0, "none"))
		inspectGate, stopGate := make(chan struct{}), make(chan struct{})
		h.host.queuePlan(jobPlan{loseReply: true, inspectGate: inspectGate, stopGate: stopGate})
		mark := h.host.mark()
		sub := h.submitAsync(v, leaseReq("T", "work", 4, 0, "none", "wait_timeout_s", 0))
		T, start := h.startedPrep(mark, v, "T", "work")
		h.clk.Advance(8 * time.Second)
		h.host.awaitCall(t, start.seq, "GetUnitProperties", start.unit, false)
		failMark, beforeFail := h.host.mark(), h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		h.clk.Advance(2 * time.Second) // 10 s bound ends: try-once completion with hold hits failing commit

		// (a) Crash-only.
		h.awaitFatal()
		recvCrash(t, sub, "submit T")
		h.assertNotServing()
		h.assertNoActivityAfter(failMark, beforeFail)
		if s := h.dbString("SELECT state FROM leases WHERE id = ?", T); s != "queued" {
			t.Fatalf("T is %s in DB after failed commit, want queued", s)
		}
		close(inspectGate)
		close(stopGate)
		h.host.setPlan(start.unit, jobPlan{})

		// (b) Fresh daemon on the same DB and host state: phase A folds the 11 s wait (>= 10 s try-once bound),
		// phase B stops T's leftover empty slice, T ends timed_out(wait_timeout) without a second preparation,
		// no hold leaks, and N2 is granted cleanly.
		restartMark := h.host.mark()
		h.restartAfterCrash(time.Second)
		h.host.awaitStopped(t, restartMark, start.unit)
		wantState(t, h.awaitState(v, T, "timed_out"), "timed_out", "wait_timeout")
		if cs := h.host.callsSince(restartMark, "StartTransientUnit", start.unit); len(cs) != 0 {
			t.Fatalf("T was prepared a second time on the fresh daemon: %v", cs)
		}
		h.acquire(g, leaseReq("N2", "work", 1, 0, "none"))
		if c := h.chargedTokens(); c != 7 {
			t.Fatalf("charged tokens %d on fresh daemon, want 7 (W 6 + N2 1)", c)
		}
	})
}

func (h *harness) makeGPUOrphan(v sess) string {
	h.t.Helper()
	slice := h.makeChargedOrphan(v, "L", 4, "exclusive")
	if c := h.chargedTokens(); c != 4 {
		h.t.Fatalf("charged tokens %d before restart, want 4 for populated orphan", c)
	}
	return slice
}

func (h *harness) makeChargedOrphan(s sess, requestID string, cpu int, gpu string) string {
	t := h.t
	t.Helper()
	inspectGate := make(chan struct{})
	h.host.queuePlan(jobPlan{loseReply: true, inspectGate: inspectGate})
	mark, before := h.host.mark(), h.maxEventSeq()
	// Try-once so the lease ends on failure and only the orphan can retain the charge.
	sub := h.submitAsync(s, leaseReq(requestID, "work", cpu, 0, gpu, "wait_timeout_s", 0))
	_, start := h.startedPrep(mark, s, requestID, "work")
	h.host.placeUnit(start.unit, "stray.scope")
	h.clk.Advance(8 * time.Second)
	h.host.awaitCall(t, start.seq, "GetUnitProperties", start.unit, false)
	h.clk.Advance(2 * time.Second)
	r := recv(t, sub, "submit "+requestID)
	wantState(t, r.obj, "timed_out", "wait_timeout")
	close(inspectGate)
	h.host.setPlan(start.unit, jobPlan{})
	h.waitEvent(before, "orphan_slice for "+start.unit, func(e map[string]any) bool {
		return e["kind"] == "orphan_slice" && get(e, "payload", "unit") == start.unit
	})
	if !h.orphanCharged(start.unit) {
		t.Fatalf("populated orphan %s did not retain its durable charge", start.unit)
	}
	return start.unit
}

// TestOrphanKeepsCapacityCharge: pins review 0012 blocker 1. A failed GPU+CPU preparation whose slice becomes a
// populated orphan keeps its declared capacity charge across a same-boot restart AND across failed StopUnit
// retries in live reconcile until cleanup confirms the slice is gone.
// Spec: review 0012 blocker 1, D-093; README pinned rule 19.
func TestOrphanKeepsCapacityCharge(t *testing.T) {
	t.Run("after a same-boot restart", func(t *testing.T) {
		h := newHarness(t)
		g, v := h.open("video-studio", 600), h.open("variants", 600)
		slice := h.makeGPUOrphan(v)

		h.restart(time.Second)

		listed := false
		for _, u := range list(t, h.status(), "unleased_slices") {
			listed = listed || u["unit"] == slice
		}
		if !listed {
			t.Fatalf("status.unleased_slices lost orphan %s after same-boot restart", slice)
		}
		if c := h.chargedTokens(); c != 4 {
			t.Fatalf("charged tokens %d after same-boot restart, want 4: populated orphan must keep its charge (blocker 1)", c)
		}
		// prod outranks work L, so G2 and C2 are blocked only by the orphan's GPU and CPU charges.
		g2 := h.submitOK(g, leaseReq("G2", "prod", 1, 0, "exclusive"))
		G2 := str(t, g2, "lease_id")
		wantState(t, g2, "queued", "")
		wantReason(t, primary(t, g2), "gpu_held", "gpu", 1)
		c2 := h.submitOK(g, leaseReq("C2", "prod", 9, 0, "none"))
		C2 := str(t, c2, "lease_id")
		wantState(t, c2, "queued", "")
		wantReason(t, primary(t, c2), "cpu_capacity", "cpu", 1)

		// K-7: while the stray still populates the slice, 10 s passes keep the orphan charged.
		for range 2 {
			tick := h.clk.Boot() + 10*time.Second
			read := h.host.gateLastCgroupReadWhen(map[string]bool{slicePath(slice) + "/cgroup.events": true}, func() bool {
				return h.clk.Boot() == tick
			})
			h.clk.Advance(10 * time.Second)
			waitCgroupRead(t, read)
			close(read.resume)
			ok2xx(t, h.heartbeat(g), "heartbeat g")
			ok2xx(t, h.heartbeat(v), "heartbeat v")
		}
		if !h.orphanCharged(slice) || h.chargedTokens() != 4 {
			t.Fatalf("populated orphan %s lost its charge before it was verified empty", slice)
		}
		// K-7: once the stray exits, the 10 s lease pass (not the 10 min live reconcile) stops the empty orphan,
		// releases its charge and grants G2/C2. Total fake time stays far below 10 min.
		mark := h.host.mark()
		h.host.unitExits(slice, "stray.scope")
		h.clk.Advance(10 * time.Second)
		// Keep fake time fixed while the worker stops the orphan and prepares both leases.
		h.host.awaitStopped(t, mark, slice)
		h.awaitState(g, G2, "granted")
		h.awaitState(g, C2, "granted")
	})

	t.Run("while empty orphan StopUnit fails during live reconcile", func(t *testing.T) {
		h := newHarness(t)
		g, v := h.open("video-studio", 600), h.open("variants", 600)
		slice := h.makeGPUOrphan(v)
		g2 := h.submitOK(g, leaseReq("G2", "prod", 1, 0, "exclusive"))
		G2 := str(t, g2, "lease_id")
		wantState(t, g2, "queued", "")

		// Stray exits, but StopUnit fails: the slice still exists on the host, so its charge must not be dropped.
		h.host.setFailStop(true)
		h.host.unitExits(slice, "stray.scope")
		mark := h.host.mark()
		for range 2 {
			ok2xx(t, h.heartbeat(g), "heartbeat g")
			ok2xx(t, h.heartbeat(v), "heartbeat v")
			h.clk.Advance(5 * time.Minute)
		}
		stopCall := h.host.awaitCall(t, mark, "StopUnit", slice, true)
		// Trigger a second live reconcile and wait for its ListUnits so the first reconcile's
		// cmdApplyLiveReconcile has definitely completed on the single cgroupWorkerLoop goroutine.
		for range 2 {
			ok2xx(t, h.heartbeat(g), "heartbeat g")
			ok2xx(t, h.heartbeat(v), "heartbeat v")
			h.clk.Advance(5 * time.Minute)
		}
		h.host.awaitCall(t, stopCall.seq, "ListUnits", "", true)
		if _, ok := h.host.unitProps(slice); !ok {
			t.Fatalf("orphan slice %s disappeared although StopUnit failed", slice)
		}
		if c := h.chargedTokens(); c != 4 {
			t.Fatalf("charged tokens %d after failed orphan StopUnit, want 4 (blocker 1)", c)
		}
		if n := h.dbInt("SELECT count(*) FROM orphan_slices WHERE unit = ? AND charged = 1", slice); n != 1 {
			t.Fatal("the failed StopUnit lost the durable orphan charge")
		}
		wantState(t, h.getLease(g, G2), "queued", "")

		// Once StopUnit succeeds on the next live reconcile, the charge releases and G2 is granted.
		h.host.setFailStop(false)
		mark2 := h.host.mark()
		for range 2 {
			ok2xx(t, h.heartbeat(g), "heartbeat g")
			ok2xx(t, h.heartbeat(v), "heartbeat v")
			h.clk.Advance(5 * time.Minute)
		}
		h.host.awaitStopped(t, mark2, slice)
		h.awaitState(g, G2, "granted")
		if n := h.dbInt("SELECT count(*) FROM orphan_slices WHERE unit = ?", slice); n != 0 {
			t.Fatal("the durable orphan row survived successful cleanup")
		}
	})
}

// TestPeriodicReinspectKeepsThrottleGrowthOnDrain: pins review 0012 finding 6. When watch notifications are missed
// for a draining lease whose memory.events high counter grows before its last process exits, the 10 s periodic
// reinspection sees both the increased counter and the empty drain in the same pass and must keep the growth
// (emit lease_mem_throttled and increment the alert counter before ending the drain).
// Spec: FR-89; docs/ARCHITECTURE.md §7;
// README pinned rules 14, 21.
func TestPeriodicReinspectKeepsThrottleGrowthOnDrain(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
	L := str(t, l, "lease_id")
	slice := h.placeIn(l, "faro-run.service")
	if code, _ := h.runExec(grantEnv(t, l, ""), "cli"); code != 0 {
		t.Fatalf("confirm: exit %d", code)
	}
	if r := h.release(f, L, "success"); r.obj["state"] != "draining" {
		t.Fatalf("release with populated slice: %v, want draining", r)
	}
	before := h.maxEventSeq()

	// Both watch notifications are lost: high grows and the last process exits before the 10 s reinspection.
	h.host.growMemEventsUnseen(slice, 5, 0, 0, int64(1100*mib))
	h.host.unitExitsUnseen(slice, "faro-run.service")

	h.clk.Advance(10 * time.Second) // periodic authoritative reinspection (D-083)
	lv := h.awaitState(f, L, "released")
	if num(t, lv, "usage", "mem_high_events") != 5 {
		t.Fatalf("terminal receipt mem_high_events %v, want 5", get(lv, "usage", "mem_high_events"))
	}
	ev := one(t, eventsOf(h.eventsSince(before), "lease_mem_throttled", L), "lease_mem_throttled for L")
	if ev["severity"] != "warning" || num(t, ev, "payload", "mem_high_events") != 5 {
		t.Fatalf("lease_mem_throttled %s, want warning with mem_high_events 5", dump(ev))
	}
	if n := num(t, h.metrics(), "alerts", "lease_mem_throttled"); n != 1 {
		t.Fatalf("metrics.alerts.lease_mem_throttled = %d, want 1", n)
	}
}

// TestTryOnceUnderCleanupHold: T-4. A try-once whose own preparation fails closed ends timed_out(wait_timeout)
// at once (R6-13), and its cleanup hold still holds and is then released, so a terminal lease leaks nothing. A
// preparation of a lease whose slice is still being stopped waits for that stop. Spec: review 0011 T-4;
// docs/SPEC.md FR-14, docs/ARCHITECTURE.md §6; README pinned rules 9, 17, 18.
func TestTryOnceUnderCleanupHold(t *testing.T) {
	t.Run("try-once fails closed under a hold", func(t *testing.T) {
		h := newHarness(t)
		g, v := h.open("video-studio", 600), h.open("variants", 600)
		h.acquire(g, leaseReq("W", "work", 6, 0, "none"))
		inspectGate, stopGate := make(chan struct{}), make(chan struct{})
		h.host.queuePlan(jobPlan{loseReply: true, inspectGate: inspectGate, stopGate: stopGate})
		mark := h.host.mark()
		sub := h.submitAsync(v, leaseReq("T", "work", 4, 0, "none", "wait_timeout_s", 0))
		_, start := h.startedPrep(mark, v, "T", "work")
		h.clk.Advance(8 * time.Second)
		h.host.awaitCall(t, start.seq, "GetUnitProperties", start.unit, false)
		h.clk.Advance(2 * time.Second)
		r := recv(t, sub, "submit T")
		if r.status != http.StatusCreated {
			t.Fatalf("submit T: %v", r)
		}
		wantState(t, r.obj, "timed_out", "wait_timeout")
		wantReason(t, primary(t, r.obj), "enforcement_unavailable", "", 0)
		close(inspectGate)
		h.host.awaitCall(t, start.seq, "StopUnit", start.unit, false) // the hold outlives the lease's queue phase
		if c := h.chargedTokens(); c != 10 {
			t.Fatalf("charged tokens %d while the timed-out T's cleanup is pending, want 10 (W 6 + T 4)", c)
		}
		mark = h.host.mark()
		n2 := h.submitOK(g, leaseReq("N2", "work", 1, 0, "none"))
		N2 := str(t, n2, "lease_id")
		wantState(t, n2, "queued", "")
		if cs := h.host.callsSince(mark, "StartTransientUnit", leaseSlice("work", N2)); len(cs) != 0 {
			t.Fatal("a preparation started before the timed-out lease's cleanup was confirmed")
		}
		close(stopGate)
		h.host.awaitStopped(t, start.seq, start.unit)
		h.awaitState(g, N2, "granted")
		if c := h.chargedTokens(); c != 7 {
			t.Fatalf("charged tokens %d after the cleanup, want 7 (W 6 + N2 1): the terminal T's hold must not leak", c)
		}
	})

	t.Run("a preparation waits for the stop of its own slice", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("variants", 600)
		stopGate := make(chan struct{})
		h.host.setFailSet(true) // wrong properties cannot be corrected: preparation fails closed and stops its slice
		h.host.queuePlan(jobPlan{wrongProps: true, stopGate: stopGate})
		mark := h.host.mark()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
		L, start := h.startedPrep(mark, v, "L", "work")
		recv(t, sub, "submit L")
		h.awaitReason(v, L, "enforcement_unavailable")
		h.host.awaitCall(t, start.seq, "StopUnit", start.unit, false)
		h.host.setFailSet(false)
		h.clk.Advance(5 * time.Second) // L's retry falls due while its slice is still being stopped
		h.status()
		if n := len(h.host.callsSince(start.seq, "StartTransientUnit", start.unit)); n != 0 {
			t.Fatalf("%d starts of L's slice while its stop was in flight, want none (R6-5)", n)
		}
		close(stopGate)
		stopped := h.host.awaitStopped(t, start.seq, start.unit)
		// The preparation then goes on. A late removal event of the old slice may still fail this first
		// attempt (review 0011 R7-7 is a minor and is not pinned here), so one more 5 s retry is allowed.
		h.status()
		h.clk.Advance(5 * time.Second)
		h.awaitState(v, L, "granted")
		for _, c := range h.host.callsSince(start.seq, "StartTransientUnit", start.unit) {
			if c.seq < stopped.seq {
				t.Fatalf("a start of L's slice at %v began while its stop was in flight", c.at)
			}
		}
	})
}

// TestMemEventsBaselineSurvivesRescan: R7-3. memory.events grows while the notifier loses the event, and the
// notifier then signals the overflow. The rescan re-verifies the slices; it compares against the baseline
// instead of overwriting it, so the throttle alert is raised, and raised only once. Spec: review 0011 R7-3
// (R6-17); FR-89; docs/ARCHITECTURE.md §7; README pinned rules 14, 21.
func TestMemEventsBaselineSurvivesRescan(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
	l2 := h.acquire(f, leaseReq("L2", "work", 1, 512, "none"))
	L, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	L2, slice2 := str(t, l2, "lease_id"), str(t, l2, "grant", "slice")
	before := h.maxEventSeq()
	throttled := func(id string) func(map[string]any) bool {
		return func(e map[string]any) bool { return e["kind"] == "lease_mem_throttled" && e["lease_id"] == id }
	}

	h.host.growMemEventsUnseen(slice, 3, 0, 0, int64(1100*mib))
	h.host.overflow()
	ev := h.waitEvent(before, "lease_mem_throttled for L after the rescan", throttled(L))
	if num(t, ev, "payload", "mem_high_events") != 3 {
		t.Fatalf("lease_mem_throttled %s, want mem_high_events 3", dump(ev))
	}

	// A second overflow: L grows again (already alerted), L2 grows for the first time. L2's alert marks the
	// end of that rescan; L must still have exactly one.
	h.host.growMemEventsUnseen(slice, 8, 1, 0, int64(1200*mib))
	h.host.growMemEventsUnseen(slice2, 2, 0, 0, int64(600*mib))
	h.host.overflow()
	h.waitEvent(before, "lease_mem_throttled for L2 after the second rescan", throttled(L2))
	if n := len(eventsOf(h.eventsSince(before), "lease_mem_throttled", L)); n != 1 {
		t.Fatalf("%d lease_mem_throttled for L, want exactly one", n)
	}
}
