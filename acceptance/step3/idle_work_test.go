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
	reads *atomic.Int64
}

func (p *countingMemFS) Open(name string) (fs.File, error) {
	if name == "meminfo" {
		p.reads.Add(1)
	}
	return p.FS.Open(name)
}

func TestIdleQueuedLeaseWorkRate(t *testing.T) {
	const (
		waiters = 50
		ttl     = 60
		wait    = 90
		poll    = 60 * time.Second
	)
	h := newStoppedHarness(t)
	h.logSink = io.Discard
	var reads atomic.Int64
	h.wrapProcFS = func(fsys fs.FS) fs.FS {
		return &countingMemFS{FS: fsys, reads: &reads}
	}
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

	start := h.clk.Boot()
	base := reads.Load()
	var wg sync.WaitGroup
	for _, q := range queue {
		mark := h.clk.mark()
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
		h.clk.awaitTimer(t, mark, "", start+poll, "queued long poll")
	}

	// Stagger the renewals so independent clients do not hide redundant wakeups in one burst.
	for _, q := range queue {
		h.clk.Advance(400 * time.Millisecond)
		ok2xx(t, h.heartbeat(q.sess), "renew queued session")
	}
	h.clk.Advance(400 * time.Millisecond)
	ok2xx(t, h.heartbeat(holder), "renew holder session")
	h.clk.Advance(start + poll - h.clk.Boot())
	wg.Wait()
	const budget = 2*waiters + 2*(waiters+1) + 10
	if n := reads.Load() - base; n > budget {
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
