package acceptance_test

// S-3 (lost D-Bus reply, live recovery) with 3b–3e, S-4 (failed DB commit) with its variant, and S-8 (try once
// behind a preparation) with 8b–8e, at daemon level in cgroup mode. The fake Systemd's plans set what each
// preparation meets; the clock moves only by explicit Advance while the daemon waits on its own timers.

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/daemon"
)

// startedPrep waits for the next lease-slice StartTransientUnit after mark and returns the lease id it is for
// (read through the lookup by request) and the call.
func (h *harness) startedPrep(mark uint64, s sess, requestID, class string) (string, fakehost.Call) {
	h.t.Helper()
	c := h.host.AwaitCallWhere(h.t, mark, "StartTransientUnit of a lease slice", func(c fakehost.Call) bool {
		return c.Op == "StartTransientUnit" && fakehost.IsLeaseSlice(c.Unit)
	})
	id := h.leaseIDOf(s, requestID)
	if c.Unit != leaseSlice(class, id) {
		h.t.Fatalf("the preparation started %s, want the slice of %s (%s)", c.Unit, requestID, leaseSlice(class, id))
	}
	return id, c
}

func opsOn(calls []fakehost.Call) []string {
	var out []string
	for _, c := range calls {
		out = append(out, c.Op)
	}
	return out
}

// TestS3LostDBusReply: S-3 and 3b–3e.
// INV-9
func TestS3LostDBusReply(t *testing.T) {
	t.Run("S-3 inspection decides", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		o := h.open("client-b", 600)
		x := h.acquire(o, leaseReq("X", "work", 1, 0, "none"))
		h.host.QueuePlan(fakehost.JobPlan{LoseReply: true}) // step 1
		mark, before := h.host.Mark(), h.maxEventSeq()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none")) // step 2
		L, start := h.startedPrep(mark, v, "L", "work")

		// Step 3: the preparation waits on the lost reply, outside the writer; heartbeats and releases commit
		// meanwhile, with the clock standing still (a writer blocked on D-Bus would hang them; the fakes'
		// seam rule fails any D-Bus call made inside a write transaction).
		ok2xx(t, h.heartbeat(v), "heartbeat during the preparation")
		rel := h.release(o, str(t, x, "lease_id"), "success")
		if str(t, rel.obj, "state") != "released" {
			t.Fatalf("release during the preparation: %v", rel)
		}
		lv := h.getLease(v, L)
		wantState(t, lv, "queued", "")
		wantReason(t, primary(t, lv), "grant_preparing", "", 0, []string{}...)
		if d := ts(t, primary(t, lv), "eta_at").Sub(h.clk.Wall()); d > 10*time.Second {
			t.Fatalf("grant_preparing eta_at %v after now, want within the 10 s bound", d)
		}

		// Step 4 (review 0010 R6-11, pinned rule 9): ONE 10 s preparation deadline. The start and job
		// wait get 8 s (10 s minus a 2 s inspection reserve), then the inspection runs in the 2 s left. Before
		// 8 s nothing is inspected; at 8 s the lost call's ctx ends and the inspection finds the slice right.
		h.clk.Advance(7 * time.Second)
		if n := len(h.host.CallsSince(start.Seq, "GetUnitProperties", start.Unit)); n != 0 {
			t.Fatalf("%d inspections of L's slice inside the 8 s start and job-wait budget, want none", n)
		}
		wantState(t, h.getLease(v, L), "queued", "")
		h.clk.Advance(time.Second)
		r := recv(t, sub, "submit L")
		if r.status != http.StatusCreated || r.obj["state"] != "granted" {
			t.Fatalf("submit reply after its preparation: %v, want 201 granted (README pinned rule 3)", r)
		}
		lv = h.awaitState(v, L, "granted")
		if num(t, lv, "grant", "cpu_weight") != 400 {
			t.Fatalf("cpu_weight %v, want 400", get(lv, "grant", "cpu_weight"))
		}
		insp := h.host.CallsSince(start.Seq, "GetUnitProperties", start.Unit)
		if len(insp) == 0 || insp[0].At < start.At+8*time.Second || insp[len(insp)-1].At >= start.At+10*time.Second {
			t.Fatalf("inspections of %s: %v; want them from 8 s, all inside the one 10 s bound", start.Unit, insp)
		}
		evs := h.eventsSince(before)
		one(t, eventsOf(evs, "lease_granted", L), "lease_granted")
		if n := len(eventsOf(evs, "enforcement_error", "")); n != 0 {
			t.Fatalf("%d enforcement_error, want none", n)
		}
	})

	t.Run("3b wrong properties are corrected", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		h.host.QueuePlan(fakehost.JobPlan{LoseReply: true, WrongProps: true})
		mark := h.host.Mark()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 4096, "none"))
		L, start := h.startedPrep(mark, v, "L", "work")
		h.clk.Advance(8 * time.Second) // the start budget ends; inspect, correct and re-inspect in the 2 s left
		recv(t, sub, "submit L")
		h.awaitState(v, L, "granted")
		calls := h.host.CallsSince(start.Seq-1, "", start.Unit)
		ops := opsOn(calls)
		if !slices.Equal(ops, []string{"StartTransientUnit", "GetUnitProperties", "SetUnitProperties", "GetUnitProperties"}) {
			t.Fatalf("calls on L's slice %v: want start, inspect, SetUnitProperties, inspect again, then the grant", ops)
		}
		set := calls[2].Props
		if set["CPUWeight"] != uint64(400) || set["MemoryHigh"] != fakehost.Unset || set["MemoryMax"] != 6144*mib {
			t.Fatalf("SetUnitProperties %v, want CPUWeight 400, MemoryHigh=infinity, MemoryMax 6144 MiB", set)
		}
	})

	t.Run("3c no slice: enforcement_unavailable, retry after 5 s", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		h.host.QueuePlan(fakehost.JobPlan{LoseReply: true, NoUnit: true})
		mark, before := h.host.Mark(), h.maxEventSeq()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
		L, first := h.startedPrep(mark, v, "L", "work")
		h.clk.Advance(8 * time.Second) // the start budget ends; the inspection finds no slice
		r := recv(t, sub, "submit L")
		if r.status != http.StatusCreated || r.obj["state"] != "queued" {
			t.Fatalf("submit reply after a failed preparation: %v, want 201 queued", r)
		}
		lv := h.awaitReason(v, L, "enforcement_unavailable")
		wantState(t, lv, "queued", "")
		ee := one(t, eventsOf(h.eventsSince(before), "enforcement_error", ""), "enforcement_error")
		if p := obj(t, ee, "payload"); p["operation"] != "job_wait" || p["unit"] != first.Unit {
			t.Fatalf("enforcement_error payload %s, want {operation: job_wait, unit: L's slice}", dump(p))
		}
		if ee["lease_id"] != L {
			t.Fatalf("enforcement_error lease_id %v, want L %s", ee["lease_id"], L)
		}
		if n := len(h.host.CallsSince(mark, "StartTransientUnit", first.Unit)); n != 1 {
			t.Fatalf("%d starts of L's slice before the 5 s retry, want 1", n)
		}
		h.clk.Advance(5 * time.Second) // the fake now succeeds
		second := h.host.AwaitCall(t, first.Seq, "StartTransientUnit", first.Unit, true)
		if second.At < first.At+13*time.Second {
			t.Fatalf("second attempt at +%v, want 5 s after the failure at +8 s", second.At-first.At)
		}
		h.awaitState(v, L, "granted")
		if n := len(eventsOf(h.eventsSince(before), "enforcement_error", "")); n != 1 {
			t.Fatalf("%d enforcement_error in all, want exactly one", n)
		}
	})

	t.Run("3d release during the wait", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		h.host.QueuePlan(fakehost.JobPlan{LoseReply: true})
		mark, before := h.host.Mark(), h.maxEventSeq()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
		L, start := h.startedPrep(mark, v, "L", "work")
		rel := h.release(v, L, "abandoned")
		if rel.status != http.StatusOK || rel.obj["state"] != "cancelled" {
			t.Fatalf("release during the preparation: %v, want cancelled(client_cancel) at once", rel)
		}
		wantState(t, h.getLease(v, L), "cancelled", "client_cancel")
		h.clk.Advance(8 * time.Second) // the start budget ends; the recheck fails: the empty slice is stopped
		h.host.AwaitStopped(t, start.Seq, start.Unit)
		recv(t, sub, "submit L")
		if n := len(eventsOf(h.eventsSince(before), "lease_granted", L)); n != 0 {
			t.Fatal("lease_granted for a lease cancelled during its preparation")
		}
		if _, ok := h.host.UnitProps(start.Unit); ok {
			t.Fatal("the slice of the cancelled lease is still there")
		}
	})

	t.Run("3e a leftover slice is adopted; the live rule skips a slice in preparation", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		g := h.open("client-b", 600)
		w := h.acquire(g, leaseReq("W", "work", 12, 0, "none"))
		L := str(t, h.submitOK(v, leaseReq("L", "work", 4, 0, "none")), "lease_id")
		slice := leaseSlice("work", L)
		h.host.CreateSlice(slice, 400, fakehost.Unset, fakehost.Unset) // left by an earlier attempt
		mark := h.host.Mark()
		ok2xx(t, h.release(g, str(t, w, "lease_id"), "success"), "release W")
		h.awaitState(v, L, "granted")
		calls := h.host.CallsSince(mark, "", slice)
		if len(calls) < 2 || calls[0].Op != "StartTransientUnit" || !errors.Is(calls[0].Err, daemon.ErrUnitExists) ||
			calls[1].Op != "GetUnitProperties" || slices.Contains(opsOn(calls), "StopUnit") {
			t.Fatalf("calls on the leftover slice %v: want StartTransientUnit → UnitExists, an inspection, no stop", opsOn(calls))
		}

		// The live slice rule runs when inotify sees a charged lease's slice removed; it must skip the slice
		// of the lease being prepared (K is prepared on a lost reply while L's slice disappears).
		h.host.QueuePlan(fakehost.JobPlan{LoseReply: true})
		mark = h.host.Mark()
		sub := h.submitAsync(v, leaseReq("K", "work", 2, 0, "none"))
		K, kStart := h.startedPrep(mark, v, "K", "work")
		h.host.RemoveSlice(slice)
		h.clk.Advance(8 * time.Second) // K's start budget ends: its inspection must still find its slice
		recv(t, sub, "submit K")
		h.awaitState(v, K, "granted")
		h.awaitVerified(L) // the live rule re-created and re-verified L's slice
		kc := h.host.CallsSince(mark, "", kStart.Unit)
		if n := len(h.host.CallsSince(mark, "StartTransientUnit", kStart.Unit)); n != 1 || slices.Contains(opsOn(kc), "StopUnit") {
			t.Fatalf("calls on K's slice %v: the live rule must not touch the slice being prepared", opsOn(kc))
		}
	})

	// 3f (review 0010 R6-11, pinned rule 9): the reply is lost and the inspection cannot finish inside
	// the one 10 s bound. The outcome is fail-closed: no grant, nothing verified, enforcement_unavailable, and a
	// cleanup StopUnit of the empty slice. The preparation's capacity stays charged, and no other preparation
	// starts, until that StopUnit succeeds. The submit reply does not wait for the cleanup.
	t.Run("3f inspection cannot finish in the bound: fail closed", func(t *testing.T) {
		h := newHarness(t)
		g := h.open("client-b", 600)
		h.acquire(g, leaseReq("W", "work", 6, 0, "none"))
		v := h.open("client-c", 600)
		inspectGate, stopGate := make(chan struct{}), make(chan struct{})
		h.host.QueuePlan(fakehost.JobPlan{LoseReply: true, InspectGate: inspectGate, StopGate: stopGate})
		mark, before := h.host.Mark(), h.maxEventSeq()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
		L, start := h.startedPrep(mark, v, "L", "work")
		h.clk.Advance(8 * time.Second) // the start budget ends; the inspection starts and hangs
		h.host.AwaitCall(t, start.Seq, "GetUnitProperties", start.Unit, false)
		h.clk.Advance(2 * time.Second) // the one bound ends: the inspection's ctx is cancelled
		r := recv(t, sub, "submit L")
		if r.status != http.StatusCreated || r.obj["state"] != "queued" {
			t.Fatalf("submit reply after a preparation that could not inspect: %v, want 201 queued", r)
		}
		h.awaitReason(v, L, "enforcement_unavailable")
		if h.dbInt("SELECT count(*) FROM leases WHERE id = ? AND verified_epoch IS NOT NULL", L) != 0 {
			t.Fatal("a slice that was never inspected is recorded verified")
		}
		one(t, eventsOf(h.eventsSince(before), "enforcement_error", ""), "enforcement_error")
		if n := len(eventsOf(h.eventsSince(before), "lease_granted", L)); n != 0 {
			t.Fatal("lease_granted without a completed inspection")
		}
		close(inspectGate)
		h.host.AwaitCall(t, start.Seq, "StopUnit", start.Unit, false) // the cleanup, held by the fake

		// T-1 (review 0011, pinned rule 18): the hold is L's preparation still in flight. L's 4 tokens
		// stay charged, and no other preparation starts. It is not a global EnforcementDown: a request that
		// does not fit waits on cpu, and one that fits waits grant_preparing behind L.
		mark = h.host.Mark()
		if c := h.chargedTokens(); c != 10 {
			t.Fatalf("charged tokens %d during the cleanup hold, want 10 (W 6 + L 4)", c)
		}
		// Both probes precede L (work) in the pass. Submit the fitting probe first so neither
		// sees an earlier CPU reservation. N and L each need 4 tokens and only 2 are free.
		n2 := h.submitOK(g, leaseReq("N2", "prod", 1, 0, "none"))
		N2 := str(t, n2, "lease_id")
		wantState(t, n2, "queued", "")
		wantReason(t, primary(t, n2), "grant_preparing", "", 0, L)
		n := h.submitOK(g, leaseReq("N", "prod", 4, 0, "none"))
		N := str(t, n, "lease_id")
		wantState(t, n, "queued", "")
		wantReason(t, primary(t, n), "cpu_capacity", "cpu", 2)
		for _, id := range []string{N, N2} {
			if cs := h.host.CallsSince(mark, "StartTransientUnit", leaseSlice("prod", id)); len(cs) != 0 {
				t.Fatal("a preparation started before the failed preparation's cleanup was confirmed")
			}
		}
		noForeignEnforcementWait(t, h, L)
		close(stopGate)
		h.host.AwaitStopped(t, start.Seq, start.Unit)
		h.awaitState(g, N, "granted") // capacity released once the cleanup confirmed; L waits out its 5 s retry
		h.awaitState(g, N2, "granted")
	})

	// 3g (review 0010 R6-13, pinned rule 17): a try-once request whose own preparation fails ends
	// timed_out(wait_timeout), with enforcement_unavailable as its last wait reason. It is never prepared again.
	t.Run("3g a failed try-once preparation ends timed_out", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		h.host.QueuePlan(fakehost.JobPlan{NoUnit: true})
		mark, before := h.host.Mark(), h.maxEventSeq()
		r := h.submit(v, leaseReq("T", "work", 1, 0, "none", "wait_timeout_s", 0))
		if r.status != http.StatusCreated {
			t.Fatalf("submit: %v, want 201", r)
		}
		wantState(t, r.obj, "timed_out", "wait_timeout")
		wantReason(t, primary(t, r.obj), "enforcement_unavailable", "", 0)
		T := str(t, r.obj, "lease_id")
		evs := h.eventsSince(before)
		one(t, eventsOf(evs, "enforcement_error", ""), "enforcement_error")
		if p := obj(t, one(t, eventsOf(evs, "lease_timed_out", T), "lease_timed_out"), "payload"); p["end_reason"] != "wait_timeout" {
			t.Fatalf("lease_timed_out payload %s, want end_reason wait_timeout", dump(p))
		}
		h.clk.Advance(6 * time.Second) // past the 5 s retry mark: a terminal lease is not prepared again
		wantState(t, h.getLease(v, T), "timed_out", "wait_timeout")
		if n := len(h.host.CallsSince(mark, "StartTransientUnit", leaseSlice("work", T))); n != 1 {
			t.Fatalf("%d starts of T's slice, want the one failed preparation", n)
		}
	})
}

// TestS4FailedGrantCommit: S-4 under crash-only on failed writer commits. When the grant commit fails,
// Daemon.Run exits fatally without stopping the slice or issuing any further grant or preparation; a fresh daemon
// on the same database and host state cleans up the leftover slice and grants L.
// pinned rule 20.
func TestS4FailedGrantCommit(t *testing.T) {
	h := newHarness(t)
	v := h.open("client-c", 600)
	gate := make(chan struct{})
	h.host.QueuePlan(fakehost.JobPlan{Gate: gate})
	mark := h.host.Mark()
	sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
	L, start := h.startedPrep(mark, v, "L", "work")
	ep := h.epoch()

	failMark, beforeFail := h.host.Mark(), h.maxEventSeq()
	h.st.FailNextCommit(errInjected)
	close(gate) // the slice is made right; the grant commit fails

	// (a) Crash-only: Run returns a fatal error, the daemon stops serving, and no grant, preparation or stop is
	// issued after the failure. The lease stays queued in SQLite and its leftover empty slice stays on the host.
	h.awaitFatal()
	recvCrash(t, sub, "submit L")
	h.assertNotServing()
	h.assertNoActivityAfter(failMark, beforeFail)
	if s := h.dbString("SELECT state FROM leases WHERE id = ?", L); s != "queued" {
		t.Fatalf("L is %s in the database after failed grant commit, want queued", s)
	}
	if _, ok := h.host.UnitProps(start.Unit); !ok {
		t.Fatalf("leftover slice %s was removed after the failed commit; crash-only must issue no stop", start.Unit)
	}

	// (b) A fresh daemon on the same DB and host state reconciles the leftover slice in phase B and grants L.
	restartMark := h.host.Mark()
	h.restartAfterCrash(time.Second)
	lv := h.awaitState(v, L, "granted")
	starts := h.host.CallsSince(restartMark, "StartTransientUnit", start.Unit)
	if len(starts) == 0 {
		t.Fatalf("no new StartTransientUnit for %s after restart", start.Unit)
	}
	stops := h.host.CallsSince(restartMark, "StopUnit", start.Unit)
	if !slices.ContainsFunc(stops, func(c fakehost.Call) bool {
		return c.Done && c.Err == nil && c.DoneSeq < starts[0].Seq
	}) {
		t.Fatalf("StopUnit(%s) did not complete successfully before the new StartTransientUnit", start.Unit)
	}
	if num(t, lv, "grant", "cpu_weight") != 400 {
		t.Fatalf("cpu_weight %v, want 400", get(lv, "grant", "cpu_weight"))
	}
	if !h.verifiedInThisStart(L) {
		t.Fatal("L's slice not verified after fresh daemon granted it")
	}
	hl := h.health()
	if str(t, hl, "status") != "ok" || healthCheck(t, hl, "db_writable") != "ok" {
		t.Fatalf("health on fresh daemon: %s, want ok", dump(hl))
	}
	if h.epoch() <= ep {
		t.Fatalf("epoch %d after restart, want > %d", h.epoch(), ep)
	}
}

// TestS8TryOnceBehindAPreparation: S-8 and 8b–8e at daemon level, on the fake Systemd's held JobRemoved.
func TestS8TryOnceBehindAPreparation(t *testing.T) {
	hold := fakehost.JobPlan{HoldJob: 8 * time.Second}
	setup := func(t *testing.T, plans ...fakehost.JobPlan) (*harness, sess, sess, string, <-chan reply) {
		h := newHarness(t)
		f := h.open("client-a", 600)
		s := h.open("client-b", 600)
		h.host.QueuePlan(plans...)
		mark := h.host.Mark()
		subA := h.submitAsync(f, leaseReq("A", "work", 1, 0, "none"))
		A, _ := h.startedPrep(mark, f, "A", "work")
		return h, f, s, A, subA
	}
	tryOnce := func(cpu int) map[string]any {
		return leaseReq("B", "prod", cpu, 0, "exclusive", "wait_timeout_s", 0)
	}

	t.Run("S-8 steps 1-3", func(t *testing.T) {
		h, f, s, A, subA := setup(t, hold, hold)
		b := h.submitOK(s, tryOnce(4)) // step 2
		B := str(t, b, "lease_id")
		wantState(t, b, "queued", "")
		if rs := reasonNames(t, b); !slices.Equal(rs, []string{"grant_preparing"}) {
			t.Fatalf("B's reasons %v, want only grant_preparing", rs)
		}
		wantReason(t, primary(t, b), "grant_preparing", "", 0, A)
		if d := ts(t, primary(t, b), "eta_at").Sub(h.clk.Wall()); d > 10*time.Second {
			t.Fatalf("B's eta_at is %v ahead, want within A's 10 s bound", d)
		}
		av := h.getLease(f, A)
		wantReason(t, primary(t, av), "grant_preparing", "", 0, []string{}...)

		mark := h.host.Mark()
		h.clk.Advance(8 * time.Second) // step 3: A's job ends, A is granted, B is picked
		recv(t, subA, "submit A")
		h.awaitState(f, A, "granted")
		h.startedPrep(mark, s, "B", "prod")
		bv := h.getLease(s, B)
		wantReason(t, primary(t, bv), "grant_preparing", "", 0, []string{}...)
		h.clk.Advance(8 * time.Second) // B's own preparation; it is never timed out at 10 s waited
		bv = h.awaitState(s, B, "granted")
		if w := waitMs(t, bv, "wait_ms_by_reason"); w["grant_preparing"] != 16000 || len(w) != 1 || num(t, bv, "waited_ms") != 16000 {
			t.Fatalf("B's waits %v / %v, want {grant_preparing: 16000} and waited_ms 16000", w, bv["waited_ms"])
		}
	})

	t.Run("8b does not fit beside A", func(t *testing.T) {
		h, _, s, _, _ := setup(t, hold)
		b := h.submitOK(s, tryOnce(12))
		wantState(t, b, "timed_out", "wait_timeout")
		wantReason(t, primary(t, b), "cpu_capacity", "cpu", 0)
	})

	t.Run("8c every preparation hangs", func(t *testing.T) {
		// "Hangs" covers the whole preparation: JobRemoved never comes and the inspection never answers, so A
		// holds the one preparation until its 10 s bound (R6-11) and then fails closed (pinned rule 9).
		hangs := func() fakehost.JobPlan { return fakehost.JobPlan{Hang: true, InspectGate: make(chan struct{})} }
		h, f, s, A, subA := setup(t, hangs(), hangs())
		B := str(t, h.submitOK(s, tryOnce(4)), "lease_id")
		mark := h.host.Mark()
		h.clk.Advance(8 * time.Second) // A's start budget ends; its inspection hangs
		h.clk.Advance(2 * time.Second) // A's bound: B has 10 s of waited time
		bv := h.awaitState(s, B, "timed_out")
		wantReason(t, primary(t, bv), "grant_preparing", "", 0, A)
		if num(t, bv, "waited_ms") != 10000 {
			t.Fatalf("B waited %v, want 10000", bv["waited_ms"])
		}
		recv(t, subA, "submit A")
		h.awaitReason(f, A, "enforcement_unavailable") // A's preparation failed closed at its bound
		if n := len(h.host.CallsSince(mark, "StartTransientUnit", leaseSlice("prod", B))); n != 0 {
			t.Fatal("B was picked; it must be timed out before any pick")
		}
	})

	t.Run("8d B's own preparation finds no slice", func(t *testing.T) {
		h, f, s, A, subA := setup(t, hold, fakehost.JobPlan{HoldJob: 8 * time.Second, NoUnit: true})
		B := str(t, h.submitOK(s, tryOnce(4)), "lease_id")
		mark := h.host.Mark()
		h.clk.Advance(8 * time.Second)
		recv(t, subA, "submit A")
		h.awaitState(f, A, "granted")
		h.startedPrep(mark, s, "B", "prod")
		h.clk.Advance(8 * time.Second)
		bv := h.awaitState(s, B, "timed_out")
		wantState(t, bv, "timed_out", "wait_timeout") // R6-13: the contract's end, no new end_reason
		wantReason(t, primary(t, bv), "enforcement_unavailable", "", 0)
		w := waitMs(t, bv, "wait_ms_by_reason")
		if w["grant_preparing"] != 16000 || num(t, bv, "waited_ms") != sumMs(w) {
			t.Fatalf("B's waits %v / %v, want grant_preparing 16000 (behind A and its own) and waited_ms = Σ", w, bv["waited_ms"])
		}
	})

	t.Run("8e C orders before B and is picked when A ends", func(t *testing.T) {
		h, f, s, _, subA := setup(t, hold, hold)
		C := str(t, h.submitOK(s, leaseReq("C", "prod", 2, 0, "none")), "lease_id")
		B := str(t, h.submitOK(s, tryOnce(4)), "lease_id")
		mark := h.host.Mark()
		h.clk.Advance(8 * time.Second)
		recv(t, subA, "submit A")
		h.startedPrep(mark, s, "C", "prod")
		h.clk.Advance(2 * time.Second) // B has waited 10 s behind A and C
		bv := h.awaitState(s, B, "timed_out")
		wantReason(t, primary(t, bv), "grant_preparing", "", 0, C)
		if num(t, bv, "waited_ms") != 10000 {
			t.Fatalf("B waited %v, want exactly 10000: timed out when its wait reached 10 s, never later", bv["waited_ms"])
		}
		h.clk.Advance(6 * time.Second)
		h.awaitState(s, C, "granted")
		_ = f
		if n := len(h.host.CallsSince(mark, "StartTransientUnit", leaseSlice("prod", B))); n != 0 {
			t.Fatal("B was prepared")
		}
	})
}
