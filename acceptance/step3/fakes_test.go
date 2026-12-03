package acceptance_test

// Test-owned fakes for the host ports that step 3 uses: the clock (wall and boot clock, separately
// steppable; a reboot restarts the boot clock) and ProcFS (an fs.FS whose boot_id read can be held, so a test can
// observe the daemon before reclaim phase A commits). The tests own these fakes so the implementation cannot
// weaken them; the daemon and the client see only the interfaces of package clock and io/fs.

import (
	"fmt"
	"io/fs"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/internal/livewait"
)

// Fake clock start: wall 2026-11-27T08:00:00Z, boot clock 1 h after boot.
var t0Wall = time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)

const t0Boot = time.Hour

// fakeClock implements clock.Clock. Advance moves both clocks and fires every timer whose deadline is reached;
// StepWall moves only the wall clock; Reboot restarts the boot clock and drops every pending timer.
//
// It also keeps an activity ledger for deterministic driving (deterministic time). Every timer arm,
// every proxied reply, every mark and every advance takes the next value of seq. faultProxy counts the requests
// in flight. changed is closed and replaced on every change, so a waiter needs no real-time polling. as(owner)
// gives a component (the client under test) its own view of the same clock, so its timers can be told apart
// from the daemon's.
type fakeClock struct {
	mu               sync.Mutex
	wall             time.Time
	boot             time.Duration
	timers           map[*fakeTimer]struct{}
	deaf             bool             // TimerAt hands out timers that never fire (TestDueWorkRunsBeforeEveryCall)
	observeTimerWait func(*fakeTimer) // set before start by tests that need to see a select evaluate C

	seq       uint64        // activity sequence
	lastReply uint64        // seq of the last reply faultProxy wrote (or dropped)
	inflight  int           // proxied requests read but not yet answered
	changed   chan struct{} // closed and replaced on every change of the ledger, the timers or the clocks
}

// setDeaf makes every later TimerAt return a timer that never fires, even when already due.
func (c *fakeClock) setDeaf() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deaf = true
}

var _ clock.Clock = (*fakeClock)(nil)

func newFakeClock() *fakeClock {
	return &fakeClock{wall: t0Wall, boot: t0Boot, timers: map[*fakeTimer]struct{}{}, changed: make(chan struct{})}
}

type fakeTimer struct {
	c        *fakeClock
	deadline time.Duration
	ch       chan struct{}
	done     bool   // fired or stopped
	owner    string // "" for the daemon and the harness; the owner of an as(owner) view otherwise
	armed    uint64 // seq when armed
}

func (ft *fakeTimer) C() <-chan struct{} {
	if observe := ft.c.observeTimerWait; observe != nil {
		observe(ft)
	}
	return ft.ch
}

func (ft *fakeTimer) Stop() {
	ft.c.mu.Lock()
	defer ft.c.mu.Unlock()
	if !ft.done {
		ft.done = true
		delete(ft.c.timers, ft)
		ft.c.notifyLocked()
	}
}

// notifyLocked wakes every waiter on changed. The caller holds c.mu.
func (c *fakeClock) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *fakeClock) Wall() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *fakeClock) Boot() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot
}

func (c *fakeClock) TimerAt(deadline time.Duration) clock.Timer { return c.timerAt(deadline, "") }

func (c *fakeClock) timerAt(deadline time.Duration, owner string) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	ft := &fakeTimer{c: c, deadline: deadline, ch: make(chan struct{}), owner: owner, armed: c.seq}
	c.notifyLocked()
	if c.deaf {
		ft.done = true
		return ft
	}
	if deadline <= c.boot {
		ft.done = true
		close(ft.ch)
		return ft
	}
	c.timers[ft] = struct{}{}
	return ft
}

// ownedClock is the view of a fakeClock that one component gets: the same clocks, timers tagged with owner.
type ownedClock struct {
	*fakeClock
	owner string
}

func (o ownedClock) TimerAt(deadline time.Duration) clock.Timer { return o.timerAt(deadline, o.owner) }

// as returns a view of c whose timers carry owner. The client under test uses clientOwner.
func (c *fakeClock) as(owner string) clock.Clock { return ownedClock{c, owner} }

const clientOwner = "client"

// mark returns a fresh activity seq: everything armed or answered later has a larger one.
func (c *fakeClock) mark() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	return c.seq
}

// requestBegin and requestEnd are called by faultProxy around every proxied request.
func (c *fakeClock) requestBegin() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inflight++
	c.notifyLocked()
}

func (c *fakeClock) requestEnd() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inflight--
	c.seq++
	c.lastReply = c.seq
	c.notifyLocked()
}

// Advance moves the wall and the boot clock forward by d and fires the timers that are due.
func (c *fakeClock) Advance(d time.Duration) {
	if d < 0 {
		panic("fakeClock.Advance: negative duration")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.advanceLocked(d)
}

// advanceLocked is Advance with c.mu held; it returns the seq of the advance.
func (c *fakeClock) advanceLocked(d time.Duration) uint64 {
	c.wall = c.wall.Add(d)
	c.boot += d
	for ft := range c.timers {
		if ft.deadline <= c.boot {
			ft.done = true
			close(ft.ch)
			delete(c.timers, ft)
		}
	}
	c.seq++
	c.notifyLocked()
	return c.seq
}

// StepWall moves only the wall clock (a clock step: NTP, an operator, a suspend on another clock).
func (c *fakeClock) StepWall(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
	c.notifyLocked()
}

// Reboot models a host reboot while the daemon is down: the wall clock moves on by downtime, the boot clock
// restarts at 7 s, and pending timers (which belonged to the dead daemon) are dropped without firing.
func (c *fakeClock) Reboot(downtime time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(downtime)
	c.boot = 7 * time.Second
	for ft := range c.timers {
		ft.done = true
		delete(c.timers, ft)
	}
	c.notifyLocked()
}

// describeLocked summarises the ledger for a liveness failure. The caller holds c.mu.
func (c *fakeClock) describeLocked() string {
	out := fmt.Sprintf("boot %v, seq %d, last reply %d, in flight %d, pending timers:", c.boot, c.seq, c.lastReply, c.inflight)
	for ft := range c.timers {
		out += fmt.Sprintf(" [owner %q armed %d deadline %v]", ft.owner, ft.armed, ft.deadline)
	}
	return out
}

// awaitTimer blocks until a timer owned by owner and armed after since is pending with exactly deadline, so the
// component that armed it is parked on it (a daemon long-poll). It fails after livenessLimit.
func (c *fakeClock) awaitTimer(t testing.TB, since uint64, owner string, deadline time.Duration, what string) {
	t.Helper()
	limit := time.NewTimer(livenessLimit)
	defer limit.Stop()
	for {
		c.mu.Lock()
		for ft := range c.timers {
			if ft.armed > since && ft.owner == owner && ft.deadline == deadline {
				c.mu.Unlock()
				return
			}
		}
		ch, state := c.changed, c.describeLocked()
		c.mu.Unlock()
		select {
		case <-ch:
		case <-limit.C:
			t.Fatalf("%s: no timer at %v armed within %v (%s)", what, deadline, livenessLimit, state)
		}
	}
}

// livenessLimit bounds every wait for the system under test to make progress. It only turns a hang into a
// failure. No outcome depends on it, because the fake clock does not move while such a wait is in progress.
// It is the shared generous bound, so a slow success on a busy host is not a failure.
var livenessLimit = livewait.Limit()

// driver moves the fake clock for one client under test, which uses clk.as(clientOwner), in place of a
// real-time pump (deterministic time). It advances only when the client is quiescent:
//   - no proxied request is in flight;
//   - with a proxy, a reply was written since the last advance, so the call that advance released has finished;
//   - every pending client timer was armed after that reply, so the finished attempt's deadline is stopped;
//   - at least one client timer was armed since the last advance, so the client waits on its clock again.
//
// It then advances exactly to the earliest pending client deadline. Daemon timers due by then fire with it.
type driver struct {
	t        testing.TB
	clk      *fakeClock
	proxied  bool   // the client reaches the daemon through faultProxy
	since    uint64 // seq of the last advance, or of the driver's creation
	done     chan error
	returned bool
	result   error
}

// newDriver marks the ledger. Create it before the first call whose reply the driver must count.
func newDriver(t testing.TB, clk *fakeClock, proxied bool) *driver {
	return &driver{t: t, clk: clk, proxied: proxied, since: clk.mark(), done: make(chan error, 1)}
}

// start runs call in a goroutine; until and wait drive it and collect its result.
func (d *driver) start(call func() error) {
	go func() { d.done <- call() }()
}

// quiescentLocked reports whether the client is quiescent and, if so, its next deadline. The caller holds
// d.clk.mu.
func (d *driver) quiescentLocked() (time.Duration, bool) {
	c := d.clk
	if c.inflight > 0 || (d.proxied && c.lastReply < d.since) {
		return 0, false
	}
	var next time.Duration
	fresh, found := false, false
	for ft := range c.timers {
		if ft.owner != clientOwner {
			continue
		}
		if d.proxied && ft.armed < c.lastReply {
			return 0, false
		}
		fresh = fresh || ft.armed > d.since
		if !found || ft.deadline < next {
			next, found = ft.deadline, true
		}
	}
	return next, fresh
}

// until drives the clock until the call returns (true) or, at a quiescent point, stop holds (false). A nil
// stop drives until the call returns.
func (d *driver) until(stop func() bool) bool {
	d.t.Helper()
	limit := time.NewTimer(livenessLimit)
	defer limit.Stop()
	for !d.returned {
		d.clk.mu.Lock()
		_, quiet := d.quiescentLocked()
		ch, state := d.clk.changed, d.clk.describeLocked()
		d.clk.mu.Unlock()
		if quiet {
			if stop != nil && stop() {
				return false
			}
			d.clk.mu.Lock()
			if next, quiet := d.quiescentLocked(); quiet { // only the daemon can have moved meanwhile
				d.since = d.clk.advanceLocked(next - d.clk.boot)
			}
			d.clk.mu.Unlock()
			continue
		}
		select {
		case err := <-d.done:
			d.returned, d.result = true, err
		case <-ch:
		case <-limit.C:
			d.t.Fatalf("the client under test made no progress within %v (%s)", livenessLimit, state)
		}
	}
	return true
}

// wait returns the call's result once it has returned, without moving the clock.
func (d *driver) wait() error {
	d.t.Helper()
	if !d.returned {
		select {
		case err := <-d.done:
			d.returned, d.result = true, err
		case <-time.After(livenessLimit):
			d.t.Fatalf("the call under test did not return within %v", livenessLimit)
		}
	}
	return d.result
}

const bootIDPath = "sys/kernel/random/boot_id"

// procFS builds the fake /proc: boot id and meminfo (MemTotal 46080 MiB, MemAvailable 40000 MiB).
func procFS(bootID string) fstest.MapFS {
	return fstest.MapFS{
		bootIDPath: {Data: []byte(bootID + "\n")},
		"meminfo": {Data: []byte("MemTotal:       47185920 kB\nMemFree:         1048576 kB\n" +
			"MemAvailable:   40960000 kB\nBuffers:          102400 kB\n")},
	}
}

// devFS builds the fake /dev: with a GPU it holds dri/renderD128 (the pilot host's RX 580 is renderD128).
func devFS(gpu bool) fstest.MapFS {
	if !gpu {
		return fstest.MapFS{"null": {Mode: fs.ModeDevice | fs.ModeCharDevice}}
	}
	return fstest.MapFS{
		"null":           {Mode: fs.ModeDevice | fs.ModeCharDevice},
		"dri/card0":      {Mode: fs.ModeDevice | fs.ModeCharDevice},
		"dri/renderD128": {Mode: fs.ModeDevice | fs.ModeCharDevice},
	}
}

// gateFS wraps an fs.FS; opening the boot id blocks until open() is called. Reclaim phase A reads the boot id
// outside its write transaction, so a held gate keeps the daemon before its phase A commit.
type gateFS struct {
	inner   fs.FS
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	waiting int // goroutines blocked on the gate
}

func newGateFS(inner fs.FS) *gateFS { return &gateFS{inner: inner, release: make(chan struct{})} }

func (g *gateFS) Open(name string) (fs.File, error) {
	if name == bootIDPath {
		g.mu.Lock()
		g.waiting++
		g.mu.Unlock()
		<-g.release
	}
	return g.inner.Open(name)
}

func (g *gateFS) open() { g.once.Do(func() { close(g.release) }) }

func (g *gateFS) blocked() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.waiting > 0
}

// eventually polls cond every 5 ms of real time until it holds or limit passes. It is only for a monotone
// condition that has no notification (a socket file appearing); limit is a liveness bound, not an outcome.
func eventually(t testing.TB, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not reached within %v: %s", limit, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
