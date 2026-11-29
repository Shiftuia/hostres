//go:build linux

package daemon

import (
	"context"
	"os"
	"sync/atomic"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

// D-105: a client that goes away between a request transaction's last statement and its commit
// does not stop the daemon, and the transaction commits.
func TestD105_ClientDisconnectBeforeCommitKeepsDaemonRunning(t *testing.T) {
	var disconnect atomic.Pointer[context.CancelFunc]
	h := newRegHarness(t, func(h *regHarness) {
		h.mutateD = func(d *Daemon) {
			d.beforeCommit = func() {
				if cancel := disconnect.Swap(nil); cancel != nil {
					(*cancel)()
				}
			}
		}
	})
	h.start()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	disconnect.Store(&cancel)
	h.d.sendWriter(ctx, writerReq{
		kind:        cmdOpenSession,
		sessionOpen: contractv1.SessionOpen{Tenant: contractv1.TenantAdhoc, Holder: "gone", TTLS: 60},
		peerPID:     os.Getpid(),
	})

	// The writer is serial, so this is answered after that commit; a stopping daemon refuses it.
	h.openSession("faro", 60)
	if ctx.Err() == nil {
		t.Fatal("the request never reached its commit")
	}

	var committed int
	if err := h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT count(*) FROM sessions WHERE holder = 'gone'").Scan(&committed)
	}); err != nil {
		t.Fatal(err)
	}
	if committed != 1 {
		t.Fatalf("sessions committed for the disconnected client = %d, want 1", committed)
	}
}
