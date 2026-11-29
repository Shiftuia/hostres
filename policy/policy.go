// Package policy implements the pure hostres scheduler, admission rules, wait accounting,
// and reclaim policy helpers (docs/ARCHITECTURE.md §1, §5, §6, §7; NFR-5, NFR-15).
//
// Writer invariant (R3-7): the single writer enqueues a request (MarkMs = now, Published = nil)
// and runs its first Pass on the same boot-clock reading inside one transaction, so Published is
// populated before time advances and no fold ever adds positive duration under an empty reason.
package policy

import (
	"cmp"
	"slices"

	"github.com/Shiftuia/hostres/contractv1/enum"
)

const (
	prepareBoundMs int64 = 10_000
	tryOnceBoundMs int64 = 10_000
)

// Need is the resource demand and scheduling class of a lease.
type Need struct {
	Class  enum.Class
	Tenant string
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
	Folded       map[enum.WaitReason]int64
	MarkMs       int64
	Published    []Reason
	RetryAtMs    int64
	MaxHoldS     *int
}

// Preparation identifies the single lease whose cgroup slice is currently being prepared.
type Preparation struct {
	LeaseID   string
	StartedMs int64
}

// Snapshot is the complete immutable input to a scheduler pass.
type Snapshot struct {
	Mode                    enum.Mode
	CPUCapacity             int
	MemBudgetMiB            int64
	MemAvailableMiB         int64
	MemLiveFloorMiB         int64
	HasGPU                  bool
	InteractiveMaxPerTenant int
	Paused                  map[enum.Class]bool
	Recovering              bool
	EnforcementDown         bool
	GPULockDelayUntilMs     int64
	Preparing               *Preparation
	PrepHold                *Preparation
	Charged                 []Charged
	Queued                  []Queued
}

// Reason is one entry of a lease's live wait status.
type Reason struct {
	Reason    enum.WaitReason
	Resource  *enum.Resource
	ShortBy   *int64
	BlockedBy []string
	EtaMs     *int64
}

// Fold records wait duration to add to lease_waits[Reason] when Ms > 0.
type Fold struct {
	Reason enum.WaitReason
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
func Rank(c enum.Class) int {
	switch c {
	case enum.ClassInteractive:
		return 0
	case enum.ClassProd:
		return 1
	case enum.ClassWork:
		return 2
	case enum.ClassBg:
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

// adhocTenant is the token-less tenant; it may not request interactive (docs/SPEC.md FR-12).
const adhocTenant = "adhoc"

// Admit checks static enqueue rules against snapshot capacity and class permissions (docs/SPEC.md FR-11/FR-12).
// It returns nil if the request may be enqueued, or the rejection EndReason otherwise.
func Admit(s Snapshot, n Need) *enum.EndReason {
	if n.Class == enum.ClassInteractive && n.Tenant == adhocTenant {
		r := enum.EndReasonClassNotAllowed
		return &r
	}
	if n.CPU > s.CPUCapacity || n.MemMiB > s.MemBudgetMiB || (n.GPU && !s.HasGPU) {
		r := enum.EndReasonInfeasible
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
	paused := q.Folded[enum.WaitReasonClassPaused]
	if len(q.Published) > 0 && q.Published[0].Reason == enum.WaitReasonClassPaused {
		paused += nowMs - q.MarkMs
	}
	el := waited - paused
	if el < 0 {
		return 0
	}
	return el
}

// ExitFold computes the fold for a lease leaving the queue outside a pass (docs/ARCHITECTURE.md §5).
// It enforces the R3-7 invariant: a positive fold duration must always carry a non-empty primary
// reason (the writer enqueues and runs the first pass on one boot-clock reading).
func ExitFold(q Queued, nowMs int64) Fold {
	ms := nowMs - q.MarkMs
	if ms <= 0 {
		return Fold{Ms: 0}
	}
	if len(q.Published) == 0 || q.Published[0].Reason == "" {
		panic("policy: cannot fold positive wait time without a published primary reason")
	}
	return Fold{Reason: q.Published[0].Reason, Ms: ms}
}

// Recover computes the reclaim phase A policy actions for queued leases (docs/ARCHITECTURE.md §5, §7).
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
				Reason: enum.WaitReasonDaemonRecovering,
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
