//go:build linux

package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

// runPhaseA commits reclaim phase A in a single store.Write transaction.
// Decision-relevant meminfo and cgroupfs facts are sampled synchronously in this turn.
func (d *Daemon) runPhaseA(ctx context.Context, bootID string, peerProbe peerProbeResult) (hostFacts, error) {
	facts, err := readPhaseAHostFacts(d.cfg.Mode, bootID, d.opts.ProcFS, d.opts.DevFS, d.opts.CgroupFS)
	if err != nil {
		return hostFacts{}, err
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	// Draw all OS entropy outside the write transaction.
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return hostFacts{}, err
	}
	instanceID := idSrc.Next(nowWallMs)
	mem := memSnapshot{totalMiB: facts.memTotalMiB, availMiB: facts.memAvailMiB}

	ws := newWriterState()
	ws.instanceID = instanceID
	ws.bootID = facts.bootID
	ws.startedAtMs = nowWallMs
	ws.startedAtBootMs = nowBootMs
	ws.hasGPU = facts.hasGPU
	if facts.renderMinor != nil {
		v := *facts.renderMinor
		ws.renderMinor = &v
	}
	ws.lastValidMem = mem
	ws.lastGCBootMs = nowBootMs
	ws.lastPeriodicReinspectBootMs = nowBootMs
	ws.modePrereqsOK = facts.modePrereqsOK
	if d.cfg.Mode == contractv1.ModeCgroup {
		ws.recovering = true
		ws.dbusReachable = false
		ws.classSlicesPresent = false
		d.setCgroupHealth(false, false)
		if ws.hasGPU {
			ws.nextGPUScanBootMs = nowBootMs + gpuScanIntervalMs
		}
	}

	var committedSnap *readSnapshot
	err = d.storeWrite(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)

		reset := false
		resetCause := contractv1.DaemonPayloadResetCauseNone
		prev, err := q.GetLatestDaemonStart(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if prev.BootID != facts.bootID {
				reset = true
				resetCause = contractv1.DaemonPayloadResetCauseNewBoot
			} else if d.cfg.Mode == contractv1.ModeCgroup &&
				prev.Mode == string(contractv1.ModeCgroup) &&
				(!prev.ManagerPid.Valid || !prev.ManagerStartTicks.Valid ||
					prev.ManagerPid.Int64 != facts.managerPID ||
					prev.ManagerStartTicks.Int64 != facts.managerStartTicks) {
				reset = true
				resetCause = contractv1.DaemonPayloadResetCauseManagerRestarted
			} else if prev.GpuLockDelayUntilBootMs.Valid && prev.GpuLockDelayUntilBootMs.Int64 > nowBootMs {
				// Restore GPU lock-delay boot deadline on same-boot restart before the first pass.
				ws.gpuLockDelayUntilBoot = prev.GpuLockDelayUntilBootMs.Int64
			}
		}

		var mgrPID, mgrTicks sql.NullInt64
		if facts.hasManager {
			mgrPID = sql.NullInt64{Int64: facts.managerPID, Valid: true}
			mgrTicks = sql.NullInt64{Int64: facts.managerStartTicks, Valid: true}
		}

		epoch, err := q.InsertDaemonStart(ctx, store.InsertDaemonStartParams{
			InstanceID:        instanceID,
			HostID:            d.cfg.HostID,
			BootID:            facts.bootID,
			ManagerPid:        mgrPID,
			ManagerStartTicks: mgrTicks,
			Mode:              string(d.cfg.Mode),
			ResetCause:        string(resetCause),
			ContractMinor:     contractMinor,
			ContractPatch:     contractPatch,
			StartedAtMs:       nowWallMs,
		})
		if err != nil {
			return err
		}
		ws.epoch = epoch
		var delayNull sql.NullInt64
		if ws.gpuLockDelayUntilBoot > 0 {
			delayNull = sql.NullInt64{Int64: ws.gpuLockDelayUntilBoot, Valid: true}
		}
		var reclaimDoneNull sql.NullInt64
		if d.cfg.Mode == contractv1.ModeSlots {
			reclaimDoneNull = sql.NullInt64{Int64: nowWallMs, Valid: true}
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE daemon_starts SET reclaim_done_at_ms = ?, gpu_lock_delay_until_boot_ms = ? WHERE epoch = ?",
			reclaimDoneNull, delayNull, epoch); err != nil {
			return err
		}

		if err := insertEventTx(ctx, tx, idSrc, &ws, nowWallMs, contractv1.KindDaemonStarted, nil, nil, contractv1.DaemonPayload{
			BootID:          contractv1.BootID(facts.bootID),
			Mode:            d.cfg.Mode,
			ContractVersion: contractVer(),
			ResetCause:      resetCause,
		}); err != nil {
			return err
		}

		activeSessions, err := listActiveSessionsTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, s := range activeSessions {
			ws.sessionHolders[s.ID] = s.Holder
		}
		cpuCap, paused, switchRecs, err := loadSwitchState(ctx, tx)
		if err != nil {
			return err
		}
		ws.cpuCapacity = cpuCap
		ws.paused = paused
		ws.switches = switchRecs
		activeLeases, err := q.ListActiveLeases(ctx)
		if err != nil {
			return err
		}

		var sessionsRenewed, sessionsEnded, leasesEnded int

		if reset {
			// Reset (new boot or manager restarted): GPU lock delay treated as elapsed;
			// all persisted cgroup orphans and preparations are gone.
			ws.gpuLockDelayUntilBoot = 0
			if err := q.ClearOrphanSlices(ctx); err != nil {
				return err
			}
			if err := q.ClearSlicePreparations(ctx); err != nil {
				return err
			}

			for _, s := range activeSessions {
				if _, err := tx.ExecContext(ctx, `
					UPDATE sessions SET state = 'expired', end_reason = 'host_reboot', pending_end_reason = NULL, ended_at_ms = ?
					WHERE id = ? AND state = 'active'`, nowWallMs, s.ID); err != nil {
					return err
				}
				er := contractv1.SessionEndReasonHostReboot
				if err := insertEventTx(ctx, tx, idSrc, &ws, nowWallMs, contractv1.KindSessionExpired, nil, &s.ID, contractv1.SessionPayload{
					Tenant:    contractv1.Tenant(s.Tenant),
					Holder:    contractv1.Label(s.Holder),
					TTLS:      int(s.TtlS),
					BindPeer:  s.BindPeer != 0,
					EndReason: &er,
				}); err != nil {
					return err
				}
				sessionsEnded++
			}

			var queued []policy.Queued
			leaseByID := make(map[string]store.Lease, len(activeLeases))
			for _, l := range activeLeases {
				leaseByID[l.ID] = l
				if contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued {
					queued = append(queued, policy.Queued{
						ID:     l.ID,
						Seq:    l.Seq,
						Need:   needFromLease(l),
						MarkMs: l.WaitMarkBootMs.Int64,
					})
				}
			}

			// Drive policy.Recover for queued leases (cancel on reset; nothing folded across a reset).
			recovered := policy.Recover(queued, nowBootMs, true)
			for _, rec := range recovered {
				if !rec.Cancel {
					continue
				}
				l := leaseByID[rec.LeaseID]
				waits, err := loadLeaseWaits(ctx, tx, l.ID)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE leases SET state = 'cancelled', end_reason = 'host_reboot', ended_at_ms = ?,
					       wait_mark_boot_ms = NULL, published_reasons_json = NULL, retry_at_boot_ms = NULL, rev = rev + 1
					WHERE id = ? AND state = 'queued'`, nowWallMs, l.ID); err != nil {
					return err
				}
				waited := int(sumWaitMap(waits))
				wm := buildWaitMsByReason(waits)
				if err := insertEventTx(ctx, tx, idSrc, &ws, nowWallMs, contractv1.KindLeaseCancelled, &l.ID, &l.SessionID, contractv1.TransitionPayload{
					Seq:            contractv1.LeaseSeq(l.Seq),
					FromState:      string(contractv1.LeaseStateQueued),
					ToState:        contractv1.LeaseStateCancelled,
					Class:          enum.Class(l.Class),
					Tenant:         contractv1.Tenant(l.Tenant),
					EndReason:      string(enum.EndReasonHostReboot),
					WaitedMs:       &waited,
					WaitMsByReason: &wm,
				}); err != nil {
					return err
				}
				leasesEnded++
			}

			// Charged leases end expired(host_reboot) with reset receipts.
			// On same-boot manager_restarted, held_ms uses the boot clock; on new_boot, wall difference clamped at 0.
			for _, l := range activeLeases {
				st := contractv1.LeaseState(l.State)
				if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
					continue
				}
				var wallMs int64
				if resetCause == contractv1.DaemonPayloadResetCauseManagerRestarted && l.GrantedBootMs.Valid {
					wallMs = max(int64(0), nowBootMs-l.GrantedBootMs.Int64)
				} else {
					wallMs = max(int64(0), nowWallMs-l.GrantedAtMs.Int64)
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE leases SET state = 'expired', end_reason = 'host_reboot', ended_at_ms = ?, revoke_pending = 0, rev = rev + 1
					WHERE id = ? AND state IN ('granted', 'draining')`, nowWallMs, l.ID); err != nil {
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
				if err := insertEventTx(ctx, tx, idSrc, &ws, nowWallMs, contractv1.KindLeaseExpired, &l.ID, &l.SessionID, contractv1.TransitionPayload{
					Seq:            contractv1.LeaseSeq(l.Seq),
					FromState:      l.State,
					ToState:        contractv1.LeaseStateExpired,
					Class:          enum.Class(l.Class),
					Tenant:         contractv1.Tenant(l.Tenant),
					EndReason:      string(enum.EndReasonHostReboot),
					WaitedMs:       &waited,
					WaitMsByReason: &wm,
					Usage:          usage,
				}); err != nil {
					return err
				}
				leasesEnded++
			}
		} else {
			// Same boot, same manager: honor durable pending_end_reason first, then handle dead peers, then renew surviving sessions.
			deadSessionIDs := make(map[string]bool)
			for _, s := range activeSessions {
				if s.PendingEndReason.Valid {
					// Never revive or overwrite a committed pending_end_reason across restart.
					ws.sessionPendingEnd[s.ID] = contractv1.SessionEndReason(s.PendingEndReason.String)
					continue
				}
				if s.BindPeer != 0 && peerProbe.deadSessions[s.ID] {
					if d.cfg.Mode == contractv1.ModeCgroup {
						// persist pending_end_reason='peer_exited' in Phase A and defer
						// terminal session/lease expiry until after Phase B commits reclaim_done.
						if _, err := tx.ExecContext(ctx, `
							UPDATE sessions SET pending_end_reason = 'peer_exited'
							WHERE id = ? AND state = 'active'`, s.ID); err != nil {
							return err
						}
						ws.sessionPendingEnd[s.ID] = contractv1.SessionEndReasonPeerExited
						continue
					}
					if _, err := tx.ExecContext(ctx, `
						UPDATE sessions SET state = 'expired', end_reason = 'peer_exited', pending_end_reason = NULL, ended_at_ms = ?
						WHERE id = ? AND state = 'active'`, nowWallMs, s.ID); err != nil {
						return err
					}
					er := contractv1.SessionEndReasonPeerExited
					if err := insertEventTx(ctx, tx, idSrc, &ws, nowWallMs, contractv1.KindSessionExpired, nil, &s.ID, contractv1.SessionPayload{
						Tenant:    contractv1.Tenant(s.Tenant),
						Holder:    contractv1.Label(s.Holder),
						TTLS:      int(s.TtlS),
						BindPeer:  true,
						EndReason: &er,
					}); err != nil {
						return err
					}
					deadSessionIDs[s.ID] = true
					sessionsEnded++
					continue
				}
				newExpWall := nowWallMs + s.TtlS*1000
				if _, err := tx.ExecContext(ctx, `
					UPDATE sessions SET expires_at_ms = ? WHERE id = ? AND state = 'active'`, newExpWall, s.ID); err != nil {
					return err
				}
				ws.sessionDeadlines[s.ID] = nowBootMs + s.TtlS*1000
				sessionsRenewed++
			}

			var queued []policy.Queued
			for _, l := range activeLeases {
				switch contractv1.LeaseState(l.State) {
				case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
					// Restore persisted boot-clock grant mark on same boot (unaffected by wall steps).
					if l.GrantedBootMs.Valid {
						ws.leaseGrantedBoot[l.ID] = l.GrantedBootMs.Int64
					} else {
						heldWall := max(int64(0), nowWallMs-l.GrantedAtMs.Int64)
						ws.leaseGrantedBoot[l.ID] = max(int64(0), nowBootMs-heldWall)
					}
					// Restore persisted cgroup recovery facts from DB.
					if d.cfg.Mode == contractv1.ModeCgroup {
						if l.CountersLost != 0 {
							ws.leaseCountersLost[l.ID] = true
						}
						if l.CgroupDev.Valid && l.CgroupIno.Valid {
							ws.leaseCgroupID[l.ID] = cgroupIdentity{
								valid:    true,
								hasInode: true,
								dev:      uint64(l.CgroupDev.Int64),
								ino:      uint64(l.CgroupIno.Int64),
								path:     sliceRelPath(leaseSliceName(enum.Class(l.Class), l.ID)),
							}
						}
						if l.MemHighBaseline.Valid && l.MemMaxBaseline.Valid {
							ws.leaseMemBaseline[l.ID] = sliceMemEvents{
								high: l.MemHighBaseline.Int64,
								max:  l.MemMaxBaseline.Int64,
							}
						}
					}
					if deadSessionIDs[l.SessionID] && contractv1.LeaseState(l.State) == contractv1.LeaseStateGranted {
						if err := d.endGrantedLeaseTx(ctx, tx, idSrc, &ws, l, contractv1.LeaseStateExpired, enum.EndReasonSessionExpired, nil, nowBootMs, nowWallMs); err != nil {
							return err
						}
						leasesEnded++
						continue
					}
					// Keep hold_overdue and lease_zombie alert rearming separate from usage accounting.
					if contractv1.LeaseState(l.State) == contractv1.LeaseStateGranted && l.MaxHoldS.Valid && !l.HoldOverdueAlertedAtMs.Valid {
						heldWall := max(int64(0), nowWallMs-l.GrantedAtMs.Int64)
						ws.grantedAlerts[l.ID] = grantedAlertInfo{
							alertOriginBootMs: nowBootMs - heldWall,
							maxHoldMs:         l.MaxHoldS.Int64 * 1000,
						}
					}
					if contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining && !l.ZombieAlertedAtMs.Valid {
						drainAtMs, err := loadDrainingStartWallMs(ctx, tx, l.ID, l.GrantedAtMs.Int64)
						if err != nil {
							return err
						}
						drainedWall := max(int64(0), nowWallMs-drainAtMs)
						ws.drainingAlerts[l.ID] = drainingAlertInfo{
							alertOriginBootMs: nowBootMs - drainedWall,
							drainStartWallMs:  drainAtMs,
						}
					}
				case contractv1.LeaseStateQueued:
					pub, err := loadPublishedReasonsForLease(ctx, tx, l)
					if err != nil {
						return err
					}
					ws.leasePublished[l.ID] = pub
					if d.cfg.Mode == contractv1.ModeCgroup && l.RetryAtBootMs.Valid {
						if l.RetryAtBootMs.Int64 > nowBootMs {
							ws.leaseRetryAt[l.ID] = l.RetryAtBootMs.Int64
						} else if _, err := tx.ExecContext(ctx, `
							UPDATE leases SET retry_at_boot_ms = NULL
							WHERE id = ? AND state = 'queued'`, l.ID); err != nil {
							return err
						}
					}
					if deadSessionIDs[l.SessionID] {
						if err := d.endQueuedLeaseTx(ctx, tx, idSrc, &ws, l, contractv1.LeaseStateCancelled, enum.EndReasonSessionExpired, nil, nowBootMs, nowWallMs); err != nil {
							return err
						}
						leasesEnded++
						continue
					}
					queued = append(queued, policy.Queued{
						ID:        l.ID,
						Seq:       l.Seq,
						Need:      needFromLease(l),
						MarkMs:    l.WaitMarkBootMs.Int64,
						Published: pub,
					})
				default:
				}
			}

			// Restore persisted orphan slices and their capacity charges on same boot.
			if d.cfg.Mode == contractv1.ModeCgroup {
				persistedOrphans, err := q.ListOrphanSlices(ctx)
				if err != nil {
					return err
				}
				for _, o := range persistedOrphans {
					ws.unleasedSlices[o.Unit] = contractv1.UnleasedSlice{
						Unit:      contractv1.UnitName(o.Unit),
						Populated: o.Populated != 0,
						FirstSeen: tsFromMs(o.FirstSeenAtMs),
					}
					if o.Charged != 0 && o.LeaseID.Valid {
						ol, lerr := q.GetLeaseByID(ctx, o.LeaseID.String)
						if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
							return lerr
						}
						if lerr == nil {
							ws.orphanCharges[o.Unit] = orphanCharge{
								leaseID:   ol.ID,
								seq:       ol.Seq,
								sliceName: o.Unit,
								need:      needFromLease(ol),
							}
						}
					}
				}
				// Restore persisted slice_preparations charges on same boot
				// so /status, /metrics, and the scheduler count them while phase B is waiting.
				persistedPreps, err := q.ListSlicePreparations(ctx)
				if err != nil {
					return err
				}
				// An unresolved preparation comes back as the cleanup hold it is: charged, excluding any
				// other preparation, and resolved by the cleanup path after reclaim_done.
				if len(persistedPreps) > 1 {
					return fmt.Errorf("%d unresolved slice preparations, want at most one", len(persistedPreps))
				}
				for _, p := range persistedPreps {
					pl, err := q.GetLeaseByID(ctx, p.LeaseID)
					if err != nil {
						return err
					}
					ws.prepCleanup = &prepCleanupHold{
						opID:          d.nextOpID(),
						leaseID:       pl.ID,
						sliceName:     p.Unit,
						need:          needFromLease(pl),
						seq:           pl.Seq,
						startedBootMs: p.StartedBootMs,
					}
				}
			}

			// Fold crash interval under daemon_recovering via policy.Recover.
			recovered := policy.Recover(queued, nowBootMs, false)
			for _, rec := range recovered {
				if rec.Fold.Ms > 0 {
					if err := q.AddLeaseWait(ctx, store.AddLeaseWaitParams{
						LeaseID: rec.LeaseID,
						Reason:  string(rec.Fold.Reason),
						WaitMs:  rec.Fold.Ms,
					}); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE leases SET wait_mark_boot_ms = ? WHERE id = ? AND state = 'queued'`, nowBootMs, rec.LeaseID); err != nil {
					return err
				}
			}

			// Run first pass after phase A if any queued leases exist (respecting restored gpuLockDelayUntilBoot).
			if len(queued) > 0 {
				if err := d.runPassTx(ctx, tx, idSrc, &ws, mem, nowBootMs, nowWall); err != nil {
					return err
				}
			}
		}

		if d.cfg.Mode == contractv1.ModeSlots {
			if err := insertEventTx(ctx, tx, idSrc, &ws, nowWallMs, contractv1.KindReclaimDone, nil, nil, contractv1.ReclaimPayload{
				SessionsRenewed: sessionsRenewed,
				SessionsEnded:   sessionsEnded,
				SlicesKept:      0,
				SlicesStopped:   0,
				SlicesOrphaned:  0,
				LeasesEnded:     leasesEnded,
			}); err != nil {
				return err
			}
		} else {
			ws.phaseASessionsRenewed = sessionsRenewed
			ws.phaseASessionsEnded = sessionsEnded
			ws.phaseALeasesEnded = leasesEnded
		}

		// Rebuild incremental metrics counters once in phase A from the current epoch's events.
		if err := rebuildMetricsSinceStartTx(ctx, tx, &ws); err != nil {
			return err
		}
		// Abort before commit if Stop canceled startup concurrently.
		if err := ctx.Err(); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &ws, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return hostFacts{}, err
	}

	d.ws = ws
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return facts, nil
}

// loadDrainingStartWallMs reads the draining lease's lease_draining event for when its drain started;
// only an absent row (no such event, sql.ErrNoRows) falls back to fallbackMs, any other read error is
// loud: a failed read must not silently count the alert from the grant instead of the drain.
func loadDrainingStartWallMs(ctx context.Context, tx store.Tx, leaseID string, fallbackMs int64) (int64, error) {
	var atMs int64
	err := tx.QueryRowContext(ctx, `
		SELECT at_ms FROM events
		WHERE lease_id = ? AND kind = 'lease_draining'
		ORDER BY seq DESC LIMIT 1`, leaseID).Scan(&atMs)
	if errors.Is(err, sql.ErrNoRows) {
		return fallbackMs, nil
	}
	if err != nil {
		return 0, err
	}
	return atMs, nil
}
