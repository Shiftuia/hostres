package acceptance_test

// Strictness of the decoders beyond the committed invalid examples. Each mutation starts from a valid example,
// changes one thing, and must be rejected. Every row was checked to be rejected by the schema itself
// (draft 2020-12 with the format checks of scripts/check-contracts.py), so these tests ask for nothing the
// contract does not already say.

import (
	"strconv"
	"strings"
	"testing"
)

// unknownMember is a member name that no schema defines.
const unknownMember = "x_unknown_acceptance"

// TestUnknownMembersRejectedAtEveryDepth adds one unknown member to every object of every valid example
// (the root, nested records, event payloads, grant env, wait_ms_by_reason, array items). Every object in
// contracts/v1 is closed, so each mutation must be rejected.
// Spec: brief f2-01a item 3 ("unknown fields disallowed"); NFR-11 (fail closed); contracts/README.md.
func TestUnknownMembersRejectedAtEveryDepth(t *testing.T) {
	for _, ex := range validExamples(t, "") {
		t.Run(ex.id(), func(t *testing.T) {
			dec := decoderFor(t, ex.schema)
			var ptrs []string
			objectPointers(mustParseJSON(t, "example", ex.data), "", &ptrs)
			for _, ptr := range ptrs {
				doc := mustParseJSON(t, "example", ex.data)
				obj, err := getPointer(doc, ptr)
				if err != nil {
					t.Fatal(err)
				}
				object(obj)[unknownMember] = 1
				data := mustMarshal(t, doc)
				if _, err := dec(data); err == nil {
					t.Errorf("accepted an unknown member at %s/%s", ptrOrRoot(ptr), unknownMember)
				}
			}
		})
	}
}

// TestMemberNamesAreCaseSensitive renames each member of every object of every valid example to another case
// ("class" -> "CLASS", "HOSTRES_LEASE" -> "hostres_lease"). JSON member names are case-sensitive; a decoder
// that matches names case-insensitively (encoding/json v1 does by default) accepts what the schema rejects.
// Spec: NFR-11 (fail closed); brief f2-01a item 3 (strict decoding).
func TestMemberNamesAreCaseSensitive(t *testing.T) {
	for _, ex := range validExamples(t, "") {
		t.Run(ex.id(), func(t *testing.T) {
			dec := decoderFor(t, ex.schema)
			var ptrs []string
			objectPointers(mustParseJSON(t, "example", ex.data), "", &ptrs)
			for _, ptr := range ptrs {
				obj, err := getPointer(mustParseJSON(t, "example", ex.data), ptr)
				if err != nil {
					t.Fatal(err)
				}
				for key := range object(obj) {
					renamed := strings.ToUpper(key)
					if renamed == key {
						renamed = strings.ToLower(key)
					}
					if renamed == key {
						continue // no letters to change
					}
					doc := mustParseJSON(t, "example", ex.data)
					target, err := getPointer(doc, ptr)
					if err != nil {
						t.Fatal(err)
					}
					m := object(target)
					m[renamed] = m[key]
					delete(m, key)
					if _, err := dec(mustMarshal(t, doc)); err == nil {
						t.Errorf("accepted member %q in place of %q at %s", renamed, key, ptrOrRoot(ptr))
					}
				}
			}
		})
	}
}

// enumLeaves are string members of valid examples whose schema is an enum (or const). Replacing each value with
// one outside the enum must be rejected. Together they cover every enum of common.schema.json and every inline
// enum that a valid example uses. Free-text members whose value happens to equal an enum value (holder labels)
// are not listed.
var enumLeaves = []struct{ dir, file, ptr string }{
	{"error", "cursor-unknown.json", "/code"},
	{"error", "tombstone.json", "/end_reason"},
	{"error", "not-placed.json", "/lease_state"},
	{"error", "session-ended.json", "/session_end_reason"},
	{"event", "lease-confirm-denied.json", "/kind"},
	{"event", "lease-confirm-denied.json", "/severity"},
	{"event", "lease-confirm-denied.json", "/payload/cause"},
	{"event", "lease-confirm-denied.json", "/payload/lease_state"},
	{"event", "lease-expired-after-drain.json", "/payload/class"},
	{"event", "lease-expired-after-drain.json", "/payload/end_reason"},
	{"event", "lease-expired-after-drain.json", "/payload/from_state"},
	{"event", "lease-expired-after-drain.json", "/payload/to_state"},
	{"event", "switch-changed-pause.json", "/payload/actor"},
	{"event", "switch-changed-pause.json", "/payload/key"},
	{"event", "switch-changed-pause.json", "/payload/reason_code"},
	{"event", "switch-changed-pause.json", "/payload/source"},
	{"event", "wait-changed.json", "/payload/reasons/0/reason"},
	{"event", "wait-changed.json", "/payload/reasons/0/resource"},
	{"grant", "cgroup.json", "/env/HOSTRES_GPU"},
	{"grant", "cgroup.json", "/mode"},
	{"health", "degraded-dbus-down.json", "/checks/0/check"},
	{"health", "degraded-dbus-down.json", "/checks/0/result"},
	{"health", "degraded-dbus-down.json", "/mode"},
	{"health", "degraded-dbus-down.json", "/status"},
	{"heartbeat-response", "faro-resumed-after-restart.json", "/leases/0/state"},
	{"heartbeat-response", "faro-resumed-after-restart.json", "/state"},
	{"lease", "cancelled-by-client.json", "/class"},
	{"lease", "cancelled-by-client.json", "/end_reason"},
	{"lease", "cancelled-by-client.json", "/outcome"},
	{"lease", "cancelled-by-client.json", "/request/class"},
	{"lease", "cancelled-by-client.json", "/request/gpu"},
	{"lease", "cancelled-by-client.json", "/state"},
	{"lease", "cgroup-granted-confirmed.json", "/grant/env/HOSTRES_GPU"},
	{"lease", "cgroup-granted-confirmed.json", "/grant/mode"},
	{"lease", "try-once-timed-out.json", "/wait/reasons/0/reason"},
	{"lease", "variants-queued.json", "/wait/reasons/0/resource"},
	{"lease-request", "faro-agent.json", "/class"},
	{"lease-request", "faro-agent.json", "/gpu"},
	{"metrics", "since-start.json", "/mode"},
	{"release-receipt", "cancelled-while-queued.json", "/end_reason"},
	{"release-receipt", "cancelled-while-queued.json", "/outcome"},
	{"release-receipt", "cancelled-while-queued.json", "/state"},
	{"release-request", "success.json", "/outcome"},
	{"revoke-request", "zombie.json", "/actor"},
	{"revoke-request", "zombie.json", "/reason_code"},
	{"session", "expired-peer-exited.json", "/end_reason"},
	{"session", "expired-peer-exited.json", "/state"},
	{"session-close", "success.json", "/outcome"},
	{"status", "variants-waits-for-render.json", "/capacity/gpu/scan/scan_scope"},
	{"status", "variants-waits-for-render.json", "/leases/0/class"},
	{"status", "variants-waits-for-render.json", "/leases/0/grant/env/HOSTRES_GPU"},
	{"status", "variants-waits-for-render.json", "/leases/0/grant/mode"},
	{"status", "variants-waits-for-render.json", "/leases/0/request/class"},
	{"status", "variants-waits-for-render.json", "/leases/0/request/gpu"},
	{"status", "variants-waits-for-render.json", "/leases/0/state"},
	{"status", "variants-waits-for-render.json", "/leases/2/wait/reasons/0/reason"},
	{"status", "variants-waits-for-render.json", "/leases/2/wait/reasons/0/resource"},
	{"status", "variants-waits-for-render.json", "/mode"},
	{"status", "variants-waits-for-render.json", "/switches/0/actor"},
	{"status", "variants-waits-for-render.json", "/switches/0/key"},
	{"status", "variants-waits-for-render.json", "/switches/0/reason_code"},
	{"status", "variants-waits-for-render.json", "/switches/0/source"},
	{"switch-record", "capacity.json", "/actor"},
	{"switch-record", "capacity.json", "/key"},
	{"switch-record", "capacity.json", "/reason_code"},
	{"switch-record", "capacity.json", "/source"},
	{"switch-set", "capacity.json", "/actor"},
	{"switch-set", "capacity.json", "/key"},
	{"switch-set", "capacity.json", "/reason_code"},
	{"wait-status", "try-once-behind-preparation.json", "/reasons/0/reason"},
	{"wait-status", "variants-waits-for-gpu.json", "/reasons/0/resource"},
}

// TestUnknownEnumValuesRejected replaces enum values with a value outside the enum.
// Spec: NFR-11 (unknown enum values are rejected); brief f2-01a item 3; contracts/README.md (enums).
func TestUnknownEnumValuesRejected(t *testing.T) {
	for _, row := range enumLeaves {
		name := row.dir + "/" + row.file + "#" + row.ptr
		t.Run(name, func(t *testing.T) {
			doc := mustParseJSON(t, "example", readExample(t, row.dir, row.file))
			old, err := getPointer(doc, row.ptr)
			if err != nil {
				t.Fatal(err)
			}
			if _, isString := old.(string); !isString {
				t.Fatalf("%s is a %s, not an enum string", row.ptr, kindOf(old))
			}
			if _, err := setPointer(doc, row.ptr, "zz_not_in_enum"); err != nil {
				t.Fatal(err)
			}
			dec := decoderFor(t, row.dir+schemaSuffix)
			if _, err := dec(mustMarshal(t, doc)); err == nil {
				t.Errorf("accepted %q at %s (enum value was %q)", "zz_not_in_enum", row.ptr, old)
			}
		})
	}
}

// formatAndBoundRows set one member of a valid example to a value that breaks a type, format, length or range
// rule of its schema; value is raw JSON. why names the rule.
var formatAndBoundRows = []struct{ dir, file, ptr, value, why string }{
	{"lease-request", "faro-agent.json", "/cpu_tokens", `257`, "cpu_tokens maximum 256"},
	{"lease-request", "faro-agent.json", "/cpu_tokens", `-1`, "cpu_tokens minimum 0"},
	{"lease-request", "faro-agent.json", "/cpu_tokens", `1.5`, "integers only"},
	{"lease-request", "faro-agent.json", "/cpu_tokens", `"4"`, "integer, not string"},
	{"lease-request", "faro-agent.json", "/mem_mib", `1048577`, "mem_mib maximum"},
	{"lease-request", "faro-agent.json", "/max_hold_s", `0`, "max_hold_s minimum 1"},
	{"lease-request", "faro-agent.json", "/wait_timeout_s", `604801`, "wait_timeout_s maximum"},
	{"lease-request", "faro-agent.json", "/request_id", `""`, "request_id minLength 1"},
	{"lease-request", "faro-agent.json", "/gpu", `null`, "gpu is required and not nullable"},
	{"session-open", "faro-restartable.json", "/ttl_s", `9`, "ttl_s minimum 10"},
	{"session-open", "faro-restartable.json", "/ttl_s", `601`, "ttl_s maximum 600"},
	{"session-open", "faro-restartable.json", "/bind_peer", `"false"`, "boolean, not string"},
	{"session-open", "faro-restartable.json", "/tenant_token", `"short"`, "secret minLength 32"},
	{"session-open", "faro-restartable.json", "/holder", `""`, "label minLength 1"},
	{"session-open", "faro-restartable.json", "/tenant", `""`, "tenant minLength 1 (D-109)"},
	{"session-open", "faro-restartable.json", "/tenant", strconv.Quote(strings.Repeat("t", 65)), "tenant maxLength 64 (D-109)"},
	{"session-open", "faro-restartable.json", "/tenant", `1`, "tenant is a string"},
	{"lease", "cancelled-by-client.json", "/tenant", `""`, "tenant minLength 1 (D-109)"},
	{"lease", "cancelled-by-client.json", "/tenant", strconv.Quote(strings.Repeat("t", 65)), "tenant maxLength 64 (D-109)"},
	{"session", "expired-peer-exited.json", "/tenant", strconv.Quote(strings.Repeat("t", 65)), "tenant maxLength 64 (D-109)"},
	{"event", "lease-expired-after-drain.json", "/payload/tenant", `""`, "event payload tenant minLength 1 (D-109)"},
	{"lease", "cgroup-granted-confirmed.json", "/lease_id", `"0193a6f0-2a00-7b11-9c22-0d33e44f00zz"`, "format uuid: hex digits only"},
	{"lease", "cgroup-granted-confirmed.json", "/lease_id", `"0193a6f02a00-7b11-9c22-0d33e44f0001-"`, "format uuid: 8-4-4-4-12 groups"},
	{"lease", "cgroup-granted-confirmed.json", "/session_id", `"not-a-uuid"`, "format uuid"},
	{"lease", "cgroup-granted-confirmed.json", "/seq", `0`, "lease_seq minimum 1"},
	{"lease", "cgroup-granted-confirmed.json", "/rev", `-1`, "rev minimum 0"},
	{"lease", "cgroup-granted-confirmed.json", "/host_id", `"host_name"`, "format hostname: no underscore"},
	{"lease", "cgroup-granted-confirmed.json", "/host_id", `"-host"`, "format hostname: no leading hyphen"},
	{"lease", "cgroup-granted-confirmed.json", "/host_id", `""`, "host_id minLength 1"},
	{"lease", "cgroup-granted-confirmed.json", "/granted_at", `"2026-13-01T00:00:00Z"`, "format date-time: month 13"},
	{"lease", "cgroup-granted-confirmed.json", "/granted_at", `"26.11.2026 10:00"`, "format date-time: RFC 3339"},
	{"lease", "cgroup-granted-confirmed.json", "/enqueued_at", `"2026-11-26T10:00:00"`, "format date-time: offset required"},
	{"lease", "cgroup-granted-confirmed.json", "/grant/cpu_weight", `10001`, "cpu_weight maximum 10000"},
	{"lease", "cgroup-granted-confirmed.json", "/grant/threads", `0`, "threads minimum 1"},
	{"lease", "cgroup-granted-confirmed.json", "/grant/env/HOSTRES_ENDPOINT", `"relative/path"`, "format uri: scheme required"},
	{"lease", "cgroup-granted-confirmed.json", "/grant/env/HOSTRES_CPU", `"1234"`, "HOSTRES_CPU maxLength 3"},
	{"lease", "cgroup-granted-confirmed.json", "/request/cpu_tokens", `300`, "embedded lease-request bounds"},
	{"health", "ok.json", "/contract_version/major", `2`, "contract_version major const 1"},
	{"health", "ok.json", "/contract_version/minor", `-1`, "minor minimum 0"},
	{"health", "ok.json", "/recovering", `"no"`, "boolean, not string"},
	{"health", "ok.json", "/checks", `{}`, "array, not object"},
	{"wait-status", "variants-waits-for-gpu.json", "/reasons", `[]`, "reasons minItems 1"},
	{"wait-status", "variants-waits-for-gpu.json", "/position", `0`, "position minimum 1"},
	{"wait-status", "variants-waits-for-gpu.json", "/reasons/0/short_by", `0`, "short_by minimum 1"},
	{"usage-summary", "render.json", "/wall_ms", `-1`, "wall_ms minimum 0"},
	{"usage-summary", "render.json", "/measured", `1`, "boolean, not integer"},
	{"event", "lease-granted.json", "/seq", `0`, "event_seq minimum 1"},
	{"event", "lease-granted.json", "/payload", `[]`, "payload is an object"},
	{"event", "lease-granted.json", "/severity", `"warning"`, "severity fixed per kind (lease_granted = info)"},
	{"event", "lease-granted.json", "/at", `"2026-11-26 10:00:00Z"`, "format date-time: T separator"},
	{"switch-set", "capacity.json", "/value", `0`, "cpu_capacity_tokens minimum 1"},
	{"switch-set", "capacity.json", "/value", `257`, "value maximum 256"},
	{"switch-set", "pause-work.json", "/value", `2`, "pause_<class> is 0 or 1"},
	{"switch-set", "capacity.json", "/note", strconv.Quote(strings.Repeat("x", 501)), "note maxLength 500"},
	{"switch-set", "capacity.json", "/actor", `null`, "actor is required and not nullable"},
	{"status", "variants-waits-for-render.json", "/capacity/gpu/render_minor", `127`, "render_minor minimum 128"},
	{"status", "variants-waits-for-render.json", "/psi/cpu_some_avg10_bp", `10001`, "basis points maximum 10000"},
	{"error", "tombstone.json", "/retry_after_s", `0`, "retry_after_s minimum 1"},
	{"metrics", "since-start.json", "/last_event_seq", `0`, "last_event_seq minimum 1"},
	{"release-receipt", "released.json", "/replay", `"true"`, "boolean, not string"},
	{"session", "opened.json", "/secret", `""`, "secret minLength 32"},
	{"grant", "cgroup.json", "/threads", `257`, "threads maximum 256"},
	{"grant", "slots.json", "/cpu_weight", `100`, "slots mode: cpu_weight is null"},
	{"heartbeat-response", "faro-resumed-after-restart.json", "/expires_at", `"yesterday"`, "format date-time"},
	{"heartbeat-response", "faro-resumed-after-restart.json", "/leases/0/rev", `-1`, "lease_brief rev minimum 0"},
	{"switch-record", "capacity.json", "/value", `257`, "value maximum 256"},
	{"revoke-request", "zombie.json", "/note", strconv.Quote(strings.Repeat("x", 501)), "note maxLength 500"},
	{"session-close", "success.json", "/outcome", `null`, "outcome is required and not nullable"},
	{"release-request", "success.json", "/outcome", `1`, "outcome is a string enum"},
}

// TestFormatAndBoundViolationsRejected checks the rules that generated Go types alone do not carry: formats
// (uuid, date-time with offset, hostname, uri), string lengths, integer ranges and integer-ness, const values.
// Spec: brief f2-01a item 3 ("generated types plus hand-written checks"); contracts/README.md (no regex: uuid,
// date-time, integers, length-bounded strings); NFR-11; NFR-17 (the checks use no regex).
func TestFormatAndBoundViolationsRejected(t *testing.T) {
	for _, row := range formatAndBoundRows {
		name := row.dir + "/" + row.file + "#" + row.ptr + " (" + row.why + ")"
		t.Run(name, func(t *testing.T) {
			doc := mustParseJSON(t, "example", readExample(t, row.dir, row.file))
			val := mustParseJSON(t, "replacement", []byte(row.value))
			if _, err := setPointer(doc, row.ptr, val); err != nil {
				t.Fatal(err)
			}
			dec := decoderFor(t, row.dir+schemaSuffix)
			if _, err := dec(mustMarshal(t, doc)); err == nil {
				t.Errorf("accepted %s at %s; rule: %s", truncate(row.value), row.ptr, row.why)
			}
		})
	}
}

// uuidv7Rows set one identity of a valid example to a raw JSON string. accept says whether the decoder must accept
// the result. Broker identities (everything through common.schema.json#/$defs/uuid) are canonical lowercase
// UUIDv7: version nibble (index 14) 7, variant nibble (index 19) 8, 9, a or b. boot_id is a generic uuid.
var uuidv7Rows = []struct {
	dir, file, ptr, value string
	accept                bool
	why                   string
}{
	{"lease", "cgroup-granted-confirmed.json", "/lease_id", `"0193a6e9-2222-4aaa-8bbb-ccccdddd0002"`, false, "lease_id UUIDv4: version nibble must be 7"},
	{"lease", "cgroup-granted-confirmed.json", "/lease_id", `"0193a6e9-2222-7aaa-cbbb-ccccdddd0002"`, false, "lease_id variant nibble c: must be 8, 9, a or b"},
	{"lease", "cgroup-granted-confirmed.json", "/lease_id", `"0193A6E9-2222-7AAA-8BBB-CCCCDDDD0002"`, false, "lease_id uppercase: canonical lowercase only"},
	{"lease", "cgroup-granted-confirmed.json", "/session_id", `"0193a5d0-0001-4000-8000-00000000fa20"`, false, "session_id UUIDv4"},
	{"event", "lease-granted.json", "/event_id", `"0193a6f3-aaaa-7bbb-7ccc-dddddddd1203"`, false, "event_id variant nibble 7"},
	{"event", "lease-granted.json", "/instance_id", `"0193a5c0-0000-1000-8000-000000000003"`, false, "instance_id UUIDv1"},
	{"status", "variants-waits-for-render.json", "/capacity/gpu/holder_lease_id", `"0193a6e8-7f10-4c01-8d02-1e03f4a5b6c7"`, false, "holder_lease_id UUIDv4"},
	{"lease", "cgroup-granted-confirmed.json", "/lease_id", `"0193a6e9-2222-7aaa-bbbb-ccccdddd0002"`, true, "lease_id UUIDv7 with variant b (control)"},
	{"status", "variants-waits-for-render.json", "/boot_id", `"5e0b1c2d-3e4f-4a5b-9c6d-7e8f9a0b1c2d"`, true, "boot_id UUIDv4 stays a generic uuid"},
}

// TestBrokerIdentitiesMustBeUUIDv7 checks the uuidv7 format through the registry: a UUIDv4, a wrong variant, or an
// uppercase broker identity is rejected; a valid UUIDv7 and a UUIDv4 boot_id are accepted.
// Spec: review 0005 R-3 (broker identities are UUIDv7; boot_id stays uuid); NFR-11; NFR-17 (checked without regex).
func TestBrokerIdentitiesMustBeUUIDv7(t *testing.T) {
	for _, row := range uuidv7Rows {
		name := row.dir + "/" + row.file + "#" + row.ptr + " (" + row.why + ")"
		t.Run(name, func(t *testing.T) {
			doc := mustParseJSON(t, "example", readExample(t, row.dir, row.file))
			old, err := getPointer(doc, row.ptr)
			if err != nil {
				t.Fatal(err)
			}
			if _, isString := old.(string); !isString {
				t.Fatalf("%s is a %s, not an identity string", row.ptr, kindOf(old))
			}
			if _, err := setPointer(doc, row.ptr, mustParseJSON(t, "replacement", []byte(row.value))); err != nil {
				t.Fatal(err)
			}
			_, err = decoderFor(t, row.dir+schemaSuffix)(mustMarshal(t, doc))
			switch {
			case row.accept && err != nil:
				t.Errorf("rejected %s at %s: %v; rule: %s", row.value, row.ptr, err, row.why)
			case !row.accept && err == nil:
				t.Errorf("accepted %s at %s; rule: %s", row.value, row.ptr, row.why)
			}
		})
	}
}

// TestInputMustBeOneJSONObject feeds each strict decoder inputs that are not exactly one JSON object.
// Surrounding whitespace is allowed; anything else after the value is not.
// Spec: NFR-11 (fail closed); brief f2-01a item 3 (strict decoding); every message schema has type object.
func TestInputMustBeOneJSONObject(t *testing.T) {
	for _, schema := range messageSchemas(t) {
		t.Run(schema, func(t *testing.T) {
			dir := strings.TrimSuffix(schema, schemaSuffix)
			valid := validExamples(t, dir)
			if len(valid) == 0 {
				t.Fatalf("no valid example for %s", schema)
			}
			body := strings.TrimSpace(string(valid[0].data))
			dec := decoderFor(t, schema)
			if _, err := dec([]byte("\n\t " + body + " \n")); err != nil {
				t.Errorf("rejected a valid example wrapped in whitespace: %v", err)
			}
			for _, input := range []string{
				``, ` `, `null`, `[]`, `"x"`, `1`, `true`, `{`,
				body + ` {}`,
				body + ` x`,
				body + body,
				`[` + body + `]`,
			} {
				if _, err := dec([]byte(input)); err == nil {
					t.Errorf("accepted %q", truncate(input))
				}
			}
		})
	}
}

func truncate(s string) string {
	if len(s) > 80 {
		return s[:80] + "..."
	}
	return s
}
