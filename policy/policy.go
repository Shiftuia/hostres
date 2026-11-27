// Package policy implements the pure hostres scheduler, admission rules, wait accounting,
// and reclaim policy helpers (ADR-0001 §4, §5, §7.1, §8; NFR-5, NFR-15).
package policy

import (
	"cmp"
	"slices"

	"github.com/Shiftuia/hostres/contractv1"
)

const (
	prepareBoundMs int64 = 10_000
	tryOnceBoundMs int64 = 10_000
)

// Need is the resource demand and scheduling class of a lease.
type Need struct {
	Class  contractv1.Class
	Tenant contractv1.Tenant
	CPU    int
	MemMiB int64
	GPU    bool
}

// Charged is a lease currently holding capacity (granted or draining).
type Charged struct {
	ID        string
	Seq       int64
	Need      Need
	GrantedMs int64
	MaxHoldS  *int
}

// Queued is a lease waiting in the queue.
type Queued struct {
	ID           string
	Seq          int64
	Need         Need
	WaitTimeoutS *int
	Folded       map[contractv1.WaitReason]int64
	MarkMs       int64
	Published    []Reason
	RetryAtMs    int64
}

// Preparation identifies the single lease whose cgroup slice is currently being prepared.
type Preparation struct {
	LeaseID   string
	StartedMs int64
}

// Snapshot is the complete immutable input to a scheduler pass.
type Snapshot struct {
	Mode                    contractv1.Mode
	CPUCapacity             int
	MemBudgetMiB            int64
	MemAvailableMiB         int64
	MemLiveFloorMiB         int64
	HasGPU                  bool
	InteractiveMaxPerTenant int
	Paused                  map[contractv1.Class]bool
	Recovering              bool
	EnforcementDown         bool
	GPULockDelayUntilMs     int64
	Preparing               *Preparation
	Charged                 []Charged
	Queued                  []Queued
}

// Reason is one entry of a lease's live wait status.
type Reason struct {
	Reason    contractv1.WaitReason
	Resource  *contractv1.Resource
	ShortBy   *int64
	BlockedBy []string
	EtaMs     *int64
}

// Fold records wait duration to add to lease_waits[Reason] when Ms > 0.
type Fold struct {
	Reason contractv1.WaitReason
	Ms     int64
}

// Exit records a lease leaving the queue (timed_out or slots-mode granted).
type Exit struct {
	LeaseID string
	Fold    Fold
	Wait    []Reason
}

// Wait is the computed wait status for a lease remaining queued after a pass.
type Wait struct {
	LeaseID string
	Reasons []Reason
	Changed bool
	Fold    Fold
}

// Decisions is the deterministic output of Pass.
type Decisions struct {
	TimedOut []Exit
	Granted  []Exit
	Prepare  string
	Waits    []Wait
	NextMs   int64
}

// Recovered is the reclaim phase A policy decision for one queued lease.
type Recovered struct {
	LeaseID string
	Cancel  bool
	Fold    Fold
}

// Rank returns the priority rank of a class: interactive 0, prod 1, work 2, bg 3.
func Rank(c contractv1.Class) int {
	switch c {
	case contractv1.ClassInteractive:
		return 0
	case contractv1.ClassProd:
		return 1
	case contractv1.ClassWork:
		return 2
	case contractv1.ClassBg:
		return 3
	default:
		return 4
	}
}

// CPUWeight maps CPU tokens to systemd CPUWeight: clamp(tokens * 100, 1, 10000), or 100 when tokens <= 0.
func CPUWeight(cpuTokens int) int {
	if cpuTokens <= 0 {
		return 100
	}
	w := cpuTokens * 100
	if w < 1 {
		return 1
	}
	if w > 10_000 {
		return 10_000
	}
	return w
}

// MemLimits returns MemoryHigh and MemoryMax MiB for a lease (0, 0 when memMiB <= 0).
func MemLimits(memMiB int64, maxPct int) (highMiB, maxMiB int64) {
	if memMiB <= 0 {
		return 0, 0
	}
	return memMiB, (memMiB*int64(maxPct) + 99) / 100
}

// Admit checks static enqueue rules against snapshot capacity and class permissions (ADR-0001 §5.2).
// It returns nil if the request may be enqueued, or the rejection EndReason otherwise.
func Admit(s Snapshot, n Need) *contractv1.EndReason {
	if n.Class == contractv1.ClassInteractive && n.Tenant != contractv1.TenantVariants {
		r := contractv1.EndReasonClassNotAllowed
		return &r
	}
	if n.CPU > s.CPUCapacity || n.MemMiB > s.MemBudgetMiB || (n.GPU && !s.HasGPU) {
		r := contractv1.EndReasonInfeasible
		return &r
	}
	return nil
}

// Waited returns the total waited time in milliseconds: sum(Folded) + (nowMs - MarkMs).
func Waited(q Queued, nowMs int64) int64 {
	sum := nowMs - q.MarkMs
	for _, v := range q.Folded {
		sum += v
	}
	return sum
}

// Eligible returns waited time minus time attributed to class_paused, clamped at 0 (FR-31).
func Eligible(q Queued, nowMs int64) int64 {
	waited := Waited(q, nowMs)
	paused := q.Folded[contractv1.WaitReasonClassPaused]
	if len(q.Published) > 0 && q.Published[0].Reason == contractv1.WaitReasonClassPaused {
		paused += nowMs - q.MarkMs
	}
	el := waited - paused
	if el < 0 {
		return 0
	}
	return el
}

// ExitFold computes the fold for a lease leaving the queue outside a pass (ADR-0001 §5.4).
func ExitFold(q Queued, nowMs int64) Fold {
	ms := nowMs - q.MarkMs
	if ms > 0 && len(q.Published) > 0 {
		return Fold{Reason: q.Published[0].Reason, Ms: ms}
	}
	return Fold{Ms: ms}
}

// Recover computes the reclaim phase A policy actions for queued leases (ADR-0001 §5.4, §8).
func Recover(queued []Queued, nowMs int64, reset bool) []Recovered {
	order := sortedQueued(queued)
	out := make([]Recovered, len(order))
	for i, q := range order {
		if reset {
			out[i] = Recovered{LeaseID: q.ID, Cancel: true}
			continue
		}
		out[i] = Recovered{
			LeaseID: q.ID,
			Cancel:  false,
			Fold: Fold{
				Reason: contractv1.WaitReasonDaemonRecovering,
				Ms:     nowMs - q.MarkMs,
			},
		}
	}
	return out
}

func sortedQueued(qs []Queued) []Queued {
	out := slices.Clone(qs)
	slices.SortFunc(out, func(a, b Queued) int {
		if c := cmp.Compare(Rank(a.Need.Class), Rank(b.Need.Class)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Seq, b.Seq); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}

func sortedCharged(cs []Charged) []Charged {
	out := slices.Clone(cs)
	slices.SortFunc(out, func(a, b Charged) int {
		if c := cmp.Compare(a.Seq, b.Seq); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return out
}
