package acceptance_test

// Regression scenarios for review 0015.

import (
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/store"
)

func TestLateHeartbeatCannotRenewTTLUnderRecovery(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 10)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
	id := str(t, l, "lease_id")
	h.restartDown(time.Second)
	deadline := h.dbInt("SELECT expires_at_ms FROM sessions WHERE id = ?", f.id)
	if want := h.clk.Wall().Add(10 * time.Second).UnixMilli(); deadline != want {
		t.Fatalf("deadline after phase A = %d, want a fresh TTL ending at %d", deadline, want)
	}
	before := h.maxEventSeq()
	h.clk.awaitTimer(t, 0, "", h.clk.Boot()+5*time.Second, "initial D-Bus retry")
	h.clk.Advance(11 * time.Second)
	r := h.heartbeat(f)
	if got := h.dbInt("SELECT expires_at_ms FROM sessions WHERE id = ?", f.id); got != deadline {
		t.Fatalf("late heartbeat %v changed elapsed deadline from %d to %d during recovery", r, deadline, got)
	}
	h.wantLeaseDuringRecovery(id, "granted")

	reclaimed := h.restoreDBus()
	wantState(t, h.awaitState(f, id, "expired"), "expired", "session_expired")
	r = h.heartbeat(f)
	wantErr(t, r, "session_ended")
	if r.obj["session_end_reason"] != "ttl_elapsed" {
		t.Fatalf("heartbeat after recovery: %v, want session_ended with ttl_elapsed", r)
	}
	events := h.eventsSince(before)
	wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(events, "session_expired", ""), "session expiry"))
	wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(events, "lease_expired", id), "lease expiry"))
}

func TestTerminalReleaseRecordsThrottleAfterPhaseBSample(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
	id := str(t, l, "lease_id")
	slice := h.placeIn(l, "payload.scope")
	requireThrottleReceiptInSameCommit(t, h)
	h.restartDown(time.Second)
	finish := beginRecoveryOperation(t, "release", func() reply { return h.release(f, id, "success") })
	h.wantLeaseDuringRecovery(id, "granted")
	before := h.maxEventSeq()
	gate := h.host.GateCgroupRead(fakehost.SlicePath(slice) + "/memory.events")
	resume := gate.Release
	defer resume()
	h.clk.awaitTimer(t, 0, "", h.clk.Boot()+5*time.Second, "phase B retry")
	h.host.SetDown(false)
	h.clk.Advance(5 * time.Second)
	waitCgroupRead(t, gate)
	// L's payload crosses memory.high and exits after phase B sampled high=0.
	// Lose both notifications so the terminal observation is the first to see the growth.
	h.host.GrowMemEventsUnseen(slice, 1, 0, 0, int64(1024*mib))
	h.host.UnitExitsUnseen(slice, "payload.scope")
	// Hold the first steady-state inspection so the release records the throttle warning.
	steady := make(chan struct{})
	resumeSteady := sync.OnceFunc(func() { close(steady) })
	defer resumeSteady()
	h.host.SetPlan(slice, fakehost.JobPlan{InspectGate: steady})
	resume()

	reclaimed := h.awaitPhaseB()
	r := finish()
	resumeSteady()
	wantState(t, r.obj, "released", "client_release")
	measuredUsage(t, r.obj["usage"], fakehost.Usage{High: 1})
	v := checkTerminalEvent(t, h, f, id, "lease_released", "granted")
	if !jsonEqual(r.obj["usage"], v["usage"]) {
		t.Fatalf("release receipt usage %s differs from durable usage %s", dump(r.obj["usage"]), dump(v["usage"]))
	}
	events := h.eventsSince(before)
	terminal := one(t, eventsOf(events, "lease_released", id), "release event")
	wantEventAfterReclaim(t, reclaimed, terminal)
	warning := one(t, eventsOf(events, "lease_mem_throttled", id), "throttle warning for terminal high=1")
	if warning["severity"] != "warning" || num(t, warning, "payload", "mem_high_events") != 1 ||
		num(t, warning, "seq") >= num(t, terminal, "seq") {
		t.Errorf("want warning with high=1 before release, got %s", dump(warning))
	}
	metrics := h.metrics()
	if !has(metrics, "alerts", "lease_mem_throttled") || num(t, metrics, "alerts", "lease_mem_throttled") != 1 {
		t.Errorf("metrics throttle warning count = %v, want 1", get(metrics, "alerts", "lease_mem_throttled"))
	}
}

func requireThrottleReceiptInSameCommit(t *testing.T, h *harness) {
	t.Helper()
	// After recovery, an alert from the terminal sample must have a receipt by
	// commit time. The deferred constraint permits either row to be inserted first.
	ctx := ctxT(t)
	if err := h.st.Write(ctx, func(tx store.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TABLE step4_throttle_receipt (
				lease_id TEXT REFERENCES usage_receipts(lease_id) DEFERRABLE INITIALLY DEFERRED
			);
			CREATE TRIGGER step4_throttle_receipt_check AFTER INSERT ON events
			WHEN NEW.kind = 'lease_mem_throttled' AND EXISTS (
				SELECT 1 FROM daemon_starts WHERE epoch = NEW.epoch AND reclaim_done_at_ms IS NOT NULL
			)
			BEGIN
				INSERT INTO step4_throttle_receipt (lease_id) VALUES (NEW.lease_id);
			END;`)
		return err
	}); err != nil {
		t.Fatalf("install terminal throttle receipt check: %v", err)
	}
}

// INV-7
func TestCancelledPreparationRetainsChargeUntilCleanup(t *testing.T) {
	h := newHarness(t)
	v := h.open("client-c", 600)
	id, slice, submitted, resumePrep := cancelPreparingLease(t, h, v, 1024)
	h.wantCapacityCharge(4, 1024, id)

	stopGate := make(chan struct{})
	resumeStop := sync.OnceFunc(func() { close(stopGate) })
	defer resumeStop()
	h.host.SetPlan(slice, fakehost.JobPlan{StopGate: stopGate})
	mark := h.host.Mark()
	resumePrep()
	h.host.AwaitCall(t, mark, "StopUnit", slice, false)
	h.wantCapacityCharge(4, 1024, id)
	resumeStop()
	h.host.AwaitStopped(t, mark, slice)
	wantState(t, recv(t, submitted, "cancelled preparation submit").obj, "cancelled", "client_cancel")
	eventually(t, "durable preparation cleared after cleanup", func() bool {
		return h.dbInt("SELECT count(*) FROM slice_preparations WHERE unit = ?", slice) == 0
	})
	h.wantCapacityCharge(0, 0, nil)
}

func TestStaleReconcileKeepsNewGPUOrphanCharge(t *testing.T) {
	h := newHarness(t)
	v, g := h.open("client-c", 600), h.open("client-b", 600)
	holder := h.acquire(v, leaseReq("holder", "work", 1, 0, "exclusive"))
	queued := h.submitOK(g, leaseReq("L", "prod", 4, 0, "exclusive"))
	wantState(t, queued, "queued", "")
	id := str(t, queued, "lease_id")
	slice := leaseSlice("prod", id)
	h.host.CreateSlice(slice, 400, fakehost.Unset, fakehost.Unset)
	const other = "res-work-L0193a5c0000070008000000000003301.slice"
	h.host.CreateSlice(other, 100, fakehost.Unset, fakehost.Unset)
	// Hold delivery of the stop job after systemd has removed the old directory.
	job := make(chan struct{})
	resume := sync.OnceFunc(func() { close(job) })
	defer resume()
	inspectOther := make(chan struct{})
	resumeOther := sync.OnceFunc(func() { close(inspectOther) })
	defer resumeOther()
	h.host.SetPlan(slice, fakehost.JobPlan{StopJobGate: job})
	h.host.SetPlan(other, fakehost.JobPlan{InspectGate: inspectOther})
	mark, before := h.host.Mark(), h.maxEventSeq()
	h.clk.Advance(5 * time.Minute)
	ok2xx(t, h.heartbeat(v), "heartbeat holder")
	ok2xx(t, h.heartbeat(g), "heartbeat request owner")
	h.clk.Advance(5 * time.Minute)
	h.host.AwaitStopped(t, mark, slice)
	resume()
	// The worker has collected the old absence but cannot deliver its orphan
	// batch while the next unit's inspection is blocked.
	h.host.AwaitCall(t, mark, "GetUnitProperties", other, false)
	h.host.PlaceUnitUnseen(other, "other.scope")

	// Before the old absence reaches the writer, the queued request's new
	// preparation discovers an already populated replacement at the same name.
	h.host.PlaceUnitUnseen(slice, "stray.scope")
	r := h.release(v, str(t, holder, "lease_id"), "success")
	wantState(t, r.obj, "released", "client_release")
	waitOrphan := func(unit string) {
		h.waitEvent(before, "orphan_slice for "+unit, func(e map[string]any) bool {
			return e["kind"] == "orphan_slice" && get(e, "payload", "unit") == unit
		})
	}
	waitOrphan(slice)
	if n := h.dbInt(`SELECT count(*) FROM orphan_slices
		WHERE unit = ? AND lease_id = ? AND populated = 1 AND charged = 1`, slice, id); n != 1 {
		t.Fatalf("replacement did not own the durable GPU charge before the stale hint")
	}
	resumeOther()
	waitOrphan(other) // witness the rescan in the durable event stream before checking charges
	h.wantCapacityCharge(4, 0, id)
	competitor := h.submitOK(v, leaseReq("next", "interactive", 1, 0, "exclusive"))
	competitorID := str(t, competitor, "lease_id")
	wantState(t, competitor, "queued", "")
	wantReason(t, primary(t, competitor), "gpu_held", "gpu", 1, id)

	h.restart(time.Second)
	if n := h.dbInt(`SELECT count(*) FROM orphan_slices
		WHERE unit = ? AND lease_id = ? AND populated = 1 AND charged = 1`, slice, id); n != 1 {
		t.Errorf("stale absence deleted the newer durable GPU orphan %s", slice)
	}
	h.wantCapacityCharge(4, 0, id)
	view := h.getLease(v, competitorID)
	wantState(t, view, "queued", "")
	wantReason(t, primary(t, view), "gpu_held", "gpu", 1, id)
}

func TestRevokeDuringSliceReplacementReturnsResetReceipt(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
	id := str(t, l, "lease_id")
	slice := h.placeIn(l, "original.scope")
	h.host.SetUsage(slice, fakehost.Usage{CPUUsec: 900, Peak: 8192})
	wantState(t, h.release(f, id, "success").obj, "draining", "client_release")
	h.host.UnitExitsUnseen(slice, "original.scope")
	gate := h.host.GateCgroupRead(fakehost.SlicePath(slice) + "/cpu.stat")
	resume := gate.Release
	defer resume()
	done := make(chan reply, 1)
	go func() {
		defer close(done)
		done <- h.revoke(id)
	}()
	waitCgroupRead(t, gate)
	// The read of cpu.stat has opened against the old inode. Subsequent path
	// reads can see the replacement, with no inotify notification to help.
	h.host.RemoveSliceUnseen(slice)
	h.host.PlaceUnitUnseen(slice, "replacement.scope")
	h.host.SetUsage(slice, fakehost.Usage{CPUUsec: 51, Peak: 1024})
	resume()

	r := recv(t, done, "revoke after slice replacement")
	ok2xx(t, r, "revoke")
	wantState(t, r.obj, "draining", "client_release")
	h.wantCapacityCharge(2, 1024, nil)
	h.host.UnitExits(slice, "replacement.scope")
	wantState(t, h.awaitState(f, id, "revoked"), "revoked", "operator_revoke")
	v := checkTerminalEvent(t, h, f, id, "lease_revoked", "draining")
	resetUsage(t, v["usage"])
}
