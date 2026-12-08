//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

type testClock struct {
	mu       sync.Mutex
	wall     time.Time
	boot     time.Duration
	timers   map[*testTimer]struct{}
	timerSig chan struct{}
	held     bool
}

type testTimer struct {
	c        *testClock
	deadline time.Duration
	ch       chan struct{}
	done     bool
}

func (ft *testTimer) C() <-chan struct{} { return ft.ch }

func (ft *testTimer) Stop() {
	ft.c.mu.Lock()
	defer ft.c.mu.Unlock()
	if !ft.done {
		ft.done = true
		delete(ft.c.timers, ft)
	}
}

func newTestClock() *testClock {
	return &testClock{
		wall:     time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC),
		boot:     time.Hour,
		timers:   make(map[*testTimer]struct{}),
		timerSig: make(chan struct{}, 1),
	}
}

func (c *testClock) notifyTimerLocked() {
	select {
	case c.timerSig <- struct{}{}:
	default:
	}
}

// waitTimerBeyondNow blocks until an active timer is armed past the current boot time, which for the
// writer's single wake timer means it has handled its last wake-up and re-armed.
func (c *testClock) waitTimerBeyondNow() {
	for {
		c.mu.Lock()
		for ft := range c.timers {
			if !ft.done && ft.deadline > c.boot {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		<-c.timerSig
	}
}

// WaitTimerDeadline blocks until an active timer with the exact deadline want is armed on c.
func (c *testClock) WaitTimerDeadline(want time.Duration) {
	for {
		c.mu.Lock()
		for ft := range c.timers {
			if !ft.done && ft.deadline == want {
				c.mu.Unlock()
				return
			}
		}
		c.mu.Unlock()
		<-c.timerSig
	}
}

func (c *testClock) Wall() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *testClock) Boot() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
	c.boot += d
	c.fireDueLocked()
}

func (c *testClock) fireDueLocked() {
	if c.held {
		return
	}
	for ft := range c.timers {
		if ft.deadline <= c.boot {
			ft.done = true
			close(ft.ch)
			delete(c.timers, ft)
		}
	}
}

// HoldTimers suppresses timer firing (Advance and newly armed due TimerAt calls) until
// ReleaseTimers, so a test can advance the boot clock without racing a writer wake-up.
func (c *testClock) HoldTimers() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = true
}

// ReleaseTimers resumes firing and signals any timer already due.
func (c *testClock) ReleaseTimers() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = false
	c.fireDueLocked()
}

func (c *testClock) StepWall(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
}

func (c *testClock) Reboot(downtime time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(downtime)
	c.boot = 7 * time.Second
	for ft := range c.timers {
		ft.done = true
		delete(c.timers, ft)
	}
}

func (c *testClock) TimerAt(deadline time.Duration) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	ft := &testTimer{c: c, deadline: deadline, ch: make(chan struct{})}
	if !c.held && deadline <= c.boot {
		ft.done = true
		close(ft.ch)
		return ft
	}
	c.timers[ft] = struct{}{}
	c.notifyTimerLocked()
	return ft
}

func TestSafePassAndWriterPanicGuard(t *testing.T) {
	// Direct R3-7 invariant panic recovery in safePass.
	snap := policy.Snapshot{
		Mode:        enum.ModeSlots,
		CPUCapacity: 4,
		Queued: []policy.Queued{{
			ID:        "0193a6f2-0000-7000-8000-000000000001",
			Seq:       1,
			Need:      policy.Need{Class: enum.ClassWork, Tenant: "client-a", CPU: 2},
			MarkMs:    0,
			Published: nil,
		}},
	}
	if _, err := safePass(snap, 5000); err == nil {
		t.Fatal("expected safePass to recover R3-7 panic")
	}

	// End-to-end writer panic recovery (R4-7): corrupt a queued row's MarkMs with empty Published,
	// trigger a pass via the writer, verify the writer recovers, rolls back, sets health failing,
	// serves schema-valid health/metrics/unaffected-lease responses, and answers 503 internal/failing
	// (never a schema-invalid 200) for views that cannot be computed.
	dir, err := os.MkdirTemp("", "hrp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hostres.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	clk := newTestClock()
	proc := fstest.MapFS{
		"sys/kernel/random/boot_id": {Data: []byte("6a1c2f60-2b1e-4c5f-9a3d-1f2e3d4c5b6a\n")},
		"meminfo":                   {Data: []byte("MemTotal: 47185920 kB\nMemAvailable: 40960000 kB\n")},
	}
	dev := fstest.MapFS{}

	cfg := DefaultConfig()
	cfg.Mode = contractv1.ModeSlots
	cfg.HostID = "testhost"
	cfg.StateDir = t.TempDir()
	cfg.SocketDir = filepath.Join(dir, "s")

	d, err := New(cfg, Options{Store: st, Clock: clk, ProcFS: proc, DevFS: dev})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := d.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(ctx) })

	// Create one healthy granted lease first so we can verify unaffected reads still succeed after panic.
	sessRes := d.sendWriter(ctx, writerReq{
		kind:        cmdOpenSession,
		sessionOpen: contractv1.SessionOpen{Tenant: "adhoc", Holder: "healthy", TTLS: 60},
		peerPID:     os.Getpid(),
	})
	if sessRes.apiErr != nil {
		t.Fatalf("open session: %v", sessRes.apiErr)
	}
	sv := sessRes.body.(contractv1.SessionView)
	healthySecret := string(*sv.Secret)
	grantRes := d.sendWriter(ctx, writerReq{
		kind:   cmdSubmitLease,
		secret: healthySecret,
		leaseRequest: contractv1.LeaseRequest{
			RequestID: "ok-1",
			Class:     enum.ClassWork,
			CPUTokens: 1,
			MemMiB:    0,
			GPU:       contractv1.GPUNone,
		},
	})
	if grantRes.apiErr != nil {
		t.Fatalf("submit healthy lease: %v", grantRes.apiErr)
	}
	healthyLeaseID := string(grantRes.body.(contractv1.LeaseView).LeaseID)

	// Insert a corrupt queued lease with MarkMs in the past and no published reasons to trigger R3-7 inside policy.Pass.
	sid := newUUIDv7(clk.Wall().UnixMilli())
	corruptLeaseID := newUUIDv7(clk.Wall().UnixMilli())
	corruptSecret, secHash, err := newSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Write(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		nowW := clk.Wall().UnixMilli()
		if err := q.InsertSession(ctx, store.InsertSessionParams{
			ID:                sid,
			SecretSha256:      secHash,
			Tenant:            "adhoc",
			Holder:            "panic-test",
			TtlS:              60,
			OpenedEpoch:       d.currentEpoch(),
			OpenedAtMs:        nowW,
			LastHeartbeatAtMs: nowW,
			ExpiresAtMs:       nowW + 60_000,
		}); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO leases (id, session_id, tenant, request_id, request_sha256, class,
			                    cpu_tokens, mem_mib, gpu, state, enqueued_at_ms, wait_mark_boot_ms)
			VALUES (?, ?, 'adhoc', 'corrupt', ?, 'work', 1, 0, 'none', 'queued', ?, ?)`,
			corruptLeaseID, sid, secHash, nowW, clk.Boot().Milliseconds()-5000)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Trigger a write command that runs policy.Pass -> must recover R3-7 panic without crashing.
	res := d.sendWriter(ctx, writerReq{
		kind: cmdSetSwitch,
		switchSet: contractv1.SwitchSet{
			Key:        contractv1.SwitchKeyPauseWork,
			Value:      1,
			Actor:      "cli",
			ReasonCode: contractv1.ReasonCodeTest,
		},
	})
	if res.apiErr == nil || res.apiErr.code != contractv1.ErrorCodeInternal {
		t.Fatalf("expected 500 internal from policy panic, got %+v", res)
	}

	// Switch write was rolled back.
	var swCount int
	if err := st.Read(ctx, func(tx store.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT count(*) FROM switches").Scan(&swCount)
	}); err != nil {
		t.Fatal(err)
	}
	if swCount != 0 {
		t.Fatalf("switches count = %d after panic rollback, want 0", swCount)
	}

	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", filepath.Join(cfg.SocketDir, "hostres.sock"))
		},
	}}

	getAndValidate := func(path, secret string, wantStatus int, schema string) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://hostres"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if secret != "" {
			req.Header.Set("Authorization", "Bearer "+secret)
		}
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if resp.StatusCode != wantStatus {
			t.Fatalf("GET %s status = %d, want %d; body = %s", path, resp.StatusCode, wantStatus, raw)
		}
		if _, err := contractv1.Decode(schema, raw); err != nil {
			t.Fatalf("GET %s body does not validate against %s: %v\n%s", path, schema, err, raw)
		}
		return raw
	}

	// Health returns schema-valid 200 with status=failing.
	healthRaw := getAndValidate("/v1/health", "", http.StatusOK, "health.schema.json")
	var hl contractv1.Health
	if err := json.Unmarshal(healthRaw, &hl); err != nil {
		t.Fatal(err)
	}
	if hl.Status != contractv1.HealthStatusFailing {
		t.Fatalf("health status = %q, want failing", hl.Status)
	}

	// Metrics and unaffected granted lease read still return schema-valid 200.
	getAndValidate("/v1/metrics", "", http.StatusOK, "metrics.schema.json")
	getAndValidate("/v1/leases/"+healthyLeaseID, healthySecret, http.StatusOK, "lease.schema.json")

	// Status and the corrupt queued lease cannot compute a valid WaitStatus -> 503 with error.schema.json (code=internal), never schema-invalid 200 (R4-7).
	for _, tc := range []struct {
		path   string
		secret string
	}{
		{"/v1/status", ""},
		{"/v1/leases/" + corruptLeaseID, corruptSecret},
	} {
		errRaw := getAndValidate(tc.path, tc.secret, http.StatusServiceUnavailable, "error.schema.json")
		var er contractv1.ErrorReply
		if err := json.Unmarshal(errRaw, &er); err != nil {
			t.Fatal(err)
		}
		if er.Code != contractv1.ErrorCodeInternal {
			t.Fatalf("GET %s error code = %q, want internal", tc.path, er.Code)
		}
	}
}
