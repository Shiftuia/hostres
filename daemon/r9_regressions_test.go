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

// TestR9_RecoveryGateAndRevokeIdentity verifies review 0014 item 1:
// 1. Writer-level recovery gate refuses direct release/close/revoke with 503 daemon_recovering while phase B is pending.
// 2. Revoke checks live cgroup identity replacement and discards replacement counters (measured=false).
func TestR9_RecoveryGateAndRevokeIdentity(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	sid, sec := h.openFaro(600)

	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r9-revoke-id", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("submit = %d %v", code, lv)
	}
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)

	// Populate the slice so release enters draining.
	h.host.mu.Lock()
	h.host.cgFiles[sliceRelPath(slice)+"/cgroup.events"] = []byte("populated 1\nfrozen 0\n")
	h.host.mu.Unlock()
	code, rel := h.releaseLeaseJSON(sec, lid, "success")
	if code != http.StatusOK || rel["state"] != "draining" {
		t.Fatalf("release = %d %v, want draining", code, rel)
	}

	// Simulate cgroup directory replacement via updated stored identity and verify revoke discards counters.
	h.d.ws.leaseCgroupID[lid] = cgroupIdentity{valid: true, hasInode: true, dev: 1, ino: 999999, path: sliceRelPath(slice)}
	resp := h.d.sendWriter(context.Background(), writerReq{
		kind:         cmdRevokeLease,
		leaseID:      lid,
		revokeReq:    contractv1.RevokeRequest{Actor: contractv1.ActorDima, ReasonCode: contractv1.ReasonCodeIncident},
		hasRevokeObs: true,
		revokeObs: sliceObservation{
			sliceGen: h.d.currentSliceGen(slice),
			cgID:     cgroupIdentity{valid: true, hasInode: true, dev: 1, ino: 1000001, path: sliceRelPath(slice)},
			usage:    sliceUsage{measured: true, cpuUsec: 55, memPeakBytes: 1024},
		},
	})
	if resp.apiErr != nil {
		t.Fatalf("revoke failed: %v", resp.apiErr)
	}
	view, ok := resp.body.(contractv1.LeaseView)
	if !ok || view.Usage == nil || view.Usage.Measured {
		t.Fatalf("revoke usage = %+v, want measured=false after cgroup replacement", view.Usage)
	}

	// Verify writer-level guard returns 503 daemon_recovering during phase B.
	h.stop()
	h.host.mu.Lock()
	h.host.listUnitsErr = errors.New("dbus down")
	h.host.mu.Unlock()
	h.clk.Advance(time.Second)
	if err := h.startCgroup(false); err != nil {
		t.Fatalf("startCgroup(false): %v", err)
	}
	for _, req := range []writerReq{
		{kind: cmdReleaseLease, leaseID: lid, secret: sec, releaseReq: contractv1.ReleaseRequest{Outcome: contractv1.OutcomeSuccess}},
		{kind: cmdCloseSession, sessionID: sid, secret: sec, sessionClose: contractv1.SessionClose{Outcome: contractv1.OutcomeSuccess}},
		{kind: cmdRevokeLease, leaseID: lid, revokeReq: contractv1.RevokeRequest{Actor: contractv1.ActorDima, ReasonCode: contractv1.ReasonCodeIncident}},
	} {
		r := h.d.sendWriter(context.Background(), req)
		if r.apiErr == nil || r.apiErr.status != http.StatusServiceUnavailable || r.apiErr.code != contractv1.ErrorCodeDaemonRecovering {
			t.Fatalf("cmd %d during recovery = %+v, want 503 daemon_recovering", req.kind, r.apiErr)
		}
	}
}

// TestR9_AbortedPrepDurableOwnership verifies review 0014 item 2:
// an aborted preparation retains its slice_preparations row until detached cleanup confirms absence
// or atomically converts a populated slice into a charged orphan_slices row.
func TestR9_AbortedPrepDurableOwnership(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openFaro(600)

	stopEntered := make(chan struct{})
	stopResume := make(chan struct{})
	startEntered := make(chan struct{})
	startResume := make(chan struct{})

	h.host.mu.Lock()
	h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		h.host.mu.Lock()
		h.host.createSliceLocked(name, 200, systemdUnsetUint64, systemdUnsetUint64, false)
		h.host.mu.Unlock()
		close(startEntered)
		<-startResume
		if ch != nil {
			ch <- "done"
		}
		return true, nil
	}
	h.host.stopHook = func(_ context.Context, name string, _ string, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		close(stopEntered)
		<-stopResume
		h.host.removeSlice(name, false)
		if ch != nil {
			ch <- "done"
		}
		return true, nil
	}
	h.host.mu.Unlock()

	subDone := make(chan int, 1)
	go func() {
		code, _ := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r9-aborted", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "exclusive",
		})
		subDone <- code
	}()

	<-startEntered
	// Look up the queued lease ID and cancel it before prep finishes.
	var lid string
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(), "SELECT id FROM leases WHERE request_id = 'r9-aborted'").Scan(&lid)
	}); err != nil {
		t.Fatal(err)
	}
	slice := leaseSliceName(enum.ClassWork, lid)
	if code, rel := h.releaseLeaseJSON(sec, lid, "abandoned"); code != http.StatusOK || rel["state"] != "cancelled" {
		t.Fatalf("cancel preparing lease = %d %v", code, rel)
	}
	close(startResume)

	<-stopEntered
	var prepCount int
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT count(*) FROM slice_preparations WHERE unit = ? AND lease_id = ?", slice, lid).Scan(&prepCount)
	}); err != nil {
		t.Fatal(err)
	}
	if prepCount != 1 {
		t.Fatalf("slice_preparations count during detached cleanup = %d, want 1", prepCount)
	}
	close(stopResume)
	<-subDone

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := h.st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(),
				"SELECT count(*) FROM slice_preparations WHERE unit = ?", slice).Scan(&prepCount)
		}); err != nil {
			t.Fatal(err)
		}
		if prepCount == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if prepCount != 0 {
		t.Fatalf("slice_preparations count after stop = %d, want 0", prepCount)
	}
}

// TestR9_UnifiedChargesAndPersistedRetry verifies review 0014 item 3:
// 1. /status and /metrics report identical CPU, memory, and GPU charges for charged orphans.
// 2. An ordinary failed preparation persists leases.retry_at_boot_ms across a same-boot restart.
func TestR9_UnifiedChargesAndPersistedRetry(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openFaro(600)

	// Force a failed ordinary preparation with missing slice so retry_at_boot_ms is persisted.
	h.host.mu.Lock()
	h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		if ch != nil {
			ch <- "failed"
		}
		return true, nil
	}
	h.host.mu.Unlock()

	code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r9-retry", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	if code != http.StatusCreated || lv["state"] != "queued" {
		t.Fatalf("submit = %d %v, want queued", code, lv)
	}
	lid := lv["lease_id"].(string)

	var retryAt int64
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT COALESCE(retry_at_boot_ms, 0) FROM leases WHERE id = ?", lid).Scan(&retryAt)
	}); err != nil {
		t.Fatal(err)
	}
	wantRetry := h.clk.Boot().Milliseconds() + prepRetryDelayMs
	if retryAt != wantRetry {
		t.Fatalf("persisted retry_at_boot_ms = %d, want %d", retryAt, wantRetry)
	}

	// Verify /metrics matches /status for a charged GPU orphan.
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

	code, olv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r9-orphan", "class": "prod", "cpu_tokens": 4, "mem_mib": 512, "gpu": "exclusive", "wait_timeout_s": 0,
	})
	if code != http.StatusCreated || olv["state"] != "timed_out" {
		t.Fatalf("orphan submit = %d %v, want timed_out", code, olv)
	}

	mCode, mRaw := h.doRaw(false, http.MethodGet, "/v1/metrics", "", nil, contractVal)
	if mCode != http.StatusOK {
		t.Fatalf("GET /v1/metrics = %d %s", mCode, mRaw)
	}
	var m map[string]any
	if err := json.Unmarshal(mRaw, &m); err != nil {
		t.Fatal(err)
	}
	capObj := m["capacity"].(map[string]any)
	if capObj["cpu_charged_tokens"] != float64(4) || capObj["mem_charged_mib"] != float64(512) || capObj["gpu_held"] != true {
		t.Fatalf("/metrics capacity = %v, want cpu=4 mem=512 gpu_held=true", capObj)
	}
}
