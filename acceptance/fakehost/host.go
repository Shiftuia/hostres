// Package fakehost is the one fake host of the acceptance suites: the host ports of daemon.Options for cgroup
// mode. Systemd is the user manager over D-Bus, CgroupFS its cgroup directory with an inotify-like notifier,
// ProcFS is /proc, and PidWatcher is the pidfd poller. One Host holds the state they share: a unit started over
// the fake D-Bus gets a cgroup directory, a payload placed in a slice makes it populated, and a removed slice
// tells its watchers.
//
// The cgroup tree lives in memory. A host made by NewOnDisk also mirrors it into a real directory, so a suite
// can run the real inotify adapter and os.DirFS over it instead of CgroupFS and NewWatcher.
//
// The seam rule (S-15): inside Store.Write only cgroupfs, /proc/meminfo and the pinned peer's cgroup may be
// read. Every other port call made there is a violation, which the fake finds from its caller's stack.
package fakehost

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/internal/livewait"
)

const (
	CgRoot    = "/user.slice/user-1000.slice/user@1000.service" // daemon.Options.CgroupRoot in every suite
	AppSlice  = CgRoot + "/app.slice/acceptance-test.service"   // where the test process sits unless a test moves it
	BootID1   = "6a1c2f60-2b1e-4c5f-9a3d-1f2e3d4c5b6a"
	BootID2   = "9b8c7d6e-5f4a-4b3c-8d2e-1f0a9b8c7d6e"
	MgrPID    = 1201 // the user manager (systemd --user) in init.scope
	MgrTicks  = 4400 // its start time, field 22 of /proc/<pid>/stat
	SelfTicks = 9100 // the test process's start time as the fake /proc reports it

	modulePath   = "github.com/Shiftuia/hostres"
	StoreWriteFn = modulePath + "/store.(*Store).Write"
	WriterLoopFn = modulePath + "/daemon.(*Daemon).writerLoop"
	PinnedReadFn = modulePath + "/daemon.(*peerPin).readCgroup"
)

// SelfPID is the test process: every request a suite sends comes from it (SO_PEERCRED).
var SelfPID = os.Getpid()

// ErrDBusDown is what every Systemd call fails with while the bus is down.
var ErrDBusDown = errors.New("org.freedesktop.DBus.Error.NoReply: fake D-Bus is down")

// livenessLimit only turns a hang into a failure; no outcome depends on it.
var livenessLimit = livewait.Limit()

// Host is the fake host. Its zero value is not usable; make one with New or NewOnDisk.
type Host struct {
	t   testing.TB
	clk clock.Clock

	finished atomic.Bool   // the test has ended: record, never report
	dead     chan struct{} // closed by Finish: every blocked fake call returns

	// The on-disk mirror (NewOnDisk): dir holds the tree, stage is on the same filesystem so a directory or
	// file is built there and renamed into place.
	dir, stage string
	trashN     int

	mu         sync.Mutex
	changed    chan struct{}
	seq        uint64
	selfTest   bool     // record violations without failing the test
	violations []string // port calls made inside a write transaction

	// Systemd
	units        map[string]*Unit
	omitFromList map[string]bool // ListUnits can omit a unit whose cgroup still exists
	down         bool            // every call fails with ErrDBusDown
	failStop     bool
	failSet      bool
	failKill     bool
	kernelStuck  map[string]bool    // SetUnitProperties updates D-Bus but never the kernel's limit files
	plans        map[string]JobPlan // by unit name
	next         []JobPlan          // for the next lease-slice starts that have no plan by name, in order
	jobSeq       int
	calls        []*Call
	clientUnits  map[string]string // unit a client placed with Slice= → that slice; StopUnit ends it (S-16)
	listedOnly   map[string]string // units that only ListUnits shows, by ActiveState (failed run units)
	stopping     map[string]string // client unit → its ActiveState while a stopPending job runs
	leftover     map[string]string // client unit → inactive or failed while its cgroup still holds processes
	stopJobs     map[string][]chan<- string
	clients      ClientUnits

	// CgroupFS (paths relative to the user manager's cgroup directory)
	cg         map[string][]byte
	dirs       map[string]bool
	dirInodes  map[string]uint64
	nextInode  uint64
	unreadable map[string]bool
	cgReads    []CgRead
	watcher    *Watcher // the running daemon's (NewWatcher)
	readGate   *ReadGate

	// ProcFS
	proc           map[string][]byte
	procLinks      map[string]string // symlinks: <pid>/fd/<n> → target
	procDenied     map[string]bool   // paths (and everything under them) another uid's process hides: EACCES
	procReads      []string
	writerMemReads int
	procGate       *ReadGate // delays one open of one /proc path
	realProc       bool      // fall back to the real /proc for <pid>/{stat,status,comm,cmdline}

	// PidWatcher
	pids       map[int]int64 // live processes: pid → start ticks
	pidCalls   int
	pidChans   map[int][]chan struct{}
	pidOpens   []PidOpen
	pidHandles []*pidHandle
	pidFailed  chan error
}

// ClientUnits lets a suite that runs real client processes answer for their units: Stop stops one the way the
// user manager does (done closes once its processes are gone) and State is its ActiveState. ok is false for a
// unit the suite does not run.
type ClientUnits struct {
	Stop  func(unit string) (done <-chan struct{}, ok bool)
	State func(unit string) (state string, ok bool)
}

// New returns a freshly booted host with its cgroup tree in memory. clk stamps the call ledger and times
// delayed job results.
func New(t testing.TB, clk clock.Clock) *Host {
	f := &Host{t: t, clk: clk, dead: make(chan struct{}), changed: make(chan struct{}),
		plans: map[string]JobPlan{}, unreadable: map[string]bool{}, pidFailed: make(chan error, 1)}
	f.bootLocked(BootID1)
	return f
}

// NewOnDisk is New with the cgroup tree mirrored into a temporary directory (Dir).
func NewOnDisk(t testing.TB, clk clock.Clock) *Host {
	base := t.TempDir()
	f := &Host{t: t, clk: clk, dead: make(chan struct{}), changed: make(chan struct{}),
		plans: map[string]JobPlan{}, unreadable: map[string]bool{}, pidFailed: make(chan error, 1),
		dir: filepath.Join(base, "cg"), stage: filepath.Join(base, "stage")}
	for _, d := range []string{f.dir, f.stage} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.bootLocked(BootID1)
	return f
}

// Dir is the directory of the on-disk mirror ("" for a host made by New).
func (f *Host) Dir() string { return f.dir }

// bootLocked lays out a freshly booted host: no unit, no slice, a user manager in init.scope, and the test
// process as the caller in app.slice.
func (f *Host) bootLocked(bootID string) {
	f.units = map[string]*Unit{}
	f.clientUnits, f.listedOnly = map[string]string{}, map[string]string{}
	f.stopping, f.stopJobs = map[string]string{}, map[string][]chan<- string{}
	f.leftover = map[string]string{}
	f.omitFromList = map[string]bool{}
	f.cg, f.dirs = map[string][]byte{}, map[string]bool{}
	f.dirInodes = map[string]uint64{}
	f.dirs["init.scope"], f.dirs["app.slice"] = true, true
	f.cg["init.scope/cgroup.procs"] = []byte(strconv.Itoa(MgrPID) + "\n")
	f.cg["cgroup.controllers"] = []byte("cpu memory pids\n") // delegated to the user manager
	f.cg["cgroup.subtree_control"] = []byte("cpu memory pids\n")
	f.proc = map[string][]byte{
		"sys/kernel/random/boot_id": []byte(bootID + "\n"),
		"meminfo": []byte("MemTotal:       47185920 kB\nMemFree:         1048576 kB\n" +
			"MemAvailable:   40960000 kB\nBuffers:          102400 kB\n"),
		"pressure/cpu":                   []byte("some avg10=1.50 avg60=1.00 avg300=0.50 total=123456\n"),
		"pressure/memory":                []byte("some avg10=0.25 avg60=0.10 avg300=0.05 total=6543\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=12\n"),
		strconv.Itoa(MgrPID) + "/stat":   []byte(StatLine(MgrPID, "systemd", MgrTicks)),
		strconv.Itoa(MgrPID) + "/cgroup": []byte("0::" + CgRoot + "/init.scope\n"),
	}
	f.procLinks, f.procDenied = map[string]string{}, map[string]bool{}
	f.setCallerLocked(AppSlice)
	f.pids = map[int]int64{MgrPID: MgrTicks, SelfPID: SelfTicks}
	f.pidChans = map[int][]chan struct{}{}
	f.mirrorAllLocked()
}

// StatLine renders /proc/<pid>/stat with starttime as field 22.
func StatLine(pid int, comm string, startTicks int64) string {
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

// SlicePath maps a slice unit name to its directory, as systemd nests slices by dash: res-work-L<hex>.slice is
// res.slice/res-work.slice/res-work-L<hex>.slice. It is "" for a name that is not a slice.
func SlicePath(name string) string {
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

// SliceCgroup is the slice's path in the cgroup namespace, as /proc/<pid>/cgroup shows it.
func SliceCgroup(slice string) string { return CgRoot + "/" + SlicePath(slice) }

// IsLeaseSlice reports whether name is a lease slice, res-<class>-L<hex>.slice.
func IsLeaseSlice(name string) bool {
	return strings.HasPrefix(name, "res-") && strings.Contains(name, "-L") && strings.HasSuffix(name, ".slice")
}

// OnStack reports whether the calling goroutine is inside function name, inlined frames included. A writer
// turn may sample a file before opening its SQL transaction.
func OnStack(name string) bool {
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

func (f *Host) notifyLocked() {
	close(f.changed)
	f.changed = make(chan struct{})
}

// Finish is registered with t.Cleanup after the suite's harness, so it runs before the daemon stops: blocked
// calls return, and nothing reports to t after the test has ended.
func (f *Host) Finish() {
	if f.finished.Swap(true) {
		return
	}
	close(f.dead)
}

// errorf reports a fault of the daemon under test unless the test has ended.
func (f *Host) errorf(format string, args ...any) {
	if !f.finished.Load() {
		f.t.Errorf(format, args...)
	}
}

// guard is the seam rule: op was called; inside a store write transaction that is a violation.
func (f *Host) guard(op string) {
	if !OnStack(StoreWriteFn) {
		return
	}
	f.mu.Lock()
	f.violations = append(f.violations, op)
	self := f.selfTest
	f.mu.Unlock()
	if !self {
		f.errorf("seam rule (S-15): %s was called inside a store write transaction", op)
	}
}

// SetSelfTest makes violations recorded only, not test failures, and clears the record when it ends.
func (f *Host) SetSelfTest(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.selfTest = on
	if !on {
		f.violations = nil
	}
}

// Violations returns the port calls made inside a write transaction so far.
func (f *Host) Violations() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.violations...)
}

// Reboot gives the host a new boot id, no units and no slices (the suite's clock reboots on its own).
func (f *Host) Reboot(bootID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bootLocked(bootID)
	f.notifyLocked()
}

func (f *Host) SetDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
	f.notifyLocked()
}

func (f *Host) IsDown() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.down
}

// SetClientUnits installs the suite's answers for the units of its real client processes.
func (f *Host) SetClientUnits(c ClientUnits) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clients = c
}

// UseRealProc makes ProcFS fall back to the real /proc for <pid>/{stat,status,comm,cmdline} of a pid the fake
// does not know, so real client processes can be verified.
func (f *Host) UseRealProc() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.realProc = true
}

// SetProc writes a /proc file; nil data removes it.
func (f *Host) SetProc(name string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if data == nil {
		delete(f.proc, name)
	} else {
		f.proc[name] = data
	}
	f.notifyLocked()
}

// SetCaller sets the cgroup that /proc/<test pid>/cgroup reports. Every request the test process sends comes
// from that pid (SO_PEERCRED), so this is where "the caller" sits.
func (f *Host) SetCaller(cgroup string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCallerLocked(cgroup)
}

func (f *Host) setCallerLocked(cgroup string) {
	f.proc[strconv.Itoa(SelfPID)+"/cgroup"] = []byte("0::" + cgroup + "\n")
	f.proc[strconv.Itoa(SelfPID)+"/stat"] = []byte(StatLine(SelfPID, "acceptance", SelfTicks))
}

// SetPid makes pid a live process with these start ticks (PidWatcher, /proc/<pid>/stat).
func (f *Host) SetPid(pid int, ticks int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pids[pid] = ticks
	f.proc[strconv.Itoa(pid)+"/stat"] = []byte(StatLine(pid, "hostres", ticks))
}

// ---- GPU holders, memory events, the user manager ----

// AddGPUHolder starts process pid (comm, in cgroup) holding /dev/dri/renderD128 on fd 5, with amdgpu fdinfo.
// otherUID makes its fd and fdinfo unreadable, as /proc shows another user's process.
func (f *Host) AddGPUHolder(pid int, comm, cgroup string, engineNs, vramKiB int64, otherUID bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strconv.Itoa(pid)
	f.proc[p+"/comm"] = []byte(comm + "\n")
	f.proc[p+"/cgroup"] = []byte("0::" + cgroup + "\n")
	f.proc[p+"/stat"] = []byte(StatLine(pid, comm, 5000+int64(pid)))
	f.procLinks[p+"/fd/0"] = "/dev/null"
	f.procLinks[p+"/fd/5"] = "/dev/dri/renderD128"
	f.proc[p+"/fdinfo/0"] = []byte("pos:\t0\nflags:\t02\nmnt_id:\t24\n")
	f.writeFdinfoLocked(pid, engineNs, vramKiB)
	if otherUID {
		f.procDenied[p+"/fd"], f.procDenied[p+"/fdinfo"] = true, true
	}
	f.notifyLocked()
}

func (f *Host) writeFdinfoLocked(pid int, engineNs, vramKiB int64) {
	f.proc[strconv.Itoa(pid)+"/fdinfo/5"] = fmt.Appendf(nil, "pos:\t0\nflags:\t02100002\nmnt_id:\t24\nino:\t1234\n"+
		"drm-driver:\tamdgpu\ndrm-client-id:\t17\ndrm-pdev:\t0000:03:00.0\ndrm-memory-vram:\t%d KiB\n"+
		"drm-memory-gtt:\t0 KiB\ndrm-engine-gfx:\t%d ns\n", vramKiB, engineNs)
}

// SetEngine moves the holder's engine time (fdinfo drm-engine-gfx).
func (f *Host) SetEngine(pid int, engineNs, vramKiB int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeFdinfoLocked(pid, engineNs, vramKiB)
}

// ExitProcess removes every /proc entry of pid; a pidfd already open on it stays open.
func (f *Host) ExitProcess(pid int) {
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

// RestartManager is user@1000.service restarting in the same boot: a manager process with another identity
// (pid and start ticks), and every unit and slice of the old one gone.
func (f *Host) RestartManager(pid int, ticks int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range f.units {
		delete(f.units, name)
	}
	f.removeDirLocked("res.slice", true)
	old := strconv.Itoa(MgrPID) + "/"
	for k := range f.proc {
		if strings.HasPrefix(k, old) {
			delete(f.proc, k)
		}
	}
	delete(f.pids, MgrPID)
	p := strconv.Itoa(pid)
	f.putLocked("init.scope/cgroup.procs", []byte(p+"\n"))
	f.proc[p+"/stat"] = []byte(StatLine(pid, "systemd", ticks))
	f.proc[p+"/cgroup"] = []byte("0::" + CgRoot + "/init.scope\n")
	f.pids[pid] = ticks
	f.notifyLocked()
}
