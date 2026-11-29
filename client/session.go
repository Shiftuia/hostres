package client

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/Shiftuia/hostres/contractv1"
)

// Session is an active hostres client session.
type Session struct {
	c      *Client
	id     uuid.UUID
	secret string
	ttlS   atomic.Int64
}

// ID returns the session UUID.
func (s *Session) ID() uuid.UUID { return s.id }

// Secret returns the session bearer secret.
func (s *Session) Secret() string { return s.secret }

// TTL returns the session TTL in seconds used for heartbeat scheduling.
func (s *Session) TTL() int { return int(s.ttlS.Load()) }

func (s *Session) setTTL(ttl int) {
	if ttl < minSessionTTLS {
		ttl = minSessionTTLS
	}
	if ttl > maxSessionTTLS {
		ttl = maxSessionTTLS
	}
	s.ttlS.Store(int64(ttl))
}

// Submit submits req (validating outbound bytes and replaying the exact bytes on retry) and returns the resulting Lease.
func (s *Session) Submit(ctx context.Context, req contractv1.LeaseRequest) (*Lease, error) {
	raw, err := marshalAndValidate("lease-request.schema.json", req)
	if err != nil {
		return nil, err
	}
	v, err := s.c.doJSON(ctx, http.MethodPost, "/v1/leases", s.secret, raw, "lease.schema.json", true)
	if err != nil {
		return nil, err
	}
	lv := *v.(*contractv1.LeaseView)
	id, err := uuid.Parse(string(lv.LeaseID))
	if err != nil {
		return nil, fmt.Errorf("client: invalid lease_id %q: %w", lv.LeaseID, err)
	}
	return &Lease{
		c:         s.c,
		sessionID: s.id,
		secret:    s.secret,
		id:        id,
		seq:       int64(lv.Seq),
		view:      lv,
	}, nil
}

// Acquire submits req and waits until the lease is granted (or fails).
func (s *Session) Acquire(ctx context.Context, req contractv1.LeaseRequest) (*Lease, error) {
	l, err := s.Submit(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := l.Wait(ctx); err != nil {
		return nil, err
	}
	return l, nil
}

// Cancel cancels a request by replaying the stored request bytes and releasing with outcome=abandoned (X-2).
func (s *Session) Cancel(ctx context.Context, req contractv1.LeaseRequest) (contractv1.ReleaseReceipt, error) {
	l, err := s.Submit(ctx, req)
	if err != nil {
		return contractv1.ReleaseReceipt{}, err
	}
	return l.Release(ctx, contractv1.OutcomeAbandoned)
}

// Run heartbeats the session every ttl_s/3 on the client's Clock until ctx ends or the session ends.
func (s *Session) Run(ctx context.Context) error {
	reqBytes, err := marshalAndValidate("heartbeat-request.schema.json", contractv1.HeartbeatRequest{})
	if err != nil {
		return err
	}
	for {
		interval := time.Duration(max(1, s.TTL()/3)) * time.Second
		if err := s.c.waitBoot(ctx, interval); err != nil {
			return err
		}
		v, err := s.c.doJSON(ctx, http.MethodPost, "/v1/sessions/"+s.id.String()+"/heartbeat", s.secret, reqBytes, "heartbeat-response.schema.json", true)
		if err != nil {
			return err
		}
		s.setTTL(v.(*contractv1.HeartbeatResponse).TTLS)
	}
}

// Close ends the session cleanly with the given outcome.
func (s *Session) Close(ctx context.Context, outcome contractv1.Outcome) error {
	raw, err := marshalAndValidate("session-close.schema.json", contractv1.SessionClose{Outcome: outcome})
	if err != nil {
		return err
	}
	_, err = s.c.doJSON(ctx, http.MethodPost, "/v1/sessions/"+s.id.String()+"/close", s.secret, raw, "session.schema.json", true)
	return err
}

// Lease represents a hostres lease handle.
type Lease struct {
	c         *Client
	sessionID uuid.UUID
	secret    string
	id        uuid.UUID
	seq       int64

	mu   sync.Mutex
	view contractv1.LeaseView
}

// ID returns the lease UUID.
func (l *Lease) ID() uuid.UUID { return l.id }

// Seq returns the lease's fencing seq.
func (l *Lease) Seq() int64 { return l.seq }

// View returns the last observed LeaseView.
func (l *Lease) View() contractv1.LeaseView {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.view
}

func (l *Lease) setView(v contractv1.LeaseView) {
	l.mu.Lock()
	l.view = v
	l.mu.Unlock()
}

// Env returns KEY=VALUE entries from grant.env, or nil if not granted.
func (l *Lease) Env() []string {
	v := l.View()
	if v.Grant == nil {
		return nil
	}
	ge := v.Grant.Env
	env := []string{
		"HOSTRES_LEASE=" + string(ge.HOSTRESLEASE),
		"HOSTRES_CPU=" + ge.HOSTRESCPU,
		"HOSTRES_MEM_MIB=" + ge.HOSTRESMEMMiB,
		"HOSTRES_GPU=" + string(ge.HOSTRESGPU),
		"HOSTRES_ENDPOINT=" + string(ge.HOSTRESENDPOINT),
		"OMP_NUM_THREADS=" + ge.OMPNUMTHREADS,
		"OPENBLAS_NUM_THREADS=" + ge.OPENBLASNUMTHREADS,
		"MKL_NUM_THREADS=" + ge.MKLNUMTHREADS,
		"NUMEXPR_MAX_THREADS=" + ge.NUMEXPRMAXTHREADS,
	}
	if ge.HOSTRESSLICE != nil {
		env = append(env, "HOSTRES_SLICE="+string(*ge.HOSTRESSLICE))
	}
	return env
}

func (l *Lease) longPoll(ctx context.Context, sinceRev int) (contractv1.LeaseView, error) {
	waitS := 60
	if l.c.timeout > 0 {
		if ws := int(l.c.timeout / time.Second); ws <= waitS {
			waitS = max(0, ws-1)
		}
	}
	path := fmt.Sprintf("/v1/leases/%s?wait_s=%d&since_rev=%d", l.id.String(), waitS, sinceRev)
	v, err := l.c.doJSONWithWait(ctx, http.MethodGet, path, l.secret, nil, "lease.schema.json", true, waitS)
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	return *v.(*contractv1.LeaseView), nil
}

// Refresh reads the current lease view without waiting and stores it.
func (l *Lease) Refresh(ctx context.Context) (contractv1.LeaseView, error) {
	path := fmt.Sprintf("/v1/leases/%s", l.id.String())
	v, err := l.c.doJSON(ctx, http.MethodGet, path, l.secret, nil, "lease.schema.json", true)
	if err != nil {
		return contractv1.LeaseView{}, err
	}
	view := *v.(*contractv1.LeaseView)
	l.setView(view)
	return view, nil
}

// Wait long-polls until the lease is granted or ends in a terminal state.
func (l *Lease) Wait(ctx context.Context) error {
	for {
		v := l.View()
		switch v.State {
		case contractv1.LeaseStateGranted:
			return nil
		case contractv1.LeaseStateTimedOut:
			return fmt.Errorf("%w: lease %s", ErrWaitTimeout, l.id)
		case contractv1.LeaseStateQueued:
			next, err := l.longPoll(ctx, v.Rev)
			if err != nil {
				return err
			}
			l.setView(next)
		default:
			var er contractv1.EndReason
			if v.EndReason != nil {
				er = *v.EndReason
			}
			return &Error{
				Code:       tombstoneCode(v.State),
				Message:    "lease ended: " + string(v.State),
				LeaseID:    l.id,
				LeaseState: v.State,
				EndReason:  er,
			}
		}
	}
}

// Watch long-polls rev updates and sends each updated LeaseView until ctx ends or the lease is terminal.
func (l *Lease) Watch(ctx context.Context) <-chan contractv1.LeaseView {
	ch := make(chan contractv1.LeaseView, 8)
	go func() {
		defer close(ch)
		v := l.View()
		for {
			if isTerminalState(v.State) {
				return
			}
			next, err := l.longPoll(ctx, v.Rev)
			if err != nil {
				return
			}
			if next.Rev > v.Rev {
				l.setView(next)
				select {
				case ch <- next:
				case <-ctx.Done():
					return
				}
			}
			v = next
		}
	}()
	return ch
}

// Release releases a granted lease or cancels a queued lease.
func (l *Lease) Release(ctx context.Context, outcome contractv1.Outcome) (contractv1.ReleaseReceipt, error) {
	raw, err := marshalAndValidate("release-request.schema.json", contractv1.ReleaseRequest{Outcome: outcome})
	if err != nil {
		return contractv1.ReleaseReceipt{}, err
	}
	v, err := l.c.doJSON(ctx, http.MethodPost, "/v1/leases/"+l.id.String()+"/release", l.secret, raw, "release-receipt.schema.json", true)
	if err != nil {
		return contractv1.ReleaseReceipt{}, err
	}
	return *v.(*contractv1.ReleaseReceipt), nil
}

// FinalUsage returns the terminal UsageSummary of a granted lease, long-polling until terminal if needed.
func (l *Lease) FinalUsage(ctx context.Context) (contractv1.UsageSummary, error) {
	v := l.View()
	if v.Usage != nil {
		return *v.Usage, nil
	}
	v, err := l.c.Reader(l.sessionID, l.secret).Lease(ctx, l.id)
	if err != nil {
		return contractv1.UsageSummary{}, err
	}
	l.setView(v)
	for {
		if v.Usage != nil {
			return *v.Usage, nil
		}
		if isTerminalState(v.State) {
			return contractv1.UsageSummary{}, fmt.Errorf("hostres: lease %s ended %s without usage", l.id, v.State)
		}
		v, err = l.longPoll(ctx, v.Rev)
		if err != nil {
			return contractv1.UsageSummary{}, err
		}
		l.setView(v)
	}
}

func isTerminalState(st contractv1.LeaseState) bool {
	switch st {
	case contractv1.LeaseStateReleased, contractv1.LeaseStateExpired, contractv1.LeaseStateCancelled,
		contractv1.LeaseStateTimedOut, contractv1.LeaseStateRejected, contractv1.LeaseStateRevoked:
		return true
	default:
		return false
	}
}

func tombstoneCode(st contractv1.LeaseState) contractv1.ErrorCode {
	switch st {
	case contractv1.LeaseStateReleased:
		return contractv1.ErrorCodeLeaseReleased
	case contractv1.LeaseStateExpired:
		return contractv1.ErrorCodeLeaseExpired
	case contractv1.LeaseStateCancelled:
		return contractv1.ErrorCodeLeaseCancelled
	case contractv1.LeaseStateTimedOut:
		return contractv1.ErrorCodeLeaseTimedOut
	case contractv1.LeaseStateRevoked:
		return contractv1.ErrorCodeLeaseRevoked
	case contractv1.LeaseStateRejected:
		return contractv1.ErrorCodeLeaseRejected
	default:
		return contractv1.ErrorCodeInvalidTransition
	}
}

// InheritedLease describes a lease inherited via HOSTRES_* environment variables (docs/ARCHITECTURE.md §3).
type InheritedLease struct {
	LeaseID uuid.UUID
	CPU     int
	MemMiB  int
	GPU     contractv1.GPU
	Slice   string
}

// Inherited parses HOSTRES_* from the process environment.
func Inherited() (InheritedLease, bool) {
	rawID := os.Getenv("HOSTRES_LEASE")
	if rawID == "" {
		return InheritedLease{}, false
	}
	id, err := uuid.Parse(rawID)
	if err != nil {
		return InheritedLease{}, false
	}
	cpu, err := strconv.Atoi(os.Getenv("HOSTRES_CPU"))
	if err != nil || cpu < 0 {
		return InheritedLease{}, false
	}
	mem, err := strconv.Atoi(os.Getenv("HOSTRES_MEM_MIB"))
	if err != nil || mem < 0 {
		return InheritedLease{}, false
	}
	gpu := contractv1.GPU(os.Getenv("HOSTRES_GPU"))
	if gpu != contractv1.GPUNone && gpu != contractv1.GPUExclusive {
		return InheritedLease{}, false
	}
	return InheritedLease{
		LeaseID: id,
		CPU:     cpu,
		MemMiB:  mem,
		GPU:     gpu,
		Slice:   os.Getenv("HOSTRES_SLICE"),
	}, true
}

// Covers reports whether the inherited lease covers all resources requested by req (X-4, G-11).
func (i InheritedLease) Covers(req contractv1.LeaseRequest) bool {
	if req.CPUTokens > i.CPU {
		return false
	}
	if req.MemMiB > i.MemMiB {
		return false
	}
	if req.GPU == contractv1.GPUExclusive && i.GPU != contractv1.GPUExclusive {
		return false
	}
	return true
}
