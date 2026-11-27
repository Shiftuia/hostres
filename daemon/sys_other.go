//go:build !linux

package daemon

import (
	"net"
	"os"
)

func extractPeerCred(_ net.Conn) (peerCred, bool) {
	return peerCred{uid: os.Getuid(), pid: os.Getpid()}, true
}
