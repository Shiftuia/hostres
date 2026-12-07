package acceptance_test

// Compact fake host for step 6: cgroup tree on temp dir with real inotify, fake systemd user manager,
// fake ProcFS (with boot-id gate and GPU holder synthesis), DevFS, and fake PidWatcher.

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
	cgRoot    = "/user.slice/user-1000.slice/user@1000.service"
	unset     = uint64(math.MaxUint64)
	bootID    = "6a1c2f60-2b1e-4c5f-9a3d-1f2e3d4c5b6a"
	mgrPID    = 1201
	mgrTicks  = 4400
	selfTicks = 9100
)

var selfPID = os.Getpid()

var errDBusDown = errors.New("org.freedesktop.DBus.Error.NoReply: fake D-Bus is down")

type fakeUnit struct{ cpuWeight, memHigh, memMax, memSwapMax uint64 }

type readGate struct {
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func newReadGate() *readGate {
	return &readGate{entered: make(chan struct{}), resume: make(chan struct{})}
}

func (g *readGate) release() { g.once.Do(func() { close(g.resume) }) }

type fakeHost struct {
	t     *testing.T
	root  string
	stage string

	mu       sync.Mutex
	finished bool
	dead     chan struct{}
	units    map[string]*fakeUnit
	down     bool
	trashN   int

	proc     map[string][]byte
	procMeta map[string]fs.FileMode
	bootGate *readGate
}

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
	f := &fakeHost{
		t:        t,
		root:     filepath.Join(base, "cg"),
		stage:    filepath.Join(base, "stage"),
		dead:     make(chan struct{}),
		units:    map[string]*fakeUnit{},
		procMeta: map[string]fs.FileMode{},
	}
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
		"pressure/cpu":                    []byte("some avg10=3.20 avg60=1.00 avg300=0.50 total=123456\n"),
		"pressure/memory":                 []byte("some avg10=0.10 avg60=0.05 avg300=0.00 total=6543\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=12\n"),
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

func (f *fakeHost) finish() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finished {
		return
	}
	f.finished = true
	close(f.dead)
	if f.bootGate != nil {
		f.bootGate.release()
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

func (f *fakeHost) gateBootID() *readGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bootGate = newReadGate()
	return f.bootGate
}

// addUnleasedGPUProcess injects a same-UID process holding /dev/dri/renderD128 outside res.slice.
func (f *fakeHost) addUnleasedGPUProcess(pid int, comm, cgroupRel string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strconv.Itoa(pid)
	uid := os.Getuid()
	f.proc[p+"/comm"] = []byte(comm + "\n")
	f.proc[p+"/stat"] = []byte(statLine(pid, comm, 5000))
	f.proc[p+"/status"] = []byte(fmt.Sprintf("Name:\t%s\nUid:\t%d\t%d\t%d\t%d\n", comm, uid, uid, uid, uid))
	f.proc[p+"/cgroup"] = []byte("0::" + cgRoot + "/" + strings.TrimPrefix(cgroupRel, "/") + "\n")
	f.proc[p+"/fd/3"] = []byte("/dev/dri/renderD128")
	f.procMeta[p+"/fd/3"] = fs.ModeSymlink | 0o777
	f.proc[p+"/fdinfo/3"] = []byte("pos:\t0\nflags:\t02000002\ndrm-driver:\tamdgpu\ndrm-engine-gfx:\t5000000 ns\ndrm-memory-vram:\t1048576 KiB\n")
}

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
		"cpu.stat":           "usage_usec 12000\nuser_usec 8000\nsystem_usec 4000\n",
		"memory.peak":        "67108864\n",
		"memory.current":     "33554432\n",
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

func (f *fakeHost) unitExits(slice, unit string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := slicePath(slice)
	f.removeDirLocked(dir + "/" + unit)
	f.setPopulatedLocked(dir)
}

func (f *fakeHost) setSelfCgroup(rel string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.proc[strconv.Itoa(selfPID)+"/cgroup"] = []byte("0::" + cgRoot + "/" + strings.TrimPrefix(rel, "/") + "\n")
}

// ---- ProcFS ----

type procFS struct{ f *fakeHost }

func (p procFS) Open(name string) (fs.File, error) {
	f := p.f
	f.mu.Lock()
	var gate *readGate
	if name == "sys/kernel/random/boot_id" && f.bootGate != nil {
		gate, f.bootGate = f.bootGate, nil
	}
	snapshot := fstest.MapFS{}
	for k, v := range f.proc {
		mode := fs.FileMode(0o444)
		if m, ok := f.procMeta[k]; ok {
			mode = m
		}
		snapshot[k] = &fstest.MapFile{Data: v, Mode: mode}
	}
	f.mu.Unlock()
	if gate != nil {
		close(gate.entered)
		<-gate.resume
	}
	return snapshot.Open(name)
}

func (p procFS) ReadLink(name string) (string, error) {
	f := p.f
	f.mu.Lock()
	defer f.mu.Unlock()
	if m := f.procMeta[name]; m&fs.ModeSymlink != 0 {
		return string(f.proc[name]), nil
	}
	return "", &fs.PathError{Op: "readlink", Path: name, Err: fs.ErrInvalid}
}

func (p procFS) Lstat(name string) (fs.FileInfo, error) {
	f := p.f
	f.mu.Lock()
	snapshot := fstest.MapFS{}
	for k, v := range f.proc {
		mode := fs.FileMode(0o444)
		if m, ok := f.procMeta[k]; ok {
			mode = m
		}
		snapshot[k] = &fstest.MapFile{Data: v, Mode: mode}
	}
	f.mu.Unlock()
	return fs.Stat(snapshot, name)
}

const storeWriteFn = modulePath + "/store.(*Store).Write"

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

// ---- PidWatcher ----

type fakePids struct {
	mu    sync.Mutex
	alive map[int]int64
	chans map[int][]chan struct{}
}

func newFakePids() *fakePids {
	return &fakePids{alive: map[int]int64{selfPID: selfTicks, mgrPID: mgrTicks}, chans: map[int][]chan struct{}{}}
}

var _ daemon.PidWatcher = (*fakePids)(nil)

func (p *fakePids) Open(pid int, ticks int64) (<-chan struct{}, func(), error) {
	if onStack(storeWriteFn) {
		panic("PidWatcher.Open was called inside a store write transaction (S-15)")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if got, ok := p.alive[pid]; !ok || got != ticks {
		return nil, nil, fmt.Errorf("fake pidfd: no process %d with start ticks %d", pid, ticks)
	}
	ch := make(chan struct{})
	p.chans[pid] = append(p.chans[pid], ch)
	return ch, func() {}, nil
}

// Failed never fires: the poller does not fail here.
func (p *fakePids) Failed() <-chan error { return nil }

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

func applyProps(u *fakeUnit, props []daemon.UnitProperty) error {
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
			return fmt.Errorf("systemd property %s has type %T, want uint64", p.Name, p.Value)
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
	if err := applyProps(u, props); err != nil {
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
	defer f.mu.Unlock()
	if _, ok := f.units[name]; !ok {
		return 0, errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name)
	}
	if dir := slicePath(name); dir != "" {
		if f.populatedLocked(dir) {
			if !f.finished {
				f.t.Errorf("StopUnit(%s) on a populated slice: hostres never kills a payload (INV-8)", name)
			}
			return 0, errors.New("refused by test: populated slice")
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
	if err := applyProps(u, props); err != nil {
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
	defer f.mu.Unlock()
	u, ok := f.units[name]
	if !ok {
		return map[string]any{"Id": name, "LoadState": "not-found", "ActiveState": "inactive", "SubState": "dead"}, nil
	}
	out := map[string]any{
		"Id": name, "LoadState": "loaded", "ActiveState": "active", "SubState": "active",
		"CPUWeight": u.cpuWeight, "MemoryHigh": u.memHigh, "MemoryMax": u.memMax, "MemorySwapMax": u.memSwapMax,
	}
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
