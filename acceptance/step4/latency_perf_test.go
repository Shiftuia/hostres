//go:build perf

package acceptance_test

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// TestGrantP99DuringCloseAndRescan measures wall-clock grant latency, so it runs only in `make perf` (tag perf,
// no race detector) on a quiet host: each grant starts with a close request on the wire and a live cgroup
// rescan awaiting D-Bus properties, and the grant's HTTP write releases the property reply. No synthetic sleep
// or fake-clock time enters the measurement. `make check` keeps the deterministic half,
// TestGrantDoesNotWaitOnCloseOrRescan.
func TestGrantP99DuringCloseAndRescan(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	sentinel := h.acquire(f, leaseReq("scan", "work", 1, 0, "none"))
	unit := str(t, sentinel, "grant", "slice")
	const samples = 100
	var times []time.Duration
	for i := range samples {
		closer := h.open("client-b", 600)
		h.acquire(closer, leaseReq("closing", "work", 1, 0, "none"))
		request := leaseReq(fmt.Sprint(i), "work", 1, 0, "none")
		times = append(times, grantDuringCloseAndRescan(t, h, unit, f, closer, request, false))
	}
	slices.Sort(times)
	p99 := times[98] // nearest rank, ceil(0.99 * 100)
	budget := 100 * time.Millisecond
	t.Logf("%d end-to-end grants, p99 %s (limit <%s)", samples, p99, budget)
	if p99 >= budget {
		t.Errorf("grant p99 = %s, want <%s", p99, budget)
	}
}
