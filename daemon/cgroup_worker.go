//go:build linux

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

type gpuScanResultPayload struct {
	gen     uint64
	samples []gpuHolderSample
	err     error
}

type sliceRemovedHint struct {
	leaseID   string
	sliceName string
}

type cgroupEventsHint struct {
	leaseID   string
	sliceName string
}

type memoryEventsHint struct {
	leaseID   string
	sliceName string
}

type prepTask struct {
	opID          uint64
	leaseID       string
	sliceName     string
	cpuTokens     int
	memMiB        int64
	startedBootMs int64
	waitCh        chan writerResp
}

type prepFinishHint struct {
	opID          uint64
	leaseID       string
	sliceName     string
	startedBootMs int64
	dbusPropsOK   bool
	dbusActive    bool
	dbusReachable bool
	watchErr      error
	failOp        contractv1.EnforcementPayloadOperation
	failErr       string
	wantProps     expectedSliceProps
	trackGen      uint64
	rescanGen     uint64
}

type prepCommitOutcome int

const (
	prepOutcomeGranted prepCommitOutcome = iota
	prepOutcomeFailed
	prepOutcomeAborted
)

type prepCommitReply struct {
	outcome         prepCommitOutcome
	needCleanupHold bool
	cleanupOpID     uint64
	resp            writerResp
}

type orphanDBusHint struct {
	name              string
	dbusConfirmedGone bool
	consistsOf        bool
	stoppedByUs       bool
	stopFailed        bool
}

type reconcileLeaseHint struct {
	leaseID         string
	sliceName       string
	trackGen        uint64
	rescanGen       uint64
	dbusActive      bool
	dbusPropsOK     bool
	recreated       bool
	kernelCorrected bool
	setPropErr      string
	watchErr        bool
	dbusErr         bool
}

type phaseBLeaseReply struct {
	needRetry         bool
	needKernelCorrect bool
}

type discoverOrphansStepReq struct {
	reset             bool
	phaseB            bool
	listedLeaseSlices []string
}

type discoverOrphansStepReply struct {
	done               bool
	unleasedNames      []string
	recoveredPrepNames []string
}

type phaseBCommitReq struct {
	rescanGen uint64
}

type phaseBCommitReply struct {
	incomplete bool
}

type stopCheckReq struct {
	sliceName   string
	prepCleanup bool
	opID        uint64
}

type stopCheckReply struct {
	stale  bool
	owned  bool
	pop    slicePopulation
	popErr string
}

type finishPrepCleanupReply struct {
	needRetry bool
}

type steadyLeaseHint struct {
	leaseID         string
	sliceName       string
	trackGen        uint64
	rescanGen       uint64
	fullRescan      bool
	fromReconcile   bool
	dbusActive      bool
	dbusPropsOK     bool
	dbusErr         bool
	watchErr        bool
	recreated       bool
	kernelCorrected bool
	setPropErr      string
}

type steadyLeaseReply struct {
	invalidated       bool
	stale             bool
	needReconcile     bool
	needKernelCorrect bool
}

type steadyUnleasedHint struct {
	hint   orphanDBusHint
	isPrep bool
}

type steadyUnleasedReply struct {
	needRetry bool
}

type finalizeLiveRescanReq struct {
	rescanGen      uint64
	fullRescan     bool
	dbusOK         bool
	anyInvalidated bool
	anyStale       bool
}
// withBootDeadlineCtx cancels a child context when clk.Boot() reaches deadlineMs (pinned rule 9).
// release stops the timer, cancels the context, and joins the watcher goroutine.
func withBootDeadlineCtx(parent context.Context, clk clock.Clock, deadlineMs int64) (context.Context, *atomic.Bool, func()) {
	ctx, cancel := context.WithCancel(parent)
	var timedOut atomic.Bool
	if parent.Err() != nil {
		cancel()
		return ctx, &timedOut, func() {}
	}
	if clk.Boot().Milliseconds() >= deadlineMs {
		timedOut.Store(true)
		cancel()
		return ctx, &timedOut, func() {}
	}
	t := clk.TimerAt(time.Duration(deadlineMs) * time.Millisecond)
	stop := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(done)
		select {
		case <-t.C():
			select {
			case <-stop:
			case <-parent.Done():
			default:
				timedOut.Store(true)
				cancel()
			}
		case <-stop:
		case <-ctx.Done():
		}
	}()
	release := func() {
		once.Do(func() {
			t.Stop()
			close(stop)
			cancel()
			<-done
		})
	}
	return ctx, &timedOut, release
}

func (d *Daemon) waitBootDuration(ctx context.Context, ms int64) bool {
	target := d.opts.Clock.Boot() + time.Duration(ms)*time.Millisecond
	t := d.opts.Clock.TimerAt(target)
	defer t.Stop()
	select {
	case <-t.C():
		return true
	case <-ctx.Done():
		return false
	}
}

func (d *Daemon) triggerReconcile() {
	select {
	case d.reconcileTriggerCh <- struct{}{}:
	default:
	}
}

func (d *Daemon) triggerPeriodicReinspect() {
	select {
	case d.periodicReinspectCh <- struct{}{}:
	default:
	}
}

func (d *Daemon) enqueueStopSlice(req cleanupReq) {
	if req.sliceName == "" {
		return
	}
	select {
	case d.stopSliceCh <- req:
	default:
	}
}

// gpuScanWorkerLoop runs periodic /proc GPU scans on a dedicated goroutine so a slow /proc walk
// never delays timer-driven session expiry, wait timeouts, or drain retries (R7-8).
func (d *Daemon) gpuScanWorkerLoop() {
	for {
		select {
		case <-d.stopCh:
			return
		case <-d.gpuScanWorkCh:
			gen := d.gpuScanGenSeq.Add(1)
			samples, err := scanGPUHolders(d.opts.ProcFS)
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind: cmdGPUScanResult,
				gpuScanRes: gpuScanResultPayload{
					gen:     gen,
					samples: samples,
					err:     err,
				},
			})
		}
	}
}

// syncHostEvents drains all pending watcher/rescan events through eventWorkerLoop
// before the calling HTTP handler proceeds (step-4 pinned rule 4, D-097).
func (d *Daemon) syncHostEvents(ctx context.Context) error {
	if d.cfg.Mode != contractv1.ModeCgroup || d.opts.Watcher == nil {
		return nil
	}
	done := make(chan struct{})
	select {
	case d.eventSyncCh <- done:
	case <-d.stopCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-done:
		return nil
	case <-d.stopCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type rescanWatcher interface {
	Rescan() <-chan struct{}
}

// eventWorkerLoop forwards CgroupWatcher notifications as lightweight hints to the writer (D-097).
// All cgroupfs reads happen synchronously in the writer turn that consumes the hint.
func (d *Daemon) eventWorkerLoop() {
	if d.opts.Watcher == nil {
		return
	}
	evCh := d.opts.Watcher.Events()
	var rescanCh <-chan struct{}
	if rw, ok := d.opts.Watcher.(rescanWatcher); ok {
		rescanCh = rw.Rescan()
	}

	activeChargedIDs := func() []string {
		snap := d.snap.Load()
		if snap == nil {
			return nil
		}
		var ids []string
		for _, l := range snap.activeLeases {
			st := contractv1.LeaseState(l.State)
			if st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining {
				ids = append(ids, l.ID)
			}
		}
		return ids
	}

	handleRescan := func() {
		rgen := d.bumpWatcherRescan(activeChargedIDs())
		_ = d.sendWriter(d.lifeCtx, writerReq{
			kind:             cmdWatcherRescan,
			watcherRescanGen: rgen,
		})
		d.triggerReconcile()
	}

	handleEvent := func(ev CgroupEvent) {
		if ev.Path == "" {
			handleRescan()
			return
		}
		sliceName, fileName, ok := leaseSliceFromEventPath(ev.Path)
		if !ok {
			return
		}
		_, leaseID, ok := parseLeaseSliceName(sliceName)
		if !ok {
			return
		}

		// D-097 / 0018 #3: forward every watcher notification to the writer without
		// filtering against a potentially stale snapshot; the writer decides.
		if ev.Removed {
			d.bumpSliceRemoval(sliceName, leaseID, true)
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind: cmdSliceRemoved,
				sliceRemovedEv: sliceRemovedHint{
					leaseID:   leaseID,
					sliceName: sliceName,
				},
			})
			return
		}

		switch fileName {
		case "cgroup.events":
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind: cmdCgroupEventsHint,
				cgroupEventsEv: cgroupEventsHint{
					leaseID:   leaseID,
					sliceName: sliceName,
				},
			})
		case "memory.events":
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind: cmdMemoryEventsHint,
				memoryEventsEv: memoryEventsHint{
					leaseID:   leaseID,
					sliceName: sliceName,
				},
			})
		}
	}

	drainAll := func() {
		for {
			select {
			case <-rescanCh:
				handleRescan()
			case ev, ok := <-evCh:
				if !ok {
					evCh = nil
					return
				}
				handleEvent(ev)
			default:
				return
			}
		}
	}

	for {
		select {
		case <-d.stopCh:
			return
		case <-rescanCh:
			handleRescan()
			drainAll()
		case ev, ok := <-evCh:
			if !ok {
				evCh = nil
				continue
			}
			handleEvent(ev)
			drainAll()
		case done := <-d.eventSyncCh:
			drainAll()
			close(done)
		}
	}
}

func (d *Daemon) armSliceWatches(sliceName string) error {
	if d.opts.Watcher == nil {
		return nil
	}
	dir := sliceRelPath(sliceName)
	if dir == "" {
		return errors.New("invalid slice name")
	}
	if err := d.opts.Watcher.Add(dir + "/cgroup.events"); err != nil {
		return fmt.Errorf("watch %s/cgroup.events: %w", dir, err)
	}
	if err := d.opts.Watcher.Add(dir + "/memory.events"); err != nil {
		return fmt.Errorf("watch %s/memory.events: %w", dir, err)
	}
	return nil
}

func (d *Daemon) disarmSliceWatches(sliceName string) {
	if d.opts.Watcher == nil {
		return
	}
	dir := sliceRelPath(sliceName)
	if dir == "" {
		return
	}
	_ = d.opts.Watcher.Remove(dir + "/cgroup.events")
	_ = d.opts.Watcher.Remove(dir + "/memory.events")
}

func hasNonEmptyConsistsOf(props map[string]any) bool {
	if props == nil {
		return false
	}
	v, ok := props["ConsistsOf"]
	if !ok {
		return false
	}
	switch xs := v.(type) {
	case []string:
		return len(xs) > 0
	case []any:
		return len(xs) > 0
	}
	return false
}

// inspectAndCorrectSliceDBus runs ADR-0001 §7.1 step 3 over D-Bus only (D-097, D-102):
// GetUnitProperties; if loaded+active with wrong properties (or forceSet on a kernel-limit mismatch),
// SetUnitProperties once (when allowCorrect) then GetUnitProperties again.
func (d *Daemon) inspectAndCorrectSliceDBus(
	ctx context.Context,
	sliceName string,
	want expectedSliceProps,
	forceSet bool,
	allowCorrect bool,
) (propsOK bool, active bool, reachable bool, corrected bool, op contractv1.EnforcementPayloadOperation, errStr string) {
	props, err := d.opts.Systemd.GetUnitProperties(ctx, sliceName)
	if err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
		}
		return false, false, false, false, contractv1.EnforcementPayloadOperationStartUnit, err.Error()
	}
	if !sliceLoadedAndActive(props) {
		return false, false, true, false, contractv1.EnforcementPayloadOperationStartUnit, fmt.Sprintf("slice %s not active (%v/%v)", sliceName, props["LoadState"], props["ActiveState"])
	}
	if !forceSet && sliceMatchesProps(props, want) {
		return true, true, true, false, "", ""
	}
	if !allowCorrect {
		return false, true, true, false, contractv1.EnforcementPayloadOperationSetProperty, "slice properties did not match"
	}
	if err := d.opts.Systemd.SetUnitProperties(ctx, sliceName, true, want.props...); err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
		}
		return false, true, true, true, contractv1.EnforcementPayloadOperationSetProperty, err.Error()
	}
	props2, err := d.opts.Systemd.GetUnitProperties(ctx, sliceName)
	if err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
		}
		return false, true, false, true, contractv1.EnforcementPayloadOperationSetProperty, err.Error()
	}
	if !sliceMatchesProps(props2, want) {
		return false, sliceLoadedAndActive(props2), true, true, contractv1.EnforcementPayloadOperationSetProperty, "slice properties did not match after SetUnitProperties"
	}
	return true, true, true, true, "", ""
}
func (d *Daemon) ensureClassSlices(ctx context.Context) error {
	for _, spec := range classSliceSpecs {
		props := []UnitProperty{{Name: "CPUWeight", Value: spec.cpuWeight}}
		jobCh := make(chan string, 1)
		callCtx, timedOut, release := withBootDeadlineCtx(ctx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		_, err := d.opts.Systemd.StartTransientUnit(callCtx, spec.name, "replace", props, jobCh)
		if err == nil {
			select {
			case <-jobCh:
			case <-callCtx.Done():
			}
			release()
			if ctx.Err() != nil {
				return ctx.Err()
			}
		} else {
			wasTimeout := timedOut.Load()
			release()
			if errors.Is(err, ErrManagerDisconnected) {
				d.triggerFatal(err)
				return err
			}
			if !errors.Is(err, ErrUnitExists) && !wasTimeout {
				return err
			}
		}

		// Always inspect the actual class slice (resolves lost signals/replies and verifies CPUWeight, R6-10).
		inspCtx, _, rel2 := withBootDeadlineCtx(ctx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		uprops, ierr := d.opts.Systemd.GetUnitProperties(inspCtx, spec.name)
		if ierr != nil {
			rel2()
			if errors.Is(ierr, ErrManagerDisconnected) {
				d.triggerFatal(ierr)
			}
			return ierr
		}
		if !sliceLoadedAndActive(uprops) {
			rel2()
			return fmt.Errorf("class slice %s not loaded/active", spec.name)
		}
		if cw, ok := uint64Prop(uprops, "CPUWeight"); !ok || cw != spec.cpuWeight {
			if serr := d.opts.Systemd.SetUnitProperties(inspCtx, spec.name, true, props...); serr != nil {
				rel2()
				if errors.Is(serr, ErrManagerDisconnected) {
					d.triggerFatal(serr)
				}
				return serr
			}
			uprops2, ierr2 := d.opts.Systemd.GetUnitProperties(inspCtx, spec.name)
			if ierr2 != nil {
				rel2()
				if errors.Is(ierr2, ErrManagerDisconnected) {
					d.triggerFatal(ierr2)
				}
				return ierr2
			}
			if cw2, ok2 := uint64Prop(uprops2, "CPUWeight"); !sliceLoadedAndActive(uprops2) || !ok2 || cw2 != spec.cpuWeight {
				rel2()
				return fmt.Errorf("class slice %s CPUWeight did not match after SetUnitProperties", spec.name)
			}
		}
		rel2()
	}
	return nil
}

type stopSliceOutcome int

const (
	stopOutcomeFailed stopSliceOutcome = iota
	stopOutcomeBusy
	stopOutcomeStale
	stopOutcomeStopped
	stopOutcomeAlreadyAbsent
	stopOutcomePopulated
	stopOutcomeConsistsOf
	stopOutcomeUnreadable
)

func (d *Daemon) checkSliceForStopInWriter(ctx context.Context, req cleanupReq) (stopCheckReply, bool) {
	resp := d.sendWriter(ctx, writerReq{
		kind: cmdCheckSliceForStop,
		stopCheck: stopCheckReq{
			sliceName:   req.sliceName,
			prepCleanup: req.prepCleanup,
			opID:        req.opID,
		},
	})
	if resp.apiErr != nil {
		return stopCheckReply{}, false
	}
	r, ok := resp.body.(stopCheckReply)
	return r, ok
}

// stopSliceIfEmptyOutcome performs the D-Bus stop of an unleased, empty slice (mode "fail", R6-5, R6-21).
// All cgroup.events checks run synchronously in the writer via cmdCheckSliceForStop (D-097, 0018);
// the worker issues only D-Bus calls and reports their outcome as a hint.
func (d *Daemon) stopSliceIfEmptyOutcome(ctx context.Context, req cleanupReq) (stopSliceOutcome, string) {
	if err := ctx.Err(); err != nil {
		return stopOutcomeFailed, err.Error()
	}
	if !d.tryBeginSliceStop(req.sliceName, req.trackGen, req.checkTrack) {
		return stopOutcomeBusy, "slice stop blocked by active slice operation"
	}
	defer d.endSliceStop(req.sliceName)

	pre, ok := d.checkSliceForStopInWriter(ctx, req)
	if !ok {
		return stopOutcomeFailed, "failed to check slice population in writer"
	}
	if pre.stale {
		return stopOutcomeStale, ""
	}
	if pre.owned {
		return stopOutcomeBusy, "slice owned by active lease or preparation"
	}
	if pre.pop == popPopulated {
		return stopOutcomePopulated, "slice is populated"
	}
	if pre.pop == popUnknown {
		errStr := pre.popErr
		if errStr == "" {
			errStr = "cgroup.events unreadable"
		}
		return stopOutcomeUnreadable, errStr
	}

	stopCtx, _, release := withBootDeadlineCtx(ctx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	defer release()

	// Check systemd unit state and ConsistsOf before stopping (R6-5).
	props, perr := d.opts.Systemd.GetUnitProperties(stopCtx, req.sliceName)
	if perr != nil {
		if errors.Is(perr, ErrManagerDisconnected) {
			d.triggerFatal(perr)
		}
		return stopOutcomeFailed, perr.Error()
	}
	if !sliceLoadedAndActive(props) {
		if !req.prepCleanup && pre.pop == popAbsent {
			d.disarmSliceWatches(req.sliceName)
		}
		return stopOutcomeAlreadyAbsent, ""
	}
	if hasNonEmptyConsistsOf(props) {
		return stopOutcomeConsistsOf, "slice has active child units"
	}

	// Re-check cgroup population in the writer immediately before StopUnit so we never stop a populated slice.
	pre2, ok2 := d.checkSliceForStopInWriter(stopCtx, req)
	if !ok2 {
		return stopOutcomeFailed, "failed to recheck slice population in writer"
	}
	if pre2.stale {
		return stopOutcomeStale, ""
	}
	if pre2.owned {
		return stopOutcomeBusy, "slice owned by active lease or preparation"
	}
	if pre2.pop == popPopulated {
		return stopOutcomePopulated, "slice is populated"
	}
	if pre2.pop == popUnknown {
		errStr := pre2.popErr
		if errStr == "" {
			errStr = "cgroup.events unreadable"
		}
		return stopOutcomeUnreadable, errStr
	}
	if pre2.pop != popEmpty {
		return stopOutcomeFailed, "slice disappeared before StopUnit"
	}

	ch := make(chan string, 1)
	if err := stopCtx.Err(); err != nil {
		return stopOutcomeFailed, err.Error()
	}
	if _, err := d.opts.Systemd.StopUnit(stopCtx, req.sliceName, "fail", ch); err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
		}
		return stopOutcomeFailed, err.Error()
	}
	select {
	case jobRes := <-ch:
		if jobRes != "done" {
			return stopOutcomeFailed, "stop job " + jobRes
		}
		if !req.prepCleanup {
			d.disarmSliceWatches(req.sliceName)
		}
		return stopOutcomeStopped, ""
	case <-stopCtx.Done():
		// Verify over D-Bus whether systemd reports the unit inactive (R6-21, D-097).
		// The writer always re-reads cgroupfs before releasing any durable charge.
		checkCtx, _, relCheck := withBootDeadlineCtx(ctx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		p, cerr := d.opts.Systemd.GetUnitProperties(checkCtx, req.sliceName)
		relCheck()
		if cerr != nil {
			if errors.Is(cerr, ErrManagerDisconnected) {
				d.triggerFatal(cerr)
			}
			return stopOutcomeFailed, cerr.Error()
		}
		if !sliceLoadedAndActive(p) {
			if !req.prepCleanup {
				d.disarmSliceWatches(req.sliceName)
			}
			return stopOutcomeStopped, ""
		}
		return stopOutcomeFailed, "stop job timed out"
	}
}

func (d *Daemon) handleStopSliceReq(req cleanupReq) {
	attemptStart := d.opts.Clock.Boot()
	out, errStr := d.stopSliceIfEmptyOutcome(d.lifeCtx, req)
	if !req.prepCleanup {
		return
	}
	switch out {
	case stopOutcomeStale:
		return
	case stopOutcomeStopped, stopOutcomeAlreadyAbsent, stopOutcomePopulated, stopOutcomeConsistsOf, stopOutcomeUnreadable:
		// Under D-097, deliver D-Bus completion as a hint fenced by operation ID;
		// the writer re-reads cgroupfs synchronously before releasing or transferring the hold.
		resp := d.sendWriter(d.lifeCtx, writerReq{
			kind: cmdFinishPrepCleanup,
			prepCleanupDone: prepCleanupDonePayload{
				sliceName:         req.sliceName,
				opID:              req.opID,
				dbusConfirmedGone: out == stopOutcomeStopped || out == stopOutcomeAlreadyAbsent,
				consistsOf:        out == stopOutcomeConsistsOf,
				errStr:            errStr,
			},
		})
		if r, ok := resp.body.(finishPrepCleanupReply); ok && r.needRetry {
			// 0018 #8: writer retained the hold (e.g. replacement empty slice); fall through
			// to the cancellable retry path with the same operation ID instead of a lossy enqueue.
			if errStr == "" {
				errStr = "slice still present after StopUnit"
			}
			break
		}
		return
	case stopOutcomeFailed, stopOutcomeBusy:
	}
	// Cleanup StopUnit failed (e.g. transient D-Bus error): keep capacity charged and retry after 5 s boot clock.
	// Raise an enforcement_error {stop_unit} alert once repeated failures occur (R7-2, pinned rule 19).
	if d.lifeCtx.Err() != nil {
		return
	}
	req.attempts++
	if !req.alertSent && req.attempts >= prepCleanupAlertAfterFails {
		resp := d.sendWriter(d.lifeCtx, writerReq{
			kind: cmdPrepCleanupAlert,
			prepCleanupAlert: prepCleanupAlertPayload{
				sliceName: req.sliceName,
				opID:      req.opID,
				errStr:    errStr,
			},
		})
		if resp.apiErr == nil {
			req.alertSent = true
		}
	}
	if d.lifeCtx.Err() != nil {
		return
	}
	retryTarget := attemptStart + time.Duration(prepRetryDelayMs)*time.Millisecond
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		t := d.opts.Clock.TimerAt(retryTarget)
		defer t.Stop()
		select {
		case <-t.C():
		case <-d.lifeCtx.Done():
			return
		}
		select {
		case d.stopSliceCh <- req:
		case <-d.lifeCtx.Done():
		}
	}()
}

func (d *Daemon) cgroupWorkerLoop() {
	// Phase B runs first, retrying every 5 s on boot clock while D-Bus is unreachable (pinned rule 1).
	for !d.runPhaseBOnce() {
		if d.lifeCtx.Err() != nil {
			return
		}
		if !d.waitBootDuration(d.lifeCtx, phaseBRetryDelayMs) {
			return
		}
	}

	// First steady-state pass runs immediately after reclaim_done commits (D-102, review 0021 ranks 2 & 4).
	d.runFirstSteadyStatePass()

	// Steady-state loop: process post-commit StopUnit requests, periodic 10 s re-inspection, and live slice reconciliation.
	for {
		select {
		case <-d.lifeCtx.Done():
			return
		case req := <-d.stopSliceCh:
			d.handleStopSliceReq(req)
		case <-d.periodicReinspectCh:
			d.runPeriodicReinspectOnce()
		case <-d.reconcileTriggerCh:
			// Drain any queued stops before reconciling so we don't report a just-released empty slice.
			for {
				select {
				case req := <-d.stopSliceCh:
					d.handleStopSliceReq(req)
				default:
					goto doReconcile
				}
			}
		doReconcile:
			d.runLiveReconcileOnce()
		}
	}
}

func (d *Daemon) inspectOrphanDBus(name string) *orphanDBusHint {
	out, _ := d.stopSliceIfEmptyOutcome(d.lifeCtx, cleanupReq{sliceName: name})
	if out == stopOutcomeBusy || out == stopOutcomeStale {
		return nil
	}
	return &orphanDBusHint{
		name:              name,
		dbusConfirmedGone: out == stopOutcomeStopped || out == stopOutcomeAlreadyAbsent,
		consistsOf:        out == stopOutcomeConsistsOf,
		stoppedByUs:       out == stopOutcomeStopped,
		stopFailed:        out == stopOutcomeFailed,
	}
}

// inspectLeasePropsDBus reads one lease's D-Bus properties without modifying systemd state.
func (d *Daemon) inspectLeasePropsDBus(l store.Lease) steadyLeaseHint {
	sliceName := leaseSliceName(enum.Class(l.Class), l.ID)
	want := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
	inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	props, perr := d.opts.Systemd.GetUnitProperties(inspCtx, sliceName)
	rel()
	if perr != nil {
		if errors.Is(perr, ErrManagerDisconnected) {
			d.triggerFatal(perr)
		}
		return steadyLeaseHint{leaseID: l.ID, sliceName: sliceName, dbusErr: true}
	}
	return steadyLeaseHint{
		leaseID:     l.ID,
		sliceName:   sliceName,
		dbusActive:  sliceLoadedAndActive(props),
		dbusPropsOK: sliceMatchesProps(props, want),
	}
}

// inspectChargedLeaseDBus runs D-Bus inspection (and recreation for granted leases when missing)
// outside the writer, delivering both SetUnitProperties success and error to the writer (D-097, D-102).
func (d *Daemon) inspectChargedLeaseDBus(
	l store.Lease,
	listedActive bool,
	forceSet bool,
	allowCorrect bool,
) (hint reconcileLeaseHint, fatalOrDBusDown bool) {
	sliceName := leaseSliceName(enum.Class(l.Class), l.ID)
	want := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
	genBefore, rgenSlice := d.sliceGen(sliceName)
	hint = reconcileLeaseHint{
		leaseID:   l.ID,
		sliceName: sliceName,
		trackGen:  genBefore,
		rescanGen: rgenSlice,
	}

	exists := listedActive
	if !exists {
		confCtx, _, relConf := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		props, perr := d.opts.Systemd.GetUnitProperties(confCtx, sliceName)
		relConf()
		if perr != nil {
			if errors.Is(perr, ErrManagerDisconnected) {
				d.triggerFatal(perr)
			}
			hint.dbusErr = true
			return hint, true
		}
		exists = sliceLoadedAndActive(props)
	}

	switch contractv1.LeaseState(l.State) {
	case contractv1.LeaseStateDraining:
		if !exists {
			hint.dbusActive = false
			return hint, false
		}
		if err := d.armSliceWatches(sliceName); err != nil {
			hint.watchErr = true
			return hint, true
		}
		inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		propsOK, active, reachable, corrected, _, errStr := d.inspectAndCorrectSliceDBus(inspCtx, sliceName, want, forceSet, allowCorrect)
		rel()
		if !reachable {
			hint.dbusErr = true
			return hint, true
		}
		hint.dbusActive = active
		hint.dbusPropsOK = propsOK
		hint.kernelCorrected = corrected
		if active && !propsOK {
			hint.setPropErr = errStr
		}
		return hint, false
	case contractv1.LeaseStateGranted:
		recreated := false
		recreateGranted := func() bool {
			jobCh := make(chan string, 1)
			startCtx, _, relStart := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			_, serr := d.opts.Systemd.StartTransientUnit(startCtx, sliceName, "replace", want.props, jobCh)
			if serr == nil {
				select {
				case <-jobCh:
				case <-startCtx.Done():
				}
			} else if errors.Is(serr, ErrManagerDisconnected) {
				relStart()
				d.triggerFatal(serr)
				return false
			} else if !errors.Is(serr, ErrUnitExists) {
				relStart()
				return false
			}
			relStart()
			recreated = true
			return true
		}
		if !exists {
			if !recreateGranted() {
				hint.dbusErr = true
				return hint, true
			}
		}
		if err := d.armSliceWatches(sliceName); err != nil {
			hint.watchErr = true
			return hint, true
		}
		inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		propsOK, active, reachable, corrected, _, errStr := d.inspectAndCorrectSliceDBus(inspCtx, sliceName, want, forceSet, allowCorrect)
		rel()
		if !propsOK && reachable && !active && !recreated {
			if !recreateGranted() {
				hint.dbusErr = true
				return hint, true
			}
			if err := d.armSliceWatches(sliceName); err != nil {
				hint.watchErr = true
				return hint, true
			}
			inspCtx2, _, rel2 := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			propsOK, active, reachable, corrected, _, errStr = d.inspectAndCorrectSliceDBus(inspCtx2, sliceName, want, forceSet, allowCorrect)
			rel2()
		}
		if !reachable {
			hint.dbusErr = true
			return hint, true
		}
		hint.dbusActive = active
		hint.dbusPropsOK = propsOK
		hint.recreated = recreated
		hint.kernelCorrected = corrected
		if active && !propsOK {
			hint.setPropErr = errStr
			return hint, false
		}
		return hint, !active
	default:
		return hint, false
	}
}

func (d *Daemon) discoverUnleasedSlices(listedLeaseSlices []string, phaseB bool) (discoverOrphansStepReply, bool) {
	for first := true; ; first = false {
		if d.lifeCtx.Err() != nil {
			return discoverOrphansStepReply{}, false
		}
		resp := d.sendWriter(d.lifeCtx, writerReq{
			kind: cmdDiscoverOrphansStep,
			discoverOrphans: discoverOrphansStepReq{
				reset:             first,
				phaseB:            phaseB,
				listedLeaseSlices: listedLeaseSlices,
			},
		})
		if resp.apiErr != nil {
			return discoverOrphansStepReply{}, false
		}
		step, ok := resp.body.(discoverOrphansStepReply)
		if !ok {
			return discoverOrphansStepReply{}, false
		}
		if step.done {
			return step, true
		}
	}
}

func (d *Daemon) runPhaseBOnce() bool {
	if d.lifeCtx.Err() != nil {
		return false
	}
	if err := d.ensureClassSlices(d.lifeCtx); err != nil {
		d.setCgroupHealth(false, false)
		return false
	}

	epoch := d.currentEpoch()

	for {
		if d.lifeCtx.Err() != nil {
			return false
		}
		_, rgenBefore := d.sliceGen("")

		listCtx, _, relList := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		units, err := d.opts.Systemd.ListUnits(listCtx)
		relList()
		if err != nil {
			if errors.Is(err, ErrManagerDisconnected) {
				d.triggerFatal(err)
			}
			d.setCgroupHealth(false, true)
			return false
		}

		listedLeaseSet := make(map[string]bool)
		listedActiveSlices := make(map[string]bool)
		for _, u := range units {
			if _, _, isLease := parseLeaseSliceName(u.Name); isLease {
				listedLeaseSet[u.Name] = true
				if u.LoadState == "loaded" && u.ActiveState == "active" {
					listedActiveSlices[u.Name] = true
				}
			}
		}
		listedLeaseSlices := make([]string, 0, len(listedLeaseSet))
		for name := range listedLeaseSet {
			listedLeaseSlices = append(listedLeaseSlices, name)
		}
		slices.Sort(listedLeaseSlices)

		var chargedToInspect []store.Lease
		if err := d.opts.Store.Read(d.lifeCtx, func(tx store.Tx) error {
			active, err := store.NewQueries(tx).ListActiveLeases(d.lifeCtx)
			if err != nil {
				return err
			}
			for _, l := range active {
				st := contractv1.LeaseState(l.State)
				if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
					continue
				}
				accounted := d.isLeaseVerifiedForRescan(l.ID, rgenBefore) &&
					((l.VerifiedEpoch.Valid && l.VerifiedEpoch.Int64 == epoch && l.EnforcementFailed == 0 && !d.isLeaseUnverifiedInMem(l.ID)) ||
						l.EnforcementFailed != 0 ||
						st == contractv1.LeaseStateDraining)
				if !accounted {
					chargedToInspect = append(chargedToInspect, l)
				}
			}
			return nil
		}); err != nil {
			return false
		}

		// Inspect and verify each charged lease one by one while keeping recovering=true (D-102).
		for _, l := range chargedToInspect {
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			hint, fail := d.inspectChargedLeaseDBus(l, listedActiveSlices[sn], false, l.EnforcementFailed == 0)
			if fail {
				return false
			}
			resp := d.sendWriter(d.lifeCtx, writerReq{
				kind:        cmdApplyPhaseBLease,
				phaseBLease: hint,
			})
			if resp.apiErr != nil {
				return false
			}
			br, ok := resp.body.(phaseBLeaseReply)
			if !ok {
				return false
			}
			if br.needKernelCorrect {
				hint2, fail2 := d.inspectChargedLeaseDBus(l, listedActiveSlices[sn], true, true)
				if fail2 {
					return false
				}
				resp2 := d.sendWriter(d.lifeCtx, writerReq{
					kind:        cmdApplyPhaseBLease,
					phaseBLease: hint2,
				})
				if resp2.apiErr != nil {
					return false
				}
				br, ok = resp2.body.(phaseBLeaseReply)
				if !ok {
					return false
				}
			}
			if br.needRetry {
				return false
			}
		}

		plan, ok := d.discoverUnleasedSlices(listedLeaseSlices, true)
		if !ok {
			return false
		}
		for _, name := range plan.unleasedNames {
			if h := d.inspectOrphanDBus(name); h != nil {
				oResp := d.sendWriter(d.lifeCtx, writerReq{
					kind:         cmdApplyPhaseBOrphan,
					phaseBOrphan: *h,
				})
				if oResp.apiErr != nil {
					return false
				}
			}
		}

		commitResp := d.sendWriter(d.lifeCtx, writerReq{
			kind:         cmdCommitPhaseB,
			phaseBCommit: phaseBCommitReq{rescanGen: rgenBefore},
		})
		if commitResp.apiErr != nil {
			return false
		}
		if cr, ok := commitResp.body.(phaseBCommitReply); ok && cr.incomplete {
			continue
		}
		d.setCgroupHealth(true, true)
		return true
	}
}

// runFirstSteadyStatePass runs immediately after reclaim_done commits, rebuilt from durable
// lease, preparation, and orphan rows so every eligible charge releases in one pass without
// waiting for the periodic timer (D-102, review 0021 ranks 2 & 4).
func (d *Daemon) runFirstSteadyStatePass() {
	if d.lifeCtx.Err() != nil {
		return
	}
	var leasesToInspect []store.Lease
	var prepsToInspect []string
	var orphansToInspect []string
	if err := d.opts.Store.Read(d.lifeCtx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		active, err := q.ListActiveLeases(d.lifeCtx)
		if err != nil {
			return err
		}
		for _, l := range active {
			switch contractv1.LeaseState(l.State) {
			case contractv1.LeaseStateDraining:
				leasesToInspect = append(leasesToInspect, l)
			case contractv1.LeaseStateGranted:
				if s, serr := q.GetSession(d.lifeCtx, l.SessionID); serr == nil && contractv1.SessionState(s.State) != contractv1.SessionStateActive {
					leasesToInspect = append(leasesToInspect, l)
				}
			default:
			}
		}
		preps, err := q.ListSlicePreparations(d.lifeCtx)
		if err != nil {
			return err
		}
		for _, p := range preps {
			prepsToInspect = append(prepsToInspect, p.Unit)
		}
		orphans, err := q.ListOrphanSlices(d.lifeCtx)
		if err != nil {
			return err
		}
		for _, o := range orphans {
			orphansToInspect = append(orphansToInspect, o.Unit)
		}
		return nil
	}); err != nil {
		return
	}

	needReconcile := false
	for _, l := range leasesToInspect {
		if d.lifeCtx.Err() != nil {
			return
		}
		hint := d.inspectLeasePropsDBus(l)
		resp := d.sendWriter(d.lifeCtx, writerReq{
			kind:        cmdInspectSteadyLease,
			steadyLease: hint,
		})
		if r, ok := resp.body.(steadyLeaseReply); ok && r.needReconcile {
			needReconcile = true
		}
	}
	for _, unit := range prepsToInspect {
		if d.lifeCtx.Err() != nil {
			return
		}
		if h := d.inspectOrphanDBus(unit); h != nil {
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind:           cmdInspectSteadyUnleased,
				steadyUnleased: steadyUnleasedHint{hint: *h, isPrep: true},
			})
		}
	}
	for _, unit := range orphansToInspect {
		if d.lifeCtx.Err() != nil {
			return
		}
		if h := d.inspectOrphanDBus(unit); h != nil {
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind:           cmdInspectSteadyUnleased,
				steadyUnleased: steadyUnleasedHint{hint: *h, isPrep: false},
			})
		}
	}
	if needReconcile {
		d.triggerReconcile()
	}
}

// runPeriodicReinspectOnce inspects every charged lease, recovered preparation, and persisted orphan
// one unit at a time on the 10 s periodic tick, committing each unit before reading the next (D-102).
func (d *Daemon) runPeriodicReinspectOnce() {
	if d.lifeCtx.Err() != nil {
		return
	}
	snap := d.snap.Load()
	if snap == nil || snap.recovering {
		return
	}
	skipLeaseID := ""
	skipSlice := ""
	if snap.preparing != nil {
		skipLeaseID = snap.preparing.leaseID
		skipSlice = snap.preparing.sliceName
	}
	skipCleanupSlice := ""
	if snap.prepCleanup != nil {
		skipCleanupSlice = snap.prepCleanup.sliceName
	}

	var chargedLeases []store.Lease
	for _, l := range snap.activeLeases {
		st := contractv1.LeaseState(l.State)
		if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && l.ID != skipLeaseID {
			chargedLeases = append(chargedLeases, l)
		}
	}
	prepUnits := make([]string, 0, len(snap.recoveredPrepCharges))
	for unit := range snap.recoveredPrepCharges {
		if unit != skipSlice && unit != skipCleanupSlice {
			prepUnits = append(prepUnits, unit)
		}
	}
	slices.Sort(prepUnits)
	orphanUnits := make([]string, 0, len(snap.unleasedSlices))
	for _, u := range snap.unleasedSlices {
		name := string(u.Unit)
		if name != skipSlice && name != skipCleanupSlice {
			orphanUnits = append(orphanUnits, name)
		}
	}

	if len(chargedLeases) == 0 && len(prepUnits) == 0 && len(orphanUnits) == 0 {
		_ = d.sendWriter(d.lifeCtx, writerReq{kind: cmdFinalizeLiveRescan})
		return
	}

	needReconcile := false
	for _, l := range chargedLeases {
		if d.lifeCtx.Err() != nil {
			return
		}
		hint := d.inspectLeasePropsDBus(l)
		resp := d.sendWriter(d.lifeCtx, writerReq{
			kind:        cmdInspectSteadyLease,
			steadyLease: hint,
		})
		if r, ok := resp.body.(steadyLeaseReply); ok && r.needReconcile {
			needReconcile = true
		}
	}
	for _, unit := range prepUnits {
		if d.lifeCtx.Err() != nil {
			return
		}
		if h := d.inspectOrphanDBus(unit); h != nil {
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind:           cmdInspectSteadyUnleased,
				steadyUnleased: steadyUnleasedHint{hint: *h, isPrep: true},
			})
		}
	}
	for _, unit := range orphanUnits {
		if d.lifeCtx.Err() != nil {
			return
		}
		if h := d.inspectOrphanDBus(unit); h != nil {
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind:           cmdInspectSteadyUnleased,
				steadyUnleased: steadyUnleasedHint{hint: *h, isPrep: false},
			})
		}
	}
	if needReconcile {
		d.triggerReconcile()
	}
}

func (d *Daemon) runLiveReconcileOnce() {
	if d.lifeCtx.Err() != nil {
		return
	}
	snap := d.snap.Load()
	if snap == nil || snap.recovering {
		return
	}
	skipLeaseID := ""
	if snap.preparing != nil {
		skipLeaseID = snap.preparing.leaseID
	}

	_, rgenBefore := d.sliceGen("")
	fullRescan := d.isWatcherRescanPending()

	listCtx, _, relList := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	units, err := d.opts.Systemd.ListUnits(listCtx)
	relList()
	if err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
			return
		}
		d.setCgroupHealth(false, snap.classSlicesPresent)
		return
	}

	listedLeaseSet := make(map[string]bool)
	listedActiveSlices := make(map[string]bool)
	for _, u := range units {
		if _, lid, isLease := parseLeaseSliceName(u.Name); isLease {
			if skipLeaseID != "" && lid == skipLeaseID {
				continue
			}
			listedLeaseSet[u.Name] = true
			if u.LoadState == "loaded" && u.ActiveState == "active" {
				listedActiveSlices[u.Name] = true
			}
		}
	}
	listedLeaseSlices := make([]string, 0, len(listedLeaseSet))
	for name := range listedLeaseSet {
		listedLeaseSlices = append(listedLeaseSlices, name)
	}
	slices.Sort(listedLeaseSlices)

	var chargedToInspect []store.Lease
	if err := d.opts.Store.Read(d.lifeCtx, func(tx store.Tx) error {
		active, err := store.NewQueries(tx).ListActiveLeases(d.lifeCtx)
		if err != nil {
			return err
		}
		for _, l := range active {
			st := contractv1.LeaseState(l.State)
			if (st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining) || l.ID == skipLeaseID {
				continue
			}
			sn := leaseSliceName(enum.Class(l.Class), l.ID)
			handled := d.isLeaseVerifiedForRescan(l.ID, rgenBefore) &&
				((l.VerifiedEpoch.Valid && l.VerifiedEpoch.Int64 == snap.epoch && !d.isLeaseUnverifiedInMem(l.ID)) ||
					l.EnforcementFailed != 0)
			if !listedActiveSlices[sn] || !handled || fullRescan {
				chargedToInspect = append(chargedToInspect, l)
			}
		}
		return nil
	}); err != nil {
		return
	}

	anyInvalidated := false
	anyStale := false
	for _, l := range chargedToInspect {
		if d.lifeCtx.Err() != nil {
			return
		}
		sn := leaseSliceName(enum.Class(l.Class), l.ID)
		hint, _ := d.inspectChargedLeaseDBus(l, listedActiveSlices[sn], false, l.EnforcementFailed == 0)
		if d.lifeCtx.Err() != nil {
			return
		}
		toSteady := func(h reconcileLeaseHint) steadyLeaseHint {
			return steadyLeaseHint{
				leaseID:         h.leaseID,
				sliceName:       h.sliceName,
				trackGen:        h.trackGen,
				rescanGen:       h.rescanGen,
				fullRescan:      fullRescan,
				fromReconcile:   true,
				dbusActive:      h.dbusActive,
				dbusPropsOK:     h.dbusPropsOK,
				dbusErr:         h.dbusErr,
				watchErr:        h.watchErr,
				recreated:       h.recreated,
				kernelCorrected: h.kernelCorrected,
				setPropErr:      h.setPropErr,
			}
		}
		resp := d.sendWriter(d.lifeCtx, writerReq{
			kind:        cmdInspectSteadyLease,
			steadyLease: toSteady(hint),
		})
		if resp.apiErr != nil {
			return
		}
		r, _ := resp.body.(steadyLeaseReply)
		if r.needKernelCorrect {
			hint2, _ := d.inspectChargedLeaseDBus(l, listedActiveSlices[sn], true, true)
			if d.lifeCtx.Err() != nil {
				return
			}
			resp2 := d.sendWriter(d.lifeCtx, writerReq{
				kind:        cmdInspectSteadyLease,
				steadyLease: toSteady(hint2),
			})
			if resp2.apiErr != nil {
				return
			}
			r, _ = resp2.body.(steadyLeaseReply)
		}
		anyInvalidated = anyInvalidated || r.invalidated
		anyStale = anyStale || r.stale
	}

	fResp := d.sendWriter(d.lifeCtx, writerReq{
		kind: cmdFinalizeLiveRescan,
		finalizeRescan: finalizeLiveRescanReq{
			rescanGen:      rgenBefore,
			fullRescan:     fullRescan,
			dbusOK:         true,
			anyInvalidated: anyInvalidated,
			anyStale:       anyStale,
		},
	})
	if fResp.apiErr != nil {
		return
	}

	// Page live orphan discovery across bounded writer turns, then inspect and commit one slice at a time (D-102).
	step, ok := d.discoverUnleasedSlices(listedLeaseSlices, false)
	if !ok {
		return
	}
	for _, unit := range step.recoveredPrepNames {
		if d.lifeCtx.Err() != nil {
			return
		}
		if h := d.inspectOrphanDBus(unit); h != nil {
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind:           cmdInspectSteadyUnleased,
				steadyUnleased: steadyUnleasedHint{hint: *h, isPrep: true},
			})
		}
	}
	for _, name := range step.unleasedNames {
		if d.lifeCtx.Err() != nil {
			return
		}
		if h := d.inspectOrphanDBus(name); h != nil {
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind:           cmdInspectSteadyUnleased,
				steadyUnleased: steadyUnleasedHint{hint: *h, isPrep: false},
			})
		}
	}
	if anyStale {
		d.triggerReconcile()
	}
}
func (d *Daemon) runGrantPrep(task prepTask) {
	deliver := func(resp writerResp) {
		if task.waitCh != nil {
			task.waitCh <- resp
		}
	}

	want := computeExpectedSliceProps(task.cpuTokens, task.memMiB, d.cfg.MemMaxPct)

	// R6-11 / amendment 4a4 (pinned rule 9):
	// ONE 10 s boot-clock deadline spans the entire preparation.
	// StartTransientUnit + job wait get 8 s (10 s minus 2 s inspection reserve),
	// and inspection & correction run in the remaining 2 s under prepCtx.
	prepDeadlineMs := task.startedBootMs + prepBoundMs
	startDeadlineMs := task.startedBootMs + prepBoundMs - prepInspectReserveMs
	prepCtx, prepTimedOut, releasePrep := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, prepDeadlineMs)
	defer releasePrep()

	// R6-5: Serialize with any in-flight cleanup StopUnit on the same slice.
	genBefore, rgenBefore, acquired := d.beginSlicePrep(prepCtx, task.sliceName)
	var prepLockOnce sync.Once
	releasePrepLock := func() {
		if acquired {
			prepLockOnce.Do(func() {
				d.endSlicePrep(task.sliceName)
			})
		}
	}
	defer releasePrepLock()

	var failOp contractv1.EnforcementPayloadOperation
	var failErr string
	var dbusPropsOK bool
	var dbusActive bool
	var dbusReachable bool
	var watchErr error

	if !acquired {
		failOp = contractv1.EnforcementPayloadOperationStartUnit
		failErr = "preparation timed out waiting for slice cleanup"
	} else {
		// Step 2 (ADR-0001 §7.1, pinned rule 9): StartTransientUnit + job wait within the 8 s start budget.
		startCtx, startTimedOut, releaseStart := withBootDeadlineCtx(prepCtx, d.opts.Clock, startDeadlineMs)
		jobCh := make(chan string, 1)
		_, startErr := d.opts.Systemd.StartTransientUnit(startCtx, task.sliceName, "replace", want.props, jobCh)

		if startErr == nil {
			select {
			case jobRes := <-jobCh:
				if jobRes != "done" {
					failOp = contractv1.EnforcementPayloadOperationJobWait
					failErr = "job " + jobRes
				}
			case <-startCtx.Done():
				failOp = contractv1.EnforcementPayloadOperationJobWait
				failErr = "job wait timed out"
			}
		} else if errors.Is(startErr, ErrManagerDisconnected) {
			releaseStart()
			d.triggerFatal(startErr)
			deliver(writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager disconnected"}})
			return
		} else if errors.Is(startErr, ErrUnitExists) {
			// Adopt an existing slice left by an earlier attempt (ADR-0001 §7.1 step 2, S-3e).
		} else if startTimedOut.Load() || prepTimedOut.Load() {
			failOp = contractv1.EnforcementPayloadOperationJobWait
			failErr = startErr.Error()
		} else {
			failOp = contractv1.EnforcementPayloadOperationStartUnit
			failErr = startErr.Error()
		}
		releaseStart()

		if d.lifeCtx.Err() != nil {
			deliver(writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "daemon stopping"}})
			return
		}

		// Step 3 (D-097): Arm watches and inspect/correct systemd properties in the 2 s reserve.
		// All cgroupfs reads (population, identity, memory.events) happen synchronously in handleFinishPrep.
		watchErr = d.armSliceWatches(task.sliceName)
		var inspOp contractv1.EnforcementPayloadOperation
		var inspErr string
		dbusPropsOK, dbusActive, dbusReachable, _, inspOp, inspErr = d.inspectAndCorrectSliceDBus(prepCtx, task.sliceName, want, false, true)

		if d.lifeCtx.Err() != nil {
			deliver(writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "daemon stopping"}})
			return
		}

		if !dbusPropsOK {
			if failOp == "" {
				failOp = inspOp
				failErr = inspErr
			}
			if failErr == "" {
				failErr = inspErr
			}
		}
	}

	releasePrep()

	wRes := d.sendWriter(d.lifeCtx, writerReq{
		kind: cmdFinishPrep,
		prepFinish: prepFinishHint{
			opID:          task.opID,
			leaseID:       task.leaseID,
			sliceName:     task.sliceName,
			startedBootMs: task.startedBootMs,
			dbusPropsOK:   dbusPropsOK,
			dbusActive:    dbusActive,
			dbusReachable: dbusReachable,
			watchErr:      watchErr,
			failOp:        failOp,
			failErr:       failErr,
			wantProps:     want,
			trackGen:      genBefore,
			rescanGen:     rgenBefore,
		},
	})

	// Release prep lock BEFORE enqueueing detached cleanup so stopSliceIfEmpty is not skipped.
	releasePrepLock()

	if wRes.apiErr != nil {
		deliver(wRes)
		return
	}

	reply, ok := wRes.body.(prepCommitReply)
	if !ok {
		deliver(wRes)
		return
	}
	switch reply.outcome {
	case prepOutcomeFailed, prepOutcomeAborted:
		if reply.needCleanupHold {
			req := cleanupReq{
				sliceName:   task.sliceName,
				trackGen:    genBefore,
				checkTrack:  false,
				opID:        reply.cleanupOpID,
				prepCleanup: true,
			}
			select {
			case d.stopSliceCh <- req:
			case <-d.lifeCtx.Done():
			}
		} else {
			d.disarmSliceWatches(task.sliceName)
		}
	case prepOutcomeGranted:
	}
	deliver(reply.resp)
}
