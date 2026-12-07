//go:build linux

package daemon

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

func (d *Daemon) handleOpenSession(req writerReq) writerResp {
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	in := req.sessionOpen
	watched := false
	defer func() {
		if req.peer.release != nil && !watched {
			req.peer.release()
		}
	}()
	if in.TTLS == 0 {
		in.TTLS = enum.DefaultTTLSeconds
	}
	if in.BindPeer && req.peer.exited == nil {
		return writerResp{apiErr: &apiError{status: http.StatusBadRequest, code: contractv1.ErrorCodeInvalidRequest, message: "missing verified session peer"}}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	sid := idSrc.Next(nowWallMs)
	secret, secretHash, err := newSecret()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate secret"}}
	}

	var bindPeer int64
	if in.BindPeer {
		bindPeer = 1
	}
	expWallMs := nowWallMs + int64(in.TTLS)*1000
	next := d.ws.clone()
	epoch := next.epoch
	var view contractv1.SessionView
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		if err := q.InsertSession(req.ctx, store.InsertSessionParams{
			ID:                sid,
			SecretSha256:      secretHash,
			Tenant:            string(in.Tenant),
			Holder:            string(in.Holder),
			TtlS:              int64(in.TTLS),
			BindPeer:          bindPeer,
			PeerPid:           sql.NullInt64{Int64: int64(req.peerPID), Valid: in.BindPeer},
			PeerStartTicks:    sql.NullInt64{Int64: req.peerStartTicks, Valid: in.BindPeer},
			OpenedEpoch:       epoch,
			OpenedAtMs:        nowWallMs,
			LastHeartbeatAtMs: nowWallMs,
			ExpiresAtMs:       expWallMs,
		}); err != nil {
			return err
		}
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindSessionOpened, nil, &sid, contractv1.SessionPayload{
			Tenant:   in.Tenant,
			Holder:   in.Holder,
			TTLS:     in.TTLS,
			BindPeer: in.BindPeer,
		}); err != nil {
			return err
		}
		row, err := q.GetSession(req.ctx, sid)
		if err != nil {
			return err
		}
		view = d.buildSessionView(row, &secret)
		next.sessionDeadlines[sid] = nowBootMs + int64(in.TTLS)*1000
		next.sessionHolders[sid] = string(in.Holder)
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to open session"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	if in.BindPeer {
		watched = true
		d.watchPeer(sid, req.peer)
	}
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusCreated, body: view}
}

func (d *Daemon) handleHeartbeat(req writerReq) writerResp {
	sessRow, apiErr := d.authSessionByID(req.ctx, req.sessionID, req.secret)
	if apiErr != nil {
		return writerResp{apiErr: apiErr}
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

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	// Elapsed deadlines are final — persist pending_end_reason before
	// returning 410 ttl_elapsed so a crash or restart cannot revive the session through startup renewal.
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
	expWallMs := nowWallMs + sessRow.TtlS*1000

	next := d.ws.clone()
	var resp contractv1.HeartbeatResponse
	var committedSnap *readSnapshot

	err := d.storeWrite(req.ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(req.ctx, `
			UPDATE sessions SET last_heartbeat_at_ms = ?, expires_at_ms = ?
			WHERE id = ? AND state = 'active'`, nowWallMs, expWallMs, sessRow.ID); err != nil {
			return err
		}
		leases, err := listSessionActiveLeasesTx(req.ctx, tx, sessRow.ID)
		if err != nil {
			return err
		}
		briefs := make([]contractv1.LeaseBrief, 0, len(leases))
		for _, l := range leases {
			briefs = append(briefs, contractv1.LeaseBrief{
				LeaseID: contractv1.UUID(l.ID),
				Seq:     contractv1.LeaseSeq(l.Seq),
				State:   contractv1.LeaseState(l.State),
				Rev:     int(l.Rev),
			})
		}
		resp = contractv1.HeartbeatResponse{
			SessionID: contractv1.UUID(sessRow.ID),
			State:     string(contractv1.SessionStateActive),
			TTLS:      int(sessRow.TtlS),
			ExpiresAt: tsFromMs(expWallMs),
			Leases:    briefs,
		}
		next.sessionDeadlines[sessRow.ID] = nowBootMs + sessRow.TtlS*1000
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to heartbeat"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK, body: resp}
}

func (d *Daemon) handleCloseSession(req writerReq) writerResp {
	// Recovery gate: no terminal transition before phase B commits.
	if d.cfg.Mode == contractv1.ModeCgroup && d.ws.recovering {
		return writerResp{apiErr: &apiError{
			status:      http.StatusServiceUnavailable,
			code:        contractv1.ErrorCodeDaemonRecovering,
			message:     "daemon reclaim phase B in progress",
			retryAfterS: 1,
		}}
	}
	sessRow, apiErr := d.authSessionByID(req.ctx, req.sessionID, req.secret)
	if apiErr != nil {
		return writerResp{apiErr: apiErr}
	}
	switch contractv1.SessionState(sessRow.State) {
	case contractv1.SessionStateClosed:
		// Idempotent replay: commits nothing.
		return writerResp{status: http.StatusOK, body: d.buildSessionView(sessRow, nil)}
	case contractv1.SessionStateExpired:
		return writerResp{apiErr: sessionEndedErr(sessRow)}
	case contractv1.SessionStateActive:
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()

	next := d.ws.clone()
	var view contractv1.SessionView
	var toStop []cleanupReq
	var deferredCloseLeases []store.Lease
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(req.ctx, `
			UPDATE sessions SET state = 'closed', end_reason = 'client_close', pending_end_reason = NULL, ended_at_ms = ?
			WHERE id = ? AND state = 'active'`, nowWallMs, sessRow.ID); err != nil {
			return err
		}
		er := contractv1.SessionEndReasonClientClose
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindSessionClosed, nil, &sessRow.ID, contractv1.SessionPayload{
			Tenant:    contractv1.Tenant(sessRow.Tenant),
			Holder:    contractv1.Label(sessRow.Holder),
			TTLS:      int(sessRow.TtlS),
			BindPeer:  sessRow.BindPeer != 0,
			EndReason: &er,
		}); err != nil {
			return err
		}
		delete(next.sessionDeadlines, sessRow.ID)
		delete(next.sessionPendingEnd, sessRow.ID)

		sessLeases, err := listSessionActiveLeasesTx(req.ctx, tx, sessRow.ID)
		if err != nil {
			return err
		}
		oc := req.sessionClose.Outcome
		freed := false
		sampledGrantedInTx := false
		for _, l := range sessLeases {
			switch contractv1.LeaseState(l.State) {
			case contractv1.LeaseStateQueued:
				if err := d.endQueuedLeaseTx(req.ctx, tx, idSrc, &next, l, contractv1.LeaseStateCancelled, enum.EndReasonSessionClosed, &oc, nowBootMs, nowWallMs); err != nil {
					return err
				}
				freed = true
			case contractv1.LeaseStateGranted:
				if d.cfg.Mode == contractv1.ModeCgroup {
					if sampledGrantedInTx {
						// The outcome commits with session_closed, so the later end has it even after a crash.
						if _, err := tx.ExecContext(req.ctx, `
							UPDATE leases SET outcome = ? WHERE id = ? AND state = 'granted'`, string(oc), l.ID); err != nil {
							return err
						}
						deferredCloseLeases = append(deferredCloseLeases, l)
						continue
					}
					sampledGrantedInTx = true
					stopReq, leaseFreed, gerr := d.endOrDrainCgroupLeaseTx(req.ctx, tx, idSrc, &next, l, contractv1.LeaseStateReleased, enum.EndReasonSessionClosed, &oc, nowBootMs, nowWallMs)
					if gerr != nil {
						return gerr
					}
					if stopReq != nil {
						toStop = append(toStop, *stopReq)
					}
					if leaseFreed {
						freed = true
					}
				} else {
					if err := d.endGrantedLeaseTx(req.ctx, tx, idSrc, &next, l, contractv1.LeaseStateReleased, enum.EndReasonSessionClosed, &oc, nowBootMs, nowWallMs); err != nil {
						return err
					}
					freed = true
				}
			default:
			}
		}
		if freed && (next.hasQueuedLeases || next.lastPassNextMs > 0) {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		updated := sessRow
		updated.State = string(contractv1.SessionStateClosed)
		updated.EndReason = sql.NullString{String: string(contractv1.SessionEndReasonClientClose), Valid: true}
		updated.PendingEndReason = sql.NullString{}
		updated.EndedAtMs = sql.NullInt64{Int64: nowWallMs, Valid: true}
		view = d.buildSessionView(updated, nil)
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to close session"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneTerminalInMem(committedSnap)
	d.setDBWritable(true)
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	for _, dl := range deferredCloseLeases {
		if derr := d.finishDeferredSessionLease(idSrc, dl, contractv1.LeaseStateReleased, enum.EndReasonSessionClosed, nowBootMs, nowWall); derr != nil {
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to close session lease"}}
		}
	}
	d.broadcast()
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: view}
}

func (d *Daemon) authSessionByID(ctx context.Context, sid, secret string) (store.Session, *apiError) {
	var row store.Session
	var found bool
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		s, err := store.NewQueries(tx).GetSession(ctx, sid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		row = s
		found = true
		return nil
	})
	if err != nil {
		return store.Session{}, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to read session"}
	}
	if !found {
		return store.Session{}, &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeUnknownSession, message: "unknown session"}
	}
	if secret == "" || subtle.ConstantTimeCompare(row.SecretSha256, hashSecret(secret)) != 1 {
		return store.Session{}, &apiError{status: http.StatusUnauthorized, code: contractv1.ErrorCodeUnauthorized, message: "invalid session secret"}
	}
	return row, nil
}

func (d *Daemon) authSessionBySecret(ctx context.Context, secret string) (store.Session, *apiError) {
	if secret == "" {
		return store.Session{}, &apiError{status: http.StatusUnauthorized, code: contractv1.ErrorCodeUnauthorized, message: "missing bearer token"}
	}
	h := hashSecret(secret)
	var row store.Session
	var found bool
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		var err error
		row, found, err = findSessionBySecret(ctx, tx, h)
		return err
	})
	if err != nil {
		return store.Session{}, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to authenticate session"}
	}
	if !found {
		return store.Session{}, &apiError{status: http.StatusUnauthorized, code: contractv1.ErrorCodeUnauthorized, message: "invalid session secret"}
	}
	return row, nil
}

func sessionEndedErr(s store.Session) *apiError {
	return &apiError{
		status:           http.StatusGone,
		code:             contractv1.ErrorCodeSessionEnded,
		message:          "session ended: " + s.EndReason.String,
		sessionEndReason: contractv1.SessionEndReason(s.EndReason.String),
	}
}

func listActiveSessionsTx(ctx context.Context, tx store.Tx) ([]store.Session, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, secret_sha256, tenant, holder, ttl_s, bind_peer, peer_pid, peer_start_ticks,
		       state, end_reason, pending_end_reason, opened_epoch, opened_at_ms, last_heartbeat_at_ms, expires_at_ms, ended_at_ms
		FROM sessions WHERE state = 'active' ORDER BY opened_at_ms ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []store.Session
	for rows.Next() {
		var s store.Session
		if err := rows.Scan(
			&s.ID, &s.SecretSha256, &s.Tenant, &s.Holder, &s.TtlS, &s.BindPeer,
			&s.PeerPid, &s.PeerStartTicks, &s.State, &s.EndReason, &s.PendingEndReason,
			&s.OpenedEpoch, &s.OpenedAtMs, &s.LastHeartbeatAtMs, &s.ExpiresAtMs, &s.EndedAtMs,
		); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func listSessionActiveLeasesTx(ctx context.Context, tx store.Tx, sid string) ([]store.Lease, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT seq, id, session_id, tenant, request_id, request_sha256, holder_label, class,
		       cpu_tokens, mem_mib, gpu, max_hold_s, wait_timeout_s, state, end_reason, outcome,
		       enqueued_at_ms, granted_at_ms, granted_boot_ms, confirmed_at_ms, ended_at_ms, rev,
		       wait_mark_boot_ms, published_reasons_json, final_wait_json,
		       verified_epoch, mode, cpu_weight, mem_high_mib, mem_max_mib,
		       counters_lost, enforcement_failed, cgroup_dev, cgroup_ino, mem_high_baseline, mem_max_baseline, retry_at_boot_ms,
		       zombie_alerted_at_ms, hold_overdue_alerted_at_ms, wait_long_alerted_at_ms, mem_throttle_alerted_at_ms
		FROM leases
		WHERE session_id = ? AND state IN ('queued', 'granted', 'draining')
		ORDER BY seq ASC`, sid)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []store.Lease
	for rows.Next() {
		var l store.Lease
		if err := rows.Scan(
			&l.Seq, &l.ID, &l.SessionID, &l.Tenant, &l.RequestID, &l.RequestSha256,
			&l.HolderLabel, &l.Class, &l.CpuTokens, &l.MemMib, &l.Gpu, &l.MaxHoldS,
			&l.WaitTimeoutS, &l.State, &l.EndReason, &l.Outcome, &l.EnqueuedAtMs,
			&l.GrantedAtMs, &l.GrantedBootMs, &l.ConfirmedAtMs, &l.EndedAtMs, &l.Rev,
			&l.WaitMarkBootMs, &l.PublishedReasonsJson, &l.FinalWaitJson,
			&l.VerifiedEpoch, &l.Mode, &l.CpuWeight, &l.MemHighMib, &l.MemMaxMib,
			&l.CountersLost, &l.EnforcementFailed, &l.CgroupDev, &l.CgroupIno, &l.MemHighBaseline, &l.MemMaxBaseline, &l.RetryAtBootMs,
			&l.ZombieAlertedAtMs, &l.HoldOverdueAlertedAtMs, &l.WaitLongAlertedAtMs, &l.MemThrottleAlertedAtMs,
		); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
