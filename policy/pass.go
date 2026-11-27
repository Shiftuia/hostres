package policy

import (
	"cmp"
	"slices"

	"github.com/Shiftuia/hostres/contractv1"
)

const (
	kindCPU = iota
	kindMem
	kindGPU
	kindCount
)

var kindResource = [kindCount]contractv1.Resource{
	kindCPU: contractv1.ResourceCPU,
	kindMem: contractv1.ResourceMem,
	kindGPU: contractv1.ResourceGPU,
}

type holder struct {
	id        string
	seq       int64
	need      Need
	grantedMs int64
	maxHoldS  *int
}

type allocState struct {
	holders    []holder
	cpu        int
	mem        int64
	avail      int64
	gpuCount   int
	interCount map[contractv1.Tenant]int
}

func newAllocState(s Snapshot, charged []Charged, prePrep *Queued) *allocState {
	st := &allocState{
		holders:    make([]holder, 0, len(charged)+2),
		avail:      s.MemAvailableMiB,
		interCount: make(map[contractv1.Tenant]int),
	}
	for _, c := range charged {
		st.addHolder(holder{
			id:        c.ID,
			seq:       c.Seq,
			need:      c.Need,
			grantedMs: c.GrantedMs,
			maxHoldS:  c.MaxHoldS,
		}, false)
	}
	if prePrep != nil {
		st.addQueued(*prePrep)
	}
	return st
}

func (st *allocState) addHolder(h holder, deductAvail bool) {
	st.holders = append(st.holders, h)
	st.cpu += h.need.CPU
	st.mem += h.need.MemMiB
	if deductAvail {
		st.avail -= h.need.MemMiB
	}
	if h.need.GPU {
		st.gpuCount++
	}
	if h.need.Class == contractv1.ClassInteractive {
		st.interCount[h.need.Tenant]++
	}
}

func (st *allocState) addQueued(q Queued) {
	st.addHolder(holder{
		id:   q.ID,
		seq:  q.Seq,
		need: q.Need,
	}, true)
}

func (st *allocState) fitsCPU(s Snapshot, n Need) bool {
	return n.CPU == 0 || n.CPU <= s.CPUCapacity-st.cpu
}

func (st *allocState) fitsMem(s Snapshot, n Need) bool {
	return n.MemMiB == 0 || (n.MemMiB <= s.MemBudgetMiB-st.mem && st.avail-n.MemMiB >= s.MemLiveFloorMiB)
}

func (st *allocState) fitsGPU(s Snapshot, nowMs int64) bool {
	lockDelay := s.Mode == contractv1.ModeSlots && nowMs < s.GPULockDelayUntilMs
	return st.gpuCount == 0 && !lockDelay
}

func needsKind(n Need, k int) bool {
	switch k {
	case kindCPU:
		return n.CPU > 0
	case kindMem:
		return n.MemMiB > 0
	case kindGPU:
		return n.GPU
	default:
		return false
	}
}

func reserveAllKinds(reserved *[kindCount]bool, n Need) {
	for k := range kindCount {
		if needsKind(n, k) {
			reserved[k] = true
		}
	}
}

type seqID struct {
	id  string
	seq int64
}

func sortedIDs(items []seqID) []string {
	if len(items) == 0 {
		return []string{}
	}
	cp := slices.Clone(items)
	slices.SortFunc(cp, func(a, b seqID) int {
		if c := cmp.Compare(a.seq, b.seq); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	out := make([]string, 0, len(cp))
	for _, it := range cp {
		if len(out) == 0 || out[len(out)-1] != it.id {
			out = append(out, it.id)
		}
	}
	return out
}

func holderIDsAndEta(holders []holder) ([]string, *int64) {
	if len(holders) == 0 {
		return []string{}, nil
	}
	cp := slices.Clone(holders)
	slices.SortFunc(cp, func(a, b holder) int {
		if c := cmp.Compare(a.seq, b.seq); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	ids := make([]string, 0, len(cp))
	var maxEta int64
	allHaveEta := true
	for _, h := range cp {
		if len(ids) == 0 || ids[len(ids)-1] != h.id {
			ids = append(ids, h.id)
		}
		if h.maxHoldS == nil {
			allHaveEta = false
			continue
		}
		eta := h.grantedMs + int64(*h.maxHoldS)*1000
		if eta > maxEta {
			maxEta = eta
		}
	}
	if !allHaveEta {
		return ids, nil
	}
	return ids, &maxEta
}

// Pass runs one pure scheduler pass over snapshot s at boot clock nowMs (ADR-0001 §5.4, §7.1).
func Pass(s Snapshot, nowMs int64) Decisions {
	order := sortedQueued(s.Queued)
	charged := sortedCharged(s.Charged)

	seqOf := make(map[string]int64, len(charged)+len(order))
	for _, c := range charged {
		seqOf[c.ID] = c.Seq
	}
	for _, q := range order {
		seqOf[q.ID] = q.Seq
	}

	prePrepID := ""
	var prePrepStartedMs int64
	var prePrepQueued *Queued
	if s.Preparing != nil {
		prePrepID = s.Preparing.LeaseID
		prePrepStartedMs = s.Preparing.StartedMs
		for i := range order {
			if order[i].ID == prePrepID {
				prePrepQueued = &order[i]
				break
			}
		}
	}

	state := newAllocState(s, charged, prePrepQueued)

	// Phase 1: evaluate due timeouts before picks (ADR-0001 §5.4, FR-14).
	timedOut := make(map[string]bool)
	for _, q := range order {
		if q.ID == prePrepID || q.WaitTimeoutS == nil {
			continue
		}
		limit := int64(*q.WaitTimeoutS) * 1000
		if *q.WaitTimeoutS == 0 {
			limit = tryOnceBoundMs
		}
		if Waited(q, nowMs) >= limit {
			timedOut[q.ID] = true
		}
	}

	// Phase 2: safe first-fit walk in queue order (ADR-0001 §5.4).
	granted := make(map[string]bool)
	pickedID := prePrepID
	pickedStartedMs := prePrepStartedMs
	var walkReserved [kindCount]bool

	for _, q := range order {
		if timedOut[q.ID] || q.ID == prePrepID {
			continue
		}
		paused := s.Paused[q.Need.Class]
		enfDown := (s.Mode == contractv1.ModeCgroup && s.EnforcementDown) || nowMs < q.RetryAtMs
		tenantLim := q.Need.Class == contractv1.ClassInteractive && state.interCount[q.Need.Tenant] >= s.InteractiveMaxPerTenant

		fitCPU := state.fitsCPU(s, q.Need)
		fitMem := state.fitsMem(s, q.Need)
		fitGPU := !q.Need.GPU || state.fitsGPU(s, nowMs)
		fitsAll := fitCPU && fitMem && fitGPU

		resBlocked := (q.Need.CPU > 0 && walkReserved[kindCPU]) ||
			(q.Need.MemMiB > 0 && walkReserved[kindMem]) ||
			(q.Need.GPU && walkReserved[kindGPU])

		hasOtherBlocker := s.Recovering || enfDown || paused || tenantLim || resBlocked || !fitsAll

		if !hasOtherBlocker {
			switch s.Mode {
			case contractv1.ModeSlots:
				granted[q.ID] = true
				state.addQueued(q)
			case contractv1.ModeCgroup:
				if pickedID == "" {
					pickedID = q.ID
					pickedStartedMs = nowMs
					state.addQueued(q)
				} else if q.Need.Class == contractv1.ClassInteractive {
					reserveAllKinds(&walkReserved, q.Need)
				}
			}
			continue
		}

		if q.WaitTimeoutS != nil && *q.WaitTimeoutS == 0 {
			timedOut[q.ID] = true
			continue
		}
		if !paused {
			if q.Need.Class == contractv1.ClassInteractive || nowMs < q.RetryAtMs {
				reserveAllKinds(&walkReserved, q.Need)
			} else {
				if q.Need.CPU > 0 && !fitCPU {
					walkReserved[kindCPU] = true
				}
				if q.Need.MemMiB > 0 && !fitMem {
					walkReserved[kindMem] = true
				}
				if q.Need.GPU && !fitGPU {
					walkReserved[kindGPU] = true
				}
			}
		}
	}

	// Phase 2.5: ensure no remaining try-once lease has a non-grant_preparing reason on the post-state.
	// This keeps Pass idempotent when a pick in cgroup mode causes an earlier queued lease to start
	// reserving a kind against a later try-once lease.
	for {
		var postRes [kindCount][]seqID
		addedTimeout := false
		for _, q := range order {
			if timedOut[q.ID] || granted[q.ID] || q.ID == pickedID {
				continue
			}
			if q.WaitTimeoutS != nil && *q.WaitTimeoutS == 0 {
				rs := buildNonGPReasons(s, nowMs, state, postRes, q)
				if len(rs) > 0 {
					timedOut[q.ID] = true
					addedTimeout = true
					break
				}
			}
			recordPostReservation(s, nowMs, state, &postRes, q)
		}
		if !addedTimeout {
			break
		}
	}

	// Phase 3: compute final decisions and post-state wait statuses in queue order.
	var d Decisions
	if s.Mode == contractv1.ModeCgroup && prePrepID == "" && pickedID != "" {
		d.Prepare = pickedID
	}

	var nextMs int64
	schedule := func(at int64) {
		if at > nowMs && (nextMs == 0 || at < nextMs) {
			nextMs = at
		}
	}

	var postRes [kindCount][]seqID
	for _, q := range order {
		if granted[q.ID] {
			d.Granted = append(d.Granted, Exit{
				LeaseID: q.ID,
				Fold:    ExitFold(q, nowMs),
			})
			continue
		}
		if timedOut[q.ID] {
			rs := buildReasons(s, nowMs, state, pickedID, pickedStartedMs, postRes, q)
			if len(rs) == 0 {
				rs = fallbackReasons(q.Published, seqOf)
			}
			d.TimedOut = append(d.TimedOut, Exit{
				LeaseID: q.ID,
				Fold:    ExitFold(q, nowMs),
				Wait:    rs,
			})
			continue
		}

		rs := buildReasons(s, nowMs, state, pickedID, pickedStartedMs, postRes, q)
		changed := !sameDigest(rs, q.Published)
		var fold Fold
		if changed {
			fold = ExitFold(q, nowMs)
		}
		d.Waits = append(d.Waits, Wait{
			LeaseID: q.ID,
			Reasons: rs,
			Changed: changed,
			Fold:    fold,
		})

		if q.ID != pickedID {
			if q.WaitTimeoutS != nil {
				limit := int64(*q.WaitTimeoutS) * 1000
				if *q.WaitTimeoutS == 0 {
					limit = tryOnceBoundMs
				}
				schedule(nowMs + limit - Waited(q, nowMs))
			}
			if nowMs < q.RetryAtMs {
				schedule(q.RetryAtMs)
			}
			if q.Need.GPU && s.Mode == contractv1.ModeSlots && nowMs < s.GPULockDelayUntilMs {
				schedule(s.GPULockDelayUntilMs)
			}
			recordPostReservation(s, nowMs, state, &postRes, q)
		}
	}

	d.NextMs = nextMs
	return d
}

func recordPostReservation(s Snapshot, nowMs int64, state *allocState, postRes *[kindCount][]seqID, q Queued) {
	if s.Paused[q.Need.Class] {
		return
	}
	all := q.Need.Class == contractv1.ClassInteractive || nowMs < q.RetryAtMs
	item := seqID{id: q.ID, seq: q.Seq}
	if q.Need.CPU > 0 && (all || !state.fitsCPU(s, q.Need)) {
		postRes[kindCPU] = append(postRes[kindCPU], item)
	}
	if q.Need.MemMiB > 0 && (all || !state.fitsMem(s, q.Need)) {
		postRes[kindMem] = append(postRes[kindMem], item)
	}
	if q.Need.GPU && (all || !state.fitsGPU(s, nowMs)) {
		postRes[kindGPU] = append(postRes[kindGPU], item)
	}
}

func buildReasons(
	s Snapshot,
	nowMs int64,
	state *allocState,
	pickedID string,
	pickedStartedMs int64,
	postRes [kindCount][]seqID,
	q Queued,
) []Reason {
	if q.ID == pickedID {
		eta := pickedStartedMs + prepareBoundMs
		return []Reason{{
			Reason:    contractv1.WaitReasonGrantPreparing,
			BlockedBy: []string{},
			EtaMs:     &eta,
		}}
	}
	rs := buildNonGPReasons(s, nowMs, state, postRes, q)
	if len(rs) == 0 && pickedID != "" {
		eta := pickedStartedMs + prepareBoundMs
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonGrantPreparing,
			BlockedBy: []string{pickedID},
			EtaMs:     &eta,
		})
	}
	return rs
}

func buildNonGPReasons(
	s Snapshot,
	nowMs int64,
	state *allocState,
	postRes [kindCount][]seqID,
	q Queued,
) []Reason {
	var rs []Reason

	if s.Recovering {
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonDaemonRecovering,
			BlockedBy: []string{},
		})
	}
	if (s.Mode == contractv1.ModeCgroup && s.EnforcementDown) || nowMs < q.RetryAtMs {
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonEnforcementUnavailable,
			BlockedBy: []string{},
		})
	}
	if s.Paused[q.Need.Class] {
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonClassPaused,
			BlockedBy: []string{},
		})
	}
	if q.Need.Class == contractv1.ClassInteractive && state.interCount[q.Need.Tenant] >= s.InteractiveMaxPerTenant {
		var blockers []holder
		for _, h := range state.holders {
			if h.need.Class == contractv1.ClassInteractive && h.need.Tenant == q.Need.Tenant {
				blockers = append(blockers, h)
			}
		}
		ids, eta := holderIDsAndEta(blockers)
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonInteractiveTenantLimit,
			BlockedBy: ids,
			EtaMs:     eta,
		})
	}
	for k := range kindCount {
		if needsKind(q.Need, k) && len(postRes[k]) > 0 {
			res := kindResource[k]
			rs = append(rs, Reason{
				Reason:    contractv1.WaitReasonReservedForEarlier,
				Resource:  &res,
				BlockedBy: sortedIDs(postRes[k]),
			})
		}
	}
	if q.Need.GPU && state.gpuCount > 0 {
		var blockers []holder
		for _, h := range state.holders {
			if h.need.GPU {
				blockers = append(blockers, h)
			}
		}
		ids, eta := holderIDsAndEta(blockers)
		res := contractv1.ResourceGPU
		short := int64(1)
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonGPUHeld,
			Resource:  &res,
			ShortBy:   &short,
			BlockedBy: ids,
			EtaMs:     eta,
		})
	}
	if q.Need.GPU && s.Mode == contractv1.ModeSlots && nowMs < s.GPULockDelayUntilMs {
		res := contractv1.ResourceGPU
		short := int64(1)
		eta := s.GPULockDelayUntilMs
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonGPULockDelay,
			Resource:  &res,
			ShortBy:   &short,
			BlockedBy: []string{},
			EtaMs:     &eta,
		})
	}
	if q.Need.CPU > 0 && q.Need.CPU > s.CPUCapacity-state.cpu {
		var blockers []holder
		for _, h := range state.holders {
			if h.need.CPU > 0 {
				blockers = append(blockers, h)
			}
		}
		ids, eta := holderIDsAndEta(blockers)
		res := contractv1.ResourceCPU
		short := int64(q.Need.CPU - (s.CPUCapacity - state.cpu))
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonCPUCapacity,
			Resource:  &res,
			ShortBy:   &short,
			BlockedBy: ids,
			EtaMs:     eta,
		})
	}
	if q.Need.MemMiB > 0 && q.Need.MemMiB > s.MemBudgetMiB-state.mem {
		var blockers []holder
		for _, h := range state.holders {
			if h.need.MemMiB > 0 {
				blockers = append(blockers, h)
			}
		}
		ids, eta := holderIDsAndEta(blockers)
		res := contractv1.ResourceMem
		short := q.Need.MemMiB - (s.MemBudgetMiB - state.mem)
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonMemCapacity,
			Resource:  &res,
			ShortBy:   &short,
			BlockedBy: ids,
			EtaMs:     eta,
		})
	}
	if q.Need.MemMiB > 0 && state.avail-q.Need.MemMiB < s.MemLiveFloorMiB {
		var blockers []holder
		for _, h := range state.holders {
			if h.need.MemMiB > 0 {
				blockers = append(blockers, h)
			}
		}
		ids, _ := holderIDsAndEta(blockers)
		res := contractv1.ResourceMem
		short := s.MemLiveFloorMiB - (state.avail - q.Need.MemMiB)
		rs = append(rs, Reason{
			Reason:    contractv1.WaitReasonMemLiveFloor,
			Resource:  &res,
			ShortBy:   &short,
			BlockedBy: ids,
		})
	}

	return rs
}

// fallbackReasons preserves a lease's last published reasons when a due timeout fires at the exact
// tick the prior blocker disappeared, pruning any blocked_by IDs no longer in the snapshot.
func fallbackReasons(published []Reason, seqOf map[string]int64) []Reason {
	if len(published) == 0 {
		return []Reason{{
			Reason:    contractv1.WaitReasonDaemonRecovering,
			BlockedBy: []string{},
		}}
	}
	out := make([]Reason, len(published))
	for i, r := range published {
		cp := r
		if r.Resource != nil {
			v := *r.Resource
			cp.Resource = &v
		}
		if r.ShortBy != nil {
			v := *r.ShortBy
			cp.ShortBy = &v
		}
		if r.EtaMs != nil {
			v := *r.EtaMs
			cp.EtaMs = &v
		}
		var known []seqID
		for _, id := range r.BlockedBy {
			if seq, ok := seqOf[id]; ok {
				known = append(known, seqID{id: id, seq: seq})
			}
		}
		cp.BlockedBy = sortedIDs(known)
		out[i] = cp
	}
	return out
}

func sameDigest(a, b []Reason) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Reason != b[i].Reason {
			return false
		}
		if (a[i].Resource == nil) != (b[i].Resource == nil) {
			return false
		}
		if a[i].Resource != nil && *a[i].Resource != *b[i].Resource {
			return false
		}
		if !slices.Equal(a[i].BlockedBy, b[i].BlockedBy) {
			return false
		}
	}
	return true
}
