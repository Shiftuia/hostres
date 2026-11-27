package acceptance_test

// Amendment 3e (plan/f2-03e-acceptance-amend.md), from code review 0008:
//   - R4-9: heartbeat-response carries a required ttl_s equal to the session's negotiated TTL, so a client that
//     resumes from only (id, secret) heartbeats at the cadence of that TTL and never lets the session expire;
//   - R4-8: the client retries a transport error after delivery only where the operation replays (release), and
//     reports ErrOutcomeUnknown with no second request where it does not (session open).
// The client reaches the daemon through faultProxy, a test-owned unix-socket HTTP proxy that records every
// request at the fake boot clock and can drop a reply after the daemon has answered (and so committed).

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/contractv1"
)

// proxied is one request that went through faultProxy and the daemon's reply to it.
type proxied struct {
	method, path string        // path without the query
	at           time.Duration // fake boot clock when the request arrived
	status       int
	body         []byte // reply body
	dropped      bool   // the reply was not delivered: the connection was closed instead
}

type faultProxy struct {
	ctx  context.Context // cancelled at cleanup, so no upstream call outlives the test
	h    *harness
	ln   net.Listener
	sock string
	up   *http.Client

	mu     sync.Mutex
	log    []proxied
	drops  []dropRule
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

type dropRule struct {
	match func(method, path string) bool
	left  int
}

// newProxy listens on a socket next to the daemon's and forwards every request to hostres.sock.
func newProxy(t testing.TB, h *harness) *faultProxy {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	p := &faultProxy{ctx: ctx, h: h, sock: filepath.Join(filepath.Dir(h.sockDir), "proxy.sock"), up: unixClient(h.clientSock()),
		conns: map[net.Conn]struct{}{}}
	ln, err := net.Listen("unix", p.sock)
	if err != nil {
		cancel()
		t.Fatalf("proxy listen: %v", err)
	}
	p.ln = ln
	p.wg.Add(1)
	go p.accept()
	t.Cleanup(func() {
		cancel()
		_ = p.ln.Close()
		p.mu.Lock()
		p.closed = true
		for conn := range p.conns {
			_ = conn.Close() // idle keep-alive connections of the client under test
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
	return p
}

func (p *faultProxy) endpoint() string { return "unix://" + p.sock }

// dropReply makes the proxy close the connection, instead of writing the reply, for the next n requests that
// match. The request still reaches the daemon and its reply is read in full first, so whatever the call
// commits is committed: the client sees a transport error after its request was delivered.
func (p *faultProxy) dropReply(n int, match func(method, path string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.drops = append(p.drops, dropRule{match: match, left: n})
}

// requests returns the logged requests that match method and path.
func (p *faultProxy) requests(method, path string) []proxied {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []proxied
	for _, r := range p.log {
		if r.method == method && r.path == path {
			out = append(out, r)
		}
	}
	return out
}

func (p *faultProxy) accept() {
	defer p.wg.Done()
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = conn.Close()
			return
		}
		p.conns[conn] = struct{}{}
		p.wg.Add(1)
		p.mu.Unlock()
		go p.serve(conn)
	}
}

func (p *faultProxy) serve(conn net.Conn) {
	defer p.wg.Done()
	defer func() {
		_ = conn.Close()
		p.mu.Lock()
		delete(p.conns, conn)
		p.mu.Unlock()
	}()
	br := bufio.NewReader(conn)
	for p.forward(conn, br) {
	}
}

// forward relays one request and reports whether the connection stays open. From the moment the request is read
// until just before its reply is written (or until it is dropped) it counts as in flight in the fake clock's ledger, which the driver
// uses to advance the clock only while the client is quiescent (README "Deterministic time").
func (p *faultProxy) forward(conn net.Conn, br *bufio.Reader) bool {
	req, err := http.ReadRequest(br)
	if err != nil {
		return false
	}
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return false
	}
	p.h.clk.requestBegin()
	ended := false
	end := func() {
		if !ended {
			ended = true
			p.h.clk.requestEnd()
		}
	}
	defer end() // no reply: serve closes the connection after this, so the ledger still leads the client
	rec := proxied{method: req.Method, path: req.URL.Path, at: p.h.clk.Boot()}
	out, err := http.NewRequestWithContext(p.ctx, req.Method, "http://hostres"+req.URL.RequestURI(), bytes.NewReader(body))
	if err != nil {
		return false
	}
	for k, vs := range req.Header {
		out.Header[k] = vs
	}
	resp, err := p.up.Do(out)
	if err != nil {
		return false
	}
	rbody, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return false
	}
	rec.status, rec.body = resp.StatusCode, rbody
	p.mu.Lock()
	for i := range p.drops {
		if p.drops[i].left > 0 && p.drops[i].match(req.Method, req.URL.Path) {
			p.drops[i].left--
			rec.dropped = true
			break
		}
	}
	p.log = append(p.log, rec)
	p.mu.Unlock()
	if rec.dropped {
		return false // serve's deferred Close: EOF before any byte of the reply
	}
	resp.Body = io.NopCloser(bytes.NewReader(rbody))
	resp.ContentLength = int64(len(rbody))
	resp.TransferEncoding = nil
	resp.Header.Del("Content-Length")
	// The ledger records the reply before its first byte reaches the client. Otherwise the client can read it
	// and arm its next timer first; that timer then looks older than the reply, and the driver never sees the
	// client quiescent again (step 3j: the 20 s TestClientUnavailable flake).
	end()
	if err := resp.Write(conn); err != nil || resp.Close || req.Close {
		return false
	}
	return true
}

// ttlOf reads the required ttl_s of a heartbeat reply (R4-9). It fails if the member is missing.
func ttlOf(t testing.TB, raw []byte) int64 {
	t.Helper()
	m := decodeObj(t, raw)
	if _, ok := m["ttl_s"]; !ok {
		t.Fatalf("heartbeat reply has no ttl_s (R4-9: required, the session's negotiated TTL): %s", raw)
	}
	return num(t, m, "ttl_s")
}

// TestHeartbeatResponseCarriesTheSessionTTL: every heartbeat reply has ttl_s, equal to the TTL the session was
// opened with (the default 60 when ttl_s was omitted), on the first heartbeat, a later one, a resume after a
// daemon restart, and the resume heartbeat the Go client sends. Spec: review 0008 R4-9;
// heartbeat-response.schema.json (ttl_s required); ADR-0001 §2 (H-7); FR-6.
func TestHeartbeatResponseCarriesTheSessionTTL(t *testing.T) {
	h := newHarness(t)
	type opened struct {
		s   sess
		ttl int64
	}
	var all []opened
	for _, ttl := range []int{10, 300, 600} {
		all = append(all, opened{h.open("faro", ttl), int64(ttl)})
	}
	ad := h.do(clientSocket, "POST", "/v1/sessions", "", "session-open.schema.json",
		map[string]any{"tenant": "adhoc", "holder": "script"}, "session.schema.json")
	ok2xx(t, ad, "adhoc session with the default TTL")
	all = append(all, opened{sess{id: str(t, ad.obj, "session_id"), secret: str(t, ad.obj, "secret"), tenant: "adhoc"}, 60})

	check := func(when string) {
		t.Helper()
		for _, o := range all {
			r := h.heartbeat(o.s)
			ok2xx(t, r, when)
			if got := ttlOf(t, r.raw); got != o.ttl {
				t.Fatalf("%s: heartbeat ttl_s %d for a session opened with %d", when, got, o.ttl)
			}
		}
	}
	check("first heartbeat")
	h.clk.Advance(3 * time.Second)
	check("later heartbeat")
	h.restart(2 * time.Second)
	check("resume after a daemon restart")

	p := newProxy(t, h)
	c, err := client.New(client.Options{Endpoint: p.endpoint(), Clock: h.clk})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.ResumeSession(ctxT(t), uuid.MustParse(all[0].s.id), all[0].s.secret); err != nil {
		t.Fatalf("ResumeSession: %v", err)
	}
	hbs := p.requests("POST", "/v1/sessions/"+all[0].s.id+"/heartbeat")
	if len(hbs) == 0 {
		t.Fatal("ResumeSession sent no heartbeat")
	}
	for _, r := range hbs {
		if r.status != 200 {
			t.Fatalf("client resume heartbeat: HTTP %d %s", r.status, r.body)
		}
		if _, err := contractv1.Decode("heartbeat-response.schema.json", r.body); err != nil {
			t.Fatalf("client resume heartbeat reply does not validate: %v\n%s", err, r.body)
		}
		if got := ttlOf(t, r.body); got != 10 {
			t.Fatalf("client resume heartbeat ttl_s %d, want 10", got)
		}
	}
}

// TestClientResumedSessionHeartbeatsAtItsTTL: a session opened elsewhere with ttl_s = 10 (and = 300) is resumed
// by the Go client from only its id and secret: ResumeSession(id, secret), no TTL argument. Session.Run then
// heartbeats at the cadence of that TTL (ttl_s/3; every gap between ttl_s/4 and ttl_s/2), and over 4 TTLs of
// boot clock the session and its granted lease never expire. Spec: review 0008 R4-9; docs/client-integration.md
// §0 ("heartbeat every ttl_s/3"), §5 (ResumeSession, Session.Run); ADR-0001 §2 (H-7); FR-4, FR-6.
func TestClientResumedSessionHeartbeatsAtItsTTL(t *testing.T) {
	for _, ttl := range []int{10, 300} {
		t.Run(fmt.Sprintf("ttl_s=%d", ttl), func(t *testing.T) {
			h := newHarness(t)
			f := h.open("faro", ttl)
			L := str(t, h.submitOK(f, leaseReq("held", "work", 1, 0, "none")), "lease_id")
			p := newProxy(t, h)
			c, err := client.New(client.Options{Endpoint: p.endpoint(), Clock: h.clk.as(clientOwner)})
			if err != nil {
				t.Fatal(err)
			}
			d := newDriver(t, h.clk, true) // before ResumeSession: its heartbeat is the reply Run starts after
			s, err := c.ResumeSession(ctxT(t), uuid.MustParse(f.id), f.secret)
			if err != nil || s.ID().String() != f.id {
				t.Fatalf("ResumeSession: %v", err)
			}
			TTL := time.Duration(ttl) * time.Second
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d.start(func() error { return s.Run(ctx) })

			// The clock moves only to the client's next timer and only while no heartbeat is in flight, so every
			// heartbeat reaches the proxy at the boot time the client chose for it.
			end := h.clk.Boot() + 4*TTL
			if d.until(func() bool { return h.clk.Boot() >= end }) {
				t.Fatalf("Session.Run returned while the client runs: %v", d.result)
			}
			cancel()
			if err := d.wait(); err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("Session.Run after its context was cancelled: %v, want nil or context.Canceled", err)
			}

			hbs := p.requests("POST", "/v1/sessions/"+f.id+"/heartbeat")
			if len(hbs) < 10 {
				t.Fatalf("%d heartbeats over 4 TTLs of %v, want about 12 (every ttl_s/3)", len(hbs), TTL)
			}
			for i, r := range hbs {
				if r.status != 200 {
					t.Fatalf("heartbeat %d: HTTP %d %s", i, r.status, r.body)
				}
				if i == 0 {
					continue
				}
				gap := r.at - hbs[i-1].at
				if gap < TTL/4 || gap > TTL/2 {
					t.Fatalf("heartbeat %d came %v after the previous one; a %v session heartbeats every ttl_s/3 = %v "+
						"(allowed %v..%v)", i, gap, TTL, TTL/3, TTL/4, TTL/2)
				}
			}
			if st := h.dbString("SELECT state FROM sessions WHERE id = ?", f.id); st != "active" {
				t.Fatalf("session state %q after the client ran for 4 TTLs, want active", st)
			}
			if n := h.dbInt("SELECT count(*) FROM events WHERE kind = 'session_expired' AND session_id = ?", f.id); n != 0 {
				t.Fatalf("%d session_expired events while the client heartbeated", n)
			}
			wantState(t, h.getLease(f, L), "granted", "")
		})
	}
}

// TestClientRetryAfterDelivery: a transport error after the request reached the daemon (the reply is lost, the
// call committed). Session open has no idempotency key, so the client returns ErrOutcomeUnknown and does not
// send the request again; release replays, so the client retries and the lease has exactly one committed
// outcome. Spec: review 0008 R4-8; docs/client-integration.md §0 ("Retry safety"); ADR-0001 §2; FR-24, FR-25.
func TestClientRetryAfterDelivery(t *testing.T) {
	t.Run("session open: outcome unknown, one request", func(t *testing.T) {
		h := newHarness(t)
		p := newProxy(t, h)
		p.dropReply(1, func(method, path string) bool { return method == "POST" && path == "/v1/sessions" })
		c, err := client.New(client.Options{Endpoint: p.endpoint(), Clock: h.clk.as(clientOwner)})
		if err != nil {
			t.Fatal(err)
		}
		before := h.dbInt("SELECT count(*) FROM sessions")
		tok := contractv1.Secret(tenantTokens["faro"])
		var s *client.Session
		d := newDriver(t, h.clk, true) // a backoff wait, if any, is driven, so a blind retry shows as a 2nd request
		d.start(func() (err error) {
			s, err = c.OpenSession(ctxT(t), contractv1.SessionOpen{Tenant: contractv1.TenantFaro, Holder: "faro", TTLS: 300, TenantToken: &tok})
			return err
		})
		d.until(nil)
		if err := d.wait(); !errors.Is(err, client.ErrOutcomeUnknown) {
			t.Fatalf("OpenSession with its reply lost: %v (session %v), want ErrOutcomeUnknown", err, s)
		}
		if n := len(p.requests("POST", "/v1/sessions")); n != 1 {
			t.Fatalf("OpenSession sent %d requests, want exactly 1 (no blind retry of a non-idempotent call)", n)
		}
		if n := h.dbInt("SELECT count(*) FROM sessions"); n != before+1 {
			t.Fatalf("%d sessions after the lost reply, want %d: the open was delivered and committed once", n, before+1)
		}
	})
	t.Run("release: replayed, one committed outcome", func(t *testing.T) {
		h := newHarness(t)
		p := newProxy(t, h)
		c, err := client.New(client.Options{Endpoint: p.endpoint(), Clock: h.clk.as(clientOwner)})
		if err != nil {
			t.Fatal(err)
		}
		s := openFaro(t, c, 300)
		l, err := s.Submit(ctxT(t), work("rel", 2))
		if err != nil || l.View().State != contractv1.LeaseStateGranted {
			t.Fatalf("Submit: %+v, %v", l, err)
		}
		relPath := "/v1/leases/" + l.ID().String() + "/release"
		p.dropReply(1, func(method, path string) bool { return method == "POST" && path == relPath })
		var rc contractv1.ReleaseReceipt
		d := newDriver(t, h.clk, true) // drives the retry backoff after the lost reply
		d.start(func() (err error) { rc, err = l.Release(ctxT(t), contractv1.OutcomeSuccess); return err })
		d.until(nil)
		if err := d.wait(); err != nil || rc.State != contractv1.ReleaseReceiptStateReleased || rc.Outcome != contractv1.OutcomeSuccess {
			t.Fatalf("Release with its first reply lost: %+v, %v; want the replayed receipt", rc, err)
		}
		reqs := p.requests("POST", relPath)
		if len(reqs) != 2 || !reqs[0].dropped || reqs[1].dropped {
			t.Fatalf("release requests %d (dropped: %v), want the lost one and exactly one replay", len(reqs), droppedFlags(reqs))
		}
		if decodeObj(t, reqs[1].body)["replay"] != true {
			t.Fatalf("the retried release was not answered as a replay: %s", reqs[1].body)
		}
		if n := h.dbInt("SELECT count(*) FROM events WHERE kind = 'lease_released' AND lease_id = ?", l.ID().String()); n != 1 {
			t.Fatalf("%d lease_released events, want exactly 1 committed outcome", n)
		}
		v := h.getLease(sess{id: s.ID().String(), secret: s.Secret(), tenant: "faro"}, l.ID().String())
		wantState(t, v, "released", "client_release")
		if v["outcome"] != "success" {
			t.Fatalf("lease outcome %v, want success", v["outcome"])
		}
	})
}

func droppedFlags(rs []proxied) []bool {
	out := make([]bool, len(rs))
	for i, r := range rs {
		out[i] = r.dropped
	}
	return out
}
