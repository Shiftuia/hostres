package acceptance_test

// Tests of the Go client package (docs/client-integration.md §5) against the in-process slots daemon: typed
// errors that map to the contract error codes, replay idempotency and cancel by request, waiting, resuming a
// session after a restart, and event-cursor resume across a daemon restart and across a DB restore (a new
// instance_id forces a resync). Spec: FR-96, ADR-0001 §14 (G-13), docs/client-integration.md §0 and §5.

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/contractv1"
)

func newClient(t testing.TB, h *harness) *client.Client {
	t.Helper()
	c, err := client.New(client.Options{Endpoint: h.endpoint(), Clock: h.clk})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c
}

// ctxT gives a client call a real-time context that is a hang guard only. It outlasts livenessLimit, so a
// stalled driver fails with its ledger state, not with the call's context error (step 3j).
func ctxT(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*livenessLimit)
	t.Cleanup(cancel)
	return ctx
}

func openFaro(t testing.TB, c *client.Client, ttl int) *client.Session {
	t.Helper()
	tok := contractv1.Secret(tenantTokens["faro"])
	s, err := c.OpenSession(ctxT(t), contractv1.SessionOpen{Tenant: contractv1.TenantFaro, Holder: "faro", TTLS: ttl, TenantToken: &tok})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	return s
}

func work(id string, cpu int) contractv1.LeaseRequest {
	return contractv1.LeaseRequest{RequestID: contractv1.RequestID(id), Class: contractv1.ClassWork, CPUTokens: cpu, GPU: contractv1.GPUNone}
}

func asError(t testing.TB, err error, code contractv1.ErrorCode) *client.Error {
	t.Helper()
	var e *client.Error
	if !errors.As(err, &e) {
		t.Fatalf("error %v (%T) is not a *client.Error", err, err)
	}
	if e.Code != code {
		t.Fatalf("client.Error code %q, want %q (%v)", e.Code, code, err)
	}
	return e
}

// wantCode is asError for call sites that need only the check, not the fields (R4-26: no unchecked returns).
func wantCode(t testing.TB, err error, code contractv1.ErrorCode) {
	t.Helper()
	_ = asError(t, err, code)
}

func intp(v int) *int { return &v }

// TestClientSessionAndLease: open, submit, env, release, final usage, close; status, metrics and health decode.
// Spec: FR-96, FR-44; docs/client-integration.md §5.
func TestClientSessionAndLease(t *testing.T) {
	h := newHarness(t)
	c := newClient(t, h)
	ctx := ctxT(t)
	s := openFaro(t, c, 300)
	if s.ID() == uuid.Nil || len(s.Secret()) < 32 {
		t.Fatalf("session id %v / secret %q", s.ID(), s.Secret())
	}
	l, err := s.Submit(ctx, work("c1", 2))
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if l.View().State != contractv1.LeaseStateGranted || l.Seq() < 1 || l.ID().String() != string(l.View().LeaseID) {
		t.Fatalf("lease %+v", l.View())
	}
	env := l.Env()
	for _, kv := range []string{"HOSTRES_LEASE=" + l.ID().String(), "HOSTRES_CPU=2", "HOSTRES_MEM_MIB=0", "HOSTRES_GPU=none",
		"HOSTRES_ENDPOINT=" + h.endpoint(), "OMP_NUM_THREADS=2"} {
		if !slices.Contains(env, kv) {
			t.Fatalf("Env() %v lacks %s", env, kv)
		}
	}
	h.clk.Advance(3 * time.Second)
	rc, err := l.Release(ctx, contractv1.OutcomeSuccess)
	if err != nil || rc.State != contractv1.ReleaseReceiptStateReleased || rc.Replay {
		t.Fatalf("Release: %+v, %v", rc, err)
	}
	u, err := l.FinalUsage(ctx)
	if err != nil || u.Measured || u.WallMs != 3000 {
		t.Fatalf("FinalUsage: %+v, %v", u, err)
	}
	if st, err := c.Status(ctx); err != nil || st.Mode != contractv1.ModeSlots {
		t.Fatalf("Status: %+v, %v", st, err)
	}
	if m, err := c.Metrics(ctx); err != nil || m.Classes.Work.Granted != 1 {
		t.Fatalf("Metrics: %+v, %v", m, err)
	}
	if hl, err := c.Health(ctx); err != nil || hl.Status != "ok" {
		t.Fatalf("Health: %+v, %v", hl, err)
	}
	if err := s.Close(ctx, contractv1.OutcomeSuccess); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestClientTypedErrors: every non-2xx reply surfaces as a *client.Error with the reply's code and tombstone
// fields; the sentinels match with errors.Is. Spec: docs/client-integration.md §5 (Error, Err*); FR-96.
func TestClientTypedErrors(t *testing.T) {
	h := newHarness(t)
	c := newClient(t, h)
	ctx := ctxT(t)
	s := openFaro(t, c, 300)

	_, err := s.Submit(ctx, work("big", 13))
	e := asError(t, err, contractv1.ErrorCodeLeaseRejected)
	if e.EndReason != contractv1.EndReasonInfeasible || e.LeaseState != contractv1.LeaseStateRejected || e.LeaseID == uuid.Nil {
		t.Fatalf("lease_rejected fields: %+v", e)
	}

	if _, err := s.Submit(ctx, work("k", 1)); err != nil {
		t.Fatal(err)
	}
	_, err = s.Submit(ctx, work("k", 2))
	wantCode(t, err, contractv1.ErrorCodeIdempotencyConflict)

	_, err = c.Reader(s.ID(), s.Secret()).ByRequest(ctx, "never")
	if !errors.Is(err, client.ErrUnknownLease) {
		t.Fatalf("ByRequest of an unknown key: %v, want ErrUnknownLease", err)
	}
	wantCode(t, err, contractv1.ErrorCodeUnknownLease)

	blocker, err := s.Submit(ctx, work("fill", 11))
	if err != nil {
		t.Fatal(err)
	}
	try := work("try", 2)
	try.WaitTimeoutS = intp(0)
	to, err := s.Submit(ctx, try)
	if err != nil || to.View().State != contractv1.LeaseStateTimedOut {
		t.Fatalf("try once behind a full host: %+v, %v", to, err)
	}
	if err := to.Wait(ctx); !errors.Is(err, client.ErrWaitTimeout) {
		t.Fatalf("Wait on a timed_out lease: %v, want ErrWaitTimeout", err)
	}
	try2 := work("try2", 2)
	try2.WaitTimeoutS = intp(0)
	if _, err := s.Acquire(ctx, try2); !errors.Is(err, client.ErrWaitTimeout) {
		t.Fatalf("Acquire of a try-once request behind a full host: %v, want ErrWaitTimeout", err)
	}
	_, err = to.Release(ctx, contractv1.OutcomeAbandoned)
	e = asError(t, err, contractv1.ErrorCodeLeaseTimedOut)
	if e.LeaseID != to.ID() || e.LeaseState != contractv1.LeaseStateTimedOut || e.EndReason != contractv1.EndReasonWaitTimeout {
		t.Fatalf("tombstone fields: %+v", e)
	}

	if _, err := blocker.Release(ctx, contractv1.OutcomeSuccess); err != nil {
		t.Fatal(err)
	}
	_, err = c.Confirm(ctx, blocker.ID())
	wantCode(t, err, contractv1.ErrorCodeLeaseReleased)

	bad := contractv1.Secret(strings32('b'))
	_, err = c.OpenSession(ctx, contractv1.SessionOpen{Tenant: contractv1.TenantFaro, Holder: "faro", TenantToken: &bad})
	wantCode(t, err, contractv1.ErrorCodeUnauthorized)

	if err := s.Close(ctx, contractv1.OutcomeSuccess); err != nil {
		t.Fatal(err)
	}
	_, err = c.ResumeSession(ctx, s.ID(), s.Secret())
	if !errors.Is(err, client.ErrSessionEnded) {
		t.Fatalf("ResumeSession of a closed session: %v, want ErrSessionEnded", err)
	}
	wantCode(t, err, contractv1.ErrorCodeSessionEnded)
}

// TestClientReplayAndCancelByRequest: Submit of a stored request is idempotent (same lease id and seq); Cancel
// replays and releases with abandoned, and a repeat answers replay=true; a later Submit gets the terminal view.
// Spec: ADR-0001 §2 (X-2, X-12); FR-10, FR-15, FR-24; S-5a through the client.
func TestClientReplayAndCancelByRequest(t *testing.T) {
	h := newHarness(t)
	c := newClient(t, h)
	ctx := ctxT(t)
	s := openFaro(t, c, 300)
	if _, err := s.Submit(ctx, work("fill", 12)); err != nil {
		t.Fatal(err)
	}
	req := work("cmd-1", 2)
	l1, err := s.Submit(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	l2, err := s.Submit(ctx, req)
	if err != nil || l2.ID() != l1.ID() || l2.Seq() != l1.Seq() || l2.View().State != contractv1.LeaseStateQueued {
		t.Fatalf("replay: %+v, %v", l2, err)
	}
	rc, err := s.Cancel(ctx, req)
	if err != nil || rc.State != contractv1.ReleaseReceiptStateCancelled || rc.EndReason != "client_cancel" ||
		rc.Outcome != contractv1.OutcomeAbandoned || rc.Replay {
		t.Fatalf("Cancel: %+v, %v", rc, err)
	}
	rc2, err := s.Cancel(ctx, req)
	if err != nil || !rc2.Replay || rc2.State != contractv1.ReleaseReceiptStateCancelled {
		t.Fatalf("repeated Cancel: %+v, %v", rc2, err)
	}
	l3, err := s.Submit(ctx, req)
	if err != nil || l3.ID() != l1.ID() || l3.View().State != contractv1.LeaseStateCancelled {
		t.Fatalf("delayed Submit after the cancel: %+v, %v", l3, err)
	}
	never := work("never-submitted", 2) // cancel by request when the submit never landed
	rc3, err := s.Cancel(ctx, never)
	if err != nil || rc3.State != contractv1.ReleaseReceiptStateCancelled {
		t.Fatalf("Cancel of a request that never landed: %+v, %v", rc3, err)
	}
	if n := h.dbInt("SELECT count(*) FROM leases WHERE session_id = ? AND request_id = ?", s.ID().String(), "cmd-1"); n != 1 {
		t.Fatalf("%d rows for cmd-1, want 1", n)
	}
}

// TestClientAcquireWaitsForTheGrant: Acquire = Submit + long-poll; it returns once the lease is granted.
// Spec: docs/client-integration.md §5 (Acquire, Wait); FR-22, FR-33, FR-34.
func TestClientAcquireWaitsForTheGrant(t *testing.T) {
	h := newHarness(t)
	c := newClient(t, h)
	ctx := ctxT(t)
	s := openFaro(t, c, 300)
	fill, err := s.Submit(ctx, work("fill", 12))
	if err != nil {
		t.Fatal(err)
	}
	type res struct {
		l   *client.Lease
		err error
	}
	done := make(chan res, 1)
	go func() { l, err := s.Acquire(ctx, work("A", 4)); done <- res{l, err} }()
	select {
	case r := <-done: // a negative window: it can only catch an early return, never fail a correct Acquire
		t.Fatalf("Acquire returned while the host is full: %+v, %v", r.l, r.err)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := fill.Release(ctx, contractv1.OutcomeSuccess); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil || r.l.View().State != contractv1.LeaseStateGranted {
			t.Fatalf("Acquire: %+v, %v", r.l, r.err)
		}
	case <-time.After(livenessLimit):
		t.Fatal("Acquire did not return after the grant")
	}
}

// TestClientResumeSessionAfterRestart: a client that stored its session id and secret resumes after a daemon
// restart with a heartbeat; its lease is unchanged. Spec: ADR-0001 §2 (H-7), §8; FR-6, FR-60.
func TestClientResumeSessionAfterRestart(t *testing.T) {
	h := newHarness(t)
	c := newClient(t, h)
	ctx := ctxT(t)
	s := openFaro(t, c, 300)
	l, err := s.Submit(ctx, work("r", 2))
	if err != nil {
		t.Fatal(err)
	}
	h.restart(2 * time.Second)
	s2, err := c.ResumeSession(ctx, s.ID(), s.Secret())
	if err != nil || s2.ID() != s.ID() {
		t.Fatalf("ResumeSession: %v", err)
	}
	v, err := c.Reader(s.ID(), s.Secret()).Lease(ctx, l.ID())
	if err != nil || v.State != contractv1.LeaseStateGranted || v.Rev != l.View().Rev {
		t.Fatalf("lease after the restart: %+v, %v", v, err)
	}
}

// TestClientUnavailable: connect failures, and 503 daemon_recovering for longer than 30 s, are ErrUnavailable;
// a 503 that clears within 30 s is retried transparently. Waits run on Options.Clock.
// Spec: docs/client-integration.md §0 ("Unreachable", 503 rule); FR-63.
func TestClientUnavailable(t *testing.T) {
	t.Run("no daemon at the endpoint", func(t *testing.T) {
		clk := newFakeClock()
		c, err := client.New(client.Options{Endpoint: "unix://" + filepath.Join(shortDir(t), "none.sock"), Clock: clk.as(clientOwner)})
		if err != nil {
			t.Fatal(err)
		}
		d := newDriver(t, clk, false) // no daemon, so no reply: each connect backoff is driven to its deadline
		d.start(func() error { _, err := c.Health(ctxT(t)); return err })
		d.until(nil)
		if err := d.wait(); !errors.Is(err, client.ErrUnavailable) {
			t.Fatalf("Health with no daemon: %v, want ErrUnavailable", err)
		}
	})
	t.Run("503 for more than 30 s", func(t *testing.T) {
		h := newStoppedHarness(t)
		h.holdPhaseA()
		c, _ := newDrivenClient(t, h)
		d := newDriver(t, h.clk, true)
		d.start(func() error { _, err := c.Health(ctxT(t)); return err })
		d.until(nil)
		if err := d.wait(); !errors.Is(err, client.ErrUnavailable) {
			t.Fatalf("Health while phase A is held: %v, want ErrUnavailable", err)
		}
		h.releasePhaseA()
	})
	t.Run("503 that clears", func(t *testing.T) {
		h := newStoppedHarness(t)
		h.holdPhaseA()
		c, p := newDrivenClient(t, h)
		d := newDriver(t, h.clk, true)
		d.start(func() error { _, err := c.Health(ctxT(t)); return err })
		// Phase A commits while the client waits out its first 503, well inside the 30 s.
		if d.until(func() bool { return len(p.requests("GET", "/v1/health")) >= 1 }) {
			t.Fatalf("Health returned while phase A was held: %v", d.result)
		}
		h.releasePhaseA()
		d.until(nil)
		if err := d.wait(); err != nil {
			t.Fatalf("Health after phase A committed: %v", err)
		}
	})
}

// newDrivenClient gives a client that reaches the daemon through faultProxy on the client view of the fake
// clock, so a driver can tell when it is quiescent (README "Deterministic time").
func newDrivenClient(t *testing.T, h *harness) (*client.Client, *faultProxy) {
	t.Helper()
	p := newProxy(t, h)
	c, err := client.New(client.Options{Endpoint: p.endpoint(), Clock: h.clk.as(clientOwner)})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c, p
}

// collect reads the client's event channel until it has an event with seq ≥ until; it fails on an error.
func collect(t testing.TB, evs <-chan contractv1.EventRecord, errs <-chan error, until int64) []contractv1.EventRecord {
	t.Helper()
	var out []contractv1.EventRecord
	timeout := time.After(livenessLimit)
	for {
		select {
		case ev, ok := <-evs:
			if !ok {
				t.Fatalf("event channel closed after %d events (want seq %d)", len(out), until)
			}
			if n := len(out); n > 0 && ev.Seq <= out[n-1].Seq {
				t.Fatalf("event seq %d after %d", ev.Seq, out[n-1].Seq)
			}
			out = append(out, ev)
			if int64(ev.Seq) >= until {
				return out
			}
		case err := <-errs:
			if err != nil {
				t.Fatalf("event stream error: %v", err)
			}
		case <-timeout:
			t.Fatalf("no event with seq %d within %v (%d read)", until, livenessLimit, len(out))
		}
	}
}

func cursorOf(t testing.TB, ev contractv1.EventRecord) client.Cursor {
	t.Helper()
	id, err := uuid.Parse(string(ev.InstanceID))
	if err != nil {
		t.Fatal(err)
	}
	return client.Cursor{Instance: id, Seq: int64(ev.Seq)}
}

// TestClientCursorResumesAcrossRestart: the cursor (instance_id, seq) of the last imported event resumes the
// stream after a daemon restart, with no gap and no repeat. Spec: ADR-0001 §14 (G-13); FR-86, FR-9.
func TestClientCursorResumesAcrossRestart(t *testing.T) {
	h := newHarness(t)
	c := newClient(t, h)
	s := openFaro(t, c, 300)
	l, err := s.Submit(ctxT(t), work("x", 1))
	if err != nil {
		t.Fatal(err)
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	evs, errs := c.Events(ctx1, client.Cursor{})
	first := collect(t, evs, errs, h.maxEventSeq())
	cancel1()
	cur := cursorOf(t, first[len(first)-1])

	h.restart(time.Second)
	if _, err := l.Release(ctxT(t), contractv1.OutcomeSuccess); err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	evs, errs = c.Events(ctx2, cur)
	second := collect(t, evs, errs, h.maxEventSeq())
	if second[0].Kind != contractv1.KindDaemonStarted || second[0].InstanceID == first[0].InstanceID || int64(second[0].Seq) <= cur.Seq {
		t.Fatalf("resumed stream starts with %s seq %d instance %s", second[0].Kind, second[0].Seq, second[0].InstanceID)
	}
	all := append(slices.Clone(first), second...)
	if got, want := len(all), int(h.dbInt("SELECT count(*) FROM events")); got != want {
		t.Fatalf("imported %d events across the restart, the database holds %d", got, want)
	}
}

// TestClientCursorUnknownAfterRestore: after the DB is restored from a backup that predates the client's
// cursor, the daemon has a new instance_id and answers cursor_unknown even where the cursor's seq now exists
// (written by the new instance); the client surfaces ErrCursorUnknown and resyncs from Cursor{}, deduplicating
// on (host_id, event_id). Spec: ADR-0001 §9 ("DB restored from backup"), §14 (G-13); FR-86; error/cursor-unknown.
func TestClientCursorUnknownAfterRestore(t *testing.T) {
	h := newHarness(t)
	c := newClient(t, h)
	s := openFaro(t, c, 600)
	if _, err := s.Submit(ctxT(t), work("before-backup", 1)); err != nil {
		t.Fatal(err)
	}
	h.stop()
	backup := copyDBFiles(t, h.dbPath, t.TempDir())
	h.start()
	for i := range 3 { // events the backup will not have
		l, err := s.Submit(ctxT(t), work("after-backup-"+string(rune('a'+i)), 1))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := l.Release(ctxT(t), contractv1.OutcomeSuccess); err != nil {
			t.Fatal(err)
		}
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	evs, errs := c.Events(ctx1, client.Cursor{})
	imported := collect(t, evs, errs, h.maxEventSeq())
	cancel1()
	cur := cursorOf(t, imported[len(imported)-1])

	h.stop()
	restoreDBFiles(t, backup, h.dbPath)
	h.start()
	for h.maxEventSeq() <= cur.Seq { // the restored DB reuses seq values under the new instance
		r := h.do(clientSocket, "POST", "/v1/sessions", "", "session-open.schema.json",
			map[string]any{"tenant": "adhoc", "holder": "filler"}, "session.schema.json")
		ok2xx(t, r, "filler session")
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	evs, errs = c.Events(ctx2, cur)
	select {
	case err := <-errs:
		if !errors.Is(err, client.ErrCursorUnknown) {
			t.Fatalf("resume on a restored DB: %v, want ErrCursorUnknown", err)
		}
	case ev, ok := <-evs:
		if ok {
			t.Fatalf("resume on a restored DB delivered event seq %d (%s) instead of ErrCursorUnknown", ev.Seq, ev.Kind)
		}
		if err := <-errs; !errors.Is(err, client.ErrCursorUnknown) {
			t.Fatalf("resume on a restored DB: %v, want ErrCursorUnknown", err)
		}
	case <-time.After(livenessLimit):
		t.Fatal("no answer to a cursor from a newer instance")
	}
	cancel2()

	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	evs, errs = c.Events(ctx3, client.Cursor{})
	resync := collect(t, evs, errs, h.maxEventSeq())
	seen := map[string]bool{}
	for _, ev := range imported {
		seen[string(ev.HostID)+"/"+string(ev.EventID)] = true
	}
	fresh := 0
	for _, ev := range resync {
		if !seen[string(ev.HostID)+"/"+string(ev.EventID)] {
			fresh++
		}
	}
	if fresh == 0 || fresh == len(resync) {
		t.Fatalf("resync: %d of %d events new; want the backup's events deduplicated and the new instance's kept", fresh, len(resync))
	}
	if string(resync[len(resync)-1].InstanceID) == cur.Instance.String() {
		t.Fatal("the restored daemon reused the pre-restore instance_id")
	}
}

func copyDBFiles(t testing.TB, dbPath, dir string) string {
	t.Helper()
	dst := filepath.Join(dir, filepath.Base(dbPath))
	for _, suffix := range []string{"", "-wal", "-shm"} {
		copyFile(t, dbPath+suffix, dst+suffix)
	}
	return dst
}

func restoreDBFiles(t testing.TB, backup, dbPath string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(dbPath + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		copyFile(t, backup+suffix, dbPath+suffix)
	}
}

func copyFile(t testing.TB, src, dst string) {
	t.Helper()
	in, err := os.Open(src)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestClientProjectionReadsTheViewOnATrigger: S-11 step 4. A client that keeps a lease projection gets
// lease_expired from the stream, reads GET /v1/leases/L and stores rev and confirmed_at from the view; the event
// payload has neither. Spec: ADR-0001 §14; FR-26; contracts/README.md ("a lease transition event is a trigger").
func TestClientProjectionReadsTheViewOnATrigger(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 60)
	L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
	if r := h.confirm(L); r.status != 200 {
		t.Fatalf("confirm: %v", r)
	}
	c := newClient(t, h)
	seq := h.maxEventSeq()
	inst, err := uuid.Parse(h.instance())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	evs, errs := c.Events(ctx, client.Cursor{Instance: inst, Seq: seq})
	h.clk.Advance(61 * time.Second)
	_ = h.status()
	var got *contractv1.EventRecord
	for _, ev := range collect(t, evs, errs, h.maxEventSeq()) {
		if ev.Kind == contractv1.KindLeaseExpired && ev.LeaseID != nil && string(*ev.LeaseID) == L {
			got = &ev
		}
	}
	if got == nil {
		t.Fatal("no lease_expired for L on the stream")
	}
	for _, k := range []string{"rev", "confirmed_at"} {
		if _, ok := got.Payload[k]; ok {
			t.Fatalf("lease_expired payload carries %s; transition events are triggers only", k)
		}
	}
	v, err := c.Reader(uuid.MustParse(f.id), f.secret).Lease(ctxT(t), uuid.MustParse(L))
	if err != nil || v.State != contractv1.LeaseStateExpired || v.Rev < 2 || v.ConfirmedAt == nil || v.Usage == nil {
		t.Fatalf("view read on the trigger: %+v, %v", v, err)
	}
}

// TestClientInheritedCovers: Inherited reads HOSTRES_* from the environment; Covers compares a request with the
// inherited lease on cpu, memory and GPU, so a nested holder decides without a daemon call (no child leases).
// Spec: ADR-0001 §2 (X-4, G-11); FR-19, FR-47; docs/client-integration.md §5 (Inherited).
func TestClientInheritedCovers(t *testing.T) {
	t.Setenv("HOSTRES_LEASE", "0193a6f2-5555-7aaa-8bbb-ccccdddd0005")
	t.Setenv("HOSTRES_CPU", "8")
	t.Setenv("HOSTRES_MEM_MIB", "0")
	t.Setenv("HOSTRES_GPU", "none")
	il, ok := client.Inherited()
	if !ok {
		t.Fatal("Inherited() found no lease in the environment")
	}
	gpu := work("g", 8)
	gpu.GPU = contractv1.GPUExclusive
	mem := work("m", 1)
	mem.MemMiB = 1
	for _, c := range []struct {
		req  contractv1.LeaseRequest
		want bool
	}{{work("a", 8), true}, {work("b", 9), false}, {mem, false}, {gpu, false}} {
		if got := il.Covers(c.req); got != c.want {
			t.Errorf("Covers(%+v) = %v, want %v (S-1 step 3: a GPU request under a lease without GPU is not covered)", c.req, got, c.want)
		}
	}
	t.Setenv("HOSTRES_GPU", "exclusive")
	t.Setenv("HOSTRES_MEM_MIB", "6144")
	il, _ = client.Inherited()
	full := contractv1.LeaseRequest{RequestID: "v", Class: contractv1.ClassInteractive, CPUTokens: 6, MemMiB: 6144, GPU: contractv1.GPUExclusive}
	if !il.Covers(full) {
		t.Error("S-1b: a request within the inherited lease on every kind is covered")
	}
	if err := os.Unsetenv("HOSTRES_LEASE"); err != nil {
		t.Fatal(err)
	}
	if _, ok := client.Inherited(); ok {
		t.Error("Inherited() without HOSTRES_LEASE reported a lease")
	}
}

// TestClientAdmin: SetSwitch and Revoke on admin.sock. Spec: docs/client-integration.md §5 (Admin); FR-70,
// FR-73, FR-74.
func TestClientAdmin(t *testing.T) {
	h := newHarness(t)
	a, err := client.NewAdmin(client.Options{Endpoint: "unix://" + h.adminSock(), Clock: h.clk})
	if err != nil {
		t.Fatal(err)
	}
	ctx := ctxT(t)
	rec, err := a.SetSwitch(ctx, contractv1.SwitchSet{Key: contractv1.SwitchKeyPauseWork, Value: 1, Actor: contractv1.ActorCli,
		ReasonCode: contractv1.ReasonCodeTest})
	if err != nil || rec.Source != "row" || rec.Value != 1 {
		t.Fatalf("SetSwitch: %+v, %v", rec, err)
	}
	f := h.open("faro", 600)
	Q := str(t, h.submitOK(f, leaseReq("Q", "work", 1, 0, "none")), "lease_id")
	v, err := a.Revoke(ctx, uuid.MustParse(Q), contractv1.RevokeRequest{Actor: contractv1.ActorCli, ReasonCode: contractv1.ReasonCodeTest})
	if err != nil || v.State != contractv1.LeaseStateRevoked {
		t.Fatalf("Revoke: %+v, %v", v, err)
	}
	_, err = a.Revoke(ctx, uuid.MustParse(Q), contractv1.RevokeRequest{Actor: contractv1.ActorCli, ReasonCode: contractv1.ReasonCodeTest})
	wantCode(t, err, contractv1.ErrorCodeLeaseRevoked)
}
