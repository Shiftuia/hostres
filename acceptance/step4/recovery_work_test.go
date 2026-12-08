package acceptance_test

import (
	"fmt"
	"io/fs"
	"path"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
)

// Track distinct identity reads and directory entries per writer turn. A
// directory file may stay open across turns so count the entries at ReadDir.
type recoveryFSProbe struct {
	turn atomic.Uint64
	mu   sync.Mutex

	identities map[uint64]map[string]bool
	discovered map[uint64]int
	offWriter  int
}

func (p *recoveryFSProbe) recordIdentity(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !fakehost.OnStack(fakehost.WriterLoopFn) {
		p.offWriter++
		return
	}
	turn := p.turn.Load()
	if p.identities[turn] == nil {
		p.identities[turn] = make(map[string]bool)
	}
	p.identities[turn][name] = true
}

// probedCgroupFS counts the slice identity reads and directory entries of CgroupFS for the probe the clock
// holds while a test runs one.
type probedCgroupFS struct {
	fs  fs.StatFS
	clk *fakeClock
}

func (p probedCgroupFS) Stat(name string) (fs.FileInfo, error) {
	info, err := p.fs.Stat(name)
	if probe := p.clk.recoveryProbe.Load(); probe != nil && err == nil && info.IsDir() && fakehost.IsLeaseSlice(path.Base(name)) {
		probe.recordIdentity(name)
	}
	return info, err
}

func (p probedCgroupFS) Open(name string) (fs.File, error) {
	file, err := p.fs.Open(name)
	probe := p.clk.recoveryProbe.Load()
	if err != nil || probe == nil {
		return file, err
	}
	if info, err := file.Stat(); err != nil || !info.IsDir() {
		return file, nil
	}
	if fakehost.IsLeaseSlice(path.Base(name)) {
		probe.recordIdentity(name)
	}
	if dir, ok := file.(fs.ReadDirFile); ok {
		return recoveryDir{ReadDirFile: dir, probe: probe}, nil
	}
	return file, nil
}

type recoveryDir struct {
	fs.ReadDirFile
	probe *recoveryFSProbe
}

func (d recoveryDir) ReadDir(n int) ([]fs.DirEntry, error) {
	entries, err := d.ReadDirFile.ReadDir(n)
	var count int
	for _, entry := range entries {
		if entry.IsDir() && fakehost.IsLeaseSlice(entry.Name()) {
			count++
		}
	}
	if count > 0 {
		p := d.probe
		p.mu.Lock()
		if fakehost.OnStack(fakehost.WriterLoopFn) {
			p.discovered[p.turn.Load()] += count
		} else {
			p.offWriter += count
		}
		p.mu.Unlock()
	}
	return entries, err
}

// 0018 #4. Include the work after the last memory.events read. An orphan
// present only in cgroupfs witnesses that paged discovery reached the end.
func TestPhaseBIdentityChecksAndDiscoveryAreBoundedPerWriterTurn(t *testing.T) {
	const leases, batch = 50, 8
	h := newHarness(t)
	f := h.open("client-a", 600)
	for i := range leases {
		h.acquire(f, leaseReq(fmt.Sprintf("L-%d", i), "work", 0, 16, "none"))
	}
	h.restartDown(time.Second)
	const orphan = "res-work-Lffffffffffff7fffafffffffffffffff.slice"
	h.host.PlaceUnitUnseen(orphan, "orphan.scope")
	h.host.OmitUnitFromList(orphan)
	probe := &recoveryFSProbe{identities: make(map[uint64]map[string]bool), discovered: make(map[uint64]int)}
	h.clk.recoveryProbe.Store(probe)
	defer h.clk.recoveryProbe.Store(nil)

	startPhaseBRetry(t, h)
	reclaimed := h.awaitPhaseB()
	if n := num(t, reclaimed, "payload", "slices_kept"); n != leases {
		t.Errorf("reclaim kept %d slices, want %d", n, leases)
	}
	if n := h.dbInt("SELECT count(*) FROM orphan_slices WHERE unit = ? AND populated = 1", orphan); n != 1 {
		t.Errorf("discovery omitted populated slice %s, absent from ListUnits", orphan)
	}

	probe.mu.Lock()
	defer probe.mu.Unlock()
	var maxIdentities, maxDiscovered int
	for _, paths := range probe.identities {
		maxIdentities = max(maxIdentities, len(paths))
	}
	for _, count := range probe.discovered {
		maxDiscovered = max(maxDiscovered, count)
	}
	if maxIdentities == 0 || maxIdentities > batch {
		t.Errorf("largest phase-B writer turn read %d distinct cgroup identities, want 1..%d", maxIdentities, batch)
	}
	if maxDiscovered == 0 || maxDiscovered > batch {
		t.Errorf("largest phase-B writer turn enumerated %d lease directories, want 1..%d", maxDiscovered, batch)
	}
	if probe.offWriter != 0 {
		t.Errorf("phase B inspected %d cgroup identities or directory entries outside the writer", probe.offWriter)
	}
}
