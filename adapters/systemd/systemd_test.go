//go:build linux

package systemd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	sddbus "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"

	"github.com/Shiftuia/hostres/daemon"
	"github.com/Shiftuia/hostres/internal/livewait"
)

func TestWrapDBusErrorUnitExists(t *testing.T) {
	err := wrapDBusError(godbus.Error{Name: errNameUnitExists, Body: []any{"exists"}})
	if !errors.Is(err, daemon.ErrUnitExists) {
		t.Fatalf("wrapDBusError(UnitExists) = %v, want errors.Is(daemon.ErrUnitExists)", err)
	}
	other := wrapDBusError(godbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"})
	if errors.Is(other, daemon.ErrUnitExists) {
		t.Fatalf("NoSuchUnit matched ErrUnitExists")
	}
	if wrapDBusError(nil) != nil {
		t.Fatal("wrapDBusError(nil) != nil")
	}
}

// R6-8: Disconnected/closed D-Bus transport errors map to daemon.ErrManagerDisconnected (crash-only).
func TestR6_8_DisconnectMapsToErrManagerDisconnected(t *testing.T) {
	c := &Conn{}
	cases := []error{
		godbus.ErrClosed,
		net.ErrClosed,
		io.EOF,
		syscall.EPIPE,
		godbus.Error{Name: "org.freedesktop.DBus.Error.Disconnected", Body: []any{"bye"}},
	}
	for _, tc := range cases {
		wrapped := c.wrapCallErr(tc)
		if !errors.Is(wrapped, daemon.ErrManagerDisconnected) {
			t.Errorf("wrapCallErr(%v) = %v, want errors.Is(ErrManagerDisconnected)", tc, wrapped)
		}
	}

	// Calls on a disconnected Conn immediately return ErrManagerDisconnected without attempting reconnect.
	if _, err := c.ListUnits(context.Background()); !errors.Is(err, daemon.ErrManagerDisconnected) {
		t.Errorf("ListUnits on disconnected Conn = %v, want ErrManagerDisconnected", err)
	}
	if _, err := c.GetUnitProperties(context.Background(), "res.slice"); !errors.Is(err, daemon.ErrManagerDisconnected) {
		t.Errorf("GetUnitProperties on disconnected Conn = %v, want ErrManagerDisconnected", err)
	}
	if err := c.KillUnit(context.Background(), "hr-client.service", "all", int32(syscall.SIGKILL)); !errors.Is(err, daemon.ErrManagerDisconnected) {
		t.Errorf("KillUnit on disconnected Conn = %v, want ErrManagerDisconnected", err)
	}

	// Normal transient/domain errors must NOT trigger crash-only disconnect.
	for _, tc := range []error{
		godbus.Error{Name: errNameUnitExists},
		godbus.Error{Name: "org.freedesktop.systemd1.NoSuchUnit"},
		godbus.Error{Name: "org.freedesktop.DBus.Error.NoReply"},
	} {
		wrapped := c.wrapCallErr(tc)
		if errors.Is(wrapped, daemon.ErrManagerDisconnected) {
			t.Errorf("wrapCallErr(%v) unexpectedly matched ErrManagerDisconnected", tc)
		}
	}
}

// mockDBusServer runs a minimal in-process D-Bus wire server over net.Pipe so we can test
// adapters/systemd.Conn + go-systemd + godbus context cancellation semantics end to end.
type mockDBusServer struct {
	mu         sync.Mutex
	calls      int
	nextSerial atomic.Uint32
	onMethod   func(member string, body []any) (replyBody []any, hold bool)
	conns      []net.Conn
	calledCh   chan string
	closedCh   chan struct{}
	closeOnce  sync.Once
}

func newMockDBusServer(t *testing.T, onMethod func(member string, body []any) ([]any, bool)) *Conn {
	t.Helper()
	srv := &mockDBusServer{
		onMethod: onMethod,
		calledCh: make(chan string, 32),
		closedCh: make(chan struct{}),
	}
	srv.nextSerial.Store(1)

	dial := func() (*godbus.Conn, error) {
		clientEnd, serverEnd := net.Pipe()
		srv.mu.Lock()
		srv.conns = append(srv.conns, serverEnd)
		srv.mu.Unlock()
		go srv.serve(serverEnd)

		c, err := godbus.NewConn(clientEnd)
		if err != nil {
			_ = clientEnd.Close()
			return nil, err
		}
		if err := c.Auth([]godbus.Auth{godbus.AuthAnonymous()}); err != nil {
			_ = c.Close()
			return nil, err
		}
		if err := c.Hello(); err != nil {
			_ = c.Close()
			return nil, err
		}
		return c, nil
	}

	sdConn, err := sddbus.NewConnection(dial)
	if err != nil {
		t.Fatalf("sddbus.NewConnection: %v", err)
	}
	c := &Conn{conn: sdConn}
	t.Cleanup(func() {
		srv.closeOnce.Do(func() { close(srv.closedCh) })
		c.Close()
		srv.mu.Lock()
		for _, nc := range srv.conns {
			_ = nc.Close()
		}
		srv.mu.Unlock()
	})
	return c
}

func (s *mockDBusServer) serve(nc net.Conn) {
	defer func() { _ = nc.Close() }()
	br := bufio.NewReader(nc)
	// Read leading NUL byte sent by godbus Auth.
	if _, err := br.ReadByte(); err != nil {
		return
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "AUTH":
			if _, err := io.WriteString(nc, "REJECTED ANONYMOUS\r\n"); err != nil {
				return
			}
		case strings.HasPrefix(trimmed, "AUTH ANONYMOUS"):
			if _, err := io.WriteString(nc, "OK 0123456789abcdef0123456789abcdef\r\n"); err != nil {
				return
			}
		case trimmed == "BEGIN":
			goto messages
		}
	}

messages:
	for {
		msg, err := godbus.DecodeMessage(br)
		if err != nil {
			return
		}
		if msg.Type != godbus.TypeMethodCall {
			continue
		}
		member, _ := msg.Headers[godbus.FieldMember].Value().(string)
		var replyBody []any
		switch member {
		case "Hello":
			replyBody = []any{":1.1"}
		case "AddMatch":
			replyBody = nil
		default:
			s.mu.Lock()
			s.calls++
			fn := s.onMethod
			s.mu.Unlock()
			select {
			case s.calledCh <- member:
			default:
			}
			if fn != nil {
				var hold bool
				replyBody, hold = fn(member, msg.Body)
				if hold {
					// Simulate a lost/silent D-Bus reply; keep connection open for subsequent calls.
					continue
				}
			}
		}

		reply := &godbus.Message{
			Type:  godbus.TypeMethodReply,
			Flags: 0,
			Headers: map[godbus.HeaderField]godbus.Variant{
				godbus.FieldReplySerial: godbus.MakeVariant(msg.Serial()),
				godbus.FieldDestination: godbus.MakeVariant(":1.1"),
			},
			Body: replyBody,
		}
		if len(replyBody) > 0 {
			reply.Headers[godbus.FieldSignature] = godbus.MakeVariant(godbus.SignatureOf(replyBody...))
		}
		var buf bytes.Buffer
		if err := reply.EncodeTo(&buf, binary.LittleEndian); err != nil {
			return
		}
		raw := buf.Bytes()
		binary.LittleEndian.PutUint32(raw[8:12], s.nextSerial.Add(1))
		if _, err := nc.Write(raw); err != nil {
			return
		}
	}
}

func TestSystemdAdapterHonoursCtx(t *testing.T) {
	t.Run("DialUser fails at once on already-ended ctx", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := DialUser(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("DialUser(canceled) = %v, want context.Canceled", err)
		}
	})

	t.Run("all methods fail at once on already-ended ctx without sending", func(t *testing.T) {
		var sawCall atomic.Int32
		c := newMockDBusServer(t, func(string, []any) ([]any, bool) {
			sawCall.Add(1)
			return nil, false
		})

		for _, tc := range []struct {
			name    string
			makeCtx func() (context.Context, context.CancelFunc)
			wantErr error
		}{
			{
				name: "canceled",
				makeCtx: func() (context.Context, context.CancelFunc) {
					ctx, cancel := context.WithCancel(context.Background())
					cancel()
					return ctx, cancel
				},
				wantErr: context.Canceled,
			},
			{
				name: "deadline_exceeded",
				makeCtx: func() (context.Context, context.CancelFunc) {
					return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				},
				wantErr: context.DeadlineExceeded,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := tc.makeCtx()
				defer cancel()

				if _, err := c.StartTransientUnit(ctx, "res-work-L1.slice", "replace", nil, make(chan string, 1)); !errors.Is(err, tc.wantErr) || errors.Is(err, daemon.ErrManagerDisconnected) {
					t.Errorf("StartTransientUnit = %v, want %v (not disconnected)", err, tc.wantErr)
				}
				if _, err := c.StopUnit(ctx, "res-work-L1.slice", "fail", make(chan string, 1)); !errors.Is(err, tc.wantErr) || errors.Is(err, daemon.ErrManagerDisconnected) {
					t.Errorf("StopUnit = %v, want %v (not disconnected)", err, tc.wantErr)
				}
				if err := c.SetUnitProperties(ctx, "res-work-L1.slice", true, daemon.UnitProperty{Name: "CPUWeight", Value: uint64(400)}); !errors.Is(err, tc.wantErr) || errors.Is(err, daemon.ErrManagerDisconnected) {
					t.Errorf("SetUnitProperties = %v, want %v (not disconnected)", err, tc.wantErr)
				}
				if _, err := c.GetUnitProperties(ctx, "res-work-L1.slice"); !errors.Is(err, tc.wantErr) || errors.Is(err, daemon.ErrManagerDisconnected) {
					t.Errorf("GetUnitProperties = %v, want %v (not disconnected)", err, tc.wantErr)
				}
				if _, err := c.ListUnits(ctx); !errors.Is(err, tc.wantErr) || errors.Is(err, daemon.ErrManagerDisconnected) {
					t.Errorf("ListUnits = %v, want %v (not disconnected)", err, tc.wantErr)
				}
				if err := c.KillUnit(ctx, "hr-client.service", "all", int32(syscall.SIGKILL)); !errors.Is(err, tc.wantErr) || errors.Is(err, daemon.ErrManagerDisconnected) {
					t.Errorf("KillUnit = %v, want %v (not disconnected)", err, tc.wantErr)
				}
				if got := sawCall.Load(); got != 0 {
					t.Errorf("server observed %d D-Bus calls for already-ended ctx, want 0", got)
				}
			})
		}
	})

	t.Run("mid-call ctx cancellation unblocks lost replies and keeps conn reusable", func(t *testing.T) {
		var holdAll atomic.Bool
		holdAll.Store(true)
		var holdSliceProps atomic.Bool

		c := newMockDBusServer(t, func(member string, body []any) ([]any, bool) {
			if holdAll.Load() {
				return nil, true
			}
			if member == "GetAll" && len(body) == 1 {
				iface, _ := body[0].(string)
				if iface == "" {
					return []any{map[string]godbus.Variant{
						"LoadState":   godbus.MakeVariant("loaded"),
						"ActiveState": godbus.MakeVariant("active"),
					}}, false
				}
				if iface == "org.freedesktop.systemd1.Slice" {
					if holdSliceProps.Load() {
						return nil, true
					}
					return []any{map[string]godbus.Variant{
						"CPUWeight": godbus.MakeVariant(uint64(400)),
					}}, false
				}
			}
			return nil, true
		})

		checkUnblocks := func(name string, call func(ctx context.Context) error) {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- call(ctx) }()
			select {
			case err := <-errCh:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%s = %v, want context.DeadlineExceeded", name, err)
				}
				if errors.Is(err, daemon.ErrManagerDisconnected) {
					t.Fatalf("%s wrongly treated timeout as ErrManagerDisconnected: %v", name, err)
				}
			case <-livewait.After():
				t.Fatalf("%s did not unblock on ctx expiry", name)
			}
		}

		checkUnblocks("StartTransientUnit", func(ctx context.Context) error {
			_, err := c.StartTransientUnit(ctx, "res-work-L1.slice", "replace", nil, make(chan string, 1))
			return err
		})
		checkUnblocks("StopUnit", func(ctx context.Context) error {
			_, err := c.StopUnit(ctx, "res-work-L1.slice", "fail", make(chan string, 1))
			return err
		})
		checkUnblocks("SetUnitProperties", func(ctx context.Context) error {
			return c.SetUnitProperties(ctx, "res-work-L1.slice", true, daemon.UnitProperty{Name: "CPUWeight", Value: uint64(400)})
		})
		checkUnblocks("GetUnitProperties(unit)", func(ctx context.Context) error {
			_, err := c.GetUnitProperties(ctx, "res-work-L1.slice")
			return err
		})
		checkUnblocks("ListUnits", func(ctx context.Context) error {
			_, err := c.ListUnits(ctx)
			return err
		})
		checkUnblocks("KillUnit", func(ctx context.Context) error {
			return c.KillUnit(ctx, "hr-client.service", "all", int32(syscall.SIGKILL))
		})

		// Second call inside GetUnitProperties (Slice properties) also honours ctx.
		holdAll.Store(false)
		holdSliceProps.Store(true)
		checkUnblocks("GetUnitProperties(slice)", func(ctx context.Context) error {
			_, err := c.GetUnitProperties(ctx, "res-work-L1.slice")
			return err
		})

		// After all lost replies timed out, a live-ctx inspection still succeeds on the same Conn.
		holdSliceProps.Store(false)
		props, err := c.GetUnitProperties(context.Background(), "res-work-L1.slice")
		if err != nil {
			t.Fatalf("GetUnitProperties after timeouts: %v", err)
		}
		if props["LoadState"] != "loaded" || props["ActiveState"] != "active" || props["CPUWeight"] != uint64(400) {
			t.Fatalf("merged props = %v, want LoadState=loaded ActiveState=active CPUWeight=400", props)
		}
	})
}

// S-16: a stopped stray unit gets one KillUnit(all, SIGKILL); the adapter must put exactly that on the wire.
func TestKillUnitSendsKillUnitWithWhomAndSignal(t *testing.T) {
	type call struct {
		member string
		body   []any
	}
	calls := make(chan call, 8)
	c := newMockDBusServer(t, func(member string, body []any) ([]any, bool) {
		calls <- call{member: member, body: body}
		return nil, false
	})

	if err := c.KillUnit(context.Background(), "hr-client.service", "all", int32(syscall.SIGKILL)); err != nil {
		t.Fatalf("KillUnit = %v, want nil", err)
	}
	var got call
	select {
	case got = <-calls:
	case <-livewait.After():
		t.Fatal("server observed no D-Bus call for KillUnit")
	}
	if got.member != "KillUnit" {
		t.Fatalf("D-Bus member = %q, want %q", got.member, "KillUnit")
	}
	if len(got.body) != 3 {
		t.Fatalf("KillUnit body = %#v, want (name, whom, signal)", got.body)
	}
	if name, ok := got.body[0].(string); !ok || name != "hr-client.service" {
		t.Errorf("KillUnit name arg = %#v, want string %q", got.body[0], "hr-client.service")
	}
	if whom, ok := got.body[1].(string); !ok || whom != "all" {
		t.Errorf("KillUnit whom arg = %#v, want string %q", got.body[1], "all")
	}
	if sig, ok := got.body[2].(int32); !ok || sig != int32(syscall.SIGKILL) {
		t.Errorf("KillUnit signal arg = %#v, want int32 %d (SIGKILL)", got.body[2], int32(syscall.SIGKILL))
	}
	select {
	case extra := <-calls:
		t.Errorf("KillUnit sent an extra D-Bus call %q %#v, want exactly one", extra.member, extra.body)
	default:
	}
}
