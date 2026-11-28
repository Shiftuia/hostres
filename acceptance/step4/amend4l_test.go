package acceptance_test

// Regression scenarios for review 0019 and plan/f2-04l-part1.md: recovery without batching, one correction
// of a kernel-limit mismatch, and the strict placement predicate (rule 7).

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/store"
)

// emptyDrain is a draining lease whose payload unit has not exited yet.
type emptyDrain struct{ id, slice, unit string }

// startDrain grants a lease, places a payload unit in its slice and releases it: the lease is draining.
func (h *harness) startDrain(s sess, requestID string, cpu, mem int, gpu string) emptyDrain {
	h.t.Helper()
	l := h.acquire(s, leaseReq(requestID, "work", cpu, mem, gpu))
	d := emptyDrain{id: str(h.t, l, "lease_id"), unit: requestID + ".scope"}
	d.slice = h.placeIn(l, d.unit)
	wantState(h.t, h.release(s, d.id, "success").obj, "draining", "client_release")
	return d
}

// quietDBInt reads one integer for a callback that runs on a daemon goroutine: it never fails the test and
// reports false when the read fails.
func (h *harness) quietDBInt(query string, args ...any) (int64, bool) {
	var n int64
	err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), query, args...).Scan(&n)
	})
	return n, err == nil
}

// awaitRetryOrDone waits until phase B has committed or has armed its next 5 s retry.
func awaitRetryOrDone(t *testing.T, h *harness, epoch int64, what string) {
	t.Helper()
	retry := h.clk.Boot() + 5*time.Second
	eventually(t, callTimeout, what, func() bool { return phaseBCompleted(h, epoch) || phaseBRetryArmed(h, retry) })
}

// advanceRetries moves the 5 s phase-B retry up to n times, until phase B commits.
func advanceRetries(t *testing.T, h *harness, epoch int64, n int, what string) {
	t.Helper()
	for range n {
		awaitRetryOrDone(t, h, epoch, what)
		if phaseBCompleted(h, epoch) {
			return
		}
		h.clk.Advance(5 * time.Second)
	}
	awaitRetryOrDone(t, h, epoch, what)
}

// 0019 rank 1. A watcher overflow or a delivered removal marks a draining lease dirty while its inspection is
// in flight. The slice is then confirmed absent: the confirmed absence must clear the mark in the same commit,
// or no retry can ever finish recovery.
func TestPhaseBFinishesAfterDirtyMarkOnMissingDrain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool // the slice is already gone when the daemon restarts
		disturb func(t *testing.T, h *harness, f sess, d emptyDrain)
	}{
		{"overflow with a missing drain", true, func(t *testing.T, h *harness, f sess, _ emptyDrain) {
			h.host.overflow()
			ok2xx(t, h.heartbeat(f), "heartbeat after watcher overflow") // drains the watcher queue
		}},
		{"delivered removal of a drain", false, func(t *testing.T, h *harness, f sess, d emptyDrain) {
			h.host.removeSlice(d.slice) // the removal is delivered to the daemon's watch
			ok2xx(t, h.heartbeat(f), "heartbeat after the removal")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.open("faro", 600)
			d := h.startDrain(f, "D", 1, 0, "none")
			h.stop()
			h.host.unitExitsUnseen(d.slice, d.unit) // an empty slice; the first inspection still finds it listed
			if tc.missing {
				h.host.removeSliceUnseen(d.slice)
			}
			h.restartDown(time.Second)
			epoch := h.epoch()
			before := h.maxEventSeq()

			gate := make(chan struct{})
			resume := sync.OnceFunc(func() { close(gate) })
			defer resume()
			h.host.setPlan(d.slice, jobPlan{inspectGate: gate})
			mark := h.host.mark()
			startPhaseBRetry(t, h)
			h.host.awaitCall(t, mark, "GetUnitProperties", d.slice, false)
			tc.disturb(t, h, f, d)
			h.wantLeaseDuringRecovery(d.id, "draining")
			resume()

			advanceRetries(t, h, epoch, 3, "phase B finished or armed a retry after the disturbance of a drain")
			if !phaseBCompleted(h, epoch) {
				t.Fatalf("phase B still open after three retries: drain %s, confirmed absent, keeps its dirty mark", d.id)
			}
			reclaimed := h.awaitPhaseB()
			if n := num(t, reclaimed, "payload", "leases_ended"); n != 1 {
				t.Errorf("reclaim reports %d ended leases, want the drain", n)
			}
			wantState(t, h.awaitState(f, d.id, "released"), "released", "client_release")
			terminal := one(t, eventsOf(h.eventsSince(before), "lease_released", d.id), "recovered drain")
			wantEventAfterReclaim(t, reclaimed, terminal)
			h.wantCapacityCharge(0, 0, nil)
		})
	}
}

// 0019 rank 2. The final recovery pass reads the drains one by one. A slice that repopulates while a later
// slice is read must not lose its charge to an observation taken before it filled. Either the earlier slice's
// disposition was committed before the later read began, or the slice keeps its charge and the GPU.
func TestFinalRecoveryNeverReleasesSliceRepopulatedDuringLaterRead(t *testing.T) {
	h := newHarness(t)
	f, v := h.open("faro", 600), h.open("variants", 600)
	a := h.startDrain(f, "A", 1, 0, "exclusive")
	h.clk.Advance(time.Millisecond) // lease ids order by creation time
	b := h.startDrain(f, "B", 0, 16, "none")
	next := h.submitOK(v, leaseReq("next", "interactive", 1, 0, "exclusive"))
	nextID := str(t, next, "lease_id")
	wantState(t, next, "queued", "")
	h.stop()
	h.host.unitExitsUnseen(a.slice, a.unit)
	h.host.unitExitsUnseen(b.slice, b.unit)
	h.restartDown(time.Second)
	epoch := h.epoch()

	byFile := map[string]emptyDrain{}
	files := map[string]bool{}
	for _, d := range []emptyDrain{a, b} {
		file := slicePath(d.slice) + "/cgroup.events"
		byFile[file], files[file] = d, true
	}
	// Only reads after both drains were verified belong to the final pass.
	verified := func() bool {
		for _, d := range []emptyDrain{a, b} {
			ok, read := h.quietDBInt("SELECT verified_epoch = (SELECT max(epoch) FROM daemon_starts) FROM leases WHERE id = ?", d.id)
			if !read || ok != 1 {
				return false
			}
		}
		return true
	}
	gate := h.host.gateLastCgroupReadWhen(files, verified)
	resume := sync.OnceFunc(func() { close(gate.resume) })
	defer resume()
	startPhaseBRetry(t, h)
	fired := false
	eventually(t, livenessLimit, "the daemon read the gated cgroup file or finished phase B", func() bool {
		select {
		case <-gate.entered:
			fired = true
			return true
		default:
			return phaseBCompleted(h, epoch)
		}
	})
	if !fired {
		// A pass that commits each drain with its own read never reads a verified drain's file again
		// while another is unverified: nothing was held across a later read.
		return
	}

	later := byFile[gate.hit]
	earlier := a
	if later.id == a.id {
		earlier = b
	}
	heldAtRead := h.dbString("SELECT state FROM leases WHERE id = ?", earlier.id) == "draining"
	h.host.placeUnitUnseen(earlier.slice, "again.scope") // a client starts a unit in the slice
	resume()
	if phaseBRetryArmed(h, h.clk.Boot()+5*time.Second) && !phaseBCompleted(h, epoch) {
		h.clk.Advance(5 * time.Second)
	}
	h.awaitPhaseB()

	if !heldAtRead {
		return // read, decide and commit: the earlier slice was already released while it was empty
	}
	if state := h.dbString("SELECT state FROM leases WHERE id = ?", earlier.id); state != "draining" {
		t.Errorf("lease %s ended as %s from an observation taken before its slice was repopulated; it must stay draining and charged", earlier.id, state)
	}
	if earlier.id == a.id {
		if holder := get(h.status(), "capacity", "gpu", "holder_lease_id"); holder != a.id {
			t.Errorf("GPU holder = %v while A's slice is populated, want %s", holder, a.id)
		}
		wantState(t, h.getLease(v, nextID), "queued", "")
	}
}

// 0019 rank 3. Nine or more empty drains at restart are all released within the recovery pass: nothing waits
// for the 10 s periodic reinspection, and the GPU of the last drain goes to the queued exclusive request.
func TestPhaseBReleasesEveryEmptyDrainWithinRecovery(t *testing.T) {
	const drains = 12 // above any per-turn batch the daemon may keep for steady state
	h := newHarness(t)
	f, v := h.open("faro", 600), h.open("variants", 600)
	var all []emptyDrain
	for i := range drains - 1 {
		h.clk.Advance(time.Millisecond) // lease ids order by creation time
		all = append(all, h.startDrain(f, fmt.Sprintf("D-%d", i), 0, 16, "none"))
	}
	h.clk.Advance(time.Millisecond)
	gpu := h.startDrain(f, "gpu", 1, 0, "exclusive") // the last lease id: the one a capped pass would leave
	all = append(all, gpu)
	next := h.submitOK(v, leaseReq("next", "interactive", 1, 0, "exclusive"))
	nextID := str(t, next, "lease_id")
	wantState(t, next, "queued", "")
	h.wantCapacityCharge(1, int64(drains-1)*16, gpu.id)

	h.stop()
	for _, d := range all {
		h.host.unitExitsUnseen(d.slice, d.unit)
	}
	h.restartDown(time.Second)
	before := h.maxEventSeq()
	startPhaseBRetry(t, h)
	reclaimed := h.awaitPhaseB()

	// No clock movement from here: the recovery pass itself must end every drain.
	eventually(t, callTimeout, fmt.Sprintf("all %d empty drains released without the 10 s periodic reinspection", drains), func() bool {
		return h.dbInt("SELECT count(*) FROM leases WHERE state = 'released'") == drains
	})
	if n := num(t, reclaimed, "payload", "leases_ended"); n != drains {
		t.Errorf("reclaim reports %d ended leases, want %d", n, drains)
	}
	for _, d := range all {
		wantState(t, h.getLease(f, d.id), "released", "client_release")
		wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(h.eventsSince(before), "lease_released", d.id), "recovered drain"))
	}
	h.awaitState(v, nextID, "granted")
	h.wantCapacityCharge(1, 0, nextID)
}

// kernelMismatchSetup grants L, then leaves the kernel's limit files of its slice at systemd's defaults while
// D-Bus still reports the configured limits, and restarts with D-Bus down.
func kernelMismatchSetup(t *testing.T, stick bool) (h *harness, id, slice string, epoch int64, before int64) {
	h = newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
	id, slice = str(t, l, "lease_id"), str(t, l, "grant", "slice")
	h.stop()
	h.host.skewKernelLimits(slice, fakeUnit{cpuWeight: 100, memHigh: unset, memMax: unset})
	if stick {
		h.host.stickKernelLimits(slice)
	}
	h.restartDown(time.Second)
	return h, id, slice, h.epoch(), h.maxEventSeq()
}

// 0019, kernel-limit mismatch. systemd reports the configured limits, the kernel files differ. The writer's
// mismatch goes through the same SetUnitProperties correction as a D-Bus mismatch, once.
func TestPhaseBCorrectsKernelLimitMismatchOnce(t *testing.T) {
	h, id, slice, epoch, before := kernelMismatchSetup(t, false)
	mark := h.host.mark()
	startPhaseBRetry(t, h)
	advanceRetries(t, h, epoch, 3, "phase B finished or armed a retry after the kernel-limit mismatch")
	if !phaseBCompleted(h, epoch) {
		t.Fatalf("phase B never finished: %d SetUnitProperties calls for %s, want the writer's mismatch to reach the correction path",
			len(h.host.callsSince(mark, "SetUnitProperties", slice)), slice)
	}
	h.awaitPhaseB()
	calls := h.host.callsSince(mark, "SetUnitProperties", slice)
	if len(calls) != 1 {
		t.Fatalf("%d SetUnitProperties calls for %s, want exactly one correction", len(calls), slice)
	}
	if w := calls[0].props["CPUWeight"]; w != uint64(200) {
		t.Errorf("correction CPUWeight = %v, want 200", w)
	}
	wantReplacementLimits(t, h, slice)
	if w := h.host.cgroupFile(slice, "cpu.weight"); w != "200" {
		t.Errorf("kernel cpu.weight = %s after the correction, want 200", w)
	}
	if n := len(eventsOf(h.eventsSince(before), "enforcement_error", "")); n != 0 {
		t.Errorf("%d enforcement_error for a mismatch the correction fixed, want none", n)
	}
	if !h.verifiedInThisStart(id) {
		t.Error("lease is not verified in this start after the correction")
	}
}

// 0019, kernel-limit mismatch that survives the correction: one SetUnitProperties, one alert, no more retries
// of the correction however long recovery keeps trying.
func TestPersistentKernelLimitMismatchIsAlertedAfterOneCorrection(t *testing.T) {
	h, _, slice, epoch, before := kernelMismatchSetup(t, true)
	mark := h.host.mark()
	startPhaseBRetry(t, h)
	advanceRetries(t, h, epoch, 4, "phase B finished or armed a retry after a persistent kernel-limit mismatch")

	if n := len(h.host.callsSince(mark, "SetUnitProperties", slice)); n != 1 {
		t.Fatalf("%d SetUnitProperties calls for %s, want exactly one correction before the alert", n, slice)
	}
	alerts := eventsOf(h.eventsSince(before), "enforcement_error", "")
	ee := one(t, alerts, "enforcement_error for the persistent mismatch")
	if p := obj(t, ee, "payload"); p["operation"] != "set_property" || p["unit"] != slice {
		t.Errorf("enforcement_error payload %s, want {operation: set_property, unit: %s}", dump(p), slice)
	}
}

// Rule 7 (0018 finding on exact slice placement). A caller in the lease slice itself is not under it: the
// confirm needs a descendant (root/rel/ prefix).
func TestConfirmRejectsTheExactSlicePath(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	h.host.placeUnit(slice, "faro-run.service") // the slice is populated, by a child

	h.host.setCaller(sliceCgroup(slice)) // the slice's own path
	before := h.maxEventSeq()
	r := h.confirm(id)
	if r.status != http.StatusForbidden || r.obj["code"] != "not_placed" || r.obj["lease_id"] != id || r.obj["lease_state"] != "granted" {
		t.Fatalf("confirm from the slice path itself: %v, want 403 not_placed with lease_id and lease_state granted", r)
	}
	confirmDenied(t, h.eventsSince(before), id, "not_placed", "granted")
	if lv := h.getLease(f, id); has(lv, "confirmed_at") {
		t.Fatalf("a not_placed confirm changed L: %s", dump(lv))
	}

	h.host.setCaller(sliceCgroup(slice) + "/faro-run.service")
	ok2xx(t, h.confirm(id), "confirm from a descendant of the slice")
}
