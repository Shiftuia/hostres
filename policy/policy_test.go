package policy_test

import (
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/policy"
)

func intPtr(v int) *int { return &v }

func TestTimeoutFallbackPrunesVanishedHolders(t *testing.T) {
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
		// Previous holder "H" is already gone at the exact tick the timeout fires.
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
	if len(d.TimedOut[0].Wait[0].BlockedBy) != 0 {
		t.Fatalf("kept BlockedBy = %v, want empty (vanished holder pruned)", d.TimedOut[0].Wait[0].BlockedBy)
	}
}

func TestCgroupPickTriggersPostStateTryOnceTimeout(t *testing.T) {
	// Q1 (prod, 4 CPU, GPU) is blocked only on GPU (fits on 12 free CPU).
	// Q2 (work, 10 CPU) is picked for preparation, dropping free CPU to 2.
	// On the post-state, Q1 no longer fits on CPU, so Q1 reserves CPU against Q3 (try-once, 1 CPU).
	// Q3 must time out in this pass (with reserved_for_earlier on CPU) so a second pass is idempotent.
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
		Queued: []policy.Queued{
			{ID: "Q1", Seq: 2, Need: policy.Need{Class: contractv1.ClassProd, Tenant: contractv1.TenantFaro, CPU: 4, GPU: true}},
			{ID: "Q2", Seq: 3, Need: policy.Need{Class: contractv1.ClassWork, Tenant: contractv1.TenantFaro, CPU: 10}},
			{ID: "Q3", Seq: 4, Need: policy.Need{Class: contractv1.ClassBg, Tenant: contractv1.TenantAdhoc, CPU: 1}, WaitTimeoutS: intPtr(0)},
		},
	}

	d := policy.Pass(s, 0)
	if d.Prepare != "Q2" {
		t.Fatalf("Prepare = %q, want Q2", d.Prepare)
	}
	if len(d.TimedOut) != 1 || d.TimedOut[0].LeaseID != "Q3" {
		t.Fatalf("TimedOut = %+v, want [Q3]", d.TimedOut)
	}
	if len(d.TimedOut[0].Wait) == 0 || d.TimedOut[0].Wait[0].Reason != contractv1.WaitReasonReservedForEarlier {
		t.Fatalf("Q3 kept wait = %+v, want reserved_for_earlier", d.TimedOut[0].Wait)
	}
}
