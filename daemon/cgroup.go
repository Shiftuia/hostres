//go:build linux

package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"strconv"
	"strings"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

const (
	systemdUnsetUint64      = uint64(math.MaxUint64)
	prepBoundMs             = int64(10_000)
	prepRetryDelayMs        = int64(5_000)
	phaseBRetryDelayMs      = int64(5_000)
	gpuScanIntervalMs       = int64(30_000)
	liveReconcileIntervalMs = int64(10 * 60 * 1000)
	mibBytes                = uint64(1 << 20)
)

type classSliceSpec struct {
	name      string
	cpuWeight uint64
}

var classSliceSpecs = []classSliceSpec{
	{name: "res.slice", cpuWeight: 400},
	{name: "res-interactive.slice", cpuWeight: 1000},
	{name: "res-prod.slice", cpuWeight: 300},
	{name: "res-work.slice", cpuWeight: 100},
	{name: "res-bg.slice", cpuWeight: 0}, // CPUWeight=idle on D-Bus
}

type sliceUsage struct {
	measured            bool
	cpuUsec             int64
	memPeakBytes        int64
	memHighEvents       int64
	memMaxEvents        int64
	memOomKills         int64
	cpuPressureSomeUsec int64
	memPressureSomeUsec int64
}

type sliceMemEvents struct {
	high    int64
	max     int64
	oomKill int64
}

type hostPSI struct {
	cpuSomeAvg10BP int
	memSomeAvg10BP int
}

type gpuHolderSample struct {
	pid        int
	comm       string
	cgroup     string
	hasEngine  bool
	engineNs   int64
	hasVRAM    bool
	vramBytes  int64
}

type trackedGPUHolder struct {
	firstSeenWallMs int64
	hasEngine       bool
	lastEngineNs    int64
}

// leaseSliceName derives the systemd slice name for a lease: res-<class>-L<32 hex>.slice (ADR-0001 §4).
func leaseSliceName(class enum.Class, leaseID string) string {
	hexID := strings.ReplaceAll(leaseID, "-", "")
	return "res-" + string(class) + "-L" + hexID + ".slice"
}

// parseLeaseSliceName parses res-<class>-L<32 hex>.slice without regex (ADR-0001 §4, NFR-17).
func parseLeaseSliceName(name string) (enum.Class, string, bool) {
	mid, ok := strings.CutPrefix(name, "res-")
	if !ok {
		return "", "", false
	}
	mid, ok = strings.CutSuffix(mid, ".slice")
	if !ok {
		return "", "", false
	}
	clsStr, hexID, ok := strings.Cut(mid, "-L")
	if !ok || len(hexID) != 32 {
		return "", "", false
	}
	cls := enum.Class(clsStr)
	switch cls {
	case enum.ClassInteractive, enum.ClassProd, enum.ClassWork, enum.ClassBg:
	default:
		return "", "", false
	}
	for i := range len(hexID) {
		if !isLowerHexByte(hexID[i]) {
			return "", "", false
		}
	}
	uuidStr := hexID[0:8] + "-" + hexID[8:12] + "-" + hexID[12:16] + "-" + hexID[16:20] + "-" + hexID[20:32]
	return cls, uuidStr, true
}

// sliceRelPath maps a systemd slice unit name to its dash-nested relative directory under CgroupFS.
func sliceRelPath(name string) string {
	base, ok := strings.CutSuffix(name, ".slice")
	if !ok || base == "" {
		return ""
	}
	parts := strings.Split(base, "-")
	segs := make([]string, 0, len(parts))
	for i := range parts {
		segs = append(segs, strings.Join(parts[:i+1], "-")+".slice")
	}
	return strings.Join(segs, "/")
}

// leaseSliceFromEventPath extracts a lease slice name from a watched relative path like
// "res.slice/res-work.slice/res-work-L<hex>.slice/cgroup.events".
func leaseSliceFromEventPath(evPath string) (sliceName, fileName string, ok bool) {
	parts := strings.Split(evPath, "/")
	for i, seg := range parts {
		if _, _, isLease := parseLeaseSliceName(seg); isLease {
			file := ""
			if i+1 < len(parts) {
				file = strings.Join(parts[i+1:], "/")
			}
			return seg, file, true
		}
	}
	return "", "", false
}

type expectedSliceProps struct {
	cpuWeight   uint64
	memHighMiB  int64
	memMaxMiB   int64
	memHighByte uint64
	memMaxByte  uint64
	props       []UnitProperty
}

func computeExpectedSliceProps(cpuTokens int, memMiB int64, memMaxPct int) expectedSliceProps {
	cw := uint64(policy.CPUWeight(cpuTokens))
	mhMiB, mmMiB := policy.MemLimits(memMiB, memMaxPct)
	mhBytes := systemdUnsetUint64
	mmBytes := systemdUnsetUint64
	if mhMiB > 0 {
		mhBytes = uint64(mhMiB) * mibBytes
		mmBytes = uint64(mmMiB) * mibBytes
	}
	props := []UnitProperty{
		{Name: "CPUWeight", Value: cw},
		{Name: "MemoryHigh", Value: mhBytes},
		{Name: "MemoryMax", Value: mmBytes},
	}
	return expectedSliceProps{
		cpuWeight:   cw,
		memHighMiB:  mhMiB,
		memMaxMiB:   mmMiB,
		memHighByte: mhBytes,
		memMaxByte:  mmBytes,
		props:       props,
	}
}

func uint64Prop(props map[string]any, key string) (uint64, bool) {
	v, ok := props[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case uint64:
		return n, true
	case int64:
		if n >= 0 {
			return uint64(n), true
		}
	case uint32:
		return uint64(n), true
	case int:
		if n >= 0 {
			return uint64(n), true
		}
	}
	return 0, false
}

func sliceLoadedAndActive(props map[string]any) bool {
	ls, _ := props["LoadState"].(string)
	as, _ := props["ActiveState"].(string)
	return ls == "loaded" && as == "active"
}

func sliceMatchesProps(props map[string]any, want expectedSliceProps) bool {
	if !sliceLoadedAndActive(props) {
		return false
	}
	cw, ok1 := uint64Prop(props, "CPUWeight")
	mh, ok2 := uint64Prop(props, "MemoryHigh")
	mm, ok3 := uint64Prop(props, "MemoryMax")
	return ok1 && ok2 && ok3 && cw == want.cpuWeight && mh == want.memHighByte && mm == want.memMaxByte
}

// readManagerIdentity reads the systemd user manager's (pid, startTicks) from CgroupFS and ProcFS
// (ADR-0001 §8, pinned rule 10). Must be called outside store.Write.
func readManagerIdentity(cgFS, procFS fs.FS) (int64, int64, error) {
	procsRaw, err := fs.ReadFile(cgFS, "init.scope/cgroup.procs")
	if err != nil {
		return 0, 0, fmt.Errorf("read init.scope/cgroup.procs: %w", err)
	}
	var pid int64
	for line := range strings.SplitSeq(string(procsRaw), "\n") {
		s := strings.TrimSpace(line)
		if s == "" {
			continue
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil || v <= 0 {
			return 0, 0, fmt.Errorf("invalid manager pid %q", s)
		}
		pid = v
		break
	}
	if pid <= 0 {
		return 0, 0, errors.New("init.scope/cgroup.procs is empty")
	}
	ticks, err := readProcStartTicks(procFS, int(pid))
	if err != nil {
		return 0, 0, fmt.Errorf("read manager stat for pid %d: %w", pid, err)
	}
	return pid, ticks, nil
}

func readProcStartTicks(procFS fs.FS, pid int) (int64, error) {
	data, err := fs.ReadFile(procFS, strconv.Itoa(pid)+"/stat")
	if err != nil {
		return 0, err
	}
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+1 >= len(s) {
		return 0, errors.New("malformed proc stat")
	}
	fields := strings.Fields(s[idx+1:])
	// Field 3 is index 0; field 22 (starttime) is index 19.
	if len(fields) <= 19 {
		return 0, errors.New("truncated proc stat")
	}
	return strconv.ParseInt(fields[19], 10, 64)
}

func readModePrerequisites(cgFS fs.FS) bool {
	if cgFS == nil {
		return false
	}
	hasCPUAndMem := func(path string) bool {
		data, err := fs.ReadFile(cgFS, path)
		if err != nil {
			return false
		}
		var hasCPU, hasMem bool
		for _, tok := range strings.Fields(string(data)) {
			switch tok {
			case "cpu":
				hasCPU = true
			case "memory":
				hasMem = true
			}
		}
		return hasCPU && hasMem
	}
	return hasCPUAndMem("cgroup.controllers") && hasCPUAndMem("cgroup.subtree_control")
}

// readSlicePopulated reads <slice>/cgroup.events. Returns exists=false when the slice directory is gone.
func readSlicePopulated(cgFS fs.FS, sliceName string) (exists bool, populated bool, err error) {
	dir := sliceRelPath(sliceName)
	if dir == "" {
		return false, false, errors.New("invalid slice name")
	}
	data, err := fs.ReadFile(cgFS, dir+"/cgroup.events")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, nil
		}
		return false, false, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "populated" {
			return true, fields[1] != "0", nil
		}
	}
	return true, false, nil
}

// readSliceMemEvents reads memory.events and memory.current from a slice directory.
func readSliceMemEvents(cgFS fs.FS, sliceName string) (sliceMemEvents, int64, error) {
	dir := sliceRelPath(sliceName)
	if dir == "" {
		return sliceMemEvents{}, 0, errors.New("invalid slice name")
	}
	evData, err := fs.ReadFile(cgFS, dir+"/memory.events")
	if err != nil {
		return sliceMemEvents{}, 0, err
	}
	ev, err := parseMemEvents(string(evData))
	if err != nil {
		return sliceMemEvents{}, 0, err
	}
	curData, err := fs.ReadFile(cgFS, dir+"/memory.current")
	if err != nil {
		return sliceMemEvents{}, 0, err
	}
	cur, err := strconv.ParseInt(strings.TrimSpace(string(curData)), 10, 64)
	if err != nil || cur < 0 {
		return sliceMemEvents{}, 0, errors.New("malformed memory.current")
	}
	return ev, cur, nil
}

func parseMemEvents(raw string) (sliceMemEvents, error) {
	var out sliceMemEvents
	var gotHigh, gotMax, gotOOM bool
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		v, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || v < 0 {
			continue
		}
		switch fields[0] {
		case "high":
			out.high = v
			gotHigh = true
		case "max":
			out.max = v
			gotMax = true
		case "oom_kill":
			out.oomKill = v
			gotOOM = true
		}
	}
	if !gotHigh || !gotMax || !gotOOM {
		return sliceMemEvents{}, errors.New("incomplete memory.events")
	}
	return out, nil
}

func parsePSISomeTotal(raw string) (int64, bool) {
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "some" {
			continue
		}
		for _, f := range fields[1:] {
			if valStr, ok := strings.CutPrefix(f, "total="); ok {
				v, err := strconv.ParseInt(valStr, 10, 64)
				if err == nil && v >= 0 {
					return v, true
				}
			}
		}
	}
	return 0, false
}

func parsePSISomeAvg10BP(raw string) (int, bool) {
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "some" {
			continue
		}
		for _, f := range fields[1:] {
			if valStr, ok := strings.CutPrefix(f, "avg10="); ok {
				v, err := strconv.ParseFloat(valStr, 64)
				if err == nil && v >= 0 && v <= 100 {
					return int(math.Round(v * 100)), true
				}
			}
		}
	}
	return 0, false
}

// readSliceUsage reads a lease slice's cgroup receipt files once (ADR-0001 §13, pinned rule 11).
// Any unreadable or malformed file produces a reset receipt (measured=false).
func readSliceUsage(cgFS fs.FS, sliceName string) sliceUsage {
	dir := sliceRelPath(sliceName)
	if dir == "" || cgFS == nil {
		return sliceUsage{measured: false}
	}

	cpuData, err := fs.ReadFile(cgFS, dir+"/cpu.stat")
	if err != nil {
		return sliceUsage{measured: false}
	}
	var cpuUsec int64
	gotCPU := false
	for line := range strings.SplitSeq(string(cpuData), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "usage_usec" {
			v, perr := strconv.ParseInt(fields[1], 10, 64)
			if perr == nil && v >= 0 {
				cpuUsec = v
				gotCPU = true
				break
			}
		}
	}
	if !gotCPU {
		return sliceUsage{measured: false}
	}

	peakData, err := fs.ReadFile(cgFS, dir+"/memory.peak")
	if err != nil {
		return sliceUsage{measured: false}
	}
	peak, err := strconv.ParseInt(strings.TrimSpace(string(peakData)), 10, 64)
	if err != nil || peak < 0 {
		return sliceUsage{measured: false}
	}

	memEvData, err := fs.ReadFile(cgFS, dir+"/memory.events")
	if err != nil {
		return sliceUsage{measured: false}
	}
	memEv, err := parseMemEvents(string(memEvData))
	if err != nil {
		return sliceUsage{measured: false}
	}

	cpuPSIData, err := fs.ReadFile(cgFS, dir+"/cpu.pressure")
	if err != nil {
		return sliceUsage{measured: false}
	}
	cpuPSI, ok := parsePSISomeTotal(string(cpuPSIData))
	if !ok {
		return sliceUsage{measured: false}
	}

	memPSIData, err := fs.ReadFile(cgFS, dir+"/memory.pressure")
	if err != nil {
		return sliceUsage{measured: false}
	}
	memPSI, ok := parsePSISomeTotal(string(memPSIData))
	if !ok {
		return sliceUsage{measured: false}
	}

	return sliceUsage{
		measured:            true,
		cpuUsec:             cpuUsec,
		memPeakBytes:        peak,
		memHighEvents:       memEv.high,
		memMaxEvents:        memEv.max,
		memOomKills:         memEv.oomKill,
		cpuPressureSomeUsec: cpuPSI,
		memPressureSomeUsec: memPSI,
	}
}

func readHostPSI(procFS fs.FS) *hostPSI {
	if procFS == nil {
		return nil
	}
	cpuRaw, err := fs.ReadFile(procFS, "pressure/cpu")
	if err != nil {
		return nil
	}
	memRaw, err := fs.ReadFile(procFS, "pressure/memory")
	if err != nil {
		return nil
	}
	cpuBP, ok1 := parsePSISomeAvg10BP(string(cpuRaw))
	memBP, ok2 := parsePSISomeAvg10BP(string(memRaw))
	if !ok1 || !ok2 {
		return nil
	}
	return &hostPSI{
		cpuSomeAvg10BP: cpuBP,
		memSomeAvg10BP: memBP,
	}
}

// readCallerCgroup reads /proc/<pid>/cgroup and extracts the cgroup v2 unified hierarchy path ("0::<path>").
func readCallerCgroup(procFS fs.FS, pid int) (string, error) {
	data, err := fs.ReadFile(procFS, strconv.Itoa(pid)+"/cgroup")
	if err != nil {
		return "", err
	}
	return parseCgroupV2Path(string(data))
}

func parseCgroupV2Path(raw string) (string, error) {
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			return rest, nil
		}
	}
	return "", errors.New("no unified cgroup v2 entry")
}

// isCallerInSlice checks pinned rule 7: caller's path starts with CgroupRoot + "/" + <slice dir> + "/".
func isCallerInSlice(cgroupRoot, sliceName, callerCgroup string) bool {
	rel := sliceRelPath(sliceName)
	if cgroupRoot == "" || rel == "" || callerCgroup == "" {
		return false
	}
	root := strings.TrimRight(cgroupRoot, "/")
	prefix := root + "/" + rel + "/"
	return strings.HasPrefix(callerCgroup, prefix)
}

// scanGPUHolders scans ProcFS for same-uid processes holding /dev/dri/renderD* (ADR-0001 §6, pinned rule 13).
// Must be called outside store.Write.
func scanGPUHolders(procFS fs.FS) ([]gpuHolderSample, error) {
	entries, err := fs.ReadDir(procFS, ".")
	if err != nil {
		return nil, err
	}
	var out []gpuHolderSample
	for _, ent := range entries {
		name := ent.Name()
		if !isAllDigits(name) {
			continue
		}
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 {
			continue
		}
		fdEntries, err := fs.ReadDir(procFS, name+"/fd")
		if err != nil {
			// EACCES (another uid) or ENOENT (process exited): skip.
			continue
		}
		var renderFDs []string
		for _, fde := range fdEntries {
			target, lerr := fs.ReadLink(procFS, name+"/fd/"+fde.Name())
			if lerr != nil {
				continue
			}
			if strings.HasPrefix(target, "/dev/dri/renderD") {
				renderFDs = append(renderFDs, fde.Name())
			}
		}
		if len(renderFDs) == 0 {
			continue
		}

		comm := ""
		if commRaw, err := fs.ReadFile(procFS, name+"/comm"); err == nil {
			comm = strings.TrimSpace(string(commRaw))
			if len(comm) > 64 {
				comm = comm[:64]
			}
		}
		cgroup := ""
		if cgRaw, err := fs.ReadFile(procFS, name+"/cgroup"); err == nil {
			if p, perr := parseCgroupV2Path(string(cgRaw)); perr == nil {
				cgroup = p
				if len(cgroup) > 1024 {
					cgroup = cgroup[:1024]
				}
			}
		}

		var totalEngine int64
		var hasEngine bool
		var totalVRAM int64
		var hasVRAM bool
		for _, fdName := range renderFDs {
			fiRaw, err := fs.ReadFile(procFS, name+"/fdinfo/"+fdName)
			if err != nil {
				continue
			}
			eng, okE, vram, okV := parseDRMFDInfo(string(fiRaw))
			if okE {
				hasEngine = true
				totalEngine += eng
			}
			if okV {
				hasVRAM = true
				totalVRAM += vram
			}
		}

		out = append(out, gpuHolderSample{
			pid:       pid,
			comm:      comm,
			cgroup:    cgroup,
			hasEngine: hasEngine,
			engineNs:  totalEngine,
			hasVRAM:   hasVRAM,
			vramBytes: totalVRAM,
		})
	}
	return out, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func parseDRMFDInfo(raw string) (engineNs int64, hasEngine bool, vramBytes int64, hasVRAM bool) {
	for line := range strings.SplitSeq(raw, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if strings.HasPrefix(k, "drm-engine-") {
			fields := strings.Fields(v)
			if len(fields) >= 1 {
				if n, err := strconv.ParseInt(fields[0], 10, 64); err == nil && n >= 0 {
					mult := int64(1)
					if len(fields) >= 2 {
						switch fields[1] {
						case "us", "usec":
							mult = 1000
						case "ms", "msec":
							mult = 1_000_000
						}
					}
					engineNs += n * mult
					hasEngine = true
				}
			}
		} else if k == "drm-memory-vram" {
			fields := strings.Fields(v)
			if len(fields) >= 1 {
				if n, err := strconv.ParseInt(fields[0], 10, 64); err == nil && n >= 0 {
					mult := int64(1)
					if len(fields) >= 2 {
						switch fields[1] {
						case "KiB":
							mult = 1024
						case "MiB":
							mult = 1024 * 1024
						case "GiB":
							mult = 1024 * 1024 * 1024
						}
					}
					vramBytes += n * mult
					hasVRAM = true
				}
			}
		}
	}
	return engineNs, hasEngine, vramBytes, hasVRAM
}

func usageSummaryFromSliceUsage(u sliceUsage, wallMs int64) *contractv1.UsageSummary {
	out := &contractv1.UsageSummary{
		Measured: u.measured,
		WallMs:   int(wallMs),
	}
	if u.measured {
		cpu := int(u.cpuUsec)
		peak := int(u.memPeakBytes)
		cpsi := int(u.cpuPressureSomeUsec)
		mpsi := int(u.memPressureSomeUsec)
		mh := int(u.memHighEvents)
		mm := int(u.memMaxEvents)
		oom := int(u.memOomKills)
		out.CPUUsec = &cpu
		out.MemPeakBytes = &peak
		out.CPUPressureSomeUsec = &cpsi
		out.MemPressureSomeUsec = &mpsi
		out.MemHighEvents = &mh
		out.MemMaxEvents = &mm
		out.MemOomKills = &oom
	}
	return out
}

func receiptParamsFromSliceUsage(leaseID string, u sliceUsage, wallMs, nowWallMs int64) store.InsertUsageReceiptParams {
	p := store.InsertUsageReceiptParams{
		LeaseID:       leaseID,
		HeldMs:        wallMs,
		FinalizedAtMs: nowWallMs,
	}
	if u.measured {
		p.Measured = 1
		p.CpuUsec.Int64, p.CpuUsec.Valid = u.cpuUsec, true
		p.MemPeakBytes.Int64, p.MemPeakBytes.Valid = u.memPeakBytes, true
		p.CpuPressureSomeUsec.Int64, p.CpuPressureSomeUsec.Valid = u.cpuPressureSomeUsec, true
		p.MemPressureSomeUsec.Int64, p.MemPressureSomeUsec.Valid = u.memPressureSomeUsec, true
		p.MemHighEvents.Int64, p.MemHighEvents.Valid = u.memHighEvents, true
		p.MemMaxEvents.Int64, p.MemMaxEvents.Valid = u.memMaxEvents, true
		p.MemOomKills.Int64, p.MemOomKills.Valid = u.memOomKills, true
	}
	return p
}

func truncateDBusErr(s string) string {
	if len(s) <= 256 {
		return s
	}
	return s[:256]
}
