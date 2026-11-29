package daemon

import (
	"io"
	"log/slog"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

// NewLogger returns the daemon's JSON-lines logger with the keys ts, level and msg (docs/SPEC.md FR-92).
func NewLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				a.Key = "ts"
			}
			return a
		},
	}))
}

// eventLogTx carries the attributes of the events a write transaction inserts, so storeWrite logs them
// only after the commit succeeds (FR-92). It never sees a secret: only ids, seqs and the kind.
type eventLogTx struct {
	store.Tx
	lines *[][]any
}

// collectEventLog records one inserted event when tx is storeWrite's logging wrapper.
func collectEventLog(tx store.Tx, epoch, seq int64, kind contractv1.Kind, leaseID, sessionID *string, payload any) {
	lt, ok := tx.(eventLogTx)
	if !ok || lt.lines == nil {
		return
	}
	attrs := []any{"epoch", epoch, "seq", seq, "kind", string(kind)}
	if leaseID != nil {
		attrs = append(attrs, "lease_id", *leaseID)
	}
	switch p := payload.(type) {
	case contractv1.TransitionPayload:
		attrs = append(attrs, "lease_seq", int64(p.Seq))
	case *contractv1.TransitionPayload:
		if p != nil {
			attrs = append(attrs, "lease_seq", int64(p.Seq))
		}
	}
	if sessionID != nil {
		attrs = append(attrs, "session_id", *sessionID)
	}
	*lt.lines = append(*lt.lines, attrs)
}
