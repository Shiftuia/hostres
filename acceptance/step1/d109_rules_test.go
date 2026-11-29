package acceptance_test

// D-109 contract rules read from repository files: tenant is a bounded free string whose bound equals the DDL
// CHECK (NFR-18 string-bound parity), and the clock_rebased event and clock_monotonic check are gone.

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// bytesBetween returns the bounds of `length(CAST(<column> AS BLOB)) BETWEEN lo AND hi` in a CREATE TABLE statement.
func bytesBetween(sql, column string) (lo, hi int, found bool) {
	_, after, ok := strings.Cut(sql, "length(CAST("+column+" AS BLOB)) BETWEEN ")
	if !ok {
		return 0, 0, false
	}
	fields := strings.Fields(after)
	if len(fields) < 3 || fields[1] != "AND" {
		return 0, 0, false
	}
	lo, err1 := strconv.Atoi(fields[0])
	hi, err2 := strconv.Atoi(strings.TrimRight(fields[2], ",)"))
	return lo, hi, err1 == nil && err2 == nil
}

// TestTenantBoundsEqualDDLChecks: the schema's minLength 1 and maxLength 64 (characters) and the DDL CHECK on
// sessions.tenant and leases.tenant (bytes, 4 bytes per character at most: 1..256) are the same bound, and
// tenant has no enum in the schema or the DDL. Spec: NFR-18 (string-bound parity); D-109; FR-2.
func TestTenantBoundsEqualDDLChecks(t *testing.T) {
	tenant := object(dig(loadSchemas(t)[commonSchema], "$defs", "tenant"))
	if tenant == nil {
		t.Fatal("common.schema.json has no $defs/tenant")
	}
	if _, has := tenant["enum"]; has {
		t.Error("$defs/tenant still has an enum; tenant is a free string (D-109)")
	}
	if tenant["type"] != "string" {
		t.Errorf("$defs/tenant type = %v, want string", tenant["type"])
	}
	minLen, err1 := strconv.Atoi(fmt.Sprint(tenant["minLength"]))
	maxLen, err2 := strconv.Atoi(fmt.Sprint(tenant["maxLength"]))
	if err1 != nil || err2 != nil {
		t.Fatalf("$defs/tenant needs integer minLength and maxLength, has %v", tenant)
	}
	if minLen != 1 || maxLen != 64 {
		t.Errorf("$defs/tenant minLength %v maxLength %v, want 1 and 64", minLen, maxLen)
	}
	up, _ := migrationSQL(t)
	for _, table := range []string{"sessions", "leases"} {
		stmt := createTable(t, up, table)
		lo, hi, found := bytesBetween(stmt, "tenant")
		if !found {
			t.Errorf("%s.tenant has no `length(CAST(tenant AS BLOB)) BETWEEN lo AND hi` CHECK", table)
			continue
		}
		if lo != minLen || hi != 4*maxLen {
			t.Errorf("%s.tenant CHECK is %d..%d bytes, want %v..%v (schema %v..%v characters, 4 bytes each)",
				table, lo, hi, minLen, 4*maxLen, minLen, maxLen)
		}
		if _, listed := inList(stmt, "tenant"); listed {
			t.Errorf("%s.tenant still has an IN (...) enum CHECK", table)
		}
	}
}

// TestNoClockRebasedAnywhere: no event kind clock_rebased in the schemas, metrics.alerts or the DDL, and no
// clock_monotonic health check. writer_stall stays. Spec: FR-7; FR-91; NFR-18; D-109.
func TestNoClockRebasedAnywhere(t *testing.T) {
	schemas := loadSchemas(t)
	kinds, _ := stringList(dig(schemas["event.schema.json"], "$defs", "kind", "enum"))
	if slices.Contains(kinds, "clock_rebased") {
		t.Error("event.schema.json kind enum still has clock_rebased")
	}
	if !slices.Contains(kinds, "writer_stall") {
		t.Error("event.schema.json kind enum lost writer_stall")
	}
	if _, has := object(dig(schemas["metrics.schema.json"], "properties", "alerts", "properties"))["clock_rebased"]; has {
		t.Error("metrics.alerts still has clock_rebased")
	}
	checks, ok := stringList(dig(schemas["health.schema.json"], "properties", "checks", "items", "properties", "check", "enum"))
	if !ok || len(checks) == 0 {
		t.Fatal("health.schema.json has no checks enum")
	}
	if slices.Contains(checks, "clock_monotonic") {
		t.Error("health checks still list clock_monotonic")
	}
	up, down := migrationSQL(t)
	for _, word := range []string{"clock_rebased", "clock_monotonic"} {
		if strings.Contains(up, word) || strings.Contains(down, word) {
			t.Errorf("%s mentions %s", migrationFile, word)
		}
	}
	for _, file := range slices.Sorted(maps.Keys(schemas)) {
		raw, err := os.ReadFile(filepath.Join(repoRoot, "contracts", "v1", file))
		if err != nil {
			t.Fatal(err)
		}
		for _, word := range []string{"clock_rebased", "clock_monotonic", "wall_minus_mono_ms"} {
			if strings.Contains(string(raw), word) {
				t.Errorf("contracts/v1/%s mentions %s", file, word)
			}
		}
	}
}
