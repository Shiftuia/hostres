package acceptance_test

// `hostres daemon` (single instance, explicit mode, sd_notify and the
// config rules). The real binary runs in slots mode with every path under a temp directory and no D-Bus address, so
// it touches nothing of the host's. A UNIX datagram socket stands in for systemd's NOTIFY_SOCKET.
//
// The daemon runs on real time: WATCHDOG_USEC is a few seconds here. The tests share nothing and run in parallel.

import (
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/internal/livewait"
)

const watchdog = 4 * time.Second

type notification struct {
	at    time.Time
	lines []string
}

type notifySocket struct {
	path string
	msgs chan notification
}

func newNotifySocket(t *testing.T, path string) *notifySocket {
	t.Helper()
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	must(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	n := &notifySocket{path: path, msgs: make(chan notification, 1024)}
	go func() {
		buf := make([]byte, 4096)
		for {
			size, err := conn.Read(buf)
			if err != nil {
				return
			}
			select {
			case n.msgs <- notification{at: time.Now(), lines: strings.Split(string(buf[:size]), "\n")}:
			default:
			}
		}
	}()
	return n
}

// daemonWorld is one installation: config, state and runtime directories that survive daemon restarts.
type daemonWorld struct {
	t    *testing.T
	root string
	bin  string
	runs int
}

func newDaemonWorld(t *testing.T) *daemonWorld {
	t.Helper()
	bin := hostresBin(t)
	root, err := os.MkdirTemp("", "hr5d")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	w := &daemonWorld{t: t, root: root, bin: bin}
	if len(w.clientSock()) > 100 {
		t.Fatalf("temp dir %q is too long for a unix socket path; set TMPDIR to a shorter directory", root)
	}
	for _, d := range []string{"home", "run", "cfg/hostres"} {
		must(t, os.MkdirAll(filepath.Join(root, d), 0o700))
	}
	return w
}

func (w *daemonWorld) configPath() string {
	return filepath.Join(w.root, "cfg", "hostres", "hostres.toml")
}
func (w *daemonWorld) clientSock() string {
	return filepath.Join(w.root, "run", "hostres", "hostres.sock")
}
func (w *daemonWorld) adminSock() string {
	return filepath.Join(w.root, "run", "hostres", "admin.sock")
}

func (w *daemonWorld) config(body string) {
	w.t.Helper()
	must(w.t, os.WriteFile(w.configPath(), []byte(body), 0o600))
}

func (w *daemonWorld) notify() *notifySocket {
	w.t.Helper()
	w.runs++
	return newNotifySocket(w.t, filepath.Join(w.root, "n"+strconv.Itoa(w.runs)))
}

// env is the user manager's environment for the unit. The state directory, wherever the daemon puts it, is under
// home.
func (w *daemonWorld) env(extra ...string) []string {
	home := filepath.Join(w.root, "home")
	return append([]string{
		"PATH=/usr/bin:/bin",
		"HOME=" + home,
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_CONFIG_HOME=" + filepath.Join(w.root, "cfg"),
		"XDG_RUNTIME_DIR=" + filepath.Join(w.root, "run"),
		"DBUS_SESSION_BUS_ADDRESS=unix:path=" + filepath.Join(w.root, "no-bus"),
		"TMPDIR=" + os.TempDir(),
		"GORACE=atexit_sleep_ms=0",
	}, extra...)
}

func (w *daemonWorld) command(env []string, args ...string) *proc {
	t := w.t
	t.Helper()
	dir, err := os.MkdirTemp(w.root, "p")
	must(t, err)
	p := &proc{t: t, stdout: filepath.Join(dir, "stdout"), stderr: filepath.Join(dir, "stderr"), done: make(chan struct{})}
	out, err := os.Create(p.stdout)
	must(t, err)
	errf, err := os.Create(p.stderr)
	must(t, err)
	p.cmd = exec.Command(w.bin, args...)
	p.cmd.Env, p.cmd.Dir = env, dir
	p.cmd.Stdout, p.cmd.Stderr = out, errf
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

// await returns the first notification from p carrying the line.
func await(p *proc, n *notifySocket, line string) notification {
	p.t.Helper()
	deadline := time.After(livenessLimit)
	for {
		select {
		case m := <-n.msgs:
			if slices.Contains(m.lines, line) {
				return m
			}
		case <-p.done:
			_, stderr := p.output()
			p.t.Fatalf("hostres %v exited %d before sending %s; stderr:\n%s", p.cmd.Args[1:], p.cmd.ProcessState.ExitCode(), line, stderr)
		case <-deadline:
			_, stderr := p.output()
			p.t.Fatalf("no %s within %v; stderr:\n%s", line, livenessLimit, stderr)
		}
	}
}

// start runs `hostres daemon` and waits for READY=1.
func (w *daemonWorld) start() (*proc, notification) {
	w.t.Helper()
	n := w.notify()
	p := w.command(w.env("NOTIFY_SOCKET="+n.path), "daemon")
	return p, await(p, n, "READY=1")
}

// api is an HTTP view of the daemon, reusing the harness's request helpers.
func (w *daemonWorld) api() *harness {
	return &harness{t: w.t, cli: unixClient(w.clientSock()), adm: unixClient(w.adminSock())}
}

// health must be answered at once: READY=1 means the daemon serves.
func (w *daemonWorld) health() map[string]any {
	w.t.Helper()
	r := w.api().do(w.api().cli, "GET", "/v1/health", "", "", nil, "health.schema.json")
	if r.status != 200 {
		w.t.Fatalf("health: %v", r)
	}
	return r.obj
}

// terminate sends SIGTERM and wants a clean exit.
func terminate(p *proc) {
	p.t.Helper()
	p.signal(syscall.SIGTERM)
	p.wantCode(0)
}

func memTotalMiB(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile("/proc/meminfo")
	must(t, err)
	for line := range strings.SplitSeq(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, err := strconv.Atoi(f[1])
			must(t, err)
			return kb / 1024
		}
	}
	t.Fatal("no MemTotal")
	return 0
}

const slotsConfig = "mode = \"slots\"\nhost_id = \"daemon-test\"\n"

// Every documented key loads, and the values apply. The daemon serves at READY, hostres run works against it,
// state survives restarts, and SIGTERM ends it cleanly even with clients waiting.
func TestDaemonServesAndRestarts(t *testing.T) {
	t.Parallel()
	w := newDaemonWorld(t)
	reserve := memTotalMiB(t) - 100 // a memory budget of about 100 MiB
	w.config("# hostres acceptance\n" + slotsConfig +
		"mem_reserve_mib = " + strconv.Itoa(reserve) + " # budget = MemTotal - reserve\n" +
		"mem_live_floor_mib = 0\nmem_max_pct = 400\ninteractive_max_per_tenant = 256\n" +
		"gpu_lock_delay_s = 0\ndrain_alert_s = 86400\nwait_alert_s = 604800\n")
	p, _ := w.start()
	if h := w.health(); h["host_id"] != "daemon-test" || h["mode"] != "slots" {
		t.Fatalf("health %v, want the configured host_id and mode", h)
	}
	api := w.api()
	api.setSwitch("pause_bg", 1) // admin.sock

	s := api.open("adhoc", 600, false)
	r := api.do(api.cli, "POST", "/v1/leases", s.secret, "lease-request.schema.json",
		leaseReq("big", "work", 1, 200, "none"), "lease.schema.json")
	if r.status != 422 || r.obj["code"] != "lease_rejected" {
		t.Fatalf("200 MiB against a budget of ~100 MiB: %v, want lease_rejected (mem_reserve_mib from the config)", r)
	}
	held := api.submit(s, leaseReq("held", "work", 1, 0, "none"))
	queued := api.submit(s, leaseReq("queued", "bg", 1, 0, "none"))

	// hostres run end to end: the daemon verifies and watches its peer.
	cli := w.command(w.env(), "run", "--", "/bin/true")
	cli.wantCode(0)
	w.command(w.env(), "status", "--json").wantCode(0)

	// A second daemon on the same state directory exits non-zero and disturbs nothing.
	n := w.notify()
	second := w.command(w.env("NOTIFY_SOCKET="+n.path), "daemon")
	if code := second.code(); code == 0 {
		t.Fatal("a second daemon on the same state directory exited 0")
	}
	select {
	case m := <-n.msgs:
		if slices.Contains(m.lines, "READY=1") {
			t.Fatal("the second daemon reported READY")
		}
	case <-time.After(200 * time.Millisecond):
	}
	w.health()

	// A long poll and an event stream are open while SIGTERM arrives. Both requests are written before the
	// health check connects, and the daemon accepts in arrival order: once health answers, both are accepted.
	written, ended := make(chan struct{}, 4), make(chan struct{}, 2)
	reqCtx := livewait.Context(t)
	for _, path := range []string{"/v1/leases/" + queued + "?wait_s=60&since_rev=1000", "/v1/events?since=0"} {
		go func() {
			defer func() { ended <- struct{}{} }()
			trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) {
				select {
				case written <- struct{}{}:
				default:
				}
			}}
			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(reqCtx, trace), "GET", "http://hostres"+path, nil)
			if err != nil {
				return
			}
			req.Header.Set("Hostres-Contract", "1.0")
			req.Header.Set("Authorization", "Bearer "+s.secret)
			if resp, err := api.cli.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}
	livewait.Recv(t, written, "the first open request written")
	livewait.Recv(t, written, "the second open request written")
	w.health()
	terminate(p)
	livewait.Recv(t, ended, "the first open request ends with the daemon")
	livewait.Recv(t, ended, "the second open request ends with the daemon")
	if conn, err := net.Dial("unix", w.clientSock()); err == nil {
		_ = conn.Close()
		t.Fatal("the client socket still accepts after the daemon exited")
	}

	stored := false
	must(t, filepath.Walk(filepath.Join(w.root, "home"), func(_ string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			stored = true
		}
		return err
	}))
	if !stored {
		t.Fatal("nothing was stored under the home directory (the state directory must survive a reboot)")
	}

	// A clean restart, then a killed daemon (the watchdog's way), keep the session and its lease.
	check := func(stage string) {
		t.Helper()
		if r := api.heartbeat(s); r.status != 200 {
			t.Fatalf("%s: heartbeat %v", stage, r)
		}
		v := api.do(api.cli, "GET", "/v1/leases/"+held, s.secret, "", nil, "lease.schema.json")
		if v.obj["state"] != "granted" {
			t.Fatalf("%s: lease %v, want still granted", stage, v)
		}
	}
	p, _ = w.start()
	check("after SIGTERM")
	must(t, syscall.Kill(p.cmd.Process.Pid, syscall.SIGKILL))
	<-p.done
	p, _ = w.start()
	check("after SIGKILL")
	terminate(p)
}

// Only mode is required; host_id defaults to the hostname. Without NOTIFY_SOCKET the daemon still runs.
func TestDaemonMinimalConfigWithoutNotify(t *testing.T) {
	t.Parallel()
	w := newDaemonWorld(t)
	w.config("mode = \"slots\"\n")
	p := w.command(w.env(), "daemon")
	api := w.api()
	eventually(t, "the daemon serves", func() bool {
		if p.exited() {
			_, stderr := p.output()
			t.Fatalf("hostres daemon exited %d; stderr:\n%s", p.cmd.ProcessState.ExitCode(), stderr)
		}
		r, err := api.try(api.cli, "GET", "/v1/health", "", nil)
		return err == nil && r.status == 200
	})
	host, err := os.Hostname()
	must(t, err)
	if got := w.health()["host_id"]; got != strings.ToLower(host) {
		t.Fatalf("host_id %v, want the hostname %q", got, strings.ToLower(host))
	}
	terminate(p)
}

// after READY the daemon sends WATCHDOG=1 at half of the watchdog interval systemd gives it.
func TestDaemonWatchdog(t *testing.T) {
	t.Parallel()
	w := newDaemonWorld(t)
	w.config(slotsConfig)
	n := w.notify()
	p := w.command(w.env("NOTIFY_SOCKET="+n.path,
		"WATCHDOG_USEC="+strconv.FormatInt(watchdog.Microseconds(), 10)), "daemon")
	last := await(p, n, "READY=1")
	var pings []time.Time
	if slices.Contains(last.lines, "WATCHDOG=1") {
		pings = append(pings, last.at)
	}
	for len(pings) < 3 {
		m := await(p, n, "WATCHDOG=1")
		if gap := m.at.Sub(last.at); gap >= watchdog {
			t.Fatalf("%v without a watchdog ping: systemd would kill the daemon (WatchdogSec %v)", gap, watchdog)
		}
		last = m
		pings = append(pings, m.at)
	}
	// Half the interval is 2 s; two gaps averaging under a quarter of it are a different schedule.
	if span := pings[2].Sub(pings[0]); span < watchdog/2 {
		t.Fatalf("three pings within %v, want one every %v", span, watchdog/2)
	}
	w.health()
	terminate(p)
}

// an invalid or missing config fails the load. The daemon exits non-zero with a message, never
// reports READY and serves nothing.
func TestDaemonRejectsInvalidConfig(t *testing.T) {
	t.Parallel()
	w := newDaemonWorld(t)
	// Control: this installation starts with a valid config.
	w.config(slotsConfig)
	p, _ := w.start()
	terminate(p)

	with := func(line string) string { return slotsConfig + line + "\n" }
	cases := map[string]string{
		"empty file":            "",
		"no mode":               "host_id = \"daemon-test\"\n",
		"unknown mode":          "mode = \"auto\"\n",
		"mode not a string":     "mode = 1\n",
		"unknown key":           with("cpu_capacity_tokens = 4"),
		"unknown table":         with("[daemon]\nmem_max_pct = 150"),
		"duplicate key":         with("mode = \"slots\""),
		"syntax error":          "mode = \"slots\n",
		"bad host_id":           "mode = \"slots\"\nhost_id = \"Bad_Host\"\n",
		"host_id not a string":  "mode = \"slots\"\nhost_id = 7\n",
		"string for an integer": with("mem_max_pct = \"150\""),
		"float for an integer":  with("mem_max_pct = 150.5"),
		"integer overflow":      with("mem_reserve_mib = 99999999999999999999"),
	}
	for key, bad := range map[string][]int{
		"mem_reserve_mib":            {-1, 1048577},
		"mem_live_floor_mib":         {-1, 1048577},
		"mem_max_pct":                {99, 401},
		"interactive_max_per_tenant": {0, 257},
		"gpu_lock_delay_s":           {-1, 86401},
		"drain_alert_s":              {-1, 86401},
		"wait_alert_s":               {59, 604801},
		"stray_grace_s":              {0, 86401},
	} {
		for _, v := range bad {
			cases[key+" = "+strconv.Itoa(v)] = with(key + " = " + strconv.Itoa(v))
		}
	}
	cases["missing file"] = ""

	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			w.t = t
			if name == "missing file" {
				must(t, os.Remove(w.configPath()))
				defer w.config(slotsConfig)
			} else {
				w.config(body)
			}
			n := w.notify()
			p := w.command(w.env("NOTIFY_SOCKET="+n.path), "daemon")
			ready := func() bool {
				for {
					select {
					case m := <-n.msgs:
						if slices.Contains(m.lines, "READY=1") {
							return true
						}
					case <-time.After(50 * time.Millisecond):
						return false
					}
				}
			}
			deadline := time.Now().Add(livenessLimit)
			for !p.exited() {
				if ready() {
					t.Fatalf("READY with an invalid config:\n%s", body)
				}
				if time.Now().After(deadline) {
					t.Fatalf("still running with an invalid config:\n%s", body)
				}
			}
			_, stderr := p.output()
			if code := p.code(); code == 0 || strings.TrimSpace(stderr) == "" {
				t.Fatalf("exit %d, stderr %q, want a failure with a message for:\n%s", code, stderr, body)
			}
			if ready() {
				t.Fatalf("READY with an invalid config:\n%s", body)
			}
			if conn, err := net.Dial("unix", w.clientSock()); err == nil {
				_ = conn.Close()
				t.Fatal("the client socket is served")
			}
		})
	}
}
