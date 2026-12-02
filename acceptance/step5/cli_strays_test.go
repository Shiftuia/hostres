package acceptance_test

// Strays end with their lease (S-16) through the real CLI: what a run leaves in its lease slice is stopped by the
// daemon stray_grace_s after the lease's drain began.

import (
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
)

func straysCLI(t *testing.T) *cliEnv {
	t.Helper()
	c := newCLI(t, opts{mode: contractv1.ModeCgroup, strays: true})
	if g := c.h.cfg.StrayGraceS; g != 10 {
		t.Fatalf("default stray_grace_s = %d, want 10", g)
	}
	return c
}

func (c *cliEnv) daemonStops() []string {
	c.ctl.mu.Lock()
	defer c.ctl.mu.Unlock()
	return slices.Clone(c.ctl.daemonStops)
}

// wantStraysKept moves the clock by d, short of the grace, and checks that nothing was stopped or reported.
func (c *cliEnv) wantStraysKept(u *liveUnit, id, state string, d time.Duration) {
	h := c.h
	h.t.Helper()
	h.clk.Advance(d)
	h.metrics() // due work commits before a call is answered
	if n := len(eventsOf(h.events(), "strays_killed")); n != 0 {
		h.t.Fatalf("%d strays_killed %v into the drain, before stray_grace_s", n, d)
	}
	if stops := c.daemonStops(); len(stops) != 0 {
		h.t.Fatalf("the daemon stopped %v %v into the drain, before stray_grace_s", stops, d)
	}
	if len(u.members()) == 0 {
		h.t.Fatalf("unit %s ended %v into the drain, before stray_grace_s", u.name, d)
	}
	h.wantLease(id, state)
}

// wantStraysKilled checks the one strays_killed of the lease and the metric, and returns its payload.
func (c *cliEnv) wantStraysKilled(id, label, unit string, procs map[int]string) map[string]any {
	h := c.h
	h.t.Helper()
	evs := eventsOf(h.events(), "strays_killed")
	if len(evs) != 1 {
		h.t.Fatalf("%d strays_killed events, want one", len(evs))
	}
	ev := evs[0]
	sid := h.dbString("SELECT session_id FROM leases WHERE id = ?", id)
	if ev["lease_id"] != id || ev["session_id"] != sid || ev["severity"] != "warning" {
		h.t.Fatalf("strays_killed %v, want lease %s, session %s, warning", ev, id, sid)
	}
	p, _ := ev["payload"].(map[string]any)
	if p["holder_label"] != label || p["class"] != "work" {
		h.t.Errorf("strays_killed payload %v, want holder_label %q and class work", p, label)
	}
	if units, _ := p["units"].([]any); len(units) != 1 || units[0] != unit {
		h.t.Errorf("strays_killed units %v, want [%s]", p["units"], unit)
	}
	if n, _ := p["process_count"].(json.Number).Int64(); n != int64(len(procs)) {
		h.t.Errorf("strays_killed process_count %v, want %d", p["process_count"], len(procs))
	}
	got := map[int]string{}
	listed, _ := p["processes"].([]any)
	for _, raw := range listed {
		pr, _ := raw.(map[string]any)
		pid, _ := pr["pid"].(json.Number).Int64()
		got[int(pid)], _ = pr["comm"].(string)
	}
	for pid, comm := range procs {
		if got[pid] != comm {
			h.t.Errorf("strays_killed processes %v, want pid %d as %q", listed, pid, comm)
		}
	}
	alerts, _ := h.metrics()["alerts"].(map[string]any)
	if n, _ := alerts["strays_killed"].(json.Number).Int64(); n != 1 {
		h.t.Errorf("metrics alerts.strays_killed = %v, want 1", alerts["strays_killed"])
	}
	if stops := c.daemonStops(); !slices.Equal(stops, []string{unit}) {
		h.t.Errorf("the daemon stopped %v, want only %s", stops, unit)
	}
	if got := h.dbInt("SELECT measured FROM usage_receipts WHERE lease_id = ?", id); got != 1 {
		h.t.Errorf("usage receipt measured = %d, want the slice's counters (the slice stays until empty)", got)
	}
	return p
}

func comm(pid int) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// TestStraysOfAScopeRunAreStopped: a --scope run whose command exits leaving a setsid child releases with its
// slice still populated; stray_grace_s later, not before, the daemon stops the scope, the child is gone, the lease
// ends released with usage and one strays_killed names the scope and the child.
// S-16
func TestStraysOfAScopeRunAreStopped(t *testing.T) {
	c := straysCLI(t)
	p := c.run(c.env(), runArgs(append(resources("work", 1, 0, "none"), "--scope", "--label", "stray-scope"),
		[]string{"/bin/sh", "-c", "setsid sleep 1000 </dev/null >/dev/null 2>&1 & exit 0"})...)
	p.wantCode(0)
	id := c.cliLease(nil)
	unit := "hostres-L" + strings.ReplaceAll(id, "-", "") + ".scope"
	u := c.ctl.mustUnit(t, unit)
	c.h.awaitLeaseState(id, "draining/client_release")
	strays := u.members()
	if len(strays) != 1 || comm(strays[0]) != "sleep" {
		t.Fatalf("scope processes %v after the run returned, want the one setsid sleep", strays)
	}

	c.wantStraysKept(u, id, "draining/client_release", 9*time.Second)
	c.h.clk.Advance(time.Second)
	c.ctl.awaitUnitGone(t, unit)
	c.h.awaitLeaseState(id, "released/client_release")
	if state, _, ok := procState(strays[0]); ok && state != "Z" && state != "X" {
		t.Errorf("stray %d still runs (state %s)", strays[0], state)
	}
	c.wantStraysKilled(id, "stray-scope", unit, map[int]string{strays[0]: "sleep"})
}

// TestStraysOfAKilledRunAreStopped: SIGKILL to hostres run leaves its service running; the run's session expires
// peer_exited and the lease drains; stray_grace_s later the daemon stops the service and the lease expires.
// S-16
func TestStraysOfAKilledRunAreStopped(t *testing.T) {
	c := straysCLI(t)
	pl := c.newPayload(payloadSpec{Wait: "never"})
	p := c.run(c.env(), runArgs(append(resources("work", 1, 0, "none"), "--label", "stray-killed-run"), pl.argv())...)
	r := pl.report(p)
	id := c.cliLease(p)
	c.h.wantLease(id, "granted")
	unit := "hostres-L" + strings.ReplaceAll(id, "-", "") + ".service"
	u := c.ctl.mustUnit(t, unit)
	exec := u.main // hostres exec, the unit's first process, supervising the payload
	procs := map[int]string{exec: comm(exec), r.Pid: comm(r.Pid)}
	if procs[exec] == "" || procs[r.Pid] == "" {
		t.Fatalf("no comm for the unit's processes %v", procs)
	}

	p.signal(syscall.SIGKILL)
	p.code()
	c.h.awaitLeaseState(id, "draining/session_expired")
	if len(u.members()) != 2 {
		t.Fatalf("service processes %v after hostres run was killed, want hostres exec and the payload", u.members())
	}
	// The drain begins within 1 s of the kill (pinned rule 11), so 8 s stays short of the grace.
	c.wantStraysKept(u, id, "draining/session_expired", 8*time.Second)
	c.h.clk.Advance(2 * time.Second)
	c.ctl.awaitUnitGone(t, unit)
	c.h.awaitLeaseState(id, "expired/session_expired")
	c.wantStraysKilled(id, "stray-killed-run", unit, procs)
}
