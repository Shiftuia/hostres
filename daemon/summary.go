//go:build linux

package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

const (
	defaultSummaryMaxLeases = 100000
	defaultSummaryMaxEvents = 10000
)

func (d *Daemon) summaryMaxLeases() int {
	if d.opts.SummaryMaxLeases > 0 {
		return d.opts.SummaryMaxLeases
	}
	return defaultSummaryMaxLeases
}

func (d *Daemon) summaryMaxEvents() int {
	if d.opts.SummaryMaxEvents > 0 {
		return d.opts.SummaryMaxEvents
	}
	return defaultSummaryMaxEvents
}

func summaryPeriodDuration(period string) (time.Duration, bool) {
	switch period {
	case "1h":
		return time.Hour, true
	case "24h":
		return 24 * time.Hour, true
	case "7d":
		return 7 * 24 * time.Hour, true
	case "30d":
		return 30 * 24 * time.Hour, true
	default:
		return 0, false
	}
}

// hasEmptyQuerySegment reports a leading, trailing or doubled "&" in a raw query string,
// which url.ParseQuery silently tolerates but this endpoint must reject.
func hasEmptyQuerySegment(raw string) bool {
	for seg := range strings.SplitSeq(raw, "&") {
		if seg == "" {
			return true
		}
	}
	return false
}

func parseSummaryQuery(r *http.Request) (string, *apiError) {
	invalid := &apiError{
		status:      http.StatusBadRequest,
		code:        contractv1.ErrorCodeInvalidRequest,
		message:     "query must be exactly one period=1h|24h|7d|30d parameter",
		fieldErrors: []contractv1.ErrorReplyFieldErrorsElem{{Pointer: "/period", Keyword: "enum"}},
	}
	if hasEmptyQuerySegment(r.URL.RawQuery) {
		return "", invalid
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 1 {
		return "", invalid
	}
	vals, ok := q["period"]
	if !ok || len(vals) != 1 {
		return "", invalid
	}
	if _, ok := summaryPeriodDuration(vals[0]); !ok {
		return "", invalid
	}
	return vals[0], nil
}

type summaryLeaseRow struct {
	tenant    string
	label     sql.NullString
	state     string
	endReason sql.NullString
	endedAtMs int64
	waitMsSum int64
	heldMs    sql.NullInt64
}

type summaryEventRow struct {
	seq        int64
	id         string
	instanceID string
	atMs       int64
	kind       string
	severity   string
	leaseID    sql.NullString
	sessionID  sql.NullString
	payload    string
	tenant     sql.NullString
	label      sql.NullString
}

type groupKey struct {
	tenant   string
	label    string
	hasLabel bool
}

type groupAgg struct {
	tenant        string
	label         *string
	leases        int
	endedByReason map[string]int
	waitVals      []int64
	holdVals      []int64
	warnings      int
	alerts        int
}

func groupOf(groups map[groupKey]*groupAgg, tenant string, label *string) *groupAgg {
	var k groupKey
	if label != nil {
		k = groupKey{tenant: tenant, label: *label, hasLabel: true}
	} else {
		k = groupKey{tenant: tenant}
	}
	g, ok := groups[k]
	if !ok {
		g = &groupAgg{tenant: tenant, label: label, endedByReason: map[string]int{}}
		groups[k] = g
	}
	return g
}

func nearestRank(sortedAsc []int64, p float64) int64 {
	n := len(sortedAsc)
	idx := int(math.Ceil(p*float64(n))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= n {
		idx = n - 1
	}
	return sortedAsc[idx]
}

func waitStatsOf(vals []int64) *contractv1.WaitStats {
	if len(vals) == 0 {
		return nil
	}
	sorted := append([]int64(nil), vals...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return &contractv1.WaitStats{
		Median: int(nearestRank(sorted, 0.5)),
		P95:    int(nearestRank(sorted, 0.95)),
		Max:    int(sorted[len(sorted)-1]),
	}
}

func holdStatsOf(vals []int64) *contractv1.HoldStats {
	if len(vals) == 0 {
		return nil
	}
	sorted := append([]int64(nil), vals...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return &contractv1.HoldStats{
		Median: int(nearestRank(sorted, 0.5)),
		Max:    int(sorted[len(sorted)-1]),
	}
}

func endedByReasonOf(counts map[string]int) contractv1.EndedByReason {
	var out contractv1.EndedByReason
	set := func(dst **int, reason string) {
		if n, ok := counts[reason]; ok && n > 0 {
			v := n
			*dst = &v
		}
	}
	set(&out.ClientRelease, "client_release")
	set(&out.ClientCancel, "client_cancel")
	set(&out.SessionClosed, "session_closed")
	set(&out.SessionExpired, "session_expired")
	set(&out.WaitTimeout, "wait_timeout")
	set(&out.HostReboot, "host_reboot")
	set(&out.OperatorRevoke, "operator_revoke")
	set(&out.Infeasible, "infeasible")
	set(&out.ClassNotAllowed, "class_not_allowed")
	return out
}

func mergeEndedByReason(dst map[string]int, src map[string]int) {
	for k, v := range src {
		dst[k] += v
	}
}

// loadSummaryLeases runs Query L: terminal leases ended inside [fromMs, nowMs], newest first,
// capped at maxRows+1 so the caller can detect a capped (incomplete) scan (ADR 0021).
func loadSummaryLeases(ctx context.Context, tx store.Tx, fromMs, nowMs int64, maxRows int) ([]summaryLeaseRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT l.tenant, l.holder_label, l.state, l.end_reason, l.ended_at_ms,
		       (SELECT coalesce(sum(wait_ms), 0) FROM lease_waits WHERE lease_id = l.id),
		       u.held_ms
		FROM leases l
		LEFT JOIN usage_receipts u ON u.lease_id = l.id
		WHERE l.ended_at_ms IS NOT NULL AND l.ended_at_ms >= ? AND l.ended_at_ms <= ?
		ORDER BY l.ended_at_ms DESC
		LIMIT ?`, fromMs, nowMs, maxRows+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []summaryLeaseRow
	for rows.Next() {
		var r summaryLeaseRow
		if err := rows.Scan(&r.tenant, &r.label, &r.state, &r.endReason, &r.endedAtMs, &r.waitMsSum, &r.heldMs); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// loadSummaryEvents runs Query E: non-info events inside [fromMs, nowMs], newest first,
// capped at maxRows+1 so the caller can detect a capped (incomplete) scan (ADR 0021).
func loadSummaryEvents(ctx context.Context, tx store.Tx, fromMs, nowMs int64, maxRows int) ([]summaryEventRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.seq, e.id, d.instance_id, e.at_ms, e.kind, e.severity, e.lease_id, e.session_id, e.payload_json,
		       l.tenant, l.holder_label
		FROM events e
		JOIN daemon_starts d ON d.epoch = e.epoch
		LEFT JOIN leases l ON l.id = e.lease_id
		WHERE e.severity <> 'info' AND e.at_ms >= ? AND e.at_ms <= ?
		ORDER BY e.at_ms DESC, e.seq DESC
		LIMIT ?`, fromMs, nowMs, maxRows+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []summaryEventRow
	for rows.Next() {
		var r summaryEventRow
		if err := rows.Scan(&r.seq, &r.id, &r.instanceID, &r.atMs, &r.kind, &r.severity, &r.leaseID, &r.sessionID, &r.payload, &r.tenant, &r.label); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func labelPtrOf(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	v := n.String
	return &v
}

// buildSummary computes the read-time period summary over one read-only SQLite snapshot.
func (d *Daemon) buildSummary(ctx context.Context, period string) (contractv1.Summary, error) {
	dur, _ := summaryPeriodDuration(period)
	nowWall := d.opts.Clock.Wall()
	fromWall := nowWall.Add(-dur)
	nowMs := nowWall.UnixMilli()
	fromMs := fromWall.UnixMilli()

	var instanceID string
	if snap := d.snap.Load(); snap != nil {
		instanceID = snap.instanceID
	}

	maxLeases := d.summaryMaxLeases()
	maxEvents := d.summaryMaxEvents()

	var leaseRows []summaryLeaseRow
	var eventRows []summaryEventRow
	err := d.opts.Store.Read(ctx, func(tx store.Tx) error {
		var err error
		leaseRows, err = loadSummaryLeases(ctx, tx, fromMs, nowMs, maxLeases)
		if err != nil {
			return err
		}
		eventRows, err = loadSummaryEvents(ctx, tx, fromMs, nowMs, maxEvents)
		return err
	})
	if err != nil {
		return contractv1.Summary{}, err
	}

	leaseComplete := len(leaseRows) <= maxLeases
	var leaseCoveredFromMs int64
	if !leaseComplete {
		leaseRows = leaseRows[:maxLeases]
		leaseCoveredFromMs = leaseRows[len(leaseRows)-1].endedAtMs
	}
	eventComplete := len(eventRows) <= maxEvents
	var eventCoveredFromMs int64
	if !eventComplete {
		eventRows = eventRows[:maxEvents]
		eventCoveredFromMs = eventRows[len(eventRows)-1].atMs
	}

	groups := map[groupKey]*groupAgg{}
	for _, lr := range leaseRows {
		g := groupOf(groups, lr.tenant, labelPtrOf(lr.label))
		g.leases++
		reason := ""
		if lr.endReason.Valid {
			reason = lr.endReason.String
		}
		if reason != "" {
			g.endedByReason[reason]++
		}
		if lr.state != "rejected" {
			g.waitVals = append(g.waitVals, lr.waitMsSum)
		}
		if lr.heldMs.Valid {
			g.holdVals = append(g.holdVals, lr.heldMs.Int64)
		}
	}

	hostWarnings, hostAlerts := 0, 0
	notable := make([]contractv1.EventRecord, 0, min(len(eventRows), 50))
	notableLeaseSources := contractv1.SummaryNotableLeaseSources{}
	for _, er := range eventRows {
		if er.leaseID.Valid && er.tenant.Valid {
			g := groupOf(groups, er.tenant.String, labelPtrOf(er.label))
			switch er.severity {
			case "warning":
				g.warnings++
			case "alert":
				g.alerts++
			}
		} else {
			switch er.severity {
			case "warning":
				hostWarnings++
			case "alert":
				hostAlerts++
			}
		}
		if len(notable) < 50 {
			var payload contractv1.EventRecordPayload
			dec := json.NewDecoder(strings.NewReader(er.payload))
			dec.UseNumber()
			if err := dec.Decode(&payload); err != nil {
				return contractv1.Summary{}, fmt.Errorf("daemon: decode event %s payload: %w", er.id, err)
			}
			rec := contractv1.EventRecord{
				Seq:        contractv1.EventSeq(er.seq),
				EventID:    contractv1.UUID(er.id),
				At:         tsFromMs(er.atMs),
				InstanceID: contractv1.UUID(er.instanceID),
				HostID:     contractv1.HostID(d.cfg.HostID),
				Kind:       contractv1.Kind(er.kind),
				Severity:   contractv1.Severity(er.severity),
				Payload:    payload,
			}
			if er.leaseID.Valid {
				u := contractv1.UUID(er.leaseID.String)
				rec.LeaseID = &u
			}
			if er.sessionID.Valid {
				u := contractv1.UUID(er.sessionID.String)
				rec.SessionID = &u
			}
			notable = append(notable, rec)
			if er.leaseID.Valid && er.tenant.Valid {
				notableLeaseSources[er.leaseID.String] = contractv1.NotableLeaseSource{
					Tenant: contractv1.Tenant(er.tenant.String),
					Label:  labelFrom(labelPtrOf(er.label)),
				}
			}
		}
	}

	sortedGroups := make([]*groupAgg, 0, len(groups))
	for _, g := range groups {
		sortedGroups = append(sortedGroups, g)
	}
	sort.SliceStable(sortedGroups, func(i, j int) bool {
		a, b := sortedGroups[i], sortedGroups[j]
		if a.leases != b.leases {
			return a.leases > b.leases
		}
		if (a.label == nil) != (b.label == nil) {
			return b.label == nil
		}
		if a.label != nil && b.label != nil && *a.label != *b.label {
			return *a.label < *b.label
		}
		return a.tenant < b.tenant
	})

	out := contractv1.Summary{
		HostID:       contractv1.HostID(d.cfg.HostID),
		InstanceID:   contractv1.UUID(instanceID),
		Now:          tsFromMs(nowMs),
		Period:       contractv1.SummaryPeriod(period),
		From:         tsFromMs(fromMs),
		Complete:     leaseComplete && eventComplete,
		Leases:       len(leaseRows),
		Host:         contractv1.SummaryHost{Warnings: hostWarnings, Alerts: hostAlerts},
		Notable:      notable,
		NotableTotal: len(eventRows),
	}
	if len(notableLeaseSources) > 0 {
		out.NotableLeaseSources = notableLeaseSources
	}
	if !out.Complete {
		coveredMs := leaseCoveredFromMs
		if !eventComplete && eventCoveredFromMs > coveredMs {
			coveredMs = eventCoveredFromMs
		}
		ts := tsFromMs(coveredMs)
		out.CoveredFrom = &ts
	}

	kept := sortedGroups
	var otherGroups []*groupAgg
	if len(kept) > 50 {
		otherGroups = kept[50:]
		kept = kept[:50]
	}
	out.Groups = make([]contractv1.GroupSummary, 0, len(kept))
	for _, g := range kept {
		out.Groups = append(out.Groups, contractv1.GroupSummary{
			Tenant:        contractv1.Tenant(g.tenant),
			Label:         labelFrom(g.label),
			Leases:        g.leases,
			EndedByReason: endedByReasonOf(g.endedByReason),
			WaitMs:        waitStatsOf(g.waitVals),
			HoldMs:        holdStatsOf(g.holdVals),
			Warnings:      g.warnings,
			Alerts:        g.alerts,
		})
	}
	if len(otherGroups) > 0 {
		var o contractv1.OtherSummary
		o.GroupCount = len(otherGroups)
		reasonCounts := map[string]int{}
		var waitVals, holdVals []int64
		for _, g := range otherGroups {
			o.Leases += g.leases
			o.Warnings += g.warnings
			o.Alerts += g.alerts
			mergeEndedByReason(reasonCounts, g.endedByReason)
			waitVals = append(waitVals, g.waitVals...)
			holdVals = append(holdVals, g.holdVals...)
		}
		o.EndedByReason = endedByReasonOf(reasonCounts)
		o.WaitMs = waitStatsOf(waitVals)
		o.HoldMs = holdStatsOf(holdVals)
		out.Other = &o
	}
	return out, nil
}

func labelFrom(s *string) *contractv1.Label {
	if s == nil {
		return nil
	}
	l := contractv1.Label(*s)
	return &l
}

func (d *Daemon) httpSummary(w http.ResponseWriter, r *http.Request) {
	if apiErr := rejectUnexpectedBody(r); apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	period, apiErr := parseSummaryQuery(r)
	if apiErr != nil {
		writeAPIError(w, apiErr)
		return
	}
	sum, err := d.buildSummary(r.Context(), period)
	if err != nil {
		writeAPIError(w, &apiError{status: http.StatusInternalServerError, code: contractv1.ErrorCodeInternal, message: "failed to build summary"})
		return
	}
	writeJSON(w, http.StatusOK, sum)
}
