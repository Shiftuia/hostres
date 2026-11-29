package acceptance_test

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type countingMemFS struct {
	fs.FS
	reads atomic.Int64
	fail  atomic.Bool
}

func (p *countingMemFS) Open(name string) (fs.File, error) {
	if name == "meminfo" {
		p.reads.Add(1)
		if p.fail.Load() {
			return nil, fs.ErrPermission
		}
	}
	return p.FS.Open(name)
}

func (h *harness) trackMeminfo() *countingMemFS {
	proc := &countingMemFS{}
	h.wrapProcFS = func(fsys fs.FS) fs.FS {
		proc.FS = fsys
		return proc
	}
	return proc
}

// The poll evaluates timer.C after taking its subscription and processing the
// previous wake. The writer's deadlines in these slots fixtures come later.
func watchPollWaits(c *fakeClock, deadline time.Duration, stop <-chan struct{}) <-chan *fakeTimer {
	waits := make(chan *fakeTimer)
	c.observeTimerWait = func(timer *fakeTimer) {
		if timer.deadline == deadline {
			select {
			case waits <- timer:
			case <-stop:
			}
		}
	}
	return waits
}

func awaitPollWaits(t *testing.T, waits <-chan *fakeTimer, count int, phase string) {
	t.Helper()
	limit := time.NewTimer(livenessLimit)
	defer limit.Stop()
	seen := make(map[*fakeTimer]bool, count)
	for len(seen) < count {
		select {
		case timer := <-waits:
			if seen[timer] {
				t.Fatalf("%s: poll waited twice before all %d polls reached the barrier", phase, count)
			}
			seen[timer] = true
		case <-limit.C:
			t.Fatalf("%s: %d of %d polls reached the barrier", phase, len(seen), count)
		}
	}
}

func TestIdleQueuedLeaseWorkRate(t *testing.T) {
	const (
		waiters = 50
		ttl     = 75
		wait    = 90
		poll    = 60 * time.Second
	)
	h := newStoppedHarness(t)
	h.logSink = io.Discard
	proc := h.trackMeminfo()
	start := h.clk.Boot()
	stopWatching := make(chan struct{})
	waits := watchPollWaits(h.clk, start+poll, stopWatching)
	var wg sync.WaitGroup
	defer func() {
		close(stopWatching)
		h.clk.Advance(max(0, start+poll-h.clk.Boot()))
		wg.Wait()
	}()
	h.start()
	ok2xx(t, h.setSwitch("cpu_capacity_tokens", 1), "set capacity")
	holder := h.open("adhoc", ttl)
	wantState(t, h.submitOK(holder, leaseReq("hold", "work", 1, 0, "none")), "granted", "")

	type waiter struct {
		sess
		id  string
		rev int64
	}
	queue := make([]waiter, waiters)
	for i := range queue {
		s := h.open("adhoc", ttl)
		v := h.submitOK(s, leaseReq("queued", "work", 1, 0, "none", "wait_timeout_s", wait))
		wantState(t, v, "queued", "")
		queue[i] = waiter{s, str(t, v, "lease_id"), num(t, v, "rev")}
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	if err := h.d.WaitForWriter(ctx); err != nil {
		t.Fatal(err)
	}

	base := proc.reads.Load()
	for _, q := range queue {
		path := fmt.Sprintf("/v1/leases/%s?wait_s=%d&since_rev=%d", q.id, int(poll/time.Second), q.rev)
		wg.Go(func() {
			r := h.do(clientSocket, http.MethodGet, path, q.secret, "", nil, "lease.schema.json")
			ok2xx(t, r, "queued long poll")
			wantState(t, r.obj, "queued", "")
			if rev := num(t, r.obj, "rev"); rev != q.rev {
				t.Errorf("idle long poll revision = %d, want %d", rev, q.rev)
			}
			if at := h.clk.Boot(); at != start+poll {
				t.Errorf("idle long poll returned at %v, want %v", at, start+poll)
			}
		})
	}
	awaitPollWaits(t, waits, waiters, "initial subscription")

	// Each renewal has its own wake, and every poll must process it before the next renewal.
	for i, q := range queue {
		h.clk.Advance(400 * time.Millisecond)
		ok2xx(t, h.heartbeat(q.sess), "renew queued session")
		awaitPollWaits(t, waits, waiters, fmt.Sprintf("queued session renewal %d", i+1))
	}
	h.clk.Advance(400 * time.Millisecond)
	ok2xx(t, h.heartbeat(holder), "renew holder session")
	awaitPollWaits(t, waits, waiters, "holder renewal")
	h.clk.Advance(start + poll - h.clk.Boot())
	wg.Wait()
	const budget = 2*waiters + 2*(waiters+1) + 10
	if n := proc.reads.Load() - base; n > budget {
		t.Errorf("%d meminfo reads in one fake minute with %d queued leases and %d renewals, limit %d", n, waiters, waiters+1, budget)
	}

	// Keep the TTL out of the way of the lease deadline.
	for _, q := range queue {
		ok2xx(t, h.heartbeat(q.sess), "keep queued session alive through lease deadline")
	}
	ok2xx(t, h.heartbeat(holder), "keep holder session alive through lease deadline")
	h.clk.Advance(wait*time.Second - poll)
	h.health()
	if n := h.dbInt("SELECT count(*) FROM leases WHERE state = 'timed_out' AND end_reason = 'wait_timeout'"); n != waiters {
		t.Errorf("%d leases timed out at %d s, want %d", n, wait, waiters)
	}
}

func TestQueuedLeasePollSurfacesMeminfoFailureWithinHeartbeat(t *testing.T) {
	const (
		ttl       = 90
		heartbeat = ttl / 3 * time.Second
		poll      = 60 * time.Second
	)
	h := newStoppedHarness(t)
	proc := h.trackMeminfo()
	start := h.clk.Boot()
	stopWatching := make(chan struct{})
	waits := watchPollWaits(h.clk, start+poll, stopWatching)
	var wg sync.WaitGroup
	defer func() {
		close(stopWatching)
		h.clk.Advance(start + poll - h.clk.Boot())
		wg.Wait()
	}()
	h.start()
	ok2xx(t, h.setSwitch("cpu_capacity_tokens", 1), "set capacity")
	s := h.open("adhoc", ttl)
	wantState(t, h.submitOK(s, leaseReq("hold", "work", 1, 0, "none")), "granted", "")
	queued := h.submitOK(s, leaseReq("queued", "work", 1, 0, "none", "wait_timeout_s", ttl))
	wantState(t, queued, "queued", "")
	path := fmt.Sprintf("/v1/leases/%s?wait_s=%d&since_rev=%d",
		str(t, queued, "lease_id"), int(poll/time.Second), num(t, queued, "rev"))
	result := make(chan reply, 1)
	wg.Go(func() {
		defer close(result)
		result <- h.do(clientSocket, http.MethodGet, path, s.secret, "", nil, "lease.schema.json")
	})
	awaitPollWaits(t, waits, 1, "initial subscription")

	proc.fail.Store(true)
	h.clk.Advance(heartbeat)
	ok2xx(t, h.heartbeat(s), "renew session with a queued lease")
	select {
	case r, ok := <-result:
		if !ok {
			t.Fatal("long poll exited without a reply")
		}
		if r.status != http.StatusInternalServerError || r.code() != "internal" {
			t.Fatalf("long poll after meminfo failure = %v, want 500 internal", r)
		}
	case <-waits:
		t.Fatalf("meminfo failure stayed silent: long poll returned to waiting after the %v heartbeat", heartbeat)
	case <-time.After(livenessLimit):
		t.Fatal("long poll did not process the heartbeat wake")
	}
}
