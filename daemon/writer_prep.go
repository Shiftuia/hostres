//go:build linux

package daemon

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

var errPrepReinspect = errors.New("preparation needs a fresh slice inspection")

func (d *Daemon) handleFinishPrep(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	pf := req.prepFinish

	if d.ws.preparing == nil || d.ws.preparing.opID != pf.opID {
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	mem := d.readMemInWriter()

	next := d.ws.clone()
	next.preparing = nil
	next.prepWaitCh = nil
	next.prepLaunchedOpID = 0

	var outcome prepCommitOutcome
	var finalView contractv1.LeaseView
	var committedSnap *readSnapshot
	var prepFailedLeaseID string
	var cleanupOpID uint64
	var grantedVerified bool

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

		// Read current cgroupfs synchronously in the consuming writer transaction.
		pc := checkSlicePopulationInWriter(d.opts.CgroupFS, pf.sliceName)
		pop, popErr := pc.pop, pc.popErr
		cgBefore, beforeErr := pc.cgBefore, pc.beforeErr
		limitsOK := pc.popErr == nil && pc.pop == popEmpty && sliceCgroupLimitsMatch(d.opts.CgroupFS, pf.sliceName, pf.wantProps)
		trackFresh := d.canVerifySliceInMem(pf.sliceName, pf.trackGen, pf.rescanGen, false)
		sliceOK := limitsOK && beforeErr == nil && pc.afterErr == nil && cgBefore.valid && !pc.identityReplaced

		failOp := pf.failOp
		failErr := pf.failErr
		dbusAndWatchOK := pf.dbusPropsOK && pf.watchErr == nil && trackFresh && limitsOK
		if pf.dbusPropsOK && pf.watchErr != nil && failOp == "" {
			failOp = contractv1.EnforcementPayloadOperationStartUnit
			failErr = pf.watchErr.Error()
		} else if pf.dbusPropsOK && !trackFresh && failOp == "" {
			failOp = contractv1.EnforcementPayloadOperationStartUnit
			failErr = "slice invalidated before grant commit"
		} else if pf.dbusPropsOK && pc.popErr == nil && pc.pop == popEmpty && !limitsOK && failOp == "" {
			failOp = contractv1.EnforcementPayloadOperationSetProperty
			failErr = "slice cgroup limits did not match expected properties"
		}

		// Determine if we can grant right now.
		sessDeadline, hasDL := next.sessionDeadlines[s.ID]
		_, pendingEnd := next.sessionPendingEnd[s.ID]
		sessAlive := contractv1.SessionState(s.State) == contractv1.SessionStateActive && !pendingEnd && !s.PendingEndReason.Valid && (!hasDL || sessDeadline > nowBootMs)
		leaseQueued := contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued

		// A removal hint can name an earlier slice. Keep the preparation and
		// recheck systemd outside the writer if all live evidence still agrees.
		if !trackFresh && pf.dbusPropsOK && pf.watchErr == nil && sliceOK && sessAlive && leaseQueued &&
			nowBootMs < pf.startedBootMs+prepBoundMs {
			gen, _ := d.sliceGen(pf.sliceName)
			if gen != pf.trackGen && d.canVerifySliceInMem(pf.sliceName, gen, pf.rescanGen, false) {
				return errPrepReinspect
			}
		}

		canGrant := false
		hasOtherQueued := true
		var prepActiveLeases []store.Lease
		var prepWaitsByLease map[string]map[enum.WaitReason]int64
		var grantedRow store.Lease
		var initMemEv sliceMemEvents
		var grantedCGID cgroupIdentity
		if dbusAndWatchOK && sliceOK && sessAlive && leaseQueued {
			pSnap, aLeases, wByLease, err := d.buildPolicySnapshotForWriterTx(req.ctx, tx, &next, mem, nowBootMs, next.cgroupInput())
			if err != nil {
				return err
			}
			prepActiveLeases = aLeases
			prepWaitsByLease = wByLease
			hasOtherQueued = len(pSnap.Queued) > 1
			if leaseFitsNow(pSnap, l) {
				if ev, _, merr := readSliceMemEvents(d.opts.CgroupFS, pf.sliceName); merr == nil {
					initMemEv = ev
				}
				// Re-verify population, effective limits, and directory identity after reading memory.events.
				pc2 := checkSlicePopulationInWriter(d.opts.CgroupFS, pf.sliceName)
				limitsOK2 := pc2.popErr == nil && pc2.pop == popEmpty && sliceCgroupLimitsMatch(d.opts.CgroupFS, pf.sliceName, pf.wantProps)
				cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, pf.sliceName)
				if pc2.popErr == nil && pc2.pop == popEmpty && limitsOK2 && afterErr == nil && cgAfter.valid && !cgBefore.replacedBy(cgAfter) && !pc2.identityReplaced {
					canGrant = true
					grantedCGID = cgAfter
				} else {
					pop, popErr = pc2.pop, pc2.popErr
					dbusAndWatchOK = false
					if failOp == "" {
						failOp = contractv1.EnforcementPayloadOperationStartUnit
						failErr = "slice changed during verification"
					}
				}
			}
		}

		if canGrant {
			waits := prepWaitsByLease[l.ID]
			if waits == nil {
				waits = make(map[enum.WaitReason]int64)
				prepWaitsByLease[l.ID] = waits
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
			cgDevNull, cgInoNull := cgroupIDSQL(grantedCGID)
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET state = 'granted', granted_at_ms = ?, granted_boot_ms = ?,
				       mode = 'cgroup', cpu_weight = ?, mem_high_mib = ?, mem_max_mib = ?,
				       verified_epoch = ?, cgroup_dev = ?, cgroup_ino = ?,
				       mem_high_baseline = ?, mem_max_baseline = ?,
				       wait_mark_boot_ms = NULL, published_reasons_json = NULL, retry_at_boot_ms = NULL,
				       rev = rev + 1
				WHERE id = ? AND state = 'queued'`,
				nowWallMs, nowBootMs, int64(pf.wantProps.cpuWeight), memHighNull, memMaxNull,
				next.epoch, cgDevNull, cgInoNull, initMemEv.high, initMemEv.max, l.ID); err != nil {
				return err
			}
			if err := q.DeleteSlicePreparation(req.ctx, pf.sliceName); err != nil {
				return err
			}
			if _, wasOrphan := next.unleasedSlices[pf.sliceName]; wasOrphan {
				if err := q.DeleteOrphanSlice(req.ctx, pf.sliceName); err != nil {
					return err
				}
				delete(next.orphanCharges, pf.sliceName)
				delete(next.unleasedSlices, pf.sliceName)
			}
			next.leaseGrantedBoot[l.ID] = nowBootMs
			delete(next.leaseRetryAt, l.ID)
			delete(next.leasePublished, l.ID)
			next.leaseCgroupID[l.ID] = grantedCGID
			next.leaseMemBaseline[l.ID] = initMemEv
			if l.MaxHoldS.Valid && !l.HoldOverdueAlertedAtMs.Valid {
				next.grantedAlerts[l.ID] = grantedAlertInfo{
					alertOriginBootMs: nowBootMs,
					maxHoldMs:         l.MaxHoldS.Int64 * 1000,
				}
			}
			grantedRow = l
			grantedRow.State = string(contractv1.LeaseStateGranted)
			grantedRow.GrantedAtMs = sql.NullInt64{Int64: nowWallMs, Valid: true}
			grantedRow.GrantedBootMs = sql.NullInt64{Int64: nowBootMs, Valid: true}
			grantedRow.Mode = sql.NullString{String: string(contractv1.ModeCgroup), Valid: true}
			grantedRow.CpuWeight = sql.NullInt64{Int64: int64(pf.wantProps.cpuWeight), Valid: true}
			grantedRow.MemHighMib = memHighNull
			grantedRow.MemMaxMib = memMaxNull
			grantedRow.VerifiedEpoch = sql.NullInt64{Int64: next.epoch, Valid: true}
			grantedRow.CgroupDev = cgDevNull
			grantedRow.CgroupIno = cgInoNull
			grantedRow.MemHighBaseline = sql.NullInt64{Int64: initMemEv.high, Valid: true}
			grantedRow.MemMaxBaseline = sql.NullInt64{Int64: initMemEv.max, Valid: true}
			grantedRow.WaitMarkBootMs = sql.NullInt64{}
			grantedRow.PublishedReasonsJson = sql.NullString{}
			grantedRow.RetryAtBootMs = sql.NullInt64{}
			grantedRow.Rev++
			for i := range prepActiveLeases {
				if prepActiveLeases[i].ID == l.ID {
					prepActiveLeases[i] = grantedRow
					break
				}
			}

			waited := int(sumWaitMap(waits))
			wm := buildWaitMsByReason(waits)
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindLeaseGranted, &l.ID, &l.SessionID, contractv1.TransitionPayload{
				Seq:            contractv1.LeaseSeq(l.Seq),
				FromState:      string(contractv1.LeaseStateQueued),
				ToState:        contractv1.LeaseStateGranted,
				Class:          enum.Class(l.Class),
				Tenant:         contractv1.Tenant(l.Tenant),
				EndReason:      nil,
				WaitedMs:       &waited,
				WaitMsByReason: &wm,
			}); err != nil {
				return err
			}
			outcome = prepOutcomeGranted
			grantedVerified = true
		} else {
			// Non-grant outcome: decide disposition from live cgroupfs population + lease state.
			isPopulated := pop == popPopulated
			isUnreadable := popErr != nil || pop == popUnknown
			isConfirmedAbsent := popErr == nil && pop == popAbsent && !pf.dbusActive && pf.dbusReachable

			// Distinguish an aborted grant (D-Bus & empty slice OK, but lease cancelled/session ended/paused/no longer fits)
			// from an enforcement/slice failure.
			isAbort := dbusAndWatchOK && popErr == nil && pop == popEmpty && beforeErr == nil && cgBefore.valid
			if !leaseQueued && (isPopulated || isUnreadable || isConfirmedAbsent) && pf.dbusPropsOK {
				// Lease was already cancelled while inspection was in flight.
				isAbort = true
			}

			if isPopulated || isUnreadable {
				// Atomically convert slice_preparations -> charged orphan_slices (never stop populated/unreadable slice).
				next.orphanCharges[pf.sliceName] = orphanCharge{
					leaseID:   l.ID,
					seq:       l.Seq,
					sliceName: pf.sliceName,
					need:      needFromLease(l),
				}
				if err := q.UpsertOrphanSlice(req.ctx, store.UpsertOrphanSliceParams{
					Unit:          pf.sliceName,
					LeaseID:       sql.NullString{String: l.ID, Valid: true},
					FirstSeenAtMs: nowWallMs,
					Populated:     1,
					Charged:       1,
				}); err != nil {
					return err
				}
				if err := q.DeleteSlicePreparation(req.ctx, pf.sliceName); err != nil {
					return err
				}
				if _, exists := next.unleasedSlices[pf.sliceName]; !exists {
					us := contractv1.UnleasedSlice{
						Unit:      contractv1.UnitName(pf.sliceName),
						Populated: true,
						FirstSeen: tsFromMs(nowWallMs),
					}
					next.unleasedSlices[pf.sliceName] = us
					if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
						return err
					}
				}
				if isUnreadable {
					failOp = contractv1.EnforcementPayloadOperationReadCgroup
					if popErr != nil {
						failErr = "read cgroup.events: " + popErr.Error()
					} else {
						failErr = "slice cgroup.events unreadable"
					}
				} else if failOp == "" {
					failOp = contractv1.EnforcementPayloadOperationStartUnit
					failErr = "existing slice is already populated"
				}
			} else if isConfirmedAbsent {
				// Both systemd (!active) and current writer cgroupfs (popAbsent) agree the slice is gone (0016 exotic #2).
				if err := q.DeleteSlicePreparation(req.ctx, pf.sliceName); err != nil {
					return err
				}
			} else {
				// Slice exists and is empty, or D-Bus state is uncertain: retain slice_preparations and hold
				// capacity under a monotonic operation-owned cleanup token until detached StopUnit confirms absence.
				cleanupOpID = d.nextOpID()
				next.prepCleanup = &prepCleanupHold{
					opID:          cleanupOpID,
					leaseID:       l.ID,
					sliceName:     pf.sliceName,
					need:          needFromLease(l),
					seq:           l.Seq,
					startedBootMs: pf.startedBootMs,
				}
			}

			if isAbort {
				outcome = prepOutcomeAborted
			} else {
				if !leaseQueued {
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
				if failOp == "" {
					failOp = contractv1.EnforcementPayloadOperationStartUnit
				}
				if failErr == "" {
					failErr = "slice preparation failed"
				}
				if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, &l.ID, nil, contractv1.EnforcementPayload{
					Operation: failOp,
					Unit:      contractv1.UnitName(pf.sliceName),
					DbusError: truncateDBusErr(failErr),
				}); err != nil {
					return err
				}
				outcome = prepOutcomeFailed
			}
		}

		if outcome == prepOutcomeGranted && !hasOtherQueued {
			next.lastPassNextMs = 0
			finalView, err = d.buildLeaseViewTx(
				req.ctx, tx, grantedRow, s.Holder, mem, next.hasGPU, nowBootMs, nowWall,
				nil, next.leaseGrantedBoot, next.leasePublished, &next.gpuLockDelayUntilBoot, next.cgroupInput(),
			)
			if err != nil {
				return err
			}
			committedSnap, err = d.captureSnapshotFromDataTx(req.ctx, tx, &next, prepActiveLeases, prepWaitsByLease, nowBootMs)
			return err
		}
		if err := d.runPassTxWithFailed(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall, prepFailedLeaseID); err != nil {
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
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if errors.Is(err, errPrepReinspect) {
		return writerResp{status: http.StatusOK, body: prepCommitReply{outcome: prepOutcomeReinspect}}
	}
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit grant"}}
	}

	if grantedVerified {
		if !d.markSliceVerifiedInMem(pf.leaseID, pf.sliceName, pf.trackGen, pf.rescanGen, false) {
			d.triggerReconcile()
		}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneTerminalInMem(committedSnap)
	d.setDBWritable(true)
	if pf.dbusPropsOK {
		d.setCgroupHealth(true, d.ws.classSlicesPresent)
	}
	d.broadcast()
	d.launchPrepIfPending()

	return writerResp{status: http.StatusOK, body: prepCommitReply{
		outcome:         outcome,
		needCleanupHold: cleanupOpID != 0,
		cleanupOpID:     cleanupOpID,
		resp:            writerResp{status: http.StatusCreated, body: finalView},
	}}
}

// handleFinishPrepCleanup validates cleanup completion against the hold's operation ID (never a lease/slice
// generation) and synchronously re-reads cgroupfs before releasing or transferring the charge.
func (d *Daemon) handleFinishPrepCleanup(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	done := req.prepCleanupDone
	if d.ws.prepCleanup == nil || d.ws.prepCleanup.sliceName != done.sliceName || d.ws.prepCleanup.opID != done.opID {
		return writerResp{status: http.StatusOK, body: finishPrepCleanupReply{needRetry: false}}
	}

	hold := *d.ws.prepCleanup
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hold.sliceName)
	pop, popErr := pc.pop, pc.popErr

	// Re-check live cgroupfs: a late StopUnit "done" cannot free a slice that is now populated or empty again.
	isAbsent := popErr == nil && pop == popAbsent && done.dbusConfirmedGone
	isUnreadable := popErr != nil || pop == popUnknown
	isPopulated := pop == popPopulated || done.consistsOf

	if !isAbsent && !isUnreadable && !isPopulated {
		// The slice is still present and empty (or D-Bus did not confirm absence); return retry
		// directly to the worker owning this operation instead of a lossy channel enqueue.
		return writerResp{status: http.StatusOK, body: finishPrepCleanupReply{needRetry: true}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	isOrphan := isPopulated || isUnreadable
	next := d.ws.clone()
	next.prepCleanup = nil
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		if err := q.DeleteSlicePreparation(req.ctx, hold.sliceName); err != nil {
			return err
		}
		if isOrphan {
			// Release hold, persist orphan_slice, keep capacity charged.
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
			if isUnreadable {
				errMsg := done.errStr
				if popErr != nil {
					errMsg = "read cgroup.events: " + popErr.Error()
				} else if errMsg == "" {
					errMsg = "cgroup.events unreadable during cleanup"
				}
				if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, &hold.leaseID, nil, contractv1.EnforcementPayload{
					Operation: contractv1.EnforcementPayloadOperationReadCgroup,
					Unit:      contractv1.UnitName(hold.sliceName),
					DbusError: truncateDBusErr(errMsg),
				}); err != nil {
					return err
				}
			}
		}
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to finish prep cleanup"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	if isAbsent {
		d.disarmSliceWatches(hold.sliceName)
	}
	d.broadcast()
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: finishPrepCleanupReply{needRetry: false}}
}

func (d *Daemon) handlePrepCleanupAlert(req writerReq) writerResp {
	ap := req.prepCleanupAlert
	if d.ws.prepCleanup == nil || d.ws.prepCleanup.sliceName != ap.sliceName || d.ws.prepCleanup.opID != ap.opID {
		return writerResp{status: http.StatusOK}
	}
	leaseID := d.ws.prepCleanup.leaseID
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	errMsg := ap.errStr
	if errMsg == "" {
		errMsg = "cleanup StopUnit keeps failing"
	}
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, &leaseID, nil, contractv1.EnforcementPayload{
			Operation: contractv1.EnforcementPayloadOperationStopUnit,
			Unit:      contractv1.UnitName(ap.sliceName),
			DbusError: truncateDBusErr(errMsg),
		}); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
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
