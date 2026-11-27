//go:build linux

package systemd

import (
	"context"
	"errors"
	"io"
	"net"
	"syscall"
	"testing"

	godbus "github.com/godbus/dbus/v5"

	"github.com/Shiftuia/hostres/daemon"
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
