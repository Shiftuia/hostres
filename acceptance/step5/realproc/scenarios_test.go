//go:build realproc && linux

package realproc_test

// Real-host scenarios: S-2a, S-2b and S-15 step 3 with real systemd, S-1 step 3 with hostres run, then
// hostres run, peer binding and the 1 s grant latency bound. "hostres.service installed, health ok" is verified on the host.

import (
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestRealS2a: expiry before confirm. The late unit re-creates the slice, and its confirm is denied.
func TestRealS2a(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 10)
	l := h.acquire(f, "work", 2, 0)
	g := h.open("adhoc", 600)
	m := h.submit(g, "work", 11, 0, "none")
	if got := h.state(m.id); got != "queued" {
		t.Fatalf("M is %s", got)
	}
	h.eventually(wait, "F expires and L ends", func() bool { return h.state(l.id) == "expired/session_expired" })
	h.eventually(wait, "M granted", func() bool { return h.state(m.id) == "granted" })

	marker := filepath.Join(h.dir, "entered")
	u := h.startUnit(l, hostresBin, "exec", "--", "/usr/bin/touch", marker)
	code, out := u.wait(t)
	if code != 77 || exists(marker) {
		t.Fatalf("hostres exec on the expired lease: exit %d, payload ran %v, want 77 and no payload\n%s", code, exists(marker), out)
	}
	if h.confirmed(l.id) || h.events("lease_confirm_denied", l.id) != 1 {
		t.Fatalf("want no confirmed_at and one lease_confirm_denied")
	}
}

// TestRealS2b: confirm before expiry, then drain until the slice empties.
func TestRealS2b(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 10)
	l := h.acquire(f, "work", 2, 0)
	g := h.open("adhoc", 600)
	m := h.submit(g, "work", 11, 0, "none")
	stop := filepath.Join(h.dir, "stop")
	u := h.startUnit(l, hostresBin, "exec", "--", "/bin/sh", "-c", waitFor(stop))
	h.eventually(wait, "confirm", func() bool { return h.confirmed(l.id) })
	h.eventually(wait, "L draining", func() bool { return h.state(l.id) == "draining/session_expired" })
	if got := h.state(m.id); got != "queued" {
		t.Fatalf("M is %s while L drains", got)
	}
	view := h.ok("GET", "/v1/leases/"+m.id, g.secret, nil)
	reasons, _ := view["wait"].(map[string]any)["reasons"].([]any)
	first, _ := reasons[0].(map[string]any)
	if blocked, _ := first["blocked_by"].([]any); first["reason"] != "cpu_capacity" || !slices.Contains(blocked, any(l.id)) {
		t.Fatalf("M waits %v, want cpu_capacity blocked by L", first)
	}

	touch(t, stop)
	if code, out := u.wait(t); code != 0 {
		t.Fatalf("payload unit: exit %d\n%s", code, out)
	}
	// The slice emptied no later than now; slice-empty detection has 1 s, the extra second covers a loaded host.
	h.eventually(2*time.Second, "L expired once empty", func() bool { return h.state(l.id) == "expired/session_expired" })
	h.eventually(wait, "M granted", func() bool { return h.state(m.id) == "granted" })
	done := h.ok("GET", "/v1/leases/"+l.id, f.secret, nil)
	if usage, _ := done["usage"].(map[string]any); usage["measured"] != true {
		t.Fatalf("usage %v, want measured from the real slice", usage)
	}
}

// TestRealS15Step3: the slice vanishes while the daemon is down and the client's unit re-creates it with
// defaults. The confirm answers 503 until phase B has restored and verified the limits.
func TestRealS15Step3(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	l := h.acquire(f, "work", 2, 512)
	h.stop()
	if out, err := systemctl("stop", l.slice); err != nil {
		t.Fatalf("stop %s: %v %s", l.slice, err, out)
	}
	h.down.Store(true)
	h.start()

	marker, stop := filepath.Join(h.dir, "entered"), filepath.Join(h.dir, "stop")
	u := h.startUnit(l, hostresBin, "exec", "--", "/bin/sh", "-c", "touch '"+marker+"'; "+waitFor(stop))
	h.eventually(wait, "the unit re-creates the slice", func() bool {
		out, _ := systemctl("is-active", l.slice)
		return strings.TrimSpace(out) == "active"
	})
	// hostres exec retries its confirm on the real clock, so real time is the behaviour here: it is still
	// waiting 3 s on, and a give-up fails at once instead of after the 3 s.
	giveUp := time.NewTimer(3 * time.Second)
	defer giveUp.Stop()
	select {
	case <-u.done:
		t.Fatalf("hostres exec gave up within 3 s: exit %d\n%s", u.code, u.out)
	case <-giveUp.C:
	}
	if h.confirmed(l.id) || exists(marker) || h.events("lease_confirm_denied", l.id) != 0 {
		t.Fatalf("confirmed %v, payload ran %v before verification", h.confirmed(l.id), exists(marker))
	}
	if got, err := cgroupFile(l.slice, "memory.high"); err == nil && got != "max" {
		t.Fatalf("re-created slice memory.high = %s, want the default", got)
	}
	// A finite runtime limit stands in for the previous daemon's settings during recovery.
	if out, err := systemctl("set-property", "--runtime", l.slice, "MemoryHigh=512M"); err != nil {
		t.Fatalf("seed the finite MemoryHigh: %v %s", err, out)
	}
	wantDBusMemoryHigh(t, l.slice, 512<<20)
	h.eventually(5*time.Second, "the legacy memory.high limit in cgroupfs", func() bool {
		got, err := cgroupFile(l.slice, "memory.high")
		return err == nil && got == strconv.Itoa(512<<20)
	})
	h.ok("POST", "/v1/sessions/"+f.id+"/heartbeat", f.secret, map[string]any{})
	h.ok("GET", "/v1/leases/"+l.id, f.secret, nil)

	h.down.Store(false)
	h.eventually(25*time.Second, "payload entry within the 30 s retry window", func() bool { return exists(marker) })
	if !h.confirmed(l.id) {
		t.Fatal("payload ran without confirmed_at")
	}
	wantDBusMemoryHigh(t, l.slice, math.MaxUint64)
	for file, want := range map[string]string{"cpu.weight": "200",
		"memory.high": "max", "memory.max": strconv.Itoa(768 << 20)} {
		if got, err := cgroupFile(l.slice, file); err != nil || got != want {
			t.Errorf("%s = %q (%v), want %s", file, got, err, want)
		}
	}
	touch(t, stop)
	if code, out := u.wait(t); code != 0 {
		t.Fatalf("unit: exit %d\n%s", code, out)
	}
}

// TestRealS1RunInsideLease: S-1 step 3, a wrapper inside W asks for the GPU through hostres run.
func TestRealS1RunInsideLease(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	w := h.acquire(f, "work", 8, 0)
	v := h.open("client-c", 600)
	i := h.submit(v, "interactive", 6, 0, "exclusive")
	if got := h.state(i.id); got != "queued" {
		t.Fatalf("I is %s, want queued (the pilot host has a GPU)", got)
	}
	marker := filepath.Join(h.dir, "nested")
	u := h.startUnit(w, hostresBin, "exec", "--", hostresBin, "run", "--gpu", "exclusive", "--", "/usr/bin/touch", marker)
	code, out := u.wait(t)
	if code != 65 || exists(marker) || h.dbInt("SELECT count(*) FROM leases") != 2 {
		t.Fatalf("nested hostres run: exit %d, ran %v, want 65, no command and no new lease\n%s", code, exists(marker), out)
	}
	h.ok("POST", "/v1/leases/"+w.id+"/release", f.secret, map[string]any{"outcome": "failure"})
	h.eventually(wait, "I granted", func() bool { return h.state(i.id) == "granted" })
}

// hostresRun builds a `hostres run` command against this test's daemon, in the caller's real user session.
func (h *harness) hostresRun(args ...string) *exec.Cmd {
	cmd := exec.Command(hostresBin, append([]string{"run"}, args...)...)
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "HOSTRES_") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, "HOSTRES_ENDPOINT="+h.endpoint())
	return cmd
}

// lastLease is the lease hostres run just submitted; its slice is recorded for cleanup.
func (h *harness) lastLease() lease {
	h.t.Helper()
	id := h.dbString("SELECT id FROM leases ORDER BY seq DESC LIMIT 1")
	class := h.dbString("SELECT class FROM leases WHERE id = ?", id)
	l := lease{id: id, class: class, slice: leaseSlice(class, id)}
	ownUnits[l.slice] = true
	ownUnits["hostres-L"+strings.ReplaceAll(id, "-", "")+".service"] = true
	return l
}

// TestRealRun: hostres run with the real systemd-run: placement, environment, argv, stdin and exit status.
func TestRealRun(t *testing.T) {
	h := newHarness(t)
	script := `printf '[%s]\n' "$1"; cat /proc/self/cgroup; echo "lease=$HOSTRES_LEASE threads=$OMP_NUM_THREADS"; cat; exit 7`
	cmd := h.hostresRun("--class", "work", "--cpu", "2", "--mem", "256", "--",
		"/bin/sh", "-c", script, "sh", "$HOME ${PATH} %n a  b")
	cmd.Stdin = strings.NewReader("from-stdin\n")
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 7 {
		t.Fatalf("hostres run: %v, want exit 7\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	l := h.lastLease()
	unitName := "hostres-L" + strings.ReplaceAll(l.id, "-", "") + ".service"
	for _, want := range []string{"[$HOME ${PATH} %n a  b]\n", "/" + l.slice + "/" + unitName,
		"lease=" + l.id + " threads=2", "from-stdin"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout.String())
		}
	}
	if !h.confirmed(l.id) {
		t.Error("no confirmed_at")
	}
	h.eventually(wait, "released", func() bool { return h.state(l.id) == "released/client_release" })
	if got := h.dbString("SELECT outcome FROM leases WHERE id = ?", l.id); got != "failure" {
		t.Errorf("outcome %q", got)
	}
	h.eventually(5*time.Second, "the failed unit is collected (--collect)", func() bool {
		out, _ := systemctl("show", "--property=LoadState", unitName)
		return strings.TrimSpace(out) == "LoadState=not-found"
	})
}

func TestRealRunScope(t *testing.T) {
	h := newHarness(t)
	if !insideUserManager() {
		t.Skip("the test runs outside user@.service; the user manager cannot move it into a scope")
	}
	cmd := h.hostresRun("--class", "work", "--cpu", "1", "--scope", "--", "/bin/cat", "/proc/self/cgroup")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("hostres run --scope: %v\n%s", err, out)
	}
	l := h.lastLease()
	if !strings.Contains(string(out), "/"+l.slice+"/") || !h.confirmed(l.id) {
		t.Fatalf("scope payload cgroup %q, confirmed %v, want under %s", out, h.confirmed(l.id), l.slice)
	}
}

// TestRealPeerExit: peer binding with a real pidfd. A killed hostres run ends its session within 1 s; its unit keeps
// running and the lease drains until it exits.
func TestRealPeerExit(t *testing.T) {
	h := newHarness(t)
	stop := filepath.Join(h.dir, "stop")
	cmd := h.hostresRun("--class", "work", "--cpu", "1", "--", "/bin/sh", "-c", waitFor(stop))
	must(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	h.eventually(wait, "lease submitted", func() bool { return h.dbInt("SELECT count(*) FROM leases") == 1 })
	l := h.lastLease()
	h.eventually(wait, "confirm", func() bool { return h.confirmed(l.id) })
	sid := h.dbString("SELECT session_id FROM leases WHERE id = ?", l.id)
	must(t, cmd.Process.Signal(syscall.SIGKILL))
	_ = cmd.Wait()
	h.eventually(1500*time.Millisecond, "session expired(peer_exited) within 1 s", func() bool {
		return h.dbString("SELECT state || coalesce('/' || end_reason, '') FROM sessions WHERE id = ?", sid) == "expired/peer_exited"
	})
	if got := h.state(l.id); got != "draining/session_expired" {
		t.Fatalf("lease %s while its unit runs", got)
	}
	touch(t, stop)
	h.eventually(3*time.Second, "lease ended once the slice emptied", func() bool {
		return h.state(l.id) == "expired/session_expired"
	})
}

// TestRealRunSignalDeath: real systemd calls a service killed by SIGHUP, SIGINT or SIGTERM successful. hostres
// run must still exit 128+N and release `failure` (review 0024 item 2).
func TestRealRunSignalDeath(t *testing.T) {
	for name, sig := range map[string]syscall.Signal{"HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "TERM": syscall.SIGTERM} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			out, err := h.hostresRun("--class", "work", "--cpu", "1", "--",
				"/bin/sh", "-c", `kill -s "$1" $$; exit 0`, "sh", name).CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 128+int(sig) {
				t.Fatalf("hostres run: %v, want exit %d\n%s", err, 128+int(sig), out)
			}
			l := h.lastLease()
			h.eventually(wait, "released", func() bool { return h.state(l.id) == "released/client_release" })
			if got := h.dbString("SELECT outcome FROM leases WHERE id = ?", l.id); got != "failure" {
				t.Errorf("outcome %q", got)
			}
		})
	}
}

// TestRealRunSignals: Ctrl-C stops the real unit and exits 130; SIGTERM reaches the command, whose status
// hostres run returns (review 0024 item 3).
func TestRealRunSignals(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
		want int
	}{{"Ctrl-C", syscall.SIGINT, 130}, {"SIGTERM", syscall.SIGTERM, 7}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			ready := filepath.Join(h.dir, "ready")
			cmd := h.hostresRun("--class", "work", "--cpu", "1", "--", "/bin/sh", "-c",
				"trap 'exit 7' TERM; touch '"+ready+"'; "+waitFor(filepath.Join(h.dir, "never")))
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			must(t, cmd.Start())
			done := make(chan struct{})
			go func() { defer close(done); _ = cmd.Wait() }()
			t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-done })
			h.eventually(wait, "the command runs", func() bool { return exists(ready) })
			l := h.lastLease()
			target := cmd.Process.Pid
			if tc.sig == syscall.SIGINT {
				target = -target // the terminal signals the foreground process group
			}
			must(t, syscall.Kill(target, tc.sig))
			select {
			case <-done:
			case <-time.After(wait):
				t.Fatal("hostres run did not exit")
			}
			if got := cmd.ProcessState.ExitCode(); got != tc.want {
				t.Fatalf("exit %d, want %d\n%s", got, tc.want, stderr.String())
			}
			unitName := "hostres-L" + strings.ReplaceAll(l.id, "-", "") + ".service"
			h.eventually(wait, "the unit is gone", func() bool {
				out, _ := systemctl("show", "--property=LoadState", unitName)
				return strings.TrimSpace(out) == "LoadState=not-found"
			})
			h.eventually(wait, "released", func() bool { return h.state(l.id) == "released/client_release" })
			if got := h.dbString("SELECT outcome FROM leases WHERE id = ?", l.id); got != "failure" {
				t.Errorf("outcome %q", got)
			}
		})
	}
}

// TestRealGrantLatency: fitting enqueue to granted reply under 1 s with real systemd.
func TestRealGrantLatency(t *testing.T) {
	h := newHarness(t)
	s := h.open("adhoc", 600)
	var worst time.Duration
	for n := range 20 {
		start := time.Now()
		l := h.submit(s, "work", 1, 64, "none") // the reply follows the preparation's outcome
		took := time.Since(start)
		worst = max(worst, took)
		if got := h.state(l.id); got != "granted" {
			t.Fatalf("submit %d: %s", n, got)
		}
		h.ok("POST", "/v1/leases/"+l.id+"/release", s.secret, map[string]any{"outcome": "success"})
	}
	t.Logf("slowest of 20 grants: %v", worst)
	if worst >= time.Second {
		t.Errorf("enqueue to granted reply took %v, want < 1 s (NFR-7)", worst)
	}
}
