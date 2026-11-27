//go:build linux

package systemd

import (
	"errors"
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
