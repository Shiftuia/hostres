//go:build linux

package clock

import (
	"container/heap"
	"errors"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

var (
	processStart = time.Now()

	defaultSchedOnce sync.Once
	defaultSched     *bootScheduler
)

func bootNow() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		d := time.Since(processStart)
		if d < 0 {
			return 0
		}
		return d
	}
	return time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)*time.Nanosecond
}

// timerAtBoot schedules deadline on a single process-wide CLOCK_BOOTTIME min-heap scheduler
// so there is never an OS thread or timerfd per timer and no syscall failure can panic.
func timerAtBoot(deadline time.Duration) Timer {
	if deadline <= bootNow() {
		ch := make(chan struct{})
		close(ch)
		return closedTimer{ch: ch}
	}
	defaultSchedOnce.Do(func() {
		defaultSched = newBootScheduler(bootNow, defaultOpenTimerFDs)
	})
	return defaultSched.timerAt(deadline)
}

func defaultOpenTimerFDs() (int, int, error) {
	tfd, err := unix.TimerfdCreate(unix.CLOCK_BOOTTIME, unix.TFD_CLOEXEC|unix.TFD_NONBLOCK)
	if err != nil {
		return -1, -1, err
	}
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		_ = unix.Close(tfd)
		return -1, -1, err
	}
	return tfd, efd, nil
}

type bootTimer struct {
	sched    *bootScheduler
	deadline time.Duration
	ch       chan struct{}
	index    int
	done     bool
}

func (t *bootTimer) C() <-chan struct{} { return t.ch }

func (t *bootTimer) Stop() {
	s := t.sched
	s.mu.Lock()
	if !t.done {
		t.done = true
		if t.index >= 0 {
			wasHead := t.index == 0
			heap.Remove(&s.timers, t.index)
			if wasHead {
				s.signalWakeLocked()
			}
		}
	}
	s.mu.Unlock()
}

type timerHeap []*bootTimer

func (h timerHeap) Len() int           { return len(h) }
func (h timerHeap) Less(i, j int) bool { return h[i].deadline < h[j].deadline }
func (h timerHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *timerHeap) Push(x any) {
	bt := x.(*bootTimer)
	bt.index = len(*h)
	*h = append(*h, bt)
}

func (h *timerHeap) Pop() any {
	old := *h
	n := len(old)
	bt := old[n-1]
	old[n-1] = nil
	bt.index = -1
	*h = old[:n-1]
	return bt
}

type bootScheduler struct {
	nowFn func() time.Duration

	mu         sync.Mutex
	timers     timerHeap
	tfd        int
	efd        int
	useTimerfd bool
	wakeCh     chan struct{}
	stopCh     chan struct{}
	stopped    bool
	doneCh     chan struct{}
}

func newBootScheduler(nowFn func() time.Duration, openFDs func() (int, int, error)) *bootScheduler {
	tfd, efd, err := openFDs()
	useTimerfd := err == nil
	if !useTimerfd {
		tfd, efd = -1, -1
	}
	s := &bootScheduler{
		nowFn:      nowFn,
		tfd:        tfd,
		efd:        efd,
		useTimerfd: useTimerfd,
		wakeCh:     make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
	go s.run()
	return s
}

func (s *bootScheduler) timerAt(deadline time.Duration) Timer {
	ch := make(chan struct{})
	if deadline <= s.nowFn() {
		close(ch)
		return closedTimer{ch: ch}
	}
	bt := &bootTimer{
		sched:    s,
		deadline: deadline,
		ch:       ch,
		index:    -1,
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return bt
	}
	if deadline <= s.nowFn() {
		bt.done = true
		close(bt.ch)
		s.mu.Unlock()
		return bt
	}
	heap.Push(&s.timers, bt)
	if bt.index == 0 {
		s.signalWakeLocked()
	}
	s.mu.Unlock()
	return bt
}

func (s *bootScheduler) signalWakeLocked() {
	if s.stopped {
		return
	}
	if s.useTimerfd && s.efd >= 0 {
		var one [8]byte
		one[0] = 1
		_, _ = unix.Write(s.efd, one[:])
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

func (s *bootScheduler) close() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		<-s.doneCh
		return
	}
	s.stopped = true
	if s.useTimerfd && s.efd >= 0 {
		var one [8]byte
		one[0] = 1
		_, _ = unix.Write(s.efd, one[:])
	}
	close(s.stopCh)
	s.mu.Unlock()
	<-s.doneCh
}

func (s *bootScheduler) fireDueAndPeek() (time.Duration, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return 0, false, true
	}
	now := s.nowFn()
	for len(s.timers) > 0 && s.timers[0].deadline <= now {
		bt := heap.Pop(&s.timers).(*bootTimer)
		if !bt.done {
			bt.done = true
			close(bt.ch)
		}
	}
	if len(s.timers) == 0 {
		return 0, false, false
	}
	return s.timers[0].deadline, true, false
}

func (s *bootScheduler) closeFDs() {
	s.mu.Lock()
	s.useTimerfd = false
	tfd, efd := s.tfd, s.efd
	s.tfd, s.efd = -1, -1
	s.mu.Unlock()
	if tfd >= 0 {
		_ = unix.Close(tfd)
	}
	if efd >= 0 {
		_ = unix.Close(efd)
	}
}

func (s *bootScheduler) run() {
	defer close(s.doneCh)
	defer s.closeFDs()

	if !s.useTimerfd {
		s.runFallback()
		return
	}
	if !s.runTimerfd() {
		s.closeFDs()
		s.runFallback()
	}
}

// runTimerfd waits on the single CLOCK_BOOTTIME timerfd and eventfd.
// Returns true on clean shutdown, or false to fall back to a time.Timer wake loop without panicking.
func (s *bootScheduler) runTimerfd() bool {
	fds := []unix.PollFd{
		{Fd: int32(s.tfd), Events: unix.POLLIN},
		{Fd: int32(s.efd), Events: unix.POLLIN},
	}
	for {
		nextDeadline, hasNext, stopped := s.fireDueAndPeek()
		if stopped {
			return true
		}
		var spec unix.ItimerSpec
		var flags int
		if hasNext {
			spec.Value = unix.NsecToTimespec(nextDeadline.Nanoseconds())
			flags = unix.TFD_TIMER_ABSTIME
		}
		if err := unix.TimerfdSettime(s.tfd, flags, &spec, nil); err != nil {
			return false
		}
		fds[0].Revents = 0
		fds[1].Revents = 0
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false
		}
		var buf [8]byte
		if fds[1].Revents != 0 {
			_, _ = unix.Read(s.efd, buf[:])
		}
		if fds[0].Revents != 0 {
			_, _ = unix.Read(s.tfd, buf[:])
		}
	}
}

func (s *bootScheduler) runFallback() {
	var t *time.Timer
	defer func() {
		if t != nil {
			t.Stop()
		}
	}()
	for {
		nextDeadline, hasNext, stopped := s.fireDueAndPeek()
		if stopped {
			return
		}
		if !hasNext {
			select {
			case <-s.wakeCh:
			case <-s.stopCh:
				return
			}
			continue
		}
		wait := nextDeadline - s.nowFn()
		if wait <= 0 {
			continue
		}
		const maxFallbackSleep = time.Second
		if wait > maxFallbackSleep {
			wait = maxFallbackSleep
		}
		if t == nil {
			t = time.NewTimer(wait)
		} else {
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
			t.Reset(wait)
		}
		select {
		case <-t.C:
		case <-s.wakeCh:
		case <-s.stopCh:
			return
		}
	}
}
