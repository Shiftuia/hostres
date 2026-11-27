package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/policy"
)

const (
	contractMajor = 1
	contractMinor = 0
	contractPatch = 0
	contractHdr   = "Hostres-Contract"
	contractVal   = "1.0"
)

// Daemon is the hostres resource broker daemon.
type Daemon struct {
	cfg    Config
	opts   Options
	ownUID int

	lockFile  *os.File
	clientLn  net.Listener
	adminLn   net.Listener
	clientSrv *http.Server
	adminSrv  *http.Server

	stopCh     chan struct{}
	stopOnce   sync.Once
	wg         sync.WaitGroup
	phaseADone atomic.Bool

	cmdCh chan writerReq

	// mu protects read-side snapshots synced by the writer goroutine after commit.
	mu                    sync.RWMutex
	epoch                 int64
	instanceID            string
	bootID                string
	startedAtMs           int64
	hasGPU                bool
	renderMinor           *int
	dbWritable            bool
	panicReason           string
	hasRebased            bool
	lastRebaseBootMs      int64
	gpuLockDelayUntilBoot int64
	gpuLockDelayUntilWall int64
	leaseGrantedBoot      map[string]int64
	leasePublished        map[string][]policy.Reason
	leaseTimedOutWait     map[string]contractv1.WaitStatus
	notifyCh              chan struct{}

	// ws is owned exclusively by the writer goroutine (and Phase A before it starts).
	ws writerState
}

// New validates cfg and constructs a Daemon without performing any IO.
func New(cfg Config, opts Options) (*Daemon, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.ProcFS == nil {
		opts.ProcFS = os.DirFS("/proc")
	}
	if opts.DevFS == nil {
		opts.DevFS = os.DirFS("/dev")
	}
	d := &Daemon{
		cfg:               cfg,
		opts:              opts,
		ownUID:            os.Getuid(),
		stopCh:            make(chan struct{}),
		cmdCh:             make(chan writerReq, 64),
		dbWritable:        true,
		leaseGrantedBoot:  make(map[string]int64),
		leasePublished:    make(map[string][]policy.Reason),
		leaseTimedOutWait: make(map[string]contractv1.WaitStatus),
		notifyCh:          make(chan struct{}),
	}
	return d, nil
}

// Start acquires the state lock, migrates the store, starts listening on both unix sockets,
// runs reclaim phase A, and starts the single writer loop.
func (d *Daemon) Start(ctx context.Context) error {
	if d.opts.Store == nil {
		return errors.New("daemon: store is required")
	}
	if d.cfg.Mode != contractv1.ModeSlots {
		return fmt.Errorf("daemon: mode %q is not implemented in step 3", d.cfg.Mode)
	}

	lockFile, err := acquireFlock(d.cfg.StateDir)
	if err != nil {
		return err
	}
	d.lockFile = lockFile

	cleanup := func() {
		d.stopOnce.Do(func() { close(d.stopCh) })
		if d.clientSrv != nil {
			_ = d.clientSrv.Close()
		}
		if d.adminSrv != nil {
			_ = d.adminSrv.Close()
		}
		if d.clientLn != nil {
			_ = d.clientLn.Close()
		}
		if d.adminLn != nil {
			_ = d.adminLn.Close()
		}
		d.wg.Wait()
		releaseFlock(d.lockFile)
		d.lockFile = nil
	}

	if err := d.opts.Store.MigrateUp(ctx); err != nil {
		cleanup()
		return fmt.Errorf("daemon: migrate store: %w", err)
	}

	if err := d.startListeners(); err != nil {
		cleanup()
		return err
	}

	// Read host facts from ProcFS/DevFS outside any write transaction (ADR-0001 §8).
	bootID, err := readBootID(d.opts.ProcFS)
	if err != nil {
		cleanup()
		return fmt.Errorf("daemon: %w", err)
	}
	mem, err := readMemInfo(d.opts.ProcFS)
	if err != nil {
		cleanup()
		return fmt.Errorf("daemon: %w", err)
	}
	hasGPU, renderMinor := readGPU(d.opts.DevFS)

	facts := hostFacts{
		bootID:      bootID,
		memTotalMiB: mem.totalMiB,
		memAvailMiB: mem.availMiB,
		hasGPU:      hasGPU,
		renderMinor: renderMinor,
	}

	if err := d.runPhaseA(ctx, facts); err != nil {
		cleanup()
		return fmt.Errorf("daemon: phase A: %w", err)
	}

	d.phaseADone.Store(true)
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.writerLoop()
	}()
	return nil
}

// Stop shuts down HTTP listeners, stops the writer loop without committing state, and releases the flock.
func (d *Daemon) Stop(ctx context.Context) error {
	d.stopOnce.Do(func() { close(d.stopCh) })

	var errs []error
	if d.clientSrv != nil {
		if err := d.clientSrv.Shutdown(ctx); err != nil {
			_ = d.clientSrv.Close()
			errs = append(errs, err)
		}
	}
	if d.adminSrv != nil {
		if err := d.adminSrv.Shutdown(ctx); err != nil {
			_ = d.adminSrv.Close()
			errs = append(errs, err)
		}
	}
	d.wg.Wait()
	releaseFlock(d.lockFile)
	d.lockFile = nil
	return errors.Join(errs...)
}

func (d *Daemon) startListeners() error {
	if err := os.MkdirAll(d.cfg.SocketDir, 0o700); err != nil {
		return fmt.Errorf("daemon: create socket_dir: %w", err)
	}
	if err := os.Chmod(d.cfg.SocketDir, 0o700); err != nil {
		return fmt.Errorf("daemon: chmod socket_dir: %w", err)
	}

	clientPath := filepath.Join(d.cfg.SocketDir, "hostres.sock")
	adminPath := filepath.Join(d.cfg.SocketDir, "admin.sock")
	for _, p := range []string{clientPath, adminPath} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("daemon: remove stale socket %s: %w", p, err)
		}
	}

	var err error
	if d.clientLn, err = net.Listen("unix", clientPath); err != nil {
		return fmt.Errorf("daemon: listen %s: %w", clientPath, err)
	}
	if err := os.Chmod(clientPath, 0o600); err != nil {
		return fmt.Errorf("daemon: chmod %s: %w", clientPath, err)
	}
	if d.adminLn, err = net.Listen("unix", adminPath); err != nil {
		return fmt.Errorf("daemon: listen %s: %w", adminPath, err)
	}
	if err := os.Chmod(adminPath, 0o600); err != nil {
		return fmt.Errorf("daemon: chmod %s: %w", adminPath, err)
	}

	d.clientSrv = d.newHTTPServer(false)
	d.adminSrv = d.newHTTPServer(true)

	d.wg.Add(2)
	go func() {
		defer d.wg.Done()
		_ = d.clientSrv.Serve(d.clientLn)
	}()
	go func() {
		defer d.wg.Done()
		_ = d.adminSrv.Serve(d.adminLn)
	}()
	return nil
}

func (d *Daemon) clientEndpoint() contractv1.Endpoint {
	return contractv1.Endpoint("unix://" + filepath.Join(d.cfg.SocketDir, "hostres.sock"))
}

func (d *Daemon) subscribe() <-chan struct{} {
	d.mu.RLock()
	ch := d.notifyCh
	d.mu.RUnlock()
	return ch
}

func (d *Daemon) broadcast() {
	d.mu.Lock()
	close(d.notifyCh)
	d.notifyCh = make(chan struct{})
	d.mu.Unlock()
}

func (d *Daemon) setDBWritable(ok bool) {
	d.mu.Lock()
	d.dbWritable = ok
	d.mu.Unlock()
}

func (d *Daemon) setPanicFailure(reason string) {
	d.mu.Lock()
	d.panicReason = reason
	d.mu.Unlock()
}

func (d *Daemon) hasPanicFailure() bool {
	d.mu.RLock()
	has := d.panicReason != ""
	d.mu.RUnlock()
	return has
}
