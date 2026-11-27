//go:build linux

package daemon

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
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

func (ws *writerState) cgroupInput() policyCgroupInput {
	return ws.cgroupInputWithFailed("")
}

func (ws *writerState) cgroupInputWithFailed(prepFailedLeaseID string) policyCgroupInput {
	var prep *policy.Preparation
	if ws.preparing != nil {
		cp := *ws.preparing
		prep = &cp
	}
	return policyCgroupInput{
		recovering:        ws.recovering,
		enforcementDown:   !ws.modePrereqsOK,
		preparing:         prep,
		retryAt:           ws.leaseRetryAt,
		prepFailedLeaseID: prepFailedLeaseID,
	}
}

func (d *Daemon) launchPrepIfPending() {
	if d.cfg.Mode != contractv1.ModeCgroup {
		return
	}
	if d.ws.preparing == nil || d.ws.preparing.LeaseID == d.ws.prepLaunchedID {
		return
	}
	leaseID := d.ws.preparing.LeaseID
	startedMs := d.ws.preparing.StartedMs
	waitCh := d.ws.prepWaitCh

	// Look up lease spec from the committed snapshot.
	snap := d.snap.Load()
	if snap == nil {
		return
	}
	var target *store.Lease
	for i := range snap.activeLeases {
		if snap.activeLeases[i].ID == leaseID {
			target = &snap.activeLeases[i]
			break
		}
	}
	if target == nil {
		return
	}

	d.ws.prepLaunchedID = leaseID
	task := prepTask{
		leaseID:       target.ID,
		class:         enum.Class(target.Class),
		sliceName:     leaseSliceName(enum.Class(target.Class), target.ID),
		cpuTokens:     int(target.CpuTokens),
		memMiB:        target.MemMib,
		startedBootMs: startedMs,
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
	cp.retryAt = make(map[string]int64, len(d.ws.leaseRetryAt))
	for k, v := range d.ws.leaseRetryAt {
		cp.retryAt[k] = v
	}
	cp.pendingDrainRetry = make(map[string]bool, len(d.ws.pendingDrainRetry))
	for k, v := range d.ws.pendingDrainRetry {
		cp.pendingDrainRetry[k] = v
	}
	cp.hasCachedReceipt = make(map[string]bool, len(d.ws.pendingTerminalReceipt))
	for k := range d.ws.pendingTerminalReceipt {
		cp.hasCachedReceipt[k] = true
	}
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

// effectiveTerminalUsage applies R6-15:
// 1. If a cached receipt exists for this lease from an earlier failed commit, replay it unchanged.
// 2. If the slice was recreated or replaced (counters lost), force a reset receipt (measured=false).
func effectiveTerminalUsage(ws *writerState, leaseID string, observed sliceUsage) sliceUsage {
	if cached, ok := ws.pendingTerminalReceipt[leaseID]; ok {
		return cached
	}
	if ws.leaseCountersLost[leaseID] {
		return sliceUsage{measured: false}
	}
	return observed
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
	if err := q.InsertUsageReceipt(ctx, receiptParamsFromSliceUsage(l.ID, u, wallMs, nowWallMs)); err != nil {
		return err
	}
	delete(ws.leaseGrantedBoot, l.ID)
	delete(ws.grantedAlerts, l.ID)
	delete(ws.drainingAlerts, l.ID)
	delete(ws.leaseMemBaseline, l.ID)
	delete(ws.pendingDrainRetry, l.ID)
	delete(ws.pendingTerminalReceipt, l.ID)
	delete(ws.leaseCgroupID, l.ID)
	delete(ws.leaseCountersLost, l.ID)
	delete(ws.pendingThrottleRetry, l.ID)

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
	var verifiedCommitted []string
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)

		for _, lid := range res.countersLostIDs {
			next.leaseCountersLost[lid] = true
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
			if !d.markSliceVerifiedInMem(lid, sn, res.verifiedGens[lid], res.rescanGen, true) {
				continue
			}
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = ?
				WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, lid); err != nil {
				return err
			}
			verifiedCommitted = append(verifiedCommitted, lid)
			if cgID, ok := res.verifiedCgroup[lid]; ok && cgID.valid {
				if prevID, had := next.leaseCgroupID[lid]; had && prevID.replacedBy(cgID) {
					next.leaseCountersLost[lid] = true
				}
				next.leaseCgroupID[lid] = cgID
			}
		}
		for lid, base := range res.memBaselines {
			next.leaseMemBaseline[lid] = base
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
			toState, er := drainingFinalState(l.EndReason.String)
			u := effectiveTerminalUsage(&next, l.ID, sliceUsage{measured: false})
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			leasesEndedB++
		}

		for lid, rawU := range res.emptyDrainUsage {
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
			u := effectiveTerminalUsage(&next, l.ID, rawU)
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			toStop = append(toStop, cleanupReq{sliceName: leaseSliceName(enum.Class(l.Class), l.ID)})
			leasesEndedB++
		}

		// Record populated orphan slices and emit orphan_slice once per new orphan (pinned rule 15).
		newUnleased := make(map[string]contractv1.UnleasedSlice, len(res.orphanPopulated))
		for _, unitName := range res.orphanPopulated {
			if prev, ok := next.unleasedSlices[unitName]; ok {
				newUnleased[unitName] = prev
				continue
			}
			us := contractv1.UnleasedSlice{
				Unit:      contractv1.UnitName(unitName),
				Populated: true,
				FirstSeen: tsFromMs(nowWallMs),
			}
			newUnleased[unitName] = us
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
				return err
			}
		}
		next.unleasedSlices = newUnleased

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
		for _, lid := range verifiedCommitted {
			d.markLeaseUnverifiedInMem(lid)
		}
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit phase B"}}
	}

	d.finishWatcherRescan(res.rescanGen)
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.setCgroupHealth(true, true)
	d.broadcast()

	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleFinishPrep(req writerReq) writerResp {
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{status: http.StatusOK, body: prepCommitReply{
			outcome: prepOutcomeCommitFailed,
			resp:    writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}},
		}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	mem := req.mem
	if mem.totalMiB <= 0 {
		mem = d.ws.lastValidMem
	}
	pf := req.prepFinish

	next := d.ws.clone()
	next.preparing = nil
	next.prepWaitCh = nil
	next.prepLaunchedID = ""

	var outcome prepCommitOutcome
	var finalView contractv1.LeaseView
	var committedSnap *readSnapshot
	var prepFailedLeaseID string
	var markedVerified bool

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

		// Record populated orphan discovered during prep adoption check (R6-2).
		if pf.orphanPopulated != "" {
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
		if sliceOK {
			// R6-3: Confirm no removal or watcher rescan invalidated this slice while prep was in flight.
			if !d.markSliceVerifiedInMem(l.ID, pf.sliceName, pf.verifiedGen, pf.verifiedRGen, false) {
				sliceOK = false
				if pf.failOp == "" {
					pf.failOp = contractv1.EnforcementPayloadOperationStartUnit
				}
				if pf.failErr == "" {
					pf.failErr = "slice invalidated before grant commit"
				}
			} else {
				markedVerified = true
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
				if _, err := tx.ExecContext(req.ctx, `
					UPDATE leases SET state = 'granted', granted_at_ms = ?, granted_boot_ms = ?,
					       mode = 'cgroup', cpu_weight = ?, mem_high_mib = ?, mem_max_mib = ?,
					       verified_epoch = ?, wait_mark_boot_ms = NULL, published_reasons_json = NULL,
					       rev = rev + 1
					WHERE id = ? AND state = 'queued'`,
					nowWallMs, nowBootMs, int64(pf.wantProps.cpuWeight), memHighNull, memMaxNull, next.epoch, l.ID); err != nil {
					return err
				}
				next.leaseGrantedBoot[l.ID] = nowBootMs
				delete(next.leaseRetryAt, l.ID)
				delete(next.leasePublished, l.ID)
				if pf.cgID.valid {
					next.leaseCgroupID[l.ID] = pf.cgID
				}
				if pf.hasInitialMemEv {
					next.leaseMemBaseline[l.ID] = pf.initialMemEv
				}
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
				outcome = prepOutcomeAborted
			}
		} else {
			// Slice could not be made: emit one enforcement_error (ADR-0001 §7.1 step 4, pinned rule 5).
			// R6-13: If this is a try-once request (wait_timeout_s == 0), end it in this pass via
			// one-shot prepFailedLeaseID without ever inserting a retry timer into next.leaseRetryAt.
			if l.WaitTimeoutS.Valid && l.WaitTimeoutS.Int64 == 0 {
				delete(next.leaseRetryAt, l.ID)
				prepFailedLeaseID = l.ID
			} else {
				next.leaseRetryAt[l.ID] = nowBootMs + prepRetryDelayMs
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
		if markedVerified {
			d.markLeaseUnverifiedInMem(pf.leaseID)
		}
		// ADR-0001 §7.1 step 5, S-4: failed grant commit leaves lease queued, health failing, retries after 5 s.
		d.recordWriteErr(req.ctx, err)
		d.ws.preparing = nil
		d.ws.prepWaitCh = nil
		d.ws.prepLaunchedID = ""
		d.ws.leaseRetryAt[pf.leaseID] = nowBootMs + prepRetryDelayMs
		d.publishSnapshotNoTx()
		return writerResp{status: http.StatusOK, body: prepCommitReply{
			outcome: prepOutcomeCommitFailed,
			resp:    writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit grant"}},
		}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	if pf.sliceOK {
		d.setCgroupHealth(true, d.ws.classSlicesPresent)
	}
	d.broadcast()
	d.launchPrepIfPending()

	return writerResp{status: http.StatusOK, body: prepCommitReply{
		outcome: outcome,
		resp:    writerResp{status: http.StatusCreated, body: finalView},
	}}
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

	// Check if any new populated orphans appeared.
	var newOrphans []string
	for _, unitName := range res.orphanPopulated {
		if _, exists := d.ws.unleasedSlices[unitName]; !exists {
			newOrphans = append(newOrphans, unitName)
		}
	}

	prereqsChanged := res.modePrereqsOK != d.ws.modePrereqsOK
	needWrite := len(res.verifiedIDs) > 0 || len(res.invalidatedIDs) > 0 || len(res.missingDrainIDs) > 0 ||
		len(res.emptyDrainUsage) > 0 || len(newOrphans) > 0 || (prereqsChanged && res.modePrereqsOK)
	if !needWrite {
		updated := make(map[string]contractv1.UnleasedSlice, len(res.orphanPopulated))
		for _, unitName := range res.orphanPopulated {
			if prev, ok := d.ws.unleasedSlices[unitName]; ok {
				updated[unitName] = prev
			}
		}
		d.ws.unleasedSlices = updated
		d.ws.modePrereqsOK = res.modePrereqsOK
		for lid, base := range res.memBaselines {
			d.ws.leaseMemBaseline[lid] = base
		}
		for _, lid := range res.countersLostIDs {
			d.ws.leaseCountersLost[lid] = true
		}
		if res.dbusOK {
			d.ws.dbusReachable = true
			d.setCgroupHealth(true, d.ws.classSlicesPresent)
		}
		if res.fullRescan {
			d.finishWatcherRescan(res.rescanGen)
		}
		d.publishSnapshotNoTx()
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	next := d.ws.clone()
	var toStop []cleanupReq
	var verifiedCommitted []string
	var staleMismatch bool
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		for _, lid := range res.countersLostIDs {
			next.leaseCountersLost[lid] = true
		}
		for _, lid := range res.invalidatedIDs {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, lid); err != nil {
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
			if !d.markSliceVerifiedInMem(lid, sn, res.verifiedGens[lid], res.rescanGen, res.fullRescan) {
				staleMismatch = true
				continue
			}
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = ?
				WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, lid); err != nil {
				return err
			}
			verifiedCommitted = append(verifiedCommitted, lid)
			if cgID, ok := res.verifiedCgroup[lid]; ok && cgID.valid {
				if prevID, had := next.leaseCgroupID[lid]; had && prevID.replacedBy(cgID) {
					next.leaseCountersLost[lid] = true
				}
				next.leaseCgroupID[lid] = cgID
			}
		}
		for lid, base := range res.memBaselines {
			next.leaseMemBaseline[lid] = base
		}

		needPass := prereqsChanged && res.modePrereqsOK
		next.modePrereqsOK = res.modePrereqsOK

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
			toState, er := drainingFinalState(l.EndReason.String)
			u := effectiveTerminalUsage(&next, l.ID, sliceUsage{measured: false})
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			needPass = true
		}

		for lid, rawU := range res.emptyDrainUsage {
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
			u := effectiveTerminalUsage(&next, l.ID, rawU)
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			toStop = append(toStop, cleanupReq{sliceName: leaseSliceName(enum.Class(l.Class), l.ID)})
			needPass = true
		}

		updated := make(map[string]contractv1.UnleasedSlice, len(res.orphanPopulated))
		for _, unitName := range res.orphanPopulated {
			if prev, ok := next.unleasedSlices[unitName]; ok {
				updated[unitName] = prev
				continue
			}
			us := contractv1.UnleasedSlice{
				Unit:      contractv1.UnitName(unitName),
				Populated: true,
				FirstSeen: tsFromMs(nowWallMs),
			}
			updated[unitName] = us
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
				return err
			}
		}
		next.unleasedSlices = updated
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
		for _, lid := range verifiedCommitted {
			d.markLeaseUnverifiedInMem(lid)
		}
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply live reconcile"}}
	}

	for _, lid := range res.invalidatedIDs {
		d.clearInvalidationPending(lid)
	}
	if res.fullRescan && len(res.invalidatedIDs) == 0 && !staleMismatch {
		d.finishWatcherRescan(res.rescanGen)
	}
	d.ws = next
	d.snap.Store(committedSnap)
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

	// Track cgroup identity changes (R6-15) and check whether any memory throttle event grew.
	var throttlePayloads []memoryEventsPayload
	for lid, mp := range res.memEvents {
		prev := d.ws.leaseMemBaseline[lid]
		if mp.ev.high > prev.high || mp.ev.max > prev.max {
			throttlePayloads = append(throttlePayloads, mp)
		}
	}

	prereqsChanged := res.modePrereqsOK != d.ws.modePrereqsOK
	needWrite := len(res.invalidatedIDs) > 0 || len(res.emptyDrainUsage) > 0 ||
		len(res.missingDrainIDs) > 0 || len(throttlePayloads) > 0 || (prereqsChanged && res.modePrereqsOK)

	if !needWrite {
		changed := false
		if prereqsChanged {
			d.ws.modePrereqsOK = res.modePrereqsOK
			changed = true
		}
		for lid, cgID := range res.cgIDs {
			if cgID.valid {
				if prevID, had := d.ws.leaseCgroupID[lid]; had && prevID.replacedBy(cgID) {
					d.ws.leaseCountersLost[lid] = true
				}
				d.ws.leaseCgroupID[lid] = cgID
			}
		}
		for lid, mp := range res.memEvents {
			d.ws.leaseMemBaseline[lid] = mp.ev
		}
		if changed {
			d.publishSnapshotNoTx()
		}
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	next := d.ws.clone()
	next.modePrereqsOK = res.modePrereqsOK
	for lid, cgID := range res.cgIDs {
		if cgID.valid {
			if prevID, had := next.leaseCgroupID[lid]; had && prevID.replacedBy(cgID) {
				next.leaseCountersLost[lid] = true
			}
			next.leaseCgroupID[lid] = cgID
		}
	}
	var toStop []cleanupReq
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)

		for _, lid := range res.invalidatedIDs {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, lid); err != nil {
				return err
			}
		}

		needPass := prereqsChanged && res.modePrereqsOK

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
			toState, er := drainingFinalState(l.EndReason.String)
			u := effectiveTerminalUsage(&next, l.ID, sliceUsage{measured: false})
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			needPass = true
		}

		for lid, rawU := range res.emptyDrainUsage {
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
			u := effectiveTerminalUsage(&next, l.ID, rawU)
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			toStop = append(toStop, cleanupReq{sliceName: leaseSliceName(enum.Class(l.Class), l.ID)})
			needPass = true
		}

		for _, mp := range throttlePayloads {
			if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, mp, nowWallMs); err != nil {
				return err
			}
		}
		for lid, mp := range res.memEvents {
			next.leaseMemBaseline[lid] = mp.ev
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
		for lid, rawU := range res.emptyDrainUsage {
			if _, ok := d.ws.pendingTerminalReceipt[lid]; !ok {
				d.ws.pendingTerminalReceipt[lid] = effectiveTerminalUsage(&d.ws, lid, rawU)
			}
			d.ws.pendingDrainRetry[lid] = true
		}
		for _, mp := range throttlePayloads {
			d.ws.pendingThrottleRetry[mp.leaseID] = mp
		}
		d.publishSnapshotNoTx()
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply periodic reinspect"}}
	}

	for _, lid := range res.invalidatedIDs {
		d.clearInvalidationPending(lid)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleSliceRemovedCmd(req writerReq) writerResp {
	ev := req.sliceRemovedEv
	next := d.ws.clone()
	next.sliceRemovalGen[ev.leaseID] = ev.gen
	var committedSnap *readSnapshot

	err := d.storeWrite(req.ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(req.ctx, `
			UPDATE leases SET verified_epoch = NULL
			WHERE id = ? AND state IN ('granted', 'draining')`, ev.leaseID); err != nil {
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
	pending := d.listInvalidationPending()
	if len(pending) == 0 {
		return writerResp{status: http.StatusOK}
	}
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err := d.storeWrite(req.ctx, func(tx store.Tx) error {
		for _, lid := range pending {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, lid); err != nil {
				return err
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
	ev := req.cgroupEventsEv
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
	if ev.obs.cgID.valid {
		if prevID, had := next.leaseCgroupID[ev.leaseID]; had && prevID.replacedBy(ev.obs.cgID) {
			next.leaseCountersLost[ev.leaseID] = true
		}
	}
	finalUsage := effectiveTerminalUsage(&next, ev.leaseID, ev.obs.usage)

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
		if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, cur, toState, er, nil, finalUsage, nowBootMs, nowWallMs); err != nil {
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
		// R6-15: Cache the single-read receipt so retries replay it unchanged.
		d.ws.pendingTerminalReceipt[ev.leaseID] = finalUsage
		d.ws.pendingDrainRetry[ev.leaseID] = true
		d.publishSnapshotNoTx()
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit drain end"}}
	}

	if !ended {
		return writerResp{status: http.StatusOK}
	}

	d.ws = next
	d.snap.Store(committedSnap)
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
			delete(ws.pendingThrottleRetry, mp.leaseID)
			return nil
		}
		return err
	}
	st := contractv1.LeaseState(l.State)
	if (st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining) || l.MemThrottleAlertedAtMs.Valid {
		delete(ws.pendingThrottleRetry, mp.leaseID)
		return nil
	}
	memHighMiB := int(l.MemMib)
	if l.MemHighMib.Valid && l.MemHighMib.Int64 >= 1 {
		memHighMiB = int(l.MemHighMib.Int64)
	}
	if memHighMiB < 1 {
		delete(ws.pendingThrottleRetry, mp.leaseID)
		return nil
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE leases SET mem_throttle_alerted_at_ms = ?
		WHERE id = ? AND mem_throttle_alerted_at_ms IS NULL AND state IN ('granted', 'draining')`,
		nowWallMs, l.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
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
	delete(ws.pendingThrottleRetry, l.ID)
	return nil
}

func (d *Daemon) handleMemoryEventsCmd(req writerReq) writerResp {
	mp := req.memoryEventsEv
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
		// R6-17: Retain failed throttle alert for retry without advancing d.ws.leaseMemBaseline.
		d.ws.pendingThrottleRetry[mp.leaseID] = mp
		d.publishSnapshotNoTx()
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
