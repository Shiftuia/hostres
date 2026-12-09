//go:build linux

// Package systemd implements daemon.Systemd over the user manager D-Bus using go-systemd/v22/dbus.
package systemd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"strings"
	"syscall"

	sddbus "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"

	"github.com/Shiftuia/hostres/daemon"
)

const (
	errNameUnitExists   = "org.freedesktop.systemd1.UnitExists"
	errNameDisconnected = "org.freedesktop.DBus.Error.Disconnected"
)

// Conn wraps a go-systemd user D-Bus connection to implement daemon.Systemd.
// Connection loss is crash-only: Conn never reconnects; disconnection errors wrap
// daemon.ErrManagerDisconnected so the daemon sets health failing and exits non-zero.
type Conn struct {
	conn *sddbus.Conn
}

var _ daemon.Systemd = (*Conn)(nil)

// DialUser connects to the current user's systemd manager over the session bus.
func DialUser(ctx context.Context) (*Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := sddbus.NewUserConnectionContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("systemd: connect user bus: %w", err)
	}
	return &Conn{conn: conn}, nil
}

// Close closes the underlying D-Bus connection.
func (c *Conn) Close() {
	if c != nil && c.conn != nil {
		c.conn.Close()
	}
}

func toSDProps(props []daemon.UnitProperty) []sddbus.Property {
	out := make([]sddbus.Property, len(props))
	for i, p := range props {
		out[i] = sddbus.Property{
			Name:  p.Name,
			Value: godbus.MakeVariant(p.Value),
		}
	}
	return out
}

func isDisconnectError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, godbus.ErrClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var de godbus.Error
	if errors.As(err, &de) && de.Name == errNameDisconnected {
		return true
	}
	return false
}

func wrapDBusError(err error) error {
	if err == nil {
		return nil
	}
	var de godbus.Error
	if errors.As(err, &de) && de.Name == errNameUnitExists {
		return fmt.Errorf("%w: %w", daemon.ErrUnitExists, err)
	}
	if isDisconnectError(err) {
		return fmt.Errorf("%w: %w", daemon.ErrManagerDisconnected, err)
	}
	return err
}

func (c *Conn) wrapCallErr(err error) error {
	if err == nil {
		return nil
	}
	wrapped := wrapDBusError(err)
	if !errors.Is(wrapped, daemon.ErrManagerDisconnected) && c.conn != nil && !c.conn.Connected() {
		return fmt.Errorf("%w: %w", daemon.ErrManagerDisconnected, wrapped)
	}
	return wrapped
}

func (c *Conn) checkReady(ctx context.Context) error {
	if c == nil || c.conn == nil || !c.conn.Connected() {
		return daemon.ErrManagerDisconnected
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// StartTransientUnit creates and starts a transient unit on the user manager.
func (c *Conn) StartTransientUnit(ctx context.Context, name, mode string, props []daemon.UnitProperty, ch chan<- string) (int, error) {
	if err := c.checkReady(ctx); err != nil {
		return 0, err
	}
	jobID, err := c.conn.StartTransientUnitContext(ctx, name, mode, toSDProps(props), ch)
	return jobID, c.wrapCallErr(err)
}

// StopUnit stops a unit on the user manager.
func (c *Conn) StopUnit(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	if err := c.checkReady(ctx); err != nil {
		return 0, err
	}
	jobID, err := c.conn.StopUnitContext(ctx, name, mode, ch)
	return jobID, c.wrapCallErr(err)
}

// SetUnitProperties updates runtime properties of a unit.
func (c *Conn) SetUnitProperties(ctx context.Context, name string, runtime bool, props ...daemon.UnitProperty) error {
	if err := c.checkReady(ctx); err != nil {
		return err
	}
	return c.wrapCallErr(c.conn.SetUnitPropertiesContext(ctx, name, runtime, toSDProps(props)...))
}

// GetUnitProperties returns unit properties merged with Slice properties for .slice units.
func (c *Conn) GetUnitProperties(ctx context.Context, name string) (map[string]any, error) {
	if err := c.checkReady(ctx); err != nil {
		return nil, err
	}
	unitProps, err := c.conn.GetAllPropertiesContext(ctx, name)
	if err != nil {
		return nil, c.wrapCallErr(err)
	}
	out := make(map[string]any, len(unitProps)+8)
	maps.Copy(out, unitProps)
	if strings.HasSuffix(name, ".slice") {
		loadState, _ := out["LoadState"].(string)
		if loadState != "not-found" {
			if err := c.checkReady(ctx); err != nil {
				return nil, err
			}
			sliceProps, serr := c.conn.GetUnitTypePropertiesContext(ctx, name, "Slice")
			if serr != nil {
				return nil, c.wrapCallErr(serr)
			}
			maps.Copy(out, sliceProps)
		}
	}
	return out, nil
}

// ResetFailedUnit clears a unit's failed state so systemd can unload or restart it under the same name.
func (c *Conn) ResetFailedUnit(ctx context.Context, name string) error {
	if err := c.checkReady(ctx); err != nil {
		return err
	}
	return c.wrapCallErr(c.conn.ResetFailedUnitContext(ctx, name))
}

// KillUnit sends signal to the unit's processes; whom is "all", "main" or "control".
func (c *Conn) KillUnit(ctx context.Context, name, whom string, signal int32) error {
	if err := c.checkReady(ctx); err != nil {
		return err
	}
	return c.wrapCallErr(c.conn.KillUnitWithTarget(ctx, name, sddbus.Who(whom), signal))
}

// ListUnits lists all loaded units on the user manager.
func (c *Conn) ListUnits(ctx context.Context) ([]daemon.UnitStatus, error) {
	if err := c.checkReady(ctx); err != nil {
		return nil, err
	}
	units, err := c.conn.ListUnitsContext(ctx)
	if err != nil {
		return nil, c.wrapCallErr(err)
	}
	out := make([]daemon.UnitStatus, len(units))
	for i, u := range units {
		out[i] = daemon.UnitStatus{
			Name:        u.Name,
			LoadState:   u.LoadState,
			ActiveState: u.ActiveState,
		}
	}
	return out, nil
}
