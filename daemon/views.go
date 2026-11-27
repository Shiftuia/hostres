package daemon

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

const defaultCPUCapacity = 12

var allSwitchKeys = []contractv1.SwitchKey{
	contractv1.SwitchKeyCPUCapacityTokens,
	contractv1.SwitchKeyPauseInteractive,
	contractv1.SwitchKeyPauseProd,
	contractv1.SwitchKeyPauseWork,
	contractv1.SwitchKeyPauseBg,
}

func tsFromMs(ms int64) contractv1.Timestamp {
	return contractv1.FormatTimestamp(time.UnixMilli(ms).UTC())
}

func tsPtrFromNull(n sql.NullInt64) *contractv1.Timestamp {
	if !n.Valid {
		return nil
	}
	t := tsFromMs(n.Int64)
	return &t
}

func contractVer() contractv1.ContractVersion {
	return contractv1.ContractVersion{
		Major: contractMajor,
		Minor: contractMinor,
		Patch: contractPatch,
	}
}

func eventSeverity(kind contractv1.Kind) contractv1.Severity {
	switch kind {
	case contractv1.KindGPUUnleasedDetected, contractv1.KindEnforcementError:
		return contractv1.SeverityAlert
	case contractv1.KindLeaseZombie, contractv1.KindHoldOverdue, contractv1.KindLeaseWaitLong,
		contractv1.KindLeaseMemThrottled, contractv1.KindLeaseConfirmDenied, contractv1.KindOrphanSlice,
		contractv1.KindClockRebased, contractv1.KindWriterStall:
		return contractv1.SeverityWarning
	default:
		return contractv1.SeverityInfo
	}
}

func buildWaitMsByReason(m map[enum.WaitReason]int64) contractv1.WaitMsByReason {
	var out contractv1.WaitMsByReason
	for r, ms := range m {
		if ms <= 0 {
			continue
		}
		v := int(ms)
		switch r {
		case enum.WaitReasonDaemonRecovering:
			out.DaemonRecovering = &v
		case enum.WaitReasonEnforcementUnavailable:
			out.EnforcementUnavailable = &v
		case enum.WaitReasonClassPaused:
			out.ClassPaused = &v
		case enum.WaitReasonInteractiveTenantLimit:
			out.InteractiveTenantLimit = &v
		case enum.WaitReasonReservedForEarlier:
			out.ReservedForEarlier = &v
		case enum.WaitReasonGPUHeld:
			out.GPUHeld = &v
		case enum.WaitReasonGPULockDelay:
			out.GPULockDelay = &v
		case enum.WaitReasonCPUCapacity:
			out.CPUCapacity = &v
		case enum.WaitReasonMemCapacity:
			out.MemCapacity = &v
		case enum.WaitReasonMemLiveFloor:
			out.MemLiveFloor = &v
		case enum.WaitReasonGrantPreparing:
			out.GrantPreparing = &v
		}
	}
	return out
}

func sumWaitMap(m map[enum.WaitReason]int64) int64 {
	var total int64
	for _, ms := range m {
		total += ms
	}
	return total
}

func loadLeaseWaits(ctx context.Context, tx store.Tx, leaseID string) (map[enum.WaitReason]int64, error) {
	rows, err := store.NewQueries(tx).ListLeaseWaits(ctx, leaseID)
	if err != nil {
		return nil, err
	}
	out := make(map[enum.WaitReason]int64, len(rows))
	for _, row := range rows {
		out[enum.WaitReason(row.Reason)] = row.WaitMs
	}
	return out, nil
}

func loadAllActiveLeaseWaits(ctx context.Context, tx store.Tx) (map[string]map[enum.WaitReason]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT lw.lease_id, lw.reason, lw.wait_ms
		FROM lease_waits lw
		JOIN leases l ON l.id = lw.lease_id
		WHERE l.state IN ('queued', 'granted', 'draining')`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]map[enum.WaitReason]int64)
	for rows.Next() {
		var lid, reason string
		var ms int64
		if err := rows.Scan(&lid, &reason, &ms); err != nil {
			return nil, err
		}
		if out[lid] == nil {
			out[lid] = make(map[enum.WaitReason]int64)
		}
		out[lid][enum.WaitReason(reason)] = ms
	}
	return out, rows.Err()
}

func loadLastWaitStatus(ctx context.Context, tx store.Tx, leaseID string) (*contractv1.WaitStatus, error) {
	var payload string
	err := tx.QueryRowContext(ctx, `
		SELECT payload_json FROM events
		WHERE lease_id = ? AND kind = 'lease_wait_changed'
		ORDER BY seq DESC LIMIT 1`, leaseID).Scan(&payload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v, err := contractv1.Decode("wait-status.schema.json", []byte(payload))
	if err != nil {
		return nil, err
	}
	ws := v.(*contractv1.WaitStatus)
	return ws, nil
}

func policyReasonsFromWaitStatus(ws *contractv1.WaitStatus) []policy.Reason {
	if ws == nil || len(ws.Reasons) == 0 {
		return nil
	}
	out := make([]policy.Reason, len(ws.Reasons))
	for i, elem := range ws.Reasons {
		r := policy.Reason{
			Reason:    elem.Reason,
			BlockedBy: make([]string, len(elem.BlockedBy)),
		}
		for j, id := range elem.BlockedBy {
			r.BlockedBy[j] = string(id)
		}
		if elem.Resource != nil {
			if s, ok := elem.Resource.(string); ok {
				res := enum.Resource(s)
				r.Resource = &res
			}
		}
		if elem.ShortBy != nil {
			sb := int64(*elem.ShortBy)
			r.ShortBy = &sb
		}
		out[i] = r
	}
	return out
}

func buildReasonsWire(rs []policy.Reason, nowBootMs int64, nowWall time.Time) []contractv1.WaitStatusReasonsElem {
	out := make([]contractv1.WaitStatusReasonsElem, len(rs))
	for i, r := range rs {
		blocked := make([]contractv1.UUID, len(r.BlockedBy))
		for j, id := range r.BlockedBy {
			blocked[j] = contractv1.UUID(id)
		}
		var resAny any
		if r.Resource != nil {
			resAny = string(*r.Resource)
		}
		var shortPtr contractv1.WaitStatusReasonsElemShortBy
		if r.ShortBy != nil {
			v := int(*r.ShortBy)
			shortPtr = &v
		}
		var etaAny any
		if r.EtaMs != nil {
			delta := time.Duration(*r.EtaMs-nowBootMs) * time.Millisecond
			etaAny = contractv1.FormatTimestamp(nowWall.Add(delta))
		}
		out[i] = contractv1.WaitStatusReasonsElem{
			Reason:    r.Reason,
			Resource:  resAny,
			ShortBy:   shortPtr,
			BlockedBy: blocked,
			EtaAt:     etaAny,
		}
	}
	return out
}

func buildWaitStatus(
	q policy.Queued,
	reasons []policy.Reason,
	pos, classPos int,
	nowBootMs int64,
	nowWall time.Time,
	liveDelta bool,
) contractv1.WaitStatus {
	byReason := make(map[enum.WaitReason]int64, len(q.Folded)+1)
	for k, v := range q.Folded {
		if v > 0 {
			byReason[k] = v
		}
	}
	if liveDelta && nowBootMs > q.MarkMs {
		var prim enum.WaitReason
		if len(q.Published) > 0 {
			prim = q.Published[0].Reason
		} else if len(reasons) > 0 {
			prim = reasons[0].Reason
		}
		if prim != "" {
			byReason[prim] += nowBootMs - q.MarkMs
		}
	}
	var deadlineAny any
	if q.WaitTimeoutS != nil {
		limitMs := int64(*q.WaitTimeoutS) * 1000
		waitedMs := policy.Waited(q, nowBootMs)
		if !liveDelta {
			waitedMs = sumWaitMap(byReason)
		}
		left := time.Duration(limitMs-waitedMs) * time.Millisecond
		deadlineAny = contractv1.FormatTimestamp(nowWall.Add(left))
	}
	var eligible int64
	if liveDelta {
		eligible = policy.Eligible(q, nowBootMs)
	} else {
		eligible = max(0, sumWaitMap(byReason)-byReason[enum.WaitReasonClassPaused])
	}
	if pos < 1 {
		pos = 1
	}
	if classPos < 1 {
		classPos = 1
	}
	return contractv1.WaitStatus{
		Position:       pos,
		ClassPosition:  classPos,
		EligibleWaitMs: int(eligible),
		WaitDeadlineAt: deadlineAny,
		WaitMsByReason: buildWaitMsByReason(byReason),
		Reasons:        buildReasonsWire(reasons, nowBootMs, nowWall),
	}
}

func leaseRequestFromRow(l store.Lease) contractv1.LeaseRequest {
	req := contractv1.LeaseRequest{
		RequestID: contractv1.RequestID(l.RequestID),
		Class:     enum.Class(l.Class),
		CPUTokens: int(l.CpuTokens),
		MemMiB:    int(l.MemMib),
		GPU:       contractv1.GPU(l.Gpu),
	}
	if l.HolderLabel.Valid {
		lbl := contractv1.Label(l.HolderLabel.String)
		req.HolderLabel = &lbl
	}
	if l.MaxHoldS.Valid {
		v := int(l.MaxHoldS.Int64)
		req.MaxHoldS = &v
	}
	if l.WaitTimeoutS.Valid {
		v := int(l.WaitTimeoutS.Int64)
		req.WaitTimeoutS = &v
	}
	return req
}

func (d *Daemon) buildGrant(l store.Lease) *contractv1.Grant {
	threads := max(int(l.CpuTokens), 1)
	threadsStr := strconv.Itoa(threads)
	return &contractv1.Grant{
		Mode:       enum.Mode(l.Mode.String),
		Slice:      nil,
		CPUWeight:  nil,
		MemHighMiB: nil,
		MemMaxMiB:  nil,
		Threads:    threads,
		Env: contractv1.GrantEnv{
			HOSTRESLEASE:       contractv1.UUID(l.ID),
			HOSTRESCPU:         strconv.FormatInt(l.CpuTokens, 10),
			HOSTRESMEMMiB:      strconv.FormatInt(l.MemMib, 10),
			HOSTRESGPU:         contractv1.GPU(l.Gpu),
			HOSTRESENDPOINT:    d.clientEndpoint(),
			OMPNUMTHREADS:      threadsStr,
			OPENBLASNUMTHREADS: threadsStr,
			MKLNUMTHREADS:      threadsStr,
			NUMEXPRMAXTHREADS:  threadsStr,
		},
	}
}

func usageSummaryFromRow(u store.UsageReceipt) *contractv1.UsageSummary {
	out := &contractv1.UsageSummary{
		Measured: u.Measured != 0,
		WallMs:   int(u.HeldMs),
	}
	if u.CpuUsec.Valid {
		v := int(u.CpuUsec.Int64)
		out.CPUUsec = &v
	}
	if u.MemPeakBytes.Valid {
		v := int(u.MemPeakBytes.Int64)
		out.MemPeakBytes = &v
	}
	if u.CpuPressureSomeUsec.Valid {
		v := int(u.CpuPressureSomeUsec.Int64)
		out.CPUPressureSomeUsec = &v
	}
	if u.MemPressureSomeUsec.Valid {
		v := int(u.MemPressureSomeUsec.Int64)
		out.MemPressureSomeUsec = &v
	}
	if u.MemHighEvents.Valid {
		v := int(u.MemHighEvents.Int64)
		out.MemHighEvents = &v
	}
	if u.MemMaxEvents.Valid {
		v := int(u.MemMaxEvents.Int64)
		out.MemMaxEvents = &v
	}
	if u.MemOomKills.Valid {
		v := int(u.MemOomKills.Int64)
		out.MemOomKills = &v
	}
	return out
}

func (d *Daemon) buildSessionView(s store.Session, secret *string) contractv1.SessionView {
	v := contractv1.SessionView{
		SessionID: contractv1.UUID(s.ID),
		HostID:    contractv1.HostID(d.cfg.HostID),
		Tenant:    enum.Tenant(s.Tenant),
		Holder:    contractv1.Label(s.Holder),
		TTLS:      int(s.TtlS),
		BindPeer:  s.BindPeer != 0,
		State:     contractv1.SessionState(s.State),
		OpenedAt:  tsFromMs(s.OpenedAtMs),
		ExpiresAt: tsFromMs(s.ExpiresAtMs),
		EndedAt:   tsPtrFromNull(s.EndedAtMs),
	}
	if s.EndReason.Valid {
		er := contractv1.SessionEndReason(s.EndReason.String)
		v.EndReason = &er
	}
	if secret != nil && s.State == string(contractv1.SessionStateActive) {
		sec := contractv1.Secret(*secret)
		v.Secret = &sec
	}
	return v
}

func loadSwitchState(ctx context.Context, tx store.Tx) (int, map[enum.Class]bool, []contractv1.SwitchRecord, error) {
	rows, err := store.NewQueries(tx).ListCurrentSwitches(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	byKey := make(map[contractv1.SwitchKey]store.SwitchesCurrent, len(rows))
	for _, r := range rows {
		byKey[contractv1.SwitchKey(r.Key)] = r
	}
	cpuCap := defaultCPUCapacity
	paused := make(map[enum.Class]bool)
	records := make([]contractv1.SwitchRecord, 0, len(allSwitchKeys))
	for _, k := range allSwitchKeys {
		if r, ok := byKey[k]; ok {
			seq := contractv1.SwitchSeq(r.Seq)
			var note any
			if r.Note.Valid {
				note = r.Note.String
			}
			rec := contractv1.SwitchRecord{
				Source:     contractv1.SwitchRecordSourceRow,
				SwitchSeq:  &seq,
				Key:        k,
				Value:      int(r.Value),
				Actor:      r.Actor,
				ReasonCode: r.ReasonCode,
				Note:       note,
				At:         tsFromMs(r.AtMs),
			}
			records = append(records, rec)
			switch k {
			case contractv1.SwitchKeyCPUCapacityTokens:
				cpuCap = int(r.Value)
			case contractv1.SwitchKeyPauseInteractive:
				paused[enum.ClassInteractive] = r.Value != 0
			case contractv1.SwitchKeyPauseProd:
				paused[enum.ClassProd] = r.Value != 0
			case contractv1.SwitchKeyPauseWork:
				paused[enum.ClassWork] = r.Value != 0
			case contractv1.SwitchKeyPauseBg:
				paused[enum.ClassBg] = r.Value != 0
			}
		} else {
			defVal := 0
			if k == contractv1.SwitchKeyCPUCapacityTokens {
				defVal = defaultCPUCapacity
			}
			records = append(records, contractv1.SwitchRecord{
				Source: contractv1.SwitchRecordSourceDefault,
				Key:    k,
				Value:  defVal,
			})
		}
	}
	return cpuCap, paused, records, nil
}

// buildPolicySnapshot builds a policy.Snapshot from tx and the provided runtime maps.
func (d *Daemon) buildPolicySnapshot(
	ctx context.Context,
	tx store.Tx,
	mem memSnapshot,
	grantedBoot map[string]int64,
	published map[string][]policy.Reason,
	gpuLockDelayBoot int64,
) (policy.Snapshot, []store.Lease, map[string]map[enum.WaitReason]int64, []contractv1.SwitchRecord, error) {
	cpuCap, paused, switchRecs, err := loadSwitchState(ctx, tx)
	if err != nil {
		return policy.Snapshot{}, nil, nil, nil, err
	}
	activeLeases, err := store.NewQueries(tx).ListActiveLeases(ctx)
	if err != nil {
		return policy.Snapshot{}, nil, nil, nil, err
	}
	waitsByLease, err := loadAllActiveLeaseWaits(ctx, tx)
	if err != nil {
		return policy.Snapshot{}, nil, nil, nil, err
	}

	d.mu.RLock()
	hasGPU := d.hasGPU
	d.mu.RUnlock()

	snap := policy.Snapshot{
		Mode:                    d.cfg.Mode,
		CPUCapacity:             cpuCap,
		MemBudgetMiB:            mem.totalMiB - d.cfg.MemReserveMiB,
		MemAvailableMiB:         mem.availMiB,
		MemLiveFloorMiB:         d.cfg.MemLiveFloorMiB,
		HasGPU:                  hasGPU,
		InteractiveMaxPerTenant: d.cfg.InteractiveMaxPerTenant,
		Paused:                  paused,
		GPULockDelayUntilMs:     gpuLockDelayBoot,
	}

	for _, l := range activeLeases {
		need := policy.Need{
			Class:  enum.Class(l.Class),
			Tenant: enum.Tenant(l.Tenant),
			CPU:    int(l.CpuTokens),
			MemMiB: l.MemMib,
			GPU:    l.Gpu == string(contractv1.GPUExclusive),
		}
		var maxHold *int
		if l.MaxHoldS.Valid {
			v := int(l.MaxHoldS.Int64)
			maxHold = &v
		}
		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
			snap.Charged = append(snap.Charged, policy.Charged{
				ID:        l.ID,
				Seq:       l.Seq,
				Need:      need,
				GrantedMs: grantedBoot[l.ID],
				MaxHoldS:  maxHold,
			})
		case contractv1.LeaseStateQueued:
			var wt *int
			if l.WaitTimeoutS.Valid {
				v := int(l.WaitTimeoutS.Int64)
				wt = &v
			}
			folded := waitsByLease[l.ID]
			if folded == nil {
				folded = make(map[enum.WaitReason]int64)
			}
			snap.Queued = append(snap.Queued, policy.Queued{
				ID:           l.ID,
				Seq:          l.Seq,
				Need:         need,
				WaitTimeoutS: wt,
				Folded:       folded,
				MarkMs:       l.WaitMarkBootMs.Int64,
				Published:    published[l.ID],
				MaxHoldS:     maxHold,
			})
		default:
		}
	}
	return snap, activeLeases, waitsByLease, switchRecs, nil
}

func computeQueuePositions(queued []policy.Queued) (map[string]int, map[string]int) {
	ordered := slices.Clone(queued)
	slices.SortFunc(ordered, func(a, b policy.Queued) int {
		if c := cmp.Compare(policy.Rank(a.Need.Class), policy.Rank(b.Need.Class)); c != 0 {
			return c
		}
		return cmp.Compare(a.Seq, b.Seq)
	})
	pos := make(map[string]int, len(ordered))
	classPos := make(map[string]int, len(ordered))
	classCounts := make(map[enum.Class]int)
	for i, q := range ordered {
		pos[q.ID] = i + 1
		classCounts[q.Need.Class]++
		classPos[q.ID] = classCounts[q.Need.Class]
	}
	return pos, classPos
}

func (d *Daemon) buildLeaseViewTx(
	ctx context.Context,
	tx store.Tx,
	l store.Lease,
	sessionHolder string,
	mem memSnapshot,
	nowBootMs int64,
	nowWall time.Time,
	liveWait *contractv1.WaitStatus,
	timedOutWaitCache map[string]contractv1.WaitStatus,
	grantedBoot map[string]int64,
	published map[string][]policy.Reason,
	gpuLockDelayBoot int64,
) (contractv1.LeaseView, error) {
	if sessionHolder == "" {
		sessRow, err := store.NewQueries(tx).GetSession(ctx, l.SessionID)
		if err != nil {
			return contractv1.LeaseView{}, err
		}
		sessionHolder = sessRow.Holder
	}

	view := contractv1.LeaseView{
		LeaseID:       contractv1.UUID(l.ID),
		Seq:           contractv1.LeaseSeq(l.Seq),
		HostID:        contractv1.HostID(d.cfg.HostID),
		SessionID:     contractv1.UUID(l.SessionID),
		Tenant:        enum.Tenant(l.Tenant),
		SessionHolder: contractv1.Label(sessionHolder),
		Class:         enum.Class(l.Class),
		State:         contractv1.LeaseState(l.State),
		Rev:           int(l.Rev),
		Request:       leaseRequestFromRow(l),
		EnqueuedAt:    tsFromMs(l.EnqueuedAtMs),
		GrantedAt:     tsPtrFromNull(l.GrantedAtMs),
		ConfirmedAt:   tsPtrFromNull(l.ConfirmedAtMs),
		EndedAt:       tsPtrFromNull(l.EndedAtMs),
	}
	if l.EndReason.Valid {
		er := enum.EndReason(l.EndReason.String)
		view.EndReason = &er
	}
	if l.Outcome.Valid {
		oc := contractv1.Outcome(l.Outcome.String)
		view.Outcome = &oc
	}

	switch view.State {
	case contractv1.LeaseStateQueued:
		if liveWait != nil {
			w := *liveWait
			view.Wait = &w
		} else {
			snap, _, _, _, err := d.buildPolicySnapshot(ctx, tx, mem, grantedBoot, published, gpuLockDelayBoot)
			if err != nil {
				return contractv1.LeaseView{}, err
			}
			pos, classPos := computeQueuePositions(snap.Queued)
			dec, _ := safePass(snap, nowBootMs)
			var q policy.Queued
			for _, cand := range snap.Queued {
				if cand.ID == l.ID {
					q = cand
					break
				}
			}
			var reasons []policy.Reason
			for _, w := range dec.Waits {
				if w.LeaseID == l.ID {
					reasons = w.Reasons
					break
				}
			}
			if len(reasons) == 0 {
				reasons = q.Published
			}
			ws := buildWaitStatus(q, reasons, pos[l.ID], classPos[l.ID], nowBootMs, nowWall, true)
			view.Wait = &ws
		}
		return view, nil
	case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
		view.Grant = d.buildGrant(l)
	case contractv1.LeaseStateReleased, contractv1.LeaseStateExpired, contractv1.LeaseStateRevoked:
		if l.GrantedAtMs.Valid {
			u, err := store.NewQueries(tx).GetUsageReceipt(ctx, l.ID)
			if err != nil {
				return contractv1.LeaseView{}, err
			}
			view.Usage = usageSummaryFromRow(u)
		}
	case contractv1.LeaseStateTimedOut:
		if cached, ok := timedOutWaitCache[l.ID]; ok {
			w := cached
			view.Wait = &w
		} else {
			ws, err := loadLastWaitStatus(ctx, tx, l.ID)
			if err != nil {
				return contractv1.LeaseView{}, err
			}
			if ws != nil {
				view.Wait = ws
			}
		}
	case contractv1.LeaseStateCancelled, contractv1.LeaseStateRejected:
	}

	waits, err := loadLeaseWaits(ctx, tx, l.ID)
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	total := int(sumWaitMap(waits))
	wm := buildWaitMsByReason(waits)
	view.WaitedMs = &total
	view.WaitMsByReason = &wm
	return view, nil
}

func (d *Daemon) snapshotRuntimeForRead() (
	epoch int64,
	instanceID, bootID string,
	startedAtMs int64,
	hasGPU bool,
	renderMinor *int,
	gpuLockBoot, gpuLockWall int64,
	grantedBoot map[string]int64,
	published map[string][]policy.Reason,
	timedOutWait map[string]contractv1.WaitStatus,
) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	epoch = d.epoch
	instanceID = d.instanceID
	bootID = d.bootID
	startedAtMs = d.startedAtMs
	hasGPU = d.hasGPU
	if d.renderMinor != nil {
		v := *d.renderMinor
		renderMinor = &v
	}
	gpuLockBoot = d.gpuLockDelayUntilBoot
	gpuLockWall = d.gpuLockDelayUntilWall
	grantedBoot = make(map[string]int64, len(d.leaseGrantedBoot))
	for k, v := range d.leaseGrantedBoot {
		grantedBoot[k] = v
	}
	published = make(map[string][]policy.Reason, len(d.leasePublished))
	for k, v := range d.leasePublished {
		published[k] = slices.Clone(v)
	}
	timedOutWait = make(map[string]contractv1.WaitStatus, len(d.leaseTimedOutWait))
	for k, v := range d.leaseTimedOutWait {
		timedOutWait[k] = v
	}
	return
}

func (d *Daemon) buildStatus(ctx context.Context, mem memSnapshot) (contractv1.Status, error) {
	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	_, instanceID, bootID, _, hasGPU, renderMinor, gpuLockBoot, gpuLockWall, grantedBoot, published, timedOutWait := d.snapshotRuntimeForRead()

	var status contractv1.Status
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		snap, activeLeases, _, switchRecs, err := d.buildPolicySnapshot(ctx, tx, mem, grantedBoot, published, gpuLockBoot)
		if err != nil {
			return err
		}

		var chargedCPU int
		var chargedMem int64
		var gpuHolder any
		var chargedRows, queuedRows []store.Lease
		for _, l := range activeLeases {
			switch contractv1.LeaseState(l.State) {
			case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
				chargedCPU += int(l.CpuTokens)
				chargedMem += l.MemMib
				if l.Gpu == string(contractv1.GPUExclusive) {
					gpuHolder = l.ID
				}
				chargedRows = append(chargedRows, l)
			case contractv1.LeaseStateQueued:
				queuedRows = append(queuedRows, l)
			default:
			}
		}

		slices.SortFunc(chargedRows, func(a, b store.Lease) int {
			return cmp.Compare(a.Seq, b.Seq)
		})
		slices.SortFunc(queuedRows, func(a, b store.Lease) int {
			if c := cmp.Compare(policy.Rank(enum.Class(a.Class)), policy.Rank(enum.Class(b.Class))); c != 0 {
				return c
			}
			return cmp.Compare(a.Seq, b.Seq)
		})

		pos, classPos := computeQueuePositions(snap.Queued)
		dec, _ := safePass(snap, nowBootMs)
		liveReasons := make(map[string][]policy.Reason, len(dec.Waits))
		for _, w := range dec.Waits {
			liveReasons[w.LeaseID] = w.Reasons
		}
		queuedByID := make(map[string]policy.Queued, len(snap.Queued))
		for _, q := range snap.Queued {
			queuedByID[q.ID] = q
		}

		leaseViews := make([]contractv1.LeaseView, 0, len(chargedRows)+len(queuedRows))
		for _, l := range chargedRows {
			v, err := d.buildLeaseViewTx(ctx, tx, l, "", mem, nowBootMs, nowWall, nil, timedOutWait, grantedBoot, published, gpuLockBoot)
			if err != nil {
				return err
			}
			leaseViews = append(leaseViews, v)
		}
		for _, l := range queuedRows {
			q := queuedByID[l.ID]
			rs := liveReasons[l.ID]
			if len(rs) == 0 {
				rs = q.Published
			}
			ws := buildWaitStatus(q, rs, pos[l.ID], classPos[l.ID], nowBootMs, nowWall, true)
			v, err := d.buildLeaseViewTx(ctx, tx, l, "", mem, nowBootMs, nowWall, &ws, timedOutWait, grantedBoot, published, gpuLockBoot)
			if err != nil {
				return err
			}
			leaseViews = append(leaseViews, v)
		}

		var lockDelayUntil any
		if d.cfg.Mode == contractv1.ModeSlots && gpuLockBoot > 0 && nowBootMs < gpuLockBoot {
			lockDelayUntil = tsFromMs(gpuLockWall)
		}

		budget := mem.totalMiB - d.cfg.MemReserveMiB
		status = contractv1.Status{
			HostID:          contractv1.HostID(d.cfg.HostID),
			Mode:            d.cfg.Mode,
			InstanceID:      contractv1.UUID(instanceID),
			BootID:          contractv1.BootID(bootID),
			ContractVersion: contractVer(),
			Now:             contractv1.FormatTimestamp(nowWall),
			Recovering:      false,
			Capacity: contractv1.StatusCapacity{
				CPU: contractv1.StatusCapacityCPU{
					CapacityTokens: snap.CPUCapacity,
					ChargedTokens:  chargedCPU,
					FreeTokens:     snap.CPUCapacity - chargedCPU,
				},
				Mem: contractv1.StatusCapacityMem{
					TotalMiB:     int(mem.totalMiB),
					ReserveMiB:   int(d.cfg.MemReserveMiB),
					BudgetMiB:    int(budget),
					ChargedMiB:   int(chargedMem),
					FreeMiB:      int(budget - chargedMem),
					AvailableMiB: int(mem.availMiB),
				},
				GPU: contractv1.StatusCapacityGPU{
					Present:        hasGPU,
					RenderMinor:    renderMinor,
					HolderLeaseID:  gpuHolder,
					LockDelayUntil: lockDelayUntil,
					Scan: contractv1.StatusCapacityGPUScan{
						ScanScope: contractv1.StatusCapacityGPUScanScanScopeUnavailable,
						ScannedAt: nil,
						Unleased:  []contractv1.UnleasedGPUHolder{},
					},
				},
			},
			Switches:       switchRecs,
			Leases:         leaseViews,
			UnleasedSlices: []contractv1.UnleasedSlice{},
			PSI:            nil,
		}
		return nil
	})
	return status, err
}

func (d *Daemon) buildMetrics(ctx context.Context, mem memSnapshot) (contractv1.Metrics, error) {
	nowWall := d.opts.Clock.Wall()
	epoch, instanceID, _, startedAtMs, _, _, _, _, _, _, _ := d.snapshotRuntimeForRead()

	var m contractv1.Metrics
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		cpuCap, _, _, err := loadSwitchState(ctx, tx)
		if err != nil {
			return err
		}
		activeLeases, err := store.NewQueries(tx).ListActiveLeases(ctx)
		if err != nil {
			return err
		}

		var classes contractv1.MetricsClasses
		var chargedCPU int
		var chargedMem int64
		var gpuHeld bool
		for _, l := range activeLeases {
			cm := classMetricsPtr(&classes, enum.Class(l.Class))
			switch contractv1.LeaseState(l.State) {
			case contractv1.LeaseStateQueued:
				if cm != nil {
					cm.Queued++
				}
			case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
				if cm != nil {
					cm.Charged++
				}
				chargedCPU += int(l.CpuTokens)
				chargedMem += l.MemMib
				if l.Gpu == string(contractv1.GPUExclusive) {
					gpuHeld = true
				}
			default:
			}
		}

		// Counts since start (current epoch) for granted & timed_out per class.
		evRows, err := tx.QueryContext(ctx, `
			SELECT kind, payload_json FROM events
			WHERE epoch = ? AND kind IN ('lease_granted', 'lease_timed_out')`, epoch)
		if err != nil {
			return err
		}
		for evRows.Next() {
			var kind, payload string
			if err := evRows.Scan(&kind, &payload); err != nil {
				_ = evRows.Close()
				return err
			}
			var p struct {
				Class enum.Class `json:"class"`
			}
			if err := json.Unmarshal([]byte(payload), &p); err == nil {
				if cm := classMetricsPtr(&classes, p.Class); cm != nil {
					if kind == string(contractv1.KindLeaseGranted) {
						cm.Granted++
					} else {
						cm.TimedOut++
					}
				}
			}
		}
		if err := evRows.Close(); err != nil {
			return err
		}

		// Warning/alert counts since start.
		alertRows, err := tx.QueryContext(ctx, `
			SELECT kind, count(*) FROM events
			WHERE epoch = ? AND severity <> 'info'
			GROUP BY kind`, epoch)
		if err != nil {
			return err
		}
		var alerts contractv1.MetricsAlerts
		for alertRows.Next() {
			var kind string
			var cnt int
			if err := alertRows.Scan(&kind, &cnt); err != nil {
				_ = alertRows.Close()
				return err
			}
			c := cnt
			switch contractv1.Kind(kind) {
			case contractv1.KindLeaseZombie:
				alerts.LeaseZombie = &c
			case contractv1.KindHoldOverdue:
				alerts.HoldOverdue = &c
			case contractv1.KindLeaseWaitLong:
				alerts.LeaseWaitLong = &c
			case contractv1.KindLeaseMemThrottled:
				alerts.LeaseMemThrottled = &c
			case contractv1.KindLeaseConfirmDenied:
				alerts.LeaseConfirmDenied = &c
			case contractv1.KindGPUUnleasedDetected:
				alerts.GPUUnleasedDetected = &c
			case contractv1.KindOrphanSlice:
				alerts.OrphanSlice = &c
			case contractv1.KindEnforcementError:
				alerts.EnforcementError = &c
			case contractv1.KindClockRebased:
				alerts.ClockRebased = &c
			case contractv1.KindWriterStall:
				alerts.WriterStall = &c
			default:
			}
		}
		if err := alertRows.Close(); err != nil {
			return err
		}

		var maxSeq sql.NullInt64
		if err := tx.QueryRowContext(ctx, "SELECT max(seq) FROM events").Scan(&maxSeq); err != nil {
			return err
		}
		var lastSeq *int64
		if maxSeq.Valid {
			v := maxSeq.Int64
			lastSeq = &v
		}

		m = contractv1.Metrics{
			HostID:       contractv1.HostID(d.cfg.HostID),
			Mode:         d.cfg.Mode,
			InstanceID:   contractv1.UUID(instanceID),
			Now:          contractv1.FormatTimestamp(nowWall),
			StartedAt:    tsFromMs(startedAtMs),
			LastEventSeq: lastSeq,
			Classes:      classes,
			Capacity: contractv1.MetricsCapacity{
				CPUCapacityTokens: cpuCap,
				CPUChargedTokens:  chargedCPU,
				MemBudgetMiB:      int(mem.totalMiB - d.cfg.MemReserveMiB),
				MemChargedMiB:     int(chargedMem),
				GPUHeld:           gpuHeld,
			},
			Alerts: alerts,
		}
		return nil
	})
	return m, err
}

func classMetricsPtr(c *contractv1.MetricsClasses, cls enum.Class) *contractv1.ClassMetrics {
	switch cls {
	case enum.ClassInteractive:
		return &c.Interactive
	case enum.ClassProd:
		return &c.Prod
	case enum.ClassWork:
		return &c.Work
	case enum.ClassBg:
		return &c.Bg
	default:
		return nil
	}
}

func (d *Daemon) buildHealth() contractv1.Health {
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	d.mu.RLock()
	instanceID := d.instanceID
	startedAtMs := d.startedAtMs
	dbOK := d.dbWritable && d.panicReason == ""
	clockOK := !d.hasRebased || (nowBootMs-d.lastRebaseBootMs) >= 10*60*1000
	d.mu.RUnlock()

	dbRes := contractv1.HealthChecksElemResultOk
	if !dbOK {
		dbRes = contractv1.HealthChecksElemResultFailed
	}
	clockRes := contractv1.HealthChecksElemResultOk
	if !clockOK {
		clockRes = contractv1.HealthChecksElemResultFailed
	}

	status := contractv1.HealthStatusOk
	if !dbOK {
		status = contractv1.HealthStatusFailing
	} else if !clockOK {
		status = contractv1.HealthStatusDegraded
	}

	return contractv1.Health{
		Status:          status,
		ContractVersion: contractVer(),
		HostID:          contractv1.HostID(d.cfg.HostID),
		Mode:            d.cfg.Mode,
		InstanceID:      contractv1.UUID(instanceID),
		Recovering:      false,
		StartedAt:       tsFromMs(startedAtMs),
		Checks: []contractv1.HealthChecksElem{
			{Check: contractv1.HealthChecksElemCheckDbWritable, Result: dbRes},
			{Check: contractv1.HealthChecksElemCheckDbusReachable, Result: contractv1.HealthChecksElemResultNotApplicable},
			{Check: contractv1.HealthChecksElemCheckModePrerequisites, Result: contractv1.HealthChecksElemResultNotApplicable},
			{Check: contractv1.HealthChecksElemCheckClassSlicesPresent, Result: contractv1.HealthChecksElemResultNotApplicable},
			{Check: contractv1.HealthChecksElemCheckGPUScan, Result: contractv1.HealthChecksElemResultNotApplicable},
			{Check: contractv1.HealthChecksElemCheckRecoveryDone, Result: contractv1.HealthChecksElemResultOk},
			{Check: contractv1.HealthChecksElemCheckClockMonotonic, Result: clockRes},
		},
	}
}

func findSessionBySecret(ctx context.Context, tx store.Tx, secretHash []byte) (store.Session, bool, error) {
	var s store.Session
	err := tx.QueryRowContext(ctx, `
		SELECT id, secret_sha256, tenant, holder, ttl_s, bind_peer, peer_pid, peer_start_ticks,
		       state, end_reason, opened_epoch, opened_at_ms, last_heartbeat_at_ms, expires_at_ms, ended_at_ms
		FROM sessions
		WHERE secret_sha256 = ?`, secretHash).Scan(
		&s.ID, &s.SecretSha256, &s.Tenant, &s.Holder, &s.TtlS, &s.BindPeer,
		&s.PeerPid, &s.PeerStartTicks, &s.State, &s.EndReason,
		&s.OpenedEpoch, &s.OpenedAtMs, &s.LastHeartbeatAtMs, &s.ExpiresAtMs, &s.EndedAtMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return store.Session{}, false, nil
	}
	if err != nil {
		return store.Session{}, false, err
	}
	return s, true, nil
}
