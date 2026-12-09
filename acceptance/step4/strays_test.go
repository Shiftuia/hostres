package acceptance_test

// Strays end with their lease (S-16) and failed run units are reset, on the fake host: a lease still draining
// stray_grace_s after its drain began, or after a start it survived, gets one strays_killed warning and a StopUnit
// for every unit in its slice; the drain rule then ends it.

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/daemon"
)

// strayGrace restores the default stray_grace_s; the step-4 harness pins a day so older cases keep their drains.
func strayGrace(c *daemon.Config) { c.StrayGraceS = daemon.DefaultConfig().StrayGraceS }

const strayUnit = "client-a-job.service"

// strayDrain grants a labelled lease, runs two processes in a client unit of its slice and releases it, so it
// drains for client_release.
func strayDrain(t *testing.T, h *harness, f sess) (id, slice string) {
	t.Helper()
	if g := daemon.DefaultConfig().StrayGraceS; g != 10 {
		t.Fatalf("default stray_grace_s = %d, want 10", g)
	}
	l := h.acquire(f, leaseReq("L", "work", 2, 256, "none", "holder_label", "nightly-replay"))
	id = str(t, l, "lease_id")
	slice = h.placeIn(l, strayUnit)
	h.host.RunProcs(slice, strayUnit, map[int]string{4242: "python3", 4250: "sleep"})
	if r := h.release(f, id, "success"); r.obj["state"] != "draining" {
		t.Fatalf("release: %v, want draining", r)
	}
	return id, slice
}

func (h *harness) strays(since int64, id string) []map[string]any {
	h.t.Helper()
	h.status() // due work commits before a call is answered
	return eventsOf(h.eventsSince(since), "strays_killed", id)
}

// wantNotStopped: by now nothing was stopped and no strays_killed was committed.
func (h *harness) wantNotStopped(since int64, mark uint64, f sess, id, when string) {
	h.t.Helper()
	if n := len(h.strays(since, id)); n != 0 {
		h.t.Fatalf("%d strays_killed %s", n, when)
	}
	if cs := h.host.CallsSince(mark, "StopUnit", strayUnit); len(cs) != 0 {
		h.t.Fatalf("StopUnit(%s) %s", strayUnit, when)
	}
	wantState(h.t, h.getLease(f, id), "draining", "client_release")
}

func wantStraysPayload(t *testing.T, ev map[string]any, f sess) {
	t.Helper()
	p := obj(t, ev, "payload")
	if ev["severity"] != "warning" || ev["session_id"] != f.id || p["holder_label"] != "nightly-replay" || p["class"] != "work" {
		t.Fatalf("strays_killed %s", dump(ev))
	}
	if units := strList(t, p, "units"); !slices.Equal(units, []string{strayUnit}) {
		t.Fatalf("strays_killed units %v, want [%s]", units, strayUnit)
	}
	if num(t, p, "process_count") != 2 {
		t.Fatalf("strays_killed process_count %v, want 2", p["process_count"])
	}
	procs := list(t, p, "processes")
	if len(procs) != 2 || num(t, procs[0], "pid") != 4242 || procs[0]["comm"] != "python3" ||
		num(t, procs[1], "pid") != 4250 || procs[1]["comm"] != "sleep" {
		t.Fatalf("strays_killed processes %s, want 4242 python3 and 4250 sleep by pid", dump(procs))
	}
}

// TestStraysOfAClientUnitAreStopped: a client unit placed with Slice= is still running when its lease is released;
// not before stray_grace_s the daemon commits one strays_killed and stops the unit, and the lease ends released
// with the slice's usage; the empty slice is stopped as after any drain.
// S-16
func TestStraysOfAClientUnitAreStopped(t *testing.T) {
	testStrayStop(t, false)
}

func TestRevokeStopsStrays(t *testing.T) {
	testStrayStop(t, true)
}

func testStrayStop(t *testing.T, revoke bool) {
	t.Helper()
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	mark := h.host.Mark()
	L, slice := strayDrain(t, h, f)
	h.host.SetUsage(slice, fakehost.Usage{CPUUsec: 900, Peak: 4096, CPUPSI: 7, MemPSI: 3})

	state, reason, event := "released", "client_release", "lease_released"
	h.clk.Advance(5 * time.Second)
	if revoke {
		wantState(t, h.revoke(L).obj, "draining", "client_release")
		state, reason, event = "revoked", "operator_revoke", "lease_revoked"
	}
	h.clk.Advance(4 * time.Second)
	h.wantNotStopped(before, mark, f, L, "9 s into the drain, before stray_grace_s")
	// Hold the stop while the unit still owns its processes.
	stop := make(chan struct{})
	finishStop := sync.OnceFunc(func() { close(stop) })
	defer finishStop()
	h.host.SetPlan(strayUnit, fakehost.JobPlan{StopGate: stop})
	h.clk.Advance(time.Second)
	h.host.AwaitCall(t, mark, "StopUnit", strayUnit, false)
	wantStraysPayload(t, one(t, h.strays(before, L), "strays_killed before StopUnit returns"), f)
	h.wantCapacityCharge(2, 256, nil)
	finishStop()
	h.host.AwaitStopped(t, mark, strayUnit)
	view := h.awaitState(f, L, state)
	wantState(t, view, state, reason)
	h.wantCapacityCharge(0, 0, nil)
	measuredUsage(t, view["usage"], fakehost.Usage{CPUUsec: 900, Peak: 4096, CPUPSI: 7, MemPSI: 3})
	checkTerminalEvent(t, h, f, L, event, "draining")
	if n := num(t, h.metrics(), "alerts", "strays_killed"); n != 1 {
		t.Fatalf("metrics alerts.strays_killed = %d, want 1", n)
	}
	h.host.AwaitStopped(t, mark, slice)
	h.wantNoKill(mark, "of an active unit: StopUnit stops it")
}

func TestRevokeEmptyDrain(t *testing.T) {
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	id, slice := strayDrain(t, h, f)
	h.host.UnitExitsUnseen(slice, strayUnit)
	wantState(t, h.revoke(id).obj, "revoked", "operator_revoke")
	h.wantCapacityCharge(0, 0, nil)
	if len(h.strays(0, id)) != 0 || len(h.host.CallsSince(0, "StopUnit", strayUnit)) != 0 {
		t.Fatal("empty revoke triggered a stray stop")
	}
}

// A populated grant is outside the stray stop even after several grace periods.
// S-16
// INV-8
func TestStraysSparedWhileGranted(t *testing.T) {
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	mark := h.host.Mark()
	held := h.acquire(f, leaseReq("held", "work", 1, 0, "none"))
	h.placeIn(held, "client-a-held.service")
	for range 6 {
		h.clk.Advance(10 * time.Second)
		ok2xx(t, h.heartbeat(f), "heartbeat")
	}
	h.status()
	if evs := eventsOf(h.eventsSince(before), "strays_killed", ""); len(evs) != 0 {
		t.Fatalf("strays_killed for a granted lease: %s", dump(evs))
	}
	if cs := h.host.CallsSince(mark, "StopUnit", "client-a-held.service"); len(cs) != 0 {
		t.Fatal("a granted lease's unit was stopped")
	}
	wantState(t, h.getLease(f, str(t, held, "lease_id")), "granted", "")
}

// TestStrayStopAcrossRestart: a restart during the grace re-arms it from the start; the units are stopped once,
// stray_grace_s after the start, with one strays_killed.
// S-16
func TestStrayStopAcrossRestart(t *testing.T) {
	testStrayStopAcrossRestart(t, false)
}

// TestRevokedStrayStopAcrossRestart: a revoke accepted during the grace survives a crash restart; the grace
// re-arms from the start, the lease stays charged until the units are stopped once, then ends revoked.
func TestRevokedStrayStopAcrossRestart(t *testing.T) {
	testStrayStopAcrossRestart(t, true)
}

func testStrayStopAcrossRestart(t *testing.T, revoke bool) {
	t.Helper()
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	L, _ := strayDrain(t, h, f)
	state, reason, event := "released", "client_release", "lease_released"
	h.clk.Advance(5 * time.Second)
	if revoke {
		wantState(t, h.revoke(L).obj, "draining", "client_release")
		state, reason, event = "revoked", "operator_revoke", "lease_revoked"
	}
	h.restart(time.Second)
	mark := h.host.Mark()
	h.clk.Advance(9 * time.Second) // 15 s into the drain, 9 s after the start
	h.wantNotStopped(before, mark, f, L, "9 s after the restart, before stray_grace_s")
	h.wantCapacityCharge(2, 256, nil)
	h.clk.Advance(time.Second)
	h.host.AwaitStopped(t, mark, strayUnit)
	wantState(t, h.awaitState(f, L, state), state, reason)
	h.wantCapacityCharge(0, 0, nil)
	checkTerminalEvent(t, h, f, L, event, "draining")
	wantStraysPayload(t, one(t, h.strays(before, L), "strays_killed"), f)
	if cs := h.host.CallsSince(mark, "StopUnit", strayUnit); len(cs) != 1 {
		t.Fatalf("%d StopUnit(%s), want one", len(cs), strayUnit)
	}
}

// TestRevokedDrainSliceGoneAtReclaim: the slice of an accepted revoke disappears while the daemon is down; after
// reclaim_done the drain rule ends the lease revoked/operator_revoke with a reset receipt and releases the
// charge, without a stray warning or stop.
func TestRevokedDrainSliceGoneAtReclaim(t *testing.T) {
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	L, slice := strayDrain(t, h, f)
	wantState(t, h.revoke(L).obj, "draining", "client_release")
	h.stop()
	h.host.RemoveSlice(slice) // while the daemon is down
	h.clk.Advance(3 * time.Second)
	mark := h.host.Mark()
	h.start()
	reclaimed := h.awaitPhaseB()
	wantNoReclaimedLeaseEnds(t, reclaimed)
	lv := h.awaitState(f, L, "revoked")
	wantState(t, lv, "revoked", "operator_revoke")
	resetUsage(t, lv["usage"])
	h.wantCapacityCharge(0, 0, nil)
	checkTerminalEvent(t, h, f, L, "lease_revoked", "draining")
	wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(h.allEvents(), "lease_revoked", L), "lease_revoked"))
	if len(h.strays(before, L)) != 0 || len(h.host.CallsSince(mark, "StopUnit", strayUnit)) != 0 {
		t.Fatal("a revoked drain whose slice is gone got a stray stop")
	}
}

// TestStrayStopFailureIsLoud: a failing StopUnit raises one enforcement_error(stop_unit) naming the lease per start,
// keeps the lease draining and charged, and the 10 s pass retries; after a restart with a working manager the
// units are stopped and the lease ends, with strays_killed still committed only once.
// S-16
func TestStrayStopFailureIsLoud(t *testing.T) {
	testFailedStrayStop(t, false)
}

func TestRevokedDrainStopFailureIsLoud(t *testing.T) {
	testFailedStrayStop(t, true)
}

func testFailedStrayStop(t *testing.T, revoke bool) {
	t.Helper()
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	L, _ := strayDrain(t, h, f)
	state, reason := "released", "client_release"
	h.host.SetFailStop(true)
	if revoke {
		wantState(t, h.revoke(L).obj, "draining", "client_release")
		state, reason = "revoked", "operator_revoke"
	}
	mark := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	h.host.AwaitCall(t, mark, "StopUnit", strayUnit, true)
	isStopError := func(e map[string]any) bool {
		return e["kind"] == "enforcement_error" && e["lease_id"] == L && get(e, "payload", "operation") == "stop_unit"
	}
	ev := h.waitEvent(before, "enforcement_error(stop_unit) of the stray stop", isStopError)
	if get(ev, "payload", "unit") != strayUnit || ev["severity"] != "alert" {
		t.Fatalf("enforcement_error %s, want unit %s", dump(ev), strayUnit)
	}
	one(t, h.strays(before, L), "strays_killed") // committed before the first stop
	wantState(t, h.getLease(f, L), "draining", "client_release")
	h.wantCapacityCharge(2, 256, nil)

	retry := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	h.host.AwaitCall(t, retry, "StopUnit", strayUnit, true)
	h.status()
	var stopErrors []map[string]any
	for _, e := range h.eventsSince(before) {
		if isStopError(e) {
			stopErrors = append(stopErrors, e)
		}
	}
	if len(stopErrors) != 1 {
		t.Fatalf("%d enforcement_error(stop_unit) in one start, want one", len(stopErrors))
	}

	h.host.SetFailStop(false)
	h.restart(time.Second)
	after := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	h.host.AwaitStopped(t, after, strayUnit)
	wantState(t, h.awaitState(f, L, state), state, reason)
	one(t, h.strays(before, L), "strays_killed")
}

// slowStrayStop drains a lease whose client unit's stop job outlives the 10 s bound while the unit reports state,
// and returns once the daemon has read that state after the bound.
func slowStrayStop(t *testing.T, state string) (h *harness, f sess, id, slice string, before int64) {
	t.Helper()
	h = newHarness(t, strayGrace)
	h.host.SetPlan(strayUnit, fakehost.JobPlan{StopPending: state})
	f = h.open("client-a", 600)
	before = h.maxEventSeq()
	id, slice = strayDrain(t, h, f)
	mark := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	h.host.AwaitCall(t, mark, "StopUnit", strayUnit, true)
	bound := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	h.host.AwaitCall(t, bound, "GetUnitProperties", strayUnit, true)
	return h, f, id, slice, before
}

// TestSlowStrayStopIsNotAFailure: a stray stop job still running after the 10 s bound is judged by the unit's state
// read over D-Bus: a unit still deactivating (systemd kills what is left at its stop timeout) raises nothing, is not
// stopped again, and the lease ends once the unit is gone; a unit still active after the bound raises the lease's
// enforcement_error.
// S-16
func TestSlowStrayStopIsNotAFailure(t *testing.T) {
	t.Run("deactivating", func(t *testing.T) {
		h, f, L, slice, before := slowStrayStop(t, "deactivating")
		mark := h.host.Mark()
		h.host.UnitExits(slice, strayUnit)
		wantState(t, h.awaitState(f, L, "released"), "released", "client_release")
		h.host.AwaitStopped(t, mark, slice) // the cgroup worker has finished with the stray stop by now
		h.status()
		if evs := eventsOf(h.eventsSince(before), "enforcement_error", L); len(evs) != 0 {
			t.Fatalf("enforcement_error for a stop systemd was still carrying out: %s", dump(evs))
		}
		if cs := h.host.CallsSince(0, "StopUnit", strayUnit); len(cs) != 1 {
			t.Fatalf("%d StopUnit(%s), want one: a deactivating unit is not stopped again", len(cs), strayUnit)
		}
		h.wantNoKill(0, "of a deactivating unit: systemd kills what is left at its stop timeout")
		one(t, h.strays(before, L), "strays_killed")
	})
	t.Run("active", func(t *testing.T) {
		h, f, L, slice, before := slowStrayStop(t, "active")
		ev := h.waitEvent(before, "enforcement_error(stop_unit) of a unit still active", func(e map[string]any) bool {
			return e["kind"] == "enforcement_error" && e["lease_id"] == L && get(e, "payload", "operation") == "stop_unit"
		})
		if get(ev, "payload", "unit") != strayUnit {
			t.Fatalf("enforcement_error %s, want unit %s", dump(ev), strayUnit)
		}
		wantState(t, h.getLease(f, L), "draining", "client_release")
		h.host.UnitExits(slice, strayUnit)
		wantState(t, h.awaitState(f, L, "released"), "released", "client_release")
		one(t, h.strays(before, L), "strays_killed")
	})
}

// TestFailedRunUnitsAreReset: after phase B lists the units, and again in the 10 min pass, every failed unit named
// hostres-L… is reset, and nothing else is.
func TestFailedRunUnitsAreReset(t *testing.T) {
	h := newStoppedHarness(t)
	runUnit := func(n int) string { return "hostres-L" + strings.Repeat(string(rune('a'+n)), 32) + ".scope" }
	h.host.ListUnit(runUnit(0), "failed")
	h.host.ListUnit(runUnit(1), "active")
	h.host.ListUnit("client-a-batch.service", "failed")
	mark := h.host.Mark()
	h.start()
	h.host.AwaitCall(t, mark, "ResetFailedUnit", runUnit(0), true)
	h.status()
	resets := func(since uint64) []string {
		var out []string
		for _, c := range h.host.CallsSince(since, "ResetFailedUnit", "") {
			out = append(out, c.Unit)
		}
		return out
	}
	if got := resets(mark); !slices.Equal(got, []string{runUnit(0)}) {
		t.Fatalf("ResetFailedUnit calls %v at start, want only %s", got, runUnit(0))
	}

	h.host.ListUnit(runUnit(2), "failed")
	pass := h.host.Mark()
	h.clk.Advance(10 * time.Minute)
	h.host.AwaitCall(t, pass, "ResetFailedUnit", runUnit(2), true)
	h.status()
	if got := resets(pass); !slices.Equal(got, []string{runUnit(2)}) {
		t.Fatalf("ResetFailedUnit calls %v in the 10 min pass, want only %s", got, runUnit(2))
	}
}
