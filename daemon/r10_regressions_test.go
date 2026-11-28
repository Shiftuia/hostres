//go:build linux

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

// TestR10_DurableGenerationFence verifies review 0015 item 1:
// 1. Slice and session generations are durable in SQLite across restarts and increment on writer mutations.
// 2. A stale live-reconcile orphan absence observation is discarded without deleting a newer charged orphan.
func TestR10_DurableGenerationFence(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	sid, sec := h.openFaro(600)

	// Session gen increments durably on heartbeat.
	sGen0 := h.d.currentSessionGen(sid)
	code, _ := h.doRaw(false, http.MethodPost, "/v1/sessions/"+sid+"/heartbeat", sec, []byte(`{}`), contractVal)
	if code != http.StatusOK {
		t.Fatalf("heartbeat = %d", code)
	}
	sGen1 := h.d.currentSessionGen(sid)
	if sGen1 != sGen0+1 {
		t.Fatalf("session gen after heartbeat = %d, want %d", sGen1, sGen0+1)
	}

	// Create a charged GPU orphan via a failed try-once prep on an already-populated slice.
	h.host.mu.Lock()
	h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		h.host.mu.Lock()
		h.host.createSliceLocked(name, 400, systemdUnsetUint64, systemdUnsetUint64, true)
		h.host.mu.Unlock()
		if ch != nil {
			ch <- "done"
		}
		return true, nil
	}
	h.host.mu.Unlock()

	code, olv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r10-orphan", "class": "prod", "cpu_tokens": 4, "mem_mib": 0, "gpu": "exclusive", "wait_timeout_s": 0,
	})
	if code != http.StatusCreated || olv["state"] != "timed_out" {
		t.Fatalf("orphan submit = %d %v", code, olv)
	}
	lid := olv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassProd, lid)
	curGen := h.d.currentSliceGen(slice)
	if curGen == 0 {
		t.Fatalf("slice %s durable gen = 0, want > 0", slice)
	}

	// Inject a stale live-reconcile absence observation with gen = curGen - 1: it must be discarded.
	resp := h.d.sendWriter(context.Background(), writerReq{
		kind: cmdApplyLiveReconcile,
		reconcileResult: liveReconcileResult{
			modePrereqsOK: true,
			dbusOK:        true,
			orphans: []orphanObservation{
				{name: slice, pop: popAbsent, gen: curGen - 1},
			},
		},
	})
	if resp.apiErr != nil {
		t.Fatalf("cmdApplyLiveReconcile: %v", resp.apiErr)
	}

	var orphanCount int
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT count(*) FROM orphan_slices WHERE unit = ? AND charged = 1", slice).Scan(&orphanCount)
	}); err != nil {
		t.Fatal(err)
	}
	if orphanCount != 1 {
		t.Fatalf("stale reconcile deleted durable orphan: count = %d, want 1", orphanCount)
	}

	// Verify slice_generations persists across restart.
	h.stop()
	h.clk.Advance(time.Second)
	h.mustStartCgroup()
	if got := h.d.currentSliceGen(slice); got < curGen {
		t.Fatalf("slice gen after restart = %d, want >= %d", got, curGen)
	}
}

// TestR10_ElapsedDeadlineFinalDuringRecovery verifies review 0015 item 2:
// a heartbeat after a session's deadline has elapsed during recovery cannot extend expires_at_ms
// or cancel the pending TTL expiry.
func TestR10_ElapsedDeadlineFinalDuringRecovery(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	sid, sec := h.openFaro(10)

	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r10-ttl", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("submit = %d %v", code, lv)
	}

	h.stop()
	h.host.mu.Lock()
	h.host.listUnitsErr = errors.New("dbus down")
	h.host.mu.Unlock()
	h.clk.Advance(time.Second)
	if err := h.startCgroup(false); err != nil {
		t.Fatalf("startCgroup(false): %v", err)
	}

	var deadlineBefore int64
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT expires_at_ms FROM sessions WHERE id = ?", sid).Scan(&deadlineBefore)
	}); err != nil {
		t.Fatal(err)
	}

	h.clk.Advance(11 * time.Second)
	hbCode, hbRaw := h.doRaw(false, http.MethodPost, "/v1/sessions/"+sid+"/heartbeat", sec, []byte(`{}`), contractVal)
	var hbBody map[string]any
	if err := json.Unmarshal(hbRaw, &hbBody); err != nil {
		t.Fatalf("unmarshal heartbeat reply: %v (%s)", err, hbRaw)
	}
	if hbCode != http.StatusGone || hbBody["code"] != string(contractv1.ErrorCodeSessionEnded) {
		t.Fatalf("late heartbeat during recovery = %d %v, want 410 session_ended", hbCode, hbBody)
	}

	var deadlineAfter int64
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT expires_at_ms FROM sessions WHERE id = ?", sid).Scan(&deadlineAfter)
	}); err != nil {
		t.Fatal(err)
	}
	if deadlineAfter != deadlineBefore {
		t.Fatalf("late heartbeat overwrote expires_at_ms: %d -> %d", deadlineBefore, deadlineAfter)
	}
}

// TestR10_TerminalReceiptEmitsThrottleAlertAtomically verifies review 0015 item 3:
// unrecorded memory.high growth seen in the fenced terminal observation emits lease_mem_throttled
// in the same transaction as the terminal release receipt.
func TestR10_TerminalReceiptEmitsThrottleAlertAtomically(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openFaro(600)

	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r10-throttle", "class": "work", "cpu_tokens": 2, "mem_mib": 1024, "gpu": "none",
	})
	if code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("submit = %d %v", code, lv)
	}
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)

	// Grow memory.events high=1 silently (without inotify) and release immediately.
	h.host.mu.Lock()
	h.host.cgFiles[sliceRelPath(slice)+"/memory.events"] = []byte("low 0\nhigh 1\nmax 0\noom 0\noom_kill 0\n")
	h.host.cgFiles[sliceRelPath(slice)+"/memory.current"] = []byte("1073741824\n")
	h.host.mu.Unlock()

	code, rel := h.releaseLeaseJSON(sec, lid, "success")
	if code != http.StatusOK || rel["state"] != "released" {
		t.Fatalf("release = %d %v, want released", code, rel)
	}

	var throttleSeq, releaseSeq int64
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		if err := tx.QueryRowContext(context.Background(),
			"SELECT seq FROM events WHERE lease_id = ? AND kind = 'lease_mem_throttled'", lid).Scan(&throttleSeq); err != nil {
			return err
		}
		return tx.QueryRowContext(context.Background(),
			"SELECT seq FROM events WHERE lease_id = ? AND kind = 'lease_released'", lid).Scan(&releaseSeq)
	}); err != nil {
		t.Fatalf("expected both lease_mem_throttled and lease_released events: %v", err)
	}
	if throttleSeq >= releaseSeq {
		t.Fatalf("throttle seq %d >= release seq %d", throttleSeq, releaseSeq)
	}
}

// TestR10_CancelledPrepRetainsChargeWhileWorkerRuns verifies review 0015 item 4:
// cancelling a preparing lease keeps its CPU, memory, and exclusive GPU charged on /status and /metrics
// while the preparation worker is still running and through detached cleanup.
func TestR10_CancelledPrepRetainsChargeWhileWorkerRuns(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openFaro(600)

	startEntered := make(chan struct{})
	startResume := make(chan struct{})
	h.host.mu.Lock()
	h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		h.host.mu.Lock()
		h.host.createSliceLocked(name, 400, 1024*mibBytes, 1536*mibBytes, false)
		h.host.mu.Unlock()
		close(startEntered)
		<-startResume
		if ch != nil {
			ch <- "done"
		}
		return true, nil
	}
	h.host.mu.Unlock()

	subDone := make(chan int, 1)
	go func() {
		code, _ := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r10-charge", "class": "work", "cpu_tokens": 4, "mem_mib": 1024, "gpu": "exclusive",
		})
		subDone <- code
	}()

	<-startEntered
	var lid string
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT id FROM leases WHERE request_id = 'r10-charge'").Scan(&lid)
	}); err != nil {
		t.Fatal(err)
	}
	if code, rel := h.releaseLeaseJSON(sec, lid, "abandoned"); code != http.StatusOK || rel["state"] != "cancelled" {
		t.Fatalf("cancel preparing lease = %d %v", code, rel)
	}

	// While runGrantPrep is still blocked in startHook, both /status and /metrics must keep the charge.
	sCode, sRaw := h.doRaw(false, http.MethodGet, "/v1/status", "", nil, contractVal)
	mCode, mRaw := h.doRaw(false, http.MethodGet, "/v1/metrics", "", nil, contractVal)
	if sCode != http.StatusOK || mCode != http.StatusOK {
		t.Fatalf("status=%d metrics=%d", sCode, mCode)
	}
	var status, metrics map[string]any
	if err := json.Unmarshal(sRaw, &status); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(mRaw, &metrics); err != nil {
		t.Fatal(err)
	}
	sCap := status["capacity"].(map[string]any)
	sCPU := sCap["cpu"].(map[string]any)
	sMem := sCap["mem"].(map[string]any)
	sGPU := sCap["gpu"].(map[string]any)
	if sCPU["charged_tokens"] != float64(4) || sMem["charged_mib"] != float64(1024) || sGPU["holder_lease_id"] != lid {
		t.Fatalf("/status lost charge for cancelled prep: cpu=%v mem=%v gpu=%v", sCPU, sMem, sGPU)
	}
	mCap := metrics["capacity"].(map[string]any)
	if mCap["cpu_charged_tokens"] != float64(4) || mCap["mem_charged_mib"] != float64(1024) || mCap["gpu_held"] != true {
		t.Fatalf("/metrics lost charge for cancelled prep: %v", mCap)
	}

	close(startResume)
	<-subDone
}
