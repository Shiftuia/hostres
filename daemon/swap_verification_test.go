//go:build linux

package daemon

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1/enum"
	"github.com/Shiftuia/hostres/internal/livewait"
)

func TestLeaseGrantRejectsIneffectiveSwapLimit(t *testing.T) {
	h := newR6CgroupHarness(t)
	h.mustStartCgroup()
	_, secret := h.openClient(300)
	h.host.mu.Lock()
	h.host.getPropsHook = func(_ context.Context, name string) (map[string]any, error, bool) {
		if _, _, isLease := parseLeaseSliceName(name); isLease {
			h.host.mu.Lock()
			// The manager reports the requested zero while the kernel still allows swap.
			if u := h.host.units[name]; u != nil {
				u.swapWriteBlocked = true
				h.host.cgFiles[sliceRelPath(name)+"/memory.swap.max"] = []byte("max\n")
			}
			h.host.mu.Unlock()
		}
		return nil, nil, false
	}
	h.host.mu.Unlock()

	code, lease := h.submitLeaseJSON(secret, swapLeaseRequest())
	if code != http.StatusCreated || lease["state"] != "queued" {
		t.Fatalf("submit with MemorySwapMax=0 and memory.swap.max=max: HTTP %d, state %v, want 201 queued", code, lease["state"])
	}
	wait, _ := lease["wait"].(map[string]any)
	reasons, _ := wait["reasons"].([]any)
	if len(reasons) == 0 || reasons[0].(map[string]any)["reason"] != "enforcement_unavailable" {
		t.Fatalf("wait reasons = %v, want enforcement_unavailable", reasons)
	}
}

func TestLeaseConfirmRejectsIneffectiveSwapLimit(t *testing.T) {
	for _, scenario := range []string{"first_confirm", "replay"} {
		t.Run(scenario, func(t *testing.T) {
			h := newR6CgroupHarness(t)
			h.mustStartCgroup()
			id, slice := grantSwapTestLease(t, h)
			h.host.setSelfCgroup(slice)
			// Finish startup inspection before changing the kernel limit without a watcher notification.
			reconcileSwapTestSlice(t, h)
			if scenario == "replay" {
				if code, body := h.confirmLeaseJSON(id); code != http.StatusOK {
					t.Fatalf("confirm with swap disabled: HTTP %d %v, want 200", code, body)
				}
			}

			h.host.mu.Lock()
			h.host.cgFiles[sliceRelPath(slice)+"/memory.swap.max"] = []byte("max\n")
			h.host.mu.Unlock()
			assertSwapConfirm(t, h, id, false)
		})
	}
}

func TestLeaseGrantCorrectsSwapOnUnitExists(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		swapEnabled bool
		blocked     bool
		wantState   string
	}{
		{name: "dbus_only", wantState: "granted"},
		{name: "legacy_slice", swapEnabled: true, wantState: "granted"},
		{name: "ineffective_correction", swapEnabled: true, blocked: true, wantState: "queued"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h := newR6CgroupHarness(t)
			log := recordSwapCorrections(h)
			h.mustStartCgroup()
			_, secret := h.openClient(300)
			h.host.mu.Lock()
			h.host.startHook = func(_ context.Context, name string, props []UnitProperty, _ chan<- string) (bool, error) {
				if _, _, isLease := parseLeaseSliceName(name); isLease {
					memHigh := systemdUnsetUint64
					for _, prop := range props {
						if prop.Name == "MemoryHigh" {
							memHigh = prop.Value.(uint64)
						}
					}
					h.host.mu.Lock()
					h.host.createSliceLocked(name, 200, memHigh, 192<<20, false)
					u := h.host.units[name]
					u.memSwapMax = systemdUnsetUint64
					u.swapWriteBlocked = scenario.blocked
					if scenario.swapEnabled {
						h.host.cgFiles[sliceRelPath(name)+"/memory.swap.max"] = []byte("max\n")
					}
					h.host.mu.Unlock()
				}
				// The normal fake start finds the pre-existing empty slice and returns UnitExists.
				return false, nil
			}
			h.host.mu.Unlock()

			code, lease := h.submitLeaseJSON(secret, swapLeaseRequest())
			if code != http.StatusCreated {
				t.Fatalf("submit after UnitExists: HTTP %d, want 201", code)
			}
			slice := leaseSliceName(enum.ClassWork, lease["lease_id"].(string))
			log.assertCorrection(t, slice, false)
			if lease["state"] != scenario.wantState {
				t.Errorf("state after UnitExists with ineffective correction=%t: got %v, want %s", scenario.blocked, lease["state"], scenario.wantState)
			}
			if !scenario.blocked {
				assertEffectiveSwapLimit(t, h, slice, "0\n")
			}
		})
	}
}

func TestLiveReconcileVerifiesLeaseSwapLimit(t *testing.T) {
	testChargedLeaseSwapVerification(t, false)
}

func TestPhaseBVerifiesLeaseSwapLimitOnRestart(t *testing.T) {
	testChargedLeaseSwapVerification(t, true)
}

func testChargedLeaseSwapVerification(t *testing.T, restart bool) {
	t.Helper()
	for _, scenario := range []struct {
		name        string
		busEnabled  bool
		swapEnabled bool
		blocked     bool
	}{
		{name: "dbus_only", busEnabled: true},
		{name: "kernel_only", swapEnabled: true},
		{name: "legacy_slice", busEnabled: true, swapEnabled: true},
		{name: "ineffective_correction", busEnabled: true, swapEnabled: true, blocked: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			h := newR6CgroupHarness(t)
			log := recordSwapCorrections(h)
			h.mustStartCgroup()
			id, slice := grantSwapTestLease(t, h)
			h.host.setPopulated(slice, true, false)
			h.host.setSelfCgroup(slice)
			oldEpoch := h.d.currentEpoch()
			if restart {
				h.stop()
			}
			h.host.mu.Lock()
			if scenario.busEnabled {
				h.host.units[slice].memSwapMax = systemdUnsetUint64
			}
			if scenario.swapEnabled {
				h.host.cgFiles[sliceRelPath(slice)+"/memory.swap.max"] = []byte("max\n")
			}
			h.host.units[slice].swapWriteBlocked = scenario.blocked
			h.host.mu.Unlock()

			if restart {
				h.mustStartCgroup()
				if h.d.currentEpoch() <= oldEpoch {
					t.Fatal("restart did not advance the daemon epoch")
				}
			} else {
				reconcileSwapTestSlice(t, h)
			}
			log.assertCorrection(t, slice, restart)
			if scenario.blocked {
				assertEffectiveSwapLimit(t, h, slice, "max\n")
				assertSwapVerification(t, h, id, false)

				// A later read can verify this same slice once the kernel limit actually changes.
				h.host.mu.Lock()
				h.host.cgFiles[sliceRelPath(slice)+"/memory.swap.max"] = []byte("0\n")
				h.host.mu.Unlock()
				reconcileSwapTestSlice(t, h)
				log.assertCorrection(t, slice, restart)
			}
			assertEffectiveSwapLimit(t, h, slice, "0\n")
			assertSwapVerification(t, h, id, true)
		})
	}
}

func swapLeaseRequest() map[string]any {
	return map[string]any{
		"request_id": "swap-verification", "class": "work", "cpu_tokens": 2, "mem_mib": 128, "gpu": "none",
	}
}

func grantSwapTestLease(t *testing.T, h *r6Harness) (string, string) {
	t.Helper()
	_, secret := h.openClient(300)
	code, lease := h.submitLeaseJSON(secret, swapLeaseRequest())
	if code != http.StatusCreated || lease["state"] != "granted" {
		t.Fatalf("submit with swap disabled: HTTP %d, state %v, want 201 granted", code, lease["state"])
	}
	id := lease["lease_id"].(string)
	return id, leaseSliceName(enum.ClassWork, id)
}

func reconcileSwapTestSlice(t *testing.T, h *r6Harness) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), livewait.Limit())
	defer cancel()
	h.host.signalRescan()
	if err := h.d.syncHostEvents(ctx); err != nil {
		t.Fatal(err)
	}
	for h.d.isWatcherRescanPending() {
		if ctx.Err() != nil {
			t.Fatal("live reconcile did not acknowledge the watcher rescan")
		}
		time.Sleep(time.Millisecond)
	}
}

func assertEffectiveSwapLimit(t *testing.T, h *r6Harness, slice, want string) {
	t.Helper()
	h.host.mu.Lock()
	got := string(h.host.cgFiles[sliceRelPath(slice)+"/memory.swap.max"])
	h.host.mu.Unlock()
	if got != want {
		t.Errorf("memory.swap.max = %q, want %q", got, want)
	}
}

func assertSwapVerification(t *testing.T, h *r6Harness, id string, wantVerified bool) {
	t.Helper()
	lease, ok := h.d.chargedLease(id)
	if !ok || lease.State != "granted" {
		t.Fatalf("lease after inspection: charged=%t state=%q, want granted", ok, lease.State)
	}
	epoch := h.d.currentEpoch()
	if got := lease.VerifiedEpoch.Valid && lease.VerifiedEpoch.Int64 == epoch; got != wantVerified {
		t.Errorf("verified_epoch = %v at epoch %d, want verified=%t", lease.VerifiedEpoch, epoch, wantVerified)
	}
	assertSwapConfirm(t, h, id, wantVerified)
}

func assertSwapConfirm(t *testing.T, h *r6Harness, id string, wantVerified bool) {
	t.Helper()
	code, body := h.confirmLeaseJSON(id)
	if wantVerified {
		if code != http.StatusOK {
			t.Errorf("confirm after enforcing memory.swap.max=0: HTTP %d %v, want 200", code, body)
		}
	} else if code != http.StatusServiceUnavailable || body["code"] != "daemon_recovering" {
		t.Errorf("confirm with memory.swap.max=max: HTTP %d, code %v, want 503 daemon_recovering", code, body["code"])
	}
}

type swapCorrection struct {
	props      []UnitProperty
	recovering bool
}

type swapCorrectionLog struct {
	mu    sync.Mutex
	calls map[string][]swapCorrection
}

type swapRecordingSystemd struct {
	Systemd
	d   *Daemon
	log *swapCorrectionLog
}

func recordSwapCorrections(h *r6Harness) *swapCorrectionLog {
	log := &swapCorrectionLog{calls: make(map[string][]swapCorrection)}
	h.mutateD = func(d *Daemon) {
		d.opts.Systemd = swapRecordingSystemd{Systemd: d.opts.Systemd, d: d, log: log}
	}
	return log
}

func (s swapRecordingSystemd) SetUnitProperties(ctx context.Context, name string, runtime bool, props ...UnitProperty) error {
	snap := s.d.snap.Load()
	s.log.mu.Lock()
	s.log.calls[name] = append(s.log.calls[name], swapCorrection{props: slices.Clone(props), recovering: snap.recovering})
	s.log.mu.Unlock()
	return s.Systemd.SetUnitProperties(ctx, name, runtime, props...)
}

func (l *swapCorrectionLog) assertCorrection(t *testing.T, slice string, wantRecovering bool) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	calls := l.calls[slice]
	if len(calls) != 1 {
		t.Errorf("SetUnitProperties calls for lease slice = %d, want one correction with MemorySwapMax=0", len(calls))
		return
	}
	assertLeaseSwapLimit(t, calls[0].props)
	if calls[0].recovering != wantRecovering {
		t.Errorf("SetUnitProperties observed recovering=%t, want %t", calls[0].recovering, wantRecovering)
	}
}
