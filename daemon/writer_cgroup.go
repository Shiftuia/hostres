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
	var prep *policy.Preparation
	if ws.preparing != nil {
		cp := *ws.preparing
		prep = &cp
	}
	return policyCgroupInput{
		recovering: ws.recovering,
		preparing:  prep,
		retryAt:    ws.leaseRetryAt,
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
	cp.gpuScanOK = d.ws.gpuScanOK
	cp.gpuScan = cloneGPUScan(d.ws.gpuScan)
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
	var toStop []string
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)

		for _, lid := range res.verifiedIDs {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = ?
				WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, lid); err != nil {
				return err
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
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, sliceUsage{measured: false}, nowBootMs, nowWallMs); err != nil {
				return err
			}
			leasesEndedB++
		}

		for lid, u := range res.emptyDrainUsage {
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
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
				return err
			}
			toStop = append(toStop, leaseSliceName(enum.Class(l.Class), l.ID))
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
		next.dbusReachable = true
		next.classSlicesPresent = true
		next.lastReconcileBootMs = nowBootMs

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

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.setCgroupHealth(true, true)
	d.broadcast()

	for _, sn := range toStop {
		d.enqueueStopSlice(sn)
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

		if pf.sliceOK {
			// ADR-0001 §7.1 step 4: recheck session active, lease queued, class not paused, fit.
			canGrant := false
			if contractv1.SessionState(s.State) == contractv1.SessionStateActive &&
				contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued {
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
			// Slice could not be made: emit one enforcement_error and set 5 s retry backoff (ADR-0001 §7.1 step 4, pinned rule 5).
			next.leaseRetryAt[l.ID] = nowBootMs + prepRetryDelayMs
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
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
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

	// Filter verifiedIDs against current sliceRemovalGen so a stale inspection cannot overwrite a fresh removal.
	var validVerified []string
	staleMismatch := false
	for _, lid := range res.verifiedIDs {
		if d.ws.sliceRemovalGen[lid] == res.verifiedGens[lid] {
			validVerified = append(validVerified, lid)
		} else {
			staleMismatch = true
		}
	}
	if staleMismatch {
		d.triggerReconcile()
	}

	// Check if any new populated orphans appeared.
	var newOrphans []string
	for _, unitName := range res.orphanPopulated {
		if _, exists := d.ws.unleasedSlices[unitName]; !exists {
			newOrphans = append(newOrphans, unitName)
		}
	}

	needWrite := len(validVerified) > 0 || len(res.missingDrainIDs) > 0 || len(newOrphans) > 0
	if !needWrite {
		// Update unleasedSlices map (e.g. an orphan was stopped) without a DB write.
		updated := make(map[string]contractv1.UnleasedSlice, len(res.orphanPopulated))
		for _, unitName := range res.orphanPopulated {
			if prev, ok := d.ws.unleasedSlices[unitName]; ok {
				updated[unitName] = prev
			}
		}
		d.ws.unleasedSlices = updated
		for lid, base := range res.memBaselines {
			d.ws.leaseMemBaseline[lid] = base
		}
		if res.dbusOK {
			d.ws.dbusReachable = true
			d.setCgroupHealth(true, d.ws.classSlicesPresent)
		}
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
		q := store.NewQueries(tx)
		for _, lid := range validVerified {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = ?
				WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, lid); err != nil {
				return err
			}
		}
		for lid, base := range res.memBaselines {
			next.leaseMemBaseline[lid] = base
		}
		freed := false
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
			if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, l, toState, er, nil, sliceUsage{measured: false}, nowBootMs, nowWallMs); err != nil {
				return err
			}
			freed = true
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
		if freed {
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

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	if res.dbusOK {
		d.setCgroupHealth(true, d.ws.classSlicesPresent)
	}
	d.broadcast()
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

// handleCgroupEvent processes one inotify event on the writer goroutine.
// Every CgroupFS read happens strictly BEFORE store.Write. Returns an error only if a DB commit failed.
func (d *Daemon) handleCgroupEvent(ev CgroupEvent) error {
	sliceName, fileName, ok := leaseSliceFromEventPath(ev.Path)
	if !ok {
		return nil
	}
	_, leaseID, ok := parseLeaseSliceName(sliceName)
	if !ok {
		return nil
	}

	// Read current lease row read-only.
	var l store.Lease
	var found bool
	if err := d.opts.Store.Read(d.lifeCtx, func(tx store.Tx) error {
		row, err := store.NewQueries(tx).GetLeaseByID(d.lifeCtx, leaseID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		l = row
		found = true
		return nil
	}); err != nil || !found {
		return nil
	}

	st := contractv1.LeaseState(l.State)
	if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
		return nil
	}

	if ev.Removed {
		return d.handleSliceRemovedEvent(l)
	}

	switch fileName {
	case "cgroup.events":
		if st == contractv1.LeaseStateDraining {
			return d.handleDrainingSliceEvent(l, sliceName)
		}
	case "memory.events":
		return d.handleMemoryEventsEvent(l, sliceName)
	}
	return nil
}

func (d *Daemon) handleSliceRemovedEvent(l store.Lease) error {
	// Skip duplicate removal events (e.g., both cgroup.events and memory.events removed for the same slice).
	if !l.VerifiedEpoch.Valid {
		return nil
	}

	next := d.ws.clone()
	next.sliceRemovalGen[l.ID]++
	var committedSnap *readSnapshot
	err := d.storeWrite(d.lifeCtx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(d.lifeCtx, `
			UPDATE leases SET verified_epoch = NULL
			WHERE id = ? AND state IN ('granted', 'draining')`, l.ID); err != nil {
			return err
		}
		var err error
		committedSnap, err = d.captureSnapshotTx(d.lifeCtx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(d.lifeCtx, err)
		return err
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.triggerReconcile()
	return nil
}

func (d *Daemon) handleDrainingSliceEvent(l store.Lease, sliceName string) error {
	exists, populated, err := readSlicePopulated(d.opts.CgroupFS, sliceName)
	if err != nil {
		return nil
	}
	if populated {
		return nil
	}

	// Read receipt files ONCE from CgroupFS before the terminal commit (ADR-0001 §13, pinned rule 6).
	var u sliceUsage
	if exists {
		u = readSliceUsage(d.opts.CgroupFS, sliceName)
	}

	mem, err := readMemInfo(d.opts.ProcFS)
	if err != nil {
		mem = d.ws.lastValidMem
	} else {
		d.ws.lastValidMem = mem
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return err
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	next := d.ws.clone()
	var committedSnap *readSnapshot
	err = d.storeWrite(d.lifeCtx, func(tx store.Tx) error {
		cur, err := store.NewQueries(tx).GetLeaseByID(d.lifeCtx, l.ID)
		if err != nil {
			return err
		}
		if contractv1.LeaseState(cur.State) != contractv1.LeaseStateDraining {
			return nil
		}
		toState, er := drainingFinalState(cur.EndReason.String)
		if err := d.endGrantedLeaseWithUsageTx(d.lifeCtx, tx, idSrc, &next, cur, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
			return err
		}
		if err := d.runPassTx(d.lifeCtx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		if err := d.refreshAlertsTx(d.lifeCtx, tx, &next, nowBootMs); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(d.lifeCtx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(d.lifeCtx, err)
		d.ws.pendingDrainRetry[l.ID] = true
		return err
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()

	// Stop the slice ONLY AFTER the terminal commit (pinned rule 6).
	if exists {
		d.enqueueStopSlice(sliceName)
	}
	d.launchPrepIfPending()
	return nil
}

func (d *Daemon) handleMemoryEventsEvent(l store.Lease, sliceName string) error {
	if l.MemThrottleAlertedAtMs.Valid {
		return nil
	}
	ev, curBytes, err := readSliceMemEvents(d.opts.CgroupFS, sliceName)
	if err != nil {
		return nil
	}
	prev := d.ws.leaseMemBaseline[l.ID]
	d.ws.leaseMemBaseline[l.ID] = ev
	if ev.high <= prev.high && ev.max <= prev.max {
		return nil
	}

	memHighMiB := int(l.MemMib)
	if l.MemHighMib.Valid && l.MemHighMib.Int64 >= 1 {
		memHighMiB = int(l.MemHighMib.Int64)
	}
	if memHighMiB < 1 {
		return nil
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return err
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	next := d.ws.clone()
	var committedSnap *readSnapshot

	err = d.storeWrite(d.lifeCtx, func(tx store.Tx) error {
		res, err := tx.ExecContext(d.lifeCtx, `
			UPDATE leases SET mem_throttle_alerted_at_ms = ?
			WHERE id = ? AND mem_throttle_alerted_at_ms IS NULL AND state IN ('granted', 'draining')`,
			nowWallMs, l.ID)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			if err := insertEventTx(d.lifeCtx, tx, idSrc, &next, nowWallMs, contractv1.KindLeaseMemThrottled, &l.ID, &l.SessionID, contractv1.ThrottlePayload{
				MemHighEvents:   int(ev.high),
				MemMaxEvents:    int(ev.max),
				MemOomKills:     int(ev.oomKill),
				MemHighMiB:      memHighMiB,
				MemCurrentBytes: int(curBytes),
			}); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(d.lifeCtx, tx, &next)
		return err
	})
	if err != nil {
		d.recordWriteErr(d.lifeCtx, err)
		return err
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return nil
}

// classifyGPUHolders classifies ProcFS GPU holders against active charged GPU leases and computes
// updated unleased list, tracked holders map, and whether detected/cleared events should fire (pinned rule 13).
func classifyGPUHolders(
	cgroupRoot string,
	activeLeases []store.Lease,
	samples []gpuHolderSample,
	prevTracked map[int]trackedGPUHolder,
	nowWallMs int64,
) (
	unleased []contractv1.UnleasedGPUHolder,
	nextTracked map[int]trackedGPUHolder,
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

	nextTracked = make(map[int]trackedGPUHolder)
	unleased = make([]contractv1.UnleasedGPUHolder, 0)

	sortedSamples := slices.Clone(samples)
	slices.SortFunc(sortedSamples, func(a, b gpuHolderSample) int {
		return cmp.Compare(a.pid, b.pid)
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

		prev, existed := prevTracked[s.pid]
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

		nextTracked[s.pid] = trackedGPUHolder{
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
