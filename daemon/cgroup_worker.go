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

type prepTask struct {
	leaseID       string
	class         enum.Class
	sliceName     string
	cpuTokens     int
	memMiB        int64
	startedBootMs int64
	waitCh        chan writerResp
}

type prepFinishData struct {
	leaseID         string
	sliceName       string
	sliceOK         bool
	failOp          contractv1.EnforcementPayloadOperation
	failErr         string
	initialMemEv    sliceMemEvents
	hasInitialMemEv bool
	wantProps       expectedSliceProps
}

type phaseBResult struct {
	verifiedIDs     []string
	missingDrainIDs []string
	emptyDrainUsage map[string]sliceUsage
	memBaselines    map[string]sliceMemEvents
	orphanPopulated []string
	slicesKept      int
	slicesStopped   int
	slicesOrphaned  int
}

type liveReconcileResult struct {
	verifiedIDs     []string
	verifiedGens    map[string]uint64
	missingDrainIDs []string
	memBaselines    map[string]sliceMemEvents
	orphanPopulated []string
	dbusOK          bool
}

type prepCommitOutcome int

const (
	prepOutcomeGranted prepCommitOutcome = iota
	prepOutcomeFailed
	prepOutcomeAborted
	prepOutcomeCommitFailed
)

type prepCommitReply struct {
	outcome prepCommitOutcome
	resp    writerResp
}

// withBootDeadlineCtx cancels a child context when clk.Boot() reaches deadlineMs (pinned rule 9).
// release stops the timer, cancels the context, and joins the watcher goroutine.
func withBootDeadlineCtx(parent context.Context, clk clock.Clock, deadlineMs int64) (context.Context, *atomic.Bool, func()) {
	ctx, cancel := context.WithCancel(parent)
	var timedOut atomic.Bool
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

func (d *Daemon) enqueueStopSlice(sliceName string) {
	if sliceName == "" {
		return
	}
	select {
	case d.stopSliceCh <- sliceName:
	default:
	}
}

func (d *Daemon) armSliceWatches(sliceName string) {
	if d.opts.Watcher == nil {
		return
	}
	dir := sliceRelPath(sliceName)
	if dir == "" {
		return
	}
	_ = d.opts.Watcher.Add(dir + "/cgroup.events")
	_ = d.opts.Watcher.Add(dir + "/memory.events")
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

// inspectAndCorrectSlice runs ADR-0001 §7.1 step 3: GetUnitProperties; if loaded+active but wrong
// properties, SetUnitProperties then GetUnitProperties again to confirm.
func (d *Daemon) inspectAndCorrectSlice(
	ctx context.Context,
	sliceName string,
	want expectedSliceProps,
) (ok bool, op contractv1.EnforcementPayloadOperation, errStr string) {
	props, err := d.opts.Systemd.GetUnitProperties(ctx, sliceName)
	if err != nil {
		return false, contractv1.EnforcementPayloadOperationStartUnit, err.Error()
	}
	if !sliceLoadedAndActive(props) {
		return false, contractv1.EnforcementPayloadOperationStartUnit, fmt.Sprintf("slice %s not active (%v/%v)", sliceName, props["LoadState"], props["ActiveState"])
	}
	if sliceMatchesProps(props, want) {
		return true, "", ""
	}
	if err := d.opts.Systemd.SetUnitProperties(ctx, sliceName, true, want.props...); err != nil {
		return false, contractv1.EnforcementPayloadOperationSetProperty, err.Error()
	}
	props2, err := d.opts.Systemd.GetUnitProperties(ctx, sliceName)
	if err != nil {
		return false, contractv1.EnforcementPayloadOperationSetProperty, err.Error()
	}
	if !sliceMatchesProps(props2, want) {
		return false, contractv1.EnforcementPayloadOperationSetProperty, "slice properties did not match after SetUnitProperties"
	}
	return true, "", ""
}

func (d *Daemon) ensureClassSlices(ctx context.Context) error {
	for _, spec := range classSliceSpecs {
		props := []UnitProperty{{Name: "CPUWeight", Value: spec.cpuWeight}}
		jobCh := make(chan string, 1)
		callCtx, _, release := withBootDeadlineCtx(ctx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		_, err := d.opts.Systemd.StartTransientUnit(callCtx, spec.name, "replace", props, jobCh)
		if err == nil {
			select {
			case res := <-jobCh:
				release()
				if res != "done" {
					return fmt.Errorf("class slice %s job %s", spec.name, res)
				}
			case <-callCtx.Done():
				release()
				return fmt.Errorf("class slice %s job wait: %w", spec.name, callCtx.Err())
			}
			continue
		}
		release()
		if !errors.Is(err, ErrUnitExists) {
			return err
		}
		// Already exists: verify CPUWeight and correct if needed.
		inspCtx, _, rel2 := withBootDeadlineCtx(ctx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		uprops, ierr := d.opts.Systemd.GetUnitProperties(inspCtx, spec.name)
		if ierr != nil {
			rel2()
			return ierr
		}
		if cw, ok := uint64Prop(uprops, "CPUWeight"); !ok || cw != spec.cpuWeight {
			if serr := d.opts.Systemd.SetUnitProperties(inspCtx, spec.name, true, props...); serr != nil {
				rel2()
				return serr
			}
		}
		rel2()
	}
	return nil
}

func (d *Daemon) stopSliceIfEmpty(ctx context.Context, sliceName string) bool {
	exists, populated, err := readSlicePopulated(d.opts.CgroupFS, sliceName)
	if err != nil || !exists || populated {
		return false
	}
	d.disarmSliceWatches(sliceName)
	stopCtx, _, release := withBootDeadlineCtx(ctx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	defer release()
	ch := make(chan string, 1)
	if _, err := d.opts.Systemd.StopUnit(stopCtx, sliceName, "replace", ch); err != nil {
		return false
	}
	select {
	case <-ch:
		return true
	case <-stopCtx.Done():
		return false
	}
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

	// Steady-state loop: process post-commit StopUnit requests and live slice reconciliation.
	for {
		select {
		case <-d.lifeCtx.Done():
			return
		case sliceName := <-d.stopSliceCh:
			d.stopSliceIfEmpty(d.lifeCtx, sliceName)
		case <-d.reconcileTriggerCh:
			// Drain any queued stops before reconciling so we don't report a just-released empty slice.
			for {
				select {
				case sliceName := <-d.stopSliceCh:
					d.stopSliceIfEmpty(d.lifeCtx, sliceName)
				default:
					goto doReconcile
				}
			}
		doReconcile:
			d.runLiveReconcileOnce()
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

	listCtx, _, relList := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	units, err := d.opts.Systemd.ListUnits(listCtx)
	relList()
	if err != nil {
		d.setCgroupHealth(false, true)
		return false
	}

	listedLeaseSlices := make(map[string]bool)
	for _, u := range units {
		if _, _, isLease := parseLeaseSliceName(u.Name); isLease {
			listedLeaseSlices[u.Name] = true
		}
	}

	// Read currently charged leases read-only outside the writer.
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
		return false
	}

	res := phaseBResult{
		emptyDrainUsage: make(map[string]sliceUsage),
		memBaselines:    make(map[string]sliceMemEvents),
	}
	chargedSlices := make(map[string]bool, len(chargedLeases))

	for _, l := range chargedLeases {
		sliceName := leaseSliceName(enum.Class(l.Class), l.ID)
		chargedSlices[sliceName] = true
		want := computeExpectedSliceProps(int(l.CpuTokens), l.MemMib, d.cfg.MemMaxPct)
		exists := listedLeaseSlices[sliceName]

		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateDraining:
			if !exists {
				// Draining with slice missing -> end with reset receipt (ADR-0001 §8, S-13b).
				res.missingDrainIDs = append(res.missingDrainIDs, l.ID)
				continue
			}
			inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			ok, _, _ := d.inspectAndCorrectSlice(inspCtx, sliceName, want)
			rel()
			if ok {
				res.verifiedIDs = append(res.verifiedIDs, l.ID)
				res.slicesKept++
			}
			d.armSliceWatches(sliceName)
			if ev, _, merr := readSliceMemEvents(d.opts.CgroupFS, sliceName); merr == nil {
				res.memBaselines[l.ID] = ev
			}
			if cgExists, populated, cerr := readSlicePopulated(d.opts.CgroupFS, sliceName); cerr == nil && cgExists && !populated {
				res.emptyDrainUsage[l.ID] = readSliceUsage(d.opts.CgroupFS, sliceName)
			}
		case contractv1.LeaseStateGranted:
			if !exists {
				// Granted with slice missing -> re-create slice (ADR-0001 §8).
				jobCh := make(chan string, 1)
				startCtx, _, relStart := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
				_, serr := d.opts.Systemd.StartTransientUnit(startCtx, sliceName, "replace", want.props, jobCh)
				if serr == nil {
					select {
					case <-jobCh:
					case <-startCtx.Done():
					}
				}
				relStart()
			}
			inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
			ok, _, _ := d.inspectAndCorrectSlice(inspCtx, sliceName, want)
			rel()
			if ok {
				res.verifiedIDs = append(res.verifiedIDs, l.ID)
				res.slicesKept++
			}
			d.armSliceWatches(sliceName)
			if ev, _, merr := readSliceMemEvents(d.opts.CgroupFS, sliceName); merr == nil {
				res.memBaselines[l.ID] = ev
			}
		default:
		}
	}

	// Unleased lease slices: empty -> stop; populated -> orphan_slice, never stop (ADR-0001 §8).
	var unleasedNames []string
	for name := range listedLeaseSlices {
		if !chargedSlices[name] {
			unleasedNames = append(unleasedNames, name)
		}
	}
	slices.Sort(unleasedNames)
	for _, name := range unleasedNames {
		exists, populated, err := readSlicePopulated(d.opts.CgroupFS, name)
		if err != nil {
			continue
		}
		if !exists {
			continue
		}
		if populated {
			res.slicesOrphaned++
			res.orphanPopulated = append(res.orphanPopulated, name)
			continue
		}
		if d.stopSliceIfEmpty(d.lifeCtx, name) {
			res.slicesStopped++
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
		skipLeaseID = snap.preparing.LeaseID
	}

	listCtx, _, relList := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	units, err := d.opts.Systemd.ListUnits(listCtx)
	relList()
	if err != nil {
		d.setCgroupHealth(false, snap.classSlicesPresent)
		return
	}

	listedLeaseSlices := make(map[string]bool)
	for _, u := range units {
		if _, lid, isLease := parseLeaseSliceName(u.Name); isLease {
			if skipLeaseID != "" && lid == skipLeaseID {
				continue
			}
			listedLeaseSlices[u.Name] = true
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

	// Capture current removal generations from snapshot before inspecting slices.
	removalGens := snap.sliceRemovalGen
	res := liveReconcileResult{
		verifiedGens: make(map[string]uint64),
		memBaselines: make(map[string]sliceMemEvents),
		dbusOK:       true,
	}
	chargedSlices := make(map[string]bool, len(chargedLeases))
	for _, l := range chargedLeases {
		sliceName := leaseSliceName(enum.Class(l.Class), l.ID)
		chargedSlices[sliceName] = true
		if l.ID == skipLeaseID {
			continue
		}
		verified := l.VerifiedEpoch.Valid && l.VerifiedEpoch.Int64 == snap.epoch
		exists := listedLeaseSlices[sliceName]
		want := computeExpectedSliceProps(int(l.CpuTokens), l.MemMib, d.cfg.MemMaxPct)

		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateDraining:
			if !exists {
				res.missingDrainIDs = append(res.missingDrainIDs, l.ID)
				continue
			}
			if !verified {
				inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
				ok, _, _ := d.inspectAndCorrectSlice(inspCtx, sliceName, want)
				rel()
				if ok {
					res.verifiedIDs = append(res.verifiedIDs, l.ID)
					res.verifiedGens[l.ID] = removalGens[l.ID]
					d.armSliceWatches(sliceName)
					if ev, _, merr := readSliceMemEvents(d.opts.CgroupFS, sliceName); merr == nil {
						res.memBaselines[l.ID] = ev
					}
				}
			}
		case contractv1.LeaseStateGranted:
			if !exists || !verified {
				if !exists {
					jobCh := make(chan string, 1)
					startCtx, _, relStart := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
					_, serr := d.opts.Systemd.StartTransientUnit(startCtx, sliceName, "replace", want.props, jobCh)
					if serr == nil {
						select {
						case <-jobCh:
						case <-startCtx.Done():
						}
					}
					relStart()
				}
				inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
				ok, _, _ := d.inspectAndCorrectSlice(inspCtx, sliceName, want)
				rel()
				if ok {
					res.verifiedIDs = append(res.verifiedIDs, l.ID)
					res.verifiedGens[l.ID] = removalGens[l.ID]
					d.armSliceWatches(sliceName)
					if ev, _, merr := readSliceMemEvents(d.opts.CgroupFS, sliceName); merr == nil {
						res.memBaselines[l.ID] = ev
					}
				}
			}
		default:
		}
	}

	// Re-check preparing lease before stopping any unleased slice so we never touch a newly started preparation.
	if latest := d.snap.Load(); latest != nil && latest.preparing != nil {
		skipLeaseID = latest.preparing.LeaseID
	}

	var unleasedNames []string
	for name := range listedLeaseSlices {
		if !chargedSlices[name] {
			if _, lid, ok := parseLeaseSliceName(name); ok && skipLeaseID != "" && lid == skipLeaseID {
				continue
			}
			unleasedNames = append(unleasedNames, name)
		}
	}
	slices.Sort(unleasedNames)
	for _, name := range unleasedNames {
		exists, populated, err := readSlicePopulated(d.opts.CgroupFS, name)
		if err != nil || !exists {
			continue
		}
		if populated {
			res.orphanPopulated = append(res.orphanPopulated, name)
			continue
		}
		d.stopSliceIfEmpty(d.lifeCtx, name)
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

	want := computeExpectedSliceProps(task.cpuTokens, task.memMiB, d.cfg.MemMaxPct)

	// Step 2 (ADR-0001 §7.1): StartTransientUnit + wait JobRemoved, bounded at 10 s on Options.Clock.
	prepCtx, timedOut, releasePrep := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, task.startedBootMs+prepBoundMs)
	jobCh := make(chan string, 1)
	_, startErr := d.opts.Systemd.StartTransientUnit(prepCtx, task.sliceName, "replace", want.props, jobCh)

	var failOp contractv1.EnforcementPayloadOperation
	var failErr string
	if startErr == nil {
		select {
		case jobRes := <-jobCh:
			if jobRes != "done" {
				failOp = contractv1.EnforcementPayloadOperationJobWait
				failErr = "job " + jobRes
			}
		case <-prepCtx.Done():
			failOp = contractv1.EnforcementPayloadOperationJobWait
			failErr = "job wait timed out"
		}
	} else if errors.Is(startErr, ErrUnitExists) {
		// Adopt an existing slice left by an earlier attempt (ADR-0001 §7.1 step 2, S-3e).
	} else if timedOut.Load() {
		failOp = contractv1.EnforcementPayloadOperationJobWait
		failErr = startErr.Error()
	} else {
		failOp = contractv1.EnforcementPayloadOperationStartUnit
		failErr = startErr.Error()
	}
	releasePrep()

	if d.lifeCtx.Err() != nil {
		deliver(writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "daemon stopping"}})
		return
	}

	// Step 3 (ADR-0001 §7.1): Whatever the outcome of step 2, inspect the exact slice and correct if needed.
	inspCtx, _, releaseInsp := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	sliceOK, inspOp, inspErr := d.inspectAndCorrectSlice(inspCtx, task.sliceName, want)
	releaseInsp()

	if d.lifeCtx.Err() != nil {
		deliver(writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "daemon stopping"}})
		return
	}

	if !sliceOK && failOp == "" {
		failOp = inspOp
		failErr = inspErr
	}
	if !sliceOK && failErr == "" {
		failErr = inspErr
	}

	var initMemEv sliceMemEvents
	var hasInitMemEv bool
	if sliceOK {
		d.armSliceWatches(task.sliceName)
		if ev, _, err := readSliceMemEvents(d.opts.CgroupFS, task.sliceName); err == nil {
			initMemEv = ev
			hasInitMemEv = true
		}
	}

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
			sliceOK:         sliceOK,
			failOp:          failOp,
			failErr:         failErr,
			initialMemEv:    initMemEv,
			hasInitialMemEv: hasInitMemEv,
			wantProps:       want,
		},
	})

	if wRes.apiErr != nil {
		// Writer did not run (e.g., stopping).
		if sliceOK {
			d.stopSliceIfEmpty(d.lifeCtx, task.sliceName)
		}
		deliver(wRes)
		return
	}

	reply, ok := wRes.body.(prepCommitReply)
	if !ok {
		deliver(wRes)
		return
	}
	switch reply.outcome {
	case prepOutcomeAborted, prepOutcomeCommitFailed:
		if sliceOK {
			d.stopSliceIfEmpty(d.lifeCtx, task.sliceName)
		}
	case prepOutcomeGranted, prepOutcomeFailed:
	}
	deliver(reply.resp)
}
