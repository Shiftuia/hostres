package acceptance_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"testing"
	"time"
)

func onRequestWritten(signal func()) context.Context {
	trace := &httptrace.ClientTrace{WroteRequest: func(_ httptrace.WroteRequestInfo) { signal() }}
	return httptrace.WithClientTrace(context.Background(), trace)
}

// Each grant starts with a close request on the wire and a live cgroup
// rescan awaiting D-Bus properties. The grant's HTTP write releases the
// property reply. No synthetic sleep or fake-clock time enters the measurement.
func TestGrantP99DuringCloseAndRescan(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	sentinel := h.acquire(f, leaseReq("scan", "work", 1, 0, "none"))
	unit := str(t, sentinel, "grant", "slice")
	const samples = 100
	var times []time.Duration
	for i := range samples {
		closer := h.open("video-studio", 600)
		h.acquire(closer, leaseReq("closing", "work", 1, 0, "none"))
		request := leaseReq(fmt.Sprint(i), "work", 1, 0, "none")
		times = append(times, grantDuringCloseAndRescan(t, h, unit, f, closer, request))
	}
	slices.Sort(times)
	p99 := times[98] // nearest rank, ceil(0.99 * 100)
	budget := 100 * time.Millisecond
	if raceEnabled {
		// Use NFR-7's real-systemd budget as a sanity bound under instrumentation.
		budget = time.Second
	}
	t.Logf("%d end-to-end grants, p99 %s (race=%t, limit <%s)", samples, p99, raceEnabled, budget)
	if p99 >= budget {
		t.Errorf("grant p99 = %s, want <%s (race=%t)", p99, budget, raceEnabled)
	}
}

func grantDuringCloseAndRescan(t *testing.T, h *harness, unit string, f, closer sess, request map[string]any) time.Duration {
	t.Helper()
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	defer resume()
	mark := h.host.mark()
	h.host.setPlan(unit, jobPlan{inspectGate: gate})
	h.host.removeSlice(unit) // a watcher removal schedules a live rescan of lease slices
	h.host.awaitCall(t, mark, "ListUnits", "", true)
	h.host.awaitCall(t, mark, "GetUnitProperties", unit, false)

	closeWritten := make(chan struct{})
	signalClose := sync.OnceFunc(func() { close(closeWritten) })
	closed := make(chan reply, 1)
	go func() {
		defer close(closed)
		closed <- h.doContext(onRequestWritten(signalClose), clientSocket, "POST", "/v1/sessions/"+closer.id+"/close",
			closer.secret, "session-close.schema.json", map[string]any{"outcome": "success"}, "session.schema.json")
	}()
	select {
	case <-closeWritten:
	case <-time.After(callTimeout):
		t.Fatal("concurrent close request did not reach the socket")
	}

	r := h.doContext(onRequestWritten(resume), clientSocket, "POST", "/v1/leases", f.secret, "lease-request.schema.json", request, "lease.schema.json")
	start := r.sentAt
	if r.status != http.StatusCreated {
		t.Fatalf("fitting enqueue: %v", r)
	}
	id := str(t, r.obj, "lease_id")
	for r.obj["state"] == "queued" {
		path := fmt.Sprintf("/v1/leases/%s?since_rev=%d&wait_s=60", id, num(t, r.obj, "rev"))
		r = h.do(clientSocket, "GET", path, f.secret, "", nil, "lease.schema.json")
		ok2xx(t, r, "await measured grant")
	}
	elapsed := r.receivedAt.Sub(start)
	ok2xx(t, recv(t, closed, "concurrent close"), "concurrent close")
	wantState(t, r.obj, "granted", "")
	ok2xx(t, h.release(f, id, "success"), "release measured grant")
	return elapsed
}
