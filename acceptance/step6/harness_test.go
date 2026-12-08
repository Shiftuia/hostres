package acceptance_test

// Harness and shared helpers for step 6: real daemon on fake clock and fake host ports,
// ui.New composed via Daemon.ReadHandler and Options.UIHandler (same wiring as cmd/hostres),
// strict contractv1 decoding, plain-Go HTML/CSP checks (no regex), and synthetic fixtures.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Shiftuia/hostres/adapters/inotify"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/daemon"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
	"github.com/Shiftuia/hostres/ui"
)

const (
	repoRoot       = "../.."
	modulePath     = "github.com/Shiftuia/hostres"
	testHostID     = "testhost"
	contractHeader = "Hostres-Contract"
	contractValue  = "1.0"
)

// livenessLimit only turns a hang into a failure; no outcome depends on it.
var livenessLimit = livewait.Limit()

var tenantTokens = map[string]string{
	"client-a": strings.Repeat("fa", 16),
	"client-b": strings.Repeat("5d", 16),
	"client-c": strings.Repeat("7a", 16),
}

// ---- reflection seams for new step-6 daemon fields/methods ----

func setOptionField(t testing.TB, o *daemon.Options, name string, val any) {
	t.Helper()
	f := reflect.ValueOf(o).Elem().FieldByName(name)
	if !f.IsValid() || !f.CanSet() {
		t.Fatalf("daemon.Options lacks exported field %s (see the read-only UI entry in openspec/decisions.md)", name)
	}
	rv := reflect.ValueOf(val)
	if !rv.Type().AssignableTo(f.Type()) {
		t.Fatalf("daemon.Options.%s has type %s, cannot assign %T", name, f.Type(), val)
	}
	f.Set(rv)
}

func daemonReadHandler(t testing.TB, d *daemon.Daemon) http.Handler {
	t.Helper()
	m := reflect.ValueOf(d).MethodByName("ReadHandler")
	if !m.IsValid() {
		t.Fatalf("*daemon.Daemon lacks ReadHandler() http.Handler method (see the read-only UI entry in openspec/decisions.md)")
	}
	res := m.Call(nil)
	if len(res) != 1 {
		t.Fatalf("ReadHandler() returned %d values, want 1", len(res))
	}
	h, ok := res[0].Interface().(http.Handler)
	if !ok || h == nil {
		t.Fatalf("ReadHandler() returned %T, want non-nil http.Handler", res[0].Interface())
	}
	return h
}

// ---- harness ----

type harnessOpts struct {
	mode             contractv1.Mode
	noUI             bool
	customUI         http.Handler
	wrapRead         func(http.Handler) http.Handler
	peerUID          *int
	summaryMaxLeases int
	summaryMaxEvents int
	noStart          bool
	noPhaseB         bool
	preMigrateDB     func(t *testing.T, dbPath string)
	logSink          *syncBuffer
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type runResult struct{ err error }

type harness struct {
	t         *testing.T
	clk       *fakeClock
	host      *fakeHost
	pids      *fakePids
	cfg       daemon.Config
	stateDir  string
	root      string
	dbPath    string
	st        *store.Store
	d         *daemon.Daemon
	cli       *http.Client
	adm       *http.Client
	uiCli     *http.Client
	logSink   *syncBuffer
	opts      harnessOpts
	runCancel context.CancelFunc
	runDone   chan runResult
	closers   []func()
}

func newHarness(t *testing.T, mut ...func(*harnessOpts)) *harness {
	t.Helper()
	o := harnessOpts{mode: contractv1.ModeCgroup}
	for _, fn := range mut {
		fn(&o)
	}
	root, err := os.MkdirTemp("", "hr6")
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if len(root)+len("/hostres/hostres.sock") > 100 {
		t.Fatalf("temp dir %q too long for unix socket path; set shorter TMPDIR", root)
	}
	stateDir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(stateDir, "tokens"), 0o700))
	for tenant, tok := range tenantTokens {
		must(t, os.WriteFile(filepath.Join(stateDir, "tokens", tenant), []byte(tok+"\n"), 0o600))
	}
	if o.logSink == nil {
		o.logSink = &syncBuffer{}
	}
	h := &harness{
		t:        t,
		clk:      newFakeClock(),
		host:     newFakeHost(t),
		pids:     newFakePids(),
		stateDir: stateDir,
		root:     root,
		dbPath:   filepath.Join(stateDir, "hostres.db"),
		logSink:  o.logSink,
		opts:     o,
	}
	h.cfg = daemon.DefaultConfig()
	h.cfg.StrayGraceS = 86400 // step 6 pins drains, not the stray stop (S-16)
	h.cfg.Mode = o.mode
	h.cfg.HostID = testHostID
	h.cfg.StateDir = stateDir
	h.cfg.SocketDir = filepath.Join(root, "hostres")
	h.cli = unixClient(h.clientSock())
	h.adm = unixClient(h.adminSock())
	h.uiCli = unixClient(h.uiSock())
	if o.preMigrateDB != nil {
		o.preMigrateDB(t, h.dbPath)
	}
	t.Cleanup(h.stop)
	t.Cleanup(h.host.finish)
	if !o.noStart {
		h.start()
	}
	return h
}

func (h *harness) clientSock() string { return filepath.Join(h.cfg.SocketDir, "hostres.sock") }
func (h *harness) adminSock() string  { return filepath.Join(h.cfg.SocketDir, "admin.sock") }
func (h *harness) uiSock() string     { return filepath.Join(h.cfg.SocketDir, "ui.sock") }

func unixClient(path string) *http.Client {
	return &http.Client{
		Timeout: livenessLimit, // hang guard only
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", path)
			},
			DisableKeepAlives: true,
		},
	}
}

func (h *harness) buildDaemon() *daemon.Daemon {
	h.t.Helper()
	st, err := store.Open(context.Background(), h.dbPath)
	must(h.t, err)
	h.st = st
	devfs := fstest.MapFS{"dri/renderD128": {Mode: fs.ModeDevice | fs.ModeCharDevice}}
	do := daemon.Options{
		Store:      st,
		Clock:      h.clk,
		ProcFS:     procFS{h.host},
		DevFS:      devfs,
		PidWatcher: h.pids,
		Logger:     slog.New(slog.NewJSONHandler(h.logSink, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if h.cfg.Mode == contractv1.ModeCgroup {
		w, err := inotify.New(h.host.root)
		must(h.t, err)
		h.closers = append(h.closers, func() { _ = w.Close() })
		do.Systemd = fakeSystemd{h.host}
		do.CgroupFS = os.DirFS(h.host.root)
		do.CgroupRoot = cgRoot
		do.Watcher = w
	}
	var dRef *daemon.Daemon
	if !h.opts.noUI {
		if h.opts.customUI != nil {
			setOptionField(h.t, &do, "UIHandler", h.opts.customUI)
		} else {
			readProxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				rh := daemonReadHandler(h.t, dRef)
				if h.opts.wrapRead != nil {
					rh = h.opts.wrapRead(rh)
				}
				rh.ServeHTTP(w, r)
			})
			setOptionField(h.t, &do, "UIHandler", ui.New(readProxy, h.clk))
		}
	}
	if h.opts.peerUID != nil {
		setOptionField(h.t, &do, "PeerUID", h.opts.peerUID)
	}
	if h.opts.summaryMaxLeases > 0 {
		setOptionField(h.t, &do, "SummaryMaxLeases", h.opts.summaryMaxLeases)
	}
	if h.opts.summaryMaxEvents > 0 {
		setOptionField(h.t, &do, "SummaryMaxEvents", h.opts.summaryMaxEvents)
	}
	d, err := daemon.New(h.cfg, do)
	must(h.t, err)
	dRef = d
	h.d = d
	return d
}

func (h *harness) start() {
	h.t.Helper()
	d := h.buildDaemon()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan runResult, 1)
	go func() { done <- runResult{err: d.Run(ctx)} }()
	h.runCancel, h.runDone = cancel, done

	deadline := time.Now().Add(livenessLimit)
	for {
		select {
		case res := <-done:
			cancel()
			h.runCancel, h.runDone = nil, nil
			h.t.Fatalf("daemon Run exited during start: %v", res.err)
		default:
		}
		if h.statusReady() {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			h.runCancel, h.runDone = nil, nil
			h.t.Fatalf("daemon did not become ready within %v", livenessLimit)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h.cfg.Mode == contractv1.ModeCgroup && !h.host.isDown() && !h.opts.noPhaseB {
		h.awaitPhaseB()
	}
}

func (h *harness) statusReady() bool {
	req, err := http.NewRequest("GET", "http://hostres/v1/status", nil)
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
	return resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusForbidden
}

func (h *harness) awaitPhaseB() {
	h.t.Helper()
	eventually(h.t, "phase B reclaim_done", func() bool {
		return h.dbInt("SELECT count(*) FROM daemon_starts WHERE reclaim_done_at_ms IS NOT NULL") > 0
	})
}

func (h *harness) stop() {
	if h.runCancel != nil {
		h.runCancel()
		<-h.runDone
		h.runCancel, h.runDone = nil, nil
	}
	for _, fn := range h.closers {
		fn()
	}
	h.closers = nil
	if h.st != nil {
		_ = h.st.Close()
		h.st = nil
	}
	h.d = nil
}

// ---- API helpers ----

type sess struct {
	id, secret, tenant string
}

type apiResp struct {
	status int
	hdr    http.Header
	raw    []byte
	obj    map[string]any
}

func (h *harness) doJSON(cli *http.Client, method, path, secret, reqSchema string, body any, respSchema string) apiResp {
	h.t.Helper()
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		must(h.t, err)
		if reqSchema != "" {
			if _, err := contractv1.Decode(reqSchema, raw); err != nil {
				h.t.Fatalf("invalid test request for %s: %v\n%s", reqSchema, err, raw)
			}
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://hostres"+path, bodyReader)
	must(h.t, err)
	req.Header.Set(contractHeader, contractValue)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	resp, err := cli.Do(req)
	must(h.t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	must(h.t, err)
	out := apiResp{status: resp.StatusCode, hdr: resp.Header.Clone(), raw: raw}
	if resp.StatusCode >= 400 {
		if _, err := contractv1.Decode("error.schema.json", raw); err != nil {
			h.t.Fatalf("%s %s -> %d failed error.schema.json: %v\n%s", method, path, resp.StatusCode, err, raw)
		}
	} else if respSchema != "" {
		if _, err := contractv1.Decode(respSchema, raw); err != nil {
			h.t.Fatalf("%s %s -> %d failed %s: %v\n%s", method, path, resp.StatusCode, respSchema, err, raw)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&out.obj)
	return out
}

func (h *harness) openSession(tenant string, ttlS int) sess {
	h.t.Helper()
	body := map[string]any{"tenant": tenant, "holder": "acc-" + tenant, "ttl_s": ttlS, "bind_peer": false}
	if tok, ok := tenantTokens[tenant]; ok {
		body["tenant_token"] = tok
	}
	r := h.doJSON(h.cli, "POST", "/v1/sessions", "", "session-open.schema.json", body, "session.schema.json")
	if r.status != http.StatusCreated {
		h.t.Fatalf("open session %s: status %d: %s", tenant, r.status, r.raw)
	}
	return sess{id: r.obj["session_id"].(string), secret: r.obj["secret"].(string), tenant: tenant}
}

func (h *harness) submitLease(s sess, req map[string]any) (string, apiResp) {
	h.t.Helper()
	r := h.doJSON(h.cli, "POST", "/v1/leases", s.secret, "lease-request.schema.json", req, "lease.schema.json")
	id, _ := r.obj["lease_id"].(string)
	return id, r
}

func leaseReq(reqID, class string, cpu, mem int, gpu string, label string) map[string]any {
	m := map[string]any{
		"request_id": reqID,
		"class":      class,
		"cpu_tokens": cpu,
		"mem_mib":    mem,
		"gpu":        gpu,
	}
	if label != "" {
		m["holder_label"] = label
	}
	return m
}

func (h *harness) releaseLease(s sess, id, outcome string) apiResp {
	h.t.Helper()
	return h.doJSON(h.cli, "POST", "/v1/leases/"+id+"/release", s.secret, "release-request.schema.json",
		map[string]any{"outcome": outcome}, "release-receipt.schema.json")
}

func (h *harness) confirmLease(id string) apiResp {
	h.t.Helper()
	return h.doJSON(h.cli, "POST", "/v1/leases/"+id+"/confirm", "", "", nil, "lease.schema.json")
}

func (h *harness) setSwitch(key string, val int, actor, reason string) apiResp {
	h.t.Helper()
	return h.doJSON(h.adm, "POST", "/v1/admin/switches", "", "switch-set.schema.json",
		map[string]any{"key": key, "value": val, "actor": actor, "reason_code": reason}, "switch-record.schema.json")
}

func (h *harness) awaitLeaseState(id, want string) {
	h.t.Helper()
	eventually(h.t, "lease "+id+" -> "+want, func() bool {
		return h.dbString("SELECT state FROM leases WHERE id = ?", id) == want
	})
}

func leaseSlice(class, id string) string {
	return "res-" + class + "-L" + strings.ReplaceAll(id, "-", "") + ".slice"
}

func (h *harness) dbInt(query string, args ...any) int64 {
	h.t.Helper()
	var n int64
	err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), query, args...).Scan(&n)
	})
	must(h.t, err)
	return n
}

func (h *harness) dbString(query string, args ...any) string {
	h.t.Helper()
	var s string
	err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), query, args...).Scan(&s)
	})
	must(h.t, err)
	return s
}

func eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(livenessLimit)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// stallWriter triggers a real host-level writer_stall event deterministically (no lease_id).
func (h *harness) stallWriter(d time.Duration) {
	h.t.Helper()
	const writerLoopFn = modulePath + "/daemon.(*Daemon).writerLoop"
	held, release, holderDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		holderDone <- h.st.Write(context.Background(), func(store.Tx) error {
			close(held)
			<-release
			return nil
		})
	}()
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	<-held
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.setSwitch("pause_bg", 1, "cli", "test")
	}()
	eventually(h.t, "writer waiting for store lock", func() bool {
		buf := make([]byte, 1<<22)
		n := runtime.Stack(buf, true)
		for g := range strings.SplitSeq(string(buf[:n]), "\n\n") {
			if strings.Contains(g, writerLoopFn+"(") && strings.Contains(g, storeWriteFn+"(") {
				return true
			}
		}
		return false
	})
	h.clk.Advance(d)
	close(release)
	released = true
	must(h.t, <-holderDone)
	select {
	case <-done:
	case <-time.After(livenessLimit):
		h.t.Fatal("stalled switch did not finish")
	}
	// Run one more writer turn so the stall event commits.
	h.setSwitch("pause_bg", 0, "cli", "test")
}

// ---- raw UI HTTP helpers ----

type uiResp struct {
	status int
	hdr    http.Header
	body   string
}

func doUI(t testing.TB, cli *http.Client, method, path string, body io.Reader, hdrs map[string]string) uiResp {
	t.Helper()
	req, err := http.NewRequest(method, "http://hostres"+path, body)
	must(t, err)
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := cli.Do(req)
	must(t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	must(t, err)
	return uiResp{status: resp.StatusCode, hdr: resp.Header.Clone(), body: string(raw)}
}

func renderHandler(t testing.TB, h http.Handler, method, target string, hdrs map[string]string) uiResp {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	res := rec.Result()
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	must(t, err)
	return uiResp{status: res.StatusCode, hdr: res.Header.Clone(), body: string(raw)}
}

// ---- binary builder for ui.sock lifecycle tests ----

var (
	binOnce sync.Once
	binPath string
	binErr  error
)

func hostresBin(t testing.TB) string {
	t.Helper()
	binOnce.Do(func() {
		dir, err := os.MkdirTemp("", "hr6bin")
		if err != nil {
			binErr = err
			return
		}
		binPath = filepath.Join(dir, "hostres")
		cmd := exec.Command("go", "build", "-o", binPath, "./cmd/hostres")
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			binErr = fmt.Errorf("go build ./cmd/hostres: %v\n%s", err, out)
		}
	})
	if binErr != nil {
		t.Fatal(binErr)
	}
	return binPath
}

// ---- plain-Go HTML & CSP scanners (INV-20: zero regex) ----

type htmlAttr struct {
	name  string // lowercased
	value string
}

type htmlTag struct {
	name    string // lowercased
	closing bool
	attrs   []htmlAttr
	start   int // byte offset of '<'
	end     int // byte offset just past '>'
}

func (tag htmlTag) attr(name string) (string, bool) {
	for _, a := range tag.attrs {
		if a.name == name {
			return a.value, true
		}
	}
	return "", false
}

func (tag htmlTag) hasClass(want string) bool {
	cls, ok := tag.attr("class")
	if !ok {
		return false
	}
	for _, f := range strings.Fields(cls) {
		if f == want {
			return true
		}
	}
	return false
}

// scanHTMLTags parses HTML start/end tags and attributes without regular expressions.
func scanHTMLTags(src string) []htmlTag {
	var out []htmlTag
	n := len(src)
	for i := 0; i < n; {
		lt := strings.IndexByte(src[i:], '<')
		if lt < 0 {
			break
		}
		tagStart := i + lt
		i = tagStart + 1
		if i >= n {
			break
		}
		if strings.HasPrefix(src[i:], "!--") {
			end := strings.Index(src[i+3:], "-->")
			if end < 0 {
				break
			}
			i += 3 + end + 3
			continue
		}
		if src[i] == '!' || src[i] == '?' {
			gt := strings.IndexByte(src[i:], '>')
			if gt < 0 {
				break
			}
			i += gt + 1
			continue
		}
		closing := false
		if src[i] == '/' {
			closing = true
			i++
		}
		nameStart := i
		for i < n && isHTMLNameChar(src[i]) {
			i++
		}
		if i == nameStart {
			continue
		}
		tag := htmlTag{name: strings.ToLower(src[nameStart:i]), closing: closing, start: tagStart}
		for i < n {
			for i < n && isHTMLSpace(src[i]) {
				i++
			}
			if i >= n || src[i] == '>' {
				if i < n {
					i++
				}
				break
			}
			if src[i] == '/' {
				i++
				continue
			}
			aStart := i
			for i < n && !isHTMLSpace(src[i]) && src[i] != '=' && src[i] != '>' && src[i] != '/' {
				i++
			}
			aName := strings.ToLower(src[aStart:i])
			for i < n && isHTMLSpace(src[i]) {
				i++
			}
			var aVal string
			if i < n && src[i] == '=' {
				i++
				for i < n && isHTMLSpace(src[i]) {
					i++
				}
				if i < n && (src[i] == '"' || src[i] == '\'') {
					q := src[i]
					i++
					vStart := i
					for i < n && src[i] != q {
						i++
					}
					aVal = src[vStart:i]
					if i < n {
						i++
					}
				} else {
					vStart := i
					for i < n && !isHTMLSpace(src[i]) && src[i] != '>' {
						i++
					}
					aVal = src[vStart:i]
				}
			}
			if aName != "" {
				tag.attrs = append(tag.attrs, htmlAttr{name: aName, value: aVal})
			}
		}
		tag.end = i
		out = append(out, tag)
	}
	return out
}

var htmlVoidTags = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true,
	"hr": true, "img": true, "input": true, "link": true, "meta": true,
	"param": true, "source": true, "track": true, "wbr": true,
}

func stripHTMLTags(src string) string {
	var b strings.Builder
	inTag := false
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '<':
			inTag = true
		case '>':
			inTag = false
		default:
			if !inTag {
				b.WriteByte(src[i])
			}
		}
	}
	return html.UnescapeString(b.String())
}

func elementInnerHTML(doc string, tags []htmlTag, openIdx int) string {
	openTag := tags[openIdx]
	if openTag.closing || htmlVoidTags[openTag.name] {
		return ""
	}
	depth := 1
	for j := openIdx + 1; j < len(tags); j++ {
		t := tags[j]
		if t.name != openTag.name {
			continue
		}
		if t.closing {
			depth--
			if depth == 0 {
				return doc[openTag.end:t.start]
			}
		} else {
			depth++
		}
	}
	return ""
}

// extractHeadline returns the tone class and visible text of the element carrying a headline-* class.
func extractHeadline(doc string) (toneClass, text string, ok bool) {
	tags := scanHTMLTags(doc)
	for i, tag := range tags {
		if tag.closing {
			continue
		}
		for _, want := range []string{"headline-red", "headline-amber", "headline-green"} {
			if tag.hasClass(want) {
				return want, strings.TrimSpace(stripHTMLTags(elementInnerHTML(doc, tags, i))), true
			}
		}
	}
	return "", "", false
}

type htmlCell struct {
	tag  htmlTag
	text string
}

type htmlTable struct {
	headers []htmlCell
	rows    [][]htmlCell
	rawText string
}

// extractTables parses all <table> elements into header cells and body/footer rows without regex.
func extractTables(doc string) []htmlTable {
	tags := scanHTMLTags(doc)
	var tables []htmlTable
	for i := 0; i < len(tags); i++ {
		if tags[i].closing || tags[i].name != "table" {
			continue
		}
		depth := 1
		endIdx := i
		for j := i + 1; j < len(tags); j++ {
			if tags[j].name == "table" {
				if tags[j].closing {
					depth--
					if depth == 0 {
						endIdx = j
						break
					}
				} else {
					depth++
				}
			}
		}
		if endIdx == i {
			continue
		}
		tbl := htmlTable{
			rawText: stripHTMLTags(doc[tags[i].end:tags[endIdx].start]),
		}
		inThead := false
		hasThead := false
		for j := i + 1; j < endIdx; j++ {
			if !tags[j].closing && tags[j].name == "thead" {
				hasThead = true
				break
			}
		}
		inRow := false
		var curRow []htmlCell
		firstRow := true
		for j := i + 1; j < endIdx; j++ {
			t := tags[j]
			switch t.name {
			case "thead":
				inThead = !t.closing
			case "tr":
				if !t.closing {
					inRow = true
					curRow = nil
				} else if inRow {
					if len(curRow) > 0 {
						tbl.rows = append(tbl.rows, curRow)
					}
					inRow = false
					firstRow = false
				}
			case "th":
				if !t.closing {
					cell := htmlCell{tag: t, text: strings.TrimSpace(stripHTMLTags(elementInnerHTML(doc, tags, j)))}
					if inThead || (!hasThead && firstRow) {
						tbl.headers = append(tbl.headers, cell)
					} else if inRow {
						curRow = append(curRow, cell)
					}
				}
			case "td":
				if !t.closing && inRow {
					cell := htmlCell{tag: t, text: strings.TrimSpace(stripHTMLTags(elementInnerHTML(doc, tags, j)))}
					curRow = append(curRow, cell)
				}
			}
		}
		tables = append(tables, tbl)
		i = endIdx
	}
	return tables
}

// hasMediaRule checks that a CSS @media block whose condition contains wantCond holds a rule
// whose selector contains wantSel and whose declarations contain wantDecl (whitespace-insensitive, no regex).
func hasMediaRule(css, wantCond, wantSel, wantDecl string) bool {
	// Strip /* ... */ comments.
	var clean strings.Builder
	for i := 0; i < len(css); {
		if i+1 < len(css) && css[i] == '/' && css[i+1] == '*' {
			end := strings.Index(css[i+2:], "*/")
			if end < 0 {
				break
			}
			i += 2 + end + 2
			continue
		}
		clean.WriteByte(css[i])
		i++
	}
	src := strings.ToLower(clean.String())
	compact := func(s string) string {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			if !isHTMLSpace(s[i]) {
				b.WriteByte(s[i])
			}
		}
		return b.String()
	}
	wantCond = compact(strings.ToLower(wantCond))
	wantSel = compact(strings.ToLower(wantSel))
	wantDecl = compact(strings.ToLower(wantDecl))

	for pos := 0; pos < len(src); {
		idx := strings.Index(src[pos:], "@media")
		if idx < 0 {
			break
		}
		pos += idx + len("@media")
		brace := strings.IndexByte(src[pos:], '{')
		if brace < 0 {
			break
		}
		cond := compact(src[pos : pos+brace])
		bodyStart := pos + brace + 1
		depth := 1
		j := bodyStart
		for j < len(src) && depth > 0 {
			switch src[j] {
			case '{':
				depth++
			case '}':
				depth--
			}
			j++
		}
		if depth != 0 {
			break
		}
		body := src[bodyStart : j-1]
		pos = j
		if !strings.Contains(cond, wantCond) {
			continue
		}
		// Scan selector { declarations } pairs inside the @media block.
		for r := 0; r < len(body); {
			ob := strings.IndexByte(body[r:], '{')
			if ob < 0 {
				break
			}
			sel := compact(body[r : r+ob])
			cb := strings.IndexByte(body[r+ob+1:], '}')
			if cb < 0 {
				break
			}
			decls := compact(body[r+ob+1 : r+ob+1+cb])
			if strings.Contains(sel, wantSel) && strings.Contains(decls, wantDecl) {
				return true
			}
			r += ob + 1 + cb + 1
		}
	}
	return false
}

func isHTMLSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}

func isHTMLNameChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_' || b == ':'
}

// checkSecurityHeaders verifies CSP, X-Content-Type-Options, and Cache-Control on every UI response.
func checkSecurityHeaders(t testing.TB, label string, hdr http.Header) {
	t.Helper()
	csp := hdr.Get("Content-Security-Policy")
	directives := map[string]string{}
	for part := range strings.SplitSeq(csp, ";") {
		f := strings.Fields(strings.TrimSpace(part))
		if len(f) >= 2 {
			directives[strings.ToLower(f[0])] = strings.Join(f[1:], " ")
		}
	}
	for dir, want := range map[string]string{
		"default-src":     "'none'",
		"script-src":      "'self'",
		"style-src":       "'self'",
		"connect-src":     "'self'",
		"frame-ancestors": "'self'",
		"form-action":     "'none'",
	} {
		if got := directives[dir]; got != want {
			t.Errorf("%s: CSP %s = %q, want %q (full CSP: %q)", label, dir, got, want, csp)
		}
	}
	if got := strings.ToLower(strings.TrimSpace(hdr.Get("X-Content-Type-Options"))); got != "nosniff" {
		t.Errorf("%s: X-Content-Type-Options = %q, want nosniff", label, hdr.Get("X-Content-Type-Options"))
	}
	if got := strings.ToLower(hdr.Get("Cache-Control")); !strings.Contains(got, "no-store") {
		t.Errorf("%s: Cache-Control = %q, want no-store", label, hdr.Get("Cache-Control"))
	}
}

// checkHTMLHygiene asserts no inline or foreign script (only one empty <script src="static/hostres.js">),
// and zero forms, inputs, buttons, method=, style=, or on*= attributes.
func checkHTMLHygiene(t testing.TB, label, html string) {
	t.Helper()
	tags := scanHTMLTags(html)
	scripts := 0
	for i, tag := range tags {
		switch tag.name {
		case "form", "input", "button":
			t.Errorf("%s: forbidden <%s> element found", label, tag.name)
		case "script":
			if tag.closing {
				break
			}
			scripts++
			src, _ := tag.attr("src")
			empty := i+1 < len(tags) && tags[i+1].name == "script" && tags[i+1].closing &&
				strings.TrimSpace(html[tag.end:tags[i+1].start]) == ""
			if src != "static/hostres.js" || !empty || scripts > 1 {
				t.Errorf("%s: script #%d (src %q, empty %t); want one empty <script src=\"static/hostres.js\">", label, scripts, src, empty)
			}
		}
		for _, a := range tag.attrs {
			switch {
			case a.name == "method":
				t.Errorf("%s: forbidden method= attribute on <%s>", label, tag.name)
			case a.name == "style":
				t.Errorf("%s: forbidden style= attribute on <%s>", label, tag.name)
			case strings.HasPrefix(a.name, "on") && len(a.name) > 2:
				t.Errorf("%s: forbidden event handler attribute %s= on <%s>", label, a.name, tag.name)
			}
		}
	}
}

// ---- synthetic valid fixture builders (verified through contractv1) ----

const (
	fixInstanceID = "0193a5c0-0000-7000-8000-000000000003"
	fixBootID     = "6a1c2f60-2b1e-4c5f-9a3d-1f2e3d4c5b6a"
	fixSessionID  = "0193a5d0-0001-7000-8000-00000000fa20"
)

func fixNow() string { return t0Wall.Format("2006-01-02T15:04:05.000Z") }

func baseHealthObj() map[string]any {
	return map[string]any{
		"status":           "ok",
		"host_id":          testHostID,
		"mode":             "cgroup",
		"instance_id":      fixInstanceID,
		"recovering":       false,
		"contract_version": map[string]any{"major": 2, "minor": 2, "patch": 0},
		"started_at":       t0Wall.Add(-3 * 24 * time.Hour).Format("2006-01-02T15:04:05.000Z"),
		"checks": []any{
			map[string]any{"check": "db_writable", "result": "ok"},
			map[string]any{"check": "dbus_reachable", "result": "ok"},
			map[string]any{"check": "mode_prerequisites", "result": "ok"},
			map[string]any{"check": "class_slices_present", "result": "ok"},
			map[string]any{"check": "gpu_scan", "result": "ok"},
			map[string]any{"check": "recovery_done", "result": "ok"},
		},
	}
}

func baseStatusObj() map[string]any {
	return map[string]any{
		"host_id":          testHostID,
		"mode":             "cgroup",
		"instance_id":      fixInstanceID,
		"boot_id":          fixBootID,
		"contract_version": map[string]any{"major": 2, "minor": 2, "patch": 0},
		"now":              fixNow(),
		"recovering":       false,
		"capacity": map[string]any{
			"cpu": map[string]any{"capacity_tokens": 12, "charged_tokens": 0, "free_tokens": 12},
			"mem": map[string]any{
				"total_mib": 46080, "reserve_mib": 8192, "budget_mib": 37888,
				"charged_mib": 0, "free_mib": 37888, "available_mib": 40000,
			},
			"gpu": map[string]any{
				"present": true, "render_minor": 128, "holder_lease_id": nil, "lock_delay_until": nil,
				"scan": map[string]any{"scan_scope": "own_uid", "scanned_at": fixNow(), "unleased": []any{}},
			},
		},
		"switches": []any{
			map[string]any{"key": "cpu_capacity_tokens", "value": 12, "source": "default", "switch_seq": nil, "actor": nil, "reason_code": nil, "note": nil, "at": nil},
			map[string]any{"key": "pause_interactive", "value": 0, "source": "default", "switch_seq": nil, "actor": nil, "reason_code": nil, "note": nil, "at": nil},
			map[string]any{"key": "pause_prod", "value": 0, "source": "default", "switch_seq": nil, "actor": nil, "reason_code": nil, "note": nil, "at": nil},
			map[string]any{"key": "pause_work", "value": 0, "source": "default", "switch_seq": nil, "actor": nil, "reason_code": nil, "note": nil, "at": nil},
			map[string]any{"key": "pause_bg", "value": 0, "source": "default", "switch_seq": nil, "actor": nil, "reason_code": nil, "note": nil, "at": nil},
		},
		"leases":          []any{},
		"unleased_slices": []any{},
		"psi":             map[string]any{"cpu_some_avg10_bp": 320, "mem_some_avg10_bp": 10},
	}
}

func baseMetricsObj() map[string]any {
	zero := map[string]any{"queued": 0, "charged": 0, "granted": 0, "timed_out": 0}
	return map[string]any{
		"host_id":        testHostID,
		"mode":           "cgroup",
		"instance_id":    fixInstanceID,
		"now":            fixNow(),
		"started_at":     t0Wall.Add(-3 * 24 * time.Hour).Format("2006-01-02T15:04:05.000Z"),
		"last_event_seq": nil,
		"classes":        map[string]any{"interactive": zero, "prod": zero, "work": zero, "bg": zero},
		"capacity": map[string]any{
			"cpu_capacity_tokens": 12, "cpu_charged_tokens": 0,
			"mem_budget_mib": 37888, "mem_charged_mib": 0, "gpu_held": false,
		},
		"alerts": map[string]any{},
	}
}

func baseSummaryObj(period string) map[string]any {
	dur := 24 * time.Hour
	switch period {
	case "1h":
		dur = time.Hour
	case "7d":
		dur = 7 * 24 * time.Hour
	case "30d":
		dur = 30 * 24 * time.Hour
	}
	return map[string]any{
		"host_id":       testHostID,
		"instance_id":   fixInstanceID,
		"now":           fixNow(),
		"period":        period,
		"from":          t0Wall.Add(-dur).Format("2006-01-02T15:04:05.000Z"),
		"complete":      true,
		"covered_from":  nil,
		"leases":        0,
		"groups":        []any{},
		"other":         nil,
		"host":          map[string]any{"warnings": 0, "alerts": 0},
		"notable":       []any{},
		"notable_total": 0,
	}
}

type fakeReadAPI struct {
	t       testing.TB
	health  func() (int, []byte)
	status  func() (int, []byte)
	metrics func() (int, []byte)
	summary func(period string) (int, []byte)
}

func newFakeReadAPI(t testing.TB, hObj, sObj, mObj, sumObj map[string]any) *fakeReadAPI {
	t.Helper()
	mustJSON := func(schema string, obj map[string]any, lenient bool) []byte {
		raw, err := json.Marshal(obj)
		must(t, err)
		if lenient {
			if _, err := contractv1.DecodeLenient(schema, raw); err != nil {
				t.Fatalf("synthetic %s invalid (lenient): %v\n%s", schema, err, raw)
			}
		} else {
			if _, err := contractv1.Decode(schema, raw); err != nil {
				t.Fatalf("synthetic %s invalid: %v\n%s", schema, err, raw)
			}
		}
		return raw
	}
	hBytes := mustJSON("health.schema.json", hObj, false)
	sBytes := mustJSON("status.schema.json", sObj, true)
	mBytes := mustJSON("metrics.schema.json", mObj, false)
	return &fakeReadAPI{
		t:       t,
		health:  func() (int, []byte) { return 200, hBytes },
		status:  func() (int, []byte) { return 200, sBytes },
		metrics: func() (int, []byte) { return 200, mBytes },
		summary: func(period string) (int, []byte) {
			cp := map[string]any{}
			for k, v := range sumObj {
				cp[k] = v
			}
			if period != "" {
				cp["period"] = period
			}
			return 200, mustJSON("summary.schema.json", cp, false)
		},
	}
}

func (api *fakeReadAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var code int
	var body []byte
	switch r.URL.Path {
	case "/v1/health":
		code, body = api.health()
	case "/v1/status":
		code, body = api.status()
	case "/v1/metrics":
		code, body = api.metrics()
	case "/v1/summary":
		code, body = api.summary(r.URL.Query().Get("period"))
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(contractHeader, contractValue)
	w.WriteHeader(code)
	_, _ = w.Write(body)
}
