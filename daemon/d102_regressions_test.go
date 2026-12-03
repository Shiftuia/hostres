//go:build linux

package daemon

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
)

// enforcement_failed clears after a later success that someone else brought about, on the
// periodic tick alone: no watcher overflow and no restart.
func TestD102_RepairedLimitsClearEnforcementFailed(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)
	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "d102", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("grant: %d %v", code, lv)
	}
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)
	h.host.setSelfCgroup(slice)

	setWeight := func(weight uint64, setErr error) {
		h.host.mu.Lock()
		defer h.host.mu.Unlock()
		h.host.setPropsErr[slice] = setErr
		h.host.units[slice].cpuWeight = weight
		h.host.writeLimitsLocked(sliceRelPath(slice), weight, systemdUnsetUint64, systemdUnsetUint64)
	}
	awaitFailed := func(want int) {
		t.Helper()
		deadline := time.Now().Add(livewait.Limit())
		for {
			var got int
			if err := h.st.Read(context.Background(), func(tx store.Tx) error {
				return tx.QueryRowContext(context.Background(),
					"SELECT enforcement_failed FROM leases WHERE id = ?", lid).Scan(&got)
			}); err != nil {
				t.Fatal(err)
			}
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("enforcement_failed = %d, want %d", got, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	setWeight(100, errors.New("refused"))
	h.d.runPeriodicReinspectOnce()
	awaitFailed(1)
	if code, body := h.confirmLeaseJSON(lid); code != http.StatusServiceUnavailable {
		t.Fatalf("confirm of a failed lease = %d %v, want 503", code, body)
	}

	setWeight(200, nil)
	h.d.runPeriodicReinspectOnce()
	awaitFailed(0)
	deadline := time.Now().Add(livewait.Limit())
	for {
		code, body := h.confirmLeaseJSON(lid)
		if code == http.StatusOK {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("confirm after the repair = %d %v, want 200", code, body)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
