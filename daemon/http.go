//go:build linux

package daemon

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

type ctxKey int

const peerCredKey ctxKey = 1

func (d *Daemon) newHTTPServer(isAdmin bool) *http.Server {
	var pinMu sync.Mutex
	connPins := make(map[net.Conn]*peerPin)
	return &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			d.serveHTTP(w, r, isAdmin)
		}),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if cred, ok := extractPeerCred(c, !d.disablePeerPidfd); ok {
				if cred.pin != nil {
					pinMu.Lock()
					connPins[c] = cred.pin
					pinMu.Unlock()
				}
				return context.WithValue(ctx, peerCredKey, cred)
			}
			return ctx
		},
		ConnState: func(c net.Conn, st http.ConnState) {
			if st == http.StateClosed || st == http.StateHijacked {
				pinMu.Lock()
				pin := connPins[c]
				delete(connPins, c)
				pinMu.Unlock()
				if pin != nil {
					pin.Close()
				}
			}
		},
		ReadHeaderTimeout: d.getHTTPReadHeaderTimeout(),
		ReadTimeout:       d.getHTTPReadTimeout(),
		IdleTimeout:       d.getHTTPIdleTimeout(),
		MaxHeaderBytes:    d.getHTTPMaxHeaderBytes(),
	}
}

func peerCredFromRequest(r *http.Request) (peerCred, bool) {
	v, ok := r.Context().Value(peerCredKey).(peerCred)
	return v, ok
}

func bearerSecret(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if tok, ok := strings.CutPrefix(auth, "Bearer "); ok {
		return strings.TrimSpace(tok)
	}
	return ""
}

func checkContractVersion(r *http.Request) *apiError {
	hdr := strings.TrimSpace(r.Header.Get(contractHdr))
	if hdr == "" {
		return nil
	}
	majStr, minStr, ok := strings.Cut(hdr, ".")
	if !ok {
		return &apiError{
			status:  http.StatusUpgradeRequired,
			code:    contractv1.ErrorCodeUnsupportedVersion,
			message: "malformed Hostres-Contract header",
		}
	}
	maj, err1 := strconv.Atoi(majStr)
	minV, err2 := strconv.Atoi(minStr)
	if err1 != nil || err2 != nil || maj != wireMajor || minV < 0 {
		return &apiError{
			status:  http.StatusUpgradeRequired,
			code:    contractv1.ErrorCodeUnsupportedVersion,
			message: fmt.Sprintf("unsupported contract version %q (server supports major %d)", hdr, wireMajor),
		}
	}
	return nil
}

// rejectUnexpectedBody rejects non-empty bodies on bodyless routes before dispatch, including chunked bodies (R4-19).
func rejectUnexpectedBody(r *http.Request) *apiError {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	if r.ContentLength > 0 {
		return &apiError{
			status:      http.StatusBadRequest,
			code:        contractv1.ErrorCodeInvalidRequest,
			message:     "unexpected request body",
			fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/", Keyword: "empty_body"}},
		}
	}
	var buf [1]byte
	n, err := r.Body.Read(buf[:])
	if n > 0 {
		return &apiError{
			status:      http.StatusBadRequest,
			code:        contractv1.ErrorCodeInvalidRequest,
			message:     "unexpected request body",
			fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/", Keyword: "empty_body"}},
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return &apiError{
			status:      http.StatusBadRequest,
			code:        contractv1.ErrorCodeInvalidRequest,
			message:     "failed to read request body",
			fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/", Keyword: "empty_body"}},
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(defaultHTTPWriteTimeout))
	w.Header().Set(contractHdr, contractVal)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, e *apiError) {
	reply := contractv1.ErrorReply{
		Code:        e.code,
		Message:     e.message,
		FieldErrors: e.fieldErrors,
	}
	if e.leaseID != "" {
		id := contractv1.UUID(e.leaseID)
		reply.LeaseID = &id
	}
	if e.leaseState != "" {
		st := e.leaseState
		reply.LeaseState = &st
	}
	if e.endReason != "" {
		er := e.endReason
		reply.EndReason = &er
	}
	if e.sessionEndReason != "" {
		ser := e.sessionEndReason
		reply.SessionEndReason = &ser
	}
	if e.retryAfterS > 0 {
		ra := e.retryAfterS
		reply.RetryAfterS = &ra
	}
	writeJSON(w, e.status, reply)
}

func invalidRequestFromDecode(err error) *apiError {
	var fieldErrs []contractv1.ErrorReplyFieldErrorsElem
	var ve *jsonschema.ValidationError
	if errors.As(err, &ve) {
		collectLeafErrors(ve, &fieldErrs)
	}
	if len(fieldErrs) == 0 {
		fieldErrs = []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/", Keyword: "json"}}
	}
	return &apiError{
		status:      http.StatusBadRequest,
		code:        contractv1.ErrorCodeInvalidRequest,
		message:     err.Error(),
		fieldErrors: fieldErrs,
	}
}

func collectLeafErrors(ve *jsonschema.ValidationError, out *[]contractv1.ErrorReplyFieldErrorsElem) {
	if len(ve.Causes) == 0 {
		ptr := "/"
		if len(ve.InstanceLocation) > 0 {
			var b strings.Builder
			for _, seg := range ve.InstanceLocation {
				b.WriteByte('/')
				seg = strings.ReplaceAll(seg, "~", "~0")
				seg = strings.ReplaceAll(seg, "/", "~1")
				b.WriteString(seg)
			}
			ptr = b.String()
		}
		kw := "schema"
		if ve.ErrorKind != nil {
			if kp := ve.ErrorKind.KeywordPath(); len(kp) > 0 {
				kw = strings.Join(kp, "/")
			}
		}
		if len(ptr) > 512 {
			ptr = ptr[:512]
		}
		if len(kw) > 64 {
			kw = kw[:64]
		}
		*out = append(*out, contractv1.ErrorReplyFieldErrorsElem{Pointer: ptr, Keyword: kw})
		return
	}
	for _, c := range ve.Causes {
		collectLeafErrors(c, out)
	}
}

func (d *Daemon) readMemForCmd() (memSnapshot, *apiError) {
	mem, err := readMemInfo(d.opts.ProcFS)
	if err != nil {
		return memSnapshot{}, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to read meminfo"}
	}
	return mem, nil
}

// syncDueWorkForRead avoids touching the writer on normal reads when nothing is due on the immutable snapshot,
// while honoring pinned acceptance rule 1 (deaf-clock deadlines / backward wall steps) and step-4 pinned rule 4
// (cgroup watcher events delivered before a call are handled before that call is answered).
func (d *Daemon) syncDueWorkForRead(ctx context.Context) (memSnapshot, *apiError) {
	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		return memSnapshot{}, apiErr
	}
	if d.hasPanicFailure() {
		return mem, nil
	}
	// Step-4 pinned rule 4: drain any watcher events through the host-event worker first (outside writer, R6-14).
	if d.cfg.Mode == contractv1.ModeCgroup && d.opts.Watcher != nil {
		if err := d.syncHostEvents(ctx); err != nil {
			return memSnapshot{}, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "request canceled"}
		}
	}
	snap := d.snap.Load()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	// Step-4 pinned rule 12: run a due GPU scan outside the writer before answering read views on a deaf clock.
	if d.cfg.Mode == contractv1.ModeCgroup && snap != nil && snap.hasDueGPUScan(nowBootMs) {
		gen := d.gpuScanGenSeq.Add(1)
		samples, gerr := scanGPUHolders(d.opts.ProcFS)
		res := d.sendWriter(ctx, writerReq{
			kind: cmdGPUScanResult,
			gpuScanRes: gpuScanResultPayload{
				gen:     gen,
				samples: samples,
				err:     gerr,
			},
		})
		if res.apiErr != nil {
			return memSnapshot{}, res.apiErr
		}
		snap = d.snap.Load()
	}
	if snap == nil || !snap.hasDueWork(nowBootMs) {
		return mem, nil
	}
	// Respect the writer's due-work retry backoff.
	if retryAt := d.retryAtBootMs.Load(); retryAt > 0 && nowBootMs < retryAt {
		return mem, nil
	}
	res := d.sendWriter(ctx, writerReq{kind: cmdSyncDueWork})
	if res.apiErr != nil {
		return memSnapshot{}, res.apiErr
	}
	return mem, nil
}

func isClientRoutePath(path string) bool {
	return path == "/v1/sessions" ||
		strings.HasPrefix(path, "/v1/sessions/") ||
		path == "/v1/leases" ||
		strings.HasPrefix(path, "/v1/leases/")
}

func (d *Daemon) serveHTTP(w http.ResponseWriter, r *http.Request, isAdmin bool) {
	w.Header().Set(contractHdr, contractVal)

	// R4-11: fail closed on missing peer credentials or uid mismatch.
	cred, ok := peerCredFromRequest(r)
	if !ok || cred.uid != d.ownUID {
		writeAPIError(w, &apiError{status: http.StatusForbidden, code: contractv1.ErrorCodeForbidden, message: "peer credentials unavailable or uid mismatch"})
		return
	}

	// R4-21: startup gate runs BEFORE version negotiation; everything answers 503 before phase A commits.
	if !d.phaseADone.Load() {
		writeAPIError(w, &apiError{
			status:      http.StatusServiceUnavailable,
			code:        contractv1.ErrorCodeDaemonRecovering,
			message:     "daemon reclaim phase A in progress",
			retryAfterS: 1,
		})
		return
	}
	if d.isStopping() {
		writeAPIError(w, &apiError{
			status:      http.StatusServiceUnavailable,
			code:        contractv1.ErrorCodeDaemonRecovering,
			message:     "daemon stopping",
			retryAfterS: 1,
		})
		return
	}

	if err := checkContractVersion(r); err != nil {
		writeAPIError(w, err)
		return
	}

	path := r.URL.Path

	// Shared observability endpoints (both sockets).
	switch {
	case r.Method == http.MethodGet && path == "/v1/status":
		d.httpStatus(w, r)
		return
	case r.Method == http.MethodGet && path == "/v1/metrics":
		d.httpMetrics(w, r)
		return
	case r.Method == http.MethodGet && path == "/v1/health":
		d.httpHealth(w, r)
		return
	case r.Method == http.MethodGet && path == "/v1/summary":
		d.httpSummary(w, r)
		return
	case r.Method == http.MethodGet && path == "/v1/events":
		d.httpEvents(w, r)
		return
	}

	// R4-21: admin.sock serves only admin (+ observability) routes; client socket serves only client (+ observability) routes.
	if isAdmin {
		if strings.HasPrefix(path, "/v1/admin/") {
			d.routeAdmin(w, r, path)
			return
		}
		if isClientRoutePath(path) {
			writeAPIError(w, &apiError{status: http.StatusForbidden, code: contractv1.ErrorCodeForbidden, message: "client endpoint requires client socket"})
			return
		}
		writeAPIError(w, &apiError{status: contractv1.StatusUnknownRoute, code: contractv1.ErrorCodeInvalidRequest, message: "unknown route"})
		return
	}

	if strings.HasPrefix(path, "/v1/admin/") {
		writeAPIError(w, &apiError{status: http.StatusForbidden, code: contractv1.ErrorCodeForbidden, message: "admin endpoint requires admin socket"})
		return
	}

	// Client endpoints.
	if path == "/v1/sessions" && r.Method == http.MethodPost {
		d.httpOpenSession(w, r)
		return
	}
	if rest, ok := strings.CutPrefix(path, "/v1/sessions/"); ok {
		d.routeSession(w, r, rest)
		return
	}
	if path == "/v1/leases" && r.Method == http.MethodPost {
		d.httpSubmitLease(w, r)
		return
	}
	if rest, ok := strings.CutPrefix(path, "/v1/leases/"); ok {
		d.routeLease(w, r, rest)
		return
	}

	writeAPIError(w, &apiError{status: contractv1.StatusUnknownRoute, code: contractv1.ErrorCodeInvalidRequest, message: "unknown route"})
}

func (d *Daemon) routeAdmin(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method == http.MethodPost && path == "/v1/admin/switches" {
		d.httpSetSwitch(w, r)
		return
	}
	if rest, ok := strings.CutPrefix(path, "/v1/admin/leases/"); ok {
		if id, ok2 := strings.CutSuffix(rest, "/revoke"); ok2 && r.Method == http.MethodPost && !strings.Contains(id, "/") {
			d.httpRevokeLease(w, r, id)
			return
		}
	}
	writeAPIError(w, &apiError{status: contractv1.StatusUnknownRoute, code: contractv1.ErrorCodeInvalidRequest, message: "unknown admin route"})
}

func (d *Daemon) routeSession(w http.ResponseWriter, r *http.Request, rest string) {
	sid, sub, hasSlash := strings.Cut(rest, "/")
	if !hasSlash || sid == "" {
		writeAPIError(w, &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeUnknownSession, message: "unknown session"})
		return
	}
	switch {
	case r.Method == http.MethodPost && sub == "heartbeat":
		d.httpHeartbeat(w, r, sid)
	case r.Method == http.MethodPost && sub == "close":
		d.httpCloseSession(w, r, sid)
	case r.Method == http.MethodGet && sub == "lease":
		d.httpLookupByRequest(w, r, sid)
	default:
		writeAPIError(w, &apiError{status: contractv1.StatusUnknownRoute, code: contractv1.ErrorCodeInvalidRequest, message: "unknown session route"})
	}
}

func (d *Daemon) routeLease(w http.ResponseWriter, r *http.Request, rest string) {
	id, sub, hasSlash := strings.Cut(rest, "/")
	if id == "" {
		writeAPIError(w, &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeUnknownLease, message: "unknown lease"})
		return
	}
	if !hasSlash {
		if r.Method == http.MethodGet {
			d.httpGetLease(w, r, id)
			return
		}
		writeAPIError(w, &apiError{status: contractv1.StatusMethodNotAllowed, code: contractv1.ErrorCodeInvalidRequest, message: "method not allowed"})
		return
	}
	switch {
	case r.Method == http.MethodPost && sub == "release":
		d.httpReleaseLease(w, r, id)
	case r.Method == http.MethodPost && sub == "confirm":
		d.httpConfirmLease(w, r, id)
	default:
		writeAPIError(w, &apiError{status: contractv1.StatusUnknownRoute, code: contractv1.ErrorCodeInvalidRequest, message: "unknown lease route"})
	}
}

func (d *Daemon) httpOpenSession(w http.ResponseWriter, r *http.Request) {
	val, err := contractv1.DecodeReader("session-open.schema.json", r.Body)
	if err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	req := *val.(*contractv1.SessionOpen)

	if req.Tenant != "adhoc" {
		tokHash, err := readTenantTokenHash(d.cfg.StateDir, string(req.Tenant), d.ownUID)
		if err != nil || req.TenantToken == nil ||
			subtle.ConstantTimeCompare(hashSecret(string(*req.TenantToken)), tokHash) != 1 {
			writeAPIError(w, &apiError{status: http.StatusUnauthorized, code: contractv1.ErrorCodeUnauthorized, message: "invalid tenant token"})
			return
		}
	}

	wreq := writerReq{kind: cmdOpenSession, sessionOpen: req}
	if req.BindPeer {
		cred, _ := peerCredFromRequest(r)
		ticks, exited, err := d.openPeer(cred)
		if err != nil {
			writeAPIError(w, &apiError{status: http.StatusBadRequest, code: contractv1.ErrorCodeInvalidRequest, message: "cannot verify session peer"})
			return
		}
		wreq.peerPID, wreq.peerStartTicks, wreq.peerExit = cred.pid, ticks, exited
	}
	res := d.sendWriter(r.Context(), wreq)
	if res.apiErr != nil {
		writeAPIError(w, res.apiErr)
		return
	}
	writeJSON(w, res.status, res.body)
}

func (d *Daemon) httpHeartbeat(w http.ResponseWriter, r *http.Request, sid string) {
	if _, err := contractv1.DecodeReader("heartbeat-request.schema.json", r.Body); err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:      cmdHeartbeat,
		sessionID: sid,
		secret:    bearerSecret(r),
	})
	if res.apiErr != nil {
		writeAPIError(w, res.apiErr)
		return
	}
	writeJSON(w, res.status, res.body)
}

// waitForPhaseB defers terminal-transition HTTP requests (release, session close, revoke)
// outside the writer until cgroup phase B has committed, so every terminal transition acts on
// reconciled slice identity, counter continuity, and throttle state (review 0014).
func (d *Daemon) waitForPhaseB(w http.ResponseWriter, ctx context.Context) *apiError {
	if d.cfg.Mode != contractv1.ModeCgroup {
		return nil
	}
	if snap := d.snap.Load(); snap != nil && !snap.recovering {
		return nil
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	for {
		ch := d.subscribe()
		snap := d.snap.Load()
		if snap != nil && !snap.recovering {
			return nil
		}
		select {
		case <-ch:
		case <-d.stopCh:
			return &apiError{
				status:      http.StatusServiceUnavailable,
				code:        contractv1.ErrorCodeDaemonRecovering,
				message:     "daemon stopping",
				retryAfterS: 1,
			}
		case <-ctx.Done():
			if d.isStopping() {
				return &apiError{
					status:      http.StatusServiceUnavailable,
					code:        contractv1.ErrorCodeDaemonRecovering,
					message:     "daemon stopping",
					retryAfterS: 1,
				}
			}
			return &apiError{
				status:  http.StatusInternalServerError,
				code:    contractv1.ErrorCodeInternal,
				message: "request canceled",
			}
		}
	}
}

func (d *Daemon) httpCloseSession(w http.ResponseWriter, r *http.Request, sid string) {
	val, err := contractv1.DecodeReader("session-close.schema.json", r.Body)
	if err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	if apiErr := d.waitForPhaseB(w, r.Context()); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:         cmdCloseSession,
		sessionID:    sid,
		secret:       bearerSecret(r),
		sessionClose: *val.(*contractv1.SessionClose),
	})
	if res.apiErr != nil {
		writeAPIError(w, res.apiErr)
		return
	}
	writeJSON(w, res.status, res.body)
}

func (d *Daemon) httpLookupByRequest(w http.ResponseWriter, r *http.Request, sid string) {
	if apiErr := rejectUnexpectedBody(r); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	// R4-18: percent-decode query strictly and enforce schema code-point bounds.
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeAPIError(w, &apiError{
			status:      http.StatusBadRequest,
			code:        contractv1.ErrorCodeInvalidRequest,
			message:     "malformed query string",
			fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/request_id", Keyword: "format"}},
		})
		return
	}
	vals, ok := q["request_id"]
	if !ok || len(vals) != 1 {
		writeAPIError(w, &apiError{
			status:      http.StatusBadRequest,
			code:        contractv1.ErrorCodeInvalidRequest,
			message:     "missing or invalid request_id",
			fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/request_id", Keyword: "required"}},
		})
		return
	}
	requestID := vals[0]
	rc := utf8.RuneCountInString(requestID)
	if !utf8.ValidString(requestID) || rc < enum.MinRequestIDLength || rc > enum.MaxRequestIDLength {
		writeAPIError(w, &apiError{
			status:      http.StatusBadRequest,
			code:        contractv1.ErrorCodeInvalidRequest,
			message:     fmt.Sprintf("request_id must be %d..%d valid UTF-8 characters", enum.MinRequestIDLength, enum.MaxRequestIDLength),
			fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/request_id", Keyword: "maxLength"}},
		})
		return
	}

	mem, apiErr := d.syncDueWorkForRead(r.Context())
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	sessRow, apiErr := d.authSessionByID(r.Context(), sid, bearerSecret(r))
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}

	snap := d.snap.Load()
	hasGPU := snap != nil && snap.hasGPU
	cgIn := snap.cgroupInput()
	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()

	// R4-6: read lease and all marks from ONE single SQLite snapshot (zero runtime maps).
	var view contractv1.LeaseView
	var notFound bool
	err = d.opts.Store.Read(r.Context(), func(tx store.Tx) error {
		row, err := store.NewQueries(tx).GetLeaseBySessionRequest(r.Context(), store.GetLeaseBySessionRequestParams{
			SessionID: sessRow.ID,
			RequestID: requestID,
		})
		if errors.Is(err, sql.ErrNoRows) {
			notFound = true
			return nil
		}
		if err != nil {
			return err
		}
		view, err = d.buildLeaseViewTx(r.Context(), tx, row, sessRow.Holder, mem, hasGPU, nowBootMs, nowWall, nil, nil, nil, nil, cgIn)
		return err
	})
	if err != nil {
		if errors.Is(err, errProjectionUnavailable) {
			writeAPIError(w, &apiError{status: http.StatusServiceUnavailable, code: contractv1.ErrorCodeInternal, message: "daemon failing: unable to compute lease view"})
			return
		}
		writeAPIError(w, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to look up lease"})
		return
	}
	if notFound {
		writeAPIError(w, &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeUnknownLease, message: "unknown lease"})
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (d *Daemon) httpSubmitLease(w http.ResponseWriter, r *http.Request) {
	val, err := contractv1.DecodeReader("lease-request.schema.json", r.Body)
	if err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:         cmdSubmitLease,
		secret:       bearerSecret(r),
		leaseRequest: *val.(*contractv1.LeaseRequest),
	})
	if res.apiErr != nil {
		writeAPIError(w, res.apiErr)
		return
	}
	writeJSON(w, res.status, res.body)
}

func (d *Daemon) httpGetLease(w http.ResponseWriter, r *http.Request, id string) {
	if apiErr := rejectUnexpectedBody(r); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	q := r.URL.Query()
	var waitS int
	var sinceRev int
	var hasSinceRev bool
	if ws := q.Get("wait_s"); ws != "" {
		v, err := strconv.Atoi(ws)
		if err != nil || v < 0 || v > enum.MaxLeasePollSeconds {
			writeAPIError(w, &apiError{
				status:      http.StatusBadRequest,
				code:        contractv1.ErrorCodeInvalidRequest,
				message:     fmt.Sprintf("wait_s must be between 0 and %d", enum.MaxLeasePollSeconds),
				fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/wait_s", Keyword: "range"}},
			})
			return
		}
		waitS = v
	}
	if sr := q.Get("since_rev"); sr != "" {
		v, err := strconv.Atoi(sr)
		if err != nil || v < 0 {
			writeAPIError(w, &apiError{
				status:      http.StatusBadRequest,
				code:        contractv1.ErrorCodeInvalidRequest,
				message:     "since_rev must be a non-negative integer",
				fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/since_rev", Keyword: "minimum"}},
			})
			return
		}
		sinceRev = v
		hasSinceRev = true
	}

	if waitS > 0 && hasSinceRev {
		// R4-19: long-poll manages its own boot-clock deadline; clear the request-body ReadTimeout.
		_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	}

	readOnce := func() (contractv1.LeaseView, *apiError) {
		mem, apiErr := d.syncDueWorkForRead(r.Context())
		if apiErr != nil {
			return contractv1.LeaseView{}, apiErr
		}
		sessRow, apiErr := d.authSessionBySecret(r.Context(), bearerSecret(r))
		if apiErr != nil {
			return contractv1.LeaseView{}, apiErr
		}
		snap := d.snap.Load()
		hasGPU := snap != nil && snap.hasGPU
		cgIn := snap.cgroupInput()
		nowWall := d.opts.Clock.Wall()
		nowBootMs := d.opts.Clock.Boot().Milliseconds()

		// R4-6: single SQLite snapshot with zero runtime maps.
		var view contractv1.LeaseView
		var readErr *apiError
		err := d.opts.Store.Read(r.Context(), func(tx store.Tx) error {
			l, err := store.NewQueries(tx).GetLeaseByID(r.Context(), id)
			if errors.Is(err, sql.ErrNoRows) {
				readErr = &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeUnknownLease, message: "unknown lease"}
				return nil
			}
			if err != nil {
				return err
			}
			if l.SessionID != sessRow.ID {
				readErr = &apiError{status: http.StatusForbidden, code: contractv1.ErrorCodeNotOwner, message: "lease belongs to another session"}
				return nil
			}
			view, err = d.buildLeaseViewTx(r.Context(), tx, l, sessRow.Holder, mem, hasGPU, nowBootMs, nowWall, nil, nil, nil, nil, cgIn)
			return err
		})
		if err != nil {
			if errors.Is(err, errProjectionUnavailable) {
				return contractv1.LeaseView{}, &apiError{status: http.StatusServiceUnavailable, code: contractv1.ErrorCodeInternal, message: "daemon failing: unable to compute lease view"}
			}
			return contractv1.LeaseView{}, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to read lease"}
		}
		return view, readErr
	}

	var deadline time.Duration
	if waitS > 0 && hasSinceRev {
		deadline = d.opts.Clock.Boot() + time.Duration(waitS)*time.Second
	}

	var timer interface {
		C() <-chan struct{}
		Stop()
	}
	if waitS > 0 && hasSinceRev {
		timer = d.opts.Clock.TimerAt(deadline)
		defer timer.Stop()
	}

	// wokenBy is the meminfo check of the commit that woke this poll, nil before the first wake.
	var wokenBy func() *apiError
	for {
		ch, memCheck := d.subscribePoll()
		// Every commit wakes every long poll, and a view costs a read of the
		// whole queue: rebuild it only when the commit can change the answer.
		if wokenBy != nil && d.longPollStillIdle(id, sinceRev, deadline) {
			// Skipping the view must not hide the host read failure it would have reported.
			if apiErr := wokenBy(); apiErr != nil {
				writeAPIError(w, apiErr)
				return
			}
		} else {
			view, apiErr := readOnce()
			if apiErr != nil {
				writeAPIError(w, apiErr)
				return
			}
			if waitS == 0 || !hasSinceRev || view.Rev > sinceRev {
				writeJSON(w, http.StatusOK, view)
				return
			}
			if d.opts.Clock.Boot() >= deadline {
				writeJSON(w, http.StatusOK, view)
				return
			}
		}
		select {
		case <-ch:
			wokenBy = memCheck
		case <-timer.C():
			finalView, finalErr := readOnce()
			if finalErr != nil {
				writeAPIError(w, finalErr)
				return
			}
			writeJSON(w, http.StatusOK, finalView)
			return
		case <-d.stopCh:
			writeAPIError(w, &apiError{
				status:      http.StatusServiceUnavailable,
				code:        contractv1.ErrorCodeDaemonRecovering,
				message:     "daemon stopping",
				retryAfterS: 1,
			})
			return
		case <-r.Context().Done():
			if d.isStopping() {
				writeAPIError(w, &apiError{
					status:      http.StatusServiceUnavailable,
					code:        contractv1.ErrorCodeDaemonRecovering,
					message:     "daemon stopping",
					retryAfterS: 1,
				})
			}
			return
		}
	}
}

// longPollStillIdle reports, from the published snapshot alone, that a woken
// long poll has nothing to answer and nothing to drive: the lease is still
// active at a revision the caller has seen, its deadline is ahead, no deadline
// work is waiting for a read to run it, and views are still computable. An
// ended lease leaves the snapshot, so its poll reads it again.
func (d *Daemon) longPollStillIdle(id string, sinceRev int, deadline time.Duration) bool {
	now := d.opts.Clock.Boot()
	if now >= deadline || d.hasPanicFailure() {
		return false
	}
	snap := d.snap.Load()
	if snap == nil || snap.hasDueWork(now.Milliseconds()) || snap.hasDueGPUScan(now.Milliseconds()) {
		return false
	}
	i := slices.IndexFunc(snap.activeLeases, func(l store.Lease) bool { return l.ID == id })
	return i >= 0 && int(snap.activeLeases[i].Rev) <= sinceRev
}

func (d *Daemon) httpReleaseLease(w http.ResponseWriter, r *http.Request, id string) {
	val, err := contractv1.DecodeReader("release-request.schema.json", r.Body)
	if err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	if apiErr := d.waitForPhaseB(w, r.Context()); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:       cmdReleaseLease,
		secret:     bearerSecret(r),
		leaseID:    id,
		releaseReq: *val.(*contractv1.ReleaseRequest),
	})
	if res.apiErr != nil {
		writeAPIError(w, res.apiErr)
		return
	}
	writeJSON(w, res.status, res.body)
}

func (d *Daemon) httpConfirmLease(w http.ResponseWriter, r *http.Request, id string) {
	if apiErr := rejectUnexpectedBody(r); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	cred, _ := peerCredFromRequest(r)
	res := d.sendWriter(r.Context(), writerReq{
		kind:    cmdConfirmLease,
		leaseID: id,
		peerPID: cred.pid,
		peerPin: cred.pin,
	})
	if res.apiErr != nil {
		writeAPIError(w, res.apiErr)
		return
	}
	writeJSON(w, res.status, res.body)
}

func (d *Daemon) httpSetSwitch(w http.ResponseWriter, r *http.Request) {
	val, err := contractv1.DecodeReader("switch-set.schema.json", r.Body)
	if err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:      cmdSetSwitch,
		switchSet: *val.(*contractv1.SwitchSet),
	})
	if res.apiErr != nil {
		writeAPIError(w, res.apiErr)
		return
	}
	writeJSON(w, res.status, res.body)
}

func (d *Daemon) httpRevokeLease(w http.ResponseWriter, r *http.Request, id string) {
	val, err := contractv1.DecodeReader("revoke-request.schema.json", r.Body)
	if err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	if apiErr := d.waitForPhaseB(w, r.Context()); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:      cmdRevokeLease,
		leaseID:   id,
		revokeReq: *val.(*contractv1.RevokeRequest),
	})
	if res.apiErr != nil {
		writeAPIError(w, res.apiErr)
		return
	}
	writeJSON(w, res.status, res.body)
}

func (d *Daemon) httpStatus(w http.ResponseWriter, r *http.Request) {
	if apiErr := rejectUnexpectedBody(r); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	mem, apiErr := d.syncDueWorkForRead(r.Context())
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	var psi *hostPSI
	if d.cfg.Mode == contractv1.ModeCgroup {
		psi = readHostPSI(d.opts.ProcFS)
	}
	st, err := d.buildStatus(r.Context(), mem, psi)
	if err != nil {
		if errors.Is(err, errProjectionUnavailable) {
			// R4-7: after a recovered panic, an uncomputable status answers 503 internal/failing, never a schema-invalid 200.
			writeAPIError(w, &apiError{
				status:  http.StatusServiceUnavailable,
				code:    contractv1.ErrorCodeInternal,
				message: "daemon failing: status projection unavailable",
			})
			return
		}
		writeAPIError(w, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to build status"})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (d *Daemon) httpMetrics(w http.ResponseWriter, r *http.Request) {
	if apiErr := rejectUnexpectedBody(r); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	mem, apiErr := d.syncDueWorkForRead(r.Context())
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	m, err := d.buildMetrics(mem)
	if err != nil {
		if errors.Is(err, errProjectionUnavailable) {
			writeAPIError(w, &apiError{status: http.StatusServiceUnavailable, code: contractv1.ErrorCodeInternal, message: "daemon failing: metrics projection unavailable"})
			return
		}
		writeAPIError(w, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to build metrics"})
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// ReadHandler answers GET /v1/health, /v1/status, /v1/metrics and /v1/summary without the
// peer-credential or phase-gate checks serveHTTP applies: it is for the trusted in-process
// caller behind Options.UIHandler (ui.New), never bound to a socket (ADR 0021).
func (d *Daemon) ReadHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/health":
			d.httpHealth(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/status":
			d.httpStatus(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/metrics":
			d.httpMetrics(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/summary":
			d.httpSummary(w, r)
		default:
			writeAPIError(w, &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeInvalidRequest, message: "unknown route"})
		}
	})
}

func (d *Daemon) httpHealth(w http.ResponseWriter, r *http.Request) {
	if apiErr := rejectUnexpectedBody(r); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	_, _ = d.syncDueWorkForRead(r.Context())
	writeJSON(w, http.StatusOK, d.buildHealth())
}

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
