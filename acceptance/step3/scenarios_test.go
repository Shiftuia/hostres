package acceptance_test

// The scenarios of S-16 row 3 (docs/acceptance-scenarios.md), step by step, on a slots-mode daemon:
// S-2e, S-5, S-6, S-7, S-10, S-11 (paths without draining), S-12 (12–12e), S-13 (steps 1–3), S-14.
// Slots mode has no slice, so `draining` never occurs (ADR-0001 §3, §9); where a scenario step depends on a
// populated slice, the test checks the documented slots result instead and says so.

import (
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/daemon"
)

func wantReason(t testing.TB, r map[string]any, reason, resource string, shortBy int64, blockedBy ...string) {
	t.Helper()
	if str(t, r, "reason") != reason {
		t.Fatalf("reason %v, want %s: %s", r["reason"], reason, dump(r))
	}
	if resource == "" {
		if r["resource"] != nil || r["short_by"] != nil {
			t.Fatalf("%s: resource and short_by must be null: %s", reason, dump(r))
		}
	} else {
		if str(t, r, "resource") != resource {
			t.Fatalf("%s: resource %v, want %s", reason, r["resource"], resource)
		}
		if shortBy > 0 && num(t, r, "short_by") != shortBy {
			t.Fatalf("%s: short_by %v, want %d", reason, r["short_by"], shortBy)
		}
	}
	if blockedBy != nil && !slices.Equal(strList(t, r, "blocked_by"), blockedBy) {
		t.Fatalf("%s: blocked_by %v, want %v", reason, r["blocked_by"], blockedBy)
	}
}

func confirmDenied(t testing.TB, evs []map[string]any, leaseID, state string) {
	t.Helper()
	ev := one(t, eventsOf(evs, "lease_confirm_denied", leaseID), "lease_confirm_denied")
	p := obj(t, ev, "payload")
	if p["cause"] != "not_granted" || p["lease_state"] != state || num(t, p, "peer_pid") != int64(os.Getpid()) {
		t.Fatalf("lease_confirm_denied payload %s, want {cause: not_granted, lease_state: %s, peer_pid: %d}",
			dump(p), state, os.Getpid())
	}
}

// TestS2eSlotsModeFence: S-2e. S-2a in slots mode ends with the same confirm denial; S-2b gives the documented
// weaker result: the lease ends `expired` at once, never `draining`, and M is granted while the payload may
// still run; a GPU lease that ends `expired` holds the GPU back for gpu_lock_delay_s.
// Spec: ADR-0001 §3, §5.2, §7.2 (slots), §9; FR-17, FR-20, FR-25, FR-51, FR-78.
func TestS2eSlotsModeFence(t *testing.T) {
	setup := func(t *testing.T) (*harness, sess, sess, string, string) {
		h := newHarness(t)
		f := h.open("faro", 300)
		g := h.open("video-studio", 600)
		l := h.submitOK(f, leaseReq("run-L", "work", 2, 0, "none"))
		wantState(t, l, "granted", "")
		m := h.submitOK(g, leaseReq("render-M", "work", 11, 0, "none"))
		wantState(t, m, "queued", "")
		L, M := str(t, l, "lease_id"), str(t, m, "lease_id")
		wantReason(t, primary(t, m), "cpu_capacity", "cpu", 1, L)
		return h, f, g, L, M
	}

	t.Run("S-2a: expiry before confirm", func(t *testing.T) {
		h, f, g, L, M := setup(t)
		before := h.maxEventSeq()
		h.clk.Advance(301 * time.Second) // F never heartbeats; ttl_s = 300
		lv := h.getLease(f, L)           // F's secret still reads (FR-25)
		wantState(t, lv, "expired", "session_expired")
		if has(lv, "confirmed_at") {
			t.Fatal("L has confirmed_at although nothing was confirmed")
		}
		if w := slotsUsage(t, lv["usage"]); w < 300_000 || w > 301_000 {
			t.Fatalf("usage.wall_ms = %d, want the boot-clock hold time (300–301 s)", w)
		}
		wantState(t, h.getLease(g, M), "granted", "")

		r := h.confirm(L) // step 4: hostres exec from the re-created unit
		wantErr(t, r, "lease_expired")
		if str(t, r.obj, "lease_id") != L || str(t, r.obj, "lease_state") != "expired" || str(t, r.obj, "end_reason") != "session_expired" {
			t.Fatalf("tombstone: %v", r)
		}
		confirmDenied(t, h.eventsSince(before), L, "expired")
		if lv2 := h.getLease(f, L); !jsonEqual(lv2, lv) {
			t.Fatalf("the denied confirm changed L:\n%s\n%s", dump(lv), dump(lv2))
		}
		st := h.status() // step 5: Σ charged = M only
		if num(t, st, "capacity", "cpu", "charged_tokens") != 11 {
			t.Fatalf("charged tokens %v, want 11 (M only)", get(st, "capacity", "cpu", "charged_tokens"))
		}
		var ids []string
		for _, l := range list(t, st, "leases") {
			ids = append(ids, str(t, l, "lease_id"))
		}
		if !slices.Equal(ids, []string{M}) {
			t.Fatalf("status leases %v, want [M]", ids)
		}
	})

	t.Run("S-2b in slots: confirm, then expiry ends the lease at once", func(t *testing.T) {
		h, f, g, L, M := setup(t)
		rev0 := num(t, h.getLease(f, L), "rev")
		r := h.confirm(L)
		if r.status != 200 {
			t.Fatalf("confirm of a granted lease: %v", r)
		}
		wantState(t, r.obj, "granted", "")
		if !has(r.obj, "confirmed_at") || num(t, r.obj, "rev") != rev0+1 {
			t.Fatalf("first confirm must set confirmed_at and bump rev (%d → %d): %v", rev0, rev0+1, r)
		}
		r2 := h.confirm(L)
		if r2.status != 200 || num(t, r2.obj, "rev") != rev0+1 || r2.obj["confirmed_at"] != r.obj["confirmed_at"] {
			t.Fatalf("a second confirm while granted succeeds without a change (FR-20 \"the first success\"): %v", r2)
		}
		before := h.maxEventSeq()
		h.clk.Advance(301 * time.Second)
		lv := h.getLease(f, L)
		wantState(t, lv, "expired", "session_expired") // slots: no draining (ADR-0001 §3)
		if lv["confirmed_at"] != r.obj["confirmed_at"] {
			t.Fatal("confirmed_at changed at expiry")
		}
		slotsUsage(t, lv["usage"])
		wantState(t, h.getLease(g, M), "granted", "") // M is granted while cli may still run (S-2e)
		evs := h.eventsSince(before)
		if len(eventsOf(evs, "lease_draining", L)) != 0 {
			t.Fatal("slots mode emitted lease_draining")
		}
		checkTerminalEvent(t, h, f, L, "lease_expired", "granted")

		rel := h.release(f, L, "success") // step 4: faro resumes with F's old secret
		wantErr(t, rel, "lease_expired")
		if str(t, rel.obj, "lease_id") != L {
			t.Fatalf("tombstone without lease_id: %v", rel)
		}
		if lv2 := h.getLease(f, L); !jsonEqual(lv2, lv) {
			t.Fatal("terminal view changed")
		}
	})

	t.Run("FR-51: an expired GPU lease holds the GPU for gpu_lock_delay_s", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 60)
		g := h.open("video-studio", 600)
		L := str(t, h.submitOK(f, leaseReq("gpu-L", "work", 1, 0, "exclusive")), "lease_id")
		n := h.submitOK(g, leaseReq("gpu-N", "work", 1, 0, "exclusive"))
		N := str(t, n, "lease_id")
		wantReason(t, primary(t, n), "gpu_held", "gpu", 1, L)
		if get(h.status(), "capacity", "gpu", "holder_lease_id") != L {
			t.Fatal("status gpu holder is not L")
		}
		h.clk.Advance(61 * time.Second)
		lv := h.getLease(f, L)
		wantState(t, lv, "expired", "session_expired")
		nv := h.getLease(g, N)
		wantState(t, nv, "queued", "")
		wantReason(t, primary(t, nv), "gpu_lock_delay", "gpu", 0)
		st := h.status()
		if get(st, "capacity", "gpu", "holder_lease_id") != nil {
			t.Fatal("an ended lease still holds the GPU")
		}
		until := ts(t, st, "capacity", "gpu", "lock_delay_until")
		if d := until.Sub(ts(t, lv, "ended_at")); d != 15*time.Second {
			t.Fatalf("lock_delay_until − ended_at = %v, want gpu_lock_delay_s = 15 s", d)
		}
		left := until.Sub(ts(t, st, "now"))
		h.clk.Advance(left - time.Second)
		wantState(t, h.getLease(g, N), "queued", "")
		h.clk.Advance(time.Second)
		wantState(t, h.getLease(g, N), "granted", "")
	})

	t.Run("FR-51: a clean GPU release has no lock delay", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		g := h.open("video-studio", 600)
		L := str(t, h.submitOK(f, leaseReq("gpu-L", "work", 1, 0, "exclusive")), "lease_id")
		N := str(t, h.submitOK(g, leaseReq("gpu-N", "work", 1, 0, "exclusive")), "lease_id")
		ok2xx(t, h.release(f, L, "success"), "release")
		wantState(t, h.getLease(g, N), "granted", "")
		if get(h.status(), "capacity", "gpu", "lock_delay_until") != nil {
			t.Fatal("lock delay set after a clean release")
		}
	})
}

// TestS5CancelBySessionAndRequestID: S-5a, 5b and 5c (5c without draining: slots mode).
// Spec: ADR-0001 §2 (cancel by request, X-2), §3; FR-10, FR-15, FR-24; contracts/README.md "Replay".
func TestS5CancelBySessionAndRequestID(t *testing.T) {
	t.Run("5a: queued, the submit reply was lost", func(t *testing.T) {
		h := newHarness(t)
		g := h.open("video-studio", 600)
		h.submitOK(g, leaseReq("W", "work", 12, 0, "none"))
		f := h.open("faro", 300)
		R := leaseReq("01JDGH8A-start", "work", 4, 0, "none")
		_ = h.submit(f, R) // the reply is lost
		rows := h.dbInt("SELECT count(*) FROM leases")

		r := h.submit(f, R) // cancel by request: replay
		if r.status != 200 {
			t.Fatalf("replay: want 200, got %v", r)
		}
		wantState(t, r.obj, "queued", "")
		L := str(t, r.obj, "lease_id")
		rel := h.release(f, L, "abandoned")
		if rel.status != 200 {
			t.Fatalf("release: %v", rel)
		}
		if rel.obj["state"] != "cancelled" || rel.obj["end_reason"] != "client_cancel" || rel.obj["outcome"] != "abandoned" ||
			rel.obj["replay"] != false || rel.obj["usage"] != nil {
			t.Fatalf("receipt: %s", rel.raw)
		}
		lv := h.getLease(f, L)
		wantState(t, lv, "cancelled", "client_cancel")
		if lv["outcome"] != "abandoned" || has(lv, "granted_at") || has(lv, "usage") {
			t.Fatalf("cancelled view: %s", dump(lv))
		}

		r = h.submit(f, R) // repeat both calls
		if r.status != 200 || !jsonEqual(r.obj, lv) {
			t.Fatalf("replay after cancel: want 200 and the cancelled view, got %v", r)
		}
		rel = h.release(f, L, "abandoned")
		if rel.status != 200 || rel.obj["state"] != "cancelled" || rel.obj["replay"] != true {
			t.Fatalf("release replay: %v", rel)
		}
		r = h.submit(f, R) // the delayed copy of the original submit
		if r.status != 200 || !jsonEqual(r.obj, lv) {
			t.Fatalf("delayed submit: want 200 and the cancelled view, got %v", r)
		}
		if n := h.dbInt("SELECT count(*) FROM leases"); n != rows {
			t.Fatalf("lease rows %d → %d: a replay added a row", rows, n)
		}
		if n := h.dbInt("SELECT count(*) FROM leases WHERE session_id = ? AND request_id = ?", f.id, "01JDGH8A-start"); n != 1 {
			t.Fatalf("%d rows for (F, R), want 1", n)
		}
	})

	t.Run("5b: the submit never landed", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 300)
		R := leaseReq("01JDGH8B-start", "work", 4, 0, "none")
		lv := h.submitOK(f, R) // the "replay" creates L, granted at once (slots)
		wantState(t, lv, "granted", "")
		L := str(t, lv, "lease_id")
		before := h.maxEventSeq()
		rel := h.release(f, L, "abandoned")
		if rel.status != 200 || rel.obj["state"] != "released" || rel.obj["end_reason"] != "client_release" ||
			rel.obj["outcome"] != "abandoned" || rel.obj["replay"] != false {
			t.Fatalf("release of a granted lease with an empty slice: %v", rel)
		}
		slotsUsage(t, rel.obj["usage"])
		c := h.confirm(L) // faro's racing Prepare started its unit
		wantErr(t, c, "lease_released")
		confirmDenied(t, h.eventsSince(before), L, "released")
	})

	t.Run("5c: granted and confirmed (slots: released, no draining)", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 300)
		L := str(t, h.submitOK(f, leaseReq("01JDGH8C-start", "work", 4, 0, "none")), "lease_id")
		h.clk.Advance(3 * time.Second)
		if r := h.confirm(L); r.status != 200 {
			t.Fatalf("confirm: %v", r)
		}
		h.clk.Advance(4 * time.Second)
		rel := h.release(f, L, "success")
		if rel.status != 200 || rel.obj["state"] != "released" || rel.obj["replay"] != false {
			t.Fatalf("release: %v", rel)
		}
		if w := slotsUsage(t, rel.obj["usage"]); w != 7000 {
			t.Fatalf("usage.wall_ms = %d, want 7000 (boot-clock hold)", w)
		}
		rep := h.release(f, L, "success")
		if rep.status != 200 || rep.obj["state"] != "released" || rep.obj["replay"] != true || !jsonEqual(rep.obj["usage"], rel.obj["usage"]) {
			t.Fatalf("replayed release must answer released with the same usage: %v", rep)
		}
		lv := h.getLease(f, L)
		if !jsonEqual(lv["usage"], rel.obj["usage"]) {
			t.Fatal("view usage differs from the receipt")
		}
	})
}

// TestS6VariantsReplayAfterLostReply: S-6. Spec: ADR-0001 §2 (replay on the canonical request, X-12), §5.4;
// FR-10, FR-14; wait-status.schema.json (wait_deadline_at).
func TestS6VariantsReplayAfterLostReply(t *testing.T) {
	h := newHarness(t)
	holder := h.open("faro", 600)
	H := str(t, h.submitOK(holder, leaseReq("gpu-holder", "work", 1, 0, "exclusive")), "lease_id")
	v := h.open("variants", 600)

	// Step 1: the request is built once (wait_timeout_s = max(0, deadline − now − 120) = 900) and stored.
	stored := []byte(`{"request_id":"variants:job-8812","class":"interactive","cpu_tokens":6,"mem_mib":6144,` +
		`"gpu":"exclusive","max_hold_s":1800,"wait_timeout_s":900,"holder_label":"variants job 8812"}`)
	if _, err := contractv1.Decode("lease-request.schema.json", stored); err != nil {
		t.Fatalf("test bug: %v", err)
	}
	// Step 2: submit; the reply is lost.
	first := h.submit(v, stored)
	if first.status != 201 {
		t.Fatalf("first submit: %v", first)
	}
	L := str(t, first.obj, "lease_id")
	wantState(t, first.obj, "queued", "")
	wantReason(t, primary(t, first.obj), "gpu_held", "gpu", 1, H)
	deadline := ts(t, first.obj, "wait", "wait_deadline_at")

	// Step 3: 10 s later the retry sends the stored bytes.
	h.clk.Advance(10 * time.Second)
	r := h.submit(v, stored)
	if r.status != 200 || str(t, r.obj, "lease_id") != L || num(t, r.obj, "seq") != num(t, first.obj, "seq") {
		t.Fatalf("replay: want 200 and the same lease, got %v", r)
	}
	if d := ts(t, r.obj, "wait", "wait_deadline_at"); !d.Equal(deadline) {
		t.Fatalf("wait_deadline_at moved on replay: %v → %v (it counts from the first enqueue)", deadline, d)
	}
	if num(t, r.obj, "wait", "eligible_wait_ms") != 10_000 {
		t.Fatalf("eligible_wait_ms = %v, want 10000", get(r.obj, "wait", "eligible_wait_ms"))
	}
	reordered := []byte(` { "holder_label" : "variants job 8812", "wait_timeout_s":900, "max_hold_s":1800, "gpu":"exclusive",` +
		`"mem_mib":6144, "cpu_tokens":6, "class":"interactive", "request_id":"variants:job-8812" } `)
	if r := h.submit(v, reordered); r.status != 200 || str(t, r.obj, "lease_id") != L {
		t.Fatalf("replay with another key order (FR-10): %v", r)
	}
	conflict := []byte(`{"request_id":"variants:job-8812","class":"interactive","cpu_tokens":6,"mem_mib":6144,` +
		`"gpu":"exclusive","max_hold_s":1800,"wait_timeout_s":890,"holder_label":"variants job 8812"}`)
	wantErr(t, h.submit(v, conflict), "idempotency_conflict") // a recomputed wait_timeout_s is another request

	// Step 4: at deadline_at − 120 the engine cancels by request, whatever the broker timeout says.
	h.clk.Advance(400 * time.Second)
	ok2xx(t, h.heartbeat(v), "heartbeat")
	ok2xx(t, h.heartbeat(holder), "heartbeat")
	h.clk.Advance(370 * time.Second) // t = 780 s = 900 − 120
	ok2xx(t, h.heartbeat(v), "heartbeat")
	r = h.submit(v, stored)
	if r.status != 200 || str(t, r.obj, "lease_id") != L {
		t.Fatalf("replay before cancel: %v", r)
	}
	wantState(t, r.obj, "queued", "")
	if d := ts(t, r.obj, "wait", "wait_deadline_at"); !d.Equal(deadline) {
		t.Fatalf("wait_deadline_at moved: %v → %v", deadline, d)
	}
	rel := h.release(v, L, "abandoned")
	if rel.status != 200 || rel.obj["state"] != "cancelled" || rel.obj["end_reason"] != "client_cancel" {
		t.Fatalf("cancel by request: %v", rel)
	}
	if w := num(t, rel.obj, "waited_ms"); w != 780_000 {
		t.Fatalf("waited_ms = %d, want 780000", w)
	}
}

// TestS7RequestIDReusedInNewSession: S-7 (slots: L1 ends expired at session expiry instead of draining).
// Spec: ADR-0001 §2 ("the same request_id in a new session is a new, unrelated request"); FR-10, FR-25, FR-3.
func TestS7RequestIDReusedInNewSession(t *testing.T) {
	h := newHarness(t)
	f1 := h.open("faro", 300)
	const K = "01JDGH9K-start"
	l1 := h.submitOK(f1, leaseReq(K, "work", 2, 0, "none"))
	L1 := str(t, l1, "lease_id")
	if r := h.confirm(L1); r.status != 200 { // step 1: the unit runs, confirmed
		t.Fatalf("confirm: %v", r)
	}

	h.clk.Advance(301 * time.Second) // step 2: faro is down for more than 300 s
	hb := h.heartbeat(f1)            // step 3
	wantErr(t, hb, "session_ended")
	if hb.obj["session_end_reason"] != "ttl_elapsed" {
		t.Fatalf("session_ended without ttl_elapsed: %v", hb)
	}
	f2 := h.open("faro", 300)
	v1 := h.getLease(f1, L1)
	wantState(t, v1, "expired", "session_expired") // slots result (cgroup mode: draining)

	l2 := h.submitOK(f2, leaseReq(K, "work", 2, 0, "none")) // step 4
	L2 := str(t, l2, "lease_id")
	if L2 == L1 || num(t, l2, "seq") <= num(t, l1, "seq") || str(t, l2, "session_id") != f2.id {
		t.Fatalf("K in F2 must be a new lease with a new id and a later seq: %s", dump(l2))
	}
	wantState(t, l2, "granted", "")
	if v := h.getLease(f1, L1); !jsonEqual(v, v1) {
		t.Fatal("L1 changed when K was submitted in F2")
	}
	wantErr(t, h.confirm(L1), "lease_expired") // step 5: a unit for L1's cached grant is denied

	if r := h.lookup(f1, K); r.status != 200 || str(t, r.obj, "lease_id") != L1 {
		t.Fatalf("lookup of K in F1: %v", r)
	}
	if r := h.lookup(f2, K); r.status != 200 || str(t, r.obj, "lease_id") != L2 {
		t.Fatalf("lookup of K in F2: %v", r)
	}
}

// checkRebased: exactly n clock_rebased events (warning) with a backward divergence of about an hour, counted in
// metrics; health shows clock_monotonic failed and every other check not failed.
func checkRebased(t *testing.T, h *harness, n int) {
	t.Helper()
	evs := eventsOf(h.allEvents(), "clock_rebased", "")
	if len(evs) != n {
		t.Fatalf("%d clock_rebased events, want %d (one per step, FR-7)", len(evs), n)
	}
	for _, e := range evs {
		if d := num(t, e, "payload", "wall_minus_mono_ms"); d > -3_598_000 || d < -3_602_000 {
			t.Fatalf("clock_rebased wall_minus_mono_ms = %d, want about −3600000", d)
		}
	}
	if got := get(h.metrics(), "alerts", "clock_rebased"); n > 0 && dump(got) != dump(n) {
		t.Fatalf("metrics.alerts.clock_rebased = %v, want %d", got, n)
	}
	hl := h.health()
	if healthCheck(t, hl, "clock_monotonic") != "failed" {
		t.Fatalf("health clock_monotonic is not failed after a step: %s", dump(hl))
	}
	for _, c := range list(t, hl, "checks") {
		if c["check"] != "clock_monotonic" && c["result"] == "failed" {
			t.Fatalf("health check %v failed after a wall step: %s", c["check"], dump(hl))
		}
	}
	if hl["status"] == "failing" {
		t.Fatal("health failing after a wall step")
	}
}

// TestS10BackwardWallClockStep: S-10, each point of the list in its own subtest (slots mode has no phase B, so
// the first point is "between daemon start and the first call"). Spec: ADR-0001 §2 Clock; FR-7, FR-14, FR-4.
func TestS10BackwardWallClockStep(t *testing.T) {
	const step = -time.Hour

	t.Run("between start and the first call", func(t *testing.T) {
		h := newHarness(t)
		h.clk.StepWall(step)
		checkRebased(t, h, 1)
		f := h.open("faro", 600)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		ok2xx(t, h.release(f, L, "success"), "release")
		checkRebased(t, h, 1)
	})

	t.Run("between enqueue and resume of a paused class", func(t *testing.T) {
		h := newHarness(t)
		ok2xx(t, h.setSwitch("pause_work", 1), "pause")
		f := h.open("faro", 600)
		l := h.submitOK(f, leaseReq("L", "work", 2, 0, "none", "wait_timeout_s", 600))
		wantReason(t, primary(t, l), "class_paused", "", 0)
		h.clk.StepWall(step)
		h.clk.Advance(5 * time.Second)
		ok2xx(t, h.setSwitch("pause_work", 0), "resume")
		lv := h.getLease(f, str(t, l, "lease_id"))
		wantState(t, lv, "granted", "")
		if w := waitMs(t, lv, "wait_ms_by_reason"); num(t, lv, "waited_ms") != 5000 || w["class_paused"] != 5000 || sumMs(w) != 5000 {
			t.Fatalf("waits %v / %v, want 5000 under class_paused", lv["waited_ms"], w)
		}
		checkRebased(t, h, 1)
	})

	t.Run("between grant and confirm", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		h.clk.StepWall(step)
		if r := h.confirm(L); r.status != 200 || !has(r.obj, "confirmed_at") {
			t.Fatalf("confirm after a wall step: %v", r)
		}
		checkRebased(t, h, 1)
	})

	t.Run("after lease_wait_long and before the grant", func(t *testing.T) {
		h := newHarness(t, func(c *daemon.Config) { c.WaitAlertS = 60 })
		g := h.open("video-studio", 600)
		W := str(t, h.submitOK(g, leaseReq("W", "work", 12, 0, "none")), "lease_id")
		f := h.open("faro", 600)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		h.clk.Advance(61 * time.Second)
		ev := one(t, eventsOf(h.allEvents(), "lease_wait_long", L), "lease_wait_long")
		if ev["severity"] != "warning" {
			t.Fatal("lease_wait_long is not a warning")
		}
		h.clk.StepWall(step)
		ok2xx(t, h.release(g, W, "success"), "release W")
		lv := h.getLease(f, L)
		wantState(t, lv, "granted", "")
		if w := waitMs(t, lv, "wait_ms_by_reason"); num(t, lv, "waited_ms") != 61_000 || w["cpu_capacity"] != 61_000 {
			t.Fatalf("waits %v / %v, want 61000 under cpu_capacity", lv["waited_ms"], w)
		}
		one(t, eventsOf(h.allEvents(), "lease_wait_long", L), "lease_wait_long (FR-38: exactly one)")
		checkRebased(t, h, 1)
	})

	t.Run("between grant and end", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		h.clk.Advance(10 * time.Second)
		h.clk.StepWall(step)
		h.clk.Advance(2 * time.Second)
		rel := h.release(f, L, "success")
		ok2xx(t, rel, "release")
		if w := slotsUsage(t, rel.obj["usage"]); w != 12_000 {
			t.Fatalf("usage.wall_ms = %d, want 12000: the boot-clock hold time, not the wall difference", w)
		}
		checkRebased(t, h, 1)
	})

	t.Run("TTL unchanged by the step", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 60)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		h.clk.StepWall(step)
		h.clk.Advance(59 * time.Second)
		wantState(t, h.getLease(f, L), "granted", "")
		h.clk.Advance(2 * time.Second)
		wantState(t, h.getLease(f, L), "expired", "session_expired")
		checkRebased(t, h, 1)
	})

	t.Run("wait timeout unchanged by the step", func(t *testing.T) {
		h := newHarness(t)
		g := h.open("video-studio", 600)
		h.submitOK(g, leaseReq("W", "work", 12, 0, "none"))
		f := h.open("faro", 600)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none", "wait_timeout_s", 30)), "lease_id")
		h.clk.StepWall(step)
		h.clk.Advance(29 * time.Second)
		wantState(t, h.getLease(f, L), "queued", "")
		h.clk.Advance(time.Second)
		lv := h.getLease(f, L)
		wantState(t, lv, "timed_out", "wait_timeout")
		if num(t, lv, "waited_ms") != 30_000 {
			t.Fatalf("waited_ms = %v, want 30000", lv["waited_ms"])
		}
		checkRebased(t, h, 1)
	})
}

// TestS11TerminalEventsCarryUsage: S-11 on the paths without draining. Spec: ADR-0001 §3 (terminal view), §13,
// §14; FR-26, FR-65, FR-87, FR-91; event.schema.json (usage exactly on holding → terminal).
func TestS11TerminalEventsCarryUsage(t *testing.T) {
	t.Run("granted → released(client_release); an injected commit failure leaves nothing", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		h.clk.Advance(5 * time.Second)
		snap := h.snapshotTables()
		beforeFail := h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		wantErr(t, h.release(f, L, "success"), "internal")
		h.awaitFatal()
		h.assertNotServing()
		if h.snapshotTables() != snap {
			t.Fatal("a failed release commit left state, a receipt or an event visible")
		}
		h.assertNoGrantsAfter(beforeFail)
		h.restartAfterCrash(0) // fresh daemon on the same DB; 0 downtime preserves the 5 s hold time
		if hl := h.health(); hl["status"] != "ok" || healthCheck(t, hl, "db_writable") != "ok" {
			t.Fatalf("health on fresh daemon: %s, want ok", dump(hl))
		}
		wantState(t, h.getLease(f, L), "granted", "")
		rel := h.release(f, L, "success")
		if rel.status != 200 || rel.obj["replay"] != false || rel.obj["state"] != "released" {
			t.Fatalf("release on fresh daemon: %v", rel)
		}
		if h.health()["status"] != "ok" {
			t.Fatal("health not ok after a successful commit")
		}
		view := checkTerminalEvent(t, h, f, L, "lease_released", "granted")
		if slotsUsage(t, view["usage"]) != 5000 {
			t.Fatal("usage.wall_ms is not the 5 s hold")
		}
		if n := h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", L); n != 1 {
			t.Fatalf("%d receipts for L, want 1", n)
		}
	})

	t.Run("granted → released(session_closed); an injected commit failure leaves nothing", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		snap := h.snapshotTables()
		beforeFail := h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		wantErr(t, h.closeSession(f, "failure"), "internal")
		h.awaitFatal()
		h.assertNotServing()
		if h.snapshotTables() != snap {
			t.Fatal("a failed session close left state visible")
		}
		h.assertNoGrantsAfter(beforeFail)
		h.restartAfterCrash(time.Second)
		if hl := h.health(); hl["status"] != "ok" || healthCheck(t, hl, "db_writable") != "ok" {
			t.Fatalf("health on fresh daemon: %s, want ok", dump(hl))
		}
		wantState(t, h.getLease(f, L), "granted", "")
		c := h.closeSession(f, "failure")
		ok2xx(t, c, "close")
		if c.obj["state"] != "closed" || c.obj["end_reason"] != "client_close" || has(c.obj, "secret") {
			t.Fatalf("closed session view: %s", c.raw)
		}
		view := checkTerminalEvent(t, h, f, L, "lease_released", "granted")
		wantState(t, view, "released", "session_closed")
		if view["outcome"] != "failure" {
			t.Fatalf("lease outcome %v, want the close outcome failure (session-close.schema.json)", view["outcome"])
		}
		wantErr(t, h.release(f, L, "success"), "lease_released") // ended another way: tombstone (FR-15)
	})

	t.Run("granted → expired(session_expired)", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 60)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		h.clk.Advance(61 * time.Second)
		checkTerminalEvent(t, h, f, L, "lease_expired", "granted")
		if n := h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", L); n != 1 {
			t.Fatalf("%d receipts, want 1", n)
		}
	})

	t.Run("granted → expired(host_reboot)", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 2, 0, "none")), "lease_id")
		h.reboot(30 * time.Second)
		view := checkTerminalEvent(t, h, f, L, "lease_expired", "granted")
		wantState(t, view, "expired", "host_reboot")
	})

	t.Run("queued and enqueue endings carry no usage", func(t *testing.T) {
		h := newHarness(t)
		g := h.open("video-studio", 600)
		h.submitOK(g, leaseReq("W", "work", 12, 0, "none"))
		f := h.open("faro", 600)
		C := str(t, h.submitOK(f, leaseReq("C", "work", 1, 0, "none")), "lease_id")
		ok2xx(t, h.release(f, C, "abandoned"), "cancel")
		to := h.submitOK(f, leaseReq("T", "work", 1, 0, "none", "wait_timeout_s", 0))
		wantState(t, to, "timed_out", "wait_timeout") // try once, not picked in its first pass (FR-14)
		V := str(t, h.submitOK(f, leaseReq("V", "work", 1, 0, "none")), "lease_id")
		rv := h.revoke(V)
		ok2xx(t, rv, "revoke")
		wantState(t, rv.obj, "revoked", "operator_revoke")
		rj := h.submit(f, leaseReq("J", "work", 13, 0, "none"))
		wantErr(t, rj, "lease_rejected")
		ends := map[string]string{C: "lease_cancelled", str(t, to, "lease_id"): "lease_timed_out", V: "lease_revoked",
			str(t, rj.obj, "lease_id"): "lease_rejected"}
		evs := h.allEvents()
		for id, kind := range ends {
			one(t, eventsOf(evs, kind, id), kind)
			for _, e := range leaseEvents(evs, id) {
				if has(e, "payload", "usage") {
					t.Fatalf("%s of a lease that was never granted carries usage: %s", e["kind"], dump(e))
				}
			}
			if has(h.getLease(f, id), "usage") {
				t.Fatalf("view of %s has usage", kind)
			}
		}
	})

	t.Run("the contract rejects the S-11 invalid events", func(t *testing.T) {
		for _, name := range []string{"invalid-holding-terminal-without-usage.json", "invalid-usage-without-grant.json"} {
			data, err := os.ReadFile(repoRoot + "/contracts/examples/event/" + name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := contractv1.Decode("event.schema.json", data); err == nil {
				t.Errorf("event/%s decoded; S-11 step 3 requires a rejection", name)
			}
		}
	})
	// Step 4 (a projection reads the view on a trigger) is TestClientProjectionReadsTheViewOnATrigger.
}

// TestS12LookupByRequestAfterLostSubmit: S-12, steps 1–4 and variants 12b–12e.
// Spec: ADR-0001 §2 (lookup by request, V-4), §14 (retention); FR-25, FR-27; NFR-14.
func TestS12LookupByRequestAfterLostSubmit(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 300)
	const K = "01JDGHAK-start"
	_ = h.submit(f, leaseReq(K, "work", 2, 0, "none")) // step 1: committed granted, the reply is lost
	h.clk.Advance(400 * time.Second)                   // step 2: F expires at 300 s; L ends expired
	hb := h.heartbeat(f)                               // step 3
	wantErr(t, hb, "session_ended")
	rows, evs := h.dbInt("SELECT count(*) FROM leases"), h.maxEventSeq()
	r := h.lookup(f, K)
	if r.status != 200 {
		t.Fatalf("lookup by request after the session ended: %v", r)
	}
	view := r.obj
	L := str(t, view, "lease_id")
	wantState(t, view, "expired", "session_expired")
	if has(view, "confirmed_at") || !has(view, "waited_ms") || !has(view, "wait_ms_by_reason") {
		t.Fatalf("terminal view: %s", dump(view))
	}
	slotsUsage(t, view["usage"])
	if !jsonEqual(h.getLease(f, L), view) {
		t.Fatal("lookup by request differs from GET /v1/leases/L")
	}
	if h.dbInt("SELECT count(*) FROM leases") != rows || h.maxEventSeq() != evs {
		t.Fatal("the lookup added a lease row or an event")
	}
	sub := h.submit(f, leaseReq(K, "work", 2, 0, "none")) // step 4
	wantErr(t, sub, "session_ended")
	if h.dbInt("SELECT count(*) FROM leases") != rows || h.maxEventSeq() != evs {
		t.Fatal("a submit on an ended session changed something")
	}

	t.Run("12b: K never landed", func(t *testing.T) {
		wantErr(t, h.lookup(f, "never-landed"), "unknown_lease")
		if h.dbInt("SELECT count(*) FROM leases") != rows {
			t.Fatal("lookup created a row")
		}
	})
	t.Run("12c: a wrong secret, or another session's secret", func(t *testing.T) {
		wrong := sess{id: f.id, secret: strings32('0')}
		wantErr(t, h.lookup(wrong, K), "unauthorized")
		other := h.open("faro", 600)
		wantErr(t, h.lookup(sess{id: f.id, secret: other.secret}, K), "unauthorized")
	})
	t.Run("12d: a queued lease in an active session", func(t *testing.T) {
		g := h.open("video-studio", 600)
		h.submitOK(g, leaseReq("fill", "work", 12, 0, "none"))
		a := h.open("faro", 600)
		q := h.submitOK(a, leaseReq("Q", "work", 2, 0, "none"))
		r1 := h.lookup(a, "Q")
		r2 := h.lookup(a, "Q")
		if r1.status != 200 || str(t, r1.obj, "lease_id") != str(t, q, "lease_id") || num(t, r1.obj, "rev") != num(t, q, "rev") ||
			num(t, r2.obj, "rev") != num(t, q, "rev") {
			t.Fatalf("lookup of a queued lease: %v / %v", r1, r2)
		}
		wantState(t, r1.obj, "queued", "")
	})
	t.Run("12e: 179 days after the end 200; after 181 days and a GC run unknown_session", func(t *testing.T) {
		ended := ts(t, view, "ended_at")
		now := ts(t, h.status(), "now")
		h.clk.Advance(ended.Add(179 * 24 * time.Hour).Sub(now))
		if r := h.lookup(f, K); r.status != 200 || str(t, r.obj, "lease_id") != L {
			t.Fatalf("lookup at 179 days: %v", r)
		}
		h.clk.Advance(2 * 24 * time.Hour) // 181 days; the daily GC is due
		wantErr(t, h.lookup(f, K), "unknown_session")
		for _, q := range []string{
			"SELECT count(*) FROM leases WHERE id = ?", "SELECT count(*) FROM lease_waits WHERE lease_id = ?",
			"SELECT count(*) FROM usage_receipts WHERE lease_id = ?", "SELECT count(*) FROM events WHERE lease_id = ?",
		} {
			if n := h.dbInt(q, L); n != 0 {
				t.Errorf("%s: %d rows left after retention (NFR-14)", q, n)
			}
		}
		if n := h.dbInt("SELECT count(*) FROM sessions WHERE id = ?", f.id); n != 0 {
			t.Error("the ended session outlived its last lease by 180 days (NFR-14)")
		}
	})
}

func strings32(c byte) string {
	b := make([]byte, 32)
	for i := range b {
		b[i] = c
	}
	return string(b)
}

// TestS13ResetReceipt: S-13 steps 1–3 in slots mode (no draining lease, no slice). Spec: ADR-0001 §8 phase A,
// §13 (reset receipt); FR-61, FR-62, FR-87; examples lease/expired-host-reboot, event/lease-expired-host-reboot.
func TestS13ResetReceipt(t *testing.T) {
	// Step 1: F holds L (granted, confirmed, 4 s waited under cpu_capacity); the host reboots.
	h := newHarness(t)
	g := h.open("video-studio", 600)
	W := str(t, h.submitOK(g, leaseReq("W", "work", 12, 0, "none")), "lease_id")
	f := h.open("faro", 600)
	L := str(t, h.submitOK(f, leaseReq("L", "work", 4, 0, "none")), "lease_id")
	h.clk.Advance(4 * time.Second)
	ok2xx(t, h.release(g, W, "success"), "release W")
	granted := h.getLease(f, L)
	wantState(t, granted, "granted", "")
	if r := h.confirm(L); r.status != 200 {
		t.Fatalf("confirm: %v", r)
	}
	h.clk.Advance(7 * time.Second)
	grantedAt := ts(t, granted, "granted_at")
	starts := h.dbInt("SELECT count(*) FROM daemon_starts")

	h.stop()
	h.clk.Reboot(30 * time.Second)
	h.bootID = bootID2
	resetWall := h.clk.Wall()

	// Step 3: the store fails the phase A commit once; nothing is visible; the retried phase A commits once.
	h.openStore()
	h.st.FailNextCommit(errInjected)
	if err := h.tryStart(); err != nil {
		if n := h.dbInt("SELECT count(*) FROM daemon_starts"); n != starts {
			t.Fatalf("a failed phase A left a daemon_starts row")
		}
		if s := h.dbString("SELECT state FROM leases WHERE id = ?", L); s != "granted" {
			t.Fatalf("a failed phase A left L %s", s)
		}
		if n := h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", L); n != 0 {
			t.Fatal("a failed phase A left a receipt")
		}
		h.start()
	}

	// Step 2: one phase A transaction: start row (new_boot), F expired(host_reboot), L expired(host_reboot)
	// with a reset receipt and its waits unchanged, one lease_expired per lease with the same usage.
	if n := h.dbInt("SELECT count(*) FROM daemon_starts"); n != starts+1 {
		t.Fatalf("daemon_starts rows %d → %d, want exactly one more", starts, n)
	}
	if c := h.dbString("SELECT reset_cause FROM daemon_starts ORDER BY epoch DESC LIMIT 1"); c != "new_boot" {
		t.Fatalf("reset_cause %q, want new_boot", c)
	}
	evs := h.allEvents()
	started := eventsOf(evs, "daemon_started", "")
	if p := obj(t, started[len(started)-1], "payload"); p["reset_cause"] != "new_boot" || p["boot_id"] != bootID2 || p["mode"] != "slots" {
		t.Fatalf("daemon_started payload %s", dump(p))
	}
	hb := h.heartbeat(f)
	wantErr(t, hb, "session_ended")
	if hb.obj["session_end_reason"] != "host_reboot" {
		t.Fatalf("F: %v, want expired(host_reboot)", hb)
	}
	lv := checkTerminalEvent(t, h, f, L, "lease_expired", "granted")
	wantState(t, lv, "expired", "host_reboot")
	want := resetWall.Sub(grantedAt).Milliseconds()
	if w := slotsUsage(t, lv["usage"]); w != want {
		t.Fatalf("reset receipt wall_ms = %d, want the wall difference grant→reset %d", w, want)
	}
	if w := waitMs(t, lv, "wait_ms_by_reason"); num(t, lv, "waited_ms") != 4000 || w["cpu_capacity"] != 4000 || len(w) != 1 {
		t.Fatalf("waits %v / %v, want 4000 under cpu_capacity, unchanged by the reset", lv["waited_ms"], w)
	}
	if !has(lv, "confirmed_at") {
		t.Fatal("the reset dropped confirmed_at")
	}
	if n := h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", L); n != 1 {
		t.Fatalf("%d receipts for L, want 1", n)
	}
	if n := h.dbInt("SELECT count(*) FROM events WHERE kind = 'session_expired' AND session_id = ?", f.id); n != 1 {
		t.Fatalf("%d session_expired events for F, want 1", n)
	}
}

// TestS14RestartCloseToTheTimeout: S-14 steps 1–3 and variants 14b–14d, with real in-process daemon restarts on
// the same database. Spec: ADR-0001 §5.4 (crash interval, V-12), §8 phase A; FR-14, FR-39, FR-61, FR-7.
func TestS14RestartCloseToTheTimeout(t *testing.T) {
	setup := func(t *testing.T) (*harness, sess, string) {
		h := newHarness(t)
		g := h.open("video-studio", 600)
		h.submitOK(g, leaseReq("W", "work", 4, 0, "none"))
		f := h.open("faro", 600)
		l := h.submitOK(f, leaseReq("L", "work", 12, 0, "none", "wait_timeout_s", 60))
		wantReason(t, primary(t, l), "cpu_capacity", "cpu", 4)
		return h, f, str(t, l, "lease_id")
	}
	check62 := func(t *testing.T, h *harness, f sess, L string) {
		t.Helper()
		lv := h.getLease(f, L)
		wantState(t, lv, "timed_out", "wait_timeout")
		if w := waitMs(t, lv, "wait_ms_by_reason"); num(t, lv, "waited_ms") != 62_000 || w["daemon_recovering"] != 62_000 || len(w) != 1 {
			t.Fatalf("waits %v / %v, want {daemon_recovering: 62000}", lv["waited_ms"], w)
		}
		if !has(lv, "wait") {
			t.Fatal("timed_out view without its last wait status")
		}
		checkTerminalEvent(t, h, f, L, "lease_timed_out", "queued")
	}

	t.Run("steps 1–3: killed at 59 s, started at 62 s in the same boot", func(t *testing.T) {
		h, f, L := setup(t)
		if n := h.dbInt("SELECT count(*) FROM lease_waits WHERE lease_id = ?", L); n != 0 {
			t.Fatalf("lease_waits has %d rows for L although its reason never changed", n)
		}
		h.clk.Advance(59 * time.Second)
		wantState(t, h.getLease(f, L), "queued", "")
		h.restart(3 * time.Second)
		check62(t, h, f, L)
	})

	t.Run("14b: killed and restarted every 5 s", func(t *testing.T) {
		h, f, L := setup(t)
		for elapsed := 0; elapsed < 55; elapsed += 5 {
			h.clk.Advance(3 * time.Second) // up for 3 s
			h.stop()
			h.clk.Advance(2 * time.Second) // down for 2 s
			h.start()
			wantState(t, h.getLease(f, L), "queued", "")
		}
		h.clk.Advance(3 * time.Second) // t = 58
		wantState(t, h.getLease(f, L), "queued", "")
		h.stop()
		h.clk.Advance(2 * time.Second) // t = 60
		h.start()
		lv := h.getLease(f, L)
		wantState(t, lv, "timed_out", "wait_timeout")
		if w := waitMs(t, lv, "wait_ms_by_reason"); num(t, lv, "waited_ms") != 60_000 || sumMs(w) != 60_000 {
			t.Fatalf("waits %v / %v, want 60000 in total", lv["waited_ms"], w)
		}
	})

	t.Run("14c: the kill is followed by a reboot", func(t *testing.T) {
		h, f, L := setup(t)
		h.clk.Advance(59 * time.Second)
		h.reboot(3 * time.Second)
		lv := h.getLease(f, L)
		wantState(t, lv, "cancelled", "host_reboot")
		if num(t, lv, "waited_ms") != 0 || len(waitMs(t, lv, "wait_ms_by_reason")) != 0 {
			t.Fatalf("waits %v / %v, want 0: nothing is folded across a boot", lv["waited_ms"], lv["wait_ms_by_reason"])
		}
		checkTerminalEvent(t, h, f, L, "lease_cancelled", "queued")
	})

	t.Run("14d: the wall clock steps back 1 h during the downtime", func(t *testing.T) {
		h, f, L := setup(t)
		h.clk.Advance(59 * time.Second)
		h.stop()
		h.clk.StepWall(-time.Hour)
		h.clk.Advance(3 * time.Second)
		h.start()
		check62(t, h, f, L)
	})
}
