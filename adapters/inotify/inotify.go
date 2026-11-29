//go:build linux

// Package inotify implements daemon.CgroupWatcher over Linux inotify.
package inotify

import (
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/Shiftuia/hostres/daemon"
)

const (
	eventBufCap = 4096
	readBufSize = 8192
	watchMask   = unix.IN_MODIFY | unix.IN_ATTRIB | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF
)

// Watcher watches files and directories relative to a cgroup root directory using Linux inotify.
type Watcher struct {
	rootDir string
	fd      int
	wakeFD  int

	mu       sync.Mutex
	closed   bool
	pathToWD map[string]int
	wdToPath map[int]string

	events   chan daemon.CgroupEvent
	rescanCh chan struct{}
	done     chan struct{}
}

var _ daemon.CgroupWatcher = (*Watcher)(nil)

// New creates a Linux inotify watcher rooted at rootDir.
func New(rootDir string) (*Watcher, error) {
	if rootDir == "" {
		return nil, errors.New("inotify: rootDir is required")
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("inotify: init: %w", err)
	}
	wakeFD, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("inotify: eventfd: %w", err)
	}
	w := &Watcher{
		rootDir:  rootDir,
		fd:       fd,
		wakeFD:   wakeFD,
		pathToWD: make(map[string]int),
		wdToPath: make(map[int]string),
		events:   make(chan daemon.CgroupEvent, eventBufCap),
		rescanCh: make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	go w.loop()
	return w, nil
}

func (w *Watcher) absPath(rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || filepath.IsAbs(clean) {
		return "", fmt.Errorf("inotify: invalid relative path %q", rel)
	}
	return filepath.Join(w.rootDir, clean), nil
}

// Add registers a watch for the path relative to rootDir.
func (w *Watcher) Add(path string) error {
	full, err := w.absPath(path)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("inotify: watcher closed")
	}
	if _, ok := w.pathToWD[path]; ok {
		return nil
	}
	wd, err := unix.InotifyAddWatch(w.fd, full, watchMask)
	if err != nil {
		return fmt.Errorf("inotify: add watch %s: %w", path, err)
	}
	w.pathToWD[path] = wd
	w.wdToPath[wd] = path
	return nil
}

// Remove stops watching path.
func (w *Watcher) Remove(path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	wd, ok := w.pathToWD[path]
	if !ok {
		return nil
	}
	delete(w.pathToWD, path)
	delete(w.wdToPath, wd)
	_, err := unix.InotifyRmWatch(w.fd, uint32(wd))
	if errors.Is(err, unix.EINVAL) {
		return nil
	}
	return err
}

// Events returns the channel of cgroup events.
func (w *Watcher) Events() <-chan daemon.CgroupEvent {
	return w.events
}

// Rescan returns a signal channel notified whenever inotify overflows or the event buffer fills (R6-4).
func (w *Watcher) Rescan() <-chan struct{} {
	return w.rescanCh
}

func (w *Watcher) signalRescan() {
	select {
	case w.rescanCh <- struct{}{}:
	default:
	}
	// Also emit a sentinel empty-path event if buffer has room so callers watching Events() alone notice.
	select {
	case w.events <- daemon.CgroupEvent{Path: "", Removed: true}:
	default:
	}
}

// Close stops the watcher goroutine and closes file descriptors.
func (w *Watcher) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		<-w.done
		return nil
	}
	w.closed = true
	var one [8]byte
	binary.NativeEndian.PutUint64(one[:], 1)
	_, _ = unix.Write(w.wakeFD, one[:])
	w.mu.Unlock()

	<-w.done
	err1 := unix.Close(w.fd)
	err2 := unix.Close(w.wakeFD)
	return errors.Join(err1, err2)
}

func (w *Watcher) loop() {
	defer close(w.done)
	var buf [readBufSize]byte
	pfds := []unix.PollFd{
		{Fd: int32(w.fd), Events: unix.POLLIN},
		{Fd: int32(w.wakeFD), Events: unix.POLLIN},
	}
	for {
		_, err := unix.Poll(pfds, -1)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		if pfds[1].Revents != 0 {
			return
		}
		if pfds[0].Revents&unix.POLLIN == 0 {
			continue
		}
		for {
			n, rerr := unix.Read(w.fd, buf[:])
			if rerr != nil {
				if errors.Is(rerr, unix.EAGAIN) || errors.Is(rerr, unix.EINTR) {
					break
				}
				return
			}
			if n < unix.SizeofInotifyEvent {
				break
			}
			w.parseEvents(buf[:n])
		}
	}
}

func (w *Watcher) parseEvents(raw []byte) {
	offset := 0
	for offset+unix.SizeofInotifyEvent <= len(raw) {
		wd := int(int32(binary.NativeEndian.Uint32(raw[offset : offset+4])))
		mask := binary.NativeEndian.Uint32(raw[offset+4 : offset+8])
		nameLen := int(binary.NativeEndian.Uint32(raw[offset+12 : offset+16]))
		offset += unix.SizeofInotifyEvent
		if offset+nameLen > len(raw) {
			break
		}
		offset += nameLen

		if mask&unix.IN_Q_OVERFLOW != 0 {
			w.signalRescan()
			continue
		}

		removed := mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF|unix.IN_IGNORED) != 0
		modified := mask&(unix.IN_MODIFY|unix.IN_ATTRIB) != 0
		if !removed && !modified {
			continue
		}

		w.mu.Lock()
		path, ok := w.wdToPath[wd]
		if ok && removed {
			delete(w.wdToPath, wd)
			if cur, exists := w.pathToWD[path]; exists && cur == wd {
				delete(w.pathToWD, path)
			}
		}
		w.mu.Unlock()
		if !ok {
			continue
		}

		ev := daemon.CgroupEvent{Path: path, Removed: removed}
		select {
		case w.events <- ev:
		default:
			w.signalRescan()
		}
	}
}
