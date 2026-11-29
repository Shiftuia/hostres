// Package daemon implements the hostres resource broker daemon (docs/ARCHITECTURE.md).
package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

// Config holds the daemon configuration (contracts/README.md "Config").
type Config struct {
	Mode                    contractv1.Mode
	HostID                  string
	StateDir                string
	SocketDir               string
	MemReserveMiB           int64
	MemLiveFloorMiB         int64
	MemMaxPct               int
	InteractiveMaxPerTenant int
	GPULockDelayS           int
	DrainAlertS             int
	WaitAlertS              int
}

// DefaultConfig returns the documented defaults from contracts/README.md.
// Mode is intentionally empty (FR-76: mode must be chosen explicitly).
func DefaultConfig() Config {
	host, _ := os.Hostname()
	return Config{
		Mode:                    "",
		HostID:                  strings.ToLower(strings.TrimSpace(host)),
		MemReserveMiB:           8192,
		MemLiveFloorMiB:         2048,
		MemMaxPct:               150,
		InteractiveMaxPerTenant: 1,
		GPULockDelayS:           15,
		DrainAlertS:             300,
		WaitAlertS:              14400,
	}
}

// Options injects external ports and dependencies into the daemon (docs/ARCHITECTURE.md §9).
type Options struct {
	Store      *store.Store
	Clock      clock.Clock
	ProcFS     fs.FS
	DevFS      fs.FS
	Systemd    Systemd       // the user manager over D-Bus (go-systemd in production)
	CgroupFS   fs.FS         // the user manager's cgroup directory (…/user@<uid>.service)
	CgroupRoot string        // that directory's path as /proc/<pid>/cgroup names it
	Watcher    CgroupWatcher // inotify on CgroupFS
	PidWatcher PidWatcher    // pidfds of peer-bound sessions
}

func validateConfig(cfg Config) error {
	switch cfg.Mode {
	case contractv1.ModeSlots, contractv1.ModeCgroup:
	case "":
		return errors.New("daemon: config mode is required (cgroup or slots)")
	default:
		return fmt.Errorf("daemon: invalid mode %q", cfg.Mode)
	}
	if !isValidHostID(cfg.HostID) {
		return fmt.Errorf("daemon: invalid host_id %q", cfg.HostID)
	}
	if cfg.StateDir == "" {
		return errors.New("daemon: state_dir is required")
	}
	if cfg.SocketDir == "" {
		return errors.New("daemon: socket_dir is required")
	}
	if cfg.MemReserveMiB < 0 || cfg.MemReserveMiB > 1048576 {
		return fmt.Errorf("daemon: mem_reserve_mib %d out of range [0, 1048576]", cfg.MemReserveMiB)
	}
	if cfg.MemLiveFloorMiB < 0 || cfg.MemLiveFloorMiB > 1048576 {
		return fmt.Errorf("daemon: mem_live_floor_mib %d out of range [0, 1048576]", cfg.MemLiveFloorMiB)
	}
	if cfg.MemMaxPct < 100 || cfg.MemMaxPct > 400 {
		return fmt.Errorf("daemon: mem_max_pct %d out of range [100, 400]", cfg.MemMaxPct)
	}
	if cfg.InteractiveMaxPerTenant < 1 || cfg.InteractiveMaxPerTenant > 256 {
		return fmt.Errorf("daemon: interactive_max_per_tenant %d out of range [1, 256]", cfg.InteractiveMaxPerTenant)
	}
	if cfg.GPULockDelayS < 0 || cfg.GPULockDelayS > 86400 {
		return fmt.Errorf("daemon: gpu_lock_delay_s %d out of range [0, 86400]", cfg.GPULockDelayS)
	}
	if cfg.DrainAlertS < 0 || cfg.DrainAlertS > 86400 {
		return fmt.Errorf("daemon: drain_alert_s %d out of range [0, 86400]", cfg.DrainAlertS)
	}
	if cfg.WaitAlertS < 60 || cfg.WaitAlertS > 604800 {
		return fmt.Errorf("daemon: wait_alert_s %d out of range [60, 604800]", cfg.WaitAlertS)
	}
	return nil
}

func isValidHostID(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}
