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
// until its operation-owned detached cleanup completes (D-097, pinned rules 9, 18).
type prepCleanupHold struct {
	opID          uint64
	leaseID       string
	sliceName     string
	need          policy.Need
	seq           int64
	startedBootMs int64
}

// orphanCharge retains capacity charged for an orphaned slice while it remains in unleasedSlices (R7-2, pinned rule 19).
type orphanCharge struct {
	leaseID   string
	seq       int64
	sliceName string
	need      policy.Need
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

// terminalObs holds a synchronous writer-side cgroupfs terminal observation (D-097).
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
// evidence, and bracketing directory identity synchronously inside the writer turn (D-097, 0016 exotics #1 & #3).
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
// inside the writer turn, bracketing reads with cgroup identity checks (D-097).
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
		recovering:           ws.recovering,
		enforcementDown:      !ws.modePrereqsOK,
		preparing:            prep,
		prepCleanup:          cleanup,
		recoveredPrepCharges: ws.recoveredPrepCharges,
		orphanCharges:        ws.orphanCharges,
		retryAt:              ws.leaseRetryAt,
		prepFailedLeaseID:    prepFailedLeaseID,
	}
}

func (d *Daemon) launchPrepIfPending() {
	if d.cfg.Mode != contractv1.ModeCgroup {
		return
	}
	if d.ws.prepCleanup != nil {
		return
	}
	if d.ws.preparing == nil || d.ws.preparing.opID == d.ws.prepLaunchedOpID {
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
	cp.recoveredPrepCharges = make(map[string]orphanCharge, len(d.ws.recoveredPrepCharges))
	for k, v := range d.ws.recoveredPrepCharges {
		cp.recoveredPrepCharges[k] = v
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
		Tenant:         enum.Tenant(l.Tenant),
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
		Tenant:         enum.Tenant(l.Tenant),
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
// issues StopUnit so no decision-relevant cgroupfs read runs on a worker (D-097, 0018).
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
	if snap := d.snap.Load(); snap != nil {
		for _, l := range snap.activeLeases {
			st := contractv1.LeaseState(l.State)
			if (st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining) &&
				leaseSliceName(enum.Class(l.Class), l.ID) == sc.sliceName {
				return writerResp{status: http.StatusOK, body: stopCheckReply{owned: true}}
			}
		}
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

// applyOrphanHintsTx re-reads cgroupfs synchronously in the writer for each unleased slice D-Bus hint
// and updates orphan_slices / ws.orphanCharges / ws.unleasedSlices atomically (D-097).
func (d *Daemon) applyOrphanHintsTx(
	ctx context.Context,
	tx store.Tx,
	idSrc *uuidv7Source,
	ws *writerState,
	hints []orphanDBusHint,
	nowWallMs int64,
) (stoppedUnits []string, orphanedUnits []string, resolvedUnits map[string]bool, chargeChanged bool, err error) {
	q := store.NewQueries(tx)
	active, err := q.ListActiveLeases(ctx)
	if err != nil {
		return nil, nil, nil, false, err
	}
	ownedSlices := make(map[string]bool, len(active)+2)
	for _, l := range active {
		st := contractv1.LeaseState(l.State)
		if st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining {
			ownedSlices[leaseSliceName(enum.Class(l.Class), l.ID)] = true
		}
	}
	if ws.preparing != nil {
		ownedSlices[ws.preparing.sliceName] = true
	}
	if ws.prepCleanup != nil {
		ownedSlices[ws.prepCleanup.sliceName] = true
	}

	resolvedUnits = make(map[string]bool, len(hints))
	for _, hint := range hints {
		if ownedSlices[hint.name] {
			continue
		}
		pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hint.name)
		if pc.popErr == nil && pc.pop == popAbsent {
			if !hint.dbusConfirmedGone {
				// D-Bus did not confirm the slice absent; fail closed and keep existing charge.
				continue
			}
			_, hadCharge := ws.orphanCharges[hint.name]
			if err := q.DeleteOrphanSlice(ctx, hint.name); err != nil {
				return nil, nil, nil, false, err
			}
			delete(ws.orphanCharges, hint.name)
			delete(ws.unleasedSlices, hint.name)
			if hadCharge {
				chargeChanged = true
			}
			if hint.stoppedByUs {
				stoppedUnits = append(stoppedUnits, hint.name)
			}
			resolvedUnits[hint.name] = true
			continue
		}

		// Slice still exists on host (populated, unknown/unreadable, empty, or ConsistsOf non-empty).
		populated := int64(0)
		if pc.popErr != nil || pc.pop != popEmpty || hint.consistsOf {
			populated = 1
		}
		orphanedUnits = append(orphanedUnits, hint.name)
		resolvedUnits[hint.name] = true

		if us, ok := ws.unleasedSlices[hint.name]; ok {
			if us.Populated != (populated != 0) {
				us.Populated = populated != 0
				ws.unleasedSlices[hint.name] = us
				if err := q.UpdateOrphanSlicePopulated(ctx, store.UpdateOrphanSlicePopulatedParams{
					Populated: populated,
					Unit:      hint.name,
				}); err != nil {
					return nil, nil, nil, false, err
				}
			}
			continue
		}

		class, lid, _ := parseLeaseSliceName(hint.name)
		l, lerr := q.GetLeaseByID(ctx, lid)
		if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
			return nil, nil, nil, false, lerr
		}
		var leaseIDNull sql.NullString
		var charged int64
		if lerr == nil && enum.Class(l.Class) == class && !l.GrantedAtMs.Valid {
			ws.orphanCharges[hint.name] = orphanCharge{leaseID: l.ID, seq: l.Seq, sliceName: hint.name, need: needFromLease(l)}
			leaseIDNull = sql.NullString{String: l.ID, Valid: true}
			charged = 1
			chargeChanged = true
		}
		if err := q.UpsertOrphanSlice(ctx, store.UpsertOrphanSliceParams{
			Unit:          hint.name,
			LeaseID:       leaseIDNull,
			FirstSeenAtMs: nowWallMs,
			Populated:     populated,
			Charged:       charged,
		}); err != nil {
			return nil, nil, nil, false, err
		}
		us := contractv1.UnleasedSlice{Unit: contractv1.UnitName(hint.name), Populated: populated != 0, FirstSeen: tsFromMs(nowWallMs)}
		ws.unleasedSlices[hint.name] = us
		if err := insertEventTx(ctx, tx, idSrc, ws, nowWallMs, contractv1.KindOrphanSlice, nil, nil, us); err != nil {
			return nil, nil, nil, false, err
		}
	}
	return stoppedUnits, orphanedUnits, resolvedUnits, chargeChanged, nil
}

// handleApplyPhaseBBatch verifies a bounded batch of charged leases synchronously against cgroupfs
// while keeping the recovery gate closed (recovering=true, D-097).
// Terminal drain completions are deferred until handleCommitPhaseB (0018 #2).
func (d *Daemon) handleApplyPhaseBBatch(req writerReq) writerResp {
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

	next := d.ws.clone()
	type verifiedEntry struct {
		id        string
		slice     string
		trackGen  uint64
		rescanGen uint64
	}
	var verifiedCommitted []verifiedEntry
	var reply phaseBBatchReply
	var committedSnap *readSnapshot
	var mutated bool
	var deferredChanged bool

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		for _, hint := range req.phaseBBatch.hints {
			l, lerr := q.GetLeaseByID(req.ctx, hint.leaseID)
			if lerr != nil {
				if errors.Is(lerr, sql.ErrNoRows) {
					continue
				}
				return lerr
			}
			st := contractv1.LeaseState(l.State)
			if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
				continue
			}

			// If a removal/rescan arrived while D-Bus inspection was in flight, leave unverified
			// so handleCommitPhaseB refuses reclaim_done and re-inspects the dirty slice.
			if !d.canVerifySliceInMem(hint.sliceName, hint.trackGen, hint.rescanGen, true) {
				continue
			}

			pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hint.sliceName)

			if st == contractv1.LeaseStateDraining && !hint.dbusActive {
				if pc.popErr == nil && pc.pop == popAbsent {
					// 0018 #2: keep the lease charged and defer terminal publication until reclaim_done.
					next.phaseBDeferredDrains[l.ID] = phaseBDeferredDrain{
						leaseID:   l.ID,
						sliceName: hint.sliceName,
						missing:   true,
						rescanGen: hint.rescanGen,
					}
					deferredChanged = true
				} else {
					delete(next.phaseBDeferredDrains, l.ID)
					deferredChanged = true
					reply.needRetry = true
				}
				continue
			}

			if !hint.dbusActive || !hint.dbusPropsOK || pc.popErr != nil || pc.pop == popUnknown || pc.pop == popAbsent ||
				pc.beforeErr != nil || pc.afterErr != nil || !pc.cgBefore.valid || !pc.cgAfter.valid || pc.identityReplaced {
				reply.needRetry = true
				continue
			}

			// 0018 #5: verify effective cgroup limits directly on the directory being accepted,
			// bracketed by directory identity stats so a replaced slice cannot inherit stale D-Bus props.
			want := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
			limitsOK := sliceCgroupLimitsMatch(d.opts.CgroupFS, hint.sliceName, want)
			cgCheck, checkErr := statCgroupIdentity(d.opts.CgroupFS, hint.sliceName)
			if !limitsOK || checkErr != nil || !cgCheck.valid || pc.cgBefore.replacedBy(cgCheck) {
				reply.needRetry = true
				continue
			}

			if hint.recreated || (next.leaseCgroupID[l.ID].valid && next.leaseCgroupID[l.ID].replacedBy(cgCheck)) {
				next.leaseCountersLost[l.ID] = true
				if err := persistLeaseCountersLostTx(req.ctx, tx, l.ID); err != nil {
					return err
				}
			}
			next.leaseCgroupID[l.ID] = cgCheck
			if cgroupIDDiffersFromLease(l, cgCheck) {
				if err := persistLeaseCgroupIDTx(req.ctx, tx, l.ID, cgCheck); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = ?
				WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, l.ID); err != nil {
				return err
			}
			verifiedCommitted = append(verifiedCommitted, verifiedEntry{
				id:        l.ID,
				slice:     hint.sliceName,
				trackGen:  hint.trackGen,
				rescanGen: hint.rescanGen,
			})
			mutated = true

			// Check memory.events synchronously in the writer against persisted baseline (R7-3, review 0013).
			if mev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, hint.sliceName); merr == nil {
				prev, hasBase := next.leaseMemBaseline[l.ID]
				if !hasBase {
					next.leaseMemBaseline[l.ID] = mev
					if err := persistLeaseMemBaselineIfNullTx(req.ctx, tx, l.ID, mev); err != nil {
						return err
					}
				} else if !l.MemThrottleAlertedAtMs.Valid && (mev.high > prev.high || mev.max > prev.max) {
					if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, l.ID, mev, curBytes, nowWallMs); err != nil {
						return err
					}
				}
			}

			if st == contractv1.LeaseStateDraining {
				if pc.pop == popEmpty {
					// 0018 #2: keep empty drain charged through verification; finalize with reclaim_done.
					next.phaseBDeferredDrains[l.ID] = phaseBDeferredDrain{
						leaseID:   l.ID,
						sliceName: hint.sliceName,
						missing:   false,
						rescanGen: hint.rescanGen,
					}
					deferredChanged = true
				} else {
					if _, existed := next.phaseBDeferredDrains[l.ID]; existed {
						delete(next.phaseBDeferredDrains, l.ID)
						deferredChanged = true
					}
				}
			}
		}
		if mutated {
			committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
			return err
		}
		return nil
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply phase B batch"}}
	}
	if mutated {
		for _, v := range verifiedCommitted {
			_ = d.markSliceVerifiedInMem(v.id, v.slice, v.trackGen, v.rescanGen, true)
		}
		d.ws = next
		d.snap.Store(committedSnap)
		d.setDBWritable(true)
		d.broadcast()
	} else if deferredChanged {
		d.ws.phaseBDeferredDrains = next.phaseBDeferredDrains
	}
	return writerResp{status: http.StatusOK, body: reply}
}

// handlePlanPhaseBOrphans pages host cgroup directory discovery across bounded writer turns
// (at most inspectionBatchSize entries per turn) and returns the merged orphan plan once complete (0018 #4).
func (d *Daemon) handlePlanPhaseBOrphans(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	if req.phaseBPlanOrphans.reset {
		d.phaseBDirCursor.reset()
		d.phaseBDiscoveredDirs = make(map[string]bool)
	}
	if d.phaseBDiscoveredDirs == nil {
		d.phaseBDiscoveredDirs = make(map[string]bool)
	}

	page, done, err := d.phaseBDirCursor.step(d.opts.CgroupFS, inspectionBatchSize)
	if err != nil {
		d.phaseBDiscoveredDirs = nil
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to list lease slice dirs"}}
	}
	for _, name := range page {
		d.phaseBDiscoveredDirs[name] = true
	}
	if !done {
		return writerResp{status: http.StatusOK, body: phaseBPlanOrphansReply{done: false}}
	}

	hostDirs := d.phaseBDiscoveredDirs
	d.phaseBDiscoveredDirs = nil

	var activeLeases []store.Lease
	var persistedOrphans []store.OrphanSlice
	var persistedPreps []store.SlicePreparation
	if err := d.opts.Store.Read(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		var rerr error
		activeLeases, rerr = q.ListActiveLeases(req.ctx)
		if rerr != nil {
			return rerr
		}
		persistedOrphans, rerr = q.ListOrphanSlices(req.ctx)
		if rerr != nil {
			return rerr
		}
		persistedPreps, rerr = q.ListSlicePreparations(req.ctx)
		return rerr
	}); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to plan phase B orphans"}}
	}

	chargedSlices := make(map[string]bool)
	candidateSet := make(map[string]bool)
	for _, l := range activeLeases {
		sn := leaseSliceName(enum.Class(l.Class), l.ID)
		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
			chargedSlices[sn] = true
		case contractv1.LeaseStateQueued:
			candidateSet[sn] = true
		default:
		}
	}
	for _, name := range req.phaseBPlanOrphans.listedLeaseSlices {
		candidateSet[name] = true
	}
	for name := range hostDirs {
		candidateSet[name] = true
	}
	for _, o := range persistedOrphans {
		candidateSet[o.Unit] = true
	}
	persistedPrepSet := make(map[string]bool, len(persistedPreps))
	var chargedPrepUnits []string
	for _, p := range persistedPreps {
		candidateSet[p.Unit] = true
		persistedPrepSet[p.Unit] = true
		if chargedSlices[p.Unit] {
			chargedPrepUnits = append(chargedPrepUnits, p.Unit)
		}
	}
	var unleasedNames []string
	for name := range candidateSet {
		if !chargedSlices[name] {
			unleasedNames = append(unleasedNames, name)
		}
	}
	slices.Sort(unleasedNames)
	slices.Sort(chargedPrepUnits)
	return writerResp{status: http.StatusOK, body: phaseBPlanOrphansReply{
		done:             true,
		unleasedNames:    unleasedNames,
		persistedPrepSet: persistedPrepSet,
		chargedPrepUnits: chargedPrepUnits,
	}}
}

func (d *Daemon) handleApplyPhaseBOrphans(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var reply phaseBOrphanBatchReply
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		stopped, orphaned, resolved, _, aerr := d.applyOrphanHintsTx(req.ctx, tx, idSrc, &next, req.phaseBOrphans.hints, nowWallMs)
		if aerr != nil {
			return aerr
		}
		reply.stoppedUnits = stopped
		reply.orphanedUnits = orphaned
		for _, u := range stopped {
			next.phaseBStoppedUnits[u] = true
			delete(next.phaseBOrphanedUnits, u)
		}
		for _, u := range orphaned {
			if !next.phaseBStoppedUnits[u] {
				next.phaseBOrphanedUnits[u] = true
			}
		}

		// Delete persisted slice_preparations rows only when resolved in this same transaction
		// (confirmed gone, converted to orphan_slices, or owned by a charged lease).
		active, aerr := q.ListActiveLeases(req.ctx)
		if aerr != nil {
			return aerr
		}
		chargedSlices := make(map[string]bool)
		for _, l := range active {
			st := contractv1.LeaseState(l.State)
			if st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining {
				chargedSlices[leaseSliceName(enum.Class(l.Class), l.ID)] = true
			}
		}
		for _, unit := range req.phaseBOrphans.resolvedPrepUnits {
			if !resolved[unit] && !chargedSlices[unit] {
				continue
			}
			if err := q.DeleteSlicePreparation(req.ctx, unit); err != nil {
				return err
			}
			delete(next.recoveredPrepCharges, unit)
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply phase B orphans"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	for _, u := range reply.stoppedUnits {
		d.disarmSliceWatches(u)
	}
	d.broadcast()
	return writerResp{status: http.StatusOK, body: reply}
}

// handleVerifyPhaseBIdentityBatch verifies live cgroupfs directory identity and effective limits
// for a bounded batch of verified charged leases across writer turns (0018 #4, #5).
func (d *Daemon) handleVerifyPhaseBIdentityBatch(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	snap := d.snap.Load()
	if snap == nil {
		return writerResp{status: http.StatusOK, body: phaseBVerifyBatchReply{}}
	}
	activeByID := make(map[string]store.Lease, len(snap.activeLeases))
	for _, l := range snap.activeLeases {
		activeByID[l.ID] = l
	}

	type dirtyLease struct {
		id       string
		replaced bool
	}
	var dirty []dirtyLease
	for _, lid := range req.phaseBVerifyBatch.leaseIDs {
		l, ok := activeByID[lid]
		if !ok {
			continue
		}
		st := contractv1.LeaseState(l.State)
		if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
			continue
		}
		if dd, isDeferred := d.ws.phaseBDeferredDrains[lid]; isDeferred && dd.missing {
			continue
		}
		if !l.VerifiedEpoch.Valid || l.VerifiedEpoch.Int64 != d.ws.epoch {
			continue
		}
		sn := leaseSliceName(enum.Class(l.Class), l.ID)
		cgNow, cgErr := statCgroupIdentity(d.opts.CgroupFS, sn)
		prevID := d.ws.leaseCgroupID[l.ID]
		want := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
		limitsOK := cgErr == nil && cgNow.valid && sliceCgroupLimitsMatch(d.opts.CgroupFS, sn, want)
		replaced := prevID.valid && cgNow.valid && prevID.replacedBy(cgNow)
		if cgErr != nil || !cgNow.valid || replaced || !limitsOK {
			dirty = append(dirty, dirtyLease{id: l.ID, replaced: replaced})
		}
	}
	if len(dirty) == 0 {
		return writerResp{status: http.StatusOK, body: phaseBVerifyBatchReply{anyDirty: false}}
	}

	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err := d.storeWrite(req.ctx, func(tx store.Tx) error {
		for _, dl := range dirty {
			d.markLeaseUnverifiedInMem(dl.id)
			delete(next.phaseBDeferredDrains, dl.id)
			if _, uerr := tx.ExecContext(req.ctx, `
				UPDATE leases SET verified_epoch = NULL
				WHERE id = ? AND state IN ('granted', 'draining')`, dl.id); uerr != nil {
				return uerr
			}
			if dl.replaced {
				next.leaseCountersLost[dl.id] = true
				if err := persistLeaseCountersLostTx(req.ctx, tx, dl.id); err != nil {
					return err
				}
			}
		}
		var serr error
		committedSnap, serr = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return serr
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to invalidate replaced lease"}}
	}
	for _, dl := range dirty {
		d.clearInvalidationPending(dl.id)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK, body: phaseBVerifyBatchReply{anyDirty: true}}
}

// handleCommitPhaseB enforces the complete phase-B verification invariant using epoch/rescanGen/dirty marks
// without an unbounded stat sweep (0018 #1, #2, #4):
// - acknowledges the completed rescan generation instead of rejecting an existing watcherRescanPending;
// - finalizes up to inspectionBatchSize deferred drains right after inserting reclaim_done so every
//   terminal event has seq > reclaim_done.seq and reclaim_done derives exact counts from committed state;
// - keeps the recovery gate closed if a newer overflow, dirty slice, or remaining preparation exists.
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
	mem := d.readMemInWriter()
	prereqsOK := readModePrerequisites(d.opts.CgroupFS)

	next := d.ws.clone()
	var committedSnap *readSnapshot
	var incomplete bool
	var mutatedIncomplete bool
	var deferredUpdated bool
	var moreDrains bool
	var toStop []cleanupReq
	type leaseSlicePair struct {
		id    string
		slice string
	}
	var endedLeases []leaseSlicePair
	commitReq := req.phaseBCommit

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		_, curRGen := d.sliceGen("")
		if curRGen != commitReq.rescanGen {
			incomplete = true
		}

		activeLeases, err := q.ListActiveLeases(req.ctx)
		if err != nil {
			return err
		}
		var totalCharged int
		var deferredCandidates []store.Lease
		for _, l := range activeLeases {
			st := contractv1.LeaseState(l.State)
			if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
				continue
			}
			totalCharged++
			dd, isDeferred := next.phaseBDeferredDrains[l.ID]
			if isDeferred && dd.missing {
				if d.isLeaseUnverifiedInMem(l.ID) || dd.rescanGen != commitReq.rescanGen {
					incomplete = true
				} else {
					deferredCandidates = append(deferredCandidates, l)
				}
				continue
			}
			if !l.VerifiedEpoch.Valid || l.VerifiedEpoch.Int64 != next.epoch ||
				d.isLeaseUnverifiedInMem(l.ID) || !d.isLeaseVerifiedForRescan(l.ID, commitReq.rescanGen) {
				incomplete = true
				continue
			}
			if isDeferred && st == contractv1.LeaseStateDraining {
				deferredCandidates = append(deferredCandidates, l)
			}
		}

		remainingPreps, err := q.ListSlicePreparations(req.ctx)
		if err != nil {
			return err
		}
		if len(remainingPreps) > 0 {
			incomplete = true
		}

		if incomplete {
			return nil
		}

		// Re-check up to inspectionBatchSize deferred drains synchronously before inserting reclaim_done
		// so reclaim_done reports exact committed counts and every terminal event lands after reclaim_done (0018 #2, #4).
		slices.SortFunc(deferredCandidates, func(a, b store.Lease) int {
			return cmp.Compare(a.ID, b.ID)
		})
		if len(deferredCandidates) > inspectionBatchSize {
			moreDrains = true
			deferredCandidates = deferredCandidates[:inspectionBatchSize]
		}

		type readyDrain struct {
			l         store.Lease
			sliceName string
			missing   bool
			obs       terminalObs
		}
		var readyDrains []readyDrain
		for _, l := range deferredCandidates {
			dd := next.phaseBDeferredDrains[l.ID]
			if dd.missing {
				pc := checkSlicePopulationInWriter(d.opts.CgroupFS, dd.sliceName)
				if pc.popErr == nil && pc.pop == popAbsent {
					readyDrains = append(readyDrains, readyDrain{
						l:         l,
						sliceName: dd.sliceName,
						missing:   true,
					})
				} else {
					// Missing slice reappeared before reclaim_done: invalidate and re-inspect in Phase B.
					delete(next.phaseBDeferredDrains, l.ID)
					deferredUpdated = true
					d.markLeaseUnverifiedInMem(l.ID)
					incomplete = true
				}
				continue
			}
			obs := d.observeSliceForReleaseInWriter(dd.sliceName)
			if obs.pop == popEmpty {
				readyDrains = append(readyDrains, readyDrain{
					l:         l,
					sliceName: dd.sliceName,
					missing:   false,
					obs:       obs,
				})
			} else {
				delete(next.phaseBDeferredDrains, l.ID)
				deferredUpdated = true
				if obs.identityReplaced && l.CountersLost == 0 {
					next.leaseCountersLost[l.ID] = true
					if err := persistLeaseCountersLostTx(req.ctx, tx, l.ID); err != nil {
						return err
					}
					mutatedIncomplete = true
				}
			}
		}

		if incomplete {
			if mutatedIncomplete {
				committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
				return err
			}
			return nil
		}

		endedInCommit := len(readyDrains)
		slicesKept := max(0, totalCharged-endedInCommit)
		slicesStopped := len(next.phaseBStoppedUnits)
		slicesOrphaned := len(next.phaseBOrphanedUnits)

		next.recovering = false
		next.modePrereqsOK = prereqsOK
		next.dbusReachable = true
		next.classSlicesPresent = true
		next.lastReconcileBootMs = nowBootMs
		next.lastPeriodicReinspectBootMs = nowBootMs
		next.phaseBDeferredDrains = make(map[string]phaseBDeferredDrain)
		next.phaseBStoppedUnits = make(map[string]bool)
		next.phaseBOrphanedUnits = make(map[string]bool)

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
			LeasesEnded:     next.phaseALeasesEnded + endedInCommit,
		}); err != nil {
			return err
		}

		// Finalize verified drains AFTER inserting reclaim_done so every terminal event follows reclaim_done.
		for _, rd := range readyDrains {
			toState, er := drainingFinalState(rd.l.EndReason.String)
			if rd.missing {
				u := effectiveTerminalUsage(&next, rd.l.ID, sliceUsage{measured: false})
				if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, rd.l, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
					return err
				}
			} else {
				if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, rd.l, toState, er, nil, rd.obs, true, nowBootMs, nowWallMs); err != nil {
					return err
				}
				toStop = append(toStop, cleanupReq{sliceName: rd.sliceName})
			}
			endedLeases = append(endedLeases, leaseSlicePair{id: rd.l.ID, slice: rd.sliceName})
		}

		// Run one pass now that recovering is false (ADR-0001 §8).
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

	if incomplete {
		if mutatedIncomplete {
			d.ws = next
			d.snap.Store(committedSnap)
			d.setDBWritable(true)
			d.broadcast()
		} else if deferredUpdated {
			d.ws.phaseBDeferredDrains = next.phaseBDeferredDrains
		}
		return writerResp{status: http.StatusOK, body: phaseBCommitReply{incomplete: true}}
	}

	d.finishWatcherRescan(commitReq.rescanGen)
	d.ws = next
	d.snap.Store(committedSnap)
	for _, el := range endedLeases {
		d.pruneLeaseInMem(el.id, el.slice)
	}
	d.setDBWritable(true)
	d.setCgroupHealth(true, true)
	d.broadcast()
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: phaseBCommitReply{incomplete: false, moreDrains: moreDrains}}
}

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

		// Read current cgroupfs synchronously in the consuming writer transaction (D-097, 0018 #5, #6).
		pc := checkSlicePopulationInWriter(d.opts.CgroupFS, pf.sliceName)
		pop, popErr := pc.pop, pc.popErr
		cgBefore, beforeErr := pc.cgBefore, pc.beforeErr
		limitsOK := pc.popErr == nil && pc.pop == popEmpty && sliceCgroupLimitsMatch(d.opts.CgroupFS, pf.sliceName, pf.wantProps)
		trackFresh := d.canVerifySliceInMem(pf.sliceName, pf.trackGen, pf.rescanGen, false)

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

		canGrant := false
		hasOtherQueued := true
		var prepActiveLeases []store.Lease
		var prepWaitsByLease map[string]map[enum.WaitReason]int64
		var grantedRow store.Lease
		var initMemEv sliceMemEvents
		var grantedCGID cgroupIdentity
		if dbusAndWatchOK && popErr == nil && pop == popEmpty && beforeErr == nil && pc.afterErr == nil && cgBefore.valid && !pc.identityReplaced && sessAlive && leaseQueued {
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
				Tenant:         enum.Tenant(l.Tenant),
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
// generation) and synchronously re-reads cgroupfs before releasing or transferring the charge (D-097, 0016 #1).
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
		if c.Need.Class == enum.ClassInteractive && c.Need.Tenant == enum.Tenant(l.Tenant) {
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

// handleApplyLiveReconcileBatch consumes D-Bus hints for one bounded batch of charged leases,
// reads cgroupfs synchronously in the writer, and commits only when state changes (D-097).
func (d *Daemon) handleApplyLiveReconcileBatch(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	batch := req.liveBatch
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	prereqsOK := readModePrerequisites(d.opts.CgroupFS)
	prereqsChanged := prereqsOK != d.ws.modePrereqsOK

	snap := d.snap.Load()
	activeByID := make(map[string]store.Lease)
	hasQueued := false
	if snap != nil {
		for _, l := range snap.activeLeases {
			activeByID[l.ID] = l
			if contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued {
				hasQueued = true
			}
		}
	}

	type leaseAction struct {
		l                store.Lease
		sliceName        string
		trackGen         uint64
		rescanGen        uint64
		verifyDB         bool
		verifyInMemOnly  bool
		invalidateDB     bool
		countersLost     bool
		newCG            cgroupIdentity
		hasNewCG         bool
		persistCG        bool
		missingDrain     bool
		emptyDrainObs    *terminalObs
		throttleEv       sliceMemEvents
		throttleCurBytes int64
		emitThrottle     bool
		persistBase      bool
		baseEv           sliceMemEvents
	}

	var actions []leaseAction
	needWrite := prereqsChanged && hasQueued
	anyInvalidated := batch.priorInvalidated
	anyStale := batch.priorStale

	for _, hint := range batch.hints {
		l, ok := activeByID[hint.leaseID]
		if !ok {
			continue
		}
		st := contractv1.LeaseState(l.State)
		if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
			continue
		}
		act := leaseAction{
			l:         l,
			sliceName: hint.sliceName,
			trackGen:  hint.trackGen,
			rescanGen: hint.rescanGen,
		}

		invalidate := func() {
			anyInvalidated = true
			if l.VerifiedEpoch.Valid {
				d.markLeaseUnverifiedInMem(l.ID)
				act.invalidateDB = true
				needWrite = true
			} else {
				d.markLeaseUnverifiedOnlyInMem(l.ID)
			}
			actions = append(actions, act)
		}

		if hint.dbusErr || hint.watchErr {
			invalidate()
			continue
		}

		pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hint.sliceName)

		if st == contractv1.LeaseStateDraining && !hint.dbusActive {
			if pc.popErr == nil && pc.pop == popAbsent {
				act.missingDrain = true
				needWrite = true
				actions = append(actions, act)
			} else {
				invalidate()
			}
			continue
		}

		if !hint.dbusActive || !hint.dbusPropsOK || pc.popErr != nil || pc.pop == popUnknown || pc.pop == popAbsent ||
			pc.beforeErr != nil || pc.afterErr != nil || !pc.cgBefore.valid || !pc.cgAfter.valid || pc.identityReplaced {
			invalidate()
			continue
		}

		want := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
		limitsOK := sliceCgroupLimitsMatch(d.opts.CgroupFS, hint.sliceName, want)
		cgCheck, checkErr := statCgroupIdentity(d.opts.CgroupFS, hint.sliceName)
		if !limitsOK || checkErr != nil || !cgCheck.valid || pc.cgBefore.replacedBy(cgCheck) {
			invalidate()
			continue
		}

		if !d.canVerifySliceInMem(hint.sliceName, hint.trackGen, hint.rescanGen, batch.fullRescan) {
			anyStale = true
			continue
		}

		if l.VerifiedEpoch.Valid && l.VerifiedEpoch.Int64 == d.ws.epoch {
			act.verifyInMemOnly = true
		} else {
			act.verifyDB = true
			needWrite = true
		}
		act.newCG = cgCheck
		act.hasNewCG = true
		if (hint.recreated || (d.ws.leaseCgroupID[l.ID].valid && d.ws.leaseCgroupID[l.ID].replacedBy(cgCheck))) && l.CountersLost == 0 {
			act.countersLost = true
			needWrite = true
		}
		if cgroupIDDiffersFromLease(l, cgCheck) {
			act.persistCG = true
			needWrite = true
		}

		if mev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, hint.sliceName); merr == nil {
			if prev, hasBase := d.ws.leaseMemBaseline[l.ID]; hasBase {
				if !l.MemThrottleAlertedAtMs.Valid && (mev.high > prev.high || mev.max > prev.max) {
					act.emitThrottle = true
					act.throttleEv = mev
					act.throttleCurBytes = curBytes
					needWrite = true
				}
			} else if !l.MemHighBaseline.Valid {
				act.persistBase = true
				act.baseEv = mev
				needWrite = true
			}
		}

		if st == contractv1.LeaseStateDraining && pc.pop == popEmpty {
			obs := d.observeSliceForReleaseInWriter(hint.sliceName)
			if obs.pop == popEmpty {
				obsCopy := obs
				act.emptyDrainObs = &obsCopy
				needWrite = true
			} else if obs.identityReplaced && l.CountersLost == 0 {
				act.countersLost = true
				needWrite = true
			}
		}

		actions = append(actions, act)
	}

	if !needWrite {
		for _, act := range actions {
			if act.verifyInMemOnly {
				if !d.markSliceVerifiedInMem(act.l.ID, act.sliceName, act.trackGen, act.rescanGen, batch.fullRescan) {
					anyStale = true
				}
			}
			if act.hasNewCG {
				d.ws.leaseCgroupID[act.l.ID] = act.newCG
			}
		}
		d.ws.modePrereqsOK = prereqsOK
		if batch.dbusOK {
			d.ws.dbusReachable = true
			d.setCgroupHealth(true, d.ws.classSlicesPresent)
		}
		if batch.finalizeRescan && batch.fullRescan && !anyInvalidated && !anyStale {
			d.finishWatcherRescan(batch.rescanGen)
		}
		d.publishSnapshotNoTx()
		return writerResp{status: http.StatusOK, body: liveReconcileBatchReply{
			anyInvalidated: anyInvalidated,
			anyStale:       anyStale,
		}}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	mem := d.readMemInWriter()
	next := d.ws.clone()
	next.modePrereqsOK = prereqsOK
	if batch.dbusOK {
		next.dbusReachable = true
	}

	var toStop []cleanupReq
	type leaseSlicePair struct {
		id    string
		slice string
	}
	var endedLeases []leaseSlicePair
	var invalidatedCommitted []string
	var verifiedCommitted []leaseAction
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		needPass := prereqsChanged && hasQueued
		for _, act := range actions {
			if act.invalidateDB {
				if _, err := tx.ExecContext(req.ctx, `
					UPDATE leases SET verified_epoch = NULL
					WHERE id = ? AND state IN ('granted', 'draining')`, act.l.ID); err != nil {
					return err
				}
				invalidatedCommitted = append(invalidatedCommitted, act.l.ID)
				continue
			}
			if act.countersLost {
				next.leaseCountersLost[act.l.ID] = true
				if err := persistLeaseCountersLostTx(req.ctx, tx, act.l.ID); err != nil {
					return err
				}
			}
			if act.hasNewCG {
				next.leaseCgroupID[act.l.ID] = act.newCG
				if act.persistCG {
					if err := persistLeaseCgroupIDTx(req.ctx, tx, act.l.ID, act.newCG); err != nil {
						return err
					}
				}
			}
			if act.verifyDB {
				if _, err := tx.ExecContext(req.ctx, `
					UPDATE leases SET verified_epoch = ?
					WHERE id = ? AND state IN ('granted', 'draining')`, next.epoch, act.l.ID); err != nil {
					return err
				}
				verifiedCommitted = append(verifiedCommitted, act)
			} else if act.verifyInMemOnly {
				verifiedCommitted = append(verifiedCommitted, act)
			}
			if act.emitThrottle {
				if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, act.l.ID, act.throttleEv, act.throttleCurBytes, nowWallMs); err != nil {
					return err
				}
			} else if act.persistBase {
				next.leaseMemBaseline[act.l.ID] = act.baseEv
				if err := persistLeaseMemBaselineIfNullTx(req.ctx, tx, act.l.ID, act.baseEv); err != nil {
					return err
				}
			}
			if act.missingDrain {
				cur, cerr := q.GetLeaseByID(req.ctx, act.l.ID)
				if cerr != nil {
					if errors.Is(cerr, sql.ErrNoRows) {
						continue
					}
					return cerr
				}
				if contractv1.LeaseState(cur.State) == contractv1.LeaseStateDraining {
					toState, er := drainingFinalState(cur.EndReason.String)
					u := effectiveTerminalUsage(&next, cur.ID, sliceUsage{measured: false})
					if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, cur, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
						return err
					}
					endedLeases = append(endedLeases, leaseSlicePair{id: cur.ID, slice: act.sliceName})
					needPass = true
				}
			} else if act.emptyDrainObs != nil {
				cur, cerr := q.GetLeaseByID(req.ctx, act.l.ID)
				if cerr != nil {
					if errors.Is(cerr, sql.ErrNoRows) {
						continue
					}
					return cerr
				}
				if contractv1.LeaseState(cur.State) == contractv1.LeaseStateDraining {
					toState, er := drainingFinalState(cur.EndReason.String)
					if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, cur, toState, er, nil, *act.emptyDrainObs, true, nowBootMs, nowWallMs); err != nil {
						return err
					}
					toStop = append(toStop, cleanupReq{sliceName: act.sliceName})
					endedLeases = append(endedLeases, leaseSlicePair{id: cur.ID, slice: act.sliceName})
					needPass = true
				}
			}
		}
		if needPass {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply live reconcile"}}
	}

	for _, act := range verifiedCommitted {
		if !d.markSliceVerifiedInMem(act.l.ID, act.sliceName, act.trackGen, act.rescanGen, batch.fullRescan) {
			anyStale = true
		}
	}
	for _, lid := range invalidatedCommitted {
		d.clearInvalidationPending(lid)
	}
	if batch.finalizeRescan && batch.fullRescan && !anyInvalidated && !anyStale {
		d.finishWatcherRescan(batch.rescanGen)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	for _, el := range endedLeases {
		d.pruneLeaseInMem(el.id, el.slice)
	}
	d.setDBWritable(true)
	if batch.dbusOK {
		d.setCgroupHealth(true, d.ws.classSlicesPresent)
	}
	d.broadcast()
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: liveReconcileBatchReply{
		anyInvalidated: anyInvalidated,
		anyStale:       anyStale,
	}}
}

// handleDiscoverLiveOrphansStep pages live host cgroup directory discovery across bounded writer turns (0018 #4).
func (d *Daemon) handleDiscoverLiveOrphansStep(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	if req.liveDiscoverStep.reset {
		d.liveDirCursor.reset()
		d.liveDiscoveredDirs = make(map[string]bool)
	}
	if d.liveDiscoveredDirs == nil {
		d.liveDiscoveredDirs = make(map[string]bool)
	}
	page, done, err := d.liveDirCursor.step(d.opts.CgroupFS, inspectionBatchSize)
	if err == nil {
		for _, name := range page {
			d.liveDiscoveredDirs[name] = true
		}
	} else {
		done = true
	}
	if !done {
		return writerResp{status: http.StatusOK, body: liveDiscoverOrphansStepReply{done: false}}
	}

	hostDirs := d.liveDiscoveredDirs
	d.liveDiscoveredDirs = nil

	candidates := make(map[string]bool, len(req.liveDiscoverStep.listedLeaseSlices)+len(d.ws.unleasedSlices)+len(hostDirs))
	for _, name := range req.liveDiscoverStep.listedLeaseSlices {
		candidates[name] = true
	}
	for name := range d.ws.unleasedSlices {
		candidates[name] = true
	}
	for name := range hostDirs {
		candidates[name] = true
	}
	owned := make(map[string]bool)
	if snap := d.snap.Load(); snap != nil {
		for _, l := range snap.activeLeases {
			st := contractv1.LeaseState(l.State)
			if st == contractv1.LeaseStateGranted || st == contractv1.LeaseStateDraining {
				owned[leaseSliceName(enum.Class(l.Class), l.ID)] = true
			}
		}
	}
	if d.ws.preparing != nil {
		owned[d.ws.preparing.sliceName] = true
	}
	if d.ws.prepCleanup != nil {
		owned[d.ws.prepCleanup.sliceName] = true
	}
	var out []string
	for name := range candidates {
		if !owned[name] {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return writerResp{status: http.StatusOK, body: liveDiscoverOrphansStepReply{
		done:          true,
		unleasedNames: out,
	}}
}

func (d *Daemon) handleApplyLiveOrphans(req writerReq) writerResp {
	if len(req.liveOrphans.hints) == 0 {
		return writerResp{status: http.StatusOK}
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	// Pre-check whether any orphan hint actually changes durable state (avoid no-op commits).
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	mem := d.readMemInWriter()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	var changed bool
	var stoppedUnits []string

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		beforeUnleased := len(next.unleasedSlices)
		beforeCharges := len(next.orphanCharges)
		beforePop := make(map[string]bool, beforeUnleased)
		for k, v := range next.unleasedSlices {
			beforePop[k] = v.Populated
		}
		stopped, _, _, chargeChanged, aerr := d.applyOrphanHintsTx(req.ctx, tx, idSrc, &next, req.liveOrphans.hints, nowWallMs)
		if aerr != nil {
			return aerr
		}
		stoppedUnits = stopped
		if chargeChanged || len(next.unleasedSlices) != beforeUnleased || len(next.orphanCharges) != beforeCharges {
			changed = true
		} else {
			for k, v := range next.unleasedSlices {
				if prev, ok := beforePop[k]; !ok || prev != v.Populated {
					changed = true
					break
				}
			}
		}
		if chargeChanged {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply live orphans"}}
	}
	if changed {
		d.ws = next
		d.snap.Store(committedSnap)
		d.setDBWritable(true)
		d.broadcast()
		d.launchPrepIfPending()
	}
	for _, u := range stoppedUnits {
		d.disarmSliceWatches(u)
	}
	return writerResp{status: http.StatusOK}
}

// handleApplyPeriodicBatch inspects a bounded batch of charged leases synchronously against cgroupfs
// using the worker's D-Bus property hints, committing per-batch dispositions without holding the writer
// across all leases (D-097, TestLargeInspectionsCommitAcrossTurns).
func (d *Daemon) handleApplyPeriodicBatch(req writerReq) writerResp {
	if err := d.checkManagerIdentity(); err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "manager failure"}}
	}
	nowWall := d.opts.Clock.Wall()
	nowWallMs := nowWall.UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	prereqsOK := readModePrerequisites(d.opts.CgroupFS)
	prereqsChanged := prereqsOK != d.ws.modePrereqsOK

	snap := d.snap.Load()
	activeByID := make(map[string]store.Lease)
	hasQueued := false
	if snap != nil {
		for _, l := range snap.activeLeases {
			activeByID[l.ID] = l
			if contractv1.LeaseState(l.State) == contractv1.LeaseStateQueued {
				hasQueued = true
			}
		}
	}

	type periodicAction struct {
		l                store.Lease
		sliceName        string
		invalidateDB     bool
		missingDrain     bool
		emptyDrainObs    *terminalObs
		countersLost     bool
		newCG            cgroupIdentity
		hasNewCG         bool
		persistCG        bool
		emitThrottle     bool
		throttleEv       sliceMemEvents
		throttleCurBytes int64
		persistBase      bool
		baseEv           sliceMemEvents
	}

	var actions []periodicAction
	needWrite := prereqsChanged && hasQueued
	needReconcile := false

	for _, hint := range req.periodicBatch.hints {
		l, ok := activeByID[hint.leaseID]
		if !ok {
			continue
		}
		st := contractv1.LeaseState(l.State)
		if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
			continue
		}
		act := periodicAction{l: l, sliceName: hint.sliceName}

		invalidate := func() {
			needReconcile = true
			if l.VerifiedEpoch.Valid {
				d.markLeaseUnverifiedInMem(l.ID)
				act.invalidateDB = true
				needWrite = true
			} else {
				d.markLeaseUnverifiedOnlyInMem(l.ID)
			}
			actions = append(actions, act)
		}

		if hint.dbusErr {
			invalidate()
			continue
		}

		pc := checkSlicePopulationInWriter(d.opts.CgroupFS, hint.sliceName)

		if st == contractv1.LeaseStateDraining && !hint.dbusActive && pc.popErr == nil && pc.pop == popAbsent {
			act.missingDrain = true
			needWrite = true
			actions = append(actions, act)
			continue
		}

		if pc.popErr != nil || pc.pop == popUnknown || pc.pop == popAbsent || !hint.propsMatch ||
			pc.beforeErr != nil || pc.afterErr != nil || !pc.cgBefore.valid || !pc.cgAfter.valid || pc.identityReplaced {
			invalidate()
			continue
		}

		want := expectedSlicePropsForLease(l, d.cfg.MemMaxPct)
		limitsOK := sliceCgroupLimitsMatch(d.opts.CgroupFS, hint.sliceName, want)
		cgCheck, checkErr := statCgroupIdentity(d.opts.CgroupFS, hint.sliceName)
		if !limitsOK || checkErr != nil || !cgCheck.valid || pc.cgBefore.replacedBy(cgCheck) {
			invalidate()
			continue
		}

		act.newCG = cgCheck
		act.hasNewCG = true
		if prevID, had := d.ws.leaseCgroupID[l.ID]; had && prevID.replacedBy(cgCheck) {
			needReconcile = true
			if l.CountersLost == 0 {
				act.countersLost = true
				needWrite = true
			}
			if l.VerifiedEpoch.Valid {
				d.markLeaseUnverifiedInMem(l.ID)
				act.invalidateDB = true
				needWrite = true
			} else {
				d.markLeaseUnverifiedOnlyInMem(l.ID)
			}
		}
		if cgroupIDDiffersFromLease(l, cgCheck) {
			act.persistCG = true
			needWrite = true
		}

		if !l.MemThrottleAlertedAtMs.Valid {
			if mev, curBytes, merr := readSliceMemEvents(d.opts.CgroupFS, hint.sliceName); merr == nil {
				if prev, hasBase := d.ws.leaseMemBaseline[l.ID]; hasBase {
					if mev.high > prev.high || mev.max > prev.max {
						act.emitThrottle = true
						act.throttleEv = mev
						act.throttleCurBytes = curBytes
						needWrite = true
					}
				} else if !l.MemHighBaseline.Valid {
					act.persistBase = true
					act.baseEv = mev
					needWrite = true
				}
			}
		}

		if st == contractv1.LeaseStateDraining && pc.pop == popEmpty {
			obs := d.observeSliceForReleaseInWriter(hint.sliceName)
			if obs.pop == popEmpty {
				obsCopy := obs
				act.emptyDrainObs = &obsCopy
				needWrite = true
			} else if obs.identityReplaced && l.CountersLost == 0 {
				act.countersLost = true
				needReconcile = true
				needWrite = true
			}
		}

		actions = append(actions, act)
	}

	if !needWrite {
		changed := false
		if prereqsChanged {
			d.ws.modePrereqsOK = prereqsOK
			changed = true
		}
		for _, act := range actions {
			if act.hasNewCG {
				d.ws.leaseCgroupID[act.l.ID] = act.newCG
			}
		}
		if changed {
			d.publishSnapshotNoTx()
		}
		return writerResp{status: http.StatusOK, body: periodicBatchReply{needReconcile: needReconcile}}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	mem := d.readMemInWriter()
	next := d.ws.clone()
	next.modePrereqsOK = prereqsOK

	var toStop []cleanupReq
	type leaseSlicePair struct {
		id    string
		slice string
	}
	var endedLeases []leaseSlicePair
	var invalidatedCommitted []string
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		needPass := prereqsChanged && hasQueued

		for _, act := range actions {
			if act.countersLost {
				next.leaseCountersLost[act.l.ID] = true
				if err := persistLeaseCountersLostTx(req.ctx, tx, act.l.ID); err != nil {
					return err
				}
			}
			if act.hasNewCG {
				next.leaseCgroupID[act.l.ID] = act.newCG
				if act.persistCG {
					if err := persistLeaseCgroupIDTx(req.ctx, tx, act.l.ID, act.newCG); err != nil {
						return err
					}
				}
			}
			if act.invalidateDB {
				if _, err := tx.ExecContext(req.ctx, `
					UPDATE leases SET verified_epoch = NULL
					WHERE id = ? AND state IN ('granted', 'draining')`, act.l.ID); err != nil {
					return err
				}
				invalidatedCommitted = append(invalidatedCommitted, act.l.ID)
			}
			if act.emitThrottle {
				if err := d.applyThrottleAlertTx(req.ctx, tx, idSrc, &next, act.l.ID, act.throttleEv, act.throttleCurBytes, nowWallMs); err != nil {
					return err
				}
			} else if act.persistBase {
				next.leaseMemBaseline[act.l.ID] = act.baseEv
				if err := persistLeaseMemBaselineIfNullTx(req.ctx, tx, act.l.ID, act.baseEv); err != nil {
					return err
				}
			}
			if act.missingDrain {
				cur, cerr := q.GetLeaseByID(req.ctx, act.l.ID)
				if cerr != nil {
					if errors.Is(cerr, sql.ErrNoRows) {
						continue
					}
					return cerr
				}
				if contractv1.LeaseState(cur.State) == contractv1.LeaseStateDraining {
					toState, er := drainingFinalState(cur.EndReason.String)
					u := effectiveTerminalUsage(&next, cur.ID, sliceUsage{measured: false})
					if err := d.endGrantedLeaseWithUsageTx(req.ctx, tx, idSrc, &next, cur, toState, er, nil, u, nowBootMs, nowWallMs); err != nil {
						return err
					}
					endedLeases = append(endedLeases, leaseSlicePair{id: cur.ID, slice: act.sliceName})
					needPass = true
				}
			} else if act.emptyDrainObs != nil {
				cur, cerr := q.GetLeaseByID(req.ctx, act.l.ID)
				if cerr != nil {
					if errors.Is(cerr, sql.ErrNoRows) {
						continue
					}
					return cerr
				}
				if contractv1.LeaseState(cur.State) == contractv1.LeaseStateDraining {
					toState, er := drainingFinalState(cur.EndReason.String)
					if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, cur, toState, er, nil, *act.emptyDrainObs, true, nowBootMs, nowWallMs); err != nil {
						return err
					}
					toStop = append(toStop, cleanupReq{sliceName: act.sliceName})
					endedLeases = append(endedLeases, leaseSlicePair{id: cur.ID, slice: act.sliceName})
					needPass = true
				}
			}
		}

		if needPass {
			if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to apply periodic reinspect"}}
	}

	for _, lid := range invalidatedCommitted {
		d.clearInvalidationPending(lid)
	}
	d.ws = next
	d.snap.Store(committedSnap)
	for _, el := range endedLeases {
		d.pruneLeaseInMem(el.id, el.slice)
	}
	d.setDBWritable(true)
	d.broadcast()
	for _, cr := range toStop {
		d.enqueueStopSlice(cr)
	}
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK, body: periodicBatchReply{needReconcile: needReconcile}}
}

func (d *Daemon) handleSliceRemovedCmd(req writerReq) writerResp {
	ev := req.sliceRemovedEv
	delete(d.ws.phaseBDeferredDrains, ev.leaseID)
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
	delete(next.phaseBDeferredDrains, ev.leaseID)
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
	// Drop any Phase B deferred drains staged before this rescan generation.
	for lid, dd := range d.ws.phaseBDeferredDrains {
		if dd.rescanGen < req.watcherRescanGen {
			delete(d.ws.phaseBDeferredDrains, lid)
		}
	}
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
// in the writer (D-097).
func (d *Daemon) handleCgroupEventsHint(req writerReq) writerResp {
	if d.cfg.Mode == contractv1.ModeCgroup && d.ws.recovering {
		return writerResp{status: http.StatusOK}
	}
	ev := req.cgroupEventsEv

	var leaseRow store.Lease
	isDraining := false
	if snap := d.snap.Load(); snap != nil {
		for _, l := range snap.activeLeases {
			if l.ID == ev.leaseID && contractv1.LeaseState(l.State) == contractv1.LeaseStateDraining {
				leaseRow = l
				isDraining = true
				break
			}
		}
	}
	if !isDraining {
		return writerResp{status: http.StatusOK}
	}

	obs := d.observeSliceForReleaseInWriter(ev.sliceName)
	switch obs.pop {
	case popPopulated, popUnknown:
		// If directory replacement occurred while draining (0016 exotic #1), persist counters_lost=1
		// so the eventual drain completion returns a reset receipt even across a restart.
		replaced := obs.identityReplaced || (obs.cgID.valid && d.ws.leaseCgroupID[ev.leaseID].valid && d.ws.leaseCgroupID[ev.leaseID].replacedBy(obs.cgID))
		if replaced && leaseRow.CountersLost == 0 {
			nowBootMs := d.opts.Clock.Boot().Milliseconds()
			next := d.ws.clone()
			next.leaseCountersLost[ev.leaseID] = true
			var committedSnap *readSnapshot
			if err := d.storeWrite(req.ctx, func(tx store.Tx) error {
				if err := persistLeaseCountersLostTx(req.ctx, tx, ev.leaseID); err != nil {
					return err
				}
				var cerr error
				committedSnap, cerr = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
				return cerr
			}); err != nil {
				d.recordWriteErr(req.ctx, err)
				return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to persist counters_lost"}}
			}
			d.ws = next
			d.snap.Store(committedSnap)
			d.setDBWritable(true)
			d.broadcast()
			d.triggerReconcile()
		}
		return writerResp{status: http.StatusOK}
	case popAbsent:
		d.triggerReconcile()
		return writerResp{status: http.StatusOK}
	case popEmpty:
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
	var ended bool
	var committedSnap *readSnapshot

	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		cur, err := store.NewQueries(tx).GetLeaseByID(req.ctx, ev.leaseID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if contractv1.LeaseState(cur.State) != contractv1.LeaseStateDraining {
			return nil
		}
		toState, er := drainingFinalState(cur.EndReason.String)
		if err := d.endGrantedLeaseWithObservationTx(req.ctx, tx, idSrc, &next, cur, toState, er, nil, obs, true, nowBootMs, nowWallMs); err != nil {
			return err
		}
		ended = true
		if err := d.runPassTx(req.ctx, tx, idSrc, &next, mem, nowBootMs, nowWall); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit drain end"}}
	}

	if !ended {
		return writerResp{status: http.StatusOK}
	}

	d.ws = next
	d.snap.Store(committedSnap)
	d.pruneLeaseInMem(ev.leaseID, ev.sliceName)
	d.setDBWritable(true)
	d.broadcast()
	// Stop the slice ONLY AFTER the terminal commit (pinned rule 6).
	d.enqueueStopSlice(cleanupReq{sliceName: ev.sliceName})
	d.launchPrepIfPending()
	return writerResp{status: http.StatusOK}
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
// in the writer, bracketed with directory identity checks (D-097).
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
