package fakehost

import (
	"fmt"
	"math"
	"strconv"
)

// Unset is systemd's "infinity": D-Bus reports it for a limit that is not set, and cgroupfs shows it as "max".
const Unset = uint64(math.MaxUint64)

// Unit is the limits one systemd unit holds, as D-Bus reports them.
type Unit struct {
	CPUWeight, MemoryHigh, MemoryMax, MemorySwapMax uint64
}

// Limit is one slice limit hostres manages: the systemd property it sets over D-Bus (type "t"), the cgroup v2
// file the kernel shows it in, and what a unit that does not set it has. Every builder and reader of slice
// limits in this package iterates LimitTable, so a new limit is one row here.
type Limit struct {
	Property string
	File     string
	Default  uint64
	field    func(*Unit) *uint64
}

// LimitTable lists the limits in the order systemd and cgroupfs are written.
var LimitTable = []Limit{
	{Property: "CPUWeight", File: "cpu.weight", Default: 100, field: func(u *Unit) *uint64 { return &u.CPUWeight }},
	{Property: "MemoryHigh", File: "memory.high", Default: Unset, field: func(u *Unit) *uint64 { return &u.MemoryHigh }},
	{Property: "MemoryMax", File: "memory.max", Default: Unset, field: func(u *Unit) *uint64 { return &u.MemoryMax }},
	{Property: "MemorySwapMax", File: "memory.swap.max", Default: Unset, field: func(u *Unit) *uint64 { return &u.MemorySwapMax }},
}

// DefaultUnit is a unit started without limits, or a slice systemd creates implicitly.
func DefaultUnit() Unit {
	var u Unit
	for _, l := range LimitTable {
		*l.field(&u) = l.Default
	}
	return u
}

// Get returns the value of the limit l in u.
func (l Limit) Get(u Unit) uint64 { return *l.field(&u) }

// Encode renders v as the kernel shows it in l's cgroup file.
func (l Limit) Encode(v uint64) string {
	if v == Unset {
		return "max\n"
	}
	return strconv.FormatUint(v, 10) + "\n"
}

// apply sets the managed properties among props on u; any other property is ignored. Each must be a uint64
// (D-Bus type "t"); on a wrong type u is left unchanged.
func (u *Unit) apply(props map[string]any) error {
	next := *u
	for _, l := range LimitTable {
		v, ok := props[l.Property]
		if !ok {
			continue
		}
		n, ok := v.(uint64)
		if !ok {
			return fmt.Errorf("systemd property %s = %v has Go type %T, want uint64 (D-Bus \"t\")", l.Property, v, v)
		}
		*l.field(&next) = n
	}
	*u = next
	return nil
}

// properties is what GetUnitProperties reports for the limits of u.
func (u Unit) properties(out map[string]any) {
	for _, l := range LimitTable {
		out[l.Property] = l.Get(u)
	}
}

// limitFiles is the kernel's view of u: one cgroup file per limit.
func limitFiles(u Unit) map[string][]byte {
	out := map[string][]byte{}
	for _, l := range LimitTable {
		out[l.File] = []byte(l.Encode(l.Get(u)))
	}
	return out
}

// Usage is what a slice's cgroup files report for a receipt.
type Usage struct {
	CPUUsec, Peak, Current, High, Max, OOMKill, CPUPSI, MemPSI int64
}

func psiFile(total int64) []byte {
	return fmt.Appendf(nil, "some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n", total)
}

func memEvents(high, max, oomKill int64) []byte {
	return fmt.Appendf(nil, "low 0\nhigh %d\nmax %d\noom %d\noom_kill %d\noom_group_kill 0\n", high, max, oomKill, oomKill)
}

// usageFiles is the kernel's accounting of a slice.
func usageFiles(u Usage) map[string][]byte {
	return map[string][]byte{
		"cpu.stat": fmt.Appendf(nil, "usage_usec %d\nuser_usec %d\nsystem_usec 0\nnr_periods 0\nnr_throttled 0\nthrottled_usec 0\n",
			u.CPUUsec, u.CPUUsec),
		"memory.peak":     fmt.Appendf(nil, "%d\n", u.Peak),
		"memory.current":  fmt.Appendf(nil, "%d\n", u.Current),
		"memory.events":   memEvents(u.High, u.Max, u.OOMKill),
		"cpu.pressure":    psiFile(u.CPUPSI),
		"memory.pressure": psiFile(u.MemPSI),
	}
}
