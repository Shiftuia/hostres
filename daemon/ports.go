package daemon

import (
	"context"
	"errors"
)

// ErrUnitExists matches org.freedesktop.systemd1.UnitExists via errors.Is.
var ErrUnitExists = errors.New("systemd: unit already exists")

// ErrManagerDisconnected indicates the D-Bus connection to the systemd user manager died.
// The daemon treats manager disconnection as crash-only: health becomes failing and the daemon exits non-zero.
var ErrManagerDisconnected = errors.New("systemd: manager connection closed")

// UnitProperty is one systemd D-Bus unit property (uint64 values for CPUWeight, MemoryHigh, MemoryMax).
type UnitProperty struct {
	Name  string
	Value any
}

// UnitStatus is one entry returned by Systemd.ListUnits.
type UnitStatus struct {
	Name        string
	LoadState   string
	ActiveState string
}

// Systemd is the host port to the systemd user manager over D-Bus.
type Systemd interface {
	StartTransientUnit(ctx context.Context, name, mode string, props []UnitProperty, ch chan<- string) (jobID int, err error)
	StopUnit(ctx context.Context, name, mode string, ch chan<- string) (jobID int, err error)
	SetUnitProperties(ctx context.Context, name string, runtime bool, props ...UnitProperty) error
	GetUnitProperties(ctx context.Context, name string) (map[string]any, error)
	ListUnits(ctx context.Context) ([]UnitStatus, error)
	ResetFailedUnit(ctx context.Context, name string) error
	// KillUnit sends signal to the unit's processes (D-Bus KillUnit; whom "all" is every process of its cgroup).
	KillUnit(ctx context.Context, name, whom string, signal int32) error
}

// CgroupEvent is delivered by CgroupWatcher when a watched cgroup file changes or is removed.
type CgroupEvent struct {
	Path    string
	Removed bool
}

// CgroupWatcher is the inotify port on CgroupFS.
type CgroupWatcher interface {
	Add(path string) error
	Remove(path string) error
	Events() <-chan CgroupEvent
}

// PidWatcher tracks peer-bound session processes by (pid, startTicks) using pidfds.
type PidWatcher interface {
	// Open watches pid; release frees the watch's pidfd once its session ended and is safe after exit and twice.
	Open(pid int, startTicks int64) (exited <-chan struct{}, release func(), err error)
	// Failed delivers the error when the watcher stops on its own; after it no peer exit is ever seen (INV-2).
	Failed() <-chan error
}
