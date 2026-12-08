//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
)

const r6CgroupRoot = "/user.slice/user-1000.slice/user@1000.service"

// r6FakeHost is a compact, race-safe in-memory fake for systemd, CgroupFS, ProcFS, and CgroupWatcher
// used to test every review-0010 finding (R6-1…R6-23) deterministically outside acceptance/.
type r6FakeHost struct {
	mu sync.Mutex

	units        map[string]*r6Unit
	cgFiles      map[string][]byte
	cgReadErr    map[string]error
	procFiles    map[string][]byte
	procSymlinks map[string]string
	procBlockFn  func(path string)

	listUnitsOmit      map[string]bool
	listUnitsErr       error
	startErr           map[string]error
	startHook          func(ctx context.Context, name string, props []UnitProperty, ch chan<- string) (bool, error)
	getPropsErr        map[string]error
	getPropsHook       func(ctx context.Context, name string) (map[string]any, error, bool)
	setPropsErr        map[string]error
	setPropsCalls      map[string]int // SetUnitProperties calls per unit, refused ones included
	stopErr            map[string]error
	stopJobRes         map[string]string
	stopHook           func(ctx context.Context, name, mode string, ch chan<- string) (bool, error)
	stopModes          []string
	stoppedSlices      []string
	watches            map[string]bool
	watchAddErr        map[string]error
	events             chan CgroupEvent
	rescanCh           chan struct{}
	pidfdOK            bool
	managerPID         int
	managerTicks       int64
	delegationOK       bool
	nextUnitCreateRule map[string]struct {
		wrongProps bool
		populated  bool
	}
}

type r6Unit struct {
	cpuWeight        uint64
	memHigh          uint64
	memMax           uint64
	memSwapMax       uint64
	swapWriteBlocked bool
	consistsOf       []string
}

func newR6FakeHost() *r6FakeHost {
	h := &r6FakeHost{
		units:         make(map[string]*r6Unit),
		cgFiles:       make(map[string][]byte),
		cgReadErr:     make(map[string]error),
		procFiles:     make(map[string][]byte),
		procSymlinks:  make(map[string]string),
		listUnitsOmit: make(map[string]bool),
		startErr:      make(map[string]error),
		getPropsErr:   make(map[string]error),
		setPropsErr:   make(map[string]error),
		setPropsCalls: make(map[string]int),
		stopErr:       make(map[string]error),
		stopJobRes:    make(map[string]string),
		watches:       make(map[string]bool),
		watchAddErr:   make(map[string]error),
		events:        make(chan CgroupEvent, 64),
		rescanCh:      make(chan struct{}, 1),
		pidfdOK:       true,
		managerPID:    100,
		managerTicks:  12345,
		delegationOK:  true,
		nextUnitCreateRule: make(map[string]struct {
			wrongProps bool
			populated  bool
		}),
	}
	h.setDelegationLocked(true)
	h.setManagerLocked(100, 12345)
	return h
}

func (h *r6FakeHost) setDelegationLocked(ok bool) {
	h.delegationOK = ok
	if ok {
		h.cgFiles["cgroup.controllers"] = []byte("cpu io memory pids\n")
		h.cgFiles["cgroup.subtree_control"] = []byte("cpu memory\n")
	} else {
		h.cgFiles["cgroup.controllers"] = []byte("cpu io memory pids\n")
		h.cgFiles["cgroup.subtree_control"] = []byte("pids\n")
	}
}

func (h *r6FakeHost) setDelegation(ok bool) {
	h.mu.Lock()
	h.setDelegationLocked(ok)
	h.mu.Unlock()
}

func (h *r6FakeHost) setManagerLocked(pid int, ticks int64) {
	h.managerPID = pid
	h.managerTicks = ticks
	h.cgFiles["init.scope/cgroup.procs"] = []byte(strconv.Itoa(pid) + "\n")
	h.procFiles[strconv.Itoa(pid)+"/stat"] = []byte(fmt.Sprintf("%d (systemd) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n", pid, ticks))
}

func (h *r6FakeHost) setManager(pid int, ticks int64) {
	h.mu.Lock()
	h.setManagerLocked(pid, ticks)
	h.mu.Unlock()
}

func (h *r6FakeHost) setSelfCgroup(sliceName string) {
	pid := os.Getpid()
	h.mu.Lock()
	if sliceName == "" {
		h.procFiles[strconv.Itoa(pid)+"/cgroup"] = []byte("0::" + r6CgroupRoot + "/other.slice/run.service\n")
	} else {
		h.procFiles[strconv.Itoa(pid)+"/cgroup"] = []byte("0::" + r6CgroupRoot + "/" + sliceRelPath(sliceName) + "/work.service\n")
	}
	h.mu.Unlock()
}

func (h *r6FakeHost) createSliceLocked(name string, cw, mh, mm uint64, populated bool) {
	h.units[name] = &r6Unit{cpuWeight: cw, memHigh: mh, memMax: mm}
	dir := sliceRelPath(name)
	if dir == "" {
		return
	}
	pop := "0"
	if populated {
		pop = "1"
	}
	h.cgFiles[dir+"/cgroup.events"] = []byte("populated " + pop + "\nfrozen 0\n")
	h.cgFiles[dir+"/cpu.stat"] = []byte("usage_usec 1000\n")
	h.cgFiles[dir+"/memory.peak"] = []byte("4096\n")
	h.cgFiles[dir+"/memory.current"] = []byte("2048\n")
	h.cgFiles[dir+"/memory.events"] = []byte("low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\n")
	h.cgFiles[dir+"/cpu.pressure"] = []byte("some avg10=0.00 avg60=0.00 avg300=0.00 total=10\n")
	h.cgFiles[dir+"/memory.pressure"] = []byte("some avg10=0.00 avg60=0.00 avg300=0.00 total=20\n")
	h.writeLimitsLocked(dir, cw, mh, mm)
	h.cgFiles[dir+"/memory.swap.max"] = []byte("0\n")
}

func (h *r6FakeHost) writeLimitsLocked(dir string, cw, mh, mm uint64) {
	if dir == "" {
		return
	}
	h.cgFiles[dir+"/cpu.weight"] = fmt.Appendf(nil, "%d\n", cw)
	for file, v := range map[string]uint64{"memory.high": mh, "memory.max": mm} {
		h.cgFiles[dir+"/"+file] = r6MemoryLimit(v)
	}
}

func r6MemoryLimit(v uint64) []byte {
	if v == systemdUnsetUint64 {
		return []byte("max\n")
	}
	return fmt.Appendf(nil, "%d\n", v)
}

func (h *r6FakeHost) writeSwapLimitLocked(name string, value uint64) {
	u := h.units[name]
	u.memSwapMax = value
	if !u.swapWriteBlocked {
		h.cgFiles[sliceRelPath(name)+"/memory.swap.max"] = r6MemoryLimit(value)
	}
}

func (h *r6FakeHost) setPopulated(name string, populated bool, notify bool) {
	dir := sliceRelPath(name)
	val := "populated 0\nfrozen 0\n"
	if populated {
		val = "populated 1\nfrozen 0\n"
	}
	h.mu.Lock()
	h.cgFiles[dir+"/cgroup.events"] = []byte(val)
	watched := h.watches[dir+"/cgroup.events"]
	h.mu.Unlock()
	if notify && watched {
		h.events <- CgroupEvent{Path: dir + "/cgroup.events"}
	}
}

func (h *r6FakeHost) setUsageValues(name string, cpuUsec, memPeak int64) {
	dir := sliceRelPath(name)
	h.mu.Lock()
	h.cgFiles[dir+"/cpu.stat"] = []byte(fmt.Sprintf("usage_usec %d\n", cpuUsec))
	h.cgFiles[dir+"/memory.peak"] = []byte(fmt.Sprintf("%d\n", memPeak))
	h.mu.Unlock()
}

func (h *r6FakeHost) removeSlice(name string, notify bool) {
	dir := sliceRelPath(name)
	h.mu.Lock()
	delete(h.units, name)
	for k := range h.cgFiles {
		if strings.HasPrefix(k, dir+"/") {
			delete(h.cgFiles, k)
		}
	}
	w1 := h.watches[dir+"/cgroup.events"]
	w2 := h.watches[dir+"/memory.events"]
	h.mu.Unlock()
	if notify && w1 {
		h.events <- CgroupEvent{Path: dir + "/cgroup.events", Removed: true}
	}
	if notify && w2 {
		h.events <- CgroupEvent{Path: dir + "/memory.events", Removed: true}
	}
}

// Systemd port implementation
func (h *r6FakeHost) StartTransientUnit(ctx context.Context, name, _ string, props []UnitProperty, ch chan<- string) (int, error) {
	h.mu.Lock()
	hook := h.startHook
	h.mu.Unlock()
	if hook != nil {
		if handled, err := hook(ctx, name, props, ch); handled {
			return 1, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err, ok := h.startErr[name]; ok && err != nil {
		return 0, err
	}
	if _, exists := h.units[name]; exists {
		return 0, ErrUnitExists
	}
	var cw uint64 = 100
	mh, mm, swap := systemdUnsetUint64, systemdUnsetUint64, systemdUnsetUint64
	for _, p := range props {
		if v, ok := p.Value.(uint64); ok {
			switch p.Name {
			case "CPUWeight":
				cw = v
			case "MemoryHigh":
				mh = v
			case "MemoryMax":
				mm = v
			case "MemorySwapMax":
				swap = v
			}
		}
	}
	pop := false
	if rule, ok := h.nextUnitCreateRule[name]; ok {
		delete(h.nextUnitCreateRule, name)
		if rule.wrongProps {
			cw = 999
		}
		pop = rule.populated
	}
	h.createSliceLocked(name, cw, mh, mm, pop)
	h.writeSwapLimitLocked(name, swap)
	if ch != nil {
		ch <- "done"
	}
	return 1, nil
}

func (h *r6FakeHost) StopUnit(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	h.mu.Lock()
	h.stopModes = append(h.stopModes, mode)
	hook := h.stopHook
	h.mu.Unlock()
	if hook != nil {
		if handled, err := hook(ctx, name, mode, ch); handled {
			return 1, err
		}
	}
	h.mu.Lock()
	if err, ok := h.stopErr[name]; ok && err != nil {
		h.mu.Unlock()
		return 0, err
	}
	res := "done"
	if r, ok := h.stopJobRes[name]; ok {
		res = r
	}
	if res == "done" {
		delete(h.units, name)
		dir := sliceRelPath(name)
		for k := range h.cgFiles {
			if strings.HasPrefix(k, dir+"/") {
				delete(h.cgFiles, k)
			}
		}
		h.stoppedSlices = append(h.stoppedSlices, name)
	}
	h.mu.Unlock()
	if ch != nil {
		ch <- res
	}
	return 1, nil
}

func (h *r6FakeHost) SetUnitProperties(_ context.Context, name string, _ bool, props ...UnitProperty) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.setPropsCalls[name]++
	if err, ok := h.setPropsErr[name]; ok && err != nil {
		return err
	}
	u, ok := h.units[name]
	if !ok {
		return errors.New("not found")
	}
	for _, p := range props {
		if v, ok := p.Value.(uint64); ok {
			switch p.Name {
			case "CPUWeight":
				u.cpuWeight = v
			case "MemoryHigh":
				u.memHigh = v
			case "MemoryMax":
				u.memMax = v
			case "MemorySwapMax":
				h.writeSwapLimitLocked(name, v)
			}
		}
	}
	h.writeLimitsLocked(sliceRelPath(name), u.cpuWeight, u.memHigh, u.memMax)
	return nil
}

func (h *r6FakeHost) GetUnitProperties(ctx context.Context, name string) (map[string]any, error) {
	h.mu.Lock()
	hook := h.getPropsHook
	h.mu.Unlock()
	if hook != nil {
		if out, err, handled := hook(ctx, name); handled {
			return out, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err, ok := h.getPropsErr[name]; ok && err != nil {
		return nil, err
	}
	u, ok := h.units[name]
	if !ok {
		return map[string]any{"Id": name, "LoadState": "not-found", "ActiveState": "inactive"}, nil
	}
	out := map[string]any{
		"Id":            name,
		"LoadState":     "loaded",
		"ActiveState":   "active",
		"CPUWeight":     u.cpuWeight,
		"MemoryHigh":    u.memHigh,
		"MemoryMax":     u.memMax,
		"MemorySwapMax": u.memSwapMax,
	}
	if len(u.consistsOf) > 0 {
		out["ConsistsOf"] = slices.Clone(u.consistsOf)
	}
	return out, nil
}

func (h *r6FakeHost) ResetFailedUnit(_ context.Context, name string) error {
	return errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name)
}

func (h *r6FakeHost) ListUnits(_ context.Context) ([]UnitStatus, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listUnitsErr != nil {
		return nil, h.listUnitsErr
	}
	var out []UnitStatus
	for name := range h.units {
		if h.listUnitsOmit[name] {
			continue
		}
		out = append(out, UnitStatus{Name: name, LoadState: "loaded", ActiveState: "active"})
	}
	return out, nil
}

// CgroupWatcher + rescanWatcher implementation
func (h *r6FakeHost) Add(path string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err, ok := h.watchAddErr[path]; ok && err != nil {
		return err
	}
	h.watches[path] = true
	return nil
}

func (h *r6FakeHost) Remove(path string) error {
	h.mu.Lock()
	delete(h.watches, path)
	h.mu.Unlock()
	return nil
}

func (h *r6FakeHost) Events() <-chan CgroupEvent { return h.events }
func (h *r6FakeHost) Rescan() <-chan struct{}    { return h.rescanCh }
func (h *r6FakeHost) Close() error               { return nil }

func (h *r6FakeHost) signalRescan() {
	select {
	case h.rescanCh <- struct{}{}:
	default:
	}
}

// Dynamic CgroupFS
type r6CgFS struct{ h *r6FakeHost }

func (f r6CgFS) Open(name string) (fs.File, error) {
	f.h.mu.Lock()
	if err, ok := f.h.cgReadErr[name]; ok && err != nil {
		f.h.mu.Unlock()
		return nil, err
	}
	m := fstest.MapFS{}
	for k, v := range f.h.cgFiles {
		m[k] = &fstest.MapFile{Data: slices.Clone(v)}
	}
	f.h.mu.Unlock()
	return m.Open(name)
}

// Dynamic ProcFS with ReadLinkFS support for GPU scans
type r6ProcFS struct {
	h      *r6FakeHost
	bootID string
}

func (f r6ProcFS) buildMapFS() fstest.MapFS {
	f.h.mu.Lock()
	m := fstest.MapFS{
		"sys/kernel/random/boot_id": {Data: []byte(f.bootID + "\n")},
		"meminfo":                   {Data: []byte("MemTotal:       47185920 kB\nMemAvailable:   40960000 kB\n")},
	}
	for k, v := range f.h.procFiles {
		m[k] = &fstest.MapFile{Data: slices.Clone(v)}
	}
	for k, target := range f.h.procSymlinks {
		m[k] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte(target)}
	}
	f.h.mu.Unlock()
	return m
}

func (f r6ProcFS) Open(name string) (fs.File, error) {
	f.h.mu.Lock()
	blk := f.h.procBlockFn
	f.h.mu.Unlock()
	if blk != nil {
		blk(name)
	}
	return f.buildMapFS().Open(name)
}

func (f r6ProcFS) ReadLink(name string) (string, error) {
	f.h.mu.Lock()
	target, ok := f.h.procSymlinks[name]
	f.h.mu.Unlock()
	if !ok {
		return "", fs.ErrNotExist
	}
	return target, nil
}

func (f r6ProcFS) Lstat(name string) (fs.FileInfo, error) {
	return f.buildMapFS().Stat(name)
}

type r6Harness struct {
	*regHarness
	host *r6FakeHost
}

func newR6CgroupHarness(t *testing.T, mut ...func(*r6Harness)) *r6Harness {
	t.Helper()
	rh := newRegHarness(t, func(r *regHarness) {
		r.cfg.Mode = contractv1.ModeCgroup
	})
	h := &r6Harness{
		regHarness: rh,
		host:       newR6FakeHost(),
	}
	for _, fn := range mut {
		fn(h)
	}
	return h
}

func (h *r6Harness) startCgroup(waitPhaseB bool) error {
	h.t.Helper()
	st, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		return err
	}
	d, err := New(h.cfg, Options{
		Store:      st,
		Clock:      h.clk,
		ProcFS:     r6ProcFS{h: h.host, bootID: h.bootID},
		DevFS:      h.baseDevFS(),
		CgroupFS:   r6CgFS{h: h.host},
		CgroupRoot: r6CgroupRoot,
		Systemd:    h.host,
		Watcher:    h.host,
	})
	if err != nil {
		_ = st.Close()
		return err
	}
	if h.mutateD != nil {
		h.mutateD(d)
	}
	if err := d.Start(context.Background()); err != nil {
		_ = st.Close()
		return err
	}
	h.st = st
	h.d = d
	if waitPhaseB {
		h.waitPhaseBDone()
	}
	return nil
}

func (h *r6Harness) waitPhaseBDone() {
	h.t.Helper()
	deadline := time.Now().Add(livewait.Limit())
	for time.Now().Before(deadline) {
		if snap := h.d.snap.Load(); snap != nil && !snap.recovering {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatal("timed out waiting for Phase B to finish")
}

func (h *r6Harness) mustStartCgroup() {
	h.t.Helper()
	if err := h.startCgroup(true); err != nil {
		h.t.Fatalf("startCgroup: %v", err)
	}
}

func (h *r6Harness) submitLeaseJSON(secret string, body map[string]any) (int, map[string]any) {
	h.t.Helper()
	b, _ := json.Marshal(body)
	code, raw := h.doRaw(false, http.MethodPost, "/v1/leases", secret, b, contractVal)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return code, m
}

func (h *r6Harness) getLeaseJSON(secret, id string) (int, map[string]any) {
	h.t.Helper()
	code, raw := h.doRaw(false, http.MethodGet, "/v1/leases/"+id, secret, nil, contractVal)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return code, m
}

func (h *r6Harness) releaseLeaseJSON(secret, id, outcome string) (int, map[string]any) {
	h.t.Helper()
	b, _ := json.Marshal(map[string]any{"outcome": outcome})
	code, raw := h.doRaw(false, http.MethodPost, "/v1/leases/"+id+"/release", secret, b, contractVal)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return code, m
}

func (h *r6Harness) confirmLeaseJSON(id string) (int, map[string]any) {
	h.t.Helper()
	code, raw := h.doRaw(false, http.MethodPost, "/v1/leases/"+id+"/confirm", "", nil, contractVal)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return code, m
}

func (h *r6Harness) openClient(ttlS int) (string, string) {
	h.t.Helper()
	b, _ := json.Marshal(map[string]any{
		"tenant":       "client-a",
		"holder":       "h",
		"ttl_s":        ttlS,
		"tenant_token": strings.Repeat("fa", 16),
	})
	code, raw := h.doRaw(false, http.MethodPost, "/v1/sessions", "", b, contractVal)
	if code != http.StatusCreated {
		h.t.Fatalf("open session: %d %s", code, raw)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return m["session_id"].(string), m["secret"].(string)
}

func (h *r6Harness) awaitLeaseState(secret, id, want string) map[string]any {
	h.t.Helper()
	deadline := time.Now().Add(livewait.Limit())
	for time.Now().Before(deadline) {
		code, m := h.getLeaseJSON(secret, id)
		if code == http.StatusOK && m["state"] == want {
			return m
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, m := h.getLeaseJSON(secret, id)
	h.t.Fatalf("lease %s did not reach state %q (last=%v)", id, want, m)
	return nil
}

// R6-1: Unreadable or malformed cgroup.events fails closed on release, expiry, and reclaim.
// INV-10
func TestR6_1_UnreadablePopulationFailsClosed(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()

	_, sec := h.openClient(600)
	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "gpu1", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "exclusive",
	})
	if code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("grant gpu1: %d %v", code, lv)
	}
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)
	evPath := sliceRelPath(slice) + "/cgroup.events"

	// Inject EIO on cgroup.events: release MUST fail closed (draining) and hold the GPU.
	h.host.mu.Lock()
	h.host.cgReadErr[evPath] = syscall.EIO
	h.host.mu.Unlock()

	code, rel := h.releaseLeaseJSON(sec, lid, "success")
	if code != http.StatusOK || rel["state"] != "draining" {
		t.Fatalf("release under EIO = %d %v, want draining (fail closed)", code, rel)
	}

	// Second exclusive GPU request MUST NOT be granted while first is draining under unknown population.
	code2, lv2 := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "gpu2", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "exclusive",
	})
	if code2 != http.StatusCreated || lv2["state"] != "queued" {
		t.Fatalf("gpu2 while gpu1 draining under EIO = %d %v, want queued", code2, lv2)
	}

	// Malformed cgroup.events (missing populated field) also counts as unknown and keeps draining.
	h.host.mu.Lock()
	delete(h.host.cgReadErr, evPath)
	h.host.cgFiles[evPath] = []byte("frozen 0\n")
	h.host.mu.Unlock()
	h.host.events <- CgroupEvent{Path: evPath}
	_, cur := h.getLeaseJSON(sec, lid)
	if cur["state"] != "draining" {
		t.Fatalf("state after malformed cgroup.events = %v, want draining", cur["state"])
	}

	// Once cgroup.events reads "populated 0", draining ends and gpu2 is granted.
	h.host.setPopulated(slice, false, true)
	h.awaitLeaseState(sec, lid, "released")
	h.awaitLeaseState(sec, lv2["lease_id"].(string), "granted")
}

// R6-2: A populated leftover slice returning ErrUnitExists must never be adopted as a new grant.
func TestR6_2_PopulatedLeftoverNotAdopted(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()

	_, sec := h.openClient(600)
	// First occupy all 12 CPU tokens so we can learn L2's lease_id while it is queued.
	_, l1 := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "blocker", "class": "work", "cpu_tokens": 12, "mem_mib": 0, "gpu": "none",
	})
	_, l2 := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "queued", "class": "work", "cpu_tokens": 4, "mem_mib": 0, "gpu": "none",
	})
	if l2["state"] != "queued" {
		t.Fatalf("l2 = %v, want queued", l2)
	}
	l2ID := l2["lease_id"].(string)
	l2Slice := leaseSliceName(enum.ClassWork, l2ID)

	// Pre-create L2's slice with EXACT matching properties AND populated=1!
	h.host.mu.Lock()
	h.host.createSliceLocked(l2Slice, 400, systemdUnsetUint64, systemdUnsetUint64, true)
	h.host.mu.Unlock()

	// Release blocker -> triggers prep for L2 -> StartTransientUnit returns ErrUnitExists.
	h.releaseLeaseJSON(sec, l1["lease_id"].(string), "success")

	// Wait for L2's failed prep to settle: MUST stay queued (enforcement_unavailable), NOT granted, NOT stopped.
	deadline := time.Now().Add(livewait.Limit())
	for time.Now().Before(deadline) {
		_, cur := h.getLeaseJSON(sec, l2ID)
		if cur["state"] == "granted" {
			t.Fatal("populated leftover slice was wrongly adopted into a new grant!")
		}
		if w, ok := cur["wait"].(map[string]any); ok {
			if rs, ok := w["reasons"].([]any); ok && len(rs) > 0 {
				if rs[0].(map[string]any)["reason"] == "enforcement_unavailable" {
					break
				}
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.host.mu.Lock()
	stopped := slices.Contains(h.host.stoppedSlices, l2Slice)
	h.host.mu.Unlock()
	if stopped {
		t.Fatal("populated leftover slice was stopped!")
	}

	// Empty the slice and advance 5 s -> retry adopts and grants L2.
	h.host.setPopulated(l2Slice, false, false)
	h.clk.Advance(5 * time.Second)
	h.awaitLeaseState(sec, l2ID, "granted")
}

// R6-3: Removal while queued blocks grant verification; removal with failed DB commit still blocks Confirm.
func TestR6_3_VerificationInvalidatedOnRemovalAndQueuedReplacement(t *testing.T) {
	t.Run("slice removed during prep blocks grant", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openClient(600)

		var removedOnce atomic.Bool
		h.host.mu.Lock()
		h.host.getPropsHook = func(_ context.Context, name string) (map[string]any, error, bool) {
			if _, _, isLease := parseLeaseSliceName(name); isLease && removedOnce.CompareAndSwap(false, true) {
				// Remove the watched slice so live evidence agrees with the notification.
				h.host.removeSlice(name, true)
				// Let eventWorkerLoop process the removal before inspection returns.
				_ = h.d.syncHostEvents(context.Background())
			}
			return nil, nil, false
		}
		h.host.mu.Unlock()

		code, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-3a", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		if code != http.StatusCreated || lv["state"] != "queued" {
			t.Fatalf("submit after removal during prep = %d %v, want 201 queued (slice is absent)", code, lv)
		}
	})

	t.Run("failed removal commit stops Confirm admission", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openClient(600)

		_, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-3b", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		lid := lv["lease_id"].(string)
		slice := leaseSliceName(enum.ClassWork, lid)
		h.host.setSelfCgroup(slice)

		// Inject commit failure on the removal event write and hold live reconcile so slice stays unverified.
		blockReconcile := make(chan struct{})
		defer close(blockReconcile)
		h.host.mu.Lock()
		h.host.listUnitsErr = errors.New("temp dbus error")
		h.host.mu.Unlock()

		h.st.FailNextCommit(errors.New("disk full"))
		h.host.events <- CgroupEvent{Path: sliceRelPath(slice) + "/cgroup.events", Removed: true}

		h.awaitFatal("disk full")
		code, errBody := h.confirmLeaseJSON(lid)
		if code != http.StatusServiceUnavailable {
			t.Fatalf("confirm after failed invalidation commit = %d %v, want 503 daemon_recovering", code, errBody)
		}
	})
}

// R6-4: 10s periodic re-inspection catches silent drain empties & drift; Rescan invalidates verification until reconciled.
func TestR6_4_PeriodicReinspectAndWatcherRescan(t *testing.T) {
	t.Run("10s periodic reinspect ends draining lease without inotify event", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openClient(600)

		_, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-4a", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		lid := lv["lease_id"].(string)
		slice := leaseSliceName(enum.ClassWork, lid)
		h.host.setPopulated(slice, true, false)

		_, rel := h.releaseLeaseJSON(sec, lid, "success")
		if rel["state"] != "draining" {
			t.Fatalf("release = %v, want draining", rel)
		}

		// Empty the slice WITHOUT sending any inotify event.
		h.host.setPopulated(slice, false, false)

		// Advance 10 s on boot clock -> periodic re-inspection authoritatively detects popEmpty and ends drain.
		h.clk.Advance(10 * time.Second)
		h.awaitLeaseState(sec, lid, "released")
	})

	t.Run("watcher rescan invalidates verification until reconcile completes", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openClient(600)

		_, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-4b", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		lid := lv["lease_id"].(string)
		slice := leaseSliceName(enum.ClassWork, lid)
		h.host.setSelfCgroup(slice)

		// Block ListUnits temporarily so rescan stays pending while we call Confirm.
		h.host.mu.Lock()
		h.host.listUnitsErr = errors.New("busy")
		h.host.mu.Unlock()

		h.host.signalRescan()
		code, _ := h.confirmLeaseJSON(lid)
		if code != http.StatusServiceUnavailable {
			t.Fatalf("confirm during watcher rescan = %d, want 503", code)
		}

		// Unblock ListUnits, trigger reconcile, and confirm succeeds again.
		h.host.mu.Lock()
		h.host.listUnitsErr = nil
		h.host.mu.Unlock()
		h.d.triggerReconcile()

		deadline := time.Now().Add(livewait.Limit())
		for time.Now().Before(deadline) {
			if c, _ := h.confirmLeaseJSON(lid); c == http.StatusOK {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("confirm did not recover after rescan reconcile")
	})
}

// R6-5: Cleanup uses StopUnit(..., "fail"), checks ConsistsOf, and disarms watches only after StopUnit succeeds.
func TestR6_5_StopUnitModeFailAndConsistsOf(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	_, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r6-5a", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)

	// Mark unit as having ConsistsOf -> stopSliceIfEmpty MUST abort without calling StopUnit or disarming watches.
	h.host.mu.Lock()
	h.host.units[slice].consistsOf = []string{"job.service"}
	h.host.mu.Unlock()

	if outcome, _ := h.d.stopSliceIfEmptyOutcome(context.Background(), cleanupReq{sliceName: slice}); outcome == stopOutcomeStopped {
		t.Fatal("stopSliceIfEmptyOutcome stopped a slice with non-empty ConsistsOf")
	}
	h.host.mu.Lock()
	stillWatched := h.host.watches[sliceRelPath(slice)+"/cgroup.events"]
	h.host.mu.Unlock()
	if !stillWatched {
		t.Fatal("watches disarmed even though StopUnit was not executed")
	}

	// Clear ConsistsOf and release lease -> cleanup calls StopUnit with mode "fail".
	h.host.mu.Lock()
	h.host.units[slice].consistsOf = nil
	h.host.mu.Unlock()
	h.releaseLeaseJSON(sec, lid, "success")

	deadline := time.Now().Add(livewait.Limit())
	for time.Now().Before(deadline) {
		h.host.mu.Lock()
		ok := slices.Contains(h.host.stoppedSlices, slice)
		modes := slices.Clone(h.host.stopModes)
		h.host.mu.Unlock()
		if ok {
			if !slices.Contains(modes, "fail") || slices.Contains(modes, "replace") {
				t.Fatalf("stop modes = %v, want only 'fail'", modes)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("slice was not stopped after release")
}

// R6-6: Mode change while incompatible leases survive is refused without mutating DB;
// switching slots -> cgroup with no surviving leases succeeds with reset_cause=none.
// INV-17
func TestR6_6_RefuseModeChangeWithSurvivingLeases(t *testing.T) {
	t.Run("cgroup to slots refused while cgroup lease survives", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openClient(600)
		_, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-6a", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		lid := lv["lease_id"].(string)
		h.stop()

		// Attempt restart in slots mode on the same boot: MUST fail naming lid and write no new daemon_starts row.
		h.cfg.Mode = contractv1.ModeSlots
		st, err := store.Open(context.Background(), h.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		var startsBefore int
		_ = st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM daemon_starts").Scan(&startsBefore)
		})

		d2, err := New(h.cfg, Options{Store: st, Clock: h.clk, ProcFS: h.baseProcFS(), DevFS: h.baseDevFS()})
		if err != nil {
			t.Fatal(err)
		}
		err = d2.Start(context.Background())
		if err == nil || !strings.Contains(err.Error(), lid) {
			t.Fatalf("Start(slots with surviving cgroup lease) = %v, want error naming %s", err, lid)
		}
		var startsAfter int
		_ = st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM daemon_starts").Scan(&startsAfter)
		})
		if startsAfter != startsBefore {
			t.Fatalf("daemon_starts changed from %d to %d on refused mode change", startsBefore, startsAfter)
		}
	})

	t.Run("slots to cgroup refused while slots lease survives, allowed after release with reset_cause=none", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.cfg.Mode = contractv1.ModeSlots
		h.start()
		_, sec := h.openClient(600)
		_, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-6b", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		lid := lv["lease_id"].(string)
		h.stop()

		// Switch to cgroup while slots lease is still granted -> refused.
		h.cfg.Mode = contractv1.ModeCgroup
		if err := h.startCgroup(false); err == nil || !strings.Contains(err.Error(), lid) {
			t.Fatalf("Start(cgroup with surviving slots lease) = %v, want error naming %s", err, lid)
		}

		// Restart in slots, release lease, then switch to cgroup -> succeeds with reset_cause='none'.
		h.cfg.Mode = contractv1.ModeSlots
		h.start()
		h.releaseLeaseJSON(sec, lid, "success")
		h.stop()

		h.cfg.Mode = contractv1.ModeCgroup
		h.mustStartCgroup()
		var resetCause string
		_ = h.st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(), "SELECT reset_cause FROM daemon_starts ORDER BY epoch DESC LIMIT 1").Scan(&resetCause)
		})
		if resetCause != "none" {
			t.Fatalf("reset_cause after clean slots->cgroup switch = %q, want 'none'", resetCause)
		}
	})
}

// R6-7: Absence from ListUnits only counts when confirmed by GetUnitProperties + popAbsent.
func TestR6_7_AbsenceFromListUnitsConfirmedByFreshInspect(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	_, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r6-7", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)
	h.host.setPopulated(slice, true, false)
	h.releaseLeaseJSON(sec, lid, "success")

	// Restart daemon with ListUnits omitting the draining slice, while GetUnitProperties & cgroup.events still show it populated.
	h.stop()
	h.host.mu.Lock()
	h.host.listUnitsOmit[slice] = true
	h.host.mu.Unlock()
	h.mustStartCgroup()

	// Lease MUST remain draining (NOT ended with reset receipt!).
	_, cur := h.getLeaseJSON(sec, lid)
	if cur["state"] != "draining" {
		t.Fatalf("draining lease omitted from ListUnits = %v, want draining", cur["state"])
	}
}

// R6-8: Crash-only on D-Bus disconnect and on live user-manager identity change.
func TestR6_8_CrashOnlyOnDisconnectAndManagerIdentityChange(t *testing.T) {
	t.Run("ErrManagerDisconnected sets health failing and signals Fatal()", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()

		h.host.mu.Lock()
		h.host.listUnitsErr = fmt.Errorf("closed: %w", ErrManagerDisconnected)
		h.host.mu.Unlock()
		h.d.triggerReconcile()

		select {
		case err := <-h.d.Fatal():
			if !errors.Is(err, ErrManagerDisconnected) {
				t.Fatalf("Fatal() = %v, want ErrManagerDisconnected", err)
			}
		case <-livewait.After():
			t.Fatal("timed out waiting for Fatal() on disconnect")
		}
		hl := h.d.buildHealth()
		if hl.Status != contractv1.HealthStatusFailing {
			t.Fatalf("health after disconnect = %s, want failing", hl.Status)
		}
	})

	t.Run("manager identity change while running sets health failing and signals Fatal()", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()

		// Simulate systemd --user restarting under a new PID while daemon is running.
		h.host.setManager(200, 99999)
		h.d.triggerReconcile()

		select {
		case err := <-h.d.Fatal():
			if !strings.Contains(err.Error(), "manager identity changed") {
				t.Fatalf("Fatal() = %v, want manager identity changed", err)
			}
		case <-livewait.After():
			t.Fatal("timed out waiting for Fatal() on manager identity change")
		}
		if hl := h.d.buildHealth(); hl.Status != contractv1.HealthStatusFailing {
			t.Fatalf("health = %s, want failing", hl.Status)
		}
	})
}

// R6-9: Missing cgroup controller delegation sets EnforcementDown and blocks grants until restored.
func TestR6_9_MissingDelegationBlocksGrants(t *testing.T) {
	h := newR6CgroupHarness(t, func(rh *r6Harness) {
		rh.host.setDelegation(false)
	})
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r6-9", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || lv["state"] != "queued" {
		t.Fatalf("submit under missing delegation = %d %v, want 201 queued", code, lv)
	}
	w := lv["wait"].(map[string]any)
	rs := w["reasons"].([]any)
	if len(rs) == 0 || rs[0].(map[string]any)["reason"] != "enforcement_unavailable" {
		t.Fatalf("wait reasons = %v, want enforcement_unavailable", rs)
	}

	// Restore delegation and trigger reconcile -> lease gets granted.
	h.host.setDelegation(true)
	h.d.triggerReconcile()
	h.awaitLeaseState(sec, lv["lease_id"].(string), "granted")
}

// R6-10: Phase B fails closed on inspect error (stays recovering & retries); class slice resolves lost JobRemoved.
func TestR6_10_PhaseBFailsClosedOnInspectError(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)
	_, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r6-10", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)
	h.stop()

	// On restart, GetUnitProperties fails for L's slice while ListUnits succeeds -> Phase B MUST stay recovering.
	h.host.mu.Lock()
	h.host.getPropsErr[slice] = errors.New("temporary inspect failure")
	h.host.mu.Unlock()
	if err := h.startCgroup(false); err != nil {
		t.Fatal(err)
	}
	// Give phase B one attempt to run and fail closed.
	time.Sleep(50 * time.Millisecond)
	if snap := h.d.snap.Load(); snap == nil || !snap.recovering {
		t.Fatal("Phase B exited recovery despite failed slice inspection!")
	}

	// Clear inspect error and advance 5 s -> Phase B retries and completes.
	h.host.mu.Lock()
	delete(h.host.getPropsErr, slice)
	h.host.mu.Unlock()
	h.clk.Advance(5 * time.Second)
	h.waitPhaseBDone()
}

// R6-11: One 10 s deadline covers start+job+inspect (not 20 s), and cleanup StopUnit is detached from submit reply.
func TestR6_11_SingleTenSecondPrepDeadlineAndDetachedCleanup(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	startEntered := make(chan struct{}, 1)
	inspectEntered := make(chan struct{}, 1)
	stopEntered := make(chan struct{}, 1)
	releaseStop := make(chan struct{})
	defer close(releaseStop)

	h.host.mu.Lock()
	h.host.startHook = func(ctx context.Context, name string, props []UnitProperty, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		h.host.mu.Lock()
		h.host.createSliceLocked(name, 200, systemdUnsetUint64, systemdUnsetUint64, false)
		h.host.mu.Unlock()
		// Arm the 6 s job-completion timer BEFORE signaling startEntered so clk.Advance(6s) fires it reliably.
		t6 := h.clk.TimerAt(h.clk.Boot() + 6*time.Second)
		go func() {
			defer t6.Stop()
			select {
			case <-t6.C():
				ch <- "done"
			case <-ctx.Done():
			}
		}()
		select {
		case startEntered <- struct{}{}:
		default:
		}
		return true, nil
	}
	var blockedInspectOnce atomic.Bool
	h.host.getPropsHook = func(ctx context.Context, name string) (map[string]any, error, bool) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return nil, nil, false
		}
		if !blockedInspectOnce.CompareAndSwap(false, true) {
			return nil, nil, false
		}
		select {
		case inspectEntered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err(), true
	}
	h.host.stopHook = func(_ context.Context, name, _ string, ch chan<- string) (bool, error) {
		select {
		case stopEntered <- struct{}{}:
		default:
		}
		<-releaseStop
		if ch != nil {
			ch <- "done"
		}
		return true, nil
	}
	h.host.mu.Unlock()

	subDone := make(chan int, 1)
	go func() {
		code, _ := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-11", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		subDone <- code
	}()

	<-startEntered
	h.clk.Advance(6 * time.Second)
	<-inspectEntered
	// Only 4 s remain of the SINGLE 10 s prep deadline (NOT 10 more seconds!).
	h.clk.Advance(4 * time.Second)

	// Submit reply MUST return immediately even while cleanup StopUnit is blocked!
	select {
	case code := <-subDone:
		if code != http.StatusCreated {
			t.Fatalf("submit status = %d, want 201", code)
		}
	case <-livewait.After():
		t.Fatal("submit reply waited past 10 s total deadline or blocked on cleanup StopUnit")
	}
	select {
	case <-stopEntered:
	case <-livewait.After():
		t.Fatal("detached cleanup StopUnit was not enqueued")
	}
}

// R6-12: Worker callback (cmdFinishPrep) runs due work first, so an already-due session expiry beats grant commit.
func TestR6_12_WorkerCallbackRunsDueWorkFirst(t *testing.T) {
	h := newR6CgroupHarness(t, func(h *r6Harness) { h.hasGPU = false }) // no periodic GPU-scan due work to race with
	h.mustStartCgroup()
	_, sec := h.openClient(30) // 30 s TTL
	ctx := context.Background()

	inPrep := make(chan struct{}, 1)
	releasePrep := make(chan struct{})
	h.host.mu.Lock()
	h.host.getPropsHook = func(ctx context.Context, name string) (map[string]any, error, bool) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return nil, nil, false
		}
		select {
		case inPrep <- struct{}{}:
		default:
		}
		select {
		case <-releasePrep:
		case <-ctx.Done():
			return nil, ctx.Err(), true
		}
		return nil, nil, false
	}
	h.host.mu.Unlock()

	// Age the session to 29 s one second at a time, waiting for the writer between advances so no
	// measured writer turn ever spans an advance and mistakes it for a writer_stall (R6-12, writer_stall.go).
	for range 29 {
		h.clk.Advance(time.Second)
		if err := h.d.WaitForWriter(ctx); err != nil {
			t.Fatalf("WaitForWriter: %v", err)
		}
	}

	subCh := make(chan map[string]any, 1)
	go func() {
		_, m := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-12", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		subCh <- m
	}()

	<-inPrep
	// The submit's own writer turn may still be mid-flight when the goroutine it launched reaches
	// the prep gate; wait for the writer again so that turn's stall measurement is already recorded
	// against the pre-advance clock before this test moves it.
	if err := h.d.WaitForWriter(ctx); err != nil {
		t.Fatalf("WaitForWriter: %v", err)
	}

	// Hold timer delivery so the writer's own TTL wake-up cannot expire the session first: cmdFinishPrep,
	// posted once prep is released below, must be the command whose due-work check finds it expired.
	h.clk.HoldTimers()
	defer h.clk.ReleaseTimers()
	h.clk.Advance(time.Second) // 30 s total: exactly due, well inside the 10 s preparation budget
	close(releasePrep)

	lv := <-subCh
	if lv["state"] == "granted" {
		t.Fatalf("grant beat already-due session expiry: %v", lv)
	}
	if lv["state"] != "cancelled" || lv["end_reason"] != "session_expired" {
		t.Fatalf("lease state = %v/%v, want cancelled/session_expired", lv["state"], lv["end_reason"])
	}

	var stalls int
	if err := h.st.Read(ctx, func(tx store.Tx) error {
		return tx.QueryRowContext(ctx, "SELECT count(*) FROM events WHERE kind = ?", string(contractv1.KindWriterStall)).Scan(&stalls)
	}); err != nil {
		t.Fatalf("count writer_stall events: %v", err)
	}
	if stalls != 0 {
		t.Fatalf("writer_stall events = %d, want 0", stalls)
	}
}

// R6-13: Failed try-once prep ends immediately with no retry timer left in ws.leaseRetryAt.
func TestR6_13_FailedTryOnceEndsWithoutRetryLoop(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	h.host.mu.Lock()
	h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, _ chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); isLease {
			return true, errors.New("systemd refused")
		}
		return false, nil
	}
	h.host.mu.Unlock()

	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r6-13", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none", "wait_timeout_s": 0,
	})
	if code != http.StatusCreated || lv["state"] != "timed_out" || lv["end_reason"] != "wait_timeout" {
		t.Fatalf("failed try-once prep = %d %v, want timed_out(wait_timeout)", code, lv)
	}
	if snap := h.d.snap.Load(); len(snap.retryAt) != 0 {
		t.Fatalf("retryAt not empty after failed try-once: %v", snap.retryAt)
	}

	// Advancing clock 30 s must not spin or create extra events.
	var evBefore int
	_ = h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM events").Scan(&evBefore)
	})
	h.clk.Advance(30 * time.Second)
	time.Sleep(50 * time.Millisecond)
	var evAfter int
	_ = h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM events").Scan(&evAfter)
	})
	if evAfter != evBefore {
		t.Fatalf("unexpected events during 30 s after failed try-once: %d -> %d", evBefore, evAfter)
	}
}

// R6-14: A blocked ProcFS GPU scan runs in the worker and never blocks writer heartbeats.
func TestR6_14_SlowHostReadsDoNotBlockWriter(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	sid, sec := h.openClient(600)

	scanEntered := make(chan struct{}, 1)
	releaseScan := make(chan struct{})
	defer close(releaseScan)

	h.host.mu.Lock()
	h.host.procBlockFn = func(path string) {
		if path == "." {
			select {
			case scanEntered <- struct{}{}:
			default:
			}
			<-releaseScan
		}
	}
	h.host.mu.Unlock()

	// Advance 30 s to trigger the GPU scan on timerHostWorkerLoop.
	h.clk.Advance(30 * time.Second)
	select {
	case <-scanEntered:
	case <-livewait.After():
		t.Fatal("GPU scan did not start")
	}

	// While scanGPUHolders is blocked on ProcFS, heartbeat MUST succeed promptly on the writer!
	hbDone := make(chan int, 1)
	go func() {
		code, _ := h.doRaw(false, http.MethodPost, "/v1/sessions/"+sid+"/heartbeat", sec, []byte(`{}`), contractVal)
		hbDone <- code
	}()
	select {
	case code := <-hbDone:
		if code != http.StatusOK {
			t.Fatalf("heartbeat while GPU scan blocked = %d, want 200", code)
		}
	case <-livewait.After():
		t.Fatal("writer heartbeat was blocked by slow ProcFS GPU scan!")
	}
}

// After a crash the new daemon reads the surviving slice counters during reclaim.
func TestR6_15_ReceiptFromSurvivingCounters(t *testing.T) {
	t.Run("failed drain commit recovers usage at startup", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openClient(600)

		_, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-15a", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		lid := lv["lease_id"].(string)
		slice := leaseSliceName(enum.ClassWork, lid)
		h.host.setPopulated(slice, true, false)
		h.releaseLeaseJSON(sec, lid, "success")

		// Set usage U1, fail next commit, empty slice -> the drain commit fails.
		h.host.setUsageValues(slice, 55555, 8192)
		h.st.FailNextCommit(errors.New("transient"))
		h.host.setPopulated(slice, false, true)
		_ = h.d.syncHostEvents(context.Background())

		h.awaitFatal("transient")
		h.stop()

		// The replacement daemon sees the final counters.
		h.host.setUsageValues(slice, 99999, 16384)
		h.mustStartCgroup()
		final := h.awaitLeaseState(sec, lid, "released")
		usage := final["usage"].(map[string]any)
		if usage["measured"] != true || int64(usage["cpu_usec"].(float64)) != 99999 {
			t.Fatalf("recovered usage = %v, want cpu_usec=99999", usage)
		}
	})

	t.Run("recreated granted slice yields unmeasured receipt", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openClient(600)

		_, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r6-15b", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		lid := lv["lease_id"].(string)
		slice := leaseSliceName(enum.ClassWork, lid)

		// Remove slice while granted -> live reconcile recreates it and marks counters lost.
		h.host.removeSlice(slice, true)
		_ = h.d.syncHostEvents(context.Background())
		deadline := time.Now().Add(livewait.Limit())
		for time.Now().Before(deadline) {
			h.host.mu.Lock()
			_, back := h.host.units[slice]
			h.host.mu.Unlock()
			if back && !h.d.isConfirmBlockedInMem(lid) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		_, rel := h.releaseLeaseJSON(sec, lid, "success")
		usage := rel["usage"].(map[string]any)
		if usage["measured"] != false {
			t.Fatalf("usage after recreated slice = %v, want measured=false", usage)
		}
	})
}

// R6-16: Confirm pins peer with SO_PEERPIDFD and denies confirm when pinning is unavailable.
func TestR6_16_ConfirmRequiresPeerPidfdPin(t *testing.T) {
	// With real SO_PEERPIDFD enabled (default on Linux 7.0), confirm succeeds when placed in slice.
	h1 := newR6CgroupHarness(t)
	h1.mustStartCgroup()
	_, sec1 := h1.openClient(600)
	_, lv1 := h1.submitLeaseJSON(sec1, map[string]any{
		"request_id": "r6-16-ok", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	lid1 := lv1["lease_id"].(string)
	h1.host.setSelfCgroup(leaseSliceName(enum.ClassWork, lid1))
	if code, body := h1.confirmLeaseJSON(lid1); code != http.StatusOK {
		t.Fatalf("confirm with real SO_PEERPIDFD = %d %v, want 200", code, body)
	}

	// With peer pidfd pinning unavailable (disablePeerPidfd=true), confirm MUST be denied (403 not_placed).
	h2 := newR6CgroupHarness(t, func(rh *r6Harness) {
		rh.mutateD = func(d *Daemon) {
			d.disablePeerPidfd = true
		}
	})
	h2.mustStartCgroup()
	_, sec2 := h2.openClient(600)
	_, lv2 := h2.submitLeaseJSON(sec2, map[string]any{
		"request_id": "r6-16-deny", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	lid2 := lv2["lease_id"].(string)
	h2.host.setSelfCgroup(leaseSliceName(enum.ClassWork, lid2))
	if code, body := h2.confirmLeaseJSON(lid2); code != http.StatusForbidden {
		t.Fatalf("confirm without peer pidfd pin = %d %v, want 403 not_placed", code, body)
	}
}

// An alert commit failure stops the daemon with the original error.
func TestR6_17_ThrottleAlertCommitIsFatal(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	_, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r6-17", "class": "work", "cpu_tokens": 2, "mem_mib": 512, "gpu": "none",
	})
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)
	memEvPath := sliceRelPath(slice) + "/memory.events"

	// Increment memory.events high from 0 -> 1 while FailNextCommit is armed.
	h.host.mu.Lock()
	h.host.cgFiles[memEvPath] = []byte("low 0\nhigh 1\nmax 0\noom 0\noom_kill 0\n")
	h.host.mu.Unlock()
	h.st.FailNextCommit(errors.New("transient"))
	h.host.events <- CgroupEvent{Path: memEvPath}
	_ = h.d.syncHostEvents(context.Background())

	h.awaitFatal("transient")

}

// R6-20: Failed preparation (SetUnitProperties fails on wrong-property unit) runs cleanup and stops the leftover slice.
func TestR6_20_FailedPrepRunsCleanupPass(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	// Force every new lease slice to start with wrong CPUWeight AND fail SetUnitProperties.
	h.host.mu.Lock()
	h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		h.host.mu.Lock()
		h.host.createSliceLocked(name, 999, systemdUnsetUint64, systemdUnsetUint64, false)
		h.host.setPropsErr[name] = errors.New("set property denied")
		h.host.mu.Unlock()
		if ch != nil {
			ch <- "done"
		}
		return true, nil
	}
	h.host.mu.Unlock()

	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r6-20", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none", "wait_timeout_s": 0,
	})
	if code != http.StatusCreated || lv["state"] != "timed_out" {
		t.Fatalf("submit = %d %v, want timed_out", code, lv)
	}
	slice := leaseSliceName(enum.ClassWork, lv["lease_id"].(string))

	// Cleanup pass MUST stop the leftover empty slice!
	deadline := time.Now().Add(livewait.Limit())
	for time.Now().Before(deadline) {
		h.host.mu.Lock()
		stopped := slices.Contains(h.host.stoppedSlices, slice)
		h.host.mu.Unlock()
		if stopped {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("leftover slice %s was not stopped after failed prep", slice)
}

// R6-21: A StopUnit job returning "failed" counts as failed (not stopped) and leaves watches intact.
func TestR6_21_FailedStopJobCountsAsFailed(t *testing.T) {
	h := newR6CgroupHarness(t)
	orphan := leaseSliceName(enum.ClassWork, "0193a5c0-0000-7000-8000-000000000099")
	h.host.mu.Lock()
	h.host.createSliceLocked(orphan, 100, systemdUnsetUint64, systemdUnsetUint64, false)
	h.host.stopJobRes[orphan] = "failed"
	h.host.mu.Unlock()

	h.mustStartCgroup()

	var payloadJSON string
	err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT payload_json FROM events WHERE kind = 'reclaim_done' ORDER BY seq DESC LIMIT 1").Scan(&payloadJSON)
	})
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(payloadJSON), &payload)
	if got := int(payload["slices_stopped"].(float64)); got != 0 {
		t.Fatalf("reclaim_done.slices_stopped = %d, want 0 when StopUnit job failed", got)
	}
}

// R6-22: GPU scan deduplicates by (pid, startTicks) and per DRM client identity.
func TestR6_22_GPUScanDeduplicatesPIDReuseAndDRMClients(t *testing.T) {
	// 1. Two render FDs with the same DRM client ID must be summed once, not double-counted.
	fhost := newR6FakeHost()
	fhost.procFiles["42/stat"] = []byte("42 (ffmpeg) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 777 0 0\n")
	fhost.procFiles["42/comm"] = []byte("ffmpeg\n")
	fhost.procFiles["42/cgroup"] = []byte("0::/other.slice/run.service\n")
	fhost.procSymlinks["42/fd/3"] = "/dev/dri/renderD128"
	fhost.procSymlinks["42/fd/4"] = "/dev/dri/renderD128"
	fdinfo := "drm-driver:\ti915\ndrm-pdev:\t0000:00:02.0\ndrm-client-id:\t9\ndrm-engine-render:\t1000 ns\ndrm-memory-vram:\t2048 KiB\n"
	fhost.procFiles["42/fdinfo/3"] = []byte(fdinfo)
	fhost.procFiles["42/fdinfo/4"] = []byte(fdinfo)

	samples, err := scanGPUHolders(r6ProcFS{h: fhost, bootID: regBootID1})
	if err != nil || len(samples) != 1 {
		t.Fatalf("scanGPUHolders = %+v, %v; want 1 sample", samples, err)
	}
	if samples[0].engineNs != 1000 || samples[0].vramBytes != 2048*1024 || samples[0].startTicks != 777 {
		t.Fatalf("deduped sample = %+v, want engineNs=1000 vramBytes=%d startTicks=777", samples[0], 2048*1024)
	}

	// 2. PID reuse (same PID 42, different startTicks 888) gets a fresh first_seen and emits detected again.
	_, tracked1, det1, _ := classifyGPUHolders(r6CgroupRoot, nil, samples, nil, 1000)
	if !det1 {
		t.Fatal("first detection did not emit detected")
	}
	reused := samples
	reused[0].startTicks = 888
	unleased2, _, det2, _ := classifyGPUHolders(r6CgroupRoot, nil, reused, tracked1, 5000)
	if !det2 {
		t.Fatal("reused PID with new startTicks did not emit gpu_unleased_detected")
	}
	if len(unleased2) != 1 || string(unleased2[0].FirstSeen) != string(tsFromMs(5000)) {
		t.Fatalf("reused PID FirstSeen = %q, want %q", unleased2[0].FirstSeen, tsFromMs(5000))
	}
}

// R6-23: Reclaim enforces the committed memory ceiling stored on the lease even after config MemMaxPct changes.
func TestR6_23_ReclaimEnforcesCommittedLimits(t *testing.T) {
	h := newR6CgroupHarness(t, func(rh *r6Harness) {
		rh.cfg.MemMaxPct = 150
	})
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	_, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r6-23", "class": "work", "cpu_tokens": 2, "mem_mib": 1024, "gpu": "none",
	})
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)
	h.stop()

	// Change MemMaxPct to 200 and drift slice MemoryMax to 9999 MiB before restarting.
	h.cfg.MemMaxPct = 200
	h.host.mu.Lock()
	h.host.units[slice].memMax = 9999 * mibBytes
	h.host.mu.Unlock()
	h.mustStartCgroup()

	// Phase B MUST restore the committed ceiling (1536 MiB = 150% of 1024), NOT 2048 MiB (200%)!
	h.host.mu.Lock()
	gotMemMax := h.host.units[slice].memMax
	h.host.mu.Unlock()
	wantMemMax := uint64(1536) * mibBytes
	if gotMemMax != wantMemMax {
		t.Fatalf("reclaimed MemoryMax = %d bytes, want %d (committed 1536 MiB, not new config 2048 MiB)", gotMemMax, wantMemMax)
	}
}

// Step 4d (amendment 4a4): No-op live reconcile commits nothing and never resets db_writable
// after a failed grant commit (step-3 pinned rule 2, S-4).
func TestFailedGrantCommitIsFatal(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	gate := make(chan struct{})
	startEntered := make(chan struct{}, 1)
	h.host.mu.Lock()
	h.host.startHook = func(_ context.Context, name string, props []UnitProperty, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		select {
		case startEntered <- struct{}{}:
		default:
		}
		<-gate
		h.host.mu.Lock()
		h.host.createSliceLocked(name, 400, systemdUnsetUint64, systemdUnsetUint64, false)
		h.host.mu.Unlock()
		if ch != nil {
			ch <- "done"
		}
		return true, nil
	}
	h.host.mu.Unlock()

	subDone := make(chan int, 1)
	go func() {
		code, _ := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "s4-noop-reconcile", "class": "work", "cpu_tokens": 4, "mem_mib": 0, "gpu": "none",
		})
		subDone <- code
	}()

	<-startEntered
	h.st.FailNextCommit(errors.New("injected grant commit failure"))
	close(gate)

	if code := <-subDone; code != http.StatusInternalServerError {
		t.Fatalf("submit status = %d, want 500", code)
	}

	h.awaitFatal("injected grant commit failure")

}
