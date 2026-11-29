package acceptance_test

// D-109 DDL rules for tenant: a free string bounded to 1..256 bytes by a CHECK, and the single class rule left,
// that a stored interactive lease from tenant adhoc is only ever rejected.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/store"
)

// TestMigratedTenantBoundsAndInteractiveRule: the schema side of the string bound is step 1's
// TestSchemaStringBoundsEqualDDLChecks. Spec: D-109; FR-12; NFR-18; db/migrations/0001_init.sql.
func TestMigratedTenantBoundsAndInteractiveRule(t *testing.T) {
	s, _ := migratedStore(t)
	var epoch int64
	write(t, s, func(ctx context.Context, tx store.Tx) error {
		var err error
		epoch, err = insertStart(ctx, tx)
		return err
	})
	sessionWith := func(ctx context.Context, tx store.Tx, tenant string) (string, error) {
		id := newID()
		_, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, secret_sha256, tenant, holder, ttl_s, bind_peer, state,
			opened_epoch, opened_at_ms, last_heartbeat_at_ms, expires_at_ms)
			VALUES (?, ?, ?, 'h', 60, 0, 'active', ?, 1000, 1000, 61000)`, id, sha32, tenant, epoch)
		return id, err
	}
	leaseWith := func(ctx context.Context, tx store.Tx, session, tenant, class, state, endReason string) error {
		var end, ended, mark any
		mark = 0
		if state == "rejected" {
			end, ended, mark = endReason, 1000, nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO leases (id, session_id, tenant, request_id, request_sha256, class,
			cpu_tokens, mem_mib, gpu, state, end_reason, ended_at_ms, enqueued_at_ms, wait_mark_boot_ms)
			VALUES (?, ?, ?, ?, ?, ?, 1, 0, 'none', ?, ?, ?, 1000, ?)`,
			newID(), session, tenant, "r-"+newID(), sha32, class, state, end, ended, mark)
		return err
	}
	for _, c := range []struct {
		name, tenant string
		ok           bool
	}{
		{"made-up name", "reports", true},
		{"one byte", "x", true},
		{"256 bytes", strings.Repeat("t", 256), true},
		{"256 bytes of two-byte characters", strings.Repeat("é", 128), true},
		{"257 bytes", strings.Repeat("t", 257), false},
		{"empty", "", false},
	} {
		err := s.Write(context.Background(), func(tx store.Tx) error {
			_, err := sessionWith(context.Background(), tx, c.tenant)
			return err
		})
		if (err == nil) != c.ok {
			t.Errorf("sessions.tenant %s: err = %v, want ok = %v", c.name, err, c.ok)
		}
	}
	write(t, s, func(ctx context.Context, tx store.Tx) error {
		sid, err := sessionWith(ctx, tx, "reports")
		if err != nil {
			return err
		}
		if err := leaseWith(ctx, tx, sid, "reports", "interactive", "queued", ""); err != nil {
			return fmt.Errorf("interactive from a made-up tenant must be storable: %w", err)
		}
		if err := leaseWith(ctx, tx, sid, "adhoc", "interactive", "rejected", "class_not_allowed"); err != nil {
			return fmt.Errorf("a rejected interactive adhoc lease must be storable: %w", err)
		}
		return nil
	})
	err := s.Write(context.Background(), func(tx store.Tx) error {
		sid, err := sessionWith(context.Background(), tx, "adhoc")
		if err != nil {
			return err
		}
		return leaseWith(context.Background(), tx, sid, "adhoc", "interactive", "queued", "")
	})
	if err == nil {
		t.Error("a queued interactive lease from tenant adhoc was stored; only rejected is allowed (FR-12)")
	}
	err = s.Write(context.Background(), func(tx store.Tx) error {
		sid, err := sessionWith(context.Background(), tx, "reports")
		if err != nil {
			return err
		}
		return leaseWith(context.Background(), tx, sid, strings.Repeat("t", 257), "work", "queued", "")
	})
	if err == nil {
		t.Error("a lease with a 257-byte tenant was stored")
	}
}
