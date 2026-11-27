package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

type ctxKey int

const peerCredKey ctxKey = 1

func (d *Daemon) newHTTPServer(isAdmin bool) *http.Server {
	return &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			d.serveHTTP(w, r, isAdmin)
		}),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if cred, ok := extractPeerCred(c); ok {
				return context.WithValue(ctx, peerCredKey, cred)
			}
			return ctx
		},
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
	if err1 != nil || err2 != nil || maj != contractMajor || minV < 0 {
		return &apiError{
			status:  http.StatusUpgradeRequired,
			code:    contractv1.ErrorCodeUnsupportedVersion,
			message: fmt.Sprintf("unsupported contract version %q (server supports major %d)", hdr, contractMajor),
		}
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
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

func (d *Daemon) syncDueWork(ctx context.Context) (memSnapshot, *apiError) {
	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		return memSnapshot{}, apiErr
	}
	if d.hasPanicFailure() {
		return mem, nil
	}
	res := d.sendWriter(ctx, writerReq{kind: cmdSyncDueWork, mem: mem})
	if res.apiErr != nil {
		return memSnapshot{}, res.apiErr
	}
	return mem, nil
}

func (d *Daemon) serveHTTP(w http.ResponseWriter, r *http.Request, isAdmin bool) {
	w.Header().Set(contractHdr, contractVal)

	if cred, ok := peerCredFromRequest(r); ok && cred.uid != d.ownUID {
		writeAPIError(w, &apiError{status: http.StatusForbidden, code: contractv1.ErrorCodeForbidden, message: "peer uid mismatch"})
		return
	}
	if err := checkContractVersion(r); err != nil {
		writeAPIError(w, err)
		return
	}
	if !d.phaseADone.Load() {
		writeAPIError(w, &apiError{
			status:      http.StatusServiceUnavailable,
			code:        contractv1.ErrorCodeDaemonRecovering,
			message:     "daemon reclaim phase A in progress",
			retryAfterS: 1,
		})
		return
	}

	path := r.URL.Path

	// Admin routes.
	if strings.HasPrefix(path, "/v1/admin/") {
		if !isAdmin {
			writeAPIError(w, &apiError{status: http.StatusForbidden, code: contractv1.ErrorCodeForbidden, message: "admin endpoint requires admin socket"})
			return
		}
		d.routeAdmin(w, r, path)
		return
	}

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
	case r.Method == http.MethodGet && path == "/v1/events":
		d.httpEvents(w, r)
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

	writeAPIError(w, &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeInvalidRequest, message: "unknown route"})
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
	writeAPIError(w, &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeInvalidRequest, message: "unknown admin route"})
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
		writeAPIError(w, &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeInvalidRequest, message: "unknown session route"})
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
		writeAPIError(w, &apiError{status: http.StatusMethodNotAllowed, code: contractv1.ErrorCodeInvalidRequest, message: "method not allowed"})
		return
	}
	switch {
	case r.Method == http.MethodPost && sub == "release":
		d.httpReleaseLease(w, r, id)
	case r.Method == http.MethodPost && sub == "confirm":
		d.httpConfirmLease(w, r, id)
	default:
		writeAPIError(w, &apiError{status: http.StatusNotFound, code: contractv1.ErrorCodeInvalidRequest, message: "unknown lease route"})
	}
}

func (d *Daemon) httpOpenSession(w http.ResponseWriter, r *http.Request) {
	val, err := contractv1.DecodeReader("session-open.schema.json", r.Body)
	if err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	req := *val.(*contractv1.SessionOpen)

	var expectedTok string
	if req.Tenant != contractv1.TenantAdhoc {
		// Read tenant token outside any write transaction.
		tok, err := readTenantToken(d.cfg.StateDir, string(req.Tenant))
		if err != nil {
			writeAPIError(w, &apiError{status: http.StatusUnauthorized, code: contractv1.ErrorCodeUnauthorized, message: "tenant token not configured"})
			return
		}
		expectedTok = tok
	}

	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	cred, _ := peerCredFromRequest(r)
	res := d.sendWriter(r.Context(), writerReq{
		kind:          cmdOpenSession,
		mem:           mem,
		sessionOpen:   req,
		expectedToken: expectedTok,
		peerPID:       cred.pid,
	})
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
	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:      cmdHeartbeat,
		mem:       mem,
		sessionID: sid,
		secret:    bearerSecret(r),
	})
	if res.apiErr != nil {
		writeAPIError(w, res.apiErr)
		return
	}
	writeJSON(w, res.status, res.body)
}

func (d *Daemon) httpCloseSession(w http.ResponseWriter, r *http.Request, sid string) {
	val, err := contractv1.DecodeReader("session-close.schema.json", r.Body)
	if err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:         cmdCloseSession,
		mem:          mem,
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
	requestID := r.URL.Query().Get("request_id")
	if requestID == "" || len(requestID) > 128 {
		writeAPIError(w, &apiError{
			status:      http.StatusBadRequest,
			code:        contractv1.ErrorCodeInvalidRequest,
			message:     "missing or invalid request_id",
			fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/request_id", Keyword: "required"}},
		})
		return
	}
	mem, apiErr := d.syncDueWork(r.Context())
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	sessRow, apiErr := d.authSessionByID(r.Context(), sid, bearerSecret(r))
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}

	nowWall := d.opts.Clock.Wall()
	nowBootMs := d.opts.Clock.Boot().Milliseconds()
	_, _, _, _, _, _, gpuLockBoot, _, grantedBoot, published, timedOutWait := d.snapshotRuntimeForRead()

	var view contractv1.LeaseView
	var notFound bool
	err := d.opts.Store.Read(r.Context(), func(tx store.Tx) error {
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
		view, err = d.buildLeaseViewTx(r.Context(), tx, row, sessRow.Holder, mem, nowBootMs, nowWall, nil, timedOutWait, grantedBoot, published, gpuLockBoot)
		return err
	})
	if err != nil {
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
	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:         cmdSubmitLease,
		mem:          mem,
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
	q := r.URL.Query()
	var waitS int
	var sinceRev int
	var hasSinceRev bool
	if ws := q.Get("wait_s"); ws != "" {
		v, err := strconv.Atoi(ws)
		if err != nil || v < 0 || v > 60 {
			writeAPIError(w, &apiError{
				status:      http.StatusBadRequest,
				code:        contractv1.ErrorCodeInvalidRequest,
				message:     "wait_s must be between 0 and 60",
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

	readOnce := func() (contractv1.LeaseView, *apiError) {
		mem, apiErr := d.syncDueWork(r.Context())
		if apiErr != nil {
			return contractv1.LeaseView{}, apiErr
		}
		sessRow, apiErr := d.authSessionBySecret(r.Context(), bearerSecret(r))
		if apiErr != nil {
			return contractv1.LeaseView{}, apiErr
		}
		nowWall := d.opts.Clock.Wall()
		nowBootMs := d.opts.Clock.Boot().Milliseconds()
		_, _, _, _, _, _, gpuLockBoot, _, grantedBoot, published, timedOutWait := d.snapshotRuntimeForRead()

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
			view, err = d.buildLeaseViewTx(r.Context(), tx, l, sessRow.Holder, mem, nowBootMs, nowWall, nil, timedOutWait, grantedBoot, published, gpuLockBoot)
			return err
		})
		if err != nil {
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

	for {
		ch := d.subscribe()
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
		select {
		case <-ch:
		case <-timer.C():
			finalView, finalErr := readOnce()
			if finalErr != nil {
				writeAPIError(w, finalErr)
				return
			}
			writeJSON(w, http.StatusOK, finalView)
			return
		case <-r.Context().Done():
			return
		case <-d.stopCh:
			return
		}
	}
}

func (d *Daemon) httpReleaseLease(w http.ResponseWriter, r *http.Request, id string) {
	val, err := contractv1.DecodeReader("release-request.schema.json", r.Body)
	if err != nil {
		writeAPIError(w, invalidRequestFromDecode(err))
		return
	}
	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:       cmdReleaseLease,
		mem:        mem,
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
	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	cred, _ := peerCredFromRequest(r)
	res := d.sendWriter(r.Context(), writerReq{
		kind:    cmdConfirmLease,
		mem:     mem,
		leaseID: id,
		peerPID: cred.pid,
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
	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:      cmdSetSwitch,
		mem:       mem,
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
	mem, apiErr := d.readMemForCmd()
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	res := d.sendWriter(r.Context(), writerReq{
		kind:      cmdRevokeLease,
		mem:       mem,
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
	mem, apiErr := d.syncDueWork(r.Context())
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	st, err := d.buildStatus(r.Context(), mem)
	if err != nil {
		writeAPIError(w, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to build status"})
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (d *Daemon) httpMetrics(w http.ResponseWriter, r *http.Request) {
	mem, apiErr := d.syncDueWork(r.Context())
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	m, err := d.buildMetrics(r.Context(), mem)
	if err != nil {
		writeAPIError(w, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to build metrics"})
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (d *Daemon) httpHealth(w http.ResponseWriter, r *http.Request) {
	_, _ = d.syncDueWork(r.Context())
	writeJSON(w, http.StatusOK, d.buildHealth())
}

func (d *Daemon) httpEvents(w http.ResponseWriter, r *http.Request) {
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

	if _, apiErr := d.syncDueWork(r.Context()); apiErr != nil {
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

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAPIError(w, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "streaming unsupported"})
		return
	}

	w.Header().Set(contractHdr, contractVal)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	cursor := since
	for {
		ch := d.subscribe()
		evs, err := d.readEventsSince(r.Context(), cursor)
		if err != nil {
			return
		}
		for _, ev := range evs {
			raw, err := json.Marshal(ev)
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d\ndata: %s\n\n", ev.Seq, raw); err != nil {
				return
			}
			flusher.Flush()
			cursor = int64(ev.Seq)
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

func (d *Daemon) readEventsSince(ctx context.Context, since int64) ([]contractv1.EventRecord, error) {
	var out []contractv1.EventRecord
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT e.seq, e.id, e.at_ms, d.instance_id, d.host_id, e.kind, e.severity,
			       e.lease_id, e.session_id, e.payload_json
			FROM events e
			JOIN daemon_starts d ON d.epoch = e.epoch
			WHERE e.seq > ?
			ORDER BY e.seq ASC`, since)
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
			var payload contractv1.EventRecordPayload
			if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
				return err
			}
			rec := contractv1.EventRecord{
				Seq:        contractv1.EventSeq(seq),
				EventID:    contractv1.UUID(id),
				At:         tsFromMs(atMs),
				InstanceID: contractv1.UUID(instID),
				HostID:     contractv1.HostID(hostID),
				Kind:       contractv1.Kind(kind),
				Severity:   contractv1.Severity(sev),
				Payload:    payload,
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
