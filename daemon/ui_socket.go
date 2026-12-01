//go:build linux

package daemon

import (
	"context"
	"fmt"
	"html"
	"net"
	"net/http"
	"strconv"
)

// newUIHTTPServer builds the ui.sock HTTP server. Unlike newHTTPServer it pins no SO_PEERPIDFD:
// ui.sock never binds a session peer, only the connecting uid (ADR 0021).
func (d *Daemon) newUIHTTPServer() *http.Server {
	return &http.Server{
		Handler: http.HandlerFunc(d.uiServeHTTP),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if cred, ok := extractPeerCred(c, false); ok {
				return context.WithValue(ctx, peerCredKey, cred)
			}
			return ctx
		},
		ReadHeaderTimeout: d.getHTTPReadHeaderTimeout(),
		ReadTimeout:       d.getHTTPReadTimeout(),
		IdleTimeout:       d.getHTTPIdleTimeout(),
		MaxHeaderBytes:    d.getHTTPMaxHeaderBytes(),
	}
}

// uiServeHTTP enforces the same-UID peer rule, the phase-A/stop gates, and the render
// concurrency cap and deadline, then forwards to Options.UIHandler (ADR 0021). Routing,
// method and query validation, and rendering itself all belong to that handler (package ui).
func (d *Daemon) uiServeHTTP(w http.ResponseWriter, r *http.Request) {
	cred, ok := peerCredFromRequest(r)
	wantUID := d.ownUID
	if d.opts.PeerUID != nil {
		wantUID = *d.opts.PeerUID
	}
	if !ok || cred.uid != wantUID {
		writeUISocketError(w, http.StatusForbidden, "peer credentials unavailable or uid mismatch", 0)
		return
	}
	if !d.phaseADone.Load() {
		writeUISocketError(w, http.StatusServiceUnavailable, "daemon reclaim phase A in progress", 1)
		return
	}
	if d.isStopping() {
		writeUISocketError(w, http.StatusServiceUnavailable, "daemon stopping", 1)
		return
	}
	select {
	case <-d.uiSem:
	default:
		writeUISocketError(w, http.StatusServiceUnavailable, "server busy, try again shortly", 1)
		return
	}
	defer func() { d.uiSem <- struct{}{} }()

	ctx, cancel := context.WithTimeout(r.Context(), uiRenderDeadline)
	defer cancel()
	d.opts.UIHandler.ServeHTTP(w, r.WithContext(ctx))
}

// writeUISocketError renders a minimal, CSP-compliant HTML error page for ui.sock-level
// gates (peer uid, phase/stop, concurrency) answered before Options.UIHandler ever runs.
func writeUISocketError(w http.ResponseWriter, status int, message string, retryAfterS int) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'none'; style-src 'self'; frame-ancestors 'self'; form-action 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if retryAfterS > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterS))
	}
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<!doctype html><html><head><title>hostres</title></head><body><p>%s</p></body></html>", html.EscapeString(message))
}
