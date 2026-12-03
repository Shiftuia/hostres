//go:build linux

package daemon

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

// invalidateLease withdraws a lease's verification after an unusable observation; the charge stays.
func (d *Daemon) invalidateLease(ctx context.Context, l store.Lease, needReconcile bool) writerResp {
	resp := leaseResp(leaseReply{invalidated: true, needReconcile: needReconcile})
	if !l.VerifiedEpoch.Valid {
		d.markLeaseUnverifiedOnlyInMem(l.ID)
		return resp
	}
	d.markLeaseUnverifiedInMem(l.ID)
	next := d.ws.clone()
	next.modePrereqsOK = readModePrerequisites(d.opts.CgroupFS)
	var committedSnap *readSnapshot
	err := d.storeWrite(ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE leases SET verified_epoch = NULL
			WHERE id = ? AND state IN ('granted', 'draining')`, l.ID); err != nil {
			return err
		}
		var err error
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, d.opts.Clock.Boot().Milliseconds())
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to invalidate lease"}}
	}
	d.clearInvalidationPending(l.ID)
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return resp
}

// releaseDrain ends one draining lease from the observation made in this writer turn, and commits
// before any other slice is read.
func (d *Daemon) releaseDrain(ctx context.Context, leaseID, sliceName string, obs terminalObs) writerResp {
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()
	next := d.ws.clone()
	next.modePrereqsOK = readModePrerequisites(d.opts.CgroupFS)
	var ended bool
	var committedSnap *readSnapshot
	err = d.storeWrite(ctx, func(tx store.Tx) error {
		cur, err := store.NewQueries(tx).GetLeaseByID(ctx, leaseID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && contractv1.LeaseState(cur.State) != contractv1.LeaseStateDraining) {
			return nil
		}
		if err != nil {
			return err
		}
		toState, er := drainingFinalState(cur.EndReason.String)
		if cur.RevokePending != 0 {
			toState, er = contractv1.LeaseStateRevoked, enum.EndReasonOperatorRevoke
		}
		if err := d.endGrantedLeaseWithObservationTx(ctx, tx, idSrc, &next, cur, toState, er, nil, obs, true, nowBootMs, nowWall.UnixMilli()); err != nil {
			return err
		}
		ended = true
		if err := d.runPassTx(ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit drain end"}}
	}
	if !ended {
		return writerResp{status: http.StatusOK}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneLeaseInMem(leaseID, sliceName)
	d.setDBWritable(true)
	d.broadcast()
	// Stop the slice only after the terminal commit; an absent one needs no stop.
	if obs.pop == popEmpty {
		d.enqueueStopSlice(cleanupReq{sliceName: sliceName})
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

// noteDrainReplaced persists counters_lost the first time a draining slice is seen replaced (0016
// exotic #1), so the drain's end returns a reset receipt even across a restart.
func (d *Daemon) noteDrainReplaced(ctx context.Context, l store.Lease, obs terminalObs) (bool, *apiError) {
	if l.CountersLost != 0 || (!obs.identityReplaced && !d.ws.leaseCgroupID[l.ID].replacedBy(obs.cgID)) {
		return false, nil
	}
	return true, d.recordSliceReplaced(ctx, l.ID, obs.cgID)
}

// handleSteadyLease reads ONE charged lease's slice, decides its release or verification and commits
// before any other slice is read.
func (d *Daemon) handleSteadyLease(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	h := req.lease
	l, ok, apiErr := d.hintedLease(req.ctx, h)
	if !ok || apiErr != nil {
		return writerResp{status: http.StatusOK, body: leaseReply{}, apiErr: apiErr}
	}
	st := contractv1.LeaseState(l.State)

	// Finish a granted lease whose session already ended (a crash inside a multi-lease close or expiry).
	if _, alive := d.ws.sessionDeadlines[l.SessionID]; st == contractv1.LeaseStateGranted && !alive {
		if _, pending := d.ws.sessionPendingEnd[l.SessionID]; !pending {
			if handled, apiErr := d.finishEndedSessionLease(req.ctx, l); handled || apiErr != nil {
				return writerResp{status: http.StatusOK, apiErr: apiErr}
			}
		}
	}

	if st == contractv1.LeaseStateDraining && !h.dbusErr && !h.watchErr {
		pc := checkSlicePopulationInWriter(d.opts.CgroupFS, h.sliceName)
		switch {
		case pc.popErr != nil:
		case !h.dbusActive && pc.pop == popAbsent:
			return d.releaseDrain(req.ctx, l.ID, h.sliceName, terminalObs{pop: popAbsent})
		case h.dbusActive && pc.pop == popEmpty:
			obs := d.observeSliceForReleaseInWriter(h.sliceName)
			if obs.pop == popEmpty {
				// A failed enforcement does not hold a drain: the slice is empty.
				return d.releaseDrain(req.ctx, l.ID, h.sliceName, obs)
			}
			if replaced, apiErr := d.noteDrainReplaced(req.ctx, l, obs); replaced {
				return writerResp{status: http.StatusOK, body: leaseReply{needReconcile: !h.verify}, apiErr: apiErr}
			}
		}
	}

	resp := d.verifyLease(req.ctx, l, h)
	if r, ok := resp.body.(leaseReply); ok && r.unusable {
		return d.invalidateLease(req.ctx, l, !h.verify && l.EnforcementFailed == 0)
	}
	return resp
}

func (d *Daemon) finishEndedSessionLease(ctx context.Context, l store.Lease) (bool, *apiError) {
	var sess store.Session
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		var err error
		sess, err = store.NewQueries(tx).GetSession(ctx, l.SessionID)
		return err
	})
	if err != nil || contractv1.SessionState(sess.State) == contractv1.SessionStateActive {
		return false, nil
	}
	toState, er := contractv1.LeaseStateExpired, enum.EndReasonSessionExpired
	if contractv1.SessionState(sess.State) == contractv1.SessionStateClosed {
		toState, er = contractv1.LeaseStateReleased, enum.EndReasonSessionClosed
	}
	idSrc, err := d.newEventIDSource()
	if err == nil {
		err = d.finishDeferredSessionLease(idSrc, l, toState, er, d.opts.Clock.Boot().Milliseconds(), d.opts.Clock.Wall())
	}
	if err != nil {
		return false, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to finish ended session lease"}
	}
	d.broadcast()
	d.launchPrepIfPending()
	return true, nil
}

// handleSteadyUnleased reads ONE unleased slice, then releases it or updates its record and commits
// before any other slice is read.
func (d *Daemon) handleSteadyUnleased(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	hint := req.unleased
	ok := writerResp{status: http.StatusOK}
	if d.sliceOwned(hint.name) {
		return ok
	}
	us, recorded := d.ws.unleasedSlices[hint.name]
	_, charged := d.ws.orphanCharges[hint.name]
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hint.name)
	gone := pc.popErr == nil && pc.pop == popAbsent
	populated := pc.popErr != nil || pc.pop != popEmpty || hint.consistsOf
	switch {
	case gone && !hint.dbusConfirmedGone:
		return ok
	case gone && !recorded && !charged:
		d.disarmSliceWatches(hint.name)
		return ok
	case !gone && !recorded:
		return d.recordOrphan(req.ctx, hint.name, populated)
	case !gone && us.Populated == populated:
		return ok
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		if gone {
			if err := q.DeleteOrphanSlice(req.ctx, hint.name); err != nil {
				return err
			}
			delete(next.orphanCharges, hint.name)
			delete(next.unleasedSlices, hint.name)
			if charged {
				if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
					return err
				}
			}
		} else {
			var popInt int64
			if populated {
				popInt = 1
			}
			us.Populated = populated
			next.unleasedSlices[hint.name] = us
			if err := q.UpdateOrphanSlicePopulated(req.ctx, store.UpdateOrphanSlicePopulatedParams{Populated: popInt, Unit: hint.name}); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply unleased slice"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	if gone {
		d.disarmSliceWatches(hint.name)
	}
	d.broadcast()
	d.launchPrepIfPending()
	return ok
}

// handleFinalizeLiveRescan updates cgroup prerequisites/health and acknowledges a completed full watcher rescan.
func (d *Daemon) handleFinalizeLiveRescan(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	fr := req.finalizeRescan
	prereqsOK := readModePrerequisites(d.opts.CgroupFS)
	prereqsChanged := prereqsOK != d.ws.modePrereqsOK
	if prereqsChanged && d.ws.hasQueuedLeases {
		idSrc, err := d.newEventIDSource()
		if err != nil {
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
		}
		nowWall := d.opts.Clock.Wall()
		nowBootMs := d.opts.Clock.Boot().Milliseconds()
		mem := d.readMemInWriter()
		next := d.ws.clone()
		next.modePrereqsOK = prereqsOK
		if fr.dbusOK {
			next.dbusReachable = true
		}
		var committedSnap *readSnapshot
		err = d.storeWrite(req.ctx, func(tx store.Tx) error {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
			committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
			return err
		})
		if err != nil {
			d.recordWriteErr(req.ctx, err)
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to update cgroup prerequisites"}}
		}
		d.ws = next
		d.snap.Store(committedSnap)
		d.setDBWritable(true)
		if fr.dbusOK {
			d.setCgroupHealth(true, d.ws.classSlicesPresent)
		}
		if fr.fullRescan && !fr.anyInvalidated && !fr.anyStale {
			d.finishWatcherRescan(fr.rescanGen)
		}
		d.broadcast()
		d.launchPrepIfPending()
		return writerResp{status: http.StatusOK}
	}

	d.ws.modePrereqsOK = prereqsOK
	if fr.dbusOK {
		d.ws.dbusReachable = true
		d.setCgroupHealth(true, d.ws.classSlicesPresent)
	}
	if fr.fullRescan && !fr.anyInvalidated && !fr.anyStale {
		d.finishWatcherRescan(fr.rescanGen)
	}
	d.publishSnapshotNoTx()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleSliceRemovedCmd(req writerReq) writerResp {
	ev := req.sliceRemovedEv
	isCharged := false
	needDB := false
	if snap := d.snap.Load(); snap != nil {
		for _, l := range snap.activeLeases {
			if l.ID == ev.leaseID {
				st := contractv1.LeaseState(l.State)
				if st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining {
					isCharged = true
					if l.VerifiedEpoch.Valid {
						needDB = true
					}
				}
				break
			}
		}
	}
	if !needDB {
		d.clearInvalidationPending(ev.leaseID)
		if isCharged {
			d.triggerReconcile()
		}
		return writerResp{status: http.StatusOK}
	}

	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var committedSnap *readSnapshot

	err := d.storeWrite(req.ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(req.ctx, `
			UPDATE leases SET verified_epoch = NULL
			WHERE id = ? AND state IN ('granted', 'draining')`, ev.leaseID); err != nil {
			return err
		}
		var err error
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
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
	// Collect all charged leases in the writer's authoritative state not yet verified at this rescan generation.
	pendingSet := make(map[string]bool)
	for _, lid := range d.pendingDBInvalidations() {
		if !d.isLeaseVerifiedAtOrAfterRescan(lid, req.watcherRescanGen) {
			pendingSet[lid] = true
		} else {
			d.clearInvalidationPending(lid)
		}
	}
	if snap := d.snap.Load(); snap != nil {
		for _, l := range snap.activeLeases {
			st := contractv1.LeaseState(l.State)
			if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) &&
				!d.isLeaseVerifiedAtOrAfterRescan(l.ID, req.watcherRescanGen) {
				if l.VerifiedEpoch.Valid {
					d.markLeaseUnverifiedInMem(l.ID)
					pendingSet[l.ID] = true
				} else {
					d.markLeaseUnverifiedOnlyInMem(l.ID)
				}
			}
		}
	}
	if len(pendingSet) == 0 {
		return writerResp{status: http.StatusOK}
	}
	pending := make([]string, 0, len(pendingSet))
	for lid := range pendingSet {
		pending = append(pending, lid)
	}
	slices.Sort(pending)

	nowBootMs := d.opts.Clock.Boot().Milliseconds()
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
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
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

// handleCgroupEventsHint consumes an inotify cgroup.events hint by reading cgroupfs synchronously
// in the writer. It is the 1 s watcher path of the steady-state release.
func (d *Daemon) handleCgroupEventsHint(req writerReq) writerResp {
	ok := writerResp{status: http.StatusOK}
	if d.cfg.Mode == contractv1.ModeCgroup && d.ws.recovering {
		return ok
	}
	ev := req.cgroupEventsEv
	l, found := d.chargedLease(ev.leaseID)
	if !found || contractv1.LeaseState(l.State) != contractv1.LeaseStateDraining {
		return ok
	}
	obs := d.observeSliceForReleaseInWriter(ev.sliceName)
	switch obs.pop {
	case popEmpty:
		return d.releaseDrain(req.ctx, l.ID, ev.sliceName, obs)
	case popAbsent:
		d.triggerReconcile()
	case popPopulated, popUnknown:
		replaced, apiErr := d.noteDrainReplaced(req.ctx, l, obs)
		if apiErr != nil {
			return writerResp{apiErr: apiErr}
		}
		if replaced {
			d.triggerReconcile()
		}
	}
	return ok
}

func (d *Daemon) applyThrottleAlertTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	leaseID string,
	ev sliceMemEvents,
	curBytes int64,
	nowWallMs int64,
) error {
	l, err := store.NewQueries(tx).GetLeaseByID(ctx, leaseID)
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
		nowWallMs, ev.high, ev.max, l.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseMemThrottled, &l.ID, &l.SessionID, contractv1.ThrottlePayload{
			MemHighEvents:   int(ev.high),
			MemMaxEvents:    int(ev.max),
			MemOomKills:     int(ev.oomKill),
			MemHighMiB:      memHighMiB,
			MemCurrentBytes: int(curBytes),
		}); err != nil {
			return err
		}
	}
	ws.leaseMemBaseline[l.ID] = ev
	return nil
}

// handleMemoryEventsHint consumes an inotify memory.events hint by reading memory.events synchronously
// in the writer, bracketed with directory identity checks.
func (d *Daemon) handleMemoryEventsHint(req writerReq) writerResp {
	ev := req.memoryEventsEv
	if snap := d.snap.Load(); snap != nil {
		stillEligible := false
		for _, l := range snap.activeLeases {
			if l.ID == ev.leaseID {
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

	cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, ev.sliceName)
	mev, curBytes, rerr := readSliceMemEvents(d.opts.CgroupFS, ev.sliceName)
	cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, ev.sliceName)
	if rerr != nil || beforeErr != nil || afterErr != nil || (cgBefore.valid && cgBefore.replacedBy(cgAfter)) {
		d.triggerReconcile()
		return writerResp{status: http.StatusOK}
	}
	if prevID, had := d.ws.leaseCgroupID[ev.leaseID]; had && cgAfter.valid && prevID.replacedBy(cgAfter) {
		d.triggerReconcile()
		return writerResp{status: http.StatusOK}
	}

	prev := d.ws.leaseMemBaseline[ev.leaseID]
	if mev.high <= prev.high && mev.max <= prev.max {
		d.ws.leaseMemBaseline[ev.leaseID] = mev
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, ev.leaseID, mev, curBytes, nowWallMs); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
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
