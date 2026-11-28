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

type sliceObservation struct {
	pop              slicePopulation
	cgID             cgroupIdentity
	identityReplaced bool
	usage            sliceUsage
	memCurrentBytes  int64
	sliceGen         uint64
	sessionGen       uint64
	hasSessionGen    bool
}

type hostReadRequest struct {
	readMem              bool
	gpuScan              bool
	expLeaseSlices       map[string]string
	expLeaseSessions     map[string]string
	releaseSliceName     string
	releaseSessionID     string
	closeSlices          map[string]string
	closeSessionID       string
	revokeSliceName      string
	revokeSessionID      string
	cgroupEventSlice     string
	cgroupEventSessionID string
	memEventSlice        string
}

type dueHostReads struct {
	hasGPU     bool
	gpuScanGen uint64
	gpuSamples []gpuHolderSample
	gpuScanErr error
	expLeases  map[string]sliceObservation
}

type sliceRemovedPayload struct {
	leaseID   string
	sliceName string
	gen       uint64
}

type cgroupEventsPayload struct {
	leaseID   string
	sliceName string
	obs       sliceObservation
}

type memoryEventsPayload struct {
	leaseID   string
	sliceName string
	ev        sliceMemEvents
	curBytes  int64
	sliceGen  uint64
	readErr   bool
}

type periodicReinspectResult struct {
	modePrereqsOK   bool
	sliceGens       map[string]uint64
	invalidatedIDs  []string
	emptyDrainUsage map[string]sliceObservation
	missingDrainIDs []string
	memEvents       map[string]memoryEventsPayload
	countersLostIDs []string
	cgIDs           map[string]cgroupIdentity
}

type prepTask struct {
	leaseID       string
	sliceName     string
	cpuTokens     int
	memMiB        int64
	startedBootMs int64
	waitCh        chan writerResp
}

type prepFinishData struct {
	leaseID         string
	sliceName       string
	sliceGen        uint64
	startedBootMs   int64
	sliceOK         bool
	sliceAbsent     bool
	needCleanupHold bool
	failOp          contractv1.EnforcementPayloadOperation
	failErr         string
	initialMemEv    sliceMemEvents
	hasInitialMemEv bool
	wantProps       expectedSliceProps
	verifiedGen     uint64
	verifiedRGen    uint64
	cgID            cgroupIdentity
	orphanPopulated string
}

// An explicit absent observation releases a charge. A skipped slice or an
// incomplete unit listing gives the writer no evidence to release it.
type orphanObservation struct {
	name string
	pop  slicePopulation
	gen  uint64
}

type phaseBResult struct {
	verifiedIDs       []string
	verifiedGens      map[string]uint64
	sliceGens         map[string]uint64
	verifiedCgroup    map[string]cgroupIdentity
	countersLostIDs   []string
	missingDrainIDs   []string
	emptyDrainUsage   map[string]sliceObservation
	memSamples        map[string]memoryEventsPayload
	orphans           []orphanObservation
	resolvedPrepUnits []string
	modePrereqsOK     bool
	rescanGen         uint64
	slicesKept        int
	slicesStopped     int
	slicesOrphaned    int
}

type liveReconcileResult struct {
	verifiedIDs     []string
	verifiedGens    map[string]uint64
	sliceGens       map[string]uint64
	verifiedCgroup  map[string]cgroupIdentity
	countersLostIDs []string
	invalidatedIDs  []string
	missingDrainIDs []string
	emptyDrainUsage map[string]sliceObservation
	memSamples      map[string]memoryEventsPayload
	orphans         []orphanObservation
	modePrereqsOK   bool
	rescanGen       uint64
	fullRescan      bool
	dbusOK          bool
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
	cleanupGen      uint64
	resp            writerResp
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

func (d *Daemon) observeSliceForRelease(sliceName, sessionID string) sliceObservation {
	// Capture the durable slice and session generations BEFORE the first host read (review 0015 item 1).
	sliceGen := d.currentSliceGen(sliceName)
	var sessGen uint64
	hasSessGen := false
	if sessionID != "" {
		sessGen = d.currentSessionGen(sessionID)
		hasSessGen = true
	}
	cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
	pop, _ := readSlicePopulation(d.opts.CgroupFS, sliceName)
	obs := sliceObservation{
		pop:           pop,
		cgID:          cgBefore,
		sliceGen:      sliceGen,
		sessionGen:    sessGen,
		hasSessionGen: hasSessGen,
	}
	if pop == popEmpty {
		obs.usage = readSliceUsage(d.opts.CgroupFS, sliceName)
		if obs.usage.measured && (obs.usage.memHighEvents > 0 || obs.usage.memMaxEvents > 0) {
			if curBytes, err := readSliceMemCurrent(d.opts.CgroupFS, sliceName); err == nil {
				obs.memCurrentBytes = curBytes
			}
		}
		cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
		if beforeErr != nil || afterErr != nil || !cgBefore.valid || !cgAfter.valid || cgBefore.replacedBy(cgAfter) {
			obs.identityReplaced = true
			obs.usage = sliceUsage{measured: false}
		} else {
			obs.cgID = cgAfter
		}
	} else if pop != popAbsent {
		if cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName); afterErr == nil {
			if beforeErr == nil && cgBefore.replacedBy(cgAfter) {
				obs.identityReplaced = true
			}
			obs.cgID = cgAfter
		}
	}
	return obs
}

func (d *Daemon) observeSliceForRevoke(sliceName, sessionID string) sliceObservation {
	// Capture the durable slice and session generations BEFORE the first host read (review 0015 items 1 & 3).
	sliceGen := d.currentSliceGen(sliceName)
	var sessGen uint64
	hasSessGen := false
	if sessionID != "" {
		sessGen = d.currentSessionGen(sessionID)
		hasSessGen = true
	}
	cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
	obs := sliceObservation{
		pop:           popPopulated,
		cgID:          cgBefore,
		sliceGen:      sliceGen,
		sessionGen:    sessGen,
		hasSessionGen: hasSessGen,
	}
	obs.usage = readSliceUsage(d.opts.CgroupFS, sliceName)
	if obs.usage.measured && (obs.usage.memHighEvents > 0 || obs.usage.memMaxEvents > 0) {
		if curBytes, err := readSliceMemCurrent(d.opts.CgroupFS, sliceName); err == nil {
			obs.memCurrentBytes = curBytes
		}
	}
	cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
	if beforeErr != nil || afterErr != nil || !cgBefore.valid || !cgAfter.valid || cgBefore.replacedBy(cgAfter) {
		obs.identityReplaced = true
		obs.usage = sliceUsage{measured: false}
	} else {
		obs.cgID = cgAfter
	}
	return obs
}

func (d *Daemon) observeEmptyDrainAtGen(sliceName string, sliceGen uint64, priorCG cgroupIdentity) sliceObservation {
	cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
	obs := sliceObservation{
		pop:      popEmpty,
		cgID:     cgBefore,
		sliceGen: sliceGen,
	}
	obs.usage = readSliceUsage(d.opts.CgroupFS, sliceName)
	if obs.usage.measured && (obs.usage.memHighEvents > 0 || obs.usage.memMaxEvents > 0) {
		if curBytes, err := readSliceMemCurrent(d.opts.CgroupFS, sliceName); err == nil {
			obs.memCurrentBytes = curBytes
		}
	}
	cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
	if beforeErr != nil || afterErr != nil || !cgBefore.valid || !cgAfter.valid ||
		cgBefore.replacedBy(cgAfter) || (priorCG.valid && priorCG.replacedBy(cgAfter)) {
		obs.identityReplaced = true
		obs.usage = sliceUsage{measured: false}
	} else {
		obs.cgID = cgAfter
	}
	return obs
}

func (d *Daemon) executeHostReadRequest(req hostReadRequest, dst *writerReq) {
	if req.readMem {
		if mem, err := readMemInfo(d.opts.ProcFS); err == nil {
			dst.mem = mem
		}
	}
	if req.gpuScan {
		gen := d.gpuScanGenSeq.Add(1)
		samples, err := scanGPUHolders(d.opts.ProcFS)
		dst.dueReads.hasGPU = true
		dst.dueReads.gpuScanGen = gen
		dst.dueReads.gpuSamples = samples
		dst.dueReads.gpuScanErr = err
	}
	if len(req.expLeaseSlices) > 0 {
		if dst.dueReads.expLeases == nil {
			dst.dueReads.expLeases = make(map[string]sliceObservation, len(req.expLeaseSlices))
		}
		for lid, sn := range req.expLeaseSlices {
			dst.dueReads.expLeases[lid] = d.observeSliceForRelease(sn, req.expLeaseSessions[lid])
		}
	}
	if req.releaseSliceName != "" {
		dst.releaseObs = d.observeSliceForRelease(req.releaseSliceName, req.releaseSessionID)
		dst.hasReleaseObs = true
	}
	if len(req.closeSlices) > 0 {
		if dst.closeObs == nil {
			dst.closeObs = make(map[string]sliceObservation, len(req.closeSlices))
		}
		for lid, sn := range req.closeSlices {
			dst.closeObs[lid] = d.observeSliceForRelease(sn, req.closeSessionID)
		}
		dst.hasCloseObs = true
	}
	if req.revokeSliceName != "" {
		dst.revokeObs = d.observeSliceForRevoke(req.revokeSliceName, req.revokeSessionID)
		dst.hasRevokeObs = true
	}
	if req.cgroupEventSlice != "" {
		dst.cgroupEventsEv.obs = d.observeSliceForRelease(req.cgroupEventSlice, req.cgroupEventSessionID)
	}
	if req.memEventSlice != "" {
		gen := d.currentSliceGen(req.memEventSlice)
		cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, req.memEventSlice)
		mev, curBytes, err := readSliceMemEvents(d.opts.CgroupFS, req.memEventSlice)
		cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, req.memEventSlice)
		dst.memoryEventsEv.sliceGen = gen
		if err != nil || beforeErr != nil || afterErr != nil || (cgBefore.valid && cgBefore.replacedBy(cgAfter)) {
			dst.memoryEventsEv.readErr = true
		} else {
			dst.memoryEventsEv.readErr = false
			dst.memoryEventsEv.ev = mev
			dst.memoryEventsEv.curBytes = curBytes
		}
	}
}

func (d *Daemon) timerHostWorkerLoop() {
	for {
		select {
		case <-d.stopCh:
			return
		case hreq := <-d.timerHostWorkCh:
			wreq := writerReq{kind: cmdTimerDueWork}
			d.executeHostReadRequest(hreq, &wreq)
			_ = d.sendWriter(d.lifeCtx, wreq)
		}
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
				dueReads: dueHostReads{
					hasGPU:     true,
					gpuScanGen: gen,
					gpuSamples: samples,
					gpuScanErr: err,
				},
			})
		}
	}
}

// syncHostEvents drains all pending watcher/rescan events through eventWorkerLoop
// before the calling HTTP handler proceeds (step-4 pinned rule 4, R6-14).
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

		if ev.Removed {
			// R6-3: Bump slice generation even while queued (in preparation) so prep cannot commit
			// a replaced slice; persist verified_epoch=NULL for granted/draining; ignore terminal leases.
			var st contractv1.LeaseState
			found := false
			if snap := d.snap.Load(); snap != nil {
				for _, l := range snap.activeLeases {
					if l.ID == leaseID {
						st = contractv1.LeaseState(l.State)
						found = true
						break
					}
				}
			}
			if !found {
				return
			}
			switch st {
			case contractv1.LeaseStateQueued:
				d.bumpSliceRemoval(sliceName, leaseID, false)
				return
			case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
				gen := d.bumpSliceRemoval(sliceName, leaseID, true)
				_ = d.sendWriter(d.lifeCtx, writerReq{
					kind: cmdSliceRemoved,
					sliceRemovedEv: sliceRemovedPayload{
						leaseID:   leaseID,
						sliceName: sliceName,
						gen:       gen,
					},
				})
				return
			default:
				return
			}
		}

		switch fileName {
		case "cgroup.events":
			snap := d.snap.Load()
			isDraining := false
			sessID := ""
			if snap != nil {
				for _, l := range snap.activeLeases {
					if l.ID == leaseID && contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining {
						isDraining = true
						sessID = l.SessionID
						break
					}
				}
			}
			if !isDraining {
				return
			}
			obs := d.observeSliceForRelease(sliceName, sessID)
			mem, _ := readMemInfo(d.opts.ProcFS)
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind: cmdCgroupEventsResult,
				mem:  mem,
				cgroupEventsEv: cgroupEventsPayload{
					leaseID:   leaseID,
					sliceName: sliceName,
					obs:       obs,
				},
			})
		case "memory.events":
			snap := d.snap.Load()
			isCharged := false
			alreadyAlerted := false
			if snap != nil {
				for _, l := range snap.activeLeases {
					if l.ID == leaseID {
						st := contractv1.LeaseState(l.State)
						if st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining {
							isCharged = true
							alreadyAlerted = l.MemThrottleAlertedAtMs.Valid
						}
						break
					}
				}
			}
			if !isCharged || alreadyAlerted {
				return
			}
			gen := d.currentSliceGen(sliceName)
			cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
			mev, curBytes, err := readSliceMemEvents(d.opts.CgroupFS, sliceName)
			if err != nil {
				return
			}
			cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
			if beforeErr != nil || afterErr != nil || (cgBefore.valid && cgBefore.replacedBy(cgAfter)) {
				d.triggerReconcile()
				return
			}
			_ = d.sendWriter(d.lifeCtx, writerReq{
				kind: cmdMemoryEventsResult,
				memoryEventsEv: memoryEventsPayload{
					leaseID:   leaseID,
					sliceName: sliceName,
					ev:        mev,
					curBytes:  curBytes,
					sliceGen:  gen,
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

// inspectAndCorrectSlice runs ADR-0001 §7.1 step 3: GetUnitProperties; if loaded+active but wrong
// properties, SetUnitProperties then GetUnitProperties again to confirm.
func (d *Daemon) inspectAndCorrectSlice(
	ctx context.Context,
	sliceName string,
	want expectedSliceProps,
) (ok bool, op contractv1.EnforcementPayloadOperation, errStr string) {
	ok, _, op, errStr = d.inspectAndCorrectSliceWithAbsence(ctx, sliceName, want)
	return ok, op, errStr
}

// inspectAndCorrectSliceWithAbsence additionally reports absent=true ONLY when systemd confirmed
// the unit is not loaded/active AND CgroupFS confirmed popAbsent.
func (d *Daemon) inspectAndCorrectSliceWithAbsence(
	ctx context.Context,
	sliceName string,
	want expectedSliceProps,
) (ok bool, absent bool, op contractv1.EnforcementPayloadOperation, errStr string) {
	props, err := d.opts.Systemd.GetUnitProperties(ctx, sliceName)
	if err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
		}
		return false, false, contractv1.EnforcementPayloadOperationStartUnit, err.Error()
	}
	if !sliceLoadedAndActive(props) {
		pop, popErr := readSlicePopulation(d.opts.CgroupFS, sliceName)
		confirmedAbsent := popErr == nil && pop == popAbsent
		return false, confirmedAbsent, contractv1.EnforcementPayloadOperationStartUnit, fmt.Sprintf("slice %s not active (%v/%v)", sliceName, props["LoadState"], props["ActiveState"])
	}
	if sliceMatchesProps(props, want) {
		return true, false, "", ""
	}
	if err := d.opts.Systemd.SetUnitProperties(ctx, sliceName, true, want.props...); err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
		}
		return false, false, contractv1.EnforcementPayloadOperationSetProperty, err.Error()
	}
	props2, err := d.opts.Systemd.GetUnitProperties(ctx, sliceName)
	if err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
		}
		return false, false, contractv1.EnforcementPayloadOperationSetProperty, err.Error()
	}
	if !sliceMatchesProps(props2, want) {
		return false, false, contractv1.EnforcementPayloadOperationSetProperty, "slice properties did not match after SetUnitProperties"
	}
	return true, false, "", ""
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
	stopOutcomeStopped
	stopOutcomeAlreadyAbsent
	stopOutcomePopulated
	stopOutcomeUnreadable
)

// stopSliceIfEmpty stops an unleased, confirmed-empty slice using mode "fail" (R6-5, R6-21).
// Returns true ONLY when the slice is confirmed stopped (job "done" or verified absent).
// Watches are disarmed ONLY after the slice is confirmed stopped.
func (d *Daemon) stopSliceIfEmpty(ctx context.Context, req cleanupReq) bool {
	out, _ := d.stopSliceIfEmptyOutcome(ctx, req)
	return out == stopOutcomeStopped
}

func (d *Daemon) stopSliceIfEmptyOutcome(ctx context.Context, req cleanupReq) (stopSliceOutcome, string) {
	if err := ctx.Err(); err != nil {
		return stopOutcomeFailed, err.Error()
	}
	if !d.tryBeginSliceStop(req.sliceName, req.trackGen, req.checkTrack) {
		return stopOutcomeBusy, "slice stop blocked by active slice operation"
	}
	defer d.endSliceStop(req.sliceName)

	pop, err := readSlicePopulation(d.opts.CgroupFS, req.sliceName)
	if pop == popPopulated {
		return stopOutcomePopulated, "slice is populated"
	}
	if err != nil || pop == popUnknown {
		errStr := "cgroup.events unreadable"
		if err != nil {
			errStr = err.Error()
		}
		return stopOutcomeUnreadable, errStr
	}

	stopCtx, _, release := withBootDeadlineCtx(ctx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	defer release()

	if pop == popAbsent {
		absent, cerr := d.confirmSliceAbsent(stopCtx, req.sliceName)
		if cerr != nil {
			return stopOutcomeFailed, cerr.Error()
		}
		if absent {
			d.disarmSliceWatches(req.sliceName)
			return stopOutcomeAlreadyAbsent, ""
		}
	}

	// Check systemd unit state and ConsistsOf before stopping (R6-5).
	props, perr := d.opts.Systemd.GetUnitProperties(stopCtx, req.sliceName)
	if perr != nil {
		if errors.Is(perr, ErrManagerDisconnected) {
			d.triggerFatal(perr)
		}
		return stopOutcomeFailed, perr.Error()
	}
	if !sliceLoadedAndActive(props) {
		popNow, perrNow := readSlicePopulation(d.opts.CgroupFS, req.sliceName)
		if popNow == popAbsent {
			d.disarmSliceWatches(req.sliceName)
			return stopOutcomeAlreadyAbsent, ""
		}
		if popNow == popPopulated {
			return stopOutcomePopulated, "slice is populated"
		}
		if perrNow != nil || popNow == popUnknown {
			errStr := "cgroup.events unreadable"
			if perrNow != nil {
				errStr = perrNow.Error()
			}
			return stopOutcomeUnreadable, errStr
		}
		return stopOutcomeFailed, "slice inactive with lingering cgroup"
	}
	if hasNonEmptyConsistsOf(props) {
		return stopOutcomePopulated, "slice has active child units"
	}

	// Re-check cgroup population immediately before StopUnit.
	pop2, err2 := readSlicePopulation(d.opts.CgroupFS, req.sliceName)
	if pop2 == popPopulated {
		return stopOutcomePopulated, "slice is populated"
	}
	if err2 != nil || pop2 == popUnknown {
		errStr := "cgroup.events unreadable"
		if err2 != nil {
			errStr = err2.Error()
		}
		return stopOutcomeUnreadable, errStr
	}
	if pop2 != popEmpty {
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
		d.disarmSliceWatches(req.sliceName)
		return stopOutcomeStopped, ""
	case <-stopCtx.Done():
		// Verify whether the slice actually disappeared before counting it stopped (R6-21).
		checkCtx, _, relCheck := withBootDeadlineCtx(ctx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		p, cerr := d.opts.Systemd.GetUnitProperties(checkCtx, req.sliceName)
		relCheck()
		if cerr != nil {
			if errors.Is(cerr, ErrManagerDisconnected) {
				d.triggerFatal(cerr)
			}
			return stopOutcomeFailed, cerr.Error()
		}
		popAfter, perrAfter := readSlicePopulation(d.opts.CgroupFS, req.sliceName)
		if !sliceLoadedAndActive(p) && popAfter == popAbsent {
			d.disarmSliceWatches(req.sliceName)
			return stopOutcomeStopped, ""
		}
		if popAfter == popPopulated {
			return stopOutcomePopulated, "slice is populated"
		}
		if perrAfter != nil || popAfter == popUnknown {
			errStr := "cgroup.events unreadable"
			if perrAfter != nil {
				errStr = perrAfter.Error()
			}
			return stopOutcomeUnreadable, errStr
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
	readMem := func() memSnapshot {
		mem, err := readMemInfo(d.opts.ProcFS)
		if err != nil {
			return memSnapshot{}
		}
		return mem
	}
	switch out {
	case stopOutcomeStopped, stopOutcomeAlreadyAbsent:
		_ = d.sendWriter(d.lifeCtx, writerReq{
			kind: cmdFinishPrepCleanup,
			mem:  readMem(),
			prepCleanupDone: prepCleanupDonePayload{
				sliceName: req.sliceName,
				gen:       req.fenceGen,
				outcome:   prepCleanupStopped,
			},
		})
		return
	case stopOutcomePopulated:
		// R7-2 (pinned rule 19): release hold, report orphan_slice, keep capacity charged through orphan path, never stop.
		_ = d.sendWriter(d.lifeCtx, writerReq{
			kind: cmdFinishPrepCleanup,
			mem:  readMem(),
			prepCleanupDone: prepCleanupDonePayload{
				sliceName: req.sliceName,
				gen:       req.fenceGen,
				outcome:   prepCleanupOrphanPopulated,
				errStr:    errStr,
			},
		})
		return
	case stopOutcomeUnreadable:
		// R7-2 (pinned rule 19): release hold, report orphan_slice + enforcement_error alert, keep capacity charged, never stop.
		_ = d.sendWriter(d.lifeCtx, writerReq{
			kind: cmdFinishPrepCleanup,
			mem:  readMem(),
			prepCleanupDone: prepCleanupDonePayload{
				sliceName: req.sliceName,
				gen:       req.fenceGen,
				outcome:   prepCleanupOrphanUnreadable,
				errStr:    errStr,
			},
		})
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
				gen:       req.fenceGen,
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

// confirmSliceAbsent verifies that a slice missing from ListUnits is genuinely absent on both
// systemd (GetUnitProperties) and CgroupFS (popAbsent) in the same pass (R6-7, fail closed).
// Returns (absent=true, nil) only when both agree the slice is gone.
func (d *Daemon) confirmSliceAbsent(ctx context.Context, sliceName string) (absent bool, err error) {
	props, perr := d.opts.Systemd.GetUnitProperties(ctx, sliceName)
	if perr != nil {
		if errors.Is(perr, ErrManagerDisconnected) {
			d.triggerFatal(perr)
		}
		return false, perr
	}
	pop, cerr := readSlicePopulation(d.opts.CgroupFS, sliceName)
	if cerr != nil {
		return false, cerr
	}
	if !sliceLoadedAndActive(props) && pop == popAbsent {
		return true, nil
	}
	return false, nil
}

// Inspect cleanup candidates under the same per-slice exclusion as ordinary
// stops, fenced by the durable slice generation captured before the first read (review 0015 item 1).
// Population is sampled again if cleanup fails.
func (d *Daemon) inspectOrphan(name string) (*orphanObservation, bool) {
	genBefore := d.currentSliceGen(name)
	outcome, _ := d.stopSliceIfEmptyOutcome(d.lifeCtx, cleanupReq{sliceName: name})
	pop := popUnknown
	switch outcome {
	case stopOutcomeBusy:
		return nil, false
	case stopOutcomeStopped, stopOutcomeAlreadyAbsent:
		pop = popAbsent
	case stopOutcomePopulated:
		pop = popPopulated
	case stopOutcomeFailed:
		if observed, _ := readSlicePopulation(d.opts.CgroupFS, name); observed == popEmpty {
			pop = popEmpty
		}
	case stopOutcomeUnreadable:
	}
	return &orphanObservation{name: name, pop: pop, gen: genBefore}, outcome == stopOutcomeStopped
}

func (d *Daemon) runPhaseBOnce() bool {
	if d.lifeCtx.Err() != nil {
		return false
	}
	// R6-8: Confirm user manager identity before adopting any units.
	if err := d.checkManagerIdentity(); err != nil {
		return false
	}
	if err := d.ensureClassSlices(d.lifeCtx); err != nil {
		d.setCgroupHealth(false, false)
		return false
	}

	_, rgenBefore := d.sliceGen("")
	prereqsOK := readModePrerequisites(d.opts.CgroupFS)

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

	listedLeaseSlices := make(map[string]bool)
	listedActiveSlices := make(map[string]bool)
	for _, u := range units {
		if _, _, isLease := parseLeaseSliceName(u.Name); isLease {
			listedLeaseSlices[u.Name] = true
			if u.LoadState == "loaded" && u.ActiveState == "active" {
				listedActiveSlices[u.Name] = true
			}
		}
	}

	// Enumerate lease cgroup directories on the host as a second candidate source alongside ListUnits
	// and durable DB rows (review 0013 principle 1).
	hostLeaseDirs, err := listLeaseSliceDirs(d.opts.CgroupFS)
	if err != nil {
		return false
	}

	// Read active leases, persisted orphans, and persisted preparations read-only outside the writer.
	var chargedLeases []store.Lease
	var queuedLeases []store.Lease
	var persistedOrphans []store.OrphanSlice
	var persistedPreps []store.SlicePreparation
	if err := d.opts.Store.Read(d.lifeCtx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		active, err := q.ListActiveLeases(d.lifeCtx)
		if err != nil {
			return err
		}
		for _, l := range active {
			st := contractv1.LeaseState(l.State)
			switch st {
			case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
				chargedLeases = append(chargedLeases, l)
			case contractv1.LeaseStateQueued:
				queuedLeases = append(queuedLeases, l)
			default:
			}
		}
		persistedOrphans, err = q.ListOrphanSlices(d.lifeCtx)
		if err != nil {
			return err
		}
		persistedPreps, err = q.ListSlicePreparations(d.lifeCtx)
		return err
	}); err != nil {
		return false
	}

	res := phaseBResult{
		verifiedGens:    make(map[string]uint64),
		sliceGens:       make(map[string]uint64),
		verifiedCgroup:  make(map[string]cgroupIdentity),
		emptyDrainUsage: make(map[string]sliceObservation),
		memSamples:      make(map[string]memoryEventsPayload),

		modePrereqsOK: prereqsOK,
		rescanGen:     rgenBefore,
	}
	chargedSlices := make(map[string]bool, len(chargedLeases))

	for _, l := range chargedLeases {
		sliceName := leaseSliceName(enum.Class(l.Class), l.ID)
		chargedSlices[sliceName] = true
		durableGen := d.currentSliceGen(sliceName)
		res.sliceGens[l.ID] = durableGen
		// R6-23: Enforce the committed limits stored on the lease.
		want := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
		// R7-5: A slice listed as inactive (not loaded/active) is checked with confirmSliceAbsent
		// so a gone cgroup triggers re-creation (granted) or reset-end (draining) instead of looping forever.
		exists := listedActiveSlices[sliceName]
		genBefore, _ := d.sliceGen(sliceName)

		if !exists {
			// R6-7, R7-5: Absence counts when confirmed by GetUnitProperties + popAbsent.
			confCtx, _, relConf := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			absent, cerr := d.confirmSliceAbsent(confCtx, sliceName)
			relConf()
			if cerr != nil {
				// Fail closed: retry phase B instead of leaving unverified/ended (R6-10).
				return false
			}
			exists = !absent
		}

		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateDraining:
			if !exists {
				// Draining with slice confirmed absent -> end with reset receipt (ADR-0001 §8, S-13b).
				res.missingDrainIDs = append(res.missingDrainIDs, l.ID)
				continue
			}
			// Arm watches BEFORE inspecting properties/population (R6-3, R6-4).
			if err := d.armSliceWatches(sliceName); err != nil {
				return false
			}
			cgBefore, _ := statCgroupIdentity(d.opts.CgroupFS, sliceName)
			inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			ok, absentNow, _, _ := d.inspectAndCorrectSliceWithAbsence(inspCtx, sliceName, want)
			rel()
			if !ok {
				if absentNow {
					res.missingDrainIDs = append(res.missingDrainIDs, l.ID)
					continue
				}
				// R6-10: Fail closed — retry phase B instead of exiting recovery with unverified lease.
				return false
			}
			pop, perr := readSlicePopulation(d.opts.CgroupFS, sliceName)
			if perr != nil || pop == popUnknown {
				// R6-1: Unknown population blocks release and reclaim; retry phase B.
				return false
			}
			cgID, cgErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
			if cgErr != nil || (cgBefore.valid && cgBefore.replacedBy(cgID)) {
				return false
			}
			res.verifiedIDs = append(res.verifiedIDs, l.ID)
			res.verifiedGens[l.ID] = genBefore
			res.verifiedCgroup[l.ID] = cgID
			res.slicesKept++
			if ev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, sliceName); merr == nil {
				res.memSamples[l.ID] = memoryEventsPayload{
					leaseID:   l.ID,
					sliceName: sliceName,
					ev:        ev,
					curBytes:  curBytes,
					sliceGen:  durableGen,
				}
			}
			if pop == popEmpty {
				res.emptyDrainUsage[l.ID] = d.observeEmptyDrainAtGen(sliceName, durableGen, cgID)
			}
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
				// Granted with slice confirmed absent -> re-create slice (ADR-0001 §8).
				if !recreateGranted() {
					return false
				}
			}
			// Arm watches BEFORE inspecting properties/population (R6-3, R6-4).
			if err := d.armSliceWatches(sliceName); err != nil {
				return false
			}
			cgBefore, _ := statCgroupIdentity(d.opts.CgroupFS, sliceName)
			inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			ok, absentNow, _, _ := d.inspectAndCorrectSliceWithAbsence(inspCtx, sliceName, want)
			rel()
			if !ok && absentNow && !recreated {
				// R7-5: Slice became inactive+absent right before inspection -> re-create once and re-inspect.
				if !recreateGranted() {
					return false
				}
				if err := d.armSliceWatches(sliceName); err != nil {
					return false
				}
				cgBefore, _ = statCgroupIdentity(d.opts.CgroupFS, sliceName)
				inspCtx2, _, rel2 := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
				ok, _, _ = d.inspectAndCorrectSlice(inspCtx2, sliceName, want)
				rel2()
			}
			if !ok {
				// R6-10: Fail closed — retry phase B until every charged lease slice is verified.
				return false
			}
			pop, perr := readSlicePopulation(d.opts.CgroupFS, sliceName)
			if perr != nil || pop == popUnknown {
				return false
			}
			cgID, cgErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
			if cgErr != nil || (cgBefore.valid && cgBefore.replacedBy(cgID)) {
				return false
			}
			res.verifiedIDs = append(res.verifiedIDs, l.ID)
			res.verifiedGens[l.ID] = genBefore
			res.verifiedCgroup[l.ID] = cgID
			if recreated {
				res.countersLostIDs = append(res.countersLostIDs, l.ID)
			}
			res.slicesKept++
			if ev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, sliceName); merr == nil {
				res.memSamples[l.ID] = memoryEventsPayload{
					leaseID:   l.ID,
					sliceName: sliceName,
					ev:        ev,
					curBytes:  curBytes,
					sliceGen:  durableGen,
				}
			}
		default:
		}
	}

	// Unleased lease slices: build candidate set from all three sources — DB rows (leases, orphans,
	// preparations), host cgroup directories, and ListUnits (review 0013 principle 1).
	// Empty -> stop; populated or unknown -> orphan_slice, never stop (R6-1, ADR-0001 §8).
	candidateSet := make(map[string]bool, len(listedLeaseSlices)+len(hostLeaseDirs)+len(persistedOrphans)+len(persistedPreps)+len(queuedLeases))
	for name := range listedLeaseSlices {
		candidateSet[name] = true
	}
	for _, name := range hostLeaseDirs {
		candidateSet[name] = true
	}
	for _, o := range persistedOrphans {
		candidateSet[o.Unit] = true
	}
	persistedPrepSet := make(map[string]bool, len(persistedPreps))
	for _, p := range persistedPreps {
		candidateSet[p.Unit] = true
		persistedPrepSet[p.Unit] = true
		if chargedSlices[p.Unit] {
			res.resolvedPrepUnits = append(res.resolvedPrepUnits, p.Unit)
		}
	}
	for _, l := range queuedLeases {
		candidateSet[leaseSliceName(enum.Class(l.Class), l.ID)] = true
	}
	var unleasedNames []string
	for name := range candidateSet {
		if !chargedSlices[name] {
			unleasedNames = append(unleasedNames, name)
		}
	}
	slices.Sort(unleasedNames)
	for _, name := range unleasedNames {
		obs, stopped := d.inspectOrphan(name)
		if stopped {
			res.slicesStopped++
		}
		if obs != nil {
			res.orphans = append(res.orphans, *obs)
			if obs.pop != popAbsent {
				res.slicesOrphaned++
			}
			if persistedPrepSet[name] {
				res.resolvedPrepUnits = append(res.resolvedPrepUnits, name)
			}
		}
	}
	slices.Sort(res.resolvedPrepUnits)

	// R6-7: Re-verify drain absences and empties right before sending to the writer
	// so observations cannot go stale behind other leases' D-Bus inspections.
	leaseSliceByID := make(map[string]string, len(chargedLeases))
	for _, l := range chargedLeases {
		leaseSliceByID[l.ID] = leaseSliceName(enum.Class(l.Class), l.ID)
	}
	if len(res.missingDrainIDs) > 0 {
		keptMissing := res.missingDrainIDs[:0]
		for _, lid := range res.missingDrainIDs {
			confCtx, _, relConf := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			absent, cerr := d.confirmSliceAbsent(confCtx, leaseSliceByID[lid])
			relConf()
			if cerr == nil && absent {
				keptMissing = append(keptMissing, lid)
			}
		}
		res.missingDrainIDs = keptMissing
	}
	for lid, obs := range res.emptyDrainUsage {
		sn := leaseSliceByID[lid]
		pop, perr := readSlicePopulation(d.opts.CgroupFS, sn)
		cgNow, cgErr := statCgroupIdentity(d.opts.CgroupFS, sn)
		if perr != nil || pop != popEmpty || cgErr != nil || (obs.cgID.valid && obs.cgID.replacedBy(cgNow)) {
			delete(res.emptyDrainUsage, lid)
		}
	}

	mem, err := readMemInfo(d.opts.ProcFS)
	if err != nil {
		mem = memSnapshot{}
	}
	reply := d.sendWriter(d.lifeCtx, writerReq{
		kind:         cmdFinishPhaseB,
		mem:          mem,
		phaseBResult: res,
	})
	if reply.apiErr != nil {
		return false
	}
	d.setCgroupHealth(true, true)
	return true
}

// runPeriodicReinspectOnce authoritatively inspects every slice with a non-terminal lease
// (granted/draining) every 10 s on the injected clock so inotify is only a latency hint (R6-4).
func (d *Daemon) runPeriodicReinspectOnce() {
	if d.lifeCtx.Err() != nil {
		return
	}
	if err := d.checkManagerIdentity(); err != nil {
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

	prereqsOK := readModePrerequisites(d.opts.CgroupFS)

	var chargedLeases []store.Lease
	for _, l := range snap.activeLeases {
		st := contractv1.LeaseState(l.State)
		if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && l.ID != skipLeaseID {
			chargedLeases = append(chargedLeases, l)
		}
	}

	res := periodicReinspectResult{
		modePrereqsOK:   prereqsOK,
		sliceGens:       make(map[string]uint64, len(chargedLeases)),
		emptyDrainUsage: make(map[string]sliceObservation),
		memEvents:       make(map[string]memoryEventsPayload),
		cgIDs:           make(map[string]cgroupIdentity),
	}
	needReconcile := false

	for _, l := range chargedLeases {
		sliceName := leaseSliceName(enum.Class(l.Class), l.ID)
		durableGen := d.currentSliceGen(sliceName)
		res.sliceGens[l.ID] = durableGen
		want := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)

		inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		props, perr := d.opts.Systemd.GetUnitProperties(inspCtx, sliceName)
		rel()
		if perr != nil {
			if errors.Is(perr, ErrManagerDisconnected) {
				d.triggerFatal(perr)
				return
			}
			if l.VerifiedEpoch.Valid {
				d.markLeaseUnverifiedInMem(l.ID)
				res.invalidatedIDs = append(res.invalidatedIDs, l.ID)
			} else {
				d.markLeaseUnverifiedOnlyInMem(l.ID)
			}
			needReconcile = true
			continue
		}

		pop, cerr := readSlicePopulation(d.opts.CgroupFS, sliceName)
		active := sliceLoadedAndActive(props)

		if contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining && !active && pop == popAbsent {
			res.missingDrainIDs = append(res.missingDrainIDs, l.ID)
			continue
		}

		if cerr != nil || pop == popUnknown || !sliceMatchesProps(props, want) {
			// Drift, missing slice, or unreadable cgroup.events -> invalidate verification and trigger reconcile.
			if l.VerifiedEpoch.Valid {
				d.markLeaseUnverifiedInMem(l.ID)
				res.invalidatedIDs = append(res.invalidatedIDs, l.ID)
			} else {
				d.markLeaseUnverifiedOnlyInMem(l.ID)
			}
			needReconcile = true
			continue
		}

		var cgID cgroupIdentity
		if id, gerr := statCgroupIdentity(d.opts.CgroupFS, sliceName); gerr == nil {
			cgID = id
			res.cgIDs[l.ID] = id
		}

		if !l.MemThrottleAlertedAtMs.Valid {
			if mev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, sliceName); merr == nil {
				res.memEvents[l.ID] = memoryEventsPayload{
					leaseID:   l.ID,
					sliceName: sliceName,
					ev:        mev,
					curBytes:  curBytes,
					sliceGen:  durableGen,
				}
			}
		}

		if contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining && pop == popEmpty {
			res.emptyDrainUsage[l.ID] = d.observeEmptyDrainAtGen(sliceName, durableGen, cgID)
		}
	}

	changedPrereqs := prereqsOK != snap.modePrereqsOK
	hasWork := changedPrereqs || len(res.invalidatedIDs) > 0 || len(res.emptyDrainUsage) > 0 ||
		len(res.missingDrainIDs) > 0 || len(res.memEvents) > 0 || len(res.cgIDs) > 0
	if hasWork {
		mem, err := readMemInfo(d.opts.ProcFS)
		if err != nil {
			mem = memSnapshot{}
		}
		_ = d.sendWriter(d.lifeCtx, writerReq{
			kind:           cmdApplyPeriodicReinspect,
			mem:            mem,
			periodicResult: res,
		})
	}
	if needReconcile {
		d.triggerReconcile()
	}
}

func (d *Daemon) runLiveReconcileOnce() {
	if d.lifeCtx.Err() != nil {
		return
	}
	if err := d.checkManagerIdentity(); err != nil {
		return
	}
	snap := d.snap.Load()
	if snap == nil || snap.recovering {
		return
	}
	skipLeaseID := ""
	skipCleanupSlice := ""
	if snap.preparing != nil {
		skipLeaseID = snap.preparing.leaseID
	}
	if snap.prepCleanup != nil {
		skipCleanupSlice = snap.prepCleanup.sliceName
	}

	_, rgenBefore := d.sliceGen("")
	fullRescan := d.isWatcherRescanPending()
	prereqsOK := readModePrerequisites(d.opts.CgroupFS)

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

	listedLeaseSlices := make(map[string]bool)
	listedActiveSlices := make(map[string]bool)
	for _, u := range units {
		if _, lid, isLease := parseLeaseSliceName(u.Name); isLease {
			if skipLeaseID != "" && lid == skipLeaseID {
				continue
			}
			listedLeaseSlices[u.Name] = true
			if u.LoadState == "loaded" && u.ActiveState == "active" {
				listedActiveSlices[u.Name] = true
			}
		}
	}

	var chargedLeases []store.Lease
	if err := d.opts.Store.Read(d.lifeCtx, func(tx store.Tx) error {
		active, err := store.NewQueries(tx).ListActiveLeases(d.lifeCtx)
		if err != nil {
			return err
		}
		for _, l := range active {
			st := contractv1.LeaseState(l.State)
			if st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining {
				chargedLeases = append(chargedLeases, l)
			}
		}
		return nil
	}); err != nil {
		return
	}

	res := liveReconcileResult{
		verifiedGens:    make(map[string]uint64),
		sliceGens:       make(map[string]uint64),
		verifiedCgroup:  make(map[string]cgroupIdentity),
		emptyDrainUsage: make(map[string]sliceObservation),
		memSamples:      make(map[string]memoryEventsPayload),
		modePrereqsOK:   prereqsOK,
		rescanGen:       rgenBefore,
		fullRescan:      fullRescan,
		dbusOK:          true,
	}
	chargedSlices := make(map[string]bool, len(chargedLeases))
	for _, l := range chargedLeases {
		sliceName := leaseSliceName(enum.Class(l.Class), l.ID)
		chargedSlices[sliceName] = true
		if l.ID == skipLeaseID {
			continue
		}
		durableGen := d.currentSliceGen(sliceName)
		res.sliceGens[l.ID] = durableGen
		verified := l.VerifiedEpoch.Valid && l.VerifiedEpoch.Int64 == snap.epoch && !d.isConfirmBlockedInMem(l.ID)
		exists := listedActiveSlices[sliceName]
		want := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
		genBefore, _ := d.sliceGen(sliceName)

		invalidateLease := func(l store.Lease) {
			if l.VerifiedEpoch.Valid {
				res.invalidatedIDs = append(res.invalidatedIDs, l.ID)
				d.markLeaseUnverifiedInMem(l.ID)
			} else {
				d.markLeaseUnverifiedOnlyInMem(l.ID)
			}
		}

		if !exists {
			// R6-7, R7-5: Confirm absence via GetUnitProperties + popAbsent.
			confCtx, _, relConf := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			absent, cerr := d.confirmSliceAbsent(confCtx, sliceName)
			relConf()
			if cerr != nil {
				invalidateLease(l)
				continue
			}
			exists = !absent
		}

		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateDraining:
			if !exists {
				res.missingDrainIDs = append(res.missingDrainIDs, l.ID)
				continue
			}
			if !verified || fullRescan {
				if err := d.armSliceWatches(sliceName); err != nil {
					invalidateLease(l)
					continue
				}
				cgBefore, _ := statCgroupIdentity(d.opts.CgroupFS, sliceName)
				inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
				ok, _, _ := d.inspectAndCorrectSlice(inspCtx, sliceName, want)
				rel()
				pop, perr := readSlicePopulation(d.opts.CgroupFS, sliceName)
				cgID, cgErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
				if ok && perr == nil && pop != popUnknown && cgErr == nil && (!cgBefore.valid || !cgBefore.replacedBy(cgID)) {
					res.verifiedIDs = append(res.verifiedIDs, l.ID)
					res.verifiedGens[l.ID] = genBefore
					res.verifiedCgroup[l.ID] = cgID
					if ev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, sliceName); merr == nil {
						res.memSamples[l.ID] = memoryEventsPayload{
							leaseID:   l.ID,
							sliceName: sliceName,
							ev:        ev,
							curBytes:  curBytes,
							sliceGen:  durableGen,
						}
					}
					if pop == popEmpty {
						res.emptyDrainUsage[l.ID] = d.observeEmptyDrainAtGen(sliceName, durableGen, cgID)
					}
				} else {
					invalidateLease(l)
				}
			}
		case contractv1.LeaseStateGranted:
			if !exists || !verified || fullRescan {
				recreated := false
				if !exists {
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
						return
					}
					relStart()
					recreated = true
				}
				if err := d.armSliceWatches(sliceName); err != nil {
					invalidateLease(l)
					continue
				}
				cgBefore, _ := statCgroupIdentity(d.opts.CgroupFS, sliceName)
				inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
				ok, _, _ := d.inspectAndCorrectSlice(inspCtx, sliceName, want)
				rel()
				pop, perr := readSlicePopulation(d.opts.CgroupFS, sliceName)
				cgID, cgErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
				if ok && perr == nil && pop != popUnknown && cgErr == nil && (!cgBefore.valid || !cgBefore.replacedBy(cgID)) {
					res.verifiedIDs = append(res.verifiedIDs, l.ID)
					res.verifiedGens[l.ID] = genBefore
					res.verifiedCgroup[l.ID] = cgID
					if recreated {
						res.countersLostIDs = append(res.countersLostIDs, l.ID)
					}
					if ev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, sliceName); merr == nil {
						res.memSamples[l.ID] = memoryEventsPayload{
							leaseID:   l.ID,
							sliceName: sliceName,
							ev:        ev,
							curBytes:  curBytes,
							sliceGen:  durableGen,
						}
					}
				} else {
					invalidateLease(l)
				}
			}
		default:
		}
	}

	// Re-check preparing lease and active cleanup hold before stopping any unleased slice.
	if latest := d.snap.Load(); latest != nil {
		if latest.preparing != nil {
			skipLeaseID = latest.preparing.leaseID
		}
		if latest.prepCleanup != nil {
			skipCleanupSlice = latest.prepCleanup.sliceName
		}
	}

	// A previously observed orphan or host cgroup directory can be missing from ListUnits while its
	// cgroup is still present. Confirm it through the same cleanup path.
	for _, orphan := range snap.unleasedSlices {
		listedLeaseSlices[string(orphan.Unit)] = true
	}
	if hostDirs, derr := listLeaseSliceDirs(d.opts.CgroupFS); derr == nil {
		for _, name := range hostDirs {
			listedLeaseSlices[name] = true
		}
	}
	var unleasedNames []string
	for name := range listedLeaseSlices {
		if !chargedSlices[name] {
			if skipCleanupSlice != "" && name == skipCleanupSlice {
				continue
			}
			if _, lid, ok := parseLeaseSliceName(name); ok && skipLeaseID != "" && lid == skipLeaseID {
				continue
			}
			unleasedNames = append(unleasedNames, name)
		}
	}
	slices.Sort(unleasedNames)
	for _, name := range unleasedNames {
		obs, _ := d.inspectOrphan(name)
		if obs != nil {
			res.orphans = append(res.orphans, *obs)
		}
	}

	// R6-7: Re-verify drain absences and empties right before committing live reconcile.
	leaseSliceByID := make(map[string]string, len(chargedLeases))
	for _, l := range chargedLeases {
		leaseSliceByID[l.ID] = leaseSliceName(enum.Class(l.Class), l.ID)
	}
	if len(res.missingDrainIDs) > 0 {
		keptMissing := res.missingDrainIDs[:0]
		for _, lid := range res.missingDrainIDs {
			confCtx, _, relConf := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			absent, cerr := d.confirmSliceAbsent(confCtx, leaseSliceByID[lid])
			relConf()
			if cerr == nil && absent {
				keptMissing = append(keptMissing, lid)
			}
		}
		res.missingDrainIDs = keptMissing
	}
	for lid, obs := range res.emptyDrainUsage {
		sn := leaseSliceByID[lid]
		pop, perr := readSlicePopulation(d.opts.CgroupFS, sn)
		cgNow, cgErr := statCgroupIdentity(d.opts.CgroupFS, sn)
		if perr != nil || pop != popEmpty || cgErr != nil || (obs.cgID.valid && obs.cgID.replacedBy(cgNow)) {
			delete(res.emptyDrainUsage, lid)
		}
	}

	mem, err := readMemInfo(d.opts.ProcFS)
	if err != nil {
		mem = memSnapshot{}
	}
	_ = d.sendWriter(d.lifeCtx, writerReq{
		kind:            cmdApplyLiveReconcile,
		mem:             mem,
		reconcileResult: res,
	})
}

func (d *Daemon) runGrantPrep(task prepTask) {
	deliver := func(resp writerResp) {
		if task.waitCh != nil {
			task.waitCh <- resp
		}
	}

	if err := d.checkManagerIdentity(); err != nil {
		deliver(writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}})
		return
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
	// Capture durable slice generation BEFORE the first host read (review 0015 item 1).
	durableGenBefore := d.currentSliceGen(task.sliceName)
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
	var sliceOK bool
	var sliceAbsent bool
	var initMemEv sliceMemEvents
	var hasInitMemEv bool
	var cgID cgroupIdentity
	var orphanPopulated string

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

		// Step 3 (ADR-0001 §7.1, R6-1, R6-2, R6-3, R6-11, R7-2, R7-7, pinned rules 9, 19):
		// Arm watches and stat cgroup identity BEFORE inspection, inspect properties in the 2 s reserve
		// under prepCtx, AND ALWAYS read cgroup.events (even when inspection failed, R7-2).
		watchErr := d.armSliceWatches(task.sliceName)
		idBefore, idBeforeErr := statCgroupIdentity(d.opts.CgroupFS, task.sliceName)
		var inspOp contractv1.EnforcementPayloadOperation
		var inspErr string
		sliceOK, sliceAbsent, inspOp, inspErr = d.inspectAndCorrectSliceWithAbsence(prepCtx, task.sliceName, want)

		if d.lifeCtx.Err() != nil {
			deliver(writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "daemon stopping"}})
			return
		}

		if sliceOK {
			pop, popErr := readSlicePopulation(d.opts.CgroupFS, task.sliceName)
			switch {
			case pop == popPopulated:
				// R6-2, R7-2: Never adopt a populated slice into a fresh grant; report orphan.
				sliceOK = false
				inspOp = contractv1.EnforcementPayloadOperationStartUnit
				inspErr = "existing slice is already populated"
				orphanPopulated = task.sliceName
			case popErr != nil || pop == popUnknown:
				// R6-1, R7-2 (pinned rule 19): Unreadable cgroup.events fails closed, reports orphan_slice
				// and raises enforcement_error {read_cgroup}, without entering an unstoppable cleanup hold.
				sliceOK = false
				inspOp = contractv1.EnforcementPayloadOperationReadCgroup
				if popErr != nil {
					inspErr = "read cgroup.events: " + popErr.Error()
				} else {
					inspErr = "slice cgroup.events unreadable"
				}
				orphanPopulated = task.sliceName
			case pop == popAbsent:
				sliceOK = false
				inspOp = contractv1.EnforcementPayloadOperationStartUnit
				inspErr = "slice cgroup.events unavailable"
			case watchErr != nil:
				// R6-4: Fail closed if watches could not be armed.
				sliceOK = false
				inspOp = contractv1.EnforcementPayloadOperationStartUnit
				inspErr = watchErr.Error()
			default:
				idAfter, idAfterErr := statCgroupIdentity(d.opts.CgroupFS, task.sliceName)
				curGen, curRGen := d.sliceGen(task.sliceName)
				replaced := idBeforeErr == nil && idBefore.replacedBy(idAfter)
				if idAfterErr != nil || replaced || curGen != genBefore || curRGen != rgenBefore || d.isWatcherRescanPending() {
					sliceOK = false
					inspOp = contractv1.EnforcementPayloadOperationStartUnit
					inspErr = "slice changed during verification"
				} else {
					cgID = idAfter
					if ev, _, merr := readSliceMemEvents(d.opts.CgroupFS, task.sliceName); merr == nil {
						initMemEv = ev
						hasInitMemEv = true
					}
				}
			}
		} else if !sliceAbsent {
			// R7-2 (pinned rule 19): Read population even when inspection failed so a populated or
			// unreadable slice is converted immediately to orphan_slice instead of wedging a cleanup hold.
			pop, popErr := readSlicePopulation(d.opts.CgroupFS, task.sliceName)
			switch {
			case pop == popPopulated:
				orphanPopulated = task.sliceName
			case popErr != nil || pop == popUnknown:
				orphanPopulated = task.sliceName
				failOp = contractv1.EnforcementPayloadOperationReadCgroup
				if popErr != nil {
					failErr = "read cgroup.events: " + popErr.Error()
				} else {
					failErr = "slice cgroup.events unreadable"
				}
			}
		}

		if !sliceOK && (failOp == "" || inspOp == contractv1.EnforcementPayloadOperationReadCgroup) {
			failOp = inspOp
			failErr = inspErr
		}
		if !sliceOK && failErr == "" {
			failErr = inspErr
		}
	}

	releasePrep()

	// Pinned rules 9 & 19: hold capacity and block other preparations whenever inspection did not
	// verify the slice and did not prove it absent, EXCEPT when the slice is already populated or
	// unreadable (converted to orphan_slice with capacity charged through the orphan path).
	needCleanupHold := !sliceOK && !sliceAbsent && orphanPopulated == ""

	mem, err := readMemInfo(d.opts.ProcFS)
	if err != nil {
		mem = memSnapshot{}
	}

	wRes := d.sendWriter(d.lifeCtx, writerReq{
		kind: cmdFinishPrep,
		mem:  mem,
		prepFinish: prepFinishData{
			leaseID:         task.leaseID,
			sliceName:       task.sliceName,
			sliceGen:        durableGenBefore,
			startedBootMs:   task.startedBootMs,
			sliceOK:         sliceOK,
			sliceAbsent:     sliceAbsent,
			needCleanupHold: needCleanupHold,
			failOp:          failOp,
			failErr:         failErr,
			initialMemEv:    initMemEv,
			hasInitialMemEv: hasInitMemEv,
			wantProps:       want,
			verifiedGen:     genBefore,
			verifiedRGen:    rgenBefore,
			cgID:            cgID,
			orphanPopulated: orphanPopulated,
		},
	})

	// Release prep lock BEFORE enqueueing detached cleanup so stopSliceIfEmpty is not skipped.
	releasePrepLock()

	enqueueCleanup := func(hold bool, cleanupGen uint64) {
		if orphanPopulated != "" {
			// Never stop a populated orphan slice.
			return
		}
		if sliceAbsent {
			d.disarmSliceWatches(task.sliceName)
			return
		}
		// R6-11, R6-20, pinned rule 9: Detach cleanup to cgroupWorkerLoop on every non-granted outcome.
		if hold {
			req := cleanupReq{
				sliceName:   task.sliceName,
				trackGen:    genBefore,
				checkTrack:  false,
				fenceGen:    cleanupGen,
				prepCleanup: true,
			}
			select {
			case d.stopSliceCh <- req:
			case <-d.lifeCtx.Done():
			}
			return
		}
		d.enqueueStopSlice(cleanupReq{
			sliceName:  task.sliceName,
			trackGen:   genBefore,
			checkTrack: true,
		})
	}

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
	case prepOutcomeFailed:
		enqueueCleanup(reply.needCleanupHold, reply.cleanupGen)
	case prepOutcomeAborted:
		enqueueCleanup(reply.needCleanupHold, reply.cleanupGen)
	case prepOutcomeGranted:
	}
	deliver(reply.resp)
}
