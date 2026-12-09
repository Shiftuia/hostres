package acceptance_test

// Strays of a stopped unit end with their lease too (S-16, INV-8): a client unit whose main process exited reads
// inactive or failed over D-Bus while its cgroup still holds the processes it left (KillMode=process or none, or a
// process that survives SIGKILL). A StopUnit of such a unit changes nothing, so once stray_grace_s has passed the
// daemon sends KillUnit(unit, "all", SIGKILL), the one kill primitive, and the drain rule then ends the lease once
// the slice is empty.

import (
	"syscall"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
)

// wantNoKill: no KillUnit of the stray unit since mark.
func (h *harness) wantNoKill(mark uint64, when string) {
	h.t.Helper()
	if cs := h.host.CallsSince(mark, "KillUnit", ""); len(cs) != 0 {
		h.t.Fatalf("KillUnit(%s) %s", cs[0].Unit, when)
	}
}

// wantSIGKILLAll: the call is KillUnit of every process of the stray unit's cgroup with SIGKILL.
func wantSIGKILLAll(t *testing.T, c fakehost.Call) {
	t.Helper()
	if c.Unit != strayUnit || c.Props["Whom"] != "all" || c.Props["Signal"] != int32(syscall.SIGKILL) {
		t.Fatalf("KillUnit(%s, %v, %v), want KillUnit(%s, all, %d)", c.Unit, c.Props["Whom"], c.Props["Signal"], strayUnit, syscall.SIGKILL)
	}
}

// isStrayStopError matches the lease's enforcement_error(stop_unit) of the stray stop.
func isStrayStopError(id string) func(map[string]any) bool {
	return func(e map[string]any) bool {
		return e["kind"] == "enforcement_error" && e["lease_id"] == id && get(e, "payload", "operation") == "stop_unit"
	}
}

// TestStraysOfAStoppedUnitAreKilled: a released lease's client unit reads inactive (or failed) with its processes
// still in its cgroup; not before stray_grace_s the daemon commits one strays_killed and kills the unit's processes
// with one KillUnit(all, SIGKILL), and the lease ends released with the slice's usage and its charge freed.
// S-16
func TestStraysOfAStoppedUnitAreKilled(t *testing.T) {
	for _, state := range []string{"inactive", "failed"} {
		t.Run(state, func(t *testing.T) { testStrayKill(t, state, false) })
	}
}

// TestRevokeKillsStraysOfAStoppedUnit: an operator revoke of such a drain takes the same kill, and the lease ends
// revoked/operator_revoke once the slice is empty.
// S-16
func TestRevokeKillsStraysOfAStoppedUnit(t *testing.T) {
	testStrayKill(t, "inactive", true)
}

func testStrayKill(t *testing.T, unitState string, revoke bool) {
	t.Helper()
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	mark := h.host.Mark()
	L, slice := strayDrain(t, h, f)
	h.host.UnitStopsLeavingProcs(slice, strayUnit, unitState)
	h.host.SetUsage(slice, fakehost.Usage{CPUUsec: 900, Peak: 4096, CPUPSI: 7, MemPSI: 3})

	state, reason, event := "released", "client_release", "lease_released"
	h.clk.Advance(5 * time.Second)
	if revoke {
		wantState(t, h.revoke(L).obj, "draining", "client_release")
		state, reason, event = "revoked", "operator_revoke", "lease_revoked"
	}
	h.clk.Advance(4 * time.Second)
	h.wantNotStopped(before, mark, f, L, "9 s into the drain, before stray_grace_s")
	h.wantNoKill(mark, "9 s into the drain, before stray_grace_s")
	h.wantCapacityCharge(2, 256, nil)

	h.clk.Advance(time.Second)
	wantSIGKILLAll(t, h.host.AwaitCall(t, mark, "KillUnit", strayUnit, true))
	view := h.awaitState(f, L, state)
	wantState(t, view, state, reason)
	h.wantCapacityCharge(0, 0, nil)
	measuredUsage(t, view["usage"], fakehost.Usage{CPUUsec: 900, Peak: 4096, CPUPSI: 7, MemPSI: 3})
	checkTerminalEvent(t, h, f, L, event, "draining")
	wantStraysPayload(t, one(t, h.strays(before, L), "strays_killed"), f)
	if n := num(t, h.metrics(), "alerts", "strays_killed"); n != 1 {
		t.Fatalf("metrics alerts.strays_killed = %d, want 1", n)
	}
	if cs := h.host.CallsSince(mark, "KillUnit", ""); len(cs) != 1 {
		t.Fatalf("%d KillUnit calls, want one", len(cs))
	}
	h.host.AwaitStopped(t, mark, slice)
	if evs := eventsOf(h.eventsSince(before), "enforcement_error", L); len(evs) != 0 {
		t.Fatalf("enforcement_error for a kill that worked: %s", dump(evs))
	}
}

// TestStrayKillFailureIsLoud: a failing KillUnit is the stray stop failing: one enforcement_error(stop_unit) naming
// the unit per start, the lease stays draining and fully charged, and the 10 s pass retries the kill until it works;
// strays_killed commits once.
// S-16
func TestStrayKillFailureIsLoud(t *testing.T) {
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	L, slice := strayDrain(t, h, f)
	h.host.UnitStopsLeavingProcs(slice, strayUnit, "failed")
	h.host.SetFailKill(true)

	mark := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	wantSIGKILLAll(t, h.host.AwaitCall(t, mark, "KillUnit", strayUnit, true))
	ev := h.waitEvent(before, "enforcement_error(stop_unit) of the stray kill", isStrayStopError(L))
	if get(ev, "payload", "unit") != strayUnit || ev["severity"] != "alert" {
		t.Fatalf("enforcement_error %s, want unit %s", dump(ev), strayUnit)
	}
	wantState(t, h.getLease(f, L), "draining", "client_release")
	h.wantCapacityCharge(2, 256, nil)

	retry := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	h.host.AwaitCall(t, retry, "KillUnit", strayUnit, true)
	h.status()
	var stopErrors []map[string]any
	for _, e := range h.eventsSince(before) {
		if isStrayStopError(L)(e) {
			stopErrors = append(stopErrors, e)
		}
	}
	if len(stopErrors) != 1 {
		t.Fatalf("%d enforcement_error(stop_unit) in one start, want one", len(stopErrors))
	}
	wantState(t, h.getLease(f, L), "draining", "client_release")
	h.wantCapacityCharge(2, 256, nil)

	h.host.SetFailKill(false)
	works := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	h.host.AwaitCall(t, works, "KillUnit", strayUnit, true)
	wantState(t, h.awaitState(f, L, "released"), "released", "client_release")
	h.wantCapacityCharge(0, 0, nil)
	one(t, h.strays(before, L), "strays_killed")
}

// TestKillSurvivorKeepsTheLeaseDraining: a KillUnit that returns while the unit's processes survive it ends nothing:
// the lease stays draining and charged as long as the slice is populated, and the drain rule ends it released once
// the processes are gone.
// S-16
func TestKillSurvivorKeepsTheLeaseDraining(t *testing.T) {
	h := newHarness(t, strayGrace)
	h.host.SetPlan(strayUnit, fakehost.JobPlan{KillSpares: true})
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	L, slice := strayDrain(t, h, f)
	h.host.UnitStopsLeavingProcs(slice, strayUnit, "inactive")

	mark := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	wantSIGKILLAll(t, h.host.AwaitCall(t, mark, "KillUnit", strayUnit, true))
	h.clk.Advance(10 * time.Second) // one more 10 s pass with the slice still populated
	h.status()
	wantState(t, h.getLease(f, L), "draining", "client_release")
	h.wantCapacityCharge(2, 256, nil)
	one(t, h.strays(before, L), "strays_killed")

	h.host.UnitExits(slice, strayUnit)
	wantState(t, h.awaitState(f, L, "released"), "released", "client_release")
	h.wantCapacityCharge(0, 0, nil)
}

// TestStoppedUnitOfAGrantedLeaseIsNotKilled: a granted lease's unit that stopped leaving processes behind is outside
// the stray kill even after several grace periods; only a draining lease's strays are signalled.
// S-16
// INV-8
func TestStoppedUnitOfAGrantedLeaseIsNotKilled(t *testing.T) {
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	mark := h.host.Mark()
	held := h.acquire(f, leaseReq("held", "work", 1, 0, "none"))
	slice := h.placeIn(held, strayUnit)
	h.host.RunProcs(slice, strayUnit, map[int]string{4242: "python3"})
	h.host.UnitStopsLeavingProcs(slice, strayUnit, "inactive")
	for range 6 {
		h.clk.Advance(10 * time.Second)
		ok2xx(t, h.heartbeat(f), "heartbeat")
	}
	h.status()
	if evs := eventsOf(h.eventsSince(before), "strays_killed", ""); len(evs) != 0 {
		t.Fatalf("strays_killed for a granted lease: %s", dump(evs))
	}
	h.wantNoKill(mark, "of a granted lease's unit")
	if cs := h.host.CallsSince(mark, "StopUnit", strayUnit); len(cs) != 0 {
		t.Fatal("a granted lease's unit was stopped")
	}
	wantState(t, h.getLease(f, str(t, held, "lease_id")), "granted", "")
}

// runawaySpawner is the process table a runaway spawner left in a stopped unit: more pids than a 64 KiB bounded
// read of cgroup.procs can hold (10000 pids of 6 digits plus a newline each, about 70 KB).
func runawaySpawner() map[int]string {
	procs := make(map[int]string, 10000)
	for pid := 200000; pid < 210000; pid++ {
		procs[pid] = "spawn"
	}
	return procs
}

// TestStraysOfARunawayStoppedUnitAreKilled: a stopped unit whose cgroup holds so many processes that its
// cgroup.procs is larger than any bounded read is still populated: the unit's own cgroup.events says so, the same
// kernel signal the drain rule reads. Once stray_grace_s has passed the daemon kills it with one KillUnit(all,
// SIGKILL), and the lease ends released with its charge freed instead of draining for ever.
// S-16
func TestStraysOfARunawayStoppedUnitAreKilled(t *testing.T) {
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	L, slice := strayDrain(t, h, f)
	h.host.RunProcs(slice, strayUnit, runawaySpawner())
	if n := len(h.host.CgroupFile(slice, strayUnit+"/cgroup.procs")); n <= 64*1024 {
		t.Fatalf("the unit's cgroup.procs holds %d bytes, want more than 64 KiB", n)
	}
	h.host.UnitStopsLeavingProcs(slice, strayUnit, "inactive")

	mark := h.host.Mark()
	h.clk.Advance(9 * time.Second)
	h.wantNoKill(mark, "9 s into the drain, before stray_grace_s")
	h.clk.Advance(time.Second)
	wantSIGKILLAll(t, h.host.AwaitCall(t, mark, "KillUnit", strayUnit, true))
	wantState(t, h.awaitState(f, L, "released"), "released", "client_release")
	h.wantCapacityCharge(0, 0, nil)
	one(t, h.strays(before, L), "strays_killed")
	if cs := h.host.CallsSince(mark, "KillUnit", ""); len(cs) != 1 {
		t.Fatalf("%d KillUnit calls, want one", len(cs))
	}
	if evs := eventsOf(h.eventsSince(before), "enforcement_error", L); len(evs) != 0 {
		t.Fatalf("enforcement_error for a kill that worked: %s", dump(evs))
	}
}

// TestStraysOfAStoppedUnitWithUnreadableProcsAreKilled: whether a stopped unit still holds processes is read from
// its cgroup.events, not from its process list: with the unit's cgroup.procs failing to open and its cgroup.events
// reading populated 1, the unit is still killed once stray_grace_s has passed and the lease ends released.
// S-16
func TestStraysOfAStoppedUnitWithUnreadableProcsAreKilled(t *testing.T) {
	h := newHarness(t, strayGrace)
	f := h.open("client-a", 600)
	before := h.maxEventSeq()
	L, slice := strayDrain(t, h, f)
	h.host.UnitStopsLeavingProcs(slice, strayUnit, "failed")
	h.host.SetUnreadable(slice, strayUnit+"/cgroup.procs")

	mark := h.host.Mark()
	h.clk.Advance(10 * time.Second)
	wantSIGKILLAll(t, h.host.AwaitCall(t, mark, "KillUnit", strayUnit, true))
	wantState(t, h.awaitState(f, L, "released"), "released", "client_release")
	h.wantCapacityCharge(0, 0, nil)
	one(t, h.strays(before, L), "strays_killed")
}
