//go:build linux

package daemon

import (
	"context"
	"slices"

	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

func (d *Daemon) captureSnapshotTx(ctx context.Context, tx store.Tx, ws *writerState, nowBootMs int64) (*readSnapshot, error) {
	activeLeases, err := store.NewQueries(tx).ListActiveLeases(ctx)
	if err != nil {
		return nil, err
	}
	waitsByLease, err := loadAllActiveLeaseWaits(ctx, tx)
	if err != nil {
		return nil, err
	}
	return d.captureSnapshotFromDataTx(ctx, tx, ws, activeLeases, waitsByLease, nowBootMs)
}

func (d *Daemon) captureSnapshotFromDataTx(
	ctx context.Context,
	tx store.Tx,
	ws *writerState,
	activeLeases []store.Lease,
	waitsByLease map[string]map[enum.WaitReason]int64,
	nowBootMs int64,
) (*readSnapshot, error) {
	if err := d.refreshAlertsFromData(ctx, tx, ws, activeLeases, waitsByLease, nowBootMs); err != nil {
		return nil, err
	}
	holders := make(map[string]string, len(activeLeases))
	missingHolder := false
	for _, l := range activeLeases {
		if h, ok := ws.sessionHolders[l.SessionID]; ok {
			holders[l.SessionID] = h
		} else {
			missingHolder = true
			break
		}
	}
	if missingHolder {
		var err error
		holders, err = loadActiveSessionHolders(ctx, tx)
		if err != nil {
			return nil, err
		}
		for sid, h := range holders {
			ws.sessionHolders[sid] = h
		}
	}
	// Prune holders for sessions that are neither active nor owning an active lease.
	for sid := range ws.sessionHolders {
		if _, alive := ws.sessionDeadlines[sid]; alive {
			continue
		}
		if _, pending := ws.sessionPendingEnd[sid]; pending {
			continue
		}
		if _, hasLease := holders[sid]; hasLease {
			continue
		}
		delete(ws.sessionHolders, sid)
	}
	pausedCopy := make(map[enum.Class]bool, len(ws.paused))
	for k, v := range ws.paused {
		pausedCopy[k] = v
	}
	switchRecs := slices.Clone(ws.switches)
	// Metrics counters are kept incrementally in writer memory (rebuilt once in phase A);
	// captureSnapshotTx never scans the events table.
	metricsClasses := ws.metricsClasses
	metricsAlerts := buildMetricsAlerts(ws.metricsAlerts)
	var lastEventSeq *int64
	if ws.hasLastEventSeq {
		v := ws.lastEventSeq
		lastEventSeq = &v
	}

	grantedBoot := make(map[string]int64, len(ws.leaseGrantedBoot))
	for k, v := range ws.leaseGrantedBoot {
		grantedBoot[k] = v
	}
	published := make(map[string][]policy.Reason, len(ws.leasePublished))
	for k, v := range ws.leasePublished {
		published[k] = cloneReasons(v)
	}
	var renderMinor *int
	if ws.renderMinor != nil {
		v := *ws.renderMinor
		renderMinor = &v
	}
	var prep *activePrep
	if ws.preparing != nil {
		p := *ws.preparing
		prep = &p
	}
	var prepCleanup *prepCleanupHold
	if ws.prepCleanup != nil {
		pc := *ws.prepCleanup
		prepCleanup = &pc
	}
	orphanCharges := make(map[string]orphanCharge, len(ws.orphanCharges))
	for k, v := range ws.orphanCharges {
		orphanCharges[k] = v
	}
	retryAt := make(map[string]int64, len(ws.leaseRetryAt))
	for k, v := range ws.leaseRetryAt {
		retryAt[k] = v
	}
	sessDeadlines := make(map[string]int64, len(ws.sessionDeadlines))
	for k, v := range ws.sessionDeadlines {
		sessDeadlines[k] = v
	}
	strayOrigins := make(map[string]int64, len(ws.strayOrigins))
	for k, v := range ws.strayOrigins {
		strayOrigins[k] = v
	}
	nextDue, _ := d.nextTimerDeadlineMsFor(ws)

	return &readSnapshot{
		epoch:                   ws.epoch,
		instanceID:              ws.instanceID,
		bootID:                  ws.bootID,
		startedAtMs:             ws.startedAtMs,
		hasGPU:                  ws.hasGPU,
		renderMinor:             renderMinor,
		gpuLockDelayUntilBoot:   ws.gpuLockDelayUntilBoot,
		recovering:              ws.recovering,
		preparing:               prep,
		prepCleanup:             prepCleanup,
		orphanCharges:           orphanCharges,
		retryAt:                 retryAt,
		modePrereqsOK:           ws.modePrereqsOK,
		classSlicesPresent:      ws.classSlicesPresent,
		dbusReachable:           ws.dbusReachable,
		gpuScanOK:               ws.gpuScanOK,
		gpuScan:                 cloneGPUScan(ws.gpuScan),
		unleasedSlices:          sortedUnleasedSlices(ws.unleasedSlices),
		sessionDeadlines:        sessDeadlines,
		hasPendingInvalidations: d.hasPendingInvalidations(),
		nextGPUScanBootMs:       ws.nextGPUScanBootMs,
		cpuCapacity:             ws.cpuCapacity,
		paused:                  pausedCopy,
		switches:                switchRecs,
		activeLeases:            activeLeases,
		sessionHolders:          holders,
		activeWaits:             waitsByLease,
		grantedBoot:             grantedBoot,
		published:               published,
		metricsSinceStart:       metricsClasses,
		metricsAlerts:           metricsAlerts,
		lastEventSeq:            lastEventSeq,
		nextDueBootMs:           nextDue,
		strayOrigins:            strayOrigins,
	}, nil
}
