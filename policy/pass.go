package policy

import (
	"cmp"
	"slices"

	"github.com/Shiftuia/hostres/contractv1/enum"
)

const (
	kindCPU = iota
	kindMem
	kindGPU
	kindCount
)

var kindResource = [kindCount]enum.Resource{
	kindCPU: enum.ResourceCPU,
	kindMem: enum.ResourceMem,
	kindGPU: enum.ResourceGPU,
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
	interCount map[enum.Tenant]int
}

func newAllocState(s Snapshot, charged []Charged, prePrep *Queued) *allocState {
	st := &allocState{
		holders:    make([]holder, 0, len(charged)+2),
		avail:      s.MemAvailableMiB,
		interCount: make(map[enum.Tenant]int),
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
		st.addPreparing(*prePrep)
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
	if h.need.Class == enum.ClassInteractive {
		st.interCount[h.need.Tenant]++
	}
}

func (st *allocState) addPreparing(q Queued) {
	st.addHolder(holder{
		id:   q.ID,
		seq:  q.Seq,
		need: q.Need,
	}, true)
}

func (st *allocState) addGranted(q Queued, nowMs int64) {
	st.addHolder(holder{
		id:        q.ID,
		seq:       q.Seq,
		need:      q.Need,
		grantedMs: nowMs,
		maxHoldS:  q.MaxHoldS,
	}, true)
}

func (st *allocState) fitsCPU(s Snapshot, n Need) bool {
	return n.CPU == 0 || n.CPU <= s.CPUCapacity-st.cpu
}

func (st *allocState) fitsMem(s Snapshot, n Need) bool {
	return n.MemMiB == 0 || (n.MemMiB <= s.MemBudgetMiB-st.mem && st.avail-n.MemMiB >= s.MemLiveFloorMiB)
}

func (st *allocState) fitsGPU(s Snapshot, nowMs int64) bool {
	if !s.HasGPU {
		return false
	}
	lockDelay := s.Mode == enum.ModeSlots && nowMs < s.GPULockDelayUntilMs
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

func isTryOnce(q Queued) bool {
	return q.WaitTimeoutS != nil && *q.WaitTimeoutS == 0
}

func isTryOncePrepFailed(q Queued) bool {
	return isTryOnce(q) && q.RetryAtMs != 0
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

// Pass runs one pure scheduler pass over snapshot s at boot clock nowMs (docs/ARCHITECTURE.md §5, §6).
func Pass(s Snapshot, nowMs int64) Decisions {
	order := sortedQueued(s.Queued)
	charged := sortedCharged(s.Charged)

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
	holdPrepID := ""
	var holdPrepStartedMs int64
	if prePrepID == "" && s.PrepHold != nil {
		holdPrepID = s.PrepHold.LeaseID
		holdPrepStartedMs = s.PrepHold.StartedMs
	}

	state := newAllocState(s, charged, prePrepQueued)

	// Phase 1: evaluate due timeouts and failed try-once preparations before picks (docs/ARCHITECTURE.md §5,
	// FR-14, S-8d, R3-2, R3-5). Capture each Phase 1 timeout's kept wait against the pre-grant state
	// so it never names a lease granted/picked later in this pass, and retains its published
	// historical blocker if that blocker released on this exact tick.
	timedOut := make(map[string]bool)
	keptWait := make(map[string][]Reason)
	for _, q := range order {
		if q.ID == prePrepID || q.WaitTimeoutS == nil {
			continue
		}
		if isTryOncePrepFailed(q) {
			timedOut[q.ID] = true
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
	if len(timedOut) > 0 {
		preBlockID := prePrepID
		preBlockStartedMs := prePrepStartedMs
		if preBlockID == "" {
			preBlockID = holdPrepID
			preBlockStartedMs = holdPrepStartedMs
		}
		var preRes [kindCount][]seqID
		for _, q := range order {
			if q.ID == prePrepID {
				continue
			}
			if timedOut[q.ID] {
				rs := buildReasons(s, nowMs, state, prePrepID, preBlockID, preBlockStartedMs, preRes, q)
				if len(rs) == 0 {
					rs = fallbackReasons(q.Published)
				}
				keptWait[q.ID] = rs
				continue
			}
			recordReservation(s, nowMs, state, &preRes, q)
		}
	}

	// Phase 2: safe first-fit walk in queue order (docs/ARCHITECTURE.md §5, FR-32, FR-33, R3-1).
	granted := make(map[string]bool)
	pickedID := prePrepID
	pickedStartedMs := prePrepStartedMs
	var walkReserved [kindCount]bool

	for _, q := range order {
		if timedOut[q.ID] || q.ID == prePrepID {
			continue
		}
		paused := s.Paused[q.Need.Class]
		enfDown := (s.Mode == enum.ModeCgroup && s.EnforcementDown) || nowMs < q.RetryAtMs
		tenantLim := q.Need.Class == enum.ClassInteractive && state.interCount[q.Need.Tenant] >= s.InteractiveMaxPerTenant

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
			case enum.ModeSlots:
				granted[q.ID] = true
				state.addGranted(q, nowMs)
			case enum.ModeCgroup:
				if pickedID == "" && holdPrepID == "" {
					pickedID = q.ID
					pickedStartedMs = nowMs
					state.addPreparing(q)
				} else if q.Need.Class == enum.ClassInteractive {
					reserveAllKinds(&walkReserved, q.Need)
				}
			}
			continue
		}

		if isTryOnce(q) {
			timedOut[q.ID] = true
			continue
		}
		if !paused && !tenantLim {
			if q.Need.Class == enum.ClassInteractive {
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

	// Phase 3: single O(N) forward scan computing post-state wait statuses, post-state try-once
	// timeouts (R3-12: reservations flow only forward, so skipping a timed-out entry's reservation
	// keeps one pass linear and idempotent), and next timer wakeups in queue order.
	var d Decisions
	if s.Mode == enum.ModeCgroup && prePrepID == "" && holdPrepID == "" && pickedID != "" {
		d.Prepare = pickedID
	}
	blockPrepID := pickedID
	blockPrepStartedMs := pickedStartedMs
	if blockPrepID == "" {
		blockPrepID = holdPrepID
		blockPrepStartedMs = holdPrepStartedMs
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
			rs, ok := keptWait[q.ID]
			if !ok {
				rs = buildReasons(s, nowMs, state, pickedID, blockPrepID, blockPrepStartedMs, postRes, q)
				if len(rs) == 0 {
					rs = fallbackReasons(q.Published)
				}
			}
			d.TimedOut = append(d.TimedOut, Exit{
				LeaseID: q.ID,
				Fold:    ExitFold(q, nowMs),
				Wait:    rs,
			})
			continue
		}
		if q.ID != pickedID && isTryOnce(q) {
			if rs := buildNonGPReasons(s, nowMs, state, postRes, q); len(rs) > 0 {
				d.TimedOut = append(d.TimedOut, Exit{
					LeaseID: q.ID,
					Fold:    ExitFold(q, nowMs),
					Wait:    rs,
				})
				continue
			}
		}

		rs := buildReasons(s, nowMs, state, pickedID, blockPrepID, blockPrepStartedMs, postRes, q)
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
			if q.Need.GPU && s.Mode == enum.ModeSlots && nowMs < s.GPULockDelayUntilMs {
				schedule(s.GPULockDelayUntilMs)
			}
			recordReservation(s, nowMs, state, &postRes, q)
		}
	}

	d.NextMs = nextMs
	return d
}

func recordReservation(s Snapshot, nowMs int64, state *allocState, res *[kindCount][]seqID, q Queued) {
	if s.Paused[q.Need.Class] {
		return
	}
	if q.Need.Class == enum.ClassInteractive && state.interCount[q.Need.Tenant] >= s.InteractiveMaxPerTenant {
		return
	}
	all := q.Need.Class == enum.ClassInteractive
	item := seqID{id: q.ID, seq: q.Seq}
	if q.Need.CPU > 0 && (all || !state.fitsCPU(s, q.Need)) {
		res[kindCPU] = append(res[kindCPU], item)
	}
	if q.Need.MemMiB > 0 && (all || !state.fitsMem(s, q.Need)) {
		res[kindMem] = append(res[kindMem], item)
	}
	if q.Need.GPU && (all || !state.fitsGPU(s, nowMs)) {
		res[kindGPU] = append(res[kindGPU], item)
	}
}

func buildReasons(
	s Snapshot,
	nowMs int64,
	state *allocState,
	ownPrepID string,
	blockPrepID string,
	blockPrepStartedMs int64,
	res [kindCount][]seqID,
	q Queued,
) []Reason {
	if q.ID == ownPrepID {
		eta := blockPrepStartedMs + prepareBoundMs
		return []Reason{{
			Reason:    enum.WaitReasonGrantPreparing,
			BlockedBy: []string{},
			EtaMs:     &eta,
		}}
	}
	rs := buildNonGPReasons(s, nowMs, state, res, q)
	if len(rs) == 0 && blockPrepID != "" {
		eta := blockPrepStartedMs + prepareBoundMs
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonGrantPreparing,
			BlockedBy: []string{blockPrepID},
			EtaMs:     &eta,
		})
	}
	return rs
}

func buildNonGPReasons(
	s Snapshot,
	nowMs int64,
	state *allocState,
	res [kindCount][]seqID,
	q Queued,
) []Reason {
	var rs []Reason

	if s.Recovering {
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonDaemonRecovering,
			BlockedBy: []string{},
		})
	}
	if (s.Mode == enum.ModeCgroup && s.EnforcementDown) || nowMs < q.RetryAtMs || isTryOncePrepFailed(q) {
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonEnforcementUnavailable,
			BlockedBy: []string{},
		})
	}
	if s.Paused[q.Need.Class] {
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonClassPaused,
			BlockedBy: []string{},
		})
	}
	if q.Need.Class == enum.ClassInteractive && state.interCount[q.Need.Tenant] >= s.InteractiveMaxPerTenant {
		var blockers []holder
		for _, h := range state.holders {
			if h.need.Class == enum.ClassInteractive && h.need.Tenant == q.Need.Tenant {
				blockers = append(blockers, h)
			}
		}
		ids, eta := holderIDsAndEta(blockers)
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonInteractiveTenantLimit,
			BlockedBy: ids,
			EtaMs:     eta,
		})
	}
	for k := range kindCount {
		if needsKind(q.Need, k) && len(res[k]) > 0 {
			r := kindResource[k]
			rs = append(rs, Reason{
				Reason:    enum.WaitReasonReservedForEarlier,
				Resource:  &r,
				BlockedBy: sortedIDs(res[k]),
			})
		}
	}
	if q.Need.GPU && (!s.HasGPU || state.gpuCount > 0) {
		ids := []string{}
		var eta *int64
		if s.HasGPU {
			var blockers []holder
			for _, h := range state.holders {
				if h.need.GPU {
					blockers = append(blockers, h)
				}
			}
			ids, eta = holderIDsAndEta(blockers)
		}
		r := enum.ResourceGPU
		short := int64(1)
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonGPUHeld,
			Resource:  &r,
			ShortBy:   &short,
			BlockedBy: ids,
			EtaMs:     eta,
		})
	}
	if q.Need.GPU && s.Mode == enum.ModeSlots && nowMs < s.GPULockDelayUntilMs {
		r := enum.ResourceGPU
		short := int64(1)
		eta := s.GPULockDelayUntilMs
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonGPULockDelay,
			Resource:  &r,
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
		r := enum.ResourceCPU
		short := int64(q.Need.CPU - (s.CPUCapacity - state.cpu))
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonCPUCapacity,
			Resource:  &r,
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
		r := enum.ResourceMem
		short := q.Need.MemMiB - (s.MemBudgetMiB - state.mem)
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonMemCapacity,
			Resource:  &r,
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
		r := enum.ResourceMem
		short := s.MemLiveFloorMiB - (state.avail - q.Need.MemMiB)
		rs = append(rs, Reason{
			Reason:    enum.WaitReasonMemLiveFloor,
			Resource:  &r,
			ShortBy:   &short,
			BlockedBy: ids,
		})
	}

	return rs
}

// fallbackReasons preserves a lease's last published reasons verbatim (including historical
// blocked_by IDs that released on this exact tick) when a due timeout fires after its prior
// blocker disappears (FR-14, R3-5).
func fallbackReasons(published []Reason) []Reason {
	if len(published) == 0 {
		return []Reason{{
			Reason:    enum.WaitReasonDaemonRecovering,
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
		if len(r.BlockedBy) == 0 {
			cp.BlockedBy = []string{}
		} else {
			cp.BlockedBy = slices.Clone(r.BlockedBy)
		}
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
