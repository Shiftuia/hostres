//go:build linux

package daemon

// Strays end with their lease (S-16): once a draining lease's grace has elapsed, the daemon stops every
// unit still in its slice so the drain rule's existing evidence path (cgroupfs population) can end it.
// Everything here runs on the cgroup worker goroutine, outside the writer: cgroupfs and ProcFS reads, and
// StopUnit. The writer only recheck-and-commits the event (daemon/writer_strays.go).

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

const maxStraysListed = 16

// listSliceUnits lists the direct child cgroup directories of a lease slice: the unit names systemd placed
// inside it (a client's own unit, a --scope run, or a run's own service).
func listSliceUnits(cgFS fs.FS, sliceName string) ([]string, error) {
	dir := sliceRelPath(sliceName)
	if dir == "" || cgFS == nil {
		return nil, errors.New("invalid slice name or nil CgroupFS")
	}
	ents, err := fs.ReadDir(cgFS, dir)
	if err != nil {
		return nil, err
	}
	var units []string
	for _, e := range ents {
		if e.IsDir() {
			units = append(units, e.Name())
		}
	}
	slices.Sort(units)
	return units, nil
}

// readCgroupProcsRecursive appends dir's cgroup.procs pids, then recurses into every child directory: a
// unit's own nested cgroups (if any) hold processes too, and cgroup.procs only lists the direct level.
func readCgroupProcsRecursive(cgFS fs.FS, dir string, out *[]int) {
	if raw, err := readFileBounded(cgFS, dir+"/cgroup.procs", maxCgroupFileBytes); err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if pid, perr := strconv.Atoi(line); perr == nil && pid > 0 {
				*out = append(*out, pid)
			}
		}
	}
	ents, err := fs.ReadDir(cgFS, dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if e.IsDir() {
			readCgroupProcsRecursive(cgFS, dir+"/"+e.Name(), out)
		}
	}
}

// gatherStrayPayload lists a draining lease's slice units (sorted, every one) and their processes (ProcFS
// comm included): processes by ascending pid at most 16, process_count every process found. Must run
// outside store.Write (ProcFS reads are forbidden there).
func gatherStrayPayload(cgFS, procFS fs.FS, sliceName string) (units []string, processes []strayProcess, count int, err error) {
	units, err = listSliceUnits(cgFS, sliceName)
	if err != nil || len(units) == 0 {
		return nil, nil, 0, err
	}
	dir := sliceRelPath(sliceName)
	var pids []int
	for _, u := range units {
		readCgroupProcsRecursive(cgFS, dir+"/"+u, &pids)
	}
	slices.Sort(pids)
	pids = slices.Compact(pids)
	count = len(pids)
	limit := min(len(pids), maxStraysListed)
	processes = make([]strayProcess, 0, limit)
	for _, pid := range pids[:limit] {
		comm := ""
		if raw, rerr := readFileBounded(procFS, strconv.Itoa(pid)+"/comm", maxProcFileBytes); rerr == nil {
			comm = strings.TrimSuffix(string(raw), "\n")
			if !utf8.ValidString(comm) {
				comm = strings.ToValidUTF8(comm, "�")
			}
		}
		processes = append(processes, strayProcess{pid: pid, comm: comm})
	}
	return units, processes, count, nil
}

// maybeStopStrays stops a draining lease's slice's strays once stray_grace_s has passed its grace origin
// (the due timer already forced one early reinspect trigger at that deadline; the periodic 10 s pass
// checks every charged lease the same way, so a failed stop keeps retrying).
func (d *Daemon) maybeStopStrays(l store.Lease) {
	snap := d.snap.Load()
	if snap == nil {
		return
	}
	origin, ok := snap.strayOrigins[l.ID]
	if !ok {
		return
	}
	graceMs := int64(d.cfg.StrayGraceS) * 1000
	if d.opts.Clock.Boot().Milliseconds() < origin+graceMs {
		return
	}
	d.runStrayStop(l.ID, leaseSliceName(enum.Class(l.Class), l.ID))
}

// runStrayStop gathers the slice's units and processes outside the writer, has the writer recheck and
// commit strays_killed once, then stops every unit the gather found (StopUnit "replace"; KillUnit for a
// stopped unit that still holds processes). One failure is enough to raise the lease's one enforcement_error(stop_unit) this start;
// every unit still gets a stop attempt.
func (d *Daemon) runStrayStop(leaseID, sliceName string) {
	if d.lifeCtx.Err() != nil {
		return
	}
	units, processes, count, err := gatherStrayPayload(d.opts.CgroupFS, d.opts.ProcFS, sliceName)
	if err != nil || len(units) == 0 {
		return
	}
	listed := units
	if len(listed) > maxStraysListed {
		listed = listed[:maxStraysListed]
	}

	resp := d.sendWriter(d.lifeCtx, writerReq{kind: cmdCommitStrays, strayCommit: strayCommitReq{
		leaseID: leaseID, sliceName: sliceName, units: listed, processes: processes, processCount: count,
	}})
	if resp.apiErr != nil {
		return
	}
	reply, ok := resp.body.(strayCommitReply)
	if !ok || !reply.proceed {
		return
	}

	var failedUnit, failedErr string
	anyFailed := false
	for _, u := range units {
		if d.lifeCtx.Err() != nil {
			return
		}
		if serr := d.stopStrayUnit(sliceName, u); serr != nil && !anyFailed {
			anyFailed, failedUnit, failedErr = true, u, serr.Error()
		}
	}
	if anyFailed {
		_ = d.sendWriter(d.lifeCtx, writerReq{kind: cmdStrayStopFailed, strayFail: strayFailReq{
			leaseID: leaseID, unit: failedUnit, errStr: failedErr,
		}})
	}
}

// strayUnitState classifies a unit's systemd state for the stray stop: deactivating (its own stop job is
// already running), stoppedOrGone (nothing left to stop), or neither (active and in need of a StopUnit).
func strayUnitState(props map[string]any) (deactivating, stoppedOrGone bool) {
	deactivating, stoppedOrGone, _ = strayUnitStates(props)
	return deactivating, stoppedOrGone
}

// strayUnitStates is strayUnitState plus whether the unit is loaded but stopped ("inactive" or "failed"): only
// such a unit can still own a populated cgroup, which a StopUnit cannot clear.
func strayUnitStates(props map[string]any) (deactivating, stoppedOrGone, loadedStopped bool) {
	loadState, _ := props["LoadState"].(string)
	activeState, _ := props["ActiveState"].(string)
	if loadState == "not-found" {
		return false, true, false
	}
	switch activeState {
	case "deactivating":
		return true, false, false
	case "inactive", "failed":
		return false, true, true
	default:
		return false, false, false
	}
}

// readStrayUnitState reads one unit's systemd properties under its own prepBoundMs bound.
func (d *Daemon) readStrayUnitState(unit string) (map[string]any, error) {
	readCtx, _, release := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	defer release()
	props, err := d.opts.Systemd.GetUnitProperties(readCtx, unit)
	if err != nil && errors.Is(err, ErrManagerDisconnected) {
		d.triggerFatal(err)
	}
	return props, err
}

// stopStrayUnit stops one unit of a draining lease's slice. "replace" (not "fail"): a stray unit is never
// the slice itself, so no conflict with the drain rule's own population-driven slice stop. A unit whose own
// stop job is already running, or that is already stopped or gone, gets no StopUnit call: calling it again
// would only start a second wait for a job already settled or under way. A stop job still running after the
// bound is judged by the unit's state, not by the wait timing out: systemd itself still kills what is left
// at the unit's stop timeout, so "deactivating" (and "inactive", "failed" or gone) there is no failure, and
// only a unit still truly active is. A unit that reads inactive or failed while its cgroup is still populated
// (KillMode=process or none left children, or a process outlived the kill) has nothing for StopUnit to do, so
// it gets one KillUnit(all, SIGKILL) and the drain rule ends the lease once the slice is empty (S-16); it is
// never sent for a granted lease (INV-8), whose strays are not stopped at all.
func (d *Daemon) stopStrayUnit(sliceName, unit string) error {
	props, err := d.readStrayUnitState(unit)
	if err != nil {
		return err
	}
	deactivating, stoppedOrGone, loadedStopped := strayUnitStates(props)
	if loadedStopped {
		return d.killStoppedStrayUnit(sliceName, unit)
	}
	if deactivating || stoppedOrGone {
		return nil
	}

	stopCtx, _, release := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	defer release()
	if err := stopCtx.Err(); err != nil {
		return err
	}
	ch := make(chan string, 1)
	if _, err := d.opts.Systemd.StopUnit(stopCtx, unit, "replace", ch); err != nil {
		if errors.Is(err, ErrManagerDisconnected) {
			d.triggerFatal(err)
		}
		return err
	}
	select {
	case res := <-ch:
		if res != "done" {
			return fmt.Errorf("stop job %s", res)
		}
		return nil
	case <-stopCtx.Done():
		props2, err2 := d.readStrayUnitState(unit)
		if err2 != nil {
			return err2
		}
		if deactivating, stoppedOrGone := strayUnitState(props2); deactivating || stoppedOrGone {
			return nil
		}
		return errors.New("stop job timed out")
	}
}

// killStoppedStrayUnit sends SIGKILL to every process of a stopped unit whose cgroup still holds processes.
// Population comes from the unit's cgroup.events (the signal the drain rule uses), not from cgroup.procs,
// whose 64 KiB read bound or a read error would otherwise hide a populated unit and leave the drain stuck.
func (d *Daemon) killStoppedStrayUnit(sliceName, unit string) error {
	pop, err := readDirPopulation(d.opts.CgroupFS, sliceRelPath(sliceName)+"/"+unit)
	if err != nil {
		return err
	}
	if pop != popPopulated {
		return nil
	}
	killCtx, _, release := withBootDeadlineCtx(d.lifeCtx, d.opts.Clock, d.opts.Clock.Boot().Milliseconds()+prepBoundMs)
	defer release()
	err = d.opts.Systemd.KillUnit(killCtx, unit, "all", int32(syscall.SIGKILL))
	if err != nil && errors.Is(err, ErrManagerDisconnected) {
		d.triggerFatal(err)
	}
	return err
}
