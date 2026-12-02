//go:build linux

package daemon

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

// buildStatus builds GET /v1/status from ONE consistent source:
// when healthy, from the immutable atomic readSnapshot published by the writer;
// after a recovered panic, from a single SQLite snapshot with zero runtime maps so corrupt rows cannot emit a schema-invalid 200.
func (d *Daemon) buildStatus(ctx context.Context, mem memSnapshot, psi *hostPSI) (contractv1.Status, error) {
	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	snap := d.snap.Load()
	if snap == nil {
		return contractv1.Status{}, errProjectionUnavailable
	}
	cgIn := snap.cgroupInput()

	if !d.hasPanicFailure() {
		return d.buildStatusFromData(
			snap.instanceID,
			snap.bootID,
			snap.hasGPU,
			snap.renderMinor,
			snap.gpuLockDelayUntilBoot,
			snap.cpuCapacity,
			snap.paused,
			snap.switches,
			snap.activeLeases,
			snap.sessionHolders,
			snap.activeWaits,
			snap.grantedBoot,
			snap.published,
			cgIn,
			snap.gpuScan,
			snap.unleasedSlices,
			psi,
			mem,
			nowBootMs,
			nowWall,
		)
	}

	// Degraded/panicked path: inspect current SQLite state in ONE read transaction so corrupt state surfaces as 503.
	var status contractv1.Status
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		pSnap, activeLeases, waitsByLease, switchRecs, lockDelay, err := d.buildPolicySnapshotTx(ctx, tx, mem, snap.hasGPU, nil, nil, nil, nowBootMs, cgIn)
		if err != nil {
			return err
		}
		holders, err := loadActiveSessionHolders(ctx, tx)
		if err != nil {
			return err
		}
		pubMap := make(map[string][]policy.Reason, len(pSnap.Queued))
		for _, q := range pSnap.Queued {
			pubMap[q.ID] = q.Published
		}
		gbMap := make(map[string]int64, len(pSnap.Charged))
		for _, c := range pSnap.Charged {
			gbMap[c.ID] = c.GrantedMs
		}
		status, err = d.buildStatusFromData(
			snap.instanceID,
			snap.bootID,
			snap.hasGPU,
			snap.renderMinor,
			lockDelay,
			pSnap.CPUCapacity,
			pSnap.Paused,
			switchRecs,
			activeLeases,
			holders,
			waitsByLease,
			gbMap,
			pubMap,
			cgIn,
			snap.gpuScan,
			snap.unleasedSlices,
			psi,
			mem,
			nowBootMs,
			nowWall,
		)
		return err
	})
	return status, err
}

type capacityChargeTotals struct {
	cpu       int
	mem       int64
	gpuHolder string
}

// computeCapacityCharges computes CPU, memory, and exclusive-GPU charges from the exact same
// charge set the scheduler uses: granted/draining leases, active and cleanup preparations,
// and charged orphans (deduplicated by lease ID).
func (d *Daemon) computeCapacityCharges(activeLeases []store.Lease, cg policyCgroupInput) capacityChargeTotals {
	var totals capacityChargeTotals
	chargedIDs := make(map[string]bool, len(activeLeases)+len(cg.orphanCharges)+2)
	add := func(id string, need policy.Need) {
		if chargedIDs[id] {
			return
		}
		chargedIDs[id] = true
		totals.cpu += need.CPU
		totals.mem += need.MemMiB
		if need.GPU && totals.gpuHolder == "" {
			totals.gpuHolder = id
		}
	}
	if d.cfg.Mode == contractv1.ModeCgroup && cg.preparing != nil {
		add(cg.preparing.leaseID, cg.preparing.need)
	}
	if d.cfg.Mode == contractv1.ModeCgroup && cg.prepCleanup != nil {
		add(cg.prepCleanup.leaseID, cg.prepCleanup.need)
	}
	for _, l := range activeLeases {
		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
			add(l.ID, needFromLease(l))
		default:
		}
	}
	if d.cfg.Mode == contractv1.ModeCgroup && len(cg.orphanCharges) > 0 {
		keys := make([]string, 0, len(cg.orphanCharges))
		for k := range cg.orphanCharges {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			oc := cg.orphanCharges[k]
			add(oc.leaseID, oc.need)
		}
	}
	return totals
}

func (d *Daemon) buildStatusFromData(
	instanceID, bootID string,
	hasGPU bool,
	renderMinor *int,
	gpuLockBoot int64,
	cpuCap int,
	paused map[enum.Class]bool,
	switchRecs []contractv1.SwitchRecord,
	activeLeases []store.Lease,
	sessionHolders map[string]string,
	waitsByLease map[string]map[enum.WaitReason]int64,
	grantedBoot map[string]int64,
	published map[string][]policy.Reason,
	cg policyCgroupInput,
	gpuScan contractv1.StatusCapacityGPUScan,
	unleasedSlices []contractv1.UnleasedSlice,
	psi *hostPSI,
	mem memSnapshot,
	nowBootMs int64,
	nowWall time.Time,
) (contractv1.Status, error) {
	pSnap := d.buildPolicySnapshotFromData(cpuCap, paused, activeLeases, waitsByLease, mem, hasGPU, grantedBoot, published, gpuLockBoot, nowBootMs, cg)

	charges := d.computeCapacityCharges(activeLeases, cg)
	chargedCPU := charges.cpu
	chargedMem := charges.mem
	var gpuHolder any
	if charges.gpuHolder != "" {
		gpuHolder = charges.gpuHolder
	}
	var chargedRows, queuedRows []store.Lease
	for _, l := range activeLeases {
		switch contractv1.LeaseState(l.State) {
		case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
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

	pos, classPos := computeQueuePositions(pSnap.Queued)
	dec, passErr := safePass(pSnap, nowBootMs)
	liveReasons := make(map[string][]policy.Reason, len(dec.Waits))
	if passErr == nil {
		for _, w := range dec.Waits {
			liveReasons[w.LeaseID] = w.Reasons
		}
	}
	queuedByID := make(map[string]policy.Queued, len(pSnap.Queued))
	for _, q := range pSnap.Queued {
		queuedByID[q.ID] = q
	}

	leaseViews := make([]contractv1.LeaseView, 0, len(chargedRows)+len(queuedRows))
	for _, l := range chargedRows {
		waits := waitsByLease[l.ID]
		total := int(sumWaitMap(waits))
		wm := buildWaitMsByReason(waits)
		v := contractv1.LeaseView{
			LeaseID:        contractv1.UUID(l.ID),
			Seq:            contractv1.LeaseSeq(l.Seq),
			HostID:         contractv1.HostID(d.cfg.HostID),
			SessionID:      contractv1.UUID(l.SessionID),
			Tenant:         contractv1.Tenant(l.Tenant),
			SessionHolder:  contractv1.Label(sessionHolders[l.SessionID]),
			Class:          enum.Class(l.Class),
			State:          contractv1.LeaseState(l.State),
			Rev:            int(l.Rev),
			Request:        leaseRequestFromRow(l),
			EnqueuedAt:     tsFromMs(l.EnqueuedAtMs),
			GrantedAt:      tsPtrFromNull(l.GrantedAtMs),
			ConfirmedAt:    tsPtrFromNull(l.ConfirmedAtMs),
			EndedAt:        tsPtrFromNull(l.EndedAtMs),
			Grant:          d.buildGrant(l),
			WaitedMs:       &total,
			WaitMsByReason: &wm,
		}
		if l.EndReason.Valid {
			er := enum.EndReason(l.EndReason.String)
			v.EndReason = &er
		}
		if l.Outcome.Valid {
			oc := contractv1.Outcome(l.Outcome.String)
			v.Outcome = &oc
		}
		leaseViews = append(leaseViews, v)
	}
	for _, l := range queuedRows {
		q := queuedByID[l.ID]
		rs := liveReasons[l.ID]
		if len(rs) == 0 {
			rs = q.Published
		}
		ws, err := buildWaitStatus(q, rs, pos[l.ID], classPos[l.ID], nowBootMs, nowWall, true)
		if err != nil {
			return contractv1.Status{}, err
		}
		v := contractv1.LeaseView{
			LeaseID:       contractv1.UUID(l.ID),
			Seq:           contractv1.LeaseSeq(l.Seq),
			HostID:        contractv1.HostID(d.cfg.HostID),
			SessionID:     contractv1.UUID(l.SessionID),
			Tenant:        contractv1.Tenant(l.Tenant),
			SessionHolder: contractv1.Label(sessionHolders[l.SessionID]),
			Class:         enum.Class(l.Class),
			State:         contractv1.LeaseState(l.State),
			Rev:           int(l.Rev),
			Request:       leaseRequestFromRow(l),
			EnqueuedAt:    tsFromMs(l.EnqueuedAtMs),
			Wait:          &ws,
		}
		leaseViews = append(leaseViews, v)
	}

	var lockDelayUntil any
	if d.cfg.Mode == contractv1.ModeSlots && gpuLockBoot > 0 && nowBootMs < gpuLockBoot {
		lockDelayUntil = tsFromMs(nowWall.UnixMilli() + (gpuLockBoot - nowBootMs))
	}

	if gpuScan.ScanScope == "" {
		gpuScan.ScanScope = contractv1.StatusCapacityGPUScanScanScopeUnavailable
	}
	if gpuScan.Unleased == nil {
		gpuScan.Unleased = []contractv1.UnleasedGPUHolder{}
	}
	if unleasedSlices == nil {
		unleasedSlices = []contractv1.UnleasedSlice{}
	}
	var psiAny any
	if d.cfg.Mode == contractv1.ModeCgroup && psi != nil {
		psiAny = map[string]int{
			"cpu_some_avg10_bp": psi.cpuSomeAvg10BP,
			"mem_some_avg10_bp": psi.memSomeAvg10BP,
		}
	}

	budget := mem.totalMiB - d.cfg.MemReserveMiB
	return contractv1.Status{
		HostID:          contractv1.HostID(d.cfg.HostID),
		Mode:            d.cfg.Mode,
		InstanceID:      contractv1.UUID(instanceID),
		BootID:          contractv1.BootID(bootID),
		ContractVersion: contractVer(),
		Now:             contractv1.FormatTimestamp(nowWall),
		Recovering:      cg.recovering,
		Capacity: contractv1.StatusCapacity{
			CPU: contractv1.StatusCapacityCPU{
				CapacityTokens: pSnap.CPUCapacity,
				ChargedTokens:  chargedCPU,
				FreeTokens:     pSnap.CPUCapacity - chargedCPU,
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
				Scan:           gpuScan,
			},
		},
		Switches:       switchRecs,
		Leases:         leaseViews,
		UnleasedSlices: unleasedSlices,
		PSI:            psiAny,
	}, nil
}

// buildMetrics builds GET /v1/metrics from ONE immutable atomic snapshot.
func (d *Daemon) buildMetrics(mem memSnapshot) (contractv1.Metrics, error) {
	snap := d.snap.Load()
	if snap == nil {
		return contractv1.Metrics{}, errProjectionUnavailable
	}
	nowWall := d.opts.Clock.Wall()

	classes := snap.metricsSinceStart
	for _, l := range snap.activeLeases {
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
		default:
		}
	}
	charges := d.computeCapacityCharges(snap.activeLeases, snap.cgroupInput())

	return contractv1.Metrics{
		HostID:       contractv1.HostID(d.cfg.HostID),
		Mode:         d.cfg.Mode,
		InstanceID:   contractv1.UUID(snap.instanceID),
		Now:          contractv1.FormatTimestamp(nowWall),
		StartedAt:    tsFromMs(snap.startedAtMs),
		LastEventSeq: snap.lastEventSeq,
		Classes:      classes,
		Capacity: contractv1.MetricsCapacity{
			CPUCapacityTokens: snap.cpuCapacity,
			CPUChargedTokens:  charges.cpu,
			MemBudgetMiB:      int(mem.totalMiB - d.cfg.MemReserveMiB),
			MemChargedMiB:     int(charges.mem),
			GPUHeld:           charges.gpuHolder != "",
		},
		Alerts: snap.metricsAlerts,
	}, nil
}

func buildMetricsAlerts(counts map[contractv1.Kind]int) contractv1.MetricsAlerts {
	var alerts contractv1.MetricsAlerts
	for kind, cnt := range counts {
		if cnt <= 0 {
			continue
		}
		c := cnt
		switch kind {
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
		case contractv1.KindStraysKilled:
			alerts.StraysKilled = &c
		case contractv1.KindWriterStall:
			alerts.WriterStall = &c
		default:
		}
	}
	return alerts
}

func loadMetricsCountersSinceStartTx(ctx context.Context, tx store.Tx, epoch int64) (contractv1.MetricsClasses, map[contractv1.Kind]int, *int64, error) {
	var classes contractv1.MetricsClasses
	evRows, err := tx.QueryContext(ctx, `
		SELECT kind, payload_json FROM events
		WHERE epoch = ? AND kind IN ('lease_granted', 'lease_timed_out')`, epoch)
	if err != nil {
		return classes, nil, nil, err
	}
	for evRows.Next() {
		var kind, payload string
		if err := evRows.Scan(&kind, &payload); err != nil {
			_ = evRows.Close()
			return classes, nil, nil, err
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
		return classes, nil, nil, err
	}

	alertRows, err := tx.QueryContext(ctx, `
		SELECT kind, count(*) FROM events
		WHERE epoch = ? AND severity <> 'info'
		GROUP BY kind`, epoch)
	if err != nil {
		return classes, nil, nil, err
	}
	alerts := make(map[contractv1.Kind]int)
	for alertRows.Next() {
		var kind string
		var cnt int
		if err := alertRows.Scan(&kind, &cnt); err != nil {
			_ = alertRows.Close()
			return classes, nil, nil, err
		}
		if cnt > 0 {
			alerts[contractv1.Kind(kind)] = cnt
		}
	}
	if err := alertRows.Close(); err != nil {
		return classes, nil, nil, err
	}

	var maxSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT max(seq) FROM events").Scan(&maxSeq); err != nil {
		return classes, nil, nil, err
	}
	var lastSeq *int64
	if maxSeq.Valid {
		v := maxSeq.Int64
		lastSeq = &v
	}
	return classes, alerts, lastSeq, nil
}

func rebuildMetricsSinceStartTx(ctx context.Context, tx store.Tx, ws *writerState) error {
	classes, alerts, lastSeq, err := loadMetricsCountersSinceStartTx(ctx, tx, ws.epoch)
	if err != nil {
		return err
	}
	ws.metricsClasses = classes
	ws.metricsAlerts = alerts
	if lastSeq != nil {
		ws.hasLastEventSeq = true
		ws.lastEventSeq = *lastSeq
	} else {
		ws.hasLastEventSeq = false
		ws.lastEventSeq = 0
	}
	return nil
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
	snap := d.snap.Load()

	d.healthMu.RLock()
	dbOK := d.dbWritable && d.panicReason == "" && d.startupErr == ""
	startupFailed := d.startupErr != ""
	fatalFailed := d.fatalErr != nil
	dbusOK := d.dbusReachable && !fatalFailed
	classSlicesOK := d.classSlicesPresent
	d.healthMu.RUnlock()

	var instanceID string
	var startedAtMs int64
	recovering := snap == nil && !startupFailed
	modePrereqsOK := true
	hasGPU := false
	gpuScanOK := true
	if snap != nil {
		instanceID = snap.instanceID
		startedAtMs = snap.startedAtMs
		recovering = snap.recovering
		modePrereqsOK = snap.modePrereqsOK
		hasGPU = snap.hasGPU
		gpuScanOK = snap.gpuScanOK
	}

	dbRes := contractv1.HealthChecksElemResultOk
	if !dbOK {
		dbRes = contractv1.HealthChecksElemResultFailed
	}
	recRes := contractv1.HealthChecksElemResultOk
	if startupFailed || snap == nil || recovering {
		recRes = contractv1.HealthChecksElemResultFailed
	}

	dbusRes := contractv1.HealthChecksElemResultNotApplicable
	prereqRes := contractv1.HealthChecksElemResultNotApplicable
	classSlicesRes := contractv1.HealthChecksElemResultNotApplicable
	gpuScanRes := contractv1.HealthChecksElemResultNotApplicable
	degraded := false

	if d.cfg.Mode == contractv1.ModeCgroup {
		if dbusOK {
			dbusRes = contractv1.HealthChecksElemResultOk
		} else {
			dbusRes = contractv1.HealthChecksElemResultFailed
			degraded = true
		}
		if modePrereqsOK {
			prereqRes = contractv1.HealthChecksElemResultOk
		} else {
			prereqRes = contractv1.HealthChecksElemResultFailed
			degraded = true
		}
		if classSlicesOK {
			classSlicesRes = contractv1.HealthChecksElemResultOk
		} else {
			classSlicesRes = contractv1.HealthChecksElemResultFailed
			degraded = true
		}
		if hasGPU {
			if gpuScanOK {
				gpuScanRes = contractv1.HealthChecksElemResultOk
			} else {
				gpuScanRes = contractv1.HealthChecksElemResultFailed
				degraded = true
			}
		}
		if recovering {
			degraded = true
		}
	}

	status := contractv1.HealthStatusOk
	if !dbOK || startupFailed || fatalFailed || snap == nil {
		status = contractv1.HealthStatusFailing
	} else if degraded {
		status = contractv1.HealthStatusDegraded
	}

	return contractv1.Health{
		Status:          status,
		ContractVersion: contractVer(),
		HostID:          contractv1.HostID(d.cfg.HostID),
		Mode:            d.cfg.Mode,
		InstanceID:      contractv1.UUID(instanceID),
		Recovering:      recovering,
		StartedAt:       tsFromMs(startedAtMs),
		Checks: []contractv1.HealthChecksElem{
			{Check: contractv1.HealthChecksElemCheckDbWritable, Result: dbRes},
			{Check: contractv1.HealthChecksElemCheckDbusReachable, Result: dbusRes},
			{Check: contractv1.HealthChecksElemCheckModePrerequisites, Result: prereqRes},
			{Check: contractv1.HealthChecksElemCheckClassSlicesPresent, Result: classSlicesRes},
			{Check: contractv1.HealthChecksElemCheckGPUScan, Result: gpuScanRes},
			{Check: contractv1.HealthChecksElemCheckRecoveryDone, Result: recRes},
		},
	}
}
