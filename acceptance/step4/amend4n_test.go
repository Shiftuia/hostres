package acceptance_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/store"
)

// Review 0022 #1. Only the read after a successful set exceeds the D-Bus deadline.
func TestRecoveryFinishesAfterPostCorrectionReadTimesOut(t *testing.T) {
	h := newHarness(t)
	f, g := h.open("client-a", 600), h.open("client-b", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "exclusive"))
	id := str(t, l, "lease_id")
	slice := h.placeIn(l, "payload.scope")
	next := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
	nextID := str(t, next, "lease_id")
	wantState(t, next, "queued", "")

	h.stop()
	h.host.SkewKernelLimits(slice, fakehost.Unit{CPUWeight: 100, MemoryHigh: fakehost.Unset, MemoryMax: fakehost.Unset})
	h.host.SetKernelLimitsStuck(slice, true)
	gate := &fakehost.InspectionGate{Captured: make(chan string, 1)} // hold the reply until its context ends
	h.host.SetPlan(slice, fakehost.JobPlan{InspectReplyAfterSet: gate})
	h.restartDown(time.Second)
	epoch, mark := h.epoch(), h.host.Mark()
	startPhaseBRetry(t, h)
	first := h.host.AwaitCall(t, mark, "GetUnitProperties", slice, true)
	set := h.host.AwaitCall(t, mark, "SetUnitProperties", slice, true)
	if first.Err != nil || set.Err != nil || first.DoneSeq >= set.Seq {
		t.Fatalf("want a successful read followed by a successful set, got read %+v and set %+v", first, set)
	}
	select {
	case <-gate.Captured:
	case <-time.After(livenessLimit):
		t.Fatal("post-correction read never reached the reply gate")
	}
	h.clk.Advance(10 * time.Second)
	read := h.host.AwaitCall(t, set.DoneSeq, "GetUnitProperties", slice, true)
	if !errors.Is(read.Err, context.Canceled) && !errors.Is(read.Err, context.DeadlineExceeded) {
		t.Fatalf("post-correction read returned %v after its deadline", read.Err)
	}

	awaitRetryOrDone(t, h, epoch, "reclaim_done or a retry after the follow-up timeout")
	failed := h.dbInt("SELECT enforcement_failed FROM leases WHERE id = ?", id)
	if failed != 1 || !phaseBCompleted(h, epoch) {
		t.Fatalf("after post-correction read timeout: enforcement_failed = %d, reclaim_done = %t; want 1 and true",
			failed, phaseBCompleted(h, epoch))
	}

	// With the effective limits still wrong, the next daemon must remember the
	// failed correction and allow an eligible peer to proceed. Its one retry of
	// the correction reads back at once and leaves the limits wrong.
	h.host.SetPlan(slice, fakehost.JobPlan{})
	h.restart(time.Second)
	h.host.SetCaller(sliceCgroup(slice) + "/payload.scope")
	wantUnverifiedConfirm(t, h, f, id)
	h.acquire(g, leaseReq("fitting-peer", "work", 1, 0, "none"))
	h.wantCapacityCharge(3, 1024, id)
	queued := h.getLease(g, nextID)
	wantState(t, queued, "queued", "")
	wantReason(t, primary(t, queued), "gpu_held", "gpu", 1, id)
	if n := len(h.host.CallsSince(mark, "SetUnitProperties", slice)); n != 2 {
		t.Errorf("got %d correction calls across two recoveries, want one per start (2)", n)
	}
	if n := h.dbInt("SELECT count(*) FROM events WHERE kind = 'enforcement_error' AND lease_id = ?", id); n != 1 {
		t.Errorf("got %d enforcement_error alerts across two recoveries, want 1", n)
	}
}

// Review 0022 #2. Fail the second lease release at commit, after the session
// close and the first lease release are durable.
func TestSessionCloseOutcomeSurvivesCrashBetweenLeaseCommits(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	var ids []string
	for _, requestID := range []string{"A", "B", "C"} {
		l := h.acquire(f, leaseReq(requestID, "work", 1, 0, "none"))
		ids = append(ids, str(t, l, "lease_id"))
	}
	ctx := ctxT(t)
	if err := h.st.Write(ctx, func(tx store.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TABLE step4_close_commit_fault (
				lease_id TEXT REFERENCES leases(id) DEFERRABLE INITIALLY DEFERRED
			);
			CREATE TRIGGER step4_fail_second_close_release AFTER INSERT ON events
			WHEN NEW.kind = 'lease_released' AND (
				SELECT count(*) FROM events WHERE session_id = NEW.session_id AND kind = 'lease_released'
			) = 2
			BEGIN
				INSERT INTO step4_close_commit_fault VALUES ('missing-lease');
			END;`)
		return err
	}); err != nil {
		t.Fatalf("install second lease commit fault: %v", err)
	}

	const outcome = "abandoned"
	h.doExpectCrash(clientSocket, http.MethodPost, "/v1/sessions/"+f.id+"/close", f.secret,
		"session-close.schema.json", map[string]any{"outcome": outcome})
	h.awaitFatal()
	if state := h.dbString("SELECT state FROM sessions WHERE id = ?", f.id); state != "closed" {
		t.Fatalf("session state after crash = %q, want closed", state)
	}
	if n := h.dbInt("SELECT count(*) FROM leases WHERE session_id = ? AND state = 'released' AND outcome = ?", f.id, outcome); n != 1 {
		t.Fatalf("after crash, %d leases were released with outcome %q, want 1", n, outcome)
	}
	if n := h.dbInt("SELECT count(*) FROM leases WHERE session_id = ? AND state = 'granted'", f.id); n != 2 {
		t.Fatalf("after crash, %d leases still granted, want 2", n)
	}
	if err := h.st.Write(ctx, func(tx store.Tx) error {
		_, err := tx.ExecContext(ctx, "DROP TRIGGER step4_fail_second_close_release")
		return err
	}); err != nil {
		t.Fatalf("remove second lease commit fault: %v", err)
	}

	h.restartAfterCrash(time.Second)
	for _, id := range ids {
		v := h.awaitState(f, id, "released")
		wantState(t, v, "released", "session_closed")
		if v["outcome"] != outcome {
			t.Errorf("lease %s outcome after restart = %v, want %q", id, v["outcome"], outcome)
		}
	}
	events := h.allEvents()
	one(t, eventsOf(events, "session_closed", ""), "session close event")
	for _, id := range ids {
		e := one(t, eventsOf(events, "lease_released", id), "lease release event")
		if got := get(e, "payload", "outcome"); got != outcome {
			t.Errorf("lease %s release event outcome = %v, want %q", id, got, outcome)
		}
	}
}
