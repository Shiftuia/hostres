package fakehost

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/daemon"
)

// ---- the cgroup tree and its on-disk mirror ----

// putLocked writes one file of the tree.
func (f *Host) putLocked(p string, data []byte) {
	f.cg[p] = data
	if f.dir != "" {
		f.writeDiskLocked(p, data)
	}
}

// writeDiskLocked mirrors one file. A file of the same length is rewritten in place, so an inotify watch on it
// (cgroup.events keeps its length) sees one change; any other is built in stage and renamed into place, so a
// reader never sees it half written.
func (f *Host) writeDiskLocked(p string, data []byte) {
	full := filepath.Join(f.dir, filepath.FromSlash(p))
	if st, err := os.Stat(full); err == nil && st.Size() == int64(len(data)) {
		fh, err := os.OpenFile(full, os.O_WRONLY, 0)
		if err != nil {
			f.t.Errorf("fake cgroupfs: %v", err)
			return
		}
		defer func() { _ = fh.Close() }()
		if _, err := fh.WriteAt(data, 0); err != nil {
			f.t.Errorf("fake cgroupfs: %v", err)
		}
		return
	}
	f.trashN++
	tmp := filepath.Join(f.stage, fmt.Sprintf("file%d", f.trashN))
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		f.t.Errorf("fake cgroupfs: %v", err)
		return
	}
	if err := os.Rename(tmp, full); err != nil {
		f.t.Errorf("fake cgroupfs: %v", err)
	}
}

// mkdirLocked creates dir with its files. On disk the directory is built in stage and renamed into place, so
// a watcher of its parent never sees it without its files.
func (f *Host) mkdirLocked(dir string, files map[string][]byte) {
	f.dirs[dir] = true
	f.nextInode++
	f.dirInodes[dir] = f.nextInode
	for name, data := range files {
		f.cg[dir+"/"+name] = data
	}
	if f.dir == "" {
		return
	}
	f.trashN++
	tmp := filepath.Join(f.stage, fmt.Sprintf("dir%d", f.trashN))
	if err := os.Mkdir(tmp, 0o700); err != nil {
		f.t.Errorf("fake cgroupfs: %v", err)
		return
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(tmp, name), data, 0o600); err != nil {
			f.t.Errorf("fake cgroupfs: %v", err)
		}
	}
	if err := os.Rename(tmp, filepath.Join(f.dir, filepath.FromSlash(dir))); err != nil {
		f.t.Errorf("fake cgroupfs: %v", err)
	}
}

// mirrorAllLocked replaces the on-disk tree with the one in memory (a boot).
func (f *Host) mirrorAllLocked() {
	if f.dir == "" {
		return
	}
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		f.t.Errorf("fake cgroupfs: %v", err)
		return
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(f.dir, e.Name())); err != nil {
			f.t.Errorf("fake cgroupfs: %v", err)
		}
	}
	for _, d := range slices.Sorted(maps.Keys(f.dirs)) {
		if err := os.MkdirAll(filepath.Join(f.dir, filepath.FromSlash(d)), 0o700); err != nil {
			f.t.Errorf("fake cgroupfs: %v", err)
		}
	}
	for p, data := range f.cg {
		if err := os.WriteFile(filepath.Join(f.dir, filepath.FromSlash(p)), data, 0o600); err != nil {
			f.t.Errorf("fake cgroupfs: %v", err)
		}
	}
}

// mkSliceLocked creates the directory of a slice and of its parent slices that are missing, each with the
// cgroup v2 files the daemon reads, default limits and all counters zero.
func (f *Host) mkSliceLocked(name string) string {
	p := SlicePath(name)
	segs := strings.Split(p, "/")
	for i := range segs {
		dir := strings.Join(segs[:i+1], "/")
		if f.dirs[dir] {
			continue
		}
		files := usageFiles(Usage{})
		maps.Copy(files, limitFiles(DefaultUnit()))
		files["cgroup.events"] = []byte("populated 0\nfrozen 0\n")
		files["cgroup.controllers"] = []byte("cpu memory pids\n")
		f.mkdirLocked(dir, files)
	}
	return p
}

func (f *Host) writeLimitsLocked(dir string, u Unit) {
	for file, data := range limitFiles(u) {
		f.putLocked(dir+"/"+file, data)
	}
}

// removeDirLocked removes dir and everything under it, and tells the watchers of paths under it unless the
// notification is lost (notify false).
func (f *Host) removeDirLocked(dir string, notify bool) {
	for p := range f.cg {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			delete(f.cg, p)
		}
	}
	found := false
	for p := range f.dirs {
		if p == dir || strings.HasPrefix(p, dir+"/") {
			delete(f.dirs, p)
			delete(f.dirInodes, p)
			found = true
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
	if f.dir != "" && found {
		f.trashN++
		trash := filepath.Join(f.stage, fmt.Sprintf("trash%d", f.trashN))
		if err := os.Rename(filepath.Join(f.dir, filepath.FromSlash(dir)), trash); err == nil {
			_ = os.RemoveAll(trash)
		}
	}
}

// populatedLocked reports whether a slice directory has a unit (a child directory) under it.
func (f *Host) populatedLocked(dir string) bool {
	for p := range f.dirs {
		if strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

func (f *Host) setPopulatedLocked(dir string, notify bool) {
	v := "0"
	if f.populatedLocked(dir) {
		v = "1"
	}
	f.putLocked(dir+"/cgroup.events", []byte("populated "+v+"\nfrozen 0\n"))
	if w := f.watcher; notify && w != nil && w.paths[dir+"/cgroup.events"] {
		w.sendLocked(daemon.CgroupEvent{Path: dir + "/cgroup.events"})
	}
}

// ---- what the tests do to the host (none of this goes through the daemon) ----

// PlaceUnit is a client starting unit with Slice=slice through the user manager (StartTransientUnit,
// systemd-run --slice): a missing slice is created implicitly with default properties, the unit's cgroup holds
// the payload, and the slice becomes populated. Each pid given is a process of the unit: /proc/<pid>/cgroup
// names the unit.
func (f *Host) PlaceUnit(slice, unit string, pids ...int) {
	f.placeUnit(slice, unit, true, pids)
}

// PlaceUnitUnseen is PlaceUnit whose cgroup.events notification was lost.
func (f *Host) PlaceUnitUnseen(slice, unit string) {
	f.placeUnit(slice, unit, false, nil)
}

func (f *Host) placeUnit(slice, unit string, notify bool, pids []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.units[slice]; !ok {
		u := DefaultUnit()
		f.units[slice] = &u
	}
	dir := f.mkSliceLocked(slice)
	files := map[string][]byte{"cgroup.events": []byte("populated 1\nfrozen 0\n"), "cgroup.procs": {}}
	if f.dirs[dir+"/"+unit] {
		for name, data := range files {
			f.putLocked(dir+"/"+unit+"/"+name, data)
		}
	} else {
		f.mkdirLocked(dir+"/"+unit, files)
	}
	for _, pid := range pids {
		f.proc[strconv.Itoa(pid)+"/cgroup"] = []byte("0::" + CgRoot + "/" + dir + "/" + unit + "\n")
	}
	f.clientUnits[unit] = slice
	f.setPopulatedLocked(dir, notify)
	f.notifyLocked()
}

// SetProcs rewrites a placed unit's cgroup.procs with its processes, as the kernel lists them.
func (f *Host) SetProcs(slice, unit string, pids []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setProcsLocked(slice, unit, pids)
	f.notifyLocked()
}

func (f *Host) setProcsLocked(slice, unit string, pids []int) {
	rel := SlicePath(slice) + "/" + unit
	if !f.dirs[rel] {
		return
	}
	var b strings.Builder
	for _, pid := range pids {
		b.WriteString(strconv.Itoa(pid) + "\n")
	}
	f.putLocked(rel+"/cgroup.procs", []byte(b.String()))
}

// RunProcs puts fake processes (pid → comm) in a placed unit: its cgroup.procs lists them and /proc has their
// comm, cgroup and stat.
func (f *Host) RunProcs(slice, unit string, procs map[int]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pids := slices.Sorted(maps.Keys(procs))
	for _, pid := range pids {
		p := strconv.Itoa(pid)
		f.proc[p+"/comm"] = []byte(procs[pid] + "\n")
		f.proc[p+"/cgroup"] = []byte("0::" + SliceCgroup(slice) + "/" + unit + "\n")
		f.proc[p+"/stat"] = []byte(StatLine(pid, procs[pid], 7000+int64(pid)))
	}
	f.setProcsLocked(slice, unit, pids)
	f.notifyLocked()
}

// ListUnit makes ListUnits show a unit with no cgroup in this tree, in state active or failed (a run unit).
func (f *Host) ListUnit(name, activeState string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listedOnly[name] = activeState
	f.notifyLocked()
}

// UnitExits is the payload's unit ending: its cgroup goes, and the slice is empty once no unit is left.
func (f *Host) UnitExits(slice, unit string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := SlicePath(slice)
	f.removeDirLocked(dir+"/"+unit, true)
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
	delete(f.leftover, unit)
	f.notifyLocked()
}

// UnitStopsLeavingProcs is a placed unit whose main process exited while its other processes live on (KillMode=
// process or none, or a process that survives SIGKILL): the unit reads state ("inactive" or "failed") over D-Bus,
// its cgroup keeps its processes and the slice stays populated. StopUnit then changes nothing, as for any unit
// already stopped; only KillUnit or UnitExits empties the cgroup.
func (f *Host) UnitStopsLeavingProcs(slice, unit, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.dirs[SlicePath(slice)+"/"+unit] {
		f.errorf("UnitStopsLeavingProcs(%s, %s): the unit is not placed", slice, unit)
		return
	}
	f.leftover[unit] = state
	f.notifyLocked()
}

// UnitExitsUnseen is UnitExits whose cgroup.events notification is lost: the unit cgroup disappears and
// populated becomes 0 without firing the slice's cgroup.events watch.
func (f *Host) UnitExitsUnseen(slice, unit string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := SlicePath(slice)
	f.removeDirLocked(dir+"/"+unit, true)
	if f.dirs[dir] {
		f.setPopulatedLocked(dir, false)
	}
	f.notifyLocked()
}

// HintCgroupEvents delivers a population hint even if the old directory's watch was lost.
func (f *Host) HintCgroupEvents(slice string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watcher.sendLocked(daemon.CgroupEvent{Path: SlicePath(slice) + "/cgroup.events"})
}

// RemoveSlice is a slice that disappears behind the daemon's back (an operator, a manager hiccup): the unit and
// its directory go, and its watchers see the removal.
func (f *Host) RemoveSlice(slice string) { f.removeSlice(slice, true) }

// RemoveSliceUnseen drops the removal notification, so the reader must check identity itself.
func (f *Host) RemoveSliceUnseen(slice string) { f.removeSlice(slice, false) }

func (f *Host) removeSlice(slice string, notify bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.units, slice)
	f.removeDirLocked(SlicePath(slice), notify)
	f.notifyLocked()
}

// CreateSlice seeds a previously configured lease slice with swap disabled.
func (f *Host) CreateSlice(slice string, cpuWeight, memHigh, memMax uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := Unit{CPUWeight: cpuWeight, MemoryHigh: memHigh, MemoryMax: memMax, MemorySwapMax: 0}
	f.units[slice] = &u
	f.writeLimitsLocked(f.mkSliceLocked(slice), u)
	f.notifyLocked()
}

// SetMemoryHigh models an existing slice configured by an older daemon.
func (f *Host) SetMemoryHigh(slice string, limit uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.units[slice]
	u.MemoryHigh = limit
	f.writeLimitsLocked(SlicePath(slice), *u)
}

// SetUsage sets what the slice's accounting files report.
func (f *Host) SetUsage(slice string, u Usage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := SlicePath(slice)
	for file, data := range usageFiles(u) {
		f.putLocked(dir+"/"+file, data)
	}
}

// SetUnreadable makes one cgroup file of the slice fail to open with EACCES.
func (f *Host) SetUnreadable(slice, file string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unreadable[SlicePath(slice)+"/"+file] = true
}

func (f *Host) OmitUnitFromList(slice string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.omitFromList[slice] = true
}

// SkewKernelLimits rewrites the kernel's limit files of the slice while the unit keeps the limits D-Bus
// reports: the configured-versus-effective gap systemd cannot see.
func (f *Host) SkewKernelLimits(slice string, u Unit) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeLimitsLocked(SlicePath(slice), u)
	f.notifyLocked()
}

// SetKernelLimitsStuck controls whether SetUnitProperties updates the kernel files.
func (f *Host) SetKernelLimitsStuck(slice string, stuck bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.kernelStuck == nil {
		f.kernelStuck = map[string]bool{}
	}
	f.kernelStuck[slice] = stuck
}

// CgroupFile returns the trimmed content of one cgroup file of the slice.
func (f *Host) CgroupFile(slice, file string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.TrimSpace(string(f.cg[SlicePath(slice)+"/"+file]))
}

// UnitProps returns the limits D-Bus reports for the unit.
func (f *Host) UnitProps(slice string) (Unit, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, ok := f.units[slice]
	if !ok {
		return Unit{}, false
	}
	return *u, true
}

// BumpMemEvents is the kernel counting throttling in a slice: memory.events and memory.current change, and a
// watch on memory.events fires.
func (f *Host) BumpMemEvents(slice string, high, max, oomKill, currentBytes int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	dir := f.growMemEventsLocked(slice, high, max, oomKill, currentBytes)
	if w := f.watcher; w != nil && w.paths[dir+"/memory.events"] {
		w.sendLocked(daemon.CgroupEvent{Path: dir + "/memory.events"})
	}
	f.notifyLocked()
}

// GrowMemEventsUnseen is memory.events growing while the notifier loses the event (an inotify queue
// overflow): the files change and no watch fires. Overflow then tells the daemon that events were lost.
func (f *Host) GrowMemEventsUnseen(slice string, high, max, oomKill, currentBytes int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.growMemEventsLocked(slice, high, max, oomKill, currentBytes)
	f.notifyLocked()
}

func (f *Host) growMemEventsLocked(slice string, high, max, oomKill, currentBytes int64) string {
	dir := SlicePath(slice)
	f.putLocked(dir+"/memory.events", memEvents(high, max, oomKill))
	f.putLocked(dir+"/memory.current", fmt.Appendf(nil, "%d\n", currentBytes))
	return dir
}

// Overflow signals the running daemon's notifier Rescan channel: IN_Q_OVERFLOW, events were lost.
func (f *Host) Overflow() {
	f.mu.Lock()
	w := f.watcher
	f.mu.Unlock()
	select {
	case w.rescan <- struct{}{}:
	default: // one pending signal is enough
	}
}

// DelayRemoval takes the watches under slice out of the notifier, so removing the slice sends nothing yet.
// deliver sends the removal events the notifier would have sent.
func (f *Host) DelayRemoval(t testing.TB, slice string) (deliver func()) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.watcher
	var held []string
	for _, file := range []string{"cgroup.events", "memory.events"} {
		p := SlicePath(slice) + "/" + file
		if !w.paths[p] {
			t.Fatalf("the daemon does not watch %s, so its removal cannot be delayed", p)
		}
		delete(w.paths, p)
		held = append(held, p)
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range held {
			w.sendLocked(daemon.CgroupEvent{Path: p, Removed: true})
		}
	}
}

// LateRemoval is the notifier reporting the removal of an earlier slice of this name; the slice that has the
// name now is not touched.
func (f *Host) LateRemoval(slice string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, file := range []string{"cgroup.events", "memory.events"} {
		f.watcher.sendLocked(daemon.CgroupEvent{Path: SlicePath(slice) + "/" + file, Removed: true})
	}
}
