package acceptance_test

// hostres run (S-1 step 3).

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/internal/livewait"
)

// runArgs is `run <flags> -- <payload argv>`.
func runArgs(flags []string, cmd []string) []string {
	return append(append(append([]string{"run"}, flags...), "--"), cmd...)
}

func resources(class string, cpu, mem int, gpu string) []string {
	return []string{"--class", class, "--cpu", strconv.Itoa(cpu), "--mem", strconv.Itoa(mem), "--gpu", gpu}
}

func (h *harness) wantOutcome(id, state, outcome string) {
	h.t.Helper()
	h.awaitLeaseState(id, state)
	if got := h.dbString("SELECT coalesce(outcome, '') FROM leases WHERE id = ?", id); got != outcome {
		h.t.Fatalf("lease %s outcome %q, want %q", id, got, outcome)
	}
}

func wantGrantEnv(t *testing.T, c *cliEnv, r payloadReport, id, class string, cpu, mem int, gpu string) {
	t.Helper()
	threads := strconv.Itoa(max(cpu, 1))
	want := map[string]string{
		"HOSTRES_LEASE": id, "HOSTRES_CPU": strconv.Itoa(cpu), "HOSTRES_MEM_MIB": strconv.Itoa(mem),
		"HOSTRES_GPU": gpu, "HOSTRES_ENDPOINT": c.h.endpoint(), "OMP_NUM_THREADS": threads,
		"OPENBLAS_NUM_THREADS": threads, "MKL_NUM_THREADS": threads, "NUMEXPR_MAX_THREADS": threads,
	}
	if c.h.cfg.Mode == "cgroup" {
		want["HOSTRES_SLICE"] = leaseSlice(class, id)
	} else if v, ok := r.env("HOSTRES_SLICE"); ok {
		t.Errorf("slots mode: payload has HOSTRES_SLICE=%q", v)
	}
	for k, w := range want {
		if got, ok := r.env(k); !ok || got != w {
			t.Errorf("payload env %s = %q (present %v), want %q (FR-44, FR-45)", k, got, ok, w)
		}
	}
}

// wantPeerSession checks that the lease's session is bound to the hostres run process and ends once it is gone.
func (c *cliEnv) wantPeerSession(id string, pid int) {
	h := c.h
	h.t.Helper()
	sid := h.dbString("SELECT session_id FROM leases WHERE id = ?", id)
	if got := h.dbInt("SELECT coalesce(peer_pid, 0) FROM sessions WHERE id = ?", sid); got != int64(pid) {
		h.t.Fatalf("session peer_pid %d, want the hostres run process %d (FR-45)", got, pid)
	}
	h.clk.Advance(time.Second)
	eventually(h.t, "the run session ends once hostres run exits", func() bool {
		return h.sessionState(sid) != "active"
	})
	if got := h.sessionState(sid); got != "closed/client_close" && got != "expired/peer_exited" {
		h.t.Fatalf("session after hostres run: %s", got)
	}
}

func TestRunCgroup(t *testing.T) {
	c := newCLI(t, cgroupMode())
	pl := c.newPayload(payloadSpec{Stdin: true, Wait: "go"})
	extra := []string{"a b", "$HOME", "${PATH}", "--", "--cpu", "", "%n"}
	p := c.start(c.env(), strings.NewReader("from-stdin\n"),
		runArgs(append(resources("work", 2, 256, "none"), "--max-hold", "600", "--label", "acceptance"), pl.argv(extra...))...)
	r := pl.report(p)
	id := c.cliLease(p)
	c.h.wantLease(id, "granted")
	slice := leaseSlice("work", id)
	for file, want := range map[string]string{
		"memory.high": "max", "memory.max": strconv.Itoa(384 << 20), "memory.swap.max": "0",
	} {
		data, err := os.ReadFile(filepath.Join(c.h.host.Dir(), fakehost.SlicePath(slice), file))
		if got := strings.TrimSpace(string(data)); err != nil || got != want {
			t.Errorf("running lease's %s = %q (%v), want %q", file, got, err, want)
		}
	}

	invs := c.ctl.invocations()
	if len(invs) != 1 {
		t.Fatalf("%d systemd-run invocations, want 1", len(invs))
	}
	inv := invs[0]
	if !inv.user || !inv.wait || !inv.pipe || !inv.collect || inv.scope {
		t.Errorf("systemd-run %q: want --user --wait --pipe --collect and no --scope (docs/ARCHITECTURE.md §3)", inv.args)
	}
	if want := "hostres-L" + strings.ReplaceAll(id, "-", "") + ".service"; inv.unit != want {
		t.Errorf("unit %q, want %q (FR-45)", inv.unit, want)
	}
	if inv.slice != slice {
		t.Errorf("slice %q, want the lease slice %q", inv.slice, slice)
	}
	// The unit's first process is hostres exec: it confirmed from inside the slice, then runs the payload as its
	// child and supervises it, so that a death by signal is not systemd's "success" (review 0024 item 2).
	if got := c.h.dbInt("SELECT confirmed_at_ms IS NOT NULL FROM leases WHERE id = ?", id); got != 1 {
		t.Error("the payload started without a confirm (FR-21: hostres exec inside the slice)")
	}
	if pls := c.ctl.placements(); len(pls) != 1 || pls[0].Pid != r.PPid {
		t.Errorf("payload pid %d parent %d, unit's first process %v: want hostres exec to supervise its child", r.Pid, r.PPid, pls)
	}
	if !slices.Equal(r.Argv, extra) {
		t.Errorf("payload argv %q, want %q unchanged", r.Argv, extra)
	}
	wantGrantEnv(t, c, r, id, "work", 2, 256, "none")
	if got := c.h.dbString("SELECT class || ',' || cpu_tokens || ',' || mem_mib || ',' || gpu || ',' || max_hold_s || ',' || holder_label || ',' || tenant FROM leases WHERE id = ?", id); got != "work,2,256,none,600,acceptance,adhoc" {
		t.Errorf("stored request %q", got)
	}
	if p.exited() {
		t.Fatal("hostres run returned while its command still runs")
	}
	c.h.wantLease(id, "granted")

	pl.finish()
	stdout, _ := p.wantCode(0)
	if stdout != "from-stdin\n" {
		t.Errorf("stdout %q, want the payload's copy of stdin", stdout)
	}
	c.h.wantOutcome(id, "released/client_release", "success")
	c.wantPeerSession(id, p.cmd.Process.Pid)
}

func TestRunExitCodeAndOutcome(t *testing.T) {
	for _, m := range []opts{cgroupMode(), slotsMode()} {
		// 75 and 77 from the command are returned as the command's own code.
		for _, code := range []int{1, 7, 75, 77} {
			t.Run(string(m.mode)+"/"+strconv.Itoa(code), func(t *testing.T) {
				c := newCLI(t, m)
				pl := c.newPayload(payloadSpec{Exit: code})
				p := c.run(c.env(), runArgs(resources("prod", 1, 0, "none"), pl.argv())...)
				p.wantCode(code)
				pl.report(nil)
				c.h.wantOutcome(c.cliLease(nil), "released/client_release", "failure")
			})
		}
	}
}

func TestRunSlots(t *testing.T) {
	c := newCLI(t, slotsMode())
	pl := c.newPayload(payloadSpec{Stdin: true, Wait: "go"})
	extra := []string{"a b", "$HOME", "--"}
	p := c.start(c.env(), strings.NewReader("slots-stdin\n"), runArgs(resources("bg", 3, 64, "exclusive"), pl.argv(extra...))...)
	r := pl.report(p)
	id := c.cliLease(p)
	c.h.wantLease(id, "granted")
	wantGrantEnv(t, c, r, id, "bg", 3, 64, "exclusive")
	if !slices.Equal(r.Argv, extra) {
		t.Errorf("payload argv %q, want %q", r.Argv, extra)
	}
	pl.finish()
	if stdout, _ := p.wantCode(0); stdout != "slots-stdin\n" {
		t.Errorf("stdout %q", stdout)
	}
	if n := len(c.ctl.invocations()); n != 0 {
		t.Errorf("slots mode called systemd-run %d times, want a direct run (FR-78)", n)
	}
	c.h.wantOutcome(id, "released/client_release", "success")
	c.wantPeerSession(id, p.cmd.Process.Pid)
}

func TestRunScope(t *testing.T) {
	c := newCLI(t, cgroupMode())
	pl := c.newPayload(payloadSpec{Exit: 3, Stdin: true})
	p := c.start(c.env(), strings.NewReader("scope-stdin\n"),
		runArgs(append(resources("work", 1, 0, "none"), "--scope"), pl.argv("x y"))...)
	stdout, _ := p.wantCode(3)
	r := pl.report(nil)
	id := c.h.dbString("SELECT id FROM leases")
	invs := c.ctl.invocations()
	if len(invs) != 1 || !invs[0].scope || !invs[0].user || invs[0].slice != leaseSlice("work", id) {
		t.Fatalf("systemd-run invocations %+v, want one --user --scope in %s", invs, leaseSlice("work", id))
	}
	if c.h.dbInt("SELECT confirmed_at_ms IS NOT NULL FROM leases WHERE id = ?", id) != 1 {
		t.Error("the scope payload started without a confirm")
	}
	wantGrantEnv(t, c, r, id, "work", 1, 0, "none")
	if stdout != "scope-stdin\n" || !slices.Equal(r.Argv, []string{"x y"}) {
		t.Errorf("stdout %q argv %q", stdout, r.Argv)
	}
	c.h.wantOutcome(id, "released/client_release", "failure")
}

func TestRunWaitsForItsGrant(t *testing.T) {
	c := newCLI(t, cgroupMode())
	holder := c.h.open("client-a", 600, false)
	held := c.h.submit(holder, leaseReq("held", "work", 12, 0, "none"))
	c.h.awaitLeaseState(held, "granted")
	pl := c.newPayload(payloadSpec{})
	endpoint, reads := leaseReadProxy(t, c.h)
	p := c.run(c.env("HOSTRES_ENDPOINT="+endpoint), runArgs(resources("work", 4, 0, "none"), pl.argv())...)
	id := c.cliLease(p)
	c.h.wantLease(id, "queued")
	eventually(t, "hostres run reads its queued lease", func() bool { return reads(id) > 0 })
	if pl.ran() || p.exited() || len(c.ctl.invocations()) != 0 {
		t.Fatal("hostres run started its command before the grant")
	}
	c.h.release(holder, held, "success")
	p.wantCode(0)
	pl.report(nil)
	c.h.wantOutcome(id, "released/client_release", "success")
}

func TestRunWaitTimeout(t *testing.T) {
	for _, timeout := range []int{0, 30} {
		t.Run(strconv.Itoa(timeout), func(t *testing.T) {
			c := newCLI(t, cgroupMode())
			holder := c.h.open("client-a", 600, false)
			held := c.h.submit(holder, leaseReq("held", "work", 12, 0, "none"))
			c.h.awaitLeaseState(held, "granted")
			pl := c.newPayload(payloadSpec{})
			p := c.run(c.env(), runArgs(append(resources("work", 4, 0, "none"),
				"--ttl", "600", "--wait-timeout", strconv.Itoa(timeout)), pl.argv())...)
			id := c.cliLease(p)
			if timeout > 0 {
				c.h.wantLease(id, "queued")
				c.h.clk.Advance(time.Duration(timeout) * time.Second)
			}
			p.wantCode(75)
			c.h.wantLease(id, "timed_out/wait_timeout")
			if pl.ran() || len(c.ctl.invocations()) != 0 {
				t.Fatal("the command ran after a wait timeout")
			}
		})
	}
}

func TestRunRejected(t *testing.T) {
	c := newCLI(t, cgroupMode())
	for _, flags := range [][]string{
		resources("interactive", 1, 0, "none"), // tenant adhoc may not ask for interactive
		resources("work", 13, 0, "none"),       // above the CPU capacity
	} {
		pl := c.newPayload(payloadSpec{})
		c.run(c.env(), runArgs(flags, pl.argv())...).wantCode(65)
		if pl.ran() {
			t.Fatalf("%v: the command ran after lease_rejected", flags)
		}
	}
	if n := c.h.dbInt("SELECT count(*) FROM leases WHERE state = 'rejected'"); n != 2 {
		t.Fatalf("%d rejected leases, want 2 (the daemon decides)", n)
	}
	if n := len(c.ctl.invocations()); n != 0 {
		t.Fatalf("%d systemd-run invocations", n)
	}
}

func TestRunUnreachable(t *testing.T) {
	c := newCLI(t, cgroupMode())
	empty := t.TempDir()
	pl := c.newPayload(payloadSpec{})
	env := c.env("HOSTRES_ENDPOINT=unix://"+filepath.Join(empty, "no.sock"), "XDG_RUNTIME_DIR="+empty)
	c.run(env, runArgs(resources("work", 1, 0, "none"), pl.argv())...).wantCode(69)
	if pl.ran() || len(c.ctl.invocations()) != 0 {
		t.Fatal("the command ran without a daemon")
	}
}

// 77 when the lease is lost before the command starts.
func TestRunLeaseLost(t *testing.T) {
	queued := func(t *testing.T) (*cliEnv, testPayload, *proc, string) {
		c := newCLI(t, cgroupMode())
		holder := c.h.open("client-a", 600, false)
		held := c.h.submit(holder, leaseReq("held", "work", 12, 0, "none"))
		c.h.awaitLeaseState(held, "granted")
		pl := c.newPayload(payloadSpec{})
		p := c.run(c.env(), runArgs(append(resources("work", 4, 0, "none"), "--ttl", "10"), pl.argv())...)
		id := c.cliLease(p)
		c.h.wantLease(id, "queued")
		return c, pl, p, id
	}
	t.Run("revoked while queued", func(t *testing.T) {
		c, pl, p, id := queued(t)
		r := c.h.do(c.h.adm, "POST", "/v1/admin/leases/"+id+"/revoke", "", "revoke-request.schema.json",
			map[string]any{"actor": "cli", "reason_code": "test"}, "lease.schema.json")
		if r.status != 200 {
			t.Fatalf("revoke: %v", r)
		}
		p.wantCode(77)
		if pl.ran() {
			t.Fatal("the command ran")
		}
	})
	t.Run("session expired while queued", func(t *testing.T) {
		c, pl, p, id := queued(t)
		c.h.clk.Advance(10 * time.Second) // past --ttl on the daemon's clock, before any real heartbeat can help
		c.h.awaitLeaseState(id, "cancelled/session_expired")
		p.wantCode(77)
		if pl.ran() {
			t.Fatal("the command ran")
		}
	})
	t.Run("expired between the grant and the start", func(t *testing.T) {
		c := newCLI(t, cgroupMode())
		pl := c.newPayload(payloadSpec{})
		c.ctl.setOnRun(func(msg ctlMsg) { // the unit is requested but has no process yet (S-2a)
			c.h.clk.Advance(10 * time.Second)
			if !livewait.Poll(context.Background(), livenessLimit, func() bool {
				return c.h.dbInt("SELECT count(*) FROM leases WHERE state = 'expired'") > 0
			}) {
				t.Error("the lease did not expire")
			}
		})
		p := c.run(c.env(), runArgs(append(resources("work", 2, 0, "none"), "--ttl", "10"), pl.argv())...)
		p.wantCode(77)
		if pl.ran() {
			t.Fatal("the command ran on a lost lease")
		}
		if n := len(eventsOf(c.h.events(), "lease_confirm_denied")); n != 1 {
			t.Fatalf("%d lease_confirm_denied, want 1: the confirm is the fence", n)
		}
	})
}

// heartbeats. With --ttl 10 a heartbeat is due every few real seconds.
func TestRunHeartbeats(t *testing.T) {
	c := newCLI(t, slotsMode())
	pl := c.newPayload(payloadSpec{Wait: "go"})
	p := c.run(c.env(), runArgs(append(resources("work", 1, 0, "none"), "--ttl", "10"), pl.argv())...)
	pl.report(p)
	id := c.cliLease(p)
	sid := c.h.dbString("SELECT session_id FROM leases WHERE id = ?", id)
	if got := c.h.dbInt("SELECT ttl_s FROM sessions WHERE id = ?", sid); got != 10 {
		t.Fatalf("session ttl_s %d, want --ttl 10", got)
	}
	for range 2 {
		c.h.clk.Advance(6 * time.Second) // 12 s in all: past the TTL unless the heartbeats renew it
		now := c.h.clk.Wall().UnixMilli()
		eventually(t, "a heartbeat from hostres run", func() bool {
			return c.h.dbInt("SELECT last_heartbeat_at_ms FROM sessions WHERE id = ?", sid) == now
		})
	}
	c.h.wantLease(id, "granted")
	pl.finish()
	p.wantCode(0)
	c.h.wantOutcome(id, "released/client_release", "success")
}

// Peer binding through the CLI: a killed hostres run ends its session; the payload's lease stays charged until the
// slice empties (cgroup) or ends at once (slots).
func TestRunKilled(t *testing.T) {
	for _, m := range []opts{cgroupMode(), slotsMode()} {
		t.Run(string(m.mode), func(t *testing.T) {
			c := newCLI(t, m)
			pl := c.newPayload(payloadSpec{Wait: "go"})
			p := c.run(c.env(), runArgs(resources("work", 1, 0, "none"), pl.argv())...)
			pl.report(p)
			id := c.cliLease(p)
			sid := c.h.dbString("SELECT session_id FROM leases WHERE id = ?", id)
			must(t, syscall.Kill(p.cmd.Process.Pid, syscall.SIGKILL))
			<-p.done
			c.h.clk.Advance(time.Second)
			eventually(t, "peer_exited", func() bool { return c.h.sessionState(sid) == "expired/peer_exited" })
			if m.mode == "cgroup" {
				c.h.awaitLeaseState(id, "draining/session_expired")
				pl.finish()
			}
			c.h.awaitLeaseState(id, "expired/session_expired")
		})
	}
}

// 2 on invalid flags, with nothing created.
func TestRunInvalidFlags(t *testing.T) {
	c := newCLI(t, slotsMode())
	pl := c.newPayload(payloadSpec{})
	good := resources("work", 1, 0, "none")
	var cases [][]string
	for _, bad := range [][]string{
		{"--bogus"}, {"--gpu", "shared"}, {"--cpu", "abc"}, {"--cpu", "-1"}, {"--mem", "-5"}, {"--class", "urgent"},
		{"--wait-timeout", "soon"}, {"--ttl", "5"},
		{"--cpu", "0", "--mem", "0", "--gpu", "none"}, // no resource at all (lease-request.schema.json)
	} {
		cases = append(cases, runArgs(append(slices.Clone(good), bad...), pl.argv()))
	}
	cases = append(cases, []string{"run"}, append([]string{"run"}, good...),
		append(append([]string{"run"}, good...), "--"), runArgs(good, []string{""}))
	for _, args := range cases {
		c.run(c.env(), args...).wantCode(2)
	}
	if pl.ran() {
		t.Fatal("a command with invalid flags ran")
	}
	if n := c.h.dbInt("SELECT count(*) FROM leases"); n != 0 {
		t.Fatalf("%d lease rows from invalid invocations", n)
	}
	// Control: the same flags without the bad one run.
	c.run(c.env(), runArgs(good, pl.argv())...).wantCode(0)
}

// countingSocket accepts and counts connections: a daemon that must not be called.
func countingSocket(t *testing.T) (endpoint string, n *atomic.Int64) {
	t.Helper()
	dir, err := os.MkdirTemp("", "hr5n")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "count.sock")
	ln, err := net.Listen("unix", path)
	must(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	n = new(atomic.Int64)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			_ = conn.Close()
		}
	}()
	return "unix://" + path, n
}

func inheritedEnv(c *cliEnv, endpoint, id string, cpu, mem int, gpu string) []string {
	return c.env("HOSTRES_ENDPOINT="+endpoint, "HOSTRES_LEASE="+id, "HOSTRES_CPU="+strconv.Itoa(cpu),
		"HOSTRES_MEM_MIB="+strconv.Itoa(mem), "HOSTRES_GPU="+gpu, "OUTER=kept")
}

// under an inherited lease there is never a daemon call.
func TestRunInherited(t *testing.T) {
	const lease = "0193a5c0-0000-7000-8000-000000000001"
	over := map[string]struct {
		inheritedGPU string
		flags        []string
	}{
		"S-1 step 3":  {"none", []string{"--gpu", "exclusive"}},
		"more cpu":    {"exclusive", resources("work", 9, 0, "none")},
		"more memory": {"exclusive", resources("work", 1, 5000, "none")},
	}
	for name, tc := range over {
		t.Run(name+" exits 65", func(t *testing.T) {
			c := newCLI(t, cgroupMode())
			ep, calls := countingSocket(t)
			pl := c.newPayload(payloadSpec{})
			c.run(inheritedEnv(c, ep, lease, 8, 4096, tc.inheritedGPU), runArgs(tc.flags, pl.argv())...).wantCode(65)
			if pl.ran() || calls.Load() != 0 || len(c.ctl.invocations()) != 0 {
				t.Fatalf("ran %v, daemon connections %d, systemd-run %d; want none", pl.ran(), calls.Load(), len(c.ctl.invocations()))
			}
		})
	}
	covered := map[string]struct {
		inheritedGPU string
		flags        []string
	}{
		"smaller":                {"none", resources("work", 2, 100, "none")},
		"equal":                  {"exclusive", resources("prod", 8, 4096, "exclusive")},
		"S-1b only the gpu flag": {"exclusive", []string{"--gpu", "exclusive"}},
	}
	for name, tc := range covered {
		t.Run(name+" runs in place", func(t *testing.T) {
			c := newCLI(t, cgroupMode())
			ep, calls := countingSocket(t)
			pl := c.newPayload(payloadSpec{Exit: 5, Stdin: true})
			p := c.start(inheritedEnv(c, ep, lease, 8, 4096, tc.inheritedGPU), strings.NewReader("in-place\n"),
				runArgs(tc.flags, pl.argv("z w"))...)
			stdout, _ := p.wantCode(5)
			r := pl.report(nil)
			for k, want := range map[string]string{"HOSTRES_LEASE": lease, "HOSTRES_CPU": "8", "HOSTRES_MEM_MIB": "4096",
				"HOSTRES_GPU": tc.inheritedGPU, "HOSTRES_ENDPOINT": ep, "OUTER": "kept"} {
				if got, _ := r.env(k); got != want {
					t.Errorf("env %s = %q, want the inherited %q", k, got, want)
				}
			}
			if stdout != "in-place\n" || !slices.Equal(r.Argv, []string{"z w"}) {
				t.Errorf("stdout %q argv %q", stdout, r.Argv)
			}
			if calls.Load() != 0 || len(c.ctl.invocations()) != 0 {
				t.Errorf("daemon connections %d, systemd-run %d; want none", calls.Load(), len(c.ctl.invocations()))
			}
		})
	}
	t.Run("malformed inheritance exits 2", func(t *testing.T) {
		c := newCLI(t, cgroupMode())
		ep, calls := countingSocket(t)
		pl := c.newPayload(payloadSpec{})
		c.run(inheritedEnv(c, ep, "not-a-lease", 8, 4096, "none"), runArgs(resources("work", 1, 0, "none"), pl.argv())...).wantCode(2)
		if pl.ran() || calls.Load() != 0 {
			t.Fatalf("ran %v, daemon connections %d", pl.ran(), calls.Load())
		}
	})
}

// S-1 against the daemon: a wrapper inside W exits 65, I stays queued and is granted when W is released.
func TestS1NestedRunExits65(t *testing.T) {
	c := newCLI(t, cgroupMode())
	h := c.h
	f := h.open("client-a", 600, false)
	w := h.submit(f, leaseReq("W", "work", 8, 0, "none"))
	h.awaitLeaseState(w, "granted")
	v := h.open("client-c", 600, false)
	i := h.submit(v, leaseReq("I", "interactive", 6, 6144, "exclusive"))
	h.wantLease(i, "queued")
	pl := c.newPayload(payloadSpec{})
	env := inheritedEnv(c, h.endpoint(), w, 8, 0, "none")
	c.run(env, runArgs([]string{"--gpu", "exclusive"}, pl.argv())...).wantCode(65)
	if pl.ran() || h.dbInt("SELECT count(*) FROM leases") != 2 || h.dbInt("SELECT count(*) FROM sessions") != 2 {
		t.Fatal("the nested run ran its command, or added a session or lease")
	}
	h.wantLease(w, "granted")
	h.wantLease(i, "queued")
	h.release(f, w, "failure")
	h.awaitLeaseState(i, "granted")
}
