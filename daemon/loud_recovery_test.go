//go:build linux

package daemon

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

// failReadTx fails every read whose SQL names marker while armed, with an SQLite error that is not
// sql.ErrNoRows (a missing table stands in for an I/O error). fired records that a read was failed.
type failReadTx struct {
	store.Tx
	marker string
	armed  *atomic.Bool
	fired  *atomic.Bool
}

const injectedReadFailure = "SELECT 1 FROM injected_read_failure"

func (t failReadTx) hit(query string) bool {
	if t.armed.Load() && strings.Contains(query, t.marker) {
		t.fired.Store(true)
		return true
	}
	return false
}

func (t failReadTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if t.hit(query) {
		return t.Tx.QueryRowContext(ctx, injectedReadFailure)
	}
	return t.Tx.QueryRowContext(ctx, query, args...)
}

func (t failReadTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if t.hit(query) {
		return t.Tx.QueryContext(ctx, injectedReadFailure)
	}
	return t.Tx.QueryContext(ctx, query, args...)
}

// failReads wraps every write transaction of the next daemon the harness starts.
func failReads(h *r6Harness, marker string, armed, fired *atomic.Bool) {
	h.mutateD = func(d *Daemon) {
		d.txWrap = func(tx store.Tx) store.Tx {
			return failReadTx{Tx: tx, marker: marker, armed: armed, fired: fired}
		}
	}
}

// loudDrain grants a 1-token lease, holds it heldFor, populates its slice and releases it, so it drains.
func loudDrain(t *testing.T, h *r6Harness, heldFor time.Duration) (secret, id string) {
	t.Helper()
	_, secret = h.openClient(600)
	code, lv := h.submitLeaseJSON(secret, map[string]any{
		"request_id": "loud", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("submit: %d %v, want a grant", code, lv)
	}
	id = lv["lease_id"].(string)
	h.host.setPopulated(leaseSliceName(enum.ClassWork, id), true, false)
	h.clk.Advance(heldFor)
	if code, rv := h.releaseLeaseJSON(secret, id, "success"); code != http.StatusOK || rv["state"] != "draining" {
		t.Fatalf("release: %d %v, want draining", code, rv)
	}
	return secret, id
}

// dbCount counts rows in the stored database; the daemon may be stopped.
func dbCount(t *testing.T, h *r6Harness, query string, args ...any) int {
	t.Helper()
	st := h.st
	if st == nil {
		var err error
		if st, err = store.Open(context.Background(), h.dbPath); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
	}
	var n int
	if err := st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), query, args...).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

func zombieCount(t *testing.T, h *r6Harness, id string) int {
	t.Helper()
	return dbCount(t, h, `SELECT count(*) FROM events WHERE kind = 'lease_zombie' AND lease_id = ?`, id)
}

// wantFailedStart: a start whose phase A met the injected read error exits with it and commits nothing.
func wantFailedStart(t *testing.T, h *r6Harness, err error, startsBefore int) {
	t.Helper()
	if err == nil {
		t.Fatal("the start went on after the injected read error, want phase A to fail with it")
	}
	if !strings.Contains(err.Error(), "injected_read_failure") {
		t.Fatalf("start error = %v, want the injected read error", err)
	}
	if got := dbCount(t, h, `SELECT count(*) FROM events WHERE kind = 'daemon_started'`); got != startsBefore {
		t.Fatalf("daemon_started events %d after the failed start, want %d (phase A rolls back)", got, startsBefore)
	}
}

// wantFailedRelease: a release whose write met the injected read error answers 500 internal and commits nothing.
func wantFailedRelease(t *testing.T, h *r6Harness, code int, body map[string]any, id string) {
	t.Helper()
	if code != http.StatusInternalServerError || body["code"] != "internal" {
		t.Fatalf("release = %d %v after the injected read error, want 500 internal", code, body)
	}
	if n := dbCount(t, h, `SELECT count(*) FROM leases WHERE id = ? AND state = 'granted'`, id); n != 1 {
		t.Fatal("the lease left granted although its release write failed")
	}
	if n := dbCount(t, h, `SELECT count(*) FROM events WHERE kind = 'lease_draining' AND lease_id = ?`, id); n != 0 {
		t.Fatalf("%d lease_draining events committed by the failed release", n)
	}
}

// TestDrainStartReadErrorIsLoud: only an absent lease_draining row may fall back; a failed read of a draining
// lease's drain start fails the start that needed it, so lease_zombie never silently counts from the grant.
// A fix that stores the drain start on the lease reads no event; then the alert must still count from the drain.
func TestDrainStartReadErrorIsLoud(t *testing.T) {
	var armed, fired atomic.Bool
	h := newR6CgroupHarness(t, func(h *r6Harness) { failReads(h, "lease_draining", &armed, &fired) })
	h.mustStartCgroup()
	_, id := loudDrain(t, h, 400*time.Second) // granted 400 s before the drain; drain_alert_s is 300
	h.stop()
	starts := dbCount(t, h, `SELECT count(*) FROM events WHERE kind = 'daemon_started'`)

	armed.Store(true)
	h.clk.Advance(time.Second)
	err := h.startCgroup(false)
	if fired.Load() {
		wantFailedStart(t, h, err, starts)
		return
	}
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	h.waitPhaseBDone()
	h.getStatus()
	if n := zombieCount(t, h, id); n != 0 {
		t.Fatalf("%d lease_zombie 1 s into the drain: the alert counted from the grant", n)
	}
}

// TestStraysKilledReadErrorIsLoud: whether a draining lease's strays were already stopped is read from the
// strays_killed row; a failed read fails the write that needed it instead of being taken as "not yet" (S-16).
func TestStraysKilledReadErrorIsLoud(t *testing.T) {
	t.Run("phase A", func(t *testing.T) {
		var armed, fired atomic.Bool
		h := newR6CgroupHarness(t, func(h *r6Harness) { failReads(h, "strays_killed", &armed, &fired) })
		h.mustStartCgroup()
		loudDrain(t, h, time.Second)
		h.stop()
		starts := dbCount(t, h, `SELECT count(*) FROM events WHERE kind = 'daemon_started'`)

		armed.Store(true)
		h.clk.Advance(time.Second)
		err := h.startCgroup(false)
		if !fired.Load() {
			t.Fatal("no start read whether the draining lease's strays were already stopped")
		}
		wantFailedStart(t, h, err, starts)
	})

	t.Run("release", func(t *testing.T) {
		var armed, fired atomic.Bool
		h := newR6CgroupHarness(t, func(h *r6Harness) { failReads(h, "strays_killed", &armed, &fired) })
		h.mustStartCgroup()
		_, secret := h.openClient(600)
		code, lv := h.submitLeaseJSON(secret, map[string]any{
			"request_id": "loud", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
		})
		if code != http.StatusCreated || lv["state"] != "granted" {
			t.Fatalf("submit: %d %v, want a grant", code, lv)
		}
		id := lv["lease_id"].(string)
		h.host.setPopulated(leaseSliceName(enum.ClassWork, id), true, false)

		armed.Store(true)
		code, rv := h.releaseLeaseJSON(secret, id, "success")
		armed.Store(false)
		if !fired.Load() {
			// A lease that only now drains cannot have a strays_killed row, so a fix may skip the read.
			if code != http.StatusOK || rv["state"] != "draining" {
				t.Fatalf("release: %d %v, want draining", code, rv)
			}
			return
		}
		wantFailedRelease(t, h, code, rv, id)
	})
}

// TestMissingStoredLimitsAreAnInvariantViolation: a charged cgroup lease with memory but no stored limits is
// never re-limited from the current mem_max_pct; it raises one enforcement_error naming the lease and keeps its
// charge, and its slice keeps the ceiling committed at grant.
func TestMissingStoredLimitsAreAnInvariantViolation(t *testing.T) {
	h := newR6CgroupHarness(t, func(h *r6Harness) { h.cfg.MemMaxPct = 150 })
	h.mustStartCgroup()
	_, secret := h.openClient(600)
	code, lv := h.submitLeaseJSON(secret, map[string]any{
		"request_id": "limits", "class": "work", "cpu_tokens": 2, "mem_mib": 1024, "gpu": "none",
	})
	if code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("submit: %d %v, want a grant", code, lv)
	}
	id := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, id)
	charged := h.getStatus().Capacity.CPU.ChargedTokens
	h.stop()

	st, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Write(context.Background(), func(tx store.Tx) error {
		_, err := tx.ExecContext(context.Background(),
			`UPDATE leases SET mem_high_mib = NULL, mem_max_mib = NULL WHERE id = ?`, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	before := dbCount(t, h, `SELECT count(*) FROM events WHERE kind = 'enforcement_error' AND lease_id = ?`, id)

	h.cfg.MemMaxPct = 200
	h.clk.Advance(time.Second)
	h.mustStartCgroup()

	h.host.mu.Lock()
	gotMax := h.host.units[slice].memMax
	h.host.mu.Unlock()
	if want := uint64(1536) * mibBytes; gotMax != want {
		t.Errorf("slice MemoryMax = %d MiB after the restart, want the 1536 MiB set at grant (re-limited from the current mem_max_pct)",
			gotMax/mibBytes)
	}
	h.getStatus()
	if n := dbCount(t, h, `SELECT count(*) FROM events WHERE kind = 'enforcement_error' AND lease_id = ?`, id) - before; n != 1 {
		t.Errorf("%d enforcement_error naming the lease, want one for its missing stored limits", n)
	}
	if n := dbCount(t, h, `SELECT count(*) FROM leases WHERE id = ? AND state = 'granted'`, id); n != 1 {
		t.Error("the lease left granted")
	}
	if got := h.getStatus().Capacity.CPU.ChargedTokens; got != charged {
		t.Errorf("charged cpu tokens %d after the restart, want %d (the lease keeps its charge)", got, charged)
	}
}

// dirDeniedFS refuses the slice directory itself while its files stay readable.
type dirDeniedFS struct {
	fstest.MapFS
	dir string
}

func (f dirDeniedFS) Open(name string) (fs.File, error) {
	if name == f.dir {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	return f.MapFS.Open(name)
}

// TestCgroupIdentityIsTheSliceDirectory: a slice's identity is its cgroup directory's; when the directory cannot
// be read the identity is unknown and the error surfaces, never the identity of a file inside it.
func TestCgroupIdentityIsTheSliceDirectory(t *testing.T) {
	slice := leaseSliceName(enum.ClassWork, "0193a5c0-0000-7000-8000-00000000cafe")
	dir := sliceRelPath(slice)
	cg := dirDeniedFS{dir: dir, MapFS: fstest.MapFS{dir + "/cgroup.events": {Data: []byte("populated 1\nfrozen 0\n")}}}
	id, err := statCgroupIdentity(cg, slice)
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("statCgroupIdentity = %+v, %v; want the directory's permission error", id, err)
	}
	if id.valid {
		t.Fatalf("identity %+v reported valid without the directory", id)
	}
}
