//go:build !linux

package clock

// hostres v1 runs on Linux only (ADR-0005, ADR-0001 §17).
const _ = "hostres v1 requires Linux (CLOCK_BOOTTIME); see ADR-0005 and ADR-0001 §17" + hostres_v1_requires_linux_os
