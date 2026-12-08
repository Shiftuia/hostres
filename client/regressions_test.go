package client_test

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
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/internal/livewait"
)

// fakeClock is a deterministic Clock for client regression tests (no time.Sleep/time.After decisions).
type fakeClock struct {
	mu       sync.Mutex
	wall     time.Time
	boot     time.Duration
	timers   []*fakeTimer
	timerSig chan struct{}
}

type fakeTimer struct {
	clk      *fakeClock
	deadline time.Duration
	ch       chan struct{}
	closed   bool
	stopped  bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{
		wall:     time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC),
		boot:     100 * time.Second,
		timerSig: make(chan struct{}, 1),
	}
}

func (c *fakeClock) notifyTimerLocked() {
	select {
	case c.timerSig <- struct{}{}:
	default:
	}
}

func (c *fakeClock) Wall() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *fakeClock) Boot() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot
}

func (c *fakeClock) TimerAt(deadline time.Duration) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	ft := &fakeTimer{clk: c, deadline: deadline, ch: make(chan struct{})}
	if c.boot >= deadline {
		ft.closed = true
		close(ft.ch)
	} else {
		c.timers = append(c.timers, ft)
		c.notifyTimerLocked()
	}
	return ft
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.boot += d
	c.wall = c.wall.Add(d)
	var keep []*fakeTimer
	for _, ft := range c.timers {
		if ft.stopped {
			continue
		}
		if c.boot >= ft.deadline {
			if !ft.closed {
				ft.closed = true
				close(ft.ch)
			}
			continue
		}
		keep = append(keep, ft)
	}
	c.timers = keep
	c.mu.Unlock()
}

// advanceToEarliest moves c to the earliest active timer and reports whether it moved.
func (c *fakeClock) advanceToEarliest() bool {
	c.mu.Lock()
	var earliest time.Duration
	found := false
	for _, ft := range c.timers {
		if !ft.stopped && !ft.closed && (!found || ft.deadline < earliest) {
			earliest = ft.deadline
			found = true
		}
	}
	cur := c.boot
	c.mu.Unlock()
	if !found || earliest <= cur {
		return false
	}
	c.Advance(earliest - cur)
	return true
}

// WaitTimerDeadline blocks until an active timer with the exact deadline want is registered on c.
func (c *fakeClock) WaitTimerDeadline(want time.Duration) {
	for {
		c.mu.Lock()
		for _, ft := range c.timers {
			if !ft.stopped && !ft.closed && ft.deadline == want {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		<-c.timerSig
	}
}

// autoAdvance advances c to the earliest active backoff timer (< 15s away) whenever one is registered,
// leaving longer per-attempt call-timeout timers (30s default) undisturbed while real unix-socket I/O completes.
func (c *fakeClock) autoAdvance(stop <-chan struct{}) {
	const maxBackoffStep = 15 * time.Second
	for {
		c.mu.Lock()
		var earliest time.Duration
		found := false
		for _, ft := range c.timers {
			if ft.stopped || ft.closed {
				continue
			}
			if ft.deadline-c.boot >= maxBackoffStep {
				continue
			}
			if !found || ft.deadline < earliest {
				earliest = ft.deadline
				found = true
			}
		}
		var delta time.Duration
		if found && earliest > c.boot {
			delta = earliest - c.boot
		}
		c.mu.Unlock()
		if found {
			c.Advance(delta)
			continue
		}
		select {
		case <-c.timerSig:
		case <-stop:
			return
		}
	}
}

func (ft *fakeTimer) C() <-chan struct{} { return ft.ch }

func (ft *fakeTimer) Stop() {
	ft.clk.mu.Lock()
	ft.stopped = true
	ft.clk.mu.Unlock()
}

const (
	testInstanceID = "0193a5c0-0000-7000-8000-000000000003"
	testSessionID  = "0193a5d0-0001-7000-8000-00000000fa20"
	testLeaseID    = "0193a6e9-2222-7aaa-8bbb-ccccdddd0002"
	testEventID    = "0193a6f3-aaaa-7bbb-8ccc-dddddddd1203"
	testSecret     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func shortSockPath(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hrc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	p := filepath.Join(dir, name)
	if len(p) >= 100 {
		t.Fatalf("socket path %q too long", p)
	}
	return p
}

func startUnixServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	sock := shortSockPath(t, "s.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sock, err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return "unix://" + sock
}

func hijackDrop(w http.ResponseWriter) {
	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
			return
		}
	}
	panic("hijack not supported")
}

func healthJSON(extra string) []byte {
	return []byte(`{
		"status": "ok",
		"contract_version": {"major": 1, "minor": 0, "patch": 0},
		"host_id": "testhost",
		"mode": "slots",
		"instance_id": "` + testInstanceID + `",
		"recovering": false,
		"started_at": "2026-11-27T08:00:00.000Z",
		"checks": [{"check": "db_writable", "result": "ok"}]` + extra + `
	}`)
}

func heartbeatJSON(ttlS int, extra string) []byte {
	return []byte(fmt.Sprintf(`{
		"session_id": "`+testSessionID+`",
		"state": "active",
		"ttl_s": %d,
		"expires_at": "2026-11-27T10:05:00.000Z",
		"leases": []%s
	}`, ttlS, extra))
}

func sessionViewJSON(state string) []byte {
	if state == "closed" {
		return []byte(`{
			"session_id": "` + testSessionID + `",
			"host_id": "testhost",
			"tenant": "adhoc",
			"holder": "test",
			"ttl_s": 60,
			"bind_peer": false,
			"state": "closed",
			"end_reason": "client_close",
			"opened_at": "2026-11-27T09:00:00.000Z",
			"expires_at": "2026-11-27T09:01:00.000Z",
			"ended_at": "2026-11-27T09:00:10.000Z"
		}`)
	}
	return []byte(`{
		"session_id": "` + testSessionID + `",
		"secret": "` + testSecret + `",
		"host_id": "testhost",
		"tenant": "adhoc",
		"holder": "test",
		"ttl_s": 60,
		"bind_peer": false,
		"state": "active",
		"opened_at": "2026-11-27T09:00:00.000Z",
		"expires_at": "2026-11-27T09:01:00.000Z"
	}`)
}

func queuedLeaseJSON(reason string, extra string) []byte {
	return []byte(`{
		"lease_id": "` + testLeaseID + `",
		"seq": 7,
		"host_id": "testhost",
		"session_id": "` + testSessionID + `",
		"tenant": "adhoc",
		"session_holder": "test",
		"class": "work",
		"state": "queued",
		"rev": 1,
		"request": {"request_id": "req-1", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none"},
		"enqueued_at": "2026-11-27T09:00:00.000Z",
		"wait": {
			"position": 1,
			"class_position": 1,
			"eligible_wait_ms": 0,
			"wait_deadline_at": null,
			"wait_ms_by_reason": {"cpu_capacity": 0},
			"reasons": [{
				"reason": "` + reason + `",
				"resource": null,
				"short_by": null,
				"blocked_by": [],
				"eta_at": null
			}]
		}` + extra + `
	}`)
}

func releaseReceiptJSON() []byte {
	return []byte(`{
		"lease_id": "` + testLeaseID + `",
		"seq": 7,
		"state": "cancelled",
		"end_reason": "client_cancel",
		"outcome": "abandoned",
		"replay": false,
		"waited_ms": 0,
		"wait_ms_by_reason": {},
		"usage": null
	}`)
}

// TestR4_8_NoBlindRetryOfNonIdempotentCalls verifies review 0008 R4-8:
// post-dial connection drops must NOT retry OpenSession, SetSwitch, or Revoke (returning
// ErrOutcomeUnknown), whereas dial failures retry all calls and post-dial drops retry
// contract-idempotent operations (GET, Submit replay, Release, Heartbeat, Close).
func TestR4_8_NoBlindRetryOfNonIdempotentCalls(t *testing.T) {
	t.Run("non-idempotent calls return ErrOutcomeUnknown on post-dial drop without retry", func(t *testing.T) {
		var openHits, switchHits, revokeHits atomic.Int32
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/sessions":
				openHits.Add(1)
				hijackDrop(w)
			case "/v1/admin/switches":
				switchHits.Add(1)
				hijackDrop(w)
			default:
				if strings.HasSuffix(r.URL.Path, "/revoke") {
					revokeHits.Add(1)
					hijackDrop(w)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		clk := newFakeClock()
		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		a, err := client.NewAdmin(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}

		_, err = c.OpenSession(context.Background(), contractv1.SessionOpen{
			Tenant: "adhoc", Holder: "test", TTLS: 60,
		})
		if !errors.Is(err, client.ErrOutcomeUnknown) {
			t.Fatalf("OpenSession drop = %v, want ErrOutcomeUnknown", err)
		}
		if got := openHits.Load(); got != 1 {
			t.Fatalf("OpenSession hits = %d, want 1 (must not retry after dial)", got)
		}

		_, err = a.SetSwitch(context.Background(), contractv1.SwitchSet{
			Key: contractv1.SwitchKeyPauseWork, Value: 1, Actor: "cli", ReasonCode: contractv1.ReasonCodeTest,
		})
		if !errors.Is(err, client.ErrOutcomeUnknown) {
			t.Fatalf("SetSwitch drop = %v, want ErrOutcomeUnknown", err)
		}
		if got := switchHits.Load(); got != 1 {
			t.Fatalf("SetSwitch hits = %d, want 1", got)
		}

		_, err = a.Revoke(context.Background(), uuid.MustParse(testLeaseID), contractv1.RevokeRequest{
			Actor: "cli", ReasonCode: contractv1.ReasonCodeTest,
		})
		if !errors.Is(err, client.ErrOutcomeUnknown) {
			t.Fatalf("Revoke drop = %v, want ErrOutcomeUnknown", err)
		}
		if got := revokeHits.Load(); got != 1 {
			t.Fatalf("Revoke hits = %d, want 1", got)
		}
	})

	t.Run("dial failures still retry non-idempotent calls and return ErrUnavailable", func(t *testing.T) {
		clk := newFakeClock()
		c, err := client.New(client.Options{
			Endpoint: "unix://" + shortSockPath(t, "missing.sock"),
			Clock:    clk,
		})
		if err != nil {
			t.Fatal(err)
		}
		stop := make(chan struct{})
		defer close(stop)
		go clk.autoAdvance(stop)

		_, err = c.OpenSession(context.Background(), contractv1.SessionOpen{
			Tenant: "adhoc", Holder: "test", TTLS: 60,
		})
		if !errors.Is(err, client.ErrUnavailable) {
			t.Fatalf("OpenSession dial failure = %v, want ErrUnavailable", err)
		}
		if errors.Is(err, client.ErrOutcomeUnknown) {
			t.Fatalf("dial failure must not be ErrOutcomeUnknown: %v", err)
		}
	})

	t.Run("idempotent calls retry on post-dial drop and replay identical bytes", func(t *testing.T) {
		var mu sync.Mutex
		hits := map[string]int{}
		var submitBodies [][]byte

		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			mu.Lock()
			hits[r.URL.Path]++
			n := hits[r.URL.Path]
			if r.URL.Path == "/v1/leases" {
				submitBodies = append(submitBodies, body)
			}
			mu.Unlock()

			// Drop the first attempt on every idempotent endpoint, succeed on the second.
			if n == 1 && r.URL.Path != "/v1/sessions" {
				hijackDrop(w)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/health":
				_, _ = w.Write(healthJSON(""))
			case "/v1/sessions":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(sessionViewJSON("active"))
			case "/v1/sessions/" + testSessionID + "/heartbeat":
				_, _ = w.Write(heartbeatJSON(60, ""))
			case "/v1/leases":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(queuedLeaseJSON("cpu_capacity", ""))
			case "/v1/leases/" + testLeaseID + "/release":
				_, _ = w.Write(releaseReceiptJSON())
			case "/v1/sessions/" + testSessionID + "/close":
				_, _ = w.Write(sessionViewJSON("closed"))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		clk := newFakeClock()
		stop := make(chan struct{})
		defer close(stop)
		go clk.autoAdvance(stop)

		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Health(context.Background()); err != nil {
			t.Fatalf("Health retry failed: %v", err)
		}
		s, err := c.ResumeSession(context.Background(), uuid.MustParse(testSessionID), testSecret)
		if err != nil {
			t.Fatalf("ResumeSession retry failed: %v", err)
		}
		l, err := s.Submit(context.Background(), contractv1.LeaseRequest{
			RequestID: "req-1", Class: contractv1.ClassWork, CPUTokens: 1, GPU: contractv1.GPUNone,
		})
		if err != nil {
			t.Fatalf("Submit retry failed: %v", err)
		}
		if _, err := l.Release(context.Background(), contractv1.OutcomeAbandoned); err != nil {
			t.Fatalf("Release retry failed: %v", err)
		}
		if err := s.Close(context.Background(), contractv1.OutcomeSuccess); err != nil {
			t.Fatalf("Close retry failed: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(submitBodies) != 2 || !bytes.Equal(submitBodies[0], submitBodies[1]) {
			t.Fatalf("Submit did not replay identical bytes across retry: %q vs %q", submitBodies[0], submitBodies[1])
		}
		for _, path := range []string{
			"/v1/health",
			"/v1/sessions/" + testSessionID + "/heartbeat",
			"/v1/leases",
			"/v1/leases/" + testLeaseID + "/release",
			"/v1/sessions/" + testSessionID + "/close",
		} {
			if hits[path] != 2 {
				t.Errorf("%s hits = %d, want 2", path, hits[path])
			}
		}
	})
}

// TestR4_9_ResumeUsesWireTTLFromHeartbeat verifies review 0008 R4-9 and step 3f:
// ResumeSession takes the negotiated ttl_s from the first heartbeat response,
// schedules Session.Run heartbeats at ttl_s/3 (so short-TTL and long-TTL sessions
// both heartbeat at their own cadence), and rejects a heartbeat reply missing ttl_s.
func TestR4_9_ResumeUsesWireTTLFromHeartbeat(t *testing.T) {
	t.Run("resumed 10s and 300s sessions heartbeat deterministically at ttl_s/3 on fake clock", func(t *testing.T) {
		for _, ttl := range []int{10, 300} {
			t.Run(fmt.Sprintf("ttl_s=%d", ttl), func(t *testing.T) {
				clk := newFakeClock()
				var mu sync.Mutex
				lastHB := clk.Boot()
				var beatTimes []time.Duration
				expired := false
				hbArrived := make(chan struct{}, 32)
				ttlDur := time.Duration(ttl) * time.Second

				ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					now := clk.Boot()
					if now-lastHB > ttlDur {
						expired = true
					}
					isExp := expired
					if !isExp {
						lastHB = now
						beatTimes = append(beatTimes, now)
					}
					mu.Unlock()

					w.Header().Set("Content-Type", "application/json")
					if isExp {
						w.WriteHeader(http.StatusGone)
						_, _ = w.Write([]byte(`{"code":"session_ended","message":"expired","session_end_reason":"ttl_elapsed"}`))
						return
					}
					_, _ = w.Write(heartbeatJSON(ttl, ""))
					hbArrived <- struct{}{}
				}))

				c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
				if err != nil {
					t.Fatal(err)
				}
				s, err := c.ResumeSession(context.Background(), uuid.MustParse(testSessionID), testSecret)
				if err != nil {
					t.Fatalf("ResumeSession: %v", err)
				}
				if s.TTL() != ttl {
					t.Fatalf("ResumeSession got TTL()=%d, want %d", s.TTL(), ttl)
				}
				<-hbArrived // consume initial ResumeSession heartbeat

				ctx, cancel := context.WithCancel(context.Background())
				runDone := make(chan error, 1)
				go func() { runDone <- s.Run(ctx) }()

				wantInterval := time.Duration(max(1, ttl/3)) * time.Second
				const wantRunBeats = 6
				for range wantRunBeats {
					clk.WaitTimerDeadline(clk.Boot() + wantInterval)
					clk.Advance(wantInterval)
					<-hbArrived
				}
				cancel()
				if err := <-runDone; !errors.Is(err, context.Canceled) {
					t.Fatalf("Session.Run ended unexpectedly: %v", err)
				}

				mu.Lock()
				defer mu.Unlock()
				if expired {
					t.Fatalf("%d s resumed session expired", ttl)
				}
				if len(beatTimes) != wantRunBeats+1 {
					t.Fatalf("got %d heartbeats, want %d", len(beatTimes), wantRunBeats+1)
				}
				for i := 1; i < len(beatTimes); i++ {
					if gap := beatTimes[i] - beatTimes[i-1]; gap != wantInterval {
						t.Fatalf("heartbeat %d gap = %v, want exact %v", i, gap, wantInterval)
					}
				}
			})
		}
	})

	t.Run("resumed 300s session adopts wire ttl_s=300", func(t *testing.T) {
		clk := newFakeClock()
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(heartbeatJSON(300, ""))
		}))
		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.ResumeSession(context.Background(), uuid.MustParse(testSessionID), testSecret)
		if err != nil {
			t.Fatalf("ResumeSession with ttl_s=300: %v", err)
		}
		if s.TTL() != 300 {
			t.Fatalf("TTL() = %d, want 300 from heartbeat-response", s.TTL())
		}
	})

	t.Run("heartbeat response missing required ttl_s is rejected", func(t *testing.T) {
		clk := newFakeClock()
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"session_id":"` + testSessionID + `","state":"active","expires_at":"2026-11-27T10:05:00.000Z","leases":[]}`))
		}))
		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.ResumeSession(context.Background(), uuid.MustParse(testSessionID), testSecret); err == nil {
			t.Fatal("ResumeSession accepted heartbeat-response missing required ttl_s")
		}
	})
}

// TestR4_14_BoundedResponseBodiesAndSSE verifies review 0008 R4-14:
// JSON/error responses are bounded to 1 MiB while reading; SSE allows framing overhead
// for a 1 MiB JSON event, bounds cumulative multi-line data: bytes including newlines,
// bounds individual line length, and reports interrupted streams so consumers can resume.
func TestR4_14_BoundedResponseBodiesAndSSE(t *testing.T) {
	t.Run("oversized 2xx and 503 JSON bodies rejected without buffering past 1 MiB", func(t *testing.T) {
		var bodyStatus atomic.Int32
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(int(bodyStatus.Load()))
			// Stream > 1 MiB of spaces followed by {}.
			chunk := bytes.Repeat([]byte(" "), 64*1024)
			for range 24 {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
			_, _ = w.Write([]byte("{}"))
		}))
		c, err := client.New(client.Options{Endpoint: ep, Clock: newFakeClock()})
		if err != nil {
			t.Fatal(err)
		}

		bodyStatus.Store(http.StatusOK)
		if _, err := c.Health(context.Background()); err == nil {
			t.Fatal("accepted > 1 MiB 200 response")
		}
		bodyStatus.Store(http.StatusServiceUnavailable)
		if _, err := c.Health(context.Background()); err == nil {
			t.Fatal("accepted > 1 MiB 503 response")
		}
	})

	t.Run("SSE accepts near-1-MiB JSON event with data prefix and CRLF framing", func(t *testing.T) {
		prefix := `{"seq":1,"event_id":"` + testEventID + `","at":"2026-11-27T09:00:00.000Z","instance_id":"` + testInstanceID + `","host_id":"testhost","kind":"future_big","severity":"info","payload":{"pad":"`
		suffix := `"}}`
		padLen := contractv1.DefaultMaxMessageBytes - len(prefix) - len(suffix)
		exact1MiB := prefix + strings.Repeat("a", padLen) + suffix
		if len(exact1MiB) != contractv1.DefaultMaxMessageBytes {
			t.Fatalf("event len = %d, want %d", len(exact1MiB), contractv1.DefaultMaxMessageBytes)
		}

		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = fmt.Fprintf(w, "id: 1\r\ndata: %s\r\n\r\n", exact1MiB)
			if fl != nil {
				fl.Flush()
			}
			<-r.Context().Done()
		}))

		c, err := client.New(client.Options{Endpoint: ep, Clock: newFakeClock()})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), livewait.Limit())
		defer cancel()
		evs, errs := c.Events(ctx, client.Cursor{})
		select {
		case ev, ok := <-evs:
			if !ok {
				t.Fatalf("evs closed early, err=%v", <-errs)
			}
			if ev.Seq != 1 {
				t.Fatalf("ev.Seq = %d, want 1", ev.Seq)
			}
		case err := <-errs:
			t.Fatalf("unexpected SSE error on exact 1 MiB event: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for 1 MiB SSE event")
		}
	})

	t.Run("SSE rejects multi-line data event exceeding 1 MiB including joined newlines", func(t *testing.T) {
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// Two 512 KiB data lines joined with '\n' total 1 MiB + 1 byte.
			half := strings.Repeat("x", contractv1.DefaultMaxMessageBytes/2)
			_, _ = fmt.Fprintf(w, "data: %s\ndata: %s\n\n", half, half)
		}))
		c, err := client.New(client.Options{Endpoint: ep, Clock: newFakeClock()})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), livewait.Limit())
		defer cancel()
		evs, errs := c.Events(ctx, client.Cursor{})
		for range evs {
			t.Fatal("should not deliver oversized multi-line SSE event")
		}
		if err := <-errs; err == nil {
			t.Fatal("expected error for oversized multi-line SSE event, got nil")
		}
	})

	t.Run("SSE rejects oversized single line", func(t *testing.T) {
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(": "))
			chunk := bytes.Repeat([]byte("z"), 64*1024)
			for range 20 {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
			_, _ = w.Write([]byte("\n\n"))
		}))
		c, err := client.New(client.Options{Endpoint: ep, Clock: newFakeClock()})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), livewait.Limit())
		defer cancel()
		evs, errs := c.Events(ctx, client.Cursor{})
		for range evs {
			t.Fatal("should not deliver event after oversized SSE line")
		}
		if err := <-errs; err == nil {
			t.Fatal("expected error for oversized SSE line, got nil")
		}
	})

	t.Run("SSE reports interrupted stream so consumer can resume cursor", func(t *testing.T) {
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`id: 1` + "\n" +
				`data: {"seq":1,"event_id":"` + testEventID + `","at":"2026-11-27T09:00:00.000Z","instance_id":"` + testInstanceID + `","host_id":"testhost","kind":"writer_stall","severity":"warning","payload":{"stall_ms":2500,"sessions_extended":0}}` + "\n\n" +
				`data: {"seq":2,"truncated":`))
			// Handler returns, closing the stream mid-event.
		}))
		c, err := client.New(client.Options{Endpoint: ep, Clock: newFakeClock()})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), livewait.Limit())
		defer cancel()
		evs, errs := c.Events(ctx, client.Cursor{})
		ev, ok := <-evs
		if !ok || ev.Seq != 1 {
			t.Fatalf("first event = (%+v, %v), want seq 1", ev, ok)
		}
		if _, ok := <-evs; ok {
			t.Fatal("expected evs to close after interrupted stream")
		}
		err = <-errs
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("interrupted SSE error = %v, want io.ErrUnexpectedEOF", err)
		}
	})
}

// TestR4_15_OutboundValidationAndForwardCompatibleInbound verifies review 0008 R4-15:
// invalid outbound structs fail before dialing; additive inbound fields, unknown wait_reason,
// unknown event kinds (with exact int64), and unknown error codes (preserving HTTP status
// retry classification) all work end-to-end through the client.
func TestR4_15_OutboundValidationAndForwardCompatibleInbound(t *testing.T) {
	t.Run("invalid outbound requests fail before sending", func(t *testing.T) {
		var hits atomic.Int32
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		clk := newFakeClock()
		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		a, err := client.NewAdmin(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}

		// Missing tenant_token for client-a.
		if _, err := c.OpenSession(context.Background(), contractv1.SessionOpen{
			Tenant: "client-a", Holder: "client-a", TTLS: 60,
		}); err == nil {
			t.Error("OpenSession sent invalid request without tenant_token")
		}
		// Invalid switch value 0 for cpu_capacity_tokens.
		if _, err := a.SetSwitch(context.Background(), contractv1.SwitchSet{
			Key: contractv1.SwitchKeyCPUCapacityTokens, Value: 0, Actor: "cli", ReasonCode: contractv1.ReasonCodeTest,
		}); err == nil {
			t.Error("SetSwitch sent invalid cpu_capacity_tokens=0")
		}
		// Invalid revoke actor.
		if _, err := a.Revoke(context.Background(), uuid.MustParse(testLeaseID), contractv1.RevokeRequest{
			Actor: "not.an.actor", ReasonCode: contractv1.ReasonCodeTest,
		}); err == nil {
			t.Error("Revoke sent invalid actor")
		}

		if got := hits.Load(); got != 0 {
			t.Fatalf("server received %d invalid outbound requests, want 0", got)
		}
	})

	t.Run("invalid outbound lease-request, release-request, and session-close fail before sending", func(t *testing.T) {
		var mutationHits atomic.Int32
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/sessions" {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(sessionViewJSON("active"))
				return
			}
			if r.URL.Path == "/v1/leases" {
				mutationHits.Add(1)
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(queuedLeaseJSON("cpu_capacity", ""))
				return
			}
			mutationHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		c, err := client.New(client.Options{Endpoint: ep, Clock: newFakeClock()})
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.OpenSession(context.Background(), contractv1.SessionOpen{
			Tenant: "adhoc", Holder: "test", TTLS: 60,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Zero resources violates lease-request.schema.json allOf.
		if _, err := s.Submit(context.Background(), contractv1.LeaseRequest{
			RequestID: "zero", Class: contractv1.ClassWork, CPUTokens: 0, MemMiB: 0, GPU: contractv1.GPUNone,
		}); err == nil {
			t.Error("Submit sent zero-resource lease request")
		}
		if err := s.Close(context.Background(), contractv1.Outcome("bogus")); err == nil {
			t.Error("Close sent invalid outcome")
		}
		if got := mutationHits.Load(); got != 0 {
			t.Fatalf("mutationHits = %d, want 0", got)
		}

		// Valid submit so we can test invalid Release outcome locally too.
		l, err := s.Submit(context.Background(), contractv1.LeaseRequest{
			RequestID: "req-1", Class: contractv1.ClassWork, CPUTokens: 1, GPU: contractv1.GPUNone,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Release(context.Background(), contractv1.Outcome("bogus")); err == nil {
			t.Error("Release sent invalid outcome")
		}
		if got := mutationHits.Load(); got != 1 {
			t.Fatalf("mutationHits = %d, want 1 (only valid submit)", got)
		}
	})

	t.Run("forward-compatible inbound replies, events, and unknown error codes", func(t *testing.T) {
		var err503Hits atomic.Int32
		const bigInt = "9007199254740993"
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/health":
				_, _ = w.Write(healthJSON(`, "x_future": "ok"`))
			case "/v1/leases/" + testLeaseID:
				_, _ = w.Write(queuedLeaseJSON("future_quota", `, "x_extra": 42`))
			case "/v1/events":
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				_, _ = w.Write([]byte(`id: ` + bigInt + "\n" +
					`data: {"seq":` + bigInt + `,"event_id":"` + testEventID + `","at":"2026-11-27T09:00:00.000Z","instance_id":"` + testInstanceID + `","host_id":"testhost","kind":"future_event","severity":"warning","x_new":1,"payload":{"fence":` + bigInt + `}}` + "\n\n"))
				if fl != nil {
					fl.Flush()
				}
				<-r.Context().Done()
			case "/v1/status":
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"code":"future_rate_limit","message":"slow down","x_extra":1}`))
			case "/v1/metrics":
				n := err503Hits.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprintf(w, `{"code":"future_overloaded","message":"attempt %d","retry_after_s":1}`, n)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		clk := newFakeClock()
		stop := make(chan struct{})
		defer close(stop)
		go clk.autoAdvance(stop)

		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}

		hl, err := c.Health(context.Background())
		if err != nil || hl.Status != contractv1.HealthStatusOk {
			t.Fatalf("Health with additive field: %+v, %v", hl, err)
		}

		lv, err := c.Reader(uuid.MustParse(testSessionID), testSecret).Lease(context.Background(), uuid.MustParse(testLeaseID))
		if err != nil {
			t.Fatalf("Lease with unknown wait_reason + additive field: %v", err)
		}
		if lv.Wait == nil || len(lv.Wait.Reasons) == 0 || lv.Wait.Reasons[0].Reason != contractv1.WaitReason("unknown") {
			t.Fatalf("Wait.Reasons = %+v, want unknown", lv.Wait)
		}

		ctx, cancel := context.WithTimeout(context.Background(), livewait.Limit())
		defer cancel()
		evs, errs := c.Events(ctx, client.Cursor{})
		select {
		case ev := <-evs:
			if int64(ev.Seq) != 9007199254740993 || ev.Kind != contractv1.Kind("future_event") {
				t.Fatalf("unexpected future event: %+v", ev)
			}
			if num, ok := ev.Payload["fence"].(json.Number); !ok || string(num) != bigInt {
				t.Fatalf("event payload lost int64 precision: %#v (%T)", ev.Payload["fence"], ev.Payload["fence"])
			}
		case err := <-errs:
			t.Fatalf("Events error on future event: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out reading future event")
		}
		cancel()

		// Unknown 4xx error code: NOT retried, preserves code (not internal) and Retryable()==false.
		_, err = c.Status(context.Background())
		var ce *client.Error
		if !errors.As(err, &ce) {
			t.Fatalf("Status unknown 4xx error = %v (%T), want *client.Error", err, err)
		}
		if ce.Code != contractv1.ErrorCode("future_rate_limit") || ce.StatusCode != http.StatusTooManyRequests || ce.Retryable() {
			t.Fatalf("unknown 4xx *client.Error = %+v, retryable=%v", ce, ce.Retryable())
		}

		// Unknown 5xx error code on GET: retried with backoff, preserves code and Retryable()==true.
		_, err = c.Metrics(context.Background())
		ce = nil
		if !errors.As(err, &ce) {
			t.Fatalf("Metrics unknown 5xx error = %v (%T), want *client.Error", err, err)
		}
		if ce.Code != contractv1.ErrorCode("future_overloaded") || ce.StatusCode != http.StatusServiceUnavailable || !ce.Retryable() {
			t.Fatalf("unknown 5xx *client.Error = %+v, retryable=%v", ce, ce.Retryable())
		}
		if got := err503Hits.Load(); got != 3 {
			t.Fatalf("unknown 5xx GET attempts = %d, want 3", got)
		}
	})
}

// TestR4_16_RecoveryExhaustionPreservesTypedErrorAndBoundsInFlightAttempt verifies review 0008 R4-16:
// recovery exhaustion wraps BOTH ErrUnavailable and *client.Error{Code: daemon_recovering},
// and subsequent attempts are cancelled promptly at the injected-clock recovery deadline.
func TestR4_16_RecoveryExhaustionPreservesTypedErrorAndBoundsInFlightAttempt(t *testing.T) {
	t.Run("exhaustion preserves both ErrUnavailable and daemon_recovering *client.Error", func(t *testing.T) {
		served503 := make(chan struct{}, 32)
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"daemon_recovering","message":"phase A pending","retry_after_s":2}`))
			served503 <- struct{}{}
		}))
		clk := newFakeClock()
		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		t0 := clk.Boot()
		done := make(chan error, 1)
		go func() {
			_, err := c.Health(context.Background())
			done <- err
		}()

		var finalErr error
	loop:
		for {
			select {
			case finalErr = <-done:
				break loop
			case <-served503:
				now := clk.Boot()
				next := min(now+2*time.Second, t0+30*time.Second)
				if next > now {
					clk.WaitTimerDeadline(next)
					clk.Advance(next - now)
				}
			}
		}
		if !errors.Is(finalErr, client.ErrUnavailable) {
			t.Fatalf("err = %v, want errors.Is(ErrUnavailable)", finalErr)
		}
		var ce *client.Error
		if !errors.As(finalErr, &ce) {
			t.Fatalf("err = %v, want errors.As(*client.Error)", finalErr)
		}
		if ce.Code != contractv1.ErrorCodeDaemonRecovering || ce.StatusCode != http.StatusServiceUnavailable || ce.RetryAfterS != 2 {
			t.Fatalf("recovered *client.Error = %+v", ce)
		}
	})

	t.Run("in-flight subsequent attempt is aborted at injected-clock recovery deadline", func(t *testing.T) {
		var attempts atomic.Int32
		secondEntered := make(chan struct{})
		releaseServer := make(chan struct{})
		defer close(releaseServer)

		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":"daemon_recovering","message":"recovering","retry_after_s":10}`))
				return
			}
			close(secondEntered)
			select {
			case <-releaseServer:
			case <-r.Context().Done():
			}
		}))

		clk := newFakeClock()
		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}

		t0 := clk.Boot()
		done := make(chan error, 1)
		go func() {
			_, err := c.Health(context.Background())
			done <- err
		}()

		// Wait specifically for the 10 s retry_after_s backoff timer after attempt 1's 503.
		clk.WaitTimerDeadline(t0 + 10*time.Second)
		clk.Advance(10 * time.Second)
		<-secondEntered

		// Wait for attempt 2's 30 s recovery deadline timer while attempt 2 is hung on the server.
		clk.WaitTimerDeadline(t0 + 30*time.Second)
		clk.Advance(20 * time.Second)

		err = <-done
		if !errors.Is(err, client.ErrUnavailable) {
			t.Fatalf("err = %v, want ErrUnavailable", err)
		}
		var ce *client.Error
		if !errors.As(err, &ce) || ce.Code != contractv1.ErrorCodeDaemonRecovering {
			t.Fatalf("err = %v, want *client.Error with code daemon_recovering", err)
		}
	})

	t.Run("Options.Timeout bounds an attempt on the injected clock", func(t *testing.T) {
		entered := make(chan struct{})
		releaseServer := make(chan struct{})
		defer close(releaseServer)

		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-entered:
			default:
				close(entered)
			}
			select {
			case <-releaseServer:
			case <-r.Context().Done():
			}
		}))

		clk := newFakeClock()
		c, err := client.New(client.Options{
			Endpoint: ep,
			Clock:    clk,
			Timeout:  5 * time.Second,
			Retry:    client.RetryPolicy{ConnectBackoff: []time.Duration{time.Second}},
		})
		if err != nil {
			t.Fatal(err)
		}

		t0 := clk.Boot()
		done := make(chan error, 1)
		go func() {
			_, err := c.OpenSession(context.Background(), contractv1.SessionOpen{
				Tenant: "adhoc", Holder: "test", TTLS: 60,
			})
			done <- err
		}()

		<-entered
		clk.WaitTimerDeadline(t0 + 5*time.Second)
		clk.Advance(5 * time.Second)

		err = <-done
		if !errors.Is(err, client.ErrOutcomeUnknown) {
			t.Fatalf("timed-out post-dial OpenSession = %v, want ErrOutcomeUnknown", err)
		}
	})
}

// TestR4_17_NoOptionsHTTPAlwaysDialsUnix verifies review 0008 R4-17:
// Options.HTTP is removed, Options.Timeout is exposed, non-unix schemes and negative timeouts
// are rejected, and HTTP_PROXY cannot divert requests away from the Unix socket.
func TestR4_17_NoOptionsHTTPAlwaysDialsUnix(t *testing.T) {
	rt := reflect.TypeFor[client.Options]()
	if _, hasHTTP := rt.FieldByName("HTTP"); hasHTTP {
		t.Fatal("client.Options still exposes HTTP field")
	}
	tf, hasTimeout := rt.FieldByName("Timeout")
	if !hasTimeout || tf.Type != reflect.TypeFor[time.Duration]() {
		t.Fatalf("client.Options.Timeout missing or wrong type: %+v", tf)
	}

	if _, err := client.New(client.Options{Endpoint: "http://127.0.0.1:8080"}); err == nil {
		t.Fatal("client.New accepted http:// endpoint")
	}
	if _, err := client.New(client.Options{Endpoint: "unix:///tmp/x.sock", Timeout: -time.Second}); err == nil {
		t.Fatal("client.New accepted negative Timeout")
	}

	// Even with HTTP_PROXY set, requests must go directly to the Unix socket.
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(healthJSON(""))
	}))
	c, err := client.New(client.Options{Endpoint: ep, Clock: newFakeClock(), Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Health(context.Background()); err != nil {
		t.Fatalf("Health over unix socket failed with HTTP_PROXY set: %v", err)
	}
}

func grantedLeaseJSON() []byte {
	return []byte(`{
		"lease_id": "` + testLeaseID + `",
		"seq": 7,
		"host_id": "testhost",
		"session_id": "` + testSessionID + `",
		"tenant": "adhoc",
		"session_holder": "test",
		"class": "work",
		"state": "granted",
		"rev": 2,
		"request": {"request_id": "req-1", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none"},
		"enqueued_at": "2026-11-27T09:00:00.000Z",
		"granted_at": "2026-11-27T09:01:01.000Z",
		"waited_ms": 61000,
		"wait_ms_by_reason": {"cpu_capacity": 61000},
		"grant": {
			"mode": "slots",
			"slice": null,
			"cpu_weight": null,
			"mem_high_mib": null,
			"mem_max_mib": null,
			"threads": 1,
			"env": {
				"HOSTRES_LEASE": "` + testLeaseID + `",
				"HOSTRES_CPU": "1",
				"HOSTRES_MEM_MIB": "0",
				"HOSTRES_GPU": "none",
				"HOSTRES_ENDPOINT": "unix:///run/hostres/hostres.sock",
				"OMP_NUM_THREADS": "1",
				"OPENBLAS_NUM_THREADS": "1",
				"MKL_NUM_THREADS": "1",
				"NUMEXPR_MAX_THREADS": "1"
			}
		}
	}`)
}

// TestR5_1_HealthyLongPollNotAbortedByRecoveryDeadline verifies review 0009 R5-1:
// one 503 daemon_recovering followed by a healthy 60 s long-poll in Lease.Wait succeeds
// and is not cancelled at the 30 s recovery deadline; continuous 503s still exhaust at 30 s.
func TestR5_1_HealthyLongPollNotAbortedByRecoveryDeadline(t *testing.T) {
	t.Run("one 503 then 60s healthy long-poll succeeds", func(t *testing.T) {
		var pollHits atomic.Int32
		secondEntered := make(chan struct{})
		releaseGrant := make(chan struct{})

		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/sessions":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(sessionViewJSON("active"))
			case "/v1/leases":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(queuedLeaseJSON("cpu_capacity", ""))
			case "/v1/leases/" + testLeaseID:
				n := pollHits.Add(1)
				if n == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"code":"daemon_recovering","message":"phase A","retry_after_s":1}`))
					return
				}
				close(secondEntered)
				select {
				case <-releaseGrant:
					_, _ = w.Write(grantedLeaseJSON())
				case <-r.Context().Done():
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))

		clk := newFakeClock()
		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.OpenSession(context.Background(), contractv1.SessionOpen{
			Tenant: "adhoc", Holder: "test", TTLS: 60,
		})
		if err != nil {
			t.Fatal(err)
		}
		l, err := s.Submit(context.Background(), contractv1.LeaseRequest{
			RequestID: "req-1", Class: contractv1.ClassWork, CPUTokens: 1, GPU: contractv1.GPUNone,
		})
		if err != nil {
			t.Fatal(err)
		}

		t0 := clk.Boot()
		waitErr := make(chan error, 1)
		go func() { waitErr <- l.Wait(context.Background()) }()

		// Wait specifically for the 1 s retry_after_s backoff timer (distinct from attempt 1's 65 s deadline).
		clk.WaitTimerDeadline(t0 + time.Second)
		clk.Advance(time.Second)

		select {
		case <-secondEntered:
		case err := <-waitErr:
			t.Fatalf("Wait exited before second attempt: %v", err)
		}

		// Advance 60 s (well past the 30 s recovery budget): the healthy long-poll MUST stay alive.
		clk.Advance(35 * time.Second)
		select {
		case err := <-waitErr:
			t.Fatalf("healthy long-poll aborted at t+36s by recovery deadline: %v", err)
		default:
		}
		clk.Advance(25 * time.Second)
		select {
		case err := <-waitErr:
			t.Fatalf("healthy long-poll aborted at t+61s before 60s wait_s elapsed: %v", err)
		default:
		}

		// Daemon grants the lease after 60 s: Lease.Wait must succeed.
		close(releaseGrant)
		if err := <-waitErr; err != nil {
			t.Fatalf("Lease.Wait after recovery + 60s long-poll failed: %v", err)
		}
		if l.View().State != contractv1.LeaseStateGranted {
			t.Fatalf("lease state = %s, want granted", l.View().State)
		}
		if got := pollHits.Load(); got != 2 {
			t.Fatalf("long-poll hits = %d, want 2 (one 503 + one 60s healthy poll)", got)
		}
	})

	t.Run("continuous 503 on long-poll still exhausts at 30s", func(t *testing.T) {
		served503 := make(chan struct{}, 16)
		ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/sessions":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(sessionViewJSON("active"))
			case "/v1/leases":
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(queuedLeaseJSON("cpu_capacity", ""))
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":"daemon_recovering","message":"still recovering","retry_after_s":5}`))
				served503 <- struct{}{}
			}
		}))

		clk := newFakeClock()
		c, err := client.New(client.Options{Endpoint: ep, Clock: clk})
		if err != nil {
			t.Fatal(err)
		}
		s, err := c.OpenSession(context.Background(), contractv1.SessionOpen{
			Tenant: "adhoc", Holder: "test", TTLS: 60,
		})
		if err != nil {
			t.Fatal(err)
		}
		l, err := s.Submit(context.Background(), contractv1.LeaseRequest{
			RequestID: "req-1", Class: contractv1.ClassWork, CPUTokens: 1, GPU: contractv1.GPUNone,
		})
		if err != nil {
			t.Fatal(err)
		}

		t0 := clk.Boot()
		waitErr := make(chan error, 1)
		go func() { waitErr <- l.Wait(context.Background()) }()

	loop:
		for {
			select {
			case err = <-waitErr:
				break loop
			case <-served503:
				now := clk.Boot()
				next := min(now+5*time.Second, t0+30*time.Second)
				if next > now {
					clk.WaitTimerDeadline(next)
					clk.Advance(next - now)
				}
			}
		}
		if !errors.Is(err, client.ErrUnavailable) {
			t.Fatalf("Wait under continuous 503 = %v, want ErrUnavailable", err)
		}
		var ce *client.Error
		if !errors.As(err, &ce) || ce.Code != contractv1.ErrorCodeDaemonRecovering {
			t.Fatalf("Wait error = %v, want *client.Error daemon_recovering", err)
		}
	})
}

// TestR5_UncappedRetryAfterCappedAt30s verifies that server-supplied retry_after_s > 30
// on unknown 5xx responses is capped at 30 s.
func TestR5_UncappedRetryAfterCappedAt30s(t *testing.T) {
	var hits atomic.Int32
	secondHit := make(chan struct{})
	ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":"future_overloaded","message":"back off","retry_after_s":3600}`))
			return
		}
		close(secondHit)
		_, _ = w.Write(healthJSON(""))
	}))

	clk := newFakeClock()
	c, err := client.New(client.Options{Endpoint: ep, Clock: clk, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}

	t0 := clk.Boot()
	done := make(chan error, 1)
	go func() {
		_, err := c.Health(context.Background())
		done <- err
	}()

	// Wait for the exact capped 30 s timer (proves retry_after_s=3600 was capped to 30 s).
	clk.WaitTimerDeadline(t0 + 30*time.Second)
	// At 29 s, the capped 30 s wait must still be pending.
	clk.Advance(29 * time.Second)
	select {
	case <-secondHit:
		t.Fatal("retried before 30 s cap")
	default:
	}

	// At 30 s (not 3600 s!), the retry must fire and succeed.
	clk.Advance(time.Second)
	if err := <-done; err != nil {
		t.Fatalf("Health retry after capped 30s retry_after_s failed: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("hits = %d, want 2", got)
	}
}

// TestR6_19_DefaultTimeoutAndConfirmSilentSocket verifies that:
// 1) a client with Options.Timeout == 0 applies a default per-call timeout on the injected boot clock;
// 2) Confirm on an accepted socket that sends no headers fails with ErrUnavailable at its boot-clock deadline.
// silentSocket listens on a fresh unix socket that accepts and never answers. Each subtest owns one so a
// stale accept token from an earlier dial cannot release a later wait.
func silentSocket(t *testing.T) (string, <-chan struct{}) {
	t.Helper()
	sock := shortSockPath(t, "silent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan struct{}, 16)
	var connsMu sync.Mutex
	var conns []net.Conn
	t.Cleanup(func() {
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, c)
			connsMu.Unlock()
			select {
			case accepted <- struct{}{}:
			default:
			}
		}
	}()
	return sock, accepted
}

func TestR6_19_DefaultTimeoutAndConfirmSilentSocket(t *testing.T) {
	t.Run("Confirm hits 30s recovery deadline on silent accepted socket", func(t *testing.T) {
		sock, accepted := silentSocket(t)
		clk := newFakeClock()
		c, err := client.New(client.Options{
			Endpoint: "unix://" + sock,
			Clock:    clk,
			Timeout:  10 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := c.Confirm(context.Background(), uuid.MustParse(testLeaseID))
			done <- err
		}()
		select {
		case <-accepted:
		case <-livewait.After():
			t.Fatal("timed out waiting for confirm dial")
		}

		t0 := clk.Boot()
		timeout := livewait.After()
		for {
			// Drain timers armed before this loop started: their wake-up signal is already consumed.
			for clk.advanceToEarliest() {
			}
			select {
			case err := <-done:
				if !errors.Is(err, client.ErrUnavailable) {
					t.Fatalf("Confirm on silent socket = %v, want ErrUnavailable", err)
				}
				if elapsed := clk.Boot() - t0; elapsed != 30*time.Second {
					t.Fatalf("Confirm elapsed = %v, want 30s", elapsed)
				}
				return
			case <-timeout:
				t.Fatal("Confirm hung on silent accepted socket")
			case <-clk.timerSig:
			}
		}
	})

	t.Run("default per-call timeout bounds silent Health when Options.Timeout is zero", func(t *testing.T) {
		sock, accepted := silentSocket(t)
		clk := newFakeClock()
		c, err := client.New(client.Options{
			Endpoint: "unix://" + sock,
			Clock:    clk,
		})
		if err != nil {
			t.Fatal(err)
		}
		t0 := clk.Boot()
		done := make(chan error, 1)
		go func() {
			_, err := c.Health(context.Background())
			done <- err
		}()
		select {
		case <-accepted:
		case <-livewait.After():
			t.Fatal("timed out waiting for health dial")
		}
		clk.WaitTimerDeadline(t0 + 30*time.Second)
		timeout := livewait.After()
		for {
			// Drain timers armed before this loop started: their wake-up signal is already consumed.
			for clk.advanceToEarliest() {
			}
			select {
			case err := <-done:
				if !errors.Is(err, client.ErrUnavailable) {
					t.Fatalf("Health on silent socket = %v, want ErrUnavailable", err)
				}
				return
			case <-timeout:
				t.Fatal("Health hung with zero Options.Timeout")
			case <-clk.timerSig:
			}
		}
	})
}
