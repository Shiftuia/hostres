package acceptance_test

// One daemon in-process on unix sockets, with the fake clock and fake host, and a store the test opens itself.
// The fake host (acceptance/fakehost) mirrors its cgroup tree into a directory, so the real inotify adapter
// and os.DirFS read it.
// Every request sent and reply received is validated against contracts/v1. No regex.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/adapters/inotify"
	"github.com/Shiftuia/hostres/adapters/pidfd"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/daemon"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
)

const (
	modulePath = "github.com/Shiftuia/hostres"
	testHostID = "testhost"
)

// livenessLimit only turns a hang into a failure. No outcome depends on it.
var livenessLimit = livewait.Limit()

var clientAToken = strings.Repeat("fa", 16)
var clientCToken = strings.Repeat("7a", 16)

type harness struct {
	t     *testing.T
	clk   *fakeClock
	host  *fakehost.Host
	real  bool // peer verification with the real pidfd adapter and the real /proc (CLI tests)
	cfg   daemon.Config
	root  string // XDG_RUNTIME_DIR; the sockets are in root/hostres
	db    string
	st    *store.Store
	cli   *http.Client
	adm   *http.Client
	stopF func()
	d     *daemon.Daemon // the running daemon, for its Fatal channel
}

type opts struct {
	mode      contractv1.Mode
	realPeers bool
	strays    bool // the default stray_grace_s; otherwise a day, as the step-5 cases pin drains, not S-16
}

func cgroupMode() opts { return opts{mode: contractv1.ModeCgroup} }
func slotsMode() opts  { return opts{mode: contractv1.ModeSlots} }

func newHarness(t *testing.T, o opts) *harness {
	t.Helper()
	root, err := os.MkdirTemp("", "hr5")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if len(root)+len("/hostres/hostres.sock") > 100 {
		t.Fatalf("temp dir %q is too long for a unix socket path; set TMPDIR to a shorter directory", root)
	}
	state := t.TempDir()
	clk := newFakeClock()
	h := &harness{t: t, clk: clk, host: fakehost.NewOnDisk(t, clk), root: root, real: o.realPeers,
		db: filepath.Join(state, "hostres.db")}
	if o.realPeers {
		h.host.UseRealProc()
	}
	must(t, os.MkdirAll(filepath.Join(state, "tokens"), 0o700))
	for tenant, tok := range map[string]string{"client-a": clientAToken, "client-c": clientCToken} {
		must(t, os.WriteFile(filepath.Join(state, "tokens", tenant), []byte(tok+"\n"), 0o600))
	}
	h.cfg = daemon.DefaultConfig()
	if !o.strays {
		h.cfg.StrayGraceS = 86400
	}
	h.cfg.Mode = o.mode
	h.cfg.HostID = testHostID
	h.cfg.StateDir = state
	h.cfg.SocketDir = filepath.Join(root, "hostres")
	h.cli = unixClient(h.clientSock())
	h.adm = unixClient(filepath.Join(h.cfg.SocketDir, "admin.sock"))
	t.Cleanup(h.stop)
	t.Cleanup(h.host.Finish) // runs first
	h.start()
	return h
}

// must fails the test on err.
func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (h *harness) clientSock() string { return filepath.Join(h.cfg.SocketDir, "hostres.sock") }
func (h *harness) endpoint() string   { return "unix://" + h.clientSock() }

func unixClient(path string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		DisableKeepAlives: true,
	}}
}

// start runs a daemon through Daemon.Run and, in cgroup mode with D-Bus up, waits for reclaim_done.
func (h *harness) start() {
	h.t.Helper()
	st, err := store.Open(context.Background(), h.db)
	must(h.t, err)
	h.st = st
	var devfs fs.FS = fstest.MapFS{"dri/renderD128": {Mode: fs.ModeDevice | fs.ModeCharDevice}}
	o := daemon.Options{Store: st, Clock: h.clk, ProcFS: h.host.ProcFS(), DevFS: devfs}
	var closers []func()
	if h.real {
		w, err := pidfd.New(h.host.ProcFS())
		must(h.t, err)
		o.PidWatcher = w
		closers = append(closers, func() { _ = w.Close() })
	} else {
		o.PidWatcher = h.host.PidWatcher()
	}
	if h.cfg.Mode == contractv1.ModeCgroup {
		w, err := inotify.New(h.host.Dir())
		must(h.t, err)
		closers = append(closers, func() { _ = w.Close() })
		o.Systemd, o.CgroupFS, o.CgroupRoot, o.Watcher = h.host.Systemd(), os.DirFS(h.host.Dir()), fakehost.CgRoot, w
	}
	d, err := daemon.New(h.cfg, o)
	must(h.t, err)
	h.d = d
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	h.stopF = func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				h.t.Logf("daemon Run: %v", err)
			}
		case <-time.After(livenessLimit):
			h.t.Error("daemon did not stop")
		}
		for _, c := range closers {
			c()
		}
		_ = st.Close()
	}
	eventually(h.t, "daemon serving", func() bool {
		select {
		case err := <-done:
			done <- err
			h.t.Fatalf("daemon exited during start: %v", err)
		default:
		}
		req, _ := http.NewRequest("GET", "http://hostres/v1/health", nil)
		resp, err := h.cli.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	if h.cfg.Mode == contractv1.ModeCgroup && !h.host.IsDown() {
		h.awaitReclaim()
	}
}

func (h *harness) stop() {
	if h.stopF != nil {
		h.stopF()
		h.stopF = nil
	}
}

func (h *harness) awaitReclaim() {
	h.t.Helper()
	eventually(h.t, "reclaim_done of this start", func() bool {
		return h.dbInt("SELECT count(*) FROM events WHERE kind = 'reclaim_done' AND epoch = (SELECT max(epoch) FROM daemon_starts)") == 1
	})
}

// restoreDBus brings the fake user manager back and moves the clock to phase B's 5 s retry until it commits.
func (h *harness) restoreDBus() {
	h.t.Helper()
	h.host.SetDown(false)
	eventually(h.t, "reclaim_done after D-Bus returned", func() bool {
		if h.dbInt("SELECT count(*) FROM events WHERE kind = 'reclaim_done' AND epoch = (SELECT max(epoch) FROM daemon_starts)") == 1 {
			return true
		}
		// The retry timer may not be armed yet: move the clock only to a timer due within the 5 s retry.
		h.clk.AdvanceToTimerWithin(5 * time.Second)
		return false
	})
}

// eventually polls a monotone condition; the liveness bound is only a hang guard.
func eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	livewait.Until(t, what, cond)
}

// ---- HTTP ----

type reply struct {
	status int
	raw    []byte
	obj    map[string]any
}

func (r reply) String() string { return http.StatusText(r.status) + " " + string(r.raw) }

// try performs one request without failing the test, for goroutines and expected failures.
func (h *harness) try(cl *http.Client, method, path, secret string, body any) (reply, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return reply{}, err
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), livenessLimit)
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
	resp, err := cl.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return reply{}, err
	}
	return reply{status: resp.StatusCode, raw: raw}, nil
}

// do sends a request, validating the request body against reqSchema and the reply against okSchema (2xx) or
// error.schema.json.
func (h *harness) do(cl *http.Client, method, path, secret, reqSchema string, body any, okSchema string) reply {
	h.t.Helper()
	if reqSchema != "" {
		b, err := json.Marshal(body)
		must(h.t, err)
		if _, err := contractv1.Decode(reqSchema, b); err != nil {
			h.t.Fatalf("test bug: %s: %v\n%s", reqSchema, err, b)
		}
	}
	r, err := h.try(cl, method, path, secret, body)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	schema := okSchema
	if r.status >= 300 {
		schema = "error.schema.json"
	}
	if _, err := contractv1.Decode(schema, r.raw); err != nil {
		h.t.Fatalf("%s %s: HTTP %d does not validate against %s: %v\n%s", method, path, r.status, schema, err, r.raw)
	}
	r.obj = decodeObj(h.t, r.raw)
	return r
}

func decodeObj(t testing.TB, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		t.Fatalf("not a JSON object: %v: %s", err, raw)
	}
	return m
}

type sess struct{ id, secret string }

func openBody(tenant string, ttl int, bind bool) map[string]any {
	b := map[string]any{"tenant": tenant, "holder": "acceptance-" + tenant, "ttl_s": ttl, "bind_peer": bind}
	switch tenant {
	case "client-a":
		b["tenant_token"] = clientAToken
	case "client-c":
		b["tenant_token"] = clientCToken
	}
	return b
}

func (h *harness) openRaw(body map[string]any) reply {
	h.t.Helper()
	return h.do(h.cli, "POST", "/v1/sessions", "", "session-open.schema.json", body, "session.schema.json")
}

func (h *harness) open(tenant string, ttl int, bind bool) sess {
	h.t.Helper()
	r := h.openRaw(openBody(tenant, ttl, bind))
	if r.status >= 300 {
		h.t.Fatalf("open session (bind_peer=%v): %v", bind, r)
	}
	if r.obj["bind_peer"] != bind || r.obj["state"] != "active" {
		h.t.Fatalf("session view: %v, want active with bind_peer=%v", r, bind)
	}
	return sess{id: str(h.t, r.obj, "session_id"), secret: str(h.t, r.obj, "secret")}
}

func str(t testing.TB, m map[string]any, key string) string {
	t.Helper()
	s, ok := m[key].(string)
	if !ok {
		t.Fatalf("%s: not a string in %v", key, m)
	}
	return s
}

func leaseReq(requestID, class string, cpu, mem int, gpu string) map[string]any {
	return map[string]any{"request_id": requestID, "class": class, "cpu_tokens": cpu, "mem_mib": mem, "gpu": gpu}
}

// submit submits a new lease and returns its id.
func (h *harness) submit(s sess, req map[string]any) string {
	h.t.Helper()
	r := h.do(h.cli, "POST", "/v1/leases", s.secret, "lease-request.schema.json", req, "lease.schema.json")
	if r.status != http.StatusCreated {
		h.t.Fatalf("submit: %v", r)
	}
	return str(h.t, r.obj, "lease_id")
}

func (h *harness) heartbeat(s sess) reply {
	h.t.Helper()
	return h.do(h.cli, "POST", "/v1/sessions/"+s.id+"/heartbeat", s.secret, "heartbeat-request.schema.json",
		map[string]any{}, "heartbeat-response.schema.json")
}

func (h *harness) release(s sess, id, outcome string) reply {
	h.t.Helper()
	return h.do(h.cli, "POST", "/v1/leases/"+id+"/release", s.secret, "release-request.schema.json",
		map[string]any{"outcome": outcome}, "release-receipt.schema.json")
}

func (h *harness) setSwitch(key string, value int) reply {
	h.t.Helper()
	return h.do(h.adm, "POST", "/v1/admin/switches", "", "switch-set.schema.json",
		map[string]any{"key": key, "value": value, "actor": "cli", "reason_code": "test"}, "switch-record.schema.json")
}

func (h *harness) metrics() map[string]any {
	h.t.Helper()
	return h.do(h.cli, "GET", "/v1/metrics", "", "", nil, "metrics.schema.json").obj
}

// lastSeq is the seq of the daemon's last committed event, 0 if none: from the database when the harness has one,
// otherwise (an HTTP-only view of a daemon) from /v1/metrics.
func (h *harness) lastSeq() int64 {
	h.t.Helper()
	if h.st != nil {
		return h.dbInt("SELECT coalesce(max(seq), 0) FROM events")
	}
	n, _ := h.metrics()["last_event_seq"].(json.Number).Int64()
	return n
}

// events returns every event of the stream, in order, up to and including the daemon's last committed one.
func (h *harness) events() []map[string]any {
	h.t.Helper()
	last := h.lastSeq()
	if last == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), livenessLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://hostres/v1/events?since=0", nil)
	must(h.t, err)
	resp, err := h.cli.Do(req)
	must(h.t, err)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("GET /v1/events: HTTP %d", resp.StatusCode)
	}
	var out []map[string]any
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 2<<20)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		raw := []byte(strings.TrimSpace(data))
		if _, err := contractv1.Decode("event.schema.json", raw); err != nil {
			h.t.Fatalf("event does not validate: %v\n%s", err, raw)
		}
		ev := decodeObj(h.t, raw)
		out = append(out, ev)
		if n, _ := ev["seq"].(json.Number).Int64(); n >= last {
			return out
		}
	}
	h.t.Fatalf("event stream ended before seq %d: %v", last, sc.Err())
	return nil
}

func eventsOf(evs []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, e := range evs {
		if e["kind"] == kind {
			out = append(out, e)
		}
	}
	return out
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

// leaseState is "state" or "state/end_reason".
func (h *harness) leaseState(id string) string {
	h.t.Helper()
	return h.dbString("SELECT state || coalesce('/' || end_reason, '') FROM leases WHERE id = ?", id)
}

// sessionState is "state" or "state/end_reason".
func (h *harness) sessionState(id string) string {
	h.t.Helper()
	return h.dbString("SELECT state || coalesce('/' || end_reason, '') FROM sessions WHERE id = ?", id)
}

func (h *harness) awaitLeaseState(id, want string) {
	h.t.Helper()
	var got string
	if !livewait.Poll(context.Background(), livenessLimit, func() bool { got = h.leaseState(id); return got == want }) {
		h.t.Fatalf("lease %s is %s, want %s", id, got, want)
	}
}

func (h *harness) wantLease(id, want string) {
	h.t.Helper()
	if got := h.leaseState(id); got != want {
		h.t.Fatalf("lease %s is %s, want %s", id, got, want)
	}
}

func leaseSlice(class, id string) string {
	return "res-" + class + "-L" + strings.ReplaceAll(id, "-", "") + ".slice"
}
