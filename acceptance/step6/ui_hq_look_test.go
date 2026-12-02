package acceptance_test

// The compact HQ page: header, capacity cards, one leases table with state badges and sort
// keys, 5 notable events with the rest and the secondary sections collapsed, and the one
// served script with a no-script fallback. Markup is checked by structure; the stylesheet only
// by where its colours come from (one :root palette) and which role each state uses.

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/ui"
)

// openTag returns the index of the first opening tag named name that carries class cls ("" for any).
func openTag(tags []htmlTag, name, cls string) int {
	for i, tag := range tags {
		if !tag.closing && tag.name == name && (cls == "" || tag.hasClass(cls)) {
			return i
		}
	}
	return -1
}

// cellTags lists the tags inside one table cell, up to the next cell boundary.
func cellTags(doc string, c htmlCell) []htmlTag {
	var out []htmlTag
	for _, tag := range scanHTMLTags(doc[c.tag.end:]) {
		if tag.name == "td" || tag.name == "th" || tag.name == "tr" {
			break
		}
		out = append(out, tag)
	}
	return out
}

// enclosingDetails returns, per top-level table in extractTables order, the innermost <details> around it.
func enclosingDetails(doc string) []*htmlTag {
	var out []*htmlTag
	var open []htmlTag
	depth := 0
	for _, tag := range scanHTMLTags(doc) {
		switch {
		case tag.name == "details" && !tag.closing:
			open = append(open, tag)
		case tag.name == "details" && len(open) > 0:
			open = open[:len(open)-1]
		case tag.name == "table" && !tag.closing:
			if depth == 0 {
				var d *htmlTag
				if len(open) > 0 {
					d = &open[len(open)-1]
				}
				out = append(out, d)
			}
			depth++
		case tag.name == "table":
			depth--
		}
	}
	return out
}

func columnIndex(tbl htmlTable, header string) int {
	for i, h := range tbl.headers {
		if strings.EqualFold(h.text, header) {
			return i
		}
	}
	return -1
}

func TestUIHeaderAndCapacityCards(t *testing.T) {
	const holder = "0193a6e9-2222-7aaa-8bbb-ccccdddd0031"
	type meter struct{ value, max string }
	for _, tc := range []struct {
		name   string
		mutate func(s map[string]any)
		want   map[string][]meter
		text   map[string]string // card class -> text it must show
	}{
		{"gpu_held_psi_known", func(s map[string]any) {
			capObj := s["capacity"].(map[string]any)
			capObj["cpu"] = map[string]any{"capacity_tokens": 12, "charged_tokens": 4, "free_tokens": 8}
			mem := capObj["mem"].(map[string]any)
			mem["charged_mib"], mem["free_mib"] = 1024, 36864
			capObj["gpu"].(map[string]any)["holder_lease_id"] = holder
			s["leases"] = []any{makeSyntheticGrantedLease(1, holder, "client-a", "prod", "gpu-job", 4, 1024, "exclusive", true, nil)}
		}, map[string][]meter{
			"card-cpu": {{"4", "12"}}, "card-mem": {{"1024", "37888"}},
			"card-gpu": {{"1", "1"}}, "card-psi": {{"320", "10000"}, {"10", "10000"}},
		}, map[string]string{"card-cpu": "4 / 12 tokens", "card-gpu": "held by gpu-job (client-a)", "card-psi": "3.2%"}},
		{"gpu_free_scan_unavailable_psi_unknown", func(s map[string]any) {
			s["psi"] = nil
			s["capacity"].(map[string]any)["gpu"].(map[string]any)["scan"] = map[string]any{"scan_scope": "unavailable", "scanned_at": nil, "unleased": []any{}}
		}, map[string][]meter{
			"card-cpu": {{"0", "12"}}, "card-mem": {{"0", "37888"}}, "card-gpu": {{"0", "1"}}, "card-psi": nil,
		}, map[string]string{"card-gpu": "scan unavailable", "card-psi": "—"}},
		{"gpu_absent", func(s map[string]any) {
			gpu := s["capacity"].(map[string]any)["gpu"].(map[string]any)
			gpu["present"], gpu["render_minor"] = false, nil
		}, map[string][]meter{
			"card-cpu": {{"0", "12"}}, "card-mem": {{"0", "37888"}}, "card-gpu": nil, "card-psi": {{"320", "10000"}, {"10", "10000"}},
		}, map[string]string{"card-gpu": "none on this host"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sObj := baseStatusObj()
			tc.mutate(sObj)
			api := newFakeReadAPI(t, baseHealthObj(), sObj, baseMetricsObj(), baseSummaryObj("7d"))
			r := renderHandler(t, ui.New(api, newFakeClock()), http.MethodGet, "/ui/?period=7d", nil)
			if r.status != http.StatusOK {
				t.Fatalf("render = %d, want 200", r.status)
			}
			tags := scanHTMLTags(r.body)

			hdr := openTag(tags, "header", "")
			if hdr < 0 {
				t.Fatal("page has no <header>")
			}
			header := elementInnerHTML(r.body, tags, hdr)
			for _, want := range []string{testHostID, "cgroup", "2.2.0", "08:00"} {
				if !strings.Contains(stripHTMLTags(header), want) {
					t.Errorf("header missing %q (host, mode, contract, as-of)", want)
				}
			}
			nav := openTag(tags, "nav", "periods")
			if nav < 0 {
				t.Fatal("page has no period control <nav class=\"periods\">")
			}
			var current, links []string
			for _, tag := range scanHTMLTags(elementInnerHTML(r.body, tags, nav)) {
				if href, ok := tag.attr("href"); ok && !tag.closing {
					links = append(links, href)
				}
				if _, ok := tag.attr("aria-current"); ok {
					current = append(current, tag.name)
				}
			}
			if len(current) != 1 || current[0] == "a" || !slices.Equal(links, []string{"?period=1h", "?period=24h", "?period=30d"}) {
				t.Errorf("period control: current %v, links %v; want one non-link current and links to the other 3", current, links)
			}

			capIdx := openTag(tags, "section", "capacity")
			if capIdx < 0 {
				t.Fatal("page has no capacity section")
			}
			capHTML := elementInnerHTML(r.body, tags, capIdx)
			capTags := scanHTMLTags(capHTML)
			got := map[string][]meter{}
			for i, tag := range capTags {
				if tag.closing || !tag.hasClass("card") {
					continue
				}
				var kinds []string
				for k := range tc.want {
					if tag.hasClass(k) {
						kinds = append(kinds, k)
					}
				}
				if len(kinds) != 1 {
					t.Errorf("card %v must name exactly one resource", tag.attrs)
					continue
				}
				if _, dup := got[kinds[0]]; dup {
					t.Errorf("duplicate %s", kinds[0])
				}
				got[kinds[0]] = []meter{}
				card := elementInnerHTML(capHTML, capTags, i)
				if want := tc.text[kinds[0]]; !strings.Contains(stripHTMLTags(card), want) {
					t.Errorf("%s shows %q, want %q", kinds[0], stripHTMLTags(card), want)
				}
				for _, m := range scanHTMLTags(card) {
					if m.name == "meter" && !m.closing {
						v, _ := m.attr("value")
						mx, _ := m.attr("max")
						got[kinds[0]] = append(got[kinds[0]], meter{v, mx})
					}
				}
			}
			for k, want := range tc.want {
				if g, ok := got[k]; !ok || !slices.Equal(g, want) {
					t.Errorf("%s meters = %v (present %t), want %v", k, g, ok, want)
				}
			}
		})
	}
}

func TestUILeasesTableBadgesOrderAndSortKeys(t *testing.T) {
	const (
		idRun = "0193a6e9-2222-7aaa-8bbb-ccccdddd0041"
		idGr  = "0193a6e9-2222-7aaa-8bbb-ccccdddd0042"
		idDr  = "0193a6e9-2222-7aaa-8bbb-ccccdddd0043"
		idQ1  = "0193a6e9-2222-7aaa-8bbb-ccccdddd0044"
		idQ2  = "0193a6e9-2222-7aaa-8bbb-ccccdddd0045"
	)
	run := makeSyntheticGrantedLease(1, idRun, "client-a", "work", "run-job", 6, 1024, "none", true, nil)
	run["waited_ms"] = 45000
	gr := makeSyntheticGrantedLease(2, idGr, "client-b", "prod", "fresh-job", 2, 512, "none", false, nil)
	dr := makeSyntheticGrantedLease(3, idDr, "client-b", "prod", "drain-job", 2, 256, "none", true, "operator_revoke")
	q1 := makeSyntheticQueuedLease(1, idQ1, "client-a", "work", "q-first", 3, 256, "exclusive", "cpu_capacity", "cpu", 3, []any{idRun}, 90*1000)
	q1["wait"].(map[string]any)["wait_deadline_at"] = t0Wall.Add(2*time.Hour + 10*time.Minute).Format("2006-01-02T15:04:05.000Z")
	q2 := makeSyntheticQueuedLease(2, idQ2, "client-b", "bg", "q-second", 1, 128, "none", "class_paused", nil, nil, []any{}, 30*1000)
	sObj := baseStatusObj()
	// Interleaved on purpose: the page lists live grants first, then the queue by position.
	sObj["leases"] = []any{q2, run, q1, gr, dr}
	api := newFakeReadAPI(t, baseHealthObj(), sObj, baseMetricsObj(), baseSummaryObj("24h"))
	r := renderHandler(t, ui.New(api, newFakeClock()), http.MethodGet, "/ui/", nil)
	if r.status != http.StatusOK {
		t.Fatalf("render = %d, want 200", r.status)
	}

	var leases []htmlTable
	for _, tbl := range extractTables(r.body) {
		if strings.Contains(tbl.rawText, "run-job") || strings.Contains(tbl.rawText, "q-first") {
			leases = append(leases, tbl)
		}
	}
	if len(leases) != 1 {
		t.Fatalf("found %d tables holding leases, want one merged table", len(leases))
	}
	tbl := leases[0]
	cols := map[string]int{}
	for _, name := range []string{"Status", "Label", "CPU", "Mem MiB", "Waited", "Held", "Reason", "Times out"} {
		if cols[name] = columnIndex(tbl, name); cols[name] < 0 {
			t.Fatalf("leases table has no %q column (headers %+v)", name, tbl.headers)
		}
	}
	// Sort keys: "" means the cell shows no value and carries no data-sort.
	want := []struct {
		label, state, status, cpu, mem, waited, held, timesOut, text string
	}{
		{"run-job", "running", "1", "6", "1024", "45", "240", "", "running"},
		{"fresh-job", "granted", "2", "2", "512", "1", "240", "", "granted, not started"},
		{"drain-job", "draining", "3", "2", "256", "1", "240", "", "operator_revoke"},
		{"q-first", "waiting", "4", "3", "256", "90", "", "7800", "#1"},
		{"q-second", "waiting", "5", "1", "128", "30", "", "", "#2"},
	}
	if len(tbl.rows) != len(want) {
		t.Fatalf("leases table has %d rows, want %d", len(tbl.rows), len(want))
	}
	for i, w := range want {
		row := tbl.rows[i]
		if !strings.Contains(row[cols["Label"]].text, w.label) {
			t.Errorf("row %d label = %q, want %q", i+1, row[cols["Label"]].text, w.label)
			continue
		}
		status := row[cols["Status"]]
		var badges [][]string
		spinner := false
		for _, tag := range cellTags(r.body, status) {
			if tag.hasClass("badge") {
				cls, _ := tag.attr("class")
				badges = append(badges, slices.DeleteFunc(strings.Fields(cls), func(c string) bool { return !strings.HasPrefix(c, "badge-") }))
			}
			if hidden, _ := tag.attr("aria-hidden"); tag.hasClass("spinner") && hidden == "true" {
				spinner = true
			}
		}
		if len(badges) != 1 || !slices.Equal(badges[0], []string{"badge-" + w.state}) {
			t.Errorf("%s: badge classes %v, want one badge with badge-%s", w.label, badges, w.state)
		}
		if spinner != (w.state == "running") || !strings.Contains(status.text, w.text) {
			t.Errorf("%s: status %q spinner %t; want text %q and a hidden spinner only when running", w.label, status.text, spinner, w.text)
		}
		for col, key := range map[string]string{"Status": w.status, "CPU": w.cpu, "Mem MiB": w.mem, "Waited": w.waited, "Held": w.held, "Times out": w.timesOut} {
			got, ok := row[cols[col]].tag.attr("data-sort")
			if got != key || ok != (key != "") {
				t.Errorf("%s: %s data-sort = %q (present %t), want %q", w.label, col, got, ok, key)
			}
		}
	}
	for row, reason := range map[int]string{3: "needs 3 more CPU tokens", 4: "class is paused"} {
		if got := tbl.rows[row][cols["Reason"]].text; !strings.Contains(got, reason) {
			t.Errorf("%s reason = %q, want %q", want[row].label, got, reason)
		}
	}
}

func TestUINotableEventsAndSectionsCollapsed(t *testing.T) {
	render := func(t *testing.T, events int) uiResp {
		sumObj := baseSummaryObj("24h")
		var notable []any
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
		sumObj["leases"] = 1
		sumObj["groups"] = []any{map[string]any{
			"tenant": "client-a", "label": "hist-job", "leases": 1, "ended_by_reason": map[string]any{"client_release": 1},
			"wait_ms": nil, "hold_ms": nil, "warnings": 0, "alerts": 0,
		}}
		api := newFakeReadAPI(t, baseHealthObj(), baseStatusObj(), baseMetricsObj(), sumObj)
		r := renderHandler(t, ui.New(api, newFakeClock()), http.MethodGet, "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("render = %d, want 200", r.status)
		}
		return r
	}
	stalls := func(tbl htmlTable) string {
		var out []string
		for _, row := range tbl.rows {
			for _, c := range row {
				if strings.Contains(c.text, "stalled") {
					out = append(out, strings.TrimSuffix(strings.TrimPrefix(c.text, "writer stalled "), "ms"))
				}
			}
		}
		return strings.Join(out, ",")
	}

	r := render(t, 9)
	tables, details := extractTables(r.body), enclosingDetails(r.body)
	if len(tables) != len(details) {
		t.Fatalf("table scan mismatch: %d tables, %d enclosures", len(tables), len(details))
	}
	var shown, more []string
	for i, tbl := range tables {
		switch {
		case columnIndex(tbl, "Lease / host") >= 0 && details[i] == nil:
			shown = append(shown, stalls(tbl))
		case columnIndex(tbl, "Lease / host") >= 0:
			more = append(more, stalls(tbl))
		case columnIndex(tbl, "Key") >= 0 || columnIndex(tbl, "Wait median") >= 0:
			if details[i] == nil {
				t.Errorf("table with first header %q must sit in a closed <details>", tbl.headers[0].text)
			}
		}
	}
	if !slices.Equal(shown, []string{"1009,1008,1007,1006,1005"}) || !slices.Equal(more, []string{"1004,1003,1002,1001"}) {
		t.Errorf("events shown %v, in <details> %v; want the newest 5, then the other 4 collapsed", shown, more)
	}
	tags := scanHTMLTags(r.body)
	ids := map[string]bool{}
	for i, tag := range tags {
		if tag.name != "details" || tag.closing {
			continue
		}
		id, _ := tag.attr("id")
		if _, open := tag.attr("open"); open || id == "" || ids[id] {
			t.Errorf("<details id=%q> must be closed with a unique id", id)
		}
		ids[id] = true
		inner := elementInnerHTML(r.body, tags, i)
		innerTags := scanHTMLTags(inner)
		summary := openTag(innerTags, "summary", "")
		if summary < 0 {
			t.Errorf("<details id=%q> has no <summary>", id)
		} else if strings.Contains(inner, "writer stalled 1004ms") && !strings.Contains(stripHTMLTags(elementInnerHTML(inner, innerTags, summary)), "4") {
			t.Errorf("collapsed events summary must state the 4 hidden events")
		}
	}
	if len(ids) < 3 {
		t.Errorf("found %d <details>, want collapsed events, switches and history", len(ids))
	}

	var five []string
	for _, tbl := range extractTables(render(t, 5).body) {
		if columnIndex(tbl, "Lease / host") >= 0 {
			five = append(five, stalls(tbl))
		}
	}
	if !slices.Equal(five, []string{"1005,1004,1003,1002,1001"}) {
		t.Errorf("5 events render as %v, want all 5 in one table", five)
	}
}

func TestUIScriptProgressiveEnhancementAndRefreshCost(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	sObj := baseStatusObj()
	sObj["leases"] = []any{makeSyntheticGrantedLease(1, "0193a6e9-2222-7aaa-8bbb-ccccdddd0051", "client-a", "work", "server-rendered", 2, 256, "none", true, nil)}
	api := newFakeReadAPI(t, baseHealthObj(), sObj, baseMetricsObj(), baseSummaryObj("24h"))
	handler := ui.New(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		api.ServeHTTP(w, r)
	}), newFakeClock())
	takeCalls := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := slices.Sorted(slices.Values(calls))
		calls = nil
		return out
	}

	page := renderHandler(t, handler, http.MethodGet, "/ui/", nil)
	if got := takeCalls(); !slices.Equal(got, []string{"GET /v1/health", "GET /v1/metrics", "GET /v1/status", "GET /v1/summary"}) {
		t.Errorf("one render read %v, want each of the 4 read GETs once", got)
	}
	js := renderHandler(t, handler, http.MethodGet, "/ui/static/hostres.js", nil)
	css := renderHandler(t, handler, http.MethodGet, "/ui/static/hostres.css", nil)
	if got := takeCalls(); len(got) != 0 {
		t.Errorf("static assets issued reads %v", got)
	}
	if page.status != http.StatusOK || js.status != http.StatusOK || css.status != http.StatusOK {
		t.Fatalf("page %d, script %d, stylesheet %d; want 200", page.status, js.status, css.status)
	}
	if ct := js.hdr.Get("Content-Type"); !strings.HasPrefix(ct, "text/javascript") {
		t.Errorf("script Content-Type = %q, want text/javascript", ct)
	}
	checkSecurityHeaders(t, "script", js.hdr)
	checkHTMLHygiene(t, "page", page.body)
	if len(js.body) == 0 || len(js.body) > 10*1024 {
		t.Errorf("script is %d bytes, want a small non-empty file", len(js.body))
	}
	for _, bad := range []string{"http:", "https:", "eval(", "Function(", "document.write", "import "} {
		if strings.Contains(js.body, bad) {
			t.Errorf("script contains %q; it must use only relative URLs and no dynamic code", bad)
		}
	}

	tags := scanHTMLTags(page.body)
	var scripts, refreshes, roots []string
	for i, tag := range tags {
		if tag.closing {
			continue
		}
		if tag.name == "script" {
			src, _ := tag.attr("src")
			scripts = append(scripts, src)
		}
		if eq, _ := tag.attr("http-equiv"); tag.name == "meta" && strings.EqualFold(eq, "refresh") {
			cnt, _ := tag.attr("content")
			inNoscript := i > 0 && tags[i-1].name == "noscript" && !tags[i-1].closing
			refreshes = append(refreshes, fmt.Sprintf("%s noscript=%t", strings.TrimSpace(cnt), inNoscript))
		}
		if every, ok := tag.attr("data-refresh-s"); ok {
			id, _ := tag.attr("id")
			roots = append(roots, every)
			if id == "" || !strings.Contains(js.body, id) {
				t.Errorf("refresh root id %q must be non-empty and named by the script", id)
			}
		}
	}
	if !slices.Equal(scripts, []string{"static/hostres.js"}) || !slices.Equal(refreshes, []string{"10 noscript=true"}) || !slices.Equal(roots, []string{"10"}) {
		t.Errorf("scripts %v, meta refreshes %v, refresh roots %v; want the one script, a 10 s refresh only in <noscript>, one 10 s root", scripts, refreshes, roots)
	}
	// Complete without scripting: lease rows and cards are in the served HTML itself.
	if !slices.ContainsFunc(tags, func(tag htmlTag) bool { return tag.hasClass("card-cpu") }) || !strings.Contains(page.body, "server-rendered") {
		t.Error("the served HTML must already hold the capacity cards and lease rows")
	}
}

// cssDecl is one declaration of a style rule; root marks a top-level :root rule.
type cssDecl struct {
	selectors []string
	prop, val string
	root      bool
}

// cssDecls flattens a stylesheet into its declarations, entering at-rule blocks.
func cssDecls(src string, nested bool) []cssDecl {
	for i := strings.Index(src, "/*"); i >= 0; i = strings.Index(src, "/*") {
		end := strings.Index(src[i:], "*/")
		if end < 0 {
			src = src[:i]
			break
		}
		src = src[:i] + src[i+end+2:]
	}
	var out []cssDecl
	for {
		open := strings.IndexByte(src, '{')
		if open < 0 {
			return out
		}
		depth, end := 0, len(src)
		for i := open; i < len(src) && end == len(src); i++ {
			switch src[i] {
			case '{':
				depth++
			case '}':
				if depth--; depth == 0 {
					end = i
				}
			}
		}
		prelude := strings.TrimSpace(src[strings.LastIndexByte(src[:open], ';')+1 : open])
		body := src[open+1 : end]
		src = src[min(end+1, len(src)):]
		if strings.HasPrefix(prelude, "@") {
			out = append(out, cssDecls(body, true)...)
			continue
		}
		var sels []string
		for _, s := range strings.Split(prelude, ",") {
			sels = append(sels, strings.TrimSpace(s))
		}
		for _, d := range strings.Split(body, ";") {
			if prop, val, ok := strings.Cut(d, ":"); ok {
				out = append(out, cssDecl{sels, strings.TrimSpace(prop), strings.ToLower(strings.TrimSpace(val)), !nested && slices.Equal(sels, []string{":root"})})
			}
		}
	}
}

func TestUIStylesheetPaletteRoles(t *testing.T) {
	// The dashboard's palette: its seven brand colours and its five work-state roles, each a
	// text colour plus a background; block and ok reuse bad and good, as the dashboard does.
	palette := map[string]string{
		"--hs-paper": "#f3f5ee", "--hs-ink": "#131c1f", "--hs-lime": "#c6f433", "--hs-cyan": "#7fe3f7",
		"--hs-good": "#146f46", "--hs-bad": "#b7364a", "--hs-irony": "#126e83",
		"--hs-run": "#1d4ed8", "--hs-run-bg": "#e3ecfd", "--hs-wait": "#475467", "--hs-wait-bg": "#eceef1",
		"--hs-needs": "#8a4b02", "--hs-needs-bg": "#fdf3dc", "--hs-block": "#b7364a", "--hs-block-bg": "#fbe6e9",
		"--hs-ok": "#146f46", "--hs-ok-bg": "#e0f2e8",
	}
	roleOf := map[string]string{
		".badge-running": "run", ".badge-waiting": "wait", ".badge-granted": "needs", ".badge-draining": "block",
		".headline-red": "block", ".headline-amber": "needs", ".headline-green": "ok",
	}
	api := newFakeReadAPI(t, baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h"))
	css := renderHandler(t, ui.New(api, newFakeClock()), http.MethodGet, "/ui/static/hostres.css", nil)
	if css.status != http.StatusOK {
		t.Fatalf("stylesheet = %d, want 200", css.status)
	}
	root, used := map[string]string{}, map[string][]string{}
	for _, d := range cssDecls(css.body, false) {
		if d.root {
			root[d.prop] = d.val
		}
		literal := slices.ContainsFunc([]string{"#", "rgb(", "rgba(", "hsl(", "hsla("}, func(s string) bool { return strings.Contains(d.val, s) })
		if _, named := palette[d.prop]; literal && (!d.root || !named) {
			t.Errorf("%v { %s: %s }: colour literal outside the named :root palette", d.selectors, d.prop, d.val)
		}
		for _, sel := range d.selectors {
			used[sel] = append(used[sel], d.val)
		}
	}
	for name, want := range palette {
		got := root[name]
		for i := 0; i < 3 && strings.HasPrefix(got, "var(") && strings.HasSuffix(got, ")"); i++ {
			got = root[strings.TrimSpace(got[4:len(got)-1])]
		}
		if got != want {
			t.Errorf(":root %s = %q (resolved %q), want %s", name, root[name], got, want)
		}
	}
	for sel, want := range roleOf {
		var roles []string
		vals := strings.Join(used[sel], " ")
		for _, role := range []string{"run", "wait", "needs", "block", "ok"} {
			fg, bg := strings.Contains(vals, "var(--hs-"+role+")"), strings.Contains(vals, "var(--hs-"+role+"-bg)")
			if fg && bg {
				roles = append(roles, role)
			} else if fg || bg {
				roles = append(roles, role+" (half)")
			}
		}
		if !slices.Equal(roles, []string{want}) {
			t.Errorf("%s uses roles %v, want both var(--hs-%s) and var(--hs-%s-bg) and no other role", sel, roles, want, want)
		}
	}
}
