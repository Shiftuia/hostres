//go:build linux

package daemon

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

func (d *Daemon) runDueWorkIfNeeded(ctx context.Context) error {
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	if !d.hasDueWork(nowBootMs) {
		return nil
	}

	// 10-minute live reconcile trigger (cgroup mode, no DB write needed here).
	if d.cfg.Mode == contractv1.ModeCgroup && !d.ws.recovering && nowBootMs-d.ws.lastReconcileBootMs >= liveReconcileIntervalMs {
		d.ws.lastReconcileBootMs = nowBootMs
		d.startEnforcementRetryRound()
		d.publishSnapshotNoTx()
		d.triggerReconcile()
		if !d.hasDueWork(nowBootMs) {
			return nil
		}
	}

	// S-16 stray-stop grace: the first lease whose grace just elapsed gets one early reinspect trigger
	// (so the stop happens at the grace, not one 10 s pass later); strayTriggered then self-clears this
	// due reason. No DB write needed here: the cgroup worker reads cgroupfs/procfs and commits the event.
	if d.cfg.Mode == contractv1.ModeCgroup {
		strayGraceMs := int64(d.cfg.StrayGraceS) * 1000
		strayDue := false
		for lid, origin := range d.ws.strayOrigins {
			if !d.ws.strayTriggered[lid] && nowBootMs >= origin+strayGraceMs {
				d.ws.strayTriggered[lid] = true
				strayDue = true
			}
		}
		if strayDue {
			d.triggerPeriodicReinspect()
			if !d.hasDueWork(nowBootMs) {
				return nil
			}
		}
	}

	periodicDue := d.cfg.Mode == contractv1.ModeCgroup && !d.ws.recovering && d.ws.hasChargedLeases &&
		nowBootMs-d.ws.lastPeriodicReinspectBootMs >= periodicReinspectIntervalMs

	// Check if ONLY periodic reinspect was due (no DB write needed here).
	if !d.hasNonPeriodicDueWork(nowBootMs) {
		if periodicDue {
			d.ws.lastPeriodicReinspectBootMs = nowBootMs
			d.publishSnapshotNoTx()
			d.triggerPeriodicReinspect()
		}
		return nil
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return err
	}

	mem := d.readMemInWriter()
	pendingInvals := d.pendingDBInvalidations()
	next := d.ws.clone()
	epoch := next.epoch
	var toStop []cleanupReq
	var deferredExpLeases []store.Lease
	var committedSnap *readSnapshot

	err = d.storeWrite(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)

		// 0. Retry any pending verified_epoch invalidations from earlier failed writes.
		for _, lid := range pendingInvals {
			if _, err := tx.ExecContext(ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, lid); err != nil {
				return err
			}
		}

		needPass := false
		lockDelayChanged := false
		sampledGrantedInTx := false

		// 2. Expired sessions (deterministic order; deferred until phase B commits in cgroup mode).
		type expSess struct {
			id     string
			dl     int64
			reason contractv1.SessionEndReason
		}
		var expired []expSess
		if d.cfg.Mode != contractv1.ModeCgroup || !next.recovering {
			seen := make(map[string]bool)
			for sid, reason := range next.sessionPendingEnd {
				seen[sid] = true
				expired = append(expired, expSess{id: sid, dl: 0, reason: reason})
			}
			for sid, dl := range next.sessionDeadlines {
				if dl <= nowBootMs && !seen[sid] {
					expired = append(expired, expSess{id: sid, dl: dl, reason: contractv1.SessionEndReasonTTLElapsed})
				}
			}
		}
		slices.SortFunc(expired, func(a, b expSess) int {
			if c := cmp.Compare(a.dl, b.dl); c != 0 {
				return c
			}
			return cmp.Compare(a.id, b.id)
		})

		for _, es := range expired {
			sessRow, err := q.GetSession(ctx, es.id)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					delete(next.sessionDeadlines, es.id)
					delete(next.sessionPendingEnd, es.id)
					continue
				}
				return err
			}
			if contractv1.SessionState(sessRow.State) != contractv1.SessionStateActive {
				delete(next.sessionDeadlines, es.id)
				delete(next.sessionPendingEnd, es.id)
				continue
			}
			er := es.reason
			if sessRow.PendingEndReason.Valid {
				er = contractv1.SessionEndReason(sessRow.PendingEndReason.String)
			}
			if er == "" {
				er = contractv1.SessionEndReasonTTLElapsed
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET state = 'expired', end_reason = ?, pending_end_reason = NULL, ended_at_ms = ?
				WHERE id = ? AND state = 'active'`, string(er), nowWallMs, es.id); err != nil {
				return err
			}
			if err := insertEventTx(ctx, tx, idSrc, &next, nowWallMs, contractv1.KindSessionExpired, nil, &es.id, contractv1.SessionPayload{
				Tenant:    contractv1.Tenant(sessRow.Tenant),
				Holder:    contractv1.Label(sessRow.Holder),
				TTLS:      int(sessRow.TtlS),
				BindPeer:  sessRow.BindPeer != 0,
				EndReason: &er,
			}); err != nil {
				return err
			}
			delete(next.sessionDeadlines, es.id)
			delete(next.sessionPendingEnd, es.id)

			// End active leases of this session (at most one cgroup slice read per commit).
			sessLeases, err := listSessionActiveLeasesTx(ctx, tx, es.id)
			if err != nil {
				return err
			}
			for _, l := range sessLeases {
				switch contractv1.LeaseState(l.State) {
				case contractv1.LeaseStateQueued:
					if err := d.endQueuedLeaseTx(ctx, tx, idSrc, &next, l, contractv1.LeaseStateCancelled, enum.EndReasonSessionExpired, nil, nowBootMs, nowWallMs); err != nil {
						return err
					}
					needPass = true
				case contractv1.LeaseStateGranted:
					if d.cfg.Mode == contractv1.ModeCgroup {
						if sampledGrantedInTx {
							deferredExpLeases = append(deferredExpLeases, l)
							continue
						}
						sampledGrantedInTx = true
						stopReq, freed, gerr := d.endOrDrainCgroupLeaseTx(ctx, tx, idSrc, &next, l, contractv1.LeaseStateExpired, enum.EndReasonSessionExpired, nil, nowBootMs, nowWallMs)
						if gerr != nil {
							return gerr
						}
						if stopReq != nil {
							toStop = append(toStop, *stopReq)
						}
						if freed {
							needPass = true
						}
					} else {
						if err := d.endGrantedLeaseTx(ctx, tx, idSrc, &next, l, contractv1.LeaseStateExpired, enum.EndReasonSessionExpired, nil, nowBootMs, nowWallMs); err != nil {
							return err
						}
						if l.Gpu == string(contractv1.GPUExclusive) && d.cfg.GPULockDelayS > 0 {
							delayMs := int64(d.cfg.GPULockDelayS) * 1000
							if nowBootMs+delayMs > next.gpuLockDelayUntilBoot {
								next.gpuLockDelayUntilBoot = nowBootMs + delayMs
								lockDelayChanged = true
							}
						}
						needPass = true
					}
				default:
				}
			}
		}

		// 3. GPU lock delay expiry.
		if next.gpuLockDelayUntilBoot > 0 && nowBootMs >= next.gpuLockDelayUntilBoot {
			next.gpuLockDelayUntilBoot = 0
			lockDelayChanged = true
			needPass = true
		}

		// Persist GPU lock-delay boot deadline atomically in daemon_starts alongside boot_id.
		if lockDelayChanged {
			var delayNull sql.NullInt64
			if next.gpuLockDelayUntilBoot > 0 {
				delayNull = sql.NullInt64{Int64: next.gpuLockDelayUntilBoot, Valid: true}
			}
			if _, err := tx.ExecContext(ctx,
				"UPDATE daemon_starts SET gpu_lock_delay_until_boot_ms = ? WHERE epoch = ?",
				delayNull, epoch); err != nil {
				return err
			}
		}

		// 4. Scheduled pass (timeouts, lock delay, memory lag expiry, or prep retry backoff).
		if next.lastPassNextMs > 0 && nowBootMs >= next.lastPassNextMs {
			needPass = true
		}
		if next.hasQueuedLeases {
			for lid, dl := range next.recentMemGrantDeadlines {
				if dl > 0 && nowBootMs >= dl {
					delete(next.recentMemGrantDeadlines, lid)
					needPass = true
				}
			}
		}
		// Consume due retry marks once so they cannot spin indefinitely.
		for lid, rt := range next.leaseRetryAt {
			if rt > 0 && nowBootMs >= rt {
				delete(next.leaseRetryAt, lid)
				if _, err := tx.ExecContext(ctx, `
					UPDATE leases SET retry_at_boot_ms = NULL
					WHERE id = ? AND state = 'queued'`, lid); err != nil {
					return err
				}
				needPass = true
			}
		}
		if needPass {
			if err := d.runPassTx(ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}

		// 5. Alerts: lease_wait_long, hold_overdue, lease_zombie.
		if err := d.checkAlertsTx(ctx, tx, idSrc, &next, nowBootMs, nowWallMs); err != nil {
			return err
		}

		// 6. Retention GC.
		if nowBootMs-next.lastGCBootMs >= gcIntervalMs {
			if err := runRetentionGCTx(ctx, tx, nowWallMs-retentionMs, &next); err != nil {
				return err
			}
			next.lastGCBootMs = nowBootMs
		}

		if periodicDue {
			next.lastPeriodicReinspectBootMs = nowBootMs
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return err
	}

	for _, lid := range pendingInvals {
		d.clearInvalidationPending(lid)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneTerminalInMem(committedSnap)
	d.setDBWritable(true)
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	for _, dl := range deferredExpLeases {
		if derr := d.finishDeferredSessionLease(idSrc, dl, contractv1.LeaseStateExpired, enum.EndReasonSessionExpired, nowBootMs, nowWall); derr != nil {
			return derr
		}
	}
	d.broadcast()
	if periodicDue && d.ws.hasChargedLeases {
		d.triggerPeriodicReinspect()
	}
	d.launchPrepIfPending()
	return nil
}

func (d *Daemon) hasNonPeriodicDueWork(nowBootMs int64) bool {
	if d.hasPendingInvalidations() {
		return true
	}
	if d.cfg.Mode != contractv1.ModeCgroup || !d.ws.recovering {
		if len(d.ws.sessionPendingEnd) > 0 {
			return true
		}
		for _, dl := range d.ws.sessionDeadlines {
			if dl <= nowBootMs {
				return true
			}
		}
	}
	if d.ws.hasQueuedLeases {
		for _, dl := range d.ws.recentMemGrantDeadlines {
			if dl > 0 && nowBootMs >= dl {
				return true
			}
		}
	}
	if d.ws.gpuLockDelayUntilBoot > 0 && nowBootMs >= d.ws.gpuLockDelayUntilBoot {
		return true
	}
	if d.ws.lastPassNextMs > 0 && nowBootMs >= d.ws.lastPassNextMs {
		return true
	}
	for _, rt := range d.ws.leaseRetryAt {
		if rt > 0 && nowBootMs >= rt {
			return true
		}
	}
	waitAlertMs := int64(d.cfg.WaitAlertS) * 1000
	for _, qa := range d.ws.queuedAlerts {
		if qa.isPaused {
			continue
		}
		if qa.foldedNonPausedMs+max(int64(0), nowBootMs-qa.markMs) >= waitAlertMs {
			return true
		}
	}
	for _, ga := range d.ws.grantedAlerts {
		if max(int64(0), nowBootMs-ga.alertOriginBootMs) >= ga.maxHoldMs {
			return true
		}
	}
	drainAlertMs := int64(d.cfg.DrainAlertS) * 1000
	for _, da := range d.ws.drainingAlerts {
		if max(int64(0), nowBootMs-da.alertOriginBootMs) >= drainAlertMs {
			return true
		}
	}
	if d.cfg.Mode == contractv1.ModeCgroup {
		strayGraceMs := int64(d.cfg.StrayGraceS) * 1000
		for lid, origin := range d.ws.strayOrigins {
			if !d.ws.strayTriggered[lid] && nowBootMs >= origin+strayGraceMs {
				return true
			}
		}
	}
	return nowBootMs-d.ws.lastGCBootMs >= gcIntervalMs
}

func (d *Daemon) hasNonGPUDueWork(nowBootMs int64) bool {
	return d.hasNonPeriodicDueWork(nowBootMs)
}

func (d *Daemon) isSessionDeadlineElapsed(sid string, nowBootMs int64) bool {
	if _, ok := d.ws.sessionPendingEnd[sid]; ok {
		return true
	}
	dl, ok := d.ws.sessionDeadlines[sid]
	return ok && dl <= nowBootMs
}

// persistPendingSessionExpiry durably records sessions.pending_end_reason before returning 410
// while recovery gates committing the terminal session expiry.
func (d *Daemon) persistPendingSessionExpiry(ctx context.Context, sid string, reason contractv1.SessionEndReason) *apiError {
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	next.sessionPendingEnd[sid] = reason
	delete(next.sessionDeadlines, sid)
	var committedSnap *readSnapshot
	err := d.storeWrite(ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions SET pending_end_reason = ?
			WHERE id = ? AND state = 'active' AND pending_end_reason IS NULL`, string(reason), sid); err != nil {
			return err
		}
		var serr error
		committedSnap, serr = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return serr
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return &apiError{
			status:  http.StatusInternalServerError,
			code:    contractv1.ErrorCodeInternal,
			message: "failed to record pending session expiry",
		}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return nil
}

func runRetentionGCTx(ctx context.Context, tx store.Tx, cutoffMs int64, ws *writerState) error {
	// Phase B identifies terminal lease rows that still own capacity. Keep
	// those rows and their receipts until a later GC after confirmed cleanup.
	if ws.recovering {
		return nil
	}
	protected := make([]int64, 0, len(ws.orphanCharges)+2)
	for _, charge := range ws.orphanCharges {
		protected = append(protected, charge.seq)
	}
	if ws.preparing != nil {
		protected = append(protected, ws.preparing.seq)
	}
	if ws.prepCleanup != nil {
		protected = append(protected, ws.prepCleanup.seq)
	}
	exempt, err := json.Marshal(protected)
	if err != nil {
		return err
	}
	const expired = `SELECT id FROM leases WHERE ended_at_ms <= ? AND seq NOT IN (SELECT value FROM json_each(?))
		AND id NOT IN (SELECT lease_id FROM orphan_slices WHERE lease_id IS NOT NULL UNION SELECT lease_id FROM slice_preparations)`
	for _, stmt := range []string{
		`DELETE FROM lease_waits WHERE lease_id IN (` + expired + `)`,
		`DELETE FROM usage_receipts WHERE lease_id IN (` + expired + `)`,
		`DELETE FROM events WHERE lease_id IN (` + expired + `)`,
		`DELETE FROM leases WHERE id IN (` + expired + `)`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, cutoffMs, string(exempt)); err != nil {
			return err
		}
	}
	stmts := []string{
		`DELETE FROM events WHERE session_id IN (
			SELECT id FROM sessions
			WHERE state <> 'active' AND ended_at_ms IS NOT NULL AND ended_at_ms <= ?
			  AND NOT EXISTS (SELECT 1 FROM leases WHERE leases.session_id = sessions.id)
		)`,
		`DELETE FROM sessions
		 WHERE state <> 'active' AND ended_at_ms IS NOT NULL AND ended_at_ms <= ?
		   AND NOT EXISTS (SELECT 1 FROM leases WHERE leases.session_id = sessions.id)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt, cutoffMs); err != nil {
			return err
		}
	}
	return nil
}
