package acceptance_test

// Store tests: the single-writer transaction API, the read path, fault injection on commit (ADR-0001 §15 "Store with
// fault injection"), atomicity of the grant, release and expire transactions (FR-13, FR-65, FR-87, S-4, S-11 step 1,
// S-13 step 3), and the seq rule of ADR-0001 §2 / FR-9. Rows are written with plain SQL through store.Tx; the
// statements are the ones the daemon's transitions need (ADR-0001 §3, §5.4, §13) and satisfy every DDL CHECK.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/store"
)

var idCounter atomic.Int64

// newID returns a fresh canonical lowercase UUIDv7-shaped id (identity only; the DDL checks length and case).
func newID() string {
	return fmt.Sprintf("0193a6f2-0000-7000-8000-%012x", idCounter.Add(1))
}

var sha32 = bytes.Repeat([]byte{0xab}, 32)

func write(t testing.TB, s *store.Store, fn func(ctx context.Context, tx store.Tx) error) {
	t.Helper()
	ctx := context.Background()
	if err := s.Write(ctx, func(tx store.Tx) error { return fn(ctx, tx) }); err != nil {
		t.Fatalf("Write: %v", err)
	}
}

func execOne(ctx context.Context, tx store.Tx, query string, args ...any) error {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", strings.Fields(query)[0], err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("%s affected %d rows, want 1", query, n)
	}
	return nil
}

func insertStart(ctx context.Context, tx store.Tx) (int64, error) {
	var epoch int64
	err := tx.QueryRowContext(ctx, `INSERT INTO daemon_starts (instance_id, host_id, boot_id, mode, reset_cause,
		contract_minor, contract_patch, started_at_ms) VALUES (?, 'testhost', ?, 'slots', 'none', 0, 0, 1000)
		RETURNING epoch`, newID(), newID()).Scan(&epoch)
	return epoch, err
}

func insertSession(ctx context.Context, tx store.Tx, epoch int64) (string, error) {
	id := newID()
	_, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, secret_sha256, tenant, holder, ttl_s, bind_peer, state,
		opened_epoch, opened_at_ms, last_heartbeat_at_ms, expires_at_ms)
		VALUES (?, ?, 'faro', 'faro@test', 60, 0, 'active', ?, 1000, 1000, 61000)`, id, sha32, epoch)
	return id, err
}

func insertLease(ctx context.Context, tx store.Tx, session string) (string, int64, error) {
	id := newID()
	var seq int64
	err := tx.QueryRowContext(ctx, `INSERT INTO leases (id, session_id, tenant, request_id, request_sha256, class,
		cpu_tokens, mem_mib, gpu, state, enqueued_at_ms, wait_mark_boot_ms)
		VALUES (?, ?, 'faro', ?, ?, 'work', 2, 0, 'none', 'queued', 1000, 0) RETURNING seq`,
		id, session, "req-"+id, sha32).Scan(&seq)
	return id, seq, err
}

func insertEvent(ctx context.Context, tx store.Tx, epoch int64, kind string, lease, session any) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `INSERT INTO events (id, at_ms, epoch, kind, severity, lease_id, session_id,
		contract_minor, payload_json) VALUES (?, 2000, ?, ?, 'info', ?, ?, 0, '{}') RETURNING seq`,
		newID(), epoch, kind, lease, session).Scan(&seq)
	return seq, err
}

func insertSwitchTx(ctx context.Context, tx store.Tx, key string, value int) (int64, error) {
	var seq int64
	err := tx.QueryRowContext(ctx, `INSERT INTO switches (key, value, actor, reason_code, at_ms)
		VALUES (?, ?, 'cli', 'test', 3000) RETURNING seq`, key, value).Scan(&seq)
	return seq, err
}

func insertSwitch(t testing.TB, s *store.Store, key string, value int) int64 {
	t.Helper()
	var seq int64
	write(t, s, func(ctx context.Context, tx store.Tx) error {
		var err error
		seq, err = insertSwitchTx(ctx, tx, key, value)
		return err
	})
	return seq
}

func countRows(t testing.TB, s *store.Store, table string) int {
	t.Helper()
	var n int
	err := s.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM "+table).Scan(&n)
	})
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

var stateTables = []string{"daemon_starts", "sessions", "leases", "lease_waits", "usage_receipts", "events", "switches"}

// dumpState renders every row of every state table, in key order, as text.
func dumpState(t testing.TB, s *store.Store) string {
	t.Helper()
	var b strings.Builder
	err := s.Read(context.Background(), func(tx store.Tx) error {
		for _, table := range stateTables {
			if err := dumpTable(tx, table, &b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("dump state: %v", err)
	}
	return b.String()
}

func dumpTable(tx store.Tx, table string, b *strings.Builder) error {
	rows, err := tx.QueryContext(context.Background(), "SELECT * FROM "+table+" ORDER BY 1, 2")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		fmt.Fprintf(b, "%s %v\n", table, vals)
	}
	return rows.Err()
}

// fixture is a migrated store holding one start, one active session and one queued lease, all committed.
type fixture struct {
	s       *store.Store
	epoch   int64
	session string
	lease   string
}

func newFixture(t testing.TB) fixture {
	t.Helper()
	s, _ := migratedStore(t)
	f := fixture{s: s}
	write(t, s, func(ctx context.Context, tx store.Tx) error {
		var err error
		if f.epoch, err = insertStart(ctx, tx); err != nil {
			return err
		}
		if f.session, err = insertSession(ctx, tx, f.epoch); err != nil {
			return err
		}
		f.lease, _, err = insertLease(ctx, tx, f.session)
		return err
	})
	return f
}

// grantTx is queued → granted (slots mode): the lease row, its wait fold (§5.4) and lease_granted (FR-13).
func (f fixture) grantTx(ctx context.Context, tx store.Tx) error {
	if err := execOne(ctx, tx, `UPDATE leases SET state = 'granted', granted_at_ms = 5000, mode = 'slots',
		wait_mark_boot_ms = NULL, rev = rev + 1 WHERE id = ? AND state = 'queued'`, f.lease); err != nil {
		return err
	}
	if err := execOne(ctx, tx, `INSERT INTO lease_waits (lease_id, reason, wait_ms) VALUES (?, 'cpu_capacity', 4000)
		ON CONFLICT (lease_id, reason) DO UPDATE SET wait_ms = wait_ms + excluded.wait_ms`, f.lease); err != nil {
		return err
	}
	_, err := insertEvent(ctx, tx, f.epoch, "lease_granted", f.lease, f.session)
	return err
}

// releaseTx is granted → released(client_release): the state, the receipt and lease_released commit together (FR-87).
func (f fixture) releaseTx(ctx context.Context, tx store.Tx) error {
	if err := execOne(ctx, tx, `UPDATE leases SET state = 'released', end_reason = 'client_release',
		outcome = 'success', ended_at_ms = 9000, rev = rev + 1 WHERE id = ? AND state = 'granted'`, f.lease); err != nil {
		return err
	}
	if err := execOne(ctx, tx, `INSERT INTO usage_receipts (lease_id, measured, held_ms, finalized_at_ms)
		VALUES (?, 0, 4000, 9000)`, f.lease); err != nil {
		return err
	}
	_, err := insertEvent(ctx, tx, f.epoch, "lease_released", f.lease, f.session)
	return err
}

// expireTx is session expiry with an empty slice: session → expired(ttl_elapsed), lease granted →
// expired(session_expired) with its receipt, and both events, in one transaction (FR-4, FR-17, FR-87).
func (f fixture) expireTx(ctx context.Context, tx store.Tx) error {
	if err := execOne(ctx, tx, `UPDATE sessions SET state = 'expired', end_reason = 'ttl_elapsed', ended_at_ms = 70000
		WHERE id = ? AND state = 'active'`, f.session); err != nil {
		return err
	}
	if err := execOne(ctx, tx, `UPDATE leases SET state = 'expired', end_reason = 'session_expired',
		ended_at_ms = 70000, rev = rev + 1 WHERE id = ? AND state = 'granted'`, f.lease); err != nil {
		return err
	}
	if err := execOne(ctx, tx, `INSERT INTO usage_receipts (lease_id, measured, held_ms, finalized_at_ms)
		VALUES (?, 0, 65000, 70000)`, f.lease); err != nil {
		return err
	}
	if _, err := insertEvent(ctx, tx, f.epoch, "session_expired", nil, f.session); err != nil {
		return err
	}
	_, err := insertEvent(ctx, tx, f.epoch, "lease_expired", f.lease, f.session)
	return err
}

func (f fixture) leaseState(t testing.TB) string {
	t.Helper()
	var state string
	err := f.s.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT state FROM leases WHERE id = ?", f.lease).Scan(&state)
	})
	if err != nil {
		t.Fatalf("read lease state: %v", err)
	}
	return state
}

// TestInjectedCommitFailureLeavesNothingVisible: for the grant, release and expire transactions, FailNextCommit
// makes Write return the injected error after the statements ran, and no row of any state table changed; the
// store stays usable and the same transaction then commits in full. Spec: ADR-0001 §15 (Store with fault
// injection), §7.1 step 5, §9 (DB write fails); FR-13, FR-65, FR-67, FR-87; S-4 steps 1–3; S-11 step 1; S-13 step 3.
func TestInjectedCommitFailureLeavesNothingVisible(t *testing.T) {
	type path struct {
		name      string
		setup     []func(fixture, context.Context, store.Tx) error
		tx        func(fixture, context.Context, store.Tx) error
		wantState string
		wantRows  map[string]int // rows per table after the successful retry
	}
	paths := []path{
		{"grant", nil, fixture.grantTx, "granted", map[string]int{"lease_waits": 1, "events": 1, "usage_receipts": 0}},
		{"release", []func(fixture, context.Context, store.Tx) error{fixture.grantTx}, fixture.releaseTx, "released",
			map[string]int{"lease_waits": 1, "events": 2, "usage_receipts": 1}},
		{"expire", []func(fixture, context.Context, store.Tx) error{fixture.grantTx}, fixture.expireTx, "expired",
			map[string]int{"lease_waits": 1, "events": 3, "usage_receipts": 1}},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			for _, step := range p.setup {
				write(t, f.s, func(ctx context.Context, tx store.Tx) error { return step(f, ctx, tx) })
			}
			before := dumpState(t, f.s)
			stateBefore := f.leaseState(t)

			injected := errors.New("injected commit failure")
			f.s.FailNextCommit(injected)
			ran := false
			err := f.s.Write(ctx, func(tx store.Tx) error {
				if err := p.tx(f, ctx, tx); err != nil {
					return err
				}
				ran = true
				return nil
			})
			if !ran {
				t.Fatalf("the transaction body did not run to the end before the injected failure")
			}
			if !errors.Is(err, injected) {
				t.Fatalf("Write with an injected commit failure returned %v, want an error wrapping the injected one", err)
			}
			if after := dumpState(t, f.s); after != before {
				t.Errorf("state changed although the commit failed\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if got := f.leaseState(t); got != stateBefore {
				t.Errorf("lease state after the failed commit = %s, want %s", got, stateBefore)
			}

			// The store recovers: the same transaction commits in full (S-4 step 3).
			write(t, f.s, func(ctx context.Context, tx store.Tx) error { return p.tx(f, ctx, tx) })
			if got := f.leaseState(t); got != p.wantState {
				t.Errorf("lease state after the retried commit = %s, want %s", got, p.wantState)
			}
			for table, n := range p.wantRows {
				if got := countRows(t, f.s, table); got != n {
					t.Errorf("%s rows after the retried commit = %d, want %d", table, got, n)
				}
			}
		})
	}
}

// TestFailNextCommitAffectsOneWrite: the seam fails exactly the next commit; the Write after it commits.
// Spec: ADR-0001 §15 ("Store with fault injection"); S-4 step 3 ("the Store recovers").
func TestFailNextCommitAffectsOneWrite(t *testing.T) {
	ctx := context.Background()
	s, _ := migratedStore(t)
	injected := errors.New("disk full (injected)")
	s.FailNextCommit(injected)
	err := s.Write(ctx, func(tx store.Tx) error {
		_, err := insertSwitchTx(ctx, tx, "pause_work", 1)
		return err
	})
	if !errors.Is(err, injected) {
		t.Fatalf("first Write = %v, want the injected error", err)
	}
	insertSwitch(t, s, "pause_work", 1)
	insertSwitch(t, s, "pause_work", 0)
	if n := countRows(t, s, "switches"); n != 2 {
		t.Errorf("switches rows = %d, want 2 (only the first Write may fail)", n)
	}
}

// TestWriteErrorRollsBack: when the transaction body returns an error, Write returns it (wrapped or not) and
// nothing the body wrote is visible. Spec: ADR-0001 §1 (every state change is committed before it is reported),
// FR-65.
func TestWriteErrorRollsBack(t *testing.T) {
	ctx := context.Background()
	s, _ := migratedStore(t)
	boom := errors.New("transition rejected")
	err := s.Write(ctx, func(tx store.Tx) error {
		if _, err := insertSwitchTx(ctx, tx, "pause_bg", 1); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Write = %v, want the body's error", err)
	}
	if n := countRows(t, s, "switches"); n != 0 {
		t.Errorf("switches rows = %d after a failed body, want 0", n)
	}
}

// TestReadCannotWrite: the read path refuses writes, so every state change has to go through Write.
// Spec: ADR-0001 §1 ("the daemon is the only writer"); NFR-2 (one writer); brief f2-02a ("every write goes through
// the writer"). TestOnlyStoreOpensTheDatabase and TestStoreExposesNoRawHandle close the other doors.
func TestReadCannotWrite(t *testing.T) {
	ctx := context.Background()
	s, _ := migratedStore(t)
	var execErr error
	_ = s.Read(ctx, func(tx store.Tx) error {
		_, execErr = tx.ExecContext(ctx, `INSERT INTO switches (key, value, actor, reason_code, at_ms)
			VALUES ('pause_bg', 1, 'cli', 'test', 1)`)
		return nil
	})
	if execErr == nil {
		t.Error("an INSERT inside Read succeeded; the read path must not write")
	}
	if n := countRows(t, s, "switches"); n != 0 {
		t.Errorf("switches rows = %d after a write attempt through Read, want 0", n)
	}
}

// TestWritesAreSerialized: concurrent Write calls never run their bodies at the same time, and all of them
// commit (no busy error leaks out of the single writer). Spec: ADR-0001 §1 (single writer); NFR-2.
func TestWritesAreSerialized(t *testing.T) {
	ctx := context.Background()
	s, _ := migratedStore(t)
	const writers = 8
	var inside, maxInside atomic.Int32
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := range writers {
		wg.Go(func() {
			errs[i] = s.Write(ctx, func(tx store.Tx) error {
				n := inside.Add(1)
				defer inside.Add(-1)
				for {
					m := maxInside.Load()
					if n <= m || maxInside.CompareAndSwap(m, n) {
						break
					}
				}
				if _, err := insertSwitchTx(ctx, tx, "pause_bg", i%2); err != nil {
					return err
				}
				time.Sleep(2 * time.Millisecond) // widen the window for an overlapping writer
				return nil
			})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("writer %d: %v", i, err)
		}
	}
	if m := maxInside.Load(); m != 1 {
		t.Errorf("%d Write bodies ran at the same time, want 1", m)
	}
	if n := countRows(t, s, "switches"); n != writers {
		t.Errorf("switches rows = %d, want %d", n, writers)
	}
}

// TestStoreUsesWAL: the database runs in WAL mode. Spec: NFR-2; ADR-0001 §1 ("SQLite (WAL)").
func TestStoreUsesWAL(t *testing.T) {
	s, _ := migratedStore(t)
	var mode string
	err := s.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&mode)
	})
	if err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Errorf("journal_mode = %q, want wal", mode)
	}
}

// TestSeqNeverReused: lease seq, event seq, switch seq and the start epoch strictly increase in commit order and
// are never reused in one database: not after a failed commit, not after the row holding the highest value was
// deleted (retention GC), and not across a close and reopen. A value handed out inside a transaction whose commit
// failed was never visible, so the ADR does not forbid the next commit from getting it; it only has to exceed
// every committed value. Spec: ADR-0001 §2 (seq "AUTOINCREMENT, never reused in the DB"), §14 (GC); FR-9.
func TestSeqNeverReused(t *testing.T) {
	type table struct {
		name   string
		key    string
		insert func(ctx context.Context, tx store.Tx, f fixture) (int64, error)
	}
	tables := []table{
		{"leases", "seq", func(ctx context.Context, tx store.Tx, f fixture) (int64, error) {
			_, seq, err := insertLease(ctx, tx, f.session)
			return seq, err
		}},
		{"events", "seq", func(ctx context.Context, tx store.Tx, f fixture) (int64, error) {
			return insertEvent(ctx, tx, f.epoch, "reclaim_done", nil, nil)
		}},
		{"switches", "seq", func(ctx context.Context, tx store.Tx, _ fixture) (int64, error) {
			return insertSwitchTx(ctx, tx, "cpu_capacity_tokens", 12)
		}},
		{"daemon_starts", "epoch", func(ctx context.Context, tx store.Tx, _ fixture) (int64, error) {
			return insertStart(ctx, tx)
		}},
	}
	for _, tb := range tables {
		t.Run(tb.name, func(t *testing.T) {
			ctx := context.Background()
			s, path := migratedStore(t)
			f := fixture{s: s}
			write(t, s, func(ctx context.Context, tx store.Tx) error {
				var err error
				if f.epoch, err = insertStart(ctx, tx); err != nil {
					return err
				}
				f.session, err = insertSession(ctx, tx, f.epoch)
				return err
			})
			var committed []int64
			add := func(label string) int64 {
				t.Helper()
				var seq int64
				write(t, f.s, func(ctx context.Context, tx store.Tx) error {
					var err error
					seq, err = tb.insert(ctx, tx, f)
					return err
				})
				for _, c := range committed {
					if seq <= c {
						t.Errorf("%s: %s %d after committed %d: not strictly increasing", label, tb.key, seq, c)
					}
				}
				committed = append(committed, seq)
				return seq
			}

			add("first")
			add("second")

			f.s.FailNextCommit(errors.New("injected"))
			var lost int64
			err := f.s.Write(ctx, func(tx store.Tx) error {
				var err error
				lost, err = tb.insert(ctx, tx, f)
				return err
			})
			if err == nil {
				t.Fatal("the injected commit failure did not fail the Write")
			}
			t.Logf("%s %d was handed out in the failed transaction", tb.key, lost)
			add("after a failed commit")

			top := add("before delete")
			write(t, f.s, func(ctx context.Context, tx store.Tx) error {
				return execOne(ctx, tx, "DELETE FROM "+tb.name+" WHERE "+tb.key+" = ?", top)
			})
			add("after deleting the highest row")

			if err := f.s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			reopened, err := store.Open(ctx, path)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer func() { _ = reopened.Close() }()
			f.s = reopened
			add("after reopen")

			if !slices.IsSorted(committed) {
				t.Errorf("committed %s values %v are not in commit order", tb.key, committed)
			}
		})
	}
}

// Compile-time check that store.Tx offers the database/sql query methods the tests use.
var _ interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
} = store.Tx(nil)
