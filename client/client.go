package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
)

const (
	contractHeader = "Hostres-Contract"
	contractValue  = "1.0"

	minSessionTTLS     = 10
	maxSessionTTLS     = 600
	maxRetryAfterS     = 30
	longPollMargin     = 5 * time.Second
	defaultCallTimeout = 30 * time.Second

	// sseLineFramingOverhead allows for "data: " + "\r\n" framing around a 1 MiB JSON event payload.
	sseLineFramingOverhead = 64
	maxSSELineBytes        = contractv1.DefaultMaxMessageBytes + sseLineFramingOverhead
)

var (
	errBodyTooLarge    = errors.New("client: response body exceeds 1 MiB limit")
	errSSELineTooLong  = errors.New("client: SSE line exceeds limit")
	errSSEEventTooLong = errors.New("client: SSE event exceeds 1 MiB limit")
)

type dialStateKey struct{}

type attemptDialState struct {
	connected atomic.Bool
}

// RetryPolicy configures connect-failure and 503 daemon_recovering retries (docs/ARCHITECTURE.md §3).
type RetryPolicy struct {
	ConnectBackoff []time.Duration
	RecoverMaxWait time.Duration
}

func (p RetryPolicy) withDefaults() RetryPolicy {
	if len(p.ConnectBackoff) == 0 {
		p.ConnectBackoff = []time.Duration{time.Second, 2 * time.Second, 2 * time.Second}
	}
	if p.RecoverMaxWait <= 0 {
		p.RecoverMaxWait = 30 * time.Second
	}
	return p
}

// Options configures a Client or Admin client.
// The client always dials the configured Unix socket endpoint.
type Options struct {
	Endpoint string
	Clock    clock.Clock
	Timeout  time.Duration
	Retry    RetryPolicy
}

// Cursor identifies a position in the hostres event stream (docs/ARCHITECTURE.md §8).
type Cursor struct {
	Instance uuid.UUID
	Seq      int64
}

// Client talks to hostres.sock.
type Client struct {
	baseURL string
	http    *http.Client
	clk     clock.Clock
	timeout time.Duration
	retry   RetryPolicy
}

// Admin talks to admin.sock.
type Admin struct {
	c *Client
}

// Reader reads lease views using a session id and secret, including after the session ended.
type Reader struct {
	c      *Client
	sid    uuid.UUID
	secret string
}

// New creates a Client for hostres.sock.
func New(opts Options) (*Client, error) {
	return newClient(opts, "hostres.sock")
}

// NewAdmin creates an Admin client for admin.sock.
func NewAdmin(opts Options) (*Admin, error) {
	c, err := newClient(opts, "admin.sock")
	if err != nil {
		return nil, err
	}
	return &Admin{c: c}, nil
}

func newClient(opts Options, defaultSock string) (*Client, error) {
	if opts.Timeout < 0 {
		return nil, errors.New("client: negative timeout")
	}

	ep := strings.TrimSpace(opts.Endpoint)
	if ep == "" {
		if env := strings.TrimSpace(os.Getenv("HOSTRES_ENDPOINT")); env != "" && defaultSock == "hostres.sock" {
			ep = env
		} else {
			rt := os.Getenv("XDG_RUNTIME_DIR")
			if rt == "" {
				return nil, errors.New("client: endpoint is empty and XDG_RUNTIME_DIR is unset")
			}
			ep = "unix://" + filepath.Join(rt, "hostres", defaultSock)
		}
	}

	clk := opts.Clock
	if clk == nil {
		clk = clock.Real()
	}

	sockPath, ok := strings.CutPrefix(ep, "unix://")
	if !ok {
		return nil, fmt.Errorf("client: unsupported endpoint scheme %q (expected unix://)", ep)
	}
	if sockPath == "" {
		return nil, errors.New("client: empty unix socket path")
	}

	hc := &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				conn, err := d.DialContext(ctx, "unix", sockPath)
				if err != nil {
					return nil, err
				}
				if st, ok := ctx.Value(dialStateKey{}).(*attemptDialState); ok {
					st.connected.Store(true)
				}
				return conn, nil
			},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &Client{
		baseURL: "http://hostres",
		http:    hc,
		clk:     clk,
		timeout: opts.Timeout,
		retry:   opts.Retry.withDefaults(),
	}, nil
}

func (c *Client) waitBoot(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := c.clk.TimerAt(c.clk.Boot() + d)
	defer t.Stop()
	select {
	case <-t.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// withBootDeadline returns a child context cancelled when clk.Boot() reaches deadline.
// disarm stops the deadline timer without cancelling the child context (used for SSE streams);
// release stops the timer and cancels the child context, joining the watcher goroutine.
func withBootDeadline(parent context.Context, clk clock.Clock, deadline time.Duration) (context.Context, *atomic.Bool, func(), func()) {
	ctx, cancel := context.WithCancel(parent)
	var fired atomic.Bool
	t := clk.TimerAt(deadline)
	disarmed := make(chan struct{})
	done := make(chan struct{})
	var disarmOnce sync.Once
	disarm := func() {
		disarmOnce.Do(func() {
			t.Stop()
			close(disarmed)
			<-done
		})
	}
	go func() {
		defer close(done)
		select {
		case <-t.C():
			select {
			case <-disarmed:
			default:
				fired.Store(true)
				cancel()
			}
		case <-disarmed:
		case <-ctx.Done():
		}
	}()
	release := func() {
		disarm()
		cancel()
	}
	return ctx, &fired, disarm, release
}

func marshalAndValidate(schema string, v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if _, err := contractv1.Decode(schema, raw); err != nil {
		return nil, fmt.Errorf("client: invalid outbound %s: %w", schema, err)
	}
	return raw, nil
}

// readBoundedBody reads at most limit bytes from r without buffering past limit.
func readBoundedBody(r io.Reader, limit int) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	var out []byte
	var chunk [4096]byte
	for len(out) < limit {
		want := min(len(chunk), limit-len(out))
		n, err := r.Read(chunk[:want])
		if n > 0 {
			if len(out)+n > cap(out) {
				newCap := min(max(cap(out)*2, 512, len(out)+n), limit)
				grown := make([]byte, len(out), newCap)
				copy(grown, out)
				out = grown
			}
			out = append(out, chunk[:n]...)
		}
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if n, err := io.CopyN(io.Discard, r, 1); n > 0 {
		return nil, errBodyTooLarge
	} else if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return out, nil
}

type attemptBudget struct {
	connectAttempts    int
	recoverStarted     bool
	recoverStart       time.Duration
	recoverDeadline    time.Duration
	lastRecoverErr     *Error
	hasOverallDeadline bool
	overallDeadline    time.Duration
}

func (c *Client) startAttempt(ctx context.Context, b *attemptBudget, longPollWaitS int) (context.Context, *attemptDialState, *atomic.Bool, bool, func(), func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, false, nil, nil, err
	}
	now := c.clk.Boot()
	hasDeadline := false
	var deadline time.Duration
	deadlineIsRecover := false

	if c.timeout > 0 {
		deadline = now + c.timeout
		hasDeadline = true
	} else if longPollWaitS > 0 {
		deadline = now + time.Duration(longPollWaitS)*time.Second + longPollMargin
		hasDeadline = true
	} else {
		// R6-19: default per-call timeout bounds every non-long-poll attempt so a silent socket cannot hang indefinitely.
		deadline = now + defaultCallTimeout
		hasDeadline = true
	}
	if b.hasOverallDeadline {
		if now >= b.overallDeadline {
			if b.lastRecoverErr != nil {
				return nil, nil, nil, false, nil, nil, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
			}
			return nil, nil, nil, false, nil, nil, fmt.Errorf("%w: %w", ErrUnavailable, context.DeadlineExceeded)
		}
		if !hasDeadline || b.overallDeadline <= deadline {
			deadline = b.overallDeadline
			hasDeadline = true
		}
	}
	if b.recoverStarted {
		if now >= b.recoverDeadline {
			return nil, nil, nil, false, nil, nil, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
		}
		// R5-1: the 30 s recovery deadline applies only while the daemon keeps answering 503,
		// never to a healthy long-poll bounded by its own wait_s + margin.
		if longPollWaitS == 0 && (!hasDeadline || b.recoverDeadline <= deadline) {
			deadline = b.recoverDeadline
			hasDeadline = true
			deadlineIsRecover = true
		}
	}

	attemptCtx := ctx
	var fired *atomic.Bool
	disarm := func() {}
	release := func() {}
	if hasDeadline {
		attemptCtx, fired, disarm, release = withBootDeadline(ctx, c.clk, deadline)
	}
	dialState := &attemptDialState{}
	attemptCtx = context.WithValue(attemptCtx, dialStateKey{}, dialState)
	return attemptCtx, dialState, fired, deadlineIsRecover, disarm, release, nil
}

func (c *Client) handleTransportErr(
	ctx context.Context,
	b *attemptBudget,
	err error,
	reachedServer bool,
	idempotent bool,
	fired *atomic.Bool,
	deadlineIsRecover bool,
) (retry bool, retErr error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if b.recoverStarted && ((deadlineIsRecover && fired != nil && fired.Load()) || c.clk.Boot() >= b.recoverDeadline) {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
	}
	if b.hasOverallDeadline && c.clk.Boot() >= b.overallDeadline {
		if b.lastRecoverErr != nil {
			return false, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
		}
		return false, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if reachedServer && !idempotent {
		return false, fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
	}
	if b.connectAttempts >= len(c.retry.ConnectBackoff) {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	backoff := c.retry.ConnectBackoff[b.connectAttempts]
	b.connectAttempts++
	if b.recoverStarted {
		rem := b.recoverDeadline - c.clk.Boot()
		if rem <= 0 {
			return false, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
		}
		if backoff > rem {
			backoff = rem
		}
	}
	if b.hasOverallDeadline {
		rem := b.overallDeadline - c.clk.Boot()
		if rem <= 0 {
			if b.lastRecoverErr != nil {
				return false, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
			}
			return false, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		if backoff > rem {
			backoff = rem
		}
	}
	if werr := c.waitBoot(ctx, backoff); werr != nil {
		return false, werr
	}
	if b.recoverStarted && c.clk.Boot() >= b.recoverDeadline {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
	}
	if b.hasOverallDeadline && c.clk.Boot() >= b.overallDeadline {
		if b.lastRecoverErr != nil {
			return false, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
		}
		return false, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if b.connectAttempts >= len(c.retry.ConnectBackoff) {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return true, nil
}

func (c *Client) handleRecovering(ctx context.Context, b *attemptBudget, apiErr *Error) (retry bool, retErr error) {
	now := c.clk.Boot()
	if !b.recoverStarted {
		b.recoverStarted = true
		b.recoverStart = now
		b.recoverDeadline = now + c.retry.RecoverMaxWait
		if b.hasOverallDeadline && b.overallDeadline < b.recoverDeadline {
			b.recoverDeadline = b.overallDeadline
		}
	}
	b.lastRecoverErr = apiErr
	if now >= b.recoverDeadline {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
	}
	retryAfter := time.Duration(min(max(1, apiErr.RetryAfterS), maxRetryAfterS)) * time.Second
	remaining := b.recoverDeadline - now
	if retryAfter >= remaining {
		if werr := c.waitBoot(ctx, remaining); werr != nil {
			return false, werr
		}
		return false, fmt.Errorf("%w: %w", ErrUnavailable, b.lastRecoverErr)
	}
	if werr := c.waitBoot(ctx, retryAfter); werr != nil {
		return false, werr
	}
	return true, nil
}

func (c *Client) handleUnknown5xx(ctx context.Context, b *attemptBudget, apiErr *Error, idempotent bool) (retry bool, retErr error) {
	if !idempotent {
		return false, apiErr
	}
	if b.connectAttempts >= len(c.retry.ConnectBackoff) {
		return false, apiErr
	}
	backoff := c.retry.ConnectBackoff[b.connectAttempts]
	if apiErr.RetryAfterS > 0 {
		backoff = time.Duration(min(apiErr.RetryAfterS, maxRetryAfterS)) * time.Second
	}
	b.connectAttempts++
	if b.connectAttempts >= len(c.retry.ConnectBackoff) {
		return false, apiErr
	}
	if werr := c.waitBoot(ctx, backoff); werr != nil {
		return false, werr
	}
	return true, nil
}

func (c *Client) buildRequest(ctx context.Context, method, path, secret string, body []byte, accept string) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set(contractHeader, contractValue)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	return req, nil
}

func (c *Client) doJSON(ctx context.Context, method, path, secret string, body []byte, respSchema string, idempotent bool) (any, error) {
	return c.doJSONWithBudget(ctx, method, path, secret, body, respSchema, idempotent, 0, attemptBudget{})
}

func (c *Client) doJSONWithWait(ctx context.Context, method, path, secret string, body []byte, respSchema string, idempotent bool, longPollWaitS int) (any, error) {
	return c.doJSONWithBudget(ctx, method, path, secret, body, respSchema, idempotent, longPollWaitS, attemptBudget{})
}

func (c *Client) doJSONWithBudget(ctx context.Context, method, path, secret string, body []byte, respSchema string, idempotent bool, longPollWaitS int, b attemptBudget) (any, error) {

	for {
		attemptCtx, dialState, fired, deadlineIsRecover, _, release, err := c.startAttempt(ctx, &b, longPollWaitS)
		if err != nil {
			return nil, err
		}

		req, err := c.buildRequest(attemptCtx, method, path, secret, body, "")
		if err != nil {
			release()
			return nil, err
		}

		resp, err := c.http.Do(req)
		if err != nil {
			release()
			retry, retErr := c.handleTransportErr(ctx, &b, err, dialState.connected.Load(), idempotent, fired, deadlineIsRecover)
			if !retry {
				return nil, retErr
			}
			continue
		}

		raw, rerr := readBoundedBody(resp.Body, contractv1.DefaultMaxMessageBytes)
		_ = resp.Body.Close()
		release()
		if rerr != nil {
			if errors.Is(rerr, errBodyTooLarge) {
				return nil, rerr
			}
			retry, retErr := c.handleTransportErr(ctx, &b, rerr, true, idempotent, fired, deadlineIsRecover)
			if !retry {
				return nil, retErr
			}
			continue
		}

		if resp.StatusCode == http.StatusServiceUnavailable {
			apiErr := decodeAPIError(resp.StatusCode, raw)
			if apiErr.Code == contractv1.ErrorCodeDaemonRecovering {
				retry, retErr := c.handleRecovering(ctx, &b, apiErr)
				if !retry {
					return nil, retErr
				}
				continue
			}
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			apiErr := decodeAPIError(resp.StatusCode, raw)
			if !isKnownErrorCode(apiErr.Code) && resp.StatusCode >= 500 && resp.StatusCode < 600 {
				retry, retErr := c.handleUnknown5xx(ctx, &b, apiErr, idempotent)
				if !retry {
					return nil, retErr
				}
				continue
			}
			return nil, apiErr
		}

		if respSchema == "" {
			return raw, nil
		}
		v, err := contractv1.DecodeLenient(respSchema, raw)
		if err != nil {
			return nil, err
		}
		return v, nil
	}
}

func (c *Client) doStream(ctx context.Context, method, path, secret, accept string) (*http.Response, func(), error) {
	var b attemptBudget

	for {
		attemptCtx, dialState, fired, deadlineIsRecover, disarm, release, err := c.startAttempt(ctx, &b, 0)
		if err != nil {
			return nil, nil, err
		}

		req, err := c.buildRequest(attemptCtx, method, path, secret, nil, accept)
		if err != nil {
			release()
			return nil, nil, err
		}

		resp, err := c.http.Do(req)
		if err != nil {
			release()
			retry, retErr := c.handleTransportErr(ctx, &b, err, dialState.connected.Load(), true, fired, deadlineIsRecover)
			if !retry {
				return nil, nil, retErr
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw, rerr := readBoundedBody(resp.Body, contractv1.DefaultMaxMessageBytes)
			_ = resp.Body.Close()
			release()
			if rerr != nil {
				if errors.Is(rerr, errBodyTooLarge) {
					return nil, nil, rerr
				}
				retry, retErr := c.handleTransportErr(ctx, &b, rerr, true, true, fired, deadlineIsRecover)
				if !retry {
					return nil, nil, retErr
				}
				continue
			}
			apiErr := decodeAPIError(resp.StatusCode, raw)
			if resp.StatusCode == http.StatusServiceUnavailable && apiErr.Code == contractv1.ErrorCodeDaemonRecovering {
				retry, retErr := c.handleRecovering(ctx, &b, apiErr)
				if !retry {
					return nil, nil, retErr
				}
				continue
			}
			if !isKnownErrorCode(apiErr.Code) && resp.StatusCode >= 500 && resp.StatusCode < 600 {
				retry, retErr := c.handleUnknown5xx(ctx, &b, apiErr, true)
				if !retry {
					return nil, nil, retErr
				}
				continue
			}
			return nil, nil, apiErr
		}

		// 2xx stream established: disarm the connect/header deadline timer without cancelling the stream context.
		disarm()
		return resp, release, nil
	}
}

// OpenSession opens a new session with the daemon.
// Session open has no idempotency key in v1, so post-dial transport errors return ErrOutcomeUnknown.
func (c *Client) OpenSession(ctx context.Context, req contractv1.SessionOpen) (*Session, error) {
	raw, err := marshalAndValidate("session-open.schema.json", req)
	if err != nil {
		return nil, err
	}
	v, err := c.doJSON(ctx, http.MethodPost, "/v1/sessions", "", raw, "session.schema.json", false)
	if err != nil {
		return nil, err
	}
	sv := v.(*contractv1.SessionView)
	id, err := uuid.Parse(string(sv.SessionID))
	if err != nil {
		return nil, fmt.Errorf("client: invalid session_id %q: %w", sv.SessionID, err)
	}
	secret := ""
	if sv.Secret != nil {
		secret = string(*sv.Secret)
	}
	s := &Session{
		c:      c,
		id:     id,
		secret: secret,
	}
	s.setTTL(sv.TTLS)
	return s, nil
}

// ResumeSession resumes a stored session via heartbeat (docs/SPEC.md FR-6).
// The session's negotiated TTL is taken from the heartbeat response and used to schedule heartbeats at ttl_s/3.
func (c *Client) ResumeSession(ctx context.Context, id uuid.UUID, secret string) (*Session, error) {
	reqBytes, err := marshalAndValidate("heartbeat-request.schema.json", contractv1.HeartbeatRequest{})
	if err != nil {
		return nil, err
	}
	v, err := c.doJSON(ctx, http.MethodPost, "/v1/sessions/"+id.String()+"/heartbeat", secret, reqBytes, "heartbeat-response.schema.json", true)
	if err != nil {
		return nil, err
	}
	hr := v.(*contractv1.HeartbeatResponse)
	s := &Session{
		c:      c,
		id:     id,
		secret: secret,
	}
	s.setTTL(hr.TTLS)
	return s, nil
}

// Status fetches GET /v1/status.
func (c *Client) Status(ctx context.Context) (contractv1.Status, error) {
	v, err := c.doJSON(ctx, http.MethodGet, "/v1/status", "", nil, "status.schema.json", true)
	if err != nil {
		return contractv1.Status{}, err
	}
	return *v.(*contractv1.Status), nil
}

// Metrics fetches GET /v1/metrics.
func (c *Client) Metrics(ctx context.Context) (contractv1.Metrics, error) {
	v, err := c.doJSON(ctx, http.MethodGet, "/v1/metrics", "", nil, "metrics.schema.json", true)
	if err != nil {
		return contractv1.Metrics{}, err
	}
	return *v.(*contractv1.Metrics), nil
}

// Health fetches GET /v1/health.
func (c *Client) Health(ctx context.Context) (contractv1.Health, error) {
	v, err := c.doJSON(ctx, http.MethodGet, "/v1/health", "", nil, "health.schema.json", true)
	if err != nil {
		return contractv1.Health{}, err
	}
	return *v.(*contractv1.Health), nil
}

// Confirm calls POST /v1/leases/{id}/confirm (used by hostres exec, docs/SPEC.md FR-20/FR-21).
// It enforces a boot-clock overall deadline (RecoverMaxWait, default 30 s) from the very first
// attempt so an accepted connection that sends no headers cannot hang confirm indefinitely (R6-19).
func (c *Client) Confirm(ctx context.Context, id uuid.UUID) (contractv1.LeaseView, error) {
	b := attemptBudget{
		hasOverallDeadline: true,
		overallDeadline:    c.clk.Boot() + c.retry.RecoverMaxWait,
	}
	v, err := c.doJSONWithBudget(ctx, http.MethodPost, "/v1/leases/"+id.String()+"/confirm", "", nil, "lease.schema.json", true, 0, b)
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	return *v.(*contractv1.LeaseView), nil
}

// Reader returns a read-only handle authenticated with (sid, secret).
func (c *Client) Reader(sid uuid.UUID, secret string) *Reader {
	return &Reader{c: c, sid: sid, secret: secret}
}

// Lease reads GET /v1/leases/{id}.
func (r *Reader) Lease(ctx context.Context, id uuid.UUID) (contractv1.LeaseView, error) {
	v, err := r.c.doJSON(ctx, http.MethodGet, "/v1/leases/"+id.String(), r.secret, nil, "lease.schema.json", true)
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	return *v.(*contractv1.LeaseView), nil
}

// ByRequest reads GET /v1/sessions/{sid}/lease?request_id=K (docs/SPEC.md FR-27).
func (r *Reader) ByRequest(ctx context.Context, requestID string) (contractv1.LeaseView, error) {
	path := "/v1/sessions/" + r.sid.String() + "/lease?request_id=" + url.QueryEscape(requestID)
	v, err := r.c.doJSON(ctx, http.MethodGet, path, r.secret, nil, "lease.schema.json", true)
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	return *v.(*contractv1.LeaseView), nil
}

// readBoundedLine reads one '\n'-terminated line from br without buffering more than maxBytes.
// It returns (line without trailing '\n' or '\r\n', eof, err).
func readBoundedLine(br *bufio.Reader, maxBytes int) (string, bool, error) {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(frag) > 0 {
			if len(buf)+len(frag) > maxBytes {
				return "", false, errSSELineTooLong
			}
			buf = append(buf, frag...)
		}
		if err == nil {
			line := strings.TrimSuffix(string(buf), "\n")
			line = strings.TrimSuffix(line, "\r")
			return line, false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buf) > 0 {
				line := strings.TrimSuffix(string(buf), "\r")
				return line, true, nil
			}
			return "", true, nil
		}
		return "", false, err
	}
}

// Events opens GET /v1/events as an SSE stream starting after from.
func (c *Client) Events(ctx context.Context, from Cursor) (<-chan contractv1.EventRecord, <-chan error) {
	evs := make(chan contractv1.EventRecord, 16)
	errs := make(chan error, 1)

	go func() {
		defer close(errs)
		defer close(evs)

		path := "/v1/events?since=" + strconv.FormatInt(from.Seq, 10)
		if from.Instance != uuid.Nil {
			path += "&instance=" + from.Instance.String()
		}
		resp, release, err := c.doStream(ctx, http.MethodGet, path, "", "text/event-stream")
		if err != nil {
			if ctx.Err() == nil {
				errs <- err
			}
			return
		}
		defer release()
		defer func() { _ = resp.Body.Close() }()

		br := bufio.NewReaderSize(resp.Body, 1<<16)
		var eventBuf bytes.Buffer
		hasData := false

		for {
			line, eof, err := readBoundedLine(br, maxSSELineBytes)
			if err != nil {
				if ctx.Err() == nil {
					if !errors.Is(err, errSSELineTooLong) {
						err = fmt.Errorf("client: SSE stream interrupted: %w: %w", io.ErrUnexpectedEOF, err)
					}
					errs <- err
				}
				return
			}
			if eof {
				if ctx.Err() == nil {
					errs <- fmt.Errorf("client: SSE stream interrupted: %w", io.ErrUnexpectedEOF)
				}
				return
			}
			if line == "" {
				if !hasData {
					continue
				}
				raw := eventBuf.Bytes()
				val, decErr := contractv1.DecodeLenient("event.schema.json", raw)
				eventBuf.Reset()
				hasData = false
				if decErr != nil {
					if ctx.Err() == nil {
						errs <- decErr
					}
					return
				}
				ev := *val.(*contractv1.EventRecord)
				select {
				case evs <- ev:
				case <-ctx.Done():
					return
				}
				continue
			}
			if strings.HasPrefix(line, ":") {
				continue
			}
			field, val, _ := strings.Cut(line, ":")
			val = strings.TrimPrefix(val, " ")
			if field == "data" {
				add := len(val)
				if hasData {
					add++ // '\n' joining consecutive data: lines
				}
				if eventBuf.Len()+add > contractv1.DefaultMaxMessageBytes {
					if ctx.Err() == nil {
						errs <- errSSEEventTooLong
					}
					return
				}
				if hasData {
					eventBuf.WriteByte('\n')
				}
				eventBuf.WriteString(val)
				hasData = true
			}
		}
	}()

	return evs, errs
}

// SetSwitch calls POST /v1/admin/switches on admin.sock.
// Switch changes have no idempotency key in v1, so post-dial transport errors return ErrOutcomeUnknown.
func (a *Admin) SetSwitch(ctx context.Context, req contractv1.SwitchSet) (contractv1.SwitchRecord, error) {
	raw, err := marshalAndValidate("switch-set.schema.json", req)
	if err != nil {
		return contractv1.SwitchRecord{}, err
	}
	v, err := a.c.doJSON(ctx, http.MethodPost, "/v1/admin/switches", "", raw, "switch-record.schema.json", false)
	if err != nil {
		return contractv1.SwitchRecord{}, err
	}
	return *v.(*contractv1.SwitchRecord), nil
}

// Revoke calls POST /v1/admin/leases/{id}/revoke on admin.sock.
// Revoke has no replay receipt in v1, so post-dial transport errors return ErrOutcomeUnknown.
func (a *Admin) Revoke(ctx context.Context, id uuid.UUID, req contractv1.RevokeRequest) (contractv1.LeaseView, error) {
	raw, err := marshalAndValidate("revoke-request.schema.json", req)
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	v, err := a.c.doJSON(ctx, http.MethodPost, "/v1/admin/leases/"+id.String()+"/revoke", "", raw, "lease.schema.json", false)
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	return *v.(*contractv1.LeaseView), nil
}
