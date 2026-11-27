package daemon

import (
	"context"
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
	mu   sync.Mutex
	wall time.Time
	boot time.Duration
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
}

func (c *testClock) TimerAt(deadline time.Duration) clock.Timer {
	ch := make(chan struct{})
	if deadline <= c.Boot() {
		close(ch)
	}
	return nopTimer{ch: ch}
}

type nopTimer struct{ ch chan struct{} }

func (t nopTimer) C() <-chan struct{} { return t.ch }
func (nopTimer) Stop()                {}

func TestSafePassAndWriterPanicGuard(t *testing.T) {
	// Direct R3-7 invariant panic recovery in safePass.
	snap := policy.Snapshot{
		Mode:        enum.ModeSlots,
		CPUCapacity: 4,
		Queued: []policy.Queued{{
			ID:        "0193a6f2-0000-7000-8000-000000000001",
			Seq:       1,
			Need:      policy.Need{Class: enum.ClassWork, Tenant: enum.TenantFaro, CPU: 2},
			MarkMs:    0,
			Published: nil,
		}},
	}
	if _, err := safePass(snap, 5000); err == nil {
		t.Fatal("expected safePass to recover R3-7 panic")
	}

	// End-to-end writer panic recovery: corrupt a queued row's MarkMs with empty Published,
	// trigger a pass via the writer, verify the writer recovers, rolls back, sets health failing,
	// and keeps answering read endpoints.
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

	clk := &testClock{
		wall: time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC),
		boot: time.Hour,
	}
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

	// Insert a session + queued lease with MarkMs in the past and no published reasons to trigger R3-7 inside policy.Pass.
	sid := newUUIDv7(clk.Wall().UnixMilli())
	lid := newUUIDv7(clk.Wall().UnixMilli())
	_, secHash, err := newSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Write(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		nowW := clk.Wall().UnixMilli()
		if err := q.InsertSession(ctx, store.InsertSessionParams{
			ID:                sid,
			SecretSha256:      secHash,
			Tenant:            string(enum.TenantAdhoc),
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
			lid, sid, secHash, nowW, clk.Boot().Milliseconds()-5000)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Trigger a write command that runs policy.Pass -> must recover R3-7 panic without crashing.
	res := d.sendWriter(ctx, writerReq{
		kind: cmdSetSwitch,
		mem:  memSnapshot{totalMiB: 46080, availMiB: 40000},
		switchSet: contractv1.SwitchSet{
			Key:        contractv1.SwitchKeyPauseWork,
			Value:      1,
			Actor:      contractv1.ActorCli,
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

	// Health is failing, and HTTP reads still work.
	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", filepath.Join(cfg.SocketDir, "hostres.sock"))
		},
	}}
	for _, path := range []string{"/v1/health", "/v1/status", "/v1/metrics"} {
		resp, err := hc.Get("http://hostres" + path)
		if err != nil {
			t.Fatalf("GET %s after panic: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d after panic, want 200", path, resp.StatusCode)
		}
	}
	hl := d.buildHealth()
	if hl.Status != contractv1.HealthStatusFailing {
		t.Fatalf("health status = %q, want failing", hl.Status)
	}
}
