package ui

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
)

const unknownFormatMsg = "hostres answered in a format this page does not know"

const maxLabelDisplayLen = 48

// pageData is the template's view model; every field is already formatted for display.
type pageData struct {
	HostID              string
	Mode                string
	ContractVersion     string
	Now                 string
	BootID              string
	InstanceFull        string
	StartedAgo          string
	StartedAtRaw        string
	Period              string
	PeriodLinks         []periodLink
	Headline            headline
	HealthError         string
	StatusError         string
	MetricsError        string
	SummaryError        string
	Capacity            capacityView
	Leases              []leaseRow
	LeasesMoreN         int
	Switches            []switchRow
	OpenNow             []string
	Notable             []notableRow
	NotableRest         []notableRow
	NotableRestN        int
	NotableMoreN        int
	IncompleteNotice    string
	Groups              []groupRow
	OtherGroup          *groupRow
	HistoryHostWarnings int
	HistoryHostAlerts   int
	HistoryTotalLeases  int
}

type periodLink struct {
	Label  string
	Href   string
	Active bool
}

type capacityView struct {
	Present            bool
	CPUText            string
	CPUCharged         int
	CPUCap             int
	MemText            string
	MemCharged         int
	MemCap             int
	GPUPresent         bool
	GPUHeld            bool
	GPUText            string
	GPUScanUnavailable bool
	PSIKnown           bool
	PSICPUBp           int
	PSIMemBp           int
	PSICPUText         string
	PSIMemText         string
}

// leaseRow is one row of the single merged leases table: granted and draining
// leases in status order, then queued leases by wait.position. State names the
// badge/CSS role ("running", "granted", "draining" or "waiting"); the *Sort
// fields back the script's client-side column sort (data-sort), set only when
// Has* is true (a cell without a value carries none).
type leaseRow struct {
	RowIndex      int
	State         string
	StatusText    string
	Spinner       bool
	Tenant        string
	Label         string
	FullLabel     string
	Class         string
	CPUTokens     int
	MemMiB        int
	GPU           string
	HasWaited     bool
	WaitedSort    int
	WaitedText    string
	HasHeld       bool
	HeldSort      int
	HeldText      string
	ReasonText    string
	ReasonTitle   string
	HasTimesOut   bool
	TimesOutSort  int
	TimesOutText  string
	TimesOutTitle string
	Position      int
}

type switchRow struct {
	Key, Value, Source, Actor, ReasonCode, Note, At string
}

type notableRow struct {
	At       string
	Kind     string
	Severity string
	Source   string
	Facts    string
}

func pluralize(word string, n int) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func labelOrUnlabeled(l *contractv1.Label) string {
	if l == nil {
		return "unlabeled"
	}
	return string(*l)
}

// truncateLabel shortens a display label to at most n runes, appending an ellipsis;
// the untruncated text still appears in the cell's title attribute.
func truncateLabel(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func parseTimestamp(s string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02T15:04:05.000Z", s)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// formatAgo renders a positive duration as a single coarse unit ("3d ago", "4h ago", ...).
func formatAgo(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d/(24*time.Hour)))
	case d >= time.Hour:
		return fmt.Sprintf("%dh ago", int(d/time.Hour))
	case d >= time.Minute:
		return fmt.Sprintf("%dm ago", int(d/time.Minute))
	default:
		return fmt.Sprintf("%ds ago", int(d/time.Second))
	}
}

// formatRemaining renders a positive duration until a deadline as "<h>h <m>m" or "<m>m".
func formatRemaining(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	h := int(d / time.Hour)
	m := int((d % time.Hour) / time.Minute)
	if h > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	return fmt.Sprintf("%dm", m)
}

// buildHeaderMeta derives the header's instance id and relative/absolute started time from
// health, using now (the injected clock) so the relative text is deterministic under test.
func buildHeaderMeta(health *contractv1.Health, now time.Time) (instanceFull, startedAgo, startedAtRaw string) {
	if health == nil {
		return "", "", ""
	}
	instanceFull = string(health.InstanceID)
	startedAtRaw = string(health.StartedAt)
	if t, ok := parseTimestamp(startedAtRaw); ok {
		startedAgo = formatAgo(now.Sub(t))
	}
	return instanceFull, startedAgo, startedAtRaw
}

func ifaceStr(v interface{}) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func ifaceInt(v interface{}) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			return 0, false
		}
		return int(f), true
	}
	return 0, false
}

// leaseLabelByID renders "<label> (<tenant>)" for a lease found by id, else a generic fallback.
func leaseLabelByID(leases []contractv1.LeaseView, id string) string {
	for _, l := range leases {
		if string(l.LeaseID) == id {
			return fmt.Sprintf("%s (%s)", labelOrUnlabeled(l.Request.HolderLabel), string(l.Tenant))
		}
	}
	return "another lease"
}

// leaseSourceText renders a notable event's lease as "<label> (<tenant>)", preferring the
// summary's notable_lease_sources (covers an ended lease) and falling back to live status
// for an older summary reply that omits the additive field.
func leaseSourceText(id string, sources contractv1.SummaryNotableLeaseSources, leases []contractv1.LeaseView) string {
	if src, ok := sources[id]; ok {
		return fmt.Sprintf("%s (%s)", labelOrUnlabeled(src.Label), string(src.Tenant))
	}
	return leaseLabelByID(leases, id)
}

func shortByStr(v *int) string {
	if v == nil {
		return "some"
	}
	return strconv.Itoa(*v)
}

// reasonText renders one wait reason as display text; the shared lenient decoder maps an
// unrecognized wait reason to "unknown", which this default case displays.
func reasonText(w contractv1.WaitStatusReasonsElem, leases []contractv1.LeaseView) string {
	switch w.Reason {
	case contractv1.WaitReasonCPUCapacity:
		return fmt.Sprintf("needs %s more CPU tokens", shortByStr((*int)(w.ShortBy)))
	case contractv1.WaitReasonMemCapacity:
		return fmt.Sprintf("needs %s more MiB", shortByStr((*int)(w.ShortBy)))
	case contractv1.WaitReasonMemLiveFloor:
		return fmt.Sprintf("needs %s more MiB to protect the live floor", shortByStr((*int)(w.ShortBy)))
	case contractv1.WaitReasonGPUHeld:
		return "GPU held by " + blockerLabel(w.BlockedBy, leases)
	case contractv1.WaitReasonGPULockDelay:
		return "GPU lock delay after the previous holder"
	case contractv1.WaitReasonClassPaused:
		return "class is paused"
	case contractv1.WaitReasonInteractiveTenantLimit:
		return "interactive limit reached for this tenant"
	case contractv1.WaitReasonReservedForEarlier:
		return "reserved for an earlier request"
	case contractv1.WaitReasonDaemonRecovering:
		return "daemon recovering"
	case contractv1.WaitReasonEnforcementUnavailable:
		return "enforcement unavailable"
	case contractv1.WaitReasonGrantPreparing:
		return "another grant is preparing"
	default:
		return string(w.Reason)
	}
}

// reasonShortLabel is a terse resource label for the rule-7 "longest wait" summary.
func reasonShortLabel(reason contractv1.WaitReason) string {
	switch reason {
	case contractv1.WaitReasonCPUCapacity:
		return "CPU"
	case contractv1.WaitReasonMemCapacity, contractv1.WaitReasonMemLiveFloor:
		return "memory"
	case contractv1.WaitReasonGPUHeld, contractv1.WaitReasonGPULockDelay:
		return "GPU"
	case contractv1.WaitReasonClassPaused:
		return "paused"
	case contractv1.WaitReasonInteractiveTenantLimit:
		return "interactive limit"
	case contractv1.WaitReasonReservedForEarlier:
		return "reserved"
	case contractv1.WaitReasonDaemonRecovering:
		return "recovering"
	case contractv1.WaitReasonEnforcementUnavailable:
		return "enforcement"
	case contractv1.WaitReasonGrantPreparing:
		return "preparing"
	default:
		return string(reason)
	}
}

func blockerLabel(blockedBy []contractv1.UUID, leases []contractv1.LeaseView) string {
	if len(blockedBy) == 0 {
		return "another lease"
	}
	return leaseLabelByID(leases, string(blockedBy[0]))
}

func formatDurationMs(ms int) string {
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
}

func degradedCheckText(check contractv1.HealthChecksElemCheck) string {
	switch check {
	case contractv1.HealthChecksElemCheckDbusReachable:
		return "systemd not reachable over D-Bus"
	case contractv1.HealthChecksElemCheckModePrerequisites:
		return "cgroup prerequisites not met"
	case contractv1.HealthChecksElemCheckClassSlicesPresent:
		return "class slices missing"
	case contractv1.HealthChecksElemCheckGPUScan:
		return "GPU scan failing"
	default:
		return string(check) + " failing"
	}
}

// degradedReasons lists every failed health check's reason (headline rule 4).
func degradedReasons(checks []contractv1.HealthChecksElem) string {
	var reasons []string
	for _, c := range checks {
		if c.Result != contractv1.HealthChecksElemResultFailed {
			continue
		}
		reasons = append(reasons, degradedCheckText(c.Check))
	}
	if len(reasons) == 0 {
		return "a health check is failing"
	}
	return strings.Join(reasons, "; ")
}

type pauseEntry struct {
	key  contractv1.SwitchKey
	name string
}

var pauseOrder = []pauseEntry{
	{contractv1.SwitchKeyPauseInteractive, "interactive"},
	{contractv1.SwitchKeyPauseProd, "prod"},
	{contractv1.SwitchKeyPauseWork, "work"},
	{contractv1.SwitchKeyPauseBg, "bg"},
}

// populatedUnleasedSlices returns the unleased slices that are actually occupied; an
// unpopulated slice is a leftover empty cgroup, not a running payload.
func populatedUnleasedSlices(status *contractv1.Status) []contractv1.UnleasedSlice {
	var out []contractv1.UnleasedSlice
	for _, s := range status.UnleasedSlices {
		if s.Populated {
			out = append(out, s)
		}
	}
	return out
}

// summaryTotals sums warnings and alerts across the summary's host, every group and the
// other remainder, for the headline's non-zero period suffix.
func summaryTotals(summary *contractv1.Summary) (warnings, alerts int) {
	if summary == nil {
		return 0, 0
	}
	warnings, alerts = summary.Host.Warnings, summary.Host.Alerts
	for _, g := range summary.Groups {
		warnings += g.Warnings
		alerts += g.Alerts
	}
	if summary.Other != nil {
		warnings += summary.Other.Warnings
		alerts += summary.Other.Alerts
	}
	return warnings, alerts
}

// longestWaitState is the typed rule-7 longest-wait candidate: found distinguishes a
// real zero-duration wait from no queued lease carrying a wait at all.
type longestWaitState struct {
	found  bool
	ms     int
	reason contractv1.WaitReason
}

func longestWait(leases []contractv1.LeaseView) longestWaitState {
	var best longestWaitState
	for _, l := range leases {
		if l.State != contractv1.LeaseStateQueued || l.Wait == nil {
			continue
		}
		if !best.found || l.Wait.EligibleWaitMs > best.ms {
			var reason contractv1.WaitReason
			if len(l.Wait.Reasons) > 0 {
				reason = l.Wait.Reasons[0].Reason
			}
			best = longestWaitState{found: true, ms: l.Wait.EligibleWaitMs, reason: reason}
		}
	}
	return best
}

// joinNonEmpty joins the non-empty parts with sep, dropping absent ones structurally
// instead of leaving a trailing separator.
func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

// drainingCount counts leases that outlived their own end (headline rule 5).
func drainingCount(leases []contractv1.LeaseView) int {
	n := 0
	for _, l := range leases {
		if l.State == contractv1.LeaseStateDraining {
			n++
		}
	}
	return n
}

// pausedClasses lists the paused classes in display order (headline rule 6).
func pausedClasses(status *contractv1.Status) []string {
	var paused []string
	for _, pe := range pauseOrder {
		for _, sw := range status.Switches {
			if sw.Key == pe.key && sw.Value == 1 {
				paused = append(paused, pe.name)
			}
		}
	}
	return paused
}

// leaseCounts tallies running (granted or draining) and queued leases (headline rule 7).
func leaseCounts(leases []contractv1.LeaseView) (running, waiting int) {
	for _, l := range leases {
		switch l.State {
		case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
			running++
		case contractv1.LeaseStateQueued:
			waiting++
		default:
		}
	}
	return running, waiting
}

// headlineState names which of the 7 precedence rules produced the headline.
type headlineState string

const (
	headlineStateFailing    headlineState = "failing"
	headlineStateRecovering headlineState = "recovering"
	headlineStateStarting   headlineState = "starting"
	headlineStateGPUAlert   headlineState = "gpu_alert"
	headlineStateDegraded   headlineState = "degraded"
	headlineStateWarning    headlineState = "warning"
	headlineStatePaused     headlineState = "paused"
	headlineStateOK         headlineState = "ok"
	headlineStateUnknown    headlineState = "unknown"
)

// headline is the page's single status line: State names which rule fired,
// Tone is its CSS class suffix, and Parts render in template order, the non-zero summary
// warning/alert period suffix being its own trailing part.
type headline struct {
	State headlineState
	Tone  string
	Parts []string
}

// buildHeadline evaluates the 7 headline rules in strict precedence order,
// builds their copy and tone, and appends the non-zero summary warning/alert suffix summed
// across host, groups and other. It is the single producer of the headline value; the page
// template owns escaping, rendering Tone and iterating Parts in order.
func buildHeadline(health *contractv1.Health, status *contractv1.Status, statusErrCode string, summary *contractv1.Summary, period string) headline {
	var state headlineState
	var tone, text string
	switch {
	// Rule 1: database not writable.
	case health != nil && health.Status == contractv1.HealthStatusFailing:
		state, tone, text = headlineStateFailing, "red", "FAILING: database not writable"
	// Rule 2: recovering / starting.
	case status != nil && status.Recovering:
		state, tone, text = headlineStateRecovering, "amber", "RECOVERING: grants wait for slice checks"
	case status == nil && statusErrCode == "daemon_recovering":
		state, tone, text = headlineStateStarting, "amber", "STARTING: daemon is starting, try again shortly"
	// Rule 3: GPU used outside a lease.
	case status != nil && len(status.Capacity.GPU.Scan.Unleased) > 0:
		unleased := status.Capacity.GPU.Scan.Unleased
		first := unleased[0]
		t := fmt.Sprintf("ALERT: GPU used outside a lease by %s (pid %d)", first.Comm, first.Pid)
		if len(unleased) > 1 {
			t += fmt.Sprintf(" (+%d more)", len(unleased)-1)
		}
		state, tone, text = headlineStateGPUAlert, "red", t
	// Rule 4: degraded health check.
	case health != nil && health.Status == contractv1.HealthStatusDegraded:
		state, tone, text = headlineStateDegraded, "amber", "DEGRADED: "+degradedReasons(health.Checks)
	// Rule 5: a lease or slice outlived its lease.
	case status != nil && drainingCount(status.Leases) > 0:
		n := drainingCount(status.Leases)
		state, tone, text = headlineStateWarning, "amber", fmt.Sprintf("WARNING: %d %s ended but processes still run", n, pluralize("lease", n))
	case status != nil && len(populatedUnleasedSlices(status)) > 0:
		unit := populatedUnleasedSlices(status)[0].Unit
		state, tone, text = headlineStateWarning, "amber", fmt.Sprintf("WARNING: %s unmanaged lease slice still running", string(unit))
	// Rule 6: a class is paused.
	case status != nil && len(pausedClasses(status)) > 0:
		state, tone, text = headlineStatePaused, "amber", "PAUSED: "+strings.Join(pausedClasses(status), ", ")
	// Rule 7: OK, with an optional longest-wait note.
	case status != nil:
		running, waiting := leaseCounts(status.Leases)
		switch {
		case running == 0 && waiting == 0:
			text = "OK: idle, nothing running or waiting"
		case waiting == 0:
			text = fmt.Sprintf("OK: %d %s running, nothing waiting", running, pluralize("lease", running))
		case running == 0:
			text = fmt.Sprintf("OK: 0 running, %d waiting", waiting)
		default:
			text = fmt.Sprintf("OK: %d running, %d waiting", running, waiting)
		}
		if waiting > 0 {
			if w := longestWait(status.Leases); w.found {
				reason := ""
				if w.reason != "" {
					reason = reasonShortLabel(w.reason)
				}
				text += " (" + joinNonEmpty(", ", "longest "+formatDurationMs(w.ms), reason) + ")"
			}
		}
		state, tone = headlineStateOK, "green"
	default:
		state, tone, text = headlineStateUnknown, "amber", "UNKNOWN: status unavailable"
	}

	parts := []string{text}
	if warnings, alerts := summaryTotals(summary); warnings > 0 || alerts > 0 {
		parts = append(parts, fmt.Sprintf(" — %d %s, %d %s in last %s",
			warnings, pluralize("warning", warnings), alerts, pluralize("alert", alerts), period))
	}
	return headline{State: state, Tone: tone, Parts: parts}
}

func gib(mib int) float64 { return float64(mib) / 1024 }

// psiValues reports whether PSI is known and, when it is, the raw basis-point
// meter values alongside their display percentages.
func psiValues(v interface{}) (known bool, cpuBp, memBp int, cpuText, memText string) {
	m, ok := v.(map[string]interface{})
	if !ok {
		return false, 0, 0, "—", "—"
	}
	cpuBp, _ = ifaceInt(m["cpu_some_avg10_bp"])
	memBp, _ = ifaceInt(m["mem_some_avg10_bp"])
	return true, cpuBp, memBp, fmt.Sprintf("%.1f%%", float64(cpuBp)/100), fmt.Sprintf("%.1f%%", float64(memBp)/100)
}

func buildCapacity(status *contractv1.Status) capacityView {
	if status == nil {
		return capacityView{}
	}
	cv := capacityView{Present: true}
	cpu := status.Capacity.CPU
	cv.CPUCharged, cv.CPUCap = cpu.ChargedTokens, cpu.CapacityTokens
	cv.CPUText = fmt.Sprintf("%d / %d tokens", cpu.ChargedTokens, cpu.CapacityTokens)
	if cpu.FreeTokens < 0 {
		cv.CPUText += fmt.Sprintf(" (over by %d)", -cpu.FreeTokens)
	}
	mem := status.Capacity.Mem
	cv.MemCharged, cv.MemCap = mem.ChargedMiB, mem.BudgetMiB
	cv.MemText = fmt.Sprintf("%.1f / %.1f GiB charged, %.1f GiB available", gib(mem.ChargedMiB), gib(mem.BudgetMiB), gib(mem.AvailableMiB))
	gpu := status.Capacity.GPU
	cv.GPUPresent = gpu.Present
	switch {
	case !gpu.Present:
		cv.GPUText = "none on this host"
	default:
		if id, ok := gpu.HolderLeaseID.(string); ok && id != "" {
			cv.GPUText = "held by " + leaseLabelByID(status.Leases, id)
			cv.GPUHeld = true
		} else {
			cv.GPUText = "free"
		}
	}
	cv.GPUScanUnavailable = gpu.Scan.ScanScope == contractv1.StatusCapacityGPUScanScanScopeUnavailable
	cv.PSIKnown, cv.PSICPUBp, cv.PSIMemBp, cv.PSICPUText, cv.PSIMemText = psiValues(status.PSI)
	return cv
}

// queuedPosition reads a queued lease's queue-order position, used only to
// stably sort the queued block of the merged leases table.
func queuedPosition(l contractv1.LeaseView) int {
	if l.Wait == nil {
		return 0
	}
	return l.Wait.Position
}

// buildLeases renders the one merged leases table: granted and draining
// leases in the order status.leases names them, then queued leases stably
// sorted by wait.position, capped at 50 with a "N more" notice.
func buildLeases(status *contractv1.Status, now time.Time) (rows []leaseRow, moreN int) {
	if status == nil {
		return nil, 0
	}
	var live, queued []contractv1.LeaseView
	for _, l := range status.Leases {
		switch l.State {
		case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
			live = append(live, l)
		case contractv1.LeaseStateQueued:
			queued = append(queued, l)
		default:
		}
	}
	sort.SliceStable(queued, func(i, j int) bool {
		return queuedPosition(queued[i]) < queuedPosition(queued[j])
	})
	if len(queued) > 50 {
		moreN = len(queued) - 50
		queued = queued[:50]
	}
	all := make([]contractv1.LeaseView, 0, len(live)+len(queued))
	all = append(all, live...)
	all = append(all, queued...)
	rows = make([]leaseRow, 0, len(all))
	for i, l := range all {
		rows = append(rows, buildLeaseRow(l, i+1, now, status.Leases))
	}
	return rows, moreN
}

// buildLeaseRow renders one lease into the merged table's row, all of whose
// state-dependent cells use leaseRow's Has* flags to mark a cell with no
// value ("-", "never") as carrying no data-sort key.
func buildLeaseRow(l contractv1.LeaseView, idx int, now time.Time, allLeases []contractv1.LeaseView) leaseRow {
	full := labelOrUnlabeled(l.Request.HolderLabel)
	row := leaseRow{
		RowIndex:     idx,
		Tenant:       string(l.Tenant),
		Label:        truncateLabel(full, maxLabelDisplayLen),
		FullLabel:    full,
		Class:        string(l.Class),
		CPUTokens:    l.Request.CPUTokens,
		MemMiB:       l.Request.MemMiB,
		GPU:          string(l.Request.GPU),
		WaitedText:   "-",
		HeldText:     "-",
		TimesOutText: "-",
		ReasonText:   "-",
	}
	switch l.State {
	case contractv1.LeaseStateGranted, contractv1.LeaseStateDraining:
		switch {
		case l.State == contractv1.LeaseStateDraining:
			reason := "unknown"
			if l.EndReason != nil {
				reason = string(*l.EndReason)
			}
			row.State = "draining"
			row.StatusText = fmt.Sprintf("draining (pending: %s)", reason)
		case l.ConfirmedAt != nil:
			row.State = "running"
			row.StatusText = "running"
			row.Spinner = true
		default:
			row.State = "granted"
			row.StatusText = "granted, not started"
		}
		if l.WaitedMs != nil {
			row.HasWaited = true
			row.WaitedSort = *l.WaitedMs / 1000
			row.WaitedText = formatDurationMs(*l.WaitedMs)
		}
		if l.GrantedAt != nil {
			if t, ok := parseTimestamp(string(*l.GrantedAt)); ok {
				heldMs := int(now.Sub(t).Milliseconds())
				row.HasHeld = true
				row.HeldSort = heldMs / 1000
				row.HeldText = formatDurationMs(heldMs)
			}
		}
	case contractv1.LeaseStateQueued:
		row.State = "waiting"
		row.TimesOutText = "never"
		if l.Wait != nil {
			row.Position = l.Wait.Position
			row.StatusText = fmt.Sprintf("waiting #%d", row.Position)
			row.HasWaited = true
			row.WaitedSort = l.Wait.EligibleWaitMs / 1000
			row.WaitedText = formatDurationMs(l.Wait.EligibleWaitMs)
			if len(l.Wait.Reasons) > 0 {
				row.ReasonText = reasonText(l.Wait.Reasons[0], allLeases)
				var all []string
				for _, rsn := range l.Wait.Reasons {
					all = append(all, reasonText(rsn, allLeases))
				}
				row.ReasonTitle = strings.Join(all, "; ")
			}
			if ts, ok := l.Wait.WaitDeadlineAt.(string); ok && ts != "" {
				if t, ok2 := parseTimestamp(ts); ok2 {
					d := t.Sub(now)
					if d < 0 {
						d = 0
					}
					row.HasTimesOut = true
					row.TimesOutSort = int(d.Seconds())
					row.TimesOutText = formatRemaining(t.Sub(now))
					row.TimesOutTitle = ts
				}
			}
		}
	default:
	}
	return row
}

func buildSwitches(status *contractv1.Status) []switchRow {
	if status == nil {
		return nil
	}
	out := make([]switchRow, 0, len(status.Switches))
	for _, sw := range status.Switches {
		out = append(out, switchRow{
			Key:        string(sw.Key),
			Value:      strconv.Itoa(sw.Value),
			Source:     string(sw.Source),
			Actor:      ifaceStr(sw.Actor),
			ReasonCode: ifaceStr(sw.ReasonCode),
			Note:       ifaceStr(sw.Note),
			At:         ifaceStr(sw.At),
		})
	}
	return out
}

// buildOpenNow lists GPU holders and populated unleased slices that are running right now,
// independent of whether /v1/summary succeeds (summary and status are independent reads).
func buildOpenNow(status *contractv1.Status) []string {
	if status == nil {
		return nil
	}
	var out []string
	for _, h := range status.Capacity.GPU.Scan.Unleased {
		out = append(out, fmt.Sprintf("%s (pid %d) using the GPU now", h.Comm, h.Pid))
	}
	for _, s := range populatedUnleasedSlices(status) {
		out = append(out, fmt.Sprintf("%s still running now", s.Unit))
	}
	return out
}

func payloadMap(p contractv1.EventRecordPayload) map[string]interface{} {
	return map[string]interface{}(p)
}

func payloadStr(p map[string]interface{}, key string) string {
	if v, ok := p[key]; ok {
		return ifaceStr(v)
	}
	return ""
}

func payloadInt(p map[string]interface{}, key string) int {
	if v, ok := p[key]; ok {
		if n, ok2 := ifaceInt(v); ok2 {
			return n
		}
	}
	return 0
}

func payloadBool(p map[string]interface{}, key string) bool {
	if v, ok := p[key]; ok {
		if b, ok2 := v.(bool); ok2 {
			return b
		}
	}
	return false
}

func payloadHolders(p map[string]interface{}) []map[string]interface{} {
	v, ok := p["holders"]
	if !ok {
		return nil
	}
	arr, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]map[string]interface{}, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]interface{}); ok {
			out = append(out, m)
		}
	}
	return out
}

func payloadStrList(p map[string]interface{}, key string) []string {
	v, ok := p[key]
	if !ok {
		return nil
	}
	arr, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		out = append(out, ifaceStr(item))
	}
	return out
}

func payloadMapList(p map[string]interface{}, key string) []map[string]interface{} {
	v, ok := p[key]
	if !ok {
		return nil
	}
	arr, ok := v.([]interface{})
	if !ok {
		return nil
	}
	out := make([]map[string]interface{}, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]interface{}); ok {
			out = append(out, m)
		}
	}
	return out
}

// eventFacts renders the per-kind evidence of one notable event.
func eventFacts(ev contractv1.EventRecord) string {
	p := payloadMap(ev.Payload)
	switch ev.Kind {
	case contractv1.KindGPUUnleasedDetected:
		holders := payloadHolders(p)
		if len(holders) == 0 {
			return "GPU used outside a lease"
		}
		var parts []string
		for _, h := range holders {
			activeWord := "inactive"
			if payloadBool(h, "active") {
				activeWord = "active"
			}
			part := fmt.Sprintf("%s (pid %d) %s %s", payloadStr(h, "comm"), payloadInt(h, "pid"), payloadStr(h, "cgroup"), activeWord)
			if vram, ok := ifaceInt(h["vram_bytes"]); ok && vram > 0 {
				part += fmt.Sprintf(", %d MiB VRAM", vram/1048576)
			}
			parts = append(parts, part)
		}
		return strings.Join(parts, "; ")
	case contractv1.KindGPUUnleasedCleared:
		return "GPU use cleared"
	case contractv1.KindLeaseMemThrottled:
		return fmt.Sprintf("%d MiB high; %d OOM kills (%d throttle events, %d MiB current)",
			payloadInt(p, "mem_high_mib"), payloadInt(p, "mem_oom_kills"), payloadInt(p, "mem_max_events"), payloadInt(p, "mem_current_bytes")/1048576)
	case contractv1.KindOrphanSlice:
		return payloadStr(p, "unit") + " still running"
	case contractv1.KindWriterStall:
		return fmt.Sprintf("writer stalled %dms", payloadInt(p, "stall_ms"))
	case contractv1.KindEnforcementError:
		return fmt.Sprintf("%s on %s: %s", payloadStr(p, "operation"), payloadStr(p, "unit"), payloadStr(p, "dbus_error"))
	case contractv1.KindLeaseConfirmDenied:
		return fmt.Sprintf("%s (peer pid %d)", payloadStr(p, "cause"), payloadInt(p, "peer_pid"))
	case contractv1.KindLeaseZombie, contractv1.KindHoldOverdue, contractv1.KindLeaseWaitLong:
		return fmt.Sprintf("overdue %ds", payloadInt(p, "overdue_s"))
	case contractv1.KindStraysKilled:
		units := strings.Join(payloadStrList(p, "units"), ", ")
		var comms []string
		for _, pr := range payloadMapList(p, "processes") {
			comms = append(comms, payloadStr(pr, "comm"))
		}
		return fmt.Sprintf("stopped %d processes in %s: %s", payloadInt(p, "process_count"), units, strings.Join(comms, ", "))
	default:
		return string(ev.Kind)
	}
}

// notableShownN is how many of the newest notable events render directly;
// the rest sit in a closed <details>.
const notableShownN = 5

// buildNotable renders the summary's notable events, resolving each lease-tied event to its
// lease's label (else "host"), independent of whether /v1/status succeeded. It splits the
// newest notableShownN events (shown) from the rest (rest, collapsed); moreN is the
// separate "N more in this period" overflow beyond what /v1/summary delivered at all.
func buildNotable(summary *contractv1.Summary, status *contractv1.Status) (shown, rest []notableRow, moreN int) {
	if summary == nil {
		return nil, nil, 0
	}
	var leases []contractv1.LeaseView
	if status != nil {
		leases = status.Leases
	}
	out := make([]notableRow, 0, len(summary.Notable))
	for _, ev := range summary.Notable {
		source := "host"
		if ev.LeaseID != nil {
			source = leaseSourceText(string(*ev.LeaseID), summary.NotableLeaseSources, leases)
		}
		out = append(out, notableRow{
			At:       string(ev.At),
			Kind:     string(ev.Kind),
			Severity: string(ev.Severity),
			Source:   source,
			Facts:    eventFacts(ev),
		})
	}
	moreN = summary.NotableTotal - len(summary.Notable)
	if moreN < 0 {
		moreN = 0
	}
	if len(out) > notableShownN {
		return out[:notableShownN], out[notableShownN:], moreN
	}
	return out, nil, moreN
}

func buildIncompleteNotice(summary *contractv1.Summary) string {
	if summary == nil || summary.Complete || summary.CoveredFrom == nil {
		return ""
	}
	return fmt.Sprintf("This summary covers the newest %d leases, since %s.", summary.Leases, string(*summary.CoveredFrom))
}

// groupRow is one history-table row. Name is the row's identity and always sits in the
// first, never-hidden cell; Tenant is secondary, optional context.
type groupRow struct {
	Name, Tenant                             string
	LeasesText                               string
	WaitMedianText, WaitP95Text, WaitMaxText string
	HoldText                                 string
	EndedAsText                              string
	WarningsText, AlertsText                 string
}

func waitStatsParts(w *contractv1.WaitStats) (median, p95, max string) {
	if w == nil {
		return "-", "-", "-"
	}
	return formatDurationMs(w.Median), formatDurationMs(w.P95), formatDurationMs(w.Max)
}

func holdStatsText(h *contractv1.HoldStats) string {
	if h == nil {
		return "-"
	}
	return fmt.Sprintf("%s / %s", formatDurationMs(h.Median), formatDurationMs(h.Max))
}

// endedByReasonWords renders ended_by_reason as comma-separated human-readable counts.
func endedByReasonWords(e contractv1.EndedByReason) string {
	var parts []string
	add := func(n *int, word string) {
		if n != nil && *n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", *n, word))
		}
	}
	add(e.ClientRelease, "released")
	add(e.WaitTimeout, "timed out")
	add(e.SessionExpired, "expired")
	add(e.ClientCancel, "cancelled")
	add(e.SessionClosed, "closed")
	add(e.HostReboot, "rebooted")
	add(e.OperatorRevoke, "revoked")
	add(e.Infeasible, "infeasible")
	add(e.ClassNotAllowed, "not allowed")
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

func newGroupRow(name, tenant string, leases int, waitMs *contractv1.WaitStats, holdMs *contractv1.HoldStats, ended contractv1.EndedByReason, warnings, alerts int) groupRow {
	median, p95, max := waitStatsParts(waitMs)
	return groupRow{
		Name:           name,
		Tenant:         tenant,
		LeasesText:     strconv.Itoa(leases),
		WaitMedianText: median,
		WaitP95Text:    p95,
		WaitMaxText:    max,
		HoldText:       holdStatsText(holdMs),
		EndedAsText:    endedByReasonWords(ended),
		WarningsText:   strconv.Itoa(warnings),
		AlertsText:     strconv.Itoa(alerts),
	}
}

// buildGroups renders the summary's per-(tenant,label) history breakdown, independent of
// whether /v1/status succeeded.
func buildGroups(summary *contractv1.Summary) ([]groupRow, *groupRow) {
	if summary == nil {
		return nil, nil
	}
	out := make([]groupRow, 0, len(summary.Groups))
	for _, g := range summary.Groups {
		tenant := string(g.Tenant)
		name := fmt.Sprintf("%s (%s)", labelOrUnlabeled(g.Label), tenant)
		out = append(out, newGroupRow(name, tenant, g.Leases, g.WaitMs, g.HoldMs, g.EndedByReason, g.Warnings, g.Alerts))
	}
	var other *groupRow
	if summary.Other != nil {
		o := summary.Other
		row := newGroupRow(fmt.Sprintf("%d other labels", o.GroupCount), "-", o.Leases, o.WaitMs, o.HoldMs, o.EndedByReason, o.Warnings, o.Alerts)
		other = &row
	}
	return out, other
}
