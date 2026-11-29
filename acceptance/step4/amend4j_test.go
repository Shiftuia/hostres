package acceptance_test

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

// The cancellation changes the lease owner while the failed preparation's
// detached StopUnit is in flight. That operation still owns its cleanup hold.
func TestCancelDuringDetachedStopReleasesHold(t *testing.T) {
	h := newHarness(t)
	v, g := h.open("client-c", 600), h.open("client-b", 600)
	stop := make(chan struct{})
	resume := sync.OnceFunc(func() { close(stop) })
	defer resume()
	h.host.setFailSet(true)
	h.host.queuePlan(jobPlan{wrongProps: true, stopGate: stop})
	mark := h.host.mark()
	l := h.submitOK(v, leaseReq("L", "work", 4, 1024, "exclusive"))
	wantState(t, l, "queued", "")
	id := str(t, l, "lease_id")
	slice := leaseSlice("work", id)
	h.host.awaitCall(t, mark, "StopUnit", slice, false)
	ok2xx(t, h.release(v, id, "abandoned"), "cancel during detached stop")
	wantState(t, h.getLease(v, id), "cancelled", "client_cancel")
	h.wantCapacityCharge(4, 1024, id)
	next := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
	wantState(t, next, "queued", "")
	h.host.setFailSet(false)
	resume()
	h.host.awaitStopped(t, mark, slice)
	nextID := str(t, next, "lease_id")
	h.awaitState(g, nextID, "granted")
	h.wantCapacityCharge(1, 0, nextID)
	if n := h.dbInt("SELECT count(*) FROM slice_preparations WHERE unit = ?", slice); n != 0 {
		t.Fatalf("absent slice still has %d durable preparations", n)
	}
}

func TestExpiryReportedDuringRecoverySurvivesAnotherRestart(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 10)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "exclusive"))
	id := str(t, l, "lease_id")
	g := h.open("client-b", 600)
	waiter := h.submitOK(g, leaseReq("Q", "prod", 1, 0, "exclusive", "wait_timeout_s", 5))
	wantState(t, waiter, "queued", "")
	before := h.maxEventSeq()
	h.restartDown(time.Second)
	h.clk.Advance(11 * time.Second)
	wantElapsed := func() {
		t.Helper()
		r := h.heartbeat(f)
		wantErr(t, r, "session_ended")
		if r.status != http.StatusGone || r.obj["session_end_reason"] != "ttl_elapsed" {
			t.Fatalf("elapsed session heartbeat = %v, want 410 ttl_elapsed", r)
		}
	}
	wantElapsed()
	if h.dbInt("SELECT count(*) FROM pragma_table_info('sessions') WHERE name = 'pending_end_reason'") == 0 {
		t.Error("sessions.pending_end_reason is missing after 410 ttl_elapsed")
	} else if reason := h.dbString("SELECT coalesce(pending_end_reason, '') FROM sessions WHERE id = ?", f.id); reason != "ttl_elapsed" {
		t.Errorf("durable pending_end_reason after 410 = %q, want ttl_elapsed", reason)
	}
	wantState(t, h.getLease(g, str(t, waiter, "lease_id")), "timed_out", "wait_timeout")
	h.wantLeaseDuringRecovery(id, "granted")
	h.restartDown(time.Second)
	wantElapsed()
	h.wantLeaseDuringRecovery(id, "granted")
	reclaimed := h.restoreDBus()
	wantState(t, h.awaitState(f, id, "expired"), "expired", "session_expired")
	wantElapsed()
	evs := h.eventsSince(before)
	wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(evs, "session_expired", ""), "session expiry"))
	wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(evs, "lease_expired", id), "lease expiry"))
}

// INV-16
func TestTerminalWarningSurvivesUnreadablePSI(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, leaseReq("L", "work", 1, 1024, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	requireThrottleReceiptInSameCommit(t, h)
	h.host.growMemEventsUnseen(slice, 1, 0, 0, int64(1024*mib))
	h.host.setUnreadable(slice, "cpu.pressure")
	for range 2 {
		r := h.release(f, id, "success")
		ok2xx(t, r, "release with unreadable PSI")
		wantState(t, r.obj, "released", "client_release")
		resetUsage(t, r.obj["usage"])
	}
	checkTerminalEvent(t, h, f, id, "lease_released", "granted")
	evs := h.allEvents()
	warning := one(t, eventsOf(evs, "lease_mem_throttled", id), "throttle warning")
	terminal := one(t, eventsOf(evs, "lease_released", id), "release")
	if warning["severity"] != "warning" || num(t, warning, "payload", "mem_high_events") != 1 ||
		num(t, warning, "seq") >= num(t, terminal, "seq") {
		t.Fatalf("want high=1 warning before release, got %s", dump(warning))
	}
	if got := num(t, h.metrics(), "alerts", "lease_mem_throttled"); got != 1 {
		t.Fatalf("throttle alert count = %d, want 1", got)
	}
}

// A host can populate the same inode or replace the directory altogether
// between the first empty check and the receipt. Neither requires a writer mutation.
func TestTerminalPopulationRecheckedBeforeFreeingGPU(t *testing.T) {
	for _, op := range []string{"release", "close", "expiry", "drain"} {
		for _, replace := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replace=%t", op, replace), func(t *testing.T) {
				h := newHarness(t)
				ttl := 600
				if op == "expiry" {
					ttl = 10
				}
				f, g := h.open("client-a", ttl), h.open("client-b", 600)
				l := h.acquire(f, leaseReq("L", "work", 2, 0, "exclusive"))
				id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
				next := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
				nextID := str(t, next, "lease_id")
				wantState(t, next, "queued", "")
				if op == "drain" {
					h.placeIn(l, "old.scope")
					wantState(t, h.release(f, id, "success").obj, "draining", "client_release")
				}
				gate := h.host.gateCgroupRead(slicePath(slice) + "/cpu.stat")
				resume := sync.OnceFunc(func() { close(gate.resume) })
				defer resume()
				done := make(chan reply, 1)
				reason, end, event := "client_release", "released", "lease_released"
				switch op {
				case "release":
					go func() { done <- h.release(f, id, "success") }()
				case "close":
					reason = "session_closed"
					go func() { done <- h.closeSession(f, "success") }()
				case "expiry":
					reason, end, event = "session_expired", "expired", "lease_expired"
					h.clk.Advance(11 * time.Second)
				case "drain":
					h.host.unitExits(slice, "old.scope")
				}
				waitCgroupRead(t, gate)
				if replace {
					h.host.removeSliceUnseen(slice)
				}
				h.host.placeUnitUnseen(slice, "new.scope")
				resume()
				if op == "release" || op == "close" {
					ok2xx(t, recv(t, done, op), op)
				}
				wantState(t, h.getLease(f, id), "draining", reason)
				wantState(t, h.getLease(g, nextID), "queued", "")
				h.wantCapacityCharge(2, 0, id)
				if n := h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", id); n != 0 {
					t.Fatalf("found %d final receipts for a populated slice", n)
				}

				h.host.unitExits(slice, "new.scope")
				if replace {
					h.host.hintCgroupEvents(slice)
				}
				wantState(t, h.awaitState(f, id, end), end, reason)
				v := checkTerminalEvent(t, h, f, id, event, "draining")
				if replace {
					resetUsage(t, v["usage"])
				}
				h.awaitState(g, nextID, "granted")
			})
		}
	}
}

// Stop the pinned peer's placement sample after it captured the old path.
// A live pin does not keep that peer inside the slice when the host replaces it.
func TestPinnedPlacementCannotCrossReverification(t *testing.T) {
	for _, replay := range []bool{false, true} {
		t.Run(fmt.Sprintf("replay=%t", replay), func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			l := h.acquire(f, leaseReq("L", "work", 2, 0, "none"))
			id := str(t, l, "lease_id")
			slice := h.placeIn(l, "payload.scope")
			if replay {
				ok2xx(t, h.confirm(id), "first confirm")
			}
			confirmed := h.getLease(f, id)["confirmed_at"]
			epoch := h.epoch()
			inode := h.dbInt("SELECT cgroup_ino FROM leases WHERE id = ?", id)
			reverified := func() bool {
				return h.dbInt("SELECT count(*) FROM leases WHERE id = ? AND verified_epoch = ? AND cgroup_ino != ?", id, epoch, inode) == 1
			}
			gate := &cgroupReadGate{path: fmt.Sprintf("%d/cgroup", selfPID), entered: make(chan struct{}), resume: make(chan struct{})}
			resume := sync.OnceFunc(func() { close(gate.resume) })
			defer resume()
			h.host.mu.Lock()
			h.host.placementGate = gate
			h.host.mu.Unlock()
			done := make(chan reply, 1)
			go func() { done <- h.confirm(id) }()
			waitCgroupRead(t, gate)
			h.host.setCaller(appSlice)
			h.host.removeSlice(slice)

			changed := false
			if !gate.pinned {
				t.Error("placement read without a pinned peer")
			}
			if !gate.writer {
				t.Error("placement sampled outside the writer turn")
				eventually(t, livenessLimit, "replacement verified while the old placement is in flight", reverified)
				changed = true
			}
			resume()
			r := recv(t, done, "confirm during slice replacement")
			if r.status == http.StatusOK {
				if changed {
					t.Error("confirm accepted the old placement after verifying the replacement")
				}
			} else if r.code() != "daemon_recovering" && r.code() != "not_placed" {
				t.Fatalf("confirm during replacement = %v", r)
			}
			eventually(t, callTimeout, "verification of the replacement inode", reverified)
			wantErr(t, h.confirm(id), "not_placed")
			if (changed || r.status != http.StatusOK || replay) && h.getLease(f, id)["confirmed_at"] != confirmed {
				t.Error("confirm changed the previously recorded placement timestamp")
			}
		})
	}
}

// The first lease's inspection goes stale while recovery is inspecting the
// second. Its replacement needs fresh D-Bus properties before reclaim_done.
func TestPhaseBWaitsForDirtySliceVerification(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 0, "none"))
	m := h.acquire(f, leaseReq("M", "work", 1, 0, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	other := str(t, m, "grant", "slice")
	h.restartDown(time.Second)
	epoch := h.epoch()
	next := h.submitOK(f, leaseReq("next", "work", 1, 0, "none"))
	nextID := str(t, next, "lease_id")
	wantState(t, next, "queued", "")
	mark := h.host.mark()
	holdOther, holdReplacement := make(chan struct{}), make(chan struct{})
	resumeOther := sync.OnceFunc(func() { close(holdOther) })
	resumeReplacement := sync.OnceFunc(func() { close(holdReplacement) })
	defer resumeOther()
	defer resumeReplacement()
	h.host.setPlan(other, jobPlan{inspectGate: holdOther})
	h.clk.awaitTimer(t, 0, "", h.clk.Boot()+5*time.Second, "phase B retry")
	h.host.setDown(false)
	h.clk.Advance(5 * time.Second)
	h.host.awaitCall(t, mark, "GetUnitProperties", other, false)
	mark = h.host.mark()
	h.host.setPlan(slice, jobPlan{inspectGate: holdReplacement})
	h.host.removeSlice(slice)
	h.host.createSlice(slice, 100, unset, unset) // L needs CPUWeight 200
	ok2xx(t, h.heartbeat(f), "heartbeat during recovery inspection")
	retryMark := h.clk.mark()
	resumeOther()
	eventually(t, callTimeout, "inspection of the replacement", func() bool {
		if len(h.host.callsSince(mark, "GetUnitProperties", slice)) != 0 {
			return true
		}
		h.clk.mu.Lock()
		defer h.clk.mu.Unlock()
		for timer := range h.clk.timers {
			if timer.armed > retryMark && timer.deadline == h.clk.boot+5*time.Second {
				h.clk.advanceLocked(5 * time.Second)
				break
			}
		}
		return false
	})
	if n := h.dbInt("SELECT count(*) FROM events WHERE epoch = ? AND kind = 'reclaim_done'", epoch); n != 0 {
		t.Error("reclaim_done committed before inspecting the replacement")
	}
	if h.health()["recovering"] != true {
		t.Error("recovery gate opened with a replacement inspection outstanding")
	}
	if len(h.host.callsSince(mark, "StartTransientUnit", leaseSlice("work", nextID))) != 0 {
		t.Error("admission started before the replacement inspection completed")
	}
	resumeReplacement()
	reclaimed := h.awaitPhaseB()
	h.awaitVerified(id)
	h.awaitState(f, nextID, "granted")
	if props, ok := h.host.unitProps(slice); !ok || props.cpuWeight != 200 {
		t.Errorf("replacement properties after reclaim = %+v, present %t, want CPUWeight 200", props, ok)
	}
	if n := num(t, reclaimed, "payload", "slices_kept"); n != 2 {
		t.Errorf("slices_kept = %d, want both verified leases counted exactly once", n)
	}
}

// StopUnit already removed the old directory. By the time its successful job
// arrives, a populated replacement needs the GPU charge.
func TestLateStopJobKeepsReplacementCharged(t *testing.T) {
	h := newHarness(t)
	v, g := h.open("client-c", 600), h.open("client-b", 600)
	job := make(chan struct{})
	resume := sync.OnceFunc(func() { close(job) })
	defer resume()
	h.host.setFailSet(true)
	h.host.queuePlan(jobPlan{wrongProps: true, stopJobGate: job})
	mark := h.host.mark()
	l := h.submitOK(v, leaseReq("L", "work", 4, 1024, "exclusive", "wait_timeout_s", 0))
	wantState(t, l, "timed_out", "wait_timeout")
	id := str(t, l, "lease_id")
	slice := leaseSlice("work", id)
	h.host.awaitStopped(t, mark, slice)
	before := h.maxEventSeq()
	h.host.placeUnitUnseen(slice, "stray.scope")
	next := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
	wantState(t, next, "queued", "")
	resume()
	// Either disposition has an observable event. A wrong grant fails promptly.
	e := h.waitEvent(before, "disposition of the late stop job", func(e map[string]any) bool {
		return (e["kind"] == "orphan_slice" && get(e, "payload", "unit") == slice) ||
			(e["kind"] == "lease_granted" && e["lease_id"] == next["lease_id"])
	})
	if e["kind"] != "orphan_slice" {
		t.Fatalf("replacement is populated, competing GPU granted: %s", dump(e))
	}
	h.wantCapacityCharge(4, 1024, id)
	h.restart(time.Second)
	h.wantCapacityCharge(4, 1024, id)
	wantState(t, h.getLease(g, str(t, next, "lease_id")), "queued", "")
}

// Make each inspection produce a durable disposition. A single giant turn
// would still have zero committed warnings when it reads the final lease.
// The probe uses an independent SQLite reader and never needs a writer command.
func TestLargeInspectionsCommitAcrossTurns(t *testing.T) {
	const leases = 50 // 50 non-terminal leases
	for _, phase := range []string{"periodic", "recovery"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			var units []string
			paths := make(map[string]bool)
			for i := range leases {
				l := h.acquire(f, leaseReq(fmt.Sprint(i), "work", 0, 16, "none"))
				slice := str(t, l, "grant", "slice")
				units = append(units, slice)
				paths[slicePath(slice)+"/memory.events"] = true
			}
			if phase == "recovery" {
				h.restartDown(time.Second)
			}
			for _, slice := range units {
				h.host.growMemEventsUnseen(slice, 1, 0, 0, int64(16*mib))
			}
			gate := h.host.gateLastCgroupRead(paths)
			resume := sync.OnceFunc(func() { close(gate.resume) })
			defer resume()
			if phase == "recovery" {
				h.clk.awaitTimer(t, 0, "", h.clk.Boot()+5*time.Second, "phase B retry")
				h.host.setDown(false)
				h.clk.Advance(5 * time.Second)
			} else {
				h.clk.Advance(10 * time.Second)
			}
			waitCgroupRead(t, gate)
			const warnings = "SELECT count(*) FROM events WHERE kind = 'lease_mem_throttled'"
			if n := h.dbInt(warnings); n == 0 {
				t.Errorf("inspected all %d leases without committing a prior batch", leases)
			}
			if phase == "recovery" && h.dbInt("SELECT reclaim_done_at_ms IS NOT NULL FROM daemon_starts ORDER BY epoch DESC LIMIT 1") != 0 {
				t.Error("recovery completed before inspecting the final batch")
			}
			resume()
			if phase == "recovery" {
				reclaimed := h.awaitPhaseB()
				if n := num(t, reclaimed, "payload", "slices_kept"); n != leases {
					t.Errorf("slices_kept = %d, want %d", n, leases)
				}
			}
			eventually(t, callTimeout, "warning for every inspected lease", func() bool {
				return h.dbInt(warnings) == leases
			})
		})
	}
}

// Retention permits a legacy table during migration. After retention there is
// neither a lease nor an outstanding operation to own a per-slice fence.
func TestRetiredSliceDoesNotKeepGenerationHistory(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	mark := h.host.mark()
	ok2xx(t, h.release(f, id, "success"), "release retired lease")
	h.host.awaitStopped(t, mark, slice)
	ok2xx(t, h.closeSession(f, "success"), "close retired session")
	h.clk.Advance(181 * 24 * time.Hour)
	wantErr(t, h.lookup(f, "L"), "unknown_session")
	if n := h.dbInt("SELECT count(*) FROM leases WHERE id = ?", id); n != 0 {
		t.Fatalf("retention left %d lease rows", n)
	}
	if h.dbInt("SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'slice_generations'") != 0 &&
		h.dbInt("SELECT count(*) FROM slice_generations WHERE unit = ?", slice) != 0 {
		t.Fatal("retention deleted the lease but kept its slice generation")
	}
}

// The terminal path must take the counter sample in its own writer turn.
func TestFinalUsageReadBelongsToWriter(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	read := h.host.gateCgroupRead(slicePath(slice) + "/cpu.stat")
	resume := sync.OnceFunc(func() { close(read.resume) })
	defer resume()
	released := make(chan reply, 1)
	go func() { released <- h.release(f, id, "success") }()
	waitCgroupRead(t, read)
	if !read.writer {
		t.Error("final usage sampled outside the writer turn")
	}
	resume()
	wantState(t, recv(t, released, "release").obj, "released", "client_release")
}
