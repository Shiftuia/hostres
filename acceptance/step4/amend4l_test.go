package acceptance_test

// Regression scenarios for review 0019: recovery without batching, one correction
// of a kernel-limit mismatch, and the strict placement predicate (rule 7).

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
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
	eventually(t, what, func() bool { return phaseBCompleted(h, epoch) || phaseBRetryArmed(h, retry) })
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
			h.host.Overflow()
			ok2xx(t, h.heartbeat(f), "heartbeat after watcher overflow") // drains the watcher queue
		}},
		{"delivered removal of a drain", false, func(t *testing.T, h *harness, f sess, d emptyDrain) {
			h.host.RemoveSlice(d.slice) // the removal is delivered to the daemon's watch
			ok2xx(t, h.heartbeat(f), "heartbeat after the removal")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			d := h.startDrain(f, "D", 1, 0, "none")
			h.stop()
			h.host.UnitExitsUnseen(d.slice, d.unit) // an empty slice; the first inspection still finds it listed
			if tc.missing {
				h.host.RemoveSliceUnseen(d.slice)
			}
			h.restartDown(time.Second)
			epoch := h.epoch()
			before := h.maxEventSeq()

			gate := make(chan struct{})
			resume := sync.OnceFunc(func() { close(gate) })
			defer resume()
			h.host.SetPlan(d.slice, fakehost.JobPlan{InspectGate: gate})
			mark := h.host.Mark()
			startPhaseBRetry(t, h)
			h.host.AwaitCall(t, mark, "GetUnitProperties", d.slice, false)
			tc.disturb(t, h, f, d)
			h.wantLeaseDuringRecovery(d.id, "draining")
			resume()

			advanceRetries(t, h, epoch, 3, "phase B finished or armed a retry after the disturbance of a drain")
			if !phaseBCompleted(h, epoch) {
				t.Fatalf("phase B still open after three retries: drain %s, confirmed absent, keeps its dirty mark", d.id)
			}
			reclaimed := h.awaitPhaseB()
			wantNoReclaimedLeaseEnds(t, reclaimed)
			wantState(t, h.awaitState(f, d.id, "released"), "released", "client_release")
			terminal := one(t, eventsOf(h.eventsSince(before), "lease_released", d.id), "recovered drain")
			wantEventAfterReclaim(t, reclaimed, terminal)
			h.wantCapacityCharge(0, 0, nil)
		})
	}
}

// 0019 rank 2 and 0021 rank 1. Wait for the later cgroup read and check
// whether the earlier drain's release has committed at that exact point.
// INV-14
func TestSteadyStateNeverReleasesSliceRepopulatedDuringLaterRead(t *testing.T) {
	for _, phase := range []string{"first pass after recovery", "periodic pass"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t)
			f, v := h.open("client-a", 600), h.open("client-c", 600)
			a := h.startDrain(f, "A", 1, 0, "exclusive")
			h.clk.Advance(time.Millisecond)
			b := h.startDrain(f, "B", 0, 16, "none")
			next := h.submitOK(v, leaseReq("next", "interactive", 1, 0, "exclusive"))
			nextID := str(t, next, "lease_id")
			wantState(t, next, "queued", "")
			restart := phase == "first pass after recovery"
			if restart {
				h.restartDown(time.Second)
			}
			h.host.UnitExitsUnseen(a.slice, a.unit)
			h.host.UnitExitsUnseen(b.slice, b.unit)
			epoch := h.epoch()
			before := h.maxEventSeq()

			aFile, bFile := fakehost.SlicePath(a.slice)+"/cgroup.events", fakehost.SlicePath(b.slice)+"/cgroup.events"
			gate := h.host.GateLastCgroupReadWhen(map[string]bool{aFile: true, bFile: true}, func() bool {
				done, ok := h.quietDBInt("SELECT reclaim_done_at_ms IS NOT NULL FROM daemon_starts WHERE epoch = ?", epoch)
				return ok && done == 1
			})
			resume := gate.Release
			defer resume()
			if restart {
				startPhaseBRetry(t, h)
			} else {
				h.clk.Advance(10 * time.Second)
			}
			waitCgroupRead(t, gate)

			earlier, later := a, b
			if gate.Hit == aFile {
				earlier, later = b, a
			}
			stateAtRead := h.dbString("SELECT state FROM leases WHERE id = ?", earlier.id)
			switch stateAtRead {
			case "draining":
				h.host.PlaceUnitUnseen(earlier.slice, "again.scope")
			case "released":
				// The earlier slice was empty when its release committed.
				if n := h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", earlier.id); n != 1 {
					t.Errorf("earlier lease has %d receipts at the later slice read, want 1", n)
				}
			default:
				t.Fatalf("earlier lease state at later slice read = %s, want draining or released", stateAtRead)
			}

			resume()
			wantState(t, h.awaitState(f, later.id, "released"), "released", "client_release")
			ok2xx(t, h.heartbeat(f), "writer turn after the later drain releases")
			if restart {
				reclaimed := h.awaitPhaseB()
				wantNoReclaimedLeaseEnds(t, reclaimed)
				terminal := one(t, eventsOf(h.eventsSince(before), "lease_released", later.id), "later drain release")
				wantEventAfterReclaim(t, reclaimed, terminal)
			}
			if stateAtRead == "draining" {
				wantState(t, h.getLease(f, earlier.id), "draining", "client_release")
				if earlier.id == a.id {
					h.wantCapacityCharge(1, 0, a.id)
					wantState(t, h.getLease(v, nextID), "queued", "")
					if n := h.dbInt("SELECT count(*) FROM events WHERE lease_id = ? AND kind = 'lease_granted'", nextID); n != 0 {
						t.Errorf("competing GPU request was granted %d times while the earlier drain was populated", n)
					}
				}
			}
			if earlier.id != a.id || stateAtRead == "released" {
				h.awaitState(v, nextID, "granted")
				if earlier.id == b.id && stateAtRead == "draining" {
					h.wantCapacityCharge(1, 16, nextID)
				}
			}
		})
	}
}

// 0019 rank 3 and 0021 rank 4. The first steady-state pass must visit all
// recovered drains, including the last one holding the GPU.
// INV-14
func TestFirstSteadyStatePassReleasesEveryEmptyDrain(t *testing.T) {
	const drains = 12 // above any per-turn batch the daemon may keep for steady state
	h := newHarness(t)
	f, v := h.open("client-a", 600), h.open("client-c", 600)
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
		h.host.UnitExitsUnseen(d.slice, d.unit)
	}
	h.restartDown(time.Second)
	before := h.maxEventSeq()
	startPhaseBRetry(t, h)
	reclaimed := h.awaitPhaseB()

	// The clock stays fixed after reclaim. The first steady-state pass must end every drain.
	eventually(t, fmt.Sprintf("all %d empty drains released without the 10 s periodic reinspection", drains), func() bool {
		return h.dbInt("SELECT count(*) FROM leases WHERE state = 'released'") == drains
	})
	wantNoReclaimedLeaseEnds(t, reclaimed)
	for _, d := range all {
		wantState(t, h.getLease(f, d.id), "released", "client_release")
		wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(h.eventsSince(before), "lease_released", d.id), "recovered drain"))
	}
	h.awaitState(v, nextID, "granted")
	h.wantCapacityCharge(1, 0, nextID)
}

// kernelMismatchSetup grants L, then leaves the kernel's limit files of its slice at systemd's defaults while
// D-Bus still reports the configured limits, and restarts with D-Bus down.
func kernelMismatchSetup(t *testing.T) (h *harness, id, slice string, epoch int64, before int64) {
	h = newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
	id, slice = str(t, l, "lease_id"), str(t, l, "grant", "slice")
	h.stop()
	h.host.SkewKernelLimits(slice, fakehost.Unit{CPUWeight: 100, MemoryHigh: fakehost.Unset, MemoryMax: fakehost.Unset})
	h.restartDown(time.Second)
	return h, id, slice, h.epoch(), h.maxEventSeq()
}

// 0019, kernel-limit mismatch. systemd reports the configured limits, the kernel files differ. The writer's
// mismatch goes through the same SetUnitProperties correction as a D-Bus mismatch, once.
func TestPhaseBCorrectsKernelLimitMismatchOnce(t *testing.T) {
	h, id, slice, epoch, before := kernelMismatchSetup(t)
	mark := h.host.Mark()
	startPhaseBRetry(t, h)
	advanceRetries(t, h, epoch, 3, "phase B finished or armed a retry after the kernel-limit mismatch")
	if !phaseBCompleted(h, epoch) {
		t.Fatalf("phase B never finished: %d SetUnitProperties calls for %s, want the writer's mismatch to reach the correction path",
			len(h.host.CallsSince(mark, "SetUnitProperties", slice)), slice)
	}
	h.awaitPhaseB()
	calls := h.host.CallsSince(mark, "SetUnitProperties", slice)
	if len(calls) != 1 {
		t.Fatalf("%d SetUnitProperties calls for %s, want exactly one correction", len(calls), slice)
	}
	if w := calls[0].Props["CPUWeight"]; w != uint64(200) {
		t.Errorf("correction CPUWeight = %v, want 200", w)
	}
	wantReplacementLimits(t, h, slice)
	if w := h.host.CgroupFile(slice, "cpu.weight"); w != "200" {
		t.Errorf("kernel cpu.weight = %s after the correction, want 200", w)
	}
	if n := len(eventsOf(h.eventsSince(before), "enforcement_error", "")); n != 0 {
		t.Errorf("%d enforcement_error for a mismatch the correction fixed, want none", n)
	}
	if !h.verifiedInThisStart(id) {
		t.Error("lease is not verified in this start after the correction")
	}
}

// Rule 7 (0018 finding on exact slice placement). A caller in the lease slice itself is not under it: the
// confirm needs a descendant (root/rel/ prefix).
func TestConfirmRejectsTheExactSlicePath(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	h.host.PlaceUnit(slice, "client-a-run.service") // the slice is populated, by a child

	h.host.SetCaller(sliceCgroup(slice)) // the slice's own path
	before := h.maxEventSeq()
	r := h.confirm(id)
	if r.status != http.StatusForbidden || r.obj["code"] != "not_placed" || r.obj["lease_id"] != id || r.obj["lease_state"] != "granted" {
		t.Fatalf("confirm from the slice path itself: %v, want 403 not_placed with lease_id and lease_state granted", r)
	}
	confirmDenied(t, h.eventsSince(before), id, "not_placed", "granted")
	if lv := h.getLease(f, id); has(lv, "confirmed_at") {
		t.Fatalf("a not_placed confirm changed L: %s", dump(lv))
	}

	h.host.SetCaller(sliceCgroup(slice) + "/client-a-run.service")
	ok2xx(t, h.confirm(id), "confirm from a descendant of the slice")
}
