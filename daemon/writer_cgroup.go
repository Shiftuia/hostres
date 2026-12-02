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
// until its operation-owned detached cleanup completes.
type prepCleanupHold struct {
	opID          uint64
	leaseID       string
	sliceName     string
	need          policy.Need
	seq           int64
	startedBootMs int64
}

// orphanCharge retains capacity charged for an orphaned slice.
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
		// A single ENOENT never proves absence. If the directory existed before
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
	ws.strayOrigins[l.ID] = nowBootMs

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
				if err := insertEventTx(ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, &l.ID, nil, contractv1.EnforcementPayload{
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
