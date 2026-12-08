package fakehost

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing/fstest"

	"github.com/Shiftuia/hostres/daemon"
)

// GateProcRead pauses the next open of one /proc path (meminfo, the boot id, a peer's cgroup) after the bytes
// it returns are sampled.
func (f *Host) GateProcRead(path string) *ReadGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	gate := newReadGate()
	gate.Path = path
	f.procGate = gate
	return gate
}

// ProcFS is /proc as daemon.Options.ProcFS sees it.
func (f *Host) ProcFS() fs.FS { return procFS{f} }

type procFS struct{ f *Host }

var _ fs.ReadLinkFS = procFS{}

// snapshot records the access and returns a copy of /proc, or EACCES for a path another uid hides.
func (p procFS) snapshot(op, name string) (fstest.MapFS, error) {
	f := p.f
	meminfo := op == "open" && name == "meminfo"
	pinned := op == "open" && name == strconv.Itoa(SelfPID)+"/cgroup" && OnStack(PinnedReadFn)
	if !meminfo && !pinned {
		f.guard("ProcFS." + op + " " + name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if meminfo && (OnStack(WriterLoopFn) || OnStack(StoreWriteFn)) {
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

// realProcFile reports whether name is a file of a real process the fake does not know, read from the real
// /proc on a host made to (UseRealProc).
func (f *Host) realProcFile(m fstest.MapFS, name string) bool {
	if _, known := m[name]; known {
		return false
	}
	f.mu.Lock()
	real := f.realProc
	f.mu.Unlock()
	pid, file, _ := strings.Cut(name, "/")
	_, err := strconv.Atoi(pid)
	return real && err == nil && slices.Contains([]string{"stat", "status", "comm", "cmdline"}, file)
}

func (p procFS) Open(name string) (fs.File, error) {
	m, err := p.snapshot("open", name)
	if err != nil {
		return nil, err
	}
	f := p.f
	f.mu.Lock()
	gate := f.procGate
	if gate != nil && gate.Path == name {
		f.procGate = nil
		gate.Writer = OnStack(WriterLoopFn) || OnStack(StoreWriteFn)
		gate.Pinned = OnStack(PinnedReadFn)
		close(gate.Entered)
	} else {
		gate = nil
	}
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate.Resume:
		case <-f.dead:
			return nil, fs.ErrClosed
		}
	}
	if f.realProcFile(m, name) {
		return os.DirFS("/proc").Open(name)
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

// PidOpen is one PidWatcher.Open call.
type PidOpen struct {
	Pid   int
	Ticks int64
}

// pidHandle is one successful Open: its pidfd is held until the daemon calls the release Open returned.
type pidHandle struct {
	PidOpen
	released int
}

// PidWatcher is the pidfd poller of the host's processes.
func (f *Host) PidWatcher() daemon.PidWatcher { return pidWatcher{f} }

type pidWatcher struct{ f *Host }

var _ daemon.PidWatcher = pidWatcher{}

// Open succeeds for a live process whose start ticks match. Its channel closes when ExitPid ends the process.
func (p pidWatcher) Open(pid int, startTicks int64) (<-chan struct{}, func(), error) {
	f := p.f
	f.guard(fmt.Sprintf("PidWatcher.Open %d", pid))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pidCalls++
	f.pidOpens = append(f.pidOpens, PidOpen{pid, startTicks})
	if ticks, ok := f.pids[pid]; !ok || ticks != startTicks {
		return nil, nil, fmt.Errorf("fake pidfd: no process %d with start ticks %d", pid, startTicks)
	}
	ch := make(chan struct{})
	f.pidChans[pid] = append(f.pidChans[pid], ch)
	hd := &pidHandle{PidOpen: PidOpen{pid, startTicks}}
	f.pidHandles = append(f.pidHandles, hd)
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		hd.released++
	}, nil
}

// Failed is the poller-failure signal of the port; FailPids feeds it.
func (p pidWatcher) Failed() <-chan error { return p.f.pidFailed }

// FailPids makes the pidfd poller fail with err.
func (f *Host) FailPids(err error) { f.pidFailed <- err }

// ExitPid ends process pid for the pidfd poller: every channel handed out for it closes, and it cannot be
// opened again. Its /proc entries stay.
func (f *Host) ExitPid(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pids, pid)
	for _, ch := range f.pidChans[pid] {
		close(ch)
	}
	delete(f.pidChans, pid)
	f.notifyLocked()
}

// SetPidTicks changes the start ticks the pidfd poller knows for pid, and nothing in /proc.
func (f *Host) SetPidTicks(pid int, ticks int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pids[pid] = ticks
}

// PidOpens returns every PidWatcher.Open call so far.
func (f *Host) PidOpens() []PidOpen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pidOpens)
}

// PidHandleCount is the number of successful Opens so far.
func (f *Host) PidHandleCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pidHandles)
}

// PidReleased reports whether handle i was released.
func (f *Host) PidReleased(i int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pidHandles[i].released > 0
}

// PidsHeld counts the handles from index from on that are not released yet.
func (f *Host) PidsHeld(from int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, hd := range f.pidHandles[from:] {
		if hd.released == 0 {
			n++
		}
	}
	return n
}
