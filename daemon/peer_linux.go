//go:build linux

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Shiftuia/hostres/contractv1"
)

func peerRunning(exited <-chan struct{}) bool {
	if exited == nil {
		return false
	}
	select {
	case <-exited:
		return false
	default:
		return true
	}
}

func (d *Daemon) openPeer(cred peerCred) (int64, <-chan struct{}, error) {
	if d.opts.PidWatcher == nil || !cred.pin.alive(cred.pid) {
		return 0, nil, errors.New("peer pidfd unavailable")
	}
	ticks, err := readProcStartTicks(d.opts.ProcFS, cred.pid)
	if err != nil {
		return 0, nil, err
	}
	exited, err := d.opts.PidWatcher.Open(cred.pid, ticks)
	if err != nil {
		return 0, nil, err
	}
	// The socket pin must still refer to a live caller after both PID-based reads.
	if !peerRunning(exited) || !cred.pin.alive(cred.pid) {
		return 0, nil, errors.New("session peer exited during verification")
	}
	return ticks, exited, nil
}

func (d *Daemon) watchPeer(sid string, exited <-chan struct{}) {
	ctx, cancel := context.WithCancel(d.lifeCtx)
	d.peerWatches[sid] = cancel
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		select {
		case <-ctx.Done():
		case <-exited:
			resp := d.sendWriter(d.lifeCtx, writerReq{kind: cmdPeerExit, sessionID: sid})
			if resp.apiErr != nil && !d.isStopping() {
				d.triggerFatal(fmt.Errorf("daemon: failed to record peer exit: %w", resp.apiErr))
			}
		}
	}()
}

func (d *Daemon) prunePeerWatches() {
	for sid, cancel := range d.peerWatches {
		if _, active := d.ws.sessionDeadlines[sid]; !active {
			cancel()
			delete(d.peerWatches, sid)
		}
	}
}

func (d *Daemon) handlePeerExit(req writerReq) writerResp {
	deadline, active := d.ws.sessionDeadlines[req.sessionID]
	if !active {
		return writerResp{status: http.StatusOK}
	}
	reason := contractv1.SessionEndReasonPeerExited
	if d.opts.Clock.Boot().Milliseconds() >= deadline {
		reason = contractv1.SessionEndReasonTTLElapsed
	}
	if err := d.persistPendingSessionExpiry(req.ctx, req.sessionID, reason); err != nil {
		return writerResp{apiErr: err}
	}
	return writerResp{status: http.StatusOK}
}
