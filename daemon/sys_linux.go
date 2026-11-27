//go:build linux

package daemon

import (
	"errors"
	"io/fs"
	"net"
	"sync"

	"golang.org/x/sys/unix"
)

// peerPin holds a SO_PEERPIDFD file descriptor pinned to the connecting process (R6-16).
type peerPin struct {
	mu     sync.Mutex
	pidfd  int
	closed bool
}

func (p *peerPin) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if !p.closed && p.pidfd >= 0 {
		_ = unix.Close(p.pidfd)
		p.pidfd = -1
		p.closed = true
	}
	p.mu.Unlock()
}

// pidfdAlive checks that pidfd still refers to a live (non-exited) process matching expectedPID.
func pidfdAlive(pidfd int, expectedPID int) bool {
	if pidfd < 0 || expectedPID <= 0 {
		return false
	}
	pfds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
	for {
		_, err := unix.Poll(pfds, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false
		}
		break
	}
	// A readable pidfd means the process has exited (or the fd is invalid).
	if pfds[0].Revents&(unix.POLLIN|unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
		return false
	}
	if err := unix.PidfdSendSignal(pidfd, 0, nil, 0); err != nil {
		return false
	}
	var info unix.PidfdInfo
	info.Mask = unix.PIDFD_INFO_PID
	if err := unix.IoctlPidfdInfo(pidfd, &info); err == nil {
		if int(info.Pid) != expectedPID {
			return false
		}
	}
	return true
}

// readCgroup reads /proc/<pid>/cgroup from procFS while verifying before and after that the
// SO_PEERPIDFD remains alive and bound to expectedPID, preventing PID-reuse races (R6-16).
func (p *peerPin) readCgroup(procFS fs.FS, expectedPID int) (string, error) {
	if p == nil {
		return "", errors.New("peer pidfd pinning unavailable")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.pidfd < 0 {
		return "", errors.New("peer pidfd closed")
	}
	if !pidfdAlive(p.pidfd, expectedPID) {
		return "", errors.New("peer process exited")
	}
	cg, err := readCallerCgroup(procFS, expectedPID)
	if err != nil {
		return "", err
	}
	if !pidfdAlive(p.pidfd, expectedPID) {
		return "", errors.New("peer process exited during cgroup read")
	}
	return cg, nil
}

func extractPeerCred(conn net.Conn, enablePidfd bool) (peerCred, bool) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return peerCred{}, false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return peerCred{}, false
	}
	var cred peerCred
	var okCred bool
	if err := raw.Control(func(fd uintptr) {
		ucred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err == nil && ucred.Pid > 0 {
			cred = peerCred{uid: int(ucred.Uid), pid: int(ucred.Pid)}
			okCred = true
			if enablePidfd {
				if pfd, perr := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_PEERPIDFD); perr == nil && pfd >= 0 {
					cred.pin = &peerPin{pidfd: pfd}
				}
			}
		}
	}); err != nil {
		return peerCred{}, false
	}
	return cred, okCred
}
