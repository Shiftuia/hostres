package acceptance_test

// Operator and read commands (the spec's sockets). HOSTRES_ENDPOINT points
// at the client socket in every test, as inside a lease: admin commands must still use admin.sock.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
)

// ok runs a command that must exit 0 and returns its stdout.
func (c *cliEnv) ok(args ...string) string {
	c.h.t.Helper()
	stdout, _ := c.run(c.env(), args...).wantCode(0)
	return stdout
}

// fails runs a command that must exit non-zero with a message on stderr.
func (c *cliEnv) fails(env []string, args ...string) string {
	c.h.t.Helper()
	p := c.run(env, args...)
	code := p.code()
	_, stderr := p.output()
	if code == 0 || strings.TrimSpace(stderr) == "" {
		c.h.t.Fatalf("hostres %v: exit %d stderr %q, want a failure with a message", args, code, stderr)
	}
	return stderr
}

func (h *harness) switchRow(key string) string {
	h.t.Helper()
	return h.dbString("SELECT value || ',' || actor || ',' || reason_code || ',' || coalesce(note, '') FROM switches_current WHERE key = ?", key)
}

func TestCLIStatusAndMetrics(t *testing.T) {
	c := newCLI(t, slotsMode())
	s := c.h.open("client-a", 600, false)
	held := c.h.submit(s, leaseReq("held", "work", 12, 0, "none"))
	queued := c.h.submit(s, leaseReq("queued", "bg", 1, 0, "none"))

	for cmd, schema := range map[string]string{"status": "status.schema.json", "metrics": "metrics.schema.json"} {
		out := c.ok(cmd, "--json")
		if _, err := contractv1.Decode(schema, []byte(out)); err != nil {
			t.Fatalf("hostres %s --json does not validate against %s: %v\n%s", cmd, schema, err, out)
		}
		obj := decodeObj(t, []byte(out))
		if obj["host_id"] != testHostID {
			t.Fatalf("%s: host_id %v", cmd, obj["host_id"])
		}
		if cmd == "status" && (!strings.Contains(out, held) || !strings.Contains(out, queued)) {
			t.Fatalf("status --json does not list both leases:\n%s", out)
		}
		if plain := c.ok(cmd); strings.TrimSpace(plain) == "" {
			t.Fatalf("hostres %s printed nothing", cmd)
		}
	}
}

func TestCLIPauseResumeAndSwitch(t *testing.T) {
	c := newCLI(t, slotsMode())
	h := c.h
	c.ok("pause", "work", "prod")
	for _, key := range []string{"pause_work", "pause_prod"} {
		if got := h.switchRow(key); got != "1,cli,operator_request," {
			t.Fatalf("%s row %q, want value 1 by cli for operator_request", key, got)
		}
	}
	s := h.open("client-a", 600, false)
	id := h.submit(s, leaseReq("L", "work", 1, 0, "none"))
	h.wantLease(id, "queued")
	c.ok("resume", "--actor", "alice", "--reason", "maintenance", "--note", "done for today", "work", "prod")
	for _, key := range []string{"pause_work", "pause_prod"} {
		if got := h.switchRow(key); got != "0,alice,maintenance,done for today" {
			t.Fatalf("%s row %q", key, got)
		}
	}
	h.awaitLeaseState(id, "granted")
	c.ok("pause", "interactive", "bg")
	if h.switchRow("pause_interactive") == "" || h.dbInt("SELECT count(*) FROM switches") != 6 {
		t.Fatal("every pause and resume writes one row per class (FR-71)")
	}
	c.ok("switch", "set", "cpu_capacity_tokens", "6")
	if got := h.switchRow("cpu_capacity_tokens"); got != "6,cli,operator_request," {
		t.Fatalf("cpu_capacity_tokens row %q", got)
	}
	c.ok("switch", "set", "--actor", "bob", "--reason", "capacity_change", "cpu_capacity_tokens", "8")
	if got := h.switchRow("cpu_capacity_tokens"); got != "8,bob,capacity_change," {
		t.Fatalf("cpu_capacity_tokens row %q", got)
	}
	if n := len(eventsOf(h.events(), "switch_changed")); n != 8 {
		t.Fatalf("%d switch_changed events, want 8", n)
	}
}

func TestCLIRevoke(t *testing.T) {
	c := newCLI(t, slotsMode())
	h := c.h
	s := h.open("client-a", 600, false)
	held := h.submit(s, leaseReq("held", "work", 12, 0, "none"))
	queued := h.submit(s, leaseReq("queued", "work", 1, 0, "none"))
	c.ok("revoke", "--actor", "alice", "--reason", "incident", "--note", "stuck", queued)
	h.wantLease(queued, "revoked/operator_revoke")
	events := eventsOf(h.events(), "lease_revoked")
	if len(events) != 1 {
		t.Fatalf("%d lease_revoked events", len(events))
	}
	// a granted lease is not revoked; the daemon's code reaches the operator.
	if msg := c.fails(c.env(), "revoke", held); !strings.Contains(msg, "invalid_transition") {
		t.Errorf("revoke of a granted lease: stderr %q, want the invalid_transition code", msg)
	}
	h.wantLease(held, "granted")
	c.fails(c.env(), "revoke", "0193a5c0-0000-7000-8000-000000000001")
}

func TestCLIOperatorErrors(t *testing.T) {
	c := newCLI(t, slotsMode())
	h := c.h
	for _, args := range [][]string{
		{"pause"}, {"pause", "urgent"}, {"pause", "work", "urgent"}, {"resume"},
		{"switch"}, {"switch", "set", "cpu_capacity_tokens"}, {"switch", "set", "cpu_capacity_tokens", "0"},
		{"switch", "set", "cpu_capacity_tokens", "many"}, {"switch", "set", "mem_reserve_mib", "1"},
		{"switch", "set", "pause_work", "2"}, {"revoke"}, {"revoke", "not-a-lease"},
		{"pause", "--actor", "", "work"},
		{"pause", "--actor", "operator/name", "work"},
		{"pause", "--actor", strings.Repeat("a", 65), "work"},
	} {
		c.fails(c.env(), args...)
	}
	if n := h.dbInt("SELECT count(*) FROM switches"); n != 0 {
		t.Fatalf("%d switch rows after refused commands (a bad class refuses the whole command)", n)
	}
	empty := t.TempDir()
	gone := c.env("XDG_RUNTIME_DIR="+empty, "HOSTRES_ENDPOINT=unix://"+filepath.Join(empty, "no.sock"))
	for _, args := range [][]string{{"status"}, {"metrics", "--json"}, {"pause", "work"}} {
		c.fails(gone, args...)
	}
	// Control: the commands exist.
	c.ok("pause", "work")
	c.ok("status")
}
