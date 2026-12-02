//go:build linux

package daemon

import (
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

func (d *Daemon) handleSubmitLease(req writerReq) writerResp {
	if req.secret == "" {
		return writerResp{apiErr: &apiError{status: http.StatusUnauthorized, code: contractv1.ErrorCodeUnauthorized, message: "missing bearer token"}}
	}
	canonicalBytes, err := json.Marshal(req.leaseRequest)
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "canonicalize request failed"}}
	}
	reqHash := sha256.Sum256(canonicalBytes)

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()
	secretHash := hashSecret(req.secret)

	// Authenticate session and check replay in a single read-only transaction (step-3 pinned rule 2).
	var sessRow store.Session
	var sessFound bool
	var existing *store.Lease
	var existingView contractv1.LeaseView
	err = d.opts.Store.Read(req.ctx, func(tx store.Tx) error {
		var rerr error
		sessRow, sessFound, rerr = findSessionBySecret(req.ctx, tx, secretHash)
		if rerr != nil || !sessFound {
			return rerr
		}
		if contractv1.SessionState(sessRow.State) != contractv1.SessionStateActive || sessRow.PendingEndReason.Valid || d.isSessionDeadlineElapsed(sessRow.ID, nowBootMs) {
			return nil
		}
		row, rerr := store.NewQueries(tx).GetLeaseBySessionRequest(req.ctx, store.GetLeaseBySessionRequestParams{
			SessionID: sessRow.ID,
			RequestID: string(req.leaseRequest.RequestID),
		})
		if errors.Is(rerr, sql.ErrNoRows) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
		existing = &row
		if subtle.ConstantTimeCompare(row.RequestSha256, reqHash[:]) == 1 && contractv1.LeaseState(row.State) != contractv1.LeaseStateRejected {
			existingView, rerr = d.buildLeaseViewTx(
				req.ctx, tx, row, sessRow.Holder, mem, d.ws.hasGPU, nowBootMs, nowWall,
				nil, d.ws.leaseGrantedBoot, d.ws.leasePublished, &d.ws.gpuLockDelayUntilBoot, d.ws.cgroupInput(),
			)
			return rerr
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errProjectionUnavailable) {
			return writerResp{apiErr: &apiError{status: http.StatusServiceUnavailable, code: contractv1.ErrorCodeInternal, message: "daemon failing: unable to compute lease view"}}
		}
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to check replay"}}
	}
	if !sessFound {
		return writerResp{apiErr: &apiError{status: http.StatusUnauthorized, code: contractv1.ErrorCodeUnauthorized, message: "invalid session secret"}}
	}
	if contractv1.SessionState(sessRow.State) != contractv1.SessionStateActive {
		return writerResp{apiErr: sessionEndedErr(sessRow)}
	}
	if sessRow.PendingEndReason.Valid {
		er := contractv1.SessionEndReason(sessRow.PendingEndReason.String)
		return writerResp{apiErr: &apiError{
			status:           http.StatusGone,
			code:             contractv1.ErrorCodeSessionEnded,
			message:          "session ended: " + string(er),
			sessionEndReason: er,
		}}
	}
	if d.isSessionDeadlineElapsed(sessRow.ID, nowBootMs) {
		if perr := d.persistPendingSessionExpiry(req.ctx, sessRow.ID, contractv1.SessionEndReasonTTLElapsed); perr != nil {
			return writerResp{apiErr: perr}
		}
		return writerResp{apiErr: &apiError{
			status:           http.StatusGone,
			code:             contractv1.ErrorCodeSessionEnded,
			message:          "session ended: ttl_elapsed",
			sessionEndReason: contractv1.SessionEndReasonTTLElapsed,
		}}
	}
	if existing != nil {
		if subtle.ConstantTimeCompare(existing.RequestSha256, reqHash[:]) != 1 {
			return writerResp{apiErr: &apiError{
				status:  http.StatusConflict,
				code:    contractv1.ErrorCodeIdempotencyConflict,
				message: "request_id already used with a different request body",
			}}
		}
		if contractv1.LeaseState(existing.State) == contractv1.LeaseStateRejected {
			return writerResp{apiErr: &apiError{
				status:     http.StatusUnprocessableEntity,
				code:       contractv1.ErrorCodeLeaseRejected,
				message:    "lease request rejected",
				leaseID:    existing.ID,
				leaseState: contractv1.LeaseStateRejected,
				endReason:  enum.EndReason(existing.EndReason.String),
			}}
		}
		return writerResp{status: http.StatusOK, body: existingView}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	leaseID := idSrc.Next(nowWallMs)
	next := d.ws.clone()
	var createdView contractv1.LeaseView
	var rejectedReason *enum.EndReason
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		admitSnap := policy.Snapshot{
			CPUCapacity:  next.cpuCapacity,
			MemBudgetMiB: mem.totalMiB - d.cfg.MemReserveMiB,
			HasGPU:       next.hasGPU,
		}

		need := policy.Need{
			Class:  req.leaseRequest.Class,
			Tenant: sessRow.Tenant,
			CPU:    req.leaseRequest.CPUTokens,
			MemMiB: int64(req.leaseRequest.MemMiB),
			GPU:    req.leaseRequest.GPU == contractv1.GPUExclusive,
		}

		var holderLabel sql.NullString
		if req.leaseRequest.HolderLabel != nil {
			holderLabel = sql.NullString{String: string(*req.leaseRequest.HolderLabel), Valid: true}
		}
		var maxHoldS, waitTimeoutS sql.NullInt64
		if req.leaseRequest.MaxHoldS != nil {
			maxHoldS = sql.NullInt64{Int64: int64(*req.leaseRequest.MaxHoldS), Valid: true}
		}
		if req.leaseRequest.WaitTimeoutS != nil {
			waitTimeoutS = sql.NullInt64{Int64: int64(*req.leaseRequest.WaitTimeoutS), Valid: true}
		}

		rejectedReason = policy.Admit(admitSnap, need)
		if rejectedReason != nil {
			seq, err := q.InsertLease(req.ctx, store.InsertLeaseParams{
				ID:             leaseID,
				SessionID:      sessRow.ID,
				Tenant:         sessRow.Tenant,
				RequestID:      string(req.leaseRequest.RequestID),
				RequestSha256:  reqHash[:],
				HolderLabel:    holderLabel,
				Class:          string(req.leaseRequest.Class),
				CpuTokens:      int64(req.leaseRequest.CPUTokens),
				MemMib:         int64(req.leaseRequest.MemMiB),
				Gpu:            string(req.leaseRequest.GPU),
				MaxHoldS:       maxHoldS,
				WaitTimeoutS:   waitTimeoutS,
				State:          string(contractv1.LeaseStateRejected),
				EndReason:      sql.NullString{String: string(*rejectedReason), Valid: true},
				EnqueuedAtMs:   nowWallMs,
				EndedAtMs:      sql.NullInt64{Int64: nowWallMs, Valid: true},
				WaitMarkBootMs: sql.NullInt64{},
			})
			if err != nil {
				return err
			}
			zero := 0
			wm := contractv1.WaitMsByReason{}
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindLeaseRejected, &leaseID, &sessRow.ID, contractv1.TransitionPayload{
				Seq:            contractv1.LeaseSeq(seq),
				FromState:      nil,
				ToState:        contractv1.LeaseStateRejected,
				Class:          req.leaseRequest.Class,
				Tenant:         contractv1.Tenant(sessRow.Tenant),
				EndReason:      string(*rejectedReason),
				WaitedMs:       &zero,
				WaitMsByReason: &wm,
			}); err != nil {
				return err
			}
			committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
			return err
		}

		seq, err := q.InsertLease(req.ctx, store.InsertLeaseParams{
			ID:             leaseID,
			SessionID:      sessRow.ID,
			Tenant:         sessRow.Tenant,
			RequestID:      string(req.leaseRequest.RequestID),
			RequestSha256:  reqHash[:],
			HolderLabel:    holderLabel,
			Class:          string(req.leaseRequest.Class),
			CpuTokens:      int64(req.leaseRequest.CPUTokens),
			MemMib:         int64(req.leaseRequest.MemMiB),
			Gpu:            string(req.leaseRequest.GPU),
			MaxHoldS:       maxHoldS,
			WaitTimeoutS:   waitTimeoutS,
			State:          string(contractv1.LeaseStateQueued),
			EndReason:      sql.NullString{},
			EnqueuedAtMs:   nowWallMs,
			EndedAtMs:      sql.NullInt64{},
			WaitMarkBootMs: sql.NullInt64{Int64: nowBootMs, Valid: true},
		})
		if err != nil {
			return err
		}
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindLeaseQueued, &leaseID, &sessRow.ID, contractv1.TransitionPayload{
			Seq:       contractv1.LeaseSeq(seq),
			FromState: nil,
			ToState:   contractv1.LeaseStateQueued,
			Class:     req.leaseRequest.Class,
			Tenant:    contractv1.Tenant(sessRow.Tenant),
			EndReason: nil,
		}); err != nil {
			return err
		}

		passActive, passWaits, passUnmodified, err := d.runPassTxWithData(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall, "")
		if err != nil {
			return err
		}

		willPrepareThis := d.cfg.Mode == contractv1.ModeCgroup && next.preparing != nil &&
			next.preparing.leaseID == leaseID && next.preparing.opID != d.ws.prepLaunchedOpID
		if !willPrepareThis {
			row, err := q.GetLeaseByID(req.ctx, leaseID)
			if err != nil {
				return err
			}
			createdView, err = d.buildLeaseViewTx(
				req.ctx, tx, row, sessRow.Holder, mem, next.hasGPU, nowBootMs, nowWall,
				nil, next.leaseGrantedBoot, next.leasePublished, &next.gpuLockDelayUntilBoot, next.cgroupInput(),
			)
			if err != nil {
				return err
			}
		}
		if passUnmodified {
			committedSnap, err = d.captureSnapshotFromDataTx(req.ctx, tx, &next, passActive, passWaits, nowBootMs)
		} else {
			committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		}
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to submit lease"}}
	}

	var waitCh chan writerResp
	if d.cfg.Mode == contractv1.ModeCgroup && next.preparing != nil &&
		next.preparing.leaseID == leaseID && next.preparing.opID != d.ws.prepLaunchedOpID {
		waitCh = make(chan writerResp, 1)
		next.prepWaitCh = waitCh
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.launchPrepIfPending()

	if rejectedReason != nil {
		return writerResp{apiErr: &apiError{
			status:     http.StatusUnprocessableEntity,
			code:       contractv1.ErrorCodeLeaseRejected,
			message:    "lease request rejected",
			leaseID:    leaseID,
			leaseState: contractv1.LeaseStateRejected,
			endReason:  *rejectedReason,
		}}
	}
	if waitCh != nil {
		return writerResp{waitCh: waitCh}
	}
	return writerResp{status: http.StatusCreated, body: createdView}
}

func tombstoneErr(l store.Lease) *apiError {
	st := contractv1.LeaseState(l.State)
	code := contractv1.ErrorCodeLeaseCancelled
	status := http.StatusGone
	switch st {
	case contractv1.LeaseStateReleased:
		code = contractv1.ErrorCodeLeaseReleased
	case contractv1.LeaseStateExpired:
		code = contractv1.ErrorCodeLeaseExpired
	case contractv1.LeaseStateCancelled:
		code = contractv1.ErrorCodeLeaseCancelled
	case contractv1.LeaseStateTimedOut:
		code = contractv1.ErrorCodeLeaseTimedOut
	case contractv1.LeaseStateRevoked:
		code = contractv1.ErrorCodeLeaseRevoked
	case contractv1.LeaseStateRejected:
		code = contractv1.ErrorCodeLeaseRejected
		status = http.StatusUnprocessableEntity
	default:
	}
	return &apiError{
		status:     status,
		code:       code,
		message:    "lease ended: " + l.State,
		leaseID:    l.ID,
		leaseState: st,
		endReason:  enum.EndReason(l.EndReason.String),
	}
}

func needFromLease(l store.Lease) policy.Need {
	return policy.Need{
		Class:  enum.Class(l.Class),
		Tenant: l.Tenant,
		CPU:    int(l.CpuTokens),
		MemMiB: l.MemMib,
		GPU:    l.Gpu == string(contractv1.GPUExclusive),
	}
}
