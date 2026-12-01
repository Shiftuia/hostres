package acceptance_test

// AC-7, AC-8, AC-10, AC-13: /v1/summary query validation and contract, window boundaries,
// nearest-rank percentiles, grouping and host events, migration 0002 upgrade + query plans + caps,
// and structural constraints for package ui (ADR 0021, INV-20).

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/store"
)

// TestSummaryEndpointValidationAndContract covers AC-7: strict ?period= query validation on
// client and admin sockets, 200 responses validating against summary.schema.json, and manifest 2.1.0.
func TestSummaryEndpointValidationAndContract(t *testing.T) {
	// Verify manifest version was bumped to minor 2.1.0.
	rawManifest, err := os.ReadFile(filepath.Join(repoRoot, "contracts", "manifest.json"))
	must(t, err)
	var manifest struct {
		Version struct{ Major, Minor, Patch int } `json:"version"`
	}
	must(t, json.Unmarshal(rawManifest, &manifest))
	if manifest.Version.Major != 2 || manifest.Version.Minor != 1 || manifest.Version.Patch != 0 {
		t.Errorf("contracts/manifest.json version = %d.%d.%d, want 2.1.0",
			manifest.Version.Major, manifest.Version.Minor, manifest.Version.Patch)
	}

	h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeCgroup; o.noUI = true })

	for _, sock := range []struct {
		name string
		cli  *http.Client
	}{
		{"client", h.cli},
		{"admin", h.adm},
	} {
		t.Run(sock.name, func(t *testing.T) {
			for _, badPath := range []string{
				"/v1/summary",
				"/v1/summary?",
				"/v1/summary?period=",
				"/v1/summary?period=2h",
				"/v1/summary?period=7D",
				"/v1/summary?period=1h&period=7d",
				"/v1/summary?period=24h&extra=1",
				"/v1/summary?period=24h&",
				"/v1/summary?foo=bar",
			} {
				r := h.doJSON(sock.cli, "GET", badPath, "", "", nil, "")
				if r.status != http.StatusBadRequest {
					t.Errorf("GET %s = %d, want 400; body: %s", badPath, r.status, r.raw)
					continue
				}
				if r.obj["code"] != "invalid_request" {
					t.Errorf("GET %s code = %v, want invalid_request", badPath, r.obj["code"])
				}
				fe, _ := r.obj["field_errors"].([]any)
				if len(fe) == 0 {
					t.Errorf("GET %s missing field_errors: %s", badPath, r.raw)
				}
			}

			// Non-empty body on GET /v1/summary?period=24h -> 400 invalid_request.
			rBody := h.doJSON(sock.cli, "GET", "/v1/summary?period=24h", "", "", map[string]any{"x": 1}, "")
			if rBody.status != http.StatusBadRequest || rBody.obj["code"] != "invalid_request" {
				t.Errorf("GET /v1/summary with body = %d %v, want 400 invalid_request", rBody.status, rBody.obj["code"])
			}

			for _, period := range []string{"1h", "24h", "7d", "30d"} {
				r := h.doJSON(sock.cli, "GET", "/v1/summary?period="+period, "", "", nil, "summary.schema.json")
				if r.status != http.StatusOK {
					t.Errorf("GET /v1/summary?period=%s = %d, want 200; body: %s", period, r.status, r.raw)
					continue
				}
				v, err := contractv1.Decode("summary.schema.json", r.raw)
				if err != nil {
					t.Errorf("strict decode summary (%s): %v", period, err)
					continue
				}
				sum := *v.(*contractv1.Summary)
				if string(sum.Period) != period {
					t.Errorf("summary.period = %q, want %q", sum.Period, period)
				}
			}
		})
	}
}

func decodeSummary(t *testing.T, h *harness, period string) contractv1.Summary {
	t.Helper()
	r := h.doJSON(h.cli, "GET", "/v1/summary?period="+period, "", "", nil, "summary.schema.json")
	if r.status != http.StatusOK {
		t.Fatalf("GET /v1/summary?period=%s = %d: %s", period, r.status, r.raw)
	}
	v, err := contractv1.Decode("summary.schema.json", r.raw)
	must(t, err)
	return *v.(*contractv1.Summary)
}

// TestSummaryMathWindowsPercentilesAndGrouping covers AC-8: inclusive wall-clock window boundaries,
// live leases excluded, nearest-rank wait/hold percentiles, rejected leases excluded from wait_ms,
// (tenant, label) grouping, 50 groups + other, and host-level writer_stall.
func TestSummaryMathWindowsPercentilesAndGrouping(t *testing.T) {
	t.Run("window_boundaries_inclusive_and_live_excluded", func(t *testing.T) {
		h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeSlots; o.noUI = true })
		s := h.openSession("client-a", 600)

		// End leases at offsets from final wall time T: -40d, -20d, -3d, -2h, -1h (exact), 0 (exact).
		steps := []struct {
			label string
			step  time.Duration // wall jump BEFORE ending this lease
		}{
			{"at-40d", 0},
			{"at-20d", 20 * 24 * time.Hour},
			{"at-3d", 17 * 24 * time.Hour},
			{"at-2h", 3*24*time.Hour - 2*time.Hour},
			{"at-1h", time.Hour},
			{"at-now", time.Hour},
		}
		for i, st := range steps {
			if st.step > 0 {
				h.clk.StepWall(st.step)
			}
			id, r := h.submitLease(s, leaseReq(fmt.Sprintf("w-%d", i), "work", 1, 0, "none", st.label))
			if r.status != http.StatusCreated {
				t.Fatalf("submit %s: %d %s", st.label, r.status, r.raw)
			}
			rel := h.releaseLease(s, id, "success")
			if rel.status != http.StatusOK {
				t.Fatalf("release %s: %d %s", st.label, rel.status, rel.raw)
			}
		}

		// Keep one live granted lease at T; it must NOT be counted in terminal summary leases.
		liveID, rLive := h.submitLease(s, leaseReq("live-now", "work", 1, 0, "none", "still-running"))
		if rLive.status != http.StatusCreated {
			t.Fatalf("submit live: %d %s", rLive.status, rLive.raw)
		}
		h.awaitLeaseState(liveID, "granted")

		for period, wantLeases := range map[string]int{
			"1h":  2, // at-1h (exact lower bound) + at-now (exact upper bound)
			"24h": 3, // + at-2h
			"7d":  4, // + at-3d
			"30d": 5, // + at-20d (at-40d excluded)
		} {
			sum := decodeSummary(t, h, period)
			if sum.Leases != wantLeases {
				t.Errorf("period %s: leases = %d, want %d (groups=%+v)", period, sum.Leases, wantLeases, sum.Groups)
			}
			for _, g := range sum.Groups {
				if g.Label != nil && string(*g.Label) == "still-running" {
					t.Errorf("period %s counted live lease 'still-running'", period)
				}
				if g.Label != nil && string(*g.Label) == "at-40d" {
					t.Errorf("period %s included lease ended 40d ago", period)
				}
			}
		}
	})

	t.Run("percentiles_holds_rejected_and_tenant_label_grouping", func(t *testing.T) {
		h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeSlots; o.noUI = true })
		sa := h.openSession("client-a", 600)
		sb := h.openSession("client-b", 600)

		// Occupy all 12 CPU tokens with a blocker from client-b.
		prevHolder, r := h.submitLease(sb, leaseReq("blocker", "work", 12, 0, "none", "blocker"))
		if r.status != http.StatusCreated {
			t.Fatalf("blocker: %d %s", r.status, r.raw)
		}
		prevSess := sb

		// Create 10 leases for (client-a, "batch") waiting 1s..10s and holding 2s..11s.
		for i := 1; i <= 10; i++ {
			id, sr := h.submitLease(sa, leaseReq(fmt.Sprintf("b-%d", i), "work", 12, 0, "none", "batch"))
			if sr.status != http.StatusCreated {
				t.Fatalf("submit b-%d: %d %s", i, sr.status, sr.raw)
			}
			h.awaitLeaseState(id, "queued")
			h.clk.Advance(time.Duration(i) * time.Second)
			rel := h.releaseLease(prevSess, prevHolder, "success")
			if rel.status != http.StatusOK {
				t.Fatalf("release prev before b-%d: %d %s", i, rel.status, rel.raw)
			}
			h.awaitLeaseState(id, "granted")
			prevHolder = id
			prevSess = sa
		}
		h.clk.Advance(11 * time.Second)
		relLast := h.releaseLease(prevSess, prevHolder, "success")
		if relLast.status != http.StatusOK {
			t.Fatalf("release last: %d %s", relLast.status, relLast.raw)
		}

		// Add 1 rejected (infeasible) lease in (client-a, "batch"): counts in leases & ended_by_reason, not wait_ms.
		_, rRej := h.submitLease(sa, leaseReq("b-rej", "work", 200, 0, "none", "batch"))
		if rRej.status != http.StatusUnprocessableEntity {
			t.Fatalf("rejected lease status = %d, want 422", rRej.status)
		}

		// Add 1 released lease in (client-b, "batch") -> separate group keyed by (tenant, label).
		idOtherTenant, rOT := h.submitLease(sb, leaseReq("ot-1", "work", 1, 0, "none", "batch"))
		if rOT.status != http.StatusCreated {
			t.Fatalf("other tenant: %d %s", rOT.status, rOT.raw)
		}
		h.releaseLease(sb, idOtherTenant, "success")

		// Add 1 rejected unlabeled lease in (client-a, nil) -> wait_ms=null, hold_ms=null.
		_, rUnlab := h.submitLease(sa, leaseReq("u-rej", "work", 200, 0, "none", ""))
		if rUnlab.status != http.StatusUnprocessableEntity {
			t.Fatalf("unlabeled rejected status = %d, want 422", rUnlab.status)
		}

		sum := decodeSummary(t, h, "1h")
		findGroup := func(tenant string, label *string) *contractv1.GroupSummary {
			for i := range sum.Groups {
				g := &sum.Groups[i]
				if string(g.Tenant) != tenant {
					continue
				}
				if label == nil && g.Label == nil {
					return g
				}
				if label != nil && g.Label != nil && string(*g.Label) == *label {
					return g
				}
			}
			return nil
		}

		batchLbl := "batch"
		ga := findGroup("client-a", &batchLbl)
		if ga == nil {
			t.Fatalf("missing group (client-a, batch) in %+v", sum.Groups)
		}
		if ga.Leases != 11 {
			t.Errorf("(client-a, batch) leases = %d, want 11", ga.Leases)
		}
		if ga.EndedByReason.ClientRelease == nil || *ga.EndedByReason.ClientRelease != 10 {
			t.Errorf("ended_by_reason.client_release = %v, want 10", ga.EndedByReason.ClientRelease)
		}
		if ga.EndedByReason.Infeasible == nil || *ga.EndedByReason.Infeasible != 1 {
			t.Errorf("ended_by_reason.infeasible = %v, want 1", ga.EndedByReason.Infeasible)
		}
		if ga.WaitMs == nil || ga.WaitMs.Median != 5000 || ga.WaitMs.P95 != 10000 || ga.WaitMs.Max != 10000 {
			t.Errorf("wait_ms = %+v, want {median:5000 p95:10000 max:10000}", ga.WaitMs)
		}
		if ga.HoldMs == nil || ga.HoldMs.Median != 6000 || ga.HoldMs.Max != 11000 {
			t.Errorf("hold_ms = %+v, want {median:6000 max:11000}", ga.HoldMs)
		}

		gb := findGroup("client-b", &batchLbl)
		if gb == nil || gb.Leases != 1 {
			t.Errorf("(client-b, batch) = %+v, want separate group with 1 lease", gb)
		}

		gu := findGroup("client-a", nil)
		if gu == nil {
			t.Fatalf("missing unlabeled group (client-a, null)")
		}
		if gu.Leases != 1 || gu.WaitMs != nil || gu.HoldMs != nil {
			t.Errorf("rejected-only unlabeled group = %+v, want leases=1 wait_ms=nil hold_ms=nil", gu)
		}
	})

	t.Run("top_50_groups_other_and_host_writer_stall", func(t *testing.T) {
		h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeSlots; o.noUI = true })
		s := h.openSession("client-a", 600)

		for i := 1; i <= 55; i++ {
			lbl := fmt.Sprintf("lbl-%02d", i)
			reps := 2
			if i > 50 {
				reps = 1
			}
			for j := range reps {
				id, sr := h.submitLease(s, leaseReq(fmt.Sprintf("g-%d-%d", i, j), "work", 1, 0, "none", lbl))
				if sr.status != http.StatusCreated {
					t.Fatalf("submit %s: %d %s", lbl, sr.status, sr.raw)
				}
				h.releaseLease(s, id, "success")
			}
		}

		// Trigger a host-level writer_stall (no lease_id).
		h.stallWriter(2 * time.Second)

		sum := decodeSummary(t, h, "1h")
		if len(sum.Groups) != 50 {
			t.Fatalf("len(groups) = %d, want 50", len(sum.Groups))
		}
		if sum.Other == nil {
			t.Fatal("other is nil for 55 groups, want aggregated remainder")
		}
		if sum.Other.GroupCount != 5 || sum.Other.Leases != 5 {
			t.Errorf("other = {group_count:%d leases:%d}, want {5, 5}", sum.Other.GroupCount, sum.Other.Leases)
		}
		if sum.Host.Warnings != 1 || sum.Host.Alerts != 0 {
			t.Errorf("host = %+v, want {warnings:1 alerts:0}", sum.Host)
		}
		foundStall := false
		for _, ev := range sum.Notable {
			if ev.Kind == "writer_stall" {
				foundStall = true
			}
		}
		if !foundStall {
			t.Errorf("notable events missing host writer_stall: %+v", sum.Notable)
		}
	})
}

// buildV1Database creates a SQLite database at schema version 1 (0001_init.sql only)
// populated with realistic rows from before migration 0002.
func buildV1Database(t *testing.T, dbPath string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "db", "migrations", "0001_init.sql"))
	must(t, err)
	_, rest, ok := strings.Cut(string(raw), "-- +goose Up")
	if !ok {
		t.Fatal("0001_init.sql missing -- +goose Up")
	}
	up, _, _ := strings.Cut(rest, "-- +goose Down")

	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
	must(t, err)
	defer func() { _ = db.Close() }()

	// Split statements honoring StatementBegin/StatementEnd.
	var stmts []string
	var cur strings.Builder
	block := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			stmts = append(stmts, s)
		}
		cur.Reset()
	}
	for line := range strings.SplitSeq(up, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "-- +goose StatementBegin" {
			flush()
			block = true
			continue
		}
		if trim == "-- +goose StatementEnd" {
			block = false
			flush()
			continue
		}
		if strings.HasPrefix(trim, "--") {
			continue
		}
		cur.WriteString(line)
		cur.WriteByte('\n')
		if !block && strings.HasSuffix(trim, ";") {
			flush()
		}
	}
	flush()

	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("exec v1 stmt: %v\n%s", err, stmt)
		}
	}

	// Record goose v3 schema version 1 so goose recognizes an existing v1 database.
	_, err = db.Exec(`CREATE TABLE goose_db_version (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		version_id INTEGER NOT NULL,
		is_applied INTEGER NOT NULL,
		tstamp TIMESTAMP DEFAULT (datetime('now'))
	)`)
	must(t, err)
	_, err = db.Exec(`INSERT INTO goose_db_version (version_id, is_applied) VALUES (0, 1), (1, 1)`)
	must(t, err)

	nowMs := t0Wall.Add(-10 * time.Minute).UnixMilli()
	_, err = db.Exec(`INSERT INTO daemon_starts
		(instance_id, host_id, boot_id, manager_pid, manager_start_ticks, mode, reset_cause, contract_minor, contract_patch, started_at_ms, reclaim_done_at_ms)
		VALUES (?, ?, ?, NULL, NULL, 'slots', 'none', 0, 2, ?, ?)`,
		"0193a5c0-0000-7000-8000-000000000001", testHostID, bootID, nowMs-60000, nowMs-59000)
	must(t, err)
	_, err = db.Exec(`INSERT INTO sessions
		(id, secret_sha256, tenant, holder, ttl_s, bind_peer, state, end_reason, opened_epoch, opened_at_ms, last_heartbeat_at_ms, expires_at_ms, ended_at_ms)
		VALUES (?, zeroblob(32), 'client-a', 'legacy-worker', 60, 0, 'closed', 'client_close', 1, ?, ?, ?, ?)`,
		"0193a5d0-0001-7000-8000-000000000001", nowMs-50000, nowMs-20000, nowMs+40000, nowMs)
	must(t, err)
	_, err = db.Exec(`INSERT INTO leases
		(id, session_id, tenant, request_id, request_sha256, holder_label, class, cpu_tokens, mem_mib, gpu,
		 state, end_reason, outcome, enqueued_at_ms, granted_at_ms, granted_boot_ms, ended_at_ms, rev, mode)
		VALUES (?, ?, 'client-a', 'legacy-req', zeroblob(32), 'legacy-label', 'work', 2, 0, 'none',
		        'released', 'client_release', 'success', ?, ?, 1000, ?, 2, 'slots')`,
		"0193a6e9-2222-7aaa-8bbb-ccccdddd0099", "0193a5d0-0001-7000-8000-000000000001", nowMs-30000, nowMs-25000, nowMs)
	must(t, err)
	_, err = db.Exec(`INSERT INTO lease_waits (lease_id, reason, wait_ms) VALUES (?, 'cpu_capacity', 5000)`,
		"0193a6e9-2222-7aaa-8bbb-ccccdddd0099")
	must(t, err)
	_, err = db.Exec(`INSERT INTO usage_receipts (lease_id, measured, held_ms, finalized_at_ms) VALUES (?, 0, 25000, ?)`,
		"0193a6e9-2222-7aaa-8bbb-ccccdddd0099", nowMs)
	must(t, err)
	_, err = db.Exec(`INSERT INTO events (id, at_ms, epoch, kind, severity, contract_minor, payload_json)
		VALUES (?, ?, 1, 'writer_stall', 'warning', 0, '{"stall_ms":1500,"sessions_extended":1}')`,
		"0193a6f3-aaaa-7bbb-8ccc-dddddddd0001", nowMs-5000)
	must(t, err)
	_, err = db.Exec(`INSERT INTO switches (key, value, actor, reason_code, at_ms) VALUES ('pause_bg', 0, 'cli', 'test', ?)`, nowMs)
	must(t, err)
}

// TestMigration0002UpgradeQueryPlansAndSummaryCaps covers AC-10: v1 DB upgrades to v2 on daemon start
// with data intact, EXPLAIN QUERY PLAN uses leases_ended and events_notable_time without full scans,
// and lowered scan caps set complete=false + covered_from + UI notice.
func TestMigration0002UpgradeQueryPlansAndSummaryCaps(t *testing.T) {
	t.Run("upgrade_from_v1_preserves_data", func(t *testing.T) {
		h := newHarness(t, func(o *harnessOpts) {
			o.mode = contractv1.ModeSlots
			o.noUI = true
			o.preMigrateDB = buildV1Database
		})
		v, err := h.st.SchemaVersion(context.Background())
		must(t, err)
		if v != 2 {
			t.Fatalf("SchemaVersion after upgrade = %d, want 2", v)
		}
		if got := h.dbInt("SELECT count(*) FROM sqlite_schema WHERE type = 'index' AND name = 'events_notable_time'"); got != 1 {
			t.Fatalf("missing index events_notable_time after migration 0002")
		}
		if got := h.dbInt("SELECT count(*) FROM leases WHERE id = ?", "0193a6e9-2222-7aaa-8bbb-ccccdddd0099"); got != 1 {
			t.Errorf("legacy lease row lost during migration 0002")
		}
		if got := h.dbInt("SELECT count(*) FROM usage_receipts WHERE lease_id = ?", "0193a6e9-2222-7aaa-8bbb-ccccdddd0099"); got != 1 {
			t.Errorf("legacy usage_receipts row lost during migration 0002")
		}
		sum := decodeSummary(t, h, "24h")
		if sum.Leases != 1 || sum.Host.Warnings != 1 {
			t.Errorf("summary over upgraded v1 DB = {leases:%d host:%+v}, want {1, warnings:1}", sum.Leases, sum.Host)
		}
	})

	t.Run("explain_query_plan_uses_indexes", func(t *testing.T) {
		h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeSlots; o.noUI = true })
		explain := func(q string, args ...any) string {
			var lines []string
			err := h.st.Read(context.Background(), func(tx store.Tx) error {
				rows, err := tx.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+q, args...)
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					var id, parent, notused int
					var detail string
					if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
						return err
					}
					lines = append(lines, detail)
				}
				return rows.Err()
			})
			must(t, err)
			return strings.Join(lines, "\n")
		}

		fromMs := t0Wall.Add(-24 * time.Hour).UnixMilli()
		nowMs := t0Wall.UnixMilli()

		planL := explain(`SELECT l.tenant, l.holder_label, l.state, l.end_reason,
			(SELECT coalesce(sum(wait_ms), 0) FROM lease_waits WHERE lease_id = l.id),
			u.held_ms
			FROM leases l
			LEFT JOIN usage_receipts u ON u.lease_id = l.id
			WHERE l.ended_at_ms IS NOT NULL AND l.ended_at_ms >= ? AND l.ended_at_ms <= ?
			ORDER BY l.ended_at_ms DESC LIMIT ?`, fromMs, nowMs, 100001)
		if !strings.Contains(planL, "leases_ended") || strings.Contains(planL, "SCAN l") || strings.Contains(planL, "SCAN leases") {
			t.Errorf("Query L plan must use leases_ended without scanning leases:\n%s", planL)
		}

		planE := explain(`SELECT e.seq, e.id, e.at_ms, e.epoch, e.kind, e.severity, e.lease_id, e.session_id, e.payload_json,
			l.tenant, l.holder_label
			FROM events e
			LEFT JOIN leases l ON l.id = e.lease_id
			WHERE e.severity <> 'info' AND e.at_ms >= ? AND e.at_ms <= ?
			ORDER BY e.at_ms DESC, e.seq DESC LIMIT ?`, fromMs, nowMs, 10001)
		if !strings.Contains(planE, "events_notable_time") || strings.Contains(planE, "SCAN e") || strings.Contains(planE, "SCAN events") {
			t.Errorf("Query E plan must use events_notable_time without scanning events:\n%s", planE)
		}
	})

	t.Run("caps_lowered_marks_incomplete_and_ui_shows_notice", func(t *testing.T) {
		h := newHarness(t, func(o *harnessOpts) {
			o.mode = contractv1.ModeSlots
			o.summaryMaxLeases = 5
		})
		s := h.openSession("client-a", 600)
		endedAt := make([]string, 7)
		for i := range 7 {
			if i > 0 {
				h.clk.StepWall(time.Minute)
			}
			id, sr := h.submitLease(s, leaseReq(fmt.Sprintf("cap-%d", i), "work", 1, 0, "none", "cap-job"))
			if sr.status != http.StatusCreated {
				t.Fatalf("submit cap-%d: %d %s", i, sr.status, sr.raw)
			}
			rel := h.releaseLease(s, id, "success")
			if rel.status != http.StatusOK {
				t.Fatalf("release cap-%d: %d %s", i, rel.status, rel.raw)
			}
			endedAt[i] = h.clk.Wall().UTC().Format("2006-01-02T15:04:05.000Z")
		}

		sum := decodeSummary(t, h, "1h")
		if sum.Complete {
			t.Errorf("complete = true with 7 leases and cap 5, want false")
		}
		if sum.Leases != 5 {
			t.Errorf("leases = %d, want 5", sum.Leases)
		}
		// 5th newest of indices 0..6 is index 2 (6, 5, 4, 3, 2).
		wantCovered := endedAt[2]
		if sum.CoveredFrom == nil || string(*sum.CoveredFrom) != wantCovered {
			t.Errorf("covered_from = %v, want 5th newest ended_at %q", sum.CoveredFrom, wantCovered)
		}

		r := doUI(t, h.uiCli, "GET", "/ui/?period=1h", nil, nil)
		if r.status != http.StatusOK {
			t.Fatalf("GET /ui/?period=1h = %d, want 200", r.status)
		}
		if !strings.Contains(strings.ToLower(r.body), "covers the newest") || !strings.Contains(r.body, "since") {
			t.Errorf("UI missing incomplete-summary notice:\n%s", r.body)
		}
	})
}

// TestUIStructuralConstraints covers AC-13: package ui imports only contractv1/..., clock and stdlib;
// only cmd/hostres imports ui; ui embeds its templates/CSS; no template/HTML file under ui/ contains
// forbidden tags or attributes (ADR 0021, INV-20).
func TestUIStructuralConstraints(t *testing.T) {
	root, err := filepath.Abs(repoRoot)
	must(t, err)
	uiDir := filepath.Join(root, "ui")

	var uiGoFiles, templateFiles, cssFiles int
	hasEmbed := false

	err = filepath.WalkDir(uiDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name := d.Name()
		ext := strings.ToLower(filepath.Ext(name))
		switch {
		case ext == ".go" && !strings.HasSuffix(name, "_test.go"):
			uiGoFiles++
			src, rerr := os.ReadFile(p)
			must(t, rerr)
			if strings.Contains(string(src), "//go:embed") {
				hasEmbed = true
			}
			fset := token.NewFileSet()
			f, perr := parser.ParseFile(fset, p, src, 0)
			must(t, perr)
			for _, imp := range f.Imports {
				ip, uerr := strconv.Unquote(imp.Path.Value)
				must(t, uerr)
				if strings.HasPrefix(ip, modulePath+"/") {
					rel := strings.TrimPrefix(ip, modulePath+"/")
					if rel != "clock" && rel != "contractv1" && !strings.HasPrefix(rel, "contractv1/") && rel != "ui" && !strings.HasPrefix(rel, "ui/") {
						t.Errorf("%s imports disallowed internal package %q", filepath.Base(p), rel)
					}
				} else if strings.Contains(strings.Split(ip, "/")[0], ".") {
					t.Errorf("%s imports disallowed third-party package %q", filepath.Base(p), ip)
				}
				if ip == "database/sql" || ip == "regexp" || ip == "net/http/httptest" {
					t.Errorf("%s imports forbidden package %q", filepath.Base(p), ip)
				}
			}
		case ext == ".html" || ext == ".tmpl":
			templateFiles++
			src, rerr := os.ReadFile(p)
			must(t, rerr)
			checkHTMLHygiene(t, filepath.Base(p), string(src))
		case ext == ".css":
			cssFiles++
		}
		return nil
	})
	must(t, err)

	if uiGoFiles == 0 {
		t.Fatal("package ui has no non-test .go files")
	}
	if !hasEmbed || templateFiles == 0 || cssFiles == 0 {
		t.Errorf("package ui must embed HTML templates and CSS (embed=%t templates=%d css=%d)", hasEmbed, templateFiles, cssFiles)
	}

	// Verify no non-test Go file outside ui/ and cmd/hostres/ imports ui.
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			base := d.Name()
			if base == ".git" || base == "acceptance" || base == "tools" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		must(t, rerr)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "ui/") || strings.HasPrefix(rel, "cmd/hostres/") {
			return nil
		}
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		must(t, perr)
		for _, imp := range f.Imports {
			ip, uerr := strconv.Unquote(imp.Path.Value)
			must(t, uerr)
			if ip == modulePath+"/ui" || strings.HasPrefix(ip, modulePath+"/ui/") {
				t.Errorf("%s imports %q; only cmd/hostres may wire ui", rel, ip)
			}
		}
		return nil
	})
	must(t, err)
}
