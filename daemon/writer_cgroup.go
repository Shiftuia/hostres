//go:build linux

package daemon

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"slices"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

type drainingAlertInfo struct {
	alertOriginBootMs int64
	drainStartWallMs  int64
}

// activePrep holds the durable identity and resource charge of an in-flight grant preparation
// from the moment its worker starts until a durable commit releases or transfers the charge (review 0015 item 4).
type activePrep struct {
	leaseID       string
	sliceName     string
	need          policy.Need
	seq           int64
	startedBootMs int64
}

// prepCleanupHold holds the failed preparation's capacity and blocks any other preparation
// until the detached cleanup StopUnit succeeds (step-4 pinned rules 9, 18).
type prepCleanupHold struct {
	leaseID       string
	sliceName     string
	need          policy.Need
	seq           int64
	gen           uint64
	startedBootMs int64
}

// orphanCharge retains capacity charged for an orphaned slice while it remains in unleasedSlices (R7-2, pinned rule 19).
type orphanCharge struct {
	leaseID   string
	seq       int64
	sliceName string
	need      policy.Need
}

type prepCleanupOutcome int

const (
	prepCleanupStopped prepCleanupOutcome = iota
	prepCleanupOrphanPopulated
	prepCleanupOrphanUnreadable
)

type prepCleanupDonePayload struct {
	sliceName string
	gen       uint64
	outcome   prepCleanupOutcome
	errStr    string
}

type prepCleanupAlertPayload struct {
	sliceName string
	gen       uint64
	errStr    string
}

// pendingDBInvalidations returns only those leases in invalidationPending that currently
// have a non-NULL verified_epoch on a charged (granted/draining) row in the committed snapshot.
// Stale entries (e.g. queued, terminal, or already verified_epoch=NULL) are pruned without
// triggering a no-op SQLite write (step-3 pinned rule 2).
func (d *Daemon) pendingDBInvalidations() []string {
	raw := d.listInvalidationPending()
	if len(raw) == 0 {
		return nil
	}
	snap := d.snap.Load()
	if snap == nil {
		return raw
	}
	verifiedCharged := make(map[string]bool, len(snap.activeLeases))
	for _, l := range snap.activeLeases {
		st := contractv1.LeaseState(l.State)
		if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && l.VerifiedEpoch.Valid {
			verifiedCharged[l.ID] = true
		}
	}
	var out []string
	for _, lid := range raw {
		if verifiedCharged[lid] {
			out = append(out, lid)
		} else {
			d.clearInvalidationPending(lid)
		}
	}
	return out
}

func (ws *writerState) cgroupInput() policyCgroupInput {
	return ws.cgroupInputWithFailed("")
}

func (ws *writerState) cgroupInputWithFailed(prepFailedLeaseID string) policyCgroupInput {
	var prep *activePrep
	if ws.preparing != nil {
		cp := *ws.preparing
		prep = &cp
	}
	var cleanup *prepCleanupHold
	if ws.prepCleanup != nil {
		cp := *ws.prepCleanup
		cleanup = &cp
	}
	return policyCgroupInput{
		recovering:           ws.recovering,
		enforcementDown:      !ws.modePrereqsOK,
		preparing:            prep,
		prepCleanup:          cleanup,
		recoveredPrepCharges: ws.recoveredPrepCharges,
		orphanCharges:        ws.orphanCharges,
		retryAt:              ws.leaseRetryAt,
		prepFailedLeaseID:    prepFailedLeaseID,
	}
}

func (d *Daemon) launchPrepIfPending() {
	if d.cfg.Mode != contractv1.ModeCgroup {
		return
	}
	if d.ws.prepCleanup != nil {
		return
	}
	if d.ws.preparing == nil || d.ws.preparing.leaseID == d.ws.prepLaunchedID {
		return
	}
	prep := *d.ws.preparing
	waitCh := d.ws.prepWaitCh

	d.ws.prepLaunchedID = prep.leaseID
	task := prepTask{
		leaseID:       prep.leaseID,
		sliceName:     prep.sliceName,
		cpuTokens:     prep.need.CPU,
		memMiB:        prep.need.MemMiB,
		startedBootMs: prep.startedBootMs,
		waitCh:        waitCh,
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.runGrantPrep(task)
	}()
}

func (d *Daemon) publishSnapshotNoTx() {
	old := d.snap.Load()
	if old == nil {
		return
	}
	cp := *old
	cp.modePrereqsOK = d.ws.modePrereqsOK
	cp.dbusReachable = d.ws.dbusReachable
	cp.classSlicesPresent = d.ws.classSlicesPresent
	cp.gpuScanOK = d.ws.gpuScanOK
	cp.gpuScan = cloneGPUScan(d.ws.gpuScan)
	cp.nextGPUScanBootMs = d.ws.nextGPUScanBootMs
	cp.unleasedSlices = sortedUnleasedSlices(d.ws.unleasedSlices)
	cp.nextDueBootMs, _ = d.nextTimerDeadlineMsFor(&d.ws)
	if d.ws.preparing != nil {
		p := *d.ws.preparing
		cp.preparing = &p
	} else {
		cp.preparing = nil
	}
	if d.ws.prepCleanup != nil {
		pc := *d.ws.prepCleanup
		cp.prepCleanup = &pc
	} else {
		cp.prepCleanup = nil
	}
	cp.recoveredPrepCharges = make(map[string]orphanCharge, len(d.ws.recoveredPrepCharges))
	for k, v := range d.ws.recoveredPrepCharges {
		cp.recoveredPrepCharges[k] = v
	}
	cp.orphanCharges = make(map[string]orphanCharge, len(d.ws.orphanCharges))
	for k, v := range d.ws.orphanCharges {
		cp.orphanCharges[k] = v
	}
	cp.retryAt = make(map[string]int64, len(d.ws.leaseRetryAt))
	for k, v := range d.ws.leaseRetryAt {
		cp.retryAt[k] = v
	}
	cp.sliceGen = make(map[string]uint64, len(d.ws.sliceGen))
	for k, v := range d.ws.sliceGen {
		cp.sliceGen[k] = v
	}
	cp.sessionGen = make(map[string]uint64, len(d.ws.sessionGen))
	for k, v := range d.ws.sessionGen {
		cp.sessionGen[k] = v
	}
	cp.hasPendingInvalidations = d.hasPendingInvalidations()
	d.snap.Store(&cp)
}

func cloneGPUScan(s contractv1.StatusCapacityGPUScan) contractv1.StatusCapacityGPUScan {
	out := s
	if s.Unleased == nil {
		out.Unleased = []contractv1.UnleasedGPUHolder{}
		return out
	}
	out.Unleased = make([]contractv1.UnleasedGPUHolder, len(s.Unleased))
	for i, h := range s.Unleased {
		hc := h
		if h.EngineNs != nil {
			v := *h.EngineNs
			hc.EngineNs = &v
		}
		if h.VramBytes != nil {
			v := *h.VramBytes
			hc.VramBytes = &v
		}
		out.Unleased[i] = hc
	}
	return out
}

func sortedUnleasedSlices(m map[string]contractv1.UnleasedSlice) []contractv1.UnleasedSlice {
	if len(m) == 0 {
		return []contractv1.UnleasedSlice{}
	}
	out := make([]contractv1.UnleasedSlice, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b contractv1.UnleasedSlice) int {
		return cmp.Compare(string(a.Unit), string(b.Unit))
	})
	return out
}

func effectiveTerminalUsage(ws *writerState, leaseID string, observed sliceUsage) sliceUsage {
	if ws.leaseCountersLost[leaseID] {
		return sliceUsage{measured: false}
	}
	return observed
}

func cgroupIDSQL(id cgroupIdentity) (sql.NullInt64, sql.NullInt64) {
	if !id.valid || !id.hasInode || id.dev > math.MaxInt64 || id.ino > math.MaxInt64 {
		return sql.NullInt64{}, sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(id.dev), Valid: true}, sql.NullInt64{Int64: int64(id.ino), Valid: true}
}

func cgroupIDDiffersFromLease(l store.Lease, id cgroupIdentity) bool {
	dev, ino := cgroupIDSQL(id)
	if !dev.Valid {
		return false
	}
	return !l.CgroupDev.Valid || !l.CgroupIno.Valid || l.CgroupDev.Int64 != dev.Int64 || l.CgroupIno.Int64 != ino.Int64
}

func persistLeaseCgroupIDTx(ctx context.Context, tx store.Tx, leaseID string, id cgroupIdentity) error {
	dev, ino := cgroupIDSQL(id)
	if !dev.Valid {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE leases SET cgroup_dev = ?, cgroup_ino = ?
		WHERE id = ? AND state IN ('granted', 'draining')`,
		dev, ino, leaseID)
	return err
}

func persistLeaseCountersLostTx(ctx context.Context, tx store.Tx, leaseID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE leases SET counters_lost = 1
		WHERE id = ? AND state IN ('granted', 'draining')`,
		leaseID)
	return err
}

func persistLeaseMemBaselineIfNullTx(ctx context.Context, tx store.Tx, leaseID string, ev sliceMemEvents) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE leases SET mem_high_baseline = ?, mem_max_baseline = ?
		WHERE id = ? AND state IN ('granted', 'draining') AND mem_high_baseline IS NULL`,
		ev.high, ev.max, leaseID)
	return err
}

func bumpSliceGenTx(ctx context.Context, tx store.Tx, ws *writerState, unit string) (uint64, error) {
	if unit == "" {
		return 0, nil
	}
	g, err := store.NewQueries(tx).BumpSliceGeneration(ctx, unit)
	if err != nil {
		return 0, err
	}
	ug := uint64(g)
	ws.sliceGen[unit] = ug
	return ug, nil
}

func (d *Daemon) transitionToDrainingTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	l store.Lease,
	pendingReason enum.EndReason,
	outcome *contractv1.Outcome,
	nowBootMs, nowWallMs int64,
) error {
	var outcomeNull sql.NullString
	if outcome != nil {
		outcomeNull = sql.NullString{String: string(*outcome), Valid: true}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE leases SET state = 'draining', end_reason = ?, outcome = ?, rev = rev + 1
		WHERE id = ? AND state = 'granted'`,
		string(pendingReason), outcomeNull, l.ID); err != nil {
		return err
	}
	if d.cfg.Mode == contractv1.ModeCgroup {
		if _, err := bumpSliceGenTx(ctx, tx, ws, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
			return err
		}
	}
	delete(ws.grantedAlerts, l.ID)
	ws.drainingAlerts[l.ID] = drainingAlertInfo{
		alertOriginBootMs: nowBootMs,
		drainStartWallMs:  nowWallMs,
	}

	waits, err := loadLeaseWaits(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	waited := int(sumWaitMap(waits))
	wm := buildWaitMsByReason(waits)
	return insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseDraining, &l.ID, &l.SessionID, contractv1.TransitionPayload{
		Seq:            contractv1.LeaseSeq(l.Seq),
		FromState:      string(contractv1.LeaseStateGranted),
		ToState:        contractv1.LeaseStateDraining,
		Class:          enum.Class(l.Class),
		Tenant:         enum.Tenant(l.Tenant),
		EndReason:      string(pendingReason),
		Outcome:        outcome,
		WaitedMs:       &waited,
		WaitMsByReason: &wm,
	})
}

// endGrantedLeaseWithObservationTx applies the fenced terminal observation's identity check,
// emits any unrecorded throttle growth against the durable baseline in the same transaction,
// writes the terminal lease state + usage receipt + event, and bumps the slice's durable gen
// (review 0015 items 1 & 3).
func (d *Daemon) endGrantedLeaseWithObservationTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	l store.Lease,
	toState contractv1.LeaseState,
	endReason enum.EndReason,
	outcome *contractv1.Outcome,
	obs sliceObservation,
	requireEmptyPop bool,
	nowBootMs, nowWallMs int64,
) error {
	if obs.identityReplaced {
		ws.leaseCountersLost[l.ID] = true
	} else if obs.cgID.valid {
		if prevID, had := ws.leaseCgroupID[l.ID]; had && prevID.replacedBy(obs.cgID) {
			ws.leaseCountersLost[l.ID] = true
		}
	}
	rawU := obs.usage
	if requireEmptyPop && obs.pop != popEmpty {
		rawU = sliceUsage{measured: false}
	}
	u := effectiveTerminalUsage(ws, l.ID, rawU)
	if u.measured && !l.MemThrottleAlertedAtMs.Valid {
		if prev, hasBase := ws.leaseMemBaseline[l.ID]; hasBase && (u.memHighEvents > prev.high || u.memMaxEvents > prev.max) {
			mp := memoryEventsPayload{
				leaseID:   l.ID,
				sliceName: leaseSliceName(enum.Class(l.Class), l.ID),
				ev: sliceMemEvents{
					high:    u.memHighEvents,
					max:     u.memMaxEvents,
					oomKill: u.memOomKills,
				},
				curBytes: obs.memCurrentBytes,
			}
			if err := d.applyThrottleAlertTx(ctx, tx, idSrc, ws, mp, nowWallMs); err != nil {
				return err
			}
		}
	}
	return d.endGrantedLeaseWithUsageTx(ctx, tx, idSrc, ws, l, toState, endReason, outcome, u, nowBootMs, nowWallMs)
}

func (d *Daemon) endGrantedLeaseWithUsageTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	l store.Lease,
	toState contractv1.LeaseState,
	endReason enum.EndReason,
	outcome *contractv1.Outcome,
	u sliceUsage,
	nowBootMs, nowWallMs int64,
) error {
	q := store.NewQueries(tx)
	var wallMs int64
	if grantedBoot, ok := ws.leaseGrantedBoot[l.ID]; ok {
		wallMs = max(int64(0), nowBootMs-grantedBoot)
	} else if l.GrantedBootMs.Valid {
		wallMs = max(int64(0), nowBootMs-l.GrantedBootMs.Int64)
	} else {
		wallMs = max(int64(0), nowWallMs-l.GrantedAtMs.Int64)
	}
	var outcomeNull sql.NullString
	if outcome != nil {
		outcomeNull = sql.NullString{String: string(*outcome), Valid: true}
	} else if l.Outcome.Valid {
		outcomeNull = l.Outcome
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE leases SET state = ?, end_reason = ?, outcome = ?, ended_at_ms = ?, rev = rev + 1
		WHERE id = ? AND state IN ('granted', 'draining')`,
		string(toState), string(endReason), outcomeNull, nowWallMs, l.ID); err != nil {
		return err
	}
	if d.cfg.Mode == contractv1.ModeCgroup {
		if _, err := bumpSliceGenTx(ctx, tx, ws, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
			return err
		}
	}
	if err := q.InsertUsageReceipt(ctx, receiptParamsFromSliceUsage(l.ID, u, wallMs, nowWallMs)); err != nil {
		return err
	}
	pruneLeaseWriterState(ws, l.ID)

	waits, err := loadLeaseWaits(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	waited := int(sumWaitMap(waits))
	wm := buildWaitMsByReason(waits)
	usage := usageSummaryFromSliceUsage(u, wallMs)
	kind := contractv1.KindLeaseReleased
	switch toState {
	case contractv1.LeaseStateExpired:
		kind = contractv1.KindLeaseExpired
	case contractv1.LeaseStateRevoked:
		kind = contractv1.KindLeaseRevoked
	default:
	}
	var eventOutcome *contractv1.Outcome
	if outcome != nil {
		eventOutcome = outcome
	} else if l.Outcome.Valid {
		oc := contractv1.Outcome(l.Outcome.String)
		eventOutcome = &oc
	}
	return insertEventTx(ctx, tx, idSrc, ws, nowWallMs, kind, &l.ID, &l.SessionID, contractv1.TransitionPayload{
		Seq:            contractv1.LeaseSeq(l.Seq),
		FromState:      l.State,
		ToState:        toState,
		Class:          enum.Class(l.Class),
		Tenant:         enum.Tenant(l.Tenant),
		EndReason:      string(endReason),
		Outcome:        eventOutcome,
		WaitedMs:       &waited,
		WaitMsByReason: &wm,
		Usage:          usage,
	})
}

func drainingFinalState(pendingReason string) (contractv1.LeaseState, enum.EndReason) {
	er := enum.EndReason(pendingReason)
	if er == enum.EndReasonSessionExpired {
		return contractv1.LeaseStateExpired, er
	}
	return contractv1.LeaseStateReleased, er
}

// Restore the declared charge even when the lease is already terminal
// (for example a try-once preparation). Foreign slices have no lease row.
// Persists orphan rows into orphan_slices so charges and visibility survive restarts (review 0013 principle 1).
// Every observation is fenced by the durable slice generation captured before its first read (review 0015 item 1).
func recordOrphansTx(ctx context.Context, tx store.Tx, ids *uuidv7Source, ws *writerState, preTxGen map[string]uint64, observations []orphanObservation, now int64) (bool, error) {
	q := store.NewQueries(tx)
	stale := false
	for _, obs := range observations {
		if obs.gen != preTxGen[obs.name] {
			stale = true
			continue
		}
		if obs.pop == popAbsent {
			_, hadUnleased := ws.unleasedSlices[obs.name]
			_, hadCharge := ws.orphanCharges[obs.name]
			if err := q.DeleteOrphanSlice(ctx, obs.name); err != nil {
				return stale, err
			}
			delete(ws.orphanCharges, obs.name)
			delete(ws.unleasedSlices, obs.name)
			if hadUnleased || hadCharge {
				if _, err := bumpSliceGenTx(ctx, tx, ws, obs.name); err != nil {
					return stale, err
				}
			}
			continue
		}
		populated := int64(0)
		if obs.pop != popEmpty {
			populated = 1
		}
		if us, ok := ws.unleasedSlices[obs.name]; ok {
			if us.Populated != (populated != 0) {
				us.Populated = populated != 0
				ws.unleasedSlices[obs.name] = us
				if err := q.UpdateOrphanSlicePopulated(ctx, store.UpdateOrphanSlicePopulatedParams{
					Populated: populated,
					Unit:      obs.name,
				}); err != nil {
					return stale, err
				}
				if _, err := bumpSliceGenTx(ctx, tx, ws, obs.name); err != nil {
					return stale, err
				}
			}
			continue
		}
		class, lid, _ := parseLeaseSliceName(obs.name)
		l, err := q.GetLeaseByID(ctx, lid)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return stale, err
		}
		var leaseIDNull sql.NullString
		var charged int64
		if err == nil && enum.Class(l.Class) == class && !l.GrantedAtMs.Valid {
			ws.orphanCharges[obs.name] = orphanCharge{leaseID: l.ID, seq: l.Seq, sliceName: obs.name, need: needFromLease(l)}
			leaseIDNull = sql.NullString{String: l.ID, Valid: true}
			charged = 1
		}
		if err := q.UpsertOrphanSlice(ctx, store.UpsertOrphanSliceParams{
			Unit:          obs.name,
			LeaseID:       leaseIDNull,
			FirstSeenAtMs: now,
			Populated:     populated,
			Charged:       charged,
		}); err != nil {
			return stale, err
		}
		if _, err := bumpSliceGenTx(ctx, tx, ws, obs.name); err != nil {
			return stale, err
		}
		us := contractv1.UnleasedSlice{Unit: contractv1.UnitName(obs.name), Populated: populated != 0, FirstSeen: tsFromMs(now)}
		ws.unleasedSlices[obs.name] = us
		if err := insertEventTx(ctx, tx, ids, ws, now, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
			return stale, err
		}
	}
	return stale, nil
}

func (d *Daemon) handleFinishPhaseB(req writerReq) writerResp {
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	mem := req.mem
	if mem.totalMiB <= 0 {
		mem = d.ws.lastValidMem
	}

	next := d.ws.clone()
	res := req.phaseBResult
	var toStop []cleanupReq
	type endedLeaseEntry struct {
		id    string
		slice string
	}
	var endedLeases []endedLeaseEntry
	type verifiedEntry struct {
		id    string
		slice string
	}
	var verifiedCommitted []verifiedEntry
	var committedSnap *readSnapshot
	var stalePhaseB bool
	preTxGen := d.ws.sliceGen

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)

		for _, lid := range res.countersLostIDs {
			l, lerr := q.GetLeaseByID(req.ctx, lid)
			if lerr != nil {
				if errors.Is(lerr, sql.ErrNoRows) {
					continue
				}
				return lerr
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			if res.sliceGens[lid] != preTxGen[sn] {
				stalePhaseB = true
				continue
			}
			next.leaseCountersLost[lid] = true
			if err := persistLeaseCountersLostTx(req.ctx, tx, lid); err != nil {
				return err
			}
			if _, err := bumpSliceGenTx(req.ctx, tx, &next, sn); err != nil {
				return err
			}
		}

		for _, lid := range res.verifiedIDs {
			l, lerr := q.GetLeaseByID(req.ctx, lid)
			if lerr != nil {
				if errors.Is(lerr, sql.ErrNoRows) {
					continue
				}
				return lerr
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			if res.sliceGens[lid] != preTxGen[sn] || !d.canVerifySliceInMem(sn, res.verifiedGens[lid], res.rescanGen, true) {
				stalePhaseB = true
				continue
			}
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = ?
				WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, lid); err != nil {
				return err
			}
			if _, err := bumpSliceGenTx(req.ctx, tx, &next, sn); err != nil {
				return err
			}
			verifiedCommitted = append(verifiedCommitted, verifiedEntry{id: lid, slice: sn})
		}
		cgIDs := make([]string, 0, len(res.verifiedCgroup))
		for lid := range res.verifiedCgroup {
			cgIDs = append(cgIDs, lid)
		}
		slices.Sort(cgIDs)
		for _, lid := range cgIDs {
			cgID := res.verifiedCgroup[lid]
			if !cgID.valid {
				continue
			}
			l, lerr := q.GetLeaseByID(req.ctx, lid)
			if lerr != nil {
				if errors.Is(lerr, sql.ErrNoRows) {
					continue
				}
				return lerr
			}
			st := contractv1.LeaseState(l.State)
			if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
				continue
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			if res.sliceGens[lid] != preTxGen[sn] {
				stalePhaseB = true
				continue
			}
			mutated := false
			if prevID, had := next.leaseCgroupID[lid]; had && prevID.replacedBy(cgID) {
				next.leaseCountersLost[lid] = true
				if err := persistLeaseCountersLostTx(req.ctx, tx, lid); err != nil {
					return err
				}
				mutated = true
			}
			next.leaseCgroupID[lid] = cgID
			if cgroupIDDiffersFromLease(l, cgID) {
				if err := persistLeaseCgroupIDTx(req.ctx, tx, lid, cgID); err != nil {
					return err
				}
				mutated = true
			}
			if mutated {
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, sn); err != nil {
					return err
				}
			}
		}
		// R7-3 / review 0013 principle 2: On restart, baseline comes from DB (restored in phase A),
		// never overwritten by the first sample. Only persist when no baseline existed in DB.
		memIDs := make([]string, 0, len(res.memSamples))
		for lid := range res.memSamples {
			memIDs = append(memIDs, lid)
		}
		slices.Sort(memIDs)
		for _, lid := range memIDs {
			mp := res.memSamples[lid]
			if mp.sliceGen != preTxGen[mp.sliceName] {
				stalePhaseB = true
				continue
			}
			prev, hasBase := next.leaseMemBaseline[lid]
			if !hasBase {
				next.leaseMemBaseline[lid] = mp.ev
				if err := persistLeaseMemBaselineIfNullTx(req.ctx, tx, lid, mp.ev); err != nil {
					return err
				}
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, mp.sliceName); err != nil {
					return err
				}
			} else if mp.ev.high > prev.high || mp.ev.max > prev.max {
				if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, mp, nowWallMs); err != nil {
					return err
				}
			}
		}

		leasesEndedB := 0
		for _, lid := range res.missingDrainIDs {
			l, err := q.GetLeaseByID(req.ctx, lid)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if contractv1.LeaseState(l.State) != contractv1.LeaseStateDraining {
				continue
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			if res.sliceGens[lid] != preTxGen[sn] {
				stalePhaseB = true
				continue
			}
			toState, er := drainingFinalState(l.EndReason.String)
			u := effectiveTerminalUsage(&next, l.ID, sliceUsage{measured: false})
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			endedLeases = append(endedLeases, endedLeaseEntry{id: l.ID, slice: sn})
			leasesEndedB++
		}

		emptyDrainIDs := make([]string, 0, len(res.emptyDrainUsage))
		for lid := range res.emptyDrainUsage {
			emptyDrainIDs = append(emptyDrainIDs, lid)
		}
		slices.Sort(emptyDrainIDs)
		for _, lid := range emptyDrainIDs {
			obs := res.emptyDrainUsage[lid]
			l, err := q.GetLeaseByID(req.ctx, lid)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if contractv1.LeaseState(l.State) != contractv1.LeaseStateDraining {
				continue
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			if obs.sliceGen != preTxGen[sn] {
				stalePhaseB = true
				continue
			}
			toState, er := drainingFinalState(l.EndReason.String)
			if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, obs, true, nowBootMs, nowWallMs); err != nil {
				return err
			}
			toStop = append(toStop, cleanupReq{sliceName: sn})
			endedLeases = append(endedLeases, endedLeaseEntry{id: l.ID, slice: sn})
			leasesEndedB++
		}

		staleOrphanUnits := make(map[string]bool)
		for _, obs := range res.orphans {
			if obs.gen != preTxGen[obs.name] {
				staleOrphanUnits[obs.name] = true
			}
		}
		staleOrphans, err := recordOrphansTx(req.ctx, tx, idSrc, &next, preTxGen, res.orphans, nowWallMs)
		if err != nil {
			return err
		}
		if staleOrphans {
			stalePhaseB = true
		}
		// Delete only persisted preparation rows that phase B resolved in this same transaction
		// (confirmed absent/stopped, owned by a charged lease, or atomically converted to orphan_slices).
		for _, unit := range res.resolvedPrepUnits {
			if staleOrphanUnits[unit] {
				continue
			}
			if err := q.DeleteSlicePreparation(req.ctx, unit); err != nil {
				return err
			}
			if _, err := bumpSliceGenTx(req.ctx, tx, &next, unit); err != nil {
				return err
			}
			delete(next.recoveredPrepCharges, unit)
		}

		next.recovering = false
		next.modePrereqsOK = res.modePrereqsOK
		next.dbusReachable = true
		next.classSlicesPresent = true
		next.lastReconcileBootMs = nowBootMs
		next.lastPeriodicReinspectBootMs = nowBootMs

		if _, err := tx.ExecContext(req.ctx,
			"UPDATE daemon_starts SET reclaim_done_at_ms = ? WHERE epoch = ?",
			nowWallMs, next.epoch); err != nil {
			return err
		}

		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindReclaimDone, nil, nil, contractv1.ReclaimPayload{
			SessionsRenewed: next.phaseASessionsRenewed,
			SessionsEnded:   next.phaseASessionsEnded,
			SlicesKept:      res.slicesKept,
			SlicesStopped:   res.slicesStopped,
			SlicesOrphaned:  res.slicesOrphaned,
			LeasesEnded:     next.phaseALeasesEnded + leasesEndedB,
		}); err != nil {
			return err
		}

		// Run one pass now that recovering is false (ADR-0001 §8).
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		if err := d.refreshAlertsTx(req.ctx, tx, &next, nowBootMs); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit phase B"}}
	}

	for _, v := range verifiedCommitted {
		_ = d.markSliceVerifiedInMem(v.id, v.slice, res.verifiedGens[v.id], res.rescanGen, true)
	}
	d.finishWatcherRescan(res.rescanGen)
	d.ws = next
	d.snap.Store(committedSnap)
	for _, el := range endedLeases {
		d.pruneLeaseInMem(el.id, el.slice)
	}
	d.setDBWritable(true)
	d.setCgroupHealth(true, true)
	d.broadcast()

	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	if stalePhaseB {
		d.triggerReconcile()
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleFinishPrep(req writerReq) writerResp {
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	pf := req.prepFinish

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	mem := req.mem
	if mem.totalMiB <= 0 {
		mem = d.ws.lastValidMem
	}

	preTxGen := d.ws.sliceGen[pf.sliceName]
	next := d.ws.clone()
	if next.preparing != nil && next.preparing.leaseID == pf.leaseID {
		next.preparing = nil
		next.prepWaitCh = nil
		next.prepLaunchedID = ""
	}

	var outcome prepCommitOutcome
	var finalView contractv1.LeaseView
	var committedSnap *readSnapshot
	var prepFailedLeaseID string
	var cleanupGen uint64

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		l, err := q.GetLeaseByID(req.ctx, pf.leaseID)
		if err != nil {
			return err
		}
		s, err := q.GetSession(req.ctx, l.SessionID)
		if err != nil {
			return err
		}

		// Record populated/unreadable orphan discovered during prep (R6-2, R7-2, pinned rule 19, review 0013 principle 1).
		if pf.orphanPopulated != "" {
			next.orphanCharges[pf.orphanPopulated] = orphanCharge{
				leaseID:   l.ID,
				seq:       l.Seq,
				sliceName: pf.orphanPopulated,
				need:      needFromLease(l),
			}
			if err := q.UpsertOrphanSlice(req.ctx, store.UpsertOrphanSliceParams{
				Unit:          pf.orphanPopulated,
				LeaseID:       sql.NullString{String: l.ID, Valid: true},
				FirstSeenAtMs: nowWallMs,
				Populated:     1,
				Charged:       1,
			}); err != nil {
				return err
			}
			if _, err := bumpSliceGenTx(req.ctx, tx, &next, pf.orphanPopulated); err != nil {
				return err
			}
			if _, exists := next.unleasedSlices[pf.orphanPopulated]; !exists {
				us := contractv1.UnleasedSlice{
					Unit:      contractv1.UnitName(pf.orphanPopulated),
					Populated: true,
					FirstSeen: tsFromMs(nowWallMs),
				}
				next.unleasedSlices[pf.orphanPopulated] = us
				if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
					return err
				}
			}
		}

		sliceOK := pf.sliceOK
		needCleanupHold := pf.needCleanupHold
		if sliceOK && contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued {
			// R6-3 / review 0015 item 1: Confirm neither durable slice generation nor in-memory removal/rescan
			// invalidated this slice while prep was in flight.
			if pf.sliceGen != preTxGen || !d.canVerifySliceInMem(pf.sliceName, pf.verifiedGen, pf.verifiedRGen, false) {
				sliceOK = false
				needCleanupHold = true
				if pf.failOp == "" {
					pf.failOp = contractv1.EnforcementPayloadOperationStartUnit
				}
				if pf.failErr == "" {
					pf.failErr = "slice invalidated before grant commit"
				}
			}
		}

		if sliceOK {
			// ADR-0001 §7.1 step 4 + R6-9 + R6-12: recheck session active & not expired, lease queued,
			// enforcement prerequisites healthy, class not paused, fit.
			canGrant := false
			sessDeadline, hasDL := next.sessionDeadlines[s.ID]
			sessAlive := contractv1.SessionState(s.State) == contractv1.SessionStateActive && (!hasDL || sessDeadline > nowBootMs)
			if sessAlive && contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued {
				pSnap, _, _, _, _, err := d.buildPolicySnapshotTx(req.ctx, tx, mem, next.hasGPU, next.leaseGrantedBoot, next.leasePublished, &next.gpuLockDelayUntilBoot, next.cgroupInput())
				if err != nil {
					return err
				}
				canGrant = leaseFitsNow(pSnap, l)
			}

			if canGrant {
				waits, err := loadLeaseWaits(req.ctx, tx, l.ID)
				if err != nil {
					return err
				}
				pq := policy.Queued{
					ID:        l.ID,
					Seq:       l.Seq,
					Need:      needFromLease(l),
					Folded:    waits,
					MarkMs:    l.WaitMarkBootMs.Int64,
					Published: next.leasePublished[l.ID],
				}
				fold, err := safeExitFold(pq, nowBootMs)
				if err != nil {
					return err
				}
				if fold.Ms > 0 {
					if err := q.AddLeaseWait(req.ctx, store.AddLeaseWaitParams{
						LeaseID: l.ID,
						Reason:  string(fold.Reason),
						WaitMs:  fold.Ms,
					}); err != nil {
						return err
					}
					waits[fold.Reason] += fold.Ms
				}

				var memHighNull, memMaxNull sql.NullInt64
				if pf.wantProps.memHighMiB > 0 {
					memHighNull = sql.NullInt64{Int64: pf.wantProps.memHighMiB, Valid: true}
					memMaxNull = sql.NullInt64{Int64: pf.wantProps.memMaxMiB, Valid: true}
				}
				cgDevNull, cgInoNull := cgroupIDSQL(pf.cgID)
				initMemBase := sliceMemEvents{}
				if pf.hasInitialMemEv {
					initMemBase = pf.initialMemEv
				}
				if _, err := tx.ExecContext(req.ctx, `
					UPDATE leases SET state = 'granted', granted_at_ms = ?, granted_boot_ms = ?,
					       mode = 'cgroup', cpu_weight = ?, mem_high_mib = ?, mem_max_mib = ?,
					       verified_epoch = ?, cgroup_dev = ?, cgroup_ino = ?,
					       mem_high_baseline = ?, mem_max_baseline = ?,
					       wait_mark_boot_ms = NULL, published_reasons_json = NULL, retry_at_boot_ms = NULL,
					       rev = rev + 1
					WHERE id = ? AND state = 'queued'`,
					nowWallMs, nowBootMs, int64(pf.wantProps.cpuWeight), memHighNull, memMaxNull,
					next.epoch, cgDevNull, cgInoNull, initMemBase.high, initMemBase.max, l.ID); err != nil {
					return err
				}
				if err := q.DeleteSlicePreparation(req.ctx, pf.sliceName); err != nil {
					return err
				}
				if err := q.DeleteOrphanSlice(req.ctx, pf.sliceName); err != nil {
					return err
				}
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, pf.sliceName); err != nil {
					return err
				}
				// The verified empty slice now belongs to the granted lease.
				delete(next.orphanCharges, pf.sliceName)
				delete(next.unleasedSlices, pf.sliceName)
				next.leaseGrantedBoot[l.ID] = nowBootMs
				delete(next.leaseRetryAt, l.ID)
				delete(next.leasePublished, l.ID)
				if pf.cgID.valid {
					next.leaseCgroupID[l.ID] = pf.cgID
				}
				next.leaseMemBaseline[l.ID] = initMemBase
				if l.MaxHoldS.Valid && !l.HoldOverdueAlertedAtMs.Valid {
					next.grantedAlerts[l.ID] = grantedAlertInfo{
						alertOriginBootMs: nowBootMs,
						maxHoldMs:         l.MaxHoldS.Int64 * 1000,
					}
				}

				waited := int(sumWaitMap(waits))
				wm := buildWaitMsByReason(waits)
				if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindLeaseGranted, &l.ID, &l.SessionID, contractv1.TransitionPayload{
					Seq:            contractv1.LeaseSeq(l.Seq),
					FromState:      string(contractv1.LeaseStateQueued),
					ToState:        contractv1.LeaseStateGranted,
					Class:          enum.Class(l.Class),
					Tenant:         enum.Tenant(l.Tenant),
					EndReason:      nil,
					WaitedMs:       &waited,
					WaitMsByReason: &wm,
				}); err != nil {
					return err
				}
				outcome = prepOutcomeGranted
			} else {
				// Ownership is durable until proven gone (review 0014): keep slice_preparations
				// through detached cleanup so a populated stray atomically becomes a charged orphan
				// and a restart before cleanup completes cannot grant a conflicting lease.
				g, err := bumpSliceGenTx(req.ctx, tx, &next, pf.sliceName)
				if err != nil {
					return err
				}
				cleanupGen = g
				next.prepCleanup = &prepCleanupHold{
					leaseID:       l.ID,
					sliceName:     pf.sliceName,
					need:          needFromLease(l),
					seq:           l.Seq,
					gen:           cleanupGen,
					startedBootMs: pf.startedBootMs,
				}
				outcome = prepOutcomeAborted
			}
		} else {
			// Slice could not be made: emit one enforcement_error (ADR-0001 §7.1 step 4, pinned rule 5).
			// R6-13: If this is a try-once request (wait_timeout_s == 0), end it in this pass via
			// one-shot prepFailedLeaseID without ever inserting a retry timer into next.leaseRetryAt.
			if contractv1.LeaseState(l.State) != contractv1.LeaseStateQueued {
				delete(next.leaseRetryAt, l.ID)
			} else if l.WaitTimeoutS.Valid && l.WaitTimeoutS.Int64 == 0 {
				delete(next.leaseRetryAt, l.ID)
				prepFailedLeaseID = l.ID
			} else {
				retryAt := nowBootMs + prepRetryDelayMs
				next.leaseRetryAt[l.ID] = retryAt
				if _, err := tx.ExecContext(req.ctx, `
					UPDATE leases SET retry_at_boot_ms = ?
					WHERE id = ? AND state = 'queued'`, retryAt, l.ID); err != nil {
					return err
				}
			}
			// Pinned rules 9 & 18 (review 0014): delete slice_preparations only when the slice is
			// verified absent or atomically converted to a durable orphan in this transaction.
			// Otherwise keep slice_preparations and hold capacity until detached cleanup completes.
			if !needCleanupHold && (pf.sliceAbsent || pf.orphanPopulated != "") {
				if err := q.DeleteSlicePreparation(req.ctx, pf.sliceName); err != nil {
					return err
				}
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, pf.sliceName); err != nil {
					return err
				}
			} else {
				g, err := bumpSliceGenTx(req.ctx, tx, &next, pf.sliceName)
				if err != nil {
					return err
				}
				cleanupGen = g
				next.prepCleanup = &prepCleanupHold{
					leaseID:       l.ID,
					sliceName:     pf.sliceName,
					need:          needFromLease(l),
					seq:           l.Seq,
					gen:           cleanupGen,
					startedBootMs: pf.startedBootMs,
				}
			}
			op := pf.failOp
			if op == "" {
				op = contractv1.EnforcementPayloadOperationStartUnit
			}
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, nil, nil, contractv1.EnforcementPayload{
				Operation: op,
				Unit:      contractv1.UnitName(pf.sliceName),
				DbusError: truncateDBusErr(pf.failErr),
			}); err != nil {
				return err
			}
			outcome = prepOutcomeFailed
		}

		// Run scheduler pass (may time out failed try-once, update waits, or pick the next lease to prepare).
		if err := d.runPassTxWithFailed(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall, prepFailedLeaseID); err != nil {
			return err
		}
		if err := d.refreshAlertsTx(req.ctx, tx, &next, nowBootMs); err != nil {
			return err
		}
		updated, err := q.GetLeaseByID(req.ctx, l.ID)
		if err != nil {
			return err
		}
		finalView, err = d.buildLeaseViewTx(
			req.ctx, tx, updated, s.Holder, mem, next.hasGPU, nowBootMs, nowWall,
			nil, next.leaseGrantedBoot, next.leasePublished, &next.gpuLockDelayUntilBoot, next.cgroupInput(),
		)
		if err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit grant"}}
	}

	if outcome == prepOutcomeGranted {
		if !d.markSliceVerifiedInMem(pf.leaseID, pf.sliceName, pf.verifiedGen, pf.verifiedRGen, false) {
			d.triggerReconcile()
		}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneTerminalInMem(committedSnap)
	d.setDBWritable(true)
	if pf.sliceOK {
		d.setCgroupHealth(true, d.ws.classSlicesPresent)
	}
	d.broadcast()
	d.launchPrepIfPending()

	return writerResp{status: http.StatusOK, body: prepCommitReply{
		outcome:         outcome,
		needCleanupHold: next.prepCleanup != nil && next.prepCleanup.sliceName == pf.sliceName,
		cleanupGen:      cleanupGen,
		resp:            writerResp{status: http.StatusCreated, body: finalView},
	}}
}

func (d *Daemon) handleFinishPrepCleanup(req writerReq) writerResp {
	done := req.prepCleanupDone
	if d.ws.prepCleanup == nil || d.ws.prepCleanup.sliceName != done.sliceName {
		return writerResp{status: http.StatusOK}
	}
	if d.ws.prepCleanup.gen != done.gen || done.gen != d.ws.sliceGen[done.sliceName] {
		d.enqueueStopSlice(cleanupReq{
			sliceName:   d.ws.prepCleanup.sliceName,
			fenceGen:    d.ws.sliceGen[d.ws.prepCleanup.sliceName],
			prepCleanup: true,
		})
		return writerResp{status: http.StatusOK}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := req.mem
	if mem.totalMiB <= 0 {
		mem = d.ws.lastValidMem
	}

	isOrphan := done.outcome == prepCleanupOrphanPopulated || done.outcome == prepCleanupOrphanUnreadable

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	hold := *d.ws.prepCleanup
	next := d.ws.clone()
	next.prepCleanup = nil
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		if err := q.DeleteSlicePreparation(req.ctx, hold.sliceName); err != nil {
			return err
		}
		if isOrphan {
			// R7-2 (pinned rule 19, review 0013 principle 1): release hold, persist orphan_slice, keep capacity charged.
			next.orphanCharges[hold.sliceName] = orphanCharge{
				leaseID:   hold.leaseID,
				seq:       hold.seq,
				sliceName: hold.sliceName,
				need:      hold.need,
			}
			if err := q.UpsertOrphanSlice(req.ctx, store.UpsertOrphanSliceParams{
				Unit:          hold.sliceName,
				LeaseID:       sql.NullString{String: hold.leaseID, Valid: true},
				FirstSeenAtMs: nowWallMs,
				Populated:     1,
				Charged:       1,
			}); err != nil {
				return err
			}
			if _, exists := next.unleasedSlices[hold.sliceName]; !exists {
				us := contractv1.UnleasedSlice{
					Unit:      contractv1.UnitName(hold.sliceName),
					Populated: true,
					FirstSeen: tsFromMs(nowWallMs),
				}
				next.unleasedSlices[hold.sliceName] = us
				if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
					return err
				}
			}
			if done.outcome == prepCleanupOrphanUnreadable {
				errMsg := done.errStr
				if errMsg == "" {
					errMsg = "cgroup.events unreadable during cleanup"
				}
				if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, nil, nil, contractv1.EnforcementPayload{
					Operation: contractv1.EnforcementPayloadOperationReadCgroup,
					Unit:      contractv1.UnitName(hold.sliceName),
					DbusError: truncateDBusErr(errMsg),
				}); err != nil {
					return err
				}
			}
		}
		if _, err := bumpSliceGenTx(req.ctx, tx, &next, hold.sliceName); err != nil {
			return err
		}
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		if err := d.refreshAlertsTx(req.ctx, tx, &next, nowBootMs); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to finish prep cleanup"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handlePrepCleanupAlert(req writerReq) writerResp {
	ap := req.prepCleanupAlert
	if d.ws.prepCleanup == nil || d.ws.prepCleanup.sliceName != ap.sliceName ||
		d.ws.prepCleanup.gen != ap.gen || ap.gen != d.ws.sliceGen[ap.sliceName] {
		return writerResp{status: http.StatusOK}
	}
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	errMsg := ap.errStr
	if errMsg == "" {
		errMsg = "cleanup StopUnit keeps failing"
	}
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, nil, nil, contractv1.EnforcementPayload{
			Operation: contractv1.EnforcementPayloadOperationStopUnit,
			Unit:      contractv1.UnitName(ap.sliceName),
			DbusError: truncateDBusErr(errMsg),
		}); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to record cleanup alert"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK}
}

// handleGPUScanResult applies an asynchronous /proc GPU scan result from gpuScanWorkerLoop (R7-8).
func (d *Daemon) handleGPUScanResult(req writerReq) writerResp {
	dueReads := req.dueReads
	if !dueReads.hasGPU || dueReads.gpuScanGen < d.ws.lastGPUScanGen {
		return writerResp{status: http.StatusOK}
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	if dueReads.gpuScanErr != nil {
		d.ws.gpuScanOK = false
		d.ws.lastGPUScanGen = dueReads.gpuScanGen
		d.ws.nextGPUScanBootMs = nowBootMs + gpuScanIntervalMs
		d.publishSnapshotNoTx()
		return writerResp{status: http.StatusOK}
	}

	snap := d.snap.Load()
	var activeLeases []store.Lease
	if snap != nil {
		activeLeases = snap.activeLeases
	}
	unleased, nextTracked, emitDet, emitClr := classifyGPUHolders(d.opts.CgroupRoot, activeLeases, dueReads.gpuSamples, d.ws.gpuHolders, nowWallMs)
	if !emitDet && !emitClr {
		d.ws.gpuScanOK = true
		d.ws.lastGPUScanGen = dueReads.gpuScanGen
		d.ws.gpuHolders = nextTracked
		d.ws.gpuScan = contractv1.StatusCapacityGPUScan{
			ScanScope: contractv1.StatusCapacityGPUScanScanScopeOwnUid,
			ScannedAt: tsFromMs(nowWallMs),
			Unleased:  unleased,
		}
		d.ws.nextGPUScanBootMs = nowBootMs + gpuScanIntervalMs
		d.publishSnapshotNoTx()
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		activeNow, err := store.NewQueries(tx).ListActiveLeases(req.ctx)
		if err != nil {
			return err
		}
		ul, tr, det, clr := classifyGPUHolders(d.opts.CgroupRoot, activeNow, dueReads.gpuSamples, next.gpuHolders, nowWallMs)
		next.gpuScanOK = true
		next.lastGPUScanGen = dueReads.gpuScanGen
		next.gpuHolders = tr
		next.gpuScan = contractv1.StatusCapacityGPUScan{
			ScanScope: contractv1.StatusCapacityGPUScanScanScopeOwnUid,
			ScannedAt: tsFromMs(nowWallMs),
			Unleased:  ul,
		}
		if det {
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindGPUUnleasedDetected, nil, nil, contractv1.GPUUnleasedPayload{
				Holders: ul,
			}); err != nil {
				return err
			}
		} else if clr {
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindGPUUnleasedCleared, nil, nil, contractv1.GPUUnleasedPayload{
				Holders: []contractv1.UnleasedGPUHolder{},
			}); err != nil {
				return err
			}
		}
		next.nextGPUScanBootMs = nowBootMs + gpuScanIntervalMs
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit GPU scan"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK}
}

func leaseFitsNow(s policy.Snapshot, l store.Lease) bool {
	if s.Recovering || s.Paused[enum.Class(l.Class)] {
		return false
	}
	// R6-9: Missing cgroup delegation blocks grants in leaseFitsNow as well as policy.Pass.
	if s.Mode == enum.ModeCgroup && s.EnforcementDown {
		return false
	}
	var usedCPU int
	var usedMem int64
	var gpuUsed int
	var interUsed int
	for _, c := range s.Charged {
		usedCPU += c.Need.CPU
		usedMem += c.Need.MemMiB
		if c.Need.GPU {
			gpuUsed++
		}
		if c.Need.Class == enum.ClassInteractive && c.Need.Tenant == enum.Tenant(l.Tenant) {
			interUsed++
		}
	}
	if int(l.CpuTokens) > 0 && int(l.CpuTokens) > s.CPUCapacity-usedCPU {
		return false
	}
	if l.MemMib > 0 && (l.MemMib > s.MemBudgetMiB-usedMem || s.MemAvailableMiB-l.MemMib < s.MemLiveFloorMiB) {
		return false
	}
	if l.Gpu == string(contractv1.GPUExclusive) && (!s.HasGPU || gpuUsed > 0) {
		return false
	}
	if enum.Class(l.Class) == enum.ClassInteractive && interUsed >= s.InteractiveMaxPerTenant {
		return false
	}
	return true
}

func (d *Daemon) handleApplyLiveReconcile(req writerReq) writerResp {
	res := req.reconcileResult
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	mem := req.mem
	if mem.totalMiB <= 0 {
		mem = d.ws.lastValidMem
	}

	// Filter reconcile findings against the current committed snapshot so a no-op reconcile
	// never opens a SQLite write transaction or resets db_writable (step-3 pinned rule 2).
	snap := d.snap.Load()
	activeByID := make(map[string]store.Lease)
	hasQueued := false
	if snap != nil {
		for _, l := range snap.activeLeases {
			activeByID[l.ID] = l
			if contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued {
				hasQueued = true
			}
		}
	}

	var filteredVerifiedDB []string
	var verifiedInMemOnly []struct {
		id    string
		slice string
	}
	var preStaleMismatch bool
	preTxGen := d.ws.sliceGen
	isLeaseFresh := func(l store.Lease) bool {
		sn := leaseSliceName(enum.Class(l.Class), l.ID)
		if res.sliceGens[l.ID] != preTxGen[sn] {
			preStaleMismatch = true
			return false
		}
		return true
	}

	for _, lid := range res.verifiedIDs {
		l, ok := activeByID[lid]
		if !ok {
			continue
		}
		st := contractv1.LeaseState(l.State)
		if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
			continue
		}
		if !isLeaseFresh(l) {
			continue
		}
		sn := leaseSliceName(enum.Class(l.Class), l.ID)
		if !d.canVerifySliceInMem(sn, res.verifiedGens[lid], res.rescanGen, res.fullRescan) {
			preStaleMismatch = true
			continue
		}
		if l.VerifiedEpoch.Valid && l.VerifiedEpoch.Int64 == d.ws.epoch {
			verifiedInMemOnly = append(verifiedInMemOnly, struct {
				id    string
				slice string
			}{id: lid, slice: sn})
		} else {
			filteredVerifiedDB = append(filteredVerifiedDB, lid)
		}
	}

	var filteredInvalidated []string
	for _, lid := range res.invalidatedIDs {
		l, ok := activeByID[lid]
		if ok {
			st := contractv1.LeaseState(l.State)
			if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && l.VerifiedEpoch.Valid {
				if !isLeaseFresh(l) {
					continue
				}
				filteredInvalidated = append(filteredInvalidated, lid)
				continue
			}
		}
		d.clearInvalidationPending(lid)
	}

	var filteredMissingDrain []string
	for _, lid := range res.missingDrainIDs {
		if l, ok := activeByID[lid]; ok && contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining {
			if !isLeaseFresh(l) {
				continue
			}
			filteredMissingDrain = append(filteredMissingDrain, lid)
		}
	}

	filteredEmptyDrain := make(map[string]sliceObservation, len(res.emptyDrainUsage))
	for lid, obs := range res.emptyDrainUsage {
		if l, ok := activeByID[lid]; ok && contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining {
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			if obs.sliceGen != preTxGen[sn] {
				preStaleMismatch = true
				continue
			}
			filteredEmptyDrain[lid] = obs
		}
	}

	filteredOrphans := make([]orphanObservation, 0, len(res.orphans))
	var newOrphan, orphanRemoved, orphanPopChanged, orphanChargeCleared bool
	for _, obs := range res.orphans {
		if obs.gen != preTxGen[obs.name] {
			preStaleMismatch = true
			continue
		}
		filteredOrphans = append(filteredOrphans, obs)
		if obs.pop == popAbsent {
			if _, exists := d.ws.unleasedSlices[obs.name]; exists {
				orphanRemoved = true
			}
			if _, charged := d.ws.orphanCharges[obs.name]; charged {
				orphanChargeCleared = true
			}
		} else if existing, exists := d.ws.unleasedSlices[obs.name]; !exists {
			newOrphan = true
		} else if existing.Populated != (obs.pop != popEmpty) {
			orphanPopChanged = true
		}
	}

	// Review 0013 principle 2: detect any recovery fact (counters_lost, cgroup identity, missing baseline)
	// that must be persisted so it survives a restart.
	newCountersLost := make(map[string]bool)
	for _, lid := range res.countersLostIDs {
		if l, ok := activeByID[lid]; ok {
			st := contractv1.LeaseState(l.State)
			if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && l.CountersLost == 0 {
				if !isLeaseFresh(l) {
					continue
				}
				newCountersLost[lid] = true
			}
		}
	}
	newCgroupIDs := make(map[string]cgroupIdentity)
	freshVerifiedCgroup := make(map[string]cgroupIdentity, len(res.verifiedCgroup))
	for lid, cgID := range res.verifiedCgroup {
		l, ok := activeByID[lid]
		if !ok || !cgID.valid {
			continue
		}
		st := contractv1.LeaseState(l.State)
		if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
			continue
		}
		if !isLeaseFresh(l) {
			continue
		}
		freshVerifiedCgroup[lid] = cgID
		if prevID, had := d.ws.leaseCgroupID[lid]; had && prevID.replacedBy(cgID) && l.CountersLost == 0 {
			newCountersLost[lid] = true
		}
		if cgroupIDDiffersFromLease(l, cgID) {
			newCgroupIDs[lid] = cgID
		}
	}

	// R7-3 / review 0013 principle 2: Check memory.events growth against persisted baselines without overwriting them.
	var throttlePayloads []memoryEventsPayload
	newMemBaselines := make(map[string]sliceMemEvents)
	memSampleIDs := make([]string, 0, len(res.memSamples))
	for lid := range res.memSamples {
		memSampleIDs = append(memSampleIDs, lid)
	}
	slices.Sort(memSampleIDs)
	for _, lid := range memSampleIDs {
		mp := res.memSamples[lid]
		l, ok := activeByID[lid]
		if !ok {
			continue
		}
		st := contractv1.LeaseState(l.State)
		if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
			continue
		}
		if mp.sliceGen != preTxGen[mp.sliceName] {
			preStaleMismatch = true
			continue
		}
		if prev, hasBase := d.ws.leaseMemBaseline[lid]; hasBase {
			if !l.MemThrottleAlertedAtMs.Valid && (mp.ev.high > prev.high || mp.ev.max > prev.max) {
				throttlePayloads = append(throttlePayloads, mp)
			}
		} else if !l.MemHighBaseline.Valid {
			newMemBaselines[lid] = mp.ev
		}
	}

	// R6-9 / R7-4: Any prerequisite change (loss OR recovery) while queued leases exist must publish wait changes.
	prereqsChanged := res.modePrereqsOK != d.ws.modePrereqsOK
	needWrite := len(filteredVerifiedDB) > 0 || len(filteredInvalidated) > 0 || len(filteredMissingDrain) > 0 ||
		len(filteredEmptyDrain) > 0 || newOrphan || orphanRemoved || orphanPopChanged ||
		len(throttlePayloads) > 0 || len(newCountersLost) > 0 || len(newCgroupIDs) > 0 || len(newMemBaselines) > 0 ||
		(prereqsChanged && hasQueued) || (orphanChargeCleared && hasQueued)
	if !needWrite {
		staleMismatch := preStaleMismatch
		for _, v := range verifiedInMemOnly {
			if !d.markSliceVerifiedInMem(v.id, v.slice, res.verifiedGens[v.id], res.rescanGen, res.fullRescan) {
				staleMismatch = true
			}
		}
		d.ws.modePrereqsOK = res.modePrereqsOK
		for lid, cgID := range freshVerifiedCgroup {
			d.ws.leaseCgroupID[lid] = cgID
		}
		if res.dbusOK {
			d.ws.dbusReachable = true
			d.setCgroupHealth(true, d.ws.classSlicesPresent)
		}
		if res.fullRescan && len(filteredInvalidated) == 0 && !staleMismatch {
			d.finishWatcherRescan(res.rescanGen)
		}
		d.publishSnapshotNoTx()
		if staleMismatch {
			d.triggerReconcile()
		}
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	next := d.ws.clone()
	var toStop []cleanupReq
	type endedLeaseEntry struct {
		id    string
		slice string
	}
	var endedLeases []endedLeaseEntry
	type verifiedEntry struct {
		id    string
		slice string
	}
	var verifiedCommitted []verifiedEntry
	staleMismatch := preStaleMismatch
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		for lid := range newCountersLost {
			next.leaseCountersLost[lid] = true
			if err := persistLeaseCountersLostTx(req.ctx, tx, lid); err != nil {
				return err
			}
			if l, ok := activeByID[lid]; ok {
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
					return err
				}
			}
		}
		for _, lid := range filteredInvalidated {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, lid); err != nil {
				return err
			}
			if l, ok := activeByID[lid]; ok {
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
					return err
				}
			}
		}
		for _, lid := range filteredVerifiedDB {
			l, lerr := q.GetLeaseByID(req.ctx, lid)
			if lerr != nil {
				if errors.Is(lerr, sql.ErrNoRows) {
					continue
				}
				return lerr
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			if !d.canVerifySliceInMem(sn, res.verifiedGens[lid], res.rescanGen, res.fullRescan) {
				staleMismatch = true
				continue
			}
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = ?
				WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, lid); err != nil {
				return err
			}
			if _, err := bumpSliceGenTx(req.ctx, tx, &next, sn); err != nil {
				return err
			}
			verifiedCommitted = append(verifiedCommitted, verifiedEntry{id: lid, slice: sn})
		}
		for lid, cgID := range freshVerifiedCgroup {
			l, ok := activeByID[lid]
			if !ok || !cgID.valid {
				continue
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			mutated := false
			if prevID, had := next.leaseCgroupID[lid]; had && prevID.replacedBy(cgID) {
				next.leaseCountersLost[lid] = true
				if err := persistLeaseCountersLostTx(req.ctx, tx, lid); err != nil {
					return err
				}
				mutated = true
			}
			next.leaseCgroupID[lid] = cgID
			if _, changed := newCgroupIDs[lid]; changed {
				if err := persistLeaseCgroupIDTx(req.ctx, tx, lid, cgID); err != nil {
					return err
				}
				mutated = true
			}
			if mutated {
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, sn); err != nil {
					return err
				}
			}
		}
		for _, mp := range throttlePayloads {
			if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, mp, nowWallMs); err != nil {
				return err
			}
		}
		for _, lid := range memSampleIDs {
			if ev, needPersist := newMemBaselines[lid]; needPersist {
				next.leaseMemBaseline[lid] = ev
				if err := persistLeaseMemBaselineIfNullTx(req.ctx, tx, lid, ev); err != nil {
					return err
				}
				if l, ok := activeByID[lid]; ok {
					if _, err := bumpSliceGenTx(req.ctx, tx, &next, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
						return err
					}
				}
			}
		}

		needPass := hasQueued && (prereqsChanged || orphanChargeCleared || newOrphan)
		next.modePrereqsOK = res.modePrereqsOK

		for _, lid := range filteredMissingDrain {
			l, err := q.GetLeaseByID(req.ctx, lid)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if contractv1.LeaseState(l.State) != contractv1.LeaseStateDraining {
				continue
			}
			toState, er := drainingFinalState(l.EndReason.String)
			u := effectiveTerminalUsage(&next, l.ID, sliceUsage{measured: false})
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			endedLeases = append(endedLeases, endedLeaseEntry{id: l.ID, slice: leaseSliceName(enum.Class(l.Class), l.ID)})
			needPass = true
		}

		emptyDrainIDs := make([]string, 0, len(filteredEmptyDrain))
		for lid := range filteredEmptyDrain {
			emptyDrainIDs = append(emptyDrainIDs, lid)
		}
		slices.Sort(emptyDrainIDs)
		for _, lid := range emptyDrainIDs {
			obs := filteredEmptyDrain[lid]
			l, err := q.GetLeaseByID(req.ctx, lid)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if contractv1.LeaseState(l.State) != contractv1.LeaseStateDraining {
				continue
			}
			toState, er := drainingFinalState(l.EndReason.String)
			if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, obs, true, nowBootMs, nowWallMs); err != nil {
				return err
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			toStop = append(toStop, cleanupReq{sliceName: sn})
			endedLeases = append(endedLeases, endedLeaseEntry{id: l.ID, slice: sn})
			needPass = true
		}

		staleOrphans, err := recordOrphansTx(req.ctx, tx, idSrc, &next, preTxGen, filteredOrphans, nowWallMs)
		if err != nil {
			return err
		}
		if staleOrphans {
			staleMismatch = true
		}
		if res.dbusOK {
			next.dbusReachable = true
		}
		if needPass {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		if err := d.refreshAlertsTx(req.ctx, tx, &next, nowBootMs); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply live reconcile"}}
	}

	for _, v := range verifiedInMemOnly {
		if !d.markSliceVerifiedInMem(v.id, v.slice, res.verifiedGens[v.id], res.rescanGen, res.fullRescan) {
			staleMismatch = true
		}
	}
	for _, v := range verifiedCommitted {
		if !d.markSliceVerifiedInMem(v.id, v.slice, res.verifiedGens[v.id], res.rescanGen, res.fullRescan) {
			staleMismatch = true
		}
	}
	for _, lid := range filteredInvalidated {
		d.clearInvalidationPending(lid)
	}
	if res.fullRescan && len(filteredInvalidated) == 0 && !staleMismatch {
		d.finishWatcherRescan(res.rescanGen)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	for _, el := range endedLeases {
		d.pruneLeaseInMem(el.id, el.slice)
	}
	d.setDBWritable(true)
	if res.dbusOK {
		d.setCgroupHealth(true, d.ws.classSlicesPresent)
	}
	d.broadcast()
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	if staleMismatch {
		d.triggerReconcile()
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleApplyPeriodicReinspect(req writerReq) writerResp {
	res := req.periodicResult
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	mem := req.mem
	if mem.totalMiB <= 0 {
		mem = d.ws.lastValidMem
	}

	snap := d.snap.Load()
	activeByID := make(map[string]store.Lease)
	hasQueued := false
	if snap != nil {
		for _, l := range snap.activeLeases {
			activeByID[l.ID] = l
			if contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued {
				hasQueued = true
			}
		}
	}

	preTxGen := d.ws.sliceGen
	staleMismatch := false
	isLeaseFresh := func(l store.Lease) bool {
		sn := leaseSliceName(enum.Class(l.Class), l.ID)
		if res.sliceGens[l.ID] != preTxGen[sn] {
			staleMismatch = true
			return false
		}
		return true
	}

	var filteredInvalidated []string
	for _, lid := range res.invalidatedIDs {
		if l, ok := activeByID[lid]; ok {
			st := contractv1.LeaseState(l.State)
			if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && l.VerifiedEpoch.Valid {
				if !isLeaseFresh(l) {
					continue
				}
				filteredInvalidated = append(filteredInvalidated, lid)
				continue
			}
		}
		d.clearInvalidationPending(lid)
	}

	var filteredMissingDrain []string
	for _, lid := range res.missingDrainIDs {
		if l, ok := activeByID[lid]; ok && contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining {
			if !isLeaseFresh(l) {
				continue
			}
			filteredMissingDrain = append(filteredMissingDrain, lid)
		}
	}

	filteredEmptyDrain := make(map[string]sliceObservation, len(res.emptyDrainUsage))
	for lid, obs := range res.emptyDrainUsage {
		if l, ok := activeByID[lid]; ok && contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining {
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			if obs.sliceGen != preTxGen[sn] {
				staleMismatch = true
				continue
			}
			filteredEmptyDrain[lid] = obs
		}
	}

	// R7-7 (R6-3, review 0013 principle 2): Detect cgroup identity replacement on periodic re-read,
	// invalidate verification, and persist counters_lost / cgroup identity.
	replacedInval := make(map[string]bool)
	newCountersLost := make(map[string]bool)
	newCgroupIDs := make(map[string]cgroupIdentity)
	freshCgIDs := make(map[string]cgroupIdentity, len(res.cgIDs))
	needReconcileReplaced := false
	for lid, cgID := range res.cgIDs {
		l, ok := activeByID[lid]
		if !ok {
			continue
		}
		st := contractv1.LeaseState(l.State)
		if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
			continue
		}
		if !isLeaseFresh(l) {
			continue
		}
		if cgID.valid {
			freshCgIDs[lid] = cgID
			if prevID, had := d.ws.leaseCgroupID[lid]; had && prevID.replacedBy(cgID) {
				needReconcileReplaced = true
				if l.CountersLost == 0 {
					newCountersLost[lid] = true
				}
				if l.VerifiedEpoch.Valid {
					d.markLeaseUnverifiedInMem(lid)
					replacedInval[lid] = true
				} else {
					d.markLeaseUnverifiedOnlyInMem(lid)
				}
			}
			if cgroupIDDiffersFromLease(l, cgID) {
				newCgroupIDs[lid] = cgID
			}
		}
	}
	if len(replacedInval) > 0 {
		seen := make(map[string]bool, len(filteredInvalidated))
		for _, lid := range filteredInvalidated {
			seen[lid] = true
		}
		for lid := range replacedInval {
			if !seen[lid] {
				filteredInvalidated = append(filteredInvalidated, lid)
			}
		}
		slices.Sort(filteredInvalidated)
	}

	// Track memory throttle event growth without blindly overwriting baselines (R7-3 / R6-17 / review 0013 principle 2).
	var throttlePayloads []memoryEventsPayload
	newMemBaselines := make(map[string]sliceMemEvents)
	memIDs := make([]string, 0, len(res.memEvents))
	for lid := range res.memEvents {
		memIDs = append(memIDs, lid)
	}
	slices.Sort(memIDs)
	for _, lid := range memIDs {
		mp := res.memEvents[lid]
		l, ok := activeByID[lid]
		if !ok {
			continue
		}
		st := contractv1.LeaseState(l.State)
		if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
			continue
		}
		if mp.sliceGen != preTxGen[mp.sliceName] {
			staleMismatch = true
			continue
		}
		if prev, hasBase := d.ws.leaseMemBaseline[lid]; hasBase {
			if !l.MemThrottleAlertedAtMs.Valid && (mp.ev.high > prev.high || mp.ev.max > prev.max) {
				throttlePayloads = append(throttlePayloads, mp)
			}
		} else if !l.MemHighBaseline.Valid {
			newMemBaselines[lid] = mp.ev
		}
	}

	// R6-9 / R7-4: Any prerequisite change (loss OR recovery) while queued leases exist must publish wait changes.
	prereqsChanged := res.modePrereqsOK != d.ws.modePrereqsOK
	needWrite := len(filteredInvalidated) > 0 || len(filteredEmptyDrain) > 0 ||
		len(filteredMissingDrain) > 0 || len(throttlePayloads) > 0 ||
		len(newCountersLost) > 0 || len(newCgroupIDs) > 0 || len(newMemBaselines) > 0 ||
		(prereqsChanged && hasQueued)

	if !needWrite {
		changed := false
		if prereqsChanged {
			d.ws.modePrereqsOK = res.modePrereqsOK
			changed = true
		}
		for lid, cgID := range freshCgIDs {
			d.ws.leaseCgroupID[lid] = cgID
		}
		if changed {
			d.publishSnapshotNoTx()
		}
		if needReconcileReplaced || (staleMismatch && len(res.invalidatedIDs) > 0) {
			d.triggerReconcile()
		}
		if staleMismatch {
			d.triggerPeriodicReinspect()
		}
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	next := d.ws.clone()
	next.modePrereqsOK = res.modePrereqsOK
	for lid, cgID := range freshCgIDs {
		if prevID, had := next.leaseCgroupID[lid]; had && prevID.replacedBy(cgID) {
			next.leaseCountersLost[lid] = true
		}
		next.leaseCgroupID[lid] = cgID
	}
	var toStop []cleanupReq
	type endedLeaseEntry struct {
		id    string
		slice string
	}
	var endedLeases []endedLeaseEntry
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)

		for lid := range newCountersLost {
			next.leaseCountersLost[lid] = true
			if err := persistLeaseCountersLostTx(req.ctx, tx, lid); err != nil {
				return err
			}
			if l, ok := activeByID[lid]; ok {
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
					return err
				}
			}
		}
		for lid, cgID := range newCgroupIDs {
			if err := persistLeaseCgroupIDTx(req.ctx, tx, lid, cgID); err != nil {
				return err
			}
			if l, ok := activeByID[lid]; ok {
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
					return err
				}
			}
		}

		for _, lid := range filteredInvalidated {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, lid); err != nil {
				return err
			}
			if l, ok := activeByID[lid]; ok {
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
					return err
				}
			}
		}

		needPass := prereqsChanged && hasQueued

		for _, mp := range throttlePayloads {
			if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, mp, nowWallMs); err != nil {
				return err
			}
		}
		for _, lid := range memIDs {
			if ev, needPersist := newMemBaselines[lid]; needPersist {
				next.leaseMemBaseline[lid] = ev
				if err := persistLeaseMemBaselineIfNullTx(req.ctx, tx, lid, ev); err != nil {
					return err
				}
				if l, ok := activeByID[lid]; ok {
					if _, err := bumpSliceGenTx(req.ctx, tx, &next, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
						return err
					}
				}
			}
		}

		for _, lid := range filteredMissingDrain {
			l, err := q.GetLeaseByID(req.ctx, lid)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if contractv1.LeaseState(l.State) != contractv1.LeaseStateDraining {
				continue
			}
			toState, er := drainingFinalState(l.EndReason.String)
			u := effectiveTerminalUsage(&next, l.ID, sliceUsage{measured: false})
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			endedLeases = append(endedLeases, endedLeaseEntry{id: l.ID, slice: leaseSliceName(enum.Class(l.Class), l.ID)})
			needPass = true
		}

		emptyDrainIDs := make([]string, 0, len(filteredEmptyDrain))
		for lid := range filteredEmptyDrain {
			emptyDrainIDs = append(emptyDrainIDs, lid)
		}
		slices.Sort(emptyDrainIDs)
		for _, lid := range emptyDrainIDs {
			obs := filteredEmptyDrain[lid]
			l, err := q.GetLeaseByID(req.ctx, lid)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return err
			}
			if contractv1.LeaseState(l.State) != contractv1.LeaseStateDraining {
				continue
			}
			toState, er := drainingFinalState(l.EndReason.String)
			if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, obs, true, nowBootMs, nowWallMs); err != nil {
				return err
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			toStop = append(toStop, cleanupReq{sliceName: sn})
			endedLeases = append(endedLeases, endedLeaseEntry{id: l.ID, slice: sn})
			needPass = true
		}

		if needPass {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		if err := d.refreshAlertsTx(req.ctx, tx, &next, nowBootMs); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply periodic reinspect"}}
	}

	for _, lid := range filteredInvalidated {
		d.clearInvalidationPending(lid)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	for _, el := range endedLeases {
		d.pruneLeaseInMem(el.id, el.slice)
	}
	d.setDBWritable(true)
	d.broadcast()
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	if needReconcileReplaced || (staleMismatch && len(res.invalidatedIDs) > 0) {
		d.triggerReconcile()
	}
	if staleMismatch {
		d.triggerPeriodicReinspect()
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleSliceRemovedCmd(req writerReq) writerResp {
	ev := req.sliceRemovedEv
	needDB := false
	if snap := d.snap.Load(); snap != nil {
		for _, l := range snap.activeLeases {
			if l.ID == ev.leaseID {
				st := contractv1.LeaseState(l.State)
				if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && l.VerifiedEpoch.Valid {
					needDB = true
				}
				break
			}
		}
	}
	if !needDB {
		d.clearInvalidationPending(ev.leaseID)
		d.ws.sliceRemovalGen[ev.leaseID] = ev.gen
		d.triggerReconcile()
		return writerResp{status: http.StatusOK}
	}

	next := d.ws.clone()
	next.sliceRemovalGen[ev.leaseID] = ev.gen
	var committedSnap *readSnapshot

	err := d.storeWrite(req.ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(req.ctx, `
			UPDATE leases SET verified_epoch = NULL
			WHERE id = ? AND state IN ('granted', 'draining')`, ev.leaseID); err != nil {
			return err
		}
		if _, err := bumpSliceGenTx(req.ctx, tx, &next, ev.sliceName); err != nil {
			return err
		}
		var err error
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		// R6-3: Even when the DB write fails, in-memory unverifiedInMem & invalidationPending remain armed!
		d.recordWriteErr(req.ctx, err)
		d.triggerReconcile()
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to record slice removal"}}
	}

	d.clearInvalidationPending(ev.leaseID)
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.triggerReconcile()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleWatcherRescanCmd(req writerReq) writerResp {
	pending := d.pendingDBInvalidations()
	if len(pending) == 0 {
		return writerResp{status: http.StatusOK}
	}
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err := d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		for _, lid := range pending {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, lid); err != nil {
				return err
			}
			if l, lerr := q.GetLeaseByID(req.ctx, lid); lerr == nil {
				if _, err := bumpSliceGenTx(req.ctx, tx, &next, leaseSliceName(enum.Class(l.Class), l.ID)); err != nil {
					return err
				}
			}
		}
		var err error
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to invalidate leases on watcher rescan"}}
	}
	for _, lid := range pending {
		d.clearInvalidationPending(lid)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleCgroupEventsCmd(req writerReq) writerResp {
	// Recovery gate (review 0014): no terminal transition may commit before phase B finishes.
	if d.cfg.Mode == contractv1.ModeCgroup && d.ws.recovering {
		return writerResp{status: http.StatusOK}
	}
	ev := req.cgroupEventsEv

	// Avoid opening a no-op SQLite write if the lease is no longer draining (step-3 pinned rule 2).
	var sessID string
	if snap := d.snap.Load(); snap != nil {
		isDraining := false
		for _, l := range snap.activeLeases {
			if l.ID == ev.leaseID && contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining {
				isDraining = true
				sessID = l.SessionID
				break
			}
		}
		if !isDraining {
			return writerResp{status: http.StatusOK}
		}
	}

	// Unified generation fence (review 0015 item 1): discard stale observation and re-request.
	stale := ev.obs.sliceGen != d.ws.sliceGen[ev.sliceName] ||
		(ev.obs.hasSessionGen && sessID != "" && ev.obs.sessionGen != d.ws.sessionGen[sessID])
	if stale {
		if !req.finalReadRound {
			return writerResp{needRead: &hostReadRequest{
				cgroupEventSlice:     ev.sliceName,
				cgroupEventSessionID: sessID,
			}}
		}
		d.triggerPeriodicReinspect()
		return writerResp{status: http.StatusOK}
	}

	// R6-1: Fail closed on populated or unknown cgroup.events; on popAbsent trigger reconcile to confirm with systemd (R6-7).
	switch ev.obs.pop {
	case popPopulated, popUnknown:
		return writerResp{status: http.StatusOK}
	case popAbsent:
		d.triggerReconcile()
		return writerResp{status: http.StatusOK}
	case popEmpty:
	}

	mem := req.mem
	if mem.totalMiB <= 0 {
		mem = d.ws.lastValidMem
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	next := d.ws.clone()
	var ended bool
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		cur, err := store.NewQueries(tx).GetLeaseByID(req.ctx, ev.leaseID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if contractv1.LeaseState(cur.State) != contractv1.LeaseStateDraining {
			return nil
		}
		toState, er := drainingFinalState(cur.EndReason.String)
		if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, cur, toState, er, nil, ev.obs, true, nowBootMs, nowWallMs); err != nil {
			return err
		}
		ended = true
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		if err := d.refreshAlertsTx(req.ctx, tx, &next, nowBootMs); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit drain end"}}
	}

	if !ended {
		return writerResp{status: http.StatusOK}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneLeaseInMem(ev.leaseID, ev.sliceName)
	d.setDBWritable(true)
	d.broadcast()
	// Stop the slice ONLY AFTER the terminal commit (pinned rule 6).
	d.enqueueStopSlice(cleanupReq{sliceName: ev.sliceName})
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) applyThrottleAlertTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	mp memoryEventsPayload,
	nowWallMs int64,
) error {
	l, err := store.NewQueries(tx).GetLeaseByID(ctx, mp.leaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	st := contractv1.LeaseState(l.State)
	if (st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining) || l.MemThrottleAlertedAtMs.Valid {
		return nil
	}
	memHighMiB := int(l.MemMib)
	if l.MemHighMib.Valid && l.MemHighMib.Int64 >= 1 {
		memHighMiB = int(l.MemHighMib.Int64)
	}
	if memHighMiB < 1 {
		return nil
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE leases SET mem_throttle_alerted_at_ms = ?, mem_high_baseline = ?, mem_max_baseline = ?
		WHERE id = ? AND mem_throttle_alerted_at_ms IS NULL AND state IN ('granted', 'draining')`,
		nowWallMs, mp.ev.high, mp.ev.max, l.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		if _, err := bumpSliceGenTx(ctx, tx, ws, mp.sliceName); err != nil {
			return err
		}
		if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseMemThrottled, &l.ID, &l.SessionID, contractv1.ThrottlePayload{
			MemHighEvents:   int(mp.ev.high),
			MemMaxEvents:    int(mp.ev.max),
			MemOomKills:     int(mp.ev.oomKill),
			MemHighMiB:      memHighMiB,
			MemCurrentBytes: int(mp.curBytes),
		}); err != nil {
			return err
		}
	}
	ws.leaseMemBaseline[l.ID] = mp.ev
	return nil
}

func (d *Daemon) handleMemoryEventsCmd(req writerReq) writerResp {
	mp := req.memoryEventsEv
	if mp.readErr {
		d.triggerReconcile()
		return writerResp{status: http.StatusOK}
	}
	if snap := d.snap.Load(); snap != nil {
		stillEligible := false
		for _, l := range snap.activeLeases {
			if l.ID == mp.leaseID {
				st := contractv1.LeaseState(l.State)
				if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && !l.MemThrottleAlertedAtMs.Valid {
					stillEligible = true
				}
				break
			}
		}
		if !stillEligible {
			return writerResp{status: http.StatusOK}
		}
	}
	if mp.sliceGen != d.ws.sliceGen[mp.sliceName] {
		if !req.finalReadRound {
			return writerResp{needRead: &hostReadRequest{memEventSlice: mp.sliceName}}
		}
		d.triggerPeriodicReinspect()
		return writerResp{status: http.StatusOK}
	}
	prev := d.ws.leaseMemBaseline[mp.leaseID]
	if mp.ev.high <= prev.high && mp.ev.max <= prev.max {
		d.ws.leaseMemBaseline[mp.leaseID] = mp.ev
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	// R6-17: Stage leaseMemBaseline on next (never mutate d.ws before commit succeeds).
	next := d.ws.clone()
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, mp, nowWallMs); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit throttle alert"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK}
}

// classifyGPUHolders classifies ProcFS GPU holders against active charged GPU leases and computes
// updated unleased list, tracked holders map, and whether detected/cleared events should fire (pinned rule 13, R6-22).
func classifyGPUHolders(
	cgroupRoot string,
	activeLeases []store.Lease,
	samples []gpuHolderSample,
	prevTracked map[gpuHolderKey]trackedGPUHolder,
	nowWallMs int64,
) (
	unleased []contractv1.UnleasedGPUHolder,
	nextTracked map[gpuHolderKey]trackedGPUHolder,
	emitDetected bool,
	emitCleared bool,
) {
	var gpuLeaseSlices []string
	for _, l := range activeLeases {
		st := contractv1.LeaseState(l.State)
		if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) &&
			l.Gpu == string(contractv1.GPUExclusive) {
			gpuLeaseSlices = append(gpuLeaseSlices, leaseSliceName(enum.Class(l.Class), l.ID))
		}
	}

	nextTracked = make(map[gpuHolderKey]trackedGPUHolder)
	unleased = make([]contractv1.UnleasedGPUHolder, 0)

	sortedSamples := slices.Clone(samples)
	slices.SortFunc(sortedSamples, func(a, b gpuHolderSample) int {
		if c := cmp.Compare(a.pid, b.pid); c != 0 {
			return c
		}
		return cmp.Compare(a.startTicks, b.startTicks)
	})

	for _, s := range sortedSamples {
		leased := false
		for _, sn := range gpuLeaseSlices {
			if isCallerInSlice(cgroupRoot, sn, s.cgroup) {
				leased = true
				break
			}
		}
		if leased {
			continue
		}

		key := gpuHolderKey{pid: s.pid, startTicks: s.startTicks}
		if _, dup := nextTracked[key]; dup {
			continue
		}
		prev, existed := prevTracked[key]
		firstSeen := nowWallMs
		active := false
		if existed {
			firstSeen = prev.firstSeenWallMs
			if s.hasEngine && prev.hasEngine && s.engineNs > prev.lastEngineNs {
				active = true
			}
		} else {
			emitDetected = true
		}

		nextTracked[key] = trackedGPUHolder{
			firstSeenWallMs: firstSeen,
			hasEngine:       s.hasEngine,
			lastEngineNs:    s.engineNs,
		}

		h := contractv1.UnleasedGPUHolder{
			Pid:       s.pid,
			Comm:      s.comm,
			Cgroup:    s.cgroup,
			Active:    active,
			FirstSeen: tsFromMs(firstSeen),
		}
		if s.hasEngine {
			v := int(s.engineNs)
			h.EngineNs = &v
		}
		if s.hasVRAM {
			v := int(s.vramBytes)
			h.VramBytes = &v
		}
		unleased = append(unleased, h)
	}

	if len(prevTracked) > 0 && len(nextTracked) == 0 {
		emitCleared = true
	}
	return unleased, nextTracked, emitDetected, emitCleared
}
