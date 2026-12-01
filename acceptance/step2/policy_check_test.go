package acceptance_test

// checkPass verifies one policy.Pass against the scheduling and preparation rules, given the snapshot it got. It is
// the property oracle: it never re-implements the pass, it checks implications that every correct pass
// satisfies. "Post" state = charged leases + the lease in preparation (before or picked now) + this pass's grants.
//
// Interpretations pinned here (the step-2 pinned rules):
//   - a lease needs a kind when its amount is > 0 (GPU: exclusive); kinds it does not need are never checked;
//   - paused classes are skipped by the walk and reserve nothing; every other tenant-eligible queued interactive request
//     reserves every kind it needs, and a request that does not fit reserves the kinds it does not fit on;
//     a request in its 5 s retry follows the same rule: it is not eligible, and it reserves only what that rule
//     says (amendment 2c, R3-1);
//   - the GPU fits only on a host that has one (amendment 2c, R3-4);
//   - the lease in preparation counts as charged in every pass.

import (
	"slices"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/policy"
)

type postState struct {
	s          policy.Snapshot
	now        int64
	prepID     string // lease in preparation after the pass ("" none)
	fresh      []policy.Queued
	cpu        int
	mem        int64
	gpuHolders []string
	availLow   int64 // MemAvailable minus every grant of this pass and the preparing lease: the lowest reading
	interCount map[string]int
	seqOf      map[string]int64
}

func needsKind(n policy.Need, k contractv1.Resource) bool {
	switch k {
	case contractv1.ResourceCPU:
		return n.CPU > 0
	case contractv1.ResourceMem:
		return n.MemMiB > 0
	case contractv1.ResourceGPU:
		return n.GPU
	}
	return false
}

var kinds = []contractv1.Resource{contractv1.ResourceCPU, contractv1.ResourceMem, contractv1.ResourceGPU}

func (p *postState) fitsKind(n policy.Need, k contractv1.Resource) bool {
	switch k {
	case contractv1.ResourceCPU:
		return n.CPU <= p.s.CPUCapacity-p.cpu
	case contractv1.ResourceMem:
		return n.MemMiB <= p.s.MemBudgetMiB-p.mem && p.availLow-n.MemMiB >= p.s.MemLiveFloorMiB
	case contractv1.ResourceGPU:
		lockDelay := p.s.Mode == contractv1.ModeSlots && p.now < p.s.GPULockDelayUntilMs
		return p.s.HasGPU && len(p.gpuHolders) == 0 && !lockDelay
	}
	return false
}

func (p *postState) fits(n policy.Need) bool {
	for _, k := range kinds {
		if needsKind(n, k) && !p.fitsKind(n, k) {
			return false
		}
	}
	return true
}

func (p *postState) tenantLimited(n policy.Need) bool {
	return n.Class == contractv1.ClassInteractive && p.interCount[string(n.Tenant)] >= p.s.InteractiveMaxPerTenant
}

// reservedBefore returns the kinds reserved by requests ordered before q that did not leave with a grant or a pick:
// interactive requests reserve every kind they need, others the kinds they do not fit on. A request in its 5 s
// retry wait is no exception (R3-1). Paused classes reserve nothing.
func (p *postState) reservedBefore(order []policy.Queued, q policy.Queued) map[contractv1.Resource][]string {
	out := map[contractv1.Resource][]string{}
	for _, x := range order {
		if x.ID == q.ID {
			break
		}
		if x.ID == p.prepID || slices.ContainsFunc(p.fresh, func(f policy.Queued) bool { return f.ID == x.ID }) {
			continue
		}
		if p.s.Paused[x.Need.Class] || p.tenantLimited(x.Need) {
			continue
		}
		all := x.Need.Class == contractv1.ClassInteractive
		for _, k := range kinds {
			if needsKind(x.Need, k) && (all || !p.fitsKind(x.Need, k)) {
				out[k] = append(out[k], x.ID)
			}
		}
	}
	return out
}

// blocked: the oracle's reason why q may stay queued in a pass that granted or picked something after it.
func (p *postState) blocked(order []policy.Queued, q policy.Queued) bool {
	if p.s.Paused[q.Need.Class] || p.s.Recovering || (p.s.Mode == contractv1.ModeCgroup && p.s.EnforcementDown) ||
		p.now < q.RetryAtMs || p.tenantLimited(q.Need) || !p.fits(q.Need) {
		return true
	}
	reserved := p.reservedBefore(order, q)
	for _, k := range kinds {
		if needsKind(q.Need, k) && len(reserved[k]) > 0 {
			return true
		}
	}
	return false
}

func checkPass(t testing.TB, s policy.Snapshot, now int64, d policy.Decisions) {
	t.Helper()
	fail := func(format string, args ...any) {
		t.Helper()
		t.Errorf("t=%d: "+format, append([]any{now}, args...)...)
	}
	byID := map[string]policy.Queued{}
	order := queueOrder(s.Queued)
	pos := map[string]int{}
	for i, q := range order {
		byID[q.ID] = q
		pos[q.ID] = i
	}
	p := &postState{s: s, now: now, interCount: map[string]int{}, seqOf: map[string]int64{}}
	for _, c := range s.Charged {
		p.seqOf[c.ID] = c.Seq
	}
	for _, q := range s.Queued {
		p.seqOf[q.ID] = q.Seq
	}
	prePrep := ""
	if s.Preparing != nil {
		prePrep = s.Preparing.LeaseID
	}

	// 1. Every queued lease gets exactly one decision; decisions name only queued leases.
	seen := map[string]string{}
	note := func(id, where string) {
		if _, ok := byID[id]; !ok {
			fail("%s names %s, which is not queued", where, id)
			return
		}
		if prev, dup := seen[id]; dup {
			fail("%s is in both %s and %s", id, prev, where)
		}
		seen[id] = where
	}
	for _, x := range d.TimedOut {
		note(x.LeaseID, "TimedOut")
	}
	for _, x := range d.Granted {
		note(x.LeaseID, "Granted")
	}
	for _, wt := range d.Waits {
		note(wt.LeaseID, "Waits")
	}
	for id := range byID {
		if _, ok := seen[id]; !ok {
			fail("queued lease %s got no decision (every queued lease is timed out, granted or has a wait)", id)
		}
	}
	inOrder := func(list string, ids []string) {
		for i := 1; i < len(ids); i++ {
			if pos[ids[i-1]] > pos[ids[i]] {
				fail("%s is not in queue order (class rank, then seq; FR-30): %v", list, ids)
				return
			}
		}
	}
	var timedIDs, grantedIDs, waitIDs []string
	for _, x := range d.TimedOut {
		timedIDs = append(timedIDs, x.LeaseID)
	}
	for _, x := range d.Granted {
		grantedIDs = append(grantedIDs, x.LeaseID)
	}
	for _, wt := range d.Waits {
		waitIDs = append(waitIDs, wt.LeaseID)
	}
	inOrder("TimedOut", timedIDs)
	inOrder("Granted", grantedIDs)
	inOrder("Waits", waitIDs)

	// 2. Mode, preparation and recovery rules.
	switch s.Mode {
	case contractv1.ModeSlots:
		if d.Prepare != "" {
			fail("slots mode picked %s for preparation; slots mode grants in the pass", d.Prepare)
		}
	case contractv1.ModeCgroup:
		if len(d.Granted) > 0 {
			fail("cgroup mode granted %v in the pass; cgroup mode picks one preparation (FR-49)", grantedIDs)
		}
	}
	if prePrep != "" && d.Prepare != "" {
		fail("picked %s while %s is still being prepared (one preparation at a time, FR-49)", d.Prepare, prePrep)
	}
	if (s.Recovering || (s.Mode == contractv1.ModeCgroup && s.EnforcementDown)) && (d.Prepare != "" || len(d.Granted) > 0) {
		fail("granted or picked while recovering or with enforcement down (FR-63, FR-77)")
	}
	if d.Prepare != "" {
		if seen[d.Prepare] != "Waits" {
			fail("the picked lease %s must stay queued with a wait", d.Prepare)
		}
		if now < byID[d.Prepare].RetryAtMs {
			fail("picked %s before its retry time %d (FR-48: next attempt after 5 s)", d.Prepare, byID[d.Prepare].RetryAtMs)
		}
		if pq := byID[d.Prepare]; pq.WaitTimeoutS != nil && *pq.WaitTimeoutS == 0 && pq.RetryAtMs != 0 {
			fail("picked try-once %s again after its own preparation failed (S-8d, R3-2: a try-once lease is never "+
				"prepared twice)", d.Prepare)
		}
	}
	p.prepID = prePrep
	if d.Prepare != "" {
		p.prepID = d.Prepare
	}

	// 3. Post state.
	for _, x := range d.Granted {
		p.fresh = append(p.fresh, byID[x.LeaseID])
	}
	if d.Prepare != "" {
		p.fresh = append(p.fresh, byID[d.Prepare])
	}
	for _, c := range s.Charged {
		p.cpu += c.Need.CPU
		p.mem += c.Need.MemMiB
		if c.Need.GPU {
			p.gpuHolders = append(p.gpuHolders, c.ID)
		}
		if c.Need.Class == contractv1.ClassInteractive {
			p.interCount[string(c.Need.Tenant)]++
		}
	}
	preInter := map[string]int{}
	for k, v := range p.interCount {
		preInter[k] = v
	}
	extra := slices.Clone(p.fresh)
	if prePrep != "" {
		extra = append(extra, byID[prePrep])
		if byID[prePrep].Need.Class == contractv1.ClassInteractive {
			preInter[string(byID[prePrep].Need.Tenant)]++
		}
	}
	p.availLow = s.MemAvailableMiB
	var freshMem int64
	freshNeedsMem := false
	for _, q := range extra {
		p.cpu += q.Need.CPU
		p.mem += q.Need.MemMiB
		p.availLow -= q.Need.MemMiB
		if q.Need.GPU {
			p.gpuHolders = append(p.gpuHolders, q.ID)
		}
		if q.Need.Class == contractv1.ClassInteractive {
			p.interCount[string(q.Need.Tenant)]++
		}
	}
	for _, q := range p.fresh {
		freshMem += q.Need.MemMiB
		freshNeedsMem = freshNeedsMem || q.Need.MemMiB > 0
	}

	// 4. Capacity (Σ charged ≤ capacity, at most one GPU holder).
	freshCPU, freshGPU := false, 0
	for _, q := range p.fresh {
		freshCPU = freshCPU || q.Need.CPU > 0
		if q.Need.GPU {
			freshGPU++
		}
	}
	if freshCPU && p.cpu > s.CPUCapacity {
		fail("Σ charged cpu = %d > C = %d after granting %v", p.cpu, s.CPUCapacity, idsOf(p.fresh))
	}
	if freshNeedsMem && p.mem > s.MemBudgetMiB {
		fail("Σ charged mem = %d > B = %d after granting %v", p.mem, s.MemBudgetMiB, idsOf(p.fresh))
	}
	if freshNeedsMem && s.MemAvailableMiB-freshMem < s.MemLiveFloorMiB {
		fail("MemAvailable %d − Σ granted mem %d < mem_live_floor %d (FR-43)", s.MemAvailableMiB, freshMem, s.MemLiveFloorMiB)
	}
	if freshGPU > 0 && len(p.gpuHolders) != 1 {
		fail("GPU granted while held: holders after the pass %v (FR-50: at most one GPU holder)", p.gpuHolders)
	}
	if freshGPU > 0 && !s.HasGPU {
		fail("GPU granted or picked on a host without a GPU (FR-35 fit; R3-4)")
	}
	for _, q := range p.fresh {
		if s.Paused[q.Need.Class] {
			fail("granted or picked %s of paused class %s (FR-70)", q.ID, q.Need.Class)
		}
		if q.Need.Class == contractv1.ClassInteractive && p.interCount[string(q.Need.Tenant)] > s.InteractiveMaxPerTenant {
			fail("granted %s: tenant %s now holds %d interactive leases > interactive_max_per_tenant %d (FR-37)",
				q.ID, q.Need.Tenant, p.interCount[string(q.Need.Tenant)], s.InteractiveMaxPerTenant)
		}
		if q.Need.GPU && s.Mode == contractv1.ModeSlots && now < s.GPULockDelayUntilMs {
			fail("granted GPU lease %s during the slots-mode lock delay (FR-51)", q.ID)
		}
	}

	// 5. Timeouts before picks: a due lease is timed out; a lease in its own preparation never is.
	for _, q := range order {
		if q.ID == prePrep || q.ID == d.Prepare || q.WaitTimeoutS == nil {
			continue
		}
		waited := waitedOf(q, now)
		limit := int64(*q.WaitTimeoutS) * 1000
		if *q.WaitTimeoutS == 0 {
			limit = tryOnceBoundMs
		}
		if waited >= limit && seen[q.ID] != "TimedOut" {
			fail("%s has waited %d ms ≥ %d ms and is not timed out (%s)", q.ID, waited, limit, seen[q.ID])
		}
		if *q.WaitTimeoutS == 0 && q.RetryAtMs != 0 && seen[q.ID] != "TimedOut" {
			fail("try-once %s failed its own preparation (retry at %d) and is not timed out (%s); its own preparation "+
				"decided it, whether or not the retry time has passed (S-8d, R3-2)", q.ID, q.RetryAtMs, seen[q.ID])
		}
	}
	for _, x := range d.TimedOut {
		q := byID[x.LeaseID]
		if q.ID == prePrep {
			fail("%s was timed out during its own preparation (FR-14: never)", q.ID)
		}
		if q.WaitTimeoutS == nil {
			fail("%s has no wait timeout and was timed out", q.ID)
			continue
		}
		waited := waitedOf(q, now)
		if len(x.Wait) == 0 {
			fail("timed-out %s keeps no wait status (FR-14: it keeps its last wait)", q.ID)
		} else {
			checkReasons(t, now, "kept wait of "+q.ID, x.Wait, p.seqOf, q.Published)
		}
		// R3-5: a deadline timeout keeps the blocker it had when the timeout was decided, which is before this
		// pass's grants and pick; a lease granted or picked in this pass is never its holder-type blocker (every
		// reason but reserved_for_earlier, whose blocker is an earlier queued request). A try-once request ended
		// before 10 s is decided by the walk, after the grants ordered before it.
		limit := int64(*q.WaitTimeoutS) * 1000
		if *q.WaitTimeoutS == 0 {
			limit = tryOnceBoundMs
		}
		for _, r := range x.Wait {
			if waited < limit {
				break
			}
			if r.Reason == contractv1.WaitReasonReservedForEarlier {
				continue
			}
			for _, id := range r.BlockedBy {
				if slices.ContainsFunc(p.fresh, func(f policy.Queued) bool { return f.ID == id }) {
					fail("timed-out %s keeps %s blocked_by %s, which was granted or picked in this same pass; the "+
						"timeout is decided before the grants (R3-5)", q.ID, r.Reason, id)
				}
			}
		}
		switch t0 := *q.WaitTimeoutS; {
		case t0 > 0 && waited < int64(t0)*1000:
			fail("%s timed out after %d ms, before its %d s timeout", q.ID, waited, t0)
		case t0 == 0 && waited < tryOnceBoundMs:
			other := slices.ContainsFunc(x.Wait, func(r policy.Reason) bool { return r.Reason != contractv1.WaitReasonGrantPreparing })
			if !other {
				fail("try-once %s timed out at %d ms with only grant_preparing (FR-14: it waits behind a preparation up to 10 s)", q.ID, waited)
			}
		}
	}
	for _, x := range d.Granted {
		q := byID[x.LeaseID]
		if q.WaitTimeoutS != nil && *q.WaitTimeoutS > 0 && waitedOf(q, now) >= int64(*q.WaitTimeoutS)*1000 {
			fail("%s was granted although its timeout was due (timeouts are evaluated before picks)", q.ID)
		}
	}

	// 6. Wait statuses: well-formed, consistent with Changed, sound against the post state.
	for _, wt := range d.Waits {
		q := byID[wt.LeaseID]
		ownPrep := q.ID == p.prepID
		checkReasons(t, now, "wait of "+q.ID, wt.Reasons, p.seqOf, nil)
		if wt.Changed != (digest(wt.Reasons) != digest(q.Published)) {
			fail("%s: Changed = %v, but the digest went from %q to %q (FR-36)", q.ID, wt.Changed, digest(q.Published), digest(wt.Reasons))
		}
		has := func(r contractv1.WaitReason) bool { _, ok := hasReason(wt.Reasons, r); return ok }
		if ownPrep {
			if r, ok := hasReason(wt.Reasons, contractv1.WaitReasonGrantPreparing); !ok || len(r.BlockedBy) != 0 {
				fail("%s is being prepared and must wait grant_preparing with blocked_by=[] (docs/ARCHITECTURE.md §5): %s", q.ID, showAll(wt.Reasons))
			}
			continue
		}
		if has(contractv1.WaitReasonClassPaused) != s.Paused[q.Need.Class] {
			fail("%s: class_paused listed = %v, class %s paused = %v (FR-70)", q.ID, has(contractv1.WaitReasonClassPaused), q.Need.Class, s.Paused[q.Need.Class])
		}
		if has(contractv1.WaitReasonDaemonRecovering) != s.Recovering {
			fail("%s: daemon_recovering listed = %v, recovering = %v (FR-63)", q.ID, has(contractv1.WaitReasonDaemonRecovering), s.Recovering)
		}
		enf := (s.Mode == contractv1.ModeCgroup && s.EnforcementDown) || now < q.RetryAtMs
		if has(contractv1.WaitReasonEnforcementUnavailable) != enf {
			fail("%s: enforcement_unavailable listed = %v, want %v (FR-48, FR-77)", q.ID, has(contractv1.WaitReasonEnforcementUnavailable), enf)
		}
		if q.Need.Class == contractv1.ClassInteractive && preInter[string(q.Need.Tenant)] >= s.InteractiveMaxPerTenant && !has(contractv1.WaitReasonInteractiveTenantLimit) {
			fail("%s: tenant at interactive_max_per_tenant but no interactive_tenant_limit (FR-37)", q.ID)
		}
		if q.WaitTimeoutS != nil && *q.WaitTimeoutS == 0 {
			for _, r := range wt.Reasons {
				if r.Reason != contractv1.WaitReasonGrantPreparing {
					fail("try-once %s stays queued with reason %s; it must end timed_out in that pass (FR-14)", q.ID, r.Reason)
				}
			}
		}
		for _, r := range wt.Reasons {
			switch r.Reason {
			case contractv1.WaitReasonInteractiveTenantLimit:
				if !p.tenantLimited(q.Need) {
					fail("%s: interactive_tenant_limit, but its tenant holds %d interactive leases (max %d)", q.ID, p.interCount[string(q.Need.Tenant)], s.InteractiveMaxPerTenant)
				}
			case contractv1.WaitReasonReservedForEarlier:
				if r.Resource == nil || !needsKind(q.Need, *r.Resource) || len(p.reservedBefore(order, q)[*r.Resource]) == 0 {
					fail("%s: reserved_for_earlier on %s, but no earlier request reserves that kind (FR-32)", q.ID, resName(r.Resource))
				}
			case contractv1.WaitReasonGPUHeld:
				absent := !s.HasGPU && len(p.gpuHolders) == 0 && len(r.BlockedBy) == 0 // R3-4: no device, no holder
				if !q.Need.GPU || (!absent && (len(p.gpuHolders) != 1 || !slices.Equal(r.BlockedBy, p.gpuHolders))) {
					fail("%s: gpu_held blocked_by %v, GPU holders after the pass %v, host has a GPU = %v", q.ID,
						r.BlockedBy, p.gpuHolders, s.HasGPU)
				}
				if want, known := p.gpuEta(); known && !sameN(r.EtaMs, want) {
					fail("%s: gpu_held eta = %s, want the holder's grant + max_hold_s = %s (pinned rule 8; R3-6)", q.ID,
						showN(r.EtaMs), showN(want))
				}
			case contractv1.WaitReasonGPULockDelay:
				if !q.Need.GPU || s.Mode != contractv1.ModeSlots || now >= s.GPULockDelayUntilMs {
					fail("%s: gpu_lock_delay outside a slots-mode lock delay (FR-51)", q.ID)
				}
			case contractv1.WaitReasonCPUCapacity:
				if q.Need.CPU == 0 || q.Need.CPU <= s.CPUCapacity-p.cpu {
					fail("%s: cpu_capacity, but %d tokens fit in %d free", q.ID, q.Need.CPU, s.CPUCapacity-p.cpu)
				}
			case contractv1.WaitReasonMemCapacity:
				if q.Need.MemMiB == 0 || q.Need.MemMiB <= s.MemBudgetMiB-p.mem {
					fail("%s: mem_capacity, but %d MiB fit in %d free", q.ID, q.Need.MemMiB, s.MemBudgetMiB-p.mem)
				}
			case contractv1.WaitReasonMemLiveFloor:
				if q.Need.MemMiB == 0 || p.availLow-q.Need.MemMiB >= s.MemLiveFloorMiB {
					fail("%s: mem_live_floor, but MemAvailable after this pass's grants leaves the floor intact", q.ID)
				}
			case contractv1.WaitReasonGrantPreparing:
				if p.prepID == "" || !slices.Equal(r.BlockedBy, []string{p.prepID}) {
					fail("%s: grant_preparing blocked_by %v, preparation in flight %q (FR-33)", q.ID, r.BlockedBy, p.prepID)
				}
			case contractv1.WaitReasonClassPaused, contractv1.WaitReasonDaemonRecovering, contractv1.WaitReasonEnforcementUnavailable:
				// The presence checks above cover these reasons.
			}
		}
	}

	// 7. Order ("FIFO inside a class", "no lower class granted while a higher-class head that
	// fits is waiting"): every request ordered before a grant or pick that stays queued is blocked.
	for _, r := range p.fresh {
		for _, q := range order[:pos[r.ID]] {
			if seen[q.ID] != "Waits" || q.ID == p.prepID {
				continue
			}
			if !p.blocked(order, q) {
				fail("%s (%s, seq %d) was granted or picked while %s (%s, seq %d), ordered before it, fits and needs "+
					"no reserved kind (safe first-fit in queue order, FR-30, FR-32)",
					r.ID, r.Need.Class, r.Seq, q.ID, q.Need.Class, q.Seq)
			}
			if q.Need == r.Need && q.RetryAtMs <= now {
				fail("%s was granted before the identical earlier request %s (FIFO inside a class, FR-30)", r.ID, q.ID)
			}
		}
	}

	// 7b. Reservations are respected: a grant or pick never needs a kind that an earlier request,
	// still queued and not paused, reserves for sure: every kind an interactive request needs, and every kind a
	// request does not fit on before any grant of this pass. (Requests timed out in this pass are left out.)
	pre := &postState{s: s, now: now, availLow: s.MemAvailableMiB, gpuHolders: nil}
	for _, c := range s.Charged {
		pre.cpu += c.Need.CPU
		pre.mem += c.Need.MemMiB
		if c.Need.GPU {
			pre.gpuHolders = append(pre.gpuHolders, c.ID)
		}
	}
	if prePrep != "" {
		pq := byID[prePrep]
		pre.cpu += pq.Need.CPU
		pre.mem += pq.Need.MemMiB
		pre.availLow -= pq.Need.MemMiB
		if pq.Need.GPU {
			pre.gpuHolders = append(pre.gpuHolders, pq.ID)
		}
	}
	for _, r := range p.fresh {
		for _, x := range order[:pos[r.ID]] {
			if seen[x.ID] != "Waits" || x.ID == prePrep || s.Paused[x.Need.Class] || p.tenantLimited(x.Need) {
				continue
			}
			for _, k := range kinds {
				if !needsKind(r.Need, k) || !needsKind(x.Need, k) {
					continue
				}
				if x.Need.Class == contractv1.ClassInteractive || !pre.fitsKind(x.Need, k) {
					fail("%s was granted or picked needing %s, which the earlier %s reserves (FR-32)", r.ID, k, x.ID)
				}
			}
		}
	}

	// 8. Work conservation: nothing that the oracle sees as grantable is left waiting, unless a preparation is
	// in flight or was picked now (cgroup). This holds in every pass, also while a request is in its 5 s retry
	// (R3-1): that request is not eligible, and it reserves only what pinned rule 4 says.
	if s.Mode == contractv1.ModeSlots || p.prepID == "" {
		for _, wt := range d.Waits {
			q := byID[wt.LeaseID]
			if q.ID == p.prepID {
				continue
			}
			if !p.blocked(order, q) {
				fail("%s fits, needs no reserved kind and is not paused, limited or recovering, yet stays queued with %v (FR-33)",
					q.ID, reasonNames(wt.Reasons))
			}
		}
	}

	// 9. Timers: the next time-driven change must have a pass.
	if d.NextMs != 0 && d.NextMs <= now {
		fail("NextMs = %d is not after now", d.NextMs)
	}
	due := func(at int64, why string) {
		if d.NextMs == 0 || d.NextMs > at {
			fail("NextMs = %d, but %s at %d needs a pass", d.NextMs, why, at)
		}
	}
	for _, wt := range d.Waits {
		q := byID[wt.LeaseID]
		if q.ID == p.prepID {
			continue
		}
		if q.WaitTimeoutS != nil {
			limit := int64(*q.WaitTimeoutS) * 1000
			if *q.WaitTimeoutS == 0 {
				limit = tryOnceBoundMs
			}
			due(now+limit-waitedOf(q, now), "the wait timeout of "+q.ID)
		}
		if now < q.RetryAtMs {
			due(q.RetryAtMs, "the retry time of "+q.ID)
		}
		if q.Need.GPU && s.Mode == contractv1.ModeSlots && now < s.GPULockDelayUntilMs {
			due(s.GPULockDelayUntilMs, "the end of the GPU lock delay")
		}
	}
}

func resName(r *contractv1.Resource) string {
	if r == nil {
		return "null"
	}
	return string(*r)
}

// gpuEta is the eta that gpu_held must carry: the holder's grant + max_hold_s, null without an estimate (pinned
// rule 8). A holder granted in this pass (slots mode) was granted now and takes max_hold_s from its queued row
// (R3-6). known = false when there is no single granted holder (none, or the lease in preparation).
func (p *postState) gpuEta() (*int64, bool) {
	if len(p.gpuHolders) != 1 {
		return nil, false
	}
	id := p.gpuHolders[0]
	for _, c := range p.s.Charged {
		if c.ID == id {
			if c.MaxHoldS == nil {
				return nil, true
			}
			return ptr(c.GrantedMs + int64(*c.MaxHoldS)*1000), true
		}
	}
	if id == p.prepID {
		return nil, false
	}
	for _, f := range p.fresh {
		if f.ID != id {
			continue
		}
		mh, ok := queuedMaxHold(f)
		if !ok {
			return nil, false // policy.Queued has no MaxHoldS yet: TestSlotsGrantGivesAHoldEstimate reports that
		}
		if mh == nil {
			return nil, true
		}
		return ptr(p.now + int64(*mh)*1000), true
	}
	return nil, false
}

func sameN(a, b *int64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }

func idsOf(qs []policy.Queued) []string {
	var out []string
	for _, q := range qs {
		out = append(out, q.ID)
	}
	return out
}

// checkReasons: never empty; precedence order; (reason, resource) unique; resource null exactly for the
// resource-less reasons and fixed for capacity reasons; short_by null with a null resource and ≥ 1 otherwise;
// blocked_by unique, known, sorted by holder seq (wait-status.schema.json). A kept wait
// (history = the lease's published reasons) may name a holder that is gone when the same reason named it in the
// published wait (R3-5: historical ids in a terminal wait need not be in the active snapshot).
func checkReasons(t testing.TB, now int64, what string, rs []policy.Reason, seqOf map[string]int64, history []policy.Reason) {
	t.Helper()
	fail := func(format string, args ...any) {
		t.Helper()
		t.Errorf("t=%d: %s: "+format, append([]any{now, what}, args...)...)
	}
	if len(rs) == 0 {
		fail("no wait reason (FR-35: every queued lease has at least one)")
		return
	}
	type key struct {
		r   contractv1.WaitReason
		res string
	}
	seen := map[key]bool{}
	for i, r := range rs {
		idx := precedenceIndex(r.Reason)
		if idx < 0 {
			fail("unknown wait reason %q", r.Reason)
			continue
		}
		if i > 0 && precedenceIndex(rs[i-1].Reason) > idx {
			fail("reasons %v are not in precedence order", reasonNames(rs))
		}
		res := ""
		if r.Resource != nil {
			res = string(*r.Resource)
		}
		if seen[key{r.Reason, res}] {
			fail("reason %s/%s listed twice", r.Reason, res)
		}
		seen[key{r.Reason, res}] = true
		switch {
		case slices.Contains(resourceless, r.Reason):
			if r.Resource != nil {
				fail("%s names resource %s; it must be null", r.Reason, *r.Resource)
			}
		case r.Reason == contractv1.WaitReasonReservedForEarlier:
			if r.Resource == nil {
				fail("reserved_for_earlier names no resource")
			}
		default:
			if r.Resource == nil || *r.Resource != fixedResource[r.Reason] {
				fail("%s must name resource %s, got %s", r.Reason, fixedResource[r.Reason], resName(r.Resource))
			}
		}
		if r.Resource == nil && r.ShortBy != nil {
			fail("%s has short_by %d with a null resource", r.Reason, *r.ShortBy)
		}
		if r.ShortBy != nil && *r.ShortBy < 1 {
			fail("%s has short_by %d < 1", r.Reason, *r.ShortBy)
		}
		for j, id := range r.BlockedBy {
			if _, ok := seqOf[id]; !ok {
				historical := slices.ContainsFunc(history, func(h policy.Reason) bool {
					return h.Reason == r.Reason && slices.Contains(h.BlockedBy, id)
				})
				if !historical {
					fail("%s blocked_by names unknown lease %s", r.Reason, id)
				}
				continue
			}
			if _, prevKnown := seqOf[r.BlockedBy[max(j-1, 0)]]; j > 0 && prevKnown && seqOf[r.BlockedBy[j-1]] >= seqOf[id] {
				fail("%s blocked_by %v is not sorted by holder seq (or repeats an id)", r.Reason, r.BlockedBy)
			}
		}
	}
}
