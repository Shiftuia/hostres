package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	sd "github.com/coreos/go-systemd/v22/daemon"

	"github.com/Shiftuia/hostres/adapters/cgroupfs"
	"github.com/Shiftuia/hostres/adapters/inotify"
	"github.com/Shiftuia/hostres/adapters/pidfd"
	"github.com/Shiftuia/hostres/adapters/procfs"
	"github.com/Shiftuia/hostres/adapters/systemd"
	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/daemon"
	"github.com/Shiftuia/hostres/ui"
)

func runDaemon(ctx context.Context) error {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	stateDir := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(stateDir) {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		stateDir = filepath.Join(home, ".local", "state")
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(runtimeDir) {
		return errors.New("XDG_RUNTIME_DIR must be an absolute path")
	}
	cfg, err := daemon.LoadConfig(filepath.Join(configDir, "hostres", "hostres.toml"),
		filepath.Join(stateDir, "hostres"), filepath.Join(runtimeDir, "hostres"))
	if err != nil {
		return err
	}
	watchdog, err := sd.SdWatchdogEnabled(false)
	if err != nil {
		return err
	}

	proc := procfs.Open("/proc")
	pids, err := pidfd.New(proc)
	if err != nil {
		return fmt.Errorf("start pidfd watcher: %w", err)
	}
	defer func() { _ = pids.Close() }()
	opts := daemon.Options{ProcFS: proc, PidWatcher: pids, Logger: daemon.NewLogger(os.Stderr)}
	var d *daemon.Daemon
	readProxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.ReadHandler().ServeHTTP(w, r)
	})
	opts.UIHandler = ui.New(readProxy, clock.Real())
	if cfg.Mode == contractv1.ModeCgroup {
		conn, err := systemd.DialUser(context.WithoutCancel(ctx))
		if err != nil {
			return err
		}
		defer conn.Close()
		dir, root := cgroupfs.UserManagerPaths(os.Getuid())
		watcher, err := inotify.New(dir)
		if err != nil {
			return fmt.Errorf("start cgroup watcher: %w", err)
		}
		defer func() { _ = watcher.Close() }()
		opts.Systemd, opts.Watcher = conn, watcher
		opts.CgroupFS, opts.CgroupRoot = cgroupfs.Open(dir), root
	}

	d, err = daemon.New(cfg, opts)
	if err != nil {
		return err
	}
	if err := d.Start(ctx); err != nil {
		return err
	}
	runErr := waitDaemon(ctx, d, watchdog, realTicker)
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return errors.Join(runErr, d.Stop(stopCtx))
}

// watchedDaemon is the part of the daemon waitDaemon needs; tests hold the writer through it.
type watchedDaemon interface {
	Fatal() <-chan error
	WaitForWriter(ctx context.Context) error
}

// realTicker is the production watchdog ticker; tests inject their own to advance time by hand.
func realTicker(period time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(period)
	return t.C, t.Stop
}

// waitDaemon pings the watchdog only after the writer answers, so a hung writer stops the pings
// and systemd restarts the daemon.
func waitDaemon(ctx context.Context, d watchedDaemon, watchdog time.Duration,
	newTicker func(time.Duration) (<-chan time.Time, func())) error {
	if ctx.Err() != nil {
		return nil
	}
	notified, err := sd.SdNotify(false, sd.SdNotifyReady)
	if err != nil {
		return fmt.Errorf("notify ready: %w", err)
	}
	var ping <-chan time.Time
	if notified && watchdog > 0 {
		var stop func()
		ping, stop = newTicker(watchdog / 2)
		defer stop()
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-d.Fatal():
			return err
		case <-ping:
			if err := d.WaitForWriter(ctx); err != nil {
				select {
				case <-ctx.Done():
					return nil
				case err := <-d.Fatal():
					return err
				}
			}
			if _, err := sd.SdNotify(false, sd.SdNotifyWatchdog); err != nil {
				return fmt.Errorf("notify watchdog: %w", err)
			}
		}
	}
}
