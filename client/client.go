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
	"time"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
)

const (
	contractHeader = "Hostres-Contract"
	contractValue  = "1.0"
)

// RetryPolicy configures connect-failure and 503 daemon_recovering retries (docs/client-integration.md §0).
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
type Options struct {
	Endpoint string
	Clock    clock.Clock
	HTTP     *http.Client
	Retry    RetryPolicy
}

// Cursor identifies a position in the hostres event stream (ADR-0001 §14).
type Cursor struct {
	Instance uuid.UUID
	Seq      int64
}

// Client talks to hostres.sock.
type Client struct {
	baseURL string
	http    *http.Client
	clk     clock.Clock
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

	hc := opts.HTTP
	baseURL := "http://hostres"
	if sockPath, ok := strings.CutPrefix(ep, "unix://"); ok {
		if sockPath == "" {
			return nil, errors.New("client: empty unix socket path")
		}
		if hc == nil {
			hc = &http.Client{
				Transport: &http.Transport{
					DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
						var d net.Dialer
						return d.DialContext(ctx, "unix", sockPath)
					},
					DisableKeepAlives: true,
				},
			}
		}
	} else {
		return nil, fmt.Errorf("client: unsupported endpoint scheme %q (expected unix://)", ep)
	}

	return &Client{
		baseURL: baseURL,
		http:    hc,
		clk:     clk,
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

func (c *Client) doRaw(ctx context.Context, method, path, secret string, body []byte, accept string) (*http.Response, error) {
	connectAttempts := 0
	var recoverStarted bool
	var recoverStart time.Duration

	for {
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

		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if connectAttempts >= len(c.retry.ConnectBackoff) {
				return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
			}
			backoff := c.retry.ConnectBackoff[connectAttempts]
			connectAttempts++
			if werr := c.waitBoot(ctx, backoff); werr != nil {
				return nil, werr
			}
			if connectAttempts >= len(c.retry.ConnectBackoff) {
				return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
			}
			continue
		}

		if resp.StatusCode == http.StatusServiceUnavailable {
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			apiErr := decodeAPIError(resp.StatusCode, raw)
			if apiErr.Code != contractv1.ErrorCodeDaemonRecovering {
				return nil, apiErr
			}
			now := c.clk.Boot()
			if !recoverStarted {
				recoverStarted = true
				recoverStart = now
			}
			elapsed := now - recoverStart
			if elapsed >= c.retry.RecoverMaxWait {
				return nil, fmt.Errorf("%w: %v", ErrUnavailable, apiErr)
			}
			retryAfter := time.Duration(max(1, apiErr.RetryAfterS)) * time.Second
			remaining := c.retry.RecoverMaxWait - elapsed
			if retryAfter > remaining {
				retryAfter = remaining
			}
			if werr := c.waitBoot(ctx, retryAfter); werr != nil {
				return nil, werr
			}
			continue
		}

		return resp, nil
	}
}

func (c *Client) doJSON(ctx context.Context, method, path, secret string, body []byte, respSchema string) (any, error) {
	resp, err := c.doRaw(ctx, method, path, secret, body, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, decodeAPIError(resp.StatusCode, raw)
	}
	if respSchema == "" {
		return raw, nil
	}
	return contractv1.Decode(respSchema, raw)
}

// OpenSession opens a new session with the daemon.
func (c *Client) OpenSession(ctx context.Context, req contractv1.SessionOpen) (*Session, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	v, err := c.doJSON(ctx, http.MethodPost, "/v1/sessions", "", raw, "session.schema.json")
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
	return &Session{
		c:      c,
		id:     id,
		secret: secret,
		ttlS:   sv.TTLS,
	}, nil
}

// ResumeSession resumes a stored session via heartbeat (ADR-0001 §2, H-7).
func (c *Client) ResumeSession(ctx context.Context, id uuid.UUID, secret string) (*Session, error) {
	_, err := c.doJSON(ctx, http.MethodPost, "/v1/sessions/"+id.String()+"/heartbeat", secret, []byte("{}"), "heartbeat-response.schema.json")
	if err != nil {
		return nil, err
	}
	return &Session{
		c:      c,
		id:     id,
		secret: secret,
		ttlS:   60,
	}, nil
}

// Status fetches GET /v1/status.
func (c *Client) Status(ctx context.Context) (contractv1.Status, error) {
	v, err := c.doJSON(ctx, http.MethodGet, "/v1/status", "", nil, "status.schema.json")
	if err != nil {
		return contractv1.Status{}, err
	}
	return *v.(*contractv1.Status), nil
}

// Metrics fetches GET /v1/metrics.
func (c *Client) Metrics(ctx context.Context) (contractv1.Metrics, error) {
	v, err := c.doJSON(ctx, http.MethodGet, "/v1/metrics", "", nil, "metrics.schema.json")
	if err != nil {
		return contractv1.Metrics{}, err
	}
	return *v.(*contractv1.Metrics), nil
}

// Health fetches GET /v1/health.
func (c *Client) Health(ctx context.Context) (contractv1.Health, error) {
	v, err := c.doJSON(ctx, http.MethodGet, "/v1/health", "", nil, "health.schema.json")
	if err != nil {
		return contractv1.Health{}, err
	}
	return *v.(*contractv1.Health), nil
}

// Confirm calls POST /v1/leases/{id}/confirm (used by hostres exec, ADR-0001 §7.2).
func (c *Client) Confirm(ctx context.Context, id uuid.UUID) (contractv1.LeaseView, error) {
	v, err := c.doJSON(ctx, http.MethodPost, "/v1/leases/"+id.String()+"/confirm", "", nil, "lease.schema.json")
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
	v, err := r.c.doJSON(ctx, http.MethodGet, "/v1/leases/"+id.String(), r.secret, nil, "lease.schema.json")
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	return *v.(*contractv1.LeaseView), nil
}

// ByRequest reads GET /v1/sessions/{sid}/lease?request_id=K (ADR-0001 §2, V-4).
func (r *Reader) ByRequest(ctx context.Context, requestID string) (contractv1.LeaseView, error) {
	path := "/v1/sessions/" + r.sid.String() + "/lease?request_id=" + url.QueryEscape(requestID)
	v, err := r.c.doJSON(ctx, http.MethodGet, path, r.secret, nil, "lease.schema.json")
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	return *v.(*contractv1.LeaseView), nil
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
		resp, err := c.doRaw(ctx, http.MethodGet, path, "", nil, "text/event-stream")
		if err != nil {
			if ctx.Err() == nil {
				errs <- err
			}
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw, _ := io.ReadAll(resp.Body)
			errs <- decodeAPIError(resp.StatusCode, raw)
			return
		}

		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<16), 1<<20)
		var data []string
		for sc.Scan() {
			line := strings.TrimSuffix(sc.Text(), "\r")
			if line == "" {
				if len(data) == 0 {
					continue
				}
				raw := []byte(strings.Join(data, "\n"))
				data = nil
				val, err := contractv1.Decode("event.schema.json", raw)
				if err != nil {
					errs <- err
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
				data = append(data, val)
			}
		}
		if err := sc.Err(); err != nil && ctx.Err() == nil {
			errs <- err
		}
	}()

	return evs, errs
}

// SetSwitch calls POST /v1/admin/switches on admin.sock.
func (a *Admin) SetSwitch(ctx context.Context, req contractv1.SwitchSet) (contractv1.SwitchRecord, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return contractv1.SwitchRecord{}, err
	}
	v, err := a.c.doJSON(ctx, http.MethodPost, "/v1/admin/switches", "", raw, "switch-record.schema.json")
	if err != nil {
		return contractv1.SwitchRecord{}, err
	}
	return *v.(*contractv1.SwitchRecord), nil
}

// Revoke calls POST /v1/admin/leases/{id}/revoke on admin.sock.
func (a *Admin) Revoke(ctx context.Context, id uuid.UUID, req contractv1.RevokeRequest) (contractv1.LeaseView, error) {
	raw, err := json.Marshal(req)
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	v, err := a.c.doJSON(ctx, http.MethodPost, "/v1/admin/leases/"+id.String()+"/revoke", "", raw, "lease.schema.json")
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	return *v.(*contractv1.LeaseView), nil
}
