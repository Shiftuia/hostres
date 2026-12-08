//go:build linux

package daemon

import (
	"context"
	"slices"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
)

type sliceTrackState struct {
	gen        uint64
	prepActive bool
	stopActive bool
	stopDone   chan struct{}
}

func (d *Daemon) getSliceTrackLocked(sliceName string) *sliceTrackState {
	st, ok := d.sliceTrack[sliceName]
	if !ok {
		st = &sliceTrackState{}
		d.sliceTrack[sliceName] = st
	}
	return st
}

func (d *Daemon) sliceGen(sliceName string) (gen uint64, rescanGen uint64) {
	d.sliceMu.Lock()
	st := d.getSliceTrackLocked(sliceName)
	gen = st.gen
	rescanGen = d.rescanGen
	d.sliceMu.Unlock()
	return gen, rescanGen
}

func (d *Daemon) nextOpID() uint64 {
	return d.opIDSeq.Add(1)
}

func (d *Daemon) bumpSliceRemoval(sliceName, leaseID string, markInvalidation bool) uint64 {
	d.sliceMu.Lock()
	st := d.getSliceTrackLocked(sliceName)
	st.gen++
	gen := st.gen
	if leaseID != "" {
		d.unverifiedInMem[leaseID] = true
		delete(d.verifiedRescanGen, leaseID)
		if markInvalidation {
			d.invalidationPending[leaseID] = true
		}
	}
	d.sliceMu.Unlock()
	return gen
}

func (d *Daemon) markLeaseUnverifiedInMem(leaseID string) {
	if leaseID == "" {
		return
	}
	d.sliceMu.Lock()
	d.unverifiedInMem[leaseID] = true
	d.invalidationPending[leaseID] = true
	delete(d.verifiedRescanGen, leaseID)
	d.sliceMu.Unlock()
}

// markLeaseUnverifiedOnlyInMem blocks Confirm in memory without scheduling a DB invalidation write.
func (d *Daemon) markLeaseUnverifiedOnlyInMem(leaseID string) {
	if leaseID == "" {
		return
	}
	d.sliceMu.Lock()
	d.unverifiedInMem[leaseID] = true
	delete(d.verifiedRescanGen, leaseID)
	d.sliceMu.Unlock()
}

func (d *Daemon) canVerifySliceInMem(sliceName string, gen, rgen uint64, allowDuringRescan bool) bool {
	d.sliceMu.Lock()
	defer d.sliceMu.Unlock()
	st := d.getSliceTrackLocked(sliceName)
	if st.gen != gen || d.rescanGen != rgen {
		return false
	}
	if !allowDuringRescan && d.watcherRescanPending {
		return false
	}
	return true
}

func (d *Daemon) bumpWatcherRescan(activeLeaseIDs []string) uint64 {
	d.sliceMu.Lock()
	d.rescanGen++
	rg := d.rescanGen
	d.watcherRescanPending = true
	for _, lid := range activeLeaseIDs {
		d.unverifiedInMem[lid] = true
		d.invalidationPending[lid] = true
		delete(d.verifiedRescanGen, lid)
	}
	d.sliceMu.Unlock()
	return rg
}

func (d *Daemon) isWatcherRescanPending() bool {
	d.sliceMu.Lock()
	v := d.watcherRescanPending
	d.sliceMu.Unlock()
	return v
}

func (d *Daemon) isLeaseUnverifiedInMem(leaseID string) bool {
	d.sliceMu.Lock()
	v := d.unverifiedInMem[leaseID]
	d.sliceMu.Unlock()
	return v
}

func (d *Daemon) isLeaseVerifiedForRescan(leaseID string, rgen uint64) bool {
	d.sliceMu.Lock()
	v, ok := d.verifiedRescanGen[leaseID]
	d.sliceMu.Unlock()
	return ok && v == rgen
}

func (d *Daemon) isLeaseVerifiedAtOrAfterRescan(leaseID string, rgen uint64) bool {
	d.sliceMu.Lock()
	v, ok := d.verifiedRescanGen[leaseID]
	d.sliceMu.Unlock()
	return ok && v >= rgen
}

func (d *Daemon) markSliceVerifiedInMem(leaseID, sliceName string, gen, rgen uint64, allowDuringRescan bool) bool {
	d.sliceMu.Lock()
	defer d.sliceMu.Unlock()
	st := d.getSliceTrackLocked(sliceName)
	if st.gen != gen || d.rescanGen != rgen {
		return false
	}
	if !allowDuringRescan && d.watcherRescanPending {
		return false
	}
	delete(d.unverifiedInMem, leaseID)
	delete(d.invalidationPending, leaseID)
	d.verifiedRescanGen[leaseID] = rgen
	return true
}

func (d *Daemon) markSliceInspectedInMem(leaseID, sliceName string, gen, rgen uint64) bool {
	d.sliceMu.Lock()
	defer d.sliceMu.Unlock()
	st := d.getSliceTrackLocked(sliceName)
	if st.gen != gen || d.rescanGen != rgen {
		return false
	}
	d.unverifiedInMem[leaseID] = true
	delete(d.invalidationPending, leaseID)
	d.verifiedRescanGen[leaseID] = rgen
	return true
}

func (d *Daemon) finishWatcherRescan(rgen uint64) {
	d.sliceMu.Lock()
	if d.rescanGen == rgen {
		d.watcherRescanPending = false
	}
	d.sliceMu.Unlock()
}

func (d *Daemon) clearInvalidationPending(leaseID string) {
	d.sliceMu.Lock()
	delete(d.invalidationPending, leaseID)
	d.sliceMu.Unlock()
}

func (d *Daemon) listInvalidationPending() []string {
	d.sliceMu.Lock()
	defer d.sliceMu.Unlock()
	if len(d.invalidationPending) == 0 {
		return nil
	}
	out := make([]string, 0, len(d.invalidationPending))
	for lid := range d.invalidationPending {
		out = append(out, lid)
	}
	slices.Sort(out)
	return out
}

func (d *Daemon) isConfirmBlockedInMem(leaseID string) bool {
	d.sliceMu.Lock()
	blocked := d.watcherRescanPending || d.unverifiedInMem[leaseID]
	d.sliceMu.Unlock()
	return blocked
}

func (d *Daemon) beginSlicePrep(ctx context.Context, sliceName string) (gen uint64, rgen uint64, ok bool) {
	for {
		d.sliceMu.Lock()
		st := d.getSliceTrackLocked(sliceName)
		if !st.stopActive {
			st.prepActive = true
			st.gen++
			gen = st.gen
			rgen = d.rescanGen
			d.sliceMu.Unlock()
			return gen, rgen, true
		}
		done := st.stopDone
		d.sliceMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return 0, 0, false
		}
	}
}

func (d *Daemon) endSlicePrep(sliceName string) {
	d.sliceMu.Lock()
	if st, ok := d.sliceTrack[sliceName]; ok {
		st.prepActive = false
	}
	d.sliceMu.Unlock()
}

func (d *Daemon) tryBeginSliceStop(sliceName string, expectedGen uint64, checkGen bool) bool {
	// Never stop a slice belonging to a currently charged or preparing lease.
	if snap := d.snap.Load(); snap != nil {
		if snap.preparing != nil && snap.preparing.sliceName == sliceName {
			return false
		}
		for _, l := range snap.activeLeases {
			st := contractv1.LeaseState(l.State)
			if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) &&
				leaseSliceName(enum.Class(l.Class), l.ID) == sliceName {
				return false
			}
		}
	}
	d.sliceMu.Lock()
	defer d.sliceMu.Unlock()
	st := d.getSliceTrackLocked(sliceName)
	if st.prepActive || st.stopActive {
		return false
	}
	if checkGen && st.gen != expectedGen {
		return false
	}
	st.stopActive = true
	st.stopDone = make(chan struct{})
	return true
}

func (d *Daemon) endSliceStop(sliceName string) {
	d.sliceMu.Lock()
	if st, ok := d.sliceTrack[sliceName]; ok && st.stopActive {
		st.stopActive = false
		if st.stopDone != nil {
			close(st.stopDone)
			st.stopDone = nil
		}
		if !st.prepActive && d.canPruneSliceTrackLocked(sliceName) {
			delete(d.sliceTrack, sliceName)
		}
	}
	d.sliceMu.Unlock()
}

func (d *Daemon) canPruneSliceTrackLocked(sliceName string) bool {
	snap := d.snap.Load()
	if snap == nil {
		return false
	}
	if snap.prepCleanup != nil && snap.prepCleanup.sliceName == sliceName {
		return false
	}
	if snap.preparing != nil && snap.preparing.sliceName == sliceName {
		return false
	}
	for _, l := range snap.activeLeases {
		if leaseSliceName(enum.Class(l.Class), l.ID) == sliceName {
			return false
		}
	}
	return true
}

// pruneLeaseInMem removes terminal-lease entries from in-memory daemon maps after commit.
func (d *Daemon) pruneLeaseInMem(leaseID, sliceName string) {
	d.sliceMu.Lock()
	if leaseID != "" {
		delete(d.unverifiedInMem, leaseID)
		delete(d.invalidationPending, leaseID)
		delete(d.verifiedRescanGen, leaseID)
		delete(d.retriedRound, leaseID)
	}
	if sliceName != "" {
		if st, ok := d.sliceTrack[sliceName]; ok && !st.prepActive && !st.stopActive && d.canPruneSliceTrackLocked(sliceName) {
			delete(d.sliceTrack, sliceName)
		}
	}
	d.sliceMu.Unlock()
}

// pruneTerminalInMem prunes in-memory slice/verification tracking maps for any lease no longer
// active or held in snap. Called after committing a new snapshot.
func (d *Daemon) pruneTerminalInMem(snap *readSnapshot) {
	if snap == nil {
		return
	}
	d.sliceMu.Lock()
	defer d.sliceMu.Unlock()
	if len(d.unverifiedInMem) == 0 && len(d.invalidationPending) == 0 && len(d.verifiedRescanGen) == 0 && len(d.retriedRound) == 0 && len(d.sliceTrack) == 0 {
		return
	}
	activeIDs := make(map[string]bool, len(snap.activeLeases)+2)
	activeSlices := make(map[string]bool, len(snap.activeLeases)+2)
	for _, l := range snap.activeLeases {
		activeIDs[l.ID] = true
		activeSlices[leaseSliceName(enum.Class(l.Class), l.ID)] = true
	}
	if snap.preparing != nil {
		activeIDs[snap.preparing.leaseID] = true
		activeSlices[snap.preparing.sliceName] = true
	}
	if snap.prepCleanup != nil {
		activeIDs[snap.prepCleanup.leaseID] = true
		activeSlices[snap.prepCleanup.sliceName] = true
	}
	for lid := range d.unverifiedInMem {
		if !activeIDs[lid] {
			delete(d.unverifiedInMem, lid)
		}
	}
	for lid := range d.invalidationPending {
		if !activeIDs[lid] {
			delete(d.invalidationPending, lid)
		}
	}
	for lid := range d.verifiedRescanGen {
		if !activeIDs[lid] {
			delete(d.verifiedRescanGen, lid)
		}
	}
	for lid := range d.retriedRound {
		if !activeIDs[lid] {
			delete(d.retriedRound, lid)
		}
	}
	for sn, st := range d.sliceTrack {
		if !activeSlices[sn] && !st.prepActive && !st.stopActive {
			delete(d.sliceTrack, sn)
		}
	}
}

// enforcementRetryOwed reports whether a failed lease has not yet had its correction in this round.
func (d *Daemon) enforcementRetryOwed(leaseID string) bool {
	d.sliceMu.Lock()
	defer d.sliceMu.Unlock()
	return d.retriedRound[leaseID] != d.retryRound
}

// spendEnforcementRetry spends the lease's correction of this round and returns what it replaced, so the
// retry cannot loop even for a lease that first fails in this round.
func (d *Daemon) spendEnforcementRetry(leaseID string) (prev uint64) {
	d.sliceMu.Lock()
	defer d.sliceMu.Unlock()
	prev = d.retriedRound[leaseID]
	d.retriedRound[leaseID] = d.retryRound
	return prev
}

// refundEnforcementRetry restores a spend whose pass never reached systemd, leaving the correction owed.
func (d *Daemon) refundEnforcementRetry(leaseID string, prev uint64) {
	d.sliceMu.Lock()
	defer d.sliceMu.Unlock()
	if prev == 0 {
		delete(d.retriedRound, leaseID)
		return
	}
	d.retriedRound[leaseID] = prev
}

// startEnforcementRetryRound opens the next round: the 10 min live reconcile owes every failed lease one.
func (d *Daemon) startEnforcementRetryRound() {
	d.sliceMu.Lock()
	d.retryRound++
	d.sliceMu.Unlock()
}
