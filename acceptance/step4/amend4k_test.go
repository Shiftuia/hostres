package acceptance_test

// Regression scenarios for review 0018 and plan/f2-04k-fix.md, Part 1.

import (
	"fmt"
	"io/fs"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/daemon"
)

// 0018 #1. Consume an overflow during an in-flight pass. The next complete
// pass must reopen recovery even though no more watch events arrive.
func TestPhaseBCompletesAfterWatcherOverflow(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	h.restartDown(time.Second)
	epoch := h.epoch()
	next := h.submitOK(f, leaseReq("next", "work", 1, 0, "none"))
	wantState(t, next, "queued", "")

	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	defer resume()
	h.host.setPlan(slice, jobPlan{inspectGate: gate})
	mark := h.host.mark()
	startPhaseBRetry(t, h)
	h.host.awaitCall(t, mark, "GetUnitProperties", slice, false)
	h.host.overflow()
	ok2xx(t, h.heartbeat(f), "heartbeat after watcher overflow") // drains the watcher queue
	h.wantLeaseDuringRecovery(id, "granted")
	resume()

	retry := h.clk.Boot() + 5*time.Second
	eventually(t, callTimeout, "reclaim_done or a retry after the overflow", func() bool {
		return phaseBCompleted(h, epoch) || phaseBRetryArmed(h, retry)
	})
	if !phaseBCompleted(h, epoch) {
		h.clk.Advance(5 * time.Second)
		eventually(t, callTimeout, "reclaim_done after the overflow retry", func() bool { return phaseBCompleted(h, epoch) })
	}
	reclaimed := h.awaitPhaseB()
	if n := num(t, reclaimed, "payload", "slices_kept"); n != 1 {
		t.Errorf("reclaim kept %d slices, want 1", n)
	}
	nextID := str(t, next, "lease_id")
	h.awaitState(f, nextID, "granted")
	if calls := h.host.callsSince(mark, "GetUnitProperties", slice); len(calls) < 2 {
		t.Error("phase B completed without reinspecting the slice after the overflow")
	}
	h.host.placeUnit(slice, "faro-L.scope")
	h.host.setCaller(sliceCgroup(slice) + "/faro-L.scope") // rule 7: a descendant of the slice, never the slice itself
	ok2xx(t, h.confirm(id), "confirm after overflow recovery")
}

func startPhaseBRetry(t *testing.T, h *harness) {
	t.Helper()
	h.clk.awaitTimer(t, 0, "", h.clk.Boot()+5*time.Second, "phase B retry")
	h.host.setDown(false)
	h.clk.Advance(5 * time.Second)
}

// 0018 #2. Two early drains are already eligible to end. The final lease is
// blocked in the second batch, and that inspection times out once.
func TestPhaseBDefersTerminalDrainsAcrossRetry(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	empty := h.acquire(f, leaseReq("empty", "work", 1, 0, "none"))
	emptySlice := h.placeIn(empty, "empty.scope")
	emptyID := str(t, empty, "lease_id")
	wantState(t, h.release(f, emptyID, "success").obj, "draining", "client_release")
	missing := h.acquire(f, leaseReq("missing", "work", 1, 0, "exclusive"))
	missingSlice := h.placeIn(missing, "missing.scope")
	missingID := str(t, missing, "lease_id")
	wantState(t, h.release(f, missingID, "success").obj, "draining", "client_release")
	var lastSlice string
	for i := range 7 {
		l := h.acquire(f, leaseReq(fmt.Sprintf("kept-%d", i), "work", 0, 16, "none"))
		lastSlice = str(t, l, "grant", "slice")
	}
	h.stop()
	h.host.unitExitsUnseen(emptySlice, "empty.scope")
	h.host.removeSliceUnseen(missingSlice)
	h.restartDown(time.Second)
	before := h.maxEventSeq()
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	defer resume()
	h.host.setPlan(lastSlice, jobPlan{inspectGate: gate})
	mark := h.host.mark()
	startPhaseBRetry(t, h)
	h.host.awaitCall(t, mark, "GetUnitProperties", lastSlice, false)

	checkDrains := func() {
		t.Helper()
		for _, id := range []string{emptyID, missingID} {
			h.wantLeaseDuringRecovery(id, "draining")
			if n := h.dbInt("SELECT count(*) FROM events WHERE lease_id = ? AND kind = 'lease_released'", id); n != 0 {
				t.Errorf("lease %s published %d terminal events during recovery", id, n)
			}
		}
		h.wantCapacityCharge(2, 7*16, missingID)
	}
	checkDrains()
	h.clk.Advance(10 * time.Second)
	h.host.awaitCall(t, mark, "GetUnitProperties", lastSlice, true)
	h.clk.awaitTimer(t, 0, "", h.clk.Boot()+5*time.Second, "retry after the last inspection timed out")
	checkDrains()
	resume()
	h.clk.Advance(5 * time.Second)
	reclaimed := h.awaitPhaseB()
	if n := num(t, reclaimed, "payload", "leases_ended"); n != 2 {
		t.Errorf("reclaim reports %d ended leases, want both drains", n)
	}
	for _, id := range []string{emptyID, missingID} {
		wantState(t, h.awaitState(f, id, "released"), "released", "client_release")
		terminal := one(t, eventsOf(h.eventsSince(before), "lease_released", id), "recovered drain")
		wantEventAfterReclaim(t, reclaimed, terminal)
		if id == missingID {
			resetUsage(t, get(terminal, "payload", "usage"))
		}
	}
	h.wantCapacityCharge(0, 7*16, nil)
}

// 0018 #3. The one empty notification arrives after release sampled the
// populated slice and before the writer publishes draining.
func TestEmptyWatchHintSurvivesReleaseTurn(t *testing.T) {
	h := newHarness(t)
	f, v := h.open("faro", 600), h.open("variants", 600)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "exclusive"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	h.host.placeUnitUnseen(slice, "payload.scope")
	next := h.submitOK(v, leaseReq("next", "interactive", 1, 0, "exclusive"))
	wantState(t, next, "queued", "")

	gate := h.host.gateCgroupRead(slicePath(slice) + "/cgroup.events")
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	done := make(chan reply, 1)
	go func() { done <- h.release(f, id, "success") }()
	waitCgroupRead(t, gate)
	h.host.unitExits(slice, "payload.scope")
	watcher := h.host.watcher
	// The trailing marker can be consumed only if the watcher discarded the
	// empty hint. Otherwise the hint waits in the writer mailbox behind release.
	watcher.ch <- daemon.CgroupEvent{Path: "test-marker"}
	mailbox := reflect.ValueOf(h.d).Elem().FieldByName("cmdCh")
	eventually(t, callTimeout, "empty hint dispatched while release is still blocked", func() bool {
		return len(watcher.ch) == 0 || mailbox.Len() > 0
	})
	resume()
	wantState(t, recv(t, done, "release").obj, "draining", "client_release")
	eventually(t, callTimeout, "drain completed from the empty notification alone", func() bool {
		return h.dbString("SELECT state FROM leases WHERE id = ?", id) == "released"
	})
	h.awaitState(v, str(t, next, "lease_id"), "granted")
}

func newInspectionReplyGate() *inspectionReplyGate {
	return &inspectionReplyGate{captured: make(chan string, 1), resume: make(chan struct{})}
}

func awaitInspectionSample(t *testing.T, gate *inspectionReplyGate) string {
	t.Helper()
	select {
	case unit := <-gate.captured:
		return unit
	case <-time.After(livenessLimit):
		t.Fatal("systemd did not capture the old slice properties")
		return ""
	}
}

// 0018 #5. Systemd samples A, then the name is reused for empty B with
// different limits. The old reply cannot establish that B enforces the lease.
func TestPreparationRejectsPropertiesOfReplacedSlice(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	gate := newInspectionReplyGate()
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	h.host.queuePlan(jobPlan{inspectReply: gate})
	submitted := h.submitAsync(f, leaseReq("L", "work", 2, 1024, "exclusive"))
	slice := awaitInspectionSample(t, gate)
	h.host.removeSliceUnseen(slice)
	h.host.createSlice(slice, 100, unset, unset)
	h.host.setFailSet(true)
	resume()

	r := recv(t, submitted, "submit after slice replacement")
	ok2xx(t, r, "submit after slice replacement")
	id := str(t, r.obj, "lease_id")
	if r.obj["state"] == "granted" {
		wantReplacementLimits(t, h, slice)
		return
	}
	wantState(t, r.obj, "queued", "")
	wantState(t, h.getLease(f, id), "queued", "")
}

func TestPhaseBRejectsPropertiesOfReplacedSlice(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "exclusive"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	h.restartDown(time.Second)
	epoch := h.epoch()
	gate := newInspectionReplyGate()
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	h.host.setPlan(slice, jobPlan{inspectReply: gate})
	startPhaseBRetry(t, h)
	awaitInspectionSample(t, gate)
	h.host.removeSliceUnseen(slice)
	h.host.createSlice(slice, 100, unset, unset)
	h.host.setFailSet(true)
	resume()

	eventually(t, callTimeout, "phase B retries mismatched limits or finishes", func() bool {
		return phaseBCompleted(h, epoch) || phaseBRetryArmed(h, h.clk.Boot()+5*time.Second)
	})
	if phaseBCompleted(h, epoch) || h.verifiedInThisStart(id) {
		wantReplacementLimits(t, h, slice)
	}

	h.host.setFailSet(false)
	if !phaseBCompleted(h, epoch) {
		h.clk.Advance(5 * time.Second)
	}
	h.awaitPhaseB()
	h.host.placeUnit(slice, "faro-L.scope")
	h.host.setCaller(sliceCgroup(slice) + "/faro-L.scope") // rule 7: a descendant of the slice, never the slice itself
	ok2xx(t, h.confirm(id), "confirm after inspecting and correcting the replacement")
}

func wantReplacementLimits(t *testing.T, h *harness, slice string) {
	t.Helper()
	props, ok := h.host.unitProps(slice)
	if !ok || props.cpuWeight != 200 || props.memHigh != 1024*mib || props.memMax != 1536*mib {
		t.Fatalf("accepted %s with replacement limits %+v (exists=%t), want CPUWeight=200, MemoryHigh=1024 MiB and MemoryMax=1536 MiB",
			slice, props, ok)
	}
}

func phaseBCompleted(h *harness, epoch int64) bool {
	return h.dbInt("SELECT reclaim_done_at_ms IS NOT NULL FROM daemon_starts WHERE epoch = ?", epoch) != 0
}

func phaseBRetryArmed(h *harness, deadline time.Duration) bool {
	h.clk.mu.Lock()
	defer h.clk.mu.Unlock()
	for timer := range h.clk.timers {
		if timer.deadline == deadline {
			return true
		}
	}
	return false
}

// 0018 #6. The directory stat succeeds, but the first population open races
// with replacement and reports ENOENT. The replacement is already populated.
func TestReleaseKeepsGPUAfterTransientPopulationENOENT(t *testing.T) {
	h := newHarness(t)
	f, v := h.open("faro", 600), h.open("variants", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 0, "exclusive"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	next := h.submitOK(v, leaseReq("next", "interactive", 1, 0, "exclusive"))
	nextID := str(t, next, "lease_id")
	wantState(t, next, "queued", "")
	gate := h.host.gateCgroupOpen(slicePath(slice)+"/cgroup.events", fs.ErrNotExist)
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	done := make(chan reply, 1)
	go func() { done <- h.release(f, id, "success") }()
	waitCgroupRead(t, gate)
	h.host.removeSliceUnseen(slice)
	h.host.createSlice(slice, 200, unset, unset)
	h.host.placeUnitUnseen(slice, "replacement.scope")
	resume()

	wantState(t, recv(t, done, "release after one ENOENT").obj, "draining", "client_release")
	wantState(t, h.getLease(v, nextID), "queued", "")
	h.wantCapacityCharge(2, 0, id)
	if n := h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", id); n != 0 {
		t.Errorf("single ENOENT published %d final receipts", n)
	}

	h.host.unitExits(slice, "replacement.scope")
	h.clk.Advance(10 * time.Second)
	h.awaitState(f, id, "released")
	h.awaitState(v, nextID, "granted")
}

// 0018 #7. An old high sample cannot authorize memory while meminfo is
// unreadable, even though total memory still supplies the configured budget.
func TestAdmissionWaitsForReadableMeminfo(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	h.host.mu.Lock()
	h.host.proc["meminfo"] = []byte("MemTotal: 47185920 kB\nMemAvailable: 8388608 kB\n")
	h.host.mu.Unlock()
	seed := h.acquire(f, leaseReq("seed", "work", 0, 16, "none"))
	h.host.mu.Lock()
	delete(h.host.proc, "meminfo")
	h.host.mu.Unlock()

	l := h.submitOK(f, leaseReq("L", "work", 0, 3072, "none"))
	wantState(t, l, "queued", "")
	id := str(t, l, "lease_id")
	cpuOnly := h.submitOK(f, leaseReq("cpu-only", "work", 1, 0, "none"))
	wantState(t, cpuOnly, "granted", "")
	if state := h.dbString("SELECT state FROM leases WHERE id = ?", id); state != "queued" {
		t.Errorf("memory lease became %s during the meminfo outage, want queued", state)
	}

	h.host.mu.Lock()
	h.host.proc["meminfo"] = []byte("MemTotal: 47185920 kB\nMemAvailable: 8388608 kB\n")
	h.host.mu.Unlock()
	wantState(t, h.release(f, str(t, seed, "lease_id"), "success").obj, "released", "client_release")
	h.awaitState(f, id, "granted")
}

// 0018 #8. Fill the stop backlog while a failed preparation's first stop
// result is held. Its same-name empty replacement still needs a stop.
func TestPreparationCleanupRetrySurvivesFullStopBacklog(t *testing.T) {
	h := newHarness(t)
	f, v := h.open("faro", 600), h.open("variants", 600)
	const backlog = 256
	fillers := make([]string, 0, backlog)
	for i := range backlog {
		l := h.acquire(f, leaseReq(fmt.Sprintf("filler-%d", i), "work", 0, 1, "none"))
		fillers = append(fillers, str(t, l, "lease_id"))
	}

	firstJob := make(chan struct{})
	resumeFirst := sync.OnceFunc(func() { close(firstJob) })
	defer resumeFirst()
	h.host.setFailSet(true)
	h.host.queuePlan(jobPlan{wrongProps: true, stopJobGate: firstJob})
	mark := h.host.mark()
	l := h.submitOK(v, leaseReq("failed", "work", 4, 1024, "exclusive"))
	wantState(t, l, "queued", "")
	id := str(t, l, "lease_id")
	slice := leaseSlice("work", id)
	h.host.awaitStopped(t, mark, slice)
	wantState(t, h.release(v, id, "abandoned").obj, "cancelled", "client_cancel")
	secondStop := make(chan struct{})
	resumeSecond := sync.OnceFunc(func() { close(secondStop) })
	defer resumeSecond()
	h.host.setPlan(slice, jobPlan{stopGate: secondStop})
	h.host.createSlice(slice, 100, unset, unset)
	h.host.setFailSet(false)

	for _, id := range fillers {
		wantState(t, h.release(f, id, "success").obj, "released", "client_release")
	}
	next := h.submitOK(v, leaseReq("next", "interactive", 1, 0, "exclusive"))
	wantState(t, next, "queued", "")
	h.wantCapacityCharge(4, 1024, id)
	mark = h.host.mark()
	resumeFirst()
	last := leaseSlice("work", fillers[len(fillers)-1])
	retried := func() bool { return len(h.host.callsSince(mark, "StopUnit", slice)) != 0 }
	eventually(t, callTimeout, "cleanup retried or the stop backlog drained", func() bool {
		return retried() || len(h.host.callsSince(mark, "StopUnit", last)) != 0
	})
	if !retried() {
		// Permit a cancellable retry on the existing fake-clock backoff.
		h.clk.Advance(5 * time.Second)
	}
	eventually(t, callTimeout, "second StopUnit for the empty replacement", retried)
	h.wantCapacityCharge(4, 1024, id)
	resumeSecond()
	h.host.awaitStopped(t, mark, slice)
	nextID := str(t, next, "lease_id")
	h.awaitState(v, nextID, "granted")
	if n := h.dbInt("SELECT count(*) FROM slice_preparations WHERE unit = ?", slice); n != 0 {
		t.Errorf("replacement cleanup left %d durable preparations", n)
	}
	h.wantCapacityCharge(1, 0, nextID)
}
