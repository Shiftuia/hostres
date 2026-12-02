//go:build linux

package daemon

import (
	"context"
	"net/http"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

// strayProcess is one process the cgroup worker found in a draining lease's slice, gathered outside the
// writer (ProcFS reads are forbidden inside store.Write).
type strayProcess struct {
	pid  int
	comm string
}

// strayCommitReq carries what the cgroup worker gathered outside the writer: the slice's unit names and
// (at most 16, by ascending pid) their processes, plus the total process count.
type strayCommitReq struct {
	leaseID      string
	sliceName    string
	units        []string
	processes    []strayProcess
	processCount int
}

// strayCommitReply tells the worker whether to proceed stopping units: the writer's own recheck of the
// lease and its slice population is authoritative, not the worker's earlier read.
type strayCommitReply struct {
	proceed bool
}

type strayFailReq struct {
	leaseID string
	unit    string
	errStr  string
}

// straysAlreadyKilledTx reports whether a strays_killed event already exists for leaseID: the event row
// is the durable record, so a retry after a failed stop never commits a second one.
func straysAlreadyKilledTx(ctx context.Context, tx store.Tx, leaseID string) (bool, error) {
	var exists int64
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM events WHERE lease_id = ? AND kind = 'strays_killed')`, leaseID).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists != 0, nil
}

// handleCommitStrays rechecks that the lease is still draining with its slice populated (a writer cgroupfs
// read), then commits one strays_killed event for it, once, from what the worker gathered. The units to
// stop come back to the worker whether or not this commit was the first: a retry after a failed StopUnit
// still has units to stop even though the event already exists. When writer state already knows the event
// exists (straysKilled), no write transaction or broadcast runs: the fact was already derived, either from
// an earlier commit this start or from the table on a start that survived it.
func (d *Daemon) handleCommitStrays(req writerReq) writerResp {
	sc := req.strayCommit
	l, ok := d.chargedLease(sc.leaseID)
	if !ok || contractv1.LeaseState(l.State) != contractv1.LeaseStateDraining {
		return writerResp{status: http.StatusOK, body: strayCommitReply{}}
	}
	pc := checkSlicePopulationInWriter(d.opts.CgroupFS, sc.sliceName)
	if pc.popErr != nil || pc.pop != popPopulated {
		return writerResp{status: http.StatusOK, body: strayCommitReply{}}
	}
	if d.ws.straysKilled[l.ID] {
		return writerResp{status: http.StatusOK, body: strayCommitReply{proceed: true}}
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	next.straysKilled[l.ID] = true
	var committedSnap *readSnapshot
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		exists, err := straysAlreadyKilledTx(req.ctx, tx, l.ID)
		if err != nil {
			return err
		}
		if !exists {
			var holderLabel any
			if l.HolderLabel.Valid {
				holderLabel = contractv1.Label(l.HolderLabel.String)
			}
			units := make([]contractv1.UnitName, len(sc.units))
			for i, u := range sc.units {
				units[i] = contractv1.UnitName(u)
			}
			procs := make([]contractv1.StraysPayloadProcessesElem, len(sc.processes))
			for i, p := range sc.processes {
				procs[i] = contractv1.StraysPayloadProcessesElem{Pid: p.pid, Comm: p.comm}
			}
			if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindStraysKilled, &l.ID, &l.SessionID, contractv1.StraysPayload{
				HolderLabel:  holderLabel,
				Class:        enum.Class(l.Class),
				Units:        units,
				ProcessCount: sc.processCount,
				Processes:    procs,
			}); err != nil {
				return err
			}
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to commit strays_killed"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return writerResp{status: http.StatusOK, body: strayCommitReply{proceed: true}}
}

// handleStrayStopFailed raises one enforcement_error(stop_unit) naming the lease, the first time a stray
// StopUnit fails for it this start; the lease stays draining and charged, and the periodic pass retries.
func (d *Daemon) handleStrayStopFailed(req writerReq) writerResp {
	sf := req.strayFail
	ok := writerResp{status: http.StatusOK}
	if d.ws.strayStopAlerted[sf.leaseID] {
		return ok
	}
	l, found := d.chargedLease(sf.leaseID)
	if !found {
		return ok
	}

	idSrc, err := d.newEventIDSource()
	if err != nil {
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to generate entropy"}}
	}
	nowWallMs := d.opts.Clock.Wall().UnixMilli()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	next := d.ws.clone()
	next.strayStopAlerted[l.ID] = true
	var committedSnap *readSnapshot
	err = d.storeWrite(req.ctx, func(tx store.Tx) error {
		if err := insertEventTx(req.ctx, tx, idSrc, &next, nowWallMs, contractv1.KindEnforcementError, &l.ID, nil, contractv1.EnforcementPayload{
			Operation: contractv1.EnforcementPayloadOperationStopUnit,
			Unit:      contractv1.UnitName(sf.unit),
			DbusError: truncateDBusErr(sf.errStr),
		}); err != nil {
			return err
		}
		committedSnap, err = d.captureSnapshotTx(req.ctx, tx, &next, nowBootMs)
		return err
	})
	if err != nil {
		d.recordWriteErr(req.ctx, err)
		return writerResp{apiErr: &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to record enforcement_error"}}
	}
	d.ws = next
	d.snap.Store(committedSnap)
	d.setDBWritable(true)
	d.broadcast()
	return ok
}
