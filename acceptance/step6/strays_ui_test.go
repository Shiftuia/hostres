package acceptance_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/ui"
)

// TestUINotableStraysKilledFacts: a strays_killed warning shows in the notable events like the other lease
// warnings, with what was stopped: the process count, the unit and the processes' names.
// S-16
func TestUINotableStraysKilledFacts(t *testing.T) {
	const leaseID = "0193a6e9-2222-7aaa-8bbb-ccccdddd0001"
	const unit = "hostres-L0193a6e922227aaa8bbbccccdddd0001.scope"
	hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
	ev := map[string]any{
		"seq":         201,
		"event_id":    "0193a6f3-aaaa-7bbb-8ccc-dddddddd0201",
		"at":          t0Wall.Add(-time.Minute).Format("2006-01-02T15:04:05.000Z"),
		"instance_id": fixInstanceID,
		"host_id":     testHostID,
		"kind":        "strays_killed",
		"severity":    "warning",
		"lease_id":    leaseID,
		"session_id":  fixSessionID,
		"payload": map[string]any{
			"holder_label": "nightly-replay", "class": "work", "units": []any{unit}, "process_count": 3,
			"processes": []any{map[string]any{"pid": 48211, "comm": "python3"}, map[string]any{"pid": 48230, "comm": "sleep"}},
		},
	}
	sumObj["notable"] = []any{ev}
	sumObj["notable_total"] = 1
	sumObj["host"] = map[string]any{"warnings": 1, "alerts": 0}
	r := renderHandler(t, ui.New(newFakeReadAPI(t, hObj, sObj, mObj, sumObj), newFakeClock()), "GET", "/ui/", nil)
	if r.status != http.StatusOK {
		t.Fatalf("render = %d, want 200; body:\n%s", r.status, r.body)
	}
	var row string
	for _, tbl := range extractTables(r.body) {
		if strings.Contains(tbl.rawText, "strays_killed") {
			row = tbl.rawText
		}
	}
	if row == "" {
		t.Fatal("no notable events table shows the strays_killed event")
	}
	for _, want := range []string{"warning", "3", unit, "python3", "sleep"} {
		if !strings.Contains(row, want) {
			t.Errorf("strays_killed notable row lacks %q:\n%s", want, row)
		}
	}
}
