package acceptance_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/ui"
)

func TestUIHistoryRowNamesAt375px(t *testing.T) {
	summary := baseSummaryObj("24h")
	group := func(tenant string, label any) map[string]any {
		return map[string]any{
			"tenant": tenant, "label": label, "leases": 1,
			"ended_by_reason": map[string]any{"client_release": 1},
			"wait_ms":         nil, "hold_ms": nil, "warnings": 0, "alerts": 0,
		}
	}
	summary["groups"] = []any{
		group("client-a", "batch"),
		group("client-b", "batch"),
		group("adhoc", nil),
	}
	summary["other"] = map[string]any{
		"group_count": 2, "leases": 2,
		"ended_by_reason": map[string]any{"client_release": 2},
		"wait_ms":         nil, "hold_ms": nil, "warnings": 0, "alerts": 0,
	}
	summary["leases"] = 5
	summary["host"] = map[string]any{"warnings": 1, "alerts": 0}
	handler := ui.New(newFakeReadAPI(t, baseHealthObj(), baseStatusObj(), baseMetricsObj(), summary), newFakeClock())

	css := renderHandler(t, handler, http.MethodGet, "/ui/static/hostres.css", nil)
	if css.status != http.StatusOK || !hasMediaRule(css.body, "max-width:600px", ".opt", "display:none") {
		t.Fatal("expected the served stylesheet to hide optional cells at 375px")
	}
	page := renderHandler(t, handler, http.MethodGet, "/ui/", nil)
	if page.status != http.StatusOK {
		t.Fatalf("render status = %d, want 200", page.status)
	}
	for _, table := range extractTables(page.body) {
		isHistory := false
		for _, header := range table.headers {
			if header.text == "Wait median" {
				isHistory = true
				break
			}
		}
		if !isHistory {
			continue
		}

		wantNames := []string{"batch", "batch", "unlabeled", "other", "host", "total"}
		if len(table.rows) != len(wantNames) {
			t.Fatalf("history has %d rows, want %d", len(table.rows), len(wantNames))
		}
		seen := make(map[string]bool)
		for i, row := range table.rows {
			name := row[0]
			if _, hidden := name.tag.attr("hidden"); hidden || name.tag.hasClass("opt") {
				t.Errorf("375px: history row %d first cell %q is hidden", i+1, name.text)
			}
			if !strings.Contains(name.text, wantNames[i]) {
				t.Errorf("375px: history row %d first cell = %q, want it to name %q", i+1, name.text, wantNames[i])
			}
			if seen[name.text] {
				t.Errorf("375px: duplicate first-column history name %q", name.text)
			}
			seen[name.text] = true
		}
		return
	}
	t.Fatal("history table missing")
}

func TestUIHeadlineWithZeroEligibleWait(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pause bool
	}{
		{"fresh_queue", false},
		{"just_unpaused", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeSlots })
			s := h.openSession("adhoc", 600)
			if _, r := h.submitLease(s, leaseReq("occupy-cpu", "prod", 12, 0, "none", "holder")); r.status != http.StatusCreated {
				t.Fatalf("submit holder: %d %s", r.status, r.raw)
			}
			setPause := func(value int) {
				t.Helper()
				if r := h.setSwitch("pause_work", value, "ops", "maintenance"); r.status != http.StatusOK {
					t.Fatalf("set pause_work = %d: %d %s", value, r.status, r.raw)
				}
			}
			if tc.pause {
				setPause(1)
			}
			id, r := h.submitLease(s, leaseReq("wait-cpu", "work", 1, 0, "none", "waiter"))
			if r.status != http.StatusCreated || r.obj["state"] != "queued" {
				t.Fatalf("submit waiter: %d %s", r.status, r.raw)
			}
			if tc.pause {
				page := doUI(t, h.uiCli, http.MethodGet, "/ui/", nil, nil)
				tone, headline, ok := extractHeadline(page.body)
				if page.status != http.StatusOK || !ok || tone != "headline-amber" || headline != "PAUSED: work" {
					t.Fatalf("paused page = %d, headline %q (%s), want 200 and PAUSED: work (headline-amber)", page.status, headline, tone)
				}
				h.clk.Advance(30 * time.Second)
				setPause(0)
			}
			status := h.doJSON(h.cli, http.MethodGet, "/v1/status", "", "", nil, "status.schema.json")
			if status.status != http.StatusOK {
				t.Fatalf("status read: %d %s", status.status, status.raw)
			}
			decoded, err := contractv1.Decode("status.schema.json", status.raw)
			must(t, err)
			var waiter *contractv1.WaitStatus
			for _, lease := range decoded.(*contractv1.Status).Leases {
				if string(lease.LeaseID) == id {
					waiter = lease.Wait
				}
			}
			if waiter == nil || waiter.EligibleWaitMs != 0 || len(waiter.Reasons) == 0 ||
				waiter.Reasons[0].Reason != contractv1.WaitReasonCPUCapacity {
				t.Fatalf("fixture should wait on CPU with zero eligible milliseconds, got %+v", waiter)
			}

			page := doUI(t, h.uiCli, http.MethodGet, "/ui/", nil, nil)
			if page.status != http.StatusOK {
				t.Fatalf("render status = %d, want 200", page.status)
			}
			tone, headline, ok := extractHeadline(page.body)
			const want = "OK: 1 running, 1 waiting (longest 0s, CPU)"
			if !ok || tone != "headline-green" || headline != want {
				t.Errorf("headline = %q (%s), want %q (headline-green)", headline, tone, want)
			}
		})
	}
}

func TestUINotableEventShowsEndedLeaseSource(t *testing.T) {
	for _, tc := range []struct {
		name, label, displayLabel string
	}{
		{"labeled", "finished <batch>", "finished <batch>"},
		{"unlabeled", "", "unlabeled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeSlots })
			s := h.openSession("client-a", 600)
			id, r := h.submitLease(s, leaseReq("finished-job", "work", 1, 0, "none", tc.label))
			if r.status != http.StatusCreated || r.obj["state"] != "granted" {
				t.Fatalf("submit lease: %d %s", r.status, r.raw)
			}
			if r := h.releaseLease(s, id, "success"); r.status != http.StatusOK || r.obj["state"] != "released" {
				t.Fatalf("release lease: %d %s", r.status, r.raw)
			}
			if r := h.confirmLease(id); r.status != http.StatusGone {
				t.Fatalf("confirm ended lease: %d %s", r.status, r.raw)
			}

			summary := decodeSummary(t, h, "24h")
			if len(summary.Notable) != 1 || summary.Notable[0].Kind != contractv1.KindLeaseConfirmDenied ||
				summary.Notable[0].LeaseID == nil || string(*summary.Notable[0].LeaseID) != id {
				t.Fatalf("fixture should have one notable event for the ended lease, got %+v", summary.Notable)
			}
			source, ok := summary.NotableLeaseSources[id]
			if !ok || string(source.Tenant) != s.tenant {
				t.Errorf("summary source for ended lease = %+v (present %t), want tenant %q", source, ok, s.tenant)
			}
			if tc.label == "" {
				if source.Label != nil {
					t.Errorf("summary label = %q, want null for unlabeled lease", *source.Label)
				}
			} else if source.Label == nil || string(*source.Label) != tc.label {
				t.Errorf("summary label = %v, want %q", source.Label, tc.label)
			}

			page := doUI(t, h.uiCli, http.MethodGet, "/ui/", nil, nil)
			if page.status != http.StatusOK {
				t.Fatalf("render status = %d, want 200", page.status)
			}
			for _, table := range extractTables(page.body) {
				for col, header := range table.headers {
					if header.text != "Lease / host" {
						continue
					}
					if len(table.rows) != 1 || len(table.rows[0]) <= col {
						t.Fatalf("expected a source cell for the one notable event, got %+v", table.rows)
					}
					want := tc.displayLabel + " (" + s.tenant + ")"
					if got := table.rows[0][col].text; got != want {
						t.Errorf("ended lease source cell = %q, want %q", got, want)
					}
					return
				}
			}
			t.Fatal("notable events table missing its source column")
		})
	}
}

// scrollBlocks maps each .scroll element of a page to its data-scroll-id, keyed by what the block
// holds: the id of its enclosing <details> (empty outside one) and the headers of its table.
func scrollBlocks(t *testing.T, label, doc string) map[string]string {
	t.Helper()
	tags := scanHTMLTags(doc)
	blocks := map[string]string{}
	seenIDs := map[string]string{}
	var open []htmlTag // open non-void elements, outermost first
	for i, tag := range tags {
		if tag.closing {
			for j := len(open) - 1; j >= 0; j-- {
				if open[j].name == tag.name {
					open = open[:j]
					break
				}
			}
			continue
		}
		if tag.hasClass("scroll") {
			details := ""
			for j := len(open) - 1; j >= 0; j-- {
				if open[j].name == "details" {
					details, _ = open[j].attr("id")
					break
				}
			}
			var headers []string
			if tables := extractTables(elementInnerHTML(doc, tags, i)); len(tables) > 0 {
				for _, h := range tables[0].headers {
					headers = append(headers, h.text)
				}
			}
			key := details + "/" + strings.Join(headers, ",")
			id, ok := tag.attr("data-scroll-id")
			switch {
			case !ok || strings.TrimSpace(id) == "":
				t.Errorf("%s: .scroll block %q has no data-scroll-id", label, key)
			case seenIDs[id] != "":
				t.Errorf("%s: data-scroll-id %q is used by both %q and %q; it must be unique", label, id, seenIDs[id], key)
			default:
				seenIDs[id] = key
			}
			if _, dup := blocks[key]; dup {
				t.Errorf("%s: two .scroll blocks hold the same table %q", label, key)
			}
			blocks[key] = id
		}
		if !htmlVoidTags[tag.name] {
			open = append(open, tag)
		}
	}
	return blocks
}

// Scroll offsets are restored by a stable id, so every .scroll block carries a unique
// data-scroll-id that names the block, not its position: the same table keeps its id when
// another block appears or disappears between two refreshes.
func TestUIScrollBlocksHaveStableIDs(t *testing.T) {
	render := func(t *testing.T, leases, events int) string {
		sObj := baseStatusObj()
		ls := []any{}
		for i := 1; i <= leases; i++ {
			ls = append(ls, makeSyntheticGrantedLease(i, fmt.Sprintf("0193a6e9-2222-7aaa-8bbb-ccccdddd%04d", i), "client-a", "work", "scroll-job", 1, 64, "none", true, nil))
		}
		sObj["leases"] = ls
		sumObj := baseSummaryObj("24h")
		notable := []any{}
		for i := events; i >= 1; i-- {
			notable = append(notable, map[string]any{
				"seq": 100 + i, "event_id": fmt.Sprintf("0193a6f3-aaaa-7bbb-8ccc-dddddddd%04d", i),
				"at":          t0Wall.Add(-time.Duration(events+1-i) * time.Minute).Format("2006-01-02T15:04:05.000Z"),
				"instance_id": fixInstanceID, "host_id": testHostID, "kind": "writer_stall", "severity": "warning",
				"payload": map[string]any{"stall_ms": 1000 + i, "sessions_extended": 1},
			})
		}
		sumObj["notable"], sumObj["notable_total"] = notable, events
		sumObj["host"] = map[string]any{"warnings": events, "alerts": 0}
		api := newFakeReadAPI(t, baseHealthObj(), sObj, baseMetricsObj(), sumObj)
		r := renderHandler(t, ui.New(api, newFakeClock()), http.MethodGet, "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("render = %d, want 200", r.status)
		}
		return r.body
	}

	// Before: no leases table, 9 events (5 shown, 4 in <details id="events-more">).
	// After: the leases table appears and the collapsed events disappear.
	before := scrollBlocks(t, "before", render(t, 0, 9))
	after := scrollBlocks(t, "after", render(t, 1, 2))

	var shared, onlyBefore, onlyAfter []string
	for key, id := range before {
		afterID, ok := after[key]
		if !ok {
			onlyBefore = append(onlyBefore, key)
			continue
		}
		shared = append(shared, key)
		if id != afterID {
			t.Errorf("block %q has data-scroll-id %q before and %q after another block appeared; it must be stable", key, id, afterID)
		}
	}
	for key := range after {
		if _, ok := before[key]; !ok {
			onlyAfter = append(onlyAfter, key)
		}
	}
	if len(shared) < 2 || len(onlyBefore) == 0 || len(onlyAfter) == 0 {
		t.Fatalf("fixture must keep at least 2 blocks and add and drop one: shared %v, only before %v, only after %v", shared, onlyBefore, onlyAfter)
	}
	// The same id must not name a different block in the other render (an index-based id would).
	byID := map[string]string{}
	for _, blocks := range []map[string]string{before, after} {
		for key, id := range blocks {
			if id == "" {
				continue
			}
			if other, ok := byID[id]; ok && other != key {
				t.Errorf("data-scroll-id %q names %q in one render and %q in the other", id, other, key)
			}
			byID[id] = key
		}
	}
}

// The refresh swap restores scroll by data-scroll-id, puts keyboard focus back on the element
// with the focused id, and does not swap while a text selection is active. The script runs only
// in a browser, so this pins that it names each hook.
func TestUIScriptNamesScrollFocusAndSelectionHooks(t *testing.T) {
	handler := ui.New(newFakeReadAPI(t, baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")), newFakeClock())
	js := renderHandler(t, handler, http.MethodGet, "/ui/static/hostres.js", nil)
	if js.status != http.StatusOK {
		t.Fatalf("script = %d, want 200", js.status)
	}
	for _, want := range []struct{ hook, why string }{
		{"data-scroll-id", "scroll offsets must be saved and restored by the block's stable id"},
		{"activeElement", "the swap must remember which element had keyboard focus"},
		{"getSelection", "the swap must be skipped while a text selection is active"},
	} {
		if !strings.Contains(js.body, want.hook) {
			t.Errorf("script does not use %q: %s", want.hook, want.why)
		}
	}
}
