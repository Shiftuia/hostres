package acceptance_test

// S-8 (try once behind a preparation) and S-14 (restart close to the timeout) of docs/acceptance-scenarios.md, at
// policy level, step by step on the fake boot clock (S-16 row 2). The model writer of policy_harness_test.go stands
// in for the daemon: a preparation's end is prepDone, a daemon start is restart (reclaim phase A, ADR-0001 §8).
// Times are ms on the boot clock; t = 0 is the first submit.

import (
	"maps"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/policy"
)

var (
	gp   = contractv1.WaitReasonGrantPreparing
	cpuC = contractv1.WaitReasonCPUCapacity
	dr   = contractv1.WaitReasonDaemonRecovering
)

func wantFolded(t *testing.T, label string, got map[contractv1.WaitReason]int64, want map[contractv1.WaitReason]int64) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("%s: wait_ms_by_reason = %v, want %v", label, got, want)
	}
}

func wantOnly(t *testing.T, label string, rs []policy.Reason, reason contractv1.WaitReason, blockedBy ...string) policy.Reason {
	t.Helper()
	if len(rs) != 1 || rs[0].Reason != reason {
		t.Fatalf("%s: reasons %v, want only %s", label, reasonNames(rs), reason)
	}
	if got := rs[0].BlockedBy; len(got) != len(blockedBy) || (len(got) > 0 && !equalStrings(got, blockedBy)) {
		t.Errorf("%s: %s blocked_by = %v, want %v", label, reason, got, blockedBy)
	}
	return rs[0]
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// s8Start is S-8 step 1: A (work, 1 token) is submitted at t = 0 and picked for preparation; nothing else is held.
func s8Start(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, contractv1.ModeCgroup)
	d := w.submit("A", need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, false), nil)
	if d.Prepare != "A" {
		t.Fatalf("S-8 step 1: the pass picked %q, want A", d.Prepare)
	}
	wantOnly(t, "S-8 step 1: A", w.waitOf("A").Reasons, gp)
	return w
}

var tryOnce = ptr(0)

func bNeed(cpu int) policy.Need {
	return need(contractv1.ClassProd, contractv1.TenantVideoStudio, cpu, 0, true)
}

// TestS8TryOnceBehindAPreparation: S-8 steps 1–3. B (prod, 4 tokens, GPU, try once) arrives while A is prepared:
// its only reason is grant_preparing blocked by A, with eta ≤ A's start + 10 s, and it is not timed out. When A is
// granted at 8 s the next pass picks B; B is not timed out at 10 s of waited time during its own preparation, and it
// is granted at 16 s with its whole queued time under grant_preparing. Spec: S-8; FR-14, FR-33, FR-35, FR-39;
// ADR-0001 §5.4 (grant_preparing, timeouts), §7.1.
func TestS8TryOnceBehindAPreparation(t *testing.T) {
	w := s8Start(t)

	w.at(200)
	d := w.submit("B", bNeed(4), tryOnce)
	if len(d.TimedOut) != 0 {
		t.Fatalf("S-8 step 2: %v timed out; B waits only behind the preparation", d.TimedOut)
	}
	r := wantOnly(t, "S-8 step 2: B", w.waitOf("B").Reasons, gp, "A")
	if r.Resource != nil {
		t.Errorf("S-8 step 2: grant_preparing resource = %v, want null", *r.Resource)
	}
	if r.EtaMs == nil || *r.EtaMs > 0+prepareBoundMs {
		t.Errorf("S-8 step 2: B eta = %s, want ≤ A's start + 10 s = %d", showN(r.EtaMs), prepareBoundMs)
	}
	wantOnly(t, "S-8 step 2: A", w.waitOf("A").Reasons, gp)

	w.advance(8_000)
	d = w.prepDone(true)
	if !w.isCharged("A") {
		t.Fatal("S-8 step 3: A was not granted")
	}
	if d.Prepare != "B" {
		t.Fatalf("S-8 step 3: the next pass picked %q, want B", d.Prepare)
	}
	wantOnly(t, "S-8 step 3: B in its own preparation", w.waitOf("B").Reasons, gp)

	w.advance(10_200) // B has waited 10 000 ms
	w.pass()
	if !w.isQueued("B") {
		t.Fatalf("S-8 step 3: B left the queue at 10 s of waited time (%+v); its own preparation is never timed out",
			w.ended["B"])
	}

	w.advance(16_000)
	w.prepDone(true)
	e := w.endOf("B")
	if e.how != "granted" {
		t.Fatalf("S-8 step 3: B ended %s, want granted", e.how)
	}
	wantFolded(t, "S-8 step 3: B", e.folded, map[contractv1.WaitReason]int64{gp: 15_800})
	if e.waited() != 16_000-200 {
		t.Errorf("S-8 step 3: B waited_ms = %d, want its full queued duration %d", e.waited(), 16_000-200)
	}
}

// TestS8bTryOnceThatDoesNotFit: S-8 variant 8b. B needs 12 tokens beside A's 1 (A in preparation counts as charged):
// it ends timed_out in its first pass, last reason cpu_capacity. Spec: S-8 8b; FR-14; ADR-0001 §5.4 (try once),
// §7.1 step 1.
func TestS8bTryOnceThatDoesNotFit(t *testing.T) {
	w := s8Start(t)
	w.at(200)
	d := w.submit("B", bNeed(12), tryOnce)
	if len(d.TimedOut) != 1 || d.TimedOut[0].LeaseID != "B" {
		t.Fatalf("S-8b: TimedOut = %+v, want B in its first pass", d.TimedOut)
	}
	kept := d.TimedOut[0].Wait
	if len(kept) == 0 || kept[0].Reason != cpuC {
		t.Fatalf("S-8b: B keeps reasons %v, want primary cpu_capacity", reasonNames(kept))
	}
	if kept[0].ShortBy == nil || *kept[0].ShortBy != 1 {
		t.Errorf("S-8b: cpu_capacity short_by = %s, want 12 − (12 − 1) = 1", showN(kept[0].ShortBy))
	}
	if !equalStrings(kept[0].BlockedBy, []string{"A"}) {
		t.Errorf("S-8b: cpu_capacity blocked_by = %v, want [A] (the preparation counts as charged)", kept[0].BlockedBy)
	}
	if e := w.endOf("B"); e.waited() != 0 {
		t.Errorf("S-8b: B waited_ms = %d, want 0", e.waited())
	}
}

// TestS8cEveryPreparationHangs: S-8 variant 8c. B arrives with A; A's preparation hangs. At the pass where A's
// preparation reaches its 10 s bound, B has waited 10 s and is timed out before any pick, last reason
// grant_preparing blocked by A; B is never picked. The pass at 10 s comes from the policy's own timer (NextMs).
// Spec: S-8 8c; FR-14, FR-34; ADR-0001 §5.4 ("timeouts are evaluated before picks").
func TestS8cEveryPreparationHangs(t *testing.T) {
	w := s8Start(t)
	w.submit("B", bNeed(4), tryOnce)
	w.advance(prepareBoundMs) // timer passes only; A's preparation is still in flight
	e, ok := w.ended["B"]
	if !ok || e.how != "timed_out" {
		t.Fatalf("S-8c: B has not timed out by t = 10 000 (NextMs = %d)", w.last.NextMs)
	}
	if e.at != prepareBoundMs {
		t.Errorf("S-8c: B timed out at %d, want at 10 000 (10 s waited)", e.at)
	}
	wantOnly(t, "S-8c: B's kept wait", e.wait, gp, "A")
	wantFolded(t, "S-8c: B", e.folded, map[contractv1.WaitReason]int64{gp: 10_000})
	w.prepDone(false) // A's preparation hits its bound and fails
	if w.picked["B"] {
		t.Error("S-8c: B was picked for preparation; it must never be")
	}
}

// TestS8dOwnPreparationFindsNoSlice: S-8 variant 8d. As step 3, but B's own preparation fails at 16 s: B waits
// enforcement_unavailable and ends timed_out in the pass after the failure, its whole wait (behind A, and its own
// preparation) under grant_preparing. Spec: S-8 8d; FR-14, FR-48; ADR-0001 §5.4 (try once: "once picked, its own
// preparation decides"), §7.1 step 4.
func TestS8dOwnPreparationFindsNoSlice(t *testing.T) {
	w := s8Start(t)
	w.at(200)
	w.submit("B", bNeed(4), tryOnce)
	w.advance(8_000)
	if d := w.prepDone(true); d.Prepare != "B" {
		t.Fatalf("S-8d: picked %q at 8 s, want B", d.Prepare)
	}
	w.advance(16_000)
	d := w.prepDone(false)
	if len(d.TimedOut) != 1 || d.TimedOut[0].LeaseID != "B" {
		t.Fatalf("S-8d: TimedOut = %+v in the pass after B's failed preparation, want B", d.TimedOut)
	}
	if _, ok := hasReason(d.TimedOut[0].Wait, contractv1.WaitReasonEnforcementUnavailable); !ok {
		t.Errorf("S-8d: B keeps reasons %v, want enforcement_unavailable among them", reasonNames(d.TimedOut[0].Wait))
	}
	e := w.endOf("B")
	wantFolded(t, "S-8d: B", e.folded, map[contractv1.WaitReason]int64{gp: 15_800})
}

// TestS8eTimedOutBehindTwoPreparations: S-8 variant 8e. C (prod, 2 tokens, no timeout) is submitted just before B
// while A is prepared, so C orders before B and is picked when A ends; C's preparation also takes 8 s. B ends
// timed_out exactly when its waited time reaches 10 s behind A and C, never later. Spec: S-8 8e; FR-14, FR-30,
// FR-33, FR-34; ADR-0001 §5.3, §5.4.
func TestS8eTimedOutBehindTwoPreparations(t *testing.T) {
	w := s8Start(t)
	w.at(100)
	w.submit("C", need(contractv1.ClassProd, contractv1.TenantFaro, 2, 0, false), nil)
	wantOnly(t, "S-8e: C", w.waitOf("C").Reasons, gp, "A")
	w.at(200)
	w.submit("B", bNeed(4), tryOnce)
	wantOnly(t, "S-8e: B", w.waitOf("B").Reasons, gp, "A")

	w.advance(8_000)
	d := w.prepDone(true)
	if d.Prepare != "C" {
		t.Fatalf("S-8e: picked %q when A ended, want C (it orders before B)", d.Prepare)
	}
	wantOnly(t, "S-8e: B behind C", w.waitOf("B").Reasons, gp, "C")

	w.advance(16_000)
	e, ok := w.ended["B"]
	if !ok || e.how != "timed_out" {
		t.Fatalf("S-8e: B is not timed out by 16 s")
	}
	if e.at != 10_200 {
		t.Errorf("S-8e: B timed out at %d, want 10 200 (10 s after it was submitted)", e.at)
	}
	wantOnly(t, "S-8e: B's kept wait", e.wait, gp, "C")
	wantFolded(t, "S-8e: B", e.folded, map[contractv1.WaitReason]int64{gp: 10_000})

	w.prepDone(true)
	if !w.isCharged("C") {
		t.Error("S-8e: C was not granted after its preparation")
	}
}

// s14Start is S-14 step 1: W holds 4 tokens; L (work, 12 tokens, wait_timeout_s = 60) is queued at t = 0 with
// primary reason cpu_capacity, which never changes; lease_waits has no row for L and its mark is 0.
func s14Start(t *testing.T, mode contractv1.Mode) *world {
	t.Helper()
	w := newWorld(t, mode)
	w.hold("W", need(contractv1.ClassWork, contractv1.TenantFaro, 4, 0, false), nil)
	w.submit("L", need(contractv1.ClassWork, contractv1.TenantFaro, 12, 0, false), ptr(60))
	r := w.waitOf("L").Reasons
	if len(r) == 0 || r[0].Reason != cpuC {
		t.Fatalf("S-14 step 1: L reasons %v, want primary cpu_capacity", reasonNames(r))
	}
	if r[0].ShortBy == nil || *r[0].ShortBy != 4 || !equalStrings(r[0].BlockedBy, []string{"W"}) {
		t.Errorf("S-14 step 1: cpu_capacity short_by %s blocked_by %v, want 4 and [W]", showN(r[0].ShortBy), r[0].BlockedBy)
	}
	if q := w.queued("L"); len(q.Folded) != 0 || q.MarkMs != 0 {
		t.Fatalf("S-14 step 1: L folded %v mark %d, want no rows and mark 0", q.Folded, q.MarkMs)
	}
	return w
}

// TestS14RestartCloseToTheTimeout: S-14 steps 1–3. The daemon dies at 59 s and starts again at 62 s in the same
// boot. Phase A folds 62 000 ms under daemon_recovering and moves the mark to 62 s; the first pass after phase A,
// with phase B not committed, ends L timed_out with waited_ms = 62 000, all of it daemon_recovering.
// Spec: S-14; FR-14, FR-39, FR-63; ADR-0001 §5.4 (crash interval, V-12), §8 phase A.
func TestS14RestartCloseToTheTimeout(t *testing.T) {
	w := s14Start(t, contractv1.ModeCgroup)
	w.advance(59_000) // the daemon is killed here: no pass runs from now on
	if !w.isQueued("L") {
		t.Fatalf("S-14 step 2: L left the queue before the kill: %+v", w.ended["L"])
	}
	w.at(62_000)
	d := w.restart(false) // phase A, then the first pass; Recovering stays true (phase B not committed)
	if len(d.TimedOut) != 1 || d.TimedOut[0].LeaseID != "L" {
		t.Fatalf("S-14 step 3: the first pass after phase A timed out %+v, want L", d.TimedOut)
	}
	e := w.endOf("L")
	wantFolded(t, "S-14 step 3: L", e.folded, map[contractv1.WaitReason]int64{dr: 62_000})
	if e.waited() != 62_000 {
		t.Errorf("S-14 step 3: waited_ms = %d, want 62 000", e.waited())
	}
}

// TestS14bRepeatedRestarts: S-14 variant 14b. The daemon is killed and started again over and over (same boot);
// each start folds the crash interval. L ends timed_out at the first pass after its waited time reaches 60 s: at the
// policy's timer if the daemon is up then, else at the next start. Its wait is conserved: daemon_recovering holds
// everything up to the last start, cpu_capacity the rest. Spec: S-14 14b; FR-14, FR-39; ADR-0001 §5.4.
func TestS14bRepeatedRestarts(t *testing.T) {
	cases := []struct {
		name     string
		up, down int64 // the daemon runs up ms, is down down ms, and so on from t = 0
	}{
		{"every 5 s, deadline at a start", 3_000, 2_000},
		{"every 7 s, deadline while up", 5_000, 2_000},
		{"every 7 s, deadline while down", 1_000, 6_000},
		{"every 6.5 s, deadline late in an up time", 6_000, 500},
	}
	for _, mode := range []contractv1.Mode{contractv1.ModeSlots, contractv1.ModeCgroup} {
		for _, c := range cases {
			t.Run(string(mode)+"/"+c.name, func(t *testing.T) {
				w := s14Start(t, mode)
				var lastStart int64
				wantAt := int64(-1)
				for start := int64(0); wantAt < 0; start += c.up + c.down {
					if start > 0 {
						w.at(start)
						w.restart(false)
						if mode == contractv1.ModeCgroup {
							w.phaseB()
						}
						lastStart = start
					}
					if start >= 60_000 {
						wantAt = start // the deadline fell in a downtime
						break
					}
					if start+c.up > 60_000 {
						wantAt = 60_000 // the deadline falls while up: the timer pass ends it
					}
					w.advance(min(start+c.up, 60_000))
					if wantAt == 60_000 {
						break
					}
				}
				e, ok := w.ended["L"]
				if !ok || e.how != "timed_out" {
					t.Fatalf("L has not timed out (want at %d); NextMs = %d", wantAt, w.last.NextMs)
				}
				if e.at != wantAt {
					t.Errorf("L timed out at %d, want %d", e.at, wantAt)
				}
				want := map[contractv1.WaitReason]int64{dr: lastStart}
				if rest := wantAt - lastStart; rest > 0 {
					want[cpuC] = rest
				}
				wantFolded(t, "L", e.folded, want)
			})
		}
	}
}

// TestS14cRebootFoldsNothing: S-14 variant 14c. The kill at 59 s is followed by a reboot: phase A resets, L is
// cancelled(host_reboot) and nothing is folded across the boot, so waited_ms = 0. The new boot clock restarts near 0.
// Spec: S-14 14c; FR-61; ADR-0001 §5.4 ("after a reset nothing is folded"), §8.
func TestS14cRebootFoldsNothing(t *testing.T) {
	w := s14Start(t, contractv1.ModeCgroup)
	w.advance(59_000)
	rs := policy.Recover([]policy.Queued{cloneQueued(*w.queued("L"))}, 5_000, true)
	if len(rs) != 1 || rs[0].LeaseID != "L" || !rs[0].Cancel || rs[0].Fold.Ms != 0 {
		t.Fatalf("S-14c: Recover after a reboot = %+v, want L cancelled with nothing folded", rs)
	}
	if got := w.queued("L").Folded; len(got) != 0 {
		t.Errorf("S-14c: L has folded rows %v, want none (waited_ms = 0)", got)
	}
}

// TestS14dWallClockStepDuringDowntime: S-14 variant 14d. The wall clock steps back 1 h while the daemon is down.
// The policy takes only boot-clock values (TestPolicyInputHasNoWallClock), so the run is step 3 again and must
// decide exactly the same. Spec: S-14 14d; FR-7; ADR-0001 §2 Clock.
func TestS14dWallClockStepDuringDowntime(t *testing.T) {
	run := func() (policy.Decisions, ended) {
		w := s14Start(t, contractv1.ModeCgroup)
		w.advance(59_000)
		w.at(62_000)
		d := w.restart(false)
		return d, w.endOf("L")
	}
	d1, e1 := run()
	d2, e2 := run()
	if !maps.Equal(e1.folded, e2.folded) || e1.at != e2.at || e1.how != e2.how {
		t.Errorf("S-14d: two runs ended differently: %+v and %+v", e1, e2)
	}
	if len(d1.TimedOut) != 1 || len(d2.TimedOut) != 1 {
		t.Errorf("S-14d: want L timed out in the first pass after phase A in both runs")
	}
	wantFolded(t, "S-14d: L", e2.folded, map[contractv1.WaitReason]int64{dr: 62_000})
}
