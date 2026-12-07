package acceptance_test

// Test-owned fakes of the host ports for cgroup mode: Systemd (the user manager over D-Bus),
// CgroupFS (the user manager's cgroup directory) with its inotify notifier, ProcFS, and PidWatcher. One fakeHost
// holds the state they share: a unit started over the fake D-Bus gets a cgroup directory, a payload placed in a
// slice makes it populated, and a removed slice tells its watchers.
//
// Writer-owned evidence allows cgroupfs, meminfo and pinned placement reads in the writer turn. Other ports have
// to run outside Store.Write, which the fake identifies from its caller stack.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Shiftuia/hostres/daemon"
)

const (
	cgRoot   = "/user.slice/user-1000.slice/user@1000.service" // daemon.Options.CgroupRoot in every test
	appSlice = cgRoot + "/app.slice/acceptance-test.service"   // where a caller sits unless a test places it
	unset    = uint64(math.MaxUint64)                          // systemd's "infinity" / not set, as D-Bus reports it
	mib      = uint64(1 << 20)
	bootID1  = "6a1c2f60-2b1e-4c5f-9a3d-1f2e3d4c5b6a"
	bootID2  = "9b8c7d6e-5f4a-4b3c-8d2e-1f0a9b8c7d6e"
	mgrPID   = 1201 // the user manager (systemd --user) in init.scope
	mgrTicks = 4400 // its start time, field 22 of /proc/<pid>/stat
)

var errDBusDown = errors.New("org.freedesktop.DBus.Error.NoReply: fake D-Bus is down")

// jobPlan says how the fake Systemd answers StartTransientUnit for one unit. The zero plan is a healthy user
// manager: the unit is created with the properties asked for and its job ends "done" at once.
type jobPlan struct {
	gate       chan struct{} // the call blocks (after it is recorded) until gate is closed or its ctx ends
	refuse     bool          // the call fails at once: no unit, no job
	noUnit     bool          // a job id, but no unit is created; the job ends "failed"
	wrongProps bool          // the unit is created with default properties (CPUWeight 100, no memory limits)
	loseReply  bool          // the unit is created, the call never returns until its ctx ends, no JobRemoved
	holdJob    time.Duration // JobRemoved comes this much boot clock after the call (0 = at once)
	hang       bool          // the call returns its job id, but JobRemoved never comes
	// inspectGate (plans by name only): GetUnitProperties and SetUnitProperties of the unit block until it is
	// closed, so no inspection of the slice can complete while a test holds it.
	inspectGate chan struct{}
	// Hold the sampled properties of one GetUnitProperties call before delivering them.
	inspectReply *inspectionReplyGate
	// Install a reply gate for the next read after each successful property correction.
	inspectReplyAfterSet *inspectionReplyGate
	// stopGate (by name, or from a queued plan): StopUnit of the unit blocks until it is closed or its ctx ends.
	stopGate    chan struct{}
	stopJobGate chan struct{} // delay the job result after the stop took effect
	// stopPending (client units, S-16): StopUnit queues a stop job that ends "done" only when the unit exits
	// (unitExits), and until then the unit reports this ActiveState: "deactivating" (systemd is still stopping a
	// process slow to exit, and kills it at its stop timeout) or "active" (a stop systemd does not carry out).
	stopPending string
}

type inspectionReplyGate struct {
	captured chan string
	resume   chan struct{}
}

// holdInspection blocks a GetUnitProperties or SetUnitProperties of name while its plan's inspectGate is open.
func (s fakeSystemd) holdInspection(ctx context.Context, name string) error {
	s.f.mu.Lock()
	gate := s.f.plans[name].inspectGate
	s.f.mu.Unlock()
	if gate == nil {
		return nil
	}
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.f.dead:
		return errDBusDown
	}
}

type fakeUnit struct {
	cpuWeight, memHigh, memMax, memSwapMax uint64
}

// sdCall records the ledger positions when a fake Systemd call starts and returns.
type sdCall struct {
	op      string // StartTransientUnit, StopUnit, SetUnitProperties, GetUnitProperties, ListUnits
	unit    string
	at      time.Duration // boot clock at the call
	seq     uint64
	props   map[string]any
	done    bool
	doneSeq uint64
	err     error
}

// usage is what a slice's cgroup files report for the receipt.
type usage struct {
	cpuUsec, peak, high, max, oomKill, cpuPSI, memPSI int64
}

type fakeHost struct {
	t   *testing.T
	clk *fakeClock

	finished atomic.Bool   // the test has ended: record, never report
	dead     chan struct{} // closed at cleanup: every blocked fake call returns

	mu         sync.Mutex
	changed    chan struct{}
	seq        uint64
	selfTest   bool     // TestSeamRuleHook: record violations without failing the test
	violations []string // port calls made inside a write transaction

	// Systemd
	units        map[string]*fakeUnit
	omitFromList map[string]bool // ListUnits can omit a unit whose cgroup still exists
	down         bool            // every call fails with errDBusDown
	failStop     bool
	failSet      bool
	kernelStuck  map[string]bool    // SetUnitProperties updates D-Bus but never the kernel's limit files
	plans        map[string]jobPlan // by unit name
	next         []jobPlan          // for the next lease-slice starts that have no plan by name, in order
	jobSeq       int
	calls        []*sdCall
	clientUnits  map[string]string // unit a client placed with Slice= → that slice; StopUnit ends it (S-16)
	listedOnly   map[string]string // units that only ListUnits shows, by ActiveState (failed run units)
	stopping     map[string]string // client unit → its ActiveState while a stopPending job runs
	stopJobs     map[string][]chan<- string

	// CgroupFS (paths relative to the user manager's cgroup directory)
	cg         map[string][]byte
	dirs       map[string]bool
	dirInodes  map[string]uint64
	nextInode  uint64
	unreadable map[string]bool
	cgReads    []cgRead
	watcher    *fakeWatcher // the running daemon's
	readGate   *cgroupReadGate

	// ProcFS
	proc           map[string][]byte
	procLinks      map[string]string // symlinks: <pid>/fd/<n> → target
	procDenied     map[string]bool   // paths (and everything under them) another uid's process hides: EACCES
	procReads      []string
	writerMemReads int
	placementGate  *cgroupReadGate // delay delivery of one pinned peer placement sample

	// PidWatcher: live processes, pid → start ticks
	pids     map[int]int64
	pidCalls int
}

type cgRead struct {
	path string
	at   time.Duration
	seq  uint64
}

type cgroupReadGate struct {
	writer    bool            // set before entered is closed
	pinned    bool            // placement sampled through the peer pin
	remaining map[string]bool // batch probe: stop on the last distinct file
	when      func() bool     // batch probe: a file counts only while when() holds (evaluated under fakeHost.mu; no port calls)
	hit       string          // the file whose open stopped the gate
	path      string
	entered   chan struct{}
	resume    chan struct{}
	err       error // injected open error after resuming
}

func newFakeHost(t *testing.T, clk *fakeClock) *fakeHost {
	f := &fakeHost{t: t, clk: clk, dead: make(chan struct{}), changed: make(chan struct{}),
		units: map[string]*fakeUnit{}, plans: map[string]jobPlan{}, cg: map[string][]byte{}, dirs: map[string]bool{},
		unreadable: map[string]bool{}, proc: map[string][]byte{}, pids: map[int]int64{}}
	f.bootLocked(bootID1)
	return f
}

// bootLocked lays out a freshly booted host: no unit, no slice, a user manager in init.scope, and the
// test process as the caller in app.slice.
func (f *fakeHost) bootLocked(bootID string) {
	f.units = map[string]*fakeUnit{}
	f.clientUnits, f.listedOnly = map[string]string{}, map[string]string{}
	f.stopping, f.stopJobs = map[string]string{}, map[string][]chan<- string{}
	f.omitFromList = map[string]bool{}
	f.cg, f.dirs = map[string][]byte{}, map[string]bool{}
	f.dirInodes = map[string]uint64{}
	f.dirs["init.scope"], f.dirs["app.slice"] = true, true
	f.cg["init.scope/cgroup.procs"] = []byte(strconv.Itoa(mgrPID) + "\n")
	f.cg["cgroup.controllers"] = []byte("cpu memory pids\n") // delegated to the user manager
	f.cg["cgroup.subtree_control"] = []byte("cpu memory pids\n")
	f.proc = map[string][]byte{
		"sys/kernel/random/boot_id": []byte(bootID + "\n"),
		"meminfo": []byte("MemTotal:       47185920 kB\nMemFree:         1048576 kB\n" +
			"MemAvailable:   40960000 kB\nBuffers:          102400 kB\n"),
		"pressure/cpu":                   []byte("some avg10=1.50 avg60=1.00 avg300=0.50 total=123456\n"),
		"pressure/memory":                []byte("some avg10=0.25 avg60=0.10 avg300=0.05 total=6543\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=12\n"),
		strconv.Itoa(mgrPID) + "/stat":   []byte(statLine(mgrPID, "systemd", mgrTicks)),
		strconv.Itoa(mgrPID) + "/cgroup": []byte("0::" + cgRoot + "/init.scope\n"),
	}
	f.procLinks, f.procDenied = map[string]string{}, map[string]bool{}
	f.setCallerLocked(appSlice)
	f.pids = map[int]int64{mgrPID: mgrTicks, selfPID: selfTicks}
}

// ---- GPU holders, memory events, the user manager (step 4a-2) ----

// addGPUHolder starts process pid (comm, in cgroup) holding /dev/dri/renderD128 on fd 5, with amdgpu fdinfo.
// otherUID makes its fd and fdinfo unreadable, as /proc shows another user's process.
func (f *fakeHost) addGPUHolder(pid int, comm, cgroup string, engineNs, vramKiB int64, otherUID bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strconv.Itoa(pid)
	f.proc[p+"/comm"] = []byte(comm + "\n")
	f.proc[p+"/cgroup"] = []byte("0::" + cgroup + "\n")
	f.proc[p+"/stat"] = []byte(statLine(pid, comm, 5000+int64(pid)))
	f.procLinks[p+"/fd/0"] = "/dev/null"
	f.procLinks[p+"/fd/5"] = "/dev/dri/renderD128"
	f.proc[p+"/fdinfo/0"] = []byte("pos:\t0\nflags:\t02\nmnt_id:\t24\n")
	f.writeFdinfoLocked(pid, engineNs, vramKiB)
	if otherUID {
		f.procDenied[p+"/fd"], f.procDenied[p+"/fdinfo"] = true, true
	}
	f.notifyLocked()
}

func (f *fakeHost) writeFdinfoLocked(pid int, engineNs, vramKiB int64) {
	f.proc[strconv.Itoa(pid)+"/fdinfo/5"] = fmt.Appendf(nil, "pos:\t0\nflags:\t02100002\nmnt_id:\t24\nino:\t1234\n"+
		"drm-driver:\tamdgpu\ndrm-client-id:\t17\ndrm-pdev:\t0000:03:00.0\ndrm-memory-vram:\t%d KiB\n"+
		"drm-memory-gtt:\t0 KiB\ndrm-engine-gfx:\t%d ns\n", vramKiB, engineNs)
}

// setEngine moves the holder's engine time (fdinfo drm-engine-gfx).
func (f *fakeHost) setEngine(pid int, engineNs, vramKiB int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeFdinfoLocked(pid, engineNs, vramKiB)
}

// exitProcess removes every /proc entry of pid.
func (f *fakeHost) exitProcess(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pre := strconv.Itoa(pid) + "/"
	for k := range f.proc {
		if strings.HasPrefix(k, pre) {
			delete(f.proc, k)
		}
	}
	for k := range f.procLinks {
		if strings.HasPrefix(k, pre) {
			delete(f.procLinks, k)
		}
	}
	delete(f.pids, pid)
	f.notifyLocked()
}

// bumpMemEvents is the kernel counting throttling in a slice: memory.events and memory.current change, and a
// watch on memory.events fires.
func (f *fakeHost) bumpMemEvents(slice string, high, max, oomKill, currentBytes int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := slicePath(slice)
	f.cg[dir+"/memory.events"] = fmt.Appendf(nil, "low 0\nhigh %d\nmax %d\noom %d\noom_kill %d\noom_group_kill 0\n", high, max, oomKill, oomKill)
	f.cg[dir+"/memory.current"] = fmt.Appendf(nil, "%d\n", currentBytes)
	if w := f.watcher; w != nil && w.paths[dir+"/memory.events"] {
		w.sendLocked(daemon.CgroupEvent{Path: dir + "/memory.events"})
	}
	f.notifyLocked()
}

// restartManager is user@1000.service restarting in the same boot: a manager process with another identity
// (pid and start ticks), and every unit and slice of the old one gone (H-15).
func (f *fakeHost) restartManager(pid int, ticks int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range f.units {
		delete(f.units, name)
	}
	for _, top := range []string{"res.slice"} {
		f.removeDirLocked(top)
	}
	old := strconv.Itoa(mgrPID) + "/"
	for k := range f.proc {
		if strings.HasPrefix(k, old) {
			delete(f.proc, k)
		}
	}
	delete(f.pids, mgrPID)
	p := strconv.Itoa(pid)
	f.cg["init.scope/cgroup.procs"] = []byte(p + "\n")
	f.proc[p+"/stat"] = []byte(statLine(pid, "systemd", ticks))
	f.proc[p+"/cgroup"] = []byte("0::" + cgRoot + "/init.scope\n")
	f.pids[pid] = ticks
	f.notifyLocked()
}

var selfPID = os.Getpid()

const selfTicks = 9100

// statLine renders /proc/<pid>/stat with starttime as field 22.
func statLine(pid int, comm string, startTicks int64) string {
	fields := []string{strconv.Itoa(pid), "(" + comm + ")", "S"}
	for i := 4; i <= 52; i++ {
		v := "0"
		if i == 22 {
			v = strconv.FormatInt(startTicks, 10)
		}
		fields = append(fields, v)
	}
	return strings.Join(fields, " ") + "\n"
}

func (f *fakeHost) notifyLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// finish is registered with t.Cleanup after the harness, so it runs before the daemon stops: blocked calls
// return, and nothing reports to t after the test has ended.
func (f *fakeHost) finish() {
	f.finished.Store(true)
	close(f.dead)
}

// guard is the seam rule. Writer-owned evidence exempts cgroupfs reads.
func (f *fakeHost) guard(op string) {
	if !onStack(storeWriteFn) {
		return
	}
	f.mu.Lock()
	f.violations = append(f.violations, op)
	self := f.selfTest
	f.mu.Unlock()
	if !self && !f.finished.Load() {
		f.t.Errorf("docs/ARCHITECTURE.md §9 seam rule: %s was called inside a store write transaction", op)
	}
}

const (
	storeWriteFn = modulePath + "/store.(*Store).Write"
	writerLoopFn = modulePath + "/daemon.(*Daemon).writerLoop"
	pinnedReadFn = modulePath + "/daemon.(*peerPin).readCgroup"
)

// Inspect only the calling goroutine, including inlined frames. A writer turn
// may sample a file before opening its SQL transaction.
func onStack(name string) bool {
	pcs := make([]uintptr, 4096)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if fr.Function == name || strings.HasPrefix(fr.Function, name+".") {
			return true
		}
		if !more {
			return false
		}
	}
}

// ---- cgroup tree ----

// slicePath maps a slice unit name to its directory, as systemd nests slices by dash: res-work-L<hex>.slice is
// res.slice/res-work.slice/res-work-L<hex>.slice.
func slicePath(name string) string {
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

func psiFile(total int64) []byte {
	return fmt.Appendf(nil, "some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n", total)
}

// mkSliceLocked creates the directory of a slice and of its parent slices, each with the cgroup v2 files the
// daemon reads, all counters zero.
func (f *fakeHost) mkSliceLocked(name string) string {
	p := slicePath(name)
	segs := strings.Split(p, "/")
	for i := range segs {
		dir := strings.Join(segs[:i+1], "/")
		if f.dirs[dir] {
			continue
		}
		f.dirs[dir] = true
		f.nextInode++
		f.dirInodes[dir] = f.nextInode
		f.writeUsageLocked(dir, usage{})
		f.cg[dir+"/cgroup.events"] = []byte("populated 0\nfrozen 0\n")
		f.cg[dir+"/cgroup.controllers"] = []byte("cpu memory pids\n")
		f.writeLimitsLocked(dir, fakeUnit{cpuWeight: 100, memHigh: unset, memMax: unset, memSwapMax: unset})
	}
	return p
}

func (f *fakeHost) writeLimitsLocked(dir string, u fakeUnit) {
	f.cg[dir+"/cpu.weight"] = fmt.Appendf(nil, "%d\n", u.cpuWeight)
	for file, limit := range map[string]uint64{
		"memory.high": u.memHigh, "memory.max": u.memMax, "memory.swap.max": u.memSwapMax,
	} {
		if limit == unset {
			f.cg[dir+"/"+file] = []byte("max\n")
		} else {
			f.cg[dir+"/"+file] = fmt.Appendf(nil, "%d\n", limit)
		}
	}
}

func (f *fakeHost) writeUsageLocked(dir string, u usage) {
	f.cg[dir+"/cpu.stat"] = fmt.Appendf(nil, "usage_usec %d\nuser_usec %d\nsystem_usec 0\nnr_periods 0\nnr_throttled 0\nthrottled_usec 0\n", u.cpuUsec, u.cpuUsec)
	f.cg[dir+"/memory.peak"] = fmt.Appendf(nil, "%d\n", u.peak)
	f.cg[dir+"/memory.current"] = []byte("0\n")
	f.cg[dir+"/memory.events"] = fmt.Appendf(nil, "low 0\nhigh %d\nmax %d\noom %d\noom_kill %d\noom_group_kill 0\n", u.high, u.max, u.oomKill, u.oomKill)
	f.cg[dir+"/cpu.pressure"] = psiFile(u.cpuPSI)
	f.cg[dir+"/memory.pressure"] = psiFile(u.memPSI)
}

// removeDirLocked removes dir and everything under it, and tells the watchers of paths under it.
func (f *fakeHost) removeDirLocked(dir string) {
	f.removeDirWithNotificationLocked(dir, true)
}

func (f *fakeHost) removeDirWithNotificationLocked(dir string, notify bool) {
	for p := range f.cg {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			delete(f.cg, p)
		}
	}
	for p := range f.dirs {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			delete(f.dirs, p)
			delete(f.dirInodes, p)
		}
	}
	if w := f.watcher; w != nil {
		for p := range w.paths {
			if p == dir || strings.HasPrefix(p, dir+"/") {
				if notify {
					w.sendLocked(daemon.CgroupEvent{Path: p, Removed: true})
				}
				delete(w.paths, p)
			}
		}
	}
}

// populatedLocked reports whether a slice directory has a unit (a child directory) under it.
func (f *fakeHost) populatedLocked(dir string) bool {
	for p := range f.dirs {
		if strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

func (f *fakeHost) setPopulatedLocked(dir string, notify bool) {
	v := "0"
	if f.populatedLocked(dir) {
		v = "1"
	}
	f.cg[dir+"/cgroup.events"] = []byte("populated " + v + "\nfrozen 0\n")
	if w := f.watcher; notify && w != nil && w.paths[dir+"/cgroup.events"] {
		w.sendLocked(daemon.CgroupEvent{Path: dir + "/cgroup.events"})
	}
}

// ---- what the tests do to the host (none of this goes through the daemon) ----

// placeUnit is a client starting `unit` with Slice=slice through the user manager (client-a's StartTransientUnit,
// systemd-run --slice): a missing slice is created implicitly with default properties, the unit's cgroup holds
// the payload, and the slice becomes populated (implicit slice creation).
func (f *fakeHost) placeUnit(slice, unit string) {
	f.placeUnitWithNotification(slice, unit, true)
}

// placeUnitUnseen also models a placement whose cgroup.events notification was lost.
func (f *fakeHost) placeUnitUnseen(slice, unit string) {
	f.placeUnitWithNotification(slice, unit, false)
}

func (f *fakeHost) placeUnitWithNotification(slice, unit string, notify bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.units[slice]; !ok {
		f.units[slice] = &fakeUnit{cpuWeight: 100, memHigh: unset, memMax: unset, memSwapMax: unset}
	}
	dir := f.mkSliceLocked(slice)
	f.dirs[dir+"/"+unit] = true
	f.cg[dir+"/"+unit+"/cgroup.events"] = []byte("populated 1\nfrozen 0\n")
	f.cg[dir+"/"+unit+"/cgroup.procs"] = []byte{}
	f.clientUnits[unit] = slice
	f.setPopulatedLocked(dir, notify)
	f.notifyLocked()
}

// runProcs puts processes (pid → comm) in a placed unit: its cgroup.procs lists them and /proc has their comm.
func (f *fakeHost) runProcs(slice, unit string, procs map[int]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, pid := range slices.Sorted(maps.Keys(procs)) {
		p := strconv.Itoa(pid)
		b.WriteString(p + "\n")
		f.proc[p+"/comm"] = []byte(procs[pid] + "\n")
		f.proc[p+"/cgroup"] = []byte("0::" + sliceCgroup(slice) + "/" + unit + "\n")
		f.proc[p+"/stat"] = []byte(statLine(pid, procs[pid], 7000+int64(pid)))
	}
	f.cg[slicePath(slice)+"/"+unit+"/cgroup.procs"] = []byte(b.String())
	f.notifyLocked()
}

// clientStateLocked is a placed client unit's ActiveState: active, or its state while a stopPending job runs.
func (f *fakeHost) clientStateLocked(unit string) string {
	if s, ok := f.stopping[unit]; ok {
		return s
	}
	return "active"
}

// listUnit makes ListUnits show a unit with no cgroup in this tree, in state active or failed (a run unit).
func (f *fakeHost) listUnit(name, activeState string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listedOnly[name] = activeState
	f.notifyLocked()
}

// unitExits is the payload's unit ending: its cgroup goes, and the slice is empty once no unit is left.
func (f *fakeHost) unitExits(slice, unit string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := slicePath(slice)
	f.removeDirLocked(dir + "/" + unit)
	if f.dirs[dir] {
		f.setPopulatedLocked(dir, true)
	}
	// A pending stop job of the unit ends with it.
	for _, ch := range f.stopJobs[unit] {
		go func() {
			select {
			case ch <- "done":
			case <-f.dead:
			}
		}()
	}
	delete(f.stopJobs, unit)
	delete(f.stopping, unit)
	f.notifyLocked()
}

// unitExitsUnseen is unitExits whose cgroup.events watch notification is lost (like growMemEventsUnseen): the
// unit cgroup disappears and populated becomes 0 without firing the slice's cgroup.events watch.
func (f *fakeHost) unitExitsUnseen(slice, unit string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := slicePath(slice)
	f.removeDirLocked(dir + "/" + unit)
	if f.dirs[dir] {
		f.setPopulatedLocked(dir, false)
	}
	f.notifyLocked()
}

// hintCgroupEvents delivers a population hint even if the old directory's watch was lost.
func (f *fakeHost) hintCgroupEvents(slice string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watcher.sendLocked(daemon.CgroupEvent{Path: slicePath(slice) + "/cgroup.events"})
}

// removeSlice is a slice that disappears behind the daemon's back (an operator, a manager hiccup): the unit and
// its directory go, and its watchers see the removal.
func (f *fakeHost) removeSlice(slice string) {
	f.removeSliceWithNotification(slice, true)
}

// removeSliceUnseen drops the removal notification so the reader must check identity itself.
func (f *fakeHost) removeSliceUnseen(slice string) {
	f.removeSliceWithNotification(slice, false)
}

func (f *fakeHost) removeSliceWithNotification(slice string, notify bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.units, slice)
	f.removeDirWithNotificationLocked(slicePath(slice), notify)
	f.notifyLocked()
}

// createSlice seeds a previously configured lease slice with swap disabled (S-3e, S-4 variant).
func (f *fakeHost) createSlice(slice string, cpuWeight, memHigh, memMax uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := fakeUnit{cpuWeight: cpuWeight, memHigh: memHigh, memMax: memMax, memSwapMax: 0}
	f.units[slice] = &u
	f.writeLimitsLocked(f.mkSliceLocked(slice), u)
	f.notifyLocked()
}

// setMemoryHigh models an existing slice configured by an older daemon.
func (f *fakeHost) setMemoryHigh(slice string, limit uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.units[slice]
	u.memHigh = limit
	f.writeLimitsLocked(slicePath(slice), *u)
}

func (f *fakeHost) setUsage(slice string, u usage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeUsageLocked(slicePath(slice), u)
}

func (f *fakeHost) setUnreadable(slice, file string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unreadable[slicePath(slice)+"/"+file] = true
}

func (f *fakeHost) omitUnitFromList(slice string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.omitFromList[slice] = true
}

// gateCgroupRead pauses the next open of path without blocking other host reads or changes.
func (f *fakeHost) gateCgroupRead(path string) *cgroupReadGate {
	return f.gateCgroupOpen(path, nil)
}

func (f *fakeHost) gateCgroupOpen(path string, err error) *cgroupReadGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	gate := &cgroupReadGate{path: path, entered: make(chan struct{}), resume: make(chan struct{}), err: err}
	f.readGate = gate
	return gate
}

// gateLastCgroupRead pauses the first inspection of the last unvisited file,
// independent of the order in which recovery or periodic inspection visits leases.
func (f *fakeHost) gateLastCgroupRead(paths map[string]bool) *cgroupReadGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	gate := &cgroupReadGate{remaining: paths, entered: make(chan struct{}), resume: make(chan struct{})}
	f.readGate = gate
	return gate
}

// gateLastCgroupReadWhen is gateLastCgroupRead, except that a file counts as visited only while when() holds.
// A test uses it to skip earlier phases that read the same files (when must not call a host port).
func (f *fakeHost) gateLastCgroupReadWhen(paths map[string]bool, when func() bool) *cgroupReadGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	gate := &cgroupReadGate{remaining: paths, when: when, entered: make(chan struct{}), resume: make(chan struct{})}
	f.readGate = gate
	return gate
}

func (g *cgroupReadGate) reached(path string) bool {
	if g.remaining == nil {
		if g.path != path {
			return false
		}
		g.hit = path
		return true
	}
	if !g.remaining[path] || (g.when != nil && !g.when()) {
		return false
	}
	delete(g.remaining, path)
	if len(g.remaining) > 0 {
		return false
	}
	g.hit = path
	return true
}

// setCaller sets the cgroup that /proc/<test pid>/cgroup reports. Every request the test process sends,
// hostres exec's confirm included, comes from that pid (SO_PEERCRED), so this is where "the caller" sits.
func (f *fakeHost) setCaller(cgroup string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCallerLocked(cgroup)
}

func (f *fakeHost) setCallerLocked(cgroup string) {
	f.proc[strconv.Itoa(selfPID)+"/cgroup"] = []byte("0::" + cgroup + "\n")
	f.proc[strconv.Itoa(selfPID)+"/stat"] = []byte(statLine(selfPID, "acceptance", selfTicks))
}

// reboot: a new boot id, no units and no slices left, the pending timers gone (fakeClock.Reboot).
func (f *fakeHost) reboot(bootID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bootLocked(bootID)
	f.notifyLocked()
}

func (f *fakeHost) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
	f.notifyLocked()
}

func (f *fakeHost) isDown() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.down
}

func (f *fakeHost) setPlan(unit string, p jobPlan) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plans[unit] = p
}

// queuePlan gives the next lease-slice starts without a plan by name these plans, in order (a lease id is not
// known before its preparation starts). Later starts of the same unit get the zero plan again.
func (f *fakeHost) queuePlan(p ...jobPlan) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = append(f.next, p...)
}

func isLeaseSlice(name string) bool {
	return strings.HasPrefix(name, "res-") && strings.Contains(name, "-L") && strings.HasSuffix(name, ".slice")
}

// setPid makes pid a live process with these start ticks (PidWatcher, /proc/<pid>/stat).
func (f *fakeHost) setPid(pid int, ticks int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pids[pid] = ticks
	f.proc[strconv.Itoa(pid)+"/stat"] = []byte(statLine(pid, "hostres", ticks))
}

// skewKernelLimits rewrites the kernel's limit files of the slice while the unit keeps the limits D-Bus
// reports: the configured-versus-effective gap systemd cannot see.
func (f *fakeHost) skewKernelLimits(slice string, u fakeUnit) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeLimitsLocked(slicePath(slice), u)
	f.notifyLocked()
}

// setKernelLimitsStuck controls whether SetUnitProperties updates the kernel files.
func (f *fakeHost) setKernelLimitsStuck(slice string, stuck bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kernelStuck == nil {
		f.kernelStuck = map[string]bool{}
	}
	f.kernelStuck[slice] = stuck
}

func (f *fakeHost) cgroupFile(slice, file string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.TrimSpace(string(f.cg[slicePath(slice)+"/"+file]))
}

func (f *fakeHost) setFailSet(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failSet = v
}

// growMemEventsUnseen is memory.events growing while the notifier loses the event (an inotify queue overflow):
// the files change and no watch fires. overflow() then tells the daemon that events were lost.
func (f *fakeHost) growMemEventsUnseen(slice string, high, max, oomKill, currentBytes int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := slicePath(slice)
	f.cg[dir+"/memory.events"] = fmt.Appendf(nil, "low 0\nhigh %d\nmax %d\noom %d\noom_kill %d\noom_group_kill 0\n", high, max, oomKill, oomKill)
	f.cg[dir+"/memory.current"] = fmt.Appendf(nil, "%d\n", currentBytes)
	f.notifyLocked()
}

// overflow signals the running daemon's notifier Rescan channel: IN_Q_OVERFLOW, events were lost.
func (f *fakeHost) overflow() {
	f.mu.Lock()
	w := f.watcher
	f.mu.Unlock()
	select {
	case w.rescan <- struct{}{}:
	default: // one pending signal is enough
	}
}

func (f *fakeHost) setFailStop(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failStop = v
}

func (f *fakeHost) unitProps(slice string) (fakeUnit, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.units[slice]
	if !ok {
		return fakeUnit{}, false
	}
	return *u, true
}

// mark returns the current ledger position: calls and reads recorded later have a larger seq.
func (f *fakeHost) mark() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	return f.seq
}

// callsSince returns copies of the Systemd calls after mark that match op and unit ("" = any).
func (f *fakeHost) callsSince(mark uint64, op, unit string) []sdCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sdCall
	for _, c := range f.calls {
		if c.seq > mark && (op == "" || c.op == op) && (unit == "" || c.unit == unit) {
			out = append(out, *c)
		}
	}
	return out
}

// awaitCall blocks until a Systemd call after mark matches op and unit (and has returned, if returned). It
// waits on the ledger's change channel, never on real time; livenessLimit only turns a hang into a failure.
func (f *fakeHost) awaitCall(t testing.TB, mark uint64, op, unit string, returned bool) sdCall {
	t.Helper()
	return f.awaitCallWhere(t, mark, op+"("+unit+")", func(c sdCall) bool {
		return c.op == op && (unit == "" || c.unit == unit) && (!returned || c.done)
	})
}

// awaitStopped waits for a StopUnit of unit after mark that succeeded.
func (f *fakeHost) awaitStopped(t testing.TB, mark uint64, unit string) sdCall {
	t.Helper()
	return f.awaitCallWhere(t, mark, "successful StopUnit("+unit+")", func(c sdCall) bool {
		return c.op == "StopUnit" && c.unit == unit && c.done && c.err == nil
	})
}

func (f *fakeHost) awaitCallWhere(t testing.TB, mark uint64, what string, pred func(sdCall) bool) sdCall {
	t.Helper()
	limit := time.NewTimer(livenessLimit)
	defer limit.Stop()
	for {
		f.mu.Lock()
		for _, c := range f.calls {
			if c.seq > mark && pred(*c) {
				out := *c
				f.mu.Unlock()
				return out
			}
		}
		ch := f.changed
		f.mu.Unlock()
		select {
		case <-ch:
		case <-limit.C:
			t.Fatalf("no %s after ledger mark %d within %v", what, mark, livenessLimit)
		}
	}
}

// cgReadsSince returns the CgroupFS paths opened after mark that contain sub.
func (f *fakeHost) cgReadsSince(mark uint64, sub string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.cgReads {
		if r.seq > mark && strings.Contains(r.path, sub) {
			out = append(out, r.path)
		}
	}
	return out
}

func (f *fakeHost) countProcReads(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.procReads {
		if p == path {
			n++
		}
	}
	return n
}

// ---- Systemd ----

type fakeSystemd struct{ f *fakeHost }

var _ daemon.Systemd = fakeSystemd{}

// begin records the call and returns the error it fails with at once: errDBusDown while the bus is down, or
// the ctx's error when the ctx has already ended. The real adapter (go-systemd) fails an expired context at
// once too; every blocking point below also returns when the ctx ends (review 0010 R6-11).
func (s fakeSystemd) begin(ctx context.Context, op, unit string, props []daemon.UnitProperty) (*sdCall, error) {
	f := s.f
	f.guard("Systemd." + op + " " + unit)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	c := &sdCall{op: op, unit: unit, at: f.clk.Boot(), seq: f.seq, props: map[string]any{}}
	for _, p := range props {
		c.props[p.Name] = p.Value
	}
	f.calls = append(f.calls, c)
	f.notifyLocked()
	if f.down {
		return c, errDBusDown
	}
	return c, ctx.Err()
}

func (s fakeSystemd) end(c *sdCall, err error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.seq++
	c.done, c.doneSeq, c.err = true, s.f.seq, err
	s.f.notifyLocked()
}

// applyLocked sets the properties the daemon manages; each must be a uint64 (D-Bus type "t").
func (s fakeSystemd) applyLocked(u *fakeUnit, props map[string]any) {
	for name, v := range props {
		var dst *uint64
		switch name {
		case "CPUWeight":
			dst = &u.cpuWeight
		case "MemoryHigh":
			dst = &u.memHigh
		case "MemoryMax":
			dst = &u.memMax
		case "MemorySwapMax":
			dst = &u.memSwapMax
		default:
			continue
		}
		n, ok := v.(uint64)
		if !ok {
			if !s.f.finished.Load() {
				s.f.t.Errorf("Systemd property %s = %v has Go type %T, want uint64 (D-Bus \"t\")", name, v, v)
			}
			continue
		}
		*dst = n
	}
}

func (s fakeSystemd) deliver(ch chan<- string, result string, after time.Duration) {
	if ch == nil {
		return
	}
	f := s.f
	var due <-chan struct{}
	if after > 0 {
		due = f.clk.TimerAt(f.clk.Boot() + after).C()
	}
	go func() {
		if due != nil {
			select {
			case <-due:
			case <-f.dead:
				return
			}
		}
		select {
		case ch <- result:
		case <-f.dead:
		}
	}()
}

func (s fakeSystemd) StartTransientUnit(ctx context.Context, name, mode string, props []daemon.UnitProperty, ch chan<- string) (int, error) {
	c, err := s.begin(ctx, "StartTransientUnit", name, props)
	f := s.f
	if err != nil {
		s.end(c, err)
		return 0, err
	}
	f.mu.Lock()
	plan, ok := f.plans[name]
	if !ok && isLeaseSlice(name) && len(f.next) > 0 {
		plan, f.next = f.next[0], f.next[1:]
		if plan.inspectGate != nil || plan.inspectReply != nil || plan.stopGate != nil || plan.stopJobGate != nil {
			f.plans[name] = jobPlan{
				inspectGate: plan.inspectGate, inspectReply: plan.inspectReply,
				stopGate: plan.stopGate, stopJobGate: plan.stopJobGate,
			}
		}
	}
	f.mu.Unlock()
	if plan.gate != nil {
		select {
		case <-plan.gate:
		case <-ctx.Done():
			s.end(c, ctx.Err())
			return 0, ctx.Err()
		case <-f.dead:
			s.end(c, errDBusDown)
			return 0, errDBusDown
		}
	}
	if plan.refuse {
		err := errors.New("org.freedesktop.systemd1.UnitFailed: fake refusal")
		s.end(c, err)
		return 0, err
	}
	f.mu.Lock()
	if f.down {
		f.mu.Unlock()
		s.end(c, errDBusDown)
		return 0, errDBusDown
	}
	if _, exists := f.units[name]; exists {
		f.mu.Unlock()
		err := fmt.Errorf("%w: unit %s already exists", daemon.ErrUnitExists, name)
		s.end(c, err)
		return 0, err
	}
	if !plan.noUnit {
		u := &fakeUnit{cpuWeight: 100, memHigh: unset, memMax: unset, memSwapMax: unset}
		if !plan.wrongProps {
			s.applyLocked(u, c.props)
		}
		f.units[name] = u
		if strings.HasSuffix(name, ".slice") {
			f.writeLimitsLocked(f.mkSliceLocked(name), *u)
		}
	}
	f.jobSeq++
	job := f.jobSeq
	f.notifyLocked()
	f.mu.Unlock()
	if plan.loseReply {
		select {
		case <-ctx.Done():
			s.end(c, ctx.Err())
			return 0, ctx.Err()
		case <-f.dead:
			s.end(c, errDBusDown)
			return 0, errDBusDown
		}
	}
	result := "done"
	if plan.noUnit {
		result = "failed"
	}
	if !plan.hang {
		s.deliver(ch, result, plan.holdJob)
	}
	s.end(c, nil)
	return job, nil
}

func (s fakeSystemd) StopUnit(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	c, err := s.begin(ctx, "StopUnit", name, nil)
	f := s.f
	if err != nil {
		s.end(c, err)
		return 0, err
	}
	f.mu.Lock()
	plan := f.plans[name]
	stopGate := plan.stopGate
	f.mu.Unlock()
	if stopGate != nil {
		select {
		case <-stopGate:
		case <-ctx.Done():
			s.end(c, ctx.Err())
			return 0, ctx.Err()
		case <-f.dead:
			s.end(c, errDBusDown)
			return 0, errDBusDown
		}
	}
	f.mu.Lock()
	if f.failStop {
		f.mu.Unlock()
		err := errors.New("org.freedesktop.DBus.Error.Timeout: fake StopUnit failure")
		s.end(c, err)
		return 0, err
	}
	if slice, ok := f.clientUnits[name]; ok && f.dirs[slicePath(slice)+"/"+name] && plan.stopPending != "" {
		// A stop job that outlives the call: the unit keeps its processes until unitExits ends the job.
		f.stopping[name] = plan.stopPending
		if ch != nil {
			f.stopJobs[name] = append(f.stopJobs[name], ch)
		}
		f.jobSeq++
		job := f.jobSeq
		f.notifyLocked()
		f.mu.Unlock()
		s.end(c, nil)
		return job, nil
	}
	if slice, ok := f.clientUnits[name]; ok && f.dirs[slicePath(slice)+"/"+name] {
		// Stopping a client's unit ends its processes: its cgroup goes, as with unitExits.
		dir := slicePath(slice)
		delete(f.clientUnits, name)
		f.removeDirLocked(dir + "/" + name)
		if f.dirs[dir] {
			f.setPopulatedLocked(dir, true)
		}
		f.jobSeq++
		job := f.jobSeq
		f.notifyLocked()
		f.mu.Unlock()
		s.deliver(ch, "done", 0)
		s.end(c, nil)
		return job, nil
	}
	if _, ok := f.units[name]; !ok {
		f.mu.Unlock()
		err := errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name)
		s.end(c, err)
		return 0, err
	}
	dir := slicePath(name)
	if dir != "" && f.populatedLocked(dir) {
		f.mu.Unlock()
		if !f.finished.Load() {
			f.t.Errorf("StopUnit(%s) on a populated slice: hostres stops only a draining lease's units, never a populated slice (INV-8, S-16)", name)
		}
		err := errors.New("refused by the test: populated slice")
		s.end(c, err)
		return 0, err
	}
	delete(f.units, name)
	if dir != "" {
		f.removeDirLocked(dir)
	}
	f.jobSeq++
	job := f.jobSeq
	f.notifyLocked()
	f.mu.Unlock()
	if plan.stopJobGate != nil {
		go func() {
			select {
			case <-plan.stopJobGate:
				s.deliver(ch, "done", 0)
			case <-ctx.Done():
			case <-f.dead:
			}
		}()
	} else {
		s.deliver(ch, "done", 0)
	}
	s.end(c, nil)
	return job, nil
}

func (s fakeSystemd) SetUnitProperties(ctx context.Context, name string, runtime bool, props ...daemon.UnitProperty) error {
	c, err := s.begin(ctx, "SetUnitProperties", name, props)
	f := s.f
	if err != nil {
		s.end(c, err)
		return err
	}
	if err := s.holdInspection(ctx, name); err != nil {
		s.end(c, err)
		return err
	}
	f.mu.Lock()
	u, ok := f.units[name]
	switch {
	case f.failSet:
		err = errors.New("org.freedesktop.DBus.Error.Timeout: fake SetUnitProperties failure")
	case !ok:
		err = errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name)
	default:
		s.applyLocked(u, c.props)
		if dir := slicePath(name); f.dirs[dir] && !f.kernelStuck[name] {
			f.writeLimitsLocked(dir, *u)
		}
		if plan := f.plans[name]; plan.inspectReplyAfterSet != nil {
			plan.inspectReply = plan.inspectReplyAfterSet
			f.plans[name] = plan
		}
	}
	f.notifyLocked()
	f.mu.Unlock()
	s.end(c, err)
	return err
}

// GetUnitProperties answers like systemd for a unit that is not loaded: LoadState "not-found", ActiveState
// "inactive", no error.
func (s fakeSystemd) GetUnitProperties(ctx context.Context, name string) (map[string]any, error) {
	c, err := s.begin(ctx, "GetUnitProperties", name, nil)
	f := s.f
	if err != nil {
		s.end(c, err)
		return nil, err
	}
	if err := s.holdInspection(ctx, name); err != nil {
		s.end(c, err)
		return nil, err
	}
	f.mu.Lock()
	u, ok := f.units[name]
	out := map[string]any{"Id": name, "LoadState": "not-found", "ActiveState": "inactive", "SubState": "dead"}
	if ok {
		out = map[string]any{"Id": name, "LoadState": "loaded", "ActiveState": "active", "SubState": "active",
			"CPUWeight": u.cpuWeight, "MemoryHigh": u.memHigh, "MemoryMax": u.memMax, "MemorySwapMax": u.memSwapMax}
		if p := slicePath(name); p != "" {
			out["ControlGroup"] = cgRoot + "/" + p
		}
	} else if slice, placed := f.clientUnits[name]; placed && f.dirs[slicePath(slice)+"/"+name] {
		state := f.clientStateLocked(name)
		out = map[string]any{"Id": name, "LoadState": "loaded", "ActiveState": state, "SubState": state,
			"Slice": slice, "ControlGroup": cgRoot + "/" + slicePath(slice) + "/" + name}
	}
	plan := f.plans[name]
	gate := plan.inspectReply
	if gate != nil {
		plan.inspectReply = nil
		f.plans[name] = plan
	}
	f.mu.Unlock()
	if gate != nil {
		gate.captured <- name
		select {
		case <-gate.resume:
		case <-ctx.Done():
			s.end(c, ctx.Err())
			return nil, ctx.Err()
		case <-f.dead:
			s.end(c, errDBusDown)
			return nil, errDBusDown
		}
	}
	s.end(c, nil)
	return out, nil
}

func (s fakeSystemd) ListUnits(ctx context.Context) ([]daemon.UnitStatus, error) {
	c, err := s.begin(ctx, "ListUnits", "", nil)
	f := s.f
	if err != nil {
		s.end(c, err)
		return nil, err
	}
	f.mu.Lock()
	state := map[string]string{}
	for n := range f.units {
		if !f.omitFromList[n] {
			state[n] = "active"
		}
	}
	for n := range f.clientUnits {
		state[n] = f.clientStateLocked(n)
	}
	maps.Copy(state, f.listedOnly)
	f.mu.Unlock()
	out := make([]daemon.UnitStatus, 0, len(state))
	for _, n := range slices.Sorted(maps.Keys(state)) {
		out = append(out, daemon.UnitStatus{Name: n, LoadState: "loaded", ActiveState: state[n]})
	}
	s.end(c, nil)
	return out, nil
}

// ResetFailedUnit forgets a failed unit; for any other unit it fails as systemd does.
func (s fakeSystemd) ResetFailedUnit(ctx context.Context, name string) error {
	c, err := s.begin(ctx, "ResetFailedUnit", name, nil)
	if err != nil {
		s.end(c, err)
		return err
	}
	f := s.f
	f.mu.Lock()
	if f.listedOnly[name] == "failed" {
		delete(f.listedOnly, name)
	} else {
		err = errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name)
	}
	f.notifyLocked()
	f.mu.Unlock()
	s.end(c, err)
	return err
}

// ---- CgroupFS and its notifier ----

type cgroupFS struct{ f *fakeHost }

func (c cgroupFS) Open(name string) (fs.File, error) {
	return c.open(name, true)
}

func (c cgroupFS) Stat(name string) (fs.FileInfo, error) {
	f, err := c.open(name, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Stat()
}

func (c cgroupFS) open(name string, listable bool) (fs.File, error) {
	f := c.f
	f.mu.Lock()
	f.seq++
	f.cgReads = append(f.cgReads, cgRead{path: name, at: f.clk.Boot(), seq: f.seq})
	if f.unreadable[name] {
		f.mu.Unlock()
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	m := fstest.MapFS{}
	isDir := f.dirs[name] || name == "."
	if data, ok := f.cg[name]; ok {
		m[name] = &fstest.MapFile{Data: bytes.Clone(data), Mode: 0o444}
	} else if isDir {
		if name != "." {
			m[name] = &fstest.MapFile{Mode: fs.ModeDir | 0o755, Sys: &syscall.Stat_t{Dev: 1, Ino: f.dirInodes[name]}}
		}
		if listable {
			for dir := range f.dirs {
				if path.Dir(dir) == name {
					m[dir] = &fstest.MapFile{Mode: fs.ModeDir | 0o755, Sys: &syscall.Stat_t{Dev: 1, Ino: f.dirInodes[dir]}}
				}
			}
			for file := range f.cg {
				if path.Dir(file) == name {
					m[file] = &fstest.MapFile{Mode: 0o444}
				}
			}
		}
	}
	gate := f.readGate
	if gate != nil && gate.reached(name) {
		f.readGate = nil
		gate.writer = onStack(writerLoopFn) || onStack(storeWriteFn)
		close(gate.entered)
	} else {
		gate = nil
	}
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate.resume:
		case <-f.dead:
			return nil, fs.ErrClosed
		}
		if gate.err != nil {
			return nil, &fs.PathError{Op: "open", Path: name, Err: gate.err}
		}
	}
	file, err := m.Open(name)
	if err != nil {
		return nil, err
	}
	if probe := f.clk.recoveryProbe.Load(); probe != nil && isDir {
		if isLeaseSlice(path.Base(name)) {
			probe.recordIdentity(name)
		}
		if dir, ok := file.(fs.ReadDirFile); ok && listable {
			return recoveryDir{ReadDirFile: dir, probe: probe}, nil
		}
	}
	return file, nil
}

// fakeWatcher is the inotify notifier on CgroupFS. A watched file that changes gives an event; a removed
// directory gives a Removed event for every watched path under it, and those watches end.
type fakeWatcher struct {
	f      *fakeHost
	ch     chan daemon.CgroupEvent
	rescan chan struct{}   // the optional overflow signal (the step-4 fake watcher); buffered 1
	paths  map[string]bool // guarded by f.mu
}

var _ daemon.CgroupWatcher = (*fakeWatcher)(nil)

// newWatcher gives the next daemon start its own notifier (the previous daemon's watches died with it).
func (f *fakeHost) newWatcher() *fakeWatcher {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := &fakeWatcher{f: f, ch: make(chan daemon.CgroupEvent, 4096), rescan: make(chan struct{}, 1), paths: map[string]bool{}}
	f.watcher = w
	return w
}

func (w *fakeWatcher) Add(path string) error {
	w.f.guard("CgroupWatcher.Add " + path)
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	if _, ok := w.f.cg[path]; !ok && !w.f.dirs[path] {
		return &fs.PathError{Op: "inotify_add_watch", Path: path, Err: fs.ErrNotExist}
	}
	w.paths[path] = true
	return nil
}

func (w *fakeWatcher) Remove(path string) error {
	w.f.guard("CgroupWatcher.Remove " + path)
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	delete(w.paths, path)
	return nil
}

func (w *fakeWatcher) Events() <-chan daemon.CgroupEvent { return w.ch }

// Rescan is the optional overflow signal (the step-4 fake watcher): a receive means watch events were lost.
func (w *fakeWatcher) Rescan() <-chan struct{} { return w.rescan }

func (w *fakeWatcher) sendLocked(ev daemon.CgroupEvent) {
	select {
	case w.ch <- ev:
	default:
		if !w.f.finished.Load() {
			w.f.t.Errorf("the daemon does not drain its cgroup notifier (4096 events pending)")
		}
	}
}

// ---- ProcFS ----

type procFS struct{ f *fakeHost }

var _ fs.ReadLinkFS = procFS{}

// snapshot records the access and returns a copy of /proc, or EACCES for a path another uid hides.
func (p procFS) snapshot(op, name string) (fstest.MapFS, error) {
	f := p.f
	meminfo := op == "open" && name == "meminfo"
	pinned := op == "open" && name == strconv.Itoa(selfPID)+"/cgroup" && onStack(pinnedReadFn)
	if !meminfo && !pinned {
		f.guard("ProcFS." + op + " " + name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if meminfo && (onStack(writerLoopFn) || onStack(storeWriteFn)) {
		f.writerMemReads++
	}
	f.procReads = append(f.procReads, name)
	for d := range f.procDenied {
		if name == d || strings.HasPrefix(name, d+"/") {
			return nil, &fs.PathError{Op: op, Path: name, Err: fs.ErrPermission}
		}
	}
	m := fstest.MapFS{}
	for k, d := range f.proc {
		m[k] = &fstest.MapFile{Data: bytes.Clone(d), Mode: 0o444}
	}
	for k, target := range f.procLinks {
		m[k] = &fstest.MapFile{Data: []byte(target), Mode: fs.ModeSymlink | 0o700}
	}
	return m, nil
}

func (p procFS) Open(name string) (fs.File, error) {
	m, err := p.snapshot("open", name)
	if err != nil {
		return nil, err
	}
	// ProcFS.snapshot already captured the bytes the open will return.
	p.f.mu.Lock()
	gate := p.f.placementGate
	if gate != nil && gate.path == name {
		p.f.placementGate = nil
		gate.writer = onStack(writerLoopFn) || onStack(storeWriteFn)
		gate.pinned = onStack(pinnedReadFn)
		close(gate.entered)
	} else {
		gate = nil
	}
	p.f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate.resume:
		case <-p.f.dead:
			return nil, fs.ErrClosed
		}
	}
	return m.Open(name)
}

// ReadLink and Lstat make the fd links of /proc/<pid>/fd readable (fs.ReadLink), as os.DirFS("/proc") does.
func (p procFS) ReadLink(name string) (string, error) {
	m, err := p.snapshot("readlink", name)
	if err != nil {
		return "", err
	}
	return m.ReadLink(name)
}

func (p procFS) Lstat(name string) (fs.FileInfo, error) {
	m, err := p.snapshot("lstat", name)
	if err != nil {
		return nil, err
	}
	return m.Lstat(name)
}

// ---- PidWatcher ----

type fakePidWatcher struct{ f *fakeHost }

var _ daemon.PidWatcher = fakePidWatcher{}

// Open succeeds for a live process whose start ticks match; its channel is never closed (no peer exits here)
// and its release holds nothing.
func (p fakePidWatcher) Open(pid int, startTicks int64) (<-chan struct{}, func(), error) {
	f := p.f
	f.guard(fmt.Sprintf("PidWatcher.Open %d", pid))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pidCalls++
	if ticks, ok := f.pids[pid]; !ok || ticks != startTicks {
		return nil, nil, fmt.Errorf("pid %d: no process with start ticks %d", pid, startTicks)
	}
	return make(chan struct{}), func() {}, nil
}

// Failed never fires: the poller does not fail here.
func (p fakePidWatcher) Failed() <-chan error { return nil }
