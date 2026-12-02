package acceptance_test

// The schema-level part of the contract test, which replaces scripts/check-contracts.py and the enum
// comparison of scripts/check-migration.py: no regex keyword in any schema, known formats only, $id and $ref
// resolution, metrics.alerts = the warning and alert event kinds, and schema enums = DDL CHECK lists.
// These tests read repository files only and do not depend on the implementation.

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

// walkSchema calls visit for every member of every object in a parsed schema, with the JSON Pointer of the object.
func walkSchema(node any, ptr string, visit func(ptr, key string, value any)) {
	switch n := node.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(n)) {
			visit(ptr, k, n[k])
			walkSchema(n[k], ptr+"/"+k, visit)
		}
	case []any:
		for i, v := range n {
			walkSchema(v, ptr+"/"+strconv.Itoa(i), visit)
		}
	}
}

// TestSchemasUseNoRegexKeyword: no schema uses `pattern` or `patternProperties` (a property that happens to be
// named so is fine).
// INV-20
func TestSchemasUseNoRegexKeyword(t *testing.T) {
	for name, schema := range loadSchemas(t) {
		walkSchema(schema, "#", func(ptr, key string, _ any) {
			if (key == "pattern" || key == "patternProperties") && !strings.HasSuffix(ptr, "/properties") {
				t.Errorf("%s: forbidden keyword %s at %s", name, key, ptr)
			}
		})
	}
}

// knownFormats are the formats the strict decoders assert. The validator is jsonschema/v6 with these registered
// as project formats, each checked by structure without regex. uuidv7 is the broker
// identity format (review 0005, R-3); uuid stays for identities the broker does not mint (boot_id).
var knownFormats = map[string]bool{
	"date-time": true, "uuid": true, "uuidv7": true, "hostname": true, "uri": true, "actor-name": true,
}

// TestSchemaFormatsAreKnown: every format can be checked structurally by the strict decoders.
func TestSchemaFormatsAreKnown(t *testing.T) {
	for name, schema := range loadSchemas(t) {
		walkSchema(schema, "#", func(ptr, key string, value any) {
			if key != "format" || strings.HasSuffix(ptr, "/properties") {
				return
			}
			if f, isString := value.(string); !isString || !knownFormats[f] {
				t.Errorf("%s: format %v at %s has no structural check", name, value, ptr)
			}
		})
	}
}

// brokerIdentityDefs are the common $defs of identities the broker mints. All of them are UUIDv7 (review 0005,
// R-3). boot_id is read from the kernel, so it stays a generic uuid.
var brokerIdentityDefs = []string{"uuid", "lease_id", "session_id", "event_id", "instance_id"}

// isBrokerIdentityName reports whether a property name names a broker identity: lease_id, session_id, event_id,
// instance_id, or one of them with a prefix (holder_lease_id).
func isBrokerIdentityName(name string) bool {
	for _, d := range brokerIdentityDefs[1:] {
		if name == d || strings.HasSuffix(name, "_"+d) {
			return true
		}
	}
	return false
}

// resolvedFormat follows $ref, and a oneOf/anyOf whose only non-null branch is a schema, from node in file to
// the first node that has a `format`, and returns that format and where it was found.
func resolvedFormat(schemas map[string]any, file string, node any) (format, at string, err error) {
	at = file + "#"
	for range 16 {
		m := object(node)
		if m == nil {
			return "", at, fmt.Errorf("%s is not an object", at)
		}
		if f, isString := m["format"].(string); isString {
			return f, at, nil
		}
		if ref, isString := m["$ref"].(string); isString {
			where, next, rerr := resolveRef(schemas, file, ref)
			if rerr != nil {
				return "", at, rerr
			}
			file, _, _ = strings.Cut(where, "#")
			at, node = where, next
			continue
		}
		var branches []any
		for _, key := range []string{"oneOf", "anyOf"} {
			list, _ := m[key].([]any)
			for _, b := range list {
				if dig(b, "type") != "null" {
					branches = append(branches, b)
				}
			}
		}
		if len(branches) != 1 {
			return "", at, nil
		}
		node = branches[0]
	}
	return "", at, fmt.Errorf("$ref chain too deep at %s", at)
}

// TestBrokerIdentitiesAreUUIDv7: every broker identity resolves to `format: uuidv7`: the common $defs uuid,
// lease_id, session_id, event_id and instance_id, and every property in any schema named so (or *_lease_id and
// the like). boot_id resolves to the generic `format: uuid`, and no other node uses `format: uuid`, so no broker
// identity is left generic.
// INV-4
func TestBrokerIdentitiesAreUUIDv7(t *testing.T) {
	schemas := loadSchemas(t)
	for _, def := range brokerIdentityDefs {
		node := dig(schemas[commonSchema], "$defs", def)
		if node == nil {
			t.Errorf("%s: no $defs/%s", commonSchema, def)
			continue
		}
		if f, at, err := resolvedFormat(schemas, commonSchema, node); err != nil || f != "uuidv7" {
			t.Errorf("%s#/$defs/%s resolves to format %q at %s (err %v), want uuidv7", commonSchema, def, f, at, err)
		}
	}
	if f, at, err := resolvedFormat(schemas, commonSchema, dig(schemas[commonSchema], "$defs", "boot_id")); err != nil || f != "uuid" {
		t.Errorf("%s#/$defs/boot_id resolves to format %q at %s (err %v), want the generic uuid", commonSchema, f, at, err)
	}
	identities := 0
	for _, name := range slices.Sorted(maps.Keys(schemas)) {
		walkSchema(schemas[name], "#", func(ptr, key string, value any) {
			if key == "format" && value == "uuid" && !strings.HasSuffix(ptr, "/properties") && (name != commonSchema || ptr != "#/$defs/boot_id") {
				t.Errorf("%s: generic format uuid at %s; only boot_id may use it, broker identities are uuidv7", name, ptr)
			}
			if !strings.HasSuffix(ptr, "/properties") || !isBrokerIdentityName(key) {
				return
			}
			identities++
			if f, at, err := resolvedFormat(schemas, name, value); err != nil || f != "uuidv7" {
				t.Errorf("%s: %s/%s resolves to format %q at %s (err %v), want uuidv7", name, ptr, key, f, at, err)
			}
		})
	}
	if identities == 0 {
		t.Error("no broker identity property found in contracts/v1")
	}
}

// TestSchemasUseNoExtensionKeyword: no schema uses an `x-` keyword. Every rule a decoder enforces is a standard
// draft 2020-12 keyword or a registered format, so a plain draft 2020-12 validator with the project formats sees
// the whole contract. Member names under properties, $defs, dependentRequired and dependentSchemas are names,
// not keywords.
func TestSchemasUseNoExtensionKeyword(t *testing.T) {
	schemas := loadSchemas(t)
	for _, name := range slices.Sorted(maps.Keys(schemas)) {
		walkSchema(schemas[name], "#", func(ptr, key string, _ any) {
			for _, names := range []string{"/properties", "/$defs", "/dependentRequired", "/dependentSchemas"} {
				if strings.HasSuffix(ptr, names) {
					return
				}
			}
			if strings.HasPrefix(key, "x-") {
				t.Errorf("%s: extension keyword %s at %s", name, key, ptr)
			}
		})
	}
}

// TestSchemaIDsAndRefs: each schema is draft 2020-12, its $id is the contract base plus its file name, and every
// $ref resolves inside contracts/v1.
func TestSchemaIDsAndRefs(t *testing.T) {
	schemas := loadSchemas(t)
	for name, schema := range schemas {
		if got := dig(schema, "$schema"); got != "https://json-schema.org/draft/2020-12/schema" {
			t.Errorf("%s: $schema = %v", name, got)
		}
		if got := dig(schema, "$id"); got != schemaBase+name {
			t.Errorf("%s: $id = %v, want %s", name, got, schemaBase+name)
		}
		walkSchema(schema, "#", func(ptr, key string, value any) {
			if key != "$ref" || strings.HasSuffix(ptr, "/properties") {
				return
			}
			ref, isString := value.(string)
			if !isString {
				t.Errorf("%s: $ref at %s is not a string", name, ptr)
				return
			}
			if _, _, err := resolveRef(schemas, name, ref); err != nil {
				t.Errorf("%s: $ref %q at %s: %v", name, ref, ptr, err)
			}
		})
	}
}

// resolveRef resolves a relative $ref ("file.schema.json#/a/b", "#/a/b" or "file.schema.json") from file.
func resolveRef(schemas map[string]any, file, ref string) (string, any, error) {
	target, frag, _ := strings.Cut(ref, "#")
	if target == "" {
		target = file
	}
	node, ok := schemas[target]
	if !ok {
		return "", nil, fmt.Errorf("no schema %s in contracts/v1", target)
	}
	for _, part := range pointerParts(frag) {
		m := object(node)
		next, found := m[part]
		if m == nil || !found {
			return "", nil, fmt.Errorf("no %s in %s", frag, target)
		}
		node = next
	}
	return target + "#" + frag, node, nil
}

// eventSeverities returns the fixed severity of each event kind, read from the allOf rules of event.schema.json.
func eventSeverities(t *testing.T, schemas map[string]any) map[string]string {
	t.Helper()
	event := schemas["event.schema.json"]
	kinds, ok := stringList(dig(event, "$defs", "kind", "enum"))
	if !ok || len(kinds) == 0 {
		t.Fatal("event.schema.json: no $defs/kind enum")
	}
	out := map[string]string{}
	rules, _ := dig(event, "allOf").([]any)
	for _, rule := range rules {
		severity, isString := dig(rule, "then", "properties", "severity", "const").(string)
		if !isString {
			continue
		}
		kindRule := dig(rule, "if", "properties", "kind")
		matched, isList := stringList(dig(kindRule, "enum"))
		if !isList {
			c, isConst := dig(kindRule, "const").(string)
			if !isConst {
				t.Fatalf("event.schema.json: a severity rule matches kind by neither enum nor const")
			}
			matched = []string{c}
		}
		for _, k := range matched {
			if prev, dup := out[k]; dup && prev != severity {
				t.Errorf("event kind %s has two severities: %s and %s", k, prev, severity)
			}
			out[k] = severity
		}
	}
	for _, k := range kinds {
		if out[k] == "" {
			t.Errorf("event kind %s has no fixed severity (docs/ARCHITECTURE.md §8)", k)
		}
	}
	return out
}

func kindsWith(severities map[string]string, want ...string) []string {
	var out []string
	for k, s := range severities {
		if slices.Contains(want, s) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// archAlertKinds and archWarningKinds are the fixed alert and warning kinds of the spec.
var (
	archAlertKinds   = []string{"enforcement_error", "gpu_unleased_detected"}
	archWarningKinds = []string{"hold_overdue", "lease_confirm_denied", "lease_mem_throttled", "lease_wait_long", "lease_zombie", "orphan_slice", "strays_killed", "writer_stall"}
)

// TestEventSeveritiesMatchArchitecture: the severity fixed per kind in event.schema.json is the one the spec lists.
func TestEventSeveritiesMatchArchitecture(t *testing.T) {
	sev := eventSeverities(t, loadSchemas(t))
	if got := kindsWith(sev, "alert"); !slices.Equal(got, archAlertKinds) {
		t.Errorf("alert kinds = %v, docs/ARCHITECTURE.md §8 says %v", got, archAlertKinds)
	}
	if got := kindsWith(sev, "warning"); !slices.Equal(got, archWarningKinds) {
		t.Errorf("warning kinds = %v, docs/ARCHITECTURE.md §8 says %v", got, archWarningKinds)
	}
}

// TestMetricsAlertsAreWarningAndAlertKinds: metrics.alerts has exactly the warning and alert event kinds.
func TestMetricsAlertsAreWarningAndAlertKinds(t *testing.T) {
	schemas := loadSchemas(t)
	want := kindsWith(eventSeverities(t, schemas), "warning", "alert")
	got := slices.Sorted(maps.Keys(object(dig(schemas["metrics.schema.json"], "properties", "alerts", "properties"))))
	if !slices.Equal(got, want) {
		t.Errorf("metrics.alerts keys = %v, want the warning and alert kinds %v", got, want)
	}
}

// TestSummaryEndedByReasonMatchesEndReasonEnum: summary ended_by_reason keys equal common end_reason (and DDL).
func TestSummaryEndedByReasonMatchesEndReasonEnum(t *testing.T) {
	schemas := loadSchemas(t)
	want, ok := stringList(dig(schemas[commonSchema], "$defs", "end_reason", "enum"))
	if !ok || len(want) == 0 {
		t.Fatal("common.schema.json has no $defs/end_reason enum")
	}
	slices.Sort(want)
	got := slices.Sorted(maps.Keys(object(dig(schemas["summary.schema.json"], "$defs", "ended_by_reason", "properties"))))
	if !slices.Equal(got, want) {
		t.Errorf("summary ended_by_reason keys = %v, want end_reason enum %v", got, want)
	}
}

const migrationFile = "db/migrations/*.sql"

// migrationSQL returns the Up sections of every migration in order and their Down sections, with `--` comments
// removed. A later migration that rebuilds a table defines it again; createTable takes the last definition.
func migrationSQL(t *testing.T) (up, down string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(repoRoot, "db", "migrations", "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("list migrations: %v (%d)", err, len(files))
	}
	slices.Sort(files)
	var ups, downs []string
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read migration: %v", err)
		}
		_, rest, okUp := strings.Cut(string(data), "-- +goose Up")
		u, d, okDown := strings.Cut(rest, "-- +goose Down")
		if !okUp || !okDown {
			t.Fatalf("%s: missing goose Up or Down marker", filepath.Base(file))
		}
		ups, downs = append(ups, stripSQLComments(u)), append(downs, stripSQLComments(d))
	}
	return strings.Join(ups, "\n"), strings.Join(downs, "\n")
}

func stripSQLComments(sql string) string {
	var lines []string
	for line := range strings.SplitSeq(sql, "\n") {
		if i := strings.Index(line, "--"); i >= 0 {
			line = line[:i]
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// createTable returns the last CREATE TABLE statement of a table, on one line.
func createTable(t *testing.T, up, table string) string {
	t.Helper()
	start := strings.LastIndex(up, "CREATE TABLE "+table+" (")
	if start < 0 {
		t.Fatalf("%s: no CREATE TABLE %s", migrationFile, table)
	}
	end := strings.Index(up[start:], "\n)")
	if end < 0 {
		t.Fatalf("%s: CREATE TABLE %s does not end", migrationFile, table)
	}
	return strings.Join(strings.Fields(up[start:start+end]), " ")
}

func isIdentByte(c byte) bool {
	return c == '_' || ('0' <= c && c <= '9') || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z')
}

// inList returns the quoted values of the first `<column> IN (...)` in sql (plain string scanning).
func inList(sql, column string) ([]string, bool) {
	key := column + " IN ("
	from := 0
	for {
		i := strings.Index(sql[from:], key)
		if i < 0 {
			return nil, false
		}
		i += from
		if i > 0 && isIdentByte(sql[i-1]) {
			from = i + 1
			continue
		}
		body := sql[i+len(key):]
		j := strings.IndexByte(body, ')')
		if j < 0 {
			return nil, false
		}
		return splitSQLList(body[:j]), true
	}
}

func splitSQLList(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		out = append(out, strings.Trim(strings.TrimSpace(part), "'"))
	}
	return out
}

// TestSchemaEnumsEqualDDLChecks: every enum CHECK of the migration lists exactly the values of the matching enum in
// contracts/v1.
func TestSchemaEnumsEqualDDLChecks(t *testing.T) {
	schemas := loadSchemas(t)
	common := func(name string) any { return dig(schemas[commonSchema], "$defs", name, "enum") }
	event := schemas["event.schema.json"]
	pairs := []struct {
		table, column string
		enum          any
		source        string
	}{
		{"sessions", "state", common("session_state"), "common session_state"},
		{"sessions", "end_reason", common("session_end_reason"), "common session_end_reason"},
		{"leases", "class", common("class"), "common class"},
		{"leases", "gpu", common("gpu"), "common gpu"},
		{"leases", "state", common("lease_state"), "common lease_state"},
		{"leases", "end_reason", common("end_reason"), "common end_reason"},
		{"leases", "outcome", common("outcome"), "common outcome"},
		{"leases", "mode", common("mode"), "common mode"},
		{"daemon_starts", "mode", common("mode"), "common mode"},
		{"daemon_starts", "reset_cause", dig(event, "$defs", "daemon_payload", "properties", "reset_cause", "enum"), "event daemon_payload.reset_cause"},
		{"lease_waits", "reason", common("wait_reason"), "common wait_reason"},
		{"events", "kind", dig(event, "$defs", "kind", "enum"), "event kind"},
		{"events", "severity", common("severity"), "common severity"},
		{"switches", "key", common("switch_key"), "common switch_key"},
		{"switches", "reason_code", common("reason_code"), "common reason_code"},
	}
	up, _ := migrationSQL(t)
	for _, p := range pairs {
		want, ok := stringList(p.enum)
		if !ok || len(want) == 0 {
			t.Errorf("schema enum %s not found", p.source)
			continue
		}
		got, found := inList(createTable(t, up, p.table), p.column)
		if !found {
			t.Errorf("%s.%s has no enum CHECK (want %s)", p.table, p.column, p.source)
			continue
		}
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s.%s CHECK = %v, %s = %v", p.table, p.column, got, p.source, want)
		}
	}
}

// TestDDLSeverityMatchesEventSchema: the events severity CHECK (CASE WHEN kind IN (...)) fixes the same severity
// per kind as event.schema.json.
func TestDDLSeverityMatchesEventSchema(t *testing.T) {
	sev := eventSeverities(t, loadSchemas(t))
	up, _ := migrationSQL(t)
	events := createTable(t, up, "events")
	start := strings.Index(events, "severity = CASE")
	if start < 0 {
		t.Fatal("events: no severity CASE check")
	}
	seg, _, found := strings.Cut(events[start:], " END")
	if !found {
		t.Fatal("events: severity CASE has no END")
	}
	ddl := map[string][]string{}
	const when = "WHEN kind IN ("
	for {
		i := strings.Index(seg, when)
		if i < 0 {
			break
		}
		seg = seg[i+len(when):]
		j := strings.IndexByte(seg, ')')
		if j < 0 {
			t.Fatal("events: unterminated kind list in severity CASE")
		}
		kinds := splitSQLList(seg[:j])
		after, isThen := strings.CutPrefix(strings.TrimSpace(seg[j+1:]), "THEN '")
		severity, _, isQuoted := strings.Cut(after, "'")
		if !isThen || !isQuoted {
			t.Fatal("events: severity CASE branch is not WHEN kind IN (...) THEN '<severity>'")
		}
		ddl[severity] = append(ddl[severity], kinds...)
		seg = after
	}
	for _, level := range []string{"alert", "warning"} {
		got := ddl[level]
		slices.Sort(got)
		if want := kindsWith(sev, level); !slices.Equal(got, want) {
			t.Errorf("DDL %s kinds = %v, event.schema.json = %v", level, got, want)
		}
	}
	if !strings.Contains(seg, "ELSE 'info'") {
		t.Error("events: severity CASE does not default to 'info'")
	}
}

// TestDDLUsesNoPatternMatching: no migration uses GLOB, LIKE or REGEXP outside comments.
// INV-20
func TestDDLUsesNoPatternMatching(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(repoRoot, "db", "migrations", "*.sql"))
	if err != nil || len(paths) == 0 {
		t.Fatalf("list migrations: %v (%d files)", err, len(paths))
	}
	slices.Sort(paths)
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		sql := stripSQLComments(string(data))
		for i := 0; i < len(sql); {
			if !isIdentByte(sql[i]) {
				i++
				continue
			}
			j := i
			for j < len(sql) && isIdentByte(sql[j]) {
				j++
			}
			switch strings.ToUpper(sql[i:j]) {
			case "GLOB", "LIKE", "REGEXP":
				t.Errorf("%s uses %s", filepath.Base(p), sql[i:j])
			}
			i = j
		}
	}
}
