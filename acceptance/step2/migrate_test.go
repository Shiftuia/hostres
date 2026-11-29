package acceptance_test

// Migration tests: goose Up, Down and Up again on SQLite through package store; the schema after Up equals
// db/migrations/0001_init.sql applied statement by statement; the enum CHECKs of the migrated schema equal the
// contract enums. Spec: docs/ARCHITECTURE.md §9, docs/SPEC.md S-16 step 2; NFR-2, NFR-18; S-16 row 2 ("migration up/down").

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/store"
)

// schemaObject is one row of sqlite_schema, with its SQL normalized (normalizeSQL).
type schemaObject struct {
	typ, name, table, sql string
}

// openStore opens a new store file in a fresh temporary directory. It does not migrate.
func openStore(t testing.TB) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hostres.db")
	s, err := store.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

// migratedStore opens a new store and migrates it up.
func migratedStore(t testing.TB) (*store.Store, string) {
	t.Helper()
	s, path := openStore(t)
	if err := s.MigrateUp(context.Background()); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	return s, path
}

// userObjects reads sqlite_schema through the store's read path, without SQLite's internal objects.
func userObjects(t testing.TB, s *store.Store) map[string]schemaObject {
	t.Helper()
	out := map[string]schemaObject{}
	err := s.Read(context.Background(), func(tx store.Tx) error {
		rows, err := tx.QueryContext(context.Background(), "SELECT type, name, tbl_name, coalesce(sql, '') FROM sqlite_schema")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var o schemaObject
			if err := rows.Scan(&o.typ, &o.name, &o.table, &o.sql); err != nil {
				return err
			}
			if strings.HasPrefix(o.name, "sqlite_") {
				continue
			}
			o.sql = normalizeSQL(o.sql)
			out[o.name] = o
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("read sqlite_schema: %v", err)
	}
	return out
}

// referenceSchema applies the Up statements of 0001_init.sql, unchanged, to a fresh unmigrated store through its
// writer, and returns the resulting objects. This is what "the schema equals 0001_init.sql" means here.
func referenceSchema(t testing.TB) map[string]schemaObject {
	t.Helper()
	s, _ := openStore(t)
	stmts := migrationUpStatements(t)
	err := s.Write(context.Background(), func(tx store.Tx) error {
		for _, stmt := range stmts {
			if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("apply %s directly: %v", migrationRel, err)
	}
	ref := userObjects(t, s)
	for _, want := range []string{"daemon_starts", "sessions", "leases", "lease_waits", "usage_receipts", "events",
		"switches", "switches_current", "events_append_only", "leases_active", "switches_key"} {
		if _, ok := ref[want]; !ok {
			t.Fatalf("reference schema lacks %s; the statement splitter is broken", want)
		}
	}
	return ref
}

// compareToReference: every reference object exists after migration with the same type, table and SQL; the only
// extra object allowed is one table (the migration tool's version bookkeeping).
func compareToReference(t *testing.T, label string, got, ref map[string]schemaObject) {
	t.Helper()
	for name, want := range ref {
		g, ok := got[name]
		switch {
		case !ok:
			t.Errorf("%s: %s %s is missing", label, want.typ, name)
		case g != want:
			t.Errorf("%s: %s differs from %s\n got: %s %s on %s: %s\nwant: %s %s on %s: %s",
				label, name, migrationRel, g.typ, g.name, g.table, g.sql, want.typ, want.name, want.table, want.sql)
		}
	}
	var extra []string
	for name, o := range got {
		if _, ok := ref[name]; !ok {
			extra = append(extra, o.typ+" "+name)
		}
	}
	if len(extra) > 1 || (len(extra) == 1 && !strings.HasPrefix(extra[0], "table ")) {
		t.Errorf("%s: objects not in %s: %v (only one bookkeeping table is allowed)", label, migrationRel, extra)
	}
}

func schemaVersion(t *testing.T, s *store.Store) int64 {
	t.Helper()
	v, err := s.SchemaVersion(context.Background())
	if err != nil {
		t.Fatalf("SchemaVersion: %v", err)
	}
	return v
}

// TestMigrationsUpDownUp: a fresh store is unmigrated (version 0, no tables); MigrateUp yields version 1 and the
// schema of 0001_init.sql; MigrateDown removes every object of it; MigrateUp again yields the same schema.
// Spec: docs/SPEC.md S-16 step 2 ("goose migration"); NFR-2; S-16 row 2; brief f2-02a (up, down, up again).
func TestMigrationsUpDownUp(t *testing.T) {
	ctx := context.Background()
	ref := referenceSchema(t)
	s, _ := openStore(t)

	if v := schemaVersion(t, s); v != 0 {
		t.Errorf("fresh store: SchemaVersion = %d, want 0 (Open must not migrate)", v)
	}
	for name := range userObjects(t, s) {
		if _, ok := ref[name]; ok {
			t.Errorf("fresh store already has %s: Open must not migrate", name)
		}
	}

	if err := s.MigrateUp(ctx); err != nil {
		t.Fatalf("MigrateUp: %v", err)
	}
	if v := schemaVersion(t, s); v != 1 {
		t.Errorf("after up: SchemaVersion = %d, want 1", v)
	}
	compareToReference(t, "after up", userObjects(t, s), ref)

	if err := s.MigrateUp(ctx); err != nil {
		t.Errorf("second MigrateUp on a current schema: %v (want a no-op)", err)
	}

	if err := s.MigrateDown(ctx); err != nil {
		t.Fatalf("MigrateDown: %v", err)
	}
	if v := schemaVersion(t, s); v != 0 {
		t.Errorf("after down: SchemaVersion = %d, want 0", v)
	}
	after := userObjects(t, s)
	for name := range ref {
		if _, ok := after[name]; ok {
			t.Errorf("after down: %s is still there", name)
		}
	}
	if len(after) > 1 {
		t.Errorf("after down: objects left %v (only the bookkeeping table may stay)", slices.Sorted(maps.Keys(after)))
	}

	if err := s.MigrateUp(ctx); err != nil {
		t.Fatalf("MigrateUp after down: %v", err)
	}
	if v := schemaVersion(t, s); v != 1 {
		t.Errorf("after up again: SchemaVersion = %d, want 1", v)
	}
	compareToReference(t, "after up again", userObjects(t, s), ref)
}

// TestMigrationSurvivesReopen: a migrated store closed and opened again reports version 1 and keeps its schema
// and rows; MigrateUp on it is a no-op. Spec: NFR-2; docs/ARCHITECTURE.md §4 (state in SQLite survives restarts).
func TestMigrationSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	s, path := migratedStore(t)
	insertSwitch(t, s, "pause_bg", 1)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s2, err := store.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	if err := s2.MigrateUp(ctx); err != nil {
		t.Fatalf("MigrateUp after reopen: %v", err)
	}
	if v := schemaVersion(t, s2); v != 1 {
		t.Errorf("after reopen: SchemaVersion = %d, want 1", v)
	}
	if n := countRows(t, s2, "switches"); n != 1 {
		t.Errorf("after reopen: %d switches rows, want 1", n)
	}
}

// TestMigratedEnumsEqualContract: every enum CHECK in the migrated database (read back from sqlite_schema, not
// from the file) lists exactly the values of the matching contract enum. Spec: NFR-18; docs/ARCHITECTURE.md §9;
// brief f2-02a ("the enum values in the DDL CHECKs equal the contract enums").
func TestMigratedEnumsEqualContract(t *testing.T) {
	s, _ := migratedStore(t)
	objects := userObjects(t, s)
	commonSchema := loadSchema(t, "common.schema.json")
	eventSchema := loadSchema(t, "event.schema.json")
	common := func(name string) any { return dig(commonSchema, "$defs", name, "enum") }
	pairs := []struct {
		table, column string
		enum          any
		source        string
	}{
		{"sessions", "tenant", common("tenant"), "common tenant"},
		{"sessions", "state", common("session_state"), "common session_state"},
		{"sessions", "end_reason", common("session_end_reason"), "common session_end_reason"},
		{"leases", "tenant", common("tenant"), "common tenant"},
		{"leases", "class", common("class"), "common class"},
		{"leases", "gpu", common("gpu"), "common gpu"},
		{"leases", "state", common("lease_state"), "common lease_state"},
		{"leases", "end_reason", common("end_reason"), "common end_reason"},
		{"leases", "outcome", common("outcome"), "common outcome"},
		{"leases", "mode", common("mode"), "common mode"},
		{"daemon_starts", "mode", common("mode"), "common mode"},
		{"daemon_starts", "reset_cause", dig(eventSchema, "$defs", "daemon_payload", "properties", "reset_cause", "enum"), "event daemon_payload.reset_cause"},
		{"lease_waits", "reason", common("wait_reason"), "common wait_reason"},
		{"events", "kind", dig(eventSchema, "$defs", "kind", "enum"), "event kind"},
		{"events", "severity", common("severity"), "common severity"},
		{"switches", "key", common("switch_key"), "common switch_key"},
		{"switches", "actor", common("actor"), "common actor"},
		{"switches", "reason_code", common("reason_code"), "common reason_code"},
	}
	for _, p := range pairs {
		want, ok := stringList(p.enum)
		if !ok || len(want) == 0 {
			t.Errorf("schema enum %s not found", p.source)
			continue
		}
		obj, ok := objects[p.table]
		if !ok || obj.typ != "table" {
			t.Errorf("migrated database has no table %s", p.table)
			continue
		}
		got, found := inList(obj.sql, p.column)
		if !found {
			t.Errorf("%s.%s has no enum CHECK in the migrated database (want %s)", p.table, p.column, p.source)
			continue
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s.%s CHECK = %v, %s = %v", p.table, p.column, got, p.source, want)
		}
	}
}
