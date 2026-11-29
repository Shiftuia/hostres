//go:build linux

// Package pidfd implements daemon.PidWatcher over Linux pidfd_open(2) + /proc/<pid>/stat verification.
package pidfd

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/Shiftuia/hostres/daemon"
)

type watchedPid struct {
	fd     int
	exited chan struct{}
}

// Watcher monitors processes via pidfds on a single poller goroutine.
type Watcher struct {
	procFS fs.FS
	wakeFD int

	mu      sync.Mutex
	closed  bool
	watched []*watchedPid
	done    chan struct{}
}

var _ daemon.PidWatcher = (*Watcher)(nil)

// New creates a PidWatcher reading start ticks from procFS (defaults to /proc).
func New(procFS fs.FS) (*Watcher, error) {
	if procFS == nil {
		procFS = os.DirFS("/proc")
	}
	wakeFD, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("pidfd: eventfd: %w", err)
	}
	w := &Watcher{
		procFS: procFS,
		wakeFD: wakeFD,
		done:   make(chan struct{}),
	}
	go w.loop()
	return w, nil
}

func (w *Watcher) wakeLocked() {
	var one [8]byte
	binary.NativeEndian.PutUint64(one[:], 1)
	_, _ = unix.Write(w.wakeFD, one[:])
}

// Open opens a pidfd for pid, verifies its start ticks match startTicks, and returns a channel closed on exit.
func (w *Watcher) Open(pid int, startTicks int64) (<-chan struct{}, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("pidfd: invalid pid %d", pid)
	}
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("pidfd: open %d: %w", pid, err)
	}
	ticks, err := readStartTicks(w.procFS, pid)
	if err != nil || ticks != startTicks {
		_ = unix.Close(fd)
		if err != nil {
			return nil, fmt.Errorf("pidfd: read stat for %d: %w", pid, err)
		}
		return nil, fmt.Errorf("pidfd: pid %d start ticks %d != %d", pid, ticks, startTicks)
	}

	wp := &watchedPid{fd: fd, exited: make(chan struct{})}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		_ = unix.Close(fd)
		return nil, errors.New("pidfd: watcher closed")
	}
	w.watched = append(w.watched, wp)
	w.wakeLocked()
	w.mu.Unlock()
	return wp.exited, nil
}

// Close stops the poller goroutine and closes all held pidfds.
func (w *Watcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		<-w.done
		return nil
	}
	w.closed = true
	w.wakeLocked()
	w.mu.Unlock()

	<-w.done
	w.mu.Lock()
	for _, wp := range w.watched {
		_ = unix.Close(wp.fd)
	}
	w.watched = nil
	w.mu.Unlock()
	return unix.Close(w.wakeFD)
}

func (w *Watcher) loop() {
	defer close(w.done)
	var drain [8]byte
	for {
		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			return
		}
		pfds := make([]unix.PollFd, 1+len(w.watched))
		pfds[0] = unix.PollFd{Fd: int32(w.wakeFD), Events: unix.POLLIN}
		snap := make([]*watchedPid, len(w.watched))
		copy(snap, w.watched)
		for i, wp := range snap {
			pfds[i+1] = unix.PollFd{Fd: int32(wp.fd), Events: unix.POLLIN}
		}
		w.mu.Unlock()

		_, err := unix.Poll(pfds, -1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		if pfds[0].Revents != 0 {
			_, _ = unix.Read(w.wakeFD, drain[:])
		}

		var exited []*watchedPid
		for i, wp := range snap {
			if pfds[i+1].Revents != 0 {
				exited = append(exited, wp)
			}
		}
		if len(exited) > 0 {
			w.mu.Lock()
			kept := w.watched[:0]
			for _, cur := range w.watched {
				found := false
				for _, ex := range exited {
					if cur == ex {
						found = true
						break
					}
				}
				if !found {
					kept = append(kept, cur)
				}
			}
			w.watched = kept
			w.mu.Unlock()
			for _, ex := range exited {
				_ = unix.Close(ex.fd)
				close(ex.exited)
			}
		}
	}
}

func readStartTicks(procFS fs.FS, pid int) (int64, error) {
	data, err := fs.ReadFile(procFS, strconv.Itoa(pid)+"/stat")
	if err != nil {
		return 0, err
	}
	s := string(data)
	idx := strings.LastIndexByte(s, ')')
	if idx < 0 || idx+1 >= len(s) {
		return 0, errors.New("malformed /proc stat")
	}
	fields := strings.Fields(s[idx+1:])
	// Field 3 is index 0; field 22 (starttime) is index 19.
	if len(fields) <= 19 {
		return 0, errors.New("truncated /proc stat")
	}
	return strconv.ParseInt(fields[19], 10, 64)
}
