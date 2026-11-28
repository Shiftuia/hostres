package acceptance_test

// S-9 (restart while D-Bus is down), S-13 with 13b and 13c (reset receipts in cgroup mode), and S-15 with 15b,
// 15c and its seam rule (confirm waits for slice verification). Restarts are real in-process restarts on the same
// database file; the fake user manager, its slices and the cgroup tree outlive the daemon, as on a host.

import (
	"context"
	"crypto/sha256"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/store"
)

// restartDown kills the daemon and starts it again in the same boot with the fake D-Bus refusing every call, so
// phase A commits and phase B cannot.
func (h *harness) restartDown(downtime time.Duration) {
	h.t.Helper()
	h.stop()
	h.host.setDown(true)
	h.clk.Advance(downtime)
	h.start()
}

func (h *harness) repliesSoFar() int {
	h.repMu.Lock()
	defer h.repMu.Unlock()
	return len(h.replies)
}

// TestS9RestartWhileDBusIsDown: S-9. Spec: ADR-0001 §8 (G-6, V-13), §9 (D-Bus down at restart);
// docs/client-integration.md §0 (exit 69); FR-21, FR-63, FR-77.
func TestS9RestartWhileDBusIsDown(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 120)
	l := h.acquire(f, leaseReq("L", "work", 2, 0, "none")) // step 1
	L := str(t, l, "lease_id")
	slice := h.placeIn(l, "faro-L.service")
	if code, _ := h.runExec(grantEnv(t, l, ""), "cli"); code != 0 {
		t.Fatalf("confirm of L: exit %d", code)
	}
	m := h.submitOK(f, leaseReq("M", "work", 11, 0, "none"))
	M := str(t, m, "lease_id")
	h.restartDown(time.Second)
	n0 := h.repliesSoFar()

	hl := h.health() // step 2
	if str(t, hl, "status") != "degraded" || healthCheck(t, hl, "dbus_reachable") != "failed" ||
		healthCheck(t, hl, "recovery_done") != "failed" || hl["recovering"] != true {
		t.Fatalf("health after phase A with D-Bus down: %s, want degraded (dbus_reachable, recovery_done failed)", dump(hl))
	}
	wantState(t, h.getLease(f, L), "granted", "")
	wantState(t, h.getLease(f, M), "queued", "")

	ok2xx(t, h.heartbeat(f), "heartbeat") // step 3
	h.placeIn(l, "faro-L2.service")
	before := h.maxEventSeq()
	r := h.confirm(L)
	wantErr(t, r, "daemon_recovering")
	if !has(r.obj, "retry_after_s") {
		t.Fatalf("503 without retry_after_s: %v", r)
	}
	d, p, rec, code := h.drivenExec(l, "cli2")
	d.until(nil)
	if *code != 69 || rec.n() != 0 {
		t.Fatalf("hostres exec while phase B waits: exit %d, %d execs; want 69 and none", *code, rec.n())
	}
	wantGaveUpAfter30s(t, h, p, L)
	if n := len(eventsOf(h.eventsSince(before), "lease_confirm_denied", L)); n != 0 {
		t.Fatalf("%d lease_confirm_denied for an unverified slice, want none", n)
	}
	n := h.submitOK(f, leaseReq("N", "work", 1, 0, "none"))
	N := str(t, n, "lease_id")
	wantReason(t, primary(t, n), "daemon_recovering", "", 0)

	cancelQueued := beginRecoveryOperation(t, "cancel queued M", func() reply { return h.release(f, M, "abandoned") })
	h.wantLeaseDuringRecovery(M, "queued")
	h.wantLeaseDuringRecovery(L, "granted")

	// D-095 puts the releases after recovery. Wait for N's preparation too, so the
	// ledger around L's release contains only reads and calls made by the release.
	reclaimed := h.restoreDBus()
	cancelled := cancelQueued()
	wantS9ReleaseReceipt(t, cancelled, m, "cancelled", "client_cancel", "abandoned")
	h.awaitState(f, N, "granted")
	mark := h.host.mark()
	rel := h.release(f, L, "success")
	wantS9ReleaseReceipt(t, rel, l, "draining", "client_release", "success")
	wantState(t, h.getLease(f, L), "draining", "client_release")
	if !h.verifiedInThisStart(L) {
		t.Fatal("phase B did not record L's slice verified")
	}
	if cs := h.host.callsSince(mark, "", ""); len(cs) != 0 {
		t.Fatalf("release made D-Bus calls: %v", opsOn(cs))
	}
	if len(h.host.cgReadsSince(mark, slicePath(slice)+"/cgroup.events")) == 0 {
		t.Fatal("release did not read L's population from cgroupfs")
	}
	events := h.eventsSince(before)
	wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(events, "lease_cancelled", M), "M cancellation"))
	wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(events, "lease_draining", L), "L entering drain"))
	h.repMu.Lock()
	h.replies = h.replies[n0:]
	h.repMu.Unlock()
	for _, x := range h.replies503(p) {
		if !strings.HasSuffix(x, "/confirm") {
			t.Fatalf("503 on %s after phase A: only unverified confirms may answer 503", x)
		}
	}
}

func wantS9ReleaseReceipt(t *testing.T, r reply, lease map[string]any, state, reason, outcome string) {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("release of %v: %v, want HTTP 200", lease["lease_id"], r)
	}
	wantState(t, r.obj, state, reason)
	if r.obj["lease_id"] != lease["lease_id"] || num(t, r.obj, "seq") != num(t, lease, "seq") ||
		r.obj["outcome"] != outcome || r.obj["replay"] != false || r.obj["usage"] != nil {
		t.Fatalf("release of %v: want a first %s receipt with outcome %s and null usage, got %v", lease["lease_id"], state, outcome, r)
	}
}

// TestS13ResetReceipt: S-13 steps 1–3 in cgroup mode with a draining lease, and 13b, 13c. Spec: ADR-0001 §8,
// §13 (V-8); FR-61, FR-62, FR-87.
func TestS13ResetReceipt(t *testing.T) {
	t.Run("S-13 host reboot", func(t *testing.T) {
		h := newHarness(t) // step 1
		g := h.open("video-studio", 600)
		W := str(t, h.acquire(g, leaseReq("W", "work", 12, 0, "none")), "lease_id")
		f := h.open("faro", 600)
		L := str(t, h.submitOK(f, leaseReq("L", "work", 4, 0, "none")), "lease_id")
		h.clk.Advance(4 * time.Second)
		ok2xx(t, h.release(g, W, "success"), "release W")
		l := h.awaitState(f, L, "granted")
		h.placeIn(l, "faro-L.service")
		if code, _ := h.runExec(grantEnv(t, l, ""), "cli"); code != 0 {
			t.Fatalf("confirm of L: exit %d", code)
		}
		dv := h.acquire(f, leaseReq("D", "work", 2, 0, "none"))
		D := str(t, dv, "lease_id")
		h.placeIn(dv, "faro-D.service")
		if r := h.release(f, D, "success"); r.obj["state"] != "draining" {
			t.Fatalf("release of D: %v, want draining", r)
		}
		h.clk.Advance(7 * time.Second)
		lBefore, dBefore := h.getLease(f, L), h.getLease(f, D)
		starts := h.dbInt("SELECT count(*) FROM daemon_starts")

		h.stop()
		h.clk.Reboot(30 * time.Second)
		h.host.reboot(bootID2)
		resetWall := h.clk.Wall()
		mark := h.host.mark()

		h.openStore() // step 3: the phase A commit fails once
		h.st.FailNextCommit(errInjected)
		if err := h.tryStart(); err != nil {
			if n := h.dbInt("SELECT count(*) FROM daemon_starts"); n != starts {
				t.Fatal("a failed phase A left a daemon_starts row")
			}
			if h.dbString("SELECT state FROM leases WHERE id = ?", L) != "granted" || h.dbString("SELECT state FROM leases WHERE id = ?", D) != "draining" {
				t.Fatal("a failed phase A changed a lease")
			}
			if h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id IN (?, ?)", L, D) != 0 {
				t.Fatal("a failed phase A left a receipt")
			}
			h.start()
		} else {
			h.awaitPhaseB()
		}

		if n := h.dbInt("SELECT count(*) FROM daemon_starts"); n != starts+1 { // step 2
			t.Fatalf("daemon_starts %d → %d, want exactly one more", starts, n)
		}
		if c := h.dbString("SELECT reset_cause FROM daemon_starts ORDER BY epoch DESC LIMIT 1"); c != "new_boot" {
			t.Fatalf("reset_cause %q, want new_boot", c)
		}
		hb := h.heartbeat(f)
		wantErr(t, hb, "session_ended")
		if hb.obj["session_end_reason"] != "host_reboot" {
			t.Fatalf("F: %v, want expired(host_reboot)", hb)
		}
		for _, c := range []struct {
			id, from string
			before   map[string]any
		}{{L, "granted", lBefore}, {D, "draining", dBefore}} {
			lv := checkTerminalEvent(t, h, f, c.id, "lease_expired", c.from)
			wantState(t, lv, "expired", "host_reboot")
			want := resetWall.Sub(ts(t, c.before, "granted_at")).Milliseconds()
			if w := resetUsage(t, lv["usage"]); w != want {
				t.Fatalf("reset receipt wall_ms %d, want the wall difference grant→reset %d", w, want)
			}
			if !jsonEqual(lv["waited_ms"], c.before["waited_ms"]) || !jsonEqual(lv["wait_ms_by_reason"], c.before["wait_ms_by_reason"]) {
				t.Fatalf("waits changed by the reset: %v → %v", c.before["wait_ms_by_reason"], lv["wait_ms_by_reason"])
			}
			if h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", c.id) != 1 {
				t.Fatal("want exactly one receipt")
			}
			if cs := h.host.callsSince(mark, "", leaseSlice("work", c.id)); len(cs) != 0 {
				t.Fatalf("D-Bus calls for a lease ended by the reset: %v", opsOn(cs))
			}
			if rs := h.host.cgReadsSince(mark, leaseHex(c.id)); len(rs) != 0 {
				t.Fatalf("cgroupfs reads for a lease ended by the reset: %v", rs)
			}
		}
		if w := waitMs(t, h.getLease(f, L), "wait_ms_by_reason"); w["cpu_capacity"] != 4000 {
			t.Fatalf("L's waits %v, want 4000 under cpu_capacity", w)
		}
	})

	t.Run("13b draining slice gone at reclaim", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		dv := h.acquire(f, leaseReq("D", "work", 2, 0, "none"))
		D := str(t, dv, "lease_id")
		slice := h.placeIn(dv, "faro-D.service")
		if r := h.release(f, D, "success"); r.obj["state"] != "draining" {
			t.Fatalf("release of D: %v, want draining", r)
		}
		h.stop()
		h.host.removeSlice(slice) // while the daemon is down
		h.clk.Advance(3 * time.Second)
		h.start()
		reclaimed := h.awaitPhaseB()
		wantNoReclaimedLeaseEnds(t, reclaimed)
		lv := h.awaitState(f, D, "released")
		wantState(t, lv, "released", "client_release")
		held := ts(t, lv, "ended_at").Sub(ts(t, lv, "granted_at")).Milliseconds()
		if w := resetUsage(t, lv["usage"]); w < held-1000 || w > held+1000 {
			t.Fatalf("reset receipt wall_ms %d, want the boot-clock hold time %d (one boot)", w, held)
		}
		checkTerminalEvent(t, h, f, D, "lease_released", "draining")
		terminal := one(t, eventsOf(h.allEvents(), "lease_released", D), "steady-state drain release")
		wantEventAfterReclaim(t, reclaimed, terminal)
	})

	t.Run("13c cpu.stat unreadable when the slice empties", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		dv := h.acquire(f, leaseReq("D", "work", 2, 0, "none"))
		D := str(t, dv, "lease_id")
		slice := h.placeIn(dv, "faro-D.service")
		if r := h.release(f, D, "success"); r.obj["state"] != "draining" {
			t.Fatalf("release of D: %v, want draining", r)
		}
		h.host.setUnreadable(slice, "cpu.stat")
		h.host.unitExits(slice, "faro-D.service")
		lv := h.awaitState(f, D, "released")
		wantState(t, lv, "released", "client_release")
		resetUsage(t, lv["usage"])
		checkTerminalEvent(t, h, f, D, "lease_released", "draining")
	})
}

// TestS15ConfirmWaitsForSliceVerification: S-15 steps 1–4, 15b, 15c and step 7 (the seam rule for phase A).
// Spec: ADR-0001 §7.2 (V-13), §8, §15; docs/client-integration.md §0; FR-20, FR-62, FR-63.
func TestS15ConfirmWaitsForSliceVerification(t *testing.T) {
	setup := func(t *testing.T) (*harness, sess, map[string]any, string, string) {
		h := newHarness(t) // step 1
		f := h.open("faro", 600)
		l := h.acquire(f, leaseReq("L", "work", 2, 4096, "none"))
		L, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
		if !h.verifiedInThisStart(L) {
			t.Fatal("the grant commit did not record L's slice verified")
		}
		h.stop()
		h.host.removeSlice(slice)
		h.restartDown(2 * time.Second) // step 2
		wantState(t, h.getLease(f, L), "granted", "")
		h.placeIn(l, "faro-run.service") // step 3: systemd re-creates the slice with defaults
		if u, _ := h.host.unitProps(slice); u.cpuWeight != 100 || u.memHigh != unset {
			t.Fatalf("test bug: the re-created slice has %+v, want defaults", u)
		}
		return h, f, l, L, slice
	}

	t.Run("steps 1-4", func(t *testing.T) {
		h, f, l, L, slice := setup(t)
		rev0, before := num(t, h.getLease(f, L), "rev"), h.maxEventSeq()
		r := h.confirm(L)
		wantErr(t, r, "daemon_recovering")
		if !has(r.obj, "retry_after_s") {
			t.Fatalf("503 without retry_after_s: %v", r)
		}
		lv := h.getLease(f, L)
		if has(lv, "confirmed_at") || num(t, lv, "rev") != rev0 {
			t.Fatalf("an unverified confirm changed L: %s", dump(lv))
		}
		ok2xx(t, h.heartbeat(f), "heartbeat while phase B waits")
		if n := len(eventsOf(h.eventsSince(before), "lease_confirm_denied", L)); n != 0 {
			t.Fatal("lease_confirm_denied for an unverified slice")
		}

		d, p, rec, code := h.drivenExec(l, "cmd") // step 4
		started := h.clk.Boot()
		restored, phaseB := false, false
		var restoredAt time.Duration
		// At the first quiescent point (hostres exec parked after its first 503) D-Bus returns. Phase B retries
		// within 5 s; the driver lets it commit before hostres exec's next retry, so the outcome does not depend
		// on which of the two goroutines runs first: if that retry is due later, the clock first moves only to
		// restoredAt+5 s (it fires the daemon's retry, not hostres exec's); otherwise a retry at or before it may
		// still see 503, and the next one comes after phase B committed.
		d.until(func() bool {
			if !restored {
				h.host.setDown(false)
				restored, restoredAt = true, h.clk.Boot()
			}
			if !phaseB {
				target := restoredAt + 5*time.Second
				if now := h.clk.Boot(); d.nextDeadline() > target && now < target {
					h.clk.Advance(target - now)
				}
				if h.clk.Boot() >= target {
					h.awaitPhaseB()
					phaseB = true
				}
			}
			return false
		})
		if *code != 0 || !slices.Equal(rec.only(t).argv, []string{"cmd"}) {
			t.Fatalf("hostres exec after phase B: exit %d, want 0 and cmd exec'd", *code)
		}
		if el := h.clk.Boot() - started; el > 30*time.Second {
			t.Fatalf("hostres exec took %v, want the 200 within its 30 s retry window", el)
		}
		cs := p.requests("POST", "/v1/leases/"+L+"/confirm")
		if cs[0].status != http.StatusServiceUnavailable || cs[len(cs)-1].status != http.StatusOK {
			t.Fatalf("confirms: first %d, last %d; want 503 then 200", cs[0].status, cs[len(cs)-1].status)
		}
		if !has(h.getLease(f, L), "confirmed_at") {
			t.Fatal("no confirmed_at after the 200")
		}
		if u, _ := h.host.unitProps(slice); u.cpuWeight != 200 || u.memHigh != 4096*mib || u.memMax != 6144*mib {
			t.Fatalf("slice after phase B %+v, want CPUWeight 200, MemoryHigh 4096 MiB, MemoryMax 6144 MiB", u)
		}
	})

	t.Run("15b phase B does not commit within 30 s", func(t *testing.T) {
		h, f, l, L, _ := setup(t)
		d, p, rec, code := h.drivenExec(l, "cmd")
		d.until(nil)
		if *code != 69 || rec.n() != 0 {
			t.Fatalf("hostres exec: exit %d, %d execs; want 69 and cmd never run", *code, rec.n())
		}
		wantGaveUpAfter30s(t, h, p, L)
		lv := h.getLease(f, L)
		wantState(t, lv, "granted", "")
		if has(lv, "confirmed_at") {
			t.Fatal("confirmed_at without a 200")
		}
		before := h.maxEventSeq()
		finish := beginRecoveryOperation(t, "release populated L", func() reply { return h.release(f, L, "abandoned") })
		h.wantLeaseDuringRecovery(L, "granted")
		reclaimed := h.restoreDBus()
		if r := finish(); r.status != http.StatusOK {
			t.Fatalf("release of L after recovery: %v, want 200", r)
		}
		wantEventAfterReclaim(t, reclaimed, one(t, eventsOf(h.eventsSince(before), "lease_draining", L), "L entering drain"))
	})

	t.Run("15c live: inotify reports the slice removed", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		l := h.acquire(f, leaseReq("L", "work", 2, 4096, "none"))
		L, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
		gate := make(chan struct{})
		h.host.setPlan(slice, jobPlan{gate: gate, inspectGate: gate}) // hold the live rule's D-Bus work on the slice
		before := h.maxEventSeq()
		h.host.removeSlice(slice)
		h.placeIn(l, "faro-run.service") // faro's unit re-creates it with defaults meanwhile
		r := h.confirm(L)                // the removal is handled before this call (README pinned rule 4)
		wantErr(t, r, "daemon_recovering")
		close(gate)
		h.awaitVerified(L)
		code, rec := h.runExec(grantEnv(t, l, ""), "cmd")
		if code != 0 || rec.n() != 1 || !has(h.getLease(f, L), "confirmed_at") {
			t.Fatalf("confirm after the live re-verification: exit %d, %d execs", code, rec.n())
		}
		if n := len(eventsOf(h.eventsSince(before), "lease_confirm_denied", L)); n != 0 {
			t.Fatal("lease_confirm_denied for an unverified slice")
		}
		if u, _ := h.host.unitProps(slice); u.cpuWeight != 200 || u.memHigh != 4096*mib {
			t.Fatalf("slice after the live rule %+v, want its properties corrected", u)
		}
	})

	t.Run("step 7 seam: phase A reads first, then one transaction", func(t *testing.T) {
		h := newHarness(t)
		h.open("faro", 600)
		h.stop()
		h.openStore()
		ep := h.dbInt("SELECT max(epoch) FROM daemon_starts")
		// Two peer-bound sessions (bind_peer is opened only through hostres run, step 5, so the rows are written
		// directly): P1's process is alive with its start ticks; P2's pid now belongs to another process.
		p1 := insertPeerSession(t, h, ep, "0193a5c0-0000-7000-8000-000000003301", 3301, 777)
		p2 := insertPeerSession(t, h, ep, "0193a5c0-0000-7000-8000-000000003302", 3302, 888)
		h.host.setPid(3301, 777)
		h.host.setPid(3302, 999)
		bootReads := h.host.countProcReads("sys/kernel/random/boot_id")

		h.st.FailNextCommit(errInjected)
		if err := h.tryStart(); err != nil {
			if h.dbString("SELECT state FROM sessions WHERE id = ?", p2.id) != "active" {
				t.Fatal("a failed phase A expired P2: its effects must commit in the one phase A transaction")
			}
			h.start()
		} else {
			h.awaitPhaseB()
		}
		ok2xx(t, h.heartbeat(p1), "heartbeat of the live peer-bound session")
		hb := h.heartbeat(p2)
		wantErr(t, hb, "session_ended")
		if hb.obj["session_end_reason"] != "peer_exited" {
			t.Fatalf("P2: %v, want expired(peer_exited)", hb)
		}
		ev := one(t, eventsOf(h.allEvents(), "session_expired", ""), "session_expired")
		if ev["session_id"] != p2.id || ev["instance_id"] != h.instance() {
			t.Fatalf("session_expired %s: want P2's, written by this start's phase A", dump(ev))
		}
		if h.host.countProcReads("sys/kernel/random/boot_id") <= bootReads || h.host.pidCalls < 2 {
			t.Fatal("phase A did not read the boot id and open a pidfd per peer-bound session through the fakes")
		}
	})
}

// wantGaveUpAfter30s: hostres exec kept retrying its 503 and exited (69) 30 s or a little more after the first one
// (docs/client-integration.md §0: retry after retry_after_s for at most 30 s).
func wantGaveUpAfter30s(t testing.TB, h *harness, p *faultProxy, id string) {
	t.Helper()
	cs := p.requests("POST", "/v1/leases/"+id+"/confirm")
	if len(cs) == 0 || cs[0].status != http.StatusServiceUnavailable {
		t.Fatalf("hostres exec's confirms %v: want a first 503", cs)
	}
	if el := h.clk.Boot() - cs[0].at; el < 30*time.Second || el > 35*time.Second {
		t.Fatalf("hostres exec gave up %v after its first 503, want after 30 s", el)
	}
}

// nextDeadline is the client's earliest pending timer (the driver's next stop), or 0.
func (d *driver) nextDeadline() time.Duration {
	d.clk.mu.Lock()
	defer d.clk.mu.Unlock()
	next, _ := d.quiescentLocked()
	return next
}

func insertPeerSession(t *testing.T, h *harness, epoch int64, id string, pid int, ticks int64) sess {
	t.Helper()
	secret := strings.Repeat(id[len(id)-2:], 16)
	sum := sha256.Sum256([]byte(secret))
	now := h.clk.Wall().UnixMilli()
	err := h.st.Write(context.Background(), func(tx store.Tx) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO sessions (id, secret_sha256, tenant, holder, ttl_s,
			bind_peer, peer_pid, peer_start_ticks, state, opened_epoch, opened_at_ms, last_heartbeat_at_ms, expires_at_ms)
			VALUES (?, ?, 'adhoc', 'hostres-run', 60, 1, ?, ?, 'active', ?, ?, ?, ?)`,
			id, sum[:], pid, ticks, epoch, now, now, now+60_000)
		return err
	})
	if err != nil {
		t.Fatalf("insert peer-bound session: %v", err)
	}
	return sess{id: id, secret: secret, tenant: "adhoc"}
}
