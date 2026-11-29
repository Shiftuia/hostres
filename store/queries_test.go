package store_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/Shiftuia/hostres/store"
)

func TestOpenRejectsEmptyPath(t *testing.T) {
	if _, err := store.Open(context.Background(), ""); err == nil {
		t.Fatal("Open(\"\") succeeded, want error")
	}
}

func TestForeignKeysEnabled(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "fk.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.MigrateUp(ctx); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}

	var fk int
	if err := s.Read(ctx, func(tx store.Tx) error {
		return tx.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk)
	}); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("PRAGMA foreign_keys = %d, want 1", fk)
	}

	// Inserting a session referencing a nonexistent daemon_starts epoch must fail FK enforcement.
	err = s.Write(ctx, func(tx store.Tx) error {
		return store.NewQueries(tx).InsertSession(ctx, store.InsertSessionParams{
			ID:                "0193a6f2-0000-7000-8000-000000000099",
			SecretSha256:      bytes.Repeat([]byte{0x11}, 32),
			Tenant:            "client-a",
			Holder:            "client-a@test",
			TtlS:              60,
			BindPeer:          0,
			OpenedEpoch:       999,
			OpenedAtMs:        1000,
			LastHeartbeatAtMs: 1000,
			ExpiresAtMs:       61000,
		})
	})
	if err == nil {
		t.Fatal("InsertSession with missing opened_epoch succeeded, want foreign key error")
	}
}

func TestSqlcQueriesRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "queries.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.MigrateUp(ctx); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}

	const (
		instanceID = "0193a6f2-0000-7000-8000-000000000001"
		bootID     = "0193a6f2-0000-7000-8000-000000000002"
		sessionID  = "0193a6f2-0000-7000-8000-000000000003"
		leaseID    = "0193a6f2-0000-7000-8000-000000000004"
		eventID    = "0193a6f2-0000-7000-8000-000000000005"
	)
	sha32 := bytes.Repeat([]byte{0xab}, 32)

	var epoch, leaseSeq, eventSeq, swSeq int64
	err = s.Write(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		var err error
		epoch, err = q.InsertDaemonStart(ctx, store.InsertDaemonStartParams{
			InstanceID:    instanceID,
			HostID:        "testhost",
			BootID:        bootID,
			Mode:          "slots",
			ResetCause:    "none",
			ContractMinor: 0,
			ContractPatch: 0,
			StartedAtMs:   1000,
		})
		if err != nil {
			return err
		}
		if err := q.InsertSession(ctx, store.InsertSessionParams{
			ID:                sessionID,
			SecretSha256:      sha32,
			Tenant:            "client-a",
			Holder:            "client-a@test",
			TtlS:              60,
			BindPeer:          0,
			OpenedEpoch:       epoch,
			OpenedAtMs:        1000,
			LastHeartbeatAtMs: 1000,
			ExpiresAtMs:       61000,
		}); err != nil {
			return err
		}
		leaseSeq, err = q.InsertLease(ctx, store.InsertLeaseParams{
			ID:             leaseID,
			SessionID:      sessionID,
			Tenant:         "client-a",
			RequestID:      "req-1",
			RequestSha256:  sha32,
			Class:          "work",
			CpuTokens:      2,
			MemMib:         1024,
			Gpu:            "none",
			State:          "queued",
			EnqueuedAtMs:   1000,
			WaitMarkBootMs: sql.NullInt64{Int64: 0, Valid: true},
		})
		if err != nil {
			return err
		}
		if err := q.AddLeaseWait(ctx, store.AddLeaseWaitParams{
			LeaseID: leaseID,
			Reason:  "cpu_capacity",
			WaitMs:  1500,
		}); err != nil {
			return err
		}
		if err := q.AddLeaseWait(ctx, store.AddLeaseWaitParams{
			LeaseID: leaseID,
			Reason:  "cpu_capacity",
			WaitMs:  500,
		}); err != nil {
			return err
		}
		if err := q.InsertUsageReceipt(ctx, store.InsertUsageReceiptParams{
			LeaseID:       leaseID,
			Measured:      0,
			HeldMs:        4000,
			FinalizedAtMs: 5000,
		}); err != nil {
			return err
		}
		eventSeq, err = q.InsertEvent(ctx, store.InsertEventParams{
			ID:            eventID,
			AtMs:          1000,
			Epoch:         epoch,
			Kind:          "lease_queued",
			Severity:      "info",
			LeaseID:       sql.NullString{String: leaseID, Valid: true},
			SessionID:     sql.NullString{String: sessionID, Valid: true},
			ContractMinor: 0,
			PayloadJson:   "{}",
		})
		if err != nil {
			return err
		}
		swSeq, err = q.InsertSwitch(ctx, store.InsertSwitchParams{
			Key:        "pause_bg",
			Value:      1,
			Actor:      "cli",
			ReasonCode: "test",
			AtMs:       1000,
		})
		return err
	})
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if epoch < 1 || leaseSeq < 1 || eventSeq < 1 || swSeq < 1 {
		t.Fatalf("unexpected seqs: epoch=%d lease=%d event=%d sw=%d", epoch, leaseSeq, eventSeq, swSeq)
	}

	err = s.Read(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		ds, err := q.GetLatestDaemonStart(ctx)
		if err != nil {
			return err
		}
		if ds.Epoch != epoch || ds.InstanceID != instanceID {
			t.Errorf("GetLatestDaemonStart = %+v, want epoch %d", ds, epoch)
		}
		sess, err := q.GetSession(ctx, sessionID)
		if err != nil {
			return err
		}
		if sess.Tenant != "client-a" {
			t.Errorf("GetSession.Tenant = %q, want client-a", sess.Tenant)
		}
		l1, err := q.GetLeaseByID(ctx, leaseID)
		if err != nil {
			return err
		}
		l2, err := q.GetLeaseBySessionRequest(ctx, store.GetLeaseBySessionRequestParams{
			SessionID: sessionID,
			RequestID: "req-1",
		})
		if err != nil {
			return err
		}
		if l1.Seq != leaseSeq || l2.ID != leaseID {
			t.Errorf("lease lookup mismatch: %+v vs %+v", l1, l2)
		}
		active, err := q.ListActiveLeases(ctx)
		if err != nil {
			return err
		}
		if len(active) != 1 || active[0].ID != leaseID {
			t.Errorf("ListActiveLeases = %+v, want [%s]", active, leaseID)
		}
		waits, err := q.ListLeaseWaits(ctx, leaseID)
		if err != nil {
			return err
		}
		if len(waits) != 1 || waits[0].WaitMs != 2000 {
			t.Errorf("ListLeaseWaits = %+v, want cpu_capacity=2000", waits)
		}
		rcpt, err := q.GetUsageReceipt(ctx, leaseID)
		if err != nil {
			return err
		}
		if rcpt.HeldMs != 4000 || rcpt.Measured != 0 {
			t.Errorf("GetUsageReceipt = %+v, want held_ms=4000 measured=0", rcpt)
		}
		evs, err := q.ListEventsSince(ctx, 0)
		if err != nil {
			return err
		}
		if len(evs) != 1 || evs[0].Seq != eventSeq {
			t.Errorf("ListEventsSince = %+v, want seq %d", evs, eventSeq)
		}
		sws, err := q.ListCurrentSwitches(ctx)
		if err != nil {
			return err
		}
		if len(sws) != 1 || sws[0].Key != "pause_bg" || sws[0].Value != 1 {
			t.Errorf("ListCurrentSwitches = %+v, want pause_bg=1", sws)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
}

func TestFailNextCommitConsumedByCallbackError(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "fault.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.MigrateUp(ctx); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}

	injected := errors.New("injected commit failure")
	cbErr := errors.New("callback error")
	s.FailNextCommit(injected)

	err = s.Write(ctx, func(tx store.Tx) error {
		if _, err := store.NewQueries(tx).InsertSwitch(ctx, store.InsertSwitchParams{
			Key:        "pause_bg",
			Value:      1,
			Actor:      "cli",
			ReasonCode: "test",
			AtMs:       1000,
		}); err != nil {
			return err
		}
		return cbErr
	})
	if !errors.Is(err, cbErr) {
		t.Fatalf("Write with callback error = %v, want %v", err, cbErr)
	}

	// Claimed fault was consumed by the errored Write; the next Write must commit normally (R3-9).
	if err := s.Write(ctx, func(tx store.Tx) error {
		_, err := store.NewQueries(tx).InsertSwitch(ctx, store.InsertSwitchParams{
			Key:        "pause_work",
			Value:      1,
			Actor:      "cli",
			ReasonCode: "test",
			AtMs:       2000,
		})
		return err
	}); err != nil {
		t.Fatalf("subsequent Write failed: %v (claimed fault leaked after callback error)", err)
	}

	var keys []string
	if err := s.Read(ctx, func(tx store.Tx) error {
		sws, err := store.NewQueries(tx).ListCurrentSwitches(ctx)
		if err != nil {
			return err
		}
		for _, sw := range sws {
			keys = append(keys, sw.Key)
		}
		return nil
	}); err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(keys) != 1 || keys[0] != "pause_work" {
		t.Fatalf("switches = %v, want [pause_work]", keys)
	}
}
