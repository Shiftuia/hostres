//go:build linux

package clock

import (
	"errors"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

func bootNow() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		panic("clock: clock_gettime(CLOCK_BOOTTIME) failed: " + err.Error())
	}
	return time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)*time.Nanosecond
}

// timerAtBoot arms an absolute Linux CLOCK_BOOTTIME timerfd so suspend does not delay due deadlines (R4-10).
func timerAtBoot(deadline time.Duration) Timer {
	ch := make(chan struct{})
	if deadline <= bootNow() {
		close(ch)
		return closedTimer{ch: ch}
	}

	tfd, err := unix.TimerfdCreate(unix.CLOCK_BOOTTIME, unix.TFD_CLOEXEC|unix.TFD_NONBLOCK)
	if err != nil {
		panic("clock: timerfd_create(CLOCK_BOOTTIME) failed: " + err.Error())
	}
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC|unix.EFD_NONBLOCK)
	if err != nil {
		_ = unix.Close(tfd)
		panic("clock: eventfd failed: " + err.Error())
	}

	spec := unix.ItimerSpec{
		Value: unix.NsecToTimespec(deadline.Nanoseconds()),
	}
	if err := unix.TimerfdSettime(tfd, unix.TFD_TIMER_ABSTIME, &spec, nil); err != nil {
		_ = unix.Close(tfd)
		_ = unix.Close(efd)
		panic("clock: timerfd_settime(CLOCK_BOOTTIME) failed: " + err.Error())
	}

	lt := &linuxBootTimer{
		tfd: tfd,
		efd: efd,
		ch:  ch,
	}
	go lt.wait()
	return lt
}

type linuxBootTimer struct {
	tfd int
	efd int
	ch  chan struct{}

	mu     sync.Mutex
	done   bool
	closed bool
}

func (t *linuxBootTimer) wait() {
	defer func() {
		t.mu.Lock()
		t.closed = true
		t.mu.Unlock()
		_ = unix.Close(t.tfd)
		_ = unix.Close(t.efd)
	}()

	fds := []unix.PollFd{
		{Fd: int32(t.tfd), Events: unix.POLLIN},
		{Fd: int32(t.efd), Events: unix.POLLIN},
	}
	for {
		fds[0].Revents = 0
		fds[1].Revents = 0
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || fds[1].Revents != 0 {
			return
		}
		if fds[0].Revents != 0 {
			var exp [8]byte
			_, _ = unix.Read(t.tfd, exp[:])
			t.mu.Lock()
			if !t.done {
				t.done = true
				close(t.ch)
			}
			t.mu.Unlock()
			return
		}
	}
}

func (t *linuxBootTimer) C() <-chan struct{} {
	return t.ch
}

func (t *linuxBootTimer) Stop() {
	t.mu.Lock()
	if !t.done {
		t.done = true
		if !t.closed {
			var one [8]byte
			one[0] = 1
			_, _ = unix.Write(t.efd, one[:])
		}
	}
	t.mu.Unlock()
}
