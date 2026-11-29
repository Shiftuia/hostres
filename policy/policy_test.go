package policy_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/policy"
)

func intPtr(v int) *int { return &v }

func TestTimeoutFallbackPreservesHistoricalHolders(t *testing.T) {
	resCPU := contractv1.ResourceCPU
	short := int64(2)
	s := policy.Snapshot{
		Mode:                    contractv1.ModeSlots,
		CPUCapacity:             12,
		MemBudgetMiB:            40_960,
		MemAvailableMiB:         40_960,
		MemLiveFloorMiB:         2_048,
		HasGPU:                  true,
		InteractiveMaxPerTenant: 1,
		// Previous holder "H" released at the exact tick T's timeout fires (R3-5).
		Queued: []policy.Queued{
			{
				ID:           "T",
				Seq:          2,
				Need:         policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantFaro, CPU: 2},
				WaitTimeoutS: intPtr(10),
				MarkMs:       0,
				Published: []policy.Reason{{
					Reason:    contractv1.WaitReasonCPUCapacity,
					Resource:  &resCPU,
					ShortBy:   &short,
					BlockedBy: []string{"H"},
				}},
			},
		},
	}

	d := policy.Pass(s, 10_000)
	if len(d.TimedOut) != 1 || d.TimedOut[0].LeaseID != "T" {
		t.Fatalf("TimedOut = %+v, want T", d.TimedOut)
	}
	if len(d.TimedOut[0].Wait) != 1 || d.TimedOut[0].Wait[0].Reason != contractv1.WaitReasonCPUCapacity {
		t.Fatalf("kept Wait = %+v, want cpu_capacity", d.TimedOut[0].Wait)
	}
	if got := d.TimedOut[0].Wait[0].BlockedBy; len(got) != 1 || got[0] != "H" {
		t.Fatalf("kept BlockedBy = %v, want [H] (historical holder retained)", got)
	}
}

func TestCgroupPickTriggersPostStateTryOnceTimeout(t *testing.T) {
	// Q1 (prod, 4 CPU, GPU) is blocked only on GPU (fits on 12 free CPU).
	// Q2 (work, 10 CPU) is picked for preparation, dropping free CPU to 2.
	// On the post-state, Q1 no longer fits on CPU, so Q1 reserves CPU against N=2000 try-once
	// waiters (1 CPU each) after Q2 (R3-12 linear single forward scan).
	const nWaiters = 2000
	queued := make([]policy.Queued, 0, 2+nWaiters)
	queued = append(queued,
		policy.Queued{ID: "Q1", Seq: 2, Need: policy.Need{Class: contractv1.ClassProd, Tenant: contractv1.TenantFaro, CPU: 4, GPU: true}},
		policy.Queued{ID: "Q2", Seq: 3, Need: policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantFaro, CPU: 10}},
	)
	for i := range nWaiters {
		queued = append(queued, policy.Queued{
			ID:           fmt.Sprintf("T%04d", i),
			Seq:          int64(4 + i),
			Need:         policy.Need{Class: contractv1.ClassBg, Tenant: contractv1.TenantAdhoc, CPU: 1},
			WaitTimeoutS: intPtr(0),
		})
	}
	s := policy.Snapshot{
		Mode:                    contractv1.ModeCgroup,
		CPUCapacity:             12,
		MemBudgetMiB:            40_960,
		MemAvailableMiB:         40_960,
		MemLiveFloorMiB:         2_048,
		HasGPU:                  true,
		InteractiveMaxPerTenant: 1,
		Charged: []policy.Charged{
			{ID: "H", Seq: 1, Need: policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantFaro, GPU: true}},
		},
		Queued: queued,
	}

	start := time.Now()
	d := policy.Pass(s, 0)
	elapsed := time.Since(start)
	if d.Prepare != "Q2" {
		t.Fatalf("Prepare = %q, want Q2", d.Prepare)
	}
	if len(d.TimedOut) != nWaiters {
		t.Fatalf("len(TimedOut) = %d, want %d", len(d.TimedOut), nWaiters)
	}
	for _, out := range d.TimedOut {
		if len(out.Wait) == 0 || out.Wait[0].Reason != contractv1.WaitReasonReservedForEarlier {
			t.Fatalf("%s kept wait = %+v, want reserved_for_earlier", out.LeaseID, out.Wait)
		}
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Pass took %v for %d post-state try-once waiters; expected linear scan", elapsed, nWaiters)
	}
}

func TestGuardPreventsEmptyReasonPositiveFold(t *testing.T) {
	// R3-7: if a caller violates the single-clock-reading invariant (MarkMs < nowMs with Published == nil),
	// ExitFold and Pass refuse to produce an unpersistable Fold{Reason: "", Ms: >0}.
	q := policy.Queued{
		ID:     "Q",
		Seq:    1,
		Need:   policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantFaro, CPU: 1},
		MarkMs: 1_000,
	}
	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if r := recover(); r == nil {
				t.Errorf("%s did not panic on empty-reason positive fold", name)
			}
		}()
		fn()
	}
	assertPanics("ExitFold", func() {
		_ = policy.ExitFold(q, 1_001)
	})
	assertPanics("Pass", func() {
		_ = policy.Pass(policy.Snapshot{
			Mode:                    contractv1.ModeSlots,
			CPUCapacity:             12,
			MemBudgetMiB:            40_960,
			MemAvailableMiB:         40_960,
			MemLiveFloorMiB:         2_048,
			HasGPU:                  true,
			InteractiveMaxPerTenant: 1,
			Queued:                  []policy.Queued{q},
		}, 1_001)
	})
}

func TestAbsentGPUWithSurvivingHolderReportsNoBlockersOrETA(t *testing.T) {
	// R4-23: restart with HasGPU=false, a surviving charged GPU lease H with MaxHoldS,
	// and a queued GPU waiter Q. Q must be fenced with gpu_held, blocked_by=[], eta_at=nil.
	s := policy.Snapshot{
		Mode:                    contractv1.ModeSlots,
		CPUCapacity:             12,
		MemBudgetMiB:            40_960,
		MemAvailableMiB:         40_960,
		MemLiveFloorMiB:         2_048,
		HasGPU:                  false,
		InteractiveMaxPerTenant: 1,
		Charged: []policy.Charged{
			{
				ID:        "H",
				Seq:       1,
				Need:      policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantFaro, GPU: true},
				GrantedMs: 1_000,
				MaxHoldS:  intPtr(600),
			},
		},
		Queued: []policy.Queued{
			{
				ID:     "Q",
				Seq:    2,
				Need:   policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantFaro, GPU: true},
				MarkMs: 5_000,
			},
		},
	}

	d := policy.Pass(s, 5_000)
	if len(d.Granted) != 0 || d.Prepare != "" {
		t.Fatalf("GPU waiter granted/prepared with HasGPU=false: %+v", d)
	}
	if len(d.Waits) != 1 || d.Waits[0].LeaseID != "Q" || len(d.Waits[0].Reasons) == 0 {
		t.Fatalf("unexpected waits: %+v", d.Waits)
	}
	r := d.Waits[0].Reasons[0]
	if r.Reason != contractv1.WaitReasonGPUHeld {
		t.Fatalf("reason = %q, want gpu_held", r.Reason)
	}
	if len(r.BlockedBy) != 0 {
		t.Fatalf("BlockedBy = %v, want [] when GPU is absent", r.BlockedBy)
	}
	if r.EtaMs != nil {
		t.Fatalf("EtaMs = %d, want nil when GPU is absent", *r.EtaMs)
	}
}

// TestPrepHoldBlocksNewPrepWithoutGlobalEnforcementDown pins R7-2 / step-4 rule 18:
// a cleanup hold charges capacity and blocks other preparations with grant_preparing
// without acting as EnforcementDown, while still honoring safe first-fit reservations.
func TestPrepHoldBlocksNewPrepWithoutGlobalEnforcementDown(t *testing.T) {
	s := policy.Snapshot{
		Mode:                    contractv1.ModeCgroup,
		CPUCapacity:             12,
		MemBudgetMiB:            32_000,
		MemAvailableMiB:         32_000,
		MemLiveFloorMiB:         2_048,
		HasGPU:                  true,
		InteractiveMaxPerTenant: 1,
		Paused:                  map[contractv1.Class]bool{},
		PrepHold:                &policy.Preparation{LeaseID: "L", StartedMs: 0},
		Charged: []policy.Charged{
			{ID: "W", Seq: 1, Need: policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantFaro, CPU: 6}},
			{ID: "L", Seq: 2, Need: policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantVariants, CPU: 4}},
		},
		Queued: []policy.Queued{
			{ID: "N2", Seq: 3, MarkMs: 1_000, Need: policy.Need{Class: contractv1.ClassProd, Tenant: contractv1.TenantVideoStudio, CPU: 1}},
			{ID: "N", Seq: 4, MarkMs: 1_000, Need: policy.Need{Class: contractv1.ClassProd, Tenant: contractv1.TenantVideoStudio, CPU: 4}},
			{ID: "L", Seq: 2, MarkMs: 1_000, Need: policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantVariants, CPU: 4}, RetryAtMs: 5_000},
		},
	}

	d := policy.Pass(s, 1_000)
	if d.Prepare != "" {
		t.Fatalf("Prepare = %q, want empty while PrepHold is active", d.Prepare)
	}
	waitByID := make(map[string][]policy.Reason, len(d.Waits))
	for _, w := range d.Waits {
		waitByID[w.LeaseID] = w.Reasons
	}
	if rs := waitByID["N2"]; len(rs) != 1 || rs[0].Reason != contractv1.WaitReasonGrantPreparing || len(rs[0].BlockedBy) != 1 || rs[0].BlockedBy[0] != "L" {
		t.Fatalf("N2 reasons = %+v, want grant_preparing blocked_by [L]", rs)
	}
	if rs := waitByID["N"]; len(rs) == 0 || rs[0].Reason != contractv1.WaitReasonCPUCapacity || rs[0].ShortBy == nil || *rs[0].ShortBy != 2 {
		t.Fatalf("N reasons = %+v, want cpu_capacity short_by 2", rs)
	}
	if rs := waitByID["L"]; len(rs) == 0 || rs[0].Reason != contractv1.WaitReasonEnforcementUnavailable {
		t.Fatalf("L reasons = %+v, want enforcement_unavailable primary", rs)
	}
}
