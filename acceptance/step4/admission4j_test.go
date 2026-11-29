package acceptance_test

import (
	"testing"
	"time"

	"github.com/Shiftuia/hostres/store"
)

func TestAdmissionReadsMeminfoInWriter(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	h.host.mu.Lock()
	before := h.host.writerMemReads
	h.host.mu.Unlock()
	l := h.submitOK(f, leaseReq("L", "work", 0, 1024, "none"))
	wantState(t, l, "granted", "")
	h.host.mu.Lock()
	reads := h.host.writerMemReads - before
	h.host.mu.Unlock()
	if reads == 0 {
		t.Error("memory grant issued without sampling /proc/meminfo in the writer")
	}
}

func TestSameBootCrashKeepsRecentGrantMemoryCharge(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 600)
	// 8192 MiB available, live floor 2048. The kernel has yet to reflect L.
	h.host.mu.Lock()
	h.host.proc["meminfo"] = []byte("MemTotal: 47185920 kB\nMemAvailable: 8388608 kB\n")
	h.host.mu.Unlock()
	l := h.acquire(f, leaseReq("L", "work", 0, 4096, "none"))
	id := str(t, l, "lease_id")
	h.st.FailNextCommit(errInjected)
	h.releaseExpectCrash(f, id, "success")
	h.awaitFatal()
	h.restartAfterCrash(0) // same boot and same tick, inside any positive lag window
	wantState(t, h.getLease(f, id), "granted", "")

	// 8192 - 4096 - 3072 = 1024, which misses the live floor by 1024.
	large := h.submitOK(f, leaseReq("large", "work", 0, 3072, "none"))
	wantState(t, large, "queued", "")
	r := primary(t, large)
	if r["reason"] != "mem_live_floor" || num(t, r, "short_by") != 1024 {
		t.Fatalf("expected a 1024 MiB live-floor shortfall, got %s", dump(r))
	}
	ok2xx(t, h.release(f, str(t, large, "lease_id"), "abandoned"), "cancel large request")
	small := h.submitOK(f, leaseReq("boundary", "work", 0, 2048, "none"))
	wantState(t, small, "granted", "") // 2048 MiB remains, exactly the floor
}

// Make just the pending expiry's COMMIT fail. A final 410 would promise a
// durable result even though the restart has no pending end to recover.
func TestFailedPendingExpiryCommitCannotReturnGone(t *testing.T) {
	h := newHarness(t)
	f := h.open("client-a", 10)
	l := h.acquire(f, leaseReq("L", "work", 1, 0, "none"))
	h.restartDown(time.Second)
	ctx := ctxT(t)
	if err := h.st.Write(ctx, func(tx store.Tx) error {
		_, err := tx.ExecContext(ctx, `
			CREATE TABLE step4_valid_end (id INTEGER PRIMARY KEY);
			CREATE TABLE step4_failed_end (id INTEGER REFERENCES step4_valid_end(id) DEFERRABLE INITIALLY DEFERRED);
			CREATE TRIGGER step4_pending_end_failure AFTER UPDATE OF pending_end_reason ON sessions
			BEGIN INSERT INTO step4_failed_end VALUES (1); END;`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	h.clk.Advance(11 * time.Second)
	h.doExpectCrash(clientSocket, "POST", "/v1/sessions/"+f.id+"/heartbeat", f.secret, "heartbeat-request.schema.json", map[string]any{})
	h.awaitFatal()
	h.wantLeaseDuringRecovery(str(t, l, "lease_id"), "granted")
}
