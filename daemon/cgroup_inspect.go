//go:build linux

package daemon

import (
	"errors"
	"slices"
	"strings"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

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
	}
}

// inspectUnleased stops each empty unleased slice over D-Bus and hands the writer one at a time.
func (d *Daemon) inspectUnleased(kind writerCmdKind, names []string) bool {
	for _, name := range names {
		if d.lifeCtx.Err() != nil {
			return false
		}
		if h := d.inspectOrphanDBus(name); h != nil {
			if resp := d.sendWriter(d.lifeCtx, writerReq{kind: kind, unleased: *h}); resp.apiErr != nil {
				return false
			}
		}
	}
	return true
}

// inspectLeasePropsDBus reads one lease's D-Bus properties without modifying systemd state.
func (d *Daemon) inspectLeasePropsDBus(l store.Lease) leaseHint {
	sliceName := leaseSliceName(enum.Class(l.Class), l.ID)
	want, storedLimitsOK := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
	inspCtx, _, rel := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	props, perr := d.opts.Systemd.GetUnitProperties(inspCtx, sliceName)
	rel()
	if perr != nil {
		if errors.Is(perr, ErrManagerDisconnected) {
			d.triggerFatal(perr)
		}
		return leaseHint{leaseID: l.ID, sliceName: sliceName, dbusErr: true}
	}
	return leaseHint{
		leaseID:     l.ID,
		sliceName:   sliceName,
		dbusActive:  sliceLoadedAndActive(props),
		dbusPropsOK: storedLimitsOK && sliceMatchesProps(props, want),
	}
}

// inspectLease inspects one charged lease for recovery or live reconcile (kind), and runs the one
// forced correction the writer may ask for. ok is false when the pass has to stop.
func (d *Daemon) inspectLease(kind writerCmdKind, l store.Lease, listedActive, fullRescan bool) (leaseReply, bool) {
	retry := l.EnforcementFailed != 0 && d.enforcementRetryOwed(l.ID)
	force, allow := false, l.EnforcementFailed == 0 || retry
	for {
		// Spent before the call so no concurrent pass sees the round as owed while systemd is being asked
		// given back below when the pass never reached SetUnitProperties.
		spent := d.spendEnforcementRetry(l.ID)
		hint, fail := d.inspectChargedLeaseDBus(l, listedActive, force, allow)
		hint.retry = retry
		if !hint.kernelCorrected {
			d.refundEnforcementRetry(l.ID, spent)
		}
		if d.lifeCtx.Err() != nil || (fail && kind == cmdRecoverLease) {
			return leaseReply{}, false
		}
		hint.fullRescan = fullRescan
		resp := d.sendWriter(d.lifeCtx, writerReq{kind: kind, lease: hint})
		r, ok := resp.body.(leaseReply)
		if resp.apiErr != nil {
			return leaseReply{}, false
		}
		if !ok || !r.needKernelCorrect || force {
			return r, true
		}
		force, allow = true, true
	}
}

// inspectChargedLeaseDBus runs D-Bus inspection (and recreation for granted leases when missing)
// outside the writer, delivering both SetUnitProperties success and error to the writer.
func (d *Daemon) inspectChargedLeaseDBus(
	l store.Lease,
	listedActive bool,
	forceSet bool,
	allowCorrect bool,
) (hint leaseHint, fatalOrDBusDown bool) {
	sliceName := leaseSliceName(enum.Class(l.Class), l.ID)
	want, storedLimitsOK := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
	allowCorrect = allowCorrect && storedLimitsOK
	genBefore, rgenSlice := d.sliceGen(sliceName)
	hint = leaseHint{
		leaseID:   l.ID,
		sliceName: sliceName,
		trackGen:  genBefore,
		rescanGen: rgenSlice,
		verify:    true,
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
			hint.recreated = true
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

// listLeaseSlices lists the lease slices systemd knows and which of them are loaded and active.
func (d *Daemon) listLeaseSlices() (listed []string, active map[string]bool, err error) {
	listCtx, _, relList := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	units, err := d.opts.Systemd.ListUnits(listCtx)
	relList()
	if err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
		}
		return nil, nil, err
	}
	active = make(map[string]bool)
	for _, u := range units {
		if _, _, isLease := parseLeaseSliceName(u.Name); isLease {
			listed = append(listed, u.Name)
			if u.LoadState == "loaded" && u.ActiveState == "active" {
				active[u.Name] = true
			}
		}
	}
	slices.Sort(listed)
	d.resetFailedRunUnits(units)
	return slices.Compact(listed), active, nil
}

// resetFailedRunUnits resets every failed hostres-L* unit this listing saw: a run unit (its own service
// or scope, not a lease slice) that systemd reports failed, logging each reset attempt. Runs after phase
// B's own listing and in each 10 min pass (both call listLeaseSlices).
func (d *Daemon) resetFailedRunUnits(units []UnitStatus) {
	for _, u := range units {
		if u.ActiveState != "failed" || !strings.HasPrefix(u.Name, "hostres-L") {
			continue
		}
		resetCtx, _, release := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
		err := d.opts.Systemd.ResetFailedUnit(resetCtx, u.Name)
		release()
		if err != nil {
			if errors.Is(err, ErrManagerDisconnected) {
				d.triggerFatal(err)
			}
			d.opts.Logger.Warn("reset failed run unit", "unit", u.Name, "err", err.Error())
		} else {
			d.opts.Logger.Info("reset failed run unit", "unit", u.Name)
		}
	}
}

// runPhaseBOnce recovers: it verifies or marks every charged lease, accounts for newly found slices
// and commits reclaim_done. It releases nothing.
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

		listed, active, err := d.listLeaseSlices()
		if err != nil {
			d.setCgroupHealth(false, true)
			return false
		}

		for _, l := range d.chargedLeases() {
			if accounted, _ := d.recoveryOutcome(l, rgenBefore, epoch); accounted {
				continue
			}
			r, ok := d.inspectLease(cmdRecoverLease, l, active[leaseSliceName(enum.Class(l.Class), l.ID)], true)
			if !ok || r.unusable {
				return false
			}
		}

		plan, ok := d.discoverUnleasedSlices(listed, true)
		if !ok || !d.inspectUnleased(cmdRecoverUnleased, plan.unleasedNames) {
			return false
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

// withChargedOrphans adds every charged orphan slice to names, sorted and without duplicates: a charged
// orphan holds capacity, so it must not wait for the 10 min reconcile once it empties.
func withChargedOrphans(names []string, charges map[string]orphanCharge) []string {
	seen := make(map[string]bool, len(names)+len(charges))
	for _, n := range names {
		seen[n] = true
	}
	var extra []string
	for n := range charges {
		if !seen[n] {
			extra = append(extra, n)
		}
	}
	slices.Sort(extra)
	return append(names, extra...)
}

// runPeriodicReinspectOnce is the steady-state pass: every charged lease, then the given orphans and
// every charged orphan, one unit at a time, each committed before the next is read. It runs right after reclaim_done and then
// every 10 s.
func (d *Daemon) runPeriodicReinspectOnce(orphans ...string) {
	snap := d.snap.Load()
	if d.lifeCtx.Err() != nil || snap == nil || snap.recovering {
		return
	}
	leases := d.chargedLeases()
	orphans = withChargedOrphans(orphans, snap.orphanCharges)
	if len(leases) == 0 && len(orphans) == 0 {
		_ = d.sendWriter(d.lifeCtx, writerReq{kind: cmdFinalizeLiveRescan})
		return
	}

	needReconcile := false
	for _, l := range leases {
		if d.lifeCtx.Err() != nil {
			return
		}
		if contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining {
			d.maybeStopStrays(l)
			if d.lifeCtx.Err() != nil {
				return
			}
		}
		resp := d.sendWriter(d.lifeCtx, writerReq{kind: cmdSteadyLease, lease: d.inspectLeasePropsDBus(l)})
		if r, ok := resp.body.(leaseReply); ok && r.needReconcile {
			needReconcile = true
		}
	}
	d.inspectUnleased(cmdSteadyUnleased, orphans)
	if needReconcile {
		d.triggerReconcile()
	}
}

func (d *Daemon) runLiveReconcileOnce() {
	snap := d.snap.Load()
	if d.lifeCtx.Err() != nil || snap == nil || snap.recovering {
		return
	}

	_, rgenBefore := d.sliceGen("")
	fullRescan := d.isWatcherRescanPending()

	listed, active, err := d.listLeaseSlices()
	if err != nil {
		if !errors.Is(err, ErrManagerDisconnected) {
			d.setCgroupHealth(false, snap.classSlicesPresent)
		}
		return
	}

	anyInvalidated := false
	anyStale := false
	for _, l := range d.chargedLeases() {
		handled := d.isLeaseVerifiedForRescan(l.ID, rgenBefore) &&
			((l.VerifiedEpoch.Valid && l.VerifiedEpoch.Int64 == snap.epoch && !d.isLeaseUnverifiedInMem(l.ID)) ||
				(l.EnforcementFailed != 0 && !d.enforcementRetryOwed(l.ID)))
		sn := leaseSliceName(enum.Class(l.Class), l.ID)
		if active[sn] && handled && !fullRescan {
			continue
		}
		r, ok := d.inspectLease(cmdSteadyLease, l, active[sn], fullRescan)
		if !ok {
			return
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

	// Page live orphan discovery across bounded writer turns, then inspect and commit one slice at a time.
	step, ok := d.discoverUnleasedSlices(listed, false)
	if !ok || !d.inspectUnleased(cmdSteadyUnleased, step.unleasedNames) {
		return
	}
	if anyStale {
		d.triggerReconcile()
	}
}
