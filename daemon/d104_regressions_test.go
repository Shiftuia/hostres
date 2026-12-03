//go:build linux

package daemon

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/internal/livewait"
	"github.com/Shiftuia/hostres/store"
)

type execHookTx struct {
	store.Tx
	onExec func(query string)
}

func (t execHookTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	t.onExec(query)
	return t.Tx.ExecContext(ctx, query, args...)
}

// Review 0022 #2: a client that goes away after session_closed commits does not stop the
// remaining lease ends, and they carry the outcome it asked for.
func TestD104_CloseFinishesAfterClientDisconnects(t *testing.T) {
	ctx, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	var closing atomic.Bool
	h := newR6CgroupHarness(t, func(h *r6Harness) {
		h.mutateD = func(d *Daemon) {
			d.txWrap = func(tx store.Tx) store.Tx {
				if closing.Load() {
					disconnect() // the first transaction after the one that closed the session
				}
				return execHookTx{Tx: tx, onExec: func(query string) {
					if strings.Contains(query, "UPDATE sessions SET state = 'closed'") {
						closing.Store(true)
					}
				}}
			}
		}
	})
	h.mustStartCgroup()
	sid, sec := h.openClient(600)
	for _, requestID := range []string{"a", "b", "c"} {
		code, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": requestID, "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
		})
		if lv["state"] != "granted" {
			t.Fatalf("grant %s: %d %v", requestID, code, lv)
		}
	}

	h.d.sendWriter(ctx, writerReq{
		kind:         cmdCloseSession,
		sessionID:    sid,
		secret:       sec,
		sessionClose: contractv1.SessionClose{Outcome: contractv1.OutcomeAbandoned},
	})
	if ctx.Err() == nil {
		t.Fatal("the close never reached a second transaction")
	}

	// No clock moves, so no steady-state tick can finish the leases: only the close itself can.
	deadline := time.Now().Add(livewait.Limit())
	for {
		var ended int
		if err := h.st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(), `
				SELECT count(*) FROM leases WHERE session_id = ?
				AND state = 'released' AND end_reason = 'session_closed' AND outcome = 'abandoned'`, sid).Scan(&ended)
		}); err != nil {
			t.Fatal(err)
		}
		if ended == 3 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of 3 leases ended session_closed with outcome abandoned", ended)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
