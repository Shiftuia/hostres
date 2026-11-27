//go:build !linux

package daemon

// hostres v1 runs on Linux only (ADR-0005, ADR-0001 §17).
const _ = "hostres v1 requires Linux (SO_PEERCRED, /proc, CLOCK_BOOTTIME); see ADR-0005 and ADR-0001 §17" + hostres_v1_requires_linux_os
