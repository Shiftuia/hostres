//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

func safePass(snap policy.Snapshot, nowBootMs int64) (dec policy.Decisions, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errPolicyPanic{reason: fmt.Sprint(r)}
		}
	}()
	return policy.Pass(snap, nowBootMs), nil
}

func safeExitFold(q policy.Queued, nowBootMs int64) (fold policy.Fold, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errPolicyPanic{reason: fmt.Sprint(r)}
		}
	}()
	return policy.ExitFold(q, nowBootMs), nil
}

func (d *Daemon) runPassTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	mem memSnapshot,
	nowBootMs int64,
	nowWall time.Time,
) error {
	return d.runPassTxWithFailed(ctx, tx, idSrc, ws, mem, nowBootMs, nowWall, "")
}

func (d *Daemon) runPassTxWithFailed(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	mem memSnapshot,
	nowBootMs int64,
	nowWall time.Time,
	prepFailedLeaseID string,
) error {
	_, _, _, err := d.runPassTxWithData(ctx, tx, idSrc, ws, mem, nowBootMs, nowWall, prepFailedLeaseID)
	return err
}

func (d *Daemon) runPassTxWithData(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	mem memSnapshot,
	nowBootMs int64,
	nowWall time.Time,
	prepFailedLeaseID string,
) ([]store.Lease, map[string]map[enum.WaitReason]int64, bool, error) {
	nowWallMs := nowWall.UnixMilli()
	q := store.NewQueries(tx)

	snap, activeLeases, waitsByLease, err := d.buildPolicySnapshotForWriterTx(ctx, tx, ws, mem, nowBootMs, ws.cgroupInputWithFailed(prepFailedLeaseID))
	if err != nil {
		return nil, nil, false, err
	}

	dec, err := safePass(snap, nowBootMs)
	if err != nil {
		return nil, nil, false, err
	}

	leaseByID := make(map[string]store.Lease, len(activeLeases))
	for _, l := range activeLeases {
		leaseByID[l.ID] = l
	}
	queuedByID := make(map[string]policy.Queued, len(snap.Queued))
	for _, pq := range snap.Queued {
		queuedByID[pq.ID] = pq
	}
	prePos, preClassPos := computeQueuePositions(snap.Queued)
	unmodified := len(dec.TimedOut) == 0 && len(dec.Granted) == 0

	// 1. TimedOut exits.
	for _, exit := range dec.TimedOut {
		l := leaseByID[exit.LeaseID]
		pq := queuedByID[exit.LeaseID]
		waits := waitsByLease[exit.LeaseID]
		if waits == nil {
			waits = make(map[enum.WaitReason]int64)
		}
		if exit.Fold.Ms > 0 {
			if err := q.AddLeaseWait(ctx, store.AddLeaseWaitParams{
				LeaseID: exit.LeaseID,
				Reason:  string(exit.Fold.Reason),
				WaitMs:  exit.Fold.Ms,
			}); err != nil {
				return nil, nil, false, err
			}
			waits[exit.Fold.Reason] += exit.Fold.Ms
		}

		pqAfter := pq
		pqAfter.Folded = waits
		pqAfter.MarkMs = nowBootMs
		wsWait, err := buildWaitStatus(pqAfter, exit.Wait, prePos[exit.LeaseID], preClassPos[exit.LeaseID], nowBootMs, nowWall, false)
		if err != nil {
			return nil, nil, false, err
		}
		// Persist the complete final WaitStatus in the timeout transaction so terminal views are identical across restarts.
		finalWaitRaw, err := json.Marshal(wsWait)
		if err != nil {
			return nil, nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE leases SET state = 'timed_out', end_reason = 'wait_timeout', ended_at_ms = ?,
			       wait_mark_boot_ms = NULL, published_reasons_json = NULL, final_wait_json = ?, retry_at_boot_ms = NULL, rev = rev + 1
			WHERE id = ? AND state = 'queued'`, nowWallMs, string(finalWaitRaw), exit.LeaseID); err != nil {
			return nil, nil, false, err
		}

		// Emit lease_wait_changed when no prior wait event exists or the digest changed.
		if len(pq.Published) == 0 || !sameReasonDigest(exit.Wait, pq.Published) {
			if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseWaitChanged, &l.ID, &l.SessionID, wsWait); err != nil {
				return nil, nil, false, err
			}
		}
		pruneLeaseWriterState(ws, exit.LeaseID)

		waited := int(sumWaitMap(waits))
		wm := buildWaitMsByReason(waits)
		if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseTimedOut, &l.ID, &l.SessionID, contractv1.TransitionPayload{
			Seq:            contractv1.LeaseSeq(l.Seq),
			FromState:      string(contractv1.LeaseStateQueued),
			ToState:        contractv1.LeaseStateTimedOut,
			Class:          enum.Class(l.Class),
			Tenant:         contractv1.Tenant(l.Tenant),
			EndReason:      string(enum.EndReasonWaitTimeout),
			WaitedMs:       &waited,
			WaitMsByReason: &wm,
		}); err != nil {
			return nil, nil, false, err
		}
	}

	// 2. Granted exits (slots mode).
	for _, exit := range dec.Granted {
		l := leaseByID[exit.LeaseID]
		waits := waitsByLease[exit.LeaseID]
		if waits == nil {
			waits = make(map[enum.WaitReason]int64)
		}
		if exit.Fold.Ms > 0 {
			if err := q.AddLeaseWait(ctx, store.AddLeaseWaitParams{
				LeaseID: exit.LeaseID,
				Reason:  string(exit.Fold.Reason),
				WaitMs:  exit.Fold.Ms,
			}); err != nil {
				return nil, nil, false, err
			}
			waits[exit.Fold.Reason] += exit.Fold.Ms
		}
		// Persist granted_boot_ms with the grant.
		if _, err := tx.ExecContext(ctx, `
			UPDATE leases SET state = 'granted', granted_at_ms = ?, granted_boot_ms = ?, mode = ?,
			       wait_mark_boot_ms = NULL, published_reasons_json = NULL, retry_at_boot_ms = NULL, rev = rev + 1
			WHERE id = ? AND state = 'queued'`, nowWallMs, nowBootMs, string(d.cfg.Mode), exit.LeaseID); err != nil {
			return nil, nil, false, err
		}
		ws.leaseGrantedBoot[exit.LeaseID] = nowBootMs
		if l.MaxHoldS.Valid && !l.HoldOverdueAlertedAtMs.Valid {
			ws.grantedAlerts[exit.LeaseID] = grantedAlertInfo{
				alertOriginBootMs: nowBootMs,
				maxHoldMs:         l.MaxHoldS.Int64 * 1000,
			}
		}
		delete(ws.leasePublished, exit.LeaseID)
		delete(ws.leaseRetryAt, exit.LeaseID)

		waited := int(sumWaitMap(waits))
		wm := buildWaitMsByReason(waits)
		if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseGranted, &l.ID, &l.SessionID, contractv1.TransitionPayload{
			Seq:            contractv1.LeaseSeq(l.Seq),
			FromState:      string(contractv1.LeaseStateQueued),
			ToState:        contractv1.LeaseStateGranted,
			Class:          enum.Class(l.Class),
			Tenant:         contractv1.Tenant(l.Tenant),
			EndReason:      nil,
			WaitedMs:       &waited,
			WaitMsByReason: &wm,
		}); err != nil {
			return nil, nil, false, err
		}
	}

	// 3. Remaining queued leases.
	remQueued := make([]policy.Queued, 0, len(dec.Waits))
	for _, w := range dec.Waits {
		remQueued = append(remQueued, queuedByID[w.LeaseID])
	}
	postPos, postClassPos := computeQueuePositions(remQueued)

	for _, w := range dec.Waits {
		if !w.Changed {
			continue
		}
		unmodified = false
		l := leaseByID[w.LeaseID]
		pq := queuedByID[w.LeaseID]
		waits := waitsByLease[w.LeaseID]
		if waits == nil {
			waits = make(map[enum.WaitReason]int64)
		}
		if w.Fold.Ms > 0 {
			if err := q.AddLeaseWait(ctx, store.AddLeaseWaitParams{
				LeaseID: w.LeaseID,
				Reason:  string(w.Fold.Reason),
				WaitMs:  w.Fold.Ms,
			}); err != nil {
				return nil, nil, false, err
			}
			waits[w.Fold.Reason] += w.Fold.Ms
		}
		pubJSON, err := marshalPolicyReasons(w.Reasons)
		if err != nil {
			return nil, nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE leases SET wait_mark_boot_ms = ?, published_reasons_json = ?, rev = rev + 1
			WHERE id = ? AND state = 'queued'`, nowBootMs, pubJSON, w.LeaseID); err != nil {
			return nil, nil, false, err
		}
		ws.leasePublished[w.LeaseID] = cloneReasons(w.Reasons)

		pqAfter := pq
		pqAfter.Folded = waits
		pqAfter.MarkMs = nowBootMs
		pqAfter.Published = w.Reasons
		wsWait, err := buildWaitStatus(pqAfter, w.Reasons, postPos[w.LeaseID], postClassPos[w.LeaseID], nowBootMs, nowWall, true)
		if err != nil {
			return nil, nil, false, err
		}
		if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseWaitChanged, &l.ID, &l.SessionID, wsWait); err != nil {
			return nil, nil, false, err
		}
	}

	if d.cfg.Mode == contractv1.ModeCgroup && dec.Prepare != "" && ws.preparing == nil {
		delete(ws.leaseRetryAt, dec.Prepare)
		if l, ok := leaseByID[dec.Prepare]; ok {
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			ws.preparing = &activePrep{
				opID:          d.nextOpID(),
				leaseID:       l.ID,
				sliceName:     sn,
				need:          needFromLease(l),
				seq:           l.Seq,
				startedBootMs: nowBootMs,
			}
			if l.RetryAtBootMs.Valid {
				unmodified = false
				if _, err := tx.ExecContext(ctx, `
					UPDATE leases SET retry_at_boot_ms = NULL
					WHERE id = ? AND state = 'queued'`, l.ID); err != nil {
					return nil, nil, false, err
				}
			}
			if err := q.UpsertSlicePreparation(ctx, store.UpsertSlicePreparationParams{
				Unit:          sn,
				LeaseID:       l.ID,
				StartedBootMs: nowBootMs,
			}); err != nil {
				return nil, nil, false, err
			}
		}
	}

	ws.lastPassNextMs = dec.NextMs
	return activeLeases, waitsByLease, unmodified, nil
}

func (d *Daemon) checkAlertsTx(ctx context.Context, tx store.Tx, idSrc *uuidv7Source, ws *writerState, nowBootMs, nowWallMs int64) error {
	activeLeases, err := store.NewQueries(tx).ListActiveLeases(ctx)
	if err != nil {
		return err
	}
	waitsByLease, err := loadAllActiveLeaseWaits(ctx, tx)
	if err != nil {
		return err
	}
	waitAlertMs := int64(d.cfg.WaitAlertS) * 1000
	drainAlertMs := int64(d.cfg.DrainAlertS) * 1000
	for _, l := range activeLeases {
		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateQueued:
			if l.WaitLongAlertedAtMs.Valid {
				continue
			}
			pq := policy.Queued{
				ID:        l.ID,
				Seq:       l.Seq,
				Need:      needFromLease(l),
				Folded:    waitsByLease[l.ID],
				MarkMs:    l.WaitMarkBootMs.Int64,
				Published: ws.leasePublished[l.ID],
			}
			eligible := policy.Eligible(pq, nowBootMs)
			if eligible >= waitAlertMs {
				if _, err := tx.ExecContext(ctx, `
					UPDATE leases SET wait_long_alerted_at_ms = ? WHERE id = ? AND wait_long_alerted_at_ms IS NULL`,
					nowWallMs, l.ID); err != nil {
					return err
				}
				overdueS := max(0, int((eligible-waitAlertMs)/1000))
				if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseWaitLong, &l.ID, &l.SessionID, contractv1.OverduePayload{
					Since:    tsFromMs(l.EnqueuedAtMs),
					OverdueS: overdueS,
				}); err != nil {
					return err
				}
			}
		case contractv1.LeaseStateGranted:
			if !l.MaxHoldS.Valid || l.HoldOverdueAlertedAtMs.Valid {
				continue
			}
			ga, ok := ws.grantedAlerts[l.ID]
			if !ok {
				continue
			}
			heldMs := max(int64(0), nowBootMs-ga.alertOriginBootMs)
			if heldMs >= ga.maxHoldMs {
				if _, err := tx.ExecContext(ctx, `
					UPDATE leases SET hold_overdue_alerted_at_ms = ? WHERE id = ? AND hold_overdue_alerted_at_ms IS NULL`,
					nowWallMs, l.ID); err != nil {
					return err
				}
				overdueS := max(0, int((heldMs-ga.maxHoldMs)/1000))
				if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindHoldOverdue, &l.ID, &l.SessionID, contractv1.OverduePayload{
					Since:    tsFromMs(l.GrantedAtMs.Int64),
					OverdueS: overdueS,
				}); err != nil {
					return err
				}
			}
		case contractv1.LeaseStateDraining:
			if l.ZombieAlertedAtMs.Valid {
				continue
			}
			da, ok := ws.drainingAlerts[l.ID]
			if !ok {
				continue
			}
			drainedMs := max(int64(0), nowBootMs-da.alertOriginBootMs)
			if drainedMs >= drainAlertMs {
				if _, err := tx.ExecContext(ctx, `
					UPDATE leases SET zombie_alerted_at_ms = ? WHERE id = ? AND zombie_alerted_at_ms IS NULL`,
					nowWallMs, l.ID); err != nil {
					return err
				}
				overdueS := max(0, int((drainedMs-drainAlertMs)/1000))
				if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseZombie, &l.ID, &l.SessionID, contractv1.OverduePayload{
					Since:    tsFromMs(da.drainStartWallMs),
					OverdueS: overdueS,
				}); err != nil {
					return err
				}
			}
		default:
		}
	}
	return nil
}

func (d *Daemon) refreshAlertsFromData(
	ctx context.Context,
	tx store.Tx,
	ws *writerState,
	activeLeases []store.Lease,
	waitsByLease map[string]map[enum.WaitReason]int64,
	nowBootMs int64,
) error {
	prevGrantedAlerts := ws.grantedAlerts
	prevDrainingAlerts := ws.drainingAlerts
	prevStrayOrigins := ws.strayOrigins
	prevStraysKilled := ws.straysKilled
	hadCharged := ws.hasChargedLeases
	ws.queuedAlerts = make(map[string]queuedAlertInfo)
	ws.grantedAlerts = make(map[string]grantedAlertInfo)
	ws.drainingAlerts = make(map[string]drainingAlertInfo)
	ws.recentMemGrantDeadlines = make(map[string]int64)
	ws.strayOrigins = make(map[string]int64)
	ws.straysKilled = make(map[string]bool)
	ws.hasChargedLeases = false
	ws.hasQueuedLeases = false
	for _, l := range activeLeases {
		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateQueued:
			ws.hasQueuedLeases = true
			if l.WaitLongAlertedAtMs.Valid {
				continue
			}
			waits := waitsByLease[l.ID]
			nonPaused := sumWaitMap(waits) - waits[enum.WaitReasonClassPaused]
			pub := ws.leasePublished[l.ID]
			isPaused := len(pub) > 0 && pub[0].Reason == enum.WaitReasonClassPaused
			ws.queuedAlerts[l.ID] = queuedAlertInfo{
				markMs:            l.WaitMarkBootMs.Int64,
				foldedNonPausedMs: max(int64(0), nonPaused),
				isPaused:          isPaused,
			}
		case contractv1.LeaseStateGranted:
			ws.hasChargedLeases = true
			if l.MemMib > 0 {
				gb := ws.leaseGrantedBoot[l.ID]
				if gb == 0 && l.GrantedBootMs.Valid {
					gb = l.GrantedBootMs.Int64
				}
				if gb > 0 && nowBootMs < gb+memGrantLagWindowMs {
					ws.recentMemGrantDeadlines[l.ID] = gb + memGrantLagWindowMs
				}
			}
			if !l.MaxHoldS.Valid || l.HoldOverdueAlertedAtMs.Valid {
				continue
			}
			if existing, ok := prevGrantedAlerts[l.ID]; ok {
				ws.grantedAlerts[l.ID] = existing
			} else if gb, ok := ws.leaseGrantedBoot[l.ID]; ok {
				ws.grantedAlerts[l.ID] = grantedAlertInfo{
					alertOriginBootMs: gb,
					maxHoldMs:         l.MaxHoldS.Int64 * 1000,
				}
			} else {
				ws.grantedAlerts[l.ID] = grantedAlertInfo{
					alertOriginBootMs: nowBootMs,
					maxHoldMs:         l.MaxHoldS.Int64 * 1000,
				}
			}
		case contractv1.LeaseStateDraining:
			ws.hasChargedLeases = true
			if l.MemMib > 0 {
				gb := ws.leaseGrantedBoot[l.ID]
				if gb == 0 && l.GrantedBootMs.Valid {
					gb = l.GrantedBootMs.Int64
				}
				if gb > 0 && nowBootMs < gb+memGrantLagWindowMs {
					ws.recentMemGrantDeadlines[l.ID] = gb + memGrantLagWindowMs
				}
			}
			if d.cfg.Mode == contractv1.ModeCgroup {
				if origin, ok := prevStrayOrigins[l.ID]; ok {
					ws.strayOrigins[l.ID] = origin
				} else {
					ws.strayOrigins[l.ID] = ws.startedAtBootMs
				}
				if killed, ok := prevStraysKilled[l.ID]; ok {
					ws.straysKilled[l.ID] = killed
				} else {
					killed, kerr := straysAlreadyKilledTx(ctx, tx, l.ID)
					if kerr != nil {
						return kerr
					}
					ws.straysKilled[l.ID] = killed
				}
			}
			if l.ZombieAlertedAtMs.Valid {
				continue
			}
			if existing, ok := prevDrainingAlerts[l.ID]; ok {
				ws.drainingAlerts[l.ID] = existing
			} else {
				drainAtMs, derr := loadDrainingStartWallMs(ctx, tx, l.ID, l.GrantedAtMs.Int64)
				if derr != nil {
					return derr
				}
				ws.drainingAlerts[l.ID] = drainingAlertInfo{
					alertOriginBootMs: nowBootMs,
					drainStartWallMs:  drainAtMs,
				}
			}
		default:
		}
	}
	if len(ws.orphanCharges) > 0 {
		// A charged orphan also needs the 10 s pass to release its capacity once it empties.
		ws.hasChargedLeases = true
	}
	if !hadCharged && ws.hasChargedLeases {
		// Start the 10 s periodic re-inspection window from when the first charged lease appears.
		ws.lastPeriodicReinspectBootMs = nowBootMs
	}
	return nil
}
