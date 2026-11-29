//go:build !linux

package daemon

// hostres v1 runs on Linux only (docs/SPEC.md NFR-1).
const _ = "hostres v1 requires Linux (SO_PEERCRED, /proc, CLOCK_BOOTTIME); see docs/SPEC.md NFR-1" + hostres_v1_requires_linux_os
