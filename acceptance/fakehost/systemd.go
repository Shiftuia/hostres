package fakehost

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Shiftuia/hostres/daemon"
)

// JobPlan says how the fake Systemd answers for one unit. The zero plan is a healthy user manager: the unit is
// created with the properties asked for and its job ends "done" at once.
type JobPlan struct {
	Gate       chan struct{} // StartTransientUnit blocks (after it is recorded) until Gate is closed or its ctx ends
	Refuse     bool          // the call fails at once: no unit, no job
	NoUnit     bool          // a job id, but no unit is created; the job ends "failed"
	WrongProps bool          // the unit is created with default properties (CPUWeight 100, no memory limits)
	LoseReply  bool          // the unit is created, the call never returns until its ctx ends, no JobRemoved
	HoldJob    time.Duration // JobRemoved comes this much boot clock after the call (0 = at once)
	Hang       bool          // the call returns its job id, but JobRemoved never comes
	// InspectGate (plans by name only): GetUnitProperties and SetUnitProperties of the unit block until it is
	// closed, so no inspection of the slice can complete while a test holds it.
	InspectGate chan struct{}
	// InspectReply holds the sampled properties of one GetUnitProperties call before delivering them.
	InspectReply *InspectionGate
	// InspectReplyAfterSet installs a reply gate for the next read after each successful property correction.
	InspectReplyAfterSet *InspectionGate
	// StopGate (by name, or from a queued plan): StopUnit of the unit blocks until it is closed or its ctx ends.
	StopGate    chan struct{}
	StopJobGate chan struct{} // delays the job result after the stop took effect
	// StopPending (client units, S-16): StopUnit queues a stop job that ends "done" only when the unit exits
	// (UnitExits), and until then the unit reports this ActiveState: "deactivating" (systemd is still stopping a
	// process slow to exit, and kills it at its stop timeout) or "active" (a stop systemd does not carry out).
	StopPending string
	// KillSpares (client units, S-16): KillUnit succeeds but the unit's processes survive it (a process in
	// uninterruptible sleep), so its cgroup stays populated until UnitExits.
	KillSpares bool
}

// InspectionGate holds one GetUnitProperties reply: Captured receives the unit name once its properties are
// sampled, and the reply goes out when Resume is closed.
type InspectionGate struct {
	Captured chan string
	Resume   chan struct{}
	once     sync.Once
}

// Release lets the held reply go out; later calls do nothing.
func (g *InspectionGate) Release() { g.once.Do(func() { close(g.Resume) }) }

func NewInspectionGate() *InspectionGate {
	return &InspectionGate{Captured: make(chan string, 1), Resume: make(chan struct{})}
}

// SetPlan gives unit this plan for every later call.
func (f *Host) SetPlan(unit string, p JobPlan) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plans[unit] = p
}

// QueuePlan gives the next lease-slice starts without a plan by name these plans, in order (a lease id is not
// known before its preparation starts). Later starts of the same unit get the zero plan again.
func (f *Host) QueuePlan(p ...JobPlan) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next = append(f.next, p...)
}

func (f *Host) SetFailSet(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failSet = v
}

func (f *Host) SetFailStop(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failStop = v
}

// SetFailKill makes every KillUnit fail while v is true.
func (f *Host) SetFailKill(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failKill = v
}

// Systemd is the user manager over D-Bus.
func (f *Host) Systemd() daemon.Systemd { return Systemd{f} }

// Systemd is the fake user manager of a Host.
type Systemd struct{ f *Host }

var _ daemon.Systemd = Systemd{}

func noSuchUnit(name string) error { return errors.New("org.freedesktop.systemd1.NoSuchUnit: " + name) }

// begin records the call and returns the error it fails with at once: ErrDBusDown while the bus is down, or
// the ctx's error when the ctx has already ended. The real adapter fails an expired context at once too; every
// blocking point below also returns when the ctx ends.
func (s Systemd) begin(ctx context.Context, op, unit string, props []daemon.UnitProperty) (*Call, error) {
	f := s.f
	f.guard("Systemd." + op + " " + unit)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	c := &Call{Op: op, Unit: unit, At: f.clk.Boot(), Seq: f.seq, Props: map[string]any{}}
	for _, p := range props {
		c.Props[p.Name] = p.Value
	}
	f.calls = append(f.calls, c)
	f.notifyLocked()
	if f.down {
		return c, ErrDBusDown
	}
	return c, ctx.Err()
}

func (s Systemd) end(c *Call, err error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.seq++
	c.Done, c.DoneSeq, c.Err = true, s.f.seq, err
	s.f.notifyLocked()
}

// applyLocked sets the managed properties; a property of the wrong D-Bus type is a fault of the daemon.
func (s Systemd) applyLocked(u *Unit, props map[string]any) error {
	err := u.apply(props)
	if err != nil {
		s.f.errorf("%v", err)
	}
	return err
}

func (s Systemd) deliver(ch chan<- string, result string, after time.Duration) {
	if ch == nil {
		return
	}
	f := s.f
	var due <-chan struct{}
	if after > 0 {
		due = f.clk.TimerAt(f.clk.Boot() + after).C()
	}
	go func() {
		if due != nil {
			select {
			case <-due:
			case <-f.dead:
				return
			}
		}
		select {
		case ch <- result:
		case <-f.dead:
		}
	}()
}

// wait blocks on gate until it is closed, the ctx ends or the test ends.
func (s Systemd) wait(ctx context.Context, gate <-chan struct{}) error {
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-s.f.dead:
		return ErrDBusDown
	}
}

// holdInspection blocks a GetUnitProperties or SetUnitProperties of name while its plan's InspectGate is open.
func (s Systemd) holdInspection(ctx context.Context, name string) error {
	s.f.mu.Lock()
	gate := s.f.plans[name].InspectGate
	s.f.mu.Unlock()
	if gate == nil {
		return nil
	}
	return s.wait(ctx, gate)
}

func (s Systemd) StartTransientUnit(ctx context.Context, name, mode string, props []daemon.UnitProperty, ch chan<- string) (int, error) {
	c, err := s.begin(ctx, "StartTransientUnit", name, props)
	f := s.f
	if err != nil {
		s.end(c, err)
		return 0, err
	}
	f.mu.Lock()
	plan, ok := f.plans[name]
	if !ok && IsLeaseSlice(name) && len(f.next) > 0 {
		plan, f.next = f.next[0], f.next[1:]
		if plan.InspectGate != nil || plan.InspectReply != nil || plan.StopGate != nil || plan.StopJobGate != nil {
			f.plans[name] = JobPlan{
				InspectGate: plan.InspectGate, InspectReply: plan.InspectReply,
				StopGate: plan.StopGate, StopJobGate: plan.StopJobGate,
			}
		}
	}
	f.mu.Unlock()
	if plan.Gate != nil {
		if err := s.wait(ctx, plan.Gate); err != nil {
			s.end(c, err)
			return 0, err
		}
	}
	if plan.Refuse {
		err := errors.New("org.freedesktop.systemd1.UnitFailed: fake refusal")
		s.end(c, err)
		return 0, err
	}
	f.mu.Lock()
	if f.down {
		f.mu.Unlock()
		s.end(c, ErrDBusDown)
		return 0, ErrDBusDown
	}
	if _, exists := f.units[name]; exists {
		f.mu.Unlock()
		err := fmt.Errorf("%w: unit %s already exists", daemon.ErrUnitExists, name)
		s.end(c, err)
		return 0, err
	}
	if !plan.NoUnit {
		u := DefaultUnit()
		if !plan.WrongProps {
			if err := s.applyLocked(&u, c.Props); err != nil {
				f.mu.Unlock()
				s.end(c, err)
				return 0, err
			}
		}
		f.units[name] = &u
		if SlicePath(name) != "" {
			f.writeLimitsLocked(f.mkSliceLocked(name), u)
		}
	}
	f.jobSeq++
	job := f.jobSeq
	f.notifyLocked()
	f.mu.Unlock()
	if plan.LoseReply {
		err := s.wait(ctx, nil)
		s.end(c, err)
		return 0, err
	}
	result := "done"
	if plan.NoUnit {
		result = "failed"
	}
	if !plan.Hang {
		s.deliver(ch, result, plan.HoldJob)
	}
	s.end(c, nil)
	return job, nil
}

func (s Systemd) StopUnit(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	c, err := s.begin(ctx, "StopUnit", name, nil)
	f := s.f
	if err != nil {
		s.end(c, err)
		return 0, err
	}
	f.mu.Lock()
	plan := f.plans[name]
	_, own := f.units[name]
	clients := f.clients
	f.mu.Unlock()
	if plan.StopGate != nil {
		if err := s.wait(ctx, plan.StopGate); err != nil {
			s.end(c, err)
			return 0, err
		}
	}
	if !own && clients.Stop != nil {
		// A unit of the suite's real client processes: the user manager stops it, and the job ends once its
		// processes are gone.
		if done, ok := clients.Stop(name); ok {
			go func() {
				select {
				case <-done:
				case <-f.dead:
					return
				}
				s.deliver(ch, "done", 0)
			}()
			f.mu.Lock()
			f.jobSeq++
			job := f.jobSeq
			f.mu.Unlock()
			s.end(c, nil)
			return job, nil
		}
	}
	f.mu.Lock()
	if f.failStop {
		f.mu.Unlock()
		err := errors.New("org.freedesktop.DBus.Error.Timeout: fake StopUnit failure")
		s.end(c, err)
		return 0, err
	}
	if slice, ok := f.clientUnits[name]; ok && f.dirs[SlicePath(slice)+"/"+name] {
		if _, stopped := f.leftover[name]; stopped {
			// The unit is already stopped: its job ends "done" at once and the processes it left stay.
			f.jobSeq++
			job := f.jobSeq
			f.notifyLocked()
			f.mu.Unlock()
			s.deliver(ch, "done", 0)
			s.end(c, nil)
			return job, nil
		}
		if plan.StopPending != "" {
			// A stop job that outlives the call: the unit keeps its processes until UnitExits ends the job.
			f.stopping[name] = plan.StopPending
			if ch != nil {
				f.stopJobs[name] = append(f.stopJobs[name], ch)
			}
			f.jobSeq++
			job := f.jobSeq
			f.notifyLocked()
			f.mu.Unlock()
			s.end(c, nil)
			return job, nil
		}
		// Stopping a client's unit ends its processes: its cgroup goes, as with UnitExits.
		dir := SlicePath(slice)
		delete(f.clientUnits, name)
		f.removeDirLocked(dir+"/"+name, true)
		if f.dirs[dir] {
			f.setPopulatedLocked(dir, true)
		}
		f.jobSeq++
		job := f.jobSeq
		f.notifyLocked()
		f.mu.Unlock()
		s.deliver(ch, "done", 0)
		s.end(c, nil)
		return job, nil
	}
	if _, ok := f.units[name]; !ok {
		f.mu.Unlock()
		err := noSuchUnit(name)
		s.end(c, err)
		return 0, err
	}
	dir := SlicePath(name)
	if dir != "" && f.populatedLocked(dir) {
		f.mu.Unlock()
		f.errorf("StopUnit(%s) on a populated slice: hostres stops only a draining lease's units, never a populated slice (INV-8, S-16)", name)
		err := errors.New("refused by the test: populated slice")
		s.end(c, err)
		return 0, err
	}
	delete(f.units, name)
	if dir != "" {
		f.removeDirLocked(dir, true)
	}
	f.jobSeq++
	job := f.jobSeq
	f.notifyLocked()
	f.mu.Unlock()
	if plan.StopJobGate != nil {
		go func() {
			select {
			case <-plan.StopJobGate:
				s.deliver(ch, "done", 0)
			case <-ctx.Done():
			case <-f.dead:
			}
		}()
	} else {
		s.deliver(ch, "done", 0)
	}
	s.end(c, nil)
	return job, nil
}

// KillUnit sends signal to the unit's processes ("all": every process of its cgroup). A placed client unit's
// processes end unless its plan spares them: its cgroup goes and the slice is empty once no unit is left. A
// lease slice is never a stray (INV-8, S-16), so killing one fails the test.
func (s Systemd) KillUnit(ctx context.Context, name, whom string, signal int32) error {
	c, err := s.begin(ctx, "KillUnit", name, []daemon.UnitProperty{{Name: "Whom", Value: whom}, {Name: "Signal", Value: signal}})
	f := s.f
	if err != nil {
		s.end(c, err)
		return err
	}
	f.mu.Lock()
	plan := f.plans[name]
	switch slice, placed := f.clientUnits[name]; {
	case f.failKill:
		err = errors.New("org.freedesktop.DBus.Error.Timeout: fake KillUnit failure")
	case placed && f.dirs[SlicePath(slice)+"/"+name]:
		if !plan.KillSpares {
			dir := SlicePath(slice)
			f.removeDirLocked(dir+"/"+name, true)
			if f.dirs[dir] {
				f.setPopulatedLocked(dir, true)
			}
			delete(f.leftover, name)
			delete(f.stopping, name)
		}
	case f.units[name] != nil && SlicePath(name) != "":
		f.errorf("KillUnit(%s) of a lease slice: hostres signals only a draining lease's stray units (INV-8, S-16)", name)
		err = errors.New("refused by the test: lease slice")
	default:
		err = noSuchUnit(name)
	}
	f.notifyLocked()
	f.mu.Unlock()
	s.end(c, err)
	return err
}

func (s Systemd) SetUnitProperties(ctx context.Context, name string, runtime bool, props ...daemon.UnitProperty) error {
	c, err := s.begin(ctx, "SetUnitProperties", name, props)
	f := s.f
	if err != nil {
		s.end(c, err)
		return err
	}
	if err := s.holdInspection(ctx, name); err != nil {
		s.end(c, err)
		return err
	}
	f.mu.Lock()
	u, ok := f.units[name]
	switch {
	case f.failSet:
		err = errors.New("org.freedesktop.DBus.Error.Timeout: fake SetUnitProperties failure")
	case !ok:
		err = noSuchUnit(name)
	default:
		err = s.applyLocked(u, c.Props)
		if dir := SlicePath(name); err == nil && f.dirs[dir] && !f.kernelStuck[name] {
			f.writeLimitsLocked(dir, *u)
		}
		if plan := f.plans[name]; err == nil && plan.InspectReplyAfterSet != nil {
			plan.InspectReply = plan.InspectReplyAfterSet
			f.plans[name] = plan
		}
	}
	f.notifyLocked()
	f.mu.Unlock()
	s.end(c, err)
	return err
}

// GetUnitProperties answers like systemd for a unit that is not loaded: LoadState "not-found", ActiveState
// "inactive", no error.
func (s Systemd) GetUnitProperties(ctx context.Context, name string) (map[string]any, error) {
	c, err := s.begin(ctx, "GetUnitProperties", name, nil)
	f := s.f
	if err != nil {
		s.end(c, err)
		return nil, err
	}
	if err := s.holdInspection(ctx, name); err != nil {
		s.end(c, err)
		return nil, err
	}
	f.mu.Lock()
	_, own := f.units[name]
	clients := f.clients
	f.mu.Unlock()
	var clientState string
	if !own && clients.State != nil {
		clientState, _ = clients.State(name)
	}
	f.mu.Lock()
	u, ok := f.units[name]
	out := map[string]any{"Id": name, "LoadState": "not-found", "ActiveState": "inactive", "SubState": "dead"}
	switch slice, placed := f.clientUnits[name]; {
	case ok:
		out = map[string]any{"Id": name, "LoadState": "loaded", "ActiveState": "active", "SubState": "active"}
		u.properties(out)
		if p := SlicePath(name); p != "" {
			out["ControlGroup"] = CgRoot + "/" + p
		}
	case clientState != "":
		out = map[string]any{"Id": name, "LoadState": "loaded", "ActiveState": clientState, "SubState": clientState}
	case placed && f.dirs[SlicePath(slice)+"/"+name]:
		state := f.clientStateLocked(name)
		out = map[string]any{"Id": name, "LoadState": "loaded", "ActiveState": state, "SubState": state,
			"Slice": slice, "ControlGroup": CgRoot + "/" + SlicePath(slice) + "/" + name}
	}
	plan := f.plans[name]
	gate := plan.InspectReply
	if gate != nil {
		plan.InspectReply = nil
		f.plans[name] = plan
	}
	f.mu.Unlock()
	if gate != nil {
		gate.Captured <- name
		if err := s.wait(ctx, gate.Resume); err != nil {
			s.end(c, err)
			return nil, err
		}
	}
	s.end(c, nil)
	return out, nil
}

// clientStateLocked is a placed client unit's ActiveState: active, its state while a stopPending job runs, or
// inactive or failed once it stopped leaving processes behind.
func (f *Host) clientStateLocked(unit string) string {
	if s, ok := f.leftover[unit]; ok {
		return s
	}
	if s, ok := f.stopping[unit]; ok {
		return s
	}
	return "active"
}

func (s Systemd) ListUnits(ctx context.Context) ([]daemon.UnitStatus, error) {
	c, err := s.begin(ctx, "ListUnits", "", nil)
	f := s.f
	if err != nil {
		s.end(c, err)
		return nil, err
	}
	f.mu.Lock()
	state := map[string]string{}
	for n := range f.units {
		if !f.omitFromList[n] {
			state[n] = "active"
		}
	}
	for n := range f.clientUnits {
		state[n] = f.clientStateLocked(n)
	}
	maps.Copy(state, f.listedOnly)
	f.mu.Unlock()
	out := make([]daemon.UnitStatus, 0, len(state))
	for _, n := range slices.Sorted(maps.Keys(state)) {
		out = append(out, daemon.UnitStatus{Name: n, LoadState: "loaded", ActiveState: state[n]})
	}
	s.end(c, nil)
	return out, nil
}

// ResetFailedUnit forgets a failed unit; for any other unit it fails as systemd does.
func (s Systemd) ResetFailedUnit(ctx context.Context, name string) error {
	c, err := s.begin(ctx, "ResetFailedUnit", name, nil)
	if err != nil {
		s.end(c, err)
		return err
	}
	f := s.f
	f.mu.Lock()
	if f.listedOnly[name] == "failed" {
		delete(f.listedOnly, name)
	} else {
		err = noSuchUnit(name)
	}
	f.notifyLocked()
	f.mu.Unlock()
	s.end(c, err)
	return err
}
