//go:build linux

package daemon

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

const (
	contractMajor = enum.ContractMajor
	contractMinor = enum.ContractMinor
	contractPatch = enum.ContractPatch
	wireMajor     = enum.WireMajor
	contractHdr   = enum.VersionHeader
	contractVal   = enum.WireVersion

	defaultHTTPReadHeaderTimeout = 5 * time.Second
	defaultHTTPReadTimeout       = 15 * time.Second
	defaultHTTPIdleTimeout       = 60 * time.Second
	defaultHTTPMaxHeaderBytes    = 16 << 10 // 16 KiB
	defaultHTTPWriteTimeout      = 10 * time.Second
	defaultSSEWriteTimeout       = 5 * time.Second
	defaultSSEPageSize           = 128

	uiConcurrencyCap = 2
	uiRenderDeadline = 3 * time.Second
)

// Daemon is the hostres resource broker daemon.
type Daemon struct {
	cfg    Config
	opts   Options
	ownUID int

	// Lifecycle coordination: Start and writerLoop share lifeCtx; Stop joins Start and wg before unlocking.
	lifeCtx    context.Context
	lifeCancel context.CancelFunc
	stopCh     chan struct{}
	writerDone chan struct{}
	stopOnce   sync.Once
	wg         sync.WaitGroup
	phaseADone atomic.Bool

	// retryAtBootMs tracks the writer's due-work retry backoff deadline so reads respect it.
	retryAtBootMs atomic.Int64

	startMu   sync.Mutex
	started   bool
	stopped   bool
	startDone chan struct{}

	lockMu   sync.Mutex
	lockFile *os.File
	ownStore bool

	srvMu     sync.Mutex
	clientLn  net.Listener
	adminLn   net.Listener
	clientSrv *http.Server
	adminSrv  *http.Server
	uiLn      net.Listener
	uiSrv     *http.Server
	uiSem     chan struct{}

	cmdCh               chan writerReq
	writerProbe         chan struct{}
	reconcileTriggerCh  chan struct{}
	periodicReinspectCh chan struct{}
	stopSliceCh         chan cleanupReq
	eventSyncCh         chan chan struct{}
	gpuScanWorkCh       chan struct{}

	// Monotonic operation token counter for D-Bus preparation/cleanup ownership.
	opIDSeq atomic.Uint64

	// Crash-only failure signaling.
	fatalCh   chan error
	fatalOnce sync.Once

	// Fixed user-manager identity captured in Phase A (cgroup mode).
	hasManager        bool
	managerPID        int64
	managerStartTicks int64

	// Per-slice serialization, generation tracking, and immediate invalidation state.
	sliceMu              sync.Mutex
	sliceTrack           map[string]*sliceTrackState
	rescanGen            uint64
	watcherRescanPending bool
	unverifiedInMem      map[string]bool
	invalidationPending  map[string]bool
	verifiedRescanGen    map[string]uint64
	// An enforcement_failed lease gets one forced correction per retry round: the first round is phase B of
	// this start, each later one a 10 min live reconcile. retriedRound is the round a lease last tried.
	retryRound   uint64
	retriedRound map[string]uint64

	// Monotonic generation counter for GPU scan worker results.
	gpuScanGenSeq atomic.Uint64

	// snap is an immutable committed snapshot swapped atomically by the writer after each commit.
	snap atomic.Pointer[readSnapshot]

	// notifyMu protects the broadcast wakeup channel for long-poll and SSE subscribers,
	// and the meminfo check that belongs to that channel.
	notifyMu  sync.RWMutex
	notifyCh  chan struct{}
	notifyMem func() *apiError

	// healthMu protects out-of-band failure flags (DB write errors, recovered panics, startup failures, D-Bus reachability).
	healthMu           sync.RWMutex
	dbWritable         bool
	panicReason        string
	startupErr         string
	fatalErr           error
	dbusReachable      bool
	classSlicesPresent bool

	// ws is owned exclusively by the writer goroutine (and Phase A before it starts).
	ws writerState

	peerWatches map[string]peerWatchHandle // owned by the writer

	// Paged cgroupfs directory discovery cursor owned exclusively by the writer goroutine.
	orphanDirCursor      cgroupDirCursor
	orphanDiscoveredDirs map[string]bool

	// Optional test hooks (zero values use production defaults).
	randRead              func([]byte) (int, error)
	txWrap                func(store.Tx) store.Tx
	beforeCommit          func()
	onSSEWriteErr         func(error)
	onCmdQueued           func()
	probePeerPidfd        func() error
	disablePeerPidfd      bool
	httpReadHeaderTimeout time.Duration
	httpReadTimeout       time.Duration
	httpIdleTimeout       time.Duration
	httpMaxHeaderBytes    int
	sseWriteTimeout       time.Duration
	ssePageSize           int
}

type cleanupReq struct {
	sliceName   string
	trackGen    uint64
	checkTrack  bool
	opID        uint64
	prepCleanup bool
	attempts    int
	alertSent   bool
}

// New validates cfg and constructs a Daemon without performing any IO.
func New(cfg Config, opts Options) (*Daemon, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	if opts.Clock == nil {
		opts.Clock = clock.Real()
	}
	if opts.Logger == nil {
		opts.Logger = NewLogger(os.Stderr)
	}
	if opts.ProcFS == nil {
		opts.ProcFS = os.DirFS("/proc")
	}
	if opts.DevFS == nil {
		opts.DevFS = os.DirFS("/dev")
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	d := &Daemon{
		cfg:                 cfg,
		opts:                opts,
		ownUID:              os.Getuid(),
		lifeCtx:             lifeCtx,
		lifeCancel:          lifeCancel,
		stopCh:              make(chan struct{}),
		writerDone:          make(chan struct{}),
		cmdCh:               make(chan writerReq, 64),
		writerProbe:         make(chan struct{}),
		reconcileTriggerCh:  make(chan struct{}, 1),
		periodicReinspectCh: make(chan struct{}, 1),
		stopSliceCh:         make(chan cleanupReq, 256),
		eventSyncCh:         make(chan chan struct{}, 64),
		gpuScanWorkCh:       make(chan struct{}, 1),
		fatalCh:             make(chan error, 1),
		sliceTrack:          make(map[string]*sliceTrackState),
		unverifiedInMem:     make(map[string]bool),
		invalidationPending: make(map[string]bool),
		verifiedRescanGen:   make(map[string]uint64),
		retryRound:          1,
		retriedRound:        make(map[string]uint64),
		notifyCh:            make(chan struct{}),
		dbWritable:          true,
		uiSem:               make(chan struct{}, uiConcurrencyCap),
	}
	for range uiConcurrencyCap {
		d.uiSem <- struct{}{}
	}
	d.notifyMem = d.newMemCheck()
	return d, nil
}

// Fatal returns a channel that receives the fatal error if the daemon aborts crash-only
// (e.g., D-Bus manager disconnect or user-manager identity change while running).
func (d *Daemon) Fatal() <-chan error {
	return d.fatalCh
}

// WaitForWriter waits until the writer loop can accept work.
func (d *Daemon) WaitForWriter(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-d.lifeCtx.Done():
		return d.lifeCtx.Err()
	case d.writerProbe <- struct{}{}:
		return nil
	}
}

// Run starts the daemon and blocks until ctx is canceled or a crash-only fatal error occurs.
// On fatal error it stops the daemon (closing sockets and releasing the flock)
// and returns the fatal error so a daemon entry point exits non-zero.
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.Start(ctx); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
	case <-d.lifeCtx.Done():
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopErr := d.Stop(stopCtx)
	d.healthMu.RLock()
	defer d.healthMu.RUnlock()
	if d.fatalErr != nil {
		return d.fatalErr
	}
	return stopErr
}

func (d *Daemon) triggerFatal(err error) {
	if err == nil {
		err = errors.New("daemon: fatal failure")
	}
	d.fatalOnce.Do(func() {
		d.opts.Logger.Error("fatal exit", "err", err.Error())
		d.healthMu.Lock()
		d.fatalErr = err
		d.healthMu.Unlock()
		d.stopOnce.Do(func() {
			d.lifeCancel()
			close(d.stopCh)
		})
		d.fatalCh <- err
	})
}

func (d *Daemon) checkManagerIdentity() error {
	if d.cfg.Mode != contractv1.ModeCgroup || !d.hasManager {
		return nil
	}
	pid, ticks, err := readManagerIdentity(d.opts.CgroupFS, d.opts.ProcFS)
	if err != nil {
		ferr := fmt.Errorf("manager identity unreadable: %w", err)
		d.triggerFatal(ferr)
		return ferr
	}
	if pid != d.managerPID || ticks != d.managerStartTicks {
		ferr := fmt.Errorf("manager identity changed while running: (%d,%d) -> (%d,%d)", d.managerPID, d.managerStartTicks, pid, ticks)
		d.triggerFatal(ferr)
		return ferr
	}
	return nil
}

func (d *Daemon) isStopping() bool {
	select {
	case <-d.stopCh:
		return true
	default:
		return false
	}
}

func (d *Daemon) storeWrite(ctx context.Context, fn func(store.Tx) error) error {
	// Store.Write commits only after its callback returns nil. Validation and
	// statement errors leave through the callback before reaching that boundary.
	// A failed commit is fatal, so the commit must not see a request's
	// cancellation. Statements in fn keep their own context: a canceled
	// one fails there and rolls back.
	var committing bool
	var lines [][]any
	err := d.opts.Store.Write(context.WithoutCancel(ctx), func(tx store.Tx) error {
		lines = nil
		if d.txWrap != nil {
			tx = d.txWrap(tx)
		}
		err := fn(eventLogTx{Tx: tx, lines: &lines})
		committing = err == nil
		if committing && d.beforeCommit != nil {
			d.beforeCommit()
		}
		return err
	})
	if committing && err != nil {
		d.opts.Logger.Error("commit failed", "err", err.Error())
		d.triggerFatal(fmt.Errorf("daemon: writer commit: %w", err))
	}
	if err == nil {
		for _, attrs := range lines {
			d.opts.Logger.Info("event committed", attrs...)
		}
	}
	return err
}

func (d *Daemon) newEventIDSource() (*uuidv7Source, error) {
	fn := d.randRead
	if fn == nil {
		fn = rand.Read
	}
	return newUUIDv7Source(fn)
}

func (d *Daemon) getHTTPReadHeaderTimeout() time.Duration {
	if d.httpReadHeaderTimeout > 0 {
		return d.httpReadHeaderTimeout
	}
	return defaultHTTPReadHeaderTimeout
}

func (d *Daemon) getHTTPReadTimeout() time.Duration {
	if d.httpReadTimeout > 0 {
		return d.httpReadTimeout
	}
	return defaultHTTPReadTimeout
}

func (d *Daemon) getHTTPIdleTimeout() time.Duration {
	if d.httpIdleTimeout > 0 {
		return d.httpIdleTimeout
	}
	return defaultHTTPIdleTimeout
}

func (d *Daemon) getHTTPMaxHeaderBytes() int {
	if d.httpMaxHeaderBytes > 0 {
		return d.httpMaxHeaderBytes
	}
	return defaultHTTPMaxHeaderBytes
}

func (d *Daemon) getSSEWriteTimeout() time.Duration {
	if d.sseWriteTimeout > 0 {
		return d.sseWriteTimeout
	}
	return defaultSSEWriteTimeout
}

func (d *Daemon) getSSEPageSize() int {
	if d.ssePageSize > 0 {
		return d.ssePageSize
	}
	return defaultSSEPageSize
}

// readBootIDCtx reads /proc/sys/kernel/random/boot_id interruptibly during startup
// before checkModeSwitchConflict. Decision-relevant meminfo and cgroupfs reads
// run synchronously inside runPhaseA.
func readBootIDCtx(ctx context.Context, procFS fs.FS) (string, error) {
	type result struct {
		bootID string
		err    error
	}
	ch := make(chan result, 1)
	go func() {
		bootID, err := readBootID(procFS)
		ch <- result{bootID: bootID, err: err}
	}()
	select {
	case res := <-ch:
		return res.bootID, res.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// readPhaseAHostFacts synchronously reads meminfo, GPU presence, and cgroupfs manager/delegation
// facts inside the Phase A writer turn that consumes them.
func readPhaseAHostFacts(mode contractv1.Mode, bootID string, procFS, devFS, cgFS fs.FS) (hostFacts, error) {
	mem, err := readMemInfo(procFS)
	if err != nil {
		return hostFacts{}, err
	}
	hasGPU, renderMinor := readGPU(devFS)
	facts := hostFacts{
		bootID:      bootID,
		memTotalMiB: mem.totalMiB,
		memAvailMiB: mem.availMiB,
		hasGPU:      hasGPU,
		renderMinor: renderMinor,
	}
	if mode == contractv1.ModeCgroup {
		mgrPID, mgrTicks, err := readManagerIdentity(cgFS, procFS)
		if err != nil {
			return hostFacts{}, err
		}
		facts.hasManager = true
		facts.managerPID = mgrPID
		facts.managerStartTicks = mgrTicks
		facts.modePrereqsOK = readModePrerequisites(cgFS)
	}
	return facts, nil
}

type peerProbeResult struct {
	deadSessions map[string]bool
	liveSessions map[string]peerWatch
}

func (d *Daemon) checkModeSwitchConflict(ctx context.Context, bootID string) error {
	var conflicting []string
	var otherMode string
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		q := store.NewQueries(tx)
		prev, err := q.GetLatestDaemonStart(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if prev.BootID != bootID {
			// New boot resets every surviving lease in phase A; mode change is safe.
			return nil
		}
		active, err := q.ListActiveLeases(ctx)
		if err != nil {
			return err
		}
		for _, l := range active {
			st := contractv1.LeaseState(l.State)
			if st != contractv1.LeaseStateGranted && st != contractv1.LeaseStateDraining {
				continue
			}
			if l.Mode.Valid && contractv1.Mode(l.Mode.String) != d.cfg.Mode {
				conflicting = append(conflicting, l.ID)
				otherMode = l.Mode.String
			}
		}
		if d.cfg.Mode == contractv1.ModeSlots {
			orphans, err := q.ListOrphanSlices(ctx)
			if err != nil {
				return err
			}
			for _, o := range orphans {
				if o.Charged != 0 {
					conflicting = append(conflicting, o.Unit)
					otherMode = string(contractv1.ModeCgroup)
				}
			}
			preps, err := q.ListSlicePreparations(ctx)
			if err != nil {
				return err
			}
			for _, p := range preps {
				conflicting = append(conflicting, p.Unit)
				otherMode = string(contractv1.ModeCgroup)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("daemon: check surviving lease modes: %w", err)
	}
	if len(conflicting) > 0 {
		slices.Sort(conflicting)
		conflicting = slices.Compact(conflicting)
		return fmt.Errorf("daemon: refusing mode change to %s while non-terminal leases or cgroup charges from %s survive: %s",
			d.cfg.Mode, otherMode, strings.Join(conflicting, ", "))
	}
	return nil
}

func (d *Daemon) probePeerSessions(ctx context.Context) (peerProbeResult, error) {
	res := peerProbeResult{
		deadSessions: make(map[string]bool),
		liveSessions: make(map[string]peerWatch),
	}
	var peerSessions []store.Session
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		active, err := listActiveSessionsTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, s := range active {
			if s.BindPeer != 0 && !s.PendingEndReason.Valid {
				peerSessions = append(peerSessions, s)
			}
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	for _, s := range peerSessions {
		if d.opts.PidWatcher == nil || !s.PeerPid.Valid || !s.PeerStartTicks.Valid {
			res.deadSessions[s.ID] = true
			continue
		}
		exited, release, err := d.opts.PidWatcher.Open(int(s.PeerPid.Int64), s.PeerStartTicks.Int64)
		if err != nil {
			res.deadSessions[s.ID] = true
			continue
		}
		if !peerRunning(exited) {
			release()
			res.deadSessions[s.ID] = true
			continue
		}
		res.liveSessions[s.ID] = peerWatch{exited: exited, release: release}
	}
	return res, nil
}

// Start acquires the state lock, migrates the store, starts listening on both unix sockets,
// runs reclaim phase A, and starts the single writer loop (and cgroup phase B worker in cgroup mode).
func (d *Daemon) Start(ctx context.Context) error {
	if d.cfg.Mode == contractv1.ModeCgroup {
		if d.opts.Systemd == nil {
			return errors.New("daemon: Systemd port is required in cgroup mode")
		}
		if d.opts.CgroupFS == nil || d.opts.CgroupRoot == "" {
			return errors.New("daemon: CgroupFS and CgroupRoot are required in cgroup mode")
		}
		if d.opts.Watcher == nil {
			return errors.New("daemon: CgroupWatcher is required in cgroup mode")
		}
		probe := d.probePeerPidfd
		if probe == nil {
			probe = probePeerPidfdSupport
		}
		if err := probe(); err != nil {
			return fmt.Errorf("daemon: cgroup-mode prerequisite failed: %w", err)
		}
	}

	d.startMu.Lock()
	if d.stopped {
		d.startMu.Unlock()
		return errors.New("daemon: already stopped")
	}
	if d.started {
		d.startMu.Unlock()
		return errors.New("daemon: already started")
	}
	d.started = true
	d.startDone = make(chan struct{})
	d.startMu.Unlock()
	defer close(d.startDone)

	startCtx, startCancel := context.WithCancel(ctx)
	defer startCancel()
	stopLink := context.AfterFunc(d.lifeCtx, startCancel)
	defer stopLink()

	if err := startCtx.Err(); err != nil {
		return err
	}

	lockFile, err := acquireFlock(d.cfg.StateDir)
	if err != nil {
		return err
	}
	d.lockMu.Lock()
	d.lockFile = lockFile
	d.lockMu.Unlock()

	cleanup := func() {
		d.stopOnce.Do(func() {
			d.lifeCancel()
			close(d.stopCh)
		})
		d.srvMu.Lock()
		cSrv, aSrv, uSrv := d.clientSrv, d.adminSrv, d.uiSrv
		cLn, aLn, uLn := d.clientLn, d.adminLn, d.uiLn
		d.clientSrv, d.adminSrv, d.uiSrv = nil, nil, nil
		d.clientLn, d.adminLn, d.uiLn = nil, nil, nil
		d.srvMu.Unlock()

		if cSrv != nil {
			_ = cSrv.Close()
		}
		if aSrv != nil {
			_ = aSrv.Close()
		}
		if uSrv != nil {
			_ = uSrv.Close()
		}
		if cLn != nil {
			_ = cLn.Close()
		}
		if aLn != nil {
			_ = aLn.Close()
		}
		if uLn != nil {
			_ = uLn.Close()
		}
		d.wg.Wait()
		_ = d.closeState()
	}

	if d.opts.Store == nil {
		st, err := store.Open(startCtx, filepath.Join(d.cfg.StateDir, "hostres.db"))
		if err != nil {
			cleanup()
			return fmt.Errorf("daemon: open store: %w", err)
		}
		d.opts.Store, d.ownStore = st, true
	}
	if err := d.opts.Store.MigrateUp(startCtx); err != nil {
		d.setStartupFailure(err.Error())
		cleanup()
		return fmt.Errorf("daemon: migrate store: %w", err)
	}

	if err := d.startListeners(); err != nil {
		d.setStartupFailure(err.Error())
		cleanup()
		return err
	}

	// Read boot_id interruptibly so Stop can cancel startup before mode check or Phase A.
	bootID, err := readBootIDCtx(startCtx, d.opts.ProcFS)
	if err != nil {
		d.setStartupFailure(err.Error())
		cleanup()
		return fmt.Errorf("daemon: %w", err)
	}
	if err := startCtx.Err(); err != nil {
		cleanup()
		return err
	}

	// Refuse mode change before mutating DB if incompatible leases survive on this boot.
	if err := d.checkModeSwitchConflict(startCtx, bootID); err != nil {
		d.setStartupFailure(err.Error())
		cleanup()
		return err
	}

	// Probe active peer-bound sessions via PidWatcher outside any write transaction, before phase A commits.
	peerProbe, err := d.probePeerSessions(startCtx)
	if err != nil {
		d.setStartupFailure(err.Error())
		cleanup()
		return fmt.Errorf("daemon: probe peer sessions: %w", err)
	}
	if err := startCtx.Err(); err != nil {
		peerProbe.releaseAll()
		cleanup()
		return err
	}

	facts, err := d.runPhaseA(startCtx, bootID, peerProbe)
	if err != nil {
		peerProbe.releaseAll()
		d.setStartupFailure(err.Error())
		cleanup()
		return fmt.Errorf("daemon: phase A: %w", err)
	}

	if err := startCtx.Err(); err != nil {
		peerProbe.releaseAll()
		cleanup()
		return err
	}

	d.hasManager = facts.hasManager
	d.managerPID = facts.managerPID
	d.managerStartTicks = facts.managerStartTicks

	d.watchPidWatcherFailure()
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.peerWatches = make(map[string]peerWatchHandle)
		for sid, w := range peerProbe.liveSessions {
			if _, active := d.ws.sessionDeadlines[sid]; active {
				d.watchPeer(sid, w)
			} else {
				w.release()
			}
		}
		d.writerLoop()
	}()
	if d.cfg.Mode == contractv1.ModeCgroup {
		d.wg.Add(3)
		go func() {
			defer d.wg.Done()
			d.eventWorkerLoop()
		}()
		go func() {
			defer d.wg.Done()
			d.cgroupWorkerLoop()
		}()
		go func() {
			defer d.wg.Done()
			d.gpuScanWorkerLoop()
		}()
	}
	d.phaseADone.Store(true)
	d.opts.Logger.Info("daemon started", "mode", string(d.cfg.Mode), "host_id", d.cfg.HostID)
	return nil
}

// Stop cancels startup and writer lifecycles, waits for Start and all goroutines to finish,
// shuts down HTTP listeners without committing state, and only then releases the flock.
func (d *Daemon) Stop(ctx context.Context) error {
	d.stopOnce.Do(func() {
		d.lifeCancel()
		close(d.stopCh)
	})

	d.startMu.Lock()
	d.stopped = true
	startDone := d.startDone
	d.startMu.Unlock()

	if startDone != nil {
		<-startDone
	}

	d.srvMu.Lock()
	cSrv, aSrv, uSrv := d.clientSrv, d.adminSrv, d.uiSrv
	d.clientSrv, d.adminSrv, d.uiSrv = nil, nil, nil
	d.clientLn, d.adminLn, d.uiLn = nil, nil, nil
	d.srvMu.Unlock()

	var errs []error
	if cSrv != nil {
		if err := cSrv.Shutdown(ctx); err != nil {
			_ = cSrv.Close()
			errs = append(errs, err)
		}
	}
	if aSrv != nil {
		if err := aSrv.Shutdown(ctx); err != nil {
			_ = aSrv.Close()
			errs = append(errs, err)
		}
	}
	if uSrv != nil {
		if err := uSrv.Shutdown(ctx); err != nil {
			_ = uSrv.Close()
			errs = append(errs, err)
		}
	}
	d.wg.Wait()

	return errors.Join(errors.Join(errs...), d.closeState())
}

func (d *Daemon) closeState() error {
	d.lockMu.Lock()
	defer d.lockMu.Unlock()
	var err error
	if d.ownStore {
		err = d.opts.Store.Close()
		d.ownStore = false
	}
	releaseFlock(d.lockFile)
	d.lockFile = nil
	return err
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
	uiPath := filepath.Join(d.cfg.SocketDir, "ui.sock")
	stalePaths := []string{clientPath, adminPath}
	if d.opts.UIHandler != nil {
		stalePaths = append(stalePaths, uiPath)
	}
	for _, p := range stalePaths {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("daemon: remove stale socket %s: %w", p, err)
		}
	}

	cLn, err := net.Listen("unix", clientPath)
	if err != nil {
		return fmt.Errorf("daemon: listen %s: %w", clientPath, err)
	}
	if err := os.Chmod(clientPath, 0o600); err != nil {
		_ = cLn.Close()
		return fmt.Errorf("daemon: chmod %s: %w", clientPath, err)
	}
	aLn, err := net.Listen("unix", adminPath)
	if err != nil {
		_ = cLn.Close()
		return fmt.Errorf("daemon: listen %s: %w", adminPath, err)
	}
	if err := os.Chmod(adminPath, 0o600); err != nil {
		_ = cLn.Close()
		_ = aLn.Close()
		return fmt.Errorf("daemon: chmod %s: %w", adminPath, err)
	}

	var uLn net.Listener
	if d.opts.UIHandler != nil {
		uLn, err = net.Listen("unix", uiPath)
		if err != nil {
			_ = cLn.Close()
			_ = aLn.Close()
			return fmt.Errorf("daemon: listen %s: %w", uiPath, err)
		}
		if err := os.Chmod(uiPath, 0o600); err != nil {
			_ = cLn.Close()
			_ = aLn.Close()
			_ = uLn.Close()
			return fmt.Errorf("daemon: chmod %s: %w", uiPath, err)
		}
	}

	cSrv := d.newHTTPServer(false)
	aSrv := d.newHTTPServer(true)

	d.srvMu.Lock()
	d.clientLn = cLn
	d.adminLn = aLn
	d.clientSrv = cSrv
	d.adminSrv = aSrv
	d.srvMu.Unlock()

	d.wg.Add(2)
	go func() {
		defer d.wg.Done()
		_ = cSrv.Serve(cLn)
	}()
	go func() {
		defer d.wg.Done()
		_ = aSrv.Serve(aLn)
	}()

	if uLn != nil {
		uSrv := d.newUIHTTPServer()
		d.srvMu.Lock()
		d.uiLn = uLn
		d.uiSrv = uSrv
		d.srvMu.Unlock()
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			_ = uSrv.Serve(uLn)
		}()
	}
	return nil
}

func (d *Daemon) clientEndpoint() contractv1.Endpoint {
	return contractv1.Endpoint("unix://" + filepath.Join(d.cfg.SocketDir, "hostres.sock"))
}

func (d *Daemon) subscribe() <-chan struct{} {
	d.notifyMu.RLock()
	ch := d.notifyCh
	d.notifyMu.RUnlock()
	return ch
}

// subscribePoll is subscribe for a long poll: it also returns the meminfo check
// to call after the channel has closed.
func (d *Daemon) subscribePoll() (<-chan struct{}, func() *apiError) {
	d.notifyMu.RLock()
	defer d.notifyMu.RUnlock()
	return d.notifyCh, d.notifyMem
}

// newMemCheck reads meminfo once, for whichever caller asks first, and gives all
// of them that result: the long polls woken by one commit learn of a failing
// read at the cost of a single read.
func (d *Daemon) newMemCheck() func() *apiError {
	return sync.OnceValue(func() *apiError {
		_, apiErr := d.readMemForCmd()
		return apiErr
	})
}

func (d *Daemon) broadcast() {
	d.notifyMu.Lock()
	close(d.notifyCh)
	d.notifyCh = make(chan struct{})
	d.notifyMem = d.newMemCheck()
	d.notifyMu.Unlock()
}

func (d *Daemon) setDBWritable(ok bool) {
	d.healthMu.Lock()
	d.dbWritable = ok
	d.healthMu.Unlock()
}

func (d *Daemon) setPanicFailure(reason string) {
	d.healthMu.Lock()
	d.panicReason = reason
	d.healthMu.Unlock()
}

func (d *Daemon) setStartupFailure(reason string) {
	d.healthMu.Lock()
	d.startupErr = reason
	d.healthMu.Unlock()
}

func (d *Daemon) hasPanicFailure() bool {
	d.healthMu.RLock()
	has := d.panicReason != ""
	d.healthMu.RUnlock()
	return has
}

func (d *Daemon) setCgroupHealth(dbusOK, classSlicesOK bool) {
	d.healthMu.Lock()
	d.dbusReachable = dbusOK
	d.classSlicesPresent = classSlicesOK
	d.healthMu.Unlock()
}
