package acceptance_test

// Signal deaths, signals to hostres run, cancel while queued and a denied slots-mode confirm.
//
// The subtests run in parallel: each has its own daemon, and a missing behaviour shows as a hang up to
// livenessLimit.

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
)

type runMode struct {
	name  string
	o     opts
	flags []string
}

func serviceRun() runMode { return runMode{name: "service", o: cgroupMode()} }
func scopeRun() runMode   { return runMode{name: "scope", o: cgroupMode(), flags: []string{"--scope"}} }
func slotsRun() runMode   { return runMode{name: "slots", o: slotsMode()} }

func allRunModes() []runMode { return []runMode{serviceRun(), scopeRun(), slotsRun()} }

// startRun starts `hostres run` for a 1-token work lease.
func (c *cliEnv) startRun(m runMode, cmd []string) *proc {
	c.h.t.Helper()
	return c.run(c.env(), runArgs(append(resources("work", 1, 0, "none"), m.flags...), cmd)...)
}

func unitName(leaseID string) string {
	return "hostres-L" + strings.ReplaceAll(leaseID, "-", "") + ".service"
}

// selfSignal is a command that dies of the named signal; if the signal does not kill it, it exits 0.
func selfSignal(name string) []string {
	return []string{"/bin/sh", "-c", `kill -s "$1" $$; exit 0`, "sh", name}
}

var deadlySignals = []struct {
	name string
	sig  syscall.Signal
}{
	{"HUP", syscall.SIGHUP}, {"INT", syscall.SIGINT}, {"TERM", syscall.SIGTERM}, {"PIPE", syscall.SIGPIPE},
	{"KILL", syscall.SIGKILL},
}

// Item 2: a command killed by a signal never reports success. hostres run exits 128+N and releases `failure`.
// In service mode systemd itself calls the first four "success" unless hostres exec reports them.
func TestRunSignalKilledCommand(t *testing.T) {
	for _, m := range allRunModes() {
		for _, s := range deadlySignals {
			t.Run(m.name+"/"+s.name, func(t *testing.T) {
				t.Parallel()
				c := newCLI(t, m.o)
				c.startRun(m, selfSignal(s.name)).wantCode(128 + int(s.sig))
				c.h.wantOutcome(c.cliLease(nil), "released/client_release", "failure")
			})
		}
	}
}

// Item 2: `systemctl stop` of the unit signals every process of it, hostres exec included. hostres exec must
// outlive its command to report the death.
func TestRunUnitStoppedFromOutside(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			c := newCLI(t, cgroupMode())
			pl := c.newPayload(payloadSpec{Wait: "never"}) // traps nothing: it dies of any of the three
			p := c.startRun(serviceRun(), pl.argv())
			pl.report(p)
			id := c.cliLease(p)
			c.ctl.mustUnit(t, unitName(id)).signal(sig, false)
			p.wantCode(128 + int(sig))
			c.h.wantOutcome(id, "released/client_release", "failure")
		})
	}
}

// Item 2, hostres exec on its own (client-a starts it as its units' command): it supervises the command, passes its
// exit status on, exits 128+N when a signal killed it, and forwards SIGTERM.
func TestExecSupervisesItsCommand(t *testing.T) {
	setup := func(t *testing.T) (*cliEnv, []string) {
		c := newCLI(t, slotsMode())
		s := c.h.open("adhoc", 600, false)
		id := c.h.submit(s, leaseReq("exec", "work", 1, 0, "none"))
		c.h.awaitLeaseState(id, "granted")
		return c, c.env("HOSTRES_LEASE=" + id)
	}
	execArgs := func(cmd []string) []string { return append([]string{"exec", "--"}, cmd...) }
	for _, s := range deadlySignals {
		t.Run("killed by "+s.name, func(t *testing.T) {
			t.Parallel()
			c, env := setup(t)
			c.run(env, execArgs(selfSignal(s.name))...).wantCode(128 + int(s.sig))
		})
	}
	for _, code := range []int{0, 7, 143} {
		t.Run("exit "+strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()
			c, env := setup(t)
			c.run(env, execArgs([]string{"/bin/sh", "-c", `exit "$1"`, "sh", strconv.Itoa(code)})...).wantCode(code)
		})
	}
	t.Run("forwards SIGTERM", func(t *testing.T) {
		t.Parallel()
		c, env := setup(t)
		pl := c.newPayload(payloadSpec{Wait: "never", Trap: true, TrapExit: 7})
		p := c.run(env, execArgs(pl.argv())...)
		r := pl.report(p)
		if r.PPid != p.cmd.Process.Pid {
			t.Errorf("command pid %d parent %d, want a child of hostres exec %d", r.Pid, r.PPid, p.cmd.Process.Pid)
		}
		p.signal(syscall.SIGTERM)
		p.wantCode(7)
		if got, ok := pl.signaled(); !ok || got != syscall.SIGTERM.String() {
			t.Errorf("the command recorded %q (%v), want SIGTERM", got, ok)
		}
	})
}

// A signal ignored when `hostres exec` starts, as under `nohup`, stays ignored for its command.
func TestExecKeepsIgnoredSignalsIgnored(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads SigIgn from /proc")
	}
	c := newCLI(t, slotsMode())
	s := c.h.open("adhoc", 600, false)
	id := c.h.submit(s, leaseReq("exec", "work", 1, 0, "none"))
	c.h.awaitLeaseState(id, "granted")
	env := c.env("HOSTRES_LEASE=" + id)
	// The shell ignores SIGHUP and execs hostres, which inherits the ignored disposition like under nohup.
	sh := *c
	sh.bin = "/bin/sh"
	p := sh.run(env, "-c", `trap '' HUP; exec "$0" "$@"`, c.bin, "exec", "--", "/bin/cat", "/proc/self/status")
	stdout, stderr := p.wantCode(0)
	const key = "SigIgn:"
	var mask uint64
	found := false
	for _, line := range strings.Split(stdout, "\n") {
		if rest, ok := strings.CutPrefix(line, key); ok {
			v, err := strconv.ParseUint(strings.TrimSpace(rest), 16, 64)
			must(t, err)
			mask, found = v, true
		}
	}
	if !found {
		t.Fatalf("no %s line in the command's /proc status; stdout:\n%s\nstderr:\n%s", key, stdout, stderr)
	}
	if mask&(1<<(uint(syscall.SIGHUP)-1)) == 0 {
		t.Errorf("the command's SigIgn is %x: SIGHUP is not ignored, but it was ignored when hostres exec started", mask)
	}
}

// Item 3: Ctrl-C in service mode stops the unit, names it, and exits 130; the command's own status does not
// count, so the release is `failure`.
func TestRunInterruptStopsUnit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		terminal, trap bool
	}{
		{"terminal Ctrl-C", true, false},
		{"SIGINT to hostres run alone", false, false},
		{"command exits 0 when stopped", true, true},
		{"SIGINT alone and command exits 0 when stopped", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLI(t, cgroupMode())
			pl := c.newPayload(payloadSpec{Wait: "never", Trap: tc.trap, TrapExit: 0})
			p := c.startRun(serviceRun(), pl.argv())
			pl.report(p)
			id := c.cliLease(p)
			if tc.terminal {
				p.ctrlC()
			} else {
				p.signal(syscall.SIGINT)
			}
			_, stderr := p.wantCode(130)
			c.ctl.awaitUnitGone(t, unitName(id))
			c.h.wantOutcome(id, "released/client_release", "failure")
			if !strings.Contains(stderr, unitName(id)) {
				t.Errorf("stderr does not name the unit %s:\n%s", unitName(id), stderr)
			}
		})
	}
}

// Item 3: SIGTERM to hostres run reaches the command, and the command's status is hostres run's.
func TestRunPropagatesSIGTERM(t *testing.T) {
	for _, m := range allRunModes() {
		for _, trap := range []bool{true, false} {
			name, want := m.name+"/command dies", 143
			if trap {
				name, want = m.name+"/command handles it", 7
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				c := newCLI(t, m.o)
				pl := c.newPayload(payloadSpec{Wait: "never", Trap: trap, TrapExit: 7})
				p := c.startRun(m, pl.argv())
				pl.report(p)
				id := c.cliLease(p)
				p.signal(syscall.SIGTERM)
				p.wantCode(want)
				if got, ok := pl.signaled(); trap && (!ok || got != syscall.SIGTERM.String()) {
					t.Errorf("the command recorded %q (%v), want SIGTERM", got, ok)
				}
				c.h.wantOutcome(id, "released/client_release", "failure")
				if m.name == "service" {
					c.ctl.awaitUnitGone(t, unitName(id))
				}
			})
		}
	}
}

// With --scope or in slots mode the command shares the terminal. A command that handles Ctrl-C (a shell) goes on,
// and so do hostres run and its lease.
func TestRunInteractiveCtrlC(t *testing.T) {
	for _, m := range []runMode{scopeRun(), slotsRun()} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			c := newCLI(t, m.o)
			pl := c.newPayload(payloadSpec{Wait: "go", Trap: true, TrapExit: 7, Linger: true})
			p := c.startRun(m, pl.argv())
			pl.report(p)
			id := c.cliLease(p)
			p.ctrlC()
			eventually(t, "the command sees SIGINT", func() bool { _, ok := pl.signaled(); return ok })
			if p.exited() {
				_, stderr := p.output()
				t.Fatalf("hostres run ended on Ctrl-C while its command runs; stderr:\n%s", stderr)
			}
			c.h.wantLease(id, "granted")
			pl.finish()
			// A run that gave up on Ctrl-C ends with 130 whatever its command does; 7 is the command's own code.
			p.wantCode(7)
			c.h.wantOutcome(id, "released/client_release", "failure")
		})
	}
}

// Item 3: a signal while the lease is still queued cancels it. The lease is lost before the command starts:
// exit 77, not 69 — the daemon is reachable.
func TestRunCancelledWhileQueued(t *testing.T) {
	for _, m := range []runMode{serviceRun(), slotsRun()} {
		for _, how := range []string{"Ctrl-C", "SIGINT", "SIGTERM"} {
			t.Run(m.name+"/"+how, func(t *testing.T) {
				t.Parallel()
				c := newCLI(t, m.o)
				holder := c.h.open("client-a", 600, false)
				held := c.h.submit(holder, leaseReq("held", "work", 12, 0, "none"))
				c.h.awaitLeaseState(held, "granted")
				pl := c.newPayload(payloadSpec{})
				endpoint, reads := leaseReadProxy(t, c.h)
				p := c.run(c.env("HOSTRES_ENDPOINT="+endpoint), runArgs(append(resources("work", 1, 0, "none"), m.flags...), pl.argv())...)
				id := c.cliLease(p)
				c.h.wantLease(id, "queued")
				eventually(t, "hostres run reads its queued lease", func() bool { return reads(id) > 0 })
				switch how {
				case "Ctrl-C":
					p.ctrlC()
				case "SIGINT":
					p.signal(syscall.SIGINT)
				default:
					p.signal(syscall.SIGTERM)
				}
				p.wantCode(77)
				// No clock moves: hostres run itself ended the lease and its session.
				eventually(t, "the queued lease is cancelled", func() bool {
					return strings.HasPrefix(c.h.leaseState(id), "cancelled/")
				})
				sid := c.h.dbString("SELECT session_id FROM leases WHERE id = ?", id)
				eventually(t, "the run session ends", func() bool { return c.h.sessionState(sid) != "active" })
				if pl.ran() || len(c.ctl.invocations()) != 0 {
					t.Fatal("the cancelled command ran")
				}
				c.h.wantLease(held, "granted")
			})
		}
	}
}

// confirmProxy forwards everything to the daemon except confirm, which it answers with the given error. It
// returns the endpoint and the number of confirms answered.
func confirmProxy(t *testing.T, h *harness, status int, code string) (string, *atomic.Int64) {
	t.Helper()
	dir, err := os.MkdirTemp("", "hr5p")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", path)
	must(t, err)
	forward := &httputil.ReverseProxy{Transport: h.cli.Transport, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "http", "hostres", "hostres"
	}}
	confirms := new(atomic.Int64)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest, ok := strings.CutPrefix(r.URL.Path, "/v1/leases/")
		id, isConfirm := strings.CutSuffix(rest, "/confirm")
		if !ok || !isConfirm {
			forward.ServeHTTP(w, r)
			return
		}
		confirms.Add(1)
		body := map[string]any{"code": code, "message": "acceptance: confirm denied"}
		switch code {
		case "not_placed", "invalid_transition":
			body["lease_id"], body["lease_state"] = id, "granted"
		case "lease_expired":
			body["lease_id"], body["lease_state"], body["end_reason"] = id, "expired", "session_expired"
		}
		b, err := json.Marshal(body)
		if err == nil {
			_, err = contractv1.Decode("error.schema.json", b)
		}
		if err != nil {
			t.Errorf("test bug: error reply: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(b)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "unix://" + path, confirms
}

// Item 4: in slots mode hostres run confirms itself. Any 4xx denies the start: 77. A 5xx is unavailability: 69.
func TestRunSlotsConfirmDenied(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		exit   int
	}{
		{400, "invalid_request", 77},
		{401, "unauthorized", 77},
		{403, "forbidden", 77},
		{403, "not_placed", 77},
		{404, "unknown_lease", 77},
		{409, "invalid_transition", 77},
		{410, "lease_expired", 77},
		{500, "internal", 69},
	} {
		t.Run(strconv.Itoa(tc.status)+" "+tc.code, func(t *testing.T) {
			t.Parallel()
			c := newCLI(t, slotsMode())
			ep, confirms := confirmProxy(t, c.h, tc.status, tc.code)
			pl := c.newPayload(payloadSpec{})
			c.run(c.env("HOSTRES_ENDPOINT="+ep), runArgs(resources("work", 1, 0, "none"), pl.argv())...).wantCode(tc.exit)
			if confirms.Load() == 0 {
				t.Fatal("hostres run sent no confirm")
			}
			if pl.ran() {
				t.Fatal("the command ran although the confirm was denied")
			}
			eventually(t, "the lease is given back", func() bool {
				return c.h.dbInt("SELECT count(*) FROM leases WHERE state IN ('queued', 'granted', 'draining')") == 0
			})
		})
	}
}

// leaseReadProxy forwards everything to the daemon and counts the reads of each lease (GET /v1/leases/{id},
// with or without wait_s). A run that reads its own queued lease has its submit reply and is waiting for the
// grant, so a test waits for that read instead of giving the run time.
func leaseReadProxy(t *testing.T, h *harness) (string, func(id string) int) {
	t.Helper()
	dir, err := os.MkdirTemp("", "hr5r")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "p.sock")
	ln, err := net.Listen("unix", path)
	must(t, err)
	forward := &httputil.ReverseProxy{Transport: h.cli.Transport, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "http", "hostres", "hostres"
	}}
	var mu sync.Mutex
	reads := map[string]int{}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := strings.CutPrefix(r.URL.Path, "/v1/leases/"); ok && r.Method == http.MethodGet && !strings.Contains(id, "/") {
			mu.Lock()
			reads[id]++
			mu.Unlock()
		}
		forward.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "unix://" + path, func(id string) int {
		mu.Lock()
		defer mu.Unlock()
		return reads[id]
	}
}
