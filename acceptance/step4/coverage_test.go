package acceptance_test

// Step 4a-2: the rest of ADR-0001 §16 row 4 and the alerts and resets that cgroup mode owns: the GPU scan
// (FR-52), lease_mem_throttled (FR-89), lease_zombie (FR-18) with hold_overdue (FR-23), the phase-B slice rule
// with orphan slices (FR-62) and its live form, and the reset on a user-manager restart (FR-61).

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func sprintf(format string, a ...any) string { return fmt.Sprintf(format, a...) }

func unleasedPids(t testing.TB, holders []map[string]any) []int64 {
	t.Helper()
	var out []int64
	for _, h := range holders {
		out = append(out, num(t, h, "pid"))
	}
	slices.Sort(out)
	return out
}

func holderOf(t testing.TB, holders []map[string]any, pid int64) map[string]any {
	t.Helper()
	for _, h := range holders {
		if num(t, h, "pid") == pid {
			return h
		}
	}
	t.Fatalf("no unleased holder with pid %d in %s", pid, dump(holders))
	return nil
}

// TestGPUScanReportsUnleasedHolders: every 30 s same-uid holders of /dev/dri/renderD* outside a charged GPU lease
// slice are listed and alerted; they never block a grant. Spec: FR-52; ADR-0001 §6, §14 (severities);
// status.schema.json capacity.gpu.scan; README pinned rules 12, 13.
func TestGPUScanReportsUnleasedHolders(t *testing.T) {
	h := newHarness(t)
	f := h.open("video-studio", 600)
	g := h.acquire(f, leaseReq("G", "prod", 2, 0, "exclusive")) // a charged GPU lease
	n := h.acquire(f, leaseReq("N", "work", 1, 0, "none"))      // a charged lease without the GPU
	G, gSlice, nSlice := str(t, g, "lease_id"), str(t, g, "grant", "slice"), str(t, n, "grant", "slice")
	ffmpeg := cgRoot + "/app.slice/ffmpeg.service"
	h.host.addGPUHolder(4100, "ffmpeg", ffmpeg, 1000, 4096, false)                                      // unleased
	h.host.addGPUHolder(4200, "render", sliceCgroup(gSlice)+"/hs-render-4200.scope", 5000, 8192, false) // in G's slice
	h.host.addGPUHolder(4300, "python3", sliceCgroup(nSlice)+"/faro-n.service", 0, 1024, false)         // lease without GPU
	h.host.addGPUHolder(4400, "Xorg", "/system.slice/display-manager.service", 0, 0, true)              // another uid
	before := h.maxEventSeq()

	h.clk.Advance(30 * time.Second)
	scan := obj(t, h.status(), "capacity", "gpu", "scan")
	if scan["scan_scope"] != "own_uid" || scan["scanned_at"] == nil {
		t.Fatalf("scan %s, want scope own_uid and a scanned_at", dump(scan))
	}
	unleased := list(t, scan, "unleased")
	if got := unleasedPids(t, unleased); !slices.Equal(got, []int64{4100, 4300}) {
		t.Fatalf("unleased pids %v, want [4100 4300]: not 4200 (in a GPU lease slice), not 4400 (another uid)", got)
	}
	ff := holderOf(t, unleased, 4100)
	if ff["comm"] != "ffmpeg" || ff["cgroup"] != ffmpeg || ff["first_seen"] == nil {
		t.Fatalf("holder 4100 %s, want comm ffmpeg, its cgroup and first_seen", dump(ff))
	}
	if e := ff["engine_ns"]; e != nil && num(t, ff, "engine_ns") != 1000 {
		t.Fatalf("engine_ns %v, want null or the fdinfo drm-engine-gfx 1000", e)
	}
	if v := ff["vram_bytes"]; v != nil && num(t, ff, "vram_bytes") != 4096*1024 {
		t.Fatalf("vram_bytes %v, want null or drm-memory-vram 4096 KiB", v)
	}
	det := one(t, eventsOf(h.eventsSince(before), "gpu_unleased_detected", ""), "gpu_unleased_detected")
	if det["severity"] != "alert" || !slices.Equal(unleasedPids(t, list(t, det, "payload", "holders")), []int64{4100, 4300}) {
		t.Fatalf("gpu_unleased_detected %s, want an alert listing 4100 and 4300", dump(det))
	}
	if healthCheck(t, h.health(), "gpu_scan") != "ok" {
		t.Fatal("health gpu_scan is not ok while the scan runs")
	}

	// They never block a grant: with G gone, a new GPU lease is granted beside both unleased holders.
	h.host.exitProcess(4200)
	ok2xx(t, h.release(f, G, "success"), "release G")
	h.acquire(f, leaseReq("G2", "prod", 1, 0, "exclusive"))

	h.host.setEngine(4100, 9000, 4096) // engine time grows: active
	mark := h.maxEventSeq()
	h.clk.Advance(30 * time.Second)
	unleased = list(t, h.status(), "capacity", "gpu", "scan", "unleased")
	ff2 := holderOf(t, unleased, 4100)
	if ff2["active"] != true || ff2["first_seen"] != ff["first_seen"] {
		t.Fatalf("holder 4100 after its engine time grew: %s, want active and the same first_seen", dump(ff2))
	}
	if n := len(eventsOf(h.eventsSince(mark), "gpu_unleased_detected", "")); n != 0 {
		t.Fatalf("%d more gpu_unleased_detected for the same holders, want none", n)
	}

	h.host.exitProcess(4100)
	h.host.exitProcess(4300)
	h.clk.Advance(30 * time.Second)
	if u := list(t, h.status(), "capacity", "gpu", "scan", "unleased"); len(u) != 0 {
		t.Fatalf("unleased %s after both holders exited, want none", dump(u))
	}
	cl := one(t, eventsOf(h.eventsSince(mark), "gpu_unleased_cleared", ""), "gpu_unleased_cleared")
	if cl["severity"] != "info" {
		t.Fatalf("gpu_unleased_cleared severity %v, want info", cl["severity"])
	}
}

// TestMemThrottledOnce: a charged lease whose memory.events high or max grows emits exactly one
// lease_mem_throttled; the lease is otherwise unaffected and its receipt keeps the totals. Spec: FR-89;
// ADR-0001 §3, §4 (under-declaration shows as throttling), §13; event.schema.json throttle_payload.
func TestMemThrottledOnce(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
	L, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	before := h.maxEventSeq()
	h.host.bumpMemEvents(slice, 3, 0, 0, int64(1100*mib))
	ev := h.waitEvent(before, "lease_mem_throttled for L", func(e map[string]any) bool {
		return e["kind"] == "lease_mem_throttled" && e["lease_id"] == L
	})
	p := obj(t, ev, "payload")
	if ev["severity"] != "warning" || ev["session_id"] != f.id || num(t, p, "mem_high_events") != 3 || num(t, p, "mem_max_events") != 0 ||
		num(t, p, "mem_oom_kills") != 0 || num(t, p, "mem_high_mib") != 1024 || num(t, p, "mem_current_bytes") != int64(1100*mib) {
		t.Fatalf("lease_mem_throttled %s, want a warning with the slice's counters, MemoryHigh 1024 MiB, memory.current", dump(ev))
	}
	h.host.bumpMemEvents(slice, 9, 2, 0, int64(1200*mib))
	h.status() // the second growth is handled before this call (README pinned rule 4)
	if n := len(eventsOf(h.eventsSince(before), "lease_mem_throttled", L)); n != 1 {
		t.Fatalf("%d lease_mem_throttled for L, want exactly one", n)
	}
	wantState(t, h.getLease(f, L), "granted", "")

	l2 := h.acquire(f, leaseReq("L2", "work", 1, 512, "none")) // max alone counts too
	L2 := str(t, l2, "lease_id")
	h.host.bumpMemEvents(str(t, l2, "grant", "slice"), 0, 1, 0, int64(512*mib))
	h.waitEvent(before, "lease_mem_throttled for L2", func(e map[string]any) bool {
		return e["kind"] == "lease_mem_throttled" && e["lease_id"] == L2
	})

	r := h.release(f, L, "success")
	if r.obj["state"] != "released" || num(t, r.obj, "usage", "mem_high_events") != 9 || num(t, r.obj, "usage", "mem_max_events") != 2 {
		t.Fatalf("release receipt %v, want released with mem_high_events 9, mem_max_events 2", r)
	}
}

// wantAlertSince: an overdue alert's since is the start of the hold or drain, or that start plus the threshold
// (the ADR leaves which open); overdue_s is ≥ 0 by schema.
func wantAlertSince(t testing.TB, ev map[string]any, start time.Time, threshold time.Duration) {
	t.Helper()
	since := ts(t, ev, "payload", "since")
	d1, d2 := since.Sub(start), since.Sub(start.Add(threshold))
	if (d1 < -time.Second || d1 > time.Second) && (d2 < -time.Second || d2 > time.Second) {
		t.Fatalf("%s since %v, want the start %v (or start + %v)", ev["kind"], since, start, threshold)
	}
}

// TestDrainAndHoldAlerts: lease_zombie after drain_alert_s in draining and hold_overdue after max_hold_s, each
// exactly once, warning, nothing killed or changed; the drain alert is re-armed across a restart. Spec: FR-18,
// FR-23; ADR-0001 §2 Clock (alerts re-armed at start), §3, §9 (client hung), §14.
func TestDrainAndHoldAlerts(t *testing.T) {
	drain := func(t *testing.T, h *harness, f sess) (string, string, time.Time) {
		l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
		L := str(t, l, "lease_id")
		slice := h.placeIn(l, "faro-hung.service")
		if r := h.release(f, L, "success"); r.obj["state"] != "draining" {
			t.Fatalf("release: %v, want draining", r)
		}
		return L, slice, h.clk.Wall()
	}
	zombies := func(h *harness, since int64, L string) []map[string]any {
		h.status() // due alerts commit before a call (step-3 pinned rule 1)
		return eventsOf(h.eventsSince(since), "lease_zombie", L)
	}

	t.Run("lease_zombie once, never killed", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		before := h.maxEventSeq()
		L, slice, drained := drain(t, h, f)
		mark := h.host.mark()
		h.clk.Advance(299 * time.Second)
		if n := len(zombies(h, before, L)); n != 0 {
			t.Fatalf("%d lease_zombie before drain_alert_s (300 s)", n)
		}
		h.clk.Advance(2 * time.Second)
		zs := zombies(h, before, L)
		z := one(t, zs, "lease_zombie")
		if z["severity"] != "warning" || z["session_id"] != f.id || num(t, z, "payload", "overdue_s") < 0 {
			t.Fatalf("lease_zombie %s", dump(z))
		}
		wantAlertSince(t, z, drained, 300*time.Second)
		ok2xx(t, h.heartbeat(f), "heartbeat")
		h.clk.Advance(300 * time.Second)
		if n := len(zombies(h, before, L)); n != 1 {
			t.Fatalf("%d lease_zombie after twice drain_alert_s, want exactly one", n)
		}
		wantState(t, h.getLease(f, L), "draining", "client_release")
		if cs := h.host.callsSince(mark, "StopUnit", slice); len(cs) != 0 {
			t.Fatal("the zombie's slice was stopped")
		}
	})

	t.Run("lease_zombie re-armed across a restart", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		before := h.maxEventSeq()
		L, _, _ := drain(t, h, f)
		h.clk.Advance(200 * time.Second)
		h.restart(time.Second)
		h.clk.Advance(98 * time.Second) // 299 s draining
		if n := len(zombies(h, before, L)); n != 0 {
			t.Fatalf("%d lease_zombie before 300 s of draining across the restart", n)
		}
		h.clk.Advance(2 * time.Second)
		if n := len(zombies(h, before, L)); n != 1 {
			t.Fatalf("%d lease_zombie after 301 s of draining across the restart, want one", n)
		}
	})

	t.Run("hold_overdue once", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		before := h.maxEventSeq()
		l := h.acquire(f, leaseReq("L", "work", 1, 0, "none", "max_hold_s", 60))
		L := str(t, l, "lease_id")
		overdue := func() []map[string]any { h.status(); return eventsOf(h.eventsSince(before), "hold_overdue", L) }
		h.clk.Advance(59 * time.Second)
		if n := len(overdue()); n != 0 {
			t.Fatalf("%d hold_overdue before max_hold_s", n)
		}
		h.clk.Advance(2 * time.Second)
		o := one(t, overdue(), "hold_overdue")
		if o["severity"] != "warning" || num(t, o, "payload", "overdue_s") < 0 {
			t.Fatalf("hold_overdue %s", dump(o))
		}
		wantAlertSince(t, o, ts(t, l, "granted_at"), 60*time.Second)
		h.clk.Advance(120 * time.Second)
		if n := len(overdue()); n != 1 {
			t.Fatalf("%d hold_overdue, want exactly one", n)
		}
		if lv := h.getLease(f, L); lv["state"] != "granted" || num(t, lv, "rev") != num(t, l, "rev") {
			t.Fatalf("hold_overdue changed the lease: %s", dump(lv))
		}
	})
}

// TestPhaseBSliceRule: reclaim phase B keeps a charged lease's slice, re-creates a granted lease's missing slice,
// verifies both, stops an empty lease slice with no lease, reports a populated one as orphan_slice and never
// stops it, never touches res.slice or the class slices, and re-arms the watches. Spec: FR-62, FR-85; ADR-0001
// §8 phase B; event.schema.json reclaim_payload, orphan_slice.
func TestPhaseBSliceRule(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	kv := h.acquire(f, leaseReq("K", "work", 1, 0, "none"))
	mv := h.acquire(f, leaseReq("M", "work", 1, 0, "none"))
	dv := h.acquire(f, leaseReq("D", "work", 1, 0, "none"))
	K, M, D := str(t, kv, "lease_id"), str(t, mv, "lease_id"), str(t, dv, "lease_id")
	kSlice, mSlice := str(t, kv, "grant", "slice"), str(t, mv, "grant", "slice")
	dSlice := h.placeIn(dv, "faro-D.service")
	if r := h.release(f, D, "success"); r.obj["state"] != "draining" {
		t.Fatalf("release of D: %v", r)
	}
	orphanEmpty := leaseSlice("work", "0193a5c0-0000-7000-8000-00000000e001")
	orphanFull := leaseSlice("prod", "0193a5c0-0000-7000-8000-00000000e002")
	before := h.maxEventSeq()

	h.stop()
	h.host.removeSlice(mSlice) // M is granted, its slice gone
	h.host.createSlice(orphanEmpty, 100, unset, unset)
	h.host.placeUnit(orphanFull, "stray.service")
	mark := h.host.mark()
	h.clk.Advance(2 * time.Second)
	h.start()

	rd := obj(t, h.awaitPhaseB(), "payload")
	if num(t, rd, "slices_stopped") != 1 || num(t, rd, "slices_orphaned") != 1 || num(t, rd, "leases_ended") != 0 ||
		num(t, rd, "slices_kept") < 2 || num(t, rd, "sessions_renewed") != 1 {
		t.Fatalf("reclaim_done %s, want 1 stopped, 1 orphaned, 0 leases ended, ≥ 2 kept, 1 session renewed", dump(rd))
	}
	for _, id := range []string{K, M, D} {
		if !h.verifiedInThisStart(id) {
			t.Fatalf("lease %s not verified by phase B", id)
		}
	}
	created := false
	for _, c := range h.host.callsSince(mark, "StartTransientUnit", mSlice) {
		created = created || (c.done && c.err == nil)
	}
	if u, ok := h.host.unitProps(mSlice); !created || !ok || u.cpuWeight != 100 {
		t.Fatalf("M's missing slice: re-created %v, props %+v; want a fresh StartTransientUnit with CPUWeight 100", created, u)
	}
	h.host.awaitStopped(t, mark, orphanEmpty)
	stopped := []string{kSlice, mSlice, dSlice, orphanFull, "res.slice", "res-interactive.slice", "res-prod.slice", "res-work.slice", "res-bg.slice"}
	for _, s := range stopped {
		if cs := h.host.callsSince(mark, "StopUnit", s); len(cs) != 0 {
			t.Fatalf("phase B stopped %s", s)
		}
	}
	o := one(t, eventsOf(h.eventsSince(before), "orphan_slice", ""), "orphan_slice")
	if o["severity"] != "warning" || get(o, "payload", "unit") != orphanFull || get(o, "payload", "populated") != true {
		t.Fatalf("orphan_slice %s, want a warning for %s, populated", dump(o), orphanFull)
	}
	var listed []string
	for _, u := range list(t, h.status(), "unleased_slices") {
		if u["populated"] == true {
			listed = append(listed, str(t, u, "unit"))
		}
	}
	if !slices.Equal(listed, []string{orphanFull}) {
		t.Fatalf("status.unleased_slices %v, want [%s]", listed, orphanFull)
	}

	u := usage{cpuUsec: 42, peak: 7 << 20}
	h.host.setUsage(dSlice, u)
	h.host.unitExits(dSlice, "faro-D.service") // the watch re-armed by phase B ends D
	measuredUsage(t, h.awaitState(f, D, "released")["usage"], u)
}

// TestLiveReconcileOrphans: the 10-min live slice rule reports a populated lease slice with no charged lease as
// orphan_slice (a late unit re-created the slice of an ended lease, S-2a step 3) and stops it once it is empty.
// Spec: FR-62; ADR-0001 §7.1 ("every 10 min"), §8.
func TestLiveReconcileOrphans(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
	L, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	mark := h.host.mark()
	ok2xx(t, h.release(f, L, "success"), "release L")
	h.host.awaitStopped(t, mark, slice)
	h.host.placeUnit(slice, "faro-late.service")
	before := h.maxEventSeq()
	tenMinutes := func() {
		for range 2 {
			ok2xx(t, h.heartbeat(f), "heartbeat")
			h.clk.Advance(5 * time.Minute)
		}
	}
	tenMinutes()
	h.waitEvent(before, "orphan_slice for the re-created slice", func(e map[string]any) bool {
		return e["kind"] == "orphan_slice" && get(e, "payload", "unit") == slice
	})
	mark = h.host.mark()
	h.host.unitExits(slice, "faro-late.service")
	tenMinutes()
	h.host.awaitStopped(t, mark, slice)
	eventually(t, livenessLimit, "the stopped orphan leaves status.unleased_slices", func() bool {
		for _, u := range list(t, h.status(), "unleased_slices") {
			if u["unit"] == slice {
				return false
			}
		}
		return true
	})
}

// TestManagerRestartReset: a different user-manager identity in the same boot is a reset (every unit died):
// sessions expired(host_reboot), queued cancelled(host_reboot), charged expired(host_reboot) with a reset
// receipt whose wall_ms is the boot-clock hold time; reset_cause manager_restarted. Spec: FR-61, FR-87;
// ADR-0001 §8 phase A (H-15), §13 (V-8).
func TestManagerRestartReset(t *testing.T) {
	for _, c := range []struct {
		name  string
		pid   int
		ticks int64
	}{{"new pid", 1301, 5500}, {"same pid, new start ticks", mgrPID, 5600}} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			f := h.open("faro", 600)
			g := h.open("video-studio", 600)
			l := h.acquire(f, leaseReq("L", "work", 4, 0, "none"))
			L := str(t, l, "lease_id")
			slice := h.placeIn(l, "faro-L.service")
			if code, _ := h.runExec(grantEnv(t, l, ""), "cli"); code != 0 {
				t.Fatalf("confirm: exit %d", code)
			}
			Q := str(t, h.submitOK(g, leaseReq("Q", "work", 9, 0, "none")), "lease_id")
			h.clk.Advance(5 * time.Second)
			lBefore := h.getLease(f, L)
			starts := h.dbInt("SELECT count(*) FROM daemon_starts")

			h.stop()
			h.host.restartManager(c.pid, c.ticks)
			h.clk.Advance(10 * time.Second)
			resetWall := h.clk.Wall()
			mark := h.host.mark()
			h.start()

			if n := h.dbInt("SELECT count(*) FROM daemon_starts"); n != starts+1 {
				t.Fatalf("daemon_starts %d → %d", starts, n)
			}
			row := "SELECT %s FROM daemon_starts ORDER BY epoch DESC LIMIT 1"
			if h.dbString(sprintf(row, "reset_cause")) != "manager_restarted" || h.dbString(sprintf(row, "boot_id")) != bootID1 ||
				h.dbInt(sprintf(row, "manager_pid")) != int64(c.pid) || h.dbInt(sprintf(row, "manager_start_ticks")) != c.ticks {
				t.Fatal("daemon_starts: want reset_cause manager_restarted, the same boot id and the new manager identity")
			}
			ds := eventsOf(h.allEvents(), "daemon_started", "")
			if p := obj(t, ds[len(ds)-1], "payload"); p["reset_cause"] != "manager_restarted" {
				t.Fatalf("daemon_started %s, want reset_cause manager_restarted", dump(p))
			}
			for _, s := range []sess{f, g} {
				hb := h.heartbeat(s)
				wantErr(t, hb, "session_ended")
				if hb.obj["session_end_reason"] != "host_reboot" {
					t.Fatalf("%s: %v, want expired(host_reboot)", s.tenant, hb)
				}
			}
			lv := checkTerminalEvent(t, h, f, L, "lease_expired", "granted")
			wantState(t, lv, "expired", "host_reboot")
			want := resetWall.Sub(ts(t, lBefore, "granted_at")).Milliseconds()
			if w := resetUsage(t, lv["usage"]); w < want-1000 || w > want+1000 {
				t.Fatalf("reset receipt wall_ms %d, want the boot-clock hold time %d (same boot)", w, want)
			}
			wantState(t, h.getLease(g, Q), "cancelled", "host_reboot")
			if cs := h.host.callsSince(mark, "", slice); len(cs) != 0 {
				t.Fatalf("D-Bus calls for a lease ended by the reset: %v", opsOn(cs))
			}
			if rs := h.host.cgReadsSince(mark, leaseHex(L)); len(rs) != 0 {
				t.Fatalf("cgroupfs reads for a lease ended by the reset: %v", rs)
			}
			if _, ok := h.host.unitProps("res.slice"); !ok {
				t.Fatal("phase B did not re-create res.slice on the new manager")
			}
		})
	}
}
