package acceptance_test

// API contract tests for the slots-mode daemon: every documented error code is reachable (not_placed excepted:
// it needs a lease slice, step 4), every reply validates through contractv1 (done by harness.do and readSSE),
// and the endpoints follow the spec.

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/daemon"
)

// newUUIDv7 returns a syntactically valid UUIDv7 that no daemon handed out.
func newUUIDv7(n int) string {
	s := strconv.Itoa(100000000000 + n)
	return "0193a5c0-0000-7000-8000-" + s[len(s)-12:]
}

// TestEveryErrorCodeIsReachable: one subtest per error_code value; the set must equal the schema enum minus
// not_placed (a confirm from outside the lease slice, there is no slice in slots mode).
func TestEveryErrorCodeIsReachable(t *testing.T) {
	cases := map[string]func(t *testing.T){
		"invalid_request": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			r := h.submit(f, []byte(`{"request_id":"x","class":"work","cpu_tokens":1,"mem_mib":0,"gpu":"none","profile_key":"p"}`))
			wantErr(t, r, "invalid_request")
			if !has(r.obj, "field_errors") {
				t.Fatal("invalid_request without field_errors")
			}
			wantErr(t, h.setSwitchRaw("pause_work", 2), "invalid_request") // out of range
			wantErr(t, h.submit(f, []byte(`{"request_id":"y","class":"turbo","cpu_tokens":1,"mem_mib":0,"gpu":"none"}`)),
				"invalid_request") // unknown enum value
		},
		"unauthorized": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
			wantErr(t, h.getLease2(sess{secret: ""}, L), "unauthorized")                    // no bearer
			wantErr(t, h.getLease2(sess{secret: strings32('e')}, L), "unauthorized")        // matches no session
			wantErr(t, h.heartbeat(sess{id: f.id, secret: strings32('e')}), "unauthorized") // wrong secret
			body := map[string]any{"tenant": "client-a", "holder": "x", "tenant_token": strings32('b')}
			wantErr(t, h.do(clientSocket, "POST", "/v1/sessions", "", "session-open.schema.json", body, "session.schema.json"),
				"unauthorized") // wrong tenant token
		},
		"forbidden": func(t *testing.T) {
			h := newHarness(t)
			r := h.do(clientSocket, "POST", "/v1/admin/switches", "", "switch-set.schema.json",
				map[string]any{"key": "pause_bg", "value": 1, "actor": "cli", "reason_code": "test"}, "switch-record.schema.json")
			wantErr(t, r, "forbidden")
		},
		"unsupported_version": func(t *testing.T) {
			h := newHarness(t)
			wantErr(t, h.doHeader(clientSocket, "GET", "/v1/health", "", "", nil, "health.schema.json", "2.0"), "unsupported_version")
		},
		"unknown_session": func(t *testing.T) {
			h := newHarness(t)
			wantErr(t, h.heartbeat(sess{id: newUUIDv7(1), secret: strings32('c')}), "unknown_session")
		},
		"session_ended": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			ok2xx(t, h.closeSession(f, "success"), "close")
			r := h.heartbeat(f)
			wantErr(t, r, "session_ended")
			if r.obj["session_end_reason"] != "client_close" {
				t.Fatalf("session_ended: %v", r)
			}
		},
		"unknown_lease": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			wantErr(t, h.getLease2(f, newUUIDv7(2)), "unknown_lease")
			wantErr(t, h.lookup(f, "never"), "unknown_lease")
		},
		"not_owner": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			g := h.open("client-a", 600)
			L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
			wantErr(t, h.getLease2(g, L), "not_owner")
			wantErr(t, h.release(g, L, "success"), "not_owner")
			wantState(t, h.getLease(f, L), "granted", "")
		},
		"lease_released": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
			ok2xx(t, h.release(f, L, "success"), "release")
			r := h.confirm(L)
			wantErr(t, r, "lease_released")
			tombstone(t, r, L, "released", "client_release")
		},
		"lease_expired": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 60)
			L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
			h.clk.Advance(61 * time.Second)
			r := h.release(f, L, "success")
			wantErr(t, r, "lease_expired")
			tombstone(t, r, L, "expired", "session_expired")
		},
		"lease_cancelled": func(t *testing.T) {
			h := newHarness(t)
			g := h.open("client-b", 600)
			h.submitOK(g, leaseReq("W", "work", 12, 0, "none"))
			f := h.open("client-a", 600)
			L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
			ok2xx(t, h.closeSession(f, "abandoned"), "close")
			r := h.release(f, L, "abandoned") // ended by the session close, not by this release
			wantErr(t, r, "lease_cancelled")
			tombstone(t, r, L, "cancelled", "session_closed")
		},
		"lease_timed_out": func(t *testing.T) {
			h := newHarness(t)
			g := h.open("client-b", 600)
			h.submitOK(g, leaseReq("W", "work", 12, 0, "none"))
			f := h.open("client-a", 600)
			L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none", "wait_timeout_s", 0)), "lease_id")
			r := h.release(f, L, "abandoned")
			wantErr(t, r, "lease_timed_out")
			tombstone(t, r, L, "timed_out", "wait_timeout")
		},
		"lease_rejected": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			r := h.submit(f, leaseReq("big", "work", 13, 0, "none"))
			wantErr(t, r, "lease_rejected")
			tombstone(t, r, str(t, r.obj, "lease_id"), "rejected", "infeasible")
		},
		"lease_revoked": func(t *testing.T) {
			h := newHarness(t)
			g := h.open("client-b", 600)
			h.submitOK(g, leaseReq("W", "work", 12, 0, "none"))
			f := h.open("client-a", 600)
			L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
			ok2xx(t, h.revoke(L), "revoke")
			r := h.release(f, L, "abandoned")
			wantErr(t, r, "lease_revoked")
			tombstone(t, r, L, "revoked", "operator_revoke")
		},
		"invalid_transition": func(t *testing.T) {
			h := newHarness(t)
			g := h.open("client-b", 600)
			W := str(t, h.submitOK(g, leaseReq("W", "work", 12, 0, "none")), "lease_id")
			f := h.open("client-a", 600)
			L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
			before := h.maxEventSeq()
			r := h.confirm(L) // confirm on a queued lease (the spec's wire contract)
			wantErr(t, r, "invalid_transition")
			if r.obj["lease_id"] != L || r.obj["lease_state"] != "queued" {
				t.Fatalf("invalid_transition: %v", r)
			}
			confirmDenied(t, h.eventsSince(before), L, "queued")
			wantErr(t, h.revoke(W), "invalid_transition") // revoke of a granted lease
			wantState(t, h.getLease(g, W), "granted", "")
		},
		"idempotency_conflict": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			h.submitOK(f, leaseReq("K", "work", 1, 0, "none"))
			wantErr(t, h.submit(f, leaseReq("K", "work", 2, 0, "none")), "idempotency_conflict")
		},
		"cursor_unknown": func(t *testing.T) {
			h := newHarness(t)
			r := h.do(clientSocket, "GET", "/v1/events?since=1&instance="+newUUIDv7(3), "", "", nil, "")
			wantErr(t, r, "cursor_unknown")
		},
		"daemon_recovering": func(t *testing.T) {
			h := newStoppedHarness(t)
			h.holdPhaseA()
			r := h.do(clientSocket, "GET", "/v1/health", "", "", nil, "health.schema.json")
			wantErr(t, r, "daemon_recovering")
			if num(t, r.obj, "retry_after_s") < 1 {
				t.Fatal("daemon_recovering without retry_after_s")
			}
			h.releasePhaseA()
		},
		"internal": func(t *testing.T) {
			h := newHarness(t)
			f := h.open("client-a", 600)
			h.st.FailNextCommit(errInjected)
			wantErr(t, h.submit(f, leaseReq("L", "work", 1, 0, "none")), "internal")
			h.awaitFatal()
			h.assertNotServing()
		},
	}
	codes := schemaEnum(t, "common.schema.json", "$defs", "error_code", "enum")
	var covered []string
	for code := range cases {
		covered = append(covered, code)
	}
	covered = append(covered, "not_placed")
	slices.Sort(covered)
	if !slices.Equal(covered, codes) {
		t.Fatalf("error codes covered %v, schema enum %v", covered, codes)
	}
	for _, code := range codes {
		if fn, ok := cases[code]; ok {
			t.Run(code, fn)
		}
	}
}

func TestHealthAcceptsWireVersionOneWithContentVersionTwo(t *testing.T) {
	h := newHarness(t)
	r := h.doHeader(clientSocket, http.MethodGet, "/v1/health", "", "", nil, "health.schema.json", "1.0")
	if r.status != http.StatusOK || r.hdr.Get(contractHeader) != "1.0" {
		t.Fatalf("health with wire 1.0 returned %v with %s %q", r, contractHeader, r.hdr.Get(contractHeader))
	}
	version := obj(t, r.obj, "contract_version")
	major, minor, patch := num(t, version, "major"), num(t, version, "minor"), num(t, version, "patch")
	if major != 2 || minor != 2 || patch != 0 {
		t.Errorf("health content version = %d.%d.%d, want 2.2.0", major, minor, patch)
	}
}

func TestRoutingErrorsMatchExportedStatuses(t *testing.T) {
	h := newHarness(t)
	s := h.open("adhoc", 60)
	id := str(t, h.submitOK(s, leaseReq("routing", "work", 1, 0, "none")), "lease_id")
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodPut, "/v1/leases/" + id, http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/no-such-route", http.StatusNotFound},
	} {
		want := map[string]int{"invalid_request": tc.status}
		r := h.doWithErrorStatuses(clientSocket, tc.method, tc.path, s.secret, "", nil, "", contractValue, want)
		if r.status < 300 {
			t.Errorf("%s %s returned %v, want %d invalid_request", tc.method, tc.path, r, tc.status)
			continue
		}
		statuses := contractv1.HTTPStatuses(contractv1.ErrorCode(r.code()))
		if !slices.Contains(statuses, r.status) {
			t.Errorf("%s %s returned %d %s, exported statuses are %v", tc.method, tc.path, r.status, r.code(), statuses)
		}
	}
}

func (h *harness) getLease2(s sess, id string) reply {
	h.t.Helper()
	return h.do(clientSocket, "GET", "/v1/leases/"+id, s.secret, "", nil, "lease.schema.json")
}

func tombstone(t testing.TB, r reply, leaseID, state, endReason string) {
	t.Helper()
	if r.obj["lease_id"] != leaseID || r.obj["lease_state"] != state || r.obj["end_reason"] != endReason {
		t.Fatalf("tombstone %s, want lease_id %s, lease_state %s, end_reason %s (FR-16)", r.raw, leaseID, state, endReason)
	}
}

// holdPhaseA starts the daemon in the background with its boot id read held, waits until the client socket
// accepts connections, and leaves Start blocked before the phase A commit. releasePhaseA lets it finish.
func (h *harness) holdPhaseA() {
	h.t.Helper()
	h.gate = newGateFS(nil)
	h.phaseA = make(chan error, 1)
	if h.st == nil {
		h.openStore()
	}
	d, err := daemon.New(h.cfg, h.options())
	if err != nil {
		h.t.Fatalf("daemon.New: %v", err)
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*livenessLimit) // hang guard; outlasts the hold
		defer cancel()
		h.phaseA <- d.Start(ctx)
	}()
	h.pending = d
	eventually(h.t, livenessLimit, "the daemon listens before its phase A reads the boot id", func() bool {
		if !h.gate.blocked() {
			return false
		}
		_, err := os.Stat(h.clientSock())
		return err == nil
	})
}

func (h *harness) releasePhaseA() {
	h.t.Helper()
	h.gate.open()
	select {
	case err := <-h.phaseA:
		if err != nil {
			h.t.Fatalf("Start after phase A: %v", err)
		}
	case <-time.After(callTimeout):
		h.t.Fatal("Start did not return after the boot id was released")
	}
	h.d, h.pending = h.pending, nil
	h.gate = nil
}

// TestCallsBeforePhaseACommitAnswerRecovering: until reclaim phase A commits, every call answers
// 503 daemon_recovering with retry_after_s; afterwards every call is served.
func TestCallsBeforePhaseACommitAnswerRecovering(t *testing.T) {
	h := newStoppedHarness(t)
	h.holdPhaseA()
	if n := h.dbInt("SELECT count(*) FROM daemon_starts"); n != 0 {
		t.Fatalf("a daemon_starts row exists before phase A committed")
	}
	open := map[string]any{"tenant": "adhoc", "holder": "early"}
	wantErr(t, h.do(clientSocket, "POST", "/v1/sessions", "", "session-open.schema.json", open, "session.schema.json"), "daemon_recovering")
	wantErr(t, h.do(clientSocket, "GET", "/v1/status", "", "", nil, "status.schema.json"), "daemon_recovering")
	wantErr(t, h.do(adminSocket, "GET", "/v1/metrics", "", "", nil, "metrics.schema.json"), "daemon_recovering")
	h.releasePhaseA()
	r := h.do(clientSocket, "POST", "/v1/sessions", "", "session-open.schema.json", open, "session.schema.json")
	ok2xx(t, r, "open after phase A")
	if hl := h.health(); hl["recovering"] != false || hl["status"] != "ok" {
		t.Fatalf("slots mode after phase A: %s", dump(hl))
	}
}

// TestEveryMutationGoesThroughTheWriter (anti-cheat, behavioural): for each state-changing call, an injected
// failure of the next store commit makes the call answer 500 internal, stops the daemon crash-only (Run returns
// a fatal error, nothing is served or granted afterwards) and leaves every state table unchanged; a fresh daemon
// on the same database recovers the committed state, health is ok, and repeating the call succeeds and changes
// the database. So no handler changes state outside store.Write, and no reply reports a change that was not
// committed.
func TestEveryMutationGoesThroughTheWriter(t *testing.T) {
	h := newHarness(t)
	g := h.open("client-b", 600)
	var f sess
	var L, Q string
	steps := []struct {
		name string
		call func() reply
	}{
		{"open session", func() reply {
			return h.do(clientSocket, "POST", "/v1/sessions", "", "session-open.schema.json",
				map[string]any{"tenant": "client-a", "holder": "client-a", "ttl_s": 300, "tenant_token": tenantTokens["client-a"]}, "session.schema.json")
		}},
		{"heartbeat", func() reply { return h.heartbeat(g) }},
		{"submit (granted)", func() reply { return h.submit(f, leaseReq("L", "work", 8, 0, "none")) }},
		{"submit (queued)", func() reply { return h.submit(f, leaseReq("Q", "work", 8, 0, "none")) }},
		{"confirm", func() reply { return h.confirm(L) }},
		{"switch", func() reply { return h.setSwitch("cpu_capacity_tokens", 11) }},
		{"revoke", func() reply { return h.revoke(Q) }},
		{"release", func() reply { return h.release(f, L, "success") }},
		{"close session", func() reply { return h.closeSession(f, "success") }},
	}
	for _, s := range steps {
		h.clk.Advance(time.Second) // distinct times; nothing is due on its own
		snap := h.snapshotTables()
		beforeFail := h.maxEventSeq()
		h.st.FailNextCommit(errInjected)
		r := s.call()
		wantErr(t, r, "internal")
		h.awaitFatal()
		h.assertNotServing()
		if h.snapshotTables() != snap {
			t.Fatalf("%s: a failed commit left a change visible", s.name)
		}
		h.assertNoGrantsAfter(beforeFail)
		h.restartAfterCrash(time.Second)
		if hl := h.health(); hl["status"] != "ok" || healthCheck(t, hl, "db_writable") != "ok" {
			t.Fatalf("%s: health on fresh daemon: %s, want ok", s.name, dump(hl))
		}
		if L != "" && s.name != "close session" {
			wantState(t, h.getLease(f, L), "granted", "")
		}
		if Q != "" && s.name != "release" && s.name != "close session" {
			wantState(t, h.getLease(f, Q), "queued", "")
		}
		h.clk.Advance(time.Second) // past phase A's fresh TTL timestamp so heartbeat changes the row
		afterRestart := h.snapshotTables()
		r = s.call()
		ok2xx(t, r, s.name+" on fresh daemon")
		if h.snapshotTables() == afterRestart {
			t.Fatalf("%s: the successful call changed nothing in the database", s.name)
		}
		if h.health()["status"] != "ok" {
			t.Fatalf("%s: health not ok after a successful commit", s.name)
		}
		switch s.name {
		case "open session":
			f = sess{id: str(t, r.obj, "session_id"), secret: str(t, r.obj, "secret"), tenant: "client-a"}
		case "submit (granted)":
			L = str(t, r.obj, "lease_id")
			wantState(t, r.obj, "granted", "")
		case "submit (queued)":
			Q = str(t, r.obj, "lease_id")
			wantState(t, r.obj, "queued", "")
		}
	}
}

// TestStatusMetricsHealthInSlotsMode: GET /v1/status, /v1/metrics and /v1/health on both sockets.
func TestStatusMetricsHealthInSlotsMode(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-b", 600)
	A := str(t, h.submitOK(f, leaseReq("A", "prod", 4, 1024, "exclusive")), "lease_id")
	b := h.submitOK(f, leaseReq("B", "work", 10, 0, "none"))
	c := h.submitOK(f, leaseReq("C", "bg", 1, 0, "none"))
	B, C := str(t, b, "lease_id"), str(t, c, "lease_id")
	wantReason(t, primary(t, b), "cpu_capacity", "cpu", 2, A)
	wantReason(t, primary(t, c), "reserved_for_earlier", "cpu", 0) // B reserves cpu (safe first-fit)

	for _, sock := range []sockKind{clientSocket, adminSocket} {
		ok2xx(t, h.do(sock, "GET", "/v1/status", "", "", nil, "status.schema.json"), "status")
		ok2xx(t, h.do(sock, "GET", "/v1/metrics", "", "", nil, "metrics.schema.json"), "metrics")
		ok2xx(t, h.do(sock, "GET", "/v1/health", "", "", nil, "health.schema.json"), "health")
	}
	hl := h.health()
	if hl["status"] != "ok" || hl["mode"] != "slots" || hl["host_id"] != testHostID || hl["recovering"] != false ||
		healthCheck(t, hl, "db_writable") != "ok" {
		t.Fatalf("health: %s", dump(hl))
	}
	for _, ck := range list(t, hl, "checks") {
		if ck["result"] == "failed" {
			t.Fatalf("health check failed on a fresh slots daemon: %s", dump(hl))
		}
	}

	st := h.status()
	if st["mode"] != "slots" || st["host_id"] != testHostID || st["boot_id"] != bootID1 || st["instance_id"] != hl["instance_id"] ||
		st["recovering"] != false || st["psi"] != nil || len(list(t, st, "unleased_slices")) != 0 {
		t.Fatalf("status header: %s", dump(st))
	}
	if !timeEq(ts(t, st, "now"), h.clk.Wall()) {
		t.Fatalf("status.now %v, want the wall clock %v", st["now"], h.clk.Wall())
	}
	wantNums(t, st, []string{"capacity", "cpu"}, map[string]int64{"capacity_tokens": 12, "charged_tokens": 4, "free_tokens": 8})
	wantNums(t, st, []string{"capacity", "mem"}, map[string]int64{"total_mib": 46080, "reserve_mib": 8192,
		"budget_mib": 37888, "charged_mib": 1024, "free_mib": 36864, "available_mib": 40000})
	gpu := obj(t, st, "capacity", "gpu")
	if gpu["present"] != true || num(t, gpu, "render_minor") != 128 || gpu["holder_lease_id"] != A || gpu["lock_delay_until"] != nil {
		t.Fatalf("status gpu: %s", dump(gpu))
	}
	var ids []string
	for _, l := range list(t, st, "leases") {
		ids = append(ids, str(t, l, "lease_id"))
	}
	if !slices.Equal(ids, []string{A, B, C}) {
		t.Fatalf("status leases %v, want [A B C]: charged by seq, then queued in queue order", ids)
	}
	keys := map[string]int{}
	for _, sw := range list(t, st, "switches") {
		keys[str(t, sw, "key")]++
		if sw["source"] != "default" {
			t.Fatalf("switch %v source %v before any change", sw["key"], sw["source"])
		}
	}
	for _, k := range schemaEnum(t, "common.schema.json", "$defs", "switch_key", "enum") {
		if keys[k] != 1 {
			t.Fatalf("status.switches lists %s %d times, want once (FR-71)", k, keys[k])
		}
	}

	m := h.metrics()
	if m["mode"] != "slots" || m["instance_id"] != hl["instance_id"] || num(t, m, "last_event_seq") != h.maxEventSeq() {
		t.Fatalf("metrics header: %s", dump(m))
	}
	wantNums(t, m, []string{"classes", "prod"}, map[string]int64{"queued": 0, "charged": 1, "granted": 1, "timed_out": 0})
	wantNums(t, m, []string{"classes", "work"}, map[string]int64{"queued": 1, "charged": 0, "granted": 0, "timed_out": 0})
	wantNums(t, m, []string{"classes", "bg"}, map[string]int64{"queued": 1, "charged": 0, "granted": 0, "timed_out": 0})
	wantNums(t, m, []string{"capacity"}, map[string]int64{"cpu_capacity_tokens": 12, "cpu_charged_tokens": 4,
		"mem_budget_mib": 37888, "mem_charged_mib": 1024})
	if get(m, "capacity", "gpu_held") != true {
		t.Fatal("metrics gpu_held false")
	}

	// Raising capacity grants B and C in the same tick and shows a switch row.
	rec := h.setSwitch("cpu_capacity_tokens", 15)
	ok2xx(t, rec, "switch")
	if rec.obj["source"] != "row" || num(t, rec.obj, "value") != 15 || rec.obj["actor"] != "cli" {
		t.Fatalf("switch record: %s", rec.raw)
	}
	wantState(t, h.getLease(f, B), "granted", "")
	wantState(t, h.getLease(f, C), "granted", "")
	st = h.status()
	for _, sw := range list(t, st, "switches") {
		if sw["key"] == "cpu_capacity_tokens" && (sw["source"] != "row" || num(t, sw, "value") != 15) {
			t.Fatalf("status switch after a change: %s", dump(sw))
		}
	}
	sc := one(t, eventsOf(h.allEvents(), "switch_changed", ""), "switch_changed")
	if !jsonEqual(sc["payload"], rec.obj) {
		t.Fatalf("switch_changed payload %s != the switch record %s", dump(sc["payload"]), rec.raw)
	}
	if n := num(t, h.metrics(), "classes", "work", "granted"); n != 1 {
		t.Fatalf("metrics work.granted %d, want 1", n)
	}
}

func timeEq(a, b time.Time) bool {
	return a.Truncate(time.Millisecond).Equal(b.Truncate(time.Millisecond))
}

func wantNums(t testing.TB, v any, path []string, want map[string]int64) {
	t.Helper()
	o := obj(t, v, path...)
	for k, w := range want {
		if got := num(t, o, k); got != w {
			t.Fatalf("%s.%s = %d, want %d: %s", strings.Join(path, "."), k, got, w, dump(o))
		}
	}
}

// TestPauseSwitch: pause_<class> stops grants for that class with class_paused; holders, heartbeats and
// releases continue; resume grants in the same tick.
func TestPauseSwitch(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	H := str(t, h.submitOK(f, leaseReq("H", "work", 2, 0, "none")), "lease_id")
	rec := h.setSwitch("pause_work", 1)
	ok2xx(t, rec, "pause")
	q := h.submitOK(f, leaseReq("Q", "work", 2, 0, "none"))
	Q := str(t, q, "lease_id")
	wantReason(t, primary(t, q), "class_paused", "", 0)
	other := h.submitOK(f, leaseReq("P", "prod", 2, 0, "none"))
	wantState(t, other, "granted", "") // other classes are unaffected
	ok2xx(t, h.heartbeat(f), "heartbeat while paused")
	wantState(t, h.getLease(f, H), "granted", "")
	ok2xx(t, h.release(f, H, "success"), "release while paused")
	wantState(t, h.getLease(f, Q), "queued", "")
	wantErr(t, h.setSwitchRaw("cpu_capacity_tokens", 0), "invalid_request")
	ok2xx(t, h.setSwitch("pause_work", 0), "resume")
	wantState(t, h.getLease(f, Q), "granted", "")
	if n := h.dbInt("SELECT count(*) FROM switches"); n != 2 {
		t.Fatalf("%d switch rows, want 2 (one per change)", n)
	}
	if n := len(eventsOf(h.allEvents(), "switch_changed", "")); n != 2 {
		t.Fatalf("%d switch_changed events, want 2", n)
	}
}

// TestRevoke: revoke works only on queued (and draining) leases and never kills.
func TestRevoke(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	W := str(t, h.submitOK(f, leaseReq("W", "work", 12, 0, "none")), "lease_id")
	Q := str(t, h.submitOK(f, leaseReq("Q", "work", 2, 0, "none")), "lease_id")
	wantErr(t, h.do(clientSocket, "POST", "/v1/admin/leases/"+Q+"/revoke", "", "revoke-request.schema.json",
		map[string]any{"actor": "cli", "reason_code": "test"}, "lease.schema.json"), "forbidden")
	r := h.revoke(Q)
	ok2xx(t, r, "revoke")
	wantState(t, r.obj, "revoked", "operator_revoke")
	if has(r.obj, "usage") || has(r.obj, "granted_at") || !has(r.obj, "waited_ms") {
		t.Fatalf("revoked queued view: %s", r.raw)
	}
	wantErr(t, h.revoke(W), "invalid_transition")
	wantErr(t, h.revoke(Q), "lease_revoked")
}

// TestSessionLifecycle: open, heartbeat, TTL expiry, close.
func TestSessionLifecycle(t *testing.T) {
	h := newHarness(t)
	ad := h.do(clientSocket, "POST", "/v1/sessions", "", "session-open.schema.json",
		map[string]any{"tenant": "adhoc", "holder": "script"}, "session.schema.json")
	ok2xx(t, ad, "adhoc needs no token")
	if num(t, ad.obj, "ttl_s") != 60 || ad.obj["bind_peer"] != false || ad.obj["host_id"] != testHostID {
		t.Fatalf("defaults ttl_s 60, bind_peer false: %s", ad.raw)
	}
	if s := str(t, ad.obj, "secret"); len(s) < 32 {
		t.Fatalf("secret %q shorter than 128 bits of hex", s)
	}
	if !ts(t, ad.obj, "expires_at").Equal(ts(t, ad.obj, "opened_at").Add(60 * time.Second)) {
		t.Fatalf("expires_at ≠ opened_at + ttl: %s", ad.raw)
	}
	noTok := h.do(clientSocket, "POST", "/v1/sessions", "", "", []byte(`{"tenant":"client-a","holder":"client-a"}`), "session.schema.json")
	if noTok.code() != "unauthorized" && noTok.code() != "invalid_request" {
		t.Fatalf("client-a without a token: %v (FR-2 says unauthorized; the schema rejects it as invalid)", noTok)
	}

	f := h.open("client-a", 60)
	g := h.open("client-b", 600)
	h.submitOK(g, leaseReq("W", "work", 12, 0, "none"))
	L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
	h.clk.Advance(40 * time.Second)
	hb := h.heartbeat(f)
	ok2xx(t, hb, "heartbeat")
	if !ts(t, hb.obj, "expires_at").Equal(h.clk.Wall().Add(60 * time.Second).Truncate(time.Millisecond)) {
		t.Fatalf("heartbeat expires_at %v, want now + ttl_s", hb.obj["expires_at"])
	}
	br := list(t, hb.obj, "leases")
	if len(br) != 1 || br[0]["lease_id"] != L || br[0]["state"] != "queued" {
		t.Fatalf("heartbeat leases: %s", hb.raw)
	}
	h.clk.Advance(59 * time.Second)
	wantState(t, h.getLease(f, L), "queued", "")
	h.clk.Advance(2 * time.Second)
	lv := h.getLease(f, L)
	wantState(t, lv, "cancelled", "session_expired")
	r := h.heartbeat(f)
	wantErr(t, r, "session_ended")
	if r.obj["session_end_reason"] != "ttl_elapsed" {
		t.Fatalf("heartbeat after expiry: %v", r)
	}
	if n := h.dbInt("SELECT count(*) FROM events WHERE kind = 'session_expired' AND session_id = ?", f.id); n != 1 {
		t.Fatalf("%d session_expired events for F, want 1", n)
	}

	c1 := h.closeSession(g, "success")
	ok2xx(t, c1, "close")
	c2 := h.closeSession(g, "success")
	if c2.status != 200 || c2.obj["state"] != "closed" {
		t.Fatalf("close is idempotent (session-close.schema.json): %v", c2)
	}
}

// TestLongPollOnRev: GET /v1/leases/{id}?wait_s&since_rev returns as soon as rev exceeds since_rev, or after
// wait_s on the daemon's clock.
func TestLongPollOnRev(t *testing.T) {
	h := newHarness(t)
	g := h.open("client-b", 600)
	W := str(t, h.submitOK(g, leaseReq("W", "work", 12, 0, "none")), "lease_id")
	f := h.open("client-a", 600)
	q := h.submitOK(f, leaseReq("Q", "work", 2, 0, "none"))
	Q, rev := str(t, q, "lease_id"), num(t, q, "rev")
	path := "/v1/leases/" + Q + "?wait_s=60&since_rev=" + strconv.FormatInt(rev, 10)

	var wg sync.WaitGroup
	var got reply
	wg.Add(1)
	mark := h.clk.mark()
	go func() { defer wg.Done(); got = h.do(clientSocket, "GET", path, f.secret, "", nil, "lease.schema.json") }()
	// The poll is parked in the daemon once its wait_s timer is armed on the daemon clock (no real-time sleep).
	h.clk.awaitTimer(t, mark, "", h.clk.Boot()+60*time.Second, "the wait_s=60 long-poll is parked")
	ok2xx(t, h.release(g, W, "success"), "release W")
	wg.Wait()
	if got.status != 200 || num(t, got.obj, "rev") <= rev || got.obj["state"] != "granted" {
		t.Fatalf("long-poll after the grant: %v", got)
	}

	rev = num(t, got.obj, "rev")
	path = "/v1/leases/" + Q + "?wait_s=5&since_rev=" + strconv.FormatInt(rev, 10)
	done := make(chan reply, 1)
	mark = h.clk.mark()
	go func() { done <- h.do(clientSocket, "GET", path, f.secret, "", nil, "lease.schema.json") }()
	// Advance only once the poll has armed its wait_s timer: an Advance before that would not count towards it.
	h.clk.awaitTimer(t, mark, "", h.clk.Boot()+5*time.Second, "the wait_s=5 long-poll is parked")
	select {
	case r := <-done: // a negative window: it can only catch a poll that answers early, never fail a correct one
		t.Fatalf("long-poll returned before wait_s passed on the daemon clock: %v", r)
	case <-time.After(200 * time.Millisecond):
	}
	h.clk.Advance(5 * time.Second)
	select {
	case r := <-done:
		if r.status != 200 || num(t, r.obj, "rev") != rev {
			t.Fatalf("long-poll timeout: %v", r)
		}
	case <-time.After(livenessLimit):
		t.Fatal("long-poll did not return after wait_s on the fake clock")
	}
}

// TestRestartKeepsSessionsAndLeases: a restart without reset gives every active session a fresh TTL and changes
// no lease; a client that heartbeats with its stored id and secret keeps everything.
func TestRestartKeepsSessionsAndLeases(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 60)
	g := h.open("client-a", 60)
	L := h.submitOK(f, leaseReq("L", "work", 2, 0, "none"))
	M := h.submitOK(g, leaseReq("M", "work", 2, 0, "none"))
	inst1 := h.instance()
	h.clk.Advance(50 * time.Second)
	h.restart(5 * time.Second) // t = 55
	if h.instance() == inst1 {
		t.Fatal("a restart kept the instance_id (FR-9)")
	}
	hb := h.heartbeat(g) // G resumes with its stored pair
	ok2xx(t, hb, "resume by heartbeat")
	if l := list(t, hb.obj, "leases"); len(l) != 1 || l[0]["lease_id"] != M["lease_id"] || num(t, l[0], "rev") != num(t, M, "rev") {
		t.Fatalf("resumed session leases: %s", hb.raw)
	}
	h.clk.Advance(59 * time.Second) // t = 114: F's fresh TTL from 55 s has 1 s left
	lv := h.getLease(f, str(t, L, "lease_id"))
	if !jsonEqual(lv, L) {
		t.Fatalf("the restart changed L:\n%s\n%s", dump(L), dump(lv))
	}
	h.clk.Advance(2 * time.Second)
	wantState(t, h.getLease(f, str(t, L, "lease_id")), "expired", "session_expired")
	if s := h.dbInt("SELECT count(*) FROM daemon_starts"); s != 2 {
		t.Fatalf("%d daemon_starts rows, want 2", s)
	}
}

// TestSecondDaemonOnTheStateDirIsRefused: a second daemon on the same state directory fails Start without
// writing, and the first one keeps serving.
// INV-1
func TestSecondDaemonOnTheStateDirIsRefused(t *testing.T) {
	h := newHarness(t)
	snap := h.snapshotTables()
	cfg := h.cfg
	cfg.SocketDir = shortDir(t)
	d2, err := daemon.New(cfg, daemon.Options{Store: h.st, Clock: h.clk, ProcFS: procFS(bootID1), DevFS: devFS(true)})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	if err := d2.Start(ctx); err == nil {
		_ = d2.Stop(ctx)
		t.Fatal("a second daemon started on a locked state directory")
	}
	if h.snapshotTables() != snap {
		t.Fatal("the refused daemon wrote to the database")
	}
	ok2xx(t, h.do(clientSocket, "GET", "/v1/health", "", "", nil, "health.schema.json"), "first daemon")
}

// TestConfigRequiresMode: the mode is explicit; a config without it fails.
// INV-17
func TestConfigRequiresMode(t *testing.T) {
	cfg := daemon.DefaultConfig()
	if cfg.Mode != "" {
		t.Fatalf("DefaultConfig sets mode %q; the mode has no default (contracts/README.md)", cfg.Mode)
	}
	if cfg.MemReserveMiB != 8192 || cfg.MemLiveFloorMiB != 2048 || cfg.MemMaxPct != 150 || cfg.InteractiveMaxPerTenant != 1 ||
		cfg.GPULockDelayS != 15 || cfg.DrainAlertS != 300 || cfg.WaitAlertS != 14400 {
		t.Fatalf("DefaultConfig does not hold the contracts/README.md defaults: %+v", cfg)
	}
	cfg.StateDir, cfg.SocketDir, cfg.HostID = t.TempDir(), shortDir(t), testHostID
	if _, err := daemon.New(cfg, daemon.Options{Clock: newFakeClock(), ProcFS: procFS(bootID1), DevFS: devFS(true)}); err == nil {
		t.Fatal("daemon.New accepted a config without mode")
	}
	cfg.Mode = contractv1.ModeSlots
	cfg.WaitAlertS = 59
	if _, err := daemon.New(cfg, daemon.Options{Clock: newFakeClock(), ProcFS: procFS(bootID1), DevFS: devFS(true)}); err == nil {
		t.Fatal("daemon.New accepted wait_alert_s = 59 (range 60–604800)")
	}
}

// TestDueWorkRunsBeforeEveryCall: pinned rule 1. With a clock whose timers never fire, the next call
// after the clock passed a deadline still sees the result: a wait timeout and a session expiry are committed
// before the call is answered. This is what makes "Advance, then call" deterministic in every other test.
func TestDueWorkRunsBeforeEveryCall(t *testing.T) {
	h := newStoppedHarness(t)
	h.clk.setDeaf()
	h.start()
	g := h.open("client-b", 600)
	h.submitOK(g, leaseReq("W", "work", 12, 0, "none"))
	f := h.open("client-a", 30)
	L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none", "wait_timeout_s", 10)), "lease_id")
	h.clk.Advance(11 * time.Second)
	lv := h.getLease(f, L)
	wantState(t, lv, "timed_out", "wait_timeout")
	if w := num(t, lv, "waited_ms"); w < 10_000 || w > 11_000 {
		t.Fatalf("waited_ms = %d, want 10000–11000", w)
	}
	h.clk.Advance(20 * time.Second) // F's TTL (30 s) has passed; no timer fires
	hb := h.heartbeat(f)
	wantErr(t, hb, "session_ended")
	if hb.obj["session_end_reason"] != "ttl_elapsed" {
		t.Fatalf("heartbeat after the TTL: %v", hb)
	}
}

// TestTimeDrivenWorkRunsWithoutACall: a deadline on the boot clock is acted on by the daemon's own timer, with
// no call arriving: the open event stream receives session_expired after the clock passes the TTL.
func TestTimeDrivenWorkRunsWithoutACall(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 30)
	L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
	seq := h.maxEventSeq()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	resp := h.openEvents(ctx, seq, h.dbString("SELECT d.instance_id FROM events e JOIN daemon_starts d ON d.epoch = e.epoch WHERE e.seq = ?", seq))
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		t.Fatalf("events: HTTP %d", resp.StatusCode)
	}
	got := make(chan []string, 1)
	go func() {
		var kinds []string
		readSSE(t, resp.Body, func(ev sseEvent) bool {
			kinds = append(kinds, ev.obj["kind"].(string))
			return ev.obj["kind"] != "lease_expired" || ev.obj["lease_id"] != L
		})
		got <- kinds
	}()
	h.clk.Advance(31 * time.Second)
	select {
	case kinds := <-got:
		if !slices.Contains(kinds, "session_expired") {
			t.Fatalf("stream kinds %v: no session_expired", kinds)
		}
	case <-time.After(livenessLimit): // liveness only: the clock has already passed the TTL
		t.Fatal("no lease_expired on the live stream after the TTL passed, with no call made")
	}
}

// TestEventStreamAndCursor: since=0 streams every event in seq order; each carries the instance that wrote it;
// a cursor (instance, seq) resumes across a restart; a cursor of an unknown instance answers cursor_unknown.
// INV-21
func TestEventStreamAndCursor(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	L := str(t, h.submitOK(f, leaseReq("L", "work", 1, 0, "none")), "lease_id")
	evs := h.allEvents()
	inst1 := h.instance()
	if evs[0]["kind"] != "daemon_started" {
		t.Fatalf("first event %v, want daemon_started", evs[0]["kind"])
	}
	for _, e := range evs {
		if e["instance_id"] != inst1 || e["host_id"] != testHostID {
			t.Fatalf("event %s: instance or host wrong", dump(e))
		}
	}
	if k := kindsOf(leaseEvents(evs, L)); !slices.Contains(k, "lease_granted") {
		t.Fatalf("lease events %v: no lease_granted", k)
	}
	if k := kindsOf(eventsOf(evs, "session_opened", "")); len(k) != 1 {
		t.Fatalf("%d session_opened, want 1", len(k))
	}
	cur := num(t, evs[len(evs)-1], "seq")

	h.restart(time.Second)
	ok2xx(t, h.release(f, L, "success"), "release after restart")
	more := h.events(cur, inst1) // the cursor of the old instance resumes (its events are in this DB)
	if len(more) == 0 || more[0]["kind"] != "daemon_started" || more[0]["instance_id"] == inst1 {
		t.Fatalf("resumed stream: %v", kindsOf(more))
	}
	if num(t, more[0], "seq") <= cur {
		t.Fatal("resumed stream repeated an event")
	}
	one(t, eventsOf(more, "lease_released", L), "lease_released")
	if !slices.Equal(kindsOf(h.allEvents()), append(kindsOf(evs), kindsOf(more)...)) {
		t.Fatal("since=0 is not the concatenation of the two reads")
	}
	wantErr(t, h.do(clientSocket, "GET", "/v1/events?since="+strconv.FormatInt(cur, 10)+"&instance="+newUUIDv7(9), "", "", nil, ""), "cursor_unknown")
}

// TestSlotsGrant: the grant record of a slots-mode lease.
func TestSlotsGrant(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	for _, c := range []struct {
		cpu, mem int
		gpu      string
		threads  string
	}{{3, 2048, "exclusive", "3"}, {0, 512, "none", "1"}} {
		lv := h.submitOK(f, leaseReq("g"+c.threads, "prod", c.cpu, c.mem, c.gpu))
		wantState(t, lv, "granted", "")
		gr := obj(t, lv, "grant")
		if gr["mode"] != "slots" || gr["slice"] != nil || gr["cpu_weight"] != nil || gr["mem_high_mib"] != nil || gr["mem_max_mib"] != nil {
			t.Fatalf("slots grant: %s", dump(gr))
		}
		if strconv.FormatInt(num(t, gr, "threads"), 10) != c.threads {
			t.Fatalf("threads %v, want %s", gr["threads"], c.threads)
		}
		env := obj(t, gr, "env")
		want := map[string]string{"HOSTRES_LEASE": str(t, lv, "lease_id"), "HOSTRES_CPU": strconv.Itoa(c.cpu),
			"HOSTRES_MEM_MIB": strconv.Itoa(c.mem), "HOSTRES_GPU": c.gpu, "HOSTRES_ENDPOINT": h.endpoint(),
			"OMP_NUM_THREADS": c.threads, "OPENBLAS_NUM_THREADS": c.threads, "MKL_NUM_THREADS": c.threads,
			"NUMEXPR_MAX_THREADS": c.threads}
		if len(env) != len(want) {
			t.Fatalf("env %s, want exactly %v (no HOSTRES_SLICE in slots mode)", dump(env), want)
		}
		for k, v := range want {
			if env[k] != v {
				t.Fatalf("env %s = %v, want %s", k, env[k], v)
			}
		}
		if num(t, lv, "waited_ms") != 0 || len(waitMs(t, lv, "wait_ms_by_reason")) != 0 || lv["host_id"] != testHostID ||
			lv["session_holder"] != "acc-client-a" || lv["tenant"] != "client-a" {
			t.Fatalf("view: %s", dump(lv))
		}
	}
}

// TestReplayIsCanonicalAfterDefaults: a replay matches on the request after defaults, in any key order; another
// body is idempotency_conflict; the same key in another session is a new lease.
// INV-18
func TestReplayIsCanonicalAfterDefaults(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	first := h.submit(f, []byte(`{"request_id":"K","class":"work","cpu_tokens":2,"mem_mib":0,"gpu":"none"}`))
	if first.status != 201 {
		t.Fatalf("first: %v", first)
	}
	again := h.submit(f, []byte(`{"gpu":"none","wait_timeout_s":null,"mem_mib":0,"cpu_tokens":2,"class":"work","request_id":"K"}`))
	if again.status != 200 || !jsonEqual(again.obj, first.obj) {
		t.Fatalf("replay with the default spelled out and keys reordered: %v", again)
	}
	wantErr(t, h.submit(f, []byte(`{"request_id":"K","class":"work","cpu_tokens":2,"mem_mib":0,"gpu":"none","holder_label":"x"}`)),
		"idempotency_conflict")
	g := h.open("client-a", 600)
	other := h.submit(g, []byte(`{"request_id":"K","class":"work","cpu_tokens":2,"mem_mib":0,"gpu":"none"}`))
	if other.status != 201 || other.obj["lease_id"] == first.obj["lease_id"] {
		t.Fatalf("same key in another session: %v", other)
	}
}

// TestEnqueueRules: requests that can never fit, or that use a class the tenant may not, are stored rejected and
// answered lease_rejected, also on replay. Only tenant adhoc may not use interactive; every tenant with
// a token may.
func TestEnqueueRules(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	v := h.open("client-c", 600)
	ad := h.open("adhoc", 600)
	for _, c := range []struct {
		s      sess
		req    map[string]any
		reason string
	}{
		{f, leaseReq("cpu", "work", 13, 0, "none"), "infeasible"},
		{f, leaseReq("mem", "work", 1, 37889, "none"), "infeasible"},
		{ad, leaseReq("cls", "interactive", 1, 0, "none"), "class_not_allowed"},
	} {
		r := h.submit(c.s, c.req)
		wantErr(t, r, "lease_rejected")
		tombstone(t, r, str(t, r.obj, "lease_id"), "rejected", c.reason)
		r2 := h.submit(c.s, c.req)
		wantErr(t, r2, "lease_rejected")
		if r2.obj["lease_id"] != r.obj["lease_id"] {
			t.Fatal("a rejected replay got another lease id")
		}
		lv := h.getLease(c.s, str(t, r.obj, "lease_id"))
		wantState(t, lv, "rejected", c.reason)
	}
	ok := h.submitOK(v, leaseReq("vi", "interactive", 6, 6144, "exclusive"))
	wantState(t, ok, "granted", "")
	fi := h.submitOK(f, leaseReq("fi", "interactive", 1, 0, "none")) // client-a may ask for interactive now
	if fi["state"] == "rejected" {
		t.Fatalf("interactive from client-a was rejected: %s", dump(fi))
	}

	nog := newStoppedHarness(t)
	nog.gpu = false
	nog.start()
	s := nog.open("client-a", 600)
	r := nog.submit(s, leaseReq("gpu", "work", 1, 0, "exclusive"))
	wantErr(t, r, "lease_rejected")
	tombstone(t, r, str(t, r.obj, "lease_id"), "rejected", "infeasible")
	if gp := obj(t, nog.status(), "capacity", "gpu"); gp["present"] != false || gp["render_minor"] != nil {
		t.Fatalf("status gpu without a device: %s", dump(gp))
	}
}
