//go:build linux

package daemon

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

func (d *Daemon) handleReleaseLease(req writerReq) writerResp {
	// Recovery gate: no terminal transition before phase B commits.
	if d.cfg.Mode == contractv1.ModeCgroup && d.ws.recovering {
		return writerResp{apiErr: &apiError{
			status:      http.StatusServiceUnavailable,
			code:        contractv1.ErrorCodeDaemonRecovering,
			message:     "daemon reclaim phase B in progress",
			retryAfterS: 1,
		}}
	}
	sessRow, apiErr := d.authSessionBySecret(req.ctx, req.secret)
	if apiErr != nil {
		return writerResp{apiErr: apiErr}
	}

	// Read current lease state first so replays and errors commit nothing.
	var leaseRow store.Lease
	var replayReceipt *contractv1.ReleaseReceipt
	var checkErr *apiError
	err := d.opts.Store.Read(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		l, err := q.GetLeaseByID(req.ctx, req.leaseID)
		if errors.Is(err, sql.ErrNoRows) {
			checkErr = &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeUnknownLease, message: "unknown lease"}
			return nil
		}
		if err != nil {
			return err
		}
		if l.SessionID != sessRow.ID {
			checkErr = &apiError{status: http.StatusForbidden, code: contractv1.ErrorCodeNotOwner, message: "lease belongs to another session"}
			return nil
		}
		leaseRow = l

		st := contractv1.LeaseState(l.State)
		switch st {
		case contractv1.LeaseStateQueued, contractv1.LeaseStateGranted:
			return nil
		case contractv1.LeaseStateCancelled:
			if l.EndReason.String == string(enum.EndReasonClientCancel) {
				waits, err := loadLeaseWaits(req.ctx, tx, l.ID)
				if err != nil {
					return err
				}
				replayReceipt = &contractv1.ReleaseReceipt{
					LeaseID:        contractv1.UUID(l.ID),
					Seq:            contractv1.LeaseSeq(l.Seq),
					State:          contractv1.ReleaseReceiptStateCancelled,
					EndReason:      contractv1.ReleaseReceiptEndReasonClientCancel,
					Outcome:        contractv1.Outcome(l.Outcome.String),
					Replay:         true,
					WaitedMs:       int(sumWaitMap(waits)),
					WaitMsByReason: buildWaitMsByReason(waits),
					Usage:          nil,
				}
				return nil
			}
			checkErr = tombstoneErr(l)
		case contractv1.LeaseStateReleased:
			if l.EndReason.String == string(enum.EndReasonClientRelease) {
				waits, err := loadLeaseWaits(req.ctx, tx, l.ID)
				if err != nil {
					return err
				}
				u, err := q.GetUsageReceipt(req.ctx, l.ID)
				if err != nil {
					return err
				}
				replayReceipt = &contractv1.ReleaseReceipt{
					LeaseID:        contractv1.UUID(l.ID),
					Seq:            contractv1.LeaseSeq(l.Seq),
					State:          contractv1.ReleaseReceiptStateReleased,
					EndReason:      contractv1.ReleaseReceiptEndReasonClientRelease,
					Outcome:        contractv1.Outcome(l.Outcome.String),
					Replay:         true,
					WaitedMs:       int(sumWaitMap(waits)),
					WaitMsByReason: buildWaitMsByReason(waits),
					Usage:          usageSummaryFromRow(u),
				}
				return nil
			}
			checkErr = tombstoneErr(l)
		case contractv1.LeaseStateDraining:
			if l.EndReason.String == string(enum.EndReasonClientRelease) {
				waits, err := loadLeaseWaits(req.ctx, tx, l.ID)
				if err != nil {
					return err
				}
				replayReceipt = &contractv1.ReleaseReceipt{
					LeaseID:        contractv1.UUID(l.ID),
					Seq:            contractv1.LeaseSeq(l.Seq),
					State:          contractv1.ReleaseReceiptStateDraining,
					EndReason:      contractv1.ReleaseReceiptEndReasonClientRelease,
					Outcome:        contractv1.Outcome(l.Outcome.String),
					Replay:         true,
					WaitedMs:       int(sumWaitMap(waits)),
					WaitMsByReason: buildWaitMsByReason(waits),
					Usage:          nil,
				}
				return nil
			}
			checkErr = &apiError{
				status:     http.StatusConflict,
				code:       contractv1.ErrorCodeInvalidTransition,
				message:    "lease is draining for a session reason",
				leaseID:    l.ID,
				leaseState: st,
			}
		default:
			checkErr = tombstoneErr(l)
		}
		return nil
	})
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to read lease"}}
	}
	if checkErr != nil {
		return writerResp{apiErr: checkErr}
	}
	if replayReceipt != nil {
		return writerResp{status: http.StatusOK, body: *replayReceipt}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()

	var sliceName string
	var releaseObs terminalObs
	if d.cfg.Mode == contractv1.ModeCgroup && contractv1.LeaseState(leaseRow.State) == contractv1.LeaseStateGranted {
		sliceName = leaseSliceName(enum.Class(leaseRow.Class), leaseRow.ID)
		releaseObs = d.observeSliceForReleaseInWriter(sliceName)
	}

	next := d.ws.clone()
	var receipt contractv1.ReleaseReceipt
	var stopAfterCommit bool
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		oc := req.releaseReq.Outcome
		runPass := true
		switch contractv1.LeaseState(leaseRow.State) {
		case contractv1.LeaseStateQueued:
			if err := d.endQueuedLeaseTx(req.ctx, tx, idSrc, &next, leaseRow, contractv1.LeaseStateCancelled, enum.EndReasonClientCancel, &oc, nowBootMs, nowWallMs); err != nil {
				return err
			}
			waits, err := loadLeaseWaits(req.ctx, tx, leaseRow.ID)
			if err != nil {
				return err
			}
			receipt = contractv1.ReleaseReceipt{
				LeaseID:        contractv1.UUID(leaseRow.ID),
				Seq:            contractv1.LeaseSeq(leaseRow.Seq),
				State:          contractv1.ReleaseReceiptStateCancelled,
				EndReason:      contractv1.ReleaseReceiptEndReasonClientCancel,
				Outcome:        oc,
				Replay:         false,
				WaitedMs:       int(sumWaitMap(waits)),
				WaitMsByReason: buildWaitMsByReason(waits),
				Usage:          nil,
			}
		case contractv1.LeaseStateGranted:
			// Fail closed on populated or unknown cgroup.events (keep capacity held as draining).
			if d.cfg.Mode == contractv1.ModeCgroup && (releaseObs.pop == popPopulated || releaseObs.pop == popUnknown) {
				if releaseObs.identityReplaced || (releaseObs.cgID.valid && next.leaseCgroupID[leaseRow.ID].replacedBy(releaseObs.cgID)) {
					next.leaseCountersLost[leaseRow.ID] = true
					if err := persistLeaseCountersLostTx(req.ctx, tx, leaseRow.ID); err != nil {
						return err
					}
				}
				if err := d.transitionToDrainingTx(req.ctx, tx, idSrc, &next, leaseRow, enum.EndReasonClientRelease, &oc, nowBootMs, nowWallMs); err != nil {
					return err
				}
				waits, err := loadLeaseWaits(req.ctx, tx, leaseRow.ID)
				if err != nil {
					return err
				}
				receipt = contractv1.ReleaseReceipt{
					LeaseID:        contractv1.UUID(leaseRow.ID),
					Seq:            contractv1.LeaseSeq(leaseRow.Seq),
					State:          contractv1.ReleaseReceiptStateDraining,
					EndReason:      contractv1.ReleaseReceiptEndReasonClientRelease,
					Outcome:        oc,
					Replay:         false,
					WaitedMs:       int(sumWaitMap(waits)),
					WaitMsByReason: buildWaitMsByReason(waits),
					Usage:          nil,
				}
				runPass = false
			} else {
				if d.cfg.Mode == contractv1.ModeCgroup {
					if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, leaseRow, contractv1.LeaseStateReleased, enum.EndReasonClientRelease, &oc, releaseObs, true, nowBootMs, nowWallMs); err != nil {
						return err
					}
					stopAfterCommit = releaseObs.pop == popEmpty
				} else {
					if err := d.endGrantedLeaseTx(req.ctx, tx, idSrc, &next, leaseRow, contractv1.LeaseStateReleased, enum.EndReasonClientRelease, &oc, nowBootMs, nowWallMs); err != nil {
						return err
					}
				}
				waits, err := loadLeaseWaits(req.ctx, tx, leaseRow.ID)
				if err != nil {
					return err
				}
				u, err := q.GetUsageReceipt(req.ctx, leaseRow.ID)
				if err != nil {
					return err
				}
				receipt = contractv1.ReleaseReceipt{
					LeaseID:        contractv1.UUID(leaseRow.ID),
					Seq:            contractv1.LeaseSeq(leaseRow.Seq),
					State:          contractv1.ReleaseReceiptStateReleased,
					EndReason:      contractv1.ReleaseReceiptEndReasonClientRelease,
					Outcome:        oc,
					Replay:         false,
					WaitedMs:       int(sumWaitMap(waits)),
					WaitMsByReason: buildWaitMsByReason(waits),
					Usage:          usageSummaryFromRow(u),
				}
			}
		default:
			return errors.New("unexpected lease state")
		}

		if runPass && (next.hasQueuedLeases || next.lastPassNextMs > 0) {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to release lease"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneTerminalInMem(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	if stopAfterCommit {
		d.enqueueStopSlice(cleanupReq{sliceName: sliceName})
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: receipt}
}

func (d *Daemon) handleConfirmLease(req writerReq) writerResp {
	if req.peerPID <= 0 {
		return writerResp{apiErr: &apiError{status: http.StatusForbidden, code: contractv1.ErrorCodeForbidden, message: "peer credentials unavailable"}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	var leaseRow store.Lease
	var alreadyConfirmedView *contractv1.LeaseView
	var notFound bool
	err := d.opts.Store.Read(req.ctx, func(tx store.Tx) error {
		l, err := store.NewQueries(tx).GetLeaseByID(req.ctx, req.leaseID)
		if errors.Is(err, sql.ErrNoRows) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		leaseRow = l
		if contractv1.LeaseState(l.State) == contractv1.LeaseStateGranted && l.ConfirmedAtMs.Valid {
			v, err := d.buildLeaseViewTx(
				req.ctx, tx, l, "", d.ws.lastValidMem, d.ws.hasGPU, nowBootMs, nowWall,
				nil, d.ws.leaseGrantedBoot, d.ws.leasePublished, &d.ws.gpuLockDelayUntilBoot, d.ws.cgroupInput(),
			)
			if err != nil {
				return err
			}
			alreadyConfirmedView = &v
		}
		return nil
	})
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to read lease"}}
	}
	if notFound {
		return writerResp{apiErr: &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeUnknownLease, message: "unknown lease"}}
	}

	st := contractv1.LeaseState(leaseRow.State)

	if st == contractv1.LeaseStateGranted {
		if d.cfg.Mode == contractv1.ModeCgroup {
			sliceName := leaseSliceName(enum.Class(leaseRow.Class), leaseRow.ID)
			// 1. Pinned peer placement check synchronously inside the writer turn.
			var callerCgroup string
			if req.peerPin != nil {
				if cg, rerr := req.peerPin.readCgroup(d.opts.ProcFS, req.peerPID); rerr == nil {
					callerCgroup = cg
				}
			}
			if !isCallerInSlice(d.opts.CgroupRoot, sliceName, callerCgroup) {
				return d.denyConfirm(req, leaseRow, contractv1.ConfirmDeniedPayloadCauseNotPlaced, &apiError{
					status:     http.StatusForbidden,
					code:       contractv1.ErrorCodeNotPlaced,
					message:    "caller is not placed inside the lease slice",
					leaseID:    leaseRow.ID,
					leaseState: st,
				})
			}
			// 2. Slice verification check: unverified or enforcement_failed slice answers 503 with NO event.
			if !leaseRow.VerifiedEpoch.Valid || leaseRow.VerifiedEpoch.Int64 != d.ws.epoch ||
				leaseRow.EnforcementFailed != 0 || d.isConfirmBlockedInMem(leaseRow.ID) {
				return writerResp{apiErr: &apiError{
					status:      http.StatusServiceUnavailable,
					code:        contractv1.ErrorCodeDaemonRecovering,
					message:     "lease slice not yet verified in this daemon start",
					retryAfterS: 1,
				}}
			}
			// 3. Reread slice directory identity and effective kernel limits in the answering writer turn.
			cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
			want, storedLimitsOK := expectedSlicePropsForLease(leaseRow, d.cfg.MemMaxPct)
			prevCG := d.ws.leaseCgroupID[leaseRow.ID]
			limitsOK := storedLimitsOK && beforeErr == nil && cgBefore.valid &&
				(!prevCG.valid || !prevCG.replacedBy(cgBefore)) &&
				sliceCgroupLimitsMatch(d.opts.CgroupFS, sliceName, want)
			cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
			if !limitsOK || afterErr != nil || !cgAfter.valid || cgBefore.replacedBy(cgAfter) ||
				(prevCG.valid && prevCG.replacedBy(cgAfter)) {
				d.markLeaseUnverifiedInMem(leaseRow.ID)
				d.triggerReconcile()
				return writerResp{apiErr: &apiError{
					status:      http.StatusServiceUnavailable,
					code:        contractv1.ErrorCodeDaemonRecovering,
					message:     "lease slice not yet verified in this daemon start",
					retryAfterS: 1,
				}}
			}
		}

		if alreadyConfirmedView != nil {
			// Repeated confirm on an already-confirmed, placed, verified granted lease commits nothing.
			return writerResp{status: http.StatusOK, body: *alreadyConfirmedView}
		}

		next := d.ws.clone()
		var view contractv1.LeaseView
		var committedSnap *readSnapshot
		err = d.storeWrite(req.ctx, func(tx store.Tx) error {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET confirmed_at_ms = ?, rev = rev + 1
				WHERE id = ? AND state = 'granted' AND confirmed_at_ms IS NULL`, nowWallMs, leaseRow.ID); err != nil {
				return err
			}
			updated, err := store.NewQueries(tx).GetLeaseByID(req.ctx, leaseRow.ID)
			if err != nil {
				return err
			}
			view, err = d.buildLeaseViewTx(
				req.ctx, tx, updated, "", next.lastValidMem, next.hasGPU, nowBootMs, nowWall,
				nil, next.leaseGrantedBoot, next.leasePublished, &next.gpuLockDelayUntilBoot, next.cgroupInput(),
			)
			if err != nil {
				return err
			}
			committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
			return err
		})
		if err != nil {
			d.recordWriteErr(req.ctx, err)
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to confirm lease"}}
		}
		d.ws = next
		d.snap.Store(committedSnap)
		d.setDBWritable(true)
		d.broadcast()
		return writerResp{status: http.StatusOK, body: view}
	}

	var apiErr *apiError
	if st == contractv1.LeaseStateQueued || st == contractv1.LeaseStateDraining {
		apiErr = &apiError{
			status:     http.StatusConflict,
			code:       contractv1.ErrorCodeInvalidTransition,
			message:    "lease is not granted",
			leaseID:    leaseRow.ID,
			leaseState: st,
		}
	} else {
		apiErr = tombstoneErr(leaseRow)
	}
	return d.denyConfirm(req, leaseRow, contractv1.ConfirmDeniedPayloadCauseNotGranted, apiErr)
}

func (d *Daemon) denyConfirm(req writerReq, leaseRow store.Lease, cause contractv1.ConfirmDeniedPayloadCause, replyErr *apiError) writerResp {
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindLeaseConfirmDenied, &leaseRow.ID, &leaseRow.SessionID, contractv1.ConfirmDeniedPayload{
			Cause:      cause,
			LeaseState: contractv1.LeaseState(leaseRow.State),
			PeerPid:    req.peerPID,
		}); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to record confirm denial"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{apiErr: replyErr}
}

func (d *Daemon) handleRevokeLease(req writerReq) writerResp {
	// Recovery gate: no terminal transition before phase B commits.
	if d.cfg.Mode == contractv1.ModeCgroup && d.ws.recovering {
		return writerResp{apiErr: &apiError{
			status:      http.StatusServiceUnavailable,
			code:        contractv1.ErrorCodeDaemonRecovering,
			message:     "daemon reclaim phase B in progress",
			retryAfterS: 1,
		}}
	}
	var leaseRow store.Lease
	var checkErr *apiError
	err := d.opts.Store.Read(req.ctx, func(tx store.Tx) error {
		l, err := store.NewQueries(tx).GetLeaseByID(req.ctx, req.leaseID)
		if errors.Is(err, sql.ErrNoRows) {
			checkErr = &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeUnknownLease, message: "unknown lease"}
			return nil
		}
		if err != nil {
			return err
		}
		leaseRow = l
		st := contractv1.LeaseState(l.State)
		switch st {
		case contractv1.LeaseStateQueued, contractv1.LeaseStateDraining:
			return nil
		case contractv1.LeaseStateGranted:
			checkErr = &apiError{
				status:     http.StatusConflict,
				code:       contractv1.ErrorCodeInvalidTransition,
				message:    "cannot revoke a granted lease",
				leaseID:    l.ID,
				leaseState: st,
			}
		default:
			checkErr = tombstoneErr(l)
		}
		return nil
	})
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to read lease"}}
	}
	if checkErr != nil {
		return writerResp{apiErr: checkErr}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()

	// The same evidence-reading rule as a client release decides whether a draining lease's slice is
	// already empty or absent: an already empty drain ends here; a populated or unknown one only gets
	// its pending operator decision recorded, so the existing stray-stop grace and drain rule finish it
	// (S-16), keeping the original draining reason until then.
	var sliceName string
	var revokeObs terminalObs
	draining := contractv1.LeaseState(leaseRow.State) == contractv1.LeaseStateDraining
	if d.cfg.Mode == contractv1.ModeCgroup && draining {
		sliceName = leaseSliceName(enum.Class(leaseRow.Class), leaseRow.ID)
		revokeObs = d.observeSliceForReleaseInWriter(sliceName)
	}
	finishNow := !draining || revokeObs.pop == popEmpty || revokeObs.pop == popAbsent

	next := d.ws.clone()
	var view contractv1.LeaseView
	var committedSnap *readSnapshot
	var stopAfterCommit, needReconcile bool

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		switch contractv1.LeaseState(leaseRow.State) {
		case contractv1.LeaseStateQueued:
			if err := d.endQueuedLeaseTx(req.ctx, tx, idSrc, &next, leaseRow, contractv1.LeaseStateRevoked, enum.EndReasonOperatorRevoke, nil, nowBootMs, nowWallMs); err != nil {
				return err
			}
		case contractv1.LeaseStateDraining:
			switch {
			case d.cfg.Mode != contractv1.ModeCgroup:
				if err := d.endGrantedLeaseTx(req.ctx, tx, idSrc, &next, leaseRow, contractv1.LeaseStateRevoked, enum.EndReasonOperatorRevoke, nil, nowBootMs, nowWallMs); err != nil {
					return err
				}
			case !finishNow:
				// Record the pending operator decision durably; the lease stays draining under its
				// original reason and deadline until the writer observes the slice empty or absent.
				if revokeObs.identityReplaced || (revokeObs.cgID.valid && next.leaseCgroupID[leaseRow.ID].replacedBy(revokeObs.cgID)) {
					next.leaseCountersLost[leaseRow.ID] = true
					if err := persistLeaseCountersLostTx(req.ctx, tx, leaseRow.ID); err != nil {
						return err
					}
					if revokeObs.cgID.valid {
						next.leaseCgroupID[leaseRow.ID] = revokeObs.cgID
						if err := persistLeaseCgroupIDTx(req.ctx, tx, leaseRow.ID, revokeObs.cgID); err != nil {
							return err
						}
					}
					// A replaced slice's watch may be stale or gone (lost its own notification, like any
					// other unseen replacement); only the unconditional periodic reinspect re-arms it (the
					// live reconcile skips a lease it already considers verified).
					needReconcile = true
				}
				if _, err := tx.ExecContext(req.ctx, `
					UPDATE leases SET revoke_pending = 1
					WHERE id = ? AND state = 'draining' AND revoke_pending = 0`, leaseRow.ID); err != nil {
					return err
				}
			default:
				if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, leaseRow, contractv1.LeaseStateRevoked, enum.EndReasonOperatorRevoke, nil, revokeObs, true, nowBootMs, nowWallMs); err != nil {
					return err
				}
				stopAfterCommit = revokeObs.pop == popEmpty
			}
		default:
			return errors.New("unexpected lease state")
		}
		if next.hasQueuedLeases || next.lastPassNextMs > 0 {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		updated, err := store.NewQueries(tx).GetLeaseByID(req.ctx, leaseRow.ID)
		if err != nil {
			return err
		}
		view, err = d.buildLeaseViewTx(
			req.ctx, tx, updated, "", mem, next.hasGPU, nowBootMs, nowWall,
			nil, next.leaseGrantedBoot, next.leasePublished, &next.gpuLockDelayUntilBoot, next.cgroupInput(),
		)
		if err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to revoke lease"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneTerminalInMem(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	if stopAfterCommit {
		d.enqueueStopSlice(cleanupReq{sliceName: sliceName})
	}
	if needReconcile {
		d.markLeaseUnverifiedInMem(leaseRow.ID)
		d.triggerPeriodicReinspect()
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: view}
}

// pruneLeaseWriterState removes all per-lease tracking entries from ws at terminal commit.
func pruneLeaseWriterState(ws *writerState, leaseID string) {
	delete(ws.leaseGrantedBoot, leaseID)
	delete(ws.leasePublished, leaseID)
	delete(ws.queuedAlerts, leaseID)
	delete(ws.grantedAlerts, leaseID)
	delete(ws.drainingAlerts, leaseID)
	delete(ws.recentMemGrantDeadlines, leaseID)
	delete(ws.leaseRetryAt, leaseID)
	delete(ws.leaseMemBaseline, leaseID)
	delete(ws.leaseCgroupID, leaseID)
	delete(ws.leaseCountersLost, leaseID)
	delete(ws.strayOrigins, leaseID)
	delete(ws.strayTriggered, leaseID)
	delete(ws.strayStopAlerted, leaseID)
	delete(ws.straysKilled, leaseID)
}

func (d *Daemon) endQueuedLeaseTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	l store.Lease,
	toState contractv1.LeaseState,
	endReason enum.EndReason,
	outcome *contractv1.Outcome,
	nowBootMs, nowWallMs int64,
) error {
	q := store.NewQueries(tx)
	waits, err := loadLeaseWaits(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	pq := policy.Queued{
		ID:        l.ID,
		Seq:       l.Seq,
		Need:      needFromLease(l),
		Folded:    waits,
		MarkMs:    l.WaitMarkBootMs.Int64,
		Published: ws.leasePublished[l.ID],
	}
	fold, err := safeExitFold(pq, nowBootMs)
	if err != nil {
		return err
	}
	if fold.Ms > 0 {
		if err := q.AddLeaseWait(ctx, store.AddLeaseWaitParams{
			LeaseID: l.ID,
			Reason:  string(fold.Reason),
			WaitMs:  fold.Ms,
		}); err != nil {
			return err
		}
		waits[fold.Reason] += fold.Ms
	}
	var outcomeNull sql.NullString
	if outcome != nil {
		outcomeNull = sql.NullString{String: string(*outcome), Valid: true}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE leases SET state = ?, end_reason = ?, outcome = ?, ended_at_ms = ?,
		       wait_mark_boot_ms = NULL, published_reasons_json = NULL, retry_at_boot_ms = NULL, rev = rev + 1
		WHERE id = ? AND state = 'queued'`,
		string(toState), string(endReason), outcomeNull, nowWallMs, l.ID); err != nil {
		return err
	}
	pruneLeaseWriterState(ws, l.ID)

	waited := int(sumWaitMap(waits))
	wm := buildWaitMsByReason(waits)
	kind := contractv1.KindLeaseCancelled
	if toState == contractv1.LeaseStateRevoked {
		kind = contractv1.KindLeaseRevoked
	}
	return insertEventTx(ctx, tx, idSrc, ws, nowWallMs, kind, &l.ID, &l.SessionID, contractv1.TransitionPayload{
		Seq:            contractv1.LeaseSeq(l.Seq),
		FromState:      string(contractv1.LeaseStateQueued),
		ToState:        toState,
		Class:          enum.Class(l.Class),
		Tenant:         contractv1.Tenant(l.Tenant),
		EndReason:      string(endReason),
		Outcome:        outcome,
		WaitedMs:       &waited,
		WaitMsByReason: &wm,
	})
}

func (d *Daemon) endGrantedLeaseTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	l store.Lease,
	toState contractv1.LeaseState,
	endReason enum.EndReason,
	outcome *contractv1.Outcome,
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
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE leases SET state = ?, end_reason = ?, outcome = ?, ended_at_ms = ?, revoke_pending = 0, rev = rev + 1
		WHERE id = ? AND state IN ('granted', 'draining')`,
		string(toState), string(endReason), outcomeNull, nowWallMs, l.ID); err != nil {
		return err
	}
	if err := q.InsertUsageReceipt(ctx, store.InsertUsageReceiptParams{
		LeaseID:       l.ID,
		Measured:      0,
		HeldMs:        wallMs,
		FinalizedAtMs: nowWallMs,
	}); err != nil {
		return err
	}
	pruneLeaseWriterState(ws, l.ID)

	waits, err := loadLeaseWaits(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	waited := int(sumWaitMap(waits))
	wm := buildWaitMsByReason(waits)
	usage := &contractv1.UsageSummary{
		Measured: false,
		WallMs:   int(wallMs),
	}
	kind := contractv1.KindLeaseReleased
	switch toState {
	case contractv1.LeaseStateExpired:
		kind = contractv1.KindLeaseExpired
	case contractv1.LeaseStateRevoked:
		kind = contractv1.KindLeaseRevoked
	default:
	}
	return insertEventTx(ctx, tx, idSrc, ws, nowWallMs, kind, &l.ID, &l.SessionID, contractv1.TransitionPayload{
		Seq:            contractv1.LeaseSeq(l.Seq),
		FromState:      l.State,
		ToState:        toState,
		Class:          enum.Class(l.Class),
		Tenant:         contractv1.Tenant(l.Tenant),
		EndReason:      string(endReason),
		Outcome:        outcome,
		WaitedMs:       &waited,
		WaitMsByReason: &wm,
		Usage:          usage,
	})
}
