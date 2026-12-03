package client_test

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/Shiftuia/hostres/client"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/internal/livewait"
)

func cancelledLeaseJSON() []byte {
	return []byte(`{
		"lease_id": "` + testLeaseID + `",
		"seq": 7,
		"host_id": "testhost",
		"session_id": "` + testSessionID + `",
		"tenant": "adhoc",
		"session_holder": "test",
		"class": "work",
		"state": "cancelled",
		"rev": 3,
		"request": {"request_id": "req-1", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none"},
		"enqueued_at": "2026-11-27T09:00:00.000Z",
		"end_reason": "client_cancel",
		"ended_at": "2026-11-27T09:02:00.000Z",
		"waited_ms": 120000,
		"wait_ms_by_reason": {"cpu_capacity": 120000}
	}`)
}

func openQueuedLease(t *testing.T, ep string) *client.Lease {
	t.Helper()
	c, err := client.New(client.Options{Endpoint: ep, Clock: newFakeClock()})
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.OpenSession(context.Background(), contractv1.SessionOpen{Tenant: "adhoc", Holder: "test", TTLS: 60})
	if err != nil {
		t.Fatal(err)
	}
	l, err := s.Submit(context.Background(), contractv1.LeaseRequest{
		RequestID: "req-1", Class: contractv1.ClassWork, CPUTokens: 1, GPU: contractv1.GPUNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestLeaseWatchFollowsLeaseToTerminalView checks that Watch long-polls from the last seen rev,
// delivers each newer view once, stores it on the lease, and closes the channel at the terminal state.
func TestLeaseWatchFollowsLeaseToTerminalView(t *testing.T) {
	var mu sync.Mutex
	var sinceRevs []string
	ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/sessions":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(sessionViewJSON("active"))
		case "/v1/leases":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(queuedLeaseJSON("cpu_capacity", ""))
		case "/v1/leases/" + testLeaseID:
			mu.Lock()
			sinceRevs = append(sinceRevs, r.URL.Query().Get("since_rev"))
			n := len(sinceRevs)
			mu.Unlock()
			if n == 1 {
				_, _ = w.Write(grantedLeaseJSON())
				return
			}
			_, _ = w.Write(cancelledLeaseJSON())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	l := openQueuedLease(t, ep)

	ctx, cancel := context.WithTimeout(context.Background(), livewait.Limit())
	defer cancel()
	var got []contractv1.LeaseView
	for v := range l.Watch(ctx) {
		got = append(got, v)
	}
	if ctx.Err() != nil {
		t.Fatal("Watch did not close the channel before the deadline")
	}

	if len(got) != 2 {
		t.Fatalf("Watch delivered %d views, want 2: %+v", len(got), got)
	}
	if got[0].State != contractv1.LeaseStateGranted || got[0].Rev != 2 {
		t.Fatalf("first view = state %s rev %d, want granted rev 2", got[0].State, got[0].Rev)
	}
	if got[1].State != contractv1.LeaseStateCancelled || got[1].Rev != 3 {
		t.Fatalf("terminal view = state %s rev %d, want cancelled rev 3", got[1].State, got[1].Rev)
	}
	if got[1].EndReason == nil || *got[1].EndReason != contractv1.EndReason("client_cancel") {
		t.Fatalf("terminal end_reason = %v, want client_cancel", got[1].EndReason)
	}
	if v := l.View(); v.State != contractv1.LeaseStateCancelled || v.Rev != 3 {
		t.Fatalf("lease.View() = state %s rev %d, want the terminal view", v.State, v.Rev)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sinceRevs) != 2 || sinceRevs[0] != "1" || sinceRevs[1] != "2" {
		t.Fatalf("since_rev sequence = %v, want [1 2]", sinceRevs)
	}
}

// TestLeaseWatchStopsWhenContextEnds checks that cancelling ctx closes the channel while the daemon still holds the poll.
func TestLeaseWatchStopsWhenContextEnds(t *testing.T) {
	polling := make(chan struct{}, 1)
	ep := startUnixServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/sessions":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(sessionViewJSON("active"))
		case "/v1/leases":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(queuedLeaseJSON("cpu_capacity", ""))
		case "/v1/leases/" + testLeaseID:
			select {
			case polling <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	l := openQueuedLease(t, ep)

	ctx, cancel := context.WithCancel(context.Background())
	ch := l.Watch(ctx)
	select {
	case <-polling:
	case <-livewait.After():
		t.Fatal("Watch never started its long-poll")
	}
	cancel()
	select {
	case v, ok := <-ch:
		if ok {
			t.Fatalf("Watch delivered %+v after cancel, want a closed channel", v)
		}
	case <-livewait.After():
		t.Fatal("Watch did not close after ctx cancel")
	}
	if l.View().State != contractv1.LeaseStateQueued {
		t.Fatalf("lease state = %s, want queued", l.View().State)
	}
}
