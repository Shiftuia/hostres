// Package daemon implements the hostres resource broker daemon.
package daemon

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

// Config holds the daemon configuration (the spec's config table).
type Config struct {
	Mode                    contractv1.Mode `toml:"mode"`
	HostID                  string          `toml:"host_id"`
	StateDir                string          `toml:"-"`
	SocketDir               string          `toml:"-"`
	MemReserveMiB           int64           `toml:"mem_reserve_mib"`
	MemLiveFloorMiB         int64           `toml:"mem_live_floor_mib"`
	MemMaxPct               int             `toml:"mem_max_pct"`
	InteractiveMaxPerTenant int             `toml:"interactive_max_per_tenant"`
	GPULockDelayS           int             `toml:"gpu_lock_delay_s"`
	DrainAlertS             int             `toml:"drain_alert_s"`
	WaitAlertS              int             `toml:"wait_alert_s"`
	StrayGraceS             int             `toml:"stray_grace_s"`
}

// LoadConfig validates the startup TOML file. Directory paths come from the launcher.
func LoadConfig(path, stateDir, socketDir string) (Config, error) {
	cfg := DefaultConfig()
	cfg.StateDir, cfg.SocketDir = stateDir, socketDir
	meta, err := toml.DecodeFile(path, &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("load config %s: %w", path, err)
	}
	if unknown := meta.Undecoded(); len(unknown) > 0 {
		return Config{}, fmt.Errorf("config %s: unknown key %q", path, unknown[0].String())
	}
	// The decoder also accepts Unicode case folds. Config keys use lowercase ASCII.
	for _, key := range meta.Keys() {
		if name := key.String(); strings.ContainsFunc(name, func(r rune) bool {
			return r != '_' && (r < 'a' || r > 'z')
		}) {
			return Config{}, fmt.Errorf("config %s: unknown key %q", path, name)
		}
	}
	if err := validateConfig(cfg); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}
	return cfg, nil
}

// DefaultConfig returns the documented defaults from the spec's config table.
// Mode is intentionally empty (the mode must be chosen explicitly).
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
		StrayGraceS:             10,
	}
}

// Options injects external ports and dependencies into the daemon.
type Options struct {
	Store      *store.Store // nil opens hostres.db after acquiring the state lock
	Clock      clock.Clock
	ProcFS     fs.FS
	DevFS      fs.FS
	Systemd    Systemd       // the user manager over D-Bus (go-systemd in production)
	CgroupFS   fs.FS         // the user manager's cgroup directory (…/user@<uid>.service)
	CgroupRoot string        // that directory's path as /proc/<pid>/cgroup names it
	Watcher    CgroupWatcher // inotify on CgroupFS
	PidWatcher PidWatcher    // pidfds of peer-bound sessions
	Logger     *slog.Logger  // JSON lines; nil means NewLogger(os.Stderr)

	// UIHandler renders the read-only dashboard (ui.New) behind ui.sock; nil skips that socket.
	UIHandler http.Handler
	// PeerUID overrides the same-UID peer check on ui.sock; nil uses the daemon's own uid (test seam).
	PeerUID *int
	// SummaryMaxLeases overrides the GET /v1/summary terminal-lease scan cap; <= 0 uses 100000 (test seam).
	SummaryMaxLeases int
	// SummaryMaxEvents overrides the GET /v1/summary notable-event scan cap; <= 0 uses 10000 (test seam).
	SummaryMaxEvents int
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
	if cfg.StrayGraceS < 1 || cfg.StrayGraceS > 86400 {
		return fmt.Errorf("daemon: stray_grace_s %d out of range [1, 86400]", cfg.StrayGraceS)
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
