//go:build linux

package pidfd

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Shiftuia/hostres/internal/livewait"
)

// childEnv makes the test binary a child that lives until its stdin closes.
const childEnv = "HOSTRES_PIDFD_TEST_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(childEnv) == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func newWatcher(t *testing.T) *Watcher {
	t.Helper()
	w, err := New(os.DirFS("/proc"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

func selfTicks(t *testing.T) (int, int64) {
	t.Helper()
	pid := os.Getpid()
	ticks, err := readStartTicks(os.DirFS("/proc"), pid)
	if err != nil {
		t.Fatal(err)
	}
	return pid, ticks
}

// openFDs counts this process's open descriptors; the first call also lets the runtime set up what reading
// a directory needs, so call it once before taking a baseline.
func openFDs(t *testing.T) int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(ents) - 1 // the directory's own descriptor
}

func baselineFDs(t *testing.T) int {
	t.Helper()
	openFDs(t)
	return openFDs(t)
}

// watchedCount is the size of the poll set beyond the wake descriptor.
func watchedCount(w *Watcher) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.watched)
}

func awaitHeld(t *testing.T, w *Watcher, watched, fds int) {
	t.Helper()
	livewait.Until(t, "watched pidfds and open descriptors settle", func() bool {
		return watchedCount(w) == watched && openFDs(t) == fds
	})
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestWatcherSelfAndMismatch(t *testing.T) {
	w := newWatcher(t)
	pid, ticks := selfTicks(t)
	ch, release, err := w.Open(pid, ticks)
	if err != nil {
		t.Fatalf("Open(self): %v", err)
	}
	defer release()
	if closed(ch) {
		t.Fatal("self exited unexpectedly")
	}
	if _, _, err := w.Open(pid, ticks+1); err == nil {
		t.Fatal("expected mismatch error for wrong start ticks")
	}
}

// A session's end releases its pidfd: neither descriptors nor the poll set grow with the number of sessions a
// live peer has opened and closed.
func TestOpenReleaseHundredTimesHoldsNothing(t *testing.T) {
	w := newWatcher(t)
	pid, ticks := selfTicks(t)
	base := baselineFDs(t)

	for i := range 100 {
		ch, release, err := w.Open(pid, ticks)
		if err != nil {
			t.Fatalf("Open %d: %v", i, err)
		}
		release()
		if closed(ch) {
			t.Fatalf("release %d reported the live peer as exited", i)
		}
	}
	awaitHeld(t, w, 0, base)

	releases := make([]func(), 0, 100)
	for i := range 100 {
		_, release, err := w.Open(pid, ticks)
		if err != nil {
			t.Fatalf("Open %d: %v", i, err)
		}
		releases = append(releases, release)
	}
	awaitHeld(t, w, 100, base+100)
	for _, release := range releases {
		release()
	}
	awaitHeld(t, w, 0, base)
}

// The daemon releases every ended session, peer exits included, and may release twice: a release after the
// exit or a second release never closes a descriptor number a later Open reused.
func TestReleaseAfterExitAndTwiceKeepsOtherWatches(t *testing.T) {
	w := newWatcher(t)
	pid, ticks := selfTicks(t)

	child := exec.Command(os.Args[0])
	child.Env = append(os.Environ(), childEnv+"=1")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	childTicks, err := readStartTicks(os.DirFS("/proc"), child.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	exited, releaseChild, err := w.Open(child.Process.Pid, childTicks)
	if err != nil {
		t.Fatalf("Open(child): %v", err)
	}
	_ = stdin.Close()
	livewait.Until(t, "child exit seen", func() bool { return closed(exited) })
	_ = child.Wait()
	livewait.Until(t, "exited child unwatched", func() bool { return watchedCount(w) == 0 })
	base := baselineFDs(t) // the child's pipe and process handle are gone with Wait

	releaseChild()
	self, releaseSelf, err := w.Open(pid, ticks)
	if err != nil {
		t.Fatalf("Open(self): %v", err)
	}
	releaseChild()
	if got := openFDs(t); got != base+1 {
		t.Fatalf("%d open descriptors after a repeated release of an exited watch, want %d: it closed the live one",
			got, base+1)
	}
	awaitHeld(t, w, 1, base+1)
	if closed(self) {
		t.Fatal("the live watch reports an exit after another watch's repeated release")
	}

	releaseSelf()
	releaseSelf()
	awaitHeld(t, w, 0, base)
}

// The poller failing is reported on Failed with poll(2)'s error; the watcher then refuses new watches and Close
// still frees every descriptor. poll(2) fails with EINVAL once the set outgrows RLIMIT_NOFILE: the limit is
// lowered under 64 held pidfds and a release wakes the poller to rebuild its set.
func TestPollErrorIsReportedOnFailed(t *testing.T) {
	before := baselineFDs(t)
	w, err := New(os.DirFS("/proc"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	pid, ticks := selfTicks(t)
	releases := make([]func(), 0, 64)
	for i := range 64 {
		_, release, err := w.Open(pid, ticks)
		if err != nil {
			t.Fatalf("Open %d: %v", i, err)
		}
		releases = append(releases, release)
	}
	select {
	case err := <-w.Failed():
		t.Fatalf("Failed fired before any poll error: %v", err)
	default:
	}

	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
		t.Fatal(err)
	}
	restore := func() {
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &lim); err != nil {
			t.Fatalf("restore RLIMIT_NOFILE: %v", err)
		}
	}
	low := lim
	low.Cur = 16
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &low); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	releases[0]()

	select {
	case err := <-w.Failed():
		restore()
		if !errors.Is(err, unix.EINVAL) {
			t.Fatalf("Failed delivered %v, want poll(2)'s EINVAL", err)
		}
	case <-livewait.Context(t).Done():
		restore()
		t.Fatal("a poll error was not reported on Failed")
	}

	if _, _, err := w.Open(pid, ticks); err == nil {
		t.Fatal("Open succeeded on a watcher whose poller stopped: no exit would ever be seen")
	}
	closedCh := make(chan struct{})
	go func() {
		_ = w.Close()
		close(closedCh)
	}()
	select {
	case <-closedCh:
	case <-livewait.Context(t).Done():
		t.Fatal("Close hung after the poller failed")
	}
	if got := openFDs(t); got != before {
		t.Fatalf("%d open descriptors after Close, want %d", got, before)
	}
}

func TestCloseReportsNoFailure(t *testing.T) {
	w, err := New(os.DirFS("/proc"))
	if err != nil {
		t.Fatal(err)
	}
	pid, ticks := selfTicks(t)
	if _, _, err := w.Open(pid, ticks); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-w.Failed():
		if err != nil {
			t.Fatalf("a clean Close was reported as a failure: %v", err)
		}
	default:
	}
}
