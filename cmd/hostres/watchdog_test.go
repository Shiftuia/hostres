//go:build linux

package main

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/internal/livewait"
)

// These tests drive waitDaemon(ctx, d, watchdog, newTicker): d is any value with the daemon's
// Fatal and WaitForWriter methods, and newTicker(period) returns the tick channel and its stop
// function (runDaemon passes a time.Ticker's). READY=1 and WATCHDOG=1 go to NOTIFY_SOCKET as in
// production.

// heldWriter stands in for the daemon's writer as waitDaemon sees it. While held, WaitForWriter
// blocks the way it does behind a writer that never returns to its loop, so the test decides
// exactly when the writer answers.
type heldWriter struct {
	mu      sync.Mutex
	gate    chan struct{} // non-nil while held; closed on release
	entered chan struct{} // signalled when a WaitForWriter call blocks on the gate
	fatal   chan error
}

func newHeldWriter() *heldWriter {
	return &heldWriter{entered: make(chan struct{}, 1), fatal: make(chan error)}
}

func (w *heldWriter) Fatal() <-chan error { return w.fatal }

func (w *heldWriter) WaitForWriter(ctx context.Context) error {
	w.mu.Lock()
	gate := w.gate
	w.mu.Unlock()
	if gate == nil {
		return ctx.Err()
	}
	select {
	case w.entered <- struct{}{}:
	default:
	}
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *heldWriter) hold() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.gate = make(chan struct{})
}

func (w *heldWriter) release() {
	w.mu.Lock()
	defer w.mu.Unlock()
	close(w.gate)
	w.gate = nil
}

// notifySocket is the NOTIFY_SOCKET systemd gives a Type=notify unit.
type notifySocket struct {
	t    *testing.T
	conn *net.UnixConn
}

func listenNotify(t *testing.T) *notifySocket {
	t.Helper()
	// A short directory keeps the socket path within the UNIX socket limit.
	dir, err := os.MkdirTemp("", "hrwd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "n")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	t.Setenv("NOTIFY_SOCKET", path)
	return &notifySocket{t: t, conn: conn}
}

// next returns the next datagram's lines; the deadline only bounds liveness.
func (n *notifySocket) next(want string) []string {
	n.t.Helper()
	lines, ok := n.read(time.Now().Add(livewait.Bound(n.t)))
	if !ok {
		n.t.Fatalf("no %s within %v", want, livewait.Bound(n.t))
	}
	return lines
}

// pending returns a datagram already queued on the socket, without waiting for one. A notification
// is queued once SdNotify returns, so this sees every one sent before the caller's sync point.
func (n *notifySocket) pending() ([]string, bool) {
	n.t.Helper()
	if err := n.conn.SetReadDeadline(time.Time{}); err != nil {
		n.t.Fatal(err)
	}
	raw, err := n.conn.SyscallConn()
	if err != nil {
		n.t.Fatal(err)
	}
	buf := make([]byte, 4096)
	var k int
	var recvErr error
	if err := raw.Read(func(fd uintptr) bool {
		k, _, recvErr = syscall.Recvfrom(int(fd), buf, syscall.MSG_DONTWAIT)
		return true
	}); err != nil {
		n.t.Fatal(err)
	}
	if errors.Is(recvErr, syscall.EAGAIN) {
		return nil, false
	}
	if recvErr != nil {
		n.t.Fatal(recvErr)
	}
	return splitLines(buf[:k]), true
}

func (n *notifySocket) read(deadline time.Time) ([]string, bool) {
	n.t.Helper()
	if err := n.conn.SetReadDeadline(deadline); err != nil {
		n.t.Fatal(err)
	}
	buf := make([]byte, 4096)
	k, _, err := n.conn.ReadFromUnix(buf)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil, false
	}
	if err != nil {
		n.t.Fatal(err)
	}
	return splitLines(buf[:k]), true
}

func splitLines(b []byte) []string {
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

func (n *notifySocket) awaitPing() {
	n.t.Helper()
	lines := n.next("WATCHDOG=1")
	if len(lines) != 1 || lines[0] != "WATCHDOG=1" {
		n.t.Fatalf("notification %q, want WATCHDOG=1", lines)
	}
}

// injectedTicker replaces the watchdog ticker. Like time.Ticker it buffers one tick and drops the
// rest, so advancing it never blocks the test.
type injectedTicker struct {
	t       *testing.T
	period  chan time.Duration
	ticks   chan time.Time
	stopped chan struct{}
	now     time.Time
}

func newInjectedTicker(t *testing.T) *injectedTicker {
	return &injectedTicker{t: t, period: make(chan time.Duration, 1), ticks: make(chan time.Time, 1),
		stopped: make(chan struct{}), now: time.Unix(1_700_000_000, 0)}
}

func (k *injectedTicker) start(p time.Duration) (<-chan time.Time, func()) {
	k.period <- p
	var once sync.Once
	return k.ticks, func() { once.Do(func() { close(k.stopped) }) }
}

func (k *injectedTicker) advance(p time.Duration) {
	k.now = k.now.Add(p)
	select {
	case k.ticks <- k.now:
	default:
	}
}

// deliver advances the ticker and waits until the tick is queued for waitDaemon.
func (k *injectedTicker) deliver(p time.Duration) {
	k.t.Helper()
	k.now = k.now.Add(p)
	select {
	case k.ticks <- k.now:
	case <-time.After(livewait.Bound(k.t)):
		k.t.Fatalf("waitDaemon took no watchdog tick within %v", livewait.Bound(k.t))
	}
}

// startWaitDaemon runs waitDaemon with an injected ticker and WATCHDOG_USEC of watchdog, and
// returns once it has sent READY=1 and started the ticker at half that interval.
func startWaitDaemon(t *testing.T, n *notifySocket, w *heldWriter, ticker *injectedTicker,
	watchdog time.Duration) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- waitDaemon(ctx, w, watchdog, ticker.start) }()
	if lines := n.next("READY=1"); len(lines) != 1 || lines[0] != "READY=1" {
		t.Fatalf("first notification %q, want READY=1", lines)
	}
	select {
	case p := <-ticker.period:
		if p != watchdog/2 {
			t.Fatalf("watchdog ticker period %v, want half of WATCHDOG_USEC (%v)", p, watchdog/2)
		}
	case <-time.After(livewait.Bound(t)):
		t.Fatal("waitDaemon started no watchdog ticker after READY=1")
	}
	return cancel, done
}

// holdProbe holds the writer and delivers a tick, returning once waitDaemon's writer probe for it
// is blocked.
func holdProbe(t *testing.T, w *heldWriter, ticker *injectedTicker, p time.Duration) {
	t.Helper()
	w.hold()
	ticker.deliver(p)
	select {
	case <-w.entered:
	case <-time.After(livewait.Bound(t)):
		t.Fatal("waitDaemon sent no writer probe for the watchdog tick")
	}
}

// awaitReturn waits for waitDaemon to end after shutdown and checks it stopped its ticker.
func awaitReturn(t *testing.T, done <-chan error, ticker *injectedTicker) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waitDaemon after shutdown = %v, want nil", err)
		}
	case <-time.After(livewait.Bound(t)):
		t.Fatal("waitDaemon did not return after shutdown")
	}
	select {
	case <-ticker.stopped:
	default:
		t.Fatal("waitDaemon returned without stopping its watchdog ticker")
	}
}

// a writer that stops answering stops the WATCHDOG=1 pings, so systemd's watchdog restarts the
// daemon; once the writer answers again the pings resume on the next ticks. A held writer does not
// end waitDaemon by itself.
func TestWatchdogPingsStopWhileWriterHeld(t *testing.T) {
	const watchdog = 30 * time.Second
	n := listenNotify(t)
	w := newHeldWriter()
	ticker := newInjectedTicker(t)
	cancel, done := startWaitDaemon(t, n, w, ticker, watchdog)

	// The writer answers: every tick is a ping.
	for range 2 {
		ticker.deliver(watchdog / 2)
		n.awaitPing()
	}

	// The writer is held: the probe of the next tick blocks, and no tick after it pings.
	holdProbe(t, w, ticker, watchdog/2)
	for range 4 {
		ticker.advance(watchdog / 2)
	}
	if lines, ok := n.pending(); ok {
		t.Fatalf("notification %q sent while the writer was held, want no WATCHDOG=1", lines)
	}
	select {
	case err := <-done:
		t.Fatalf("waitDaemon returned %v while the writer was held, want it to keep waiting", err)
	default:
	}

	// The writer answers again: the held tick pings, and so do the ticks after it.
	w.release()
	n.awaitPing()
	ticker.deliver(watchdog / 2)
	n.awaitPing()

	cancel()
	awaitReturn(t, done, ticker)
}

// shutdown while the writer is held ends waitDaemon cleanly, without a ping.
func TestWatchdogShutdownWhileWriterHeld(t *testing.T) {
	const watchdog = 30 * time.Second
	n := listenNotify(t)
	w := newHeldWriter()
	ticker := newInjectedTicker(t)
	cancel, done := startWaitDaemon(t, n, w, ticker, watchdog)

	holdProbe(t, w, ticker, watchdog/2)
	cancel()
	awaitReturn(t, done, ticker)
	if lines, ok := n.pending(); ok {
		t.Fatalf("notification %q sent with the writer held, want none", lines)
	}
}
