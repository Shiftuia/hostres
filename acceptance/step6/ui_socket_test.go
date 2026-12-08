package acceptance_test

// ui.sock lifecycle and gates, strict ?period= routing and method/body checks,
// security headers and static HTML hygiene with relative links, and zero-write guarantee.

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/ui"
)

// TestUISocketLifecycleAndGates checks binary creates ui.sock, 200 HTML, other UID 403,
// pre-phase-A 503 with Retry-After, stop 503, and concurrency cap 2 -> 503 busy.
func TestUISocketLifecycleAndGates(t *testing.T) {
	t.Run("binary_creates_ui_sock", func(t *testing.T) {
		bin := hostresBin(t)
		root, err := os.MkdirTemp("", "hr6d")
		must(t, err)
		t.Cleanup(func() { _ = os.RemoveAll(root) })
		for _, d := range []string{"home", "run", "cfg/hostres"} {
			must(t, os.MkdirAll(filepath.Join(root, d), 0o700))
		}
		cfgPath := filepath.Join(root, "cfg", "hostres", "hostres.toml")
		must(t, os.WriteFile(cfgPath, []byte("mode = \"slots\"\nhost_id = \"testhost\"\n"), 0o600))

		notifyPath := filepath.Join(root, "notify")
		conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: notifyPath, Net: "unixgram"})
		must(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		readyCh := make(chan struct{}, 1)
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := conn.Read(buf)
				if err != nil {
					return
				}
				if slices.Contains(strings.Split(string(buf[:n]), "\n"), "READY=1") {
					select {
					case readyCh <- struct{}{}:
					default:
					}
				}
			}
		}()

		home := filepath.Join(root, "home")
		var stderr bytes.Buffer
		cmd := exec.Command(bin, "daemon")
		cmd.Env = []string{
			"PATH=/usr/bin:/bin",
			"HOME=" + home,
			"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
			"XDG_CONFIG_HOME=" + filepath.Join(root, "cfg"),
			"XDG_RUNTIME_DIR=" + filepath.Join(root, "run"),
			"NOTIFY_SOCKET=" + notifyPath,
			"TMPDIR=" + os.TempDir(),
			"GORACE=atexit_sleep_ms=0",
		}
		cmd.Stderr = &stderr
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		must(t, cmd.Start())
		done := make(chan runResult, 1)
		// Closed after the one result, so the cleanup does not wait out the bound once the SIGTERM check read it.
		go func() { done <- runResult{err: cmd.Wait()}; close(done) }()
		t.Cleanup(func() {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			select {
			case <-done:
			case <-livewait.After():
			}
		})

		select {
		case <-readyCh:
		case res := <-done:
			t.Fatalf("hostres daemon exited before READY=1 (%v); stderr:\n%s", res.err, stderr.String())
		case <-time.After(livenessLimit):
			t.Fatalf("hostres daemon did not send READY=1; stderr:\n%s", stderr.String())
		}

		sockDir := filepath.Join(root, "run", "hostres")
		info, err := os.Stat(sockDir)
		must(t, err)
		if info.Mode().Perm() != 0o700 {
			t.Errorf("socket dir mode = %o, want 0700", info.Mode().Perm())
		}
		for _, name := range []string{"hostres.sock", "admin.sock", "ui.sock"} {
			if _, err := os.Stat(filepath.Join(sockDir, name)); err != nil {
				t.Fatalf("expected socket %s beside others: %v", name, err)
			}
		}

		uiClient := unixClient(filepath.Join(sockDir, "ui.sock"))
		r := doUI(t, uiClient, "GET", "/ui/", nil, nil)
		if r.status != http.StatusOK {
			t.Fatalf("GET /ui/ on binary ui.sock = %d, want 200; body:\n%s", r.status, r.body)
		}
		if ct := r.hdr.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(ct), "text/html") {
			t.Errorf("Content-Type = %q, want text/html", ct)
		}
		checkSecurityHeaders(t, "binary GET /ui/", r.hdr)

		must(t, cmd.Process.Signal(syscall.SIGTERM))
		select {
		case res := <-done:
			if res.err != nil {
				t.Fatalf("hostres daemon SIGTERM exit: %v; stderr:\n%s", res.err, stderr.String())
			}
		case <-time.After(livenessLimit):
			t.Fatalf("hostres daemon did not exit on SIGTERM")
		}
	})

	t.Run("other_uid_forbidden", func(t *testing.T) {
		otherUID := os.Getuid() + 1
		h := newHarness(t, func(o *harnessOpts) {
			o.mode = contractv1.ModeSlots
			o.peerUID = &otherUID
		})
		r := doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
		if r.status != http.StatusForbidden {
			t.Fatalf("other UID GET /ui/ = %d, want 403; body:\n%s", r.status, r.body)
		}
		if ct := r.hdr.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(ct), "text/html") {
			t.Errorf("403 Content-Type = %q, want text/html", ct)
		}
		checkSecurityHeaders(t, "other UID 403", r.hdr)
		checkHTMLHygiene(t, "other UID 403", r.body)
	})

	t.Run("before_phase_a_503", func(t *testing.T) {
		h := newHarness(t, func(o *harnessOpts) {
			o.mode = contractv1.ModeSlots
			o.noStart = true
		})
		gate := h.host.GateProcRead("sys/kernel/random/boot_id")
		t.Cleanup(gate.Release)
		d := h.buildDaemon()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan runResult, 1)
		go func() { done <- runResult{err: d.Run(ctx)} }()
		h.runCancel, h.runDone = cancel, done

		select {
		case <-gate.Entered:
		case res := <-done:
			t.Fatalf("daemon exited before boot_id gate: %v", res.err)
		case <-time.After(livenessLimit):
			t.Fatal("daemon did not reach boot_id read")
		}

		// Wait until ui.sock accepts connections before phase A commits.
		var r uiResp
		eventually(t, "ui.sock listening before phase A", func() bool {
			req, err := http.NewRequest("GET", "http://hostres/ui/", nil)
			if err != nil {
				return false
			}
			resp, err := h.uiCli.Do(req)
			if err != nil {
				return false
			}
			defer func() { _ = resp.Body.Close() }()
			raw, _ := io.ReadAll(resp.Body)
			r = uiResp{status: resp.StatusCode, hdr: resp.Header.Clone(), body: string(raw)}
			return true
		})
		if r.status != http.StatusServiceUnavailable {
			t.Fatalf("pre-phase-A GET /ui/ = %d, want 503; body:\n%s", r.status, r.body)
		}
		ra, err := strconv.Atoi(strings.TrimSpace(r.hdr.Get("Retry-After")))
		if err != nil || ra <= 0 {
			t.Errorf("pre-phase-A Retry-After = %q, want positive integer", r.hdr.Get("Retry-After"))
		}
		if ct := r.hdr.Get("Content-Type"); !strings.HasPrefix(strings.ToLower(ct), "text/html") {
			t.Errorf("pre-phase-A Content-Type = %q, want text/html", ct)
		}
		checkSecurityHeaders(t, "pre-phase-A 503", r.hdr)

		gate.Release()
		eventually(t, "GET /ui/ 200 after phase A", func() bool {
			resp := doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
			return resp.status == http.StatusOK
		})
	})

	t.Run("stopping_503", func(t *testing.T) {
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		var calls sync.Mutex
		count := 0
		blockingUI := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Lock()
			count++
			n := count
			calls.Unlock()
			if n == 1 {
				entered <- struct{}{}
				<-release
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<!doctype html><html><body>ok</body></html>"))
		})
		h := newHarness(t, func(o *harnessOpts) {
			o.mode = contractv1.ModeSlots
			o.customUI = blockingUI
		})
		req1Done := make(chan uiResp, 1)
		go func() {
			req1Done <- doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
		}()
		select {
		case <-entered:
		case <-time.After(livenessLimit):
			t.Fatal("first UI render did not start")
		}

		// Begin shutdown while request 1 keeps the UI HTTP server open.
		h.runCancel()
		// Wait until daemon enters stopping state (observed via client socket 503).
		eventually(t, "daemon enters stopping state", func() bool {
			req, err := http.NewRequest("GET", "http://hostres/v1/health", nil)
			if err != nil {
				return false
			}
			resp, err := h.cli.Do(req)
			if err != nil {
				return true // listener already closed
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return resp.StatusCode == http.StatusServiceUnavailable
		})

		// A new request while stopping either gets 503 or connection refused if listener closed immediately.
		req2, err := http.NewRequest("GET", "http://hostres/ui/", nil)
		must(t, err)
		resp2, err := h.uiCli.Do(req2)
		if err == nil {
			defer func() { _ = resp2.Body.Close() }()
			raw, _ := io.ReadAll(resp2.Body)
			if resp2.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("GET /ui/ during stop = %d, want 503; body:\n%s", resp2.StatusCode, string(raw))
			} else {
				checkSecurityHeaders(t, "stop 503", resp2.Header)
			}
		}

		close(release)
		select {
		case <-req1Done:
		case <-time.After(livenessLimit):
			t.Fatal("in-flight UI render did not finish after release")
		}
		<-h.runDone
		h.runCancel, h.runDone = nil, nil
	})

	t.Run("concurrency_limit_503", func(t *testing.T) {
		entered := make(chan struct{}, 4)
		release := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		blockingUI := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			<-release
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<!doctype html><html><body>ok</body></html>"))
		})
		h := newHarness(t, func(o *harnessOpts) {
			o.mode = contractv1.ModeSlots
			o.customUI = blockingUI
		})
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
			}()
		}
		for range 2 {
			select {
			case <-entered:
			case <-time.After(livenessLimit):
				t.Fatal("two concurrent renders did not enter UIHandler")
			}
		}
		r3 := doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
		if r3.status != http.StatusServiceUnavailable {
			t.Fatalf("3rd concurrent GET /ui/ = %d, want 503 (busy); body:\n%s", r3.status, r3.body)
		}
		if !strings.Contains(strings.ToLower(r3.body), "busy") {
			t.Errorf("3rd concurrent 503 body = %q, want message mentioning busy", r3.body)
		}
		if ra, err := strconv.Atoi(strings.TrimSpace(r3.hdr.Get("Retry-After"))); err != nil || ra <= 0 {
			t.Errorf("concurrency 503 Retry-After = %q, want positive integer", r3.hdr.Get("Retry-After"))
		}
		checkSecurityHeaders(t, "concurrency 503", r3.hdr)

		close(release)
		wg.Wait()
		r4 := doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
		if r4.status != http.StatusOK {
			t.Fatalf("GET /ui/ after renders released = %d, want 200", r4.status)
		}
	})
}

// TestUIRoutesMethodsAndStrictQuery checks strict ?period= query parameter,
// dropped path-segment period pages, 405 on non-GET, 400 on body, and /v1/... isolated with no writes.
func TestUIRoutesMethodsAndStrictQuery(t *testing.T) {
	h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeCgroup })

	// Valid 200 GET routes.
	for _, tc := range []struct {
		path string
		ct   string
	}{
		{"/ui/", "text/html"},
		{"/ui/?period=1h", "text/html"},
		{"/ui/?period=24h", "text/html"},
		{"/ui/?period=7d", "text/html"},
		{"/ui/?period=30d", "text/html"},
		{"/ui/static/hostres.css", "text/css"},
		{"/ui/static/hostres.js", "text/javascript"},
	} {
		r := doUI(t, h.uiCli, "GET", tc.path, nil, nil)
		if r.status != http.StatusOK {
			t.Errorf("GET %s = %d, want 200; body:\n%s", tc.path, r.status, r.body)
		}
		if ct := strings.ToLower(r.hdr.Get("Content-Type")); !strings.HasPrefix(ct, tc.ct) {
			t.Errorf("GET %s Content-Type = %q, want %s", tc.path, r.hdr.Get("Content-Type"), tc.ct)
		}
	}

	// 404 routes (including dropped path-segment pages and /v1/... API paths).
	for _, path := range []string{
		"/ui/1h",
		"/ui/24h",
		"/ui/7d",
		"/ui/30d",
		"/ui/2h",
		"/ui/7D",
		"/ui/7d/",
		"/ui/other",
		"/v1/status",
		"/v1/health",
		"/v1/metrics",
		"/v1/summary?period=24h",
	} {
		r := doUI(t, h.uiCli, "GET", path, nil, nil)
		if r.status != http.StatusNotFound {
			t.Errorf("GET %s on ui.sock = %d, want 404; body:\n%s", path, r.status, r.body)
		}
	}

	// Raw path traversal GET /ui/../v1/status must return 404 (send raw HTTP/1.1 without client path cleaning).
	conn, err := net.Dial("unix", h.uiSock())
	must(t, err)
	_, err = io.WriteString(conn, "GET /ui/../v1/status HTTP/1.1\r\nHost: hostres\r\nConnection: close\r\n\r\n")
	must(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	must(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = conn.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("raw GET /ui/../v1/status = %d, want 404", resp.StatusCode)
	}

	// Strict query validation -> 400 HTML error page.
	for _, path := range []string{
		"/ui/?",
		"/ui/?period=",
		"/ui/?period=2h",
		"/ui/?period=7D",
		"/ui/?period=1h&period=7d",
		"/ui/?foo=bar",
		"/ui/?period=24h&foo=bar",
		"/ui/?period=24h&",
		"/ui/static/hostres.css?v=1",
		"/ui/static/hostres.css?",
		"/ui/static/hostres.js?v=1",
	} {
		r := doUI(t, h.uiCli, "GET", path, nil, nil)
		if r.status != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400; body:\n%s", path, r.status, r.body)
		}
		if ct := strings.ToLower(r.hdr.Get("Content-Type")); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("GET %s 400 Content-Type = %q, want text/html", path, r.hdr.Get("Content-Type"))
		}
	}

	// Non-GET methods on UI routes -> 405.
	for _, tc := range []struct{ method, path string }{
		{"POST", "/ui/"},
		{"PUT", "/ui/"},
		{"DELETE", "/ui/"},
		{"POST", "/ui/static/hostres.css"},
		{"POST", "/ui/static/hostres.js"},
	} {
		r := doUI(t, h.uiCli, tc.method, tc.path, nil, nil)
		if r.status != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d, want 405", tc.method, tc.path, r.status)
		}
	}

	// GET with body (known length and chunked) -> 400.
	rBody := doUI(t, h.uiCli, "GET", "/ui/", strings.NewReader("payload"), nil)
	if rBody.status != http.StatusBadRequest {
		t.Errorf("GET /ui/ with body = %d, want 400", rBody.status)
	}
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("chunk"))
		_ = pw.Close()
	}()
	reqChunk, err := http.NewRequest("GET", "http://hostres/ui/", pr)
	must(t, err)
	reqChunk.ContentLength = -1
	respChunk, err := h.uiCli.Do(reqChunk)
	must(t, err)
	_, _ = io.Copy(io.Discard, respChunk.Body)
	_ = respChunk.Body.Close()
	if respChunk.StatusCode != http.StatusBadRequest {
		t.Errorf("GET /ui/ with chunked body = %d, want 400", respChunk.StatusCode)
	}

	// Isolation: POST /v1/sessions and GET /v1/status on ui.sock return 404 and mutate nothing.
	sessionsBefore := h.dbInt("SELECT count(*) FROM sessions")
	eventsBefore := h.dbInt("SELECT count(*) FROM events")
	openPayload, err := json.Marshal(map[string]any{"tenant": "adhoc", "holder": "probe", "ttl_s": 60, "bind_peer": false})
	must(t, err)
	rSess := doUI(t, h.uiCli, "POST", "/v1/sessions", bytes.NewReader(openPayload), map[string]string{"Content-Type": "application/json"})
	if rSess.status != http.StatusNotFound {
		t.Errorf("POST /v1/sessions on ui.sock = %d, want 404", rSess.status)
	}
	rStat := doUI(t, h.uiCli, "GET", "/v1/status", nil, nil)
	if rStat.status != http.StatusNotFound {
		t.Errorf("GET /v1/status on ui.sock = %d, want 404", rStat.status)
	}
	if got := h.dbInt("SELECT count(*) FROM sessions"); got != sessionsBefore {
		t.Errorf("sessions count changed from %d to %d via ui.sock", sessionsBefore, got)
	}
	if got := h.dbInt("SELECT count(*) FROM events"); got != eventsBefore {
		t.Errorf("events count changed from %d to %d via ui.sock", eventsBefore, got)
	}
}

// TestUISecurityHeadersMarkupAndRelativeLinks checks CSP/nosniff/no-store on every response,
// one empty external script and zero forms/inputs/buttons/method=/on*=/style=, active period aria-current,
// relative href/src only, and working under http.StripPrefix("/hostres", ...). A hostile label renders
// as text, never as inline script, and an Authorization header changes nothing and is never logged.
func TestUISecurityHeadersMarkupAndRelativeLinks(t *testing.T) {
	h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeCgroup })
	const hostile = "<script>x()</script>"
	s := h.openSession("client-a", 600)
	id, sub := h.submitLease(s, leaseReq("hostile-label", "work", 1, 64, "none", hostile))
	if sub.status != http.StatusCreated {
		t.Fatalf("submit lease with a hostile label: %d %s", sub.status, sub.raw)
	}
	h.awaitLeaseState(id, "granted")

	// Check security headers on 200 HTML, 200 CSS, and error pages 400/404/405.
	for _, tc := range []struct {
		method, path string
		wantStatus   int
		isHTML       bool
	}{
		{"GET", "/ui/", 200, true},
		{"GET", "/ui/?period=1h", 200, true},
		{"GET", "/ui/?period=24h", 200, true},
		{"GET", "/ui/?period=7d", 200, true},
		{"GET", "/ui/?period=30d", 200, true},
		{"GET", "/ui/static/hostres.css", 200, false},
		{"GET", "/ui/static/hostres.js", 200, false},
		{"GET", "/ui/?bad=1", 400, true},
		{"GET", "/ui/7d", 404, true},
		{"POST", "/ui/", 405, true},
	} {
		r := doUI(t, h.uiCli, tc.method, tc.path, nil, nil)
		if r.status != tc.wantStatus {
			t.Fatalf("%s %s = %d, want %d", tc.method, tc.path, r.status, tc.wantStatus)
		}
		checkSecurityHeaders(t, tc.method+" "+tc.path, r.hdr)
		if tc.isHTML {
			checkHTMLHygiene(t, tc.method+" "+tc.path, r.body)
		}
	}

	const secret = "ui-secret-bearer-token-987654321"
	plain := doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
	authed := doUI(t, h.uiCli, "GET", "/ui/", nil, map[string]string{"Authorization": "Bearer " + secret})
	if plain.status != http.StatusOK || authed.status != http.StatusOK || plain.body != authed.body {
		t.Errorf("Authorization header: status %d vs %d, same bytes %t; want it ignored", plain.status, authed.status, plain.body == authed.body)
	}
	if strings.Contains(h.logSink.String(), secret) {
		t.Error("the Authorization token was logged")
	}
	if strings.Contains(plain.body, hostile) || !strings.Contains(plain.body, "&lt;script&gt;x()&lt;/script&gt;") {
		t.Errorf("hostile label %q must render escaped as text", hostile)
	}

	// Check meta refresh, aria-current, and relative href/src links under http.StripPrefix("/hostres", ...).
	mounted := http.StripPrefix("/hostres", ui.New(daemonReadHandler(t, h.d), h.clk))
	for _, startPath := range []string{"/hostres/ui/", "/hostres/ui/?period=7d"} {
		r := renderHandler(t, mounted, "GET", startPath, nil)
		if r.status != http.StatusOK {
			t.Fatalf("mounted GET %s = %d, want 200", startPath, r.status)
		}
		checkSecurityHeaders(t, "mounted "+startPath, r.hdr)
		checkHTMLHygiene(t, "mounted "+startPath, r.body)

		hasAriaCurrent := false
		var targets []string
		for _, tag := range scanHTMLTags(r.body) {
			if tag.closing {
				continue
			}
			if _, ok := tag.attr("aria-current"); ok {
				hasAriaCurrent = true
				if tag.name == "a" {
					t.Errorf("%s: current period with aria-current must not be a link (<a>)", startPath)
				}
			}
			for _, attrName := range []string{"href", "src"} {
				v, ok := tag.attr(attrName)
				if !ok {
					continue
				}
				lv := strings.ToLower(strings.TrimSpace(v))
				if strings.HasPrefix(lv, "/") || strings.HasPrefix(lv, "http:") || strings.HasPrefix(lv, "https:") ||
					strings.HasPrefix(lv, "javascript:") || strings.HasPrefix(lv, "data:") {
					t.Errorf("%s: non-relative %s=%q on <%s>", startPath, attrName, v, tag.name)
				}
				targets = append(targets, v)
			}
		}
		if !hasAriaCurrent {
			t.Errorf("%s: missing aria-current on active period", startPath)
		}
		if len(targets) < 5 {
			t.Errorf("%s: found only %d href/src targets (%v), want stylesheet, script + 3 other period links", startPath, len(targets), targets)
		}
		baseURL, err := url.Parse(startPath)
		must(t, err)
		for _, ref := range targets {
			relURL, err := url.Parse(ref)
			must(t, err)
			resolved := baseURL.ResolveReference(relURL).RequestURI()
			followed := renderHandler(t, mounted, "GET", resolved, nil)
			if followed.status != http.StatusOK {
				t.Errorf("from %s following %q -> %s returned %d, want 200", startPath, ref, resolved, followed.status)
			}
		}
	}
}

// TestUIRendersPerformNoWrites checks 20 renders of each page leave every table's row count,
// max seqs, and PRAGMA data_version unchanged; the UI issues only the four read GETs.
func TestUIRendersPerformNoWrites(t *testing.T) {
	var spyMu sync.Mutex
	var calls []string
	h := newHarness(t, func(o *harnessOpts) {
		o.mode = contractv1.ModeCgroup
		o.wrapRead = func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				spyMu.Lock()
				calls = append(calls, r.Method+" "+r.URL.Path)
				spyMu.Unlock()
				next.ServeHTTP(w, r)
			})
		}
	})

	// Seed one completed lease and one switch so tables are non-empty.
	s := h.openSession("client-a", 600)
	id, r := h.submitLease(s, leaseReq("seed-1", "work", 2, 256, "none", "alpha"))
	if r.status != http.StatusCreated {
		t.Fatalf("seed lease: %d %s", r.status, r.raw)
	}
	h.awaitLeaseState(id, "granted")
	h.clk.Advance(2 * time.Second)
	rel := h.releaseLease(s, id, "success")
	if rel.status != http.StatusOK {
		t.Fatalf("release seed: %d %s", rel.status, rel.raw)
	}
	h.awaitLeaseState(id, "released")
	h.setSwitch("pause_bg", 0, "cli", "test")

	// Open an independent read-only SQLite connection to observe PRAGMA data_version across renders.
	roDB, err := sql.Open("sqlite", "file:"+h.dbPath+"?mode=ro&_pragma=query_only(ON)&_pragma=busy_timeout(5000)")
	must(t, err)
	t.Cleanup(func() { _ = roDB.Close() })
	roDB.SetMaxOpenConns(1)
	var dvBefore int64
	must(t, roDB.QueryRow("PRAGMA data_version").Scan(&dvBefore))

	tables := []string{
		"daemon_starts", "sessions", "leases", "lease_waits", "usage_receipts",
		"events", "switches", "orphan_slices", "slice_preparations",
	}
	countsBefore := map[string]int64{}
	for _, tbl := range tables {
		countsBefore[tbl] = h.dbInt("SELECT count(*) FROM " + tbl)
	}
	maxEventBefore := h.dbInt("SELECT coalesce(max(seq), 0) FROM events")
	maxLeaseBefore := h.dbInt("SELECT coalesce(max(seq), 0) FROM leases")
	maxSwitchBefore := h.dbInt("SELECT coalesce(max(seq), 0) FROM switches")

	spyMu.Lock()
	calls = nil
	spyMu.Unlock()

	pages := []string{"/ui/", "/ui/?period=1h", "/ui/?period=24h", "/ui/?period=7d", "/ui/?period=30d"}
	for _, page := range pages {
		for range 20 {
			resp := doUI(t, h.uiCli, "GET", page, nil, nil)
			if resp.status != http.StatusOK {
				t.Fatalf("GET %s = %d, want 200", page, resp.status)
			}
		}
	}

	var dvAfter int64
	must(t, roDB.QueryRow("PRAGMA data_version").Scan(&dvAfter))
	if dvAfter != dvBefore {
		t.Errorf("PRAGMA data_version changed from %d to %d during UI renders", dvBefore, dvAfter)
	}
	for _, tbl := range tables {
		if got := h.dbInt("SELECT count(*) FROM " + tbl); got != countsBefore[tbl] {
			t.Errorf("table %s count changed from %d to %d", tbl, countsBefore[tbl], got)
		}
	}
	if got := h.dbInt("SELECT coalesce(max(seq), 0) FROM events"); got != maxEventBefore {
		t.Errorf("max(events.seq) changed from %d to %d", maxEventBefore, got)
	}
	if got := h.dbInt("SELECT coalesce(max(seq), 0) FROM leases"); got != maxLeaseBefore {
		t.Errorf("max(leases.seq) changed from %d to %d", maxLeaseBefore, got)
	}
	if got := h.dbInt("SELECT coalesce(max(seq), 0) FROM switches"); got != maxSwitchBefore {
		t.Errorf("max(switches.seq) changed from %d to %d", maxSwitchBefore, got)
	}

	allowed := map[string]bool{
		"GET /v1/health":  true,
		"GET /v1/status":  true,
		"GET /v1/metrics": true,
		"GET /v1/summary": true,
	}
	spyMu.Lock()
	defer spyMu.Unlock()
	if len(calls) == 0 {
		t.Fatal("UI handler issued zero read calls")
	}
	for _, c := range calls {
		if !allowed[c] {
			t.Errorf("UI issued disallowed read call %q", c)
		}
	}
}
