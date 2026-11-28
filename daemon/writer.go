//go:build linux

package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

const (
	clockDivergenceThresholdMs = 2000
	gcIntervalMs               = 24 * 3600 * 1000
	retentionMs                = 180 * 24 * 3600 * 1000

	timerRetryInitialBackoffMs = 1000
	timerRetryMaxBackoffMs     = 30_000
)

type apiError struct {
	status           int
	code             contractv1.ErrorCode
	message          string
	leaseID          string
	leaseState       contractv1.LeaseState
	endReason        contractv1.EndReason
	sessionEndReason contractv1.SessionEndReason
	retryAfterS      int
	fieldErrors      []contractv1.ErrorReplyFieldErrorsElem
}

func (e *apiError) Error() string { return e.message }

type errPolicyPanic struct {
	reason string
}

func (e errPolicyPanic) Error() string { return "policy panic: " + e.reason }

type queuedAlertInfo struct {
	markMs            int64
	foldedNonPausedMs int64
	isPaused          bool
}

type grantedAlertInfo struct {
	alertOriginBootMs int64
	maxHoldMs         int64
}

type writerState struct {
	epoch                   int64
	instanceID              string
	bootID                  string
	startedAtMs             int64
	hasGPU                  bool
	renderMinor             *int
	lastValidMem            memSnapshot
	sessionDeadlines        map[string]int64
	sessionPendingEnd       map[string]contractv1.SessionEndReason
	leaseGrantedBoot        map[string]int64
	leasePublished          map[string][]policy.Reason
	queuedAlerts            map[string]queuedAlertInfo
	grantedAlerts           map[string]grantedAlertInfo
	drainingAlerts          map[string]drainingAlertInfo
	recentMemGrantDeadlines map[string]int64
	hasQueuedLeases         bool
	lastPassNextMs          int64
	gpuLockDelayUntilBoot   int64
	clockAnchorWallMs       int64
	clockAnchorBootMs       int64
	hasRebased              bool
	lastRebaseBootMs        int64
	lastGCBootMs            int64
	metricsClasses          contractv1.MetricsClasses
	metricsAlerts           map[contractv1.Kind]int
	hasLastEventSeq         bool
	lastEventSeq            int64
	cpuCapacity             int
	paused                  map[enum.Class]bool
	switches                []contractv1.SwitchRecord
	sessionHolders          map[string]string

	// Cgroup-mode state owned by the writer goroutine.
	recovering                  bool
	modePrereqsOK               bool
	classSlicesPresent          bool
	dbusReachable               bool
	gpuScanOK                   bool
	hasChargedLeases            bool
	phaseASessionsRenewed       int
	phaseASessionsEnded         int
	phaseALeasesEnded           int
	phaseBDeferredDrains        map[string]phaseBDeferredDrain
	phaseBStoppedUnits          map[string]bool
	phaseBOrphanedUnits         map[string]bool
	preparing                   *activePrep
	prepCleanup                 *prepCleanupHold
	recoveredPrepCharges        map[string]orphanCharge
	orphanCharges               map[string]orphanCharge
	prepWaitCh                  chan writerResp
	prepLaunchedOpID            uint64
	leaseRetryAt                map[string]int64
	leaseMemBaseline            map[string]sliceMemEvents
	leaseCgroupID               map[string]cgroupIdentity
	leaseCountersLost           map[string]bool
	nextGPUScanBootMs           int64
	lastGPUScanGen              uint64
	gpuHolders                  map[gpuHolderKey]trackedGPUHolder
	gpuScan                     contractv1.StatusCapacityGPUScan
	unleasedSlices              map[string]contractv1.UnleasedSlice
	lastReconcileBootMs         int64
	lastPeriodicReinspectBootMs int64
}

func newWriterState() writerState {
	return writerState{
		sessionDeadlines:        make(map[string]int64),
		sessionPendingEnd:       make(map[string]contractv1.SessionEndReason),
		leaseGrantedBoot:        make(map[string]int64),
		leasePublished:          make(map[string][]policy.Reason),
		queuedAlerts:            make(map[string]queuedAlertInfo),
		grantedAlerts:           make(map[string]grantedAlertInfo),
		drainingAlerts:          make(map[string]drainingAlertInfo),
		recentMemGrantDeadlines: make(map[string]int64),
		metricsAlerts:           make(map[contractv1.Kind]int),
		cpuCapacity:             defaultCPUCapacity,
		paused:                  make(map[enum.Class]bool),
		sessionHolders:          make(map[string]string),
		phaseBDeferredDrains:    make(map[string]phaseBDeferredDrain),
		phaseBStoppedUnits:      make(map[string]bool),
		phaseBOrphanedUnits:     make(map[string]bool),
		recoveredPrepCharges:    make(map[string]orphanCharge),
		orphanCharges:           make(map[string]orphanCharge),
		leaseRetryAt:            make(map[string]int64),
		leaseMemBaseline:        make(map[string]sliceMemEvents),
		leaseCgroupID:           make(map[string]cgroupIdentity),
		leaseCountersLost:       make(map[string]bool),
		gpuHolders:              make(map[gpuHolderKey]trackedGPUHolder),
		unleasedSlices:          make(map[string]contractv1.UnleasedSlice),
		gpuScanOK:               true,
		gpuScan: contractv1.StatusCapacityGPUScan{
			ScanScope: contractv1.StatusCapacityGPUScanScanScopeUnavailable,
			Unleased:  []contractv1.UnleasedGPUHolder{},
		},
	}
}

func (ws writerState) clone() writerState {
	cp := ws
	if ws.renderMinor != nil {
		v := *ws.renderMinor
		cp.renderMinor = &v
	}
	if ws.preparing != nil {
		p := *ws.preparing
		cp.preparing = &p
	}
	if ws.prepCleanup != nil {
		pc := *ws.prepCleanup
		cp.prepCleanup = &pc
	}
	cp.recoveredPrepCharges = make(map[string]orphanCharge, len(ws.recoveredPrepCharges))
	for k, v := range ws.recoveredPrepCharges {
		cp.recoveredPrepCharges[k] = v
	}
	cp.orphanCharges = make(map[string]orphanCharge, len(ws.orphanCharges))
	for k, v := range ws.orphanCharges {
		cp.orphanCharges[k] = v
	}
	cp.sessionDeadlines = make(map[string]int64, len(ws.sessionDeadlines))
	for k, v := range ws.sessionDeadlines {
		cp.sessionDeadlines[k] = v
	}
	cp.sessionPendingEnd = make(map[string]contractv1.SessionEndReason, len(ws.sessionPendingEnd))
	for k, v := range ws.sessionPendingEnd {
		cp.sessionPendingEnd[k] = v
	}
	cp.leaseGrantedBoot = make(map[string]int64, len(ws.leaseGrantedBoot))
	for k, v := range ws.leaseGrantedBoot {
		cp.leaseGrantedBoot[k] = v
	}
	cp.leasePublished = make(map[string][]policy.Reason, len(ws.leasePublished))
	for k, v := range ws.leasePublished {
		cp.leasePublished[k] = cloneReasons(v)
	}
	cp.queuedAlerts = make(map[string]queuedAlertInfo, len(ws.queuedAlerts))
	for k, v := range ws.queuedAlerts {
		cp.queuedAlerts[k] = v
	}
	cp.grantedAlerts = make(map[string]grantedAlertInfo, len(ws.grantedAlerts))
	for k, v := range ws.grantedAlerts {
		cp.grantedAlerts[k] = v
	}
	cp.drainingAlerts = make(map[string]drainingAlertInfo, len(ws.drainingAlerts))
	for k, v := range ws.drainingAlerts {
		cp.drainingAlerts[k] = v
	}
	cp.recentMemGrantDeadlines = make(map[string]int64, len(ws.recentMemGrantDeadlines))
	for k, v := range ws.recentMemGrantDeadlines {
		cp.recentMemGrantDeadlines[k] = v
	}
	cp.metricsAlerts = make(map[contractv1.Kind]int, len(ws.metricsAlerts))
	for k, v := range ws.metricsAlerts {
		cp.metricsAlerts[k] = v
	}
	cp.paused = make(map[enum.Class]bool, len(ws.paused))
	for k, v := range ws.paused {
		cp.paused[k] = v
	}
	cp.switches = slices.Clone(ws.switches)
	cp.sessionHolders = make(map[string]string, len(ws.sessionHolders))
	for k, v := range ws.sessionHolders {
		cp.sessionHolders[k] = v
	}
	cp.phaseBDeferredDrains = make(map[string]phaseBDeferredDrain, len(ws.phaseBDeferredDrains))
	for k, v := range ws.phaseBDeferredDrains {
		cp.phaseBDeferredDrains[k] = v
	}
	cp.phaseBStoppedUnits = make(map[string]bool, len(ws.phaseBStoppedUnits))
	for k, v := range ws.phaseBStoppedUnits {
		cp.phaseBStoppedUnits[k] = v
	}
	cp.phaseBOrphanedUnits = make(map[string]bool, len(ws.phaseBOrphanedUnits))
	for k, v := range ws.phaseBOrphanedUnits {
		cp.phaseBOrphanedUnits[k] = v
	}
	cp.leaseRetryAt = make(map[string]int64, len(ws.leaseRetryAt))
	for k, v := range ws.leaseRetryAt {
		cp.leaseRetryAt[k] = v
	}
	cp.leaseMemBaseline = make(map[string]sliceMemEvents, len(ws.leaseMemBaseline))
	for k, v := range ws.leaseMemBaseline {
		cp.leaseMemBaseline[k] = v
	}
	cp.leaseCgroupID = make(map[string]cgroupIdentity, len(ws.leaseCgroupID))
	for k, v := range ws.leaseCgroupID {
		cp.leaseCgroupID[k] = v
	}
	cp.leaseCountersLost = make(map[string]bool, len(ws.leaseCountersLost))
	for k, v := range ws.leaseCountersLost {
		cp.leaseCountersLost[k] = v
	}
	cp.gpuHolders = make(map[gpuHolderKey]trackedGPUHolder, len(ws.gpuHolders))
	for k, v := range ws.gpuHolders {
		cp.gpuHolders[k] = v
	}
	cp.gpuScan = cloneGPUScan(ws.gpuScan)
	cp.unleasedSlices = make(map[string]contractv1.UnleasedSlice, len(ws.unleasedSlices))
	for k, v := range ws.unleasedSlices {
		cp.unleasedSlices[k] = v
	}
	return cp
}

func (ws *writerState) recordEvent(seq int64, kind contractv1.Kind, payload any) {
	if !ws.hasLastEventSeq || seq > ws.lastEventSeq {
		ws.hasLastEventSeq = true
		ws.lastEventSeq = seq
	}
	switch kind {
	case contractv1.KindLeaseGranted, contractv1.KindLeaseTimedOut:
		var cls enum.Class
		switch p := payload.(type) {
		case contractv1.TransitionPayload:
			cls = p.Class
		case *contractv1.TransitionPayload:
			if p != nil {
				cls = p.Class
			}
		}
		if cm := classMetricsPtr(&ws.metricsClasses, cls); cm != nil {
			if kind == contractv1.KindLeaseGranted {
				cm.Granted++
			} else {
				cm.TimedOut++
			}
		}
	default:
	}
	if eventSeverity(kind) != contractv1.SeverityInfo {
		if ws.metricsAlerts == nil {
			ws.metricsAlerts = make(map[contractv1.Kind]int)
		}
		ws.metricsAlerts[kind]++
	}
}

func cloneReasons(rs []policy.Reason) []policy.Reason {
	if len(rs) == 0 {
		return nil
	}
	out := make([]policy.Reason, len(rs))
	for i, r := range rs {
		cp := r
		if r.Resource != nil {
			v := *r.Resource
			cp.Resource = &v
		}
		if r.ShortBy != nil {
			v := *r.ShortBy
			cp.ShortBy = &v
		}
		if r.EtaMs != nil {
			v := *r.EtaMs
			cp.EtaMs = &v
		}
		cp.BlockedBy = slices.Clone(r.BlockedBy)
		out[i] = cp
	}
	return out
}

func sameReasonDigest(a, b []policy.Reason) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Reason != b[i].Reason {
			return false
		}
		if (a[i].Resource == nil) != (b[i].Resource == nil) {
			return false
		}
		if a[i].Resource != nil && *a[i].Resource != *b[i].Resource {
			return false
		}
		if !slices.Equal(a[i].BlockedBy, b[i].BlockedBy) {
			return false
		}
	}
	return true
}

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
	d.refreshAlertsFromData(ctx, tx, ws, activeLeases, waitsByLease, nowBootMs)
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
	// R5-2: metrics counters are kept incrementally in writer memory (rebuilt once in phase A);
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
	recoveredPrepCharges := make(map[string]orphanCharge, len(ws.recoveredPrepCharges))
	for k, v := range ws.recoveredPrepCharges {
		recoveredPrepCharges[k] = v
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
	nextDue, _ := d.nextTimerDeadlineMsFor(ws)

	return &readSnapshot{
		epoch:                   ws.epoch,
		instanceID:              ws.instanceID,
		bootID:                  ws.bootID,
		startedAtMs:             ws.startedAtMs,
		hasGPU:                  ws.hasGPU,
		renderMinor:             renderMinor,
		gpuLockDelayUntilBoot:   ws.gpuLockDelayUntilBoot,
		hasRebased:              ws.hasRebased,
		lastRebaseBootMs:        ws.lastRebaseBootMs,
		recovering:              ws.recovering,
		preparing:               prep,
		prepCleanup:             prepCleanup,
		recoveredPrepCharges:    recoveredPrepCharges,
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
		clockAnchorWallMs:       ws.clockAnchorWallMs,
		clockAnchorBootMs:       ws.clockAnchorBootMs,
		nextDueBootMs:           nextDue,
	}, nil
}

type writerCmdKind int

const (
	cmdSyncDueWork writerCmdKind = iota
	cmdOpenSession
	cmdHeartbeat
	cmdCloseSession
	cmdSubmitLease
	cmdReleaseLease
	cmdConfirmLease
	cmdSetSwitch
	cmdRevokeLease
	cmdApplyPhaseBBatch
	cmdPlanPhaseBOrphans
	cmdApplyPhaseBOrphans
	cmdVerifyPhaseBIdentityBatch
	cmdCommitPhaseB
	cmdFinishPrep
	cmdFinishPrepCleanup
	cmdPrepCleanupAlert
	cmdCheckSliceForStop
	cmdGPUScanResult
	cmdApplyLiveReconcileBatch
	cmdDiscoverLiveOrphansStep
	cmdApplyLiveOrphans
	cmdApplyPeriodicBatch
	cmdSliceRemoved
	cmdWatcherRescan
	cmdCgroupEventsHint
	cmdMemoryEventsHint
)

type writerReq struct {
	ctx  context.Context
	kind writerCmdKind

	// Payload fields per command.
	sessionOpen       contractv1.SessionOpen
	sessionID         string
	secret            string
	sessionClose      contractv1.SessionClose
	leaseRequest      contractv1.LeaseRequest
	leaseID           string
	releaseReq        contractv1.ReleaseRequest
	peerPID           int
	peerPin           *peerPin
	switchSet         contractv1.SwitchSet
	revokeReq         contractv1.RevokeRequest
	expectedTokenHash []byte
	gpuScanRes        gpuScanResultPayload
	phaseBBatch       phaseBBatchHint
	phaseBPlanOrphans phaseBPlanOrphansReq
	phaseBOrphans     phaseBOrphanBatchHint
	phaseBVerifyBatch phaseBVerifyBatchReq
	phaseBCommit      phaseBCommitReq
	prepFinish        prepFinishHint
	prepCleanupDone   prepCleanupDonePayload
	prepCleanupAlert  prepCleanupAlertPayload
	stopCheck         stopCheckReq
	liveBatch         liveReconcileBatchHint
	liveDiscoverStep  liveDiscoverOrphansStepReq
	liveOrphans       liveOrphanBatchHint
	periodicBatch     periodicBatchHint
	sliceRemovedEv    sliceRemovedHint
	watcherRescanGen  uint64
	cgroupEventsEv    cgroupEventsHint
	memoryEventsEv    memoryEventsHint

	resp chan writerResp
}

type writerResp struct {
	status int
	body   any
	apiErr *apiError
	waitCh <-chan writerResp
}

func isExternalHTTPCmd(k writerCmdKind) bool {
	switch k {
	case cmdOpenSession, cmdHeartbeat, cmdCloseSession, cmdSubmitLease,
		cmdReleaseLease, cmdConfirmLease, cmdSetSwitch, cmdRevokeLease:
		return true
	default:
		return false
	}
}

// readMemInWriter samples /proc/meminfo synchronously inside the writer turn (D-097).
// On read error it retains the last total for capacity reporting and treats available memory
// as zero so new memory grants fail closed until meminfo is readable again (0018 #7).
func (d *Daemon) readMemInWriter() memSnapshot {
	if m, err := readMemInfo(d.opts.ProcFS); err == nil && m.totalMiB > 0 {
		d.ws.lastValidMem = m
		return m
	}
	return memSnapshot{
		totalMiB: d.ws.lastValidMem.totalMiB,
		availMiB: 0,
	}
}

func (d *Daemon) sendWriter(ctx context.Context, req writerReq) writerResp {
	if d.isStopping() {
		return writerResp{apiErr: &apiError{status: http.StatusServiceUnavailable, code: contractv1.ErrorCodeDaemonRecovering, message: "daemon stopping", retryAfterS: 1}}
	}
	// Step-4 pinned rule 4: drain pending watcher events through eventWorkerLoop before mutating HTTP calls.
	if isExternalHTTPCmd(req.kind) && d.cfg.Mode == contractv1.ModeCgroup && d.opts.Watcher != nil {
		if err := d.syncHostEvents(ctx); err != nil {
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "request canceled"}}
		}
	}

	req.ctx = ctx
	req.resp = make(chan writerResp, 1)
	select {
	case d.cmdCh <- req:
		if d.onCmdQueued != nil {
			d.onCmdQueued()
		}
	case <-d.stopCh:
		return writerResp{apiErr: &apiError{status: http.StatusServiceUnavailable, code: contractv1.ErrorCodeDaemonRecovering, message: "daemon stopping", retryAfterS: 1}}
	case <-ctx.Done():
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "request canceled"}}
	}
	// Once queued to the writer, never answer daemon_recovering: only the committed result or internal.
	var res writerResp
	select {
	case res = <-req.resp:
	case <-d.writerDone:
		select {
		case res = <-req.resp:
		default:
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "daemon stopping"}}
		}
	case <-ctx.Done():
		select {
		case res = <-req.resp:
		default:
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "request canceled"}}
		}
	}
	if res.waitCh == nil {
		return res
	}
	// Wait outside the writer for the preparation's committed outcome (pinned rule 3).
	select {
	case finalRes := <-res.waitCh:
		return finalRes
	case <-d.writerDone:
		select {
		case finalRes := <-res.waitCh:
			return finalRes
		default:
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "daemon stopping"}}
		}
	case <-ctx.Done():
		select {
		case finalRes := <-res.waitCh:
			return finalRes
		default:
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "request canceled"}}
		}
	}
}

// runPhaseA commits reclaim phase A in a single store.Write transaction (ADR-0001 §8).
// Decision-relevant meminfo and cgroupfs facts are sampled synchronously in this turn (D-097, 0018).
func (d *Daemon) runPhaseA(ctx context.Context, bootID string, peerProbe peerProbeResult) (hostFacts, error) {
	facts, err := readPhaseAHostFacts(d.cfg.Mode, bootID, d.opts.ProcFS, d.opts.DevFS, d.opts.CgroupFS)
	if err != nil {
		return hostFacts{}, err
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	// Draw all OS entropy outside the write transaction (R4-22).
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
	ws.hasGPU = facts.hasGPU
	if facts.renderMinor != nil {
		v := *facts.renderMinor
		ws.renderMinor = &v
	}
	ws.lastValidMem = mem
	ws.clockAnchorWallMs = nowWallMs
	ws.clockAnchorBootMs = nowBootMs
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
				// R4-1: restore GPU lock-delay boot deadline on same-boot restart before the first pass.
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
			// Reset (new boot or manager restarted): GPU lock delay treated as elapsed (R4-1);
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
					Tenant:    enum.Tenant(s.Tenant),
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
					Tenant:         enum.Tenant(l.Tenant),
					EndReason:      string(enum.EndReasonHostReboot),
					WaitedMs:       &waited,
					WaitMsByReason: &wm,
				}); err != nil {
					return err
				}
				leasesEnded++
			}

			// Charged leases end expired(host_reboot) with reset receipts (ADR-0001 §13, S-13, FR-61).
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
					UPDATE leases SET state = 'expired', end_reason = 'host_reboot', ended_at_ms = ?, rev = rev + 1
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
					Tenant:         enum.Tenant(l.Tenant),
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
					// Review 0016 #3 / 0018: never revive or overwrite a committed pending_end_reason across restart.
					ws.sessionPendingEnd[s.ID] = contractv1.SessionEndReason(s.PendingEndReason.String)
					continue
				}
				if s.BindPeer != 0 && peerProbe.deadSessions[s.ID] {
					if d.cfg.Mode == contractv1.ModeCgroup {
						// D-095, D-097: persist pending_end_reason='peer_exited' in Phase A and defer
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
						Tenant:    enum.Tenant(s.Tenant),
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
					// R4-2: restore persisted boot-clock grant mark on same boot (unaffected by wall steps).
					if l.GrantedBootMs.Valid {
						ws.leaseGrantedBoot[l.ID] = l.GrantedBootMs.Int64
					} else {
						heldWall := max(int64(0), nowWallMs-l.GrantedAtMs.Int64)
						ws.leaseGrantedBoot[l.ID] = max(int64(0), nowBootMs-heldWall)
					}
					// Review 0013 principle 2: restore persisted cgroup recovery facts from DB.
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
					// Keep hold_overdue and lease_zombie alert rearming separate from usage accounting (ADR-0001 §2, R4-2).
					if contractv1.LeaseState(l.State) == contractv1.LeaseStateGranted && l.MaxHoldS.Valid && !l.HoldOverdueAlertedAtMs.Valid {
						heldWall := max(int64(0), nowWallMs-l.GrantedAtMs.Int64)
						ws.grantedAlerts[l.ID] = grantedAlertInfo{
							alertOriginBootMs: nowBootMs - heldWall,
							maxHoldMs:         l.MaxHoldS.Int64 * 1000,
						}
					}
					if contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining && !l.ZombieAlertedAtMs.Valid {
						drainAtMs := loadDrainingStartWallMs(ctx, tx, l.ID, l.GrantedAtMs.Int64)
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

			// Review 0013 principle 1: restore persisted orphan slices and their capacity charges on same boot.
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
				// Review 0014 principle 2: restore persisted slice_preparations charges on same boot
				// so /status, /metrics, and the scheduler count them while phase B is waiting.
				persistedPreps, err := q.ListSlicePreparations(ctx)
				if err != nil {
					return err
				}
				for _, p := range persistedPreps {
					pl, lerr := q.GetLeaseByID(ctx, p.LeaseID)
					if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
						return lerr
					}
					if lerr == nil {
						ws.recoveredPrepCharges[p.Unit] = orphanCharge{
							leaseID:   pl.ID,
							seq:       pl.Seq,
							sliceName: p.Unit,
							need:      needFromLease(pl),
						}
					}
				}
			}

			// Fold crash interval under daemon_recovering via policy.Recover (ADR-0001 §5.4, S-14).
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

			// Run first pass after phase A if any queued leases exist (respecting restored gpuLockDelayUntilBoot, R4-1).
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

		// R5-2: rebuild incremental metrics counters once in phase A from the current epoch's events.
		if err := rebuildMetricsSinceStartTx(ctx, tx, &ws); err != nil {
			return err
		}
		// Abort before commit if Stop canceled startup concurrently (R4-4).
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

func loadDrainingStartWallMs(ctx context.Context, tx store.Tx, leaseID string, fallbackMs int64) int64 {
	var atMs int64
	err := tx.QueryRowContext(ctx, `
		SELECT at_ms FROM events
		WHERE lease_id = ? AND kind = 'lease_draining'
		ORDER BY seq DESC LIMIT 1`, leaseID).Scan(&atMs)
	if err != nil {
		return fallbackMs
	}
	return atMs
}

func (d *Daemon) writerLoop() {
	defer close(d.writerDone)

	var timer clock.Timer
	var timerCh <-chan struct{}
	var retryBackoffMs int64
	var retryAtBootMs int64
	var gpuScanInFlight bool

	setRetry := func(backoffMs, atMs int64) {
		retryBackoffMs = backoffMs
		retryAtBootMs = atMs
		d.retryAtBootMs.Store(atMs)
	}

	drainOnStop := func() {
		for {
			select {
			case req := <-d.cmdCh:
				req.resp <- writerResp{apiErr: &apiError{
					status:  http.StatusInternalServerError,
					code:    contractv1.ErrorCodeInternal,
					message: "daemon stopping",
				}}
			default:
				return
			}
		}
	}

	rearm := func() {
		if timer != nil {
			timer.Stop()
			timer = nil
			timerCh = nil
		}
		if d.hasPanicFailure() {
			return
		}
		nowBootMs := d.opts.Clock.Boot().Milliseconds()
		var targetMs int64
		if retryAtBootMs > 0 {
			// R4-5: failed due work retries on bounded injected-clock backoff; never disarm the timer.
			targetMs = retryAtBootMs
		} else {
			nextMs, ok := d.nextTimerDeadlineMsForLoop(&d.ws, gpuScanInFlight)
			if !ok {
				return
			}
			targetMs = max(nextMs, nowBootMs)
		}
		timer = d.opts.Clock.TimerAt(time.Duration(targetMs) * time.Millisecond)
		timerCh = timer.C()
	}

	bumpBackoff := func() {
		if d.hasPanicFailure() || d.lifeCtx.Err() != nil {
			setRetry(0, 0)
			return
		}
		nextBackoff := int64(timerRetryInitialBackoffMs)
		if retryBackoffMs > 0 {
			nextBackoff = min(retryBackoffMs*2, timerRetryMaxBackoffMs)
		}
		setRetry(nextBackoff, d.opts.Clock.Boot().Milliseconds()+nextBackoff)
	}

	rearm()
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		d.phaseBDirCursor.close()
		d.liveDirCursor.close()
	}()

	for {
		if d.isStopping() {
			drainOnStop()
			return
		}
		select {
		case <-d.stopCh:
			drainOnStop()
			return
		case <-timerCh:
			timer = nil
			timerCh = nil
			// Dispatch slow /proc/*/fd GPU scans to gpuScanWorkerLoop so they never block due work;
			// run non-GPU due work (including synchronous cgroupfs/meminfo reads per D-097) on the writer.
			nowBootMs := d.opts.Clock.Boot().Milliseconds()
			nowWallMs := d.opts.Clock.Wall().UnixMilli()
			if d.cfg.Mode == contractv1.ModeCgroup && d.ws.hasGPU && !gpuScanInFlight &&
				d.ws.nextGPUScanBootMs > 0 && nowBootMs >= d.ws.nextGPUScanBootMs {
				select {
				case d.gpuScanWorkCh <- struct{}{}:
					gpuScanInFlight = true
				default:
					gpuScanInFlight = true
				}
			}
			periodicDue := d.cfg.Mode == contractv1.ModeCgroup && !d.ws.recovering && d.ws.hasChargedLeases &&
				nowBootMs-d.ws.lastPeriodicReinspectBootMs >= periodicReinspectIntervalMs
			reconcileDue := d.cfg.Mode == contractv1.ModeCgroup && !d.ws.recovering &&
				nowBootMs-d.ws.lastReconcileBootMs >= liveReconcileIntervalMs
			if retryAtBootMs > 0 || periodicDue || reconcileDue || d.hasNonGPUDueWork(nowBootMs, nowWallMs) {
				err := d.runDueWorkIfNeeded(d.lifeCtx)
				if d.isStopping() {
					drainOnStop()
					return
				}
				if err != nil {
					if d.lifeCtx.Err() == nil {
						bumpBackoff()
					}
				} else if !d.hasPendingInvalidations() {
					setRetry(0, 0)
				}
			}
			rearm()
		case req := <-d.cmdCh:
			if req.kind == cmdGPUScanResult {
				gpuScanInFlight = false
			}
			if req.kind == cmdSyncDueWork {
				if retryAtBootMs > 0 && d.opts.Clock.Boot().Milliseconds() < retryAtBootMs {
					req.resp <- writerResp{status: http.StatusOK}
					rearm()
					continue
				}
			}
			res := d.handleWriterCmd(req)
			// Preparation and cleanup are one-shot worker completions. If one
			// cannot be recorded, restart from durable state before admitting work.
			if res.apiErr != nil && !d.isStopping() && (req.kind == cmdFinishPrep || req.kind == cmdFinishPrepCleanup) {
				d.triggerFatal(fmt.Errorf("daemon: failed to record preparation or cleanup: %w", res.apiErr))
			}
			if d.isStopping() {
				req.resp <- res
				drainOnStop()
				return
			}
			isInternalErr := res.apiErr != nil && res.apiErr.code == contractv1.ErrorCodeInternal
			ctxCanceled := req.ctx != nil && req.ctx.Err() != nil
			switch req.kind {
			case cmdSyncDueWork, cmdGPUScanResult, cmdCgroupEventsHint, cmdMemoryEventsHint,
				cmdSliceRemoved, cmdWatcherRescan, cmdApplyPeriodicBatch, cmdFinishPrep, cmdFinishPrepCleanup, cmdPrepCleanupAlert:
				if isInternalErr {
					if !ctxCanceled {
						bumpBackoff()
					}
				} else if !d.hasPendingInvalidations() {
					setRetry(0, 0)
				}
			default:
				if !isInternalErr && !d.hasPendingInvalidations() {
					setRetry(0, 0)
				}
			}
			req.resp <- res
			rearm()
		}
	}
}

func (d *Daemon) hasPendingInvalidations() bool {
	return len(d.pendingDBInvalidations()) > 0
}

func (d *Daemon) nextTimerDeadlineMsFor(ws *writerState) (int64, bool) {
	return d.nextTimerDeadlineMsForLoop(ws, false)
}

func (d *Daemon) nextTimerDeadlineMsForLoop(ws *writerState, skipGPUScan bool) (int64, bool) {
	if d.hasPendingInvalidations() {
		return 1, true
	}
	var minMs int64
	setMin := func(v int64) {
		if v <= 0 {
			return
		}
		if minMs == 0 || v < minMs {
			minMs = v
		}
	}
	if d.cfg.Mode != contractv1.ModeCgroup || !ws.recovering {
		if len(ws.sessionPendingEnd) > 0 {
			return 1, true
		}
		for _, dl := range ws.sessionDeadlines {
			setMin(dl)
		}
	}
	if ws.hasQueuedLeases {
		for _, dl := range ws.recentMemGrantDeadlines {
			setMin(dl)
		}
	}
	setMin(ws.lastPassNextMs)
	setMin(ws.gpuLockDelayUntilBoot)
	for _, rt := range ws.leaseRetryAt {
		setMin(rt)
	}

	waitAlertMs := int64(d.cfg.WaitAlertS) * 1000
	for _, qa := range ws.queuedAlerts {
		if qa.isPaused {
			continue
		}
		rem := max(int64(0), waitAlertMs-qa.foldedNonPausedMs)
		setMin(qa.markMs + rem)
	}
	for _, ga := range ws.grantedAlerts {
		setMin(ga.alertOriginBootMs + ga.maxHoldMs)
	}
	drainAlertMs := int64(d.cfg.DrainAlertS) * 1000
	for _, da := range ws.drainingAlerts {
		setMin(da.alertOriginBootMs + drainAlertMs)
	}
	if d.cfg.Mode == contractv1.ModeCgroup {
		if !skipGPUScan && ws.hasGPU && ws.nextGPUScanBootMs > 0 {
			setMin(ws.nextGPUScanBootMs)
		}
		if !ws.recovering && ws.hasChargedLeases {
			setMin(ws.lastPeriodicReinspectBootMs + periodicReinspectIntervalMs)
		}
		if !ws.recovering && ws.lastReconcileBootMs >= 0 {
			setMin(ws.lastReconcileBootMs + liveReconcileIntervalMs)
		}
	}
	if ws.lastGCBootMs > 0 {
		setMin(ws.lastGCBootMs + gcIntervalMs)
	}
	return minMs, minMs > 0
}

func (d *Daemon) hasDueWork(nowBootMs, nowWallMs int64) bool {
	if d.hasNonPeriodicDueWork(nowBootMs, nowWallMs) {
		return true
	}
	if d.cfg.Mode == contractv1.ModeCgroup {
		if !d.ws.recovering && d.ws.hasChargedLeases && nowBootMs-d.ws.lastPeriodicReinspectBootMs >= periodicReinspectIntervalMs {
			return true
		}
		if !d.ws.recovering && nowBootMs-d.ws.lastReconcileBootMs >= liveReconcileIntervalMs {
			return true
		}
	}
	return false
}

func (d *Daemon) runDueWorkIfNeeded(ctx context.Context) error {
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	if !d.hasDueWork(nowBootMs, nowWallMs) {
		return nil
	}

	// 10-minute live reconcile trigger (cgroup mode, no DB write needed here).
	if d.cfg.Mode == contractv1.ModeCgroup && !d.ws.recovering && nowBootMs-d.ws.lastReconcileBootMs >= liveReconcileIntervalMs {
		d.ws.lastReconcileBootMs = nowBootMs
		d.publishSnapshotNoTx()
		d.triggerReconcile()
		if !d.hasDueWork(nowBootMs, nowWallMs) {
			return nil
		}
	}

	periodicDue := d.cfg.Mode == contractv1.ModeCgroup && !d.ws.recovering && d.ws.hasChargedLeases &&
		nowBootMs-d.ws.lastPeriodicReinspectBootMs >= periodicReinspectIntervalMs

	// Check if ONLY periodic reinspect was due (no DB write needed here).
	if !d.hasNonPeriodicDueWork(nowBootMs, nowWallMs) {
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
	var committedSnap *readSnapshot

	err = d.storeWrite(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)

		// 0. Retry any pending verified_epoch invalidations from earlier failed writes (R6-3).
		for _, lid := range pendingInvals {
			if _, err := tx.ExecContext(ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, lid); err != nil {
				return err
			}
		}

		// 1. Clock divergence check (ADR-0001 §2 Clock, S-10).
		expectedWall := next.clockAnchorWallMs + (nowBootMs - next.clockAnchorBootMs)
		div := nowWallMs - expectedWall
		if div > clockDivergenceThresholdMs || div < -clockDivergenceThresholdMs {
			if err := insertEventTx(ctx, tx, idSrc, &next, nowWallMs, contractv1.KindClockRebased, nil, nil, contractv1.ClockPayload{
				WallMinusMonoMs: int(div),
			}); err != nil {
				return err
			}
			next.clockAnchorWallMs = nowWallMs
			next.clockAnchorBootMs = nowBootMs
			next.hasRebased = true
			next.lastRebaseBootMs = nowBootMs
		}

		needPass := false
		lockDelayChanged := false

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
				Tenant:    enum.Tenant(sessRow.Tenant),
				Holder:    contractv1.Label(sessRow.Holder),
				TTLS:      int(sessRow.TtlS),
				BindPeer:  sessRow.BindPeer != 0,
				EndReason: &er,
			}); err != nil {
				return err
			}
			delete(next.sessionDeadlines, es.id)
			delete(next.sessionPendingEnd, es.id)

			// End active leases of this session.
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
						sn := leaseSliceName(enum.Class(l.Class), l.ID)
						obs := d.observeSliceForReleaseInWriter(sn)
						// R6-1, D-097: Fail closed on populated or unknown cgroup.events.
						switch obs.pop {
						case popPopulated, popUnknown:
							if obs.identityReplaced || (obs.cgID.valid && next.leaseCgroupID[l.ID].replacedBy(obs.cgID)) {
								next.leaseCountersLost[l.ID] = true
								if err := persistLeaseCountersLostTx(ctx, tx, l.ID); err != nil {
									return err
								}
							}
							if err := d.transitionToDrainingTx(ctx, tx, idSrc, &next, l, enum.EndReasonSessionExpired, nil, nowBootMs, nowWallMs); err != nil {
								return err
							}
						case popEmpty:
							if err := d.endGrantedLeaseWithObservationTx(ctx, tx, idSrc, &next, l, contractv1.LeaseStateExpired, enum.EndReasonSessionExpired, nil, obs, true, nowBootMs, nowWallMs); err != nil {
								return err
							}
							toStop = append(toStop, cleanupReq{sliceName: sn})
							needPass = true
						case popAbsent:
							if err := d.endGrantedLeaseWithObservationTx(ctx, tx, idSrc, &next, l, contractv1.LeaseStateExpired, enum.EndReasonSessionExpired, nil, obs, true, nowBootMs, nowWallMs); err != nil {
								return err
							}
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

		// R4-1: persist GPU lock-delay boot deadline atomically in daemon_starts alongside boot_id.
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

		// 4. Scheduled pass (timeouts, lock delay, D-076 memory lag expiry, or prep retry backoff).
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
		// R6-13: Consume due retry marks once so they cannot spin indefinitely.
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

		// 6. Retention GC (ADR-0001 §14, README rule 9).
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
	d.broadcast()
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	if periodicDue && d.ws.hasChargedLeases {
		d.triggerPeriodicReinspect()
	}
	d.launchPrepIfPending()
	return nil
}

func (d *Daemon) hasNonPeriodicDueWork(nowBootMs, nowWallMs int64) bool {
	if d.hasPendingInvalidations() {
		return true
	}
	expectedWall := d.ws.clockAnchorWallMs + (nowBootMs - d.ws.clockAnchorBootMs)
	div := nowWallMs - expectedWall
	if div > clockDivergenceThresholdMs || div < -clockDivergenceThresholdMs {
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
	return nowBootMs-d.ws.lastGCBootMs >= gcIntervalMs
}

func (d *Daemon) hasNonGPUDueWork(nowBootMs, nowWallMs int64) bool {
	return d.hasNonPeriodicDueWork(nowBootMs, nowWallMs)
}

func (d *Daemon) isSessionDeadlineElapsed(sid string, nowBootMs int64) bool {
	if _, ok := d.ws.sessionPendingEnd[sid]; ok {
		return true
	}
	dl, ok := d.ws.sessionDeadlines[sid]
	return ok && dl <= nowBootMs
}

// persistPendingSessionExpiry durably records sessions.pending_end_reason before returning 410
// while recovery gates committing the terminal session expiry (review 0016 #3, D-097).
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

func (d *Daemon) handleWriterCmd(req writerReq) (resp writerResp) {
	defer func() {
		if r := recover(); r != nil {
			d.setPanicFailure(fmt.Sprint(r))
			resp = writerResp{apiErr: &apiError{
				status:  http.StatusInternalServerError,
				code:    contractv1.ErrorCodeInternal,
				message: "internal writer error",
			}}
		}
	}()

	// Event-worker hints and batched inspection workers apply directly without blocking on unrelated due work.
	switch req.kind {
	case cmdSliceRemoved:
		return d.handleSliceRemovedCmd(req)
	case cmdWatcherRescan:
		return d.handleWatcherRescanCmd(req)
	case cmdCgroupEventsHint:
		return d.handleCgroupEventsHint(req)
	case cmdMemoryEventsHint:
		return d.handleMemoryEventsHint(req)
	case cmdPrepCleanupAlert:
		return d.handlePrepCleanupAlert(req)
	case cmdCheckSliceForStop:
		return d.handleCheckSliceForStop(req)
	case cmdGPUScanResult:
		return d.handleGPUScanResult(req)
	case cmdApplyPhaseBBatch:
		return d.handleApplyPhaseBBatch(req)
	case cmdPlanPhaseBOrphans:
		return d.handlePlanPhaseBOrphans(req)
	case cmdApplyPhaseBOrphans:
		return d.handleApplyPhaseBOrphans(req)
	case cmdVerifyPhaseBIdentityBatch:
		return d.handleVerifyPhaseBIdentityBatch(req)
	case cmdApplyLiveReconcileBatch:
		return d.handleApplyLiveReconcileBatch(req)
	case cmdDiscoverLiveOrphansStep:
		return d.handleDiscoverLiveOrphansStep(req)
	case cmdApplyLiveOrphans:
		return d.handleApplyLiveOrphans(req)
	case cmdApplyPeriodicBatch:
		return d.handleApplyPeriodicBatch(req)
	default:
	}

	// R6-12: Worker completion callbacks (Phase B commit, prep finish, cleanup finish)
	// run due work first, same as external commands. When nothing is due (e.g. S-4),
	// runDueWorkIfNeeded performs zero SQLite writes.
	// R7-1: Respect the due-work retry backoff on internal worker callbacks so a failing DB
	// does not trigger redundant due-work commits on every worker notification.
	skipDueForBackoff := false
	if !isExternalHTTPCmd(req.kind) && req.kind != cmdSyncDueWork {
		if retryAt := d.retryAtBootMs.Load(); retryAt > 0 && d.opts.Clock.Boot().Milliseconds() < retryAt {
			skipDueForBackoff = true
		}
	}
	if !skipDueForBackoff {
		if err := d.runDueWorkIfNeeded(req.ctx); err != nil {
			return writerResp{apiErr: &apiError{
				status:  http.StatusInternalServerError,
				code:    contractv1.ErrorCodeInternal,
				message: "internal database error",
			}}
		}
	}

	switch req.kind {
	case cmdSyncDueWork:
		return writerResp{status: http.StatusOK}
	case cmdCommitPhaseB:
		return d.handleCommitPhaseB(req)
	case cmdFinishPrep:
		return d.handleFinishPrep(req)
	case cmdFinishPrepCleanup:
		return d.handleFinishPrepCleanup(req)
	case cmdOpenSession:
		return d.handleOpenSession(req)
	case cmdHeartbeat:
		return d.handleHeartbeat(req)
	case cmdCloseSession:
		return d.handleCloseSession(req)
	case cmdSubmitLease:
		return d.handleSubmitLease(req)
	case cmdReleaseLease:
		return d.handleReleaseLease(req)
	case cmdConfirmLease:
		return d.handleConfirmLease(req)
	case cmdSetSwitch:
		return d.handleSetSwitch(req)
	case cmdRevokeLease:
		return d.handleRevokeLease(req)
	default:
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "unknown command"}}
	}
}

func (d *Daemon) handleOpenSession(req writerReq) writerResp {
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	in := req.sessionOpen
	if in.BindPeer {
		// R4-11: bind_peer is rejected until step 5.
		return writerResp{apiErr: &apiError{
			status:      http.StatusBadRequest,
			code:        contractv1.ErrorCodeInvalidRequest,
			message:     "bind_peer is not supported in this version",
			fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/bind_peer", Keyword: "unsupported"}},
		}}
	}
	if in.TTLS == 0 {
		in.TTLS = 60
	}
	if in.Tenant != enum.TenantAdhoc {
		// R4-12: compare fixed-size 32-byte SHA-256 digests with ConstantTimeCompare.
		if in.TenantToken == nil || len(req.expectedTokenHash) != sha256.Size ||
			subtle.ConstantTimeCompare(hashSecret(string(*in.TenantToken)), req.expectedTokenHash) != 1 {
			return writerResp{apiErr: &apiError{status: http.StatusUnauthorized, code: contractv1.ErrorCodeUnauthorized, message: "invalid tenant token"}}
		}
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
			BindPeer:          0,
			PeerPid:           sql.NullInt64{},
			PeerStartTicks:    sql.NullInt64{},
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
			BindPeer: false,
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
	// Review 0015 item 2, 0016 #3: elapsed deadlines are final — persist pending_end_reason before
	// returning 410 ttl_elapsed so a crash or restart cannot revive the session via FR-60.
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
	// Recovery gate (review 0014): no terminal transition before phase B commits.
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
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(req.ctx, `
			UPDATE sessions SET state = 'closed', end_reason = 'client_close', pending_end_reason = NULL, ended_at_ms = ?
			WHERE id = ? AND state = 'active'`, nowWallMs, sessRow.ID); err != nil {
			return err
		}
		er := contractv1.SessionEndReasonClientClose
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindSessionClosed, nil, &sessRow.ID, contractv1.SessionPayload{
			Tenant:    enum.Tenant(sessRow.Tenant),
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
		for _, l := range sessLeases {
			switch contractv1.LeaseState(l.State) {
			case contractv1.LeaseStateQueued:
				if err := d.endQueuedLeaseTx(req.ctx, tx, idSrc, &next, l, contractv1.LeaseStateCancelled, enum.EndReasonSessionClosed, &oc, nowBootMs, nowWallMs); err != nil {
					return err
				}
				freed = true
			case contractv1.LeaseStateGranted:
				if d.cfg.Mode == contractv1.ModeCgroup {
					sn := leaseSliceName(enum.Class(l.Class), l.ID)
					obs := d.observeSliceForReleaseInWriter(sn)
					// R6-1, D-097: Fail closed on populated or unknown cgroup.events.
					switch obs.pop {
					case popPopulated, popUnknown:
						if obs.identityReplaced || (obs.cgID.valid && next.leaseCgroupID[l.ID].replacedBy(obs.cgID)) {
							next.leaseCountersLost[l.ID] = true
							if err := persistLeaseCountersLostTx(req.ctx, tx, l.ID); err != nil {
								return err
							}
						}
						if err := d.transitionToDrainingTx(req.ctx, tx, idSrc, &next, l, enum.EndReasonSessionClosed, &oc, nowBootMs, nowWallMs); err != nil {
							return err
						}
					case popEmpty:
						if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, l, contractv1.LeaseStateReleased, enum.EndReasonSessionClosed, &oc, obs, true, nowBootMs, nowWallMs); err != nil {
							return err
						}
						toStop = append(toStop, cleanupReq{sliceName: sn})
						freed = true
					case popAbsent:
						if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, l, contractv1.LeaseStateReleased, enum.EndReasonSessionClosed, &oc, obs, true, nowBootMs, nowWallMs); err != nil {
							return err
						}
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
	d.broadcast()
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: view}
}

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

	// Authenticate session and check replay in a single read-only transaction (README rule 2).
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
			Tenant: enum.Tenant(sessRow.Tenant),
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
				Tenant:         enum.Tenant(sessRow.Tenant),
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
			Tenant:    enum.Tenant(sessRow.Tenant),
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

func (d *Daemon) handleReleaseLease(req writerReq) writerResp {
	// Recovery gate (review 0014): no terminal transition before phase B commits.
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

	// Read current lease state first so replays and errors commit nothing (README rule 2).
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
			// R6-1, D-097: Fail closed on populated or unknown cgroup.events (keep capacity held as draining).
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
			// 1. Pinned peer placement check synchronously inside the writer turn (D-097, R6-16, S-2d).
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
			// 2. Slice verification check (ADR-0001 §7.2 V-13, S-9, S-15, R6-3, R6-4): unverified slice answers 503 with NO event.
			if !leaseRow.VerifiedEpoch.Valid || leaseRow.VerifiedEpoch.Int64 != d.ws.epoch || d.isConfirmBlockedInMem(leaseRow.ID) {
				return writerResp{apiErr: &apiError{
					status:      http.StatusServiceUnavailable,
					code:        contractv1.ErrorCodeDaemonRecovering,
					message:     "lease slice not yet verified in this daemon start",
					retryAfterS: 1,
				}}
			}
			// 3. Live directory identity check: reject confirm if the slice was removed or replaced since verification.
			cgNow, cgErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
			if cgErr != nil || !cgNow.valid || (d.ws.leaseCgroupID[leaseRow.ID].valid && d.ws.leaseCgroupID[leaseRow.ID].replacedBy(cgNow)) {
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

func (d *Daemon) handleSetSwitch(req writerReq) writerResp {
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()

	next := d.ws.clone()
	var rec contractv1.SwitchRecord
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		var noteNull sql.NullString
		var noteAny any
		if req.switchSet.Note != nil {
			noteNull = sql.NullString{String: string(*req.switchSet.Note), Valid: true}
			noteAny = string(*req.switchSet.Note)
		}
		seq, err := q.InsertSwitch(req.ctx, store.InsertSwitchParams{
			Key:        string(req.switchSet.Key),
			Value:      int64(req.switchSet.Value),
			Actor:      string(req.switchSet.Actor),
			ReasonCode: string(req.switchSet.ReasonCode),
			Note:       noteNull,
			AtMs:       nowWallMs,
		})
		if err != nil {
			return err
		}
		swSeq := contractv1.SwitchSeq(seq)
		rec = contractv1.SwitchRecord{
			Source:     contractv1.SwitchRecordSourceRow,
			SwitchSeq:  &swSeq,
			Key:        req.switchSet.Key,
			Value:      req.switchSet.Value,
			Actor:      string(req.switchSet.Actor),
			ReasonCode: string(req.switchSet.ReasonCode),
			Note:       noteAny,
			At:         tsFromMs(nowWallMs),
		}
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindSwitchChanged, nil, nil, rec); err != nil {
			return err
		}
		cpuCap, paused, switchRecs, err := loadSwitchState(req.ctx, tx)
		if err != nil {
			return err
		}
		next.cpuCapacity = cpuCap
		next.paused = paused
		next.switches = switchRecs
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to set switch"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: rec}
}

func (d *Daemon) handleRevokeLease(req writerReq) writerResp {
	// Recovery gate (review 0014): no terminal transition before phase B commits.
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

	var revokeObs terminalObs
	if d.cfg.Mode == contractv1.ModeCgroup && contractv1.LeaseState(leaseRow.State) == contractv1.LeaseStateDraining {
		sliceName := leaseSliceName(enum.Class(leaseRow.Class), leaseRow.ID)
		revokeObs = d.observeSliceForRevokeInWriter(sliceName)
	}

	next := d.ws.clone()
	var view contractv1.LeaseView
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		switch contractv1.LeaseState(leaseRow.State) {
		case contractv1.LeaseStateQueued:
			if err := d.endQueuedLeaseTx(req.ctx, tx, idSrc, &next, leaseRow, contractv1.LeaseStateRevoked, enum.EndReasonOperatorRevoke, nil, nowBootMs, nowWallMs); err != nil {
				return err
			}
		case contractv1.LeaseStateDraining:
			if d.cfg.Mode == contractv1.ModeCgroup {
				if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, leaseRow, contractv1.LeaseStateRevoked, enum.EndReasonOperatorRevoke, nil, revokeObs, false, nowBootMs, nowWallMs); err != nil {
					return err
				}
			} else {
				if err := d.endGrantedLeaseTx(req.ctx, tx, idSrc, &next, leaseRow, contractv1.LeaseStateRevoked, enum.EndReasonOperatorRevoke, nil, nowBootMs, nowWallMs); err != nil {
					return err
				}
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
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: view}
}

// pruneLeaseWriterState removes all per-lease tracking entries from ws at terminal commit (R7-9).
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
		Tenant:         enum.Tenant(l.Tenant),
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
		UPDATE leases SET state = ?, end_reason = ?, outcome = ?, ended_at_ms = ?, rev = rev + 1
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
		Tenant:         enum.Tenant(l.Tenant),
		EndReason:      string(endReason),
		Outcome:        outcome,
		WaitedMs:       &waited,
		WaitMsByReason: &wm,
		Usage:          usage,
	})
}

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
		// R4-3: persist the complete final WaitStatus in the timeout transaction so terminal views are identical across restarts.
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

		// Emit lease_wait_changed when no prior wait event exists or the digest changed (README rule 12).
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
			Tenant:         enum.Tenant(l.Tenant),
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
		// R4-2: persist granted_boot_ms with the grant.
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
			Tenant:         enum.Tenant(l.Tenant),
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
) {
	prevGrantedAlerts := ws.grantedAlerts
	prevDrainingAlerts := ws.drainingAlerts
	hadCharged := ws.hasChargedLeases
	ws.queuedAlerts = make(map[string]queuedAlertInfo)
	ws.grantedAlerts = make(map[string]grantedAlertInfo)
	ws.drainingAlerts = make(map[string]drainingAlertInfo)
	ws.recentMemGrantDeadlines = make(map[string]int64)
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
			if l.ZombieAlertedAtMs.Valid {
				continue
			}
			if existing, ok := prevDrainingAlerts[l.ID]; ok {
				ws.drainingAlerts[l.ID] = existing
			} else {
				drainAtMs := loadDrainingStartWallMs(ctx, tx, l.ID, l.GrantedAtMs.Int64)
				ws.drainingAlerts[l.ID] = drainingAlertInfo{
					alertOriginBootMs: nowBootMs,
					drainStartWallMs:  drainAtMs,
				}
			}
		default:
		}
	}
	if !hadCharged && ws.hasChargedLeases {
		// Start the 10 s periodic re-inspection window from when the first charged lease appears.
		ws.lastPeriodicReinspectBootMs = nowBootMs
	}
}

func runRetentionGCTx(ctx context.Context, tx store.Tx, cutoffMs int64, ws *writerState) error {
	// Phase B identifies terminal lease rows that still own capacity. Keep
	// those rows and their receipts until a later GC after confirmed cleanup.
	if ws.recovering {
		return nil
	}
	protected := make([]int64, 0, len(ws.orphanCharges)+len(ws.recoveredPrepCharges)+2)
	for _, charge := range ws.orphanCharges {
		protected = append(protected, charge.seq)
	}
	for _, charge := range ws.recoveredPrepCharges {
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

func (d *Daemon) recordWriteErr(ctx context.Context, err error) {
	var pp errPolicyPanic
	if errors.As(err, &pp) {
		d.setPanicFailure(pp.reason)
		return
	}
	// A cancelled request context is not a database failure and must not mark DB unwritable or alter health.
	if ctx != nil && ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sql.ErrTxDone)) {
		return
	}
	d.setDBWritable(false)
}

func (d *Daemon) currentEpoch() int64 {
	if snap := d.snap.Load(); snap != nil {
		return snap.epoch
	}
	return 0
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
		Tenant: enum.Tenant(l.Tenant),
		CPU:    int(l.CpuTokens),
		MemMiB: l.MemMib,
		GPU:    l.Gpu == string(contractv1.GPUExclusive),
	}
}

func insertEventTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	atMs int64,
	kind contractv1.Kind,
	leaseID *string,
	sessionID *string,
	payload any,
) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var lid, sid sql.NullString
	if leaseID != nil {
		lid = sql.NullString{String: *leaseID, Valid: true}
	}
	if sessionID != nil {
		sid = sql.NullString{String: *sessionID, Valid: true}
	}
	seq, err := store.NewQueries(tx).InsertEvent(ctx, store.InsertEventParams{
		ID:            idSrc.Next(atMs),
		AtMs:          atMs,
		Epoch:         ws.epoch,
		Kind:          string(kind),
		Severity:      string(eventSeverity(kind)),
		LeaseID:       lid,
		SessionID:     sid,
		ContractMinor: contractMinor,
		PayloadJson:   string(raw),
	})
	if err != nil {
		return err
	}
	ws.recordEvent(seq, kind, payload)
	return nil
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
		       counters_lost, cgroup_dev, cgroup_ino, mem_high_baseline, mem_max_baseline, retry_at_boot_ms,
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
			&l.CountersLost, &l.CgroupDev, &l.CgroupIno, &l.MemHighBaseline, &l.MemMaxBaseline, &l.RetryAtBootMs,
			&l.ZombieAlertedAtMs, &l.HoldOverdueAlertedAtMs, &l.WaitLongAlertedAtMs, &l.MemThrottleAlertedAtMs,
		); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
