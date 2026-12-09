//go:build linux

package daemon

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/policy"
	"github.com/Shiftuia/hostres/store"
)

const (
	systemdUnsetUint64 = uint64(math.MaxUint64)
	// leaseSliceSwapMax disables swap on every lease slice: unreclaimable overflow at MemoryMax
	// triggers a local OOM instead of paging out.
	leaseSliceSwapMax           = uint64(0)
	prepBoundMs                 = int64(10_000)
	prepInspectReserveMs        = int64(2_000)
	prepRetryDelayMs            = int64(5_000)
	prepCleanupAlertAfterFails  = 3
	phaseBRetryDelayMs          = int64(5_000)
	gpuScanIntervalMs           = int64(30_000)
	periodicReinspectIntervalMs = int64(10_000)
	liveReconcileIntervalMs     = int64(10 * 60 * 1000)
	memGrantLagWindowMs         = int64(10_000)
	inspectionBatchSize         = 8
	mibBytes                    = uint64(1 << 20)
	maxCgroupFileBytes          = int64(64 * 1024)
	maxProcFileBytes            = int64(256 * 1024)
	dirStreamBatchSize          = 128
)

// slicePopulation represents the four distinct states of a cgroup.events read (fail closed).
type slicePopulation int

const (
	popUnknown slicePopulation = iota
	popAbsent
	popEmpty
	popPopulated
)

// cgroupIdentity identifies a specific cgroup directory instance.
// On real Linux cgroupfs, (dev, ino) uniquely identifies a kernfs directory across replacements.
type cgroupIdentity struct {
	valid    bool
	hasInode bool
	dev      uint64
	ino      uint64
	path     string
}

func (a cgroupIdentity) replacedBy(b cgroupIdentity) bool {
	if !a.valid || !b.valid {
		return false
	}
	if a.hasInode && b.hasInode {
		return a.dev != b.dev || a.ino != b.ino
	}
	return a.path != "" && b.path != "" && a.path != b.path
}

// gpuHolderKey deduplicates GPU holders by (pid, startTicks) to prevent PID-reuse confusion.
type gpuHolderKey struct {
	pid        int
	startTicks int64
}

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
	startTicks int64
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

// leaseSliceName derives the systemd slice name for a lease: res-<class>-L<32 hex>.slice.
func leaseSliceName(class enum.Class, leaseID string) string {
	hexID := strings.ReplaceAll(leaseID, "-", "")
	return "res-" + string(class) + "-L" + hexID + ".slice"
}

// parseLeaseSliceName parses res-<class>-L<32 hex>.slice without regex.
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
	mhBytes := systemdUnsetUint64 // MemoryHigh is always unlimited; MemoryMax is the hard ceiling, so overflow fails fast instead of stalling.
	mmBytes := systemdUnsetUint64
	if mhMiB > 0 {
		mmBytes = uint64(mmMiB) * mibBytes
	}
	props := []UnitProperty{
		{Name: "CPUWeight", Value: cw},
		{Name: "MemoryHigh", Value: mhBytes},
		{Name: "MemoryMax", Value: mmBytes},
		{Name: "MemorySwapMax", Value: leaseSliceSwapMax},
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

// expectedSlicePropsForLease derives expected slice properties from the committed limits stored on a
// granted/draining lease so reclaim always enforces the ceiling it advertises. storedLimitsOK is false
// when the lease carries memory but its stored limits are missing, which cannot happen on a lease
// committed by this codebase; the caller must then never use props to correct the slice and must raise
// an enforcement_error instead of silently re-deriving a ceiling from the live mem_max_pct.
func expectedSlicePropsForLease(l store.Lease, fallbackMemMaxPct int) (props expectedSliceProps, storedLimitsOK bool) {
	cw := uint64(policy.CPUWeight(int(l.CpuTokens)))
	if l.CpuWeight.Valid && l.CpuWeight.Int64 >= 1 {
		cw = uint64(l.CpuWeight.Int64)
	}
	var mhMiB, mmMiB int64
	mhBytes := systemdUnsetUint64 // MemoryHigh is always unlimited; MemoryMax is the hard ceiling, so overflow fails fast instead of stalling.
	mmBytes := systemdUnsetUint64
	storedLimitsOK = true
	switch {
	case l.MemHighMib.Valid && l.MemMaxMib.Valid && l.MemHighMib.Int64 > 0:
		mhMiB = l.MemHighMib.Int64
		mmMiB = l.MemMaxMib.Int64
		mmBytes = uint64(mmMiB) * mibBytes
	case l.MemMib > 0:
		return computeExpectedSliceProps(int(l.CpuTokens), l.MemMib, fallbackMemMaxPct), false
	}
	return expectedSliceProps{
		cpuWeight:   cw,
		memHighMiB:  mhMiB,
		memMaxMiB:   mmMiB,
		memHighByte: mhBytes,
		memMaxByte:  mmBytes,
		props: []UnitProperty{
			{Name: "CPUWeight", Value: cw},
			{Name: "MemoryHigh", Value: mhBytes},
			{Name: "MemoryMax", Value: mmBytes},
			{Name: "MemorySwapMax", Value: leaseSliceSwapMax},
		},
	}, storedLimitsOK
}

// readFileBounded reads at most maxBytes from path in fsys without unbounded allocation.
func readFileBounded(fsys fs.FS, path string, maxBytes int64) ([]byte, error) {
	if fsys == nil {
		return nil, errors.New("nil fs")
	}
	f, err := fsys.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %s exceeds %d byte limit", path, maxBytes)
	}
	return data, nil
}

// readDirNamesStream streams directory entry names in bounded batches.
func readDirNamesStream(fsys fs.FS, dir string, fn func(name string) bool) error {
	if fsys == nil {
		return errors.New("nil fs")
	}
	f, err := fsys.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if rdf, ok := f.(fs.ReadDirFile); ok {
		for {
			ents, rerr := rdf.ReadDir(dirStreamBatchSize)
			for _, ent := range ents {
				if !fn(ent.Name()) {
					return nil
				}
			}
			if errors.Is(rerr, io.EOF) {
				return nil
			}
			if rerr != nil {
				return rerr
			}
		}
	}
	ents, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return err
	}
	for _, ent := range ents {
		if !fn(ent.Name()) {
			return nil
		}
	}
	return nil
}

var leaseClassDirs = []string{
	sliceRelPath("res-interactive.slice"),
	sliceRelPath("res-prod.slice"),
	sliceRelPath("res-work.slice"),
	sliceRelPath("res-bg.slice"),
}

// cgroupDirCursor pages lease slice directory discovery across writer turns, reading at most
// maxEntries entries per turn so recovery and live discovery remain bounded.
type cgroupDirCursor struct {
	classIdx int
	dirFile  fs.ReadDirFile
	fallback []string
	fbIdx    int
}

func (c *cgroupDirCursor) close() {
	if c.dirFile != nil {
		_ = c.dirFile.Close()
		c.dirFile = nil
	}
	c.fallback = nil
	c.fbIdx = 0
}

func (c *cgroupDirCursor) reset() {
	c.close()
	c.classIdx = 0
}

func (c *cgroupDirCursor) step(cgFS fs.FS, maxEntries int) (names []string, done bool, err error) {
	if cgFS == nil {
		c.reset()
		return nil, true, errors.New("nil CgroupFS")
	}
	if maxEntries <= 0 {
		maxEntries = inspectionBatchSize
	}
	budget := maxEntries
	for budget > 0 && c.classIdx < len(leaseClassDirs) {
		if c.dirFile == nil && c.fallback == nil {
			parentDir := leaseClassDirs[c.classIdx]
			f, oerr := cgFS.Open(parentDir)
			if oerr != nil {
				if errors.Is(oerr, fs.ErrNotExist) {
					c.classIdx++
					continue
				}
				c.reset()
				return nil, true, fmt.Errorf("read %s: %w", parentDir, oerr)
			}
			if rdf, ok := f.(fs.ReadDirFile); ok {
				c.dirFile = rdf
			} else {
				_ = f.Close()
				ents, rerr := fs.ReadDir(cgFS, parentDir)
				if rerr != nil {
					if errors.Is(rerr, fs.ErrNotExist) {
						c.classIdx++
						continue
					}
					c.reset()
					return nil, true, fmt.Errorf("read %s: %w", parentDir, rerr)
				}
				c.fallback = make([]string, 0, len(ents))
				for _, ent := range ents {
					c.fallback = append(c.fallback, ent.Name())
				}
				c.fbIdx = 0
			}
		}

		if c.dirFile != nil {
			ents, rerr := c.dirFile.ReadDir(budget)
			for _, ent := range ents {
				if _, _, isLease := parseLeaseSliceName(ent.Name()); isLease {
					names = append(names, ent.Name())
				}
			}
			budget -= len(ents)
			if errors.Is(rerr, io.EOF) {
				c.close()
				c.classIdx++
				continue
			}
			if rerr != nil {
				parentDir := leaseClassDirs[c.classIdx]
				c.reset()
				return nil, true, fmt.Errorf("read %s: %w", parentDir, rerr)
			}
			if len(ents) == 0 {
				c.close()
				c.classIdx++
			}
			continue
		}

		if c.fallback != nil {
			end := min(c.fbIdx+budget, len(c.fallback))
			for _, name := range c.fallback[c.fbIdx:end] {
				if _, _, isLease := parseLeaseSliceName(name); isLease {
					names = append(names, name)
				}
			}
			budget -= end - c.fbIdx
			c.fbIdx = end
			if c.fbIdx >= len(c.fallback) {
				c.close()
				c.classIdx++
			}
		}
	}
	if c.classIdx >= len(leaseClassDirs) {
		c.close()
		return names, true, nil
	}
	return names, false, nil
}

// statCgroupIdentity reads the cgroup directory's identity (kernfs dev/ino on Linux). It opens the
// directory itself, never a file inside it, so a directory-level read error surfaces as this call's
// error instead of a stale identity; it prefers fs.StatFS when cgFS implements it.
func statCgroupIdentity(cgFS fs.FS, sliceName string) (cgroupIdentity, error) {
	dir := sliceRelPath(sliceName)
	if dir == "" || cgFS == nil {
		return cgroupIdentity{}, errors.New("invalid slice name or nil CgroupFS")
	}
	f, err := cgFS.Open(dir)
	if err != nil {
		return cgroupIdentity{}, err
	}
	defer func() { _ = f.Close() }()
	var fi fs.FileInfo
	if sf, ok := cgFS.(fs.StatFS); ok {
		fi, err = sf.Stat(dir)
	} else {
		fi, err = f.Stat()
	}
	if err != nil {
		return cgroupIdentity{}, err
	}
	id := cgroupIdentity{valid: true, path: dir}
	switch st := fi.Sys().(type) {
	case *syscall.Stat_t:
		if st != nil {
			id.hasInode = true
			id.dev = st.Dev
			id.ino = st.Ino
		}
	case *unix.Stat_t:
		if st != nil {
			id.hasInode = true
			id.dev = st.Dev
			id.ino = st.Ino
		}
	}
	return id, nil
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
	sw, ok4 := uint64Prop(props, "MemorySwapMax")
	return ok1 && ok2 && ok3 && ok4 && cw == want.cpuWeight && mh == want.memHighByte && mm == want.memMaxByte && sw == leaseSliceSwapMax
}

// readManagerIdentity reads the systemd user manager's (pid, startTicks) from CgroupFS and ProcFS.
// Must be called outside store.Write.
func readManagerIdentity(cgFS, procFS fs.FS) (int64, int64, error) {
	procsRaw, err := readFileBounded(cgFS, "init.scope/cgroup.procs", maxCgroupFileBytes)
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
	data, err := readFileBounded(procFS, strconv.Itoa(pid)+"/stat", maxCgroupFileBytes)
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
		data, err := readFileBounded(cgFS, path, maxCgroupFileBytes)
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

// readSlicePopulation reads <slice>/cgroup.events and returns one of four distinct states (fail closed):
// popEmpty ("populated 0"), popPopulated ("populated 1"), popAbsent (fs.ErrNotExist), or popUnknown (any read/parse error).
func readSlicePopulation(cgFS fs.FS, sliceName string) (slicePopulation, error) {
	dir := sliceRelPath(sliceName)
	if dir == "" || cgFS == nil {
		return popUnknown, errors.New("invalid slice name or nil CgroupFS")
	}
	return readDirPopulation(cgFS, dir)
}

// readDirPopulation is readSlicePopulation for any cgroup directory (a lease slice or a unit inside it), so
// one parser owns the kernel's populated signal.
func readDirPopulation(cgFS fs.FS, dir string) (slicePopulation, error) {
	data, err := readFileBounded(cgFS, dir+"/cgroup.events", maxCgroupFileBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return popAbsent, nil
		}
		return popUnknown, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "populated" {
			switch fields[1] {
			case "0":
				return popEmpty, nil
			case "1":
				return popPopulated, nil
			default:
				return popUnknown, fmt.Errorf("malformed cgroup.events populated value %q", fields[1])
			}
		}
	}
	return popUnknown, errors.New("cgroup.events missing populated field")
}

// sliceCgroupLimitsMatch verifies that the live cgroup v2 directory enforces the expected
// CPUWeight, MemoryHigh, MemoryMax, and MemorySwapMax limits directly from cgroupfs.
func sliceCgroupLimitsMatch(cgFS fs.FS, sliceName string, want expectedSliceProps) bool {
	dir := sliceRelPath(sliceName)
	if dir == "" || cgFS == nil {
		return false
	}
	cwData, err := readFileBounded(cgFS, dir+"/cpu.weight", maxCgroupFileBytes)
	if err != nil {
		return false
	}
	cw, err := strconv.ParseUint(strings.TrimSpace(string(cwData)), 10, 64)
	if err != nil || cw != want.cpuWeight {
		return false
	}
	checkMemFile := func(file string, wantBytes uint64) bool {
		data, rerr := readFileBounded(cgFS, dir+"/"+file, maxCgroupFileBytes)
		if rerr != nil {
			return false
		}
		s := strings.TrimSpace(string(data))
		if wantBytes == systemdUnsetUint64 {
			return s == "max"
		}
		v, perr := strconv.ParseUint(s, 10, 64)
		return perr == nil && v == wantBytes
	}
	return checkMemFile("memory.high", want.memHighByte) && checkMemFile("memory.max", want.memMaxByte) &&
		checkMemFile("memory.swap.max", leaseSliceSwapMax)
}

type slicePopCheck struct {
	pop              slicePopulation
	popErr           error
	cgBefore         cgroupIdentity
	beforeErr        error
	cgAfter          cgroupIdentity
	afterErr         error
	identityReplaced bool
}

// checkSlicePopulationInWriter brackets readSlicePopulation with two directory identity stats
// so a single transient ENOENT or mid-read replacement never frees a charge.
func checkSlicePopulationInWriter(cgFS fs.FS, sliceName string) slicePopCheck {
	cgBefore, beforeErr := statCgroupIdentity(cgFS, sliceName)
	pop, popErr := readSlicePopulation(cgFS, sliceName)
	res := slicePopCheck{
		pop:       pop,
		popErr:    popErr,
		cgBefore:  cgBefore,
		beforeErr: beforeErr,
	}

	if pop == popAbsent {
		cgAfter, afterErr := statCgroupIdentity(cgFS, sliceName)
		res.cgAfter = cgAfter
		res.afterErr = afterErr
		if beforeErr == nil || !errors.Is(beforeErr, fs.ErrNotExist) || afterErr == nil || !errors.Is(afterErr, fs.ErrNotExist) {
			res.pop = popUnknown
			if res.popErr == nil {
				res.popErr = errors.New("inconsistent slice absence across stat and cgroup.events")
			}
			if beforeErr == nil && afterErr == nil && cgBefore.valid && cgAfter.valid && cgBefore.replacedBy(cgAfter) {
				res.identityReplaced = true
			}
		}
		return res
	}

	if pop == popUnknown || popErr != nil {
		res.pop = popUnknown
		return res
	}

	cgAfter, afterErr := statCgroupIdentity(cgFS, sliceName)
	res.cgAfter = cgAfter
	res.afterErr = afterErr
	if beforeErr == nil && afterErr == nil && cgBefore.valid && cgAfter.valid && cgBefore.replacedBy(cgAfter) {
		res.identityReplaced = true
	}
	if pop == popEmpty {
		if beforeErr != nil || afterErr != nil || !cgBefore.valid || !cgAfter.valid || res.identityReplaced {
			res.pop = popUnknown
			if res.popErr == nil {
				res.popErr = errors.New("slice identity changed during population check")
			}
		}
	}
	return res
}

// readSliceMemEvents reads memory.events and memory.current from a slice directory.
func readSliceMemEvents(cgFS fs.FS, sliceName string) (sliceMemEvents, int64, error) {
	dir := sliceRelPath(sliceName)
	if dir == "" {
		return sliceMemEvents{}, 0, errors.New("invalid slice name")
	}
	evData, err := readFileBounded(cgFS, dir+"/memory.events", maxCgroupFileBytes)
	if err != nil {
		return sliceMemEvents{}, 0, err
	}
	ev, err := parseMemEvents(string(evData))
	if err != nil {
		return sliceMemEvents{}, 0, err
	}
	cur, err := readSliceMemCurrent(cgFS, sliceName)
	if err != nil {
		return sliceMemEvents{}, 0, err
	}
	return ev, cur, nil
}

func readSliceMemCurrent(cgFS fs.FS, sliceName string) (int64, error) {
	dir := sliceRelPath(sliceName)
	if dir == "" || cgFS == nil {
		return 0, errors.New("invalid slice name")
	}
	curData, err := readFileBounded(cgFS, dir+"/memory.current", maxCgroupFileBytes)
	if err != nil {
		return 0, err
	}
	cur, err := strconv.ParseInt(strings.TrimSpace(string(curData)), 10, 64)
	if err != nil || cur < 0 {
		return 0, errors.New("malformed memory.current")
	}
	return cur, nil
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

type sliceUsageRead struct {
	usage    sliceUsage
	memEv    sliceMemEvents
	hasMemEv bool
}

// readSliceUsage reads a lease slice's cgroup receipt files once.
// Any unreadable or malformed file produces a reset receipt (measured=false).
func readSliceUsage(cgFS fs.FS, sliceName string) sliceUsage {
	return readSliceUsageDetailed(cgFS, sliceName).usage
}

// readSliceUsageDetailed reads all five receipt files independently so valid memory.events throttle
// evidence survives an unrelated failure in cpu.stat, memory.peak, or PSI files (0016 exotic #3).
func readSliceUsageDetailed(cgFS fs.FS, sliceName string) sliceUsageRead {
	dir := sliceRelPath(sliceName)
	if dir == "" || cgFS == nil {
		return sliceUsageRead{}
	}

	var cpuUsec int64
	gotCPU := false
	if cpuData, err := readFileBounded(cgFS, dir+"/cpu.stat", maxCgroupFileBytes); err == nil {
		for line := range strings.SplitSeq(string(cpuData), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "usage_usec" {
				if v, perr := strconv.ParseInt(fields[1], 10, 64); perr == nil && v >= 0 {
					cpuUsec = v
					gotCPU = true
					break
				}
			}
		}
	}

	var peak int64
	gotPeak := false
	if peakData, err := readFileBounded(cgFS, dir+"/memory.peak", maxCgroupFileBytes); err == nil {
		if v, perr := strconv.ParseInt(strings.TrimSpace(string(peakData)), 10, 64); perr == nil && v >= 0 {
			peak = v
			gotPeak = true
		}
	}

	var memEv sliceMemEvents
	gotMemEv := false
	if memEvData, err := readFileBounded(cgFS, dir+"/memory.events", maxCgroupFileBytes); err == nil {
		if parsed, perr := parseMemEvents(string(memEvData)); perr == nil {
			memEv = parsed
			gotMemEv = true
		}
	}

	var cpuPSI int64
	gotCPUPSI := false
	if cpuPSIData, err := readFileBounded(cgFS, dir+"/cpu.pressure", maxCgroupFileBytes); err == nil {
		if v, ok := parsePSISomeTotal(string(cpuPSIData)); ok {
			cpuPSI = v
			gotCPUPSI = true
		}
	}

	var memPSI int64
	gotMemPSI := false
	if memPSIData, err := readFileBounded(cgFS, dir+"/memory.pressure", maxCgroupFileBytes); err == nil {
		if v, ok := parsePSISomeTotal(string(memPSIData)); ok {
			memPSI = v
			gotMemPSI = true
		}
	}

	out := sliceUsageRead{
		memEv:    memEv,
		hasMemEv: gotMemEv,
	}
	if gotCPU && gotPeak && gotMemEv && gotCPUPSI && gotMemPSI {
		out.usage = sliceUsage{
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
	return out
}

func readHostPSI(procFS fs.FS) *hostPSI {
	if procFS == nil {
		return nil
	}
	cpuRaw, err := readFileBounded(procFS, "pressure/cpu", maxCgroupFileBytes)
	if err != nil {
		return nil
	}
	memRaw, err := readFileBounded(procFS, "pressure/memory", maxCgroupFileBytes)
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
	data, err := readFileBounded(procFS, strconv.Itoa(pid)+"/cgroup", maxCgroupFileBytes)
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

// isCallerInSlice checks that callerCgroup is a descendant cgroup under the lease slice.
func isCallerInSlice(cgroupRoot, sliceName, callerCgroup string) bool {
	rel := sliceRelPath(sliceName)
	if cgroupRoot == "" || rel == "" || callerCgroup == "" {
		return false
	}
	root := strings.TrimRight(cgroupRoot, "/")
	return strings.HasPrefix(callerCgroup, root+"/"+rel+"/")
}

type drmFDInfo struct {
	driver    string
	pdev      string
	clientID  string
	engineNs  int64
	hasEngine bool
	vramBytes int64
	hasVRAM   bool
}

// scanGPUHolders scans ProcFS for same-uid processes holding /dev/dri/renderD*.
// Streams directory entries, caps file reads, reads process start ticks and deduplicates DRM clients.
// Must be called outside store.Write and outside the writer goroutine.
func scanGPUHolders(procFS fs.FS) ([]gpuHolderSample, error) {
	var out []gpuHolderSample
	err := readDirNamesStream(procFS, ".", func(name string) bool {
		if !isAllDigits(name) {
			return true
		}
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 {
			return true
		}
		var renderFDs []string
		fdErr := readDirNamesStream(procFS, name+"/fd", func(fdName string) bool {
			target, lerr := fs.ReadLink(procFS, name+"/fd/"+fdName)
			if lerr != nil {
				return true
			}
			if strings.HasPrefix(target, "/dev/dri/renderD") {
				renderFDs = append(renderFDs, fdName)
			}
			return true
		})
		if fdErr != nil || len(renderFDs) == 0 {
			// EACCES (another uid) or ENOENT (process exited) or no render FD: skip.
			return true
		}

		startTicks, err := readProcStartTicks(procFS, pid)
		if err != nil {
			// Process exited during scan: skip.
			return true
		}

		comm := ""
		if commRaw, err := readFileBounded(procFS, name+"/comm", maxCgroupFileBytes); err == nil {
			comm = strings.TrimSpace(string(commRaw))
			if len(comm) > 64 {
				comm = comm[:64]
			}
		}
		cgroup := ""
		if cgRaw, err := readFileBounded(procFS, name+"/cgroup", maxCgroupFileBytes); err == nil {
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
		seenClients := make(map[string]bool)
		for _, fdName := range renderFDs {
			fiRaw, err := readFileBounded(procFS, name+"/fdinfo/"+fdName, maxProcFileBytes)
			if err != nil {
				continue
			}
			info := parseDRMFDInfo(string(fiRaw))
			if info.clientID != "" {
				clientKey := info.driver + "\x00" + info.pdev + "\x00" + info.clientID
				if seenClients[clientKey] {
					continue
				}
				seenClients[clientKey] = true
			}
			if info.hasEngine {
				hasEngine = true
				totalEngine += info.engineNs
			}
			if info.hasVRAM {
				hasVRAM = true
				totalVRAM += info.vramBytes
			}
		}

		out = append(out, gpuHolderSample{
			pid:        pid,
			startTicks: startTicks,
			comm:       comm,
			cgroup:     cgroup,
			hasEngine:  hasEngine,
			engineNs:   totalEngine,
			hasVRAM:    hasVRAM,
			vramBytes:  totalVRAM,
		})
		return true
	})
	if err != nil {
		return nil, err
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

func parseDRMFDInfo(raw string) drmFDInfo {
	var out drmFDInfo
	for line := range strings.SplitSeq(raw, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch {
		case k == "drm-driver":
			out.driver = v
		case k == "drm-pdev":
			out.pdev = v
		case k == "drm-client-id":
			out.clientID = v
		case strings.HasPrefix(k, "drm-engine-"):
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
					out.engineNs += n * mult
					out.hasEngine = true
				}
			}
		case k == "drm-memory-vram":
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
					out.vramBytes += n * mult
					out.hasVRAM = true
				}
			}
		}
	}
	return out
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
