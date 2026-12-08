package acceptance_test

// A compact fake host. The cgroup tree is a real temp directory, so the daemon sees real inodes and the real
// inotify adapter delivers its changes. Systemd is a fake user manager that edits that tree. ProcFS is a map,
// optionally backed by the real /proc for the stat of real client processes (the CLI subprocess tests).

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/Shiftuia/hostres/daemon"
)

const (
	cgRoot    = "/user.slice/user-1000.slice/user@1000.service" // daemon.Options.CgroupRoot
	unset     = uint64(math.MaxUint64)                          // D-Bus infinity, rendered as max by cgroupfs
	bootID    = "6a1c2f60-2b1e-4c5f-9a3d-1f2e3d4c5b6a"
	mgrPID    = 1201
	mgrTicks  = 4400
	selfTicks = 9100
)

var selfPID = os.Getpid()

var errDBusDown = errors.New("org.freedesktop.DBus.Error.NoReply: fake D-Bus is down")

type fakeUnit struct{ cpuWeight, memHigh, memMax, memSwapMax uint64 }

type fakeHost struct {
	t     *testing.T
	root  string // CgroupFS directory
	stage string // same filesystem; directories are built here and renamed into place

	mu       sync.Mutex
	finished bool
	dead     chan struct{}
	units    map[string]*fakeUnit
	down     bool
	trashN   int

	proc     map[string][]byte
	realProc bool // fall back to the real /proc for <pid>/{stat,status,comm,cmdline}
	memGate  *readGate
	// stopClient stops a running client unit the way the user manager does (units_test.go); done closes once
	// its processes are gone. ok is false when no such unit runs.
	stopClient func(unit string) (done <-chan struct{}, ok bool)
	// clientState is a running client unit's ActiveState as the user manager reports it (active, or deactivating
	// once stopped while processes remain); ok is false when no such unit runs.
	clientState func(unit string) (state string, ok bool)
}

type readGate struct {
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (g *readGate) release() { g.once.Do(func() { close(g.resume) }) }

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

func newFakeHost(t *testing.T) *fakeHost {
	t.Helper()
	base := t.TempDir()
	f := &fakeHost{t: t, root: filepath.Join(base, "cg"), stage: filepath.Join(base, "stage"),
		dead: make(chan struct{}), units: map[string]*fakeUnit{}}
	for _, d := range []string{f.stage, filepath.Join(f.root, "init.scope"), filepath.Join(f.root, "app.slice")} {
		must(t, os.MkdirAll(d, 0o700))
	}
	f.write("init.scope/cgroup.procs", strconv.Itoa(mgrPID)+"\n")
	f.write("cgroup.controllers", "cpu memory pids\n")
	f.write("cgroup.subtree_control", "cpu memory pids\n")
	f.proc = map[string][]byte{
		"sys/kernel/random/boot_id": []byte(bootID + "\n"),
		"meminfo": []byte("MemTotal:       47185920 kB\nMemFree:         1048576 kB\n" +
			"MemAvailable:   40960000 kB\nBuffers:          102400 kB\n"),
		"pressure/cpu":                    []byte("some avg10=1.50 avg60=1.00 avg300=0.50 total=123456\n"),
		"pressure/memory":                 []byte("some avg10=0.25 avg60=0.10 avg300=0.05 total=6543\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=12\n"),
		strconv.Itoa(mgrPID) + "/stat":    []byte(statLine(mgrPID, "systemd", mgrTicks)),
		strconv.Itoa(mgrPID) + "/cgroup":  []byte("0::" + cgRoot + "/init.scope\n"),
		strconv.Itoa(selfPID) + "/stat":   []byte(statLine(selfPID, "acceptance", selfTicks)),
		strconv.Itoa(selfPID) + "/cgroup": []byte("0::" + cgRoot + "/app.slice/acceptance.service\n"),
	}
	return f
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// finish releases every blocked fake call; it runs before the daemon stops.
func (f *fakeHost) finish() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finished {
		return
	}
	f.finished = true
	close(f.dead)
	if f.memGate != nil {
		f.memGate.release()
	}
}

func (f *fakeHost) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

func (f *fakeHost) isDown() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.down
}

// write replaces a file of the cgroup tree atomically.
func (f *fakeHost) write(rel, data string) {
	tmp := filepath.Join(f.stage, "file.tmp")
	if err := os.WriteFile(tmp, []byte(data), 0o600); err != nil {
		f.t.Errorf("fake cgroupfs write: %v", err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(f.root, rel)); err != nil {
		f.t.Errorf("fake cgroupfs rename: %v", err)
	}
}

// slicePath maps a slice unit name to its directory, as systemd nests slices by dash.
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

func sliceFiles(u fakeUnit) map[string]string {
	psi := "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
	limit := func(v uint64) string {
		if v == unset {
			return "max\n"
		}
		return strconv.FormatUint(v, 10) + "\n"
	}
	return map[string]string{
		"cgroup.events":      "populated 0\nfrozen 0\n",
		"cgroup.controllers": "cpu memory pids\n",
		"cpu.weight":         strconv.FormatUint(u.cpuWeight, 10) + "\n",
		"memory.high":        limit(u.memHigh),
		"memory.max":         limit(u.memMax),
		"memory.swap.max":    limit(u.memSwapMax),
		"cpu.stat":           "usage_usec 0\nuser_usec 0\nsystem_usec 0\n",
		"memory.peak":        "0\n",
		"memory.current":     "0\n",
		"memory.events":      "low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\noom_group_kill 0\n",
		"cpu.pressure":       psi,
		"memory.pressure":    psi,
	}
}

func (f *fakeHost) mkSliceLocked(name string, u fakeUnit) string {
	p := slicePath(name)
	segs := strings.Split(p, "/")
	for i := range segs {
		dir := strings.Join(segs[:i+1], "/")
		if _, err := os.Stat(filepath.Join(f.root, dir)); err == nil {
			continue
		}
		limits := fakeUnit{cpuWeight: 100, memHigh: unset, memMax: unset, memSwapMax: unset}
		if i == len(segs)-1 {
			limits = u
		}
		f.trashN++
		tmp := filepath.Join(f.stage, fmt.Sprintf("slice%d", f.trashN))
		if err := os.Mkdir(tmp, 0o700); err != nil {
			f.t.Errorf("fake cgroupfs: %v", err)
			return p
		}
		for file, data := range sliceFiles(limits) {
			if err := os.WriteFile(filepath.Join(tmp, file), []byte(data), 0o600); err != nil {
				f.t.Errorf("fake cgroupfs: %v", err)
			}
		}
		if err := os.Rename(tmp, filepath.Join(f.root, dir)); err != nil {
			f.t.Errorf("fake cgroupfs: %v", err)
		}
	}
	return p
}

func (f *fakeHost) removeDirLocked(dir string) {
	f.trashN++
	trash := filepath.Join(f.stage, fmt.Sprintf("trash%d", f.trashN))
	if err := os.Rename(filepath.Join(f.root, dir), trash); err != nil {
		return
	}
	_ = os.RemoveAll(trash)
}

func (f *fakeHost) populatedLocked(dir string) bool {
	found := false
	_ = filepath.WalkDir(filepath.Join(f.root, dir), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && p != filepath.Join(f.root, dir) {
			found = true
		}
		return nil
	})
	return found
}

// setPopulatedLocked rewrites cgroup.events in place (same length), so the inotify watch sees one change.
func (f *fakeHost) setPopulatedLocked(dir string) {
	v := "0"
	if f.populatedLocked(dir) {
		v = "1"
	}
	fh, err := os.OpenFile(filepath.Join(f.root, dir, "cgroup.events"), os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer func() { _ = fh.Close() }()
	if _, err := fh.WriteAt([]byte("populated "+v+"\nfrozen 0\n"), 0); err != nil {
		f.t.Errorf("fake cgroup.events: %v", err)
	}
}

// placeUnit is a client starting unit with Slice=slice through the user manager: a missing slice is created
// with default properties, and the slice becomes populated. It records the unit process's cgroup in ProcFS.
func (f *fakeHost) placeUnit(slice, unit string, pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	def := fakeUnit{cpuWeight: 100, memHigh: unset, memMax: unset, memSwapMax: unset}
	if _, ok := f.units[slice]; !ok {
		u := def
		f.units[slice] = &u
	}
	dir := f.mkSliceLocked(slice, def)
	if err := os.MkdirAll(filepath.Join(f.root, dir, unit), 0o700); err != nil {
		f.t.Errorf("place unit: %v", err)
	}
	if pid > 0 {
		f.proc[strconv.Itoa(pid)+"/cgroup"] = []byte("0::" + cgRoot + "/" + dir + "/" + unit + "\n")
	}
	f.setPopulatedLocked(dir)
}

// setProcs rewrites a placed unit's cgroup.procs with its processes, as the kernel lists them.
func (f *fakeHost) setProcs(slice, unit string, pids []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rel := slicePath(slice) + "/" + unit
	if _, err := os.Stat(filepath.Join(f.root, rel)); err != nil {
		return
	}
	var b strings.Builder
	for _, pid := range pids {
		b.WriteString(strconv.Itoa(pid) + "\n")
	}
	f.write(rel+"/cgroup.procs", b.String())
}

// unitExits is the unit ending: its cgroup goes, and the slice is empty once no unit is left.
func (f *fakeHost) unitExits(slice, unit string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := slicePath(slice)
	f.removeDirLocked(dir + "/" + unit)
	f.setPopulatedLocked(dir)
}

// gateMeminfo blocks the next read of meminfo until the gate is released.
func (f *fakeHost) gateMeminfo() *readGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.memGate = &readGate{entered: make(chan struct{}), resume: make(chan struct{})}
	return f.memGate
}

// ---- ProcFS ----

type procFS struct{ f *fakeHost }

func digits(s string) bool {
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return s != ""
}

func (p procFS) Open(name string) (fs.File, error) {
	f := p.f
	pid, file, _ := strings.Cut(name, "/")
	if pid == strconv.Itoa(selfPID) && file == "stat" && onStack(storeWriteFn) {
		f.t.Errorf("the peer's /proc stat was read inside a store write transaction (S-15 in openspec/specs/crash-recovery)")
	}
	f.mu.Lock()
	var gate *readGate
	if name == "meminfo" && f.memGate != nil {
		gate, f.memGate = f.memGate, nil
	}
	_, known := f.proc[name]
	snapshot := fstest.MapFS{}
	for k, v := range f.proc {
		snapshot[k] = &fstest.MapFile{Data: v, Mode: 0o444}
	}
	real := f.realProc
	f.mu.Unlock()
	if gate != nil {
		close(gate.entered)
		<-gate.resume
	}
	if !known && real && digits(pid) && slices.Contains([]string{"stat", "status", "comm", "cmdline"}, file) {
		return os.DirFS("/proc").Open(name)
	}
	return snapshot.Open(name)
}

const storeWriteFn = modulePath + "/store.(*Store).Write"

// onStack reports whether the calling goroutine is inside function name.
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

// ---- PidWatcher (daemon-level peer tests) ----

type pidOpen struct {
	pid   int
	ticks int64
}

// pidHandle is one successful Open: its pidfd is held until the daemon calls the release Open returned.
type pidHandle struct {
	pidOpen
	released int
}

type fakePids struct {
	mu      sync.Mutex
	alive   map[int]int64
	chans   map[int][]chan struct{}
	opens   []pidOpen
	handles []*pidHandle
	failed  chan error
}

var _ daemon.PidWatcher = (*fakePids)(nil)

func newFakePids() *fakePids {
	return &fakePids{alive: map[int]int64{selfPID: selfTicks, mgrPID: mgrTicks}, chans: map[int][]chan struct{}{},
		failed: make(chan error, 1)}
}

func (p *fakePids) Open(pid int, ticks int64) (<-chan struct{}, func(), error) {
	if onStack(storeWriteFn) {
		panic("PidWatcher.Open was called inside a store write transaction (S-15 in openspec/specs/crash-recovery)")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens = append(p.opens, pidOpen{pid, ticks})
	if got, ok := p.alive[pid]; !ok || got != ticks {
		return nil, nil, fmt.Errorf("fake pidfd: no process %d with start ticks %d", pid, ticks)
	}
	ch := make(chan struct{})
	p.chans[pid] = append(p.chans[pid], ch)
	hd := &pidHandle{pidOpen: pidOpen{pid, ticks}}
	p.handles = append(p.handles, hd)
	return ch, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		hd.released++
	}, nil
}

// Failed is the poller-failure signal of the port; fail feeds it.
func (p *fakePids) Failed() <-chan error { return p.failed }

func (p *fakePids) fail(err error) { p.failed <- err }

// exit ends process pid: every channel handed out for it closes, and it cannot be opened again.
func (p *fakePids) exit(pid int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.alive, pid)
	for _, ch := range p.chans[pid] {
		close(ch)
	}
	delete(p.chans, pid)
}

func (p *fakePids) opened() []pidOpen {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.opens)
}

// handleCount is the number of successful Opens so far; released reports whether handle i was released.
func (p *fakePids) handleCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.handles)
}

func (p *fakePids) released(i int) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.handles[i].released > 0
}

// held counts the handles from index from on that are not released yet.
func (p *fakePids) held(from int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, hd := range p.handles[from:] {
		if hd.released == 0 {
			n++
		}
	}
	return n
}

// ---- Systemd ----

type fakeSystemd struct{ f *fakeHost }

var _ daemon.Systemd = fakeSystemd{}

func (s fakeSystemd) begin(ctx context.Context) error {
	if s.f.isDown() {
		return errDBusDown
	}
	return ctx.Err()
}

func (s fakeSystemd) deliver(ch chan<- string) {
	if ch == nil {
		return
	}
	go func() {
		select {
		case ch <- "done":
		case <-s.f.dead:
		}
	}()
}

func apply(u *fakeUnit, props []daemon.UnitProperty) error {
	next := *u
	for _, p := range props {
		var limit *uint64
		switch p.Name {
		case "CPUWeight":
			limit = &next.cpuWeight
		case "MemoryHigh":
			limit = &next.memHigh
		case "MemoryMax":
			limit = &next.memMax
		case "MemorySwapMax":
			limit = &next.memSwapMax
		default:
			continue
		}
		n, ok := p.Value.(uint64)
		if !ok {
			return fmt.Errorf("systemd property %s has type %T, want D-Bus uint64", p.Name, p.Value)
		}
		*limit = n
	}
	*u = next
	return nil
}

func (s fakeSystemd) StartTransientUnit(ctx context.Context, name, _ string, props []daemon.UnitProperty, ch chan<- string) (int, error) {
	if err := s.begin(ctx); err != nil {
		return 0, err
	}
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.units[name]; ok {
		return 0, fmt.Errorf("%w: %s", daemon.ErrUnitExists, name)
	}
	u := &fakeUnit{cpuWeight: 100, memHigh: unset, memMax: unset, memSwapMax: unset}
	if err := apply(u, props); err != nil {
		return 0, err
	}
	f.units[name] = u
	if strings.HasSuffix(name, ".slice") {
		f.mkSliceLocked(name, *u)
	}
	s.deliver(ch)
	return 1, nil
}

func (s fakeSystemd) StopUnit(ctx context.Context, name, _ string, ch chan<- string) (int, error) {
	if err := s.begin(ctx); err != nil {
		return 0, err
	}
	f := s.f
	f.mu.Lock()
	_, known := f.units[name]
	stopClient := f.stopClient
	f.mu.Unlock()
	if !known && stopClient != nil {
		// A client's unit: the user manager stops it, and the job ends once its processes are gone.
		done, ok := stopClient(name)
		if !ok {
			return 0, errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name)
		}
		if ch != nil {
			go func() {
				select {
				case <-done:
				case <-f.dead:
					return
				}
				select {
				case ch <- "done":
				case <-f.dead:
				}
			}()
		}
		return 3, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.units[name]; !ok {
		return 0, errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name)
	}
	if dir := slicePath(name); dir != "" {
		if f.populatedLocked(dir) {
			if !f.finished {
				f.t.Errorf("StopUnit(%s) on a populated slice: hostres stops only a draining lease's units, never a populated slice (INV-8, S-16)", name)
			}
			return 0, errors.New("refused by the test: populated slice")
		}
		f.removeDirLocked(dir)
	}
	delete(f.units, name)
	s.deliver(ch)
	return 2, nil
}

func (s fakeSystemd) SetUnitProperties(ctx context.Context, name string, _ bool, props ...daemon.UnitProperty) error {
	if err := s.begin(ctx); err != nil {
		return err
	}
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.units[name]
	if !ok {
		return errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name)
	}
	if err := apply(u, props); err != nil {
		return err
	}
	if dir := slicePath(name); dir != "" {
		files := sliceFiles(*u)
		for _, file := range []string{"cpu.weight", "memory.high", "memory.max", "memory.swap.max"} {
			f.write(dir+"/"+file, files[file])
		}
	}
	return nil
}

func (s fakeSystemd) GetUnitProperties(ctx context.Context, name string) (map[string]any, error) {
	if err := s.begin(ctx); err != nil {
		return nil, err
	}
	f := s.f
	f.mu.Lock()
	_, known := f.units[name]
	clientState := f.clientState
	f.mu.Unlock()
	if !known && clientState != nil {
		if state, ok := clientState(name); ok {
			return map[string]any{"Id": name, "LoadState": "loaded", "ActiveState": state, "SubState": state}, nil
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.units[name]
	if !ok {
		return map[string]any{"Id": name, "LoadState": "not-found", "ActiveState": "inactive", "SubState": "dead"}, nil
	}
	out := map[string]any{"Id": name, "LoadState": "loaded", "ActiveState": "active", "SubState": "active",
		"CPUWeight": u.cpuWeight, "MemoryHigh": u.memHigh, "MemoryMax": u.memMax, "MemorySwapMax": u.memSwapMax}
	if p := slicePath(name); p != "" {
		out["ControlGroup"] = cgRoot + "/" + p
	}
	return out, nil
}

func (s fakeSystemd) ResetFailedUnit(ctx context.Context, name string) error {
	if err := s.begin(ctx); err != nil {
		return err
	}
	return errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name)
}

func (s fakeSystemd) ListUnits(ctx context.Context) ([]daemon.UnitStatus, error) {
	if err := s.begin(ctx); err != nil {
		return nil, err
	}
	f := s.f
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []daemon.UnitStatus
	for _, n := range slices.Sorted(maps.Keys(f.units)) {
		out = append(out, daemon.UnitStatus{Name: n, LoadState: "loaded", ActiveState: "active"})
	}
	return out, nil
}
