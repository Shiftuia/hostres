//go:build linux

package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

func (d *Daemon) runMeasuredDueWork(ctx context.Context) error {
	start := d.opts.Clock.Boot()
	err := d.runDueWorkIfNeeded(ctx)
	return errors.Join(err, d.recordWriterStall(start))
}

// End each timed operation before reading the clock for the next due-work or
// command decision. This keeps idle advances and subsequent TTL checks separate.
func (d *Daemon) recordWriterStall(start time.Duration) error {
	end := d.opts.Clock.Boot()
	stall := end - start
	if stall <= time.Second || d.isStopping() {
		return nil
	}
	if err := d.extendSessionDeadlines(end.Milliseconds(), stall.Milliseconds()); err != nil {
		d.triggerFatal(fmt.Errorf("daemon: record writer stall: %w", err))
		return err
	}
	return nil
}

func (d *Daemon) extendSessionDeadlines(nowBootMs, stallMs int64) error {
	idSrc, err := d.newEventIDSource()
	if err != nil {
		return err
	}
	ctx := d.lifeCtx
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	next := d.ws.clone()
	var committedSnap *readSnapshot
	err = d.storeWrite(ctx, func(tx store.Tx) error {
		for sid, expiry := range next.sessionDeadlines {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET expires_at_ms = expires_at_ms + ?
				WHERE id = ? AND state = 'active' AND pending_end_reason IS NULL`, stallMs, sid); err != nil {
				return err
			}
			next.sessionDeadlines[sid] = expiry + stallMs
		}
		if err := insertEventTx(ctx, tx, idSrc, &next, nowWallMs, contractv1.KindWriterStall, nil, nil, contractv1.StallPayload{
			StallMs:          int(stallMs),
			SessionsExtended: len(next.sessionDeadlines),
		}); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		return err
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.broadcast()
	return nil
}
