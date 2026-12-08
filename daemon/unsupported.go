//go:build !linux

package daemon

// hostres v1 runs on Linux only.
const _ = "hostres v1 requires Linux (SO_PEERCRED, /proc, CLOCK_BOOTTIME); see NFR-1 in openspec/specs" + hostres_v1_requires_linux_os
