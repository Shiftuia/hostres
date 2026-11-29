package acceptance_test

// S-1, S-1b (no nested acquisition can wait) and S-2a–d (post-placement fencing) in cgroup mode, on the fakes.

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/cli"
	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/contractv1"
)

// acquire submits and waits for the grant (the preparation runs on the fake Systemd, which answers at once).
func (h *harness) acquire(s sess, req map[string]any) map[string]any {
	h.t.Helper()
	v := h.submitOK(s, req)
	return h.awaitState(s, str(h.t, v, "lease_id"), "granted")
}

// execVia runs hostres exec with the grant env of view through a proxy (so the test sees the confirm's reply),
// without moving the clock.
func (h *harness) execVia(view map[string]any, cmd ...string) (int, *execRecorder, *faultProxy) {
	h.t.Helper()
	p := newProxy(h.t, h)
	code, rec := h.runExec(grantEnv(h.t, view, p.endpoint()), cmd...)
	return code, rec, p
}

func onlyConfirm(t testing.TB, p *faultProxy, id string) proxied {
	t.Helper()
	rs := p.requests("POST", "/v1/leases/"+id+"/confirm")
	if len(rs) != 1 {
		t.Fatalf("hostres exec sent %d confirms for %s, want 1", len(rs), id)
	}
	return rs[0]
}

// TestS1NoNestedAcquisitionCanWait: S-1 and S-1b. Step 3 runs through the Go client's Inherited().Covers, as
// S-16 row 4 says (hostres run is step 5): a request above the inherited lease is refused before any daemon
// call, and one within it runs in place. Spec: docs/SPEC.md FR-19/FR-47, FR-50–FR-52, docs/ARCHITECTURE.md §5; FR-19, FR-32, FR-47.
func TestS1NoNestedAcquisitionCanWait(t *testing.T) {
	t.Run("S-1 8/6/12", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		v := h.open("variants", 600)
		w := h.acquire(f, leaseReq("W", "work", 8, 0, "none")) // step 1
		W := str(t, w, "lease_id")
		slice := h.placeIn(w, "faro-W.service")
		if code, rec := h.runExec(grantEnv(t, w, ""), "step"); code != 0 || rec.n() != 1 {
			t.Fatalf("W's payload: hostres exec exit %d, %d execs; want 0 and one exec", code, rec.n())
		}
		if free := num(t, h.status(), "capacity", "cpu", "free_tokens"); free != 4 {
			t.Fatalf("free_cpu %d, want 4", free)
		}

		i := h.submitOK(v, leaseReq("I", "interactive", 6, 6144, "exclusive")) // step 2
		I := str(t, i, "lease_id")
		wantState(t, i, "queued", "")
		wantReason(t, primary(t, i), "cpu_capacity", "cpu", 2, W)

		p := newProxy(t, h) // step 3: W's payload asks for the GPU with W's env
		for _, kv := range grantEnv(t, w, p.endpoint()) {
			k, val, _ := strings.Cut(kv, "=")
			t.Setenv(k, val)
		}
		leases := h.dbInt("SELECT count(*) FROM leases")
		inh, ok := client.Inherited()
		if !ok || inh.LeaseID.String() != W || inh.CPU != 8 || inh.MemMiB != 0 || inh.GPU != contractv1.GPUNone || inh.Slice != slice {
			t.Fatalf("Inherited() = %+v, %v; want W's lease (8 tokens, 0 MiB, gpu none, slice %s)", inh, ok, slice)
		}
		gpuStep := contractv1.LeaseRequest{RequestID: "gpu-step", Class: contractv1.ClassWork, CPUTokens: 1, GPU: contractv1.GPUExclusive}
		if inh.Covers(gpuStep) {
			t.Fatal("W (gpu=none) covers a gpu=exclusive request: the nested request must fail at once (exit 65)")
		}
		inPlace := contractv1.LeaseRequest{RequestID: "cpu-step", Class: contractv1.ClassWork, CPUTokens: 8, GPU: contractv1.GPUNone}
		if !inh.Covers(inPlace) {
			t.Fatal("W does not cover a request within it: it must run in place (B16)")
		}
		p.mu.Lock()
		sent := len(p.log)
		p.mu.Unlock()
		if sent != 0 || h.dbInt("SELECT count(*) FROM leases") != leases {
			t.Fatalf("the nested check sent %d requests to HOSTRES_ENDPOINT and changed the lease count: want 0 and none", sent)
		}

		wantState(t, h.getLease(f, W), "granted", "") // step 4
		wantState(t, h.getLease(v, I), "queued", "")
		if hid := get(h.status(), "capacity", "gpu", "holder_lease_id"); hid != nil {
			t.Fatalf("gpu holder %v, want null: no request waits on a holder that itself waits", hid)
		}

		before := h.maxEventSeq() // step 5: W fails, faro releases it; its slice is empty
		h.host.unitExits(slice, "faro-W.service")
		r := h.release(f, W, "failure")
		ok2xx(t, r, "release W")
		if str(t, r.obj, "state") != "released" {
			t.Fatalf("release of W with an empty slice: %v, want released", r)
		}
		iv := h.awaitState(v, I, "granted") // step 6
		if str(t, iv, "grant", "env", "HOSTRES_GPU") != "exclusive" || get(h.status(), "capacity", "gpu", "holder_lease_id") != I {
			t.Fatalf("I granted without the GPU: %s", dump(iv))
		}
		tr := transitions(h.eventsSince(before))
		if len(tr) < 2 || tr[0]["kind"] != "lease_released" || tr[0]["lease_id"] != W || tr[1]["kind"] != "lease_granted" || tr[1]["lease_id"] != I {
			t.Fatalf("lease transitions after W's release %v: want W released, then I granted next", kindsOf(tr))
		}
	})

	t.Run("S-1b declared up front", func(t *testing.T) {
		h := newHarness(t)
		f := h.open("faro", 600)
		v := h.open("variants", 600)
		w := h.acquire(f, leaseReq("W", "work", 8, 0, "exclusive", "max_hold_s", 600))
		W := str(t, w, "lease_id")
		i := h.submitOK(v, leaseReq("I", "interactive", 6, 6144, "exclusive"))
		I := str(t, i, "lease_id")
		eta := ts(t, w, "granted_at").Add(600 * time.Second)
		got := map[string]bool{}
		for _, r := range list(t, i, "wait", "reasons") {
			got[str(t, r, "reason")] = true
			if !slices.Equal(strList(t, r, "blocked_by"), []string{W}) {
				t.Fatalf("%v blocked_by %v, want [W]", r["reason"], r["blocked_by"])
			}
			if d := ts(t, r, "eta_at").Sub(eta); d < -time.Second || d > time.Second {
				t.Fatalf("%v eta_at %v, want W's granted_at + max_hold_s = %v", r["reason"], r["eta_at"], eta)
			}
		}
		if !got["cpu_capacity"] || !got["gpu_held"] {
			t.Fatalf("I's reasons %v, want cpu_capacity and gpu_held", reasonNames(t, i))
		}

		p := newProxy(t, h)
		for _, kv := range grantEnv(t, w, p.endpoint()) {
			k, val, _ := strings.Cut(kv, "=")
			t.Setenv(k, val)
		}
		inh, ok := client.Inherited()
		gpuStep := contractv1.LeaseRequest{RequestID: "gpu-step", Class: contractv1.ClassWork, CPUTokens: 8, GPU: contractv1.GPUExclusive}
		if !ok || inh.GPU != contractv1.GPUExclusive || !inh.Covers(gpuStep) {
			t.Fatalf("Inherited() = %+v, %v: W declared the GPU, so gpu_lock_run runs cmd in place", inh, ok)
		}
		p.mu.Lock()
		sent := len(p.log)
		p.mu.Unlock()
		if sent != 0 {
			t.Fatalf("running in place sent %d daemon requests, want 0", sent)
		}

		before := h.maxEventSeq()
		ok2xx(t, h.release(f, W, "success"), "release W")
		h.awaitState(v, I, "granted")
		tr := transitions(h.eventsSince(before))
		if len(tr) < 2 || tr[0]["lease_id"] != W || tr[1]["kind"] != "lease_granted" || tr[1]["lease_id"] != I {
			t.Fatalf("lease transitions after W's release %v: want W released, then I granted", kindsOf(tr))
		}
	})
}

// s2Setup: session F (faro, ttl 300) holds L (work, 2 tokens), granted, its slice active and empty; session G
// has M queued (work, 11 tokens) behind L.
func s2Setup(t *testing.T) (h *harness, f, g sess, l map[string]any, L, M, slice string) {
	h = newHarness(t)
	f = h.open("faro", 300)
	g = h.open("video-studio", 600)
	l = h.acquire(f, leaseReq("run-L", "work", 2, 0, "none"))
	L = str(t, l, "lease_id")
	slice = str(t, l, "grant", "slice")
	if slice != leaseSlice("work", L) {
		t.Fatalf("grant.slice %q, want %q (ADR-0001 §4)", slice, leaseSlice("work", L))
	}
	if _, ok := h.host.unitProps(slice); !ok {
		t.Fatalf("L's slice %s is not active on the fake user manager", slice)
	}
	m := h.submitOK(g, leaseReq("render-M", "work", 11, 0, "none"))
	M = str(t, m, "lease_id")
	wantReason(t, primary(t, m), "cpu_capacity", "cpu", 1, L)
	return h, f, g, l, L, M, slice
}

// TestS2PostPlacementFencing: S-2a–d with hostres exec on the fake Exec seam. Spec: docs/SPEC.md (Leases), S-2,
// §13; docs/ARCHITECTURE.md §3 (exit 77); FR-17, FR-20, FR-21, FR-25.
func TestS2PostPlacementFencing(t *testing.T) {
	t.Run("S-2a expiry before confirm", func(t *testing.T) {
		h, f, g, l, L, M, slice := s2Setup(t)
		u := usage{cpuUsec: 11, peak: 4096, cpuPSI: 3, memPSI: 4}
		h.host.setUsage(slice, u)
		mark, before := h.host.mark(), h.maxEventSeq()
		h.clk.Advance(301 * time.Second) // step 2: F never heartbeats
		lv := h.getLease(f, L)
		wantState(t, lv, "expired", "session_expired")
		if has(lv, "confirmed_at") {
			t.Fatal("L has confirmed_at although nothing confirmed")
		}
		measuredUsage(t, lv["usage"], u)
		h.host.awaitStopped(t, mark, slice)
		h.awaitState(g, M, "granted")
		tr := transitions(h.eventsSince(before))
		if len(tr) < 2 || tr[0]["kind"] != "lease_expired" || tr[0]["lease_id"] != L || tr[1]["kind"] != "lease_granted" || tr[1]["lease_id"] != M {
			t.Fatalf("transitions %v: want L expired, then M granted in the same tick", kindsOf(tr))
		}

		before = h.maxEventSeq() // step 3: faro starts its unit; systemd re-creates the slice with defaults
		h.placeIn(l, "faro-run.service")
		code, rec, p := h.execVia(l, "cli") // step 4
		r := onlyConfirm(t, p, L)
		if r.status != http.StatusGone || decodeObj(t, r.body)["code"] != "lease_expired" {
			t.Fatalf("confirm after expiry: HTTP %d %s, want 410 lease_expired", r.status, r.body)
		}
		confirmDenied(t, h.eventsSince(before), L, "not_granted", "expired")
		if code != 77 || rec.n() != 0 { // step 5
			t.Fatalf("hostres exec: exit %d, %d execs; want 77 and no exec of cli", code, rec.n())
		}
		if c := h.chargedTokens(); c != 11 {
			t.Fatalf("charged tokens %d, want 11 (M only)", c)
		}
		if has(h.getLease(f, L), "confirmed_at") {
			t.Fatal("the denied confirm set confirmed_at")
		}
	})

	t.Run("S-2b confirm before expiry", func(t *testing.T) {
		h, f, g, l, L, M, slice := s2Setup(t)
		rev0 := num(t, l, "rev")
		h.placeIn(l, "faro-run.service") // step 1
		code, rec, p := h.execVia(l, "cli", "--step", "7")
		if r := onlyConfirm(t, p, L); r.status != http.StatusOK || code != 0 {
			t.Fatalf("confirm while granted: HTTP %d, exit %d; want 200 and 0", r.status, code)
		}
		ex := rec.only(t)
		if !slices.Equal(ex.argv, []string{"cli", "--step", "7"}) || !slices.Contains(ex.env, "HOSTRES_LEASE="+L) {
			t.Fatalf("exec %v with env %v: want argv [cli --step 7] and the grant env", ex.argv, ex.env)
		}
		lv := h.getLease(f, L)
		if !has(lv, "confirmed_at") || num(t, lv, "rev") != rev0+1 {
			t.Fatalf("after the confirm: rev %v (want %d), confirmed_at %v", lv["rev"], rev0+1, lv["confirmed_at"])
		}

		h.clk.Advance(301 * time.Second) // step 2: populated=1
		lv = h.getLease(f, L)
		wantState(t, lv, "draining", "session_expired")
		if c := h.chargedTokens(); c != 2 {
			t.Fatalf("charged %d tokens while L drains, want its 2", c)
		}
		mv := h.getLease(g, M)
		wantState(t, mv, "queued", "")
		wantReason(t, primary(t, mv), "cpu_capacity", "cpu", 0, L)

		u := usage{cpuUsec: 7_000_000, peak: 3 << 30, high: 2, max: 1, oomKill: 0, cpuPSI: 1500, memPSI: 250}
		h.host.setUsage(slice, u)
		mark, before := h.host.mark(), h.maxEventSeq()
		h.host.unitExits(slice, "faro-run.service") // step 3
		lv = h.awaitState(f, L, "expired")
		wantState(t, lv, "expired", "session_expired")
		measuredUsage(t, lv["usage"], u)
		if !has(lv, "waited_ms") || !has(lv, "wait_ms_by_reason") || !has(lv, "confirmed_at") {
			t.Fatalf("terminal view lacks waits or confirmed_at: %s", dump(lv))
		}
		checkTerminalEvent(t, h, f, L, "lease_expired", "draining")
		if n := len(h.host.cgReadsSince(mark, slicePath(slice)+"/cpu.stat")); n != 1 {
			t.Fatalf("cpu.stat of L's slice read %d times at the end, want once (ADR-0001 §13)", n)
		}
		h.host.awaitStopped(t, mark, slice)
		h.awaitState(g, M, "granted")
		tr := transitions(h.eventsSince(before))
		if len(tr) < 2 || tr[0]["lease_id"] != L || tr[1]["kind"] != "lease_granted" || tr[1]["lease_id"] != M {
			t.Fatalf("transitions %v: want L expired, then M granted in the same tick", kindsOf(tr))
		}

		rel := h.release(f, L, "success") // step 4: faro resumes with F's old secret
		wantErr(t, rel, "lease_expired")
		if str(t, rel.obj, "lease_id") != L {
			t.Fatalf("tombstone without lease_id: %v", rel)
		}
		if lv2 := h.getLease(f, L); !jsonEqual(lv2, lv) {
			t.Fatalf("terminal view changed:\n%s\n%s", dump(lv), dump(lv2))
		}
	})

	// S-2c: the confirm and the TTL expiry reach the writer in both orders, and at once. hostres exec runs inside
	// the slice, so the slice is populated at the expiry in every order: L drains whatever the order, a confirm
	// that comes second is denied (409, lease_state draining), and L ends only once the slice is empty.
	for _, order := range []string{"confirm first", "expiry first", "same tick"} {
		t.Run("S-2c "+order, func(t *testing.T) {
			h, f, _, l, L, _, slice := s2Setup(t)
			h.placeIn(l, "faro-run.service")
			before := h.maxEventSeq()
			var code int
			var rec *execRecorder
			switch order {
			case "confirm first":
				code, rec = h.runExec(grantEnv(t, l, ""), "cli")
				h.clk.Advance(301 * time.Second)
			case "expiry first":
				h.clk.Advance(301 * time.Second)
				wantState(t, h.getLease(f, L), "draining", "session_expired")
				code, rec = h.runExec(grantEnv(t, l, ""), "cli")
			default:
				rec = &execRecorder{}
				ctx, opts := ctxT(t), h.execOpts(grantEnv(t, l, ""), rec, "cli")
				done := make(chan struct{})
				go func() { // no t.Fatal off the test goroutine
					defer close(done)
					code = cli.Exec(ctx, opts)
				}()
				h.clk.Advance(301 * time.Second)
				select {
				case <-done:
				case <-time.After(livenessLimit):
					t.Fatalf("hostres exec did not return within %v", livenessLimit)
				}
			}
			lv := h.getLease(f, L)
			wantState(t, lv, "draining", "session_expired") // never ended while hostres exec is in the slice
			switch code {
			case 0:
				if rec.n() != 1 || !has(lv, "confirmed_at") {
					t.Fatalf("confirmed (exit 0) but exec %d, confirmed_at %v", rec.n(), lv["confirmed_at"])
				}
				if order == "expiry first" {
					t.Fatal("a confirm after the expiry was accepted")
				}
			case 77:
				if rec.n() != 0 || has(lv, "confirmed_at") {
					t.Fatalf("denied (exit 77) but exec %d, confirmed_at %v", rec.n(), lv["confirmed_at"])
				}
				confirmDenied(t, h.eventsSince(before), L, "not_granted", "draining")
				if order == "confirm first" {
					t.Fatal("a confirm before the expiry was denied")
				}
			default:
				t.Fatalf("hostres exec exit %d, want 0 or 77", code)
			}
			vacated := h.maxEventSeq()
			if n := len(eventsOf(h.eventsSince(before), "lease_expired", L)); n != 0 {
				t.Fatal("L ended while a process was in its slice")
			}
			h.host.unitExits(slice, "faro-run.service")
			end := h.awaitState(f, L, "expired")
			if has(end, "confirmed_at") != (code == 0) {
				t.Fatalf("terminal confirmed_at %v, want it iff the confirm won (exit %d)", end["confirmed_at"], code)
			}
			one(t, eventsOf(h.eventsSince(vacated), "lease_expired", L), "lease_expired after the slice emptied")
		})
	}

	t.Run("S-2d not placed", func(t *testing.T) {
		h, f, g, l, L, M, slice := s2Setup(t)
		// M (11 tokens) does not fit and reserves cpu (docs/ARCHITECTURE.md §5 safe first-fit), so N would wait
		// reserved_for_earlier behind it: cancel M first. L is unaffected (S-2d checks L unchanged).
		if r := h.release(g, M, "abandoned"); r.status != http.StatusOK || r.obj["state"] != "cancelled" {
			t.Fatalf("cancel M: %v", r)
		}
		other := h.acquire(g, leaseReq("N", "work", 1, 0, "none")) // another granted lease, another slice
		otherSlice := str(t, other, "grant", "slice")
		h.host.placeUnit(otherSlice, "hs-render-1.scope")
		h.host.placeUnit(slice, "faro-run.service") // L's slice is populated, but not by the caller
		callers := []string{
			appSlice, // a process in app.slice
			sliceCgroup(otherSlice) + "/hs-render-1.scope",                                            // another lease's slice
			cgRoot + "/res.slice/res-work.slice/x.service",                                            // the class slice
			sliceCgroup(slice) + "x/faro-run.service",                                                 // a sibling whose name starts like L's slice
			"/user.slice/user-1001.slice/user@1001.service/" + slicePath(slice) + "/faro-run.service", // another manager
		}
		for i, cg := range callers {
			h.host.setCaller(cg)
			before := h.maxEventSeq()
			var r reply
			if i == 0 { // once through hostres exec: exit 77, no exec
				code, rec, p := h.execVia(l, "cli")
				if code != 77 || rec.n() != 0 {
					t.Fatalf("hostres exec from app.slice: exit %d, %d execs; want 77 and none", code, rec.n())
				}
				pr := onlyConfirm(t, p, L)
				r = reply{status: pr.status, raw: pr.body, obj: decodeObj(t, pr.body)}
			} else {
				r = h.confirm(L)
			}
			if r.status != http.StatusForbidden || r.obj["code"] != "not_placed" || r.obj["lease_id"] != L || r.obj["lease_state"] != "granted" {
				t.Fatalf("confirm from %s: %v, want 403 not_placed with lease_id and lease_state granted", cg, r)
			}
			confirmDenied(t, h.eventsSince(before), L, "not_placed", "granted")
		}
		if lv := h.getLease(f, L); !jsonEqual(lv, l) {
			t.Fatalf("a not_placed confirm changed L:\n%s\n%s", dump(l), dump(lv))
		}
	})
}
