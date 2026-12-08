package acceptance_test

// Harness for the Ф2 step 4 acceptance tests, carried over from acceptance/step3 and extended for cgroup mode:
// one daemon in-process on unix sockets in a short temp directory, the test-owned fake clock and host
// (acceptance/fakehost: Systemd, CgroupFS, ProcFS, the notifier, PidWatcher), and a store opened by the test so it can
// inject commit failures. Every request body sent and every reply received is validated through
// contractv1. No regex, no network beyond the unix sockets.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/daemon"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
)

const (
	repoRoot       = "../.."
	modulePath     = "github.com/Shiftuia/hostres"
	testHostID     = "testhost"
	contractHeader = "Hostres-Contract"
	contractValue  = "1.0"
)

// callTimeout bounds a harness call, Start or Stop in real time; it only turns a hang into a failure.
var callTimeout = livewait.Limit()

var errInjected = errors.New("injected commit failure (acceptance step 4)")

// Tenant tokens written to $STATE_DIR/tokens/<tenant>. 32 characters each.
var tenantTokens = map[string]string{
	"client-a": strings.Repeat("fa", 16),
	"client-b": strings.Repeat("5d", 16),
	"client-c": strings.Repeat("7a", 16),
}

// HTTP status per error code (the spec's wire contract).
var statusOfCode = map[string]int{
	"invalid_request": 400, "unauthorized": 401, "forbidden": 403, "not_owner": 403, "not_placed": 403,
	"unknown_session": 404, "unknown_lease": 404, "idempotency_conflict": 409, "invalid_transition": 409,
	"session_ended": 410, "lease_released": 410, "lease_expired": 410, "lease_cancelled": 410,
	"lease_timed_out": 410, "lease_revoked": 410, "cursor_unknown": 410, "lease_rejected": 422,
	"unsupported_version": 426, "daemon_recovering": 503, "internal": 500,
}

type harness struct {
	t         *testing.T
	clk       *fakeClock
	cfg       daemon.Config
	stateDir  string
	sockDir   string
	dbPath    string
	gpu       bool
	host      *fakehost.Host
	st        *store.Store
	d         *daemon.Daemon
	runCancel context.CancelFunc
	runDone   chan runResult
	cli, adm  *http.Client

	repMu   sync.Mutex
	replies []proxied // every reply the harness itself received (method, path, status), for "the only 503s" checks
}

// shortDir makes a directory for the sockets with a path well under the 108-byte sun_path limit.
func shortDir(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hr4")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if len(dir)+len("/hostres/admin.sock") > 100 {
		t.Fatalf("temp dir %q is too long for a unix socket path; set TMPDIR to a shorter directory", dir)
	}
	return filepath.Join(dir, "hostres")
}

// newHarness starts a cgroup-mode daemon with the spec's config defaults and a GPU at renderD128, and waits
// for its reclaim phase B (step-3 lifecycle). Mutators adjust the config before the start.
func newHarness(t *testing.T, mut ...func(*daemon.Config)) *harness {
	t.Helper()
	h := newStoppedHarness(t, mut...)
	h.start()
	return h
}

func newStoppedHarness(t *testing.T, mut ...func(*daemon.Config)) *harness {
	t.Helper()
	clk := newFakeClock()
	h := &harness{t: t, clk: clk, stateDir: t.TempDir(), sockDir: shortDir(t), gpu: true, host: fakehost.New(t, clk)}
	h.dbPath = filepath.Join(h.stateDir, "hostres.db")
	tokDir := filepath.Join(h.stateDir, "tokens")
	if err := os.MkdirAll(tokDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for tenant, tok := range tenantTokens {
		if err := os.WriteFile(filepath.Join(tokDir, tenant), []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h.cfg = daemon.DefaultConfig()
	h.cfg.StrayGraceS = 86400 // step 4 pins drains; the S-16 cases restore the default (strayGrace)
	h.cfg.Mode = contractv1.ModeCgroup
	h.cfg.HostID = testHostID
	h.cfg.StateDir = h.stateDir
	h.cfg.SocketDir = h.sockDir
	for _, m := range mut {
		m(&h.cfg)
	}
	h.cli = unixClient(h.clientSock())
	h.adm = unixClient(h.adminSock())
	t.Cleanup(h.shutdown)
	t.Cleanup(h.host.Finish) // runs first: blocked fake calls return before the daemon stops
	return h
}

func (h *harness) clientSock() string { return filepath.Join(h.sockDir, "hostres.sock") }
func (h *harness) adminSock() string  { return filepath.Join(h.sockDir, "admin.sock") }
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

func (h *harness) openStore() {
	h.t.Helper()
	st, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		h.t.Fatalf("store.Open: %v", err)
	}
	h.st = st
}

// options wires every port to the fake host. Each start gets a fresh notifier, as a new process would.
func (h *harness) options() daemon.Options {
	return daemon.Options{Store: h.st, Clock: h.clk, ProcFS: h.host.ProcFS(), DevFS: devFS(h.gpu),
		Systemd: h.host.Systemd(), CgroupFS: probedCgroupFS{h.host.CgroupFS(), h.clk}, CgroupRoot: fakehost.CgRoot,
		Watcher: h.host.NewWatcher(), PidWatcher: h.host.PidWatcher()}
}

// tryStart opens the store if needed and starts a daemon; it returns Start's error (the daemon is kept only on
// success). Start returns once reclaim phase A has committed (step-3 lifecycle).
func (h *harness) tryStart() error {
	h.t.Helper()
	if h.st == nil {
		h.openStore()
	}
	d, err := daemon.New(h.cfg, h.options())
	if err != nil {
		h.t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	if err := d.Start(ctx); err != nil {
		return err
	}
	h.d = d
	return nil
}

// statusReady probes GET /v1/status directly without recording into h.replies; HTTP 200 means phase A committed.
func (h *harness) statusReady() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://hostres/v1/status", nil)
	if err != nil {
		return false
	}
	req.Header.Set(contractHeader, contractValue)
	resp, err := h.cli.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

type runResult struct{ err error }

// start starts the daemon through Daemon.Run and, unless the fake D-Bus is down, waits for phase B (reclaim_done).
func (h *harness) start() {
	h.t.Helper()
	if h.st == nil {
		h.openStore()
	}
	d, err := daemon.New(h.cfg, h.options())
	if err != nil {
		h.t.Fatalf("daemon.New: %v", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan runResult, 1)
	go func() {
		done <- runResult{err: d.Run(runCtx)}
	}()
	var exited *runResult
	ready := livewait.Poll(context.Background(), callTimeout, func() bool {
		select {
		case res := <-done:
			exited = &res
			return true
		default:
		}
		return h.statusReady()
	})
	if exited != nil {
		cancel()
		h.t.Fatalf("daemon Run exited during start: %v", exited.err)
	}
	if !ready {
		cancel()
		<-done
		h.t.Fatalf("daemon Run did not become ready within %v", callTimeout)
	}
	h.d, h.runCancel, h.runDone = d, cancel, done
	if !h.host.IsDown() {
		h.awaitPhaseB()
	}
}

// awaitFatal waits for Daemon.Run to return a non-nil fatal error within livenessLimit (crash-only).
// The store remains open for read-only DB inspection until h.stop() or h.restartAfterCrash().
func (h *harness) awaitFatal() {
	h.t.Helper()
	if h.runDone == nil {
		h.t.Fatal("awaitFatal called without a daemon started via Run")
	}
	select {
	case res := <-h.runDone:
		h.runCancel()
		h.runCancel, h.runDone, h.d = nil, nil, nil
		if res.err == nil {
			h.t.Fatal("Daemon.Run returned nil after a failed writer commit, want a non-nil fatal error (D-093)")
		}
	case <-time.After(livenessLimit):
		h.t.Fatalf("Daemon.Run did not exit with a fatal error within %v after a failed writer commit (D-093)", livenessLimit)
	}
}

// assertNotServing checks that the crashed daemon stopped serving on its client socket.
func (h *harness) assertNotServing() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://hostres/v1/health", nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set(contractHeader, contractValue)
	resp, err := h.cli.Do(req)
	if err == nil {
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		h.t.Fatalf("crashed daemon still serving GET /v1/health: HTTP %d %s", resp.StatusCode, raw)
	}
}

// assertNoActivityAfter verifies crash-only rule (a): no grant, preparation, or stop was issued after the failure.
func (h *harness) assertNoActivityAfter(failMark uint64, beforeFail int64) {
	h.t.Helper()
	if cs := h.host.CallsSince(failMark, "StartTransientUnit", ""); len(cs) != 0 {
		h.t.Fatalf("StartTransientUnit called after failed writer commit: %v", cs)
	}
	if cs := h.host.CallsSince(failMark, "StopUnit", ""); len(cs) != 0 {
		h.t.Fatalf("StopUnit called after failed writer commit: %v", cs)
	}
	if n := h.dbInt("SELECT count(*) FROM events WHERE seq > ? AND kind = 'lease_granted'", beforeFail); n != 0 {
		h.t.Fatalf("%d lease_granted event(s) committed after failed writer commit", n)
	}
}

// restartAfterCrash closes the old store handle, advances the clock by downtime (same boot), and starts a fresh
// daemon on the same database file and host state.
func (h *harness) restartAfterCrash(downtime time.Duration) {
	h.t.Helper()
	h.stop()
	h.clk.Advance(downtime)
	h.start()
}

// stop stops the daemon (a kill, as far as state goes: Stop commits nothing) and closes the store.
func (h *harness) stop() {
	h.t.Helper()
	if h.runCancel != nil {
		h.runCancel()
		if h.runDone != nil {
			select {
			case res := <-h.runDone:
				if res.err != nil && !errors.Is(res.err, context.Canceled) {
					h.t.Fatalf("daemon Run on stop: %v", res.err)
				}
			case <-time.After(callTimeout):
				h.t.Fatalf("daemon Run did not stop within %v", callTimeout)
			}
			h.runDone = nil
		}
		h.runCancel = nil
		h.d = nil
	} else if h.d != nil {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		err := h.d.Stop(ctx)
		cancel()
		h.d = nil
		if err != nil {
			h.t.Fatalf("daemon Stop: %v", err)
		}
	}
	if h.st != nil {
		if err := h.st.Close(); err != nil {
			h.t.Fatalf("store Close: %v", err)
		}
		h.st = nil
	}
}

func (h *harness) shutdown() {
	if h.runCancel != nil {
		h.runCancel()
		if h.runDone != nil {
			select {
			case <-h.runDone:
			case <-time.After(callTimeout):
			}
			h.runDone = nil
		}
		h.runCancel = nil
		h.d = nil
	} else if h.d != nil {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		_ = h.d.Stop(ctx)
		cancel()
		h.d = nil
	}
	if h.st != nil {
		_ = h.st.Close()
		h.st = nil
	}
}

// restart kills the daemon, lets downtime pass on both clocks (same boot) and starts a new daemon on the same
// state directory and database file.
func (h *harness) restart(downtime time.Duration) {
	h.t.Helper()
	h.stop()
	h.clk.Advance(downtime)
	h.start()
}

// reboot kills the daemon, reboots the fake host (new boot id, no units or slices, boot clock restarted) and
// starts again.
func (h *harness) reboot(downtime time.Duration) {
	h.t.Helper()
	h.stop()
	h.clk.Reboot(downtime)
	h.host.Reboot(fakehost.BootID2)
	h.start()
}

// ---- HTTP ----

type sockKind int

const (
	clientSocket sockKind = iota
	adminSocket
)

type reply struct {
	sentAt, receivedAt time.Time // HTTP round trip, excluding test schema validation
	status             int
	raw                []byte
	obj                map[string]any // the JSON body (numbers as json.Number)
	hdr                http.Header
}

func (r reply) code() string { s, _ := r.obj["code"].(string); return s }

func (r reply) String() string { return fmt.Sprintf("HTTP %d %s", r.status, r.raw) }

// do sends one request. body is nil, []byte (sent verbatim, not validated) or a value marshalled to JSON and
// validated with reqSchema first. A 2xx reply must decode with respSchema; any other reply must decode as
// error.schema.json and carry the HTTP status of its code (the spec's wire contract). Every reply carries
// Hostres-Contract with major 1.
func (h *harness) do(sock sockKind, method, path, secret, reqSchema string, body any, respSchema string) reply {
	h.t.Helper()
	return h.doContext(context.Background(), sock, method, path, secret, reqSchema, body, respSchema)
}

func (h *harness) doContext(parent context.Context, sock sockKind, method, path, secret, reqSchema string, body any, respSchema string) reply {
	h.t.Helper()
	var payload []byte
	switch b := body.(type) {
	case nil:
	case []byte:
		payload = b
	default:
		var err error
		if payload, err = json.Marshal(b); err != nil {
			h.t.Fatalf("marshal request: %v", err)
		}
		if reqSchema != "" {
			if _, err := contractv1.Decode(reqSchema, payload); err != nil {
				h.t.Fatalf("test bug: request body does not validate against %s: %v\n%s", reqSchema, err, payload)
			}
		}
	}
	ctx, cancel := context.WithTimeout(parent, callTimeout)
	defer cancel()
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://hostres"+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(contractHeader, contractValue)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	cl := h.cli
	if sock == adminSocket {
		cl = h.adm
	}
	sentAt := time.Now()
	resp, err := cl.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	r := reply{status: resp.StatusCode, raw: raw, hdr: resp.Header, sentAt: sentAt, receivedAt: time.Now()}
	h.repMu.Lock()
	h.replies = append(h.replies, proxied{method: method, path: req.URL.Path, at: h.clk.Boot(), status: r.status, body: raw})
	h.repMu.Unlock()
	if v := resp.Header.Get(contractHeader); !strings.HasPrefix(v, "1.") {
		h.t.Errorf("%s %s: reply header %s = %q, want major 1 (contracts/README.md)", method, path, contractHeader, v)
	}
	if r.status >= 200 && r.status < 300 {
		if respSchema != "" {
			if _, err := contractv1.Decode(respSchema, raw); err != nil {
				h.t.Fatalf("%s %s: HTTP %d reply does not validate against %s: %v\n%s", method, path, r.status, respSchema, err, raw)
			}
		}
	} else {
		if _, err := contractv1.Decode("error.schema.json", raw); err != nil {
			h.t.Fatalf("%s %s: HTTP %d reply does not validate against error.schema.json: %v\n%s", method, path, r.status, err, raw)
		}
	}
	if len(raw) > 0 {
		r.obj = decodeObj(h.t, raw)
	}
	if r.status >= 300 {
		if want, ok := statusOfCode[r.code()]; !ok || want != r.status {
			h.t.Errorf("%s %s: code %q came with HTTP %d, contracts/README.md says %d", method, path, r.code(), r.status, want)
		}
	}
	return r
}

func decodeObj(t testing.TB, raw []byte) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatalf("decode JSON object: %v\n%s", err, raw)
	}
	return m
}

func ok2xx(t testing.TB, r reply, what string) {
	t.Helper()
	if r.status < 200 || r.status > 299 {
		t.Fatalf("%s: want 2xx, got %v", what, r)
	}
}

// wantErr checks a non-2xx reply's code (its HTTP status was already checked against the code by do).
func wantErr(t testing.TB, r reply, code string) {
	t.Helper()
	if r.status < 300 || r.code() != code {
		t.Fatalf("want error %q (HTTP %d), got %v", code, statusOfCode[code], r)
	}
}

// ---- sessions and leases ----

type sess struct{ id, secret, tenant string }

func (h *harness) open(tenant string, ttl int) sess {
	h.t.Helper()
	body := map[string]any{"tenant": tenant, "holder": "acc-" + tenant, "ttl_s": ttl}
	if tok, ok := tenantTokens[tenant]; ok {
		body["tenant_token"] = tok
	}
	r := h.do(clientSocket, "POST", "/v1/sessions", "", "session-open.schema.json", body, "session.schema.json")
	ok2xx(h.t, r, "open session")
	s := sess{id: str(h.t, r.obj, "session_id"), tenant: tenant}
	s.secret = str(h.t, r.obj, "secret")
	if str(h.t, r.obj, "state") != "active" || num(h.t, r.obj, "ttl_s") != int64(ttl) {
		h.t.Fatalf("open session: %v", r)
	}
	return s
}

func (h *harness) heartbeat(s sess) reply {
	h.t.Helper()
	return h.do(clientSocket, "POST", "/v1/sessions/"+s.id+"/heartbeat", s.secret, "heartbeat-request.schema.json",
		map[string]any{}, "heartbeat-response.schema.json")
}

func (h *harness) closeSession(s sess, outcome string) reply {
	h.t.Helper()
	return h.do(clientSocket, "POST", "/v1/sessions/"+s.id+"/close", s.secret, "session-close.schema.json",
		map[string]any{"outcome": outcome}, "session.schema.json")
}

// leaseReq builds a lease request; kv adds optional members ("wait_timeout_s", 60, "max_hold_s", 600, ...).
func leaseReq(requestID, class string, cpu, mem int, gpu string, kv ...any) map[string]any {
	m := map[string]any{"request_id": requestID, "class": class, "cpu_tokens": cpu, "mem_mib": mem, "gpu": gpu}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

func (h *harness) submit(s sess, req any) reply {
	h.t.Helper()
	return h.do(clientSocket, "POST", "/v1/leases", s.secret, "lease-request.schema.json", req, "lease.schema.json")
}

// submitOK submits and requires 201 (new lease); it returns the lease view.
func (h *harness) submitOK(s sess, req any) map[string]any {
	h.t.Helper()
	r := h.submit(s, req)
	if r.status != http.StatusCreated {
		h.t.Fatalf("submit: want 201 (new lease), got %v", r)
	}
	return r.obj
}

func (h *harness) getLease(s sess, id string) map[string]any {
	h.t.Helper()
	r := h.do(clientSocket, "GET", "/v1/leases/"+id, s.secret, "", nil, "lease.schema.json")
	if r.status != http.StatusOK {
		h.t.Fatalf("GET lease %s: %v", id, r)
	}
	return r.obj
}

func (h *harness) lookup(s sess, requestID string) reply {
	h.t.Helper()
	return h.do(clientSocket, "GET", "/v1/sessions/"+s.id+"/lease?request_id="+requestID, s.secret, "", nil, "lease.schema.json")
}

func (h *harness) release(s sess, id, outcome string) reply {
	h.t.Helper()
	return h.do(clientSocket, "POST", "/v1/leases/"+id+"/release", s.secret, "release-request.schema.json",
		map[string]any{"outcome": outcome}, "release-receipt.schema.json")
}

// confirm is hostres exec's call: no bearer.
func (h *harness) confirm(id string) reply {
	h.t.Helper()
	return h.do(clientSocket, "POST", "/v1/leases/"+id+"/confirm", "", "", nil, "lease.schema.json")
}

func (h *harness) setSwitch(key string, value int) reply {
	h.t.Helper()
	return h.do(adminSocket, "POST", "/v1/admin/switches", "", "switch-set.schema.json",
		map[string]any{"key": key, "value": value, "actor": "cli", "reason_code": "test"}, "switch-record.schema.json")
}

// setSwitchRaw sends a switch-set body without validating it first (for out-of-range values).
func (h *harness) setSwitchRaw(key string, value int) reply {
	h.t.Helper()
	body := fmt.Sprintf(`{"key":%q,"value":%d,"actor":"cli","reason_code":"test"}`, key, value)
	return h.do(adminSocket, "POST", "/v1/admin/switches", "", "", []byte(body), "switch-record.schema.json")
}

func (h *harness) revoke(id string) reply {
	h.t.Helper()
	return h.do(adminSocket, "POST", "/v1/admin/leases/"+id+"/revoke", "", "revoke-request.schema.json",
		map[string]any{"actor": "cli", "reason_code": "test"}, "lease.schema.json")
}

// doExpectCrash sends a request whose writer commit is expected to fail under crash-only: the daemon
// stops serving and exits fatally, so the caller sees either HTTP 500 internal or a transport error, never 2xx.
func (h *harness) doExpectCrash(sock sockKind, method, path, secret, reqSchema string, body any) {
	h.t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		h.t.Fatalf("marshal request: %v", err)
	}
	if reqSchema != "" {
		if _, err := contractv1.Decode(reqSchema, payload); err != nil {
			h.t.Fatalf("test bug: request body does not validate against %s: %v\n%s", reqSchema, err, payload)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://hostres"+path, bytes.NewReader(payload))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(contractHeader, contractValue)
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	cl := h.cli
	if sock == adminSocket {
		cl = h.adm
	}
	resp, err := cl.Do(req)
	if err != nil {
		return // connection closed / reset as daemon stopped serving
	}
	defer func() { _ = resp.Body.Close() }()
	if err := validateCrashResponse(resp); err != nil {
		h.t.Fatalf("%s %s after failed commit: %v", method, path, err)
	}
}

func validateCrashResponse(resp *http.Response) error {
	if resp.StatusCode != http.StatusInternalServerError {
		return fmt.Errorf("HTTP %d, want 500 internal or transport error (D-093)", resp.StatusCode)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil // a crash can also interrupt the body after HTTP 500 headers
	}
	decoded, err := contractv1.Decode("error.schema.json", raw)
	if err != nil {
		return fmt.Errorf("HTTP 500 does not validate against error.schema.json: %w\n%s", err, raw)
	}
	if code := decoded.(*contractv1.ErrorReply).Code; code != contractv1.ErrorCodeInternal {
		return fmt.Errorf("HTTP 500 code %v, want internal", code)
	}
	return nil
}

func (h *harness) releaseExpectCrash(s sess, id, outcome string) {
	h.t.Helper()
	h.doExpectCrash(clientSocket, "POST", "/v1/leases/"+id+"/release", s.secret, "release-request.schema.json",
		map[string]any{"outcome": outcome})
}

func (h *harness) revokeExpectCrash(id string) {
	h.t.Helper()
	h.doExpectCrash(adminSocket, "POST", "/v1/admin/leases/"+id+"/revoke", "", "revoke-request.schema.json",
		map[string]any{"actor": "cli", "reason_code": "test"})
}

func (h *harness) status() map[string]any {
	h.t.Helper()
	r := h.do(clientSocket, "GET", "/v1/status", "", "", nil, "status.schema.json")
	ok2xx(h.t, r, "status")
	return r.obj
}

func (h *harness) metrics() map[string]any {
	h.t.Helper()
	r := h.do(clientSocket, "GET", "/v1/metrics", "", "", nil, "metrics.schema.json")
	ok2xx(h.t, r, "metrics")
	return r.obj
}

func (h *harness) health() map[string]any {
	h.t.Helper()
	r := h.do(clientSocket, "GET", "/v1/health", "", "", nil, "health.schema.json")
	ok2xx(h.t, r, "health")
	return r.obj
}

func healthCheck(t testing.TB, hl map[string]any, check string) string {
	t.Helper()
	for _, c := range list(t, hl, "checks") {
		if str(t, c, "check") == check {
			return str(t, c, "result")
		}
	}
	return ""
}

// ---- JSON access ----

func get(v any, path ...string) any {
	for _, k := range path {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func has(v any, path ...string) bool {
	parent := get(v, path[:len(path)-1]...)
	m, ok := parent.(map[string]any)
	if !ok {
		return false
	}
	_, ok = m[path[len(path)-1]]
	return ok
}

func str(t testing.TB, v any, path ...string) string {
	t.Helper()
	s, ok := get(v, path...).(string)
	if !ok {
		t.Fatalf("%s: not a string in %s", strings.Join(path, "."), dump(v))
	}
	return s
}

func num(t testing.TB, v any, path ...string) int64 {
	t.Helper()
	n, ok := get(v, path...).(json.Number)
	if !ok {
		t.Fatalf("%s: not a number in %s", strings.Join(path, "."), dump(v))
	}
	i, err := n.Int64()
	if err != nil {
		t.Fatalf("%s: %v", strings.Join(path, "."), err)
	}
	return i
}

func obj(t testing.TB, v any, path ...string) map[string]any {
	t.Helper()
	m, ok := get(v, path...).(map[string]any)
	if !ok {
		t.Fatalf("%s: not an object in %s", strings.Join(path, "."), dump(v))
	}
	return m
}

func list(t testing.TB, v any, path ...string) []map[string]any {
	t.Helper()
	arr, ok := get(v, path...).([]any)
	if !ok {
		t.Fatalf("%s: not an array in %s", strings.Join(path, "."), dump(v))
	}
	out := make([]map[string]any, 0, len(arr))
	for _, e := range arr {
		m, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("%s: element is not an object", strings.Join(path, "."))
		}
		out = append(out, m)
	}
	return out
}

func strList(t testing.TB, v any, path ...string) []string {
	t.Helper()
	arr, ok := get(v, path...).([]any)
	if !ok {
		t.Fatalf("%s: not an array in %s", strings.Join(path, "."), dump(v))
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		s, ok := e.(string)
		if !ok {
			t.Fatalf("%s: element is not a string", strings.Join(path, "."))
		}
		out = append(out, s)
	}
	return out
}

func dump(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func ts(t testing.TB, v any, path ...string) time.Time {
	t.Helper()
	s := str(t, v, path...)
	tm, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("%s = %q: %v", strings.Join(path, "."), s, err)
	}
	return tm
}

// waitMs returns wait_ms_by_reason as a plain map (absent key = 0).
func waitMs(t testing.TB, v any, path ...string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for k, n := range obj(t, v, path...) {
		i, err := n.(json.Number).Int64()
		if err != nil {
			t.Fatal(err)
		}
		if i != 0 {
			out[k] = i
		}
	}
	return out
}

func sumMs(m map[string]int64) int64 {
	var s int64
	for _, v := range m {
		s += v
	}
	return s
}

func primary(t testing.TB, view map[string]any) map[string]any {
	t.Helper()
	rs := list(t, view, "wait", "reasons")
	if len(rs) == 0 {
		t.Fatalf("queued lease without reasons: %s", dump(view))
	}
	return rs[0]
}

func reasonNames(t testing.TB, view map[string]any) []string {
	t.Helper()
	var out []string
	for _, r := range list(t, view, "wait", "reasons") {
		out = append(out, str(t, r, "reason"))
	}
	return out
}

func wantState(t testing.TB, view map[string]any, state, endReason string) {
	t.Helper()
	if got := str(t, view, "state"); got != state {
		t.Fatalf("lease %s: state %q, want %q\n%s", get(view, "lease_id"), got, state, dump(view))
	}
	if endReason == "" {
		if has(view, "end_reason") {
			t.Fatalf("lease %s: unexpected end_reason %v", get(view, "lease_id"), get(view, "end_reason"))
		}
		return
	}
	if got := str(t, view, "end_reason"); got != endReason {
		t.Fatalf("lease %s: end_reason %q, want %q", get(view, "lease_id"), got, endReason)
	}
}

// resetUsage checks a reset receipt (measured=false, counters null) and returns its wall_ms.
func resetUsage(t testing.TB, usage any) int64 {
	t.Helper()
	u, ok := usage.(map[string]any)
	if !ok {
		t.Fatalf("usage is not an object: %s", dump(usage))
	}
	if u["measured"] != false {
		t.Fatalf("a reset receipt has measured=false: %s", dump(u))
	}
	for _, k := range []string{"cpu_usec", "mem_peak_bytes", "cpu_pressure_some_usec", "mem_pressure_some_usec",
		"mem_high_events", "mem_max_events", "mem_oom_kills"} {
		if v, present := u[k]; !present || v != nil {
			t.Fatalf("a reset receipt has %s null: %s", k, dump(u))
		}
	}
	return num(t, u, "wall_ms")
}

func jsonEqual(a, b any) bool { return reflect.DeepEqual(a, b) }

// ---- the database (read only, for "no row added" and atomicity checks) ----

func (h *harness) dbInt(query string, args ...any) int64 {
	h.t.Helper()
	var n int64
	err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), query, args...).Scan(&n)
	})
	if err != nil {
		h.t.Fatalf("db %q: %v", query, err)
	}
	return n
}

func (h *harness) dbString(query string, args ...any) string {
	h.t.Helper()
	var s string
	err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), query, args...).Scan(&s)
	})
	if err != nil {
		h.t.Fatalf("db %q: %v", query, err)
	}
	return s
}

// snapshotTables renders every row of the state tables, so a test can assert that a failed call changed nothing.
func (h *harness) snapshotTables() string {
	h.t.Helper()
	var b strings.Builder
	err := h.st.Read(context.Background(), func(tx store.Tx) error {
		for _, tbl := range []string{"daemon_starts", "sessions", "leases", "lease_waits", "usage_receipts", "events", "switches"} {
			order := "rowid"
			if tbl == "lease_waits" { // WITHOUT ROWID
				order = "lease_id, reason"
			}
			rows, err := tx.QueryContext(context.Background(), "SELECT * FROM "+tbl+" ORDER BY "+order)
			if err != nil {
				return err
			}
			cols, err := rows.Columns()
			if err != nil {
				return err
			}
			for rows.Next() {
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				if err := rows.Scan(ptrs...); err != nil {
					return err
				}
				fmt.Fprintf(&b, "%s %v\n", tbl, vals)
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		h.t.Fatalf("snapshot: %v", err)
	}
	return b.String()
}

func (h *harness) maxEventSeq() int64 {
	h.t.Helper()
	return h.dbInt("SELECT coalesce(max(seq), 0) FROM events")
}

// ---- events (SSE) ----

// sseEvent is one SSE message: the id field and the decoded data (validated against event.schema.json).
type sseEvent struct {
	id  int64
	obj map[string]any
}

// readSSE reads SSE messages from body and passes each to fn until fn returns false or the body ends. Every
// message must have an id equal to the event's seq and a data payload that validates as event.schema.json.
func readSSE(t testing.TB, body io.Reader, fn func(sseEvent) bool) {
	t.Helper()
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 1<<16), 1<<20)
	var id string
	var data []string
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if line == "" {
			if len(data) == 0 {
				id = ""
				continue
			}
			raw := []byte(strings.Join(data, "\n"))
			if _, err := contractv1.Decode("event.schema.json", raw); err != nil {
				t.Errorf("SSE data does not validate against event.schema.json: %v\n%s", err, raw)
				return
			}
			ev := sseEvent{obj: decodeObj(t, raw)}
			n, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
			if err != nil || n != num(t, ev.obj, "seq") {
				t.Errorf("SSE id %q does not equal the event seq %v (contracts/README.md)", id, ev.obj["seq"])
				return
			}
			ev.id = n
			id, data = "", nil
			if !fn(ev) {
				return
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // comment / keep-alive
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "id":
			id = value
		case "data":
			data = append(data, value)
		}
	}
}

// openEvents opens GET /v1/events on the client socket and returns the live response; the caller closes it.
func (h *harness) openEvents(ctx context.Context, since int64, instance string) *http.Response {
	h.t.Helper()
	path := "/v1/events?since=" + strconv.FormatInt(since, 10)
	if instance != "" {
		path += "&instance=" + instance
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://hostres"+path, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set(contractHeader, contractValue)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := h.cli.Do(req)
	if err != nil {
		h.t.Fatalf("GET %s: %v", path, err)
	}
	return resp
}

// events reads the stream from since (with instance, when given) up to the newest event in the database.
func (h *harness) events(since int64, instance string) []map[string]any {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	resp := h.openEvents(ctx, since, instance)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("GET /v1/events?since=%d: HTTP %d %s", since, resp.StatusCode, raw)
	}
	// Read the newest seq only once the reply has started: work due at the call commits before it (step-3 pinned rule 1).
	last := h.maxEventSeq()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		h.t.Errorf("events Content-Type = %q, want text/event-stream", ct)
	}
	var out []map[string]any
	if since >= last {
		return nil
	}
	prev := since
	readSSE(h.t, resp.Body, func(ev sseEvent) bool {
		if ev.id <= prev {
			h.t.Errorf("event seq %d after %d: the stream must be in strictly increasing seq order", ev.id, prev)
		}
		prev = ev.id
		out = append(out, ev.obj)
		return ev.id < last
	})
	if prev < last {
		h.t.Fatalf("event stream ended at seq %d, the database holds %d", prev, last)
	}
	return out
}

func (h *harness) allEvents() []map[string]any { return h.events(0, "") }

// eventsSince reads the events after seq, with the cursor (instance of event seq, seq) as a client would.
func (h *harness) eventsSince(seq int64) []map[string]any {
	h.t.Helper()
	if seq == 0 {
		return h.allEvents()
	}
	inst := h.dbString("SELECT d.instance_id FROM events e JOIN daemon_starts d ON d.epoch = e.epoch WHERE e.seq = ?", seq)
	return h.events(seq, inst)
}

// instance returns the instance_id of the running daemon (from health).
func (h *harness) instance() string {
	h.t.Helper()
	return str(h.t, h.health(), "instance_id")
}

// checkTerminalEvent: the lease's one terminal event of kind validates (readSSE), comes from fromState, and
// carries the same end_reason, waits and usage as the lease view.
func checkTerminalEvent(t testing.TB, h *harness, s sess, leaseID, kind, fromState string) map[string]any {
	t.Helper()
	view := h.getLease(s, leaseID)
	ev := one(t, eventsOf(h.allEvents(), kind, leaseID), kind)
	p := obj(t, ev, "payload")
	if get(p, "from_state") != fromState || get(p, "to_state") != view["state"] || get(p, "end_reason") != view["end_reason"] {
		t.Fatalf("%s payload %s does not match the view %s (from %s)", kind, dump(p), dump(view), fromState)
	}
	if !jsonEqual(p["usage"], view["usage"]) {
		t.Fatalf("%s usage %s != lease view usage %s (FR-26, S-11)", kind, dump(p["usage"]), dump(view["usage"]))
	}
	if !jsonEqual(p["waited_ms"], view["waited_ms"]) || !jsonEqual(p["wait_ms_by_reason"], view["wait_ms_by_reason"]) {
		t.Fatalf("%s waits %v/%v != view waits %v/%v (FR-26)", kind, p["waited_ms"], p["wait_ms_by_reason"],
			view["waited_ms"], view["wait_ms_by_reason"])
	}
	if get(ev, "session_id") != view["session_id"] || get(ev, "host_id") != testHostID {
		t.Fatalf("%s: session_id/host_id do not match the lease: %s", kind, dump(ev))
	}
	return view
}

func eventsOf(evs []map[string]any, kind, leaseID string) []map[string]any {
	var out []map[string]any
	for _, e := range evs {
		if e["kind"] != kind {
			continue
		}
		if leaseID != "" && e["lease_id"] != leaseID {
			continue
		}
		out = append(out, e)
	}
	return out
}

func leaseEvents(evs []map[string]any, leaseID string) []map[string]any {
	var out []map[string]any
	for _, e := range evs {
		if e["lease_id"] == leaseID {
			out = append(out, e)
		}
	}
	return out
}

func kindsOf(evs []map[string]any) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e["kind"].(string))
	}
	return out
}

func one(t testing.TB, evs []map[string]any, what string) map[string]any {
	t.Helper()
	if len(evs) != 1 {
		t.Fatalf("want exactly one %s event, got %d: %v", what, len(evs), kindsOf(evs))
	}
	return evs[0]
}

// ---- schema enums ----

func schemaEnum(t testing.TB, file string, path ...string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot, "contracts", "v1", file))
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	arr, ok := get(v, path...).([]any)
	if !ok {
		t.Fatalf("%s %v: no enum", file, path)
	}
	var out []string
	for _, e := range arr {
		out = append(out, e.(string))
	}
	slices.Sort(out)
	return out
}
