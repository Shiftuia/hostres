package acceptance_test

// Focused policy rules, one policy rule per test: admission, weights, queue order, safe first-fit with reservations,
// capacity fit (CPU tokens without overcommit, memory budget and live floor, the exclusive GPU), wait reasons and
// their digest, folding and eligible wait, wait timeouts, grant_preparing, the crash-interval rule, switches and
// pause. Every pass also goes through checkPass (policy_check_test.go).

import (
	"maps"
	"slices"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/policy"
)

var (
	interactive = contractv1.ClassInteractive
	prod        = contractv1.ClassProd
	work        = contractv1.ClassWork
	bg          = contractv1.ClassBg
	// Tenants are free strings (D-109). Untyped constants compile whatever type policy.Need.Tenant has.
	variants = "variants"
	faro     = "faro"
	studio   = "video-studio"
	adhoc    = "adhoc"
	reports  = "reports" // a made-up tenant: hostres knows no service names
)

func grantedIDs(d policy.Decisions) []string {
	var out []string
	for _, x := range d.Granted {
		out = append(out, x.LeaseID)
	}
	return out
}

func primary(t *testing.T, w *world, id string) policy.Reason {
	t.Helper()
	rs := w.waitOf(id).Reasons
	if len(rs) == 0 {
		t.Fatalf("%s has no wait reason", id)
	}
	return rs[0]
}

// TestWaitReasonPrecedenceMatchesContract checks that the wait_reason enum in common.schema.json
// uses the precedence listed in docs/ARCHITECTURE.md §5. See also FR-35.
func TestWaitReasonPrecedenceMatchesContract(t *testing.T) {
	got, ok := stringList(dig(loadSchema(t, "common.schema.json"), "$defs", "wait_reason", "enum"))
	if !ok {
		t.Fatal("common.schema.json has no wait_reason enum")
	}
	var want []string
	for _, r := range precedence {
		want = append(want, string(r))
	}
	if !slices.Equal(got, want) {
		t.Errorf("wait_reason enum order %v, want the docs/ARCHITECTURE.md §5 precedence %v", got, want)
	}
}

// TestAdmit: the enqueue rules. cpu > C, mem > B, or a GPU on a host without one → infeasible; interactive from a
// tenant adhoc → class_not_allowed (every other tenant may ask for interactive); everything else is enqueued (nil),
// whatever is charged now. Spec: docs/ARCHITECTURE.md §5; FR-11, FR-12 (D-109); contracts/README.md (switch cpu_capacity_tokens).
func TestAdmit(t *testing.T) {
	base := newWorld(t, contractv1.ModeSlots).s
	base.CPUCapacity = 6
	base.MemBudgetMiB = 8_192
	base.Charged = []policy.Charged{{ID: "H", Seq: 1, Need: need(work, faro, 6, 8_192, true)}}
	noGPU := base
	noGPU.HasGPU = false
	cases := []struct {
		name string
		s    policy.Snapshot
		n    policy.Need
		want *contractv1.EndReason
	}{
		{"fits capacity even though all of it is charged", base, need(work, faro, 6, 8_192, true), nil},
		{"cpu above C", base, need(work, faro, 7, 0, false), ptr(contractv1.EndReasonInfeasible)},
		{"mem above B", base, need(prod, studio, 1, 8_193, false), ptr(contractv1.EndReasonInfeasible)},
		{"GPU on a host without one", noGPU, need(bg, adhoc, 0, 0, true), ptr(contractv1.EndReasonInfeasible)},
		{"GPU-less request on a host without one", noGPU, need(bg, adhoc, 1, 0, false), nil},
		{"interactive from variants", base, need(interactive, variants, 2, 1_024, true), nil},
		{"interactive from faro", base, need(interactive, faro, 1, 0, false), nil},
		{"interactive from video-studio", base, need(interactive, studio, 1, 0, false), nil},
		{"interactive from a made-up tenant", base, need(interactive, reports, 1, 0, false), nil},
		{"interactive from adhoc", base, need(interactive, adhoc, 1, 0, false), ptr(contractv1.EndReasonClassNotAllowed)},
		{"variants may use other classes", base, need(bg, variants, 1, 0, false), nil},
	}
	for _, c := range cases {
		got := policy.Admit(cloneSnapshot(c.s), c.n)
		switch {
		case (got == nil) != (c.want == nil):
			t.Errorf("%s: Admit = %v, want %v", c.name, deref(got), deref(c.want))
		case got != nil && *got != *c.want:
			t.Errorf("%s: Admit = %s, want %s", c.name, *got, *c.want)
		}
	}
}

func deref(r *contractv1.EndReason) string {
	if r == nil {
		return "enqueue"
	}
	return string(*r)
}

// TestRankAndWeights: class rank interactive 0 < prod 1 < work 2 < bg 3; CPUWeight = clamp(tokens × 100, 1, 10000)
// with 100 for a lease without tokens; MemoryHigh = mem, MemoryMax = ⌈mem × pct / 100⌉, both 0 (unset) for mem 0.
// Spec: docs/ARCHITECTURE.md §1; FR-30, FR-40, FR-42.
func TestRankAndWeights(t *testing.T) {
	for class, want := range classRank {
		if got := policy.Rank(class); got != want {
			t.Errorf("Rank(%s) = %d, want %d", class, got, want)
		}
	}
	for tokens, want := range map[int]int{0: 100, 1: 100, 4: 400, 12: 1_200, 99: 9_900, 100: 10_000, 101: 10_000, 256: 10_000} {
		if got := policy.CPUWeight(tokens); got != want {
			t.Errorf("CPUWeight(%d) = %d, want %d", tokens, got, want)
		}
	}
	cases := []struct {
		mem             int64
		pct             int
		wantHigh, wantM int64
	}{
		{0, 150, 0, 0}, {1_000, 150, 1_000, 1_500}, {1_001, 150, 1_001, 1_502}, {3, 133, 3, 4}, {4_096, 100, 4_096, 4_096},
		{6_144, 400, 6_144, 24_576},
	}
	for _, c := range cases {
		high, maxMiB := policy.MemLimits(c.mem, c.pct)
		if high != c.wantHigh || maxMiB != c.wantM {
			t.Errorf("MemLimits(%d, %d) = (%d, %d), want (%d, %d)", c.mem, c.pct, high, maxMiB, c.wantHigh, c.wantM)
		}
	}
}

// TestQueueOrderClassThenSeq: decisions list queued leases in class rank order, then seq, whatever the snapshot's
// slice order; inside a class the first to fit is granted first. Spec: docs/SPEC.md FR-30; NFR-6 (total order).
func TestQueueOrderClassThenSeq(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.hold("H", need(work, faro, 12, 0, false), nil)
	w.submit("bg1", need(bg, adhoc, 2, 0, false), nil)
	w.submit("work1", need(work, faro, 2, 0, false), nil)
	w.submit("prod1", need(prod, studio, 2, 0, false), nil)
	w.submit("work2", need(work, faro, 2, 0, false), nil)
	w.submit("int1", need(interactive, variants, 2, 0, false), nil)
	w.submit("prod2", need(prod, faro, 2, 0, false), nil)
	var order []string
	for _, wt := range w.last.Waits {
		order = append(order, wt.LeaseID)
	}
	if want := []string{"int1", "prod1", "prod2", "work1", "work2", "bg1"}; !slices.Equal(order, want) {
		t.Fatalf("Waits order %v, want %v", order, want)
	}
	w.s.CPUCapacity = 16 // 4 tokens free: int1 and then prod1
	d := w.pass()
	if got := grantedIDs(d); !slices.Equal(got, []string{"int1", "prod1"}) {
		t.Errorf("granted %v, want [int1 prod1]", got)
	}
}

// TestSafeFirstFitAndInteractiveReservation: S-1 step 2 at policy level, then the grant when the holder ends.
// W holds 8 tokens. I (interactive, 6 tokens, 6 GiB, GPU) does not fit on CPU: primary cpu_capacity, short_by 2,
// blocked_by [W]; as an interactive request it reserves cpu, mem and gpu, so later memory-only, GPU-only and
// cpu-only requests wait reserved_for_earlier on that kind although each of them fits. When W ends, I is granted
// first, in the same pass. Spec: S-1 steps 2 and 6; FR-32, FR-33, FR-35; docs/SPEC.md FR-32.
func TestSafeFirstFitAndInteractiveReservation(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.hold("W", need(work, faro, 8, 0, false), nil)
	w.submit("I", need(interactive, variants, 6, 6_144, true), nil)
	r := primary(t, w, "I")
	if r.Reason != cpuC || r.ShortBy == nil || *r.ShortBy != 2 || !equalStrings(r.BlockedBy, []string{"W"}) {
		t.Errorf("I primary = %s, want cpu_capacity short_by 2 blocked_by [W]", show(r))
	}
	w.submit("M", need(work, faro, 0, 1_024, false), nil)
	w.submit("G", need(bg, adhoc, 0, 0, true), nil)
	w.submit("C", need(bg, adhoc, 2, 0, false), nil)
	for id, kind := range map[string]contractv1.Resource{"M": contractv1.ResourceMem, "G": contractv1.ResourceGPU, "C": contractv1.ResourceCPU} {
		rs := w.waitOf(id).Reasons
		res, ok := hasReason(rs, contractv1.WaitReasonReservedForEarlier)
		if !ok || res.Resource == nil || *res.Resource != kind {
			t.Errorf("%s reasons %s, want reserved_for_earlier on %s (I reserves every kind it needs)", id, showAll(rs), kind)
		}
	}
	d := w.release("W")
	if got := grantedIDs(d); len(got) == 0 || got[0] != "I" {
		t.Fatalf("after W ends, granted %v, want I first in the same pass", got)
	}
}

// TestFirstFitPassesABlockedRequest: a request that fits and needs no reserved kind is granted in the same pass
// even behind a blocked earlier one; a request needing a kind the blocked one does not fit on waits
// reserved_for_earlier. Spec: FR-33, FR-32; docs/SPEC.md FR-32.
func TestFirstFitPassesABlockedRequest(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.hold("H", need(work, faro, 0, 0, true), nil) // holds the GPU
	w.submit("P", need(prod, studio, 2, 0, true), nil)
	if r := primary(t, w, "P"); r.Reason != contractv1.WaitReasonGPUHeld || !equalStrings(r.BlockedBy, []string{"H"}) {
		t.Errorf("P primary %s, want gpu_held blocked_by [H]", show(r))
	}
	d := w.submit("X", need(work, faro, 10, 0, false), nil)
	if got := grantedIDs(d); !slices.Equal(got, []string{"X"}) {
		t.Errorf("granted %v, want [X]: it needs only cpu, which P fits on", got)
	}
	w.submit("Y", need(bg, adhoc, 0, 512, true), nil)
	if res, ok := hasReason(w.waitOf("Y").Reasons, contractv1.WaitReasonReservedForEarlier); !ok || *res.Resource != contractv1.ResourceGPU {
		t.Errorf("Y reasons %s, want reserved_for_earlier on gpu", showAll(w.waitOf("Y").Reasons))
	}
}

// TestCPUCapacityNoOvercommit: grants never take Σ charged tokens above C; a lowered capacity switch holds new
// grants even while the old charges exceed it, and raising it grants in the same pass. Spec: docs/ARCHITECTURE.md §5, docs/SPEC.md FR-70–FR-72;
// FR-43, FR-71; NFR-6 (Σ charged ≤ capacity).
func TestCPUCapacityNoOvercommit(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.hold("H", need(work, faro, 8, 0, false), nil)
	d := w.submit("A", need(work, faro, 4, 0, false), nil)
	if got := grantedIDs(d); !slices.Equal(got, []string{"A"}) {
		t.Fatalf("granted %v, want [A] (8 + 4 = 12 = C)", got)
	}
	w.submit("B", need(work, faro, 1, 0, false), nil)
	if r := primary(t, w, "B"); r.Reason != cpuC || r.ShortBy == nil || *r.ShortBy != 1 || !equalStrings(r.BlockedBy, []string{"H", "A"}) {
		t.Errorf("B primary %s, want cpu_capacity short_by 1 blocked_by [H A] (holder seq order)", show(r))
	}
	w.release("A")
	if !w.isCharged("B") {
		t.Fatal("B was not granted after A ended")
	}
	w.s.CPUCapacity = 6 // switch lowered below the 9 tokens charged
	w.submit("C", need(work, faro, 1, 0, false), nil)
	if r := primary(t, w, "C"); r.Reason != cpuC || r.ShortBy == nil || *r.ShortBy != 4 {
		t.Errorf("C primary %s, want cpu_capacity short_by 4 (need 1, free 6 − 9 = −3)", show(r))
	}
	w.s.CPUCapacity = 12
	if d := w.pass(); !slices.Equal(grantedIDs(d), []string{"C"}) {
		t.Errorf("after raising C back, granted %v, want [C]", grantedIDs(d))
	}
}

// TestMemoryBudgetAndLiveFloor: memory fits when need ≤ B − Σ charged and MemAvailable, reduced by each grant of the
// same pass, stays at or above the live floor. Spec: docs/SPEC.md FR-43.
func TestMemoryBudgetAndLiveFloor(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.s.MemBudgetMiB = 10_000
	w.s.MemAvailableMiB = 7_000
	w.s.MemLiveFloorMiB = 2_048
	w.s.Paused[work] = true
	w.submit("A", need(work, faro, 0, 3_000, false), nil)
	w.submit("B", need(work, faro, 0, 3_000, false), nil)
	w.s.Paused[work] = false
	d := w.pass()
	if got := grantedIDs(d); !slices.Equal(got, []string{"A"}) {
		t.Fatalf("granted %v, want [A]: after A, 7000 − 3000 − 3000 < 2048", got)
	}
	if r := primary(t, w, "B"); r.Reason != contractv1.WaitReasonMemLiveFloor || r.Resource == nil || *r.Resource != contractv1.ResourceMem {
		t.Errorf("B primary %s, want mem_live_floor on mem", show(r))
	}
	w.s.MemAvailableMiB = 9_000 // the next reading after A started
	w.submit("C", need(work, faro, 0, 5_000, false), nil)
	if r, ok := hasReason(w.waitOf("C").Reasons, contractv1.WaitReasonMemCapacity); !ok || r.ShortBy == nil || *r.ShortBy != 1_000 {
		t.Errorf("C reasons %s, want mem_capacity short_by 1000 (B = 10000, 3000 + 3000 charged after B)", showAll(w.waitOf("C").Reasons))
	}
	if !w.isCharged("B") {
		t.Errorf("B was not granted once MemAvailable allowed it")
	}
}

// TestExclusiveGPU: at most one charged lease holds the GPU; a waiter shows gpu_held blocked by the holder with
// eta from its max_hold_s; when the holder ends the waiter is granted in the same pass. Spec: docs/ARCHITECTURE.md §5;
// FR-35, FR-50; NFR-6 (at most one GPU holder); NFR-8.
func TestExclusiveGPU(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.at(1_000)
	w.hold("H", need(prod, studio, 2, 0, true), ptr(600))
	w.at(5_000)
	d := w.submit("V", need(interactive, variants, 2, 2_048, true), nil)
	if len(d.Granted) != 0 {
		t.Fatalf("granted %v while the GPU is held", grantedIDs(d))
	}
	r := primary(t, w, "V")
	if r.Reason != contractv1.WaitReasonGPUHeld || r.ShortBy == nil || *r.ShortBy != 1 || !equalStrings(r.BlockedBy, []string{"H"}) {
		t.Errorf("V primary %s, want gpu_held short_by 1 blocked_by [H]", show(r))
	}
	if r.EtaMs == nil || *r.EtaMs != 1_000+600_000 {
		t.Errorf("V gpu_held eta = %s, want H's grant + max_hold_s = %d", showN(r.EtaMs), 1_000+600_000)
	}
	w.submit("Q", need(work, faro, 0, 0, true), nil)
	d = w.release("H")
	if got := grantedIDs(d); !slices.Equal(got, []string{"V"}) {
		t.Errorf("after H ends, granted %v, want only V (Q waits gpu_held behind V)", got)
	}
	if r := primary(t, w, "Q"); r.Reason != contractv1.WaitReasonGPUHeld || !equalStrings(r.BlockedBy, []string{"V"}) {
		t.Errorf("Q primary %s, want gpu_held blocked_by [V]", show(r))
	}
}

// TestGPULockDelaySlotsOnly: in slots mode no GPU grant happens before the lock delay ends (waiters show
// gpu_lock_delay, and the policy asks for a pass at its end); cgroup mode ignores the delay. Spec: FR-51;
// docs/SPEC.md FR-51, S-2e.
func TestGPULockDelaySlotsOnly(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.s.GPULockDelayUntilMs = 15_000
	w.submit("G", need(work, faro, 1, 0, true), nil)
	if r := primary(t, w, "G"); r.Reason != contractv1.WaitReasonGPULockDelay {
		t.Errorf("G primary %s, want gpu_lock_delay", r.Reason)
	}
	d := w.submit("N", need(work, faro, 1, 0, false), nil)
	if !slices.Equal(grantedIDs(d), []string{"N"}) {
		t.Errorf("granted %v, want [N]: the lock delay holds only the GPU", grantedIDs(d))
	}
	w.advance(15_000)
	if !w.isCharged("G") {
		t.Errorf("G not granted at the end of the lock delay (NextMs = %d)", w.last.NextMs)
	}

	c := newWorld(t, contractv1.ModeCgroup)
	c.s.GPULockDelayUntilMs = 15_000
	if d := c.submit("G", need(work, faro, 1, 0, true), nil); d.Prepare != "G" {
		t.Errorf("cgroup mode: picked %q, want G (no lock delay in cgroup mode)", d.Prepare)
	}
}

// TestInteractiveTenantLimit: over interactive_max_per_tenant concurrent interactive leases, a fitting request waits
// interactive_tenant_limit. Spec: docs/SPEC.md FR-37.
func TestInteractiveTenantLimit(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.hold("V1", need(interactive, variants, 2, 0, false), nil)
	d := w.submit("V2", need(interactive, variants, 2, 0, false), nil)
	if len(d.Granted) != 0 {
		t.Fatalf("granted %v over interactive_max_per_tenant = 1", grantedIDs(d))
	}
	if _, ok := hasReason(w.waitOf("V2").Reasons, contractv1.WaitReasonInteractiveTenantLimit); !ok {
		t.Errorf("V2 reasons %v, want interactive_tenant_limit", reasonNames(w.waitOf("V2").Reasons))
	}
	w.release("V1")
	if !w.isCharged("V2") {
		t.Error("V2 not granted after V1 ended")
	}
}

// TestPauseSkipsClassAndResumes: a paused class gets no grants and its requests wait class_paused; the walk skips it,
// so it reserves nothing and lower classes still get the capacity; holders are untouched; on resume the request is
// considered again; eligible wait excludes the paused time. Spec: docs/SPEC.md FR-32/FR-70, FR-70–FR-72;
// FR-31, FR-70; contracts/README.md (pause_<class>).
func TestPauseSkipsClassAndResumes(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.s.Paused[work] = true
	w.submit("W1", need(work, faro, 5, 0, false), nil)
	if rs := w.waitOf("W1").Reasons; len(rs) != 1 || rs[0].Reason != contractv1.WaitReasonClassPaused || rs[0].Resource != nil {
		t.Errorf("W1 reasons %s, want only class_paused (resource null)", showAll(rs))
	}
	d := w.submit("G", need(bg, adhoc, 8, 0, false), nil)
	if !slices.Equal(grantedIDs(d), []string{"G"}) {
		t.Fatalf("granted %v, want [G]: the paused W1 reserves nothing", grantedIDs(d))
	}
	w.at(30_000)
	w.s.Paused[work] = false
	w.pass()
	if r := primary(t, w, "W1"); r.Reason != cpuC {
		t.Errorf("after resume, W1 primary %s, want cpu_capacity (G holds 8 of 12)", r.Reason)
	}
	q := cloneQueued(*w.queued("W1"))
	if got := policy.Waited(q, 50_000); got != 50_000 {
		t.Errorf("Waited(W1, 50 s) = %d, want 50000", got)
	}
	if got := policy.Eligible(q, 50_000); got != 20_000 {
		t.Errorf("Eligible(W1, 50 s) = %d, want 50000 − 30000 paused = 20000 (FR-31)", got)
	}
	w.at(50_000)
	w.release("G")
	wantFolded(t, "W1", w.endOf("W1").folded, map[contractv1.WaitReason]int64{
		contractv1.WaitReasonClassPaused: 30_000, cpuC: 20_000})
}

// TestPausedInteractiveReservesNothing: a paused interactive request does not reserve its kinds. Spec: docs/ARCHITECTURE.md §5 ("Skip paused classes"; the interactive reservation applies to requests the walk visits); FR-70.
func TestPausedInteractiveReservesNothing(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.s.Paused[interactive] = true
	w.submit("I", need(interactive, variants, 2, 1_024, true), nil)
	d := w.submit("G", need(bg, adhoc, 1, 1_024, true), nil)
	if !slices.Equal(grantedIDs(d), []string{"G"}) {
		t.Errorf("granted %v, want [G]", grantedIDs(d))
	}
}

// TestEligibleWaitLiveAndNeverNegative: eligible wait = waited − class_paused, counting the unfolded time since the
// mark under the current primary; never negative. Spec: FR-31; docs/ARCHITECTURE.md §5.
func TestEligibleWaitLiveAndNeverNegative(t *testing.T) {
	paused := []policy.Reason{{Reason: contractv1.WaitReasonClassPaused, BlockedBy: []string{}}}
	q := policy.Queued{ID: "Q", Seq: 1, Need: need(work, faro, 1, 0, false), MarkMs: 10_000, Published: paused,
		Folded: map[contractv1.WaitReason]int64{contractv1.WaitReasonClassPaused: 4_000, cpuC: 6_000}}
	if got := policy.Waited(q, 15_000); got != 15_000 {
		t.Errorf("Waited = %d, want 4000 + 6000 + 5000", got)
	}
	if got := policy.Eligible(q, 15_000); got != 6_000 {
		t.Errorf("Eligible = %d, want 15000 − (4000 + 5000 live under class_paused) = 6000", got)
	}
	q.Folded = map[contractv1.WaitReason]int64{contractv1.WaitReasonClassPaused: 9_000}
	if got := policy.Eligible(q, 12_000); got != 0 {
		t.Errorf("Eligible = %d, want 0 (all of it paused)", got)
	}
	if got := policy.Eligible(q, 10_000); got < 0 {
		t.Errorf("Eligible = %d, negative", got)
	}
}

// TestWaitDigestIgnoresPositionAndETA: a change of position or ETA alone publishes nothing; a change of reason or
// blocked_by does, folding the time since the mark under the previous primary. Spec: docs/SPEC.md FR-36/FR-39;
// FR-36, FR-39.
func TestWaitDigestIgnoresPositionAndETA(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.hold("H", need(work, faro, 0, 0, true), ptr(60))
	w.submit("L", need(bg, adhoc, 0, 0, true), nil)
	if r := primary(t, w, "L"); r.Reason != contractv1.WaitReasonGPUHeld || !equalStrings(r.BlockedBy, []string{"H"}) {
		t.Fatalf("L primary %s, want gpu_held blocked_by [H]", show(r))
	}
	w.at(4_000)
	w.s.Paused[prod] = true
	w.submit("P", need(prod, studio, 0, 0, true), nil) // paused: reserves nothing, but L's position goes from 1 to 2
	if wt := w.waitOf("L"); wt.Changed {
		t.Errorf("L Changed after a position change only: %+v", wt)
	}
	w.at(6_000)
	w.s.Charged[0].MaxHoldS = ptr(120) // the holder's estimate moves L's eta only
	w.pass()
	if wt := w.waitOf("L"); wt.Changed {
		t.Errorf("L Changed after an ETA change only: %+v", wt)
	}
	w.at(9_000)
	w.s.Paused[prod] = false
	w.release("H") // P gets the GPU; L now waits gpu_held behind P
	wt := w.waitOf("L")
	if !wt.Changed {
		t.Fatalf("L not Changed although blocked_by went from [H] to [P]")
	}
	if wt.Fold != (policy.Fold{Reason: contractv1.WaitReasonGPUHeld, Ms: 9_000}) {
		t.Errorf("L fold %+v, want gpu_held 9000", wt.Fold)
	}
}

// TestFoldsAreCadenceIndependent: extra passes with no input change publish nothing and fold nothing, so the same
// events and clock readings give the same attribution whatever the pass cadence. Spec: FR-39; docs/ARCHITECTURE.md §5
// (G-14); NFR-5.
func TestFoldsAreCadenceIndependent(t *testing.T) {
	run := func(extra []int64) map[contractv1.WaitReason]int64 {
		w := newWorld(t, contractv1.ModeSlots)
		w.hold("H", need(work, faro, 10, 0, false), nil)
		w.s.Paused[work] = true
		w.submit("L", need(work, faro, 4, 0, false), nil)
		for _, at := range extra {
			if at < 20_000 {
				w.advance(at)
				w.pass()
			}
		}
		w.advance(20_000)
		w.s.Paused[work] = false
		w.pass()
		for _, at := range extra {
			if at > 20_000 {
				w.advance(at)
				w.pass()
			}
		}
		w.advance(35_000)
		w.release("H")
		return w.endOf("L").folded
	}
	want := map[contractv1.WaitReason]int64{contractv1.WaitReasonClassPaused: 20_000, cpuC: 15_000}
	for _, extra := range [][]int64{nil, {1, 5_000, 19_999}, {20_001, 34_999}, {3, 7, 11, 25_000, 30_000}} {
		got := run(extra)
		if !maps.Equal(got, want) {
			t.Errorf("extra passes at %v: wait_ms_by_reason %v, want %v", extra, got, want)
		}
	}
}

// TestWaitTimeout: a lease whose waited time reaches wait_timeout_s × 1000 is timed out in the pass at that time
// (the policy asks for it with NextMs), not before; an unbounded lease never is. Spec: FR-14; docs/SPEC.md FR-14;
// FR-34.
func TestWaitTimeout(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.hold("H", need(work, faro, 12, 0, false), nil)
	w.at(1_000)
	w.submit("T", need(work, faro, 2, 0, false), ptr(30))
	w.submit("U", need(work, faro, 2, 0, false), nil)
	w.advance(30_999)
	if !w.isQueued("T") {
		t.Fatalf("T timed out before 30 s of waited time: %+v", w.ended["T"])
	}
	w.advance(31_000)
	e, ok := w.ended["T"]
	if !ok || e.how != "timed_out" || e.at != 31_000 {
		t.Fatalf("T = %+v, want timed_out at 31000", e)
	}
	if len(e.wait) == 0 || e.wait[0].Reason != cpuC {
		t.Errorf("T keeps reasons %v, want cpu_capacity", reasonNames(e.wait))
	}
	w.advance(10_000_000)
	if !w.isQueued("U") {
		t.Errorf("U, with no timeout, left the queue: %+v", w.ended["U"])
	}
}

// TestTryOnceSlots: in slots mode a try-once request that fits is granted in its first pass and one that does not
// fit is timed out in it. Spec: FR-14; docs/SPEC.md FR-14; contracts example lease/try-once-timed-out.
func TestTryOnceSlots(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.hold("H", need(work, faro, 10, 0, false), nil)
	if d := w.submit("Y", need(prod, faro, 2, 0, false), tryOnce); !slices.Equal(grantedIDs(d), []string{"Y"}) {
		t.Errorf("granted %v, want [Y]", grantedIDs(d))
	}
	d := w.submit("N", need(prod, faro, 1, 0, false), tryOnce)
	if len(d.TimedOut) != 1 || d.TimedOut[0].LeaseID != "N" {
		t.Errorf("TimedOut %+v, want N in its first pass", d.TimedOut)
	}
}

// TestOwnPreparationNeverTimesOut: a lease being prepared is never timed out, whatever its timeout; others waiting
// grant_preparing behind it are, when due. Spec: FR-14, FR-33, FR-49; docs/SPEC.md FR-14, docs/ARCHITECTURE.md §6.
func TestOwnPreparationNeverTimesOut(t *testing.T) {
	w := newWorld(t, contractv1.ModeCgroup)
	if d := w.submit("A", need(work, faro, 1, 0, false), ptr(1)); d.Prepare != "A" {
		t.Fatalf("picked %q, want A", d.Prepare)
	}
	w.submit("D", need(work, faro, 2, 0, false), ptr(5))
	if r := primary(t, w, "D"); r.Reason != gp || !equalStrings(r.BlockedBy, []string{"A"}) {
		t.Errorf("D primary %s, want grant_preparing blocked_by [A]", show(r))
	}
	w.advance(9_999)
	if !w.isQueued("A") {
		t.Errorf("A, in its own preparation, left the queue: %+v", w.ended["A"])
	}
	e, ok := w.ended["D"]
	if !ok || e.how != "timed_out" || e.at != 5_000 {
		t.Errorf("D = %+v, want timed_out at 5000 behind the preparation", e)
	}
	w.prepDone(true)
	if !w.isCharged("A") {
		t.Error("A was not granted after its preparation")
	}
}

// TestCgroupOnePreparationAtATime: in cgroup mode a pass picks at most one request, the first grantable in queue
// order; fitting requests behind it wait grant_preparing blocked by it; no pick while recovering or with enforcement
// down (they wait daemon_recovering or enforcement_unavailable); a failed preparation gates that request for 5 s.
// Spec: FR-33, FR-48, FR-49, FR-63, FR-77; docs/ARCHITECTURE.md §6, §7, docs/SPEC.md (Modes and hosts).
func TestCgroupOnePreparationAtATime(t *testing.T) {
	w := newWorld(t, contractv1.ModeCgroup)
	w.s.EnforcementDown = true
	w.submit("A", need(prod, faro, 1, 0, false), nil)
	w.submit("B", need(work, faro, 1, 0, false), nil)
	if r := primary(t, w, "A"); r.Reason != contractv1.WaitReasonEnforcementUnavailable {
		t.Errorf("A primary %s, want enforcement_unavailable", r.Reason)
	}
	w.s.EnforcementDown = false
	w.s.Recovering = true
	w.pass()
	if r := primary(t, w, "B"); r.Reason != dr {
		t.Errorf("B primary %s, want daemon_recovering", r.Reason)
	}
	d := w.phaseB()
	if d.Prepare != "A" {
		t.Fatalf("picked %q, want A (first in order)", d.Prepare)
	}
	if r := primary(t, w, "B"); r.Reason != gp || !equalStrings(r.BlockedBy, []string{"A"}) {
		t.Errorf("B primary %s, want grant_preparing blocked_by [A]", show(r))
	}
	w.at(3_000)
	d = w.prepDone(false)
	if d.Prepare == "A" {
		t.Error("A picked again at once after its failed preparation (next attempt after 5 s)")
	}
	if r := primary(t, w, "A"); r.Reason != contractv1.WaitReasonEnforcementUnavailable {
		t.Errorf("A primary %s after its failed preparation, want enforcement_unavailable", r.Reason)
	}
	w.advance(8_000)
	if w.s.Preparing == nil {
		t.Errorf("no preparation in flight at A's retry time; NextMs = %d", w.last.NextMs)
	}
}

// TestRecoverCrashFold: reclaim phase A in the same boot folds each queued lease's now − mark under
// daemon_recovering (existing rows kept, the new mark is now); after a reset it cancels them and folds nothing.
// Spec: docs/SPEC.md S-14, docs/ARCHITECTURE.md §7; FR-39, FR-61.
func TestRecoverCrashFold(t *testing.T) {
	qs := []policy.Queued{
		{ID: "A", Seq: 1, Need: need(work, faro, 2, 0, false), MarkMs: 1_000,
			Folded: map[contractv1.WaitReason]int64{cpuC: 500}, Published: []policy.Reason{{Reason: cpuC}}},
		{ID: "B", Seq: 2, Need: need(bg, adhoc, 1, 0, false), MarkMs: 7_000,
			Folded: map[contractv1.WaitReason]int64{}, Published: []policy.Reason{{Reason: contractv1.WaitReasonClassPaused}}},
	}
	got := map[string]policy.Recovered{}
	for _, r := range policy.Recover(qs, 9_000, false) {
		got[r.LeaseID] = r
	}
	for id, want := range map[string]int64{"A": 8_000, "B": 2_000} {
		r, ok := got[id]
		if !ok || r.Cancel || r.Fold != (policy.Fold{Reason: dr, Ms: want}) {
			t.Errorf("Recover same boot, %s = %+v, want fold daemon_recovering %d", id, r, want)
		}
	}
	for _, r := range policy.Recover(qs, 2_000, true) {
		if !r.Cancel || r.Fold.Ms != 0 {
			t.Errorf("Recover after reset, %s = %+v, want cancel, nothing folded", r.LeaseID, r)
		}
	}
}

// TestExitFold: a lease leaving the queue outside a pass (grant commit, cancel, session end) folds now − mark under
// its previous primary reason. Spec: docs/SPEC.md FR-39; FR-39, FR-88.
func TestExitFold(t *testing.T) {
	q := policy.Queued{ID: "Q", Seq: 3, Need: need(work, faro, 2, 0, false), MarkMs: 4_000,
		Folded: map[contractv1.WaitReason]int64{cpuC: 1_000}, Published: []policy.Reason{{Reason: contractv1.WaitReasonGPUHeld}}}
	if f := policy.ExitFold(q, 9_500); f != (policy.Fold{Reason: contractv1.WaitReasonGPUHeld, Ms: 5_500}) {
		t.Errorf("ExitFold = %+v, want gpu_held 5500", f)
	}
}

// TestClientCancelConservesWait: a queued lease cancelled by its client leaves with Σ wait_ms_by_reason equal to its
// queued time. Spec: FR-26, FR-39, FR-88; docs/SPEC.md FR-26.
func TestClientCancelConservesWait(t *testing.T) {
	w := newWorld(t, contractv1.ModeSlots)
	w.hold("H", need(work, faro, 12, 0, false), nil)
	w.submit("L", need(work, faro, 4, 0, false), nil)
	w.at(2_500)
	w.s.Paused[work] = true
	w.pass()
	w.at(7_000)
	w.cancel("L")
	wantFolded(t, "L", w.endOf("L").folded, map[contractv1.WaitReason]int64{cpuC: 2_500, contractv1.WaitReasonClassPaused: 4_500})
}

// D-079 applies both to the grant walk and to the wait reasons it publishes.
func TestTenantLimitedInteractiveRequestReservesNothing(t *testing.T) {
	for _, mode := range []contractv1.Mode{contractv1.ModeSlots, contractv1.ModeCgroup} {
		t.Run(string(mode), func(t *testing.T) {
			w := newWorld(t, mode)
			w.hold("holder", need(interactive, variants, 2, 0, false), nil)
			w.enqueue("limited", need(interactive, variants, 4, 512, true), nil, nil)
			w.enqueue("too-large", need(work, faro, 11, 0, false), nil, nil)
			w.enqueue("fits", need(bg, adhoc, 0, 512, true), nil, nil)
			d := w.pass()
			if mode == contractv1.ModeSlots && !w.isCharged("fits") || mode == contractv1.ModeCgroup && d.Prepare != "fits" {
				t.Errorf("fitting lower class lease missed admission: granted %v, prepare %q", grantedIDs(d), d.Prepare)
			}
			if _, ok := hasReason(w.waitOf("limited").Reasons, contractv1.WaitReasonInteractiveTenantLimit); !ok {
				t.Error("interactive contender is missing its tenant-limit reason")
			}
			rs := w.waitOf("too-large").Reasons
			if _, ok := hasReason(rs, contractv1.WaitReasonReservedForEarlier); ok {
				t.Errorf("published a reservation for the tenant-limited request: %s", showAll(rs))
			}
			if _, ok := hasReason(rs, contractv1.WaitReasonCPUCapacity); !ok {
				t.Errorf("missing CPU capacity reason: %s", showAll(rs))
			}
		})
	}
}
