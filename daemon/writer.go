//go:build linux

package daemon

import (
	"context"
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
	gcIntervalMs = 24 * 3600 * 1000
	retentionMs  = 180 * 24 * 3600 * 1000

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
	startedAtBootMs         int64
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
	// strayOrigins is the boot ms a draining lease's S-16 grace is measured from: the moment this start
	// saw it begin draining, or (a lease that survived into this start already draining) this start's
	// own boot ms. strayTriggered marks that the due timer already forced one early reinspect for a
	// lease (never reset within a start, so the timer fires once; the 10 s periodic pass retries after
	// a failed stop). strayStopAlerted marks that enforcement_error(stop_unit) was already raised for a
	// lease this start. straysKilled mirrors the durable strays_killed event row (true once it exists,
	// derived from the table the first time a start sees the lease draining) so a retry never re-queries
	// or re-writes it.
	strayOrigins          map[string]int64
	strayTriggered        map[string]bool
	strayStopAlerted      map[string]bool
	straysKilled          map[string]bool
	hasQueuedLeases       bool
	lastPassNextMs        int64
	gpuLockDelayUntilBoot int64
	lastGCBootMs          int64
	metricsClasses        contractv1.MetricsClasses
	metricsAlerts         map[contractv1.Kind]int
	hasLastEventSeq       bool
	lastEventSeq          int64
	cpuCapacity           int
	paused                map[enum.Class]bool
	switches              []contractv1.SwitchRecord
	sessionHolders        map[string]string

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
	phaseBStoppedUnits          map[string]bool
	phaseBOrphanedUnits         map[string]bool
	preparing                   *activePrep
	prepCleanup                 *prepCleanupHold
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
		strayOrigins:            make(map[string]int64),
		strayTriggered:          make(map[string]bool),
		strayStopAlerted:        make(map[string]bool),
		straysKilled:            make(map[string]bool),
		metricsAlerts:           make(map[contractv1.Kind]int),
		cpuCapacity:             defaultCPUCapacity,
		paused:                  make(map[enum.Class]bool),
		sessionHolders:          make(map[string]string),
		phaseBStoppedUnits:      make(map[string]bool),
		phaseBOrphanedUnits:     make(map[string]bool),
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
	cp.strayOrigins = make(map[string]int64, len(ws.strayOrigins))
	for k, v := range ws.strayOrigins {
		cp.strayOrigins[k] = v
	}
	cp.strayTriggered = make(map[string]bool, len(ws.strayTriggered))
	for k, v := range ws.strayTriggered {
		cp.strayTriggered[k] = v
	}
	cp.strayStopAlerted = make(map[string]bool, len(ws.strayStopAlerted))
	for k, v := range ws.strayStopAlerted {
		cp.strayStopAlerted[k] = v
	}
	cp.straysKilled = make(map[string]bool, len(ws.straysKilled))
	for k, v := range ws.straysKilled {
		cp.straysKilled[k] = v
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
	for i := range cp.switches {
		// SwitchSeq is a pointer: slices.Clone alone would share it between snapshots (INV-1).
		if sq := cp.switches[i].SwitchSeq; sq != nil {
			v := *sq
			cp.switches[i].SwitchSeq = &v
		}
	}
	cp.sessionHolders = make(map[string]string, len(ws.sessionHolders))
	for k, v := range ws.sessionHolders {
		cp.sessionHolders[k] = v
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
	cmdRecoverLease
	cmdDiscoverOrphansStep
	cmdRecoverUnleased
	cmdCommitPhaseB
	cmdFinishPrep
	cmdFinishPrepCleanup
	cmdPrepCleanupAlert
	cmdCheckSliceForStop
	cmdGPUScanResult
	cmdSteadyLease
	cmdSteadyUnleased
	cmdFinalizeLiveRescan
	cmdSliceRemoved
	cmdWatcherRescan
	cmdCgroupEventsHint
	cmdMemoryEventsHint
	cmdPeerExit
	cmdCommitStrays
	cmdStrayStopFailed
)

type writerReq struct {
	ctx  context.Context
	kind writerCmdKind

	// Payload fields per command.
	sessionOpen      contractv1.SessionOpen
	sessionID        string
	secret           string
	sessionClose     contractv1.SessionClose
	leaseRequest     contractv1.LeaseRequest
	leaseID          string
	releaseReq       contractv1.ReleaseRequest
	peerPID          int
	peerPin          *peerPin
	switchSet        contractv1.SwitchSet
	revokeReq        contractv1.RevokeRequest
	peerStartTicks   int64
	peer             peerWatch // the writer owns its release once the request is queued
	gpuScanRes       gpuScanResultPayload
	lease            leaseHint
	discoverOrphans  discoverOrphansStepReq
	unleased         orphanDBusHint
	phaseBCommit     phaseBCommitReq
	prepFinish       prepFinishHint
	prepCleanupDone  prepCleanupDonePayload
	prepCleanupAlert prepCleanupAlertPayload
	stopCheck        stopCheckReq
	finalizeRescan   finalizeLiveRescanReq
	sliceRemovedEv   sliceRemovedHint
	watcherRescanGen uint64
	cgroupEventsEv   cgroupEventsHint
	memoryEventsEv   memoryEventsHint
	strayCommit      strayCommitReq
	strayFail        strayFailReq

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

// readMemInWriter samples /proc/meminfo synchronously inside the writer turn.
// On read error it retains the last total for capacity reporting and treats available memory
// as zero so new memory grants fail closed until meminfo is readable again.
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
	// Until queued the writer does not own the peer watch, so a request that never gets there releases it here.
	unqueued := func(r writerResp) writerResp {
		if req.peer.release != nil {
			req.peer.release()
		}
		return r
	}
	if d.isStopping() {
		return unqueued(writerResp{apiErr: &apiError{status: http.StatusServiceUnavailable, code: contractv1.ErrorCodeDaemonRecovering, message: "daemon stopping", retryAfterS: 1}})
	}
	// Drain pending watcher events through eventWorkerLoop before mutating HTTP calls.
	if isExternalHTTPCmd(req.kind) && d.cfg.Mode == contractv1.ModeCgroup && d.opts.Watcher != nil {
		if err := d.syncHostEvents(ctx); err != nil {
			return unqueued(writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "request canceled"}})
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
		return unqueued(writerResp{apiErr: &apiError{status: http.StatusServiceUnavailable, code: contractv1.ErrorCodeDaemonRecovering, message: "daemon stopping", retryAfterS: 1}})
	case <-ctx.Done():
		return unqueued(writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "request canceled"}})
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
	// Wait outside the writer for the preparation's committed outcome.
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
			// Failed due work retries on bounded injected-clock backoff; never disarm the timer.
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
		d.orphanDirCursor.close()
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
		case <-d.writerProbe:
		case <-timerCh:
			timer = nil
			timerCh = nil
			// Dispatch slow /proc/*/fd GPU scans to gpuScanWorkerLoop so they never block due work;
			// run non-GPU due work (including synchronous cgroupfs/meminfo reads) on the writer.
			nowBootMs := d.opts.Clock.Boot().Milliseconds()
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
			if retryAtBootMs > 0 || periodicDue || reconcileDue || d.hasNonGPUDueWork(nowBootMs) {
				err := d.runMeasuredDueWork(d.lifeCtx)
				d.prunePeerWatches()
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
			d.prunePeerWatches()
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
				cmdSliceRemoved, cmdWatcherRescan, cmdSteadyLease, cmdSteadyUnleased,
				cmdFinalizeLiveRescan, cmdFinishPrep, cmdFinishPrepCleanup, cmdPrepCleanupAlert,
				cmdCommitStrays, cmdStrayStopFailed:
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
		strayGraceMs := int64(d.cfg.StrayGraceS) * 1000
		for lid, origin := range ws.strayOrigins {
			if !ws.strayTriggered[lid] {
				setMin(origin + strayGraceMs)
			}
		}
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

func (d *Daemon) hasDueWork(nowBootMs int64) bool {
	if d.hasNonPeriodicDueWork(nowBootMs) {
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

func (d *Daemon) handleWriterCmd(req writerReq) (resp writerResp) {
	start := d.opts.Clock.Boot()
	defer func() {
		if r := recover(); r != nil {
			d.setPanicFailure(fmt.Sprint(r))
			resp = writerResp{apiErr: &apiError{
				status:  http.StatusInternalServerError,
				code:    contractv1.ErrorCodeInternal,
				message: "internal writer error",
			}}
			return
		}
		if err := d.recordWriterStall(start); err != nil {
			resp = writerResp{apiErr: &apiError{
				status:  http.StatusInternalServerError,
				code:    contractv1.ErrorCodeInternal,
				message: "failed to record writer stall",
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
	case cmdRecoverLease:
		return d.handleRecoverLease(req)
	case cmdDiscoverOrphansStep:
		return d.handleDiscoverOrphansStep(req)
	case cmdRecoverUnleased:
		return d.handleRecoverUnleased(req)
	case cmdSteadyLease:
		return d.handleSteadyLease(req)
	case cmdSteadyUnleased:
		return d.handleSteadyUnleased(req)
	case cmdFinalizeLiveRescan:
		return d.handleFinalizeLiveRescan(req)
	case cmdCommitStrays:
		return d.handleCommitStrays(req)
	case cmdStrayStopFailed:
		return d.handleStrayStopFailed(req)
	default:
	}

	// Worker completion callbacks (Phase B commit, prep finish, cleanup finish)
	// run due work first, same as external commands. When nothing is due (e.g. S-4),
	// runDueWorkIfNeeded performs zero SQLite writes.
	// Respect the due-work retry backoff on internal worker callbacks so a failing DB
	// does not trigger redundant due-work commits on every worker notification.
	skipDueForBackoff := false
	if !isExternalHTTPCmd(req.kind) && req.kind != cmdSyncDueWork {
		if retryAt := d.retryAtBootMs.Load(); retryAt > 0 && d.opts.Clock.Boot().Milliseconds() < retryAt {
			skipDueForBackoff = true
		}
	}
	if !skipDueForBackoff {
		err := d.runMeasuredDueWork(req.ctx)
		start = d.opts.Clock.Boot()
		if err != nil {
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
	case cmdPeerExit:
		return d.handlePeerExit(req)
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
	collectEventLog(tx, ws.epoch, seq, kind, leaseID, sessionID, payload)
	return nil
}
