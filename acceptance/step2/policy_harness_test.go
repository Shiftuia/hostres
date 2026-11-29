package acceptance_test

// The policy test harness: a model of the single writer (docs/ARCHITECTURE.md §5, §6, §7) that holds a policy.Snapshot,
// runs policy.Pass on every event and timer, applies the decisions exactly as the writer commits them, and checks
// every pass against the documented policy rules (checkPass). Scenario tests (S-8, S-14) and the property tests (NFR-6) both drive
// it. Times are boot-clock milliseconds; ids are opaque strings to the policy.

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/policy"
)

const (
	prepareBoundMs = 10_000 // docs/ARCHITECTURE.md §6: one preparation, bounded at 10 s
	tryOnceBoundMs = 10_000 // docs/ARCHITECTURE.md §5: try once ends at 10 000 ms waited before it is picked
	retryAfterMs   = 5_000  // docs/SPEC.md FR-48: next attempt after 5 s
)

// precedence is the wait_reason enum in precedence order (docs/ARCHITECTURE.md §5; common.schema.json order, which
// TestWaitReasonPrecedenceMatchesContract pins).
var precedence = []contractv1.WaitReason{
	contractv1.WaitReasonDaemonRecovering,
	contractv1.WaitReasonEnforcementUnavailable,
	contractv1.WaitReasonClassPaused,
	contractv1.WaitReasonInteractiveTenantLimit,
	contractv1.WaitReasonReservedForEarlier,
	contractv1.WaitReasonGPUHeld,
	contractv1.WaitReasonGPULockDelay,
	contractv1.WaitReasonCPUCapacity,
	contractv1.WaitReasonMemCapacity,
	contractv1.WaitReasonMemLiveFloor,
	contractv1.WaitReasonGrantPreparing,
}

func precedenceIndex(r contractv1.WaitReason) int { return slices.Index(precedence, r) }

// resourceless reasons carry resource = null (wait-status.schema.json).
var resourceless = []contractv1.WaitReason{
	contractv1.WaitReasonDaemonRecovering, contractv1.WaitReasonEnforcementUnavailable, contractv1.WaitReasonClassPaused,
	contractv1.WaitReasonInteractiveTenantLimit, contractv1.WaitReasonGrantPreparing,
}

// fixedResource is the resource a capacity reason names.
var fixedResource = map[contractv1.WaitReason]contractv1.Resource{
	contractv1.WaitReasonGPUHeld:      contractv1.ResourceGPU,
	contractv1.WaitReasonGPULockDelay: contractv1.ResourceGPU,
	contractv1.WaitReasonCPUCapacity:  contractv1.ResourceCPU,
	contractv1.WaitReasonMemCapacity:  contractv1.ResourceMem,
	contractv1.WaitReasonMemLiveFloor: contractv1.ResourceMem,
}

var classRank = map[contractv1.Class]int{
	contractv1.ClassInteractive: 0, contractv1.ClassProd: 1, contractv1.ClassWork: 2, contractv1.ClassBg: 3,
}

func ptr[T any](v T) *T { return &v }

func need(class contractv1.Class, tenant string, cpu int, mem int64, gpu bool) policy.Need {
	n := policy.Need{Class: class, CPU: cpu, MemMiB: mem, GPU: gpu}
	setTenant(&n, tenant)
	return n
}

// setTenant sets Need.Tenant by reflection so the tests compile whether the field is the old enum type or a plain
// string (D-109: tenant is a free string). Remove it once the field is a string.
func setTenant(n *policy.Need, tenant string) {
	reflect.ValueOf(n).Elem().FieldByName("Tenant").SetString(tenant)
}

// ended records how a lease left the queue.
type ended struct {
	how    string // "granted", "timed_out", "cancelled"
	at     int64
	folded map[contractv1.WaitReason]int64
	wait   []policy.Reason // timed_out: the wait status kept
}

func (e ended) waited() int64 {
	var sum int64
	for _, v := range e.folded {
		sum += v
	}
	return sum
}

// world is the model writer.
type world struct {
	t      testing.TB
	s      policy.Snapshot
	now    int64
	seq    int64
	enq    map[string]int64 // enqueue time, for the conservation check
	ended  map[string]ended
	last   policy.Decisions
	picked map[string]bool // every lease ever chosen for preparation
	rng    *rand.Rand      // shuffles snapshot copies for the order-independence check
}

func newWorld(t testing.TB, mode contractv1.Mode) *world {
	return &world{
		t: t,
		s: policy.Snapshot{
			Mode:                    mode,
			CPUCapacity:             12,
			MemBudgetMiB:            40_960,
			MemAvailableMiB:         40_960,
			MemLiveFloorMiB:         2_048,
			HasGPU:                  true,
			InteractiveMaxPerTenant: 1,
			Paused:                  map[contractv1.Class]bool{},
		},
		enq:    map[string]int64{},
		ended:  map[string]ended{},
		picked: map[string]bool{},
		rng:    rand.New(rand.NewPCG(1, 2)),
	}
}

func (w *world) queuedIndex(id string) int {
	return slices.IndexFunc(w.s.Queued, func(q policy.Queued) bool { return q.ID == id })
}

func (w *world) queued(id string) *policy.Queued {
	i := w.queuedIndex(id)
	if i < 0 {
		w.t.Fatalf("t=%d: %s is not queued", w.now, id)
	}
	return &w.s.Queued[i]
}

func (w *world) isQueued(id string) bool { return w.queuedIndex(id) >= 0 }

func (w *world) isCharged(id string) bool {
	return slices.ContainsFunc(w.s.Charged, func(c policy.Charged) bool { return c.ID == id })
}

// hold adds a charged lease directly (test setup: a holder granted before the scenario starts).
func (w *world) hold(id string, n policy.Need, maxHoldS *int) {
	w.seq++
	w.charge(policy.Charged{ID: id, Seq: w.seq, Need: n, GrantedMs: w.now, MaxHoldS: maxHoldS})
}

// submit enqueues a request that passes admission, then runs the pass of that tick (FR-34). The enqueue and its
// first pass use one boot-clock reading (README "What the implementation must provide", R3-7).
func (w *world) submit(id string, n policy.Need, timeoutS *int) policy.Decisions {
	w.t.Helper()
	w.enqueue(id, n, timeoutS, nil)
	return w.pass()
}

// enqueue adds an admitted request at the current clock without running a pass, so that several requests can
// arrive in one tick; the caller runs the pass of that tick. maxHoldS goes into Queued.MaxHoldS (R3-6).
func (w *world) enqueue(id string, n policy.Need, timeoutS, maxHoldS *int) {
	w.t.Helper()
	if r := policy.Admit(cloneSnapshot(w.s), n); r != nil {
		w.t.Fatalf("t=%d: Admit(%s) = %s, want admitted", w.now, id, *r)
	}
	w.restore(id, n, timeoutS, maxHoldS)
}

// restore adds a queued request without admission: an already-admitted waiter that a same-boot restart finds in the
// database, whatever the host looks like now (R3-4).
func (w *world) restore(id string, n policy.Need, timeoutS, maxHoldS *int) {
	w.t.Helper()
	w.seq++
	q := policy.Queued{
		ID: id, Seq: w.seq, Need: n, WaitTimeoutS: timeoutS,
		Folded: map[contractv1.WaitReason]int64{}, MarkMs: w.now,
	}
	if maxHoldS != nil && !setQueuedMaxHold(&q, maxHoldS) {
		w.t.Fatalf("policy.Queued has no field MaxHoldS *int; a slots grant needs it for the gpu_held eta (R3-6)")
	}
	w.s.Queued = append(w.s.Queued, q)
	w.enq[id] = w.now
}

// queuedMaxHold reads policy.Queued.MaxHoldS (amendment 2c, R3-6) by reflection, so that this package compiles
// before the field exists. ok = false when there is no field MaxHoldS of type *int.
func queuedMaxHold(q policy.Queued) (*int, bool) {
	f := reflect.ValueOf(q).FieldByName("MaxHoldS")
	if !f.IsValid() || f.Type() != reflect.TypeFor[*int]() {
		return nil, false
	}
	v, _ := f.Interface().(*int)
	return v, true
}

func setQueuedMaxHold(q *policy.Queued, v *int) bool {
	f := reflect.ValueOf(q).Elem().FieldByName("MaxHoldS")
	if !f.IsValid() || f.Type() != reflect.TypeFor[*int]() || !f.CanSet() {
		return false
	}
	f.Set(reflect.ValueOf(v))
	return true
}

// chargedFrom is the charged row a queued lease becomes when it is granted now; it keeps its max_hold_s.
func (w *world) chargedFrom(q policy.Queued) policy.Charged {
	mh, _ := queuedMaxHold(q)
	if mh != nil {
		mh = ptr(*mh)
	}
	return policy.Charged{ID: q.ID, Seq: q.Seq, Need: q.Need, GrantedMs: w.now, MaxHoldS: mh}
}

// at moves the clock without running any pass (the daemon is down, or the test runs the next pass itself).
func (w *world) at(t int64) {
	w.t.Helper()
	if t < w.now {
		w.t.Fatalf("clock moved back from %d to %d", w.now, t)
	}
	w.now = t
}

// advance runs every timer pass the policy asked for up to and including t, then sets the clock to t.
func (w *world) advance(t int64) {
	w.t.Helper()
	for w.last.NextMs != 0 && w.last.NextMs <= t {
		w.at(w.last.NextMs)
		w.pass()
	}
	w.at(t)
}

// pass runs policy.Pass on a copy of the snapshot, checks determinism, purity and the documented policy rules, and applies it.
func (w *world) pass() policy.Decisions {
	w.t.Helper()
	before := cloneSnapshot(w.s)
	in := cloneSnapshot(w.s)
	d := policy.Pass(in, w.now)
	if !reflect.DeepEqual(in, before) {
		w.t.Fatalf("t=%d: Pass modified its input snapshot (NFR-5: pure function)", w.now)
	}
	shuffled := cloneSnapshot(w.s)
	w.rng.Shuffle(len(shuffled.Queued), func(i, j int) { shuffled.Queued[i], shuffled.Queued[j] = shuffled.Queued[j], shuffled.Queued[i] })
	w.rng.Shuffle(len(shuffled.Charged), func(i, j int) { shuffled.Charged[i], shuffled.Charged[j] = shuffled.Charged[j], shuffled.Charged[i] })
	if d2 := policy.Pass(shuffled, w.now); !reflect.DeepEqual(normalize(d), normalize(d2)) {
		w.t.Fatalf("t=%d: Pass is not deterministic: the same snapshot in another slice order gave\n%+v\nthen\n%+v (NFR-5)",
			w.now, d, d2)
	}
	checkPass(w.t, before, w.now, d)
	w.apply(d)
	w.checkIdempotent()
	return d
}

// checkIdempotent: once a pass is applied, a second pass at the same instant with no other input change decides
// nothing: no timeout, grant or pick, and no published wait change. This is what makes the attribution independent
// of the pass cadence (FR-39) and the wait status a pure function of the snapshot (docs/SPEC.md FR-39): every wait
// status a pass publishes is computed on the state after that pass's grants and pick.
func (w *world) checkIdempotent() {
	w.t.Helper()
	again := policy.Pass(cloneSnapshot(w.s), w.now)
	var changed []string
	for _, wt := range again.Waits {
		if wt.Changed {
			changed = append(changed, wt.LeaseID+" "+digest(wt.Reasons))
		}
	}
	if len(again.TimedOut) > 0 || len(again.Granted) > 0 || again.Prepare != "" || len(changed) > 0 {
		w.t.Errorf("t=%d: a second pass at the same instant still decided something (timed out %v, granted %v, "+
			"picked %q, changed %v): wait statuses must be computed on the state after the pass (FR-35, FR-39)",
			w.now, exitIDs(again.TimedOut), exitIDs(again.Granted), again.Prepare, changed)
	}
}

func exitIDs(xs []policy.Exit) []string {
	var out []string
	for _, x := range xs {
		out = append(out, x.LeaseID)
	}
	return out
}

// checkFoldShape: a fold is never negative, and a fold that adds time always names its reason: the lease_waits
// row needs one (R3-7). It is applied to every fold the policy returns, applied by the writer or not.
func (w *world) checkFoldShape(where, id string, f policy.Fold) {
	w.t.Helper()
	if f.Ms < 0 {
		w.t.Errorf("t=%d: %s fold of %s is %d ms < 0", w.now, where, id, f.Ms)
	}
	if f.Ms > 0 && f.Reason == "" {
		w.t.Errorf("t=%d: %s fold of %s adds %d ms under an empty reason, which lease_waits cannot store (R3-7)",
			w.now, where, id, f.Ms)
	}
}

func (w *world) checkFoldRule(where, id string, q policy.Queued, f policy.Fold) {
	w.t.Helper()
	w.checkFoldShape(where, id, f)
	if want := w.now - q.MarkMs; f.Ms != want {
		w.t.Errorf("t=%d: %s fold of %s = %d ms, want now − mark = %d (FR-39)", w.now, where, id, f.Ms, want)
	}
	if f.Ms > 0 {
		if len(q.Published) == 0 {
			w.t.Errorf("t=%d: %s folds %d ms for %s, which never had a published wait", w.now, where, f.Ms, id)
		} else if f.Reason != q.Published[0].Reason {
			w.t.Errorf("t=%d: %s folds %s under %s, want the previous primary reason %s (FR-39)",
				w.now, where, id, f.Reason, q.Published[0].Reason)
		}
	}
}

func addFold(m map[contractv1.WaitReason]int64, f policy.Fold) {
	if f.Ms > 0 {
		m[f.Reason] += f.Ms
	}
}

// leave removes a lease from the queue after its exit fold and records how it ended.
func (w *world) leave(id, how string, f policy.Fold, wait []policy.Reason) policy.Queued {
	w.t.Helper()
	i := w.queuedIndex(id)
	q := w.s.Queued[i]
	folded := maps.Clone(q.Folded)
	addFold(folded, f)
	e := ended{how: how, at: w.now, folded: folded, wait: wait}
	if how != "cancelled-reset" { // a reset cancels with the folded totals only (FR-61); every other exit conserves
		if got, want := e.waited(), w.now-w.enq[id]; got != want {
			w.t.Errorf("t=%d: %s leaves the queue with Σ wait_ms_by_reason = %d, want its whole queued time %d "+
				"(waited_ms = Σ wait_ms_by_reason, FR-39)", w.now, id, got, want)
		}
	}
	w.ended[id] = e
	w.s.Queued = slices.Delete(w.s.Queued, i, i+1)
	return q
}

func (w *world) apply(d policy.Decisions) {
	w.t.Helper()
	for _, x := range d.TimedOut {
		w.checkFoldRule("timeout", x.LeaseID, *w.queued(x.LeaseID), x.Fold)
		w.leave(x.LeaseID, "timed_out", x.Fold, x.Wait)
	}
	for _, x := range d.Granted {
		w.checkFoldRule("grant", x.LeaseID, *w.queued(x.LeaseID), x.Fold)
		q := w.leave(x.LeaseID, "granted", x.Fold, nil)
		w.charge(w.chargedFrom(q))
	}
	for _, wt := range d.Waits {
		w.checkFoldShape("wait", wt.LeaseID, wt.Fold)
		if !wt.Changed {
			continue
		}
		q := w.queued(wt.LeaseID)
		w.checkFoldRule("wait change", wt.LeaseID, *q, wt.Fold)
		addFold(q.Folded, wt.Fold)
		q.MarkMs = w.now
		q.Published = cloneReasons(wt.Reasons)
	}
	if d.Prepare != "" {
		if q := w.queued(d.Prepare); w.picked[d.Prepare] && q.WaitTimeoutS != nil && *q.WaitTimeoutS == 0 {
			w.t.Errorf("t=%d: try-once %s was picked for a second preparation (S-8d, R3-2: never prepared twice)",
				w.now, d.Prepare)
		}
		w.s.Preparing = &policy.Preparation{LeaseID: d.Prepare, StartedMs: w.now}
		w.picked[d.Prepare] = true
	}
	w.last = d
}

// prepDone ends the preparation in flight (cgroup mode). ok = the slice was made and verified: the writer rechecks
// class not paused and fit (FR-49) and commits the grant with its exit fold; otherwise the request waits
// enforcement_unavailable and its next attempt is after 5 s. A pass runs in the same tick (FR-34).
func (w *world) prepDone(ok bool) policy.Decisions {
	w.t.Helper()
	w.prepEnd(ok)
	return w.pass()
}

// prepEnd commits the end of the preparation in flight without running a pass: the writer stalls after the commit
// and its next pass comes later (R3-2).
func (w *world) prepEnd(ok bool) {
	w.t.Helper()
	if w.s.Preparing == nil {
		w.t.Fatalf("t=%d: no preparation in flight", w.now)
	}
	id := w.s.Preparing.LeaseID
	w.s.Preparing = nil
	q := w.queued(id)
	switch {
	case ok && w.recheckFits(*q):
		f := policy.ExitFold(cloneQueued(*q), w.now)
		w.checkFoldRule("grant commit", id, *q, f)
		moved := w.leave(id, "granted", f, nil)
		w.charge(w.chargedFrom(moved))
	case ok:
		// The recheck failed: no grant, the lease stays queued (FR-49).
	default:
		q.RetryAtMs = w.now + retryAfterMs
	}
}

func (w *world) recheckFits(q policy.Queued) bool {
	if w.s.Paused[q.Need.Class] {
		return false
	}
	var cpu int
	var mem int64
	for _, c := range w.s.Charged {
		cpu += c.Need.CPU
		mem += c.Need.MemMiB
		if c.Need.GPU && q.Need.GPU {
			return false
		}
	}
	return (q.Need.CPU == 0 || cpu+q.Need.CPU <= w.s.CPUCapacity) && (q.Need.MemMiB == 0 || mem+q.Need.MemMiB <= w.s.MemBudgetMiB)
}

// release ends a charged lease (client release, session end; slots mode or an empty slice) and runs the pass.
func (w *world) release(id string) policy.Decisions {
	w.t.Helper()
	i := slices.IndexFunc(w.s.Charged, func(c policy.Charged) bool { return c.ID == id })
	if i < 0 {
		w.t.Fatalf("t=%d: %s is not charged", w.now, id)
	}
	w.s.MemAvailableMiB += w.s.Charged[i].Need.MemMiB
	w.s.Charged = slices.Delete(w.s.Charged, i, i+1)
	return w.pass()
}

// charge adds a granted lease. Its processes start and use their declared memory, so the next MemAvailable
// reading is lower by that much (the per-pass reduction of docs/SPEC.md FR-43, then holds across passes too).
func (w *world) charge(c policy.Charged) {
	w.s.Charged = append(w.s.Charged, c)
	w.s.MemAvailableMiB -= c.Need.MemMiB
}

// cancel ends a queued lease by client release (queued → cancelled(client_cancel)), with its exit fold.
func (w *world) cancel(id string) policy.Decisions {
	w.t.Helper()
	q := w.queued(id)
	if w.s.Preparing != nil && w.s.Preparing.LeaseID == id {
		w.s.Preparing = nil // the recheck at the end of its preparation will fail (FR-49, S-3d)
	}
	f := policy.ExitFold(cloneQueued(*q), w.now)
	w.checkFoldRule("cancel", id, *q, f)
	w.leave(id, "cancelled", f, nil)
	return w.pass()
}

// restart is reclaim phase A at the current clock (docs/ARCHITECTURE.md §7): the in-memory preparation is gone, policy.Recover
// folds each queued lease's crash interval (same boot) or cancels it (reset), and in cgroup mode grants then wait
// for phase B. The first pass after phase A runs at once (S-14 step 3).
func (w *world) restart(reset bool) policy.Decisions {
	w.t.Helper()
	w.s.Preparing = nil
	in := make([]policy.Queued, len(w.s.Queued))
	for i, q := range w.s.Queued {
		in[i] = cloneQueued(q)
	}
	rs := policy.Recover(in, w.now, reset)
	if len(rs) != len(w.s.Queued) {
		w.t.Fatalf("t=%d: Recover returned %d results for %d queued leases", w.now, len(rs), len(w.s.Queued))
	}
	for _, r := range rs {
		q := w.queued(r.LeaseID)
		w.checkFoldShape("recover", r.LeaseID, r.Fold)
		switch {
		case reset:
			if !r.Cancel || r.Fold.Ms != 0 {
				w.t.Errorf("t=%d: Recover after a reset gave %s %+v, want cancel with nothing folded (FR-39 crash interval, FR-61)",
					w.now, r.LeaseID, r)
			}
		default:
			want := policy.Fold{Reason: contractv1.WaitReasonDaemonRecovering, Ms: w.now - q.MarkMs}
			if r.Cancel || r.Fold != want {
				w.t.Errorf("t=%d: Recover in the same boot gave %s %+v, want fold %+v and no cancel (FR-39, V-12)",
					w.now, r.LeaseID, r, want)
			}
		}
	}
	if reset {
		for _, r := range rs {
			w.leave(r.LeaseID, "cancelled-reset", policy.Fold{}, nil)
		}
		for _, c := range w.s.Charged {
			w.s.MemAvailableMiB += c.Need.MemMiB // every unit died with the reset
		}
		w.s.Charged = nil
	} else {
		for _, r := range rs {
			q := w.queued(r.LeaseID)
			addFold(q.Folded, r.Fold)
			q.MarkMs = w.now
		}
	}
	w.s.Recovering = w.s.Mode == contractv1.ModeCgroup
	return w.pass()
}

// phaseB is reclaim phase B committing (cgroup mode): grants no longer wait daemon_recovering.
func (w *world) phaseB() policy.Decisions {
	w.s.Recovering = false
	return w.pass()
}

// waitOf returns the last wait decision for a lease still queued.
func (w *world) waitOf(id string) policy.Wait {
	w.t.Helper()
	for _, wt := range w.last.Waits {
		if wt.LeaseID == id {
			return wt
		}
	}
	w.t.Fatalf("t=%d: no wait for %s in the last pass", w.now, id)
	return policy.Wait{}
}

func (w *world) endOf(id string) ended {
	w.t.Helper()
	e, ok := w.ended[id]
	if !ok {
		w.t.Fatalf("t=%d: %s has not left the queue", w.now, id)
	}
	return e
}

// ---- copies, digests, normal forms ----

func cloneReasons(rs []policy.Reason) []policy.Reason {
	if rs == nil {
		return nil
	}
	out := make([]policy.Reason, len(rs))
	for i, r := range rs {
		out[i] = r
		if r.Resource != nil {
			out[i].Resource = ptr(*r.Resource)
		}
		if r.ShortBy != nil {
			out[i].ShortBy = ptr(*r.ShortBy)
		}
		if r.EtaMs != nil {
			out[i].EtaMs = ptr(*r.EtaMs)
		}
		if r.BlockedBy != nil {
			out[i].BlockedBy = slices.Clone(r.BlockedBy)
		}
	}
	return out
}

func cloneQueued(q policy.Queued) policy.Queued {
	out := q
	if q.WaitTimeoutS != nil {
		out.WaitTimeoutS = ptr(*q.WaitTimeoutS)
	}
	if q.Folded != nil {
		out.Folded = maps.Clone(q.Folded)
	}
	out.Published = cloneReasons(q.Published)
	if mh, ok := queuedMaxHold(q); ok && mh != nil {
		setQueuedMaxHold(&out, ptr(*mh))
	}
	return out
}

func cloneSnapshot(s policy.Snapshot) policy.Snapshot {
	out := s
	if s.Paused != nil {
		out.Paused = maps.Clone(s.Paused)
	}
	if s.Preparing != nil {
		out.Preparing = ptr(*s.Preparing)
	}
	if s.Charged != nil {
		out.Charged = make([]policy.Charged, len(s.Charged))
		for i, c := range s.Charged {
			out.Charged[i] = c
			if c.MaxHoldS != nil {
				out.Charged[i].MaxHoldS = ptr(*c.MaxHoldS)
			}
		}
	}
	if s.Queued != nil {
		out.Queued = make([]policy.Queued, len(s.Queued))
		for i, q := range s.Queued {
			out.Queued[i] = cloneQueued(q)
		}
	}
	return out
}

// normalize makes empty and nil slices compare equal in decisions.
func normalize(d policy.Decisions) policy.Decisions {
	normReasons := func(rs []policy.Reason) []policy.Reason {
		if len(rs) == 0 {
			return nil
		}
		out := cloneReasons(rs)
		for i := range out {
			if len(out[i].BlockedBy) == 0 {
				out[i].BlockedBy = nil
			}
		}
		return out
	}
	normExits := func(xs []policy.Exit) []policy.Exit {
		if len(xs) == 0 {
			return nil
		}
		out := slices.Clone(xs)
		for i := range out {
			out[i].Wait = normReasons(out[i].Wait)
		}
		return out
	}
	d.TimedOut = normExits(d.TimedOut)
	d.Granted = normExits(d.Granted)
	if len(d.Waits) == 0 {
		d.Waits = nil
	} else {
		d.Waits = slices.Clone(d.Waits)
		for i := range d.Waits {
			d.Waits[i].Reasons = normReasons(d.Waits[i].Reasons)
		}
	}
	return d
}

// digest is (reason, resource, blocked_by) of every reason, in order: what decides a published change (FR-36).
func digest(rs []policy.Reason) string {
	var b strings.Builder
	for _, r := range rs {
		res := "null"
		if r.Resource != nil {
			res = string(*r.Resource)
		}
		fmt.Fprintf(&b, "%s/%s/%s;", r.Reason, res, strings.Join(r.BlockedBy, ","))
	}
	return b.String()
}

// show renders a reason with its pointer fields as values, for failure messages.
func show(r policy.Reason) string {
	return fmt.Sprintf("{%s resource=%s short_by=%s blocked_by=%v eta=%s}",
		r.Reason, resName(r.Resource), showN(r.ShortBy), r.BlockedBy, showN(r.EtaMs))
}

func showAll(rs []policy.Reason) string {
	parts := make([]string, len(rs))
	for i, r := range rs {
		parts[i] = show(r)
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func showN(p *int64) string {
	if p == nil {
		return "null"
	}
	return fmt.Sprint(*p)
}

func hasReason(rs []policy.Reason, reason contractv1.WaitReason) (policy.Reason, bool) {
	for _, r := range rs {
		if r.Reason == reason {
			return r, true
		}
	}
	return policy.Reason{}, false
}

func reasonNames(rs []policy.Reason) []contractv1.WaitReason {
	var out []contractv1.WaitReason
	for _, r := range rs {
		out = append(out, r.Reason)
	}
	return out
}

// queueOrder sorts leases by class rank, then seq (docs/SPEC.md FR-30).
func queueOrder(qs []policy.Queued) []policy.Queued {
	out := slices.Clone(qs)
	slices.SortFunc(out, func(a, b policy.Queued) int {
		if ra, rb := classRank[a.Need.Class], classRank[b.Need.Class]; ra != rb {
			return ra - rb
		}
		return int(a.Seq - b.Seq)
	})
	return out
}

func waitedOf(q policy.Queued, now int64) int64 {
	sum := now - q.MarkMs
	for _, v := range q.Folded {
		sum += v
	}
	return sum
}
