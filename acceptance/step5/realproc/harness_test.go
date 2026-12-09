//go:build realproc && linux

// Package realproc_test runs hostres against the real user systemd, real cgroups and real processes.
// It is not part of make check; make realproc runs it.
//
// What it touches on the host: transient units of the user manager only (res.slice, res-<class>.slice, the lease
// slices and hr5-* / hostres-L* services of its own leases), all stopped at the end. It never enables, starts or
// installs hostres.service and writes only under TMPDIR. It refuses to run beside a live hostres.
package realproc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/adapters/cgroupfs"
	"github.com/Shiftuia/hostres/adapters/inotify"
	"github.com/Shiftuia/hostres/adapters/pidfd"
	"github.com/Shiftuia/hostres/adapters/procfs"
	"github.com/Shiftuia/hostres/adapters/systemd"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/daemon"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
)

var wait = livewait.Limit() // hang guard for real-systemd steps

var (
	hostresBin string
	skipReason string
	// ownUnits are the units this run may have created; TestMain stops them.
	ownUnits = map[string]bool{}
)

var classUnits = []string{"res-interactive.slice", "res-prod.slice", "res-work.slice", "res-bg.slice", "res.slice"}

func TestMain(m *testing.M) { os.Exit(runMain(m)) }

func runMain(m *testing.M) int {
	if len(os.Args) == 3 && os.Args[1] == leaseMemoryPayloadArg {
		if err := runLeaseMemoryPayload(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	skip, err := preflight()
	if err != nil {
		fmt.Fprintln(os.Stderr, "realproc: refusing to run:", err)
		return 1
	}
	if skipReason = skip; skip != "" {
		fmt.Fprintln(os.Stderr, "realproc: skipping:", skip)
		return m.Run()
	}
	dir, err := os.MkdirTemp("", "hr5real")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	hostresBin = filepath.Join(dir, "hostres")
	build := exec.Command("go", "build", "-o", hostresBin, "./cmd/hostres")
	build.Dir = "../../.."
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "realproc: build: %v\n%s", err, out)
		return 1
	}
	code := m.Run()
	for unit := range ownUnits {
		stopUnit(unit)
	}
	for _, unit := range classUnits { // none of them existed before this run (preflight)
		stopUnit(unit)
	}
	return code
}

// preflight skips without a reachable user systemd and refuses to share the host with another hostres.
func preflight() (skip string, err error) {
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		return "XDG_RUNTIME_DIR is unset", nil
	}
	if conn, err := net.Dial("unix", filepath.Join(runtime, "hostres", "hostres.sock")); err == nil {
		_ = conn.Close()
		return "", errors.New("a hostres daemon is serving $XDG_RUNTIME_DIR/hostres; both would manage res.slice")
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	conn, err := systemd.DialUser(ctx)
	if err != nil {
		return "user systemd is not reachable: " + err.Error(), nil
	}
	defer conn.Close()
	units, err := conn.ListUnits(ctx)
	if err != nil {
		return "user systemd is not reachable: " + err.Error(), nil
	}
	for _, u := range units {
		if u.Name == "res.slice" || strings.HasPrefix(u.Name, "res-") && strings.HasSuffix(u.Name, ".slice") {
			if u.ActiveState == "active" {
				return "", fmt.Errorf("%s is already active; another hostres owns it (stop it by hand if it is a leftover)", u.Name)
			}
		}
	}
	return "", nil
}

func systemctl(args ...string) (string, error) {
	out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	return string(out), err
}

func stopUnit(unit string) {
	_, _ = systemctl("stop", unit)
	_, _ = systemctl("reset-failed", unit)
}

// gatedSystemd is the real adapter with a switch that refuses every call (S-15: D-Bus is not answering).
type gatedSystemd struct {
	real daemon.Systemd
	down *atomic.Bool
}

var errRefused = errors.New("realproc: the test refuses this D-Bus call")

func (g gatedSystemd) StartTransientUnit(ctx context.Context, name, mode string, props []daemon.UnitProperty, ch chan<- string) (int, error) {
	if g.down.Load() {
		return 0, errRefused
	}
	return g.real.StartTransientUnit(ctx, name, mode, props, ch)
}

func (g gatedSystemd) StopUnit(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	if g.down.Load() {
		return 0, errRefused
	}
	return g.real.StopUnit(ctx, name, mode, ch)
}

func (g gatedSystemd) KillUnit(ctx context.Context, name, whom string, signal int32) error {
	if g.down.Load() {
		return errRefused
	}
	return g.real.KillUnit(ctx, name, whom, signal)
}

func (g gatedSystemd) SetUnitProperties(ctx context.Context, name string, runtime bool, props ...daemon.UnitProperty) error {
	if g.down.Load() {
		return errRefused
	}
	return g.real.SetUnitProperties(ctx, name, runtime, props...)
}

func (g gatedSystemd) GetUnitProperties(ctx context.Context, name string) (map[string]any, error) {
	if g.down.Load() {
		return nil, errRefused
	}
	return g.real.GetUnitProperties(ctx, name)
}

func (g gatedSystemd) ListUnits(ctx context.Context) ([]daemon.UnitStatus, error) {
	if g.down.Load() {
		return nil, errRefused
	}
	return g.real.ListUnits(ctx)
}

func (g gatedSystemd) ResetFailedUnit(ctx context.Context, name string) error {
	if g.down.Load() {
		return errRefused
	}
	return g.real.ResetFailedUnit(ctx, name)
}

type harness struct {
	t     *testing.T
	cfg   daemon.Config
	dir   string // work files
	db    string
	st    *store.Store
	down  atomic.Bool
	cli   *http.Client
	stopF func()
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if skipReason != "" {
		t.Skip(skipReason)
	}
	sock, err := os.MkdirTemp("", "hr5r")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(sock) })
	if len(sock)+len("/hostres/hostres.sock") > 100 {
		t.Fatalf("temp dir %q is too long for a unix socket path; set TMPDIR to a shorter directory", sock)
	}
	state := t.TempDir()
	h := &harness{t: t, dir: t.TempDir(), db: filepath.Join(state, "hostres.db")}
	must(t, os.MkdirAll(filepath.Join(state, "tokens"), 0o700))
	for _, tenant := range []string{"client-a", "client-c"} {
		must(t, os.WriteFile(filepath.Join(state, "tokens", tenant), []byte(token(tenant)+"\n"), 0o600))
	}
	h.cfg = daemon.DefaultConfig()
	h.cfg.Mode = contractv1.ModeCgroup
	h.cfg.HostID = "realproc"
	h.cfg.StateDir = state
	h.cfg.SocketDir = filepath.Join(sock, "hostres")
	h.cli = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", filepath.Join(h.cfg.SocketDir, "hostres.sock"))
		},
		DisableKeepAlives: true,
	}}
	t.Cleanup(h.cleanup)
	h.start()
	h.awaitReclaim()
	return h
}

func token(tenant string) string { return strings.Repeat(tenant[:2], 16) }

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (h *harness) endpoint() string {
	return "unix://" + filepath.Join(h.cfg.SocketDir, "hostres.sock")
}

// start runs a daemon wired to the real host, as the installed binary will be.
func (h *harness) start() {
	h.t.Helper()
	st, err := store.Open(context.Background(), h.db)
	must(h.t, err)
	h.st = st
	ctx, cancel := context.WithCancel(context.Background())
	conn, err := systemd.DialUser(ctx)
	must(h.t, err)
	fsDir, root := cgroupfs.UserManagerPaths(os.Getuid())
	watcher, err := inotify.New(fsDir)
	must(h.t, err)
	proc := procfs.Open("/proc")
	pids, err := pidfd.New(proc)
	must(h.t, err)
	d, err := daemon.New(h.cfg, daemon.Options{Store: st, ProcFS: proc, DevFS: os.DirFS("/dev"),
		Systemd: gatedSystemd{conn, &h.down}, CgroupFS: cgroupfs.Open(fsDir), CgroupRoot: root,
		Watcher: watcher, PidWatcher: pids})
	must(h.t, err)
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	h.stopF = func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				h.t.Logf("daemon Run: %v", err)
			}
		case <-time.After(wait):
			h.t.Error("daemon did not stop")
		}
		_ = watcher.Close()
		_ = pids.Close()
		conn.Close()
		_ = st.Close()
	}
	h.eventually(wait, "daemon serving", func() bool {
		select {
		case err := <-done:
			done <- err
			h.t.Fatalf("daemon exited during start: %v", err)
		default:
		}
		r, err := h.try("GET", "/v1/health", "", nil)
		return err == nil && r.status == http.StatusOK
	})
}

func (h *harness) stop() {
	if h.stopF != nil {
		h.stopF()
		h.stopF = nil
	}
}

// cleanup stops the daemon and every lease slice it granted (which ends any test payload still in one).
func (h *harness) cleanup() {
	if h.st != nil && h.stopF != nil {
		var slicesToStop []string
		err := h.st.Read(context.Background(), func(tx store.Tx) error {
			rows, err := tx.QueryContext(context.Background(), "SELECT class, id FROM leases")
			if err != nil {
				return err
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var class, id string
				if err := rows.Scan(&class, &id); err != nil {
					return err
				}
				slicesToStop = append(slicesToStop, leaseSlice(class, id))
			}
			return rows.Err()
		})
		if err != nil {
			h.t.Errorf("cleanup: %v", err)
		}
		h.stop()
		for _, s := range slicesToStop {
			ownUnits[s] = true
			stopUnit(s)
		}
	}
	h.stop()
}

func (h *harness) awaitReclaim() {
	h.t.Helper()
	h.eventually(wait, "reclaim_done", func() bool {
		return h.dbInt("SELECT count(*) FROM events WHERE kind = 'reclaim_done' AND epoch = (SELECT max(epoch) FROM daemon_starts)") == 1
	})
}

func (h *harness) eventually(limit time.Duration, what string, cond func() bool) {
	h.t.Helper()
	if !livewait.Poll(context.Background(), limit, cond) {
		h.t.Fatalf("not reached within %v: %s", limit, what)
	}
}

// ---- HTTP ----

type reply struct {
	status int
	obj    map[string]any
}

func (h *harness) try(method, path, secret string, body any) (reply, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return reply{}, err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://hostres"+path, rd)
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Hostres-Contract", "1.0")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := h.cli.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	r := reply{status: resp.StatusCode}
	return r, json.NewDecoder(resp.Body).Decode(&r.obj)
}

func (h *harness) ok(method, path, secret string, body any) map[string]any {
	h.t.Helper()
	r, err := h.try(method, path, secret, body)
	must(h.t, err)
	if r.status >= 300 {
		h.t.Fatalf("%s %s: HTTP %d %v", method, path, r.status, r.obj)
	}
	return r.obj
}

type sess struct{ id, secret string }

func (h *harness) open(tenant string, ttl int) sess {
	h.t.Helper()
	body := map[string]any{"tenant": tenant, "holder": "realproc", "ttl_s": ttl}
	if tenant != "adhoc" {
		body["tenant_token"] = token(tenant)
	}
	v := h.ok("POST", "/v1/sessions", "", body)
	id, _ := v["session_id"].(string)
	secret, _ := v["secret"].(string)
	return sess{id, secret}
}

type lease struct{ id, class, slice string }

func (h *harness) submit(s sess, class string, cpu, mem int, gpu string) lease {
	h.t.Helper()
	v := h.ok("POST", "/v1/leases", s.secret, map[string]any{"request_id": uuid.NewString(), "class": class,
		"cpu_tokens": cpu, "mem_mib": mem, "gpu": gpu})
	id, _ := v["lease_id"].(string)
	l := lease{id: id, class: class, slice: leaseSlice(class, id)}
	ownUnits[l.slice] = true
	return l
}

func (h *harness) acquire(s sess, class string, cpu, mem int) lease {
	h.t.Helper()
	l := h.submit(s, class, cpu, mem, "none")
	h.eventually(wait, "grant of "+l.id, func() bool { return h.state(l.id) == "granted" })
	return l
}

func leaseSlice(class, id string) string {
	return "res-" + class + "-L" + strings.ReplaceAll(id, "-", "") + ".slice"
}

// ---- the database (read only) ----

func (h *harness) query(dst any, query string, args ...any) {
	h.t.Helper()
	err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), query, args...).Scan(dst)
	})
	if err != nil {
		h.t.Fatalf("query %q: %v", query, err)
	}
}

func (h *harness) dbInt(query string, args ...any) int64 {
	h.t.Helper()
	var n int64
	h.query(&n, query, args...)
	return n
}

func (h *harness) dbString(query string, args ...any) string {
	h.t.Helper()
	var s string
	h.query(&s, query, args...)
	return s
}

func (h *harness) state(id string) string {
	h.t.Helper()
	return h.dbString("SELECT state || coalesce('/' || end_reason, '') FROM leases WHERE id = ?", id)
}

func (h *harness) confirmed(id string) bool {
	h.t.Helper()
	return h.dbInt("SELECT confirmed_at_ms IS NOT NULL FROM leases WHERE id = ?", id) == 1
}

// ---- units ----

type unit struct {
	name string
	done chan struct{}
	code int
	out  *bytes.Buffer
}

// startUnit is a client starting a transient service with Slice= the lease slice through the real user manager,
// running argv with the grant's HOSTRES_* variables. It waits for the unit in the background.
func (h *harness) startUnit(l lease, argv ...string) *unit {
	h.t.Helper()
	return h.startUnitWith(l, nil, argv...)
}

// startUnitWith is startUnit with extra unit properties (systemd-run -p, e.g. KillMode=process).
func (h *harness) startUnitWith(l lease, props []string, argv ...string) *unit {
	h.t.Helper()
	name := "hr5-" + strings.ReplaceAll(uuid.NewString(), "-", "") + ".service"
	ownUnits[name], ownUnits[l.slice] = true, true
	args := []string{"--user", "--wait", "--pipe", "--collect", "--quiet", "--expand-environment=no",
		"--unit=" + name, "--slice=" + l.slice,
		"--setenv=HOSTRES_LEASE=" + l.id, "--setenv=HOSTRES_ENDPOINT=" + h.endpoint(),
		"--setenv=HOSTRES_CPU=8", "--setenv=HOSTRES_MEM_MIB=0", "--setenv=HOSTRES_GPU=none"}
	for _, p := range props {
		args = append(args, "--property="+p)
	}
	args = append(args, "--")
	u := &unit{name: name, done: make(chan struct{}), out: &bytes.Buffer{}}
	cmd := exec.Command("systemd-run", append(args, argv...)...)
	cmd.Stdout, cmd.Stderr = u.out, u.out
	must(h.t, cmd.Start())
	go func() {
		defer close(u.done)
		_ = cmd.Wait()
		u.code = cmd.ProcessState.ExitCode()
	}()
	h.t.Cleanup(func() {
		stopUnit(name)
		select {
		case <-u.done:
		case <-time.After(wait):
			_ = cmd.Process.Kill()
		}
	})
	return u
}

func (u *unit) wait(t *testing.T) (int, string) {
	t.Helper()
	select {
	case <-u.done:
	case <-time.After(wait):
		t.Fatalf("unit %s did not end", u.name)
	}
	return u.code, u.out.String()
}

// waitFor is a shell command that blocks until file exists (bounded, so no payload outlives a broken test).
func waitFor(file string) string {
	return "i=0; while [ ! -e '" + file + "' ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done"
}

func touch(t *testing.T, file string) {
	t.Helper()
	must(t, os.WriteFile(file, nil, 0o600))
}

func exists(file string) bool {
	_, err := os.Stat(file)
	return err == nil
}

func (h *harness) events(kind, leaseID string) int64 {
	h.t.Helper()
	return h.dbInt("SELECT count(*) FROM events WHERE kind = ? AND lease_id = ?", kind, leaseID)
}

func cgroupFile(slice, file string) (string, error) {
	base := strings.TrimSuffix(slice, ".slice")
	parts := strings.Split(base, "-")
	var segs []string
	for i := range parts {
		segs = append(segs, strings.Join(parts[:i+1], "-")+".slice")
	}
	fsDir, _ := cgroupfs.UserManagerPaths(os.Getuid())
	b, err := os.ReadFile(filepath.Join(append(append([]string{fsDir}, segs...), file)...))
	return strings.TrimSpace(string(b)), err
}

func insideUserManager() bool {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return false
	}
	_, root := cgroupfs.UserManagerPaths(os.Getuid())
	return slices.ContainsFunc(strings.Split(string(b), "\n"), func(l string) bool {
		return strings.HasPrefix(l, "0::"+root+"/")
	})
}
