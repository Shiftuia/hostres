package acceptance_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
)

// TestMigration0003BackfillsEnforcementErrorLeaseID: enforcement_error rows written before contract 2.3.0 lack
// lease_id. On start the row whose unit names a stored lease's slice gains that lease_id and the row whose lease
// is gone is deleted, so every served event validates and the alert counts under its lease, not host.
func TestMigration0003BackfillsEnforcementErrorLeaseID(t *testing.T) {
	const legacyLease = "0193a6e9-2222-7aaa-8bbb-ccccdddd0099" // the released lease buildV1Database stores
	const kept, gone = "0193a6f3-aaaa-7bbb-8ccc-dddddddd0002", "0193a6f3-aaaa-7bbb-8ccc-dddddddd0003"
	h := newHarness(t, func(o *harnessOpts) {
		o.mode, o.noUI = contractv1.ModeSlots, true
		o.preMigrateDB = func(t *testing.T, dbPath string) {
			buildV1Database(t, dbPath)
			db, err := sql.Open("sqlite", "file:"+dbPath)
			must(t, err)
			defer func() { _ = db.Close() }()
			for id, lease := range map[string]string{kept: legacyLease, gone: "0193a6e9-2222-7aaa-8bbb-ccccdddd0042"} {
				_, err := db.Exec(`INSERT INTO events (id, at_ms, epoch, kind, severity, contract_minor, payload_json)
					VALUES (?, ?, 1, 'enforcement_error', 'alert', 2, json_object('operation', 'stop_unit', 'unit', ?, 'dbus_error', 'x'))`,
					id, t0Wall.Add(-12*time.Minute).UnixMilli(), leaseSlice("work", lease))
				must(t, err)
			}
		}
	})
	if got := h.dbString("SELECT ifnull(lease_id, '') FROM events WHERE id = ?", kept); got != legacyLease {
		t.Fatalf("legacy enforcement_error lease_id = %q, want %s (from its unit)", got, legacyLease)
	}
	if n := h.dbInt("SELECT count(*) FROM events WHERE id = ?", gone); n != 0 {
		t.Fatalf("legacy enforcement_error of a lease that is gone kept, want deleted")
	}
	sum := decodeSummary(t, h, "24h") // validates every notable event against event.schema.json
	for _, ev := range sum.Notable {
		if ev.Kind == contractv1.KindEnforcementError && (ev.LeaseID == nil || string(*ev.LeaseID) != legacyLease) {
			t.Errorf("notable enforcement_error lease_id %v, want %s", ev.LeaseID, legacyLease)
		}
	}
	if sum.Host.Alerts != 0 {
		t.Errorf("summary host alerts = %d, want 0: the alert belongs to its lease's group", sum.Host.Alerts)
	}
}
