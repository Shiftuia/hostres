package acceptance_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Compile an external consumer separately so missing exports report a red acceptance test.
func TestContractLeafExportsWireFacts(t *testing.T) {
	schemas := loadSchemas(t)
	codes, ok := stringList(dig(schemas[commonSchema], "$defs", "error_code", "enum"))
	if !ok || len(codes) == 0 {
		t.Fatal("common schema has no error code enum")
	}
	wantStatuses := map[string][]int{
		"invalid_request": {400, 404, 405}, "unauthorized": {401}, "forbidden": {403}, "not_owner": {403}, "not_placed": {403},
		"unknown_session": {404}, "unknown_lease": {404}, "idempotency_conflict": {409}, "invalid_transition": {409},
		"session_ended": {410}, "lease_released": {410}, "lease_expired": {410}, "lease_cancelled": {410},
		"lease_timed_out": {410}, "lease_revoked": {410}, "cursor_unknown": {410}, "lease_rejected": {422},
		"unsupported_version": {426}, "daemon_recovering": {503}, "internal": {500, 503},
	}
	slices.Sort(codes)
	if !slices.Equal(codes, slices.Sorted(maps.Keys(wantStatuses))) {
		t.Fatal("update the HTTP status oracle for the error code schema")
	}
	wantNumbers := map[string]int{
		"ExitSuccess": 0, "ExitFailure": 1, "ExitUsage": 2, "ExitRejected": 65, "ExitUnavailable": 69,
		"ExitTempFail": 75, "ExitLeaseLost": 77, "ExitInterrupted": 130,
		"MaxNameBytes": 255, "MaxLeasePollSeconds": 60,
	}
	for _, b := range schemaNumericFacts {
		wantNumbers[b.name] = schemaNumber(t, schemas, b)
	}

	got := readWireFacts(t, codes, slices.Sorted(maps.Keys(wantNumbers)))
	for _, code := range codes {
		slices.Sort(got.Statuses[code])
		if !slices.Equal(got.Statuses[code], wantStatuses[code]) {
			t.Errorf("statuses for %s = %v, want %v", code, got.Statuses[code], wantStatuses[code])
		}
	}
	if len(got.Unknown) != 0 {
		t.Errorf("unknown code has statuses %v", got.Unknown)
	}
	if slices.Contains(got.StatusesAfterWrite, 999) {
		t.Error("mutating the HTTP status lookup result changed later lookups")
	}
	for _, name := range slices.Sorted(maps.Keys(wantNumbers)) {
		if n, ok := got.Numbers[name]; !ok || n != wantNumbers[name] {
			t.Errorf("%s = %d (present = %t), want %d", name, n, ok, wantNumbers[name])
		}
	}
	for _, b := range []numericFact{
		{"MinTTLSeconds", "session.schema.json", "properties", "ttl_s", "minimum"},
		{"MaxTTLSeconds", "session.schema.json", "properties", "ttl_s", "maximum"},
		{"MinTTLSeconds", "heartbeat-response.schema.json", "properties", "ttl_s", "minimum"},
		{"MaxTTLSeconds", "heartbeat-response.schema.json", "properties", "ttl_s", "maximum"},
	} {
		if want := schemaNumber(t, schemas, b); got.Numbers[b.name] != want {
			t.Errorf("%s = %d, %s says %d", b.name, got.Numbers[b.name], b.file, want)
		}
	}
}

type numericFact struct{ name, file, section, field, keyword string }

var schemaNumericFacts = []numericFact{
	{"MinNameLength", commonSchema, "$defs", "tenant", "minLength"},
	{"MaxNameLength", commonSchema, "$defs", "tenant", "maxLength"},
	{"MinRequestIDLength", commonSchema, "$defs", "request_id", "minLength"},
	{"MaxRequestIDLength", commonSchema, "$defs", "request_id", "maxLength"},
	{"MinLabelLength", commonSchema, "$defs", "label", "minLength"},
	{"MaxLabelLength", commonSchema, "$defs", "label", "maxLength"},
	{"MaxNoteLength", commonSchema, "$defs", "note", "maxLength"},
	{"MaxEndpointLength", commonSchema, "$defs", "endpoint", "maxLength"},
	{"MaxHostIDLength", commonSchema, "$defs", "host_id", "maxLength"},
	{"MaxUnitNameLength", commonSchema, "$defs", "unit_name", "maxLength"},
	{"MinSecretLength", commonSchema, "$defs", "secret", "minLength"},
	{"MaxSecretLength", commonSchema, "$defs", "secret", "maxLength"},
	{"MinTTLSeconds", "session-open.schema.json", "properties", "ttl_s", "minimum"},
	{"MaxTTLSeconds", "session-open.schema.json", "properties", "ttl_s", "maximum"},
	{"DefaultTTLSeconds", "session-open.schema.json", "properties", "ttl_s", "default"},
	{"MinCPUTokens", "lease-request.schema.json", "properties", "cpu_tokens", "minimum"},
	{"MaxCPUTokens", "lease-request.schema.json", "properties", "cpu_tokens", "maximum"},
	{"MinMemMiB", "lease-request.schema.json", "properties", "mem_mib", "minimum"},
	{"MaxMemMiB", "lease-request.schema.json", "properties", "mem_mib", "maximum"},
	{"MinHoldSeconds", "lease-request.schema.json", "properties", "max_hold_s", "minimum"},
	{"MaxHoldSeconds", "lease-request.schema.json", "properties", "max_hold_s", "maximum"},
	{"MinWaitTimeoutSeconds", "lease-request.schema.json", "properties", "wait_timeout_s", "minimum"},
	{"MaxWaitTimeoutSeconds", "lease-request.schema.json", "properties", "wait_timeout_s", "maximum"},
	{"MinRetryAfterSeconds", "error.schema.json", "properties", "retry_after_s", "minimum"},
	{"MaxRetryAfterSeconds", "error.schema.json", "properties", "retry_after_s", "maximum"},
}

func schemaNumber(t *testing.T, schemas map[string]any, b numericFact) int {
	t.Helper()
	v := dig(schemas[b.file], b.section, b.field, b.keyword)
	n, ok := v.(json.Number)
	if !ok {
		t.Fatalf("%s: %s.%s has no %s number: %v", b.file, b.section, b.field, b.keyword, v)
	}
	i, err := n.Int64()
	if err != nil {
		t.Fatal(err)
	}
	return int(i)
}

type wireFacts struct {
	Statuses           map[string][]int
	StatusesAfterWrite []int
	Unknown            []int
	Numbers            map[string]int
}

func readWireFacts(t *testing.T, codes, numberNames []string) wireFacts {
	t.Helper()
	var probe strings.Builder
	probe.WriteString(`package main
import (
    "encoding/json"
    "os"
    facts "github.com/Shiftuia/hostres/contractv1/enum"
)
func main() {
    statuses := map[string][]int{}
`)
	for _, code := range codes {
		fmt.Fprintf(&probe, "statuses[%q] = facts.HTTPStatuses(facts.ErrorCode(%q))\n", code, code)
	}
	probe.WriteString(`
    copyToChange := facts.HTTPStatuses(facts.ErrorCodeInternal)
    if len(copyToChange) > 0 { copyToChange[0] = 999 }
    numbers := map[string]int{
`)
	for _, name := range numberNames {
		fmt.Fprintf(&probe, "%q: facts.%s,\n", name, name)
	}
	probe.WriteString(`
    }
    if err := json.NewEncoder(os.Stdout).Encode(map[string]any{
        "Statuses": statuses, "Numbers": numbers,
        "Unknown": facts.HTTPStatuses(facts.ErrorCode("unknown_future_code")),
        "StatusesAfterWrite": facts.HTTPStatuses(facts.ErrorCodeInternal),
    }); err != nil { panic(err) }
}
`)
	path := filepath.Join(t.TempDir(), "probe.go")
	if err := os.WriteFile(path, []byte(probe.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", "-mod=readonly", path)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "GOPROXY=off")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("contract leaf consumer failed: %v\n%s", err, out)
	}
	var got wireFacts
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode wire facts from consumer: %v\n%s", err, out)
	}
	return got
}
