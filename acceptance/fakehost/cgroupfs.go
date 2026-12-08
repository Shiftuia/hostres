package fakehost

import (
	"bytes"
	"io/fs"
	"path"
	"sync"
	"syscall"
	"testing/fstest"

	"github.com/Shiftuia/hostres/daemon"
)

// ReadGate pauses one open of a host file. Entered is closed once the open reached the gate, and the open goes
// on when Resume is closed (Release closes it once) or the test ends.
type ReadGate struct {
	Writer    bool            // the open ran in a writer turn; set before Entered is closed
	Pinned    bool            // a /proc placement sampled through the peer pin
	Hit       string          // the file whose open stopped the gate
	Path      string          // the one path the gate stops, unless Remaining is set
	Remaining map[string]bool // batch probe: stop on the last distinct file
	When      func() bool     // batch probe: a file counts only while When() holds (evaluated under the host's lock; no port calls)
	Entered   chan struct{}
	Resume    chan struct{}
	Err       error // injected open error after resuming
	once      sync.Once
}

func newReadGate() *ReadGate {
	return &ReadGate{Entered: make(chan struct{}), Resume: make(chan struct{})}
}

// Release lets the paused open go on; later calls do nothing.
func (g *ReadGate) Release() { g.once.Do(func() { close(g.Resume) }) }

func (g *ReadGate) reached(path string) bool {
	if g.Remaining == nil {
		if g.Path != path {
			return false
		}
		g.Hit = path
		return true
	}
	if !g.Remaining[path] || (g.When != nil && !g.When()) {
		return false
	}
	delete(g.Remaining, path)
	if len(g.Remaining) > 0 {
		return false
	}
	g.Hit = path
	return true
}

// GateCgroupRead pauses the next open of path without blocking other host reads or changes.
func (f *Host) GateCgroupRead(path string) *ReadGate {
	return f.GateCgroupOpen(path, nil)
}

// GateCgroupOpen is GateCgroupRead whose open then fails with err (nil: succeeds).
func (f *Host) GateCgroupOpen(path string, err error) *ReadGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	gate := newReadGate()
	gate.Path, gate.Err = path, err
	f.readGate = gate
	return gate
}

// GateLastCgroupRead pauses the first open of the last unvisited file among paths, independent of the order
// in which recovery or periodic inspection visits leases.
func (f *Host) GateLastCgroupRead(paths map[string]bool) *ReadGate {
	return f.GateLastCgroupReadWhen(paths, nil)
}

// GateLastCgroupReadWhen is GateLastCgroupRead, except that a file counts as visited only while when() holds.
// A test uses it to skip earlier phases that read the same files (when must not call a host port).
func (f *Host) GateLastCgroupReadWhen(paths map[string]bool, when func() bool) *ReadGate {
	f.mu.Lock()
	defer f.mu.Unlock()
	gate := newReadGate()
	gate.Remaining, gate.When = paths, when
	f.readGate = gate
	return gate
}

// CgroupFS is the user manager's cgroup directory as daemon.Options.CgroupFS sees it.
func (f *Host) CgroupFS() fs.StatFS { return cgroupFS{f} }

type cgroupFS struct{ f *Host }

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
	f.cgReads = append(f.cgReads, CgRead{Path: name, At: f.clk.Boot(), Seq: f.seq})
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
		gate.Writer = OnStack(WriterLoopFn) || OnStack(StoreWriteFn)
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
		if gate.Err != nil {
			return nil, &fs.PathError{Op: "open", Path: name, Err: gate.Err}
		}
	}
	return m.Open(name)
}

// Watcher is the inotify notifier on CgroupFS. A watched file that changes gives an event; a removed directory
// gives a Removed event for every watched path under it, and those watches end.
type Watcher struct {
	f      *Host
	ch     chan daemon.CgroupEvent
	rescan chan struct{}   // the overflow signal; buffered 1
	paths  map[string]bool // guarded by f.mu
}

var _ daemon.CgroupWatcher = (*Watcher)(nil)

// NewWatcher gives the next daemon start its own notifier (the previous daemon's watches died with it).
func (f *Host) NewWatcher() *Watcher {
	f.mu.Lock()
	defer f.mu.Unlock()
	w := &Watcher{f: f, ch: make(chan daemon.CgroupEvent, 4096), rescan: make(chan struct{}, 1), paths: map[string]bool{}}
	f.watcher = w
	return w
}

// Watcher returns the running daemon's notifier.
func (f *Host) Watcher() *Watcher {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.watcher
}

func (w *Watcher) Add(path string) error {
	w.f.guard("CgroupWatcher.Add " + path)
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	if _, ok := w.f.cg[path]; !ok && !w.f.dirs[path] {
		return &fs.PathError{Op: "inotify_add_watch", Path: path, Err: fs.ErrNotExist}
	}
	w.paths[path] = true
	return nil
}

func (w *Watcher) Remove(path string) error {
	w.f.guard("CgroupWatcher.Remove " + path)
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	delete(w.paths, path)
	return nil
}

func (w *Watcher) Events() <-chan daemon.CgroupEvent { return w.ch }

// Rescan is the optional overflow signal: a receive means watch events were lost.
func (w *Watcher) Rescan() <-chan struct{} { return w.rescan }

// Inject queues ev as if the notifier had seen it.
func (w *Watcher) Inject(ev daemon.CgroupEvent) {
	w.f.mu.Lock()
	defer w.f.mu.Unlock()
	w.sendLocked(ev)
}

// Pending is the number of events the daemon has not taken yet.
func (w *Watcher) Pending() int { return len(w.ch) }

func (w *Watcher) sendLocked(ev daemon.CgroupEvent) {
	select {
	case w.ch <- ev:
	default:
		w.f.errorf("the daemon does not drain its cgroup notifier (4096 events pending)")
	}
}
