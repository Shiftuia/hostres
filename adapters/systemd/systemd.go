//go:build linux

// Package systemd implements daemon.Systemd over the user manager D-Bus using go-systemd/v22/dbus.
package systemd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	sddbus "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"

	"github.com/Shiftuia/hostres/daemon"
)

const errNameUnitExists = "org.freedesktop.systemd1.UnitExists"

// Conn wraps a go-systemd user D-Bus connection to implement daemon.Systemd.
type Conn struct {
	conn *sddbus.Conn
}

var _ daemon.Systemd = (*Conn)(nil)

// DialUser connects to the current user's systemd manager over the session bus.
func DialUser(ctx context.Context) (*Conn, error) {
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

func wrapDBusError(err error) error {
	if err == nil {
		return nil
	}
	var de godbus.Error
	if errors.As(err, &de) && de.Name == errNameUnitExists {
		return fmt.Errorf("%w: %w", daemon.ErrUnitExists, err)
	}
	return err
}

// StartTransientUnit creates and starts a transient unit on the user manager.
func (c *Conn) StartTransientUnit(ctx context.Context, name, mode string, props []daemon.UnitProperty, ch chan<- string) (int, error) {
	jobID, err := c.conn.StartTransientUnitContext(ctx, name, mode, toSDProps(props), ch)
	return jobID, wrapDBusError(err)
}

// StopUnit stops a unit on the user manager.
func (c *Conn) StopUnit(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	return c.conn.StopUnitContext(ctx, name, mode, ch)
}

// SetUnitProperties updates runtime properties of a unit.
func (c *Conn) SetUnitProperties(ctx context.Context, name string, runtime bool, props ...daemon.UnitProperty) error {
	return c.conn.SetUnitPropertiesContext(ctx, name, runtime, toSDProps(props)...)
}

// GetUnitProperties returns unit properties merged with Slice properties for .slice units.
func (c *Conn) GetUnitProperties(ctx context.Context, name string) (map[string]any, error) {
	unitProps, err := c.conn.GetAllPropertiesContext(ctx, name)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(unitProps)+8)
	maps.Copy(out, unitProps)
	if strings.HasSuffix(name, ".slice") {
		loadState, _ := out["LoadState"].(string)
		if loadState != "not-found" {
			if sliceProps, serr := c.conn.GetUnitTypePropertiesContext(ctx, name, "Slice"); serr == nil {
				maps.Copy(out, sliceProps)
			}
		}
	}
	return out, nil
}

// ListUnits lists all loaded units on the user manager.
func (c *Conn) ListUnits(ctx context.Context) ([]daemon.UnitStatus, error) {
	units, err := c.conn.ListUnitsContext(ctx)
	if err != nil {
		return nil, err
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
