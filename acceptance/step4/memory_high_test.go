package acceptance_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/Shiftuia/hostres/acceptance/fakehost"
	"github.com/Shiftuia/hostres/daemon"
)

func TestLegacyLeaseMemoryHighCleared(t *testing.T) {
	t.Run("restart", func(t *testing.T) {
		h := newHarness(t)
		s := h.open("client-a", 600)
		l := h.acquire(s, leaseReq("legacy", "work", 2, 128, "none"))
		id := str(t, l, "lease_id")
		slice := h.placeIn(l, "payload.service")
		h.stop()
		h.host.SetMemoryHigh(slice, 128*mib)
		h.cfg.MemMaxPct = 200 // Recovery must use the ceiling committed at grant.
		mark := h.host.Mark()
		h.start()

		calls := h.host.CallsSince(mark, "", slice)
		ops := opsOn(calls)
		if slices.Contains(ops, "StopUnit") || slices.Contains(ops, "StartTransientUnit") {
			t.Errorf("restart replaced the populated legacy slice: %v", ops)
		}
		wantLegacyMemoryHighCleared(t, h, slice, mark)
		view := h.getLease(s, id)
		wantState(t, view, "granted", "")
		if got := num(t, view, "grant", "mem_max_mib"); got != 192 {
			t.Errorf("recovered grant mem_max_mib = %d, want committed 192", got)
		}
		if !h.verifiedInThisStart(id) {
			t.Error("phase B did not verify the corrected slice in this start")
		}
		ok2xx(t, h.confirm(id), "confirm on the corrected slice")
	})

	t.Run("adoption", func(t *testing.T) {
		h := newHarness(t)
		s := h.open("client-a", 600)
		blocker := h.acquire(s, leaseReq("blocker", "work", 12, 0, "none"))
		l := h.submitOK(s, leaseReq("legacy", "work", 2, 128, "none"))
		wantState(t, l, "queued", "")
		id := str(t, l, "lease_id")
		slice := leaseSlice("work", id)
		h.host.CreateSlice(slice, 200, 128*mib, 192*mib)
		mark := h.host.Mark()
		ok2xx(t, h.release(s, str(t, blocker, "lease_id"), "success"), "release blocker")
		h.awaitState(s, id, "granted")

		calls := h.host.CallsSince(mark, "", slice)
		if len(calls) == 0 || calls[0].Op != "StartTransientUnit" || !errors.Is(calls[0].Err, daemon.ErrUnitExists) ||
			slices.Contains(opsOn(calls), "StopUnit") {
			t.Errorf("adoption calls = %v, want UnitExists followed by correction of the same slice", opsOn(calls))
		}
		wantLegacyMemoryHighCleared(t, h, slice, mark)
		if !h.verifiedInThisStart(id) {
			t.Error("adoption did not verify the corrected slice")
		}
	})
}

func wantLegacyMemoryHighCleared(t *testing.T, h *harness, slice string, mark uint64) {
	t.Helper()
	sets := h.host.CallsSince(mark, "SetUnitProperties", slice)
	if len(sets) != 1 {
		t.Errorf("SetUnitProperties calls = %d, want one to clear the finite MemoryHigh", len(sets))
	} else if got := sets[0].Props["MemoryHigh"]; got != fakehost.Unset {
		t.Errorf("SetUnitProperties MemoryHigh = %v (%T), want D-Bus uint64 infinity", got, got)
	}
	u, ok := h.host.UnitProps(slice)
	if !ok || u.MemoryHigh != fakehost.Unset || u.MemoryMax != 192*mib || u.MemorySwapMax != 0 {
		t.Errorf("D-Bus limits = %+v (present %t), want MemoryHigh=infinity, MemoryMax=192 MiB, MemorySwapMax=0", u, ok)
	}
	for file, want := range map[string]string{"memory.high": "max", "memory.max": "201326592", "memory.swap.max": "0"} {
		if got := h.host.CgroupFile(slice, file); got != want {
			t.Errorf("%s = %q after correction, want %q", file, got, want)
		}
	}
}
