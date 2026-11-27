package acceptance_test

// Test-owned fakes for the ports of ADR-0001 §15 that step 3 uses: the clock (wall and boot clock, separately
// steppable; a reboot restarts the boot clock) and ProcFS (an fs.FS whose boot_id read can be held, so a test can
// observe the daemon before reclaim phase A commits). The tests own these fakes so the implementation cannot
// weaken them; the daemon and the client see only the interfaces of package clock and io/fs.

import (
	"io/fs"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Shiftuia/hostres/clock"
)

// Fake clock start: wall 2026-11-27T08:00:00Z, boot clock 1 h after boot.
var t0Wall = time.Date(2026, 11, 27, 8, 0, 0, 0, time.UTC)

const t0Boot = time.Hour

// fakeClock implements clock.Clock. Advance moves both clocks and fires every timer whose deadline is reached;
// StepWall moves only the wall clock; Reboot restarts the boot clock and drops every pending timer.
type fakeClock struct {
	mu     sync.Mutex
	wall   time.Time
	boot   time.Duration
	timers map[*fakeTimer]struct{}
	deaf   bool // TimerAt hands out timers that never fire (TestDueWorkRunsBeforeEveryCall)
}

// setDeaf makes every later TimerAt return a timer that never fires, even when already due.
func (c *fakeClock) setDeaf() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deaf = true
}

var _ clock.Clock = (*fakeClock)(nil)

func newFakeClock() *fakeClock {
	return &fakeClock{wall: t0Wall, boot: t0Boot, timers: map[*fakeTimer]struct{}{}}
}

type fakeTimer struct {
	c        *fakeClock
	deadline time.Duration
	ch       chan struct{}
	done     bool // fired or stopped
}

func (ft *fakeTimer) C() <-chan struct{} { return ft.ch }

func (ft *fakeTimer) Stop() {
	ft.c.mu.Lock()
	defer ft.c.mu.Unlock()
	if !ft.done {
		ft.done = true
		delete(ft.c.timers, ft)
	}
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

func (c *fakeClock) TimerAt(deadline time.Duration) clock.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	ft := &fakeTimer{c: c, deadline: deadline, ch: make(chan struct{})}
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

// Advance moves the wall and the boot clock forward by d and fires the timers that are due.
func (c *fakeClock) Advance(d time.Duration) {
	if d < 0 {
		panic("fakeClock.Advance: negative duration")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
	c.boot += d
	for ft := range c.timers {
		if ft.deadline <= c.boot {
			ft.done = true
			close(ft.ch)
			delete(c.timers, ft)
		}
	}
}

// StepWall moves only the wall clock (a clock step: NTP, an operator, a suspend on another clock).
func (c *fakeClock) StepWall(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wall = c.wall.Add(d)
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
}

// pump advances the clock by step every few milliseconds of real time until stop is closed. Client tests use it
// where the client must wait on its own clock (retry backoff) with nothing else driving time.
func (c *fakeClock) pump(step time.Duration, stop <-chan struct{}) {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			c.Advance(step)
		}
	}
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

// devFS builds the fake /dev: with a GPU it holds dri/renderD128 (ADR-0001 Context: RX 580 at renderD128).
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
// outside its write transaction (ADR-0001 §8), so a held gate keeps the daemon before its phase A commit.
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

// eventually polls cond every 5 ms of real time until it holds or limit passes.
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
