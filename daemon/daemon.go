//go:build linux

package daemon

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

const (
	contractMajor = 1
	contractMinor = 0
	contractPatch = 0
	contractHdr   = "Hostres-Contract"
	contractVal   = "1.0"

	defaultHTTPReadHeaderTimeout = 5 * time.Second
	defaultHTTPReadTimeout       = 15 * time.Second
	defaultHTTPIdleTimeout       = 60 * time.Second
	defaultHTTPMaxHeaderBytes    = 16 << 10 // 16 KiB
	defaultHTTPWriteTimeout      = 10 * time.Second
	defaultSSEWriteTimeout       = 5 * time.Second
	defaultSSEPageSize           = 128
)

// Daemon is the hostres resource broker daemon.
type Daemon struct {
	cfg    Config
	opts   Options
	ownUID int

	// Lifecycle coordination (R4-4): Start and writerLoop share lifeCtx; Stop joins Start and wg before unlocking.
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

	srvMu     sync.Mutex
	clientLn  net.Listener
	adminLn   net.Listener
	clientSrv *http.Server
	adminSrv  *http.Server

	cmdCh              chan writerReq
	reconcileTriggerCh chan struct{}
	stopSliceCh        chan string

	// snap is an immutable committed snapshot swapped atomically by the writer after each commit (R4-6).
	snap atomic.Pointer[readSnapshot]

	// notifyMu protects the broadcast wakeup channel for long-poll and SSE subscribers.
	notifyMu sync.RWMutex
	notifyCh chan struct{}

	// healthMu protects out-of-band failure flags (DB write errors, recovered panics, startup failures, D-Bus reachability).
	healthMu           sync.RWMutex
	dbWritable         bool
	panicReason        string
	startupErr         string
	dbusReachable      bool
	classSlicesPresent bool

	// ws is owned exclusively by the writer goroutine (and Phase A before it starts).
	ws writerState

	// Optional test hooks (zero values use production defaults).
	randRead              func([]byte) (int, error)
	txWrap                func(store.Tx) store.Tx
	onSSEWriteErr         func(error)
	onCmdQueued           func()
	httpReadHeaderTimeout time.Duration
	httpReadTimeout       time.Duration
	httpIdleTimeout       time.Duration
	httpMaxHeaderBytes    int
	sseWriteTimeout       time.Duration
	ssePageSize           int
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
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	d := &Daemon{
		cfg:                cfg,
		opts:               opts,
		ownUID:             os.Getuid(),
		lifeCtx:            lifeCtx,
		lifeCancel:         lifeCancel,
		stopCh:             make(chan struct{}),
		writerDone:         make(chan struct{}),
		cmdCh:              make(chan writerReq, 64),
		reconcileTriggerCh: make(chan struct{}, 1),
		stopSliceCh:        make(chan string, 256),
		notifyCh:           make(chan struct{}),
		dbWritable:         true,
	}
	return d, nil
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
	return d.opts.Store.Write(ctx, func(tx store.Tx) error {
		if d.txWrap != nil {
			tx = d.txWrap(tx)
		}
		return fn(tx)
	})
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

func readHostFacts(ctx context.Context, mode contractv1.Mode, procFS, devFS, cgFS fs.FS) (hostFacts, error) {
	type result struct {
		facts hostFacts
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		bootID, err := readBootID(procFS)
		if err != nil {
			ch <- result{err: err}
			return
		}
		mem, err := readMemInfo(procFS)
		if err != nil {
			ch <- result{err: err}
			return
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
				ch <- result{err: err}
				return
			}
			facts.hasManager = true
			facts.managerPID = mgrPID
			facts.managerStartTicks = mgrTicks
			facts.modePrereqsOK = readModePrerequisites(cgFS)
		}
		ch <- result{facts: facts}
	}()
	select {
	case res := <-ch:
		return res.facts, res.err
	case <-ctx.Done():
		return hostFacts{}, ctx.Err()
	}
}

type peerProbeResult struct {
	deadSessions map[string]bool
	leaseState   map[string]preReadSliceState
}

type preReadSliceState struct {
	exists    bool
	populated bool
	usage     sliceUsage
}

func (d *Daemon) probePeerSessions(ctx context.Context) (peerProbeResult, error) {
	res := peerProbeResult{
		deadSessions: make(map[string]bool),
		leaseState:   make(map[string]preReadSliceState),
	}
	var peerSessions []store.Session
	var leasesBySess map[string][]store.Lease
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		active, err := listActiveSessionsTx(ctx, tx)
		if err != nil {
			return err
		}
		for _, s := range active {
			if s.BindPeer != 0 {
				peerSessions = append(peerSessions, s)
			}
		}
		if len(peerSessions) > 0 && d.cfg.Mode == contractv1.ModeCgroup {
			leasesBySess = make(map[string][]store.Lease, len(peerSessions))
			for _, s := range peerSessions {
				ls, err := listSessionActiveLeasesTx(ctx, tx, s.ID)
				if err != nil {
					return err
				}
				leasesBySess[s.ID] = ls
			}
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	if d.opts.PidWatcher == nil {
		return res, nil
	}
	for _, s := range peerSessions {
		if !s.PeerPid.Valid || !s.PeerStartTicks.Valid {
			res.deadSessions[s.ID] = true
			continue
		}
		if _, err := d.opts.PidWatcher.Open(int(s.PeerPid.Int64), s.PeerStartTicks.Int64); err != nil {
			res.deadSessions[s.ID] = true
			if d.cfg.Mode == contractv1.ModeCgroup {
				for _, l := range leasesBySess[s.ID] {
					if contractv1.LeaseState(l.State) == contractv1.LeaseStateGranted {
						sn := leaseSliceName(contractv1.Class(l.Class), l.ID)
						ex, pop, rerr := readSlicePopulated(d.opts.CgroupFS, sn)
						st := preReadSliceState{exists: ex, populated: pop}
						if rerr == nil && ex && !pop {
							st.usage = readSliceUsage(d.opts.CgroupFS, sn)
						}
						res.leaseState[l.ID] = st
					}
				}
			}
		}
	}
	return res, nil
}

// Start acquires the state lock, migrates the store, starts listening on both unix sockets,
// runs reclaim phase A, and starts the single writer loop (and cgroup phase B worker in cgroup mode).
func (d *Daemon) Start(ctx context.Context) error {
	if d.opts.Store == nil {
		return errors.New("daemon: store is required")
	}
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
		cSrv, aSrv := d.clientSrv, d.adminSrv
		cLn, aLn := d.clientLn, d.adminLn
		d.clientSrv, d.adminSrv = nil, nil
		d.clientLn, d.adminLn = nil, nil
		d.srvMu.Unlock()

		if cSrv != nil {
			_ = cSrv.Close()
		}
		if aSrv != nil {
			_ = aSrv.Close()
		}
		if cLn != nil {
			_ = cLn.Close()
		}
		if aLn != nil {
			_ = aLn.Close()
		}
		d.wg.Wait()
		d.lockMu.Lock()
		if d.lockFile != nil {
			releaseFlock(d.lockFile)
			d.lockFile = nil
		}
		d.lockMu.Unlock()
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

	// Read host facts from ProcFS/DevFS/CgroupFS outside any write transaction, interruptibly (ADR-0001 §8, R4-4, R4-20).
	facts, err := readHostFacts(startCtx, d.cfg.Mode, d.opts.ProcFS, d.opts.DevFS, d.opts.CgroupFS)
	if err != nil {
		d.setStartupFailure(err.Error())
		cleanup()
		return fmt.Errorf("daemon: %w", err)
	}
	if err := startCtx.Err(); err != nil {
		cleanup()
		return err
	}

	// Probe active peer-bound sessions via PidWatcher outside any write transaction (ADR-0001 §8, S-15 step 7).
	peerProbe, err := d.probePeerSessions(startCtx)
	if err != nil {
		d.setStartupFailure(err.Error())
		cleanup()
		return fmt.Errorf("daemon: probe peer sessions: %w", err)
	}
	if err := startCtx.Err(); err != nil {
		cleanup()
		return err
	}

	if err := d.runPhaseA(startCtx, facts, peerProbe); err != nil {
		d.setStartupFailure(err.Error())
		cleanup()
		return fmt.Errorf("daemon: phase A: %w", err)
	}

	if err := startCtx.Err(); err != nil {
		cleanup()
		return err
	}

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		d.writerLoop()
	}()
	if d.cfg.Mode == contractv1.ModeCgroup {
		d.wg.Add(1)
		go func() {
			defer d.wg.Done()
			d.cgroupWorkerLoop()
		}()
	}
	d.phaseADone.Store(true)
	return nil
}

// Stop cancels startup and writer lifecycles, waits for Start and all goroutines to finish,
// shuts down HTTP listeners without committing state, and only then releases the flock (R4-4).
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
	cSrv, aSrv := d.clientSrv, d.adminSrv
	d.clientSrv, d.adminSrv = nil, nil
	d.clientLn, d.adminLn = nil, nil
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
	d.wg.Wait()

	d.lockMu.Lock()
	if d.lockFile != nil {
		releaseFlock(d.lockFile)
		d.lockFile = nil
	}
	d.lockMu.Unlock()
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

func (d *Daemon) broadcast() {
	d.notifyMu.Lock()
	close(d.notifyCh)
	d.notifyCh = make(chan struct{})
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
