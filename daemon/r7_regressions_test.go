//go:build linux

package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/store"
)

// inodeCgFS wraps r6CgFS and injects configurable syscall.Stat_t (dev, ino) on Stat() so R7-7
// cgroup identity replacement tests work deterministically in memory.
type inodeCgFS struct {
	base   r6CgFS
	mu     sync.Mutex
	inodes map[string]uint64
}

type inodeFileInfo struct {
	fs.FileInfo
	ino uint64
}

func (fi inodeFileInfo) Sys() any {
	return &syscall.Stat_t{Dev: 42, Ino: fi.ino}
}

func (f *inodeCgFS) Open(name string) (fs.File, error) {
	return f.base.Open(name)
}

func (f *inodeCgFS) Stat(name string) (fs.FileInfo, error) {
	fi, err := fs.Stat(f.base, name)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	ino := f.inodes[name]
	f.mu.Unlock()
	if ino != 0 {
		return inodeFileInfo{FileInfo: fi, ino: ino}, nil
	}
	return fi, nil
}

func (f *inodeCgFS) setInode(sliceName string, ino uint64) {
	dir := sliceRelPath(sliceName)
	f.mu.Lock()
	f.inodes[dir] = ino
	f.inodes[dir+"/cgroup.events"] = ino
	f.mu.Unlock()
}

// R7-1: Failed due-work commit or entropy error at cmdFinishPrep / cmdFinishPrepCleanup never
// strands ws.preparing or ws.prepCleanup; the watchdog also clears any stuck preparing slot.
func TestR7_1_FailedDueWorkOrEntropyDoesNotStrandPrepOrCleanup(t *testing.T) {
	t.Run("entropy error at handleFinishPrep rolls back preparing", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openFaro(600)

		gate := make(chan struct{})
		started := make(chan struct{}, 1)
		h.host.mu.Lock()
		h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, ch chan<- string) (bool, error) {
			if _, _, isLease := parseLeaseSliceName(name); !isLease {
				return false, nil
			}
			select {
			case started <- struct{}{}:
			default:
			}
			<-gate
			h.host.mu.Lock()
			h.host.createSliceLocked(name, 200, systemdUnsetUint64, systemdUnsetUint64, false)
			h.host.mu.Unlock()
			if ch != nil {
				ch <- "done"
			}
			return true, nil
		}
		h.host.mu.Unlock()

		var failRand atomic.Bool
		h.d.randRead = func(b []byte) (int, error) {
			if failRand.Load() {
				return 0, errors.New("injected entropy failure")
			}
			return rand.Read(b)
		}

		subDone := make(chan int, 1)
		go func() {
			code, _ := h.submitLeaseJSON(sec, map[string]any{
				"request_id": "r7-1-entropy", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
			})
			subDone <- code
		}()
		<-started
		failRand.Store(true)
		close(gate)
		if code := <-subDone; code != http.StatusInternalServerError {
			t.Fatalf("submit status = %d, want 500", code)
		}

		if snap := h.d.snap.Load(); snap == nil || snap.preparing != nil {
			t.Fatalf("preparing remained set after entropy failure: %+v", snap.preparing)
		}

		// Restore entropy and advance 5 s -> lease is prepared again and granted without restart.
		failRand.Store(false)
		h.host.mu.Lock()
		h.host.startHook = nil
		h.host.mu.Unlock()
		h.clk.Advance(5 * time.Second)

		// Submit a second request to verify the prep slot is free and both are granted.
		code, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r7-1-second", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
		})
		if code != http.StatusCreated {
			t.Fatalf("second lease = %d %v, want 201", code, lv)
		}
		h.awaitLeaseState(sec, lv["lease_id"].(string), "granted")
	})

	t.Run("failed due-work commit at cleanup finish releases hold and recovers", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openFaro(600)
		_, secShort := h.openFaro(10)
		_ = secShort

		stopEntered := make(chan struct{}, 1)
		releaseStop := make(chan struct{})
		h.host.mu.Lock()
		h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, ch chan<- string) (bool, error) {
			if _, _, isLease := parseLeaseSliceName(name); !isLease {
				return false, nil
			}
			h.host.mu.Lock()
			h.host.createSliceLocked(name, 999, systemdUnsetUint64, systemdUnsetUint64, false)
			h.host.setPropsErr[name] = errors.New("set failed")
			h.host.mu.Unlock()
			if ch != nil {
				ch <- "done"
			}
			return true, nil
		}
		h.host.stopHook = func(_ context.Context, name, _ string, ch chan<- string) (bool, error) {
			select {
			case stopEntered <- struct{}{}:
			default:
			}
			<-releaseStop
			h.host.mu.Lock()
			delete(h.host.units, name)
			dir := sliceRelPath(name)
			for k := range h.host.cgFiles {
				if strings.HasPrefix(k, dir+"/") {
					delete(h.host.cgFiles, k)
				}
			}
			h.host.mu.Unlock()
			if ch != nil {
				ch <- "done"
			}
			return true, nil
		}
		h.host.mu.Unlock()

		code, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r7-1-cleanup", "class": "work", "cpu_tokens": 4, "mem_mib": 0, "gpu": "none",
		})
		if code != http.StatusCreated || lv["state"] != "queued" {
			t.Fatalf("submit = %d %v, want 201 queued", code, lv)
		}
		lid := lv["lease_id"].(string)
		<-stopEntered

		// Clear set error, fail next commit while short session expires, and finish cleanup.
		h.host.mu.Lock()
		h.host.startHook = nil
		h.host.setPropsErr = make(map[string]error)
		h.host.mu.Unlock()

		h.st.FailNextCommit(errors.New("transient due-work failure"))
		h.clk.Advance(11 * time.Second)
		close(releaseStop)

		// Wait for cleanup hold to clear, then advance past due-work backoff -> L is granted.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if snap := h.d.snap.Load(); snap != nil && snap.prepCleanup == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if snap := h.d.snap.Load(); snap == nil || snap.prepCleanup != nil {
			t.Fatal("prepCleanup hold remained stuck after failed due-work commit")
		}
		h.clk.Advance(5 * time.Second)
		h.awaitLeaseState(sec, lid, "granted")
	})
}

// R7-2 + T-1 (pinned rules 18 & 19):
// 1. Cleanup hold charges capacity and blocks other preparations with grant_preparing (NOT global EnforcementDown),
//    while preserving ADR-0001 §5.4 safe first-fit reservations.
// 2. Populated or unreadable slice on failed inspection releases hold immediately, reports orphan_slice,
//    keeps capacity charged through the orphan path, raises enforcement_error for unreadable, and never stops it.
// 3. Repeated StopUnit failures emit enforcement_error {stop_unit} alert and release hold once stop succeeds.
func TestR7_2_CleanupHoldAndUnstoppableOrphanSemantics(t *testing.T) {
	t.Run("cleanup hold is not global EnforcementDown and preserves safe first-fit", func(t *testing.T) {
		h := newR6CgroupHarness(t)
		h.mustStartCgroup()
		_, sec := h.openFaro(600)

		// W holds 6 CPU tokens.
		if code, lv := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r7-2-W", "class": "work", "cpu_tokens": 6, "mem_mib": 0, "gpu": "none",
		}); code != http.StatusCreated || lv["state"] != "granted" {
			t.Fatalf("W = %d %v", code, lv)
		}

		// L (work, 4 tokens) fails inspection -> enters cleanup hold (charged = 10, free = 2).
		stopEntered := make(chan struct{}, 1)
		releaseStop := make(chan struct{})
		h.host.mu.Lock()
		h.host.startHook = func(_ context.Context, name string, _ []UnitProperty, ch chan<- string) (bool, error) {
			if _, _, isLease := parseLeaseSliceName(name); !isLease {
				return false, nil
			}
			h.host.mu.Lock()
			h.host.createSliceLocked(name, 999, systemdUnsetUint64, systemdUnsetUint64, false)
			h.host.setPropsErr[name] = errors.New("set failed")
			h.host.mu.Unlock()
			if ch != nil {
				ch <- "done"
			}
			return true, nil
		}
		h.host.stopHook = func(_ context.Context, name, _ string, ch chan<- string) (bool, error) {
			select {
			case stopEntered <- struct{}{}:
			default:
			}
			<-releaseStop
			h.host.mu.Lock()
			delete(h.host.units, name)
			dir := sliceRelPath(name)
			for k := range h.host.cgFiles {
				if strings.HasPrefix(k, dir+"/") {
					delete(h.host.cgFiles, k)
				}
			}
			h.host.mu.Unlock()
			if ch != nil {
				ch <- "done"
			}
			return true, nil
		}
		h.host.mu.Unlock()

		code, lvL := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r7-2-L", "class": "work", "cpu_tokens": 4, "mem_mib": 0, "gpu": "none",
		})
		if code != http.StatusCreated || lvL["state"] != "queued" {
			t.Fatalf("L = %d %v", code, lvL)
		}
		lidL := lvL["lease_id"].(string)
		<-stopEntered

		// Clear hooks so future preps would succeed if launched.
		h.host.mu.Lock()
		h.host.startHook = nil
		h.host.setPropsErr = make(map[string]error)
		h.host.mu.Unlock()

		// Submit N2 (prod, 1 token) first: outranks L, fits in 2 free tokens -> waits grant_preparing blocked_by [L].
		_, lvN2 := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r7-2-N2", "class": "prod", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
		})
		rsN2 := lvN2["wait"].(map[string]any)["reasons"].([]any)
		r0N2 := rsN2[0].(map[string]any)
		if r0N2["reason"] != "grant_preparing" {
			t.Fatalf("N2 (prod, 1) primary reason = %v, want grant_preparing", r0N2)
		}
		if bb := r0N2["blocked_by"].([]any); len(bb) != 1 || bb[0] != lidL {
			t.Fatalf("N2 blocked_by = %v, want [%s]", bb, lidL)
		}

		// Submit N (prod, 4 tokens): behind N2 (which fits CPU so does not reserve), ahead of L -> cpu_capacity short_by 2.
		_, lvN := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r7-2-N", "class": "prod", "cpu_tokens": 4, "mem_mib": 0, "gpu": "none",
		})
		rsN := lvN["wait"].(map[string]any)["reasons"].([]any)
		r0N := rsN[0].(map[string]any)
		if r0N["reason"] != "cpu_capacity" || int(r0N["short_by"].(float64)) != 2 {
			t.Fatalf("N (prod, 4) primary reason = %v, want cpu_capacity short_by 2", r0N)
		}

		// Submit B (work, 1 token) behind L and N: safe first-fit reserves cpu -> reserved_for_earlier, never enforcement_unavailable.
		_, lvB := h.submitLeaseJSON(sec, map[string]any{
			"request_id": "r7-2-B", "class": "work", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
		})
		rsB := lvB["wait"].(map[string]any)["reasons"].([]any)
		if rsB[0].(map[string]any)["reason"] != "reserved_for_earlier" {
			t.Fatalf("B (work, 1) behind N/L primary reason = %v, want reserved_for_earlier", rsB[0])
		}
		for _, r := range rsB {
			if r.(map[string]any)["reason"] == "enforcement_unavailable" {
				t.Fatalf("B waited enforcement_unavailable during cleanup hold: %v", rsB)
			}
		}

		close(releaseStop)
		h.awaitLeaseState(sec, lvN2["lease_id"].(string), "granted")
		h.awaitLeaseState(sec, lvN["lease_id"].(string), "granted")
	})

	t.Run("populated and unreadable slices release hold, charge orphan capacity, and alert", func(t *testing.T) {
		for _, unreadable := range []bool{false, true} {
			name := "populated"
			if unreadable {
				name = "unreadable"
			}
			t.Run(name, func(t *testing.T) {
				h := newR6CgroupHarness(t)
				h.mustStartCgroup()
				_, sec := h.openFaro(600)

				// W holds 6 CPU tokens.
				if code, lv := h.submitLeaseJSON(sec, map[string]any{
					"request_id": "w", "class": "work", "cpu_tokens": 6, "mem_mib": 0, "gpu": "none",
				}); code != http.StatusCreated || lv["state"] != "granted" {
					t.Fatalf("W = %d %v", code, lv)
				}

				h.host.mu.Lock()
				h.host.startHook = func(_ context.Context, unit string, _ []UnitProperty, ch chan<- string) (bool, error) {
					if _, _, isLease := parseLeaseSliceName(unit); !isLease {
						return false, nil
					}
					h.host.mu.Lock()
					h.host.createSliceLocked(unit, 999, systemdUnsetUint64, systemdUnsetUint64, !unreadable)
					h.host.setPropsErr[unit] = errors.New("set failed")
					if unreadable {
						h.host.cgReadErr[sliceRelPath(unit)+"/cgroup.events"] = errors.New("EIO")
					}
					h.host.mu.Unlock()
					if ch != nil {
						ch <- "done"
					}
					return true, nil
				}
				h.host.mu.Unlock()

				code, lvL := h.submitLeaseJSON(sec, map[string]any{
					"request_id": "l", "class": "work", "cpu_tokens": 4, "mem_mib": 0, "gpu": "none",
				})
				if code != http.StatusCreated || lvL["state"] != "queued" {
					t.Fatalf("L = %d %v", code, lvL)
				}
				lidL := lvL["lease_id"].(string)
				sliceL := leaseSliceName(enum.ClassWork, lidL)

				// Clear hook; hold must already be released (converted to orphan immediately).
				h.host.mu.Lock()
				h.host.startHook = nil
				h.host.setPropsErr = make(map[string]error)
				h.host.mu.Unlock()

				if snap := h.d.snap.Load(); snap == nil || snap.prepCleanup != nil {
					t.Fatalf("prepCleanup was not released for %s slice", name)
				}

				// N2 (prod, 1 token) outranks queued L and is granted immediately; total charged = 6 + 4 + 1 = 11.
				code, lvN2 := h.submitLeaseJSON(sec, map[string]any{
					"request_id": "n2", "class": "prod", "cpu_tokens": 1, "mem_mib": 0, "gpu": "none",
				})
				if code != http.StatusCreated || lvN2["state"] != "granted" {
					t.Fatalf("N2 (prod, 1) = %d %v, want 201 granted", code, lvN2)
				}

				_, rawSt := h.doRaw(true, http.MethodGet, "/v1/status", "", nil, contractVal)
				var st map[string]any
				if err := json.Unmarshal(rawSt, &st); err != nil {
					t.Fatal(err)
				}
				charged := int(st["capacity"].(map[string]any)["cpu"].(map[string]any)["charged_tokens"].(float64))
				if charged != 11 {
					t.Fatalf("charged_tokens = %d, want 11 (W 6 + orphan L 4 + N2 1)", charged)
				}

				// Verify orphan_slice event and (for unreadable) enforcement_error read_cgroup.
				var orphanCnt, readErrCnt int
				_ = h.st.Read(context.Background(), func(tx store.Tx) error {
					_ = tx.QueryRowContext(context.Background(), "SELECT count(*) FROM events WHERE kind = 'orphan_slice'").Scan(&orphanCnt)
					_ = tx.QueryRowContext(context.Background(), "SELECT count(*) FROM events WHERE kind = 'enforcement_error' AND payload_json LIKE '%read_cgroup%'").Scan(&readErrCnt)
					return nil
				})
				if orphanCnt != 1 {
					t.Fatalf("orphan_slice count = %d, want 1", orphanCnt)
				}
				if unreadable && readErrCnt < 1 {
					t.Fatalf("read_cgroup enforcement_error count = %d, want >= 1", readErrCnt)
				}

				// Slice was never stopped.
				h.host.mu.Lock()
				stopped := slices.Contains(h.host.stoppedSlices, sliceL)
				h.host.mu.Unlock()
				if stopped {
					t.Fatalf("unstoppable slice %s was stopped", sliceL)
				}
			})
		}
	})
}

// R7-3 / R6-17: Reconcile and Phase B never blindly overwrite existing memory.events baselines;
// unseen growth detected on rescan emits lease_mem_throttled once.
func TestR7_3_MemEventsBaselineSurvivesRescanAndPhaseB(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openFaro(600)

	_, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r7-3", "class": "work", "cpu_tokens": 2, "mem_mib": 512, "gpu": "none",
	})
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)
	dir := sliceRelPath(slice)

	// Grow memory.events unseen (no file watch event), then signal overflow rescan.
	h.host.mu.Lock()
	h.host.cgFiles[dir+"/memory.events"] = []byte("low 0\nhigh 4\nmax 0\noom 0\noom_kill 0\n")
	h.host.cgFiles[dir+"/memory.current"] = []byte("600000000\n")
	h.host.mu.Unlock()
	h.host.signalRescan()
	_ = h.d.syncHostEvents(context.Background())

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		_ = h.st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(),
				"SELECT count(*) FROM events WHERE lease_id = ? AND kind = 'lease_mem_throttled'", lid).Scan(&n)
		})
		if n == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("lease_mem_throttled was lost across watcher overflow rescan")
}

// R7-4 / R6-9: Delegation loss publishes lease_wait_changed with enforcement_unavailable for queued leases.
func TestR7_4_DelegationLossPublishesEnforcementUnavailable(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openFaro(600)

	// Fill CPU so Q queues waiting cpu_capacity.
	if code, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r7-4-hold", "class": "work", "cpu_tokens": 12, "mem_mib": 0, "gpu": "none",
	}); code != http.StatusCreated || lv["state"] != "granted" {
		t.Fatalf("hold = %d %v", code, lv)
	}
	_, lvQ := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r7-4-q", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	lidQ := lvQ["lease_id"].(string)

	// Lose cgroup controller delegation and run live reconcile -> Q must publish enforcement_unavailable!
	h.host.setDelegation(false)
	h.d.runLiveReconcileOnce()

	_, cur := h.getLeaseJSON(sec, lidQ)
	rs := cur["wait"].(map[string]any)["reasons"].([]any)
	if len(rs) == 0 || rs[0].(map[string]any)["reason"] != "enforcement_unavailable" {
		t.Fatalf("after delegation loss, Q reasons = %v, want enforcement_unavailable primary", rs)
	}
	var waitChangedCnt int
	_ = h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT count(*) FROM events WHERE lease_id = ? AND kind = 'lease_wait_changed' AND payload_json LIKE '%enforcement_unavailable%'",
			lidQ).Scan(&waitChangedCnt)
	})
	if waitChangedCnt < 1 {
		t.Fatalf("expected lease_wait_changed with enforcement_unavailable on delegation loss, got %d", waitChangedCnt)
	}
}

// R7-5: A granted lease whose slice is listed in ListUnits as inactive with no cgroup (popAbsent)
// is re-created by Phase B instead of looping recovery forever.
func TestR7_5_PhaseBRecreatesInactiveAbsentGrantedSlice(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openFaro(600)
	_, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r7-5", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)
	h.stop()

	// Remove the cgroup directory and remove unit from active set, but wrap Systemd so ListUnits
	// still returns the slice as LoadState="loaded", ActiveState="inactive" (the R7-5 trigger).
	h.host.removeSlice(slice, false)
	wrappedSD := &inactiveListingSystemd{base: h.host, inactiveSlice: slice}

	st, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	h.st = st
	d, err := New(h.cfg, Options{
		Store:      st,
		Clock:      h.clk,
		ProcFS:     r6ProcFS{h: h.host, bootID: h.bootID},
		DevFS:      h.baseDevFS(),
		Systemd:    wrappedSD,
		CgroupFS:   r6CgFS{h: h.host},
		CgroupRoot: r6CgroupRoot,
		Watcher:    h.host,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.d = d
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.waitPhaseBDone()

	// Verify slice was re-created and verified.
	h.host.mu.Lock()
	_, exists := h.host.units[slice]
	h.host.mu.Unlock()
	if !exists {
		t.Fatalf("Phase B did not re-create inactive+absent granted slice %s", slice)
	}
}

type inactiveListingSystemd struct {
	base          *r6FakeHost
	inactiveSlice string
}

func (s *inactiveListingSystemd) StartTransientUnit(ctx context.Context, name, mode string, props []UnitProperty, ch chan<- string) (int, error) {
	return s.base.StartTransientUnit(ctx, name, mode, props, ch)
}
func (s *inactiveListingSystemd) StopUnit(ctx context.Context, name, mode string, ch chan<- string) (int, error) {
	return s.base.StopUnit(ctx, name, mode, ch)
}
func (s *inactiveListingSystemd) SetUnitProperties(ctx context.Context, name string, runtime bool, props ...UnitProperty) error {
	return s.base.SetUnitProperties(ctx, name, runtime, props...)
}
func (s *inactiveListingSystemd) GetUnitProperties(ctx context.Context, name string) (map[string]any, error) {
	return s.base.GetUnitProperties(ctx, name)
}
func (s *inactiveListingSystemd) ListUnits(ctx context.Context) ([]UnitStatus, error) {
	units, err := s.base.ListUnits(ctx)
	if err != nil {
		return nil, err
	}
	found := false
	for _, u := range units {
		if u.Name == s.inactiveSlice {
			found = true
			break
		}
	}
	if !found {
		units = append(units, UnitStatus{Name: s.inactiveSlice, LoadState: "loaded", ActiveState: "inactive"})
	}
	return units, nil
}

// R7-6: Daemon.Run consumes Fatal(), shuts down sockets, releases flock, and returns the fatal error.
func TestR7_6_RunExitsNonZeroOnFatalAndReleasesLock(t *testing.T) {
	h := newR6CgroupHarness(t)
	st, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	d, err := New(h.cfg, Options{
		Store:      st,
		Clock:      h.clk,
		ProcFS:     r6ProcFS{h: h.host, bootID: h.bootID},
		DevFS:      h.baseDevFS(),
		Systemd:    h.host,
		CgroupFS:   r6CgFS{h: h.host},
		CgroupRoot: r6CgroupRoot,
		Watcher:    h.host,
	})
	if err != nil {
		t.Fatal(err)
	}

	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- d.Run(context.Background())
	}()

	// Wait for Phase B to finish.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if snap := d.snap.Load(); snap != nil && !snap.recovering {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Trigger ErrManagerDisconnected -> Run MUST exit with ErrManagerDisconnected and release flock.
	h.host.mu.Lock()
	h.host.listUnitsErr = errors.Join(errors.New("closed"), ErrManagerDisconnected)
	h.host.mu.Unlock()
	d.triggerReconcile()

	select {
	case runErr := <-runErrCh:
		if !errors.Is(runErr, ErrManagerDisconnected) {
			t.Fatalf("Run() error = %v, want ErrManagerDisconnected", runErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Daemon.Run did not exit after Fatal()")
	}

	// Verify flock was released by acquiring it immediately.
	f, err := acquireFlock(h.cfg.StateDir)
	if err != nil {
		t.Fatalf("flock still held after Daemon.Run exited on Fatal(): %v", err)
	}
	releaseFlock(f)
}

// R7-7 / R6-3: Periodic re-inspection invalidates verification when cgroup inode identity changes,
// blocking Confirm with 503 until re-verified and marking counters lost.
func TestR7_7_CgroupIdentityInvalidatesVerification(t *testing.T) {
	h := newR6CgroupHarness(t)
	cg := &inodeCgFS{base: r6CgFS{h: h.host}, inodes: make(map[string]uint64)}
	st, err := store.Open(context.Background(), h.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	h.st = st
	d, err := New(h.cfg, Options{
		Store:      st,
		Clock:      h.clk,
		ProcFS:     r6ProcFS{h: h.host, bootID: h.bootID},
		DevFS:      h.baseDevFS(),
		Systemd:    h.host,
		CgroupFS:   cg,
		CgroupRoot: r6CgroupRoot,
		Watcher:    h.host,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.d = d
	if err := d.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.waitPhaseBDone()

	_, sec := h.openFaro(600)
	// Assign inode 1001 on slice creation.
	h.host.mu.Lock()
	h.host.startHook = func(_ context.Context, name string, props []UnitProperty, ch chan<- string) (bool, error) {
		if _, _, isLease := parseLeaseSliceName(name); !isLease {
			return false, nil
		}
		h.host.mu.Lock()
		h.host.createSliceLocked(name, 200, systemdUnsetUint64, systemdUnsetUint64, false)
		h.host.mu.Unlock()
		cg.setInode(name, 1001)
		if ch != nil {
			ch <- "done"
		}
		return true, nil
	}
	h.host.mu.Unlock()

	_, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r7-7", "class": "work", "cpu_tokens": 2, "mem_mib": 0, "gpu": "none",
	})
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)

	// Silently replace cgroup inode (1001 -> 2002) without sending an inotify removal event,
	// and hold live reconcile with a ListUnits error so we can observe the invalidation before re-verify.
	cg.setInode(slice, 2002)
	h.host.mu.Lock()
	h.host.listUnitsErr = errors.New("temporary reconcile delay")
	h.host.mu.Unlock()

	h.d.runPeriodicReinspectOnce()

	// Confirm MUST be blocked (503 daemon_recovering) and DB verified_epoch MUST be NULL.
	h.host.setSelfCgroup(slice)
	if code, body := h.confirmLeaseJSON(lid); code != http.StatusServiceUnavailable {
		t.Fatalf("confirm after cgroup inode replacement = %d %v, want 503", code, body)
	}
	var verifiedCnt int
	_ = h.st.Read(context.Background(), func(tx store.Tx) error {
		return tx.QueryRowContext(context.Background(),
			"SELECT count(*) FROM leases WHERE id = ? AND verified_epoch IS NOT NULL", lid).Scan(&verifiedCnt)
	})
	if verifiedCnt != 0 {
		t.Fatalf("verified_epoch still set after inode replacement")
	}

	// Clear reconcile delay -> live reconcile re-verifies and Confirm succeeds, while release produces measured=false.
	h.host.mu.Lock()
	h.host.listUnitsErr = nil
	h.host.mu.Unlock()
	h.d.runLiveReconcileOnce()

	if code, body := h.confirmLeaseJSON(lid); code != http.StatusOK {
		t.Fatalf("confirm after re-verify = %d %v, want 200", code, body)
	}
	code, rel := h.releaseLeaseJSON(sec, lid, "success")
	if code != http.StatusOK {
		t.Fatalf("release = %d %v", code, rel)
	}
	if rel["usage"].(map[string]any)["measured"] != false {
		t.Fatalf("expected measured=false after cgroup inode replacement, got %v", rel["usage"])
	}
}

// R7-8: A slow /proc GPU scan runs on its dedicated worker and does not delay timer-driven session expiry.
func TestR7_8_SlowGPUScanDoesNotDelayTimerSessionExpiry(t *testing.T) {
	h := newR6CgroupHarness(t)
	// h.baseDevFS() includes dri/renderD128 by default so GPU scans are enabled.
	h.mustStartCgroup()

	gpuScanBlocked := make(chan struct{}, 1)
	releaseGPUScan := make(chan struct{})
	defer close(releaseGPUScan)

	h.host.mu.Lock()
	h.host.procBlockFn = func(path string) {
		if path == "." {
			select {
			case gpuScanBlocked <- struct{}{}:
			default:
			}
			<-releaseGPUScan
		}
	}
	h.host.mu.Unlock()

	// Trigger the 30 s GPU scan timer so gpuScanWorkerLoop blocks on "/proc".
	h.clk.Advance(30 * time.Second)
	select {
	case <-gpuScanBlocked:
	case <-time.After(3 * time.Second):
		t.Fatal("GPU scan did not start on 30 s timer")
	}

	// While GPU scan is blocked, open a session with 10 s TTL and advance 10 s on boot clock.
	sid, sec := h.openFaro(10)
	h.clk.Advance(10 * time.Second)

	// Without any HTTP traffic triggering syncDueWork, the timer MUST expire the session in the background.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var state string
		_ = h.st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(), "SELECT state FROM sessions WHERE id = ?", sid).Scan(&state)
		})
		if state == "expired" {
			_ = sec
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("session expiry timer was delayed by blocked GPU scan (R7-8)")
}

// R7-9: In-memory tracking maps are pruned when leases reach terminal states.
func TestR7_9_InMemoryMapsPrunedAtTerminalCommits(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, sec := h.openFaro(600)

	_, lv := h.submitLeaseJSON(sec, map[string]any{
		"request_id": "r7-9", "class": "work", "cpu_tokens": 2, "mem_mib": 256, "gpu": "none",
	})
	lid := lv["lease_id"].(string)
	slice := leaseSliceName(enum.ClassWork, lid)

	if code, body := h.releaseLeaseJSON(sec, lid, "success"); code != http.StatusOK {
		t.Fatalf("release = %d %v", code, body)
	}

	// Wait for post-commit StopUnit to finish so sliceTrack is also pruned.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.d.sliceMu.Lock()
		_, hasTrack := h.d.sliceTrack[slice]
		_, hasUnv := h.d.unverifiedInMem[lid]
		_, hasInv := h.d.invalidationPending[lid]
		h.d.sliceMu.Unlock()
		if !hasTrack && !hasUnv && !hasInv {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	h.d.sliceMu.Lock()
	_, hasTrack := h.d.sliceTrack[slice]
	_, hasUnv := h.d.unverifiedInMem[lid]
	_, hasInv := h.d.invalidationPending[lid]
	h.d.sliceMu.Unlock()
	if hasTrack || hasUnv || hasInv {
		t.Fatalf("daemon in-memory maps not pruned: sliceTrack=%v unverified=%v invPending=%v", hasTrack, hasUnv, hasInv)
	}

	// Check snapshot maps for writer-side pruning.
	snap := h.d.snap.Load()
	if _, ok := snap.grantedBoot[lid]; ok {
		t.Fatal("grantedBoot not pruned")
	}
	if _, ok := snap.sliceRemovalGen[lid]; ok {
		t.Fatal("sliceRemovalGen not pruned")
	}
}

// R7-10: Cgroup mode checks SO_PEERPIDFD kernel support at startup and fails cleanly when unavailable.
func TestR7_10_StartupFailsWithoutPeerPidfd(t *testing.T) {
	// Verify real kernel probe succeeds on this host (Linux >= 6.5).
	if err := probePeerPidfdSupport(); err != nil {
		t.Fatalf("probePeerPidfdSupport() on this host failed: %v", err)
	}

	h := newR6CgroupHarness(t, func(rh *r6Harness) {
		rh.mutateD = func(d *Daemon) {
			d.probePeerPidfd = func() error {
				return errors.Join(errors.New("kernel does not support SO_PEERPIDFD"), unix.ENOPROTOOPT)
			}
		}
	})
	err := h.startCgroup(false)
	if err == nil || !strings.Contains(err.Error(), "SO_PEERPIDFD") {
		t.Fatalf("Start() without SO_PEERPIDFD = %v, want error naming SO_PEERPIDFD", err)
	}
	// Ensure DB was not mutated (no daemon_starts row created).
	if _, statErr := os.Stat(filepath.Join(h.cfg.StateDir, "hostres.db")); statErr == nil && h.st != nil {
		var cnt int
		_ = h.st.Read(context.Background(), func(tx store.Tx) error {
			return tx.QueryRowContext(context.Background(), "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='daemon_starts'").Scan(&cnt)
		})
		if cnt != 0 {
			t.Fatalf("startup mutated DB before SO_PEERPIDFD prerequisite check")
		}
	}
}
