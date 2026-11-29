package acceptance_test

// faultProxy, carried over from acceptance/step3 (amend3e_test.go): a test-owned unix-socket HTTP proxy in front
// of hostres.sock. It records every request at the fake boot clock and counts it as in flight in the fake clock's
// ledger, so the driver advances the clock only while the client under test (here: hostres exec) is quiescent.
// It also proves "zero requests" (S-1 step 3): a client pointed at it that sends nothing leaves its log empty.

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var proxyN atomic.Int64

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
	p := &faultProxy{ctx: ctx, h: h, sock: filepath.Join(filepath.Dir(h.sockDir), fmt.Sprintf("proxy%d.sock", proxyN.Add(1))), up: unixClient(h.clientSock()),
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
// until its reply is written (or dropped) it counts as in flight in the fake clock's ledger, which the driver
// uses to advance the clock only while the client is quiescent (the acceptance-tests skill, deterministic time).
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
	replied := false
	defer func() {
		if !replied { // a failed upstream call: the client sees the close only after this returns
			p.h.clk.replying()
		}
		p.h.clk.requestEnd()
	}()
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
	// Mark the reply before the client can see it. Marking it after the write races the client: a retry timer
	// armed between the two looks older than the reply, and the driver then never advances the clock.
	p.h.clk.replying()
	replied = true
	if rec.dropped {
		return false // serve's deferred Close: EOF before any byte of the reply
	}
	resp.Body = io.NopCloser(bytes.NewReader(rbody))
	resp.ContentLength = int64(len(rbody))
	resp.TransferEncoding = nil
	resp.Header.Del("Content-Length")
	if err := resp.Write(conn); err != nil || resp.Close || req.Close {
		return false
	}
	return true
}
