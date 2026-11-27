//go:build linux

package daemon

import (
	"net"

	"golang.org/x/sys/unix"
)

func extractPeerCred(conn net.Conn) (peerCred, bool) {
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
		}
	}); err != nil {
		return peerCred{}, false
	}
	return cred, okCred
}
