package acceptance_test

import (
	"context"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/store"
)

// TestMigration0003KeepsEventsAppendOnly: migration 0003 runs over a schema-2 store that holds enforcement_error rows
// without lease_id. Up fills lease_id on the row whose payload.unit names a stored lease's slice and changes no other
// column of it, deletes the row whose lease is gone and leaves every other event as it was. Down leaves events as
// they are (schema 2 already allows lease_id on every kind). After up and after down an UPDATE of events still
// aborts: the backfill is the one rewrite of stored events, never a lifted append-only rule.
func TestMigration0003KeepsEventsAppendOnly(t *testing.T) {
	ctx := context.Background()
	s, _ := migratedStore(t)
	for schemaVersion(t, s) > 2 {
		if err := s.MigrateDown(ctx); err != nil {
			t.Fatalf("MigrateDown to schema 2 on an empty store: %v", err)
		}
	}

	var lease, kept, gone, other string
	write(t, s, func(ctx context.Context, tx store.Tx) error {
		epoch, err := insertStart(ctx, tx)
		if err != nil {
			return err
		}
		session, err := insertSession(ctx, tx, epoch)
		if err != nil {
			return err
		}
		if lease, _, err = insertLease(ctx, tx, session); err != nil {
			return err
		}
		for _, row := range []struct {
			id    *string
			lease string
		}{{&kept, lease}, {&gone, newID()}} {
			*row.id = newID()
			unit := "res-work-L" + strings.ReplaceAll(row.lease, "-", "") + ".slice"
			if err := execOne(ctx, tx, `INSERT INTO events (id, at_ms, epoch, kind, severity, contract_minor, payload_json)
				VALUES (?, 2000, ?, 'enforcement_error', 'alert', 2,
				json_object('operation', 'stop_unit', 'unit', ?, 'dbus_error', 'x'))`, *row.id, epoch, unit); err != nil {
				return err
			}
		}
		seq, err := insertEvent(ctx, tx, epoch, "lease_granted", lease, session)
		if err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, "SELECT id FROM events WHERE seq = ?", seq).Scan(&other)
	})

	// row renders every column of one event except lease_id, which only the backfill may change.
	row := func(id string) string {
		t.Helper()
		var out string
		err := s.Read(ctx, func(tx store.Tx) error {
			return tx.QueryRowContext(ctx, `SELECT seq || '|' || at_ms || '|' || epoch || '|' || kind || '|' || severity
				|| '|' || ifnull(session_id, '') || '|' || contract_minor || '|' || payload_json FROM events WHERE id = ?`,
				id).Scan(&out)
		})
		if err != nil {
			t.Fatalf("read event %s: %v", id, err)
		}
		return out
	}
	leaseOf := func(id string) string {
		t.Helper()
		var out string
		err := s.Read(ctx, func(tx store.Tx) error {
			return tx.QueryRowContext(ctx, "SELECT ifnull(lease_id, '') FROM events WHERE id = ?", id).Scan(&out)
		})
		if err != nil {
			t.Fatalf("read lease_id of event %s: %v", id, err)
		}
		return out
	}
	appendOnly := func(label string) {
		t.Helper()
		for _, stmt := range []string{"UPDATE events SET lease_id = NULL WHERE id = ?", "UPDATE events SET at_ms = 0 WHERE id = ?"} {
			err := s.Write(ctx, func(tx store.Tx) error { return execOne(ctx, tx, stmt, other) })
			if err == nil || !strings.Contains(err.Error(), "append-only") {
				t.Errorf("%s: %q = %v, want the events_append_only abort", label, stmt, err)
			}
		}
	}

	keptBefore, otherBefore := row(kept), row(other)
	if err := s.MigrateUp(ctx); err != nil {
		t.Fatalf("MigrateUp over legacy enforcement_error rows: %v", err)
	}
	if got := leaseOf(kept); got != lease {
		t.Errorf("after up: legacy enforcement_error lease_id = %q, want %s (from its unit)", got, lease)
	}
	if got := row(kept); got != keptBefore {
		t.Errorf("after up: backfilled row changed beyond lease_id\n got: %s\nwant: %s", got, keptBefore)
	}
	if got := row(other); got != otherBefore || leaseOf(other) != lease {
		t.Errorf("after up: unrelated event changed\n got: %s\nwant: %s", got, otherBefore)
	}
	var n int
	if err := s.Read(ctx, func(tx store.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE id = ?", gone).Scan(&n)
	}); err != nil || n != 0 {
		t.Errorf("after up: legacy enforcement_error of a lease that is gone: count %d (%v), want deleted", n, err)
	}
	appendOnly("after up")

	if err := s.MigrateDown(ctx); err != nil {
		t.Fatalf("MigrateDown over an enforcement_error that carries lease_id: %v", err)
	}
	if got := leaseOf(kept); got != lease || row(kept) != keptBefore {
		t.Errorf("after down: enforcement_error lease_id = %q, row %s; want both unchanged", got, row(kept))
	}
	appendOnly("after down")

	if err := s.MigrateUp(ctx); err != nil {
		t.Fatalf("MigrateUp again: %v", err)
	}
	appendOnly("after up again")
}
