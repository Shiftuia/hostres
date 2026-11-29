package acceptance_test

// Amendment 2c (brief docs/archive/plan/f2-02c-acceptance-amend.md): policy cases from code review 0007 (docs/archive/reviews/
// 0007-f2-step2-code-review.md) that the step 2a oracle let through. Each test names its finding (R3-n).

import (
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/policy"
)

var (
	gpuHeld = contractv1.WaitReasonGPUHeld
	enfU    = contractv1.WaitReasonEnforcementUnavailable
	cgroup  = contractv1.ModeCgroup
	slots   = contractv1.ModeSlots
)

// TestRetryDoesNotHoldBackARequestThatFits: R3-1, Codex's counterexample. In cgroup mode with 4 free tokens and no
// preparation in flight, A (work, seq 1, 1 token) is in its retry until 5000 and B (work, seq 2, 1 token) arrives
// at 1000. A is not eligible, and as a non-interactive request it reserves only the kinds it does not fit on, so
// B is picked at 1000. When B is granted, A (its retry over) is picked next. The interactive variant: an
// interactive request in its retry reserves every kind it needs, so B waits reserved_for_earlier.
// Spec: FR-32, FR-33; docs/ARCHITECTURE.md §5, docs/SPEC.md FR-48; README pinned rules 4 and 7.
func TestRetryDoesNotHoldBackARequestThatFits(t *testing.T) {
	start := func(t *testing.T, a policy.Need) *world {
		t.Helper()
		w := newWorld(t, cgroup)
		w.hold("W", need(contractv1.ClassWork, contractv1.TenantFaro, 8, 0, false), nil) // 4 of 12 tokens free
		if d := w.submit("A", a, nil); d.Prepare != "A" {
			t.Fatalf("t=0: picked %q, want A", d.Prepare)
		}
		if d := w.prepDone(false); d.Prepare != "" {
			t.Fatalf("t=0: picked %q after A's preparation failed; nothing else is queued", d.Prepare)
		}
		if q := w.queued("A"); q.RetryAtMs != retryAfterMs {
			t.Fatalf("harness: A retry at %d, want %d", q.RetryAtMs, retryAfterMs)
		}
		w.at(1_000)
		return w
	}
	bNeed := need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, false)

	t.Run("work in its retry", func(t *testing.T) {
		w := start(t, need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, false))
		d := w.submit("B", bNeed, nil)
		if d.Prepare != "B" {
			t.Fatalf("t=1000: picked %q, want B: A is in its retry until 5000, and B fits and needs no kind A "+
				"reserves (R3-1; FR-33)", d.Prepare)
		}
		if _, ok := hasReason(w.waitOf("A").Reasons, enfU); !ok {
			t.Errorf("t=1000: A reasons %v, want enforcement_unavailable during its retry", reasonNames(w.waitOf("A").Reasons))
		}
		w.advance(6_000)
		if d := w.prepDone(true); d.Prepare != "A" {
			t.Fatalf("t=6000: picked %q after B was granted, want A (its retry is over)", d.Prepare)
		}
	})

	t.Run("interactive in its retry", func(t *testing.T) {
		w := start(t, need(contractv1.ClassInteractive, contractv1.TenantVariants, 1, 0, false))
		d := w.submit("B", bNeed, nil)
		if d.Prepare != "" {
			t.Fatalf("t=1000: picked %q; the interactive A reserves every kind it needs, in its retry too (FR-32)", d.Prepare)
		}
		if r, ok := hasReason(w.waitOf("B").Reasons, contractv1.WaitReasonReservedForEarlier); !ok ||
			r.Resource == nil || *r.Resource != contractv1.ResourceCPU {
			t.Errorf("t=1000: B reasons %s, want reserved_for_earlier on cpu", showAll(w.waitOf("B").Reasons))
		}
	})
}

// TestS8dStalledWriterNeverPreparesTryOnceTwice: R3-2, an S-8d variant. A (work, 1 token, try once) is picked at 0
// and its own preparation fails at 1000 with RetryAtMs = 6000. The writer stalls: its next pass runs at 7000,
// after the retry time, with capacity free and A at 7 s of waited time. A ends timed_out in that pass, its kept
// wait led by enforcement_unavailable, and it is never picked again: a try-once lease is never prepared twice.
// Spec: docs/SPEC.md S-8 variant 8d, FR-14 and FR-48.
func TestS8dStalledWriterNeverPreparesTryOnceTwice(t *testing.T) {
	w := newWorld(t, cgroup)
	if d := w.submit("A", need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, false), tryOnce); d.Prepare != "A" {
		t.Fatalf("t=0: picked %q, want A", d.Prepare)
	}
	w.at(1_000)
	w.prepEnd(false) // committed; no pass runs until 7000
	if q := w.queued("A"); q.RetryAtMs != 6_000 {
		t.Fatalf("harness: A retry at %d, want 6000", q.RetryAtMs)
	}
	w.at(7_000)
	d := w.pass()
	if d.Prepare == "A" {
		t.Fatal("t=7000: A was picked for a second preparation; a try-once lease is never prepared twice (R3-2)")
	}
	if len(d.TimedOut) != 1 || d.TimedOut[0].LeaseID != "A" {
		t.Fatalf("t=7000: TimedOut = %v, want A: its own failed preparation decided it (S-8d)", exitIDs(d.TimedOut))
	}
	if kept := d.TimedOut[0].Wait; len(kept) == 0 || kept[0].Reason != enfU {
		t.Errorf("t=7000: A keeps %s, want last reason enforcement_unavailable (S-8d)", showAll(kept))
	}
	e := w.endOf("A")
	wantFolded(t, "A", e.folded, map[contractv1.WaitReason]int64{gp: 7_000})
}

// TestGPUAbsentWaiterIsNeverGranted: R3-4. A GPU waiter G, admitted earlier, is restored into a snapshot with
// HasGPU = false, no GPU holder and no lock delay (a same-boot restart that no longer finds the device). In
// neither mode is G granted or picked. Its wait is pinned to gpu_held on resource gpu with blocked_by = [],
// short_by = 1 and no eta: the contract has no separate reason for a missing device and the wait_reason enum has no gpu_unavailable, so the GPU's
// own capacity reason stands for "GPU capacity 0" (docs/ARCHITECTURE.md §5), as cpu_capacity does for a lowered C. A later CPU-only
// request B is not held back. Spec: docs/ARCHITECTURE.md §5, docs/SPEC.md FR-35/FR-50; FR-35, FR-50.
func TestGPUAbsentWaiterIsNeverGranted(t *testing.T) {
	for _, mode := range []contractv1.Mode{slots, cgroup} {
		t.Run(string(mode), func(t *testing.T) {
			w := newWorld(t, mode)
			w.s.HasGPU = false
			w.restore("G", need(contractv1.ClassProd, contractv1.TenantVideoStudio, 1, 0, true), nil, nil)
			w.restore("B", need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, false), nil, nil)
			for _, at := range []int64{0, 1_000} {
				w.at(at)
				d := w.pass()
				if w.isCharged("G") || d.Prepare == "G" {
					t.Fatalf("t=%d: G was granted or picked on a host without a GPU (R3-4)", at)
				}
				r := wantOnly(t, "G", w.waitOf("G").Reasons, gpuHeld)
				if r.Resource == nil || *r.Resource != contractv1.ResourceGPU || r.EtaMs != nil || r.ShortBy == nil || *r.ShortBy != 1 {
					t.Errorf("t=%d: G wait %s, want gpu_held resource=gpu short_by=1 (need 1 − free 0) eta=null", at, show(r))
				}
			}
			if !w.isCharged("B") && !w.picked["B"] {
				t.Error("B (CPU only) was neither granted nor picked; a missing GPU must not hold it back (FR-33)")
			}
		})
	}
}

// TestTimeoutKeepsItsHistoricalBlocker: R3-5. T (work, GPU, wait_timeout_s = 10) waits gpu_held by H. H releases
// at exactly T's deadline; the pass of that tick ends T timed_out, and T keeps the wait it had when the timeout
// was decided: gpu_held blocked by H, although H is no longer in the snapshot. With U (a later GPU waiter) granted
// or picked in that same pass, T still names H, never U. Spec: FR-14 ("keeps its last wait"); docs/ARCHITECTURE.md §5
// ("timeouts are evaluated before picks"); README pinned rule 6.
func TestTimeoutKeepsItsHistoricalBlocker(t *testing.T) {
	for _, mode := range []contractv1.Mode{slots, cgroup} {
		for _, withU := range []bool{false, true} {
			name := string(mode) + "/holder released at the deadline"
			if withU {
				name += ", another GPU lease granted in that pass"
			}
			t.Run(name, func(t *testing.T) {
				w := newWorld(t, mode)
				w.hold("H", need(contractv1.ClassProd, contractv1.TenantVideoStudio, 1, 0, true), ptr(600))
				w.submit("T", need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, true), ptr(10))
				wantOnly(t, "t=0: T", w.waitOf("T").Reasons, gpuHeld, "H")
				if withU {
					w.at(100)
					w.submit("U", need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, true), nil)
				}
				w.advance(9_999)
				w.at(10_000)
				d := w.release("H")
				e, ok := w.ended["T"]
				if !ok || e.how != "timed_out" || e.at != 10_000 {
					t.Fatalf("T did not end timed_out at 10 000: %+v", e)
				}
				wantOnly(t, "T's kept wait", e.wait, gpuHeld, "H")
				if withU && !w.isCharged("U") && d.Prepare != "U" {
					t.Errorf("U was neither granted nor picked when H released and T timed out")
				}
			})
		}
	}
}

// TestSlotsGrantGivesAHoldEstimate: R3-6. At 1000 in slots mode, A (max_hold_s = 60) and B both want the free GPU,
// A first. The pass grants A, and B waits gpu_held by A with eta = A's grant + 60 s = 61 000, so policy.Queued
// carries MaxHoldS (*int, as on Charged). Spec: docs/SPEC.md FR-35; FR-35; README pinned rule 8.
func TestSlotsGrantGivesAHoldEstimate(t *testing.T) {
	if _, ok := queuedMaxHold(policy.Queued{}); !ok {
		t.Fatal("policy.Queued has no field MaxHoldS *int; a lease granted in the pass needs it for later waiters' " +
			"gpu_held eta (R3-6)")
	}
	w := newWorld(t, slots)
	w.at(1_000)
	w.enqueue("A", need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, true), nil, ptr(60))
	w.enqueue("B", need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, true), nil, nil)
	d := w.pass()
	if len(d.Granted) != 1 || d.Granted[0].LeaseID != "A" {
		t.Fatalf("granted %v, want A", exitIDs(d.Granted))
	}
	r := wantOnly(t, "B", w.waitOf("B").Reasons, gpuHeld, "A")
	if r.EtaMs == nil || *r.EtaMs != 61_000 {
		t.Errorf("B gpu_held eta = %s, want A's grant 1000 + max_hold_s 60 s = 61 000", showN(r.EtaMs))
	}
}

// TestFoldNeverHasEmptyReason: R3-7. The writer enqueues a request and runs its first pass on one boot-clock
// reading (README), so every queue exit and every wait change folds either 0 ms or a positive amount under a
// named reason; a fold with Ms > 0 and an empty reason, which lease_waits rejects, never comes out. Every fold the
// harness sees goes through checkFoldShape; this test drives each exit path at the enqueue instant and once
// later, in both modes. Spec: docs/SPEC.md FR-39; FR-39; db/migrations/0001_init.sql (lease_waits).
func TestFoldNeverHasEmptyReason(t *testing.T) {
	for _, mode := range []contractv1.Mode{slots, cgroup} {
		t.Run(string(mode), func(t *testing.T) {
			w := newWorld(t, mode)
			w.hold("W", need(contractv1.ClassWork, contractv1.TenantFaro, 8, 0, false), nil)
			for i, at := range []int64{0, 1_000} {
				w.advance(at)
				id := func(s string) string { return s + string(rune('0'+i)) }
				w.submit(id("C"), need(contractv1.ClassBg, contractv1.TenantFaro, 12, 0, false), nil)
				if q := w.queued(id("C")); q.Published == nil {
					t.Errorf("t=%d: %s is queued after its first pass with no published wait", w.now, id("C"))
				}
				w.cancel(id("C")) // cancel at the enqueue instant: ExitFold of 0 ms
				w.submit(id("T"), need(contractv1.ClassBg, contractv1.TenantFaro, 12, 0, false), tryOnce)
				if e := w.endOf(id("T")); e.how != "timed_out" || e.waited() != 0 {
					t.Errorf("t=%d: try-once %s ended %s after %d ms, want timed_out after 0 ms", w.now, id("T"), e.how, e.waited())
				}
				w.submit(id("G"), need(contractv1.ClassWork, contractv1.TenantFaro, 1, 0, false), nil)
				w.submit(id("Q"), need(contractv1.ClassBg, contractv1.TenantFaro, 12, 0, false), nil)
				w.restart(false) // phase A at the enqueue instant of Q: a 0 ms crash fold
				if mode == cgroup {
					w.phaseB()
				}
				w.at(w.now + 500)
				w.cancel(id("Q")) // 500 ms under its published primary reason
				if f := w.endOf(id("Q")).folded; len(f) != 1 || f[contractv1.WaitReasonCPUCapacity] != 500 {
					t.Errorf("t=%d: %s folded %v, want cpu_capacity: 500", w.now, id("Q"), f)
				}
				for len(w.s.Charged) > 1 {
					w.release(w.s.Charged[len(w.s.Charged)-1].ID)
				}
				if w.s.Preparing != nil {
					w.prepDone(true)
					w.release(w.s.Charged[len(w.s.Charged)-1].ID)
				}
			}
		})
	}
}
