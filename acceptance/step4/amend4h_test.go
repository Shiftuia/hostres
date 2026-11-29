package acceptance_test

// Regression scenarios for review 0014 and docs/archive/plan/f2-04h-fix.md, Part 1.

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
)

// beginRecoveryOperation gives a request a chance to answer while D-Bus is down.
// The state and event assertions in the callers also check when the operation commits.
func beginRecoveryOperation(t *testing.T, what string, operation func() reply) func() reply {
	t.Helper()
	done := make(chan reply, 1)
	go func() {
		defer close(done)
		done <- operation()
	}()

	select {
	case r := <-done:
		t.Fatalf("%s answered before phase B committed: %v", what, r)
	case <-time.After(100 * time.Millisecond):
		// Give an immediate reply a chance to arrive while the recovery gate is held.
	}

	return func() reply {
		t.Helper()
		r := recv(t, done, what)
		if r.status != http.StatusOK {
			t.Fatalf("%s: original request returned %v, want 200 after phase B", what, r)
		}
		return r
	}
}

func (h *harness) restoreDBus() map[string]any {
	h.t.Helper()
	now := h.clk.Boot()
	// Client retries may have advanced the clock since the daemon armed its retry.
	h.clk.awaitTimerIn(h.t, 0, "", now, now+5*time.Second, "phase B retry with D-Bus down")
	h.host.setDown(false)
	h.clk.Advance(5 * time.Second)
	return h.awaitPhaseB()
}

func (h *harness) wantLeaseDuringRecovery(id, state string) {
	h.t.Helper()
	if got := h.dbString("SELECT state FROM leases WHERE id = ?", id); got != state {
		h.t.Errorf("lease state before phase B = %q, want %q", got, state)
	}
	if n := h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", id); n != 0 {
		h.t.Errorf("usage receipts before phase B = %d, want 0", n)
	}
}

func wantEventAfterReclaim(t *testing.T, reclaimed, event map[string]any) {
	t.Helper()
	if num(t, event, "seq") <= num(t, reclaimed, "seq") {
		t.Errorf("%v at seq %v, want it after reclaim_done at seq %v", event["kind"], event["seq"], reclaimed["seq"])
	}
}

// Review 0014 major 1: the only memory.high sample appears while the daemon is down.
func TestRecoveryReleasePreservesThrottleWarning(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	before := h.maxEventSeq()
	h.stop()
	h.host.growMemEventsUnseen(slice, 1, 0, 0, int64(1024*mib))
	h.restartDown(time.Second)

	finish := beginRecoveryOperation(t, "release", func() reply { return h.release(f, id, "success") })
	h.wantLeaseDuringRecovery(id, "granted")
	reclaimed := h.restoreDBus()
	r := finish()
	ok2xx(t, r, "release after recovery")
	wantState(t, r.obj, "released", "client_release")
	if n := num(t, r.obj, "usage", "mem_high_events"); n != 1 {
		t.Errorf("release receipt high counter = %d, want 1", n)
	}
	events := h.eventsSince(before)
	terminal := one(t, eventsOf(events, "lease_released", id), "release event")
	wantEventAfterReclaim(t, reclaimed, terminal)
	metrics := h.metrics()
	if !has(metrics, "alerts", "lease_mem_throttled") || num(t, metrics, "alerts", "lease_mem_throttled") != 1 {
		t.Errorf("alerts.lease_mem_throttled = %v, want 1", get(metrics, "alerts", "lease_mem_throttled"))
	}
	warning := one(t, eventsOf(events, "lease_mem_throttled", id), "throttle warning")
	if warning["severity"] != "warning" || num(t, warning, "payload", "mem_high_events") != 1 ||
		num(t, warning, "seq") >= num(t, terminal, "seq") {
		t.Fatalf("want warning with high=1 before the release event, got %s", dump(warning))
	}
}

// Review 0014 major 2: a same-name replacement retains only its own counters.
func TestRecoveryRevokeDiscardsReplacementCounters(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 0, "exclusive"))
	id := str(t, l, "lease_id")
	slice := h.placeIn(l, "old.scope")
	h.host.setUsage(slice, usage{cpuUsec: 900, peak: 8192})
	ok2xx(t, h.release(f, id, "success"), "start draining")
	wantState(t, h.getLease(f, id), "draining", "client_release")

	h.stop()
	h.host.removeSlice(slice)
	// Keep the replacement populated so phase B verifies it and leaves the lease draining.
	h.host.placeUnit(slice, "replacement.scope")
	h.host.setUsage(slice, usage{cpuUsec: 51, peak: 1024})
	h.restartDown(time.Second)

	finish := beginRecoveryOperation(t, "revoke", func() reply { return h.revoke(id) })
	h.wantLeaseDuringRecovery(id, "draining")
	reclaimed := h.restoreDBus()
	r := finish()
	ok2xx(t, r, "revoke after recovery")
	wantState(t, r.obj, "revoked", "operator_revoke")
	v := checkTerminalEvent(t, h, f, id, "lease_revoked", "draining")
	wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(h.allEvents(), "lease_revoked", id), "revoke event"))
	resetUsage(t, v["usage"])
	if !jsonEqual(r.obj["usage"], v["usage"]) {
		t.Fatalf("revoke reply usage = %s, want %s from the lease view", dump(r.obj["usage"]), dump(v["usage"]))
	}
}

func TestPhaseADeadPeerReceiptHonorsCountersLost(t *testing.T) {
	h := newHarness(t)
	h.stop()
	h.openStore()
	epoch := h.dbInt("SELECT max(epoch) FROM daemon_starts")
	const pid, ticks = 3301, 777
	p := insertPeerSession(t, h, epoch, "0193a5c0-0000-7000-8000-000000003301", pid, ticks)
	h.host.setPid(pid, ticks)
	h.start()

	l := h.acquire(p, leaseReq("L", "work", 1, 0, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	h.host.setUsage(slice, usage{cpuUsec: 900, peak: 8192})
	mark := h.host.mark()
	h.host.removeSlice(slice)
	h.host.awaitCall(t, mark, "StartTransientUnit", slice, true)
	h.awaitVerified(id)
	if n := h.dbInt("SELECT counters_lost FROM leases WHERE id = ?", id); n != 1 {
		t.Fatalf("fixture did not persist counters_lost after recreation, got %d", n)
	}
	h.host.setUsage(slice, usage{cpuUsec: 51, peak: 1024})
	h.stop()
	h.host.exitProcess(pid)
	h.restartDown(time.Second)
	h.wantLeaseDuringRecovery(id, "granted")
	if n := h.dbInt("SELECT count(*) FROM pragma_table_info('sessions') WHERE name = 'pending_end_reason'"); n == 0 {
		t.Error("dead-peer recovery has no durable pending_end_reason")
	} else if reason := h.dbString("SELECT coalesce(pending_end_reason, '') FROM sessions WHERE id = ?", p.id); reason != "peer_exited" {
		t.Errorf("phase A pending_end_reason = %q, want peer_exited", reason)
	}
	reclaimed := h.restoreDBus()
	h.awaitState(p, id, "expired")
	wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(h.allEvents(), "lease_expired", id), "dead-peer lease expiry"))

	v := checkTerminalEvent(t, h, p, id, "lease_expired", "granted")
	wantState(t, v, "expired", "session_expired")
	resetUsage(t, v["usage"])
}

func TestRecoveryGatesSessionCloseAndTTL(t *testing.T) {
	for _, op := range []struct {
		name, state, reason, event string
	}{
		{"session close", "released", "session_closed", "lease_released"},
		{"TTL expiry", "expired", "session_expired", "lease_expired"},
	} {
		t.Run(op.name, func(t *testing.T) {
			h := newHarness(t)
			const ttl = 10
			f := h.open("faro", ttl)
			l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
			id := str(t, l, "lease_id")
			h.restartDown(time.Second)
			var finish func() reply
			if op.name == "session close" {
				finish = beginRecoveryOperation(t, op.name, func() reply { return h.closeSession(f, "success") })
			} else {
				h.clk.awaitTimer(t, 0, "", h.clk.Boot()+5*time.Second, "initial D-Bus retry")
				h.clk.Advance(ttl * time.Second)
				h.status()
			}
			h.wantLeaseDuringRecovery(id, "granted")
			if state := h.dbString("SELECT state FROM sessions WHERE id = ?", f.id); state != "active" {
				t.Errorf("session state before phase B = %q, want active", state)
			}
			reclaimed := h.restoreDBus()
			if finish != nil {
				ok2xx(t, finish(), op.name)
			}
			wantState(t, h.awaitState(f, id, op.state), op.state, op.reason)
			terminal := one(t, eventsOf(h.allEvents(), op.event, id), op.event)
			wantEventAfterReclaim(t, reclaimed, terminal)
		})
	}
}

func waitCgroupRead(t *testing.T, gate *cgroupReadGate) {
	t.Helper()
	select {
	case <-gate.entered:
	case <-time.After(livenessLimit):
		t.Fatal("the daemon did not read the gated cgroup file")
	}
}

// Cancel after systemd created the slice, while its property inspection is outstanding.
func cancelPreparingLease(t *testing.T, h *harness, v sess, memMiB int) (id, slice string, submitted <-chan reply, resume func()) {
	t.Helper()
	inspection := make(chan struct{})
	resume = sync.OnceFunc(func() { close(inspection) })
	t.Cleanup(resume)
	h.host.queuePlan(jobPlan{inspectGate: inspection})
	mark := h.host.mark()
	sub := h.submitAsync(v, leaseReq("L", "work", 4, memMiB, "exclusive"))
	id, call := h.startedPrep(mark, v, "L", "work")
	h.host.awaitCall(t, call.seq, "GetUnitProperties", call.unit, false)
	h.wantCapacityCharge(4, int64(memMiB), id)
	r := h.release(v, id, "abandoned")
	ok2xx(t, r, "cancel preparing lease")
	wantState(t, h.getLease(v, id), "cancelled", "client_cancel")
	return id, call.unit, sub, resume
}

// Review 0014 exotic blocker: a cancelled preparation retains ownership across detached
// cleanup. The row either survives until the empty slice is stopped or becomes an orphan.
func TestAbortedPreparationKeepsDurableOwnership(t *testing.T) {
	t.Run("populated cleanup blocks slots restart", func(t *testing.T) {
		h := newHarness(t)
		v, g := h.open("variants", 600), h.open("video-studio", 600)
		id, slice, sub, resumePrep := cancelPreparingLease(t, h, v, 0)
		h.host.placeUnitUnseen(slice, "stray.scope")
		mark, before := h.host.mark(), h.maxEventSeq()
		retained := h.dbInt("SELECT count(*) FROM slice_preparations WHERE unit = ? AND lease_id = ?", slice, id) == 1
		if !retained {
			t.Error("preparation ownership disappeared before detached cleanup verified the slice")
		}
		resumePrep()
		wantState(t, recv(t, sub, "submit cancelled preparation").obj, "cancelled", "client_cancel")
		if retained {
			h.waitEvent(before, "charged orphan after detached cleanup", func(e map[string]any) bool {
				return e["kind"] == "orphan_slice" && get(e, "payload", "unit") == slice
			})
			if n := h.dbInt(`SELECT count(*) FROM orphan_slices
				WHERE unit = ? AND lease_id = ? AND populated = 1 AND charged = 1
				AND NOT EXISTS (SELECT 1 FROM slice_preparations WHERE unit = ?)`, slice, id, slice); n != 1 {
				t.Error("detached cleanup did not replace the preparation with a durable charged orphan")
			}
		}
		if n := len(h.host.callsSince(mark, "StopUnit", slice)); n != 0 {
			t.Errorf("StopUnit called %d times for populated slice", n)
		}

		h.stop()
		h.openStore()
		starts := h.dbInt("SELECT count(*) FROM daemon_starts")
		h.cfg.Mode = contractv1.ModeSlots
		if err := h.tryStart(); err == nil {
			next := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
			t.Fatalf("slots start accepted with populated slice %s, next GPU request is %v", slice, next["state"])
		}
		if n := h.dbInt("SELECT count(*) FROM daemon_starts"); n != starts {
			t.Fatalf("refused slots switch recorded a daemon start: count %d, want %d", n, starts)
		}
	})

	t.Run("empty cleanup retains ownership through stop", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("variants", 600)
		id, slice, sub, resumePrep := cancelPreparingLease(t, h, v, 0)
		stopGate := make(chan struct{})
		resumeStop := sync.OnceFunc(func() { close(stopGate) })
		defer resumeStop()
		h.host.setPlan(slice, jobPlan{stopGate: stopGate})
		mark := h.host.mark()
		resumePrep()
		h.host.awaitCall(t, mark, "StopUnit", slice, false)
		if n := h.dbInt("SELECT count(*) FROM slice_preparations WHERE unit = ? AND lease_id = ?", slice, id); n != 1 {
			t.Errorf("preparation ownership during StopUnit = %d, want 1 until stop completes", n)
		}
		resumeStop()
		h.host.awaitStopped(t, mark, slice)
		wantState(t, recv(t, sub, "submit cancelled preparation").obj, "cancelled", "client_cancel")
		eventually(t, livenessLimit, "preparation ownership cleared after stop", func() bool {
			return h.dbInt("SELECT count(*) FROM slice_preparations WHERE unit = ?", slice) == 0
		})
		if n := h.dbInt("SELECT count(*) FROM orphan_slices WHERE unit = ?", slice); n != 0 {
			t.Fatalf("orphan ownership after successful cleanup = %d, want 0", n)
		}
	})
}

func (h *harness) wantCapacityCharge(cpu, mem int64, holder any) {
	h.t.Helper()
	status, metrics := h.status(), h.metrics()
	for _, view := range []struct {
		name     string
		obj      map[string]any
		cpu, mem []string
	}{
		{"/status", status, []string{"capacity", "cpu", "charged_tokens"}, []string{"capacity", "mem", "charged_mib"}},
		{"/metrics", metrics, []string{"capacity", "cpu_charged_tokens"}, []string{"capacity", "mem_charged_mib"}},
	} {
		if c, m := num(h.t, view.obj, view.cpu...), num(h.t, view.obj, view.mem...); c != cpu || m != mem {
			h.t.Errorf("%s charges CPU=%d, memory=%d MiB, want %d and %d MiB", view.name, c, m, cpu, mem)
		}
	}
	if id := get(status, "capacity", "gpu", "holder_lease_id"); id != holder {
		h.t.Errorf("/status GPU holder = %v, want %v", id, holder)
	}
	if held := get(metrics, "capacity", "gpu_held"); held != (holder != nil) {
		h.t.Errorf("/metrics gpu_held = %v, want %t", held, holder != nil)
	}
}

func TestChargeViewsIncludePersistedPreparationDuringRecovery(t *testing.T) {
	h := newHarness(t)
	v := h.open("variants", 600)
	h.host.setFailSet(true)
	stopGate := make(chan struct{})
	resumeStop := sync.OnceFunc(func() { close(stopGate) })
	defer resumeStop()
	h.host.queuePlan(jobPlan{wrongProps: true, stopGate: stopGate})
	mark := h.host.mark()
	r := h.submit(v, leaseReq("L", "work", 4, 1024, "exclusive", "wait_timeout_s", 0))
	ok2xx(t, r, "submit")
	wantState(t, r.obj, "timed_out", "wait_timeout")
	id := str(t, r.obj, "lease_id")
	slice := leaseSlice("work", id)
	h.host.awaitCall(t, mark, "StopUnit", slice, false)
	h.restartDown(time.Second)

	h.wantCapacityCharge(4, 1024, id)
	resumeStop()
	h.restoreDBus()
	eventually(t, callTimeout, "first steady-state pass clears the recovered preparation", func() bool {
		return h.dbInt("SELECT count(*) FROM slice_preparations WHERE unit = ?", slice) == 0 && h.chargedTokens() == 0
	})
	h.wantCapacityCharge(0, 0, nil)
}

func TestChargeViewsIncludeRecoveredGPUOrphan(t *testing.T) {
	h := newHarness(t)
	v, g := h.open("variants", 600), h.open("video-studio", 600)
	slice := h.makeGPUOrphan(v)
	id := h.leaseIDOf(v, "L")
	h.restart(time.Second)
	next := h.submitOK(g, leaseReq("next", "prod", 1, 512, "exclusive"))
	wantState(t, next, "queued", "")
	wantReason(t, primary(t, next), "gpu_held", "gpu", 1, id)
	h.wantCapacityCharge(4, 0, id)

	h.host.unitExits(slice, "stray.scope")
	h.restart(time.Second)
	nextID := str(t, next, "lease_id")
	h.awaitState(g, nextID, "granted")
	h.wantCapacityCharge(1, 512, nextID)
}

func TestPreparationRetryDeadlineSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	v := h.open("variants", 600)
	h.host.queuePlan(jobPlan{noUnit: true})
	mark := h.host.mark()
	r := h.submit(v, leaseReq("L", "work", 4, 0, "none"))
	ok2xx(t, r, "failed preparation submit")
	wantState(t, r.obj, "queued", "")
	wantReason(t, primary(t, r.obj), "enforcement_unavailable", "", 0)
	id := str(t, r.obj, "lease_id")
	slice := leaseSlice("work", id)
	first := h.host.awaitCall(t, mark, "StartTransientUnit", slice, true)
	deadline := h.clk.Boot() + 5*time.Second
	h.restart(2 * time.Second)
	h.clk.Advance(3*time.Second - time.Millisecond)
	if v := h.getLease(v, id); v["state"] != "queued" {
		t.Errorf("retry changed the lease at %v, before deadline %v: %s", h.clk.Boot(), deadline, dump(v))
	}
	if n := h.dbInt("SELECT count(*) FROM slice_preparations WHERE lease_id = ?", id); n != 0 {
		t.Errorf("retry picked a preparation before deadline %v", deadline)
	}

	h.clk.Advance(time.Millisecond)
	retry := h.host.awaitCall(t, first.seq, "StartTransientUnit", slice, true)
	if retry.at != deadline {
		t.Fatalf("retry started at %v, want original deadline %v", retry.at, deadline)
	}
	h.awaitState(v, id, "granted")
}
