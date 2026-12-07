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

// peerWatch is one session's open pidfd: the channel closes when the peer exits, release frees the descriptor.
type peerWatchHandle struct {
	cancel  context.CancelFunc
	release func()
}

type peerWatch struct {
	exited  <-chan struct{}
	release func()
}

func (p peerProbeResult) releaseAll() {
	for _, w := range p.liveSessions {
		w.release()
	}
}

func (d *Daemon) openPeer(cred peerCred) (int64, peerWatch, error) {
	if d.opts.PidWatcher == nil || !cred.pin.alive(cred.pid) {
		return 0, peerWatch{}, errors.New("peer pidfd unavailable")
	}
	ticks, err := readProcStartTicks(d.opts.ProcFS, cred.pid)
	if err != nil {
		return 0, peerWatch{}, err
	}
	exited, release, err := d.opts.PidWatcher.Open(cred.pid, ticks)
	if err != nil {
		return 0, peerWatch{}, err
	}
	// The socket pin must still refer to a live caller after both PID-based reads.
	if !peerRunning(exited) || !cred.pin.alive(cred.pid) {
		release()
		return 0, peerWatch{}, errors.New("session peer exited during verification")
	}
	return ticks, peerWatch{exited: exited, release: release}, nil
}

// watchPidWatcherFailure turns the watcher's own failure into a daemon exit: without its poller no peer exit is seen
// (INV-2); sessions stay as they are and startup reconciles them.
func (d *Daemon) watchPidWatcherFailure() {
	if d.opts.PidWatcher == nil {
		return
	}
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		select {
		case <-d.lifeCtx.Done():
		case err := <-d.opts.PidWatcher.Failed():
			if err != nil && !d.isStopping() {
				d.triggerFatal(fmt.Errorf("daemon: pidfd watcher stopped: %w", err))
			}
		}
	}()
}

func (d *Daemon) watchPeer(sid string, w peerWatch) {
	exited := w.exited
	ctx, cancel := context.WithCancel(d.lifeCtx)
	d.peerWatches[sid] = peerWatchHandle{cancel: cancel, release: w.release}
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
	for sid, h := range d.peerWatches {
		if _, active := d.ws.sessionDeadlines[sid]; !active {
			h.cancel()
			h.release()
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
