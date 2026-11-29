package acceptance_test

// Property tests of the policy (NFR-6), with a hand-rolled seeded generator (math/rand/v2; no third-party property
// library, the gate requires none). Each run drives the model writer through a random script of submits, releases,
// cancels, preparation ends, switch changes (capacity, pause), MemAvailable readings, enforcement outages, GPU lock
// delays, daemon restarts in the same boot and resets, with the policy's timers in between. Every pass goes through
// checkPass, which holds the required invariants:
//   - Σ granted cpu ≤ capacity (and memory budget, live floor)      → checkPass §4
//   - at most one GPU holder                                       → checkPass §4
//   - FIFO inside a class                                          → checkPass §7
//   - no lower class granted while a higher-class head that fits waits → checkPass §7, §8
//   - waited_ms = Σ wait_ms_by_reason (= the whole queued time)    → world.leave
//   - a lease in its own preparation is never timed out            → checkPass §5
//   - the same input gives the same decisions (and slice order does not matter, and Pass does not modify its
//     input)                                                       → world.pass
// TestPolicyCadenceIndependent adds FR-39: extra passes at random times change no outcome.
//
// A failure names the seed; rerun one with  go test ./acceptance/step2 -run 'TestPolicyProperties/<mode>/seed=<n>'.

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/policy"
)

// event is one step of a random script. Its numbers are resolved against the state when it runs (an index modulo
// the number of candidates), so two runs of one script see the same events as long as their states agree.
type event struct {
	dt   int64 // ms to advance (timer passes run on the way) before the event
	kind int
	a, b int
	n    policy.Need
	to   *int
}

const (
	evSubmit = iota
	evRelease
	evCancel
	evPrepDone
	evCapacity
	evPause
	evMemAvail
	evEnforcement
	evRestart
	evPhaseB
	evReset
	evLockDelay
	evCount
)

var classes = []contractv1.Class{interactive, prod, work, bg}

func randomNeed(r *rand.Rand) policy.Need {
	class := classes[r.IntN(len(classes))]
	tenant := []string{faro, studio, adhoc, variants, reports}[r.IntN(5)]
	if class == interactive && tenant == adhoc {
		tenant = variants // adhoc may not ask for interactive (FR-12); the other tenants may
	}
	n := policy.Need{Class: class}
	setTenant(&n, tenant)
	if r.IntN(10) < 8 {
		n.CPU = 1 + r.IntN(10)
	}
	if r.IntN(2) == 0 {
		n.MemMiB = int64(256 * (1 + r.IntN(48)))
	}
	n.GPU = r.IntN(5) == 0
	if n.CPU == 0 && n.MemMiB == 0 && !n.GPU {
		n.CPU = 1 + r.IntN(4) // the DDL requires at least one resource
	}
	return n
}

func randomScript(seed uint64, length int) []event {
	r := rand.New(rand.NewPCG(seed, 0x5eed))
	weights := []int{
		evSubmit: 34, evRelease: 14, evCancel: 4, evPrepDone: 18, evCapacity: 4, evPause: 6, evMemAvail: 5,
		evEnforcement: 3, evRestart: 3, evPhaseB: 4, evReset: 1, evLockDelay: 2,
	}
	total := 0
	for _, w := range weights {
		total += w
	}
	script := make([]event, length)
	for i := range script {
		pick := r.IntN(total)
		kind := 0
		for pick >= weights[kind] {
			pick -= weights[kind]
			kind++
		}
		e := event{kind: kind, a: r.IntN(1 << 20), b: r.IntN(1 << 20), n: randomNeed(r)}
		switch r.IntN(10) {
		case 0, 1, 2:
			e.dt = 0
		case 3, 4, 5, 6:
			e.dt = int64(r.IntN(3_000))
		default:
			e.dt = int64(r.IntN(25_000))
		}
		switch r.IntN(20) {
		case 0, 1, 2:
			e.to = ptr(0)
		case 3, 4, 5, 6, 7, 8:
			e.to = ptr(1 + r.IntN(60))
		}
		script[i] = e
	}
	return script
}

// outcome is what a run produced, compared across cadences.
type outcome struct {
	ended  map[string]ended
	queued map[string]map[contractv1.WaitReason]int64
}

// runScript plays a script on a fresh world. extra != nil inserts passes with no input change at random times.
func runScript(t testing.TB, mode contractv1.Mode, script []event, extra *rand.Rand) outcome {
	w := newWorld(t, mode)
	next := 0
	for _, e := range script {
		target := w.now + e.dt
		if extra != nil {
			for k := extra.IntN(3); k > 0 && target > w.now; k-- {
				at := w.now + 1 + extra.Int64N(target-w.now)
				w.advance(at)
				w.pass()
			}
		}
		w.advance(target)
		if t.Failed() {
			break
		}
		switch e.kind {
		case evSubmit:
			id := fmt.Sprintf("L%03d", next)
			next++
			if r := policy.Admit(cloneSnapshot(w.s), e.n); r != nil {
				wantInfeasible := e.n.CPU > w.s.CPUCapacity || e.n.MemMiB > w.s.MemBudgetMiB || (e.n.GPU && !w.s.HasGPU)
				wantClass := e.n.Class == interactive && string(e.n.Tenant) == adhoc
				if !(*r == contractv1.EndReasonInfeasible && wantInfeasible) && !(*r == contractv1.EndReasonClassNotAllowed && wantClass) {
					t.Errorf("t=%d: Admit(%+v) = %s with C=%d B=%d", w.now, e.n, *r, w.s.CPUCapacity, w.s.MemBudgetMiB)
				}
				continue
			}
			w.submit(id, e.n, e.to)
		case evRelease:
			if len(w.s.Charged) == 0 {
				continue
			}
			c := w.s.Charged[e.a%len(w.s.Charged)]
			if c.Need.GPU && mode == contractv1.ModeSlots && e.b%2 == 0 {
				w.s.GPULockDelayUntilMs = w.now + 15_000 // the holder ended expired (FR-51)
			}
			w.release(c.ID)
		case evCancel:
			if len(w.s.Queued) == 0 {
				continue
			}
			w.cancel(w.s.Queued[e.a%len(w.s.Queued)].ID)
		case evPrepDone:
			if w.s.Preparing == nil {
				continue
			}
			w.prepDone(e.a%5 != 0)
		case evCapacity:
			w.s.CPUCapacity = 4 + e.a%13
			w.pass()
		case evPause:
			class := classes[e.a%len(classes)]
			w.s.Paused[class] = !w.s.Paused[class]
			w.pass()
		case evMemAvail:
			w.s.MemAvailableMiB = int64(e.a % 45_000)
			w.pass()
		case evEnforcement:
			if mode != contractv1.ModeCgroup {
				continue
			}
			w.s.EnforcementDown = !w.s.EnforcementDown
			w.pass()
		case evRestart:
			w.at(w.now + int64(e.a%20_000)) // the daemon is down; no pass runs
			w.restart(false)
			if mode == contractv1.ModeCgroup && e.b%3 != 0 {
				w.phaseB()
			}
		case evPhaseB:
			if !w.s.Recovering {
				continue
			}
			w.phaseB()
		case evReset:
			w.restart(true)
			if mode == contractv1.ModeCgroup {
				w.phaseB()
			}
		case evLockDelay:
			if mode != contractv1.ModeSlots {
				continue
			}
			w.s.GPULockDelayUntilMs = w.now + int64(e.a%20_000)
			w.pass()
		}
	}
	out := outcome{ended: w.ended, queued: map[string]map[contractv1.WaitReason]int64{}}
	for _, q := range w.s.Queued {
		out.queued[q.ID] = maps.Clone(q.Folded)
	}
	return out
}

func propertyRuns(t *testing.T) int {
	if testing.Short() {
		return 40
	}
	return 300
}

// TestPolicyProperties runs random scripts in both modes; checkPass and the model writer assert the NFR-6
// invariants on every pass. Spec: NFR-6, NFR-5; FR-13, FR-14, FR-30, FR-32, FR-33, FR-35, FR-36, FR-39, FR-43,
// FR-50; docs/ARCHITECTURE.md §5.
func TestPolicyProperties(t *testing.T) {
	for _, mode := range []contractv1.Mode{contractv1.ModeSlots, contractv1.ModeCgroup} {
		t.Run(string(mode), func(t *testing.T) {
			for seed := range uint64(propertyRuns(t)) {
				t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
					runScript(t, mode, randomScript(seed, 80), nil)
				})
				if t.Failed() {
					return // the first failing seed is enough to debug
				}
			}
		})
	}
}

// TestPolicyCadenceIndependent: the same script run with extra passes at random times (no input change) ends every
// lease the same way, at the same time, with the same wait_ms_by_reason, and leaves the same folded totals on the
// leases still queued. Spec: FR-39 ("whatever the pass cadence"); docs/SPEC.md FR-39; NFR-5.
func TestPolicyCadenceIndependent(t *testing.T) {
	for _, mode := range []contractv1.Mode{contractv1.ModeSlots, contractv1.ModeCgroup} {
		t.Run(string(mode), func(t *testing.T) {
			for seed := range uint64(propertyRuns(t) / 2) {
				t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
					script := randomScript(1_000+seed, 80)
					base := runScript(t, mode, script, nil)
					if t.Failed() {
						return // a failing pass stops runScript early; comparing a cut-short run reports only noise
					}
					more := runScript(t, mode, script, rand.New(rand.NewPCG(seed, 77)))
					if !t.Failed() {
						compareOutcomes(t, base, more)
					}
				})
				if t.Failed() {
					return
				}
			}
		})
	}
}

func compareOutcomes(t *testing.T, a, b outcome) {
	t.Helper()
	ids := slices.Sorted(maps.Keys(a.ended))
	for id := range b.ended {
		if _, ok := a.ended[id]; !ok {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		x, okA := a.ended[id]
		y, okB := b.ended[id]
		switch {
		case okA != okB:
			t.Errorf("%s left the queue in only one run (base %v, extra passes %v)", id, okA, okB)
		case x.how != y.how || x.at != y.at || !maps.Equal(x.folded, y.folded):
			t.Errorf("%s ended differently with extra passes:\n base  %s at %d %v\n extra %s at %d %v",
				id, x.how, x.at, x.folded, y.how, y.at, y.folded)
		}
	}
	for id, f := range a.queued {
		if g, ok := b.queued[id]; !ok || !maps.Equal(f, g) {
			t.Errorf("%s still queued: folded %v without and %v with extra passes", id, f, g)
		}
	}
}
