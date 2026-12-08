package acceptance_test

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/store"
)

func wantNoReclaimedLeaseEnds(t *testing.T, reclaimed map[string]any) {
	t.Helper()
	if n := num(t, reclaimed, "payload", "leases_ended"); n != 0 {
		t.Errorf("reclaim_done reports %d lease ends on the same boot, want 0", n)
	}
}

func (h *harness) orphanCharged(slice string) bool {
	h.t.Helper()
	return h.dbInt("SELECT count(*) FROM orphan_slices WHERE unit = ? AND charged = 1", slice) == 1
}

// Review 0020 #1. A is absent when recovery inspects it. Bring it back
// populated while the writer reads B. A stale absence must never free the GPU.
func TestRecoveredGPUOrphanReappearsDuringLaterOrphanRead(t *testing.T) {
	h := newHarness(t)
	v, g := h.open("client-c", 600), h.open("client-b", 600)
	a := h.makeGPUOrphan(v)
	aID := h.leaseIDOf(v, "L")
	b := h.makeChargedOrphan(g, "B", 1, "none")
	h.wantCapacityCharge(5, 0, aID)
	next := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
	nextID := str(t, next, "lease_id")
	wantState(t, next, "queued", "")
	h.stop()
	h.host.RemoveSliceUnseen(a)
	h.host.RemoveSliceUnseen(b)
	h.restartDown(time.Second)

	epoch := h.epoch()
	ctx := ctxT(t)
	// Capture the charge in the event's transaction so a fast first pass
	// cannot hide whether it was still accounted for at handoff.
	if err := h.st.Write(ctx, func(tx store.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TABLE step4_reclaim_charges (epoch INTEGER, unit TEXT);
			CREATE TRIGGER step4_record_reclaim_charges AFTER INSERT ON events
			WHEN NEW.kind = 'reclaim_done'
			BEGIN
				INSERT INTO step4_reclaim_charges SELECT NEW.epoch, unit FROM orphan_slices WHERE charged = 1;
			END;`)
		return err
	}); err != nil {
		t.Fatalf("install reclaim charge probe: %v", err)
	}
	mark := h.host.Mark()
	aFile, bFile := fakehost.SlicePath(a)+"/cgroup.events", fakehost.SlicePath(b)+"/cgroup.events"
	gate := h.host.GateLastCgroupReadWhen(map[string]bool{bFile: true}, func() bool {
		// When recovery checks cgroupfs before looking up A on D-Bus, skip
		// B's preliminary read and inject at the later writer validation.
		// A startup pass that defers disposition to steady state can hit
		// this gate there. The commit ordering assertion applies there too.
		done, ok := h.quietDBInt("SELECT reclaim_done_at_ms IS NOT NULL FROM daemon_starts WHERE epoch = ?", epoch)
		if ok && done == 1 {
			return true
		}
		for _, call := range h.host.Calls() {
			if call.Seq <= mark || call.Op != "GetUnitProperties" || call.Unit != a || !call.Done {
				continue
			}
			for _, read := range h.host.CgReads() {
				if read.Seq > call.DoneSeq && read.Path == aFile {
					return true
				}
			}
			return false
		}
		return true
	})
	resume := gate.Release
	defer resume()
	startPhaseBRetry(t, h)
	waitCgroupRead(t, gate)

	heldAtRead := h.orphanCharged(a)
	if heldAtRead {
		h.host.PlaceUnitUnseen(a, "returned.scope")
	} else if !phaseBCompleted(h, epoch) {
		t.Error("orphan A lost its GPU charge before recovery committed")
	}
	resume()
	h.awaitPhaseB()
	for _, unit := range []string{a, b} {
		if n := h.dbInt("SELECT count(*) FROM step4_reclaim_charges WHERE epoch = ? AND unit = ?", epoch, unit); n != 1 {
			t.Errorf("reclaim_done committed with %d charges for %s, want 1", n, unit)
		}
	}
	eventually(t, "first steady-state pass clears B's charge", func() bool {
		return !h.orphanCharged(b)
	})
	ok2xx(t, h.heartbeat(g), "writer turn after the orphan inspection")
	h.acquire(g, leaseReq("fitting-peer", "prod", 1, 0, "none"))
	if heldAtRead {
		if !h.orphanCharged(a) {
			t.Error("an absence sampled before B's read deleted the reappeared GPU orphan")
		}
		h.wantCapacityCharge(5, 0, aID)
		view := h.getLease(g, nextID)
		wantState(t, view, "queued", "")
		wantReason(t, primary(t, view), "gpu_held", "gpu", 1, aID)
		if n := h.dbInt("SELECT count(*) FROM events WHERE lease_id = ? AND kind = 'lease_granted'", nextID); n != 0 {
			t.Errorf("competing lease received %d GPU grants while A was populated", n)
		}
	}
}

// Review 0020 #4. A is still populated when recovery inspects it, then empties
// without a watch event while B's inspection is in flight.
func TestDrainThatEmptiesDuringRecoveryReleasesInFirstSteadyStatePass(t *testing.T) {
	h := newHarness(t)
	f, v := h.open("client-a", 600), h.open("client-c", 600)
	a := h.startDrain(f, "A", 1, 0, "exclusive")
	b := h.acquire(f, leaseReq("B", "work", 0, 16, "none"))
	bSlice := str(t, b, "grant", "slice")
	next := h.submitOK(v, leaseReq("next", "interactive", 1, 0, "exclusive"))
	nextID := str(t, next, "lease_id")
	wantState(t, next, "queued", "")
	h.restartDown(time.Second)
	before := h.maxEventSeq()
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	defer resume()
	h.host.SetPlan(bSlice, fakehost.JobPlan{InspectGate: gate})
	mark := h.host.Mark()
	startPhaseBRetry(t, h)
	h.host.AwaitCall(t, mark, "GetUnitProperties", bSlice, false)
	h.awaitVerified(a.id)
	h.wantLeaseDuringRecovery(a.id, "draining")
	h.host.UnitExitsUnseen(a.slice, a.unit)
	resume()

	reclaimed := h.awaitPhaseB()
	wantNoReclaimedLeaseEnds(t, reclaimed)
	// No timer advance or new watcher hint is available to finish this drain.
	wantState(t, h.awaitState(f, a.id, "released"), "released", "client_release")
	events := h.eventsSince(before)
	terminal := one(t, eventsOf(events, "lease_released", a.id), "drain release")
	wantEventAfterReclaim(t, reclaimed, terminal)
	h.awaitState(v, nextID, "granted")
	grant := one(t, eventsOf(h.eventsSince(before), "lease_granted", nextID), "competing GPU grant")
	if num(t, grant, "seq") <= num(t, terminal, "seq") {
		t.Error("the competing GPU grant did not follow the drain release")
	}
	h.wantCapacityCharge(1, 16, nextID)
}

func wantUnverifiedConfirm(t *testing.T, h *harness, s sess, id string) {
	t.Helper()
	before := h.getLease(s, id)
	wantErr(t, h.confirm(id), "daemon_recovering")
	after := h.getLease(s, id)
	wantState(t, after, "granted", "")
	if !jsonEqual(before["confirmed_at"], after["confirmed_at"]) || before["rev"] != after["rev"] {
		t.Errorf("refused confirm changed confirmed_at or rev: %s -> %s", dump(before), dump(after))
	}
}

// Review 0020 #2 and 0021 rank 3. Both correction outcomes enter the same
// lease-local failure state. Exercise a first confirm and an already confirmed
// lease, and keep the fault across both periodic inspection and restart.
func TestFailedLimitCorrectionRefusesOnlyAffectedLease(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dbusError bool
		replay    bool
	}{
		{name: "D-Bus error on first confirm", dbusError: true},
		{name: "ineffective correction on replay", replay: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f, v := h.open("client-a", 600), h.open("client-c", 600)
			bad := h.acquire(f, leaseReq("bad", "work", 2, 1024, "exclusive"))
			id := str(t, bad, "lease_id")
			slice := h.placeIn(bad, "payload.scope")
			configured, _ := h.host.UnitProps(slice)
			caller := sliceCgroup(slice) + "/payload.scope"
			var confirmedAt any
			if tc.replay {
				first := h.confirm(id)
				ok2xx(t, first, "seed the confirm replay")
				confirmedAt = first.obj["confirmed_at"]
			}
			// Under safe first-fit, a GPU-blocked prod request reserves only GPU.
			next := h.submitOK(v, leaseReq("next", "prod", 1, 0, "exclusive"))
			nextID := str(t, next, "lease_id")
			wantState(t, next, "queued", "")
			h.stop()
			h.host.SkewKernelLimits(slice, fakehost.Unit{CPUWeight: 100, MemoryHigh: fakehost.Unset, MemoryMax: fakehost.Unset})
			h.host.SetFailSet(tc.dbusError)
			h.host.SetKernelLimitsStuck(slice, !tc.dbusError)
			h.restartDown(time.Second)
			epoch, before, mark := h.epoch(), h.maxEventSeq(), h.host.Mark()
			startPhaseBRetry(t, h)
			call := h.host.AwaitCall(t, mark, "SetUnitProperties", slice, true)
			if (call.Err != nil) != tc.dbusError {
				t.Fatalf("SetUnitProperties returned %v, want D-Bus error = %t", call.Err, tc.dbusError)
			}
			advanceRetries(t, h, epoch, 3, "phase B finishes or schedules a retry after the correction")
			alerts := func() []map[string]any {
				var forSlice []map[string]any
				for _, event := range eventsOf(h.eventsSince(before), "enforcement_error", "") {
					if get(event, "payload", "unit") == slice {
						forSlice = append(forSlice, event)
					}
				}
				return forSlice
			}
			alert := one(t, alerts(), "enforcement alert for the failed correction")
			if alert["severity"] != "alert" || get(alert, "payload", "operation") != "set_property" || alert["lease_id"] != id {
				t.Errorf("failed correction alert = %s, want set_property alert for %s with lease_id %s", dump(alert), slice, id)
			}
			if !phaseBCompleted(h, epoch) {
				t.Fatal("a failed correction kept recovery open")
			}
			reclaimed := h.awaitPhaseB()
			if num(t, alert, "seq") >= num(t, reclaimed, "seq") {
				t.Error("reclaim_done committed before the failed correction was recorded")
			}
			if weight := h.host.CgroupFile(slice, "cpu.weight"); weight != "100" {
				t.Errorf("cpu.weight = %s after the failed correction, want 100", weight)
			}
			h.host.SetCaller(caller)
			wantUnverifiedConfirm(t, h, f, id)

			peer := h.acquire(v, leaseReq("fitting-peer", "work", 1, 0, "none"))
			peerID := str(t, peer, "lease_id")
			peerSlice := h.placeIn(peer, "peer.scope")
			ok2xx(t, h.confirm(peerID), "unrelated lease confirms while bad lease is refused")
			h.wantCapacityCharge(3, 1024, id)
			view := h.getLease(v, nextID)
			wantState(t, view, "queued", "")
			wantReason(t, primary(t, view), "gpu_held", "gpu", 1, id)

			for range 2 {
				tick := h.host.Mark()
				h.clk.Advance(10 * time.Second)
				h.host.AwaitCall(t, tick, "GetUnitProperties", peerSlice, true)
			}
			h.restartDown(time.Second)
			restartEpoch := h.epoch()
			startPhaseBRetry(t, h)
			advanceRetries(t, h, restartEpoch, 3, "phase B finishes or schedules a retry for the persisted failure")
			h.awaitPhaseB()
			h.host.SetCaller(caller)
			wantUnverifiedConfirm(t, h, f, id)
			h.wantCapacityCharge(3, 1024, id)
			wantState(t, h.getLease(v, nextID), "queued", "")
			one(t, alerts(), "one alert across periodic inspections and restart")
			// The periodic ticks never correct; each daemon start retries the failed lease once.
			if n := len(h.host.CallsSince(mark, "SetUnitProperties", slice)); n != 2 {
				t.Errorf("failed lease received %d correction calls across two starts, want one per start (2)", n)
			}

			h.host.SetFailSet(false)
			h.host.SetKernelLimitsStuck(slice, false)
			h.host.SkewKernelLimits(slice, configured)
			recheck := h.host.Mark()
			h.host.Overflow() // request a fresh inspection after repairing the kernel limits
			h.host.AwaitCall(t, recheck, "GetUnitProperties", slice, true)
			var confirmed reply
			eventually(t, "confirm succeeds after fresh verification", func() bool {
				confirmed = h.confirm(id)
				return confirmed.status == http.StatusOK
			})
			if tc.replay && !jsonEqual(confirmedAt, confirmed.obj["confirmed_at"]) {
				t.Error("re-verification changed the original confirmed_at")
			}
			one(t, alerts(), "one alert after successful re-verification")
		})
	}
}

// Review 0020 #3. A's inode and D-Bus properties remain unchanged while its
// effective limits drift during B's recovery inspection.
func TestConfirmRefusesLimitsThatDriftDuringRecovery(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	a := h.acquire(f, leaseReq("A", "work", 2, 1024, "none"))
	aID := str(t, a, "lease_id")
	aSlice := h.placeIn(a, "a.scope")
	b := h.acquire(f, leaseReq("B", "work", 1, 0, "none"))
	bSlice := str(t, b, "grant", "slice")
	h.restartDown(time.Second)
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	defer resume()
	h.host.SetPlan(bSlice, fakehost.JobPlan{InspectGate: gate})
	mark := h.host.Mark()
	startPhaseBRetry(t, h)
	h.host.AwaitCall(t, mark, "GetUnitProperties", bSlice, false)
	h.awaitVerified(aID)
	limits, _ := h.host.UnitProps(aSlice)
	limits.MemoryMax = fakehost.Unset
	h.host.SkewKernelLimits(aSlice, limits)
	h.host.SetKernelLimitsStuck(aSlice, true)
	resume()
	h.awaitPhaseB()

	h.host.SetCaller(sliceCgroup(aSlice) + "/a.scope")
	wantUnverifiedConfirm(t, h, f, aID)
}

// INV-11
func TestConfirmRereadsEffectiveLimitsForFirstAndReplayedSuccess(t *testing.T) {
	for _, file := range []string{"cpu.weight", "memory.high", "memory.max", "memory.swap.max"} {
		for _, mode := range []string{"first", "replay"} {
			t.Run(file+"/"+mode, func(t *testing.T) {
				h := newHarness(t)
				f := h.open("client-a", 600)
				l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
				id := str(t, l, "lease_id")
				slice := h.placeIn(l, "payload.scope")
				if mode == "replay" {
					ok2xx(t, h.confirm(id), "confirm with matching limits")
				}
				// No notification or timer fires when the file becomes
				// unreadable. The confirm itself must discover the failure.
				h.host.SetUnreadable(slice, file)
				wantUnverifiedConfirm(t, h, f, id)
			})
		}
	}
}

// Review 0021 rank 2. An orphan-only recovery must account for the GPU even if
// the very first steady-state release cannot commit. The next start must
// rebuild that pass from disk without waiting for a periodic timer.
func TestCrashAfterReclaimBeforeOrphanReleaseKeepsGPUCharged(t *testing.T) {
	h := newHarness(t)
	v, g := h.open("client-c", 600), h.open("client-b", 600)
	slice := h.makeGPUOrphan(v)
	id := h.leaseIDOf(v, "L")
	next := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
	nextID := str(t, next, "lease_id")
	wantState(t, next, "queued", "")
	h.stop()
	h.host.RemoveSliceUnseen(slice)
	h.openStore()
	ctx := ctxT(t)
	// A deferred FK failure targets the first charge-deletion commit after
	// reclaim_done even if the writer reads cgroupfs inside its transaction.
	if err := h.st.Write(ctx, func(tx store.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TABLE step4_release_commit_fault (
				lease_id TEXT REFERENCES leases(id) DEFERRABLE INITIALLY DEFERRED
			);
			CREATE TRIGGER step4_fail_orphan_release AFTER DELETE ON orphan_slices
			WHEN OLD.charged = 1 AND (
				SELECT reclaim_done_at_ms IS NOT NULL FROM daemon_starts ORDER BY epoch DESC LIMIT 1
			)
			BEGIN
				INSERT INTO step4_release_commit_fault VALUES ('missing-lease');
			END;`)
		return err
	}); err != nil {
		t.Fatalf("install post-reclaim commit fault: %v", err)
	}
	h.restartDown(time.Second)
	epoch := h.epoch()
	before := h.maxEventSeq()
	startPhaseBRetry(t, h)
	eventually(t, "reclaim_done committed before first steady-state release", func() bool {
		return phaseBCompleted(h, epoch)
	})
	if !h.orphanCharged(slice) {
		t.Fatal("recovery dropped the durable GPU orphan before steady-state release could commit")
	}
	h.awaitFatal()
	h.assertNotServing()
	if !h.orphanCharged(slice) {
		t.Error("failed steady-state commit removed the orphan charge")
	}
	if state := h.dbString("SELECT state FROM leases WHERE id = ?", nextID); state != "queued" {
		t.Errorf("competing lease state after crash = %s, want queued", state)
	}

	if err := h.st.Write(ctx, func(tx store.Tx) error {
		_, err := tx.ExecContext(ctx, "DROP TRIGGER step4_fail_orphan_release")
		return err
	}); err != nil {
		t.Fatalf("remove post-reclaim commit fault: %v", err)
	}
	h.restartAfterCrash(time.Second)
	reclaimed := h.awaitPhaseB()
	wantNoReclaimedLeaseEnds(t, reclaimed)
	h.awaitState(g, nextID, "granted")
	grant := one(t, eventsOf(h.eventsSince(before), "lease_granted", nextID), "single competing GPU grant")
	wantEventAfterReclaim(t, reclaimed, grant)
	if h.orphanCharged(slice) {
		t.Errorf("steady-state pass left orphan %s (%s) charged alongside the new grant", slice, id)
	}
	h.wantCapacityCharge(1, 0, nextID)
}
