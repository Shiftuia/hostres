package acceptance_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
)

func onRequestWritten(signal func()) context.Context {
	trace := &httptrace.ClientTrace{WroteRequest: func(_ httptrace.WroteRequestInfo) { signal() }}
	return httptrace.WithClientTrace(context.Background(), trace)
}

// TestGrantDoesNotWaitOnCloseOrRescan is the deterministic half of the grant latency budget: with a session
// close on the wire and a live cgroup rescan held inside its D-Bus property read, every fitting request is
// granted before that read returns and with the fake clock still, so a grant never queues behind another
// request's host calls. The wall-clock p99 is TestGrantP99DuringCloseAndRescan, in `make perf`.
func TestGrantDoesNotWaitOnCloseOrRescan(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	sentinel := h.acquire(f, leaseReq("scan", "work", 1, 0, "none"))
	unit := str(t, sentinel, "grant", "slice")
	boot := h.clk.Boot()
	for i := range 5 {
		closer := h.open("client-b", 600)
		h.acquire(closer, leaseReq("closing", "work", 1, 0, "none"))
		grantDuringCloseAndRescan(t, h, unit, f, closer, leaseReq(fmt.Sprint(i), "work", 1, 0, "none"), true)
	}
	if got := h.clk.Boot(); got != boot {
		t.Fatalf("the boot clock moved %s during the grants, want none", got-boot)
	}
}

// grantDuringCloseAndRescan grants request while closer's close is on the wire and a live rescan waits in
// GetUnitProperties of unit, and returns the grant's end-to-end time. The property read is released when the
// grant request is written, or, with holdRescan, only after the grant has been answered.
func grantDuringCloseAndRescan(t *testing.T, h *harness, unit string, f, closer sess, request map[string]any, holdRescan bool) time.Duration {
	t.Helper()
	gate := make(chan struct{})
	resume := sync.OnceFunc(func() { close(gate) })
	defer resume()
	mark := h.host.Mark()
	h.host.SetPlan(unit, fakehost.JobPlan{InspectGate: gate})
	h.host.RemoveSlice(unit) // a watcher removal schedules a live rescan of lease slices
	h.host.AwaitCall(t, mark, "ListUnits", "", true)
	h.host.AwaitCall(t, mark, "GetUnitProperties", unit, false)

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

	release := resume
	if holdRescan {
		release = func() {}
	}
	r := h.doContext(onRequestWritten(release), clientSocket, "POST", "/v1/leases", f.secret, "lease-request.schema.json", request, "lease.schema.json")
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
	wantState(t, r.obj, "granted", "")
	resume()
	ok2xx(t, recv(t, closed, "concurrent close"), "concurrent close")
	ok2xx(t, h.release(f, id, "success"), "release measured grant")
	return elapsed
}
