//go:build linux

package daemon

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

type drainingAlertInfo struct {
	alertOriginBootMs int64
	drainStartWallMs  int64
}

// activePrep holds the durable identity, operation token, and resource charge of an in-flight grant
// preparation from the moment its worker starts until a durable commit releases or transfers the charge.
type activePrep struct {
	opID          uint64
	leaseID       string
	sliceName     string
	need          policy.Need
	seq           int64
	startedBootMs int64
}

// prepCleanupHold holds a failed or aborted preparation's capacity and blocks any other preparation
// until its operation-owned detached cleanup completes (pinned rules 9).
type prepCleanupHold struct {
	opID          uint64
	leaseID       string
	sliceName     string
	need          policy.Need
	seq           int64
	startedBootMs int64
}

// orphanCharge retains capacity charged for an orphaned slice (R7-2).
type orphanCharge struct {
	leaseID       string
	seq           int64
	sliceName     string
	need          policy.Need
	startedBootMs int64
}

type prepCleanupDonePayload struct {
	sliceName         string
	opID              uint64
	dbusConfirmedGone bool
	consistsOf        bool
	errStr            string
}

type prepCleanupAlertPayload struct {
	sliceName string
	opID      uint64
	errStr    string
}

// terminalObs holds a synchronous writer-side cgroupfs terminal observation.
type terminalObs struct {
	pop              slicePopulation
	cgID             cgroupIdentity
	identityReplaced bool
	usage            sliceUsage
	memEv            sliceMemEvents
	hasMemEv         bool
	memCurrentBytes  int64
}

// observeSliceForReleaseInWriter samples population, counters, independent memory.events throttle
// evidence, and bracketing directory identity synchronously inside the writer turn (0016 exotics #1 & #3).
func (d *Daemon) observeSliceForReleaseInWriter(sliceName string) terminalObs {
	cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
	popBefore, popBeforeErr := readSlicePopulation(d.opts.CgroupFS, sliceName)
	obs := terminalObs{
		pop:  popBefore,
		cgID: cgBefore,
	}
	if popBeforeErr != nil && popBefore == popUnknown {
		return obs
	}
	if popBefore == popAbsent {
		// 0018 #6: a single ENOENT never proves absence. If the directory existed before
		// or a second stat sees a directory (or any non-ENOENT error), fail closed to popUnknown.
		cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
		if beforeErr == nil || !errors.Is(beforeErr, fs.ErrNotExist) || afterErr == nil || !errors.Is(afterErr, fs.ErrNotExist) {
			obs.pop = popUnknown
			if beforeErr == nil && afterErr == nil && cgBefore.valid && cgAfter.valid && cgBefore.replacedBy(cgAfter) {
				obs.identityReplaced = true
				obs.cgID = cgAfter
			} else if afterErr == nil && cgAfter.valid {
				obs.cgID = cgAfter
			}
		}
		return obs
	}
	if popBefore == popEmpty {
		ur := readSliceUsageDetailed(d.opts.CgroupFS, sliceName)
		obs.usage = ur.usage
		obs.memEv = ur.memEv
		obs.hasMemEv = ur.hasMemEv
		if ur.hasMemEv && (ur.memEv.high > 0 || ur.memEv.max > 0) {
			if curBytes, err := readSliceMemCurrent(d.opts.CgroupFS, sliceName); err == nil {
				obs.memCurrentBytes = curBytes
			}
		}
		// Recheck population and identity AFTER reading counters: the host may populate
		// the same inode or replace the directory while counters are being read (0016 exotic #1).
		popAfter, popAfterErr := readSlicePopulation(d.opts.CgroupFS, sliceName)
		cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
		identityBad := beforeErr != nil || afterErr != nil || !cgBefore.valid || !cgAfter.valid || cgBefore.replacedBy(cgAfter)
		if identityBad {
			obs.identityReplaced = true
			obs.usage = sliceUsage{measured: false}
			obs.hasMemEv = false
			obs.pop = popPopulated // fail closed: discard popEmpty with counters
			if afterErr == nil && cgAfter.valid {
				obs.cgID = cgAfter
			}
			return obs
		}
		obs.cgID = cgAfter
		if popAfterErr != nil || popAfter != popEmpty {
			obs.usage = sliceUsage{measured: false}
			if popAfterErr != nil || popAfter == popUnknown {
				obs.pop = popUnknown
			} else {
				obs.pop = popPopulated // fail closed: keep lease draining
			}
			return obs
		}
		return obs
	}
	if popBefore != popAbsent {
		if cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName); afterErr == nil {
			if beforeErr == nil && cgBefore.replacedBy(cgAfter) {
				obs.identityReplaced = true
			}
			obs.cgID = cgAfter
		}
	}
	return obs
}

// observeSliceForRevokeInWriter samples terminal counters for an operator revoke synchronously
// inside the writer turn, bracketing reads with cgroup identity checks.
func (d *Daemon) observeSliceForRevokeInWriter(sliceName string) terminalObs {
	cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
	ur := readSliceUsageDetailed(d.opts.CgroupFS, sliceName)
	obs := terminalObs{
		pop:      popPopulated,
		cgID:     cgBefore,
		usage:    ur.usage,
		memEv:    ur.memEv,
		hasMemEv: ur.hasMemEv,
	}
	if ur.hasMemEv && (ur.memEv.high > 0 || ur.memEv.max > 0) {
		if curBytes, err := readSliceMemCurrent(d.opts.CgroupFS, sliceName); err == nil {
			obs.memCurrentBytes = curBytes
		}
	}
	cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, sliceName)
	if beforeErr != nil || afterErr != nil || !cgBefore.valid || !cgAfter.valid || cgBefore.replacedBy(cgAfter) {
		obs.identityReplaced = true
		obs.usage = sliceUsage{measured: false}
		obs.hasMemEv = false
	} else {
		obs.cgID = cgAfter
	}
	return obs
}

func isCharged(l store.Lease) bool {
	st := contractv1.LeaseState(l.State)
	return st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining
}

// chargedLeases returns the granted and draining leases of the committed snapshot.
func (d *Daemon) chargedLeases() []store.Lease {
	var out []store.Lease
	if snap := d.snap.Load(); snap != nil {
		for _, l := range snap.activeLeases {
			if isCharged(l) {
				out = append(out, l)
			}
		}
	}
	return out
}

func (d *Daemon) chargedLease(id string) (store.Lease, bool) {
	for _, l := range d.chargedLeases() {
		if l.ID == id {
			return l, true
		}
	}
	return store.Lease{}, false
}

// sliceOwned reports whether a charged lease or an in-flight preparation owns the slice.
func (d *Daemon) sliceOwned(name string) bool {
	if (d.ws.preparing != nil && d.ws.preparing.sliceName == name) ||
		(d.ws.prepCleanup != nil && d.ws.prepCleanup.sliceName == name) {
		return true
	}
	return slices.ContainsFunc(d.chargedLeases(), func(l store.Lease) bool {
		return leaseSliceName(enum.Class(l.Class), l.ID) == name
	})
}

// pendingDBInvalidations returns only those leases in invalidationPending that currently
// have a non-NULL verified_epoch on a charged (granted/draining) row in the committed snapshot.
func (d *Daemon) pendingDBInvalidations() []string {
	raw := d.listInvalidationPending()
	if len(raw) == 0 {
		return nil
	}
	snap := d.snap.Load()
	if snap == nil {
		return raw
	}
	verifiedCharged := make(map[string]bool, len(snap.activeLeases))
	for _, l := range snap.activeLeases {
		st := contractv1.LeaseState(l.State)
		if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && l.VerifiedEpoch.Valid {
			verifiedCharged[l.ID] = true
		}
	}
	var out []string
	for _, lid := range raw {
		if verifiedCharged[lid] {
			out = append(out, lid)
		} else {
			d.clearInvalidationPending(lid)
		}
	}
	return out
}

func (ws *writerState) cgroupInput() policyCgroupInput {
	return ws.cgroupInputWithFailed("")
}

func (ws *writerState) cgroupInputWithFailed(prepFailedLeaseID string) policyCgroupInput {
	var prep *activePrep
	if ws.preparing != nil {
		cp := *ws.preparing
		prep = &cp
	}
	var cleanup *prepCleanupHold
	if ws.prepCleanup != nil {
		cp := *ws.prepCleanup
		cleanup = &cp
	}
	return policyCgroupInput{
		recovering:        ws.recovering,
		enforcementDown:   !ws.modePrereqsOK,
		preparing:         prep,
		prepCleanup:       cleanup,
		orphanCharges:     ws.orphanCharges,
		retryAt:           ws.leaseRetryAt,
		prepFailedLeaseID: prepFailedLeaseID,
	}
}

func (d *Daemon) launchPrepIfPending() {
	if d.cfg.Mode != contractv1.ModeCgroup {
		return
	}
	if d.ws.prepCleanup != nil || d.ws.preparing == nil || d.ws.preparing.opID == d.ws.prepLaunchedOpID {
		return
	}
	if err := d.checkManagerIdentity(); err != nil {
		return
	}
	prep := *d.ws.preparing
	waitCh := d.ws.prepWaitCh

	d.ws.prepLaunchedOpID = prep.opID
	task := prepTask{
		opID:          prep.opID,
		leaseID:       prep.leaseID,
		sliceName:     prep.sliceName,
		cpuTokens:     prep.need.CPU,
		memMiB:        prep.need.MemMiB,
		startedBootMs: prep.startedBootMs,
		waitCh:        waitCh,
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.runGrantPrep(task)
	}()
}

func (d *Daemon) publishSnapshotNoTx() {
	old := d.snap.Load()
	if old == nil {
		return
	}
	cp := *old
	cp.modePrereqsOK = d.ws.modePrereqsOK
	cp.dbusReachable = d.ws.dbusReachable
	cp.classSlicesPresent = d.ws.classSlicesPresent
	cp.gpuScanOK = d.ws.gpuScanOK
	cp.gpuScan = cloneGPUScan(d.ws.gpuScan)
	cp.nextGPUScanBootMs = d.ws.nextGPUScanBootMs
	cp.unleasedSlices = sortedUnleasedSlices(d.ws.unleasedSlices)
	cp.nextDueBootMs, _ = d.nextTimerDeadlineMsFor(&d.ws)
	if d.ws.preparing != nil {
		p := *d.ws.preparing
		cp.preparing = &p
	} else {
		cp.preparing = nil
	}
	if d.ws.prepCleanup != nil {
		pc := *d.ws.prepCleanup
		cp.prepCleanup = &pc
	} else {
		cp.prepCleanup = nil
	}
	cp.orphanCharges = make(map[string]orphanCharge, len(d.ws.orphanCharges))
	for k, v := range d.ws.orphanCharges {
		cp.orphanCharges[k] = v
	}
	cp.retryAt = make(map[string]int64, len(d.ws.leaseRetryAt))
	for k, v := range d.ws.leaseRetryAt {
		cp.retryAt[k] = v
	}
	cp.hasPendingInvalidations = d.hasPendingInvalidations()
	d.snap.Store(&cp)
}

func cloneGPUScan(s contractv1.StatusCapacityGPUScan) contractv1.StatusCapacityGPUScan {
	out := s
	if s.Unleased == nil {
		out.Unleased = []contractv1.UnleasedGPUHolder{}
		return out
	}
	out.Unleased = make([]contractv1.UnleasedGPUHolder, len(s.Unleased))
	for i, h := range s.Unleased {
		hc := h
		if h.EngineNs != nil {
			v := *h.EngineNs
			hc.EngineNs = &v
		}
		if h.VramBytes != nil {
			v := *h.VramBytes
			hc.VramBytes = &v
		}
		out.Unleased[i] = hc
	}
	return out
}

func sortedUnleasedSlices(m map[string]contractv1.UnleasedSlice) []contractv1.UnleasedSlice {
	if len(m) == 0 {
		return []contractv1.UnleasedSlice{}
	}
	out := make([]contractv1.UnleasedSlice, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b contractv1.UnleasedSlice) int {
		return cmp.Compare(string(a.Unit), string(b.Unit))
	})
	return out
}

func effectiveTerminalUsage(ws *writerState, leaseID string, observed sliceUsage) sliceUsage {
	if ws.leaseCountersLost[leaseID] {
		return sliceUsage{measured: false}
	}
	return observed
}

func cgroupIDSQL(id cgroupIdentity) (sql.NullInt64, sql.NullInt64) {
	if !id.valid || !id.hasInode || id.dev > math.MaxInt64 || id.ino > math.MaxInt64 {
		return sql.NullInt64{}, sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(id.dev), Valid: true}, sql.NullInt64{Int64: int64(id.ino), Valid: true}
}

func cgroupIDDiffersFromLease(l store.Lease, id cgroupIdentity) bool {
	dev, ino := cgroupIDSQL(id)
	if !dev.Valid {
		return false
	}
	return !l.CgroupDev.Valid || !l.CgroupIno.Valid || l.CgroupDev.Int64 != dev.Int64 || l.CgroupIno.Int64 != ino.Int64
}

func persistLeaseCgroupIDTx(ctx context.Context, tx store.Tx, leaseID string, id cgroupIdentity) error {
	dev, ino := cgroupIDSQL(id)
	if !dev.Valid {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE leases SET cgroup_dev = ?, cgroup_ino = ?
		WHERE id = ? AND state IN ('granted', 'draining')`,
		dev, ino, leaseID)
	return err
}

func persistLeaseCountersLostTx(ctx context.Context, tx store.Tx, leaseID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE leases SET counters_lost = 1
		WHERE id = ? AND state IN ('granted', 'draining')`,
		leaseID)
	return err
}

func persistLeaseMemBaselineIfNullTx(ctx context.Context, tx store.Tx, leaseID string, ev sliceMemEvents) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE leases SET mem_high_baseline = ?, mem_max_baseline = ?
		WHERE id = ? AND state IN ('granted', 'draining') AND mem_high_baseline IS NULL`,
		ev.high, ev.max, leaseID)
	return err
}

func (d *Daemon) transitionToDrainingTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	l store.Lease,
	pendingReason enum.EndReason,
	outcome *contractv1.Outcome,
	nowBootMs, nowWallMs int64,
) error {
	var outcomeNull sql.NullString
	if outcome != nil {
		outcomeNull = sql.NullString{String: string(*outcome), Valid: true}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE leases SET state = 'draining', end_reason = ?, outcome = ?, rev = rev + 1
		WHERE id = ? AND state = 'granted'`,
		string(pendingReason), outcomeNull, l.ID); err != nil {
		return err
	}
	delete(ws.grantedAlerts, l.ID)
	ws.drainingAlerts[l.ID] = drainingAlertInfo{
		alertOriginBootMs: nowBootMs,
		drainStartWallMs:  nowWallMs,
	}

	waits, err := loadLeaseWaits(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	waited := int(sumWaitMap(waits))
	wm := buildWaitMsByReason(waits)
	return insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseDraining, &l.ID, &l.SessionID, contractv1.TransitionPayload{
		Seq:            contractv1.LeaseSeq(l.Seq),
		FromState:      string(contractv1.LeaseStateGranted),
		ToState:        contractv1.LeaseStateDraining,
		Class:          enum.Class(l.Class),
		Tenant:         contractv1.Tenant(l.Tenant),
		EndReason:      string(pendingReason),
		Outcome:        outcome,
		WaitedMs:       &waited,
		WaitMsByReason: &wm,
	})
}

// endGrantedLeaseWithObservationTx applies the writer-sampled terminal observation's identity check,
// emits any unrecorded throttle growth against the durable baseline in the same transaction
// (even when unrelated receipt fields failed, 0016 exotic #3), and writes the terminal state + receipt + event.
func (d *Daemon) endGrantedLeaseWithObservationTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	l store.Lease,
	toState contractv1.LeaseState,
	endReason enum.EndReason,
	outcome *contractv1.Outcome,
	obs terminalObs,
	requireEmptyPop bool,
	nowBootMs, nowWallMs int64,
) error {
	identityChanged := false
	if obs.identityReplaced {
		ws.leaseCountersLost[l.ID] = true
		identityChanged = true
	} else if obs.cgID.valid {
		if prevID, had := ws.leaseCgroupID[l.ID]; had && prevID.replacedBy(obs.cgID) {
			ws.leaseCountersLost[l.ID] = true
			identityChanged = true
		}
	}
	rawU := obs.usage
	if requireEmptyPop && obs.pop != popEmpty {
		rawU = sliceUsage{measured: false}
	}
	u := effectiveTerminalUsage(ws, l.ID, rawU)
	if !identityChanged && !ws.leaseCountersLost[l.ID] && obs.hasMemEv && !l.MemThrottleAlertedAtMs.Valid {
		if prev, hasBase := ws.leaseMemBaseline[l.ID]; hasBase && (obs.memEv.high > prev.high || obs.memEv.max > prev.max) {
			if err := d.applyThrottleAlertTx(ctx, tx, idSrc, ws, l.ID, obs.memEv, obs.memCurrentBytes, nowWallMs); err != nil {
				return err
			}
		}
	}
	return d.endGrantedLeaseWithUsageTx(ctx, tx, idSrc, ws, l, toState, endReason, outcome, u, nowBootMs, nowWallMs)
}

func (d *Daemon) endGrantedLeaseWithUsageTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	l store.Lease,
	toState contractv1.LeaseState,
	endReason enum.EndReason,
	outcome *contractv1.Outcome,
	u sliceUsage,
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
	} else if l.Outcome.Valid {
		outcomeNull = l.Outcome
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE leases SET state = ?, end_reason = ?, outcome = ?, ended_at_ms = ?, rev = rev + 1
		WHERE id = ? AND state IN ('granted', 'draining')`,
		string(toState), string(endReason), outcomeNull, nowWallMs, l.ID); err != nil {
		return err
	}
	if err := q.InsertUsageReceipt(ctx, receiptParamsFromSliceUsage(l.ID, u, wallMs, nowWallMs)); err != nil {
		return err
	}
	pruneLeaseWriterState(ws, l.ID)

	waits, err := loadLeaseWaits(ctx, tx, l.ID)
	if err != nil {
		return err
	}
	waited := int(sumWaitMap(waits))
	wm := buildWaitMsByReason(waits)
	usage := usageSummaryFromSliceUsage(u, wallMs)
	kind := contractv1.KindLeaseReleased
	switch toState {
	case contractv1.LeaseStateExpired:
		kind = contractv1.KindLeaseExpired
	case contractv1.LeaseStateRevoked:
		kind = contractv1.KindLeaseRevoked
	default:
	}
	var eventOutcome *contractv1.Outcome
	if outcome != nil {
		eventOutcome = outcome
	} else if l.Outcome.Valid {
		oc := contractv1.Outcome(l.Outcome.String)
		eventOutcome = &oc
	}
	return insertEventTx(ctx, tx, idSrc, ws, nowWallMs, kind, &l.ID, &l.SessionID, contractv1.TransitionPayload{
		Seq:            contractv1.LeaseSeq(l.Seq),
		FromState:      l.State,
		ToState:        toState,
		Class:          enum.Class(l.Class),
		Tenant:         contractv1.Tenant(l.Tenant),
		EndReason:      string(endReason),
		Outcome:        eventOutcome,
		WaitedMs:       &waited,
		WaitMsByReason: &wm,
		Usage:          usage,
	})
}

func drainingFinalState(pendingReason string) (contractv1.LeaseState, enum.EndReason) {
	er := enum.EndReason(pendingReason)
	if er == enum.EndReasonSessionExpired {
		return contractv1.LeaseStateExpired, er
	}
	return contractv1.LeaseStateReleased, er
}

// handleCheckSliceForStop reads cgroup.events synchronously in the writer before the worker
// issues StopUnit so no decision-relevant cgroupfs read runs on a worker.
func (d *Daemon) handleCheckSliceForStop(req writerReq) writerResp {
	sc := req.stopCheck
	if sc.prepCleanup {
		if d.ws.prepCleanup == nil || d.ws.prepCleanup.sliceName != sc.sliceName || d.ws.prepCleanup.opID != sc.opID {
			return writerResp{status: http.StatusOK, body: stopCheckReply{stale: true}}
		}
	}
	if d.ws.preparing != nil && d.ws.preparing.sliceName == sc.sliceName {
		return writerResp{status: http.StatusOK, body: stopCheckReply{owned: true}}
	}
	if !sc.prepCleanup && d.ws.prepCleanup != nil && d.ws.prepCleanup.sliceName == sc.sliceName {
		return writerResp{status: http.StatusOK, body: stopCheckReply{owned: true}}
	}
	if slices.ContainsFunc(d.chargedLeases(), func(l store.Lease) bool {
		return leaseSliceName(enum.Class(l.Class), l.ID) == sc.sliceName
	}) {
		return writerResp{status: http.StatusOK, body: stopCheckReply{owned: true}}
	}
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, sc.sliceName)
	errStr := ""
	if pc.popErr != nil {
		errStr = pc.popErr.Error()
	}
	return writerResp{status: http.StatusOK, body: stopCheckReply{
		pop:    pc.pop,
		popErr: errStr,
	}}
}

// endOrDrainCgroupLeaseTx reads one granted lease's cgroupfs synchronously and either transitions it
// to draining or ends it with its terminal observation inside tx. stopReq is the empty
// slice to stop after the commit; freed reports that the lease's charge is released.
func (d *Daemon) endOrDrainCgroupLeaseTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	next *writerState,
	l store.Lease,
	toState contractv1.LeaseState,
	endReason enum.EndReason,
	outcome *contractv1.Outcome,
	nowBootMs, nowWallMs int64,
) (stopReq *cleanupReq, freed bool, err error) {
	sn := leaseSliceName(enum.Class(l.Class), l.ID)
	obs := d.observeSliceForReleaseInWriter(sn)
	if obs.pop == popPopulated || obs.pop == popUnknown {
		if obs.identityReplaced || next.leaseCgroupID[l.ID].replacedBy(obs.cgID) {
			next.leaseCountersLost[l.ID] = true
			if err := persistLeaseCountersLostTx(ctx, tx, l.ID); err != nil {
				return nil, false, err
			}
		}
		return nil, false, d.transitionToDrainingTx(ctx, tx, idSrc, next, l, endReason, outcome, nowBootMs, nowWallMs)
	}
	if err := d.endGrantedLeaseWithObservationTx(ctx, tx, idSrc, next, l, toState, endReason, outcome, obs, true, nowBootMs, nowWallMs); err != nil {
		return nil, false, err
	}
	if obs.pop == popEmpty {
		stopReq = &cleanupReq{sliceName: sn}
	}
	return stopReq, true, nil
}

// finishDeferredSessionLease ends or drains one remaining granted lease of a closed/expired session
// in its own writer commit so multi-lease close/expiry never reads slice B before committing slice A.
// The session has already ended durably, so this runs under the daemon context, whatever happens to the
// request that ended it, and takes the outcome that close stored on the lease (none for an expiry).
func (d *Daemon) finishDeferredSessionLease(
	idSrc *uuidv7Source,
	l store.Lease,
	toState contractv1.LeaseState,
	endReason enum.EndReason,
	nowBootMs int64,
	nowWall time.Time,
) error {
	ctx := d.lifeCtx
	nowWallMs := nowWall.UnixMilli()
	mem := d.readMemInWriter()
	next := d.ws.clone()
	var stopReq *cleanupReq
	var committedSnap *readSnapshot
	var changed bool

	err := d.storeWrite(ctx, func(tx store.Tx) error {
		cur, err := store.NewQueries(tx).GetLeaseByID(ctx, l.ID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && contractv1.LeaseState(cur.State) != contractv1.LeaseStateGranted) {
			return nil
		}
		if err != nil {
			return err
		}
		var outcome *contractv1.Outcome
		if cur.Outcome.Valid {
			oc := contractv1.Outcome(cur.Outcome.String)
			outcome = &oc
		}
		var freed bool
		stopReq, freed, err = d.endOrDrainCgroupLeaseTx(ctx, tx, idSrc, &next, cur, toState, endReason, outcome, nowBootMs, nowWallMs)
		if err != nil {
			return err
		}
		changed = true
		if freed && (next.hasQueuedLeases || next.lastPassNextMs > 0) {
			if err := d.runPassTx(ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return err
	}
	if !changed {
		return nil
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneTerminalInMem(committedSnap)
	d.setDBWritable(true)
	if stopReq != nil {
		d.enqueueStopSlice(*stopReq)
	}
	return nil
}

// recordEnforcementFailed enters or preserves the per-lease enforcement_failed verification state,
// emitting at most one enforcement_error alert on transition into the state and keeping the charge.
func (d *Daemon) recordEnforcementFailed(
	ctx context.Context,
	l store.Lease,
	sliceName string,
	trackGen uint64,
	rescanGen uint64,
	errMsg string,
) *apiError {
	needAlert := l.EnforcementFailed == 0
	if needAlert || l.VerifiedEpoch.Valid {
		idSrc, err := d.newEventIDSource()
		if err != nil {
			return &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}
		}
		if errMsg == "" {
			errMsg = "slice limit enforcement failed"
		}
		nowWallMs := d.opts.Clock.Wall().UnixMilli()
		nowBootMs := d.opts.Clock.Boot().Milliseconds()
		next := d.ws.clone()
		var committedSnap *readSnapshot
		err = d.storeWrite(ctx, func(tx store.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				UPDATE leases SET enforcement_failed = 1, verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, l.ID); err != nil {
				return err
			}
			if needAlert {
				if err := insertEventTx(ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, nil, nil, contractv1.EnforcementPayload{
					Operation: contractv1.EnforcementPayloadOperationSetProperty,
					Unit:      contractv1.UnitName(sliceName),
					DbusError: truncateDBusErr(errMsg),
				}); err != nil {
					return err
				}
			}
			committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
			return err
		})
		if err != nil {
			d.recordWriteErr(ctx, err)
			return &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to record enforcement failure"}
		}
		d.ws = next
		d.snap.Store(committedSnap)
		d.setDBWritable(true)
		d.broadcast()
	}
	_ = d.markSliceInspectedInMem(l.ID, sliceName, trackGen, rescanGen)
	return nil
}

func leaseResp(r leaseReply) writerResp { return writerResp{status: http.StatusOK, body: r} }

// recordSliceReplaced persists that another slice incarnation took the lease's place, so its counters
// no longer cover the lease, even across a restart.
func (d *Daemon) recordSliceReplaced(ctx context.Context, leaseID string, now cgroupIdentity) *apiError {
	next := d.ws.clone()
	next.leaseCountersLost[leaseID] = true
	if now.valid {
		next.leaseCgroupID[leaseID] = now
	}
	var committedSnap *readSnapshot
	err := d.storeWrite(ctx, func(tx store.Tx) error {
		if err := persistLeaseCountersLostTx(ctx, tx, leaseID); err != nil {
			return err
		}
		if err := persistLeaseCgroupIDTx(ctx, tx, leaseID, now); err != nil {
			return err
		}
		var err error
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, d.opts.Clock.Boot().Milliseconds())
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to persist counters_lost"}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return nil
}

// enforcementFailed records a failed or ineffective correction. A first failure counts only
// against the slice incarnation the writer recorded: if another one is there, the result does not
// belong to this lease's slice yet, so the writer records the new one and asks for a new inspection.
func (d *Daemon) enforcementFailed(ctx context.Context, l store.Lease, h leaseHint, now cgroupIdentity, errMsg string) writerResp {
	if l.EnforcementFailed == 0 && !h.recreated && d.ws.leaseCgroupID[l.ID].replacedBy(now) {
		if apiErr := d.recordSliceReplaced(ctx, l.ID, now); apiErr != nil {
			return writerResp{apiErr: apiErr}
		}
		return leaseResp(leaseReply{unusable: true})
	}
	if apiErr := d.recordEnforcementFailed(ctx, l, h.sliceName, h.trackGen, h.rescanGen, errMsg); apiErr != nil {
		return writerResp{apiErr: apiErr}
	}
	return leaseResp(leaseReply{})
}

// hintedLease finds the charged lease a hint is about. A slice the daemon had to recreate has lost the
// lease's counters whatever else the hint still says (it may be stale), so that is persisted first.
func (d *Daemon) hintedLease(ctx context.Context, h leaseHint) (store.Lease, bool, *apiError) {
	l, ok := d.chargedLease(h.leaseID)
	if !ok || !h.recreated || l.CountersLost != 0 {
		return l, ok, nil
	}
	if apiErr := d.recordSliceReplaced(ctx, l.ID, cgroupIdentity{}); apiErr != nil {
		return l, ok, apiErr
	}
	l, ok = d.chargedLease(h.leaseID)
	return l, ok, nil
}

// verifyLease decides one charged lease's enforcement from the D-Bus hint and a cgroupfs read made in
// this writer turn. Recovery and the steady-state path share it. It never releases a charge.
func (d *Daemon) verifyLease(ctx context.Context, l store.Lease, h leaseHint) writerResp {
	unusable := leaseResp(leaseReply{unusable: true})
	if h.dbusErr || h.watchErr {
		return unusable
	}
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, h.sliceName)
	if h.setPropErr != "" {
		return d.enforcementFailed(ctx, l, h, pc.cgAfter, h.setPropErr)
	}
	if !h.dbusActive || !h.dbusPropsOK || pc.popErr != nil || pc.pop == popUnknown || pc.pop == popAbsent ||
		pc.beforeErr != nil || pc.afterErr != nil || !pc.cgBefore.valid || !pc.cgAfter.valid || pc.identityReplaced {
		if l.EnforcementFailed != 0 && h.dbusActive && !h.dbusPropsOK {
			// The known fault: keep the state without asking for another correction.
			_ = d.markSliceInspectedInMem(l.ID, h.sliceName, h.trackGen, h.rescanGen)
			return leaseResp(leaseReply{})
		}
		return unusable
	}
	limitsOK := sliceCgroupLimitsMatch(d.opts.CgroupFS, h.sliceName, expectedSlicePropsForLease(l, d.cfg.MemMaxPct))
	cgCheck, checkErr := statCgroupIdentity(d.opts.CgroupFS, h.sliceName)
	if checkErr != nil || !cgCheck.valid || pc.cgBefore.replacedBy(cgCheck) {
		return unusable
	}
	if !limitsOK {
		switch {
		case l.EnforcementFailed != 0:
			return d.enforcementFailed(ctx, l, h, cgCheck, "")
		case !h.verify:
			return unusable
		case !h.kernelCorrected:
			return leaseResp(leaseReply{needKernelCorrect: true})
		}
		return d.enforcementFailed(ctx, l, h, cgCheck, "kernel cgroup limits did not match after SetUnitProperties")
	}
	if h.verify && !d.canVerifySliceInMem(h.sliceName, h.trackGen, h.rescanGen, h.fullRescan) {
		return leaseResp(leaseReply{stale: true})
	}

	prereqsOK := readModePrerequisites(d.opts.CgroupFS)
	prereqsChanged := prereqsOK != d.ws.modePrereqsOK
	replaced := h.recreated || d.ws.leaseCgroupID[l.ID].replacedBy(cgCheck)
	needCountersLost := replaced && l.CountersLost == 0
	needPersistCG := cgroupIDDiffersFromLease(l, cgCheck)
	needVerifyDB := h.verify && (!l.VerifiedEpoch.Valid || l.VerifiedEpoch.Int64 != d.ws.epoch || l.EnforcementFailed != 0)
	// The periodic tick only observes. A replaced slice, or a failed one that now reads right, goes to a
	// reconcile, which verifies it afresh: that later success is what clears enforcement_failed.
	needInvalidateReplaced := !h.verify && replaced
	needInvalidateDB := needInvalidateReplaced && l.VerifiedEpoch.Valid
	reply := leaseReply{needReconcile: needInvalidateReplaced || (!h.verify && l.EnforcementFailed != 0)}

	var emitThrottle, persistBase bool
	var memEv sliceMemEvents
	var memCurBytes int64
	if !l.MemThrottleAlertedAtMs.Valid {
		if mev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, h.sliceName); merr == nil {
			memEv, memCurBytes = mev, curBytes
			if prev, hasBase := d.ws.leaseMemBaseline[l.ID]; hasBase {
				emitThrottle = mev.high > prev.high || mev.max > prev.max
			} else {
				persistBase = !l.MemHighBaseline.Valid
			}
		}
	}

	needPass := prereqsChanged && d.ws.hasQueuedLeases
	if !needCountersLost && !needPersistCG && !needVerifyDB && !needInvalidateDB && !emitThrottle && !persistBase && !needPass {
		d.ws.leaseCgroupID[l.ID] = cgCheck
		if h.verify {
			reply.stale = !d.markSliceVerifiedInMem(l.ID, h.sliceName, h.trackGen, h.rescanGen, h.fullRescan)
		} else if reply.needReconcile {
			d.markLeaseUnverifiedOnlyInMem(l.ID)
		}
		if prereqsChanged {
			d.ws.modePrereqsOK = prereqsOK
			d.publishSnapshotNoTx()
		}
		return leaseResp(reply)
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()
	next := d.ws.clone()
	next.modePrereqsOK = prereqsOK
	var committedSnap *readSnapshot

	err = d.storeWrite(ctx, func(tx store.Tx) error {
		if needCountersLost {
			next.leaseCountersLost[l.ID] = true
			if err := persistLeaseCountersLostTx(ctx, tx, l.ID); err != nil {
				return err
			}
		}
		next.leaseCgroupID[l.ID] = cgCheck
		if needPersistCG {
			if err := persistLeaseCgroupIDTx(ctx, tx, l.ID, cgCheck); err != nil {
				return err
			}
		}
		if needInvalidateDB {
			if _, err := tx.ExecContext(ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, l.ID); err != nil {
				return err
			}
		} else if needVerifyDB {
			if _, err := tx.ExecContext(ctx, `
				UPDATE leases SET verified_epoch = ?, enforcement_failed = 0
				WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, l.ID); err != nil {
				return err
			}
		}
		if emitThrottle {
			if err := d.applyThrottleAlertTx(ctx, tx, idSrc, &next, l.ID, memEv, memCurBytes, nowWall.UnixMilli()); err != nil {
				return err
			}
		} else if persistBase {
			next.leaseMemBaseline[l.ID] = memEv
			if err := persistLeaseMemBaselineIfNullTx(ctx, tx, l.ID, memEv); err != nil {
				return err
			}
		}
		if needPass {
			if err := d.runPassTx(ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply lease inspection"}}
	}

	if h.verify {
		reply.stale = !d.markSliceVerifiedInMem(l.ID, h.sliceName, h.trackGen, h.rescanGen, h.fullRescan)
	} else if reply.needReconcile {
		d.markLeaseUnverifiedOnlyInMem(l.ID)
		d.clearInvalidationPending(l.ID)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.launchPrepIfPending()
	return leaseResp(reply)
}

// handleRecoverLease inspects one charged lease for recovery. It verifies the lease or marks it for
// the steady-state path, and holds no release.
func (d *Daemon) handleRecoverLease(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	h := req.lease
	l, ok, apiErr := d.hintedLease(req.ctx, h)
	if apiErr != nil {
		return writerResp{apiErr: apiErr}
	}
	if !ok || !d.canVerifySliceInMem(h.sliceName, h.trackGen, h.rescanGen, true) {
		return leaseResp(leaseReply{}) // the commit gate asks for a new inspection if one is still owed
	}
	if contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining && !h.dbusActive {
		if pc := checkSlicePopulationInWriter(d.opts.CgroupFS, h.sliceName); pc.popErr == nil && pc.pop == popAbsent {
			// Accounted for: the first steady-state pass reads it again and ends the lease.
			_ = d.markSliceInspectedInMem(l.ID, h.sliceName, h.trackGen, h.rescanGen)
			return leaseResp(leaseReply{})
		}
		return leaseResp(leaseReply{unusable: true})
	}
	return d.verifyLease(req.ctx, l, h)
}

// handleDiscoverOrphansStep pages host cgroup directory discovery across bounded writer turns
// and returns the merged unleased slice list once complete (used by both Phase B and steady-state live reconcile).
func (d *Daemon) handleDiscoverOrphansStep(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	r := req.discoverOrphans
	if r.reset {
		d.orphanDirCursor.reset()
		d.orphanDiscoveredDirs = make(map[string]bool)
	}
	if d.orphanDiscoveredDirs == nil {
		d.orphanDiscoveredDirs = make(map[string]bool)
	}

	page, done, err := d.orphanDirCursor.step(d.opts.CgroupFS, inspectionBatchSize)
	if err != nil {
		if r.phaseB {
			d.orphanDiscoveredDirs = nil
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to list lease slice dirs"}}
		}
		done = true
	} else {
		for _, name := range page {
			d.orphanDiscoveredDirs[name] = true
		}
	}
	if !done {
		return writerResp{status: http.StatusOK, body: discoverOrphansStepReply{done: false}}
	}

	hostDirs := d.orphanDiscoveredDirs
	d.orphanDiscoveredDirs = nil

	candidates := make(map[string]bool, len(r.listedLeaseSlices)+len(hostDirs))
	for _, name := range r.listedLeaseSlices {
		candidates[name] = true
	}
	for name := range hostDirs {
		candidates[name] = true
	}
	for name := range d.ws.unleasedSlices {
		candidates[name] = true
	}
	reply := discoverOrphansStepReply{done: true}
	for name := range candidates {
		// Recovery only looks at newly found slices; a recorded orphan waits for the steady-state path.
		if _, recorded := d.ws.unleasedSlices[name]; d.sliceOwned(name) || (r.phaseB && recorded) {
			continue
		}
		reply.unleasedNames = append(reply.unleasedNames, name)
	}
	slices.Sort(reply.unleasedNames)
	return writerResp{status: http.StatusOK, body: reply}
}

// recordOrphan records one unleased slice found on the host. It only ever adds a charge.
func (d *Daemon) recordOrphan(ctx context.Context, name string, populated bool) writerResp {
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()
	next := d.ws.clone()
	var committedSnap *readSnapshot

	err = d.storeWrite(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		class, lid, _ := parseLeaseSliceName(name)
		l, lerr := q.GetLeaseByID(ctx, lid)
		if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
			return lerr
		}
		var leaseIDNull sql.NullString
		var charged, popInt int64
		if lerr == nil && enum.Class(l.Class) == class && !l.GrantedAtMs.Valid {
			next.orphanCharges[name] = orphanCharge{leaseID: l.ID, seq: l.Seq, sliceName: name, need: needFromLease(l)}
			leaseIDNull = sql.NullString{String: l.ID, Valid: true}
			charged = 1
		}
		if populated {
			popInt = 1
		}
		if err := q.UpsertOrphanSlice(ctx, store.UpsertOrphanSliceParams{
			Unit:          name,
			LeaseID:       leaseIDNull,
			FirstSeenAtMs: nowWallMs,
			Populated:     popInt,
			Charged:       charged,
		}); err != nil {
			return err
		}
		us := contractv1.UnleasedSlice{Unit: contractv1.UnitName(name), Populated: populated, FirstSeen: tsFromMs(nowWallMs)}
		next.unleasedSlices[name] = us
		if next.recovering {
			next.phaseBOrphanedUnits[name] = true
		}
		if err := insertEventTx(ctx, tx, idSrc, &next, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
			return err
		}
		if charged != 0 && !next.recovering {
			if err := d.runPassTx(ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to record orphan slice"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

// handleRecoverUnleased accounts for one newly found unleased slice during recovery. It is add-only:
// recovery never deletes an orphan or its charge.
func (d *Daemon) handleRecoverUnleased(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	hint := req.unleased
	if _, recorded := d.ws.unleasedSlices[hint.name]; recorded || d.sliceOwned(hint.name) {
		return writerResp{status: http.StatusOK}
	}
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hint.name)
	if pc.popErr == nil && pc.pop == popAbsent {
		if hint.dbusConfirmedGone && hint.stoppedByUs {
			d.ws.phaseBStoppedUnits[hint.name] = true
			d.disarmSliceWatches(hint.name)
		}
		return writerResp{status: http.StatusOK}
	}
	return d.recordOrphan(req.ctx, hint.name, pc.popErr != nil || pc.pop != popEmpty || hint.consistsOf)
}

// recoveryOutcome reports whether a charged lease has a recorded inspection outcome at rescan
// generation rgen, and whether it counts as a kept slice. A drain with no outcome to keep (its slice is
// gone) is accounted for and left to the steady-state path.
func (d *Daemon) recoveryOutcome(l store.Lease, rgen uint64, epoch int64) (accounted, kept bool) {
	if !d.isLeaseVerifiedForRescan(l.ID, rgen) {
		return false, false
	}
	kept = l.EnforcementFailed != 0 ||
		(l.VerifiedEpoch.Valid && l.VerifiedEpoch.Int64 == epoch && !d.isLeaseUnverifiedInMem(l.ID))
	return kept || contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining, kept
}

// handleCommitPhaseB commits reclaim_done once every kept lease has a recorded inspection outcome.
// It reports only committed ends: recovery ends no lease and releases no charge.
func (d *Daemon) handleCommitPhaseB(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	prereqsOK := readModePrerequisites(d.opts.CgroupFS)
	commitReq := req.phaseBCommit

	var slicesKept int
	_, curRGen := d.sliceGen("")
	incomplete := curRGen != commitReq.rescanGen
	for _, l := range d.chargedLeases() {
		accounted, kept := d.recoveryOutcome(l, commitReq.rescanGen, d.ws.epoch)
		incomplete = incomplete || !accounted
		if kept {
			slicesKept++
		}
	}
	if incomplete {
		return writerResp{status: http.StatusOK, body: phaseBCommitReply{incomplete: true}}
	}

	next := d.ws.clone()
	next.recovering = false
	next.modePrereqsOK = prereqsOK
	next.dbusReachable = true
	next.classSlicesPresent = true
	next.lastReconcileBootMs = nowBootMs
	next.lastPeriodicReinspectBootMs = nowBootMs
	slicesStopped := len(next.phaseBStoppedUnits)
	slicesOrphaned := len(next.phaseBOrphanedUnits)
	next.phaseBStoppedUnits = make(map[string]bool)
	next.phaseBOrphanedUnits = make(map[string]bool)

	mem := d.readMemInWriter()
	var committedSnap *readSnapshot
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(req.ctx,
			"UPDATE daemon_starts SET reclaim_done_at_ms = ? WHERE epoch = ?",
			nowWallMs, next.epoch); err != nil {
			return err
		}
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindReclaimDone, nil, nil, contractv1.ReclaimPayload{
			SessionsRenewed: next.phaseASessionsRenewed,
			SessionsEnded:   next.phaseASessionsEnded,
			SlicesKept:      slicesKept,
			SlicesStopped:   slicesStopped,
			SlicesOrphaned:  slicesOrphaned,
			LeasesEnded:     next.phaseALeasesEnded,
		}); err != nil {
			return err
		}
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit phase B"}}
	}

	d.finishWatcherRescan(commitReq.rescanGen)
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.setCgroupHealth(true, true)
	d.broadcast()
	// A restored preparation resumes its cleanup now that recovery is over.
	if hold := d.ws.prepCleanup; hold != nil {
		d.enqueueStopSlice(cleanupReq{sliceName: hold.sliceName, opID: hold.opID, prepCleanup: true})
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: phaseBCommitReply{incomplete: false}}
}

var errPrepReinspect = errors.New("preparation needs a fresh slice inspection")

func (d *Daemon) handleFinishPrep(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	pf := req.prepFinish

	if d.ws.preparing == nil || d.ws.preparing.opID != pf.opID {
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	mem := d.readMemInWriter()

	next := d.ws.clone()
	next.preparing = nil
	next.prepWaitCh = nil
	next.prepLaunchedOpID = 0

	var outcome prepCommitOutcome
	var finalView contractv1.LeaseView
	var committedSnap *readSnapshot
	var prepFailedLeaseID string
	var cleanupOpID uint64
	var grantedVerified bool

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		l, err := q.GetLeaseByID(req.ctx, pf.leaseID)
		if err != nil {
			return err
		}
		s, err := q.GetSession(req.ctx, l.SessionID)
		if err != nil {
			return err
		}

		// Read current cgroupfs synchronously in the consuming writer transaction (0018 #5, #6).
		pc := checkSlicePopulationInWriter(d.opts.CgroupFS, pf.sliceName)
		pop, popErr := pc.pop, pc.popErr
		cgBefore, beforeErr := pc.cgBefore, pc.beforeErr
		limitsOK := pc.popErr == nil && pc.pop == popEmpty && sliceCgroupLimitsMatch(d.opts.CgroupFS, pf.sliceName, pf.wantProps)
		trackFresh := d.canVerifySliceInMem(pf.sliceName, pf.trackGen, pf.rescanGen, false)
		sliceOK := limitsOK && beforeErr == nil && pc.afterErr == nil && cgBefore.valid && !pc.identityReplaced

		failOp := pf.failOp
		failErr := pf.failErr
		dbusAndWatchOK := pf.dbusPropsOK && pf.watchErr == nil && trackFresh && limitsOK
		if pf.dbusPropsOK && pf.watchErr != nil && failOp == "" {
			failOp = contractv1.EnforcementPayloadOperationStartUnit
			failErr = pf.watchErr.Error()
		} else if pf.dbusPropsOK && !trackFresh && failOp == "" {
			failOp = contractv1.EnforcementPayloadOperationStartUnit
			failErr = "slice invalidated before grant commit"
		} else if pf.dbusPropsOK && pc.popErr == nil && pc.pop == popEmpty && !limitsOK && failOp == "" {
			failOp = contractv1.EnforcementPayloadOperationSetProperty
			failErr = "slice cgroup limits did not match expected properties"
		}

		// Determine if we can grant right now.
		sessDeadline, hasDL := next.sessionDeadlines[s.ID]
		_, pendingEnd := next.sessionPendingEnd[s.ID]
		sessAlive := contractv1.SessionState(s.State) == contractv1.SessionStateActive && !pendingEnd && !s.PendingEndReason.Valid && (!hasDL || sessDeadline > nowBootMs)
		leaseQueued := contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued

		// A removal hint can name an earlier slice. Keep the preparation and
		// recheck systemd outside the writer if all live evidence still agrees.
		if !trackFresh && pf.dbusPropsOK && pf.watchErr == nil && sliceOK && sessAlive && leaseQueued &&
			nowBootMs < pf.startedBootMs+prepBoundMs {
			gen, _ := d.sliceGen(pf.sliceName)
			if gen != pf.trackGen && d.canVerifySliceInMem(pf.sliceName, gen, pf.rescanGen, false) {
				return errPrepReinspect
			}
		}

		canGrant := false
		hasOtherQueued := true
		var prepActiveLeases []store.Lease
		var prepWaitsByLease map[string]map[enum.WaitReason]int64
		var grantedRow store.Lease
		var initMemEv sliceMemEvents
		var grantedCGID cgroupIdentity
		if dbusAndWatchOK && sliceOK && sessAlive && leaseQueued {
			pSnap, aLeases, wByLease, err := d.buildPolicySnapshotForWriterTx(req.ctx, tx, &next, mem, nowBootMs, next.cgroupInput())
			if err != nil {
				return err
			}
			prepActiveLeases = aLeases
			prepWaitsByLease = wByLease
			hasOtherQueued = len(pSnap.Queued) > 1
			if leaseFitsNow(pSnap, l) {
				if ev, _, merr := readSliceMemEvents(d.opts.CgroupFS, pf.sliceName); merr == nil {
					initMemEv = ev
				}
				// Re-verify population, effective limits, and directory identity after reading memory.events.
				pc2 := checkSlicePopulationInWriter(d.opts.CgroupFS, pf.sliceName)
				limitsOK2 := pc2.popErr == nil && pc2.pop == popEmpty && sliceCgroupLimitsMatch(d.opts.CgroupFS, pf.sliceName, pf.wantProps)
				cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, pf.sliceName)
				if pc2.popErr == nil && pc2.pop == popEmpty && limitsOK2 && afterErr == nil && cgAfter.valid && !cgBefore.replacedBy(cgAfter) && !pc2.identityReplaced {
					canGrant = true
					grantedCGID = cgAfter
				} else {
					pop, popErr = pc2.pop, pc2.popErr
					dbusAndWatchOK = false
					if failOp == "" {
						failOp = contractv1.EnforcementPayloadOperationStartUnit
						failErr = "slice changed during verification"
					}
				}
			}
		}

		if canGrant {
			waits := prepWaitsByLease[l.ID]
			if waits == nil {
				waits = make(map[enum.WaitReason]int64)
				prepWaitsByLease[l.ID] = waits
			}
			pq := policy.Queued{
				ID:        l.ID,
				Seq:       l.Seq,
				Need:      needFromLease(l),
				Folded:    waits,
				MarkMs:    l.WaitMarkBootMs.Int64,
				Published: next.leasePublished[l.ID],
			}
			fold, err := safeExitFold(pq, nowBootMs)
			if err != nil {
				return err
			}
			if fold.Ms > 0 {
				if err := q.AddLeaseWait(req.ctx, store.AddLeaseWaitParams{
					LeaseID: l.ID,
					Reason:  string(fold.Reason),
					WaitMs:  fold.Ms,
				}); err != nil {
					return err
				}
				waits[fold.Reason] += fold.Ms
			}

			var memHighNull, memMaxNull sql.NullInt64
			if pf.wantProps.memHighMiB > 0 {
				memHighNull = sql.NullInt64{Int64: pf.wantProps.memHighMiB, Valid: true}
				memMaxNull = sql.NullInt64{Int64: pf.wantProps.memMaxMiB, Valid: true}
			}
			cgDevNull, cgInoNull := cgroupIDSQL(grantedCGID)
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET state = 'granted', granted_at_ms = ?, granted_boot_ms = ?,
				       mode = 'cgroup', cpu_weight = ?, mem_high_mib = ?, mem_max_mib = ?,
				       verified_epoch = ?, cgroup_dev = ?, cgroup_ino = ?,
				       mem_high_baseline = ?, mem_max_baseline = ?,
				       wait_mark_boot_ms = NULL, published_reasons_json = NULL, retry_at_boot_ms = NULL,
				       rev = rev + 1
				WHERE id = ? AND state = 'queued'`,
				nowWallMs, nowBootMs, int64(pf.wantProps.cpuWeight), memHighNull, memMaxNull,
				next.epoch, cgDevNull, cgInoNull, initMemEv.high, initMemEv.max, l.ID); err != nil {
				return err
			}
			if err := q.DeleteSlicePreparation(req.ctx, pf.sliceName); err != nil {
				return err
			}
			if _, wasOrphan := next.unleasedSlices[pf.sliceName]; wasOrphan {
				if err := q.DeleteOrphanSlice(req.ctx, pf.sliceName); err != nil {
					return err
				}
				delete(next.orphanCharges, pf.sliceName)
				delete(next.unleasedSlices, pf.sliceName)
			}
			next.leaseGrantedBoot[l.ID] = nowBootMs
			delete(next.leaseRetryAt, l.ID)
			delete(next.leasePublished, l.ID)
			next.leaseCgroupID[l.ID] = grantedCGID
			next.leaseMemBaseline[l.ID] = initMemEv
			if l.MaxHoldS.Valid && !l.HoldOverdueAlertedAtMs.Valid {
				next.grantedAlerts[l.ID] = grantedAlertInfo{
					alertOriginBootMs: nowBootMs,
					maxHoldMs:         l.MaxHoldS.Int64 * 1000,
				}
			}
			grantedRow = l
			grantedRow.State = string(contractv1.LeaseStateGranted)
			grantedRow.GrantedAtMs = sql.NullInt64{Int64: nowWallMs, Valid: true}
			grantedRow.GrantedBootMs = sql.NullInt64{Int64: nowBootMs, Valid: true}
			grantedRow.Mode = sql.NullString{String: string(contractv1.ModeCgroup), Valid: true}
			grantedRow.CpuWeight = sql.NullInt64{Int64: int64(pf.wantProps.cpuWeight), Valid: true}
			grantedRow.MemHighMib = memHighNull
			grantedRow.MemMaxMib = memMaxNull
			grantedRow.VerifiedEpoch = sql.NullInt64{Int64: next.epoch, Valid: true}
			grantedRow.CgroupDev = cgDevNull
			grantedRow.CgroupIno = cgInoNull
			grantedRow.MemHighBaseline = sql.NullInt64{Int64: initMemEv.high, Valid: true}
			grantedRow.MemMaxBaseline = sql.NullInt64{Int64: initMemEv.max, Valid: true}
			grantedRow.WaitMarkBootMs = sql.NullInt64{}
			grantedRow.PublishedReasonsJson = sql.NullString{}
			grantedRow.RetryAtBootMs = sql.NullInt64{}
			grantedRow.Rev++
			for i := range prepActiveLeases {
				if prepActiveLeases[i].ID == l.ID {
					prepActiveLeases[i] = grantedRow
					break
				}
			}

			waited := int(sumWaitMap(waits))
			wm := buildWaitMsByReason(waits)
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindLeaseGranted, &l.ID, &l.SessionID, contractv1.TransitionPayload{
				Seq:            contractv1.LeaseSeq(l.Seq),
				FromState:      string(contractv1.LeaseStateQueued),
				ToState:        contractv1.LeaseStateGranted,
				Class:          enum.Class(l.Class),
				Tenant:         contractv1.Tenant(l.Tenant),
				EndReason:      nil,
				WaitedMs:       &waited,
				WaitMsByReason: &wm,
			}); err != nil {
				return err
			}
			outcome = prepOutcomeGranted
			grantedVerified = true
		} else {
			// Non-grant outcome: decide disposition from live cgroupfs population + lease state.
			isPopulated := pop == popPopulated
			isUnreadable := popErr != nil || pop == popUnknown
			isConfirmedAbsent := popErr == nil && pop == popAbsent && !pf.dbusActive && pf.dbusReachable

			// Distinguish an aborted grant (D-Bus & empty slice OK, but lease cancelled/session ended/paused/no longer fits)
			// from an enforcement/slice failure.
			isAbort := dbusAndWatchOK && popErr == nil && pop == popEmpty && beforeErr == nil && cgBefore.valid
			if !leaseQueued && (isPopulated || isUnreadable || isConfirmedAbsent) && pf.dbusPropsOK {
				// Lease was already cancelled while inspection was in flight.
				isAbort = true
			}

			if isPopulated || isUnreadable {
				// Atomically convert slice_preparations -> charged orphan_slices (never stop populated/unreadable slice).
				next.orphanCharges[pf.sliceName] = orphanCharge{
					leaseID:   l.ID,
					seq:       l.Seq,
					sliceName: pf.sliceName,
					need:      needFromLease(l),
				}
				if err := q.UpsertOrphanSlice(req.ctx, store.UpsertOrphanSliceParams{
					Unit:          pf.sliceName,
					LeaseID:       sql.NullString{String: l.ID, Valid: true},
					FirstSeenAtMs: nowWallMs,
					Populated:     1,
					Charged:       1,
				}); err != nil {
					return err
				}
				if err := q.DeleteSlicePreparation(req.ctx, pf.sliceName); err != nil {
					return err
				}
				if _, exists := next.unleasedSlices[pf.sliceName]; !exists {
					us := contractv1.UnleasedSlice{
						Unit:      contractv1.UnitName(pf.sliceName),
						Populated: true,
						FirstSeen: tsFromMs(nowWallMs),
					}
					next.unleasedSlices[pf.sliceName] = us
					if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
						return err
					}
				}
				if isUnreadable {
					failOp = contractv1.EnforcementPayloadOperationReadCgroup
					if popErr != nil {
						failErr = "read cgroup.events: " + popErr.Error()
					} else {
						failErr = "slice cgroup.events unreadable"
					}
				} else if failOp == "" {
					failOp = contractv1.EnforcementPayloadOperationStartUnit
					failErr = "existing slice is already populated"
				}
			} else if isConfirmedAbsent {
				// Both systemd (!active) and current writer cgroupfs (popAbsent) agree the slice is gone (0016 exotic #2).
				if err := q.DeleteSlicePreparation(req.ctx, pf.sliceName); err != nil {
					return err
				}
			} else {
				// Slice exists and is empty, or D-Bus state is uncertain: retain slice_preparations and hold
				// capacity under a monotonic operation-owned cleanup token until detached StopUnit confirms absence.
				cleanupOpID = d.nextOpID()
				next.prepCleanup = &prepCleanupHold{
					opID:          cleanupOpID,
					leaseID:       l.ID,
					sliceName:     pf.sliceName,
					need:          needFromLease(l),
					seq:           l.Seq,
					startedBootMs: pf.startedBootMs,
				}
			}

			if isAbort {
				outcome = prepOutcomeAborted
			} else {
				if !leaseQueued {
					delete(next.leaseRetryAt, l.ID)
				} else if l.WaitTimeoutS.Valid && l.WaitTimeoutS.Int64 == 0 {
					delete(next.leaseRetryAt, l.ID)
					prepFailedLeaseID = l.ID
				} else {
					retryAt := nowBootMs + prepRetryDelayMs
					next.leaseRetryAt[l.ID] = retryAt
					if _, err := tx.ExecContext(req.ctx, `
						UPDATE leases SET retry_at_boot_ms = ?
						WHERE id = ? AND state = 'queued'`, retryAt, l.ID); err != nil {
						return err
					}
				}
				if failOp == "" {
					failOp = contractv1.EnforcementPayloadOperationStartUnit
				}
				if failErr == "" {
					failErr = "slice preparation failed"
				}
				if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, nil, nil, contractv1.EnforcementPayload{
					Operation: failOp,
					Unit:      contractv1.UnitName(pf.sliceName),
					DbusError: truncateDBusErr(failErr),
				}); err != nil {
					return err
				}
				outcome = prepOutcomeFailed
			}
		}

		if outcome == prepOutcomeGranted && !hasOtherQueued {
			next.lastPassNextMs = 0
			finalView, err = d.buildLeaseViewTx(
				req.ctx, tx, grantedRow, s.Holder, mem, next.hasGPU, nowBootMs, nowWall,
				nil, next.leaseGrantedBoot, next.leasePublished, &next.gpuLockDelayUntilBoot, next.cgroupInput(),
			)
			if err != nil {
				return err
			}
			committedSnap, err = d.captureSnapshotFromDataTx(req.ctx, tx, &next, prepActiveLeases, prepWaitsByLease, nowBootMs)
			return err
		}
		if err := d.runPassTxWithFailed(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall, prepFailedLeaseID); err != nil {
			return err
		}
		updated, err := q.GetLeaseByID(req.ctx, l.ID)
		if err != nil {
			return err
		}
		finalView, err = d.buildLeaseViewTx(
			req.ctx, tx, updated, s.Holder, mem, next.hasGPU, nowBootMs, nowWall,
			nil, next.leaseGrantedBoot, next.leasePublished, &next.gpuLockDelayUntilBoot, next.cgroupInput(),
		)
		if err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if errors.Is(err, errPrepReinspect) {
		return writerResp{status: http.StatusOK, body: prepCommitReply{outcome: prepOutcomeReinspect}}
	}
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit grant"}}
	}

	if grantedVerified {
		if !d.markSliceVerifiedInMem(pf.leaseID, pf.sliceName, pf.trackGen, pf.rescanGen, false) {
			d.triggerReconcile()
		}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneTerminalInMem(committedSnap)
	d.setDBWritable(true)
	if pf.dbusPropsOK {
		d.setCgroupHealth(true, d.ws.classSlicesPresent)
	}
	d.broadcast()
	d.launchPrepIfPending()

	return writerResp{status: http.StatusOK, body: prepCommitReply{
		outcome:         outcome,
		needCleanupHold: cleanupOpID != 0,
		cleanupOpID:     cleanupOpID,
		resp:            writerResp{status: http.StatusCreated, body: finalView},
	}}
}

// handleFinishPrepCleanup validates cleanup completion against the hold's operation ID (never a lease/slice
// generation) and synchronously re-reads cgroupfs before releasing or transferring the charge (0016 #1).
func (d *Daemon) handleFinishPrepCleanup(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	done := req.prepCleanupDone
	if d.ws.prepCleanup == nil || d.ws.prepCleanup.sliceName != done.sliceName || d.ws.prepCleanup.opID != done.opID {
		return writerResp{status: http.StatusOK, body: finishPrepCleanupReply{needRetry: false}}
	}

	hold := *d.ws.prepCleanup
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hold.sliceName)
	pop, popErr := pc.pop, pc.popErr

	// Re-check live cgroupfs: a late StopUnit "done" cannot free a slice that is now populated or empty again.
	isAbsent := popErr == nil && pop == popAbsent && done.dbusConfirmedGone
	isUnreadable := popErr != nil || pop == popUnknown
	isPopulated := pop == popPopulated || done.consistsOf

	if !isAbsent && !isUnreadable && !isPopulated {
		// 0018 #8: slice is still present and empty (or D-Bus did not confirm absence); return retry
		// directly to the worker owning this operation instead of a lossy channel enqueue.
		return writerResp{status: http.StatusOK, body: finishPrepCleanupReply{needRetry: true}}
	}

	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}

	isOrphan := isPopulated || isUnreadable
	next := d.ws.clone()
	next.prepCleanup = nil
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		if err := q.DeleteSlicePreparation(req.ctx, hold.sliceName); err != nil {
			return err
		}
		if isOrphan {
			// R7-2 (pinned rule 19): release hold, persist orphan_slice, keep capacity charged.
			next.orphanCharges[hold.sliceName] = orphanCharge{
				leaseID:   hold.leaseID,
				seq:       hold.seq,
				sliceName: hold.sliceName,
				need:      hold.need,
			}
			if err := q.UpsertOrphanSlice(req.ctx, store.UpsertOrphanSliceParams{
				Unit:          hold.sliceName,
				LeaseID:       sql.NullString{String: hold.leaseID, Valid: true},
				FirstSeenAtMs: nowWallMs,
				Populated:     1,
				Charged:       1,
			}); err != nil {
				return err
			}
			if _, exists := next.unleasedSlices[hold.sliceName]; !exists {
				us := contractv1.UnleasedSlice{
					Unit:      contractv1.UnitName(hold.sliceName),
					Populated: true,
					FirstSeen: tsFromMs(nowWallMs),
				}
				next.unleasedSlices[hold.sliceName] = us
				if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
					return err
				}
			}
			if isUnreadable {
				errMsg := done.errStr
				if popErr != nil {
					errMsg = "read cgroup.events: " + popErr.Error()
				} else if errMsg == "" {
					errMsg = "cgroup.events unreadable during cleanup"
				}
				if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, nil, nil, contractv1.EnforcementPayload{
					Operation: contractv1.EnforcementPayloadOperationReadCgroup,
					Unit:      contractv1.UnitName(hold.sliceName),
					DbusError: truncateDBusErr(errMsg),
				}); err != nil {
					return err
				}
			}
		}
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to finish prep cleanup"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	if isAbsent {
		d.disarmSliceWatches(hold.sliceName)
	}
	d.broadcast()
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: finishPrepCleanupReply{needRetry: false}}
}

func (d *Daemon) handlePrepCleanupAlert(req writerReq) writerResp {
	ap := req.prepCleanupAlert
	if d.ws.prepCleanup == nil || d.ws.prepCleanup.sliceName != ap.sliceName || d.ws.prepCleanup.opID != ap.opID {
		return writerResp{status: http.StatusOK}
	}
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	errMsg := ap.errStr
	if errMsg == "" {
		errMsg = "cleanup StopUnit keeps failing"
	}
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, nil, nil, contractv1.EnforcementPayload{
			Operation: contractv1.EnforcementPayloadOperationStopUnit,
			Unit:      contractv1.UnitName(ap.sliceName),
			DbusError: truncateDBusErr(errMsg),
		}); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to record cleanup alert"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK}
}

// handleGPUScanResult applies an asynchronous /proc GPU scan result from gpuScanWorkerLoop (R7-8).
func (d *Daemon) handleGPUScanResult(req writerReq) writerResp {
	gs := req.gpuScanRes
	if gs.gen < d.ws.lastGPUScanGen {
		return writerResp{status: http.StatusOK}
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	// Ignore duplicate scans for a 30 s window that was already applied (e.g. timer + syncDueWorkForRead racing).
	if d.ws.nextGPUScanBootMs > 0 && nowBootMs < d.ws.nextGPUScanBootMs {
		return writerResp{status: http.StatusOK}
	}

	if gs.err != nil {
		d.ws.gpuScanOK = false
		d.ws.lastGPUScanGen = gs.gen
		d.ws.nextGPUScanBootMs = nowBootMs + gpuScanIntervalMs
		d.publishSnapshotNoTx()
		return writerResp{status: http.StatusOK}
	}

	snap := d.snap.Load()
	var activeLeases []store.Lease
	if snap != nil {
		activeLeases = snap.activeLeases
	}
	unleased, nextTracked, emitDet, emitClr := classifyGPUHolders(d.opts.CgroupRoot, activeLeases, gs.samples, d.ws.gpuHolders, nowWallMs)
	if !emitDet && !emitClr {
		d.ws.gpuScanOK = true
		d.ws.lastGPUScanGen = gs.gen
		d.ws.gpuHolders = nextTracked
		d.ws.gpuScan = contractv1.StatusCapacityGPUScan{
			ScanScope: contractv1.StatusCapacityGPUScanScanScopeOwnUid,
			ScannedAt: tsFromMs(nowWallMs),
			Unleased:  unleased,
		}
		d.ws.nextGPUScanBootMs = nowBootMs + gpuScanIntervalMs
		d.publishSnapshotNoTx()
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		activeNow, err := store.NewQueries(tx).ListActiveLeases(req.ctx)
		if err != nil {
			return err
		}
		ul, tr, det, clr := classifyGPUHolders(d.opts.CgroupRoot, activeNow, gs.samples, next.gpuHolders, nowWallMs)
		next.gpuScanOK = true
		next.lastGPUScanGen = gs.gen
		next.gpuHolders = tr
		next.gpuScan = contractv1.StatusCapacityGPUScan{
			ScanScope: contractv1.StatusCapacityGPUScanScanScopeOwnUid,
			ScannedAt: tsFromMs(nowWallMs),
			Unleased:  ul,
		}
		if det {
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindGPUUnleasedDetected, nil, nil, contractv1.GPUUnleasedPayload{
				Holders: ul,
			}); err != nil {
				return err
			}
		} else if clr {
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindGPUUnleasedCleared, nil, nil, contractv1.GPUUnleasedPayload{
				Holders: []contractv1.UnleasedGPUHolder{},
			}); err != nil {
				return err
			}
		}
		next.nextGPUScanBootMs = nowBootMs + gpuScanIntervalMs
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit GPU scan"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK}
}

func leaseFitsNow(s policy.Snapshot, l store.Lease) bool {
	if s.Recovering || s.Paused[enum.Class(l.Class)] {
		return false
	}
	if s.Mode == enum.ModeCgroup && s.EnforcementDown {
		return false
	}
	var usedCPU int
	var usedMem int64
	var gpuUsed int
	var interUsed int
	for _, c := range s.Charged {
		usedCPU += c.Need.CPU
		usedMem += c.Need.MemMiB
		if c.Need.GPU {
			gpuUsed++
		}
		if c.Need.Class == enum.ClassInteractive && c.Need.Tenant == l.Tenant {
			interUsed++
		}
	}
	if int(l.CpuTokens) > 0 && int(l.CpuTokens) > s.CPUCapacity-usedCPU {
		return false
	}
	if l.MemMib > 0 && (l.MemMib > s.MemBudgetMiB-usedMem || s.MemAvailableMiB-l.MemMib < s.MemLiveFloorMiB) {
		return false
	}
	if l.Gpu == string(contractv1.GPUExclusive) && (!s.HasGPU || gpuUsed > 0) {
		return false
	}
	if enum.Class(l.Class) == enum.ClassInteractive && interUsed >= s.InteractiveMaxPerTenant {
		return false
	}
	return true
}

// invalidateLease withdraws a lease's verification after an unusable observation; the charge stays.
func (d *Daemon) invalidateLease(ctx context.Context, l store.Lease, needReconcile bool) writerResp {
	resp := leaseResp(leaseReply{invalidated: true, needReconcile: needReconcile})
	if !l.VerifiedEpoch.Valid {
		d.markLeaseUnverifiedOnlyInMem(l.ID)
		return resp
	}
	d.markLeaseUnverifiedInMem(l.ID)
	next := d.ws.clone()
	next.modePrereqsOK = readModePrerequisites(d.opts.CgroupFS)
	var committedSnap *readSnapshot
	err := d.storeWrite(ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE leases SET verified_epoch = NULL
			WHERE id = ? AND state IN ('granted', 'draining')`, l.ID); err != nil {
			return err
		}
		var err error
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, d.opts.Clock.Boot().Milliseconds())
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to invalidate lease"}}
	}
	d.clearInvalidationPending(l.ID)
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return resp
}

// releaseDrain ends one draining lease from the observation made in this writer turn, and commits
// before any other slice is read.
func (d *Daemon) releaseDrain(ctx context.Context, leaseID, sliceName string, obs terminalObs) writerResp {
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()
	next := d.ws.clone()
	next.modePrereqsOK = readModePrerequisites(d.opts.CgroupFS)
	var ended bool
	var committedSnap *readSnapshot
	err = d.storeWrite(ctx, func(tx store.Tx) error {
		cur, err := store.NewQueries(tx).GetLeaseByID(ctx, leaseID)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && contractv1.LeaseState(cur.State) != contractv1.LeaseStateDraining) {
			return nil
		}
		if err != nil {
			return err
		}
		toState, er := drainingFinalState(cur.EndReason.String)
		if err := d.endGrantedLeaseWithObservationTx(ctx, tx, idSrc, &next, cur, toState, er, nil, obs, true, nowBootMs, nowWall.UnixMilli()); err != nil {
			return err
		}
		ended = true
		if err := d.runPassTx(ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit drain end"}}
	}
	if !ended {
		return writerResp{status: http.StatusOK}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneLeaseInMem(leaseID, sliceName)
	d.setDBWritable(true)
	d.broadcast()
	// Stop the slice only after the terminal commit (pinned rule 6); an absent one needs no stop.
	if obs.pop == popEmpty {
		d.enqueueStopSlice(cleanupReq{sliceName: sliceName})
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
}

// noteDrainReplaced persists counters_lost the first time a draining slice is seen replaced (0016
// exotic #1), so the drain's end returns a reset receipt even across a restart.
func (d *Daemon) noteDrainReplaced(ctx context.Context, l store.Lease, obs terminalObs) (bool, *apiError) {
	if l.CountersLost != 0 || (!obs.identityReplaced && !d.ws.leaseCgroupID[l.ID].replacedBy(obs.cgID)) {
		return false, nil
	}
	return true, d.recordSliceReplaced(ctx, l.ID, obs.cgID)
}

// handleSteadyLease reads ONE charged lease's slice, decides its release or verification and commits
// before any other slice is read.
func (d *Daemon) handleSteadyLease(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	h := req.lease
	l, ok, apiErr := d.hintedLease(req.ctx, h)
	if !ok || apiErr != nil {
		return writerResp{status: http.StatusOK, body: leaseReply{}, apiErr: apiErr}
	}
	st := contractv1.LeaseState(l.State)

	// Finish a granted lease whose session already ended (a crash inside a multi-lease close or expiry).
	if _, alive := d.ws.sessionDeadlines[l.SessionID]; st == contractv1.LeaseStateGranted && !alive {
		if _, pending := d.ws.sessionPendingEnd[l.SessionID]; !pending {
			if handled, apiErr := d.finishEndedSessionLease(req.ctx, l); handled || apiErr != nil {
				return writerResp{status: http.StatusOK, apiErr: apiErr}
			}
		}
	}

	if st == contractv1.LeaseStateDraining && !h.dbusErr && !h.watchErr {
		pc := checkSlicePopulationInWriter(d.opts.CgroupFS, h.sliceName)
		switch {
		case pc.popErr != nil:
		case !h.dbusActive && pc.pop == popAbsent:
			return d.releaseDrain(req.ctx, l.ID, h.sliceName, terminalObs{pop: popAbsent})
		case h.dbusActive && pc.pop == popEmpty:
			obs := d.observeSliceForReleaseInWriter(h.sliceName)
			if obs.pop == popEmpty {
				// A failed enforcement does not hold a drain: the slice is empty.
				return d.releaseDrain(req.ctx, l.ID, h.sliceName, obs)
			}
			if replaced, apiErr := d.noteDrainReplaced(req.ctx, l, obs); replaced {
				return writerResp{status: http.StatusOK, body: leaseReply{needReconcile: !h.verify}, apiErr: apiErr}
			}
		}
	}

	resp := d.verifyLease(req.ctx, l, h)
	if r, ok := resp.body.(leaseReply); ok && r.unusable {
		return d.invalidateLease(req.ctx, l, !h.verify && l.EnforcementFailed == 0)
	}
	return resp
}

func (d *Daemon) finishEndedSessionLease(ctx context.Context, l store.Lease) (bool, *apiError) {
	var sess store.Session
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		var err error
		sess, err = store.NewQueries(tx).GetSession(ctx, l.SessionID)
		return err
	})
	if err != nil || contractv1.SessionState(sess.State) == contractv1.SessionStateActive {
		return false, nil
	}
	toState, er := contractv1.LeaseStateExpired, enum.EndReasonSessionExpired
	if contractv1.SessionState(sess.State) == contractv1.SessionStateClosed {
		toState, er = contractv1.LeaseStateReleased, enum.EndReasonSessionClosed
	}
	idSrc, err := d.newEventIDSource()
	if err == nil {
		err = d.finishDeferredSessionLease(idSrc, l, toState, er, d.opts.Clock.Boot().Milliseconds(), d.opts.Clock.Wall())
	}
	if err != nil {
		return false, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to finish ended session lease"}
	}
	d.broadcast()
	d.launchPrepIfPending()
	return true, nil
}

// handleSteadyUnleased reads ONE unleased slice, then releases it or updates its record and commits
// before any other slice is read.
func (d *Daemon) handleSteadyUnleased(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	hint := req.unleased
	ok := writerResp{status: http.StatusOK}
	if d.sliceOwned(hint.name) {
		return ok
	}
	us, recorded := d.ws.unleasedSlices[hint.name]
	_, charged := d.ws.orphanCharges[hint.name]
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hint.name)
	gone := pc.popErr == nil && pc.pop == popAbsent
	populated := pc.popErr != nil || pc.pop != popEmpty || hint.consistsOf
	switch {
	case gone && !hint.dbusConfirmedGone:
		return ok
	case gone && !recorded && !charged:
		d.disarmSliceWatches(hint.name)
		return ok
	case !gone && !recorded:
		return d.recordOrphan(req.ctx, hint.name, populated)
	case !gone && us.Populated == populated:
		return ok
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	mem := d.readMemInWriter()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		if gone {
			if err := q.DeleteOrphanSlice(req.ctx, hint.name); err != nil {
				return err
			}
			delete(next.orphanCharges, hint.name)
			delete(next.unleasedSlices, hint.name)
			if charged {
				if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
					return err
				}
			}
		} else {
			var popInt int64
			if populated {
				popInt = 1
			}
			us.Populated = populated
			next.unleasedSlices[hint.name] = us
			if err := q.UpdateOrphanSlicePopulated(req.ctx, store.UpdateOrphanSlicePopulatedParams{Populated: popInt, Unit: hint.name}); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply unleased slice"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	if gone {
		d.disarmSliceWatches(hint.name)
	}
	d.broadcast()
	d.launchPrepIfPending()
	return ok
}

// handleFinalizeLiveRescan updates cgroup prerequisites/health and acknowledges a completed full watcher rescan.
func (d *Daemon) handleFinalizeLiveRescan(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	fr := req.finalizeRescan
	prereqsOK := readModePrerequisites(d.opts.CgroupFS)
	prereqsChanged := prereqsOK != d.ws.modePrereqsOK
	if prereqsChanged && d.ws.hasQueuedLeases {
		idSrc, err := d.newEventIDSource()
		if err != nil {
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
		}
		nowWall := d.opts.Clock.Wall()
		nowBootMs := d.opts.Clock.Boot().Milliseconds()
		mem := d.readMemInWriter()
		next := d.ws.clone()
		next.modePrereqsOK = prereqsOK
		if fr.dbusOK {
			next.dbusReachable = true
		}
		var committedSnap *readSnapshot
		err = d.storeWrite(req.ctx, func(tx store.Tx) error {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
			committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
			return err
		})
		if err != nil {
			d.recordWriteErr(req.ctx, err)
			return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to update cgroup prerequisites"}}
		}
		d.ws = next
		d.snap.Store(committedSnap)
		d.setDBWritable(true)
		if fr.dbusOK {
			d.setCgroupHealth(true, d.ws.classSlicesPresent)
		}
		if fr.fullRescan && !fr.anyInvalidated && !fr.anyStale {
			d.finishWatcherRescan(fr.rescanGen)
		}
		d.broadcast()
		d.launchPrepIfPending()
		return writerResp{status: http.StatusOK}
	}

	d.ws.modePrereqsOK = prereqsOK
	if fr.dbusOK {
		d.ws.dbusReachable = true
		d.setCgroupHealth(true, d.ws.classSlicesPresent)
	}
	if fr.fullRescan && !fr.anyInvalidated && !fr.anyStale {
		d.finishWatcherRescan(fr.rescanGen)
	}
	d.publishSnapshotNoTx()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleSliceRemovedCmd(req writerReq) writerResp {
	ev := req.sliceRemovedEv
	isCharged := false
	needDB := false
	if snap := d.snap.Load(); snap != nil {
		for _, l := range snap.activeLeases {
			if l.ID == ev.leaseID {
				st := contractv1.LeaseState(l.State)
				if st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining {
					isCharged = true
					if l.VerifiedEpoch.Valid {
						needDB = true
					}
				}
				break
			}
		}
	}
	if !needDB {
		d.clearInvalidationPending(ev.leaseID)
		if isCharged {
			d.triggerReconcile()
		}
		return writerResp{status: http.StatusOK}
	}

	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var committedSnap *readSnapshot

	err := d.storeWrite(req.ctx, func(tx store.Tx) error {
		if _, err := tx.ExecContext(req.ctx, `
			UPDATE leases SET verified_epoch = NULL
			WHERE id = ? AND state IN ('granted', 'draining')`, ev.leaseID); err != nil {
			return err
		}
		var err error
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		d.triggerReconcile()
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to record slice removal"}}
	}

	d.clearInvalidationPending(ev.leaseID)
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	d.triggerReconcile()
	return writerResp{status: http.StatusOK}
}

func (d *Daemon) handleWatcherRescanCmd(req writerReq) writerResp {
	// Collect all charged leases in the writer's authoritative state not yet verified at this rescan generation.
	pendingSet := make(map[string]bool)
	for _, lid := range d.pendingDBInvalidations() {
		if !d.isLeaseVerifiedAtOrAfterRescan(lid, req.watcherRescanGen) {
			pendingSet[lid] = true
		} else {
			d.clearInvalidationPending(lid)
		}
	}
	if snap := d.snap.Load(); snap != nil {
		for _, l := range snap.activeLeases {
			st := contractv1.LeaseState(l.State)
			if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) &&
				!d.isLeaseVerifiedAtOrAfterRescan(l.ID, req.watcherRescanGen) {
				if l.VerifiedEpoch.Valid {
					d.markLeaseUnverifiedInMem(l.ID)
					pendingSet[l.ID] = true
				} else {
					d.markLeaseUnverifiedOnlyInMem(l.ID)
				}
			}
		}
	}
	if len(pendingSet) == 0 {
		return writerResp{status: http.StatusOK}
	}
	pending := make([]string, 0, len(pendingSet))
	for lid := range pendingSet {
		pending = append(pending, lid)
	}
	slices.Sort(pending)

	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err := d.storeWrite(req.ctx, func(tx store.Tx) error {
		for _, lid := range pending {
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, lid); err != nil {
				return err
			}
		}
		var err error
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to invalidate leases on watcher rescan"}}
	}
	for _, lid := range pending {
		d.clearInvalidationPending(lid)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK}
}

// handleCgroupEventsHint consumes an inotify cgroup.events hint by reading cgroupfs synchronously
// in the writer. It is the 1 s watcher path of the steady-state release.
func (d *Daemon) handleCgroupEventsHint(req writerReq) writerResp {
	ok := writerResp{status: http.StatusOK}
	if d.cfg.Mode == contractv1.ModeCgroup && d.ws.recovering {
		return ok
	}
	ev := req.cgroupEventsEv
	l, found := d.chargedLease(ev.leaseID)
	if !found || contractv1.LeaseState(l.State) != contractv1.LeaseStateDraining {
		return ok
	}
	obs := d.observeSliceForReleaseInWriter(ev.sliceName)
	switch obs.pop {
	case popEmpty:
		return d.releaseDrain(req.ctx, l.ID, ev.sliceName, obs)
	case popAbsent:
		d.triggerReconcile()
	case popPopulated, popUnknown:
		replaced, apiErr := d.noteDrainReplaced(req.ctx, l, obs)
		if apiErr != nil {
			return writerResp{apiErr: apiErr}
		}
		if replaced {
			d.triggerReconcile()
		}
	}
	return ok
}

func (d *Daemon) applyThrottleAlertTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	leaseID string,
	ev sliceMemEvents,
	curBytes int64,
	nowWallMs int64,
) error {
	l, err := store.NewQueries(tx).GetLeaseByID(ctx, leaseID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	st := contractv1.LeaseState(l.State)
	if (st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining) || l.MemThrottleAlertedAtMs.Valid {
		return nil
	}
	memHighMiB := int(l.MemMib)
	if l.MemHighMib.Valid && l.MemHighMib.Int64 >= 1 {
		memHighMiB = int(l.MemHighMib.Int64)
	}
	if memHighMiB < 1 {
		return nil
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE leases SET mem_throttle_alerted_at_ms = ?, mem_high_baseline = ?, mem_max_baseline = ?
		WHERE id = ? AND mem_throttle_alerted_at_ms IS NULL AND state IN ('granted', 'draining')`,
		nowWallMs, ev.high, ev.max, l.ID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindLeaseMemThrottled, &l.ID, &l.SessionID, contractv1.ThrottlePayload{
			MemHighEvents:   int(ev.high),
			MemMaxEvents:    int(ev.max),
			MemOomKills:     int(ev.oomKill),
			MemHighMiB:      memHighMiB,
			MemCurrentBytes: int(curBytes),
		}); err != nil {
			return err
		}
	}
	ws.leaseMemBaseline[l.ID] = ev
	return nil
}

// handleMemoryEventsHint consumes an inotify memory.events hint by reading memory.events synchronously
// in the writer, bracketed with directory identity checks.
func (d *Daemon) handleMemoryEventsHint(req writerReq) writerResp {
	ev := req.memoryEventsEv
	if snap := d.snap.Load(); snap != nil {
		stillEligible := false
		for _, l := range snap.activeLeases {
			if l.ID == ev.leaseID {
				st := contractv1.LeaseState(l.State)
				if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) && !l.MemThrottleAlertedAtMs.Valid {
					stillEligible = true
				}
				break
			}
		}
		if !stillEligible {
			return writerResp{status: http.StatusOK}
		}
	}

	cgBefore, beforeErr := statCgroupIdentity(d.opts.CgroupFS, ev.sliceName)
	mev, curBytes, rerr := readSliceMemEvents(d.opts.CgroupFS, ev.sliceName)
	cgAfter, afterErr := statCgroupIdentity(d.opts.CgroupFS, ev.sliceName)
	if rerr != nil || beforeErr != nil || afterErr != nil || (cgBefore.valid && cgBefore.replacedBy(cgAfter)) {
		d.triggerReconcile()
		return writerResp{status: http.StatusOK}
	}
	if prevID, had := d.ws.leaseCgroupID[ev.leaseID]; had && cgAfter.valid && prevID.replacedBy(cgAfter) {
		d.triggerReconcile()
		return writerResp{status: http.StatusOK}
	}

	prev := d.ws.leaseMemBaseline[ev.leaseID]
	if mev.high <= prev.high && mev.max <= prev.max {
		d.ws.leaseMemBaseline[ev.leaseID] = mev
		return writerResp{status: http.StatusOK}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, ev.leaseID, mev, curBytes, nowWallMs); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit throttle alert"}}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK}
}

// classifyGPUHolders classifies ProcFS GPU holders against active charged GPU leases and computes
// updated unleased list, tracked holders map, and whether detected/cleared events should fire (pinned rule 13, R6-22).
func classifyGPUHolders(
	cgroupRoot string,
	activeLeases []store.Lease,
	samples []gpuHolderSample,
	prevTracked map[gpuHolderKey]trackedGPUHolder,
	nowWallMs int64,
) (
	unleased []contractv1.UnleasedGPUHolder,
	nextTracked map[gpuHolderKey]trackedGPUHolder,
	emitDetected bool,
	emitCleared bool,
) {
	var gpuLeaseSlices []string
	for _, l := range activeLeases {
		st := contractv1.LeaseState(l.State)
		if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) &&
			l.Gpu == string(contractv1.GPUExclusive) {
			gpuLeaseSlices = append(gpuLeaseSlices, leaseSliceName(enum.Class(l.Class), l.ID))
		}
	}

	nextTracked = make(map[gpuHolderKey]trackedGPUHolder)
	unleased = make([]contractv1.UnleasedGPUHolder, 0)

	sortedSamples := slices.Clone(samples)
	slices.SortFunc(sortedSamples, func(a, b gpuHolderSample) int {
		if c := cmp.Compare(a.pid, b.pid); c != 0 {
			return c
		}
		return cmp.Compare(a.startTicks, b.startTicks)
	})

	for _, s := range sortedSamples {
		leased := false
		for _, sn := range gpuLeaseSlices {
			if isCallerInSlice(cgroupRoot, sn, s.cgroup) {
				leased = true
				break
			}
		}
		if leased {
			continue
		}

		key := gpuHolderKey{pid: s.pid, startTicks: s.startTicks}
		if _, dup := nextTracked[key]; dup {
			continue
		}
		prev, existed := prevTracked[key]
		firstSeen := nowWallMs
		active := false
		if existed {
			firstSeen = prev.firstSeenWallMs
			if s.hasEngine && prev.hasEngine && s.engineNs > prev.lastEngineNs {
				active = true
			}
		} else {
			emitDetected = true
		}

		nextTracked[key] = trackedGPUHolder{
			firstSeenWallMs: firstSeen,
			hasEngine:       s.hasEngine,
			lastEngineNs:    s.engineNs,
		}

		h := contractv1.UnleasedGPUHolder{
			Pid:       s.pid,
			Comm:      s.comm,
			Cgroup:    s.cgroup,
			Active:    active,
			FirstSeen: tsFromMs(firstSeen),
		}
		if s.hasEngine {
			v := int(s.engineNs)
			h.EngineNs = &v
		}
		if s.hasVRAM {
			v := int(s.vramBytes)
			h.VramBytes = &v
		}
		unleased = append(unleased, h)
	}

	if len(prevTracked) > 0 && len(nextTracked) == 0 {
		emitCleared = true
	}
	return unleased, nextTracked, emitDetected, emitCleared
}
