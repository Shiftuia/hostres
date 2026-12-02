//go:build linux

package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

// sseEventWire preserves stored event payloads as json.RawMessage so exact 64-bit integers are never rounded through float64 (R4-25).
type sseEventWire struct {
	Seq        contractv1.EventSeq  `json:"seq"`
	EventID    contractv1.UUID      `json:"event_id"`
	At         contractv1.Timestamp `json:"at"`
	InstanceID contractv1.UUID      `json:"instance_id"`
	HostID     contractv1.HostID    `json:"host_id"`
	Kind       contractv1.Kind      `json:"kind"`
	Severity   contractv1.Severity  `json:"severity"`
	LeaseID    *contractv1.UUID     `json:"lease_id,omitzero"`
	SessionID  *contractv1.UUID     `json:"session_id,omitzero"`
	Payload    json.RawMessage      `json:"payload"`
}

func (d *Daemon) httpEvents(w http.ResponseWriter, r *http.Request) {
	if apiErr := rejectUnexpectedBody(r); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	q := r.URL.Query()
	var since int64
	if s := q.Get("since"); s != "" {
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil || v < 0 {
			writeAPIError(w, &apiError{
				status:      http.StatusBadRequest,
				code:        contractv1.ErrorCodeInvalidRequest,
				message:     "since must be a non-negative integer",
				fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/since", Keyword: "minimum"}},
			})
			return
		}
		since = v
	}
	instance := strings.TrimSpace(q.Get("instance"))

	if _, apiErr := d.syncDueWorkForRead(r.Context()); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}

	if since > 0 {
		if instance == "" {
			writeAPIError(w, &apiError{
				status:  http.StatusGone,
				code:    contractv1.ErrorCodeCursorUnknown,
				message: "cursor with since > 0 requires instance",
			})
			return
		}
		var foundInst string
		var found bool
		err := d.opts.Store.Read(r.Context(), func(tx store.Tx) error {
			err := tx.QueryRowContext(r.Context(), `
				SELECT d.instance_id
				FROM events e
				JOIN daemon_starts d ON d.epoch = e.epoch
				WHERE e.seq = ?`, since).Scan(&foundInst)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			found = true
			return nil
		})
		if err != nil {
			writeAPIError(w, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to check cursor"})
			return
		}
		if !found || foundInst != instance {
			writeAPIError(w, &apiError{
				status:  http.StatusGone,
				code:    contractv1.ErrorCodeCursorUnknown,
				message: fmt.Sprintf("this database holds no event %d from instance %s; resync from since=0", since, instance),
			})
			return
		}
	}

	if _, ok := w.(http.Flusher); !ok {
		writeAPIError(w, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "streaming unsupported"})
		return
	}

	rc := http.NewResponseController(w)
	// R4-19: SSE uses per-write deadlines; clear request-body ReadTimeout.
	_ = rc.SetReadDeadline(time.Time{})

	writeTimeout := d.getSSEWriteTimeout()
	pageSize := d.getSSEPageSize()

	_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
	w.Header().Set(contractHdr, contractVal)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if err := rc.Flush(); err != nil {
		return
	}

	// R4-13: subscribe before reading, page by seq with fixed pageSize, drain full pages immediately,
	// apply per-write deadlines, and drop slow subscribers by closing the stream.
	cursor := since
	for {
		select {
		case <-r.Context().Done():
			return
		case <-d.stopCh:
			return
		default:
		}

		ch := d.subscribe()
		for {
			evs, err := d.readEventsPage(r.Context(), cursor, pageSize)
			if err != nil {
				return
			}
			if len(evs) == 0 {
				break
			}
			for _, ev := range evs {
				if r.Context().Err() != nil {
					return
				}
				select {
				case <-d.stopCh:
					return
				default:
				}
				raw, err := json.Marshal(ev)
				if err != nil {
					return
				}
				_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
				if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", ev.Seq, raw); err != nil {
					if d.onSSEWriteErr != nil {
						d.onSSEWriteErr(err)
					}
					return
				}
				if err := rc.Flush(); err != nil {
					if d.onSSEWriteErr != nil {
						d.onSSEWriteErr(err)
					}
					return
				}
				cursor = int64(ev.Seq)
			}
			if len(evs) < pageSize {
				break
			}
		}

		select {
		case <-ch:
		case <-r.Context().Done():
			return
		case <-d.stopCh:
			return
		}
	}
}

func (d *Daemon) readEventsPage(ctx context.Context, since int64, limit int) ([]sseEventWire, error) {
	var out []sseEventWire
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT e.seq, e.id, e.at_ms, d.instance_id, d.host_id, e.kind, e.severity,
			       e.lease_id, e.session_id, e.payload_json
			FROM events e
			JOIN daemon_starts d ON d.epoch = e.epoch
			WHERE e.seq > ?
			ORDER BY e.seq ASC
			LIMIT ?`, since, limit)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var seq, atMs int64
			var id, instID, hostID, kind, sev, payloadJSON string
			var leaseID, sessionID sql.NullString
			if err := rows.Scan(&seq, &id, &atMs, &instID, &hostID, &kind, &sev, &leaseID, &sessionID, &payloadJSON); err != nil {
				return err
			}
			rec := sseEventWire{
				Seq:        contractv1.EventSeq(seq),
				EventID:    contractv1.UUID(id),
				At:         tsFromMs(atMs),
				InstanceID: contractv1.UUID(instID),
				HostID:     contractv1.HostID(hostID),
				Kind:       contractv1.Kind(kind),
				Severity:   contractv1.Severity(sev),
				Payload:    json.RawMessage(payloadJSON),
			}
			if leaseID.Valid {
				u := contractv1.UUID(leaseID.String)
				rec.LeaseID = &u
			}
			if sessionID.Valid {
				u := contractv1.UUID(sessionID.String)
				rec.SessionID = &u
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	return out, err
}
