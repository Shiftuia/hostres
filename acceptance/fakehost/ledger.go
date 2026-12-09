package fakehost

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Call records the ledger positions when a fake Systemd call starts and returns.
type Call struct {
	Op      string // StartTransientUnit, StopUnit, KillUnit, SetUnitProperties, GetUnitProperties, ListUnits, ResetFailedUnit
	Unit    string
	At      time.Duration // boot clock at the call
	Seq     uint64
	Props   map[string]any // the properties set; for KillUnit, "Whom" (string) and "Signal" (int32)
	Done    bool
	DoneSeq uint64
	Err     error
}

// CgRead is one open of a CgroupFS path.
type CgRead struct {
	Path string
	At   time.Duration
	Seq  uint64
}

// Mark returns the current ledger position: calls and reads recorded later have a larger Seq.
func (f *Host) Mark() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	return f.seq
}

// Calls returns copies of every Systemd call so far.
func (f *Host) Calls() []Call {
	return f.CallsSince(0, "", "")
}

// CallsSince returns copies of the Systemd calls after mark that match op and unit ("" = any).
func (f *Host) CallsSince(mark uint64, op, unit string) []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Call
	for _, c := range f.calls {
		if c.Seq > mark && (op == "" || c.Op == op) && (unit == "" || c.Unit == unit) {
			out = append(out, *c)
		}
	}
	return out
}

// AwaitCall blocks until a Systemd call after mark matches op and unit (and has returned, if returned). It
// waits on the ledger's change channel, never on real time; the liveness bound only turns a hang into a failure.
func (f *Host) AwaitCall(t testing.TB, mark uint64, op, unit string, returned bool) Call {
	t.Helper()
	return f.AwaitCallWhere(t, mark, op+"("+unit+")", func(c Call) bool {
		return c.Op == op && (unit == "" || c.Unit == unit) && (!returned || c.Done)
	})
}

// AwaitStopped waits for a StopUnit of unit after mark that succeeded.
func (f *Host) AwaitStopped(t testing.TB, mark uint64, unit string) Call {
	t.Helper()
	return f.AwaitCallWhere(t, mark, "successful StopUnit("+unit+")", func(c Call) bool {
		return c.Op == "StopUnit" && c.Unit == unit && c.Done && c.Err == nil
	})
}

// AwaitCallWhere waits for the first call after mark that satisfies pred.
func (f *Host) AwaitCallWhere(t testing.TB, mark uint64, what string, pred func(Call) bool) Call {
	t.Helper()
	var out Call
	f.awaitLedger(t, what, mark, func() bool {
		for _, c := range f.calls {
			if c.Seq > mark && pred(*c) {
				out = *c
				return true
			}
		}
		return false
	})
	return out
}

// AwaitNthCall waits until n calls of op on unit after mark have returned.
func (f *Host) AwaitNthCall(t testing.TB, mark uint64, op, unit string, n int) {
	t.Helper()
	f.awaitLedger(t, fmt.Sprintf("%d returned %s(%s) calls", n, op, unit), mark, func() bool {
		got := 0
		for _, c := range f.calls {
			if c.Seq > mark && c.Op == op && c.Unit == unit && c.Done {
				got++
			}
		}
		return got >= n
	})
}

// awaitLedger evaluates cond under the host's lock at every ledger change until it holds.
func (f *Host) awaitLedger(t testing.TB, what string, mark uint64, cond func() bool) {
	t.Helper()
	limit := time.NewTimer(livenessLimit)
	defer limit.Stop()
	for {
		f.mu.Lock()
		ok := cond()
		ch := f.changed
		f.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-ch:
		case <-limit.C:
			t.Fatalf("no %s after ledger mark %d within %v", what, mark, livenessLimit)
		}
	}
}

// CgReads returns copies of every CgroupFS open so far.
func (f *Host) CgReads() []CgRead {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]CgRead(nil), f.cgReads...)
}

// CgReadsSince returns the CgroupFS paths opened after mark that contain sub.
func (f *Host) CgReadsSince(mark uint64, sub string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.cgReads {
		if r.Seq > mark && strings.Contains(r.Path, sub) {
			out = append(out, r.Path)
		}
	}
	return out
}

// CountProcReads counts the ProcFS accesses of path so far.
func (f *Host) CountProcReads(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.procReads {
		if p == path {
			n++
		}
	}
	return n
}

// WriterMemReads counts the reads of /proc/meminfo made in a writer turn so far.
func (f *Host) WriterMemReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writerMemReads
}

// PidCalls counts PidWatcher.Open calls so far.
func (f *Host) PidCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pidCalls
}
