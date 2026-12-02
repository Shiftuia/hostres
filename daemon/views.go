//go:build linux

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

// errProjectionUnavailable indicates a read view cannot be computed validly (e.g. after a recovered policy panic).
var errProjectionUnavailable = errors.New("projection unavailable")

var allSwitchKeys = []contractv1.SwitchKey{
	contractv1.SwitchKeyCPUCapacityTokens,
	contractv1.SwitchKeyPauseInteractive,
	contractv1.SwitchKeyPauseProd,
	contractv1.SwitchKeyPauseWork,
	contractv1.SwitchKeyPauseBg,
}

type policyCgroupInput struct {
	recovering        bool
	enforcementDown   bool
	preparing         *activePrep
	prepCleanup       *prepCleanupHold
	orphanCharges     map[string]orphanCharge
	retryAt           map[string]int64
	prepFailedLeaseID string
}

// readSnapshot is an immutable snapshot published atomically by the writer after each commit.
// Readers load one pointer and never mutate any field or map inside it.
type readSnapshot struct {
	epoch                 int64
	instanceID            string
	bootID                string
	startedAtMs           int64
	hasGPU                bool
	renderMinor           *int
	gpuLockDelayUntilBoot int64

	recovering              bool
	preparing               *activePrep
	prepCleanup             *prepCleanupHold
	orphanCharges           map[string]orphanCharge
	retryAt                 map[string]int64
	modePrereqsOK           bool
	classSlicesPresent      bool
	dbusReachable           bool
	gpuScanOK               bool
	gpuScan                 contractv1.StatusCapacityGPUScan
	unleasedSlices          []contractv1.UnleasedSlice
	sessionDeadlines        map[string]int64
	hasPendingInvalidations bool
	nextGPUScanBootMs       int64
	strayOrigins            map[string]int64

	cpuCapacity    int
	paused         map[enum.Class]bool
	switches       []contractv1.SwitchRecord
	activeLeases   []store.Lease
	sessionHolders map[string]string
	activeWaits    map[string]map[enum.WaitReason]int64
	grantedBoot    map[string]int64
	published      map[string][]policy.Reason

	metricsSinceStart contractv1.MetricsClasses
	metricsAlerts     contractv1.MetricsAlerts
	lastEventSeq      *int64

	nextDueBootMs int64
}

func (s *readSnapshot) cgroupInput() policyCgroupInput {
	if s == nil {
		return policyCgroupInput{}
	}
	return policyCgroupInput{
		recovering:      s.recovering,
		enforcementDown: !s.modePrereqsOK,
		preparing:       s.preparing,
		prepCleanup:     s.prepCleanup,
		orphanCharges:   s.orphanCharges,
		retryAt:         s.retryAt,
	}
}

func (s *readSnapshot) hasDueWork(nowBootMs int64) bool {
	if s == nil {
		return false
	}
	if s.hasPendingInvalidations {
		return true
	}
	return s.nextDueBootMs > 0 && nowBootMs >= s.nextDueBootMs
}

// hasDueGPUScan is set only in cgroup mode with a GPU, where scans are scheduled.
func (s *readSnapshot) hasDueGPUScan(nowBootMs int64) bool {
	return s.hasGPU && s.nextGPUScanBootMs > 0 && nowBootMs >= s.nextGPUScanBootMs
}

type persistedReason struct {
	Reason    enum.WaitReason `json:"reason"`
	Resource  *enum.Resource  `json:"resource,omitempty"`
	ShortBy   *int64          `json:"short_by,omitempty"`
	BlockedBy []string        `json:"blocked_by"`
	EtaMs     *int64          `json:"eta_ms,omitempty"`
}

func marshalPolicyReasons(rs []policy.Reason) (sql.NullString, error) {
	if len(rs) == 0 {
		return sql.NullString{}, nil
	}
	out := make([]persistedReason, len(rs))
	for i, r := range rs {
		blocked := r.BlockedBy
		if blocked == nil {
			blocked = []string{}
		}
		out[i] = persistedReason{
			Reason:    r.Reason,
			Resource:  r.Resource,
			ShortBy:   r.ShortBy,
			BlockedBy: blocked,
			EtaMs:     r.EtaMs,
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(b), Valid: true}, nil
}

func unmarshalPolicyReasons(raw sql.NullString) ([]policy.Reason, error) {
	if !raw.Valid || raw.String == "" {
		return nil, nil
	}
	var in []persistedReason
	if err := json.Unmarshal([]byte(raw.String), &in); err != nil {
		return nil, err
	}
	out := make([]policy.Reason, len(in))
	for i, r := range in {
		blocked := r.BlockedBy
		if blocked == nil {
			blocked = []string{}
		}
		out[i] = policy.Reason{
			Reason:    r.Reason,
			Resource:  r.Resource,
			ShortBy:   r.ShortBy,
			BlockedBy: blocked,
			EtaMs:     r.EtaMs,
		}
	}
	return out, nil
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
		contractv1.KindWriterStall, contractv1.KindStraysKilled:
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

func loadActiveSessionHolders(ctx context.Context, tx store.Tx) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT s.id, s.holder
		FROM sessions s
		JOIN leases l ON l.session_id = s.id
		WHERE l.state IN ('queued', 'granted', 'draining')`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]string)
	for rows.Next() {
		var id, holder string
		if err := rows.Scan(&id, &holder); err != nil {
			return nil, err
		}
		out[id] = holder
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

func loadFinalWaitStatus(ctx context.Context, tx store.Tx, l store.Lease) (*contractv1.WaitStatus, error) {
	if l.FinalWaitJson.Valid && l.FinalWaitJson.String != "" {
		v, err := contractv1.Decode("wait-status.schema.json", []byte(l.FinalWaitJson.String))
		if err != nil {
			return nil, err
		}
		return v.(*contractv1.WaitStatus), nil
	}
	return loadLastWaitStatus(ctx, tx, l.ID)
}

func loadPublishedReasonsForLease(ctx context.Context, tx store.Tx, l store.Lease) ([]policy.Reason, error) {
	if l.PublishedReasonsJson.Valid && l.PublishedReasonsJson.String != "" {
		return unmarshalPolicyReasons(l.PublishedReasonsJson)
	}
	lastWS, err := loadLastWaitStatus(ctx, tx, l.ID)
	if err != nil {
		return nil, err
	}
	return policyReasonsFromWaitStatus(lastWS), nil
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
) (contractv1.WaitStatus, error) {
	if len(reasons) == 0 {
		return contractv1.WaitStatus{}, errProjectionUnavailable
	}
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
		} else {
			prim = reasons[0].Reason
		}
		if prim != "" {
			byReason[prim] += nowBootMs - q.MarkMs
		}
	}
	var deadlineAny any
	if q.WaitTimeoutS != nil {
		limitMs := int64(*q.WaitTimeoutS) * 1000
		waitedMs := sumWaitMap(byReason)
		left := time.Duration(limitMs-waitedMs) * time.Millisecond
		deadlineAny = contractv1.FormatTimestamp(nowWall.Add(left))
	}
	eligible := max(int64(0), sumWaitMap(byReason)-byReason[enum.WaitReasonClassPaused])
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
	}, nil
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
	g := &contractv1.Grant{
		Mode:    enum.Mode(l.Mode.String),
		Threads: threads,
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
	if enum.Mode(l.Mode.String) == enum.ModeCgroup {
		slice := contractv1.UnitName(leaseSliceName(enum.Class(l.Class), l.ID))
		g.Slice = string(slice)
		g.Env.HOSTRESSLICE = &slice
		if l.CpuWeight.Valid {
			cw := int(l.CpuWeight.Int64)
			g.CPUWeight = &cw
		}
		if l.MemHighMib.Valid {
			mh := int(l.MemHighMib.Int64)
			g.MemHighMiB = &mh
		}
		if l.MemMaxMib.Valid {
			mm := int(l.MemMaxMib.Int64)
			g.MemMaxMiB = &mm
		}
	}
	return g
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
		Tenant:    contractv1.Tenant(s.Tenant),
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

func (d *Daemon) buildPolicySnapshotFromData(
	cpuCap int,
	paused map[enum.Class]bool,
	activeLeases []store.Lease,
	waitsByLease map[string]map[enum.WaitReason]int64,
	mem memSnapshot,
	hasGPU bool,
	grantedBoot map[string]int64,
	published map[string][]policy.Reason,
	gpuLockDelayBoot int64,
	nowBootMs int64,
	cg policyCgroupInput,
) policy.Snapshot {
	var prepPolicy *policy.Preparation
	if d.cfg.Mode == contractv1.ModeCgroup && cg.preparing != nil {
		prepPolicy = &policy.Preparation{
			LeaseID:   cg.preparing.leaseID,
			StartedMs: cg.preparing.startedBootMs,
		}
	}
	// account for kernel MemAvailable lag by deducting memory granted within the recent lag window.
	var recentGrantedMem int64
	for _, l := range activeLeases {
		st := contractv1.LeaseState(l.State)
		if (st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining) || l.MemMib <= 0 {
			continue
		}
		var gb int64
		hasGB := false
		if grantedBoot != nil {
			gb, hasGB = grantedBoot[l.ID]
		}
		if !hasGB && l.GrantedBootMs.Valid {
			gb = l.GrantedBootMs.Int64
			hasGB = true
		}
		if hasGB && nowBootMs >= gb && nowBootMs-gb < memGrantLagWindowMs {
			recentGrantedMem += l.MemMib
		}
	}
	effectiveAvail := max(int64(0), mem.availMiB-recentGrantedMem)

	snap := policy.Snapshot{
		Mode:                    d.cfg.Mode,
		CPUCapacity:             cpuCap,
		MemBudgetMiB:            mem.totalMiB - d.cfg.MemReserveMiB,
		MemAvailableMiB:         effectiveAvail,
		MemLiveFloorMiB:         d.cfg.MemLiveFloorMiB,
		HasGPU:                  hasGPU,
		InteractiveMaxPerTenant: d.cfg.InteractiveMaxPerTenant,
		Paused:                  paused,
		Recovering:              cg.recovering,
		EnforcementDown:         d.cfg.Mode == contractv1.ModeCgroup && cg.enforcementDown,
		GPULockDelayUntilMs:     gpuLockDelayBoot,
		Preparing:               prepPolicy,
	}

	chargedLeaseIDs := make(map[string]bool, len(activeLeases)+len(cg.orphanCharges)+2)
	if d.cfg.Mode == contractv1.ModeCgroup && cg.prepCleanup != nil {
		snap.PrepHold = &policy.Preparation{
			LeaseID:   cg.prepCleanup.leaseID,
			StartedMs: cg.prepCleanup.startedBootMs,
		}
		snap.Charged = append(snap.Charged, policy.Charged{
			ID:   cg.prepCleanup.leaseID,
			Seq:  cg.prepCleanup.seq,
			Need: cg.prepCleanup.need,
		})
		chargedLeaseIDs[cg.prepCleanup.leaseID] = true
	}

	prepInQueued := false
	for _, l := range activeLeases {
		need := needFromLease(l)
		var maxHold *int
		if l.MaxHoldS.Valid {
			v := int(l.MaxHoldS.Int64)
			maxHold = &v
		}
		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
			var gb int64
			if grantedBoot != nil {
				gb = grantedBoot[l.ID]
			} else if l.GrantedBootMs.Valid {
				gb = l.GrantedBootMs.Int64
			}
			snap.Charged = append(snap.Charged, policy.Charged{
				ID:        l.ID,
				Seq:       l.Seq,
				Need:      need,
				GrantedMs: gb,
				MaxHoldS:  maxHold,
			})
			chargedLeaseIDs[l.ID] = true
		case contractv1.LeaseStateQueued:
			if cg.preparing != nil && cg.preparing.leaseID == l.ID {
				prepInQueued = true
			}
			var wt *int
			if l.WaitTimeoutS.Valid {
				v := int(l.WaitTimeoutS.Int64)
				wt = &v
			}
			folded := waitsByLease[l.ID]
			if folded == nil {
				folded = make(map[enum.WaitReason]int64)
			}
			var retryAt int64
			if cg.retryAt != nil {
				retryAt = cg.retryAt[l.ID]
			}
			if cg.prepFailedLeaseID != "" && l.ID == cg.prepFailedLeaseID {
				retryAt = 1
			}
			snap.Queued = append(snap.Queued, policy.Queued{
				ID:           l.ID,
				Seq:          l.Seq,
				Need:         need,
				WaitTimeoutS: wt,
				Folded:       folded,
				MarkMs:       l.WaitMarkBootMs.Int64,
				Published:    published[l.ID],
				RetryAtMs:    retryAt,
				MaxHoldS:     maxHold,
			})
		default:
		}
	}
	// If an in-flight preparation's lease left the queue (e.g. cancelled) before its worker finished,
	// keep its resources charged until cleanup releases the durable preparation row.
	if d.cfg.Mode == contractv1.ModeCgroup && cg.preparing != nil && !prepInQueued && !chargedLeaseIDs[cg.preparing.leaseID] {
		snap.Charged = append(snap.Charged, policy.Charged{
			ID:   cg.preparing.leaseID,
			Seq:  cg.preparing.seq,
			Need: cg.preparing.need,
		})
		chargedLeaseIDs[cg.preparing.leaseID] = true
	}
	if d.cfg.Mode == contractv1.ModeCgroup && len(cg.orphanCharges) > 0 {
		keys := make([]string, 0, len(cg.orphanCharges))
		for k := range cg.orphanCharges {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			oc := cg.orphanCharges[k]
			if chargedLeaseIDs[oc.leaseID] {
				continue
			}
			snap.Charged = append(snap.Charged, policy.Charged{
				ID:   oc.leaseID,
				Seq:  oc.seq,
				Need: oc.need,
			})
			chargedLeaseIDs[oc.leaseID] = true
		}
	}
	return snap
}

// buildPolicySnapshotTx builds a policy.Snapshot from a single SQLite transaction (and optional writer maps).
// When grantedBoot/published are nil (read-only paths), all marks are read directly from SQLite in the same snapshot.
func (d *Daemon) buildPolicySnapshotTx(
	ctx context.Context,
	tx store.Tx,
	mem memSnapshot,
	hasGPU bool,
	grantedBoot map[string]int64,
	published map[string][]policy.Reason,
	gpuLockDelayBoot *int64,
	nowBootMs int64,
	cg policyCgroupInput,
) (policy.Snapshot, []store.Lease, map[string]map[enum.WaitReason]int64, []contractv1.SwitchRecord, int64, error) {
	cpuCap, paused, switchRecs, err := loadSwitchState(ctx, tx)
	if err != nil {
		return policy.Snapshot{}, nil, nil, nil, 0, err
	}
	activeLeases, err := store.NewQueries(tx).ListActiveLeases(ctx)
	if err != nil {
		return policy.Snapshot{}, nil, nil, nil, 0, err
	}
	waitsByLease, err := loadAllActiveLeaseWaits(ctx, tx)
	if err != nil {
		return policy.Snapshot{}, nil, nil, nil, 0, err
	}

	var lockDelay int64
	if gpuLockDelayBoot != nil {
		lockDelay = *gpuLockDelayBoot
	} else {
		ds, err := store.NewQueries(tx).GetLatestDaemonStart(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return policy.Snapshot{}, nil, nil, nil, 0, err
		}
		if err == nil && ds.GpuLockDelayUntilBootMs.Valid {
			lockDelay = ds.GpuLockDelayUntilBootMs.Int64
		}
	}

	pubMap := published
	if pubMap == nil {
		pubMap = make(map[string][]policy.Reason)
		for _, l := range activeLeases {
			if contractv1.LeaseState(l.State) != contractv1.LeaseStateQueued {
				continue
			}
			rs, err := loadPublishedReasonsForLease(ctx, tx, l)
			if err != nil {
				return policy.Snapshot{}, nil, nil, nil, 0, err
			}
			if len(rs) > 0 {
				pubMap[l.ID] = rs
			}
		}
	}

	snap := d.buildPolicySnapshotFromData(cpuCap, paused, activeLeases, waitsByLease, mem, hasGPU, grantedBoot, pubMap, lockDelay, nowBootMs, cg)
	return snap, activeLeases, waitsByLease, switchRecs, lockDelay, nil
}

// buildPolicySnapshotForWriterTx builds a policy.Snapshot inside a writer transaction using
// the writer's cached switch state so hot paths avoid re-querying the switches_current view.
func (d *Daemon) buildPolicySnapshotForWriterTx(
	ctx context.Context,
	tx store.Tx,
	ws *writerState,
	mem memSnapshot,
	nowBootMs int64,
	cg policyCgroupInput,
) (policy.Snapshot, []store.Lease, map[string]map[enum.WaitReason]int64, error) {
	activeLeases, err := store.NewQueries(tx).ListActiveLeases(ctx)
	if err != nil {
		return policy.Snapshot{}, nil, nil, err
	}
	waitsByLease, err := loadAllActiveLeaseWaits(ctx, tx)
	if err != nil {
		return policy.Snapshot{}, nil, nil, err
	}
	snap := d.buildPolicySnapshotFromData(ws.cpuCapacity, ws.paused, activeLeases, waitsByLease, mem, ws.hasGPU, ws.leaseGrantedBoot, ws.leasePublished, ws.gpuLockDelayUntilBoot, nowBootMs, cg)
	return snap, activeLeases, waitsByLease, nil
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

// buildLeaseViewTx constructs a LeaseView from ONE consistent SQLite snapshot (zero external runtime maps on reads).
func (d *Daemon) buildLeaseViewTx(
	ctx context.Context,
	tx store.Tx,
	l store.Lease,
	sessionHolder string,
	mem memSnapshot,
	hasGPU bool,
	nowBootMs int64,
	nowWall time.Time,
	liveWait *contractv1.WaitStatus,
	grantedBoot map[string]int64,
	published map[string][]policy.Reason,
	gpuLockDelayBoot *int64,
	cg policyCgroupInput,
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
		Tenant:        contractv1.Tenant(l.Tenant),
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
			snap, _, _, _, _, err := d.buildPolicySnapshotTx(ctx, tx, mem, hasGPU, grantedBoot, published, gpuLockDelayBoot, nowBootMs, cg)
			if err != nil {
				return contractv1.LeaseView{}, err
			}
			pos, classPos := computeQueuePositions(snap.Queued)
			dec, passErr := safePass(snap, nowBootMs)
			var q policy.Queued
			for _, cand := range snap.Queued {
				if cand.ID == l.ID {
					q = cand
					break
				}
			}
			var reasons []policy.Reason
			if passErr == nil {
				for _, w := range dec.Waits {
					if w.LeaseID == l.ID {
						reasons = w.Reasons
						break
					}
				}
			}
			if len(reasons) == 0 {
				reasons = q.Published
			}
			ws, err := buildWaitStatus(q, reasons, pos[l.ID], classPos[l.ID], nowBootMs, nowWall, true)
			if err != nil {
				return contractv1.LeaseView{}, err
			}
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
		ws, err := loadFinalWaitStatus(ctx, tx, l)
		if err != nil {
			return contractv1.LeaseView{}, err
		}
		if ws == nil {
			return contractv1.LeaseView{}, errProjectionUnavailable
		}
		view.Wait = ws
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

func findSessionBySecret(ctx context.Context, tx store.Tx, secretHash []byte) (store.Session, bool, error) {
	var s store.Session
	err := tx.QueryRowContext(ctx, `
		SELECT id, secret_sha256, tenant, holder, ttl_s, bind_peer, peer_pid, peer_start_ticks,
		       state, end_reason, pending_end_reason, opened_epoch, opened_at_ms, last_heartbeat_at_ms, expires_at_ms, ended_at_ms
		FROM sessions
		WHERE secret_sha256 = ?`, secretHash).Scan(
		&s.ID, &s.SecretSha256, &s.Tenant, &s.Holder, &s.TtlS, &s.BindPeer,
		&s.PeerPid, &s.PeerStartTicks, &s.State, &s.EndReason, &s.PendingEndReason,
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
