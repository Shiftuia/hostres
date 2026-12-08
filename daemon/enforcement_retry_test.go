//go:build linux

package daemon

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
)

// failedLease is a granted lease whose slice correction was refused once while the daemon ran, so it is
// stored enforcement_failed with one enforcement_error, and the daemon is stopped. The slice stays active
// with the wrong CPU weight in both D-Bus and the kernel files.
type failedLease struct {
	h          *r6Harness
	sid, sec   string
	lid, slice string
}

// The weight two CPU tokens ask for, and the one the slice carries instead.
const (
	retryRightWeight = 200
	retryWrongWeight = 100
)

func newFailedLease(t *testing.T) *failedLease {
	t.Helper()
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	sid, sec := h.openClient(600)
	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "retry", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("grant: %d %v", code, lv)
	}
	f := &failedLease{h: h, sid: sid, sec: sec, lid: lv["lease_id"].(string)}
	f.slice = leaseSliceName(enum.ClassWork, f.lid)
	h.host.setSelfCgroup(f.slice)

	h.host.mu.Lock()
	h.host.setPropsErr[f.slice] = errors.New("org.freedesktop.DBus.Error.Timeout: refused")
	h.host.units[f.slice].cpuWeight = retryWrongWeight
	h.host.writeLimitsLocked(sliceRelPath(f.slice), retryWrongWeight, systemdUnsetUint64, systemdUnsetUint64)
	h.host.mu.Unlock()

	h.d.runPeriodicReinspectOnce()
	livewait.Until(t, "the refused correction flags the lease", func() bool {
		return f.leaseInt("enforcement_failed") == 1 && f.alerts() == 1
	})
	h.stop()
	return f
}

func (f *failedLease) leaseInt(column string) int64 {
	f.h.t.Helper()
	var v int64
	if err := f.readDB(func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT coalesce("+column+", 0) FROM leases WHERE id = ?", f.lid).Scan(&v)
	}); err != nil {
		f.h.t.Fatal(err)
	}
	return v
}

// alerts counts the enforcement_error events that name the lease.
func (f *failedLease) alerts() int64 {
	f.h.t.Helper()
	var n int64
	if err := f.readDB(func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT count(*) FROM events WHERE kind = 'enforcement_error' AND lease_id = ?", f.lid).Scan(&n)
	}); err != nil {
		f.h.t.Fatal(err)
	}
	return n
}

func (f *failedLease) epoch() int64 {
	f.h.t.Helper()
	var e int64
	if err := f.readDB(func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT max(epoch) FROM daemon_starts").Scan(&e)
	}); err != nil {
		f.h.t.Fatal(err)
	}
	return e
}

// readDB reads through the running daemon's store, or opens the database while the daemon is stopped.
func (f *failedLease) readDB(fn func(tx store.Tx) error) error {
	if f.h.st != nil {
		return f.h.st.Read(context.Background(), fn)
	}
	st, err := store.Open(context.Background(), f.h.dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	return st.Read(context.Background(), fn)
}

func (f *failedLease) setCalls() int {
	f.h.host.mu.Lock()
	defer f.h.host.mu.Unlock()
	return f.h.host.setPropsCalls[f.slice]
}

func (f *failedLease) accept() {
	f.h.host.mu.Lock()
	defer f.h.host.mu.Unlock()
	f.h.host.setPropsErr[f.slice] = nil
}

func (f *failedLease) unitWeight() uint64 {
	f.h.host.mu.Lock()
	defer f.h.host.mu.Unlock()
	return f.h.host.units[f.slice].cpuWeight
}

// start runs a new daemon start on the same boot and waits for reclaim_done.
func (f *failedLease) start() {
	f.h.t.Helper()
	f.h.stop()
	f.h.mustStartCgroup()
}

// tenMinutes moves the boot clock to the next 10 min live reconcile, heartbeating every 5 min so the
// session (ttl 600 s) outlives it.
func (f *failedLease) tenMinutes() {
	f.h.t.Helper()
	for range 2 {
		if code, raw := f.h.doRaw(false, http.MethodPost, "/v1/sessions/"+f.sid+"/heartbeat", f.sec, []byte(`{}`), ""); code != http.StatusOK {
			f.h.t.Fatalf("heartbeat: %d %s", code, raw)
		}
		f.h.clk.Advance(5 * time.Minute)
	}
}

// extraPasses runs the passes that must not retry a refused correction: the 10 s tick and live reconciles
// triggered outside the 10 min schedule (a failed preparation, a watcher hint, a stale verification).
func (f *failedLease) extraPasses() {
	f.h.d.runPeriodicReinspectOnce()
	f.h.d.runLiveReconcileOnce()
	f.h.d.runLiveReconcileOnce()
	f.h.d.runPeriodicReinspectOnce()
}

func (f *failedLease) wantConfirm(want int) {
	f.h.t.Helper()
	var code int
	var body map[string]any
	livewait.Until(f.h.t, "confirm answers "+http.StatusText(want), func() bool {
		code, body = f.h.confirmLeaseJSON(f.lid)
		return code == want
	})
	if code != want {
		f.h.t.Fatalf("confirm = %d %v, want %d", code, body, want)
	}
}

func (f *failedLease) wantStillFailed(when string) {
	f.h.t.Helper()
	if got := f.leaseInt("enforcement_failed"); got != 1 {
		f.h.t.Errorf("%s: enforcement_failed = %d, want 1", when, got)
	}
	if got := f.leaseInt("verified_epoch"); got != 0 {
		f.h.t.Errorf("%s: verified_epoch = %d, want NULL", when, got)
	}
	if code, body := f.h.confirmLeaseJSON(f.lid); code != http.StatusServiceUnavailable {
		f.h.t.Errorf("%s: confirm = %d %v, want 503", when, code, body)
	}
	if n := f.alerts(); n != 1 {
		f.h.t.Errorf("%s: %d enforcement_error alerts for the lease, want the first one only", when, n)
	}
}

// A lease flagged enforcement_failed by a transient D-Bus error is corrected by the next daemon start
// (phase B) once systemd accepts the properties: verified in that start, flag cleared, confirm 200, and
// no new alert.
func TestEnforcementFailedLeaseIsCorrectedOnRestart(t *testing.T) {
	f := newFailedLease(t)
	before := f.setCalls()
	f.accept()

	f.start()
	if n := f.setCalls() - before; n != 1 {
		t.Fatalf("phase B made %d SetUnitProperties calls for the failed lease, want 1", n)
	}
	if w := f.unitWeight(); w != retryRightWeight {
		t.Errorf("slice CPUWeight = %d after the restart, want %d", w, retryRightWeight)
	}
	if got := f.leaseInt("enforcement_failed"); got != 0 {
		t.Errorf("enforcement_failed = %d after the corrected restart, want 0", got)
	}
	if got, ep := f.leaseInt("verified_epoch"), f.epoch(); got != ep {
		t.Errorf("verified_epoch = %d after the corrected restart, want this start's epoch %d", got, ep)
	}
	f.wantConfirm(http.StatusOK)
	if n := f.alerts(); n != 1 {
		t.Errorf("%d enforcement_error alerts for the lease after the correction, want the first one only", n)
	}
	f.extraPasses()
	if n := f.setCalls() - before; n != 1 {
		t.Errorf("%d SetUnitProperties calls after the lease was verified, want 1", n)
	}
}

// While systemd keeps refusing, the failed lease gets exactly one correction per daemon start and one per
// 10 min live reconcile, never one from the 10 s tick or a triggered reconcile, and no new alert; the next
// 10 min reconcile after systemd accepts verifies it.
func TestEnforcementFailedLeaseRetriesOncePerStartAndTenMinuteReconcile(t *testing.T) {
	f := newFailedLease(t)
	before := f.setCalls()
	attempts := func() int { return f.setCalls() - before }

	f.start()
	if n := attempts(); n != 1 {
		t.Fatalf("phase B made %d SetUnitProperties calls for the failed lease, want 1", n)
	}
	f.extraPasses()
	if n := attempts(); n != 1 {
		t.Fatalf("%d SetUnitProperties calls after the 10 s tick and triggered reconciles, want the start's one", n)
	}
	f.wantStillFailed("first restart")

	f.start()
	if n := attempts(); n != 2 {
		t.Fatalf("%d SetUnitProperties calls after a second restart, want one per start (2)", n)
	}
	f.extraPasses()
	if n := attempts(); n != 2 {
		t.Fatalf("%d SetUnitProperties calls after the second start's extra passes, want 2", n)
	}
	f.wantStillFailed("second restart")

	f.tenMinutes()
	livewait.Until(t, "the 10 min live reconcile retries the correction", func() bool { return attempts() >= 3 })
	f.extraPasses()
	if n := attempts(); n != 3 {
		t.Fatalf("%d SetUnitProperties calls after the 10 min reconcile, want one more (3)", n)
	}
	f.wantStillFailed("10 min reconcile")

	f.accept()
	f.tenMinutes()
	livewait.Until(t, "the next 10 min reconcile clears enforcement_failed", func() bool {
		return f.leaseInt("enforcement_failed") == 0
	})
	if got, ep := f.leaseInt("verified_epoch"), f.epoch(); got != ep {
		t.Errorf("verified_epoch = %d after the accepted correction, want this start's epoch %d", got, ep)
	}
	if w := f.unitWeight(); w != retryRightWeight {
		t.Errorf("slice CPUWeight = %d after the accepted correction, want %d", w, retryRightWeight)
	}
	f.wantConfirm(http.StatusOK)
	if n := attempts(); n != 4 {
		t.Errorf("%d SetUnitProperties calls in all, want 4 (two starts, two 10 min reconciles)", n)
	}
	if n := f.alerts(); n != 1 {
		t.Errorf("%d enforcement_error alerts for the lease, want the first one only", n)
	}
}
