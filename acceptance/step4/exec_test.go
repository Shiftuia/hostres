package acceptance_test

// hostres exec's own rules (argv, env, the binary), the cgroup grant and slice shape, and the
// seam rule: its hook works, and a whole lease life uses every port, with cgroupfs and the designated procfs reads allowed inside a write transaction.

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/cli"
	"github.com/Shiftuia/hostres/store"
)

// TestExecArgvAndEnv: exit 2 for bad argv or a missing or malformed HOSTRES_LEASE, before any daemon call and
// without exec; 77 for a confirm on an unknown lease.
func TestExecArgvAndEnv(t *testing.T) {
	h := newHarness(t)
	p := newProxy(t, h)
	env := func(lease string) []string {
		out := []string{"PATH=" + os.Getenv("PATH"), "HOSTRES_ENDPOINT=" + p.endpoint()}
		if lease != "" {
			out = append(out, "HOSTRES_LEASE="+lease)
		}
		return out
	}
	unknown := "0193a5c0-0000-7000-8000-00000000beef"
	for _, c := range []struct {
		name string
		args []string
		env  []string
	}{
		{"no --", []string{"cli"}, env(unknown)},
		{"nothing after --", []string{"--"}, env(unknown)},
		{"no argv", nil, env(unknown)},
		{"HOSTRES_LEASE missing", []string{"--", "cli"}, env("")},
		{"HOSTRES_LEASE not a UUID", []string{"--", "cli"}, env("L1234")},
	} {
		rec := &execRecorder{}
		code := cli.Exec(ctxT(t), cli.ExecOptions{Args: c.args, Env: c.env, Clock: h.clk.as(clientOwner), Exec: rec.exec})
		if code != 2 || rec.n() != 0 {
			t.Fatalf("%s: exit %d, %d execs; want 2 and none", c.name, code, rec.n())
		}
	}
	p.mu.Lock()
	sent := len(p.log)
	p.mu.Unlock()
	if sent != 0 {
		t.Fatalf("bad argv or env sent %d daemon requests, want 0", sent)
	}
	code, rec := h.runExec(env(unknown), "cli")
	if code != 77 || rec.n() != 0 {
		t.Fatalf("confirm of an unknown lease: exit %d, %d execs; want 77 (unknown_lease) and none", code, rec.n())
	}
}

// TestExecBinary: the static binary has the exec subcommand: `hostres exec` with bad env exits 2 and never
// starts cmd.
func TestExecBinary(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "hostres")
	build := exec.Command("go", "build", "-o", bin, "./cmd/hostres")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/hostres: %v\n%s", err, out)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	cmd := exec.Command(bin, "exec", "--", "touch", marker)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")} // no HOSTRES_LEASE
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 2 {
		t.Fatalf("hostres exec without HOSTRES_LEASE: %v, want exit 2", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("cmd ran although hostres exec failed")
	}
}

// TestCgroupGrantAndSliceShape: class slices at start, lease slice name and properties, the grant record and env,
// health and status in cgroup mode.
func TestCgroupGrantAndSliceShape(t *testing.T) {
	h := newHarness(t)
	for name, w := range map[string]uint64{"res.slice": 400, "res-interactive.slice": 1000, "res-prod.slice": 300,
		"res-work.slice": 100, "res-bg.slice": 0} { // bg: CPUWeight=idle, which D-Bus carries as 0
		u, ok := h.host.unitProps(name)
		if !ok || u.cpuWeight != w {
			t.Fatalf("class slice %s: %+v (present %v), want CPUWeight %d", name, u, ok, w)
		}
	}
	hl := h.health()
	if str(t, hl, "status") != "ok" || hl["recovering"] != false {
		t.Fatalf("health of a fresh cgroup daemon on healthy fakes: %s, want ok", dump(hl))
	}
	for _, c := range []string{"db_writable", "dbus_reachable", "mode_prerequisites", "class_slices_present", "recovery_done"} {
		if healthCheck(t, hl, c) != "ok" {
			t.Fatalf("health check %s = %q, want ok", c, healthCheck(t, hl, c))
		}
	}
	st := h.status()
	if num(t, st, "psi", "cpu_some_avg10_bp") != 150 || num(t, st, "psi", "mem_some_avg10_bp") != 25 {
		t.Fatalf("status.psi %v, want 150/25 bp from /proc/pressure", st["psi"])
	}
	if get(st, "capacity", "gpu", "lock_delay_until") != nil {
		t.Fatal("lock_delay_until must be null in cgroup mode")
	}

	f := h.open("client-b", 600)
	for _, c := range []struct {
		class    string
		cpu, mem int
		gpu      string
		weight   int64
		memMax   uint64
		threads  string
	}{
		{"prod", 4, 12288, "exclusive", 400, 18432 * mib, "4"},
		{"work", 0, 1001, "none", 100, 1502 * mib, "1"},
		{"bg", 1, 0, "none", 100, unset, "1"},
	} {
		mark := h.host.mark()
		r := h.submit(f, leaseReq("shape-"+c.class, c.class, c.cpu, c.mem, c.gpu))
		if r.status != http.StatusCreated || r.obj["state"] != "granted" {
			t.Fatalf("submit that fits: %v, want 201 granted after its preparation (README pinned rule 3)", r)
		}
		L := str(t, r.obj, "lease_id")
		g := obj(t, r.obj, "grant")
		slice := leaseSlice(c.class, L)
		if g["mode"] != "cgroup" || g["slice"] != slice || num(t, g, "cpu_weight") != c.weight {
			t.Fatalf("grant %s: want slice %s, cpu_weight %d", dump(g), slice, c.weight)
		}
		env := obj(t, g, "env")
		if env["HOSTRES_SLICE"] != slice || env["HOSTRES_LEASE"] != L || env["HOSTRES_CPU"] != strconv.Itoa(c.cpu) ||
			env["HOSTRES_MEM_MIB"] != strconv.Itoa(c.mem) || env["HOSTRES_GPU"] != c.gpu || env["OMP_NUM_THREADS"] != c.threads ||
			env["HOSTRES_ENDPOINT"] != h.endpoint() {
			t.Fatalf("grant env %s does not match the request and slice", dump(env))
		}
		if c.mem > 0 && (num(t, g, "mem_high_mib") != int64(c.mem) || uint64(num(t, g, "mem_max_mib"))*mib != c.memMax) {
			t.Fatalf("grant memory fields %v/%v, want %d/%d MiB", g["mem_high_mib"], g["mem_max_mib"], c.mem, c.memMax/mib)
		}
		if c.mem == 0 && (g["mem_high_mib"] != nil || g["mem_max_mib"] != nil) {
			t.Fatalf("mem_mib 0: memory limits must be null: %s", dump(g))
		}
		starts := h.host.callsSince(mark, "StartTransientUnit", slice)
		if len(starts) != 1 {
			t.Fatalf("StartTransientUnit calls for %s = %d, want one", slice, len(starts))
		}
		if got, sent := starts[0].props["MemoryHigh"]; sent && got != unset {
			t.Errorf("%s StartTransientUnit MemoryHigh = %v (%T), want omitted or D-Bus uint64 infinity", slice, got, got)
		}
		u, ok := h.host.unitProps(slice)
		if !ok || u.cpuWeight != uint64(c.weight) || u.memHigh != unset || u.memMax != c.memMax || u.memSwapMax != 0 {
			t.Errorf("slice %s on the user manager: %+v, want CPUWeight %d, MemoryHigh=infinity, MemoryMax=%d, MemorySwapMax=0", slice, u, c.weight, c.memMax)
		}
		maxFile := "max"
		if c.memMax != unset {
			maxFile = strconv.FormatUint(c.memMax, 10)
		}
		for file, want := range map[string]string{"memory.high": "max", "memory.max": maxFile, "memory.swap.max": "0"} {
			if got := h.host.cgroupFile(slice, file); got != want {
				t.Errorf("%s %s = %q, want %q", slice, file, got, want)
			}
		}
		if !h.verifiedInThisStart(L) {
			t.Fatal("the grant commit did not record the slice verified (verified_epoch)")
		}
		ok2xx(t, h.release(f, L, "success"), "release")
	}
}

// The writer owns cgroupfs, meminfo and pinned placement reads, so they may run inside Store.Write. The other guarded ports still fail the seam check.
// INV-9
func TestSeamRuleHook(t *testing.T) {
	h := newHarness(t)
	h.host.mu.Lock()
	h.host.selfTest = true
	h.host.mu.Unlock()
	defer func() {
		h.host.mu.Lock()
		h.host.selfTest, h.host.violations = false, nil
		h.host.mu.Unlock()
	}()
	ctx := context.Background()
	if _, err := (procFS{h.host}).Open("meminfo"); err != nil {
		t.Fatal(err)
	}
	err := h.st.Write(ctx, func(store.Tx) error {
		_, _ = (procFS{h.host}).Open("meminfo")
		_, _ = (procFS{h.host}).Open(strconv.Itoa(selfPID) + "/cgroup") // unpinned
		_, _ = (cgroupFS{h.host}).Open("init.scope/cgroup.procs")
		_, _ = (fakeSystemd{h.host}).ListUnits(ctx)
		_, _, _ = (fakePidWatcher{h.host}).Open(mgrPID, mgrTicks)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h.host.mu.Lock()
	v := append([]string(nil), h.host.violations...)
	h.host.mu.Unlock()
	if len(v) != 3 || !strings.HasPrefix(v[0], "ProcFS.") || !strings.HasPrefix(v[1], "Systemd.") || !strings.HasPrefix(v[2], "PidWatcher.") {
		t.Fatalf("violations %v: want only ProcFS, Systemd and PidWatcher inside the transaction", v)
	}
}

// TestLeaseLifecyclePortBoundaries: one lease life on the fakes, a restart included, uses every port, and
// the seam rule (which fails the test from inside guard) never fires. With the writer blocked by a held D-Bus
// call the heartbeat would hang: S-3 step 3 checks that.
func TestLeaseLifecyclePortBoundaries(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 512, "none"))
	L := str(t, l, "lease_id")
	slice := h.placeIn(l, "client-a-run.service")
	callerReads := h.host.countProcReads(strconv.Itoa(selfPID) + "/cgroup")
	if code, _ := h.runExec(grantEnv(t, l, ""), "cli"); code != 0 {
		t.Fatalf("confirm: exit %d", code)
	}
	if h.host.countProcReads(strconv.Itoa(selfPID)+"/cgroup") <= callerReads {
		t.Fatal("the confirm did not read the caller's cgroup from ProcFS")
	}
	if r := h.release(f, L, "success"); r.obj["state"] != "draining" {
		t.Fatalf("release: %v", r)
	}
	mark := h.host.mark()
	h.host.unitExits(slice, "client-a-run.service")
	h.awaitState(f, L, "released")
	if len(h.host.cgReadsSince(mark, slicePath(slice)+"/memory.peak")) != 1 {
		t.Fatal("the receipt was not read from CgroupFS once")
	}
	h.restart(time.Second)
	if len(h.host.callsSince(mark, "ListUnits", "")) == 0 {
		t.Fatal("phase B did not list units through the Systemd port")
	}
	h.host.mu.Lock()
	v := append([]string(nil), h.host.violations...)
	h.host.mu.Unlock()
	if len(v) != 0 {
		t.Fatalf("port calls inside write transactions: %v", v)
	}
}
