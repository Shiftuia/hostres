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

// verifyLease decides one charged lease's enforcement from the D-Bus hint and a cgroupfs read made in
// this writer turn. Recovery and the steady-state path share it. It never releases a charge.
func (d *Daemon) verifyLease(ctx context.Context, l store.Lease, h leaseHint) writerResp {
	unusable := leaseResp(leaseReply{unusable: true})
	if h.dbusErr || h.watchErr {
		return unusable
	}
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, h.sliceName)
	if h.setPropErr != "" {
		return d.enforcementFailed(ctx, l, h, pc.cgAfter, h.setPropErr)
	}
	if !h.dbusActive || !h.dbusPropsOK || pc.popErr != nil || pc.pop == popUnknown || pc.pop == popAbsent ||
		pc.beforeErr != nil || pc.afterErr != nil || !pc.cgBefore.valid || !pc.cgAfter.valid || pc.identityReplaced {
		if l.EnforcementFailed != 0 && h.dbusActive && !h.dbusPropsOK {
			// The known fault: keep the state without asking for another correction.
			_ = d.markSliceInspectedInMem(l.ID, h.sliceName, h.trackGen, h.rescanGen)
			return leaseResp(leaseReply{})
		}
		return unusable
	}
	want, storedLimitsOK := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
	limitsOK := storedLimitsOK && sliceCgroupLimitsMatch(d.opts.CgroupFS, h.sliceName, want)
	cgCheck, checkErr := statCgroupIdentity(d.opts.CgroupFS, h.sliceName)
	if checkErr != nil || !cgCheck.valid || pc.cgBefore.replacedBy(cgCheck) {
		return unusable
	}
	if !limitsOK {
		switch {
		case l.EnforcementFailed != 0 && !h.retry:
			return d.enforcementFailed(ctx, l, h, cgCheck, "")
		case !h.verify:
			return unusable
		case !h.kernelCorrected:
			return leaseResp(leaseReply{needKernelCorrect: true})
		}
		return d.enforcementFailed(ctx, l, h, cgCheck, "kernel cgroup limits did not match after SetUnitProperties")
	}
	if h.verify && !d.canVerifySliceInMem(h.sliceName, h.trackGen, h.rescanGen, h.fullRescan) {
		return leaseResp(leaseReply{stale: true})
	}

	prereqsOK := readModePrerequisites(d.opts.CgroupFS)
	prereqsChanged := prereqsOK != d.ws.modePrereqsOK
	replaced := h.recreated || d.ws.leaseCgroupID[l.ID].replacedBy(cgCheck)
	needCountersLost := replaced && l.CountersLost == 0
	needPersistCG := cgroupIDDiffersFromLease(l, cgCheck)
	needVerifyDB := h.verify && (!l.VerifiedEpoch.Valid || l.VerifiedEpoch.Int64 != d.ws.epoch || l.EnforcementFailed != 0)
	// The periodic tick only observes. A replaced slice, or a failed one that now reads right, goes to a
	// reconcile, which verifies it afresh: that later success is what clears enforcement_failed.
	needInvalidateReplaced := !h.verify && replaced
	needInvalidateDB := needInvalidateReplaced && l.VerifiedEpoch.Valid
	reply := leaseReply{needReconcile: needInvalidateReplaced || (!h.verify && l.EnforcementFailed != 0)}

	var emitThrottle, persistBase bool
	var memEv sliceMemEvents
	var memCurBytes int64
	if !l.MemThrottleAlertedAtMs.Valid {
		if mev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, h.sliceName); merr == nil {
			memEv, memCurBytes = mev, curBytes
			if prev, hasBase := d.ws.leaseMemBaseline[l.ID]; hasBase {
				emitThrottle = mev.high > prev.high || mev.max > prev.max
			} else {
				persistBase = !l.MemHighBaseline.Valid
			}
		}
	}

	needPass := prereqsChanged && d.ws.hasQueuedLeases
	if !needCountersLost && !needPersistCG && !needVerifyDB && !needInvalidateDB && !emitThrottle && !persistBase && !needPass {
		d.ws.leaseCgroupID[l.ID] = cgCheck
		if h.verify {
			reply.stale = !d.markSliceVerifiedInMem(l.ID, h.sliceName, h.trackGen, h.rescanGen, h.fullRescan)
		} else if reply.needReconcile {
			d.markLeaseUnverifiedOnlyInMem(l.ID)
		}
		if prereqsChanged {
			d.ws.modePrereqsOK = prereqsOK
			d.publishSnapshotNoTx()
		}
		return leaseResp(reply)
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()
	next := d.ws.clone()
	next.modePrereqsOK = prereqsOK
	var committedSnap *readSnapshot

	err = d.storeWrite(ctx, func(tx store.Tx) error {
		if needCountersLost {
			next.leaseCountersLost[l.ID] = true
			if err := persistLeaseCountersLostTx(ctx, tx, l.ID); err != nil {
				return err
			}
		}
		next.leaseCgroupID[l.ID] = cgCheck
		if needPersistCG {
			if err := persistLeaseCgroupIDTx(ctx, tx, l.ID, cgCheck); err != nil {
				return err
			}
		}
		if needInvalidateDB {
			if _, err := tx.ExecContext(ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, l.ID); err != nil {
				return err
			}
		} else if needVerifyDB {
			if _, err := tx.ExecContext(ctx, `
				UPDATE leases SET verified_epoch = ?, enforcement_failed = 0
				WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, l.ID); err != nil {
				return err
			}
		}
		if emitThrottle {
			if err := d.applyThrottleAlertTx(ctx, tx, idSrc, &next, l.ID, memEv, memCurBytes, nowWall.UnixMilli()); err != nil {
				return err
			}
		} else if persistBase {
			next.leaseMemBaseline[l.ID] = memEv
			if err := persistLeaseMemBaselineIfNullTx(ctx, tx, l.ID, memEv); err != nil {
				return err
			}
		}
		if needPass {
			if err := d.runPassTx(ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply lease inspection"}}
	}

	if h.verify {
		reply.stale = !d.markSliceVerifiedInMem(l.ID, h.sliceName, h.trackGen, h.rescanGen, h.fullRescan)
	} else if reply.needReconcile {
		d.markLeaseUnverifiedOnlyInMem(l.ID)
		d.clearInvalidationPending(l.ID)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.launchPrepIfPending()
	return leaseResp(reply)
}

// handleRecoverLease inspects one charged lease for recovery. It verifies the lease or marks it for
// the steady-state path, and holds no release.
func (d *Daemon) handleRecoverLease(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	h := req.lease
	l, ok, apiErr := d.hintedLease(req.ctx, h)
	if apiErr != nil {
		return writerResp{apiErr: apiErr}
	}
	if !ok || !d.canVerifySliceInMem(h.sliceName, h.trackGen, h.rescanGen, true) {
		return leaseResp(leaseReply{}) // the commit gate asks for a new inspection if one is still owed
	}
	if contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining && !h.dbusActive {
		if pc := checkSlicePopulationInWriter(d.opts.CgroupFS, h.sliceName); pc.popErr == nil && pc.pop == popAbsent {
			// Accounted for: the first steady-state pass reads it again and ends the lease.
			_ = d.markSliceInspectedInMem(l.ID, h.sliceName, h.trackGen, h.rescanGen)
			return leaseResp(leaseReply{})
		}
		return leaseResp(leaseReply{unusable: true})
	}
	return d.verifyLease(req.ctx, l, h)
}

// handleDiscoverOrphansStep pages host cgroup directory discovery across bounded writer turns
// and returns the merged unleased slice list once complete (used by both Phase B and steady-state live reconcile).
func (d *Daemon) handleDiscoverOrphansStep(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	r := req.discoverOrphans
	if r.reset {
		d.orphanDirCursor.reset()
		d.orphanDiscoveredDirs = make(map[string]bool)
	}
	if d.orphanDiscoveredDirs == nil {
		d.orphanDiscoveredDirs = make(map[string]bool)
	}

	page, done, err := d.orphanDirCursor.step(d.opts.CgroupFS, inspectionBatchSize)
	if err != nil {
		if r.phaseB {
			d.orphanDiscoveredDirs = nil
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to list lease slice dirs"}}
		}
		done = true
	} else {
		for _, name := range page {
			d.orphanDiscoveredDirs[name] = true
		}
	}
	if !done {
		return writerResp{status: http.StatusOK, body: discoverOrphansStepReply{done: false}}
	}

	hostDirs := d.orphanDiscoveredDirs
	d.orphanDiscoveredDirs = nil

	candidates := make(map[string]bool, len(r.listedLeaseSlices)+len(hostDirs))
	for _, name := range r.listedLeaseSlices {
		candidates[name] = true
	}
	for name := range hostDirs {
		candidates[name] = true
	}
	for name := range d.ws.unleasedSlices {
		candidates[name] = true
	}
	reply := discoverOrphansStepReply{done: true}
	for name := range candidates {
		// Recovery only looks at newly found slices; a recorded orphan waits for the steady-state path.
		if _, recorded := d.ws.unleasedSlices[name]; d.sliceOwned(name) || (r.phaseB && recorded) {
			continue
		}
		reply.unleasedNames = append(reply.unleasedNames, name)
	}
	slices.Sort(reply.unleasedNames)
	return writerResp{status: http.StatusOK, body: reply}
}

// recordOrphan records one unleased slice found on the host. It only ever adds a charge.
func (d *Daemon) recordOrphan(ctx context.Context, name string, populated bool) writerResp {
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()
	next := d.ws.clone()
	var committedSnap *readSnapshot

	err = d.storeWrite(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		class, lid, _ := parseLeaseSliceName(name)
		l, lerr := q.GetLeaseByID(ctx, lid)
		if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
			return lerr
		}
		var leaseIDNull sql.NullString
		var charged, popInt int64
		if lerr == nil && enum.Class(l.Class) == class && !l.GrantedAtMs.Valid {
			next.orphanCharges[name] = orphanCharge{leaseID: l.ID, seq: l.Seq, sliceName: name, need: needFromLease(l)}
			leaseIDNull = sql.NullString{String: l.ID, Valid: true}
			charged = 1
		}
		if populated {
			popInt = 1
		}
		if err := q.UpsertOrphanSlice(ctx, store.UpsertOrphanSliceParams{
			Unit:          name,
			LeaseID:       leaseIDNull,
			FirstSeenAtMs: nowWallMs,
			Populated:     popInt,
			Charged:       charged,
		}); err != nil {
			return err
		}
		us := contractv1.UnleasedSlice{Unit: contractv1.UnitName(name), Populated: populated, FirstSeen: tsFromMs(nowWallMs)}
		next.unleasedSlices[name] = us
		if next.recovering {
			next.phaseBOrphanedUnits[name] = true
		}
		if err := insertEventTx(ctx, tx, idSrc, &next, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
			return err
		}
		if charged != 0 && !next.recovering {
			if err := d.runPassTx(ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to record orphan slice"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

// handleRecoverUnleased accounts for one newly found unleased slice during recovery. It is add-only:
// recovery never deletes an orphan or its charge.
func (d *Daemon) handleRecoverUnleased(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	hint := req.unleased
	if _, recorded := d.ws.unleasedSlices[hint.name]; recorded || d.sliceOwned(hint.name) {
		return writerResp{status: http.StatusOK}
	}
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hint.name)
	if pc.popErr == nil && pc.pop == popAbsent {
		if hint.dbusConfirmedGone && hint.stoppedByUs {
			d.ws.phaseBStoppedUnits[hint.name] = true
			d.disarmSliceWatches(hint.name)
		}
		return writerResp{status: http.StatusOK}
	}
	return d.recordOrphan(req.ctx, hint.name, pc.popErr != nil || pc.pop != popEmpty || hint.consistsOf)
}

// recoveryOutcome reports whether a charged lease has a recorded inspection outcome at rescan
// generation rgen, and whether it counts as a kept slice. A drain with no outcome to keep (its slice is
// gone) is accounted for and left to the steady-state path.
func (d *Daemon) recoveryOutcome(l store.Lease, rgen uint64, epoch int64) (accounted, kept bool) {
	if !d.isLeaseVerifiedForRescan(l.ID, rgen) {
		return false, false
	}
	kept = l.EnforcementFailed != 0 ||
		(l.VerifiedEpoch.Valid && l.VerifiedEpoch.Int64 == epoch && !d.isLeaseUnverifiedInMem(l.ID))
	return kept || contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining, kept
}

// handleCommitPhaseB commits reclaim_done once every kept lease has a recorded inspection outcome.
// It reports only committed ends: recovery ends no lease and releases no charge.
func (d *Daemon) handleCommitPhaseB(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	prereqsOK := readModePrerequisites(d.opts.CgroupFS)
	commitReq := req.phaseBCommit

	var slicesKept int
	_, curRGen := d.sliceGen("")
	incomplete := curRGen != commitReq.rescanGen
	for _, l := range d.chargedLeases() {
		accounted, kept := d.recoveryOutcome(l, commitReq.rescanGen, d.ws.epoch)
		incomplete = incomplete || !accounted
		if kept {
			slicesKept++
		}
	}
	if incomplete {
		return writerResp{status: http.StatusOK, body: phaseBCommitReply{incomplete: true}}
	}

	next := d.ws.clone()
	next.recovering = false
	next.modePrereqsOK = prereqsOK
	next.dbusReachable = true
	next.classSlicesPresent = true
	next.lastReconcileBootMs = nowBootMs
	next.lastPeriodicReinspectBootMs = nowBootMs
	slicesStopped := len(next.phaseBStoppedUnits)
	slicesOrphaned := len(next.phaseBOrphanedUnits)
	next.phaseBStoppedUnits = make(map[string]bool)
	next.phaseBOrphanedUnits = make(map[string]bool)

	mem := d.readMemInWriter()
	var committedSnap *readSnapshot
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(req.ctx,
			"UPDATE daemon_starts SET reclaim_done_at_ms = ? WHERE epoch = ?",
			nowWallMs, next.epoch); err != nil {
			return err
		}
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindReclaimDone, nil, nil, contractv1.ReclaimPayload{
			SessionsRenewed: next.phaseASessionsRenewed,
			SessionsEnded:   next.phaseASessionsEnded,
			SlicesKept:      slicesKept,
			SlicesStopped:   slicesStopped,
			SlicesOrphaned:  slicesOrphaned,
			LeasesEnded:     next.phaseALeasesEnded,
		}); err != nil {
			return err
		}
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit phase B"}}
	}

	d.finishWatcherRescan(commitReq.rescanGen)
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.setCgroupHealth(true, true)
	d.broadcast()
	// A restored preparation resumes its cleanup now that recovery is over.
	if hold := d.ws.prepCleanup; hold != nil {
		d.enqueueStopSlice(cleanupReq{sliceName: hold.sliceName, opID: hold.opID, prepCleanup: true})
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: phaseBCommitReply{incomplete: false}}
}
