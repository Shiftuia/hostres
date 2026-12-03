package cli

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/clock"
	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/internal/livewait"
)

func TestCheckInherited(t *testing.T) {
	env := []string{
		"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001",
		"HOSTRES_CPU=4",
		"HOSTRES_MEM_MIB=2048",
		"HOSTRES_GPU=none",
	}
	inPlace, code := CheckInherited(env, contractv1.LeaseRequest{
		RequestID: "r1",
		Class:     contractv1.ClassWork,
		CPUTokens: 2,
		MemMiB:    1024,
		GPU:       contractv1.GPUNone,
	})
	if !inPlace || code != 0 {
		t.Fatalf("covered request: inPlace=%v code=%d, want true, 0", inPlace, code)
	}
	inPlace, code = CheckInherited(env, contractv1.LeaseRequest{
		RequestID: "r2",
		Class:     contractv1.ClassWork,
		CPUTokens: 2,
		MemMiB:    1024,
		GPU:       contractv1.GPUExclusive,
	})
	if inPlace || code != ExitRejected {
		t.Fatalf("uncovered request: inPlace=%v code=%d, want false, %d", inPlace, code, ExitRejected)
	}
	inPlace, code = CheckInherited(nil, contractv1.LeaseRequest{
		RequestID: "r3",
		Class:     contractv1.ClassWork,
		CPUTokens: 2,
		GPU:       contractv1.GPUNone,
	})
	if inPlace || code != 0 {
		t.Fatalf("no inherited lease: inPlace=%v code=%d, want false, 0", inPlace, code)
	}
}

// R6-18: Malformed or duplicated HOSTRES_LEASE / resource fields must exit 2 with a message,
// never be treated as absent or trimmed inconsistently.
func TestR6_18_MalformedAndDuplicateInheritance(t *testing.T) {
	req := contractv1.LeaseRequest{
		RequestID: "r1",
		Class:     contractv1.ClassWork,
		CPUTokens: 1,
		MemMiB:    512,
		GPU:       contractv1.GPUNone,
	}
	cases := []struct {
		name string
		env  []string
	}{
		{"invalid uuid", []string{"HOSTRES_LEASE=not-a-uuid", "HOSTRES_CPU=4", "HOSTRES_MEM_MIB=2048", "HOSTRES_GPU=none"}},
		{"whitespace around uuid", []string{"HOSTRES_LEASE= 0193a5c0-0000-7000-8000-000000000001 ", "HOSTRES_CPU=4", "HOSTRES_MEM_MIB=2048", "HOSTRES_GPU=none"}},
		{"empty lease key", []string{"HOSTRES_LEASE=", "HOSTRES_CPU=4", "HOSTRES_MEM_MIB=2048", "HOSTRES_GPU=none"}},
		{"missing cpu", []string{"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001", "HOSTRES_MEM_MIB=2048", "HOSTRES_GPU=none"}},
		{"bad mem", []string{"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001", "HOSTRES_CPU=4", "HOSTRES_MEM_MIB=oops", "HOSTRES_GPU=none"}},
		{"bad gpu", []string{"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001", "HOSTRES_CPU=4", "HOSTRES_MEM_MIB=2048", "HOSTRES_GPU=shared"}},
		{"duplicate lease", []string{
			"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001",
			"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000002",
			"HOSTRES_CPU=4", "HOSTRES_MEM_MIB=2048", "HOSTRES_GPU=none",
		}},
	}
	for _, tc := range cases {
		t.Run("CheckInherited/"+tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			inPlace, code, err := CheckInheritedErr(tc.env, req, &stderr)
			if inPlace || code != ExitUsage || err == nil || stderr.Len() == 0 {
				t.Fatalf("CheckInheritedErr = (%v, %d, %v, stderr=%q), want (false, %d, non-nil err, non-empty stderr)", inPlace, code, err, stderr.String(), ExitUsage)
			}
		})
	}

	// Exec must also reject untrimmed or duplicated HOSTRES_LEASE with exit 2 and stderr output.
	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"untrimmed lease", []string{"HOSTRES_LEASE= 0193a5c0-0000-7000-8000-000000000001 ", "HOSTRES_ENDPOINT=unix:///nonexistent"}},
		{"duplicate lease", []string{
			"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001",
			"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000002",
			"HOSTRES_ENDPOINT=unix:///nonexistent",
		}},
		{"duplicate endpoint", []string{
			"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001",
			"HOSTRES_ENDPOINT=unix:///a",
			"HOSTRES_ENDPOINT=unix:///b",
		}},
	} {
		t.Run("Exec/"+tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := Exec(context.Background(), ExecOptions{
				Args:   []string{"--", "/bin/true"},
				Env:    tc.env,
				Stderr: &stderr,
			})
			if code != ExitUsage {
				t.Fatalf("Exec exit = %d, want %d; stderr=%q", code, ExitUsage, stderr.String())
			}
			if stderr.Len() == 0 {
				t.Fatal("expected diagnostic message on stderr")
			}
		})
	}
}

type fakeClock struct {
	mu       sync.Mutex
	boot     time.Duration
	wall     time.Time
	timers   []*fakeTimer
	timerSig chan struct{}
}

type fakeTimer struct {
	clk      *fakeClock
	deadline time.Duration
	ch       chan struct{}
	stopped  bool
	closed   bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{
		boot:     100 * time.Second,
		wall:     time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC),
		timerSig: make(chan struct{}, 64),
	}
}

func (c *fakeClock) Boot() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.boot
}

func (c *fakeClock) Wall() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *fakeClock) TimerAt(boot time.Duration) clock.Timer {
	c.mu.Lock()
	ft := &fakeTimer{clk: c, deadline: boot, ch: make(chan struct{})}
	if boot <= c.boot {
		ft.closed = true
		close(ft.ch)
	} else {
		c.timers = append(c.timers, ft)
	}
	c.mu.Unlock()
	select {
	case c.timerSig <- struct{}{}:
	default:
	}
	return ft
}

func (c *fakeClock) AdvanceNext() bool {
	c.mu.Lock()
	var earliest time.Duration
	found := false
	for _, ft := range c.timers {
		if ft.stopped || ft.closed {
			continue
		}
		if !found || ft.deadline < earliest {
			earliest = ft.deadline
			found = true
		}
	}
	if !found {
		c.mu.Unlock()
		return false
	}
	if earliest > c.boot {
		d := earliest - c.boot
		c.boot = earliest
		c.wall = c.wall.Add(d)
	}
	var keep []*fakeTimer
	for _, ft := range c.timers {
		if ft.stopped || ft.closed {
			continue
		}
		if ft.deadline <= c.boot {
			ft.closed = true
			close(ft.ch)
			continue
		}
		keep = append(keep, ft)
	}
	c.timers = keep
	c.mu.Unlock()
	return true
}

func (ft *fakeTimer) C() <-chan struct{} { return ft.ch }
func (ft *fakeTimer) Stop() {
	ft.clk.mu.Lock()
	ft.stopped = true
	ft.clk.mu.Unlock()
}

func shortSock(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "hrcli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}

// R6-19: hostres exec on an accepted unix socket that sends no response headers must hit its
// confirm boot-clock deadline and exit 69 (ExitUnavailable), never hang indefinitely.
func TestR6_19_ExecConfirmDeadlineExits69(t *testing.T) {
	sock := shortSock(t, "silent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	accepted := make(chan struct{}, 16)
	var connsMu sync.Mutex
	var conns []net.Conn
	defer func() {
		connsMu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		connsMu.Unlock()
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			conns = append(conns, c)
			connsMu.Unlock()
			select {
			case accepted <- struct{}{}:
			default:
			}
		}
	}()

	clk := newFakeClock()
	var stderr bytes.Buffer
	codeCh := make(chan int, 1)
	go func() {
		codeCh <- Exec(context.Background(), ExecOptions{
			Args: []string{"--", "/bin/true"},
			Env: []string{
				"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001",
				"HOSTRES_ENDPOINT=unix://" + sock,
			},
			Clock:  clk,
			Stderr: &stderr,
			Exec: func([]string, []string) error {
				t.Error("payload must not run when confirm times out")
				return nil
			},
		})
	}()

	// Wait for the first connection to be accepted, then step the fake clock until Exec exits.
	select {
	case <-accepted:
	case <-livewait.After():
		t.Fatal("timed out waiting for client dial")
	}

	deadline := livewait.After()
	for {
		select {
		case code := <-codeCh:
			if code != ExitUnavailable {
				t.Fatalf("Exec exit = %d, want %d (ExitUnavailable); stderr=%q", code, ExitUnavailable, stderr.String())
			}
			return
		case <-clk.timerSig:
			clk.AdvanceNext()
		case <-deadline:
			t.Fatal("Exec hung on silent accepted socket")
		default:
			if !clk.AdvanceNext() {
				time.Sleep(5 * time.Millisecond)
			}
		}
	}
}

// R6-24: Pre-exec failures (missing binary or exec error after confirm) exit 2 (ExitUsage), not 126/127.
func TestR6_24_PreExecFailureExits2(t *testing.T) {
	sock := shortSock(t, "ok.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"lease_id":"0193a5c0-0000-7000-8000-000000000001",
				"seq":1,
				"host_id":"testhost",
				"session_id":"0193a5c0-0000-7000-8000-000000000002",
				"tenant":"client-a",
				"session_holder":"h",
				"class":"work",
				"state":"granted",
				"rev":1,
				"request":{"request_id":"req-1","class":"work","cpu_tokens":1,"mem_mib":0,"gpu":"none"},
				"enqueued_at":"2026-11-27T10:00:00.000Z",
				"granted_at":"2026-11-27T10:00:00.000Z",
				"confirmed_at":"2026-11-27T10:00:00.000Z",
				"waited_ms":0,
				"wait_ms_by_reason":{},
				"grant":{
					"mode":"slots",
					"slice":null,
					"cpu_weight":null,
					"mem_high_mib":null,
					"mem_max_mib":null,
					"threads":1,
					"env":{
						"HOSTRES_LEASE":"0193a5c0-0000-7000-8000-000000000001",
						"HOSTRES_CPU":"1",
						"HOSTRES_MEM_MIB":"0",
						"HOSTRES_GPU":"none",
						"HOSTRES_ENDPOINT":"unix://` + sock + `",
						"OMP_NUM_THREADS":"1",
						"OPENBLAS_NUM_THREADS":"1",
						"MKL_NUM_THREADS":"1",
						"NUMEXPR_MAX_THREADS":"1"
					}
				}
			}`))
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	env := []string{
		"HOSTRES_LEASE=0193a5c0-0000-7000-8000-000000000001",
		"HOSTRES_ENDPOINT=unix://" + sock,
	}

	// Missing executable in PATH/absolute path -> exit 2.
	var stderr1 bytes.Buffer
	code1 := Exec(context.Background(), ExecOptions{
		Args:   []string{"--", "/definitely/does/not/exist/hostres-test-bin"},
		Env:    env,
		Stderr: &stderr1,
	})
	if code1 != ExitUsage {
		t.Fatalf("missing binary exit = %d, want %d; stderr=%q", code1, ExitUsage, stderr1.String())
	}

	// Non-executable / exec seam failure -> exit 2.
	var stderr2 bytes.Buffer
	code2 := Exec(context.Background(), ExecOptions{
		Args:   []string{"--", "/bin/true"},
		Env:    env,
		Stderr: &stderr2,
		Exec: func([]string, []string) error {
			return errors.New("permission denied")
		},
	})
	if code2 != ExitUsage {
		t.Fatalf("exec error exit = %d, want %d; stderr=%q", code2, ExitUsage, stderr2.String())
	}
	if !strings.Contains(stderr2.String(), "permission denied") {
		t.Fatalf("stderr = %q, want error detail", stderr2.String())
	}
}
