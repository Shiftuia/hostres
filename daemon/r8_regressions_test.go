//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
)

// TestR8_Principle1_DurableOrphansAndModeSwitch verifies review 0013 principle 1:
// Phase B rebuilds its candidate set from DB rows (leases, orphans, preparations), host cgroup directories,
// and ListUnits; persisted orphan charges survive restart and refuse a same-boot switch to slots mode.
func TestR8_Principle1_DurableOrphansAndModeSwitch(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	// Force a populated orphan on a try-once GPU lease during prep.
	h.host.mu.Lock()
	h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		h.host.mu.Lock()
		h.host.createSliceLocked(name, 200, systemdUnsetUint64, systemdUnsetUint64, true)
		h.host.mu.Unlock()
		if ch != nil {
			ch <- "done"
		}
		return true, nil
	}
	h.host.mu.Unlock()

	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id":     "r8-p1-orphan",
		"class":          "work",
		"cpu_tokens":     4,
		"mem_mib":        0,
		"gpu":            "exclusive",
		"wait_timeout_s": 0,
	})
	if code != http.StatusCreated || lv["state"] != "timed_out" {
		t.Fatalf("try-once prep submit = %d %v, want timed_out", code, lv)
	}
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)

	// Confirm the orphan row is persisted in SQLite.
	var persisted int
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT count(*) FROM orphan_slices WHERE unit = ? AND charged = 1", slice).Scan(&persisted)
	}); err != nil {
		t.Fatal(err)
	}
	if persisted != 1 {
		t.Fatalf("persisted charged orphan_slices count = %d, want 1", persisted)
	}

	// Stop cgroup daemon and attempt a same-boot switch to slots mode: must be refused without mutating DB.
	h.stop()
	var startsBefore int
	stCheck, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := stCheck.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM daemon_starts").Scan(&startsBefore)
	}); err != nil {
		t.Fatal(err)
	}
	_ = stCheck.Close()

	h.cfg.Mode = contractv1.ModeSlots
	stSlots, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	dSlots, err := New(h.cfg, Options{
		Store:  stSlots,
		Clock:  h.clk,
		ProcFS: r6ProcFS{h: h.host, bootID: h.bootID},
		DevFS:  h.baseDevFS(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dSlots.Start(context.Background()); err == nil || !strings.Contains(err.Error(), slice) {
		_ = dSlots.Stop(context.Background())
		t.Fatalf("same-boot slots start with charged orphan = %v, want refusal naming %s", err, slice)
	}
	var startsAfter int
	if err := stSlots.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM daemon_starts").Scan(&startsAfter)
	}); err != nil {
		t.Fatal(err)
	}
	_ = stSlots.Close()
	if startsAfter != startsBefore {
		t.Fatalf("refused mode switch wrote daemon_starts: %d -> %d", startsBefore, startsAfter)
	}

	// Clear stray payload and restart in cgroup mode: recovery keeps the orphan, and the first
	// steady-state pass stops the empty slice and deletes the DB row.
	h.cfg.Mode = contractv1.ModeCgroup
	h.host.mu.Lock()
	h.host.startHook = nil
	h.host.cgFiles[sliceRelPath(slice)+"/cgroup.events"] = []byte("populated 0\nfrozen 0\n")
	h.host.mu.Unlock()
	h.clk.Advance(time.Second)
	h.mustStartCgroup()

	deadline := time.Now().Add(livewait.Limit())
	for {
		if err := h.st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(),
				"SELECT count(*) FROM orphan_slices WHERE unit = ?", slice).Scan(&persisted)
		}); err != nil {
			t.Fatal(err)
		}
		if persisted == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphan_slices count after cleanup = %d, want 0", persisted)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestR8_Principle2_PersistedCountersLostAndThrottleBaseline verifies review 0013 principle 2:
//  1. counters_lost persists across restarts so a recreated slice yields measured=false on release.
//  2. mem_high_baseline persists from grant so throttle growth during downtime or after a failed alert
//     commit emits exactly one lease_mem_throttled warning on recovery, increments epoch-2 metrics to 1,
//     and resets epoch-3 metrics to 0 on a subsequent restart (metrics.schema.json).
func TestR8_Principle2_PersistedCountersLostAndThrottleBaseline(t *testing.T) {
	t.Run("counters_lost survives restart", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openClient(600)

		code, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r8-p2-counters", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
		})
		if code != http.StatusCreated || lv["state"] != "granted" {
			t.Fatalf("submit = %d %v", code, lv)
		}
		lid := lv["lease_id"].(string)
		slice := leaseSliceName(enum.ClassWork, lid)

		// Remove slice while granted -> live reconcile recreates it and persists counters_lost=1.
		h.host.removeSlice(slice, true)
		_ = h.d.syncHostEvents(context.Background())
		deadline := time.Now().Add(livewait.Limit())
		for time.Now().Before(deadline) {
			h.host.mu.Lock()
			_, back := h.host.units[slice]
			h.host.mu.Unlock()
			if back && !h.d.isConfirmBlockedInMem(lid) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Restart daemon before releasing.
		h.stop()
		h.clk.Advance(time.Second)
		h.mustStartCgroup()

		code, rel := h.releaseLeaseJSON(sec, lid, "success")
		if code != http.StatusOK {
			t.Fatalf("release = %d %v", code, rel)
		}
		usage := rel["usage"].(map[string]any)
		if usage["measured"] != false {
			t.Fatalf("usage after restart of recreated slice = %v, want measured=false", usage)
		}
	})

	t.Run("throttle growth during downtime emits once and metrics reset on next start", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openClient(600)

		code, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r8-p2-throttle", "class": "work", "cpu_tokens": 2, "mem_mib": 1024, "gpu": "none",
		})
		if code != http.StatusCreated || lv["state"] != "granted" {
			t.Fatalf("submit = %d %v", code, lv)
		}
		lid := lv["lease_id"].(string)
		slice := leaseSliceName(enum.ClassWork, lid)
		memPath := sliceRelPath(slice) + "/memory.events"

		// Grow high from 0 -> 1 while the daemon is stopped.
		h.stop()
		h.host.mu.Lock()
		h.host.cgFiles[memPath] = []byte("low 0\nhigh 1\nmax 0\noom 0\noom_kill 0\n")
		h.host.mu.Unlock()

		// Epoch 2 recovers and emits lease_mem_throttled once; epoch 2 metrics count it as 1.
		h.clk.Advance(time.Second)
		h.mustStartCgroup()

		getMetricsAlerts := func() map[string]any {
			code, raw := h.doRaw(false, http.MethodGet, "/v1/metrics", "", nil, contractVal)
			if code != http.StatusOK {
				t.Fatalf("GET /v1/metrics = %d %s", code, raw)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			return m["alerts"].(map[string]any)
		}
		if got := getMetricsAlerts()["lease_mem_throttled"]; got != float64(1) {
			t.Fatalf("epoch 2 metrics.alerts.lease_mem_throttled = %v, want 1", got)
		}

		// Epoch 3 restarts again with high still 1: no duplicate warning, and epoch 3 metrics reset to 0 (absent): counters are per start.
		h.stop()
		h.clk.Advance(time.Second)
		h.mustStartCgroup()

		if _, present := getMetricsAlerts()["lease_mem_throttled"]; present {
			t.Fatalf("epoch 3 metrics.alerts.lease_mem_throttled unexpectedly present after restart (D-033)")
		}
		var evCount int
		if err := h.st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(),
				"SELECT count(*) FROM events WHERE kind = 'lease_mem_throttled' AND lease_id = ?", lid).Scan(&evCount)
		}); err != nil {
			t.Fatal(err)
		}
		if evCount != 1 {
			t.Fatalf("lease_mem_throttled event count across both restarts = %d, want 1", evCount)
		}
	})
}

// TestR8_Principle3_ConfirmFencesTerminalObservation verifies writer-owned confirm and
// terminal observation: confirm validates placement and live slice identity synchronously on the
// writer, replays without altering confirmed_at/rev, and terminal observations read cgroupfs live.
func TestR8_Principle3_ConfirmFencesTerminalObservation(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openClient(600)

	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r8-p3-fence", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "exclusive",
	})
	if code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("submit = %d %v", code, lv)
	}
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)

	h.host.setSelfCgroup(slice)
	code, body1 := h.confirmLeaseJSON(lid)
	if code != http.StatusOK {
		t.Fatalf("first confirm = %d %v", code, body1)
	}
	code, body2 := h.confirmLeaseJSON(lid)
	if code != http.StatusOK {
		t.Fatalf("replayed confirm = %d %v", code, body2)
	}
	if body1["confirmed_at"] != body2["confirmed_at"] || body1["rev"] != body2["rev"] {
		t.Fatalf("replayed confirm mutated view: first=%v second=%v", body1, body2)
	}

	// Verify observeSliceForReleaseInWriter samples live cgroupfs population cleanly.
	obs := h.d.observeSliceForReleaseInWriter(slice)
	if obs.pop != popEmpty {
		t.Fatalf("obs.pop = %v, want popEmpty", obs.pop)
	}
	if errors.Is(h.d.lifeCtx.Err(), context.Canceled) {
		t.Fatal("daemon unexpectedly canceled")
	}
}
