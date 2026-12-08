package acceptance_test

// Running the real hostres binary against the in-process daemon (step-5 pinned rules).

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/internal/livewait"
)

var (
	buildOnce sync.Once
	buildPath string
	buildErr  string
)

// hostresBin builds cmd/hostres once.
func hostresBin(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		dir, err := os.MkdirTemp("", "hr5bin")
		if err != nil {
			buildErr = err.Error()
			return
		}
		buildDir = dir
		buildPath = filepath.Join(dir, "hostres")
		cmd := exec.Command("go", "build", "-o", buildPath, "./cmd/hostres")
		cmd.Dir = "../.."
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = err.Error() + "\n" + string(out)
		}
	})
	if buildErr != "" {
		t.Fatalf("go build ./cmd/hostres: %s", buildErr)
	}
	return buildPath
}

// controlServer is the test's side of the fake systemd-run and systemctl, the fake user manager: it records
// invocations, tracks the units' processes and keeps the fake cgroup tree.
type controlServer struct {
	sock   string
	binDir string // holds the fake systemd-run and systemctl; first on the CLI's PATH

	closing chan struct{}
	wg      sync.WaitGroup

	mu       sync.Mutex
	runs     []runInvocation
	units    []ctlMsg    // placements
	live     []*liveUnit // every unit placed, ended ones included
	calls    [][]string  // systemctl invocations
	problems []string
	// daemonStops are the units the daemon stopped over the fake D-Bus (S-16).
	daemonStops []string
	onRun       func(ctlMsg) // runs before the unit is started
	onPlace     func(ctlMsg) // runs once the unit's first process is placed, before it may exec its command
}

func newControlServer(t *testing.T, h *harness) *controlServer {
	t.Helper()
	dir, err := os.MkdirTemp("", "hr5ctl")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	c := &controlServer{sock: filepath.Join(dir, "c.sock"), binDir: dir, closing: make(chan struct{})}
	self, err := os.Executable()
	must(t, err)
	for _, name := range []string{"systemd-run", "systemctl"} {
		script := "#!/bin/sh\n" + helperEnv + "=" + name + " " + controlEnv + "='" + c.sock + "' exec '" + self + "' \"$@\"\n"
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700))
	}
	ln, err := net.Listen("unix", c.sock)
	must(t, err)
	h.host.SetClientUnits(fakehost.ClientUnits{Stop: c.stopForDaemon, State: c.stateForDaemon})
	var closed atomic.Bool
	t.Cleanup(func() {
		closed.Store(true)
		close(c.closing) // each unit's watcher kills what is left of it
		_ = ln.Close()
		c.wg.Wait()
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.problems) > 0 {
			t.Errorf("fake systemd-run: %v", c.problems)
		}
	})
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			c.wg.Add(1)
			go func() {
				defer c.wg.Done()
				defer func() { _ = conn.Close() }()
				var msg ctlMsg
				if json.NewDecoder(conn).Decode(&msg) != nil {
					return
				}
				var ack ctlAck
				if !closed.Load() {
					ack = c.handle(h, msg)
				}
				_ = json.NewEncoder(conn).Encode(ack)
			}()
		}
	}()
	return c
}

func (c *controlServer) handle(h *harness, msg ctlMsg) ctlAck {
	switch msg.Op {
	case "run":
		inv, err := parseSystemdRun(msg.Args)
		c.mu.Lock()
		if err == nil {
			c.runs = append(c.runs, inv)
		}
		hook := c.onRun
		c.mu.Unlock()
		if hook != nil {
			hook(msg)
		}
	case "place":
		c.place(h, msg)
		c.mu.Lock()
		hook := c.onPlace
		c.mu.Unlock()
		if hook != nil {
			hook(msg)
		}
	case "wait":
		if u := c.unit(msg.Unit); u != nil {
			select {
			case <-u.done:
			case <-c.closing:
			}
		}
	case "systemctl":
		return ctlAck{Code: c.systemctl(msg.Args)}
	default:
		c.problem(msg.Err + ": " + strings.Join(msg.Args, " "))
	}
	return ctlAck{}
}

func (c *controlServer) problem(s string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.problems = append(c.problems, s)
}

func (c *controlServer) invocations() []runInvocation {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.runs)
}

func (c *controlServer) placements() []ctlMsg {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.units)
}

// setOnPlace installs a hook that runs after the fake placed a unit's first process and before it answers, so
// the process has not yet exec'd the unit's command (hostres exec).
func (c *controlServer) setOnPlace(f func(ctlMsg)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onPlace = f
}

func (c *controlServer) setOnRun(f func(ctlMsg)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onRun = f
}

// cliEnv is one CLI test's world: a daemon with real peer verification, the fake systemd-run and a work dir.
type cliEnv struct {
	h    *harness
	ctl  *controlServer
	bin  string
	dir  string
	runN int
}

func newCLI(t *testing.T, o opts) *cliEnv {
	t.Helper()
	bin := hostresBin(t)
	o.realPeers = true
	h := newHarness(t, o)
	return &cliEnv{h: h, ctl: newControlServer(t, h), bin: bin, dir: t.TempDir()}
}

func (c *cliEnv) env(extra ...string) []string {
	env := []string{
		"PATH=" + c.ctl.binDir + ":/usr/bin:/bin",
		"HOME=" + c.dir,
		"TMPDIR=" + os.TempDir(),
		"XDG_RUNTIME_DIR=" + c.h.root,
		"HOSTRES_ENDPOINT=" + c.h.endpoint(),
		"GORACE=atexit_sleep_ms=0",
	}
	// Later entries replace earlier ones of the same name.
	for _, e := range extra {
		k, _, _ := strings.Cut(e, "=")
		env = slices.DeleteFunc(env, func(old string) bool { return strings.HasPrefix(old, k+"=") })
		env = append(env, e)
	}
	return env
}

type proc struct {
	t              *testing.T
	cmd            *exec.Cmd
	stdout, stderr string // files: a payload that outlives hostres must not block Wait
	done           chan struct{}
}

// start runs `hostres args...` in its own process group; whatever is left of the group is killed at cleanup.
func (c *cliEnv) start(env []string, stdin io.Reader, args ...string) *proc {
	t := c.h.t
	t.Helper()
	c.runN++
	dir, err := os.MkdirTemp(c.dir, "run")
	must(t, err)
	p := &proc{t: t, stdout: filepath.Join(dir, "stdout"), stderr: filepath.Join(dir, "stderr"), done: make(chan struct{})}
	out, err := os.Create(p.stdout)
	must(t, err)
	errf, err := os.Create(p.stderr)
	must(t, err)
	p.cmd = exec.Command(c.bin, args...)
	p.cmd.Env, p.cmd.Dir = env, dir
	p.cmd.Stdin, p.cmd.Stdout, p.cmd.Stderr = stdin, out, errf
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	must(t, p.cmd.Start())
	go func() {
		defer close(p.done)
		_ = p.cmd.Wait()
		_ = out.Close()
		_ = errf.Close()
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		<-p.done
	})
	return p
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *proc) output() (string, string) {
	out, _ := os.ReadFile(p.stdout)
	errb, _ := os.ReadFile(p.stderr)
	return string(out), string(errb)
}

// code waits for the process and returns its exit code.
func (p *proc) code() int {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(livenessLimit):
		_, errs := p.output()
		p.t.Fatalf("hostres %v did not exit within %v; stderr:\n%s", p.cmd.Args[1:], livenessLimit, errs)
	}
	return p.cmd.ProcessState.ExitCode()
}

func (p *proc) wantCode(want int) (stdout, stderr string) {
	p.t.Helper()
	got := p.code()
	stdout, stderr = p.output()
	if got != want {
		p.t.Fatalf("hostres %v: exit %d, want %d\nstdout:\n%s\nstderr:\n%s", p.cmd.Args[1:], got, want, stdout, stderr)
	}
	return stdout, stderr
}

func (c *cliEnv) run(env []string, args ...string) *proc {
	c.h.t.Helper()
	return c.start(env, nil, args...)
}

// testPayload is a command the CLI is asked to run.
type testPayload struct {
	t    *testing.T
	spec payloadSpec
}

func (c *cliEnv) newPayload(spec payloadSpec) testPayload {
	dir, err := os.MkdirTemp(c.dir, "payload")
	must(c.h.t, err)
	spec.Out = filepath.Join(dir, "report.json")
	if spec.Wait != "" {
		spec.Wait = filepath.Join(dir, spec.Wait)
	}
	return testPayload{t: c.h.t, spec: spec}
}

func (p testPayload) argv(extra ...string) []string {
	self, err := os.Executable()
	must(p.t, err)
	b, err := json.Marshal(p.spec)
	must(p.t, err)
	return append([]string{self, payloadArg, string(b)}, extra...)
}

// signaled is the signal a trapping payload recorded.
func (p testPayload) signaled() (string, bool) {
	b, err := os.ReadFile(p.spec.Out + ".sig")
	return string(b), err == nil
}

// signal sends sig to the hostres process alone.
func (p *proc) signal(sig syscall.Signal) {
	p.t.Helper()
	must(p.t, syscall.Kill(p.cmd.Process.Pid, sig))
}

// ctrlC is the terminal's Ctrl-C: SIGINT to the foreground process group.
func (p *proc) ctrlC() {
	p.t.Helper()
	must(p.t, syscall.Kill(-p.cmd.Process.Pid, syscall.SIGINT))
}

func (p testPayload) ran() bool {
	_, err := os.Stat(p.spec.Out)
	return err == nil
}

// report waits for the payload to start.
func (p testPayload) report(cli *proc) payloadReport {
	p.t.Helper()
	gone := false
	started := livewait.Poll(context.Background(), livenessLimit, func() bool {
		if p.ran() {
			return true
		}
		gone = cli != nil && cli.exited() && !p.ran()
		return gone
	})
	if gone {
		_, errs := cli.output()
		p.t.Fatalf("hostres exited %d without starting the payload; stderr:\n%s", cli.cmd.ProcessState.ExitCode(), errs)
	}
	if !started {
		p.t.Fatalf("payload did not start within %v", livenessLimit)
	}
	b, err := os.ReadFile(p.spec.Out)
	must(p.t, err)
	var r payloadReport
	must(p.t, json.Unmarshal(b, &r))
	return r
}

// finish lets a waiting payload exit.
func (p testPayload) finish() {
	must(p.t, os.WriteFile(p.spec.Wait, nil, 0o600))
}

func (r payloadReport) env(key string) (string, bool) {
	for i := len(r.Env) - 1; i >= 0; i-- {
		if v, ok := strings.CutPrefix(r.Env[i], key+"="); ok {
			return v, true
		}
	}
	return "", false
}

// cliLease waits for the lease submitted by p, the one whose session is peer-bound, and returns its id. A nil p
// means hostres run has already returned.
func (c *cliEnv) cliLease(p *proc) string {
	h := c.h
	h.t.Helper()
	const q = "FROM leases l JOIN sessions s ON s.id = l.session_id WHERE s.bind_peer = 1"
	eventually(h.t, "a lease of a peer-bound session", func() bool {
		gone := p == nil || p.exited() // sampled first: a run that just ended has already committed its lease
		if h.dbInt("SELECT count(*) "+q) > 0 {
			return true
		}
		if gone {
			var stderr string
			if p != nil {
				_, stderr = p.output()
			}
			h.t.Fatalf("hostres run ended without a lease of a peer-bound session; stderr:\n%s", stderr)
		}
		return false
	})
	if n := h.dbInt("SELECT count(*) " + q); n != 1 {
		h.t.Fatalf("%d leases of peer-bound sessions, want one per hostres run", n)
	}
	return h.dbString("SELECT l.id " + q)
}
