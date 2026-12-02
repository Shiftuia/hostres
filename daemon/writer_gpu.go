//go:build linux

package daemon

import (
	"cmp"
	"net/http"
	"slices"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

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
