//go:build linux

package daemon

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

const (
	regBootID1 = "6a1c2f60-2b1e-4c5f-9a3d-1f2e3d4c5b6a"
	regBootID2 = "9b8c7d6e-5f4a-4b3c-8d2e-1f0a9b8c7d6e"
)

type regHarness struct {
	t        *testing.T
	clk      *testClock
	cfg      Config
	stateDir string
	sockDir  string
	dbPath   string
	bootID   string
	hasGPU   bool
	st       *store.Store
	d        *Daemon
	cli, adm *http.Client
	procWrap func(fs.FS) fs.FS
	mutateD  func(*Daemon)
}

func newRegHarness(t *testing.T, mut ...func(*regHarness)) *regHarness {
	t.Helper()
	sockParent, err := os.MkdirTemp("", "hrr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockParent) })

	h := &regHarness{
		t:        t,
		clk:      newTestClock(),
		stateDir: t.TempDir(),
		sockDir:  filepath.Join(sockParent, "s"),
		bootID:   regBootID1,
		hasGPU:   true,
	}
	h.dbPath = filepath.Join(h.stateDir, "hostres.db")
	tokDir := filepath.Join(h.stateDir, "tokens")
	if err := os.MkdirAll(tokDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for tenant, tok := range map[string]string{
		"faro":         strings.Repeat("fa", 16),
		"video-studio": strings.Repeat("5d", 16),
		"variants":     strings.Repeat("7a", 16),
	} {
		if err := os.WriteFile(filepath.Join(tokDir, tenant), []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	h.cfg = DefaultConfig()
	h.cfg.Mode = contractv1.ModeSlots
	h.cfg.HostID = "reghost"
	h.cfg.StateDir = h.stateDir
	h.cfg.SocketDir = h.sockDir
	for _, fn := range mut {
		fn(h)
	}

	h.cli = regUnixClient(filepath.Join(h.sockDir, "hostres.sock"))
	h.adm = regUnixClient(filepath.Join(h.sockDir, "admin.sock"))
	t.Cleanup(h.stop)
	return h
}

func regUnixClient(sockPath string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
		DisableKeepAlives: true,
	}}
}

func (h *regHarness) baseProcFS() fs.FS {
	var base fs.FS = fstest.MapFS{
		"sys/kernel/random/boot_id": {Data: []byte(h.bootID + "\n")},
		"meminfo":                   {Data: []byte("MemTotal:       47185920 kB\nMemAvailable:   40960000 kB\n")},
	}
	if h.procWrap != nil {
		return h.procWrap(base)
	}
	return base
}

func (h *regHarness) baseDevFS() fs.FS {
	if !h.hasGPU {
		return fstest.MapFS{}
	}
	return fstest.MapFS{
		"dri/renderD128": {Mode: fs.ModeDevice | fs.ModeCharDevice},
	}
}

func (h *regHarness) start() {
	h.t.Helper()
	if h.st == nil {
		st, err := store.Open(context.Background(), h.dbPath)
		if err != nil {
			h.t.Fatalf("store.Open: %v", err)
		}
		h.st = st
	}
	d, err := New(h.cfg, Options{
		Store:  h.st,
		Clock:  h.clk,
		ProcFS: h.baseProcFS(),
		DevFS:  h.baseDevFS(),
	})
	if err != nil {
		h.t.Fatalf("daemon.New: %v", err)
	}
	if h.mutateD != nil {
		h.mutateD(d)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := d.Start(ctx); err != nil {
		h.t.Fatalf("daemon.Start: %v", err)
	}
	h.d = d
}

func (h *regHarness) stop() {
	if h.d != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = h.d.Stop(ctx)
		cancel()
		h.d = nil
	}
	if h.st != nil {
		_ = h.st.Close()
		h.st = nil
	}
}

func (h *regHarness) restart(downtime time.Duration) {
	h.t.Helper()
	h.stop()
	h.clk.Advance(downtime)
	h.start()
}

func (h *regHarness) reboot(downtime time.Duration) {
	h.t.Helper()
	h.stop()
	h.clk.Reboot(downtime)
	h.bootID = regBootID2
	h.start()
}

func (h *regHarness) doRaw(isAdmin bool, method, path, secret string, body []byte, contractVerHeader string) (int, []byte) {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://hostres"+path, rd)
	if err != nil {
		h.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if contractVerHeader != "" {
		req.Header.Set(contractHdr, contractVerHeader)
	} else {
		req.Header.Set(contractHdr, contractVal)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	cl := h.cli
	if isAdmin {
		cl = h.adm
	}
	resp, err := cl.Do(req)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatalf("read %s %s: %v", method, path, err)
	}
	return resp.StatusCode, raw
}

func (h *regHarness) openSession(tenant string, ttlS int) (string, string) {
	h.t.Helper()
	m := map[string]any{"tenant": tenant, "holder": "reg-" + tenant, "ttl_s": ttlS}
	if tenant != "adhoc" {
		tokBytes, err := os.ReadFile(filepath.Join(h.stateDir, "tokens", tenant))
		if err != nil {
			h.t.Fatal(err)
		}
		m["tenant_token"] = strings.TrimSpace(string(tokBytes))
	}
	b, _ := json.Marshal(m)
	st, raw := h.doRaw(false, http.MethodPost, "/v1/sessions", "", b, "")
	if st != http.StatusCreated {
		h.t.Fatalf("openSession %s: HTTP %d %s", tenant, st, raw)
	}
	v, err := contractv1.Decode("session.schema.json", raw)
	if err != nil {
		h.t.Fatalf("decode session: %v", err)
	}
	sv := v.(*contractv1.SessionView)
	return string(sv.SessionID), string(*sv.Secret)
}

func (h *regHarness) submitLease(secret string, req map[string]any) (int, []byte) {
	h.t.Helper()
	b, _ := json.Marshal(req)
	return h.doRaw(false, http.MethodPost, "/v1/leases", secret, b, "")
}

func (h *regHarness) getLease(secret, id string) (contractv1.LeaseView, []byte) {
	h.t.Helper()
	st, raw := h.doRaw(false, http.MethodGet, "/v1/leases/"+id, secret, nil, "")
	if st != http.StatusOK {
		h.t.Fatalf("GET lease %s: HTTP %d %s", id, st, raw)
	}
	v, err := contractv1.Decode("lease.schema.json", raw)
	if err != nil {
		h.t.Fatalf("decode lease: %v\n%s", err, raw)
	}
	return *v.(*contractv1.LeaseView), raw
}

func (h *regHarness) getStatus() contractv1.Status {
	h.t.Helper()
	st, raw := h.doRaw(false, http.MethodGet, "/v1/status", "", nil, "")
	if st != http.StatusOK {
		h.t.Fatalf("GET status: HTTP %d %s", st, raw)
	}
	v, err := contractv1.Decode("status.schema.json", raw)
	if err != nil {
		h.t.Fatalf("decode status: %v\n%s", err, raw)
	}
	return *v.(*contractv1.Status)
}

func (h *regHarness) getHealth() contractv1.Health {
	h.t.Helper()
	st, raw := h.doRaw(false, http.MethodGet, "/v1/health", "", nil, "")
	if st != http.StatusOK {
		h.t.Fatalf("GET health: HTTP %d %s", st, raw)
	}
	v, err := contractv1.Decode("health.schema.json", raw)
	if err != nil {
		h.t.Fatalf("decode health: %v\n%s", err, raw)
	}
	return *v.(*contractv1.Health)
}

// R4-1: GPU lock delay persists across a same-boot restart and is treated as elapsed on a new boot.
func TestR4_1_GPULockDelaySurvivesSameBootRestartAndClearsOnReboot(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	_, secF := h.openSession("faro", 60)
	_, secG := h.openSession("video-studio", 600)

	st, rawL := h.submitLease(secF, map[string]any{
		"request_id": "gpu-L", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "exclusive",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit L: %d %s", st, rawL)
	}
	lv, _ := contractv1.Decode("lease.schema.json", rawL)
	leaseL := string(lv.(*contractv1.LeaseView).LeaseID)

	st, rawN := h.submitLease(secG, map[string]any{
		"request_id": "gpu-N", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "exclusive",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit N: %d %s", st, rawN)
	}
	nv, _ := contractv1.Decode("lease.schema.json", rawN)
	leaseN := string(nv.(*contractv1.LeaseView).LeaseID)

	// Expire F (and L) -> installs 15 s GPU lock delay.
	h.clk.Advance(61 * time.Second)
	lAfter, _ := h.getLease(secF, leaseL)
	if lAfter.State != contractv1.LeaseStateExpired {
		t.Fatalf("L state = %s, want expired", lAfter.State)
	}
	nBefore, _ := h.getLease(secG, leaseN)
	if nBefore.State != contractv1.LeaseStateQueued || nBefore.Wait == nil || nBefore.Wait.Reasons[0].Reason != contractv1.WaitReasonGPULockDelay {
		t.Fatalf("N before restart = %+v, want queued with gpu_lock_delay", nBefore)
	}

	// Restart 1 s after expiry on the same boot: N must NOT be granted before 15 s!
	h.restart(1 * time.Second)
	nAt1s, _ := h.getLease(secG, leaseN)
	if nAt1s.State != contractv1.LeaseStateQueued {
		t.Fatalf("N granted 1 s after expiry across same-boot restart! state = %s", nAt1s.State)
	}
	if nAt1s.Wait == nil || len(nAt1s.Wait.Reasons) == 0 || nAt1s.Wait.Reasons[0].Reason != contractv1.WaitReasonGPULockDelay {
		t.Fatalf("N wait after restart = %+v, want gpu_lock_delay", nAt1s.Wait)
	}
	status := h.getStatus()
	if status.Capacity.GPU.LockDelayUntil == nil {
		t.Fatal("status.capacity.gpu.lock_delay_until is nil after same-boot restart")
	}

	// Advance 13 s (14 s elapsed since expiry): still queued!
	h.clk.Advance(13 * time.Second)
	nAt14s, _ := h.getLease(secG, leaseN)
	if nAt14s.State != contractv1.LeaseStateQueued {
		t.Fatalf("N granted at 14 s (< 15 s delay): %s", nAt14s.State)
	}

	// Advance 1 s (15 s elapsed since expiry): now granted!
	h.clk.Advance(1 * time.Second)
	nAt15s, _ := h.getLease(secG, leaseN)
	if nAt15s.State != contractv1.LeaseStateGranted {
		t.Fatalf("N state at 15 s = %s, want granted", nAt15s.State)
	}

	// Now expire G (holding GPU N) and REBOOT 1 s later: new boot treats lock delay as elapsed.
	h.clk.Advance(601 * time.Second)
	nExp, _ := h.getLease(secG, leaseN)
	if nExp.State != contractv1.LeaseStateExpired {
		t.Fatalf("N state = %s, want expired", nExp.State)
	}
	h.reboot(1 * time.Second)
	statusReboot := h.getStatus()
	if statusReboot.Capacity.GPU.LockDelayUntil != nil {
		t.Fatalf("lock_delay_until = %v after reboot, want nil", statusReboot.Capacity.GPU.LockDelayUntil)
	}
	_, secH := h.openSession("faro", 60)
	st, rawFresh := h.submitLease(secH, map[string]any{
		"request_id": "gpu-after-reboot", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "exclusive",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit after reboot: %d %s", st, rawFresh)
	}
	fv, _ := contractv1.Decode("lease.schema.json", rawFresh)
	if fv.(*contractv1.LeaseView).State != contractv1.LeaseStateGranted {
		t.Fatalf("fresh GPU lease after reboot = %s, want granted", fv.(*contractv1.LeaseView).State)
	}
}

// R4-2: a backward wall-clock step followed by a same-boot restart preserves exact boot-clock usage.wall_ms.
func TestR4_2_WallStepBeforeSameBootRestartPreservesUsageWallMs(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	_, sec := h.openSession("faro", 600)
	st, raw := h.submitLease(sec, map[string]any{
		"request_id": "hold-60", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit: %d %s", st, raw)
	}
	lv, _ := contractv1.Decode("lease.schema.json", raw)
	lid := string(lv.(*contractv1.LeaseView).LeaseID)

	// Hold for 60 s, step wall clock backward 1 hour, restart on same boot, hold 5 s more, then release.
	h.clk.Advance(60 * time.Second)
	h.clk.StepWall(-time.Hour)
	h.restart(5 * time.Second)

	relBody, _ := json.Marshal(map[string]any{"outcome": "success"})
	st, relRaw := h.doRaw(false, http.MethodPost, "/v1/leases/"+lid+"/release", sec, relBody, "")
	if st != http.StatusOK {
		t.Fatalf("release: %d %s", st, relRaw)
	}
	var rc struct {
		Usage *contractv1.UsageSummary `json:"usage"`
	}
	if err := json.Unmarshal(relRaw, &rc); err != nil {
		t.Fatalf("unmarshal receipt: %v", err)
	}
	if _, err := contractv1.Decode("release-receipt.schema.json", relRaw); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	if rc.Usage == nil || rc.Usage.WallMs != 65_000 {
		t.Fatalf("usage.wall_ms = %+v, want 65000 (60 s before restart + 5 s downtime)", rc.Usage)
	}
}

// R4-3: terminal timed_out view at the same rev is byte-for-byte identical before and after a restart.
func TestR4_3_TimedOutTerminalViewIdenticalAcrossRestart(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	_, secH := h.openSession("video-studio", 600)
	_, secQ := h.openSession("faro", 600)

	// Fill CPU capacity with H.
	st, _ := h.submitLease(secH, map[string]any{
		"request_id": "fill", "class": "work", "cpu_tokens": 12, "mem_mib": 0, "gpu": "none",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit fill: %d", st)
	}

	// Enqueue Q with wait_timeout_s = 10 behind unchanged holder H.
	st, rawQ := h.submitLease(secQ, map[string]any{
		"request_id": "wait-10", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none", "wait_timeout_s": 10,
	})
	if st != http.StatusCreated {
		t.Fatalf("submit Q: %d %s", st, rawQ)
	}
	qv, _ := contractv1.Decode("lease.schema.json", rawQ)
	qid := string(qv.(*contractv1.LeaseView).LeaseID)

	h.clk.Advance(10 * time.Second)
	beforeView, beforeRaw := h.getLease(secQ, qid)
	if beforeView.State != contractv1.LeaseStateTimedOut {
		t.Fatalf("Q state = %s, want timed_out", beforeView.State)
	}
	if beforeView.WaitedMs == nil || *beforeView.WaitedMs != 10_000 {
		t.Fatalf("before waited_ms = %v, want 10000", beforeView.WaitedMs)
	}
	if beforeView.Wait == nil || beforeView.Wait.WaitMsByReason.CPUCapacity == nil || *beforeView.Wait.WaitMsByReason.CPUCapacity != 10_000 {
		t.Fatalf("before wait = %+v, want cpu_capacity=10000", beforeView.Wait)
	}

	// Restart and read again: must be identical at the same rev!
	h.restart(2 * time.Second)
	afterView, afterRaw := h.getLease(secQ, qid)
	if afterView.Rev != beforeView.Rev {
		t.Fatalf("rev changed across restart: %d -> %d", beforeView.Rev, afterView.Rev)
	}
	if !bytes.Equal(bytes.TrimSpace(beforeRaw), bytes.TrimSpace(afterRaw)) {
		t.Fatalf("terminal view changed across restart at rev %d:\nbefore: %s\nafter:  %s", beforeView.Rev, beforeRaw, afterRaw)
	}
}

type blockBootIDFS struct {
	inner   fs.FS
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockBootIDFS) Open(name string) (fs.File, error) {
	if name == "sys/kernel/random/boot_id" {
		b.once.Do(func() { close(b.entered) })
		<-b.release
	}
	return b.inner.Open(name)
}

// R4-4: Stop joins a blocked Start before releasing the flock, so Start commits nothing after Stop returns.
func TestR4_4_StopJoinsBlockedStartupBeforeUnlocking(t *testing.T) {
	gate := &blockBootIDFS{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	h := newRegHarness(t, func(rh *regHarness) {
		rh.procWrap = func(inner fs.FS) fs.FS {
			gate.inner = inner
			return gate
		}
	})

	st, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	h.st = st
	d, err := New(h.cfg, Options{Store: st, Clock: h.clk, ProcFS: h.baseProcFS(), DevFS: h.baseDevFS()})
	if err != nil {
		t.Fatal(err)
	}

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- d.Start(context.Background())
	}()

	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Start never reached boot_id read")
	}

	// Call Stop while boot_id read is blocked: Stop must interrupt Start, join it, and release flock.
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Release the blocked boot_id read AFTER Stop returned: Start must have already aborted and never commit.
	close(gate.release)
	select {
	case err := <-startErrCh:
		if err == nil {
			t.Fatal("Start returned nil despite Stop canceling it before phase A")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start goroutine did not exit")
	}

	var starts int
	if err := st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM daemon_starts").Scan(&starts)
	}); err != nil {
		t.Fatal(err)
	}
	if starts != 0 {
		t.Fatalf("daemon_starts count = %d after aborted Start, want 0", starts)
	}

	// A second daemon on the same stateDir can now acquire the flock and start cleanly.
	h.procWrap = nil
	h.start()
	if hl := h.getHealth(); hl.Status != contractv1.HealthStatusOk {
		t.Fatalf("second daemon health = %q, want ok", hl.Status)
	}
}

type failMemInfoFS struct {
	inner   fs.FS
	failMem atomic.Bool
}

func (f *failMemInfoFS) Open(name string) (fs.File, error) {
	if name == "meminfo" && f.failMem.Load() {
		return nil, errors.New("injected meminfo read failure")
	}
	return f.inner.Open(name)
}

// R4-5: a failed timer commit retries with backoff on the injected clock without disarming,
// and a failed timer-side meminfo read preserves the last valid host sample.
func TestR4_5_FailedTimerCommitRetriesWithBackoffAndPreservesMemInfo(t *testing.T) {
	t.Run("transient commit failure retries autonomously via SSE", func(t *testing.T) {
		h := newRegHarness(t)
		h.start()

		_, sec := h.openSession("faro", 30)
		st, raw := h.submitLease(sec, map[string]any{
			"request_id": "exp-1", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
		})
		if st != http.StatusCreated {
			t.Fatalf("submit: %d %s", st, raw)
		}
		lv, _ := contractv1.Decode("lease.schema.json", raw)
		lid := string(lv.(*contractv1.LeaseView).LeaseID)

		// Open SSE stream so we observe autonomous expiry without issuing any write command.
		sseCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, "http://hostres/v1/events?since=0", nil)
		req.Header.Set(contractHdr, contractVal)
		resp, err := h.cli.Do(req)
		if err != nil {
			t.Fatalf("open SSE: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		gotExpired := make(chan struct{})
		go func() {
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				line := sc.Text()
				if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"kind":"lease_expired"`) && strings.Contains(line, lid) {
					close(gotExpired)
					return
				}
			}
		}()

		// Fail the timer's expiry commit once, then advance past TTL.
		h.st.FailNextCommit(errors.New("transient sqlite error"))
		h.clk.Advance(31 * time.Second)

		// Wait briefly for the timer goroutine to hit the injected failure and mark health failing.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if h.d.buildHealth().Status == contractv1.HealthStatusFailing {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if hl := h.d.buildHealth(); hl.Status != contractv1.HealthStatusFailing {
			t.Fatalf("health after failed timer commit = %q, want failing", hl.Status)
		}

		// Advance by the 1 s retry backoff on the injected clock with NO API call: timer must retry and commit!
		h.clk.Advance(1 * time.Second)
		select {
		case <-gotExpired:
		case <-time.After(5 * time.Second):
			t.Fatal("timer did not retry after transient failure; no lease_expired received on SSE")
		}
		if hl := h.d.buildHealth(); hl.Status != contractv1.HealthStatusOk {
			t.Fatalf("health after successful timer retry = %q, want ok", hl.Status)
		}
	})

	t.Run("failed timer meminfo read preserves last valid sample", func(t *testing.T) {
		fms := &failMemInfoFS{}
		h := newRegHarness(t, func(rh *regHarness) {
			rh.procWrap = func(inner fs.FS) fs.FS {
				fms.inner = inner
				return fms
			}
		})
		h.start()

		_, sec1 := h.openSession("faro", 30)
		_, sec2 := h.openSession("video-studio", 600)
		// Fill CPU so Q waits; Q also requires 1024 MiB memory.
		st, _ := h.submitLease(sec1, map[string]any{
			"request_id": "fill", "class": "work", "cpu_tokens": 12, "mem_mib": 0, "gpu": "none",
		})
		if st != http.StatusCreated {
			t.Fatalf("submit fill: %d", st)
		}
		st, rawQ := h.submitLease(sec2, map[string]any{
			"request_id": "mem-q", "class": "work", "cpu_tokens": 2, "mem_mib": 1024, "gpu": "none",
		})
		if st != http.StatusCreated {
			t.Fatalf("submit Q: %d %s", st, rawQ)
		}
		qv, _ := contractv1.Decode("lease.schema.json", rawQ)
		qid := string(qv.(*contractv1.LeaseView).LeaseID)

		// Break meminfo during the timer-driven expiry of sec1.
		fms.failMem.Store(true)
		h.clk.Advance(31 * time.Second)

		// Wait for autonomous timer tick to grant Q using the preserved lastValidMem.
		deadline := time.Now().Add(3 * time.Second)
		granted := false
		for time.Now().Before(deadline) {
			if snap := h.d.snap.Load(); snap != nil {
				for _, l := range snap.activeLeases {
					if l.ID == qid && l.State == string(contractv1.LeaseStateGranted) {
						granted = true
						break
					}
				}
			}
			if granted {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		fms.failMem.Store(false)
		if !granted {
			t.Fatal("Q was not granted on timer expiry while meminfo failed; lastValidMem was not preserved")
		}
	})
}

// R4-6: every read view comes from one consistent snapshot (no torn GPU holder + lock_delay_until),
// and normal reads with nothing due never invoke the writer or SQLite writes.
func TestR4_6_ReadViewsUseSingleConsistentSnapshot(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	_, secF := h.openSession("faro", 60)
	st, rawL := h.submitLease(secF, map[string]any{
		"request_id": "gpu-L", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "exclusive",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit L: %d %s", st, rawL)
	}
	lv, _ := contractv1.Decode("lease.schema.json", rawL)
	lid := string(lv.(*contractv1.LeaseView).LeaseID)

	// Normal reads with nothing due must never touch the writer or commit (arm FailNextCommit to prove it!).
	h.st.FailNextCommit(errors.New("reads must not write"))
	_ = h.getStatus()
	_ = h.getHealth()
	_, _ = h.getLease(secF, lid)
	if status, raw := h.doRaw(false, http.MethodGet, "/v1/metrics", "", nil, ""); status != http.StatusOK {
		t.Fatalf("GET /v1/metrics: %d %s", status, raw)
	}
	// Clear the unused fault by executing a write that fails cleanly.
	h.clk.Advance(1 * time.Second)
	stFail, _ := h.submitLease(secF, map[string]any{
		"request_id": "consume-fault", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
	})
	if stFail != http.StatusInternalServerError {
		t.Fatalf("expected unused FailNextCommit to hit the next write, got HTTP %d", stFail)
	}

	// Concurrent status readers while the GPU lease expires: never observe holder==nil && lock_delay_until==nil.
	stopReaders := make(chan struct{})
	errCh := make(chan error, 8)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReaders:
					return
				default:
				}
				status, raw := h.doRaw(false, http.MethodGet, "/v1/status", "", nil, "")
				if status != http.StatusOK {
					continue
				}
				v, err := contractv1.Decode("status.schema.json", raw)
				if err != nil {
					errCh <- err
					return
				}
				s := v.(*contractv1.Status)
				if s.Capacity.GPU.HolderLeaseID == nil && s.Capacity.GPU.LockDelayUntil == nil {
					errCh <- errors.New("torn status read: GPU holder gone and lock_delay_until nil")
					return
				}
			}
		}()
	}

	time.Sleep(20 * time.Millisecond)
	h.clk.Advance(61 * time.Second)
	time.Sleep(50 * time.Millisecond)
	close(stopReaders)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// R4-11: bind_peer=true is rejected with 400 invalid_request; missing peer credentials fail closed and never substitute daemon's own uid/pid.
func TestR4_11_RejectBindPeerAndMissingPeerCreds(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	// bind_peer=true must fail with 400 invalid_request.
	body, _ := json.Marshal(map[string]any{
		"tenant": "adhoc", "holder": "short", "bind_peer": true,
	})
	st, raw := h.doRaw(false, http.MethodPost, "/v1/sessions", "", body, "")
	if st != http.StatusBadRequest {
		t.Fatalf("bind_peer=true status = %d, want 400; body = %s", st, raw)
	}
	ev, err := contractv1.Decode("error.schema.json", raw)
	if err != nil {
		t.Fatalf("decode error: %v", err)
	}
	er := ev.(*contractv1.ErrorReply)
	if er.Code != contractv1.ErrorCodeInvalidRequest {
		t.Fatalf("code = %q, want invalid_request", er.Code)
	}

	// Missing peer credentials on a request must be rejected with 403 forbidden.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://hostres/v1/health", nil)
	req.Header.Set(contractHdr, contractVal)
	h.d.serveHTTP(rec, req, false)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("missing peer creds status = %d, want 403; body = %s", rec.Code, rec.Body.String())
	}
	if _, err := contractv1.Decode("error.schema.json", rec.Body.Bytes()); err != nil {
		t.Fatalf("decode 403 error: %v", err)
	}

	// Non-UnixConn must never substitute daemon's own UID/PID.
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close(); _ = c2.Close() }()
	cred, ok := extractPeerCred(c1)
	if ok || cred.uid != 0 || cred.pid != 0 {
		t.Fatalf("extractPeerCred(net.Pipe) = (%+v, %v), want ({0,0}, false)", cred, ok)
	}
}

// R4-12: token files must be regular, non-symlink, 0600, owned by daemon user, <= 4 KiB; SHA-256 constant-time compare.
func TestR4_12_TokenFileValidationAndDigestComparison(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	tokDir := filepath.Join(h.stateDir, "tokens")
	goodTok := strings.Repeat("fa", 16)
	openFaro := func(tok string) int {
		b, _ := json.Marshal(map[string]any{"tenant": "faro", "holder": "f", "tenant_token": tok})
		st, raw := h.doRaw(false, http.MethodPost, "/v1/sessions", "", b, "")
		if st != http.StatusCreated {
			if _, err := contractv1.Decode("error.schema.json", raw); err != nil {
				t.Fatalf("invalid error reply: %v", err)
			}
		}
		return st
	}

	// 1. Valid 0600 regular file works; wrong token of different length fails.
	if st := openFaro(goodTok); st != http.StatusCreated {
		t.Fatalf("valid token status = %d, want 201", st)
	}
	if st := openFaro(strings.Repeat("ab", 24)); st != http.StatusUnauthorized {
		t.Fatalf("different-length wrong token status = %d, want 401", st)
	}

	// 2. Group/other-readable mode (0644) must be rejected.
	faroPath := filepath.Join(tokDir, "faro")
	if err := os.Chmod(faroPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if st := openFaro(goodTok); st != http.StatusUnauthorized {
		t.Fatalf("0644 token file status = %d, want 401", st)
	}

	// 3. Symlink must be rejected (O_NOFOLLOW).
	targetPath := filepath.Join(h.stateDir, "real-token")
	if err := os.WriteFile(targetPath, []byte(goodTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(faroPath)
	if err := os.Symlink(targetPath, faroPath); err != nil {
		t.Fatal(err)
	}
	if st := openFaro(goodTok); st != http.StatusUnauthorized {
		t.Fatalf("symlink token file status = %d, want 401", st)
	}

	// 4. FIFO (non-regular) must be rejected without blocking!
	_ = os.Remove(faroPath)
	if err := unix.Mkfifo(faroPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if st := openFaro(goodTok); st != http.StatusUnauthorized {
		t.Fatalf("FIFO token file status = %d, want 401", st)
	}

	// 5. Oversized file (> 4096 bytes) must be rejected.
	_ = os.Remove(faroPath)
	if err := os.WriteFile(faroPath, append([]byte(goodTok), bytes.Repeat([]byte(" "), 4100)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := openFaro(goodTok); st != http.StatusUnauthorized {
		t.Fatalf("oversized token file status = %d, want 401", st)
	}

	// 6. Wrong owner UID must be rejected by validateTokenStat.
	if err := validateTokenStat(unix.Stat_t{Mode: unix.S_IFREG | 0o600, Uid: uint32(os.Getuid() + 1), Size: 32}, os.Getuid()); err == nil {
		t.Fatal("validateTokenStat accepted mismatched UID")
	}
}

// R4-13: SSE catch-up pages by seq with fixed page size, uses per-write deadlines, and drops slow subscribers.
func TestR4_13_SSEPagedCatchUpAndSlowSubscriberDrop(t *testing.T) {
	h := newRegHarness(t, func(rh *regHarness) {
		rh.mutateD = func(d *Daemon) {
			d.ssePageSize = 3
			d.sseWriteTimeout = 120 * time.Millisecond
		}
	})
	h.start()

	// Create 15+ events (more than 5 pages of size 3).
	for range 12 {
		_, _ = h.openSession("adhoc", 60)
	}
	var wantCount int
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM events").Scan(&wantCount)
	}); err != nil {
		t.Fatal(err)
	}
	if wantCount < 13 {
		t.Fatalf("expected >= 13 events, got %d", wantCount)
	}

	// Normal subscriber reads all pages seamlessly in strict seq order.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://hostres/v1/events?since=0", nil)
	req.Header.Set(contractHdr, contractVal)
	resp, err := h.cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(resp.Body)
	var seen int
	var lastSeq int64
	for sc.Scan() {
		line := sc.Text()
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			ev, err := contractv1.Decode("event.schema.json", []byte(data))
			if err != nil {
				t.Fatalf("invalid SSE event: %v", err)
			}
			rec := ev.(*contractv1.EventRecord)
			if int64(rec.Seq) <= lastSeq {
				t.Fatalf("non-increasing seq %d after %d", rec.Seq, lastSeq)
			}
			lastSeq = int64(rec.Seq)
			seen++
			if seen == wantCount {
				cancel()
				break
			}
		}
	}
	_ = resp.Body.Close()
	if seen != wantCount {
		t.Fatalf("read %d events across pages, want %d", seen, wantCount)
	}

	// Slow subscriber (real Unix socket): seed enough large-payload events (~1.6 MiB) to overflow
	// Linux's Unix socket send+recv buffers, never read while the write deadline fires, then drain
	// and assert the server closed the connection with io.EOF (never a read timeout) mid-stream.
	padNote := strings.Repeat("x", 500)
	const floodEvents = 2500
	if err := h.st.Write(context.Background(), func(tx store.Tx) error {
		idSrc, err := h.d.newEventIDSource()
		if err != nil {
			return err
		}
		nowMs := h.clk.Wall().UnixMilli()
		epoch := h.d.currentEpoch()
		payload := fmt.Sprintf(`{"source":"row","switch_seq":1,"key":"pause_bg","value":0,"actor":"cli","reason_code":"test","note":%q,"at":"2026-11-27T08:00:00.000Z"}`, padNote)
		return bulkInsertEventsTx(context.Background(), tx, idSrc, epoch, nowMs, contractv1.KindSwitchChanged, nil, nil, payload, floodEvents)
	}); err != nil {
		t.Fatal(err)
	}
	var totalEvents int
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM events").Scan(&totalEvents)
	}); err != nil {
		t.Fatal(err)
	}

	rawConn, err := net.Dial("unix", filepath.Join(h.sockDir, "hostres.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawConn.Close() }()
	if uc, ok := rawConn.(*net.UnixConn); ok {
		_ = uc.SetReadBuffer(4096)
	}
	if _, err := io.WriteString(rawConn, "GET /v1/events?since=0 HTTP/1.1\r\nHost: hostres\r\nHostres-Contract: 1.0\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	// Stall the reader for > sseWriteTimeout (120 ms) while the server fills the socket buffer and hits its write deadline.
	time.Sleep(350 * time.Millisecond)

	_ = rawConn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var drained bytes.Buffer
	buf := make([]byte, 16*1024)
	var readErr error
	for {
		n, err := rawConn.Read(buf)
		if n > 0 {
			drained.Write(buf[:n])
		}
		if err != nil {
			readErr = err
			break
		}
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("slow SSE subscriber was NOT dropped by server: client read timed out after draining %d bytes", drained.Len())
	}
	if !errors.Is(readErr, io.EOF) && !errors.Is(readErr, net.ErrClosed) && !errors.Is(readErr, unix.ECONNRESET) {
		t.Fatalf("unexpected error reading dropped slow subscriber: %v", readErr)
	}
	delivered := bytes.Count(drained.Bytes(), []byte("\ndata: "))
	if delivered >= totalEvents {
		t.Fatalf("server delivered all %d/%d events without stalling/dropping slow subscriber", delivered, totalEvents)
	}

	// Deterministic stalling ResponseWriter subtest: verify SetWriteDeadline is armed and Flush/Write
	// deadline expiry drops the stream immediately after the stalled write without delivering remaining events.
	staller := newStallingSSEResponseWriter()
	reqStall := httptest.NewRequest(http.MethodGet, "http://hostres/v1/events?since=0", nil)
	reqStall.Header.Set(contractHdr, contractVal)
	reqStall = reqStall.WithContext(context.WithValue(reqStall.Context(), peerCredKey, peerCred{uid: os.Getuid(), pid: os.Getpid()}))
	doneStall := make(chan struct{})
	go func() {
		defer close(doneStall)
		h.d.serveHTTP(staller, reqStall, false)
	}()
	select {
	case <-doneStall:
	case <-time.After(3 * time.Second):
		t.Fatal("httpEvents did not drop stalling ResponseWriter after write deadline")
	}
	if !staller.hitDeadline.Load() {
		t.Fatal("stalling ResponseWriter never hit its write deadline")
	}
	if got := staller.eventsWritten.Load(); got >= int32(totalEvents) {
		t.Fatalf("stalling ResponseWriter wrote %d/%d events; expected early drop", got, totalEvents)
	}
}

type stallingSSEResponseWriter struct {
	hdr           http.Header
	mu            sync.Mutex
	writeDeadline time.Time
	eventsWritten atomic.Int32
	hitDeadline   atomic.Bool
}

func newStallingSSEResponseWriter() *stallingSSEResponseWriter {
	return &stallingSSEResponseWriter{hdr: make(http.Header)}
}

func (w *stallingSSEResponseWriter) Header() http.Header { return w.hdr }
func (w *stallingSSEResponseWriter) WriteHeader(int)     {}
func (w *stallingSSEResponseWriter) Flush()              {}

func (w *stallingSSEResponseWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.writeDeadline = t
	w.mu.Unlock()
	return nil
}

func (w *stallingSSEResponseWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("data: ")) {
		n := w.eventsWritten.Add(1)
		if n >= 2 {
			w.mu.Lock()
			dl := w.writeDeadline
			w.mu.Unlock()
			if !dl.IsZero() {
				if wait := time.Until(dl); wait > 0 {
					time.Sleep(wait)
				}
			}
			w.hitDeadline.Store(true)
			return 0, os.ErrDeadlineExceeded
		}
	}
	return len(p), nil
}

// R4-18: request-id lookup accepts 64-rune multibyte keys ("界") and keys with U+0000 via percent-decoding.
func TestR4_18_RequestIDLookupUnicodeAndNUL(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	sid, sec := h.openSession("faro", 600)

	cases := []struct {
		name string
		key  string
	}{
		{"64 multibyte CJK runes (192 UTF-8 bytes)", strings.Repeat("界", 64)},
		{"leading U+0000 with suffix", "\x00abc"},
		{"single U+0000", "\x00"},
	}

	seenIDs := make(map[string]bool)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqMap := map[string]any{
				"request_id": tc.key, "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
			}
			st, raw := h.submitLease(sec, reqMap)
			if st != http.StatusCreated {
				t.Fatalf("submit %q: HTTP %d %s", tc.key, st, raw)
			}
			v, err := contractv1.Decode("lease.schema.json", raw)
			if err != nil {
				t.Fatalf("decode submit: %v", err)
			}
			lid := string(v.(*contractv1.LeaseView).LeaseID)
			if seenIDs[lid] {
				t.Fatalf("duplicate lease_id %s for distinct key %q", lid, tc.key)
			}
			seenIDs[lid] = true

			// Lookup by request with percent-encoded query parameter must recover the exact lease.
			lookupPath := "/v1/sessions/" + sid + "/lease?request_id=" + url.QueryEscape(tc.key)
			st2, raw2 := h.doRaw(false, http.MethodGet, lookupPath, sec, nil, "")
			if st2 != http.StatusOK {
				t.Fatalf("lookup %q: HTTP %d %s", tc.key, st2, raw2)
			}
			v2, err := contractv1.Decode("lease.schema.json", raw2)
			if err != nil {
				t.Fatalf("decode lookup: %v", err)
			}
			if got := string(v2.(*contractv1.LeaseView).LeaseID); got != lid {
				t.Fatalf("lookup lease_id = %s, want %s", got, lid)
			}
		})
	}

	// 129 runes must be rejected with 400 invalid_request.
	tooLong := "/v1/sessions/" + sid + "/lease?request_id=" + url.QueryEscape(strings.Repeat("界", 129))
	st, raw := h.doRaw(false, http.MethodGet, tooLong, sec, nil, "")
	if st != http.StatusBadRequest {
		t.Fatalf("129-rune lookup: HTTP %d, want 400; %s", st, raw)
	}
}

// R4-19: bodyless routes reject non-empty fixed and chunked bodies; server enforces header/body timeouts while long-poll uses its own deadline.
func TestR4_19_BodylessRoutesAndServerTimeouts(t *testing.T) {
	h := newRegHarness(t, func(rh *regHarness) {
		rh.mutateD = func(d *Daemon) {
			d.httpReadHeaderTimeout = 80 * time.Millisecond
			d.httpReadTimeout = 150 * time.Millisecond
		}
	})
	h.start()

	sid, sec := h.openSession("faro", 600)
	st, rawL := h.submitLease(sec, map[string]any{
		"request_id": "L1", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit: %d %s", st, rawL)
	}
	lv, _ := contractv1.Decode("lease.schema.json", rawL)
	lid := string(lv.(*contractv1.LeaseView).LeaseID)
	rev0 := lv.(*contractv1.LeaseView).Rev

	// 1. Fixed Content-Length body on bodyless routes -> 400 invalid_request; confirm must NOT mutate lease.
	bodylessRoutes := []struct {
		method, path, secret string
	}{
		{http.MethodPost, "/v1/leases/" + lid + "/confirm", ""},
		{http.MethodGet, "/v1/status", ""},
		{http.MethodGet, "/v1/metrics", ""},
		{http.MethodGet, "/v1/health", ""},
		{http.MethodGet, "/v1/events?since=0", ""},
		{http.MethodGet, "/v1/leases/" + lid, sec},
		{http.MethodGet, "/v1/sessions/" + sid + "/lease?request_id=L1", sec},
	}
	for _, rt := range bodylessRoutes {
		status, raw := h.doRaw(false, rt.method, rt.path, rt.secret, []byte(`{"extra":1}`), "")
		if status != http.StatusBadRequest {
			t.Fatalf("%s %s with body: HTTP %d, want 400; %s", rt.method, rt.path, status, raw)
		}
		if _, err := contractv1.Decode("error.schema.json", raw); err != nil {
			t.Fatalf("decode error for %s %s: %v", rt.method, rt.path, err)
		}
	}
	// Verify confirm with body did NOT confirm L1.
	afterBadConfirm, _ := h.getLease(sec, lid)
	if afterBadConfirm.ConfirmedAt != nil || afterBadConfirm.Rev != rev0 {
		t.Fatalf("confirm with unexpected body mutated lease: %+v", afterBadConfirm)
	}

	// 2. Chunked non-empty body on confirm -> 400 invalid_request.
	chunkedReq, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://hostres/v1/leases/"+lid+"/confirm",
		io.NopCloser(strings.NewReader("x")))
	if err != nil {
		t.Fatal(err)
	}
	chunkedReq.ContentLength = -1 // forces Transfer-Encoding: chunked
	chunkedReq.Header.Set(contractHdr, contractVal)
	chunkedResp, err := h.cli.Do(chunkedReq)
	if err != nil {
		t.Fatal(err)
	}
	chunkedRaw, _ := io.ReadAll(chunkedResp.Body)
	_ = chunkedResp.Body.Close()
	if chunkedResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("chunked confirm: HTTP %d, want 400; %s", chunkedResp.StatusCode, chunkedRaw)
	}

	// 3. Stalled request headers hit ReadHeaderTimeout instead of pinning the server.
	conn, err := net.Dial("unix", filepath.Join(h.sockDir, "hostres.sock"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "GET /v1/health HTTP/1.1\r\n") // incomplete headers
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var b [1]byte
	start := time.Now()
	_, readErr := conn.Read(b[:])
	_ = conn.Close()
	if readErr == nil || time.Since(start) > time.Second {
		t.Fatalf("stalled header connection was not closed by ReadHeaderTimeout (err=%v, elapsed=%v)", readErr, time.Since(start))
	}

	// 4. Long-poll outlives httpReadTimeout (150ms) and completes cleanly on its boot-clock deadline.
	pollDone := make(chan int, 1)
	go func() {
		status, _ := h.doRaw(false, http.MethodGet, "/v1/leases/"+lid+"?wait_s=5&since_rev="+url.QueryEscape("99"), sec, nil, "")
		pollDone <- status
	}()
	time.Sleep(220 * time.Millisecond) // > httpReadTimeout (150ms)
	h.clk.Advance(5 * time.Second)
	select {
	case status := <-pollDone:
		if status != http.StatusOK {
			t.Fatalf("long-poll status = %d, want 200", status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("long-poll did not complete after boot-clock deadline")
	}
}

// R4-20: invalid 36-character boot_id aborts startup with health failing and performs no destructive reset.
func TestR4_20_InvalidBootIDAbortsStartupWithoutReset(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	sid, sec := h.openSession("faro", 600)
	st, rawL := h.submitLease(sec, map[string]any{
		"request_id": "survive", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit: %d %s", st, rawL)
	}
	lv, _ := contractv1.Decode("lease.schema.json", rawL)
	lid := string(lv.(*contractv1.LeaseView).LeaseID)
	h.stop()

	// Reopen store and try starting with a malformed 36-char boot_id (non-hex).
	store2, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store2.Close() }()

	badProc := fstest.MapFS{
		"sys/kernel/random/boot_id": {Data: []byte("zzzzzzzz-zzzz-zzzz-zzzz-zzzzzzzzzzzz\n")},
		"meminfo":                   {Data: []byte("MemTotal:       47185920 kB\nMemAvailable:   40960000 kB\n")},
	}
	d2, err := New(h.cfg, Options{Store: store2, Clock: h.clk, ProcFS: badProc, DevFS: h.baseDevFS()})
	if err != nil {
		t.Fatal(err)
	}
	if err := d2.Start(context.Background()); err == nil {
		_ = d2.Stop(context.Background())
		t.Fatal("Start accepted malformed 36-char boot_id")
	}
	if hl := d2.buildHealth(); hl.Status != contractv1.HealthStatusFailing {
		t.Fatalf("health after invalid boot_id = %q, want failing", hl.Status)
	}

	// Verify DB was NOT reset: still 1 daemon_starts row, session active, lease granted.
	var starts int
	var sessState, leaseState string
	if err := store2.Read(context.Background(), func(tx store.Tx) error {
		if err := tx.QueryRowContext(context.Background(), "SELECT count(*) FROM daemon_starts").Scan(&starts); err != nil {
			return err
		}
		if err := tx.QueryRowContext(context.Background(), "SELECT state FROM sessions WHERE id = ?", sid).Scan(&sessState); err != nil {
			return err
		}
		return tx.QueryRowContext(context.Background(), "SELECT state FROM leases WHERE id = ?", lid).Scan(&leaseState)
	}); err != nil {
		t.Fatal(err)
	}
	if starts != 1 || sessState != "active" || leaseState != "granted" {
		t.Fatalf("invalid boot_id caused destructive state change: starts=%d sess=%s lease=%s", starts, sessState, leaseState)
	}
}

// R4-21: before phase A everything answers 503 (including unsupported version), and admin/client sockets enforce strict route isolation.
func TestR4_21_PrePhaseAGateBeforeVersionAndSocketRouteIsolation(t *testing.T) {
	gate := &blockBootIDFS{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	h := newRegHarness(t, func(rh *regHarness) {
		rh.procWrap = func(inner fs.FS) fs.FS {
			gate.inner = inner
			return gate
		}
	})
	st, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	h.st = st
	d, err := New(h.cfg, Options{Store: st, Clock: h.clk, ProcFS: h.baseProcFS(), DevFS: h.baseDevFS()})
	if err != nil {
		t.Fatal(err)
	}
	h.d = d

	startCh := make(chan error, 1)
	go func() { startCh <- d.Start(context.Background()) }()
	<-gate.entered

	// Before phase A: even an unsupported contract version MUST answer 503 daemon_recovering, not 426.
	code, raw := h.doRaw(false, http.MethodGet, "/v1/health", "", nil, "2.0")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("pre-phase-A unsupported version: HTTP %d, want 503; %s", code, raw)
	}
	ev, err := contractv1.Decode("error.schema.json", raw)
	if err != nil || ev.(*contractv1.ErrorReply).Code != contractv1.ErrorCodeDaemonRecovering {
		t.Fatalf("pre-phase-A error = %s (%v), want daemon_recovering", raw, err)
	}

	close(gate.release)
	if err := <-startCh; err != nil {
		t.Fatalf("Start: %v", err)
	}

	// After phase A: unsupported version returns 426.
	code, _ = h.doRaw(false, http.MethodGet, "/v1/health", "", nil, "2.0")
	if code != http.StatusUpgradeRequired {
		t.Fatalf("post-phase-A unsupported version: HTTP %d, want 426", code)
	}

	// Admin socket must refuse client-only routes with 403 forbidden.
	openBody, _ := json.Marshal(map[string]any{"tenant": "adhoc", "holder": "x"})
	for _, tc := range []struct {
		method, path string
		body         []byte
	}{
		{http.MethodPost, "/v1/sessions", openBody},
		{http.MethodPost, "/v1/leases", []byte(`{}`)},
		{http.MethodGet, "/v1/leases/0193a5c0-0000-7000-8000-000000000001", nil},
		{http.MethodPost, "/v1/leases/0193a5c0-0000-7000-8000-000000000001/confirm", nil},
	} {
		code, raw := h.doRaw(true, tc.method, tc.path, "", tc.body, "")
		if code != http.StatusForbidden {
			t.Fatalf("admin socket %s %s: HTTP %d, want 403; %s", tc.method, tc.path, code, raw)
		}
		ev, err := contractv1.Decode("error.schema.json", raw)
		if err != nil || ev.(*contractv1.ErrorReply).Code != contractv1.ErrorCodeForbidden {
			t.Fatalf("admin socket %s %s error = %s (%v), want forbidden", tc.method, tc.path, raw, err)
		}
	}

	// Client socket must refuse admin routes with 403 forbidden.
	swBody, _ := json.Marshal(map[string]any{"key": "pause_bg", "value": 1, "actor": "cli", "reason_code": "test"})
	code, raw = h.doRaw(false, http.MethodPost, "/v1/admin/switches", "", swBody, "")
	if code != http.StatusForbidden {
		t.Fatalf("client socket admin route: HTTP %d, want 403; %s", code, raw)
	}
}

// R4-22: UUIDv7 event entropy is drawn outside store.Write transactions.
func TestR4_22_UUIDv7EntropyTakenOutsideWriteTransactions(t *testing.T) {
	var randCalls atomic.Int32
	h := newRegHarness(t, func(rh *regHarness) {
		rh.mutateD = func(d *Daemon) {
			d.randRead = func(b []byte) (int, error) {
				call := randCalls.Add(1)
				for i := range b {
					b[i] = byte(int32(i) + call*31)
				}
				return len(b), nil
			}
		}
	})
	h.start()

	// Phase A inserts 2 events (daemon_started + reclaim_done) with exactly 1 outside-tx randRead call.
	if got := randCalls.Load(); got != 1 {
		t.Fatalf("randRead calls for phase A = %d, want 1 (pre-drawn source outside tx)", got)
	}

	// Close a session holding 3 leases: inserts 1 session_closed + 3 lease_released events in one tx,
	// using ONLY 1 outside-tx randRead call total for the whole transaction.
	sid, sec := h.openSession("faro", 600)
	for _, k := range []string{"a", "b", "c"} {
		st, _ := h.submitLease(sec, map[string]any{
			"request_id": k, "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
		})
		if st != http.StatusCreated {
			t.Fatalf("submit %s: %d", k, st)
		}
	}
	before := randCalls.Load()
	closeBody, _ := json.Marshal(map[string]any{"outcome": "success"})
	st, raw := h.doRaw(false, http.MethodPost, "/v1/sessions/"+sid+"/close", sec, closeBody, "")
	if st != http.StatusOK {
		t.Fatalf("close session: %d %s", st, raw)
	}
	if delta := randCalls.Load() - before; delta != 1 {
		t.Fatalf("close session with 4 events called randRead %d times, want 1 (outside tx)", delta)
	}
}

// R4-25: SSE preserves exact 64-bit integers in event payloads without float64 rounding.
func TestR4_25_SSEPreservesExactLargeIntegers(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	sid, sec := h.openSession("faro", 600)
	st, rawL := h.submitLease(sec, map[string]any{
		"request_id": "big-seq", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit: %d %s", st, rawL)
	}
	lv, _ := contractv1.Decode("lease.schema.json", rawL)
	lid := string(lv.(*contractv1.LeaseView).LeaseID)

	// Insert an event with payload lease fencing seq = 2^53 + 1 = 9007199254740993 (which float64 rounds to 9007199254740992).
	const bigSeq = "9007199254740993"
	payload := `{"seq":` + bigSeq + `,"from_state":null,"to_state":"queued","class":"work","tenant":"faro","end_reason":null}`
	var targetEventSeq int64
	if err := h.st.Write(context.Background(), func(tx store.Tx) error {
		var err error
		targetEventSeq, err = store.NewQueries(tx).InsertEvent(context.Background(), store.InsertEventParams{
			ID:            newUUIDv7(h.clk.Wall().UnixMilli()),
			AtMs:          h.clk.Wall().UnixMilli(),
			Epoch:         h.d.currentEpoch(),
			Kind:          string(contractv1.KindLeaseQueued),
			Severity:      string(contractv1.SeverityInfo),
			LeaseID:       toNullStr(lid),
			SessionID:     toNullStr(sid),
			ContractMinor: contractMinor,
			PayloadJson:   payload,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://hostres/v1/events?since=0", nil)
	req.Header.Set(contractHdr, contractVal)
	resp, err := h.cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()

	sc := bufio.NewScanner(resp.Body)
	found := false
	for sc.Scan() {
		line := sc.Text()
		if data, ok := strings.CutPrefix(line, "data: "); ok {
			if _, err := contractv1.Decode("event.schema.json", []byte(data)); err != nil {
				t.Fatalf("SSE event failed schema validation: %v\n%s", err, data)
			}
			var hdr struct {
				Seq int64 `json:"seq"`
			}
			if err := json.Unmarshal([]byte(data), &hdr); err == nil && hdr.Seq == targetEventSeq {
				if !strings.Contains(data, `"seq":`+bigSeq) {
					t.Fatalf("SSE corrupted 64-bit integer payload: got %s, want %s", data, bigSeq)
				}
				found = true
				cancel()
				break
			}
		}
	}
	if !found {
		t.Fatalf("did not receive event seq %d on SSE stream", targetEventSeq)
	}
}

func toNullStr(s string) sql.NullString {
	return sql.NullString{String: s, Valid: true}
}

type countingTx struct {
	inner     store.Tx
	onQuery   func(op, query string)
	onBefore  func(op, query string)
	execCount *atomic.Int64
	readCount *atomic.Int64
	evReads   *atomic.Int64
}

func (c *countingTx) record(op, query string) {
	if c.onBefore != nil {
		c.onBefore(op, query)
	}
	if op == "exec" {
		if c.execCount != nil {
			c.execCount.Add(1)
		}
	} else {
		if c.readCount != nil {
			c.readCount.Add(1)
		}
		low := strings.ToLower(query)
		if strings.Contains(low, "from events") {
			if c.evReads != nil {
				c.evReads.Add(1)
			}
		}
	}
	if c.onQuery != nil {
		c.onQuery(op, query)
	}
}

func (c *countingTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	c.record("exec", query)
	return c.inner.ExecContext(ctx, query, args...)
}

func (c *countingTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	c.record("query", query)
	return c.inner.QueryContext(ctx, query, args...)
}

func (c *countingTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	c.record("queryrow", query)
	return c.inner.QueryRowContext(ctx, query, args...)
}

// R5-2: captureSnapshotTx and writer commits keep metrics counters incrementally in memory
// (rebuilt once in phase A) and never scan the events table per commit.
func TestR5_2_SnapshotCostIndependentOfEventCount(t *testing.T) {
	var totalExecs, totalReads, eventReads atomic.Int64
	h := newRegHarness(t, func(rh *regHarness) {
		rh.mutateD = func(d *Daemon) {
			d.txWrap = func(tx store.Tx) store.Tx {
				return &countingTx{
					inner:     tx,
					execCount: &totalExecs,
					readCount: &totalReads,
					evReads:   &eventReads,
				}
			}
		}
	})
	h.start()

	// Phase A ran rebuildMetricsSinceStartTx once (which reads events). Now reset counters.
	sid, sec := h.openSession("faro", 600)
	// Generate ~10 events including granted, timed_out, and lease_confirm_denied alert.
	st, rawFill := h.submitLease(sec, map[string]any{
		"request_id": "fill-12", "class": "work", "cpu_tokens": 12, "mem_mib": 0, "gpu": "none",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit fill: %d %s", st, rawFill)
	}
	st, rawTO := h.submitLease(sec, map[string]any{
		"request_id": "to-0", "class": "bg", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none", "wait_timeout_s": 0,
	})
	if st != http.StatusCreated {
		t.Fatalf("submit try-once: %d %s", st, rawTO)
	}
	tv, _ := contractv1.Decode("lease.schema.json", rawTO)
	toID := string(tv.(*contractv1.LeaseView).LeaseID)
	// Confirm denied on timed_out lease emits a warning alert event (lease_confirm_denied).
	if code, _ := h.doRaw(false, http.MethodPost, "/v1/leases/"+toID+"/confirm", "", nil, ""); code != http.StatusGone {
		t.Fatalf("confirm on timed_out = %d, want 410", code)
	}
	// Inject a failed commit on confirm_denied and verify rolled-back alerts do NOT increment in-memory counters.
	h.st.FailNextCommit(errors.New("rollback confirm denied"))
	if code, _ := h.doRaw(false, http.MethodPost, "/v1/leases/"+toID+"/confirm", "", nil, ""); code != http.StatusInternalServerError {
		t.Fatalf("confirm with FailNextCommit = %d, want 500", code)
	}

	measureHeartbeat := func() (reads, execs, evReads int64) {
		totalReads.Store(0)
		totalExecs.Store(0)
		eventReads.Store(0)
		code, raw := h.doRaw(false, http.MethodPost, "/v1/sessions/"+sid+"/heartbeat", sec, []byte(`{}`), "")
		if code != http.StatusOK {
			t.Fatalf("heartbeat: %d %s", code, raw)
		}
		return totalReads.Load(), totalExecs.Load(), eventReads.Load()
	}

	reads10, execs10, evReads10 := measureHeartbeat()
	if evReads10 != 0 {
		t.Fatalf("heartbeat commit with ~10 events executed %d queries on events table, want 0", evReads10)
	}

	// Verify incremental metrics match a full SQL scan.
	checkMetricsMatchesSQL := func(label string) {
		t.Helper()
		code, raw := h.doRaw(false, http.MethodGet, "/v1/metrics", "", nil, "")
		if code != http.StatusOK {
			t.Fatalf("%s GET /v1/metrics: %d %s", label, code, raw)
		}
		mv, err := contractv1.Decode("metrics.schema.json", raw)
		if err != nil {
			t.Fatalf("%s decode metrics: %v", label, err)
		}
		got := mv.(*contractv1.Metrics)
		var sqlClasses contractv1.MetricsClasses
		var sqlAlertMap map[contractv1.Kind]int
		var sqlLastSeq *int64
		if err := h.st.Read(context.Background(), func(tx store.Tx) error {
			var err error
			sqlClasses, sqlAlertMap, sqlLastSeq, err = loadMetricsCountersSinceStartTx(context.Background(), tx, h.d.currentEpoch())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if got.Classes.Work.Granted != sqlClasses.Work.Granted || got.Classes.Bg.TimedOut != sqlClasses.Bg.TimedOut {
			t.Fatalf("%s classes mismatch: got work.granted=%d bg.timed_out=%d, sql work.granted=%d bg.timed_out=%d",
				label, got.Classes.Work.Granted, got.Classes.Bg.TimedOut, sqlClasses.Work.Granted, sqlClasses.Bg.TimedOut)
		}
		wantAlerts := buildMetricsAlerts(sqlAlertMap)
		if (got.Alerts.LeaseConfirmDenied == nil) != (wantAlerts.LeaseConfirmDenied == nil) ||
			(got.Alerts.LeaseConfirmDenied != nil && *got.Alerts.LeaseConfirmDenied != *wantAlerts.LeaseConfirmDenied) {
			t.Fatalf("%s lease_confirm_denied mismatch: got %v, sql %v", label, got.Alerts.LeaseConfirmDenied, wantAlerts.LeaseConfirmDenied)
		}
		if sqlLastSeq == nil || got.LastEventSeq == nil || *got.LastEventSeq != *sqlLastSeq {
			t.Fatalf("%s last_event_seq mismatch: got %v, sql %v", label, got.LastEventSeq, sqlLastSeq)
		}
	}
	checkMetricsMatchesSQL("after 10 events")

	// Bulk-insert 10,000 events into the current epoch and re-measure commit/snapshot query cost.
	if err := h.st.Write(context.Background(), func(tx store.Tx) error {
		idSrc, err := h.d.newEventIDSource()
		if err != nil {
			return err
		}
		nowMs := h.clk.Wall().UnixMilli()
		epoch := h.d.currentEpoch()
		return bulkInsertEventsTx(context.Background(), tx, idSrc, epoch, nowMs, contractv1.KindLeaseGranted, &toID, &sid,
			`{"seq":1,"from_state":"queued","to_state":"granted","class":"work","tenant":"faro","end_reason":null}`, 10_000)
	}); err != nil {
		t.Fatal(err)
	}

	reads10k, execs10k, evReads10k := measureHeartbeat()
	if evReads10k != 0 {
		t.Fatalf("heartbeat commit with 10,000 events executed %d queries on events table, want 0", evReads10k)
	}
	if reads10k != reads10 || execs10k != execs10 {
		t.Fatalf("commit query count grew with event count: 10 events=(reads=%d,execs=%d), 10000 events=(reads=%d,execs=%d)",
			reads10, execs10, reads10k, execs10k)
	}

	// Verify phase-A rebuild helper accurately reconstructs counters from the 10,000+ epoch events once.
	rebuilt := newWriterState()
	rebuilt.epoch = h.d.currentEpoch()
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return rebuildMetricsSinceStartTx(context.Background(), tx, &rebuilt)
	}); err != nil {
		t.Fatalf("rebuildMetricsSinceStartTx: %v", err)
	}
	if rebuilt.metricsClasses.Work.Granted != 10_001 || rebuilt.metricsClasses.Bg.TimedOut != 1 {
		t.Fatalf("rebuilt classes = work.granted:%d bg.timed_out:%d, want 10001 and 1",
			rebuilt.metricsClasses.Work.Granted, rebuilt.metricsClasses.Bg.TimedOut)
	}
	if rebuilt.metricsAlerts[contractv1.KindLeaseConfirmDenied] != 1 {
		t.Fatalf("rebuilt lease_confirm_denied = %d, want 1", rebuilt.metricsAlerts[contractv1.KindLeaseConfirmDenied])
	}
}

func bulkInsertEventsTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	epoch, atMs int64,
	kind contractv1.Kind,
	leaseID, sessionID *string,
	payloadJSON string,
	count int,
) error {
	var lid, sid sql.NullString
	if leaseID != nil {
		lid = toNullStr(*leaseID)
	}
	if sessionID != nil {
		sid = toNullStr(*sessionID)
	}
	sev := string(eventSeverity(kind))
	const batchSize = 200
	for rem := count; rem > 0; {
		n := min(rem, batchSize)
		var sb strings.Builder
		sb.WriteString("INSERT INTO events (id, at_ms, epoch, kind, severity, lease_id, session_id, contract_minor, payload_json) VALUES ")
		args := make([]any, 0, n*9)
		for i := range n {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?,?,?,?,?,?,?,?,?)")
			args = append(args, idSrc.Next(atMs), atMs, epoch, string(kind), sev, lid, sid, contractMinor, payloadJSON)
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
		rem -= n
	}
	return nil
}

// 503 after commit: a command queued to the writer must never be answered daemon_recovering.
// After enqueue, the only possible outcomes are the committed result or internal.
func TestR5_No503AfterEnqueue(t *testing.T) {
	t.Run("stop during in-flight write commit returns committed result or internal, never daemon_recovering", func(t *testing.T) {
		inInsert := make(chan struct{})
		releaseInsert := make(chan struct{})
		var hooked atomic.Bool

		h := newRegHarness(t, func(rh *regHarness) {
			rh.mutateD = func(d *Daemon) {
				d.txWrap = func(tx store.Tx) store.Tx {
					return &countingTx{
						inner: tx,
						onBefore: func(op, query string) {
							if op == "exec" && strings.Contains(query, "INSERT INTO sessions") && hooked.CompareAndSwap(false, true) {
								close(inInsert)
								<-releaseInsert
							}
						},
					}
				}
			}
		})
		h.start()

		body, _ := json.Marshal(map[string]any{"tenant": "adhoc", "holder": "mid-commit", "ttl_s": 60})
		type respResult struct {
			status int
			raw    []byte
			err    error
		}
		resCh := make(chan respResult, 1)
		go func() {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://hostres/v1/sessions", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(contractHdr, contractVal)
			resp, err := h.cli.Do(req)
			if err != nil {
				resCh <- respResult{err: err}
				return
			}
			raw, rerr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			resCh <- respResult{status: resp.StatusCode, raw: raw, err: rerr}
		}()

		select {
		case <-inInsert:
		case <-time.After(5 * time.Second):
			t.Fatal("OpenSession never reached INSERT INTO sessions")
		}

		stopDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stopDone <- h.d.Stop(ctx)
		}()
		// Wait until Stop has closed stopCh before releasing the write transaction.
		select {
		case <-h.d.stopCh:
		case <-time.After(5 * time.Second):
			t.Fatal("Stop did not close stopCh")
		}
		close(releaseInsert)

		res := <-resCh
		if res.err != nil {
			t.Fatalf("unexpected transport error: %v", res.err)
		}
		if res.status == http.StatusServiceUnavailable {
			t.Fatalf("post-enqueue command returned 503 daemon_recovering: %s", res.raw)
		}
		if res.status != http.StatusCreated && res.status != http.StatusInternalServerError {
			t.Fatalf("post-enqueue status = %d (%s), want 201 or 500", res.status, res.raw)
		}
		if res.status == http.StatusInternalServerError {
			ev, err := contractv1.Decode("error.schema.json", res.raw)
			if err != nil || ev.(*contractv1.ErrorReply).Code != contractv1.ErrorCodeInternal {
				t.Fatalf("500 error = %s (%v), want code=internal", res.raw, err)
			}
		}
		if err := <-stopDone; err != nil {
			t.Fatalf("Stop: %v", err)
		}
		h.d = nil
	})

	t.Run("queued unstarted command drained on stop returns internal, never daemon_recovering", func(t *testing.T) {
		inFirst := make(chan struct{})
		releaseFirst := make(chan struct{})
		var hooked atomic.Bool

		h := newRegHarness(t, func(rh *regHarness) {
			rh.mutateD = func(d *Daemon) {
				d.txWrap = func(tx store.Tx) store.Tx {
					return &countingTx{
						inner: tx,
						onBefore: func(op, query string) {
							if op == "exec" && strings.Contains(query, "INSERT INTO sessions") && hooked.CompareAndSwap(false, true) {
								close(inFirst)
								<-releaseFirst
							}
						},
					}
				}
			}
		})
		h.start()

		firstDone := make(chan writerResp, 1)
		go func() {
			firstDone <- h.d.sendWriter(context.Background(), writerReq{
				kind:        cmdOpenSession,
				mem:         memSnapshot{totalMiB: 46080, availMiB: 40000},
				sessionOpen: contractv1.SessionOpen{Tenant: contractv1.TenantAdhoc, Holder: "first", TTLS: 60},
				peerPID:     os.Getpid(),
			})
		}()
		<-inFirst

		// Enqueue a second command behind the blocked first command.
		secondDone := make(chan writerResp, 1)
		go func() {
			secondDone <- h.d.sendWriter(context.Background(), writerReq{
				kind:        cmdOpenSession,
				mem:         memSnapshot{totalMiB: 46080, availMiB: 40000},
				sessionOpen: contractv1.SessionOpen{Tenant: contractv1.TenantAdhoc, Holder: "queued", TTLS: 60},
				peerPID:     os.Getpid(),
			})
		}()
		deadline := time.Now().Add(3 * time.Second)
		for len(h.d.cmdCh) == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if len(h.d.cmdCh) == 0 {
			t.Fatal("second command was not queued in cmdCh")
		}

		// Stop while the second command is sitting in cmdCh, then release the first.
		stopDone := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			stopDone <- h.d.Stop(ctx)
		}()
		<-h.d.stopCh
		close(releaseFirst)

		<-firstDone
		secondRes := <-secondDone
		if secondRes.apiErr != nil && secondRes.apiErr.code == contractv1.ErrorCodeDaemonRecovering {
			t.Fatalf("queued command answered daemon_recovering after enqueue: %+v", secondRes.apiErr)
		}
		if secondRes.apiErr != nil && secondRes.apiErr.code != contractv1.ErrorCodeInternal {
			t.Fatalf("queued command error code = %q, want internal", secondRes.apiErr.code)
		}
		if err := <-stopDone; err != nil {
			t.Fatalf("Stop: %v", err)
		}
		h.d = nil
	})
}

// Reads bypassing retry backoff: reads that would trigger due work respect the writer's
// timer-retry backoff so they cannot hammer a failing store.
func TestR5_ReadsRespectTimerRetryBackoff(t *testing.T) {
	var writeTxCount atomic.Int64
	h := newRegHarness(t, func(rh *regHarness) {
		rh.mutateD = func(d *Daemon) {
			d.txWrap = func(tx store.Tx) store.Tx {
				writeTxCount.Add(1)
				return tx
			}
		}
	})
	h.start()

	_, sec := h.openSession("faro", 10)
	st, rawL := h.submitLease(sec, map[string]any{
		"request_id": "exp-backoff", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit: %d %s", st, rawL)
	}
	lv, _ := contractv1.Decode("lease.schema.json", rawL)
	lid := string(lv.(*contractv1.LeaseView).LeaseID)

	// Fail the due-work commit on expiry -> writer enters 1 s backoff and health becomes failing.
	h.st.FailNextCommit(errors.New("failing disk"))
	h.clk.Advance(11 * time.Second)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if h.d.retryAtBootMs.Load() > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h.d.retryAtBootMs.Load() == 0 {
		t.Fatal("writer did not arm retry backoff after failed due-work commit")
	}

	// Issue repeated reads while inside the backoff window: store writes must NOT be attempted.
	beforeReads := writeTxCount.Load()
	for range 5 {
		_ = h.getStatus()
		_ = h.getHealth()
		if code, _ := h.doRaw(false, http.MethodGet, "/v1/metrics", "", nil, ""); code != http.StatusOK {
			t.Fatalf("metrics during backoff failed: %d", code)
		}
		_, _ = h.getLease(sec, lid)
	}
	if got := writeTxCount.Load() - beforeReads; got != 0 {
		t.Fatalf("reads triggered %d write transactions during retry backoff window, want 0", got)
	}

	// Once backoff elapses, due work succeeds and health returns to ok.
	h.clk.Advance(1 * time.Second)
	expiredView, _ := h.getLease(sec, lid)
	if expiredView.State != contractv1.LeaseStateExpired {
		t.Fatalf("lease state after backoff retry = %s, want expired", expiredView.State)
	}
	if hl := h.getHealth(); hl.Status != contractv1.HealthStatusOk {
		t.Fatalf("health after backoff recovery = %q, want ok", hl.Status)
	}
}

// Context cancellation: a cancelled request context does not mark the DB unwritable or change health.
func TestR5_CancelledContextDoesNotMarkDBUnwritable(t *testing.T) {
	var cancelTarget atomic.Pointer[context.CancelFunc]
	h := newRegHarness(t, func(rh *regHarness) {
		rh.mutateD = func(d *Daemon) {
			d.txWrap = func(tx store.Tx) store.Tx {
				return &countingTx{
					inner: tx,
					onBefore: func(op, query string) {
						if op == "exec" && strings.Contains(query, "INSERT INTO sessions") {
							if fn := cancelTarget.Swap(nil); fn != nil {
								(*fn)()
							}
						}
					},
				}
			}
		}
	})
	h.start()

	// 1. Pre-cancelled context on sendWriter.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	_ = h.d.sendWriter(preCtx, writerReq{
		kind:        cmdOpenSession,
		mem:         memSnapshot{totalMiB: 46080, availMiB: 40000},
		sessionOpen: contractv1.SessionOpen{Tenant: contractv1.TenantAdhoc, Holder: "pre-cancel", TTLS: 60},
		peerPID:     os.Getpid(),
	})
	if hl := h.getHealth(); hl.Status != contractv1.HealthStatusOk {
		t.Fatalf("health after pre-cancelled request = %+v, want ok", hl)
	}

	// 2. Context cancelled mid-transaction inside store.Write.
	midCtx, midCancel := context.WithCancel(context.Background())
	cancelTarget.Store(&midCancel)
	_ = h.d.sendWriter(midCtx, writerReq{
		kind:        cmdOpenSession,
		mem:         memSnapshot{totalMiB: 46080, availMiB: 40000},
		sessionOpen: contractv1.SessionOpen{Tenant: contractv1.TenantAdhoc, Holder: "mid-cancel", TTLS: 60},
		peerPID:     os.Getpid(),
	})
	midCancel()

	hl := h.getHealth()
	if hl.Status != contractv1.HealthStatusOk {
		t.Fatalf("health after mid-write context cancel = %+v, want status=ok", hl)
	}
	for _, chk := range hl.Checks {
		if chk.Check == contractv1.HealthChecksElemCheckDbWritable && chk.Result != contractv1.HealthChecksElemResultOk {
			t.Fatalf("db_writable check after context cancel = %q, want ok", chk.Result)
		}
	}
}

// NUL in holder: sessions.holder, leases.holder_label, and switches.note apply the same
// UTF-8 / NUL-safe DDL and contract rule as leases.request_id.
func TestR5_NULAndUnicodeInHolderAndLabels(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	for _, tc := range []struct {
		name   string
		holder string
	}{
		{"leading NUL with suffix", "\x00abc"},
		{"single NUL", "\x00"},
		{"200 multibyte CJK runes", strings.Repeat("界", 200)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := json.Marshal(map[string]any{"tenant": "adhoc", "holder": tc.holder, "ttl_s": 60})
			code, raw := h.doRaw(false, http.MethodPost, "/v1/sessions", "", b, "")
			if code != http.StatusCreated {
				t.Fatalf("open session holder=%q: HTTP %d %s", tc.holder, code, raw)
			}
			v, err := contractv1.Decode("session.schema.json", raw)
			if err != nil {
				t.Fatalf("decode session: %v", err)
			}
			sv := v.(*contractv1.SessionView)
			if string(sv.Holder) != tc.holder {
				t.Fatalf("round-trip holder = %q, want %q", sv.Holder, tc.holder)
			}

			// Also verify holder_label with NUL on a lease.
			st, lRaw := h.submitLease(string(*sv.Secret), map[string]any{
				"request_id":   "req-" + tc.name,
				"holder_label": "\x00lbl-" + tc.name,
				"class":        "work",
				"cpu_tokens":   1,
				"mem_mib":      0,
				"gpu":          "none",
			})
			if st != http.StatusCreated {
				t.Fatalf("submit lease with NUL holder_label: HTTP %d %s", st, lRaw)
			}
			lv, err := contractv1.Decode("lease.schema.json", lRaw)
			if err != nil {
				t.Fatalf("decode lease: %v", err)
			}
			if got := string(*lv.(*contractv1.LeaseView).Request.HolderLabel); got != "\x00lbl-"+tc.name {
				t.Fatalf("round-trip holder_label = %q", got)
			}
		})
	}

	// Switch note with leading NUL must also succeed.
	swBody, _ := json.Marshal(map[string]any{
		"key": "pause_bg", "value": 1, "actor": "cli", "reason_code": "test", "note": "\x00note",
	})
	code, raw := h.doRaw(true, http.MethodPost, "/v1/admin/switches", "", swBody, "")
	if code != http.StatusOK {
		t.Fatalf("set switch with NUL note: HTTP %d %s", code, raw)
	}
	if hl := h.getHealth(); hl.Status != contractv1.HealthStatusOk {
		t.Fatalf("health after NUL holder/label/note writes = %+v, want ok", hl)
	}
}

// Stop gives an empty 200: in-flight long-poll requests during Stop must get a defined 503
// with retry_after_s (or a closed connection), never an empty 200.
func TestR5_StopNeverReturnsEmpty200ForInFlightLongPoll(t *testing.T) {
	h := newRegHarness(t)
	h.start()

	_, sec := h.openSession("faro", 600)
	st, _ := h.submitLease(sec, map[string]any{
		"request_id": "fill", "class": "work", "cpu_tokens": 12, "mem_mib": 0, "gpu": "none",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit fill: %d", st)
	}
	st, rawQ := h.submitLease(sec, map[string]any{
		"request_id": "waiter", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
	})
	if st != http.StatusCreated {
		t.Fatalf("submit Q: %d %s", st, rawQ)
	}
	qv, _ := contractv1.Decode("lease.schema.json", rawQ)
	qid := string(qv.(*contractv1.LeaseView).LeaseID)
	qrev := qv.(*contractv1.LeaseView).Rev

	type pollResult struct {
		status int
		raw    []byte
		err    error
	}
	resCh := make(chan pollResult, 1)
	go func() {
		path := fmt.Sprintf("/v1/leases/%s?wait_s=60&since_rev=%d", qid, qrev)
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://hostres"+path, nil)
		req.Header.Set(contractHdr, contractVal)
		req.Header.Set("Authorization", "Bearer "+sec)
		resp, err := h.cli.Do(req)
		if err != nil {
			resCh <- pollResult{err: err}
			return
		}
		raw, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		resCh <- pollResult{status: resp.StatusCode, raw: raw, err: rerr}
	}()

	// Wait until the long-poll has registered its 60 s boot-clock timer.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.clk.mu.Lock()
		nTimers := len(h.clk.timers)
		h.clk.mu.Unlock()
		if nTimers >= 2 { // writer timer + long-poll timer
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.d.Stop(stopCtx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	h.d = nil

	select {
	case res := <-resCh:
		if res.err != nil {
			// A closed connection is an acceptable alternative to 503.
			return
		}
		if res.status == http.StatusOK && len(bytes.TrimSpace(res.raw)) == 0 {
			t.Fatal("in-flight long-poll received empty 200 OK during Stop")
		}
		if res.status != http.StatusServiceUnavailable {
			t.Fatalf("in-flight long-poll during Stop got HTTP %d %q, want 503", res.status, res.raw)
		}
		ev, err := contractv1.Decode("error.schema.json", res.raw)
		if err != nil {
			t.Fatalf("decode 503 error: %v\n%s", err, res.raw)
		}
		er := ev.(*contractv1.ErrorReply)
		if er.Code != contractv1.ErrorCodeDaemonRecovering || er.RetryAfterS == nil || *er.RetryAfterS < 1 {
			t.Fatalf("503 reply = %+v, want daemon_recovering with retry_after_s >= 1", er)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight long-poll did not complete during Stop")
	}
}
