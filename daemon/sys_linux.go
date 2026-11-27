//go:build linux

package daemon

import (
	"net"
	"os"

	"golang.org/x/sys/unix"
)

func extractPeerCred(conn net.Conn) (peerCred, bool) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return peerCred{uid: os.Getuid(), pid: os.Getpid()}, false
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return peerCred{}, false
	}
	var cred peerCred
	var okCred bool
	_ = raw.Control(func(fd uintptr) {
		ucred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if err == nil {
			cred = peerCred{uid: int(ucred.Uid), pid: int(ucred.Pid)}
			okCred = true
		}
	})
	return cred, okCred
}
