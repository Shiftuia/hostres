package acceptance_test

// D-109 free tenant names: any tenant other than adhoc is a name with a token file $STATE_DIR/tokens/<tenant>
// (FR-2); only adhoc may not request interactive (FR-12); the interactive limit stays keyed by tenant (FR-37).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// openRaw sends a session open as raw bytes, so a body the schema would reject still reaches the daemon.
func (h *harness) openRaw(tenant, token string) reply {
	h.t.Helper()
	body := `{"tenant":` + quoteJSON(tenant) + `,"holder":"x","tenant_token":` + quoteJSON(token) + `}`
	return h.do(clientSocket, "POST", "/v1/sessions", "", "", []byte(body), "session.schema.json")
}

func quoteJSON(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20:
			b.WriteString("?")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// TestArbitraryTenantWithTokenFile: a tenant the daemon was never told about opens a session as soon as its token
// file exists, and its leases carry that name. Spec: FR-2; FR-12; FR-37; D-109; session.schema.json.
func TestArbitraryTenantWithTokenFile(t *testing.T) {
	h := newHarness(t)
	r := h.do(clientSocket, "POST", "/v1/sessions", "", "session-open.schema.json",
		map[string]any{"tenant": "reports", "holder": "acc-reports", "ttl_s": 600, "tenant_token": tenantTokens["reports"]}, "session.schema.json")
	ok2xx(t, r, "open as a made-up tenant with a token file")
	if r.obj["tenant"] != "reports" {
		t.Fatalf("session tenant = %v, want reports: %s", r.obj["tenant"], r.raw)
	}
	s := sess{id: str(t, r.obj, "session_id"), secret: str(t, r.obj, "secret"), tenant: "reports"}
	if got := h.dbString("SELECT tenant FROM sessions WHERE id = ?", s.id); got != "reports" {
		t.Fatalf("sessions.tenant = %q, want reports", got)
	}
	l := h.submitOK(s, leaseReq("L", "work", 1, 0, "none"))
	if l["tenant"] != "reports" {
		t.Fatalf("lease tenant = %v, want reports: %s", l["tenant"], dump(l))
	}
	id := str(t, l, "lease_id")
	if got := h.dbString("SELECT tenant FROM leases WHERE id = ?", id); got != "reports" {
		t.Fatalf("leases.tenant = %q, want reports", got)
	}
	if got := str(t, h.getLease(s, id), "tenant"); got != "reports" {
		t.Fatalf("lease view tenant = %q, want reports", got)
	}
	var sawTenant bool
	for _, e := range eventsOf(h.allEvents(), "session_opened", "") {
		if get(e, "payload", "tenant") == "reports" {
			sawTenant = true
		}
	}
	if !sawTenant {
		t.Error("no session_opened event carries tenant reports")
	}

	// Interactive from a non-adhoc made-up tenant is a normal request (FR-12): granted when it fits, queued when not.
	i := h.submitOK(s, leaseReq("I", "interactive", 2, 0, "none"))
	wantState(t, i, "granted", "")
	// FR-37: the limit (default 1) is keyed by this tenant name.
	j := h.submitOK(s, leaseReq("J", "interactive", 1, 0, "none"))
	wantState(t, j, "queued", "")
	wantReason(t, primary(t, j), "interactive_tenant_limit", "", 0)
}

// TestTenantNeedsItsTokenFile: no token file, a wrong token, or a name that cannot be a token file name is
// unauthorized with no session row. Spec: FR-2; D-109.
func TestTenantNeedsItsTokenFile(t *testing.T) {
	h := newHarness(t)
	tokDir := filepath.Join(h.stateDir, "tokens")
	good := strings32('c')
	sessions := func() int64 { return h.dbInt("SELECT count(*) FROM sessions") }
	before := sessions()

	// A token file exists for names that must still never match: dotted, in a subdirectory, with a backslash.
	if err := os.WriteFile(filepath.Join(tokDir, "a.b"), []byte(good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokDir, `a\b`), []byte(good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tokDir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokDir, "sub", "x"), []byte(good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.stateDir, "outside"), []byte(good+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, tenant, token string }{
		{"unknown tenant", "nosuchtenant", good},
		{"wrong token of a known tenant", "reports", good},
		{"dot in the name", "a.b", good},
		{"leading dot", ".hidden", good},
		{"dot dot", "..", good},
		{"slash into a subdirectory", "sub/x", good},
		{"path traversal", "../outside", good},
		{"absolute path", "/etc/passwd", good},
		{"backslash", `a\b`, good},
	} {
		r := h.openRaw(c.tenant, c.token)
		if r.status != 401 || r.code() != "unauthorized" {
			t.Errorf("%s (%q): %v, want 401 unauthorized (FR-2)", c.name, c.tenant, r)
		}
	}
	// A name of 256 bytes cannot be a file name. The schema caps tenant at 64 characters, so the schema check
	// may answer 400 first; either way nothing is stored.
	long := h.openRaw(strings.Repeat("t", 256), good)
	if long.status != 401 && long.status != 400 {
		t.Errorf("256-byte tenant: %v, want 401 unauthorized or 400 invalid_request", long)
	}
	if got := sessions(); got != before {
		t.Fatalf("%d session rows after the rejected opens, want %d (no side effects)", got, before)
	}
	for _, e := range h.allEvents() {
		if e["kind"] == "session_opened" {
			t.Fatalf("a rejected open emitted %v", e)
		}
	}

	// The known tenant with the right token still works afterwards.
	h.open("reports", 600)
}

// TestAdhocInteractiveIsRejectedAndStored: the one class rule left (FR-12): tenant adhoc, which has no token, gets
// rejected(class_not_allowed) with a stored lease, also on replay; every other class is fine for adhoc.
// Spec: FR-12; FR-11; D-109; lease/rejected-infeasible.
func TestAdhocInteractiveIsRejectedAndStored(t *testing.T) {
	h := newHarness(t)
	ad := h.open("adhoc", 600)
	req := leaseReq("cls", "interactive", 1, 0, "none")
	r := h.submit(ad, req)
	wantErr(t, r, "lease_rejected")
	id := str(t, r.obj, "lease_id")
	tombstone(t, r, id, "rejected", "class_not_allowed")
	if got := h.dbString("SELECT state || '/' || end_reason FROM leases WHERE id = ?", id); got != "rejected/class_not_allowed" {
		t.Fatalf("stored lease %q, want rejected/class_not_allowed", got)
	}
	if got := h.dbString("SELECT tenant FROM leases WHERE id = ?", id); got != "adhoc" {
		t.Fatalf("stored tenant %q, want adhoc", got)
	}
	r2 := h.submit(ad, req)
	wantErr(t, r2, "lease_rejected")
	if r2.obj["lease_id"] != id {
		t.Fatal("a rejected replay got another lease id")
	}
	wantState(t, h.submitOK(ad, leaseReq("w", "work", 1, 0, "none")), "granted", "")
}
