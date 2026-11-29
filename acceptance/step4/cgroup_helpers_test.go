package acceptance_test

// Step-4 helpers on top of the harness: waiting without real-time pumps (lease long-poll on rev, the SSE stream,
// the fake host's ledger), hostres exec through the cli package with a recording Exec seam, and placing a payload
// in a lease slice.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/cli"
)

func ctxT(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), livenessLimit)
	t.Cleanup(cancel)
	return ctx
}

// leaseHex is the lease UUID as 32 hex digits (docs/ARCHITECTURE.md §1).
func leaseHex(id string) string { return strings.ReplaceAll(id, "-", "") }

// leaseSlice is the slice name docs/ARCHITECTURE.md §1 derives: res-<class>-L<hex>.slice.
func leaseSlice(class, id string) string { return "res-" + class + "-L" + leaseHex(id) + ".slice" }

// sliceCgroup is the slice's path in the cgroup namespace, as /proc/<pid>/cgroup shows it.
func sliceCgroup(slice string) string { return cgRoot + "/" + slicePath(slice) }

// placeIn starts unit with Slice= the lease slice of view (a client's StartTransientUnit through the user
// manager, not through hostres) and puts the test process, the caller of the next confirm, inside that unit.
func (h *harness) placeIn(view map[string]any, unit string) string {
	h.t.Helper()
	slice := str(h.t, view, "grant", "slice")
	h.host.placeUnit(slice, unit)
	h.host.setCaller(sliceCgroup(slice) + "/" + unit)
	return slice
}

// ---- waiting on the daemon without moving the clock ----

// awaitLease reads the lease until cond holds, parking on the long-poll (since_rev, wait_s=60 on the daemon's
// boot clock, which does not move meanwhile). A lease that never gets there fails at callTimeout.
func (h *harness) awaitLease(s sess, id, what string, cond func(map[string]any) bool) map[string]any {
	h.t.Helper()
	v := h.getLease(s, id)
	for !cond(v) {
		if terminalStates[str(h.t, v, "state")] {
			h.t.Fatalf("lease %s is terminal (%s) and will never be %s: %s", id, v["state"], what, dump(v))
		}
		r := h.do(clientSocket, "GET", "/v1/leases/"+id+"?since_rev="+strconv.FormatInt(num(h.t, v, "rev"), 10)+"&wait_s=60",
			s.secret, "", nil, "lease.schema.json")
		if r.status != http.StatusOK {
			h.t.Fatalf("long-poll lease %s: %v", id, r)
		}
		v = r.obj
	}
	return v
}

var terminalStates = map[string]bool{"released": true, "expired": true, "cancelled": true, "timed_out": true,
	"rejected": true, "revoked": true}

func (h *harness) awaitState(s sess, id, state string) map[string]any {
	h.t.Helper()
	return h.awaitLease(s, id, state, func(v map[string]any) bool { return v["state"] == state })
}

// awaitReason waits until the queued lease's primary wait reason is reason.
func (h *harness) awaitReason(s sess, id, reason string) map[string]any {
	h.t.Helper()
	return h.awaitLease(s, id, "queued with "+reason, func(v map[string]any) bool {
		if v["state"] != "queued" {
			return false
		}
		rs, _ := get(v, "wait", "reasons").([]any)
		if len(rs) == 0 {
			return false
		}
		r, _ := rs[0].(map[string]any)
		return r["reason"] == reason
	})
}

// waitEvent reads the event stream from since until an event satisfies match, and returns it. The stream
// delivers events as they commit, so this waits on the daemon, not on time.
func (h *harness) waitEvent(since int64, what string, match func(map[string]any) bool) map[string]any {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), livenessLimit)
	defer cancel()
	resp := h.openEvents(ctx, since, h.instanceOfSeq(since))
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		h.t.Fatalf("GET /v1/events?since=%d: HTTP %d %s", since, resp.StatusCode, raw)
	}
	var found map[string]any
	readSSE(h.t, resp.Body, func(ev sseEvent) bool {
		if match(ev.obj) {
			found = ev.obj
			return false
		}
		return true
	})
	if found == nil {
		h.t.Fatalf("no event %s after seq %d within %v", what, since, livenessLimit)
	}
	return found
}

func (h *harness) instanceOfSeq(seq int64) string {
	if seq == 0 {
		return ""
	}
	return h.dbString("SELECT d.instance_id FROM events e JOIN daemon_starts d ON d.epoch = e.epoch WHERE e.seq = ?", seq)
}

// awaitPhaseB waits for the reclaim_done of the running daemon (docs/ARCHITECTURE.md §7: phase B committed).
func (h *harness) awaitPhaseB() map[string]any {
	h.t.Helper()
	inst := h.instance()
	return h.waitEvent(0, "reclaim_done of this start", func(e map[string]any) bool {
		return e["kind"] == "reclaim_done" && e["instance_id"] == inst
	})
}

// epoch is the current daemon start (daemon_starts.epoch of the running daemon).
func (h *harness) epoch() int64 {
	h.t.Helper()
	return h.dbInt("SELECT epoch FROM daemon_starts WHERE instance_id = ?", h.instance())
}

// verifiedInThisStart reads leases.verified_epoch (docs/SPEC.md FR-20; DDL) against the current epoch.
func (h *harness) verifiedInThisStart(id string) bool {
	h.t.Helper()
	return h.dbInt("SELECT coalesce(verified_epoch, 0) FROM leases WHERE id = ?", id) == h.epoch()
}

// awaitVerified waits until the slice of lease id is verified in this start. verified_epoch is monotone while
// nothing removes the slice, and no clock moves while this waits, so the poll cannot change an outcome; it only
// waits for the commit after the fake's last inspection (README "Deterministic time").
func (h *harness) awaitVerified(id string) {
	h.t.Helper()
	ep := h.epoch()
	eventually(h.t, livenessLimit, "lease "+id+" verified in epoch "+strconv.FormatInt(ep, 10), func() bool {
		return h.dbInt("SELECT coalesce(verified_epoch, 0) FROM leases WHERE id = ?", id) == ep
	})
}

// submitAsync submits from a goroutine: in cgroup mode a submit that its own pass picks answers after the
// preparation (README pinned rule 3), and a test may have to move the clock or a gate first.
func (h *harness) submitAsync(s sess, req any) <-chan reply {
	ch := make(chan reply, 1)
	go func() {
		ch <- h.submitNoFatal(s, req)
	}()
	return ch
}

// submitNoFatal is submit for a goroutine: transport errors become a reply with status 0.
func (h *harness) submitNoFatal(s sess, req any) reply {
	payload, err := jsonMarshal(req)
	if err != nil {
		return reply{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), livenessLimit)
	defer cancel()
	hr, err := http.NewRequestWithContext(ctx, "POST", "http://hostres/v1/leases", strings.NewReader(string(payload)))
	if err != nil {
		return reply{}
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set(contractHeader, contractValue)
	hr.Header.Set("Authorization", "Bearer "+s.secret)
	resp, err := h.cli.Do(hr)
	if err != nil {
		return reply{}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, raw: raw}
}

func recv(t testing.TB, ch <-chan reply, what string) reply {
	t.Helper()
	select {
	case r := <-ch:
		if r.status == 0 {
			t.Fatalf("%s: transport error", what)
		}
		if len(r.raw) > 0 {
			r.obj = decodeObj(t, r.raw)
		}
		return r
	case <-time.After(livenessLimit):
		t.Fatalf("%s: no reply within %v", what, livenessLimit)
	}
	return reply{}
}

// recvCrash waits for an async submit whose writer commit failed under crash-only (D-093): the daemon stops
// serving and exits fatally, so the caller sees either HTTP 500 internal or a transport error, never 2xx.
func recvCrash(t testing.TB, ch <-chan reply, what string) {
	t.Helper()
	select {
	case r := <-ch:
		if r.status == 0 {
			return
		}
		if len(r.raw) > 0 {
			r.obj = decodeObj(t, r.raw)
		}
		if r.status != http.StatusInternalServerError || r.code() != "internal" {
			t.Fatalf("%s after failed commit: %v, want 500 internal or transport error (D-093)", what, r)
		}
	case <-time.After(livenessLimit):
		t.Fatalf("%s: no reply or connection close within %v", what, livenessLimit)
	}
}

// leaseIDOf finds a lease by its session and request id without creating one (the lookup by request).
func (h *harness) leaseIDOf(s sess, requestID string) string {
	h.t.Helper()
	var r reply
	eventually(h.t, livenessLimit, "lease "+requestID+" enqueued", func() bool {
		r = h.lookup(s, requestID)
		return r.status == http.StatusOK
	})
	return str(h.t, r.obj, "lease_id")
}

// ---- hostres exec ----

type execCall struct{ argv, env []string }

// execRecorder is the fake Exec seam (docs/ARCHITECTURE.md §9): it records the exec and returns nil, as if the payload
// had replaced the process; no real exec happens in these tests.
type execRecorder struct {
	mu    sync.Mutex
	calls []execCall
}

func (r *execRecorder) exec(argv, env []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, execCall{argv: slices.Clone(argv), env: slices.Clone(env)})
	return nil
}

func (r *execRecorder) n() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *execRecorder) only(t testing.TB) execCall {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.calls) != 1 {
		t.Fatalf("Exec seam called %d times, want exactly once", len(r.calls))
	}
	return r.calls[0]
}

// grantEnv renders the grant's env block as KEY=VALUE (sorted), plus PATH; endpoint, if set, replaces
// HOSTRES_ENDPOINT (a proxy in front of the daemon).
func grantEnv(t testing.TB, view map[string]any, endpoint string) []string {
	t.Helper()
	env := obj(t, view, "grant", "env")
	out := []string{"PATH=" + os.Getenv("PATH")}
	for k, v := range env {
		s, _ := v.(string)
		if k == "HOSTRES_ENDPOINT" && endpoint != "" {
			s = endpoint
		}
		out = append(out, k+"="+s)
	}
	sort.Strings(out)
	return out
}

// execOpts builds hostres exec's options: argv `-- cmd...`, the given env, the client view of the fake clock.
func (h *harness) execOpts(env []string, rec *execRecorder, cmd ...string) cli.ExecOptions {
	return cli.ExecOptions{Args: append([]string{"--"}, cmd...), Env: env, Clock: h.clk.as(clientOwner),
		Exec: rec.exec, Stderr: io.Discard}
}

// runExec runs hostres exec to completion without moving the clock (a confirm answered at once).
func (h *harness) runExec(env []string, cmd ...string) (int, *execRecorder) {
	h.t.Helper()
	rec := &execRecorder{}
	done := make(chan int, 1)
	ctx, opts := ctxT(h.t), h.execOpts(env, rec, cmd...)
	go func() { done <- cli.Exec(ctx, opts) }()
	select {
	case code := <-done:
		return code, rec
	case <-time.After(livenessLimit):
		h.t.Fatalf("hostres exec did not return within %v without the clock moving", livenessLimit)
	}
	return 0, nil
}

// drivenExec runs hostres exec through a proxy under the driver: its 503 retries run on the client view of the
// fake clock, which the driver moves only at quiescent points (README "Deterministic time").
func (h *harness) drivenExec(view map[string]any, cmd ...string) (*driver, *faultProxy, *execRecorder, *int) {
	h.t.Helper()
	p := newProxy(h.t, h)
	rec := &execRecorder{}
	code := new(int)
	d := newDriver(h.t, h.clk, true)
	ctx, opts := ctxT(h.t), h.execOpts(grantEnv(h.t, view, p.endpoint()), rec, cmd...)
	d.start(func() error {
		*code = cli.Exec(ctx, opts)
		return nil
	})
	return d, p, rec, code
}

// ---- assertions ----

func wantReason(t testing.TB, r map[string]any, reason, resource string, shortBy int64, blockedBy ...string) {
	t.Helper()
	if str(t, r, "reason") != reason {
		t.Fatalf("reason %v, want %s: %s", r["reason"], reason, dump(r))
	}
	if resource == "" {
		if r["resource"] != nil || r["short_by"] != nil {
			t.Fatalf("%s: resource and short_by must be null: %s", reason, dump(r))
		}
	} else {
		if str(t, r, "resource") != resource {
			t.Fatalf("%s: resource %v, want %s", reason, r["resource"], resource)
		}
		if shortBy > 0 && num(t, r, "short_by") != shortBy {
			t.Fatalf("%s: short_by %v, want %d", reason, r["short_by"], shortBy)
		}
	}
	if blockedBy != nil && !slices.Equal(strList(t, r, "blocked_by"), blockedBy) {
		t.Fatalf("%s: blocked_by %v, want %v", reason, r["blocked_by"], blockedBy)
	}
}

// confirmDenied: exactly one lease_confirm_denied for the lease after since, with cause, state and the caller's pid.
func confirmDenied(t testing.TB, evs []map[string]any, leaseID, cause, state string) {
	t.Helper()
	ev := one(t, eventsOf(evs, "lease_confirm_denied", leaseID), "lease_confirm_denied")
	p := obj(t, ev, "payload")
	if p["cause"] != cause || p["lease_state"] != state || num(t, p, "peer_pid") != int64(selfPID) {
		t.Fatalf("lease_confirm_denied payload %s, want {cause: %s, lease_state: %s, peer_pid: %d}", dump(p), cause, state, selfPID)
	}
}

// measuredUsage checks a receipt read from the slice (docs/ARCHITECTURE.md §7) against what the fake slice reported.
func measuredUsage(t testing.TB, got any, want usage) int64 {
	t.Helper()
	u, ok := got.(map[string]any)
	if !ok || u["measured"] != true {
		t.Fatalf("usage %s, want measured=true (read from the slice before it is stopped)", dump(got))
	}
	for k, w := range map[string]int64{"cpu_usec": want.cpuUsec, "mem_peak_bytes": want.peak, "mem_high_events": want.high,
		"mem_max_events": want.max, "mem_oom_kills": want.oomKill, "cpu_pressure_some_usec": want.cpuPSI,
		"mem_pressure_some_usec": want.memPSI} {
		if num(t, u, k) != w {
			t.Fatalf("usage.%s = %v, want %d from the slice's cgroup files: %s", k, u[k], w, dump(u))
		}
	}
	return num(t, u, "wall_ms")
}

// chargedTokens is status.capacity.cpu.charged_tokens.
func (h *harness) chargedTokens() int64 {
	h.t.Helper()
	return num(h.t, h.status(), "capacity", "cpu", "charged_tokens")
}

// transitionKinds are the lease transition events (lease_wait_changed and alerts excluded).
var transitionKinds = map[string]bool{"lease_queued": true, "lease_rejected": true, "lease_granted": true,
	"lease_released": true, "lease_cancelled": true, "lease_timed_out": true, "lease_expired": true,
	"lease_draining": true, "lease_revoked": true}

func transitions(evs []map[string]any) []map[string]any {
	var out []map[string]any
	for _, e := range evs {
		if transitionKinds[str2(e["kind"])] {
			out = append(out, e)
		}
	}
	return out
}

func str2(v any) string { s, _ := v.(string); return s }

// replies503 lists the paths of every 503 the harness and the given proxies received.
func (h *harness) replies503(ps ...*faultProxy) []string {
	var out []string
	h.repMu.Lock()
	for _, r := range h.replies {
		if r.status == http.StatusServiceUnavailable {
			out = append(out, r.method+" "+r.path)
		}
	}
	h.repMu.Unlock()
	for _, p := range ps {
		p.mu.Lock()
		for _, r := range p.log {
			if r.status == http.StatusServiceUnavailable {
				out = append(out, r.method+" "+r.path)
			}
		}
		p.mu.Unlock()
	}
	return out
}

func jsonMarshal(v any) ([]byte, error) {
	if b, ok := v.([]byte); ok {
		return b, nil
	}
	return json.Marshal(v)
}
