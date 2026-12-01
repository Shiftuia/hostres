package acceptance_test

// AC-5, AC-6, AC-9, AC-11, AC-12: headline rules and precedence, capacity/running/waiting tables,
// notable event facts and truncation, partial failure and undecodable read handling, Authorization
// ignored/unlogged, and responsive table markup (ADR 0021).

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/Shiftuia/hostres/ui"
)

func makeSyntheticGrantedLease(seq int, id, tenant, class string, label any, cpu, mem int, gpu string, confirmed bool, drainingReason any) map[string]any {
	req := map[string]any{
		"request_id": fmt.Sprintf("req-%d", seq),
		"class":      class,
		"cpu_tokens": cpu,
		"mem_mib":    mem,
		"gpu":        gpu,
	}
	if label != nil {
		req["holder_label"] = label
	}
	state := "granted"
	if drainingReason != nil {
		state = "draining"
	}
	lv := map[string]any{
		"lease_id":          id,
		"seq":               seq,
		"host_id":           testHostID,
		"session_id":        fixSessionID,
		"tenant":            tenant,
		"session_holder":    "worker",
		"class":             class,
		"state":             state,
		"rev":               2,
		"request":           req,
		"enqueued_at":       t0Wall.Add(-5 * time.Minute).Format("2006-01-02T15:04:05.000Z"),
		"granted_at":        t0Wall.Add(-4 * time.Minute).Format("2006-01-02T15:04:05.000Z"),
		"waited_ms":         1500,
		"wait_ms_by_reason": map[string]any{"cpu_capacity": 1500},
		"grant": map[string]any{
			"mode":         "cgroup",
			"slice":        leaseSlice(class, id),
			"cpu_weight":   cpu * 100,
			"mem_high_mib": nil,
			"mem_max_mib":  mem * 3 / 2,
			"threads":      max(cpu, 1),
			"env": map[string]any{
				"HOSTRES_LEASE":        id,
				"HOSTRES_CPU":          fmt.Sprintf("%d", cpu),
				"HOSTRES_MEM_MIB":      fmt.Sprintf("%d", mem),
				"HOSTRES_GPU":          gpu,
				"HOSTRES_ENDPOINT":     "unix:///run/hostres/hostres.sock",
				"HOSTRES_SLICE":        leaseSlice(class, id),
				"OMP_NUM_THREADS":      fmt.Sprintf("%d", max(cpu, 1)),
				"OPENBLAS_NUM_THREADS": fmt.Sprintf("%d", max(cpu, 1)),
				"MKL_NUM_THREADS":      fmt.Sprintf("%d", max(cpu, 1)),
				"NUMEXPR_MAX_THREADS":  fmt.Sprintf("%d", max(cpu, 1)),
			},
		},
	}
	if confirmed {
		lv["confirmed_at"] = t0Wall.Add(-3*time.Minute - 50*time.Second).Format("2006-01-02T15:04:05.000Z")
	}
	if drainingReason != nil {
		lv["end_reason"] = drainingReason
	}
	return lv
}

func makeSyntheticQueuedLease(seq int, id, tenant, class string, label any, cpu, mem int, gpu, reason string, resource any, shortBy any, blockedBy []any, waitMs int) map[string]any {
	req := map[string]any{
		"request_id": fmt.Sprintf("req-%d", seq),
		"class":      class,
		"cpu_tokens": cpu,
		"mem_mib":    mem,
		"gpu":        gpu,
	}
	if label != nil {
		req["holder_label"] = label
	}
	return map[string]any{
		"lease_id":       id,
		"seq":            seq,
		"host_id":        testHostID,
		"session_id":     fixSessionID,
		"tenant":         tenant,
		"session_holder": "worker",
		"class":          class,
		"state":          "queued",
		"rev":            1,
		"request":        req,
		"enqueued_at":    t0Wall.Add(-time.Duration(waitMs) * time.Millisecond).Format("2006-01-02T15:04:05.000Z"),
		"wait": map[string]any{
			"position":          seq,
			"class_position":    seq,
			"eligible_wait_ms":  waitMs,
			"wait_deadline_at":  nil,
			"wait_ms_by_reason": map[string]any{},
			"reasons": []any{
				map[string]any{
					"reason":     reason,
					"resource":   resource,
					"short_by":   shortBy,
					"blocked_by": blockedBy,
					"eta_at":     nil,
				},
			},
		},
	}
}

func hasClass(html, wantClass string) bool {
	for _, tag := range scanHTMLTags(html) {
		if tag.closing {
			continue
		}
		if cls, ok := tag.attr("class"); ok {
			for _, f := range strings.Fields(cls) {
				if f == wantClass {
					return true
				}
			}
		}
	}
	return false
}

// TestUIHeadlineRulesAndPrecedence covers AC-5: all 7 headline rules, tone classes,
// pairwise precedence combinations, summary suffix, and live daemon fixtures.
func TestUIHeadlineRulesAndPrecedence(t *testing.T) {
	clk := newFakeClock()

	const (
		lease1 = "0193a6e9-2222-7aaa-8bbb-ccccdddd0001"
		lease2 = "0193a6e9-2222-7aaa-8bbb-ccccdddd0002"
		lease3 = "0193a6e9-2222-7aaa-8bbb-ccccdddd0003"
	)

	cases := []struct {
		name      string
		setup     func(h, s, m, sum map[string]any)
		override  func(*fakeReadAPI)
		wantClass string
		wantParts []string
		wantExact string
		forbid    []string
	}{
		{
			name: "rule1_failing_db",
			setup: func(h, s, m, sum map[string]any) {
				h["status"] = "failing"
				h["checks"] = []any{
					map[string]any{"check": "db_writable", "result": "failed"},
				}
			},
			wantClass: "headline-red",
			wantParts: []string{"FAILING: database not writable"},
		},
		{
			name: "rule2_recovering_status",
			setup: func(h, s, m, sum map[string]any) {
				s["recovering"] = true
			},
			wantClass: "headline-amber",
			wantParts: []string{"RECOVERING: grants wait for slice checks"},
		},
		{
			name: "rule2_starting_503",
			setup: func(h, s, m, sum map[string]any) {},
			override: func(api *fakeReadAPI) {
				raw, _ := json.Marshal(map[string]any{
					"code": "daemon_recovering", "message": "starting", "retry_after_s": 1,
				})
				api.status = func() (int, []byte) { return 503, raw }
			},
			wantClass: "headline-amber",
			wantParts: []string{"STARTING"},
		},
		{
			name: "rule3_unleased_gpu_holder",
			setup: func(h, s, m, sum map[string]any) {
				gpu := s["capacity"].(map[string]any)["gpu"].(map[string]any)
				gpu["scan"].(map[string]any)["unleased"] = []any{
					map[string]any{"pid": 4321, "comm": "blender", "cgroup": "/app.slice/x", "active": true, "first_seen": fixNow(), "engine_ns": 100, "vram_bytes": 1024},
					map[string]any{"pid": 4322, "comm": "ffmpeg", "cgroup": "/app.slice/y", "active": false, "first_seen": fixNow(), "engine_ns": nil, "vram_bytes": nil},
				}
			},
			wantClass: "headline-red",
			wantParts: []string{"ALERT: GPU used outside a lease by blender (pid 4321)", "+1 more"},
		},
		{
			name: "rule4_degraded",
			setup: func(h, s, m, sum map[string]any) {
				h["status"] = "degraded"
				h["checks"] = []any{
					map[string]any{"check": "db_writable", "result": "ok"},
					map[string]any{"check": "dbus_reachable", "result": "failed"},
					map[string]any{"check": "gpu_scan", "result": "failed"},
				}
			},
			wantClass: "headline-amber",
			wantParts: []string{"DEGRADED:", "systemd", "GPU"},
		},
		{
			name: "rule5_draining_lease",
			setup: func(h, s, m, sum map[string]any) {
				s["leases"] = []any{
					makeSyntheticGrantedLease(1, lease1, "client-a", "work", "job-a", 2, 256, "none", true, "client_release"),
					makeSyntheticGrantedLease(2, lease2, "client-b", "work", "job-b", 2, 256, "none", true, "operator_revoke"),
				}
			},
			wantClass: "headline-amber",
			wantParts: []string{"WARNING:", "2 leases ended but processes still run"},
		},
		{
			name: "rule5_unleased_slice",
			setup: func(h, s, m, sum map[string]any) {
				s["unleased_slices"] = []any{
					map[string]any{"unit": "res-work-L0193a6e922227aaa8bbbccccdddd0099.slice", "populated": true, "first_seen": fixNow()},
				}
			},
			wantClass: "headline-amber",
			wantParts: []string{"WARNING:", "unmanaged lease slice still running"},
		},
		{
			name: "rule5_unpopulated_unleased_slice_is_ok",
			setup: func(h, s, m, sum map[string]any) {
				s["unleased_slices"] = []any{
					map[string]any{"unit": "res-work-L0193a6e922227aaa8bbbccccdddd0098.slice", "populated": false, "first_seen": fixNow()},
				}
			},
			wantClass: "headline-green",
			wantParts: []string{"OK: idle, nothing running or waiting"},
			forbid:    []string{"WARNING:"},
		},
		{
			name: "rule6_paused_classes",
			setup: func(h, s, m, sum map[string]any) {
				switches := s["switches"].([]any)
				for _, sw := range switches {
					m := sw.(map[string]any)
					if m["key"] == "pause_bg" || m["key"] == "pause_work" {
						m["value"] = 1
					}
				}
			},
			wantClass: "headline-amber",
			wantParts: []string{"PAUSED:", "bg", "work"},
		},
		{
			name: "rule6_paused_with_summary_suffix",
			setup: func(h, s, m, sum map[string]any) {
				for _, sw := range s["switches"].([]any) {
					m := sw.(map[string]any)
					if m["key"] == "pause_bg" {
						m["value"] = 1
					}
				}
				sum["host"] = map[string]any{"warnings": 1, "alerts": 1}
			},
			wantClass: "headline-amber",
			wantParts: []string{"PAUSED:", "bg", "1 warning", "1 alert", "24h"},
		},
		{
			name:      "rule7_idle_no_suffix_at_zero",
			setup:     func(h, s, m, sum map[string]any) {},
			wantClass: "headline-green",
			wantParts: []string{"OK: idle, nothing running or waiting"},
			forbid:    []string{"0 warnings", "0 alerts", "in last 24h"},
		},
		{
			name: "rule7_idle_with_summary_suffix",
			setup: func(h, s, m, sum map[string]any) {
				sum["leases"] = 1
				sum["groups"] = []any{
					map[string]any{
						"tenant": "client-a", "label": "batch", "leases": 1,
						"ended_by_reason": map[string]any{"client_release": 1},
						"wait_ms":         nil, "hold_ms": nil,
						"warnings": 2, "alerts": 1,
					},
				}
			},
			wantClass: "headline-green",
			wantParts: []string{"OK: idle, nothing running or waiting", "2 warnings", "1 alert", "24h"},
		},
		{
			name: "rule7_running_with_summary_suffix",
			setup: func(h, s, m, sum map[string]any) {
				s["leases"] = []any{
					makeSyntheticGrantedLease(1, lease1, "client-a", "work", "a", 2, 256, "none", true, nil),
					makeSyntheticGrantedLease(2, lease2, "client-b", "prod", "b", 2, 256, "none", true, nil),
				}
				sum["leases"] = 2
				sum["host"] = map[string]any{"warnings": 1, "alerts": 0}
				sum["groups"] = []any{
					map[string]any{
						"tenant": "client-a", "label": "a", "leases": 1,
						"ended_by_reason": map[string]any{"client_release": 1},
						"wait_ms":         nil, "hold_ms": nil,
						"warnings": 2, "alerts": 1,
					},
				}
				sum["other"] = map[string]any{
					"group_count": 1, "leases": 1,
					"ended_by_reason": map[string]any{"client_release": 1},
					"wait_ms":         nil, "hold_ms": nil,
					"warnings": 1, "alerts": 1,
				}
			},
			wantClass: "headline-green",
			wantParts: []string{"OK: 2 leases running, nothing waiting", "4 warnings", "2 alerts", "24h"},
		},
		{
			name: "rule7_running_and_waiting_with_summary_suffix",
			setup: func(h, s, m, sum map[string]any) {
				s["leases"] = []any{
					makeSyntheticGrantedLease(1, lease1, "client-a", "work", "a", 12, 256, "none", true, nil),
					makeSyntheticQueuedLease(2, lease2, "client-b", "work", "q1", 2, 256, "none", "mem_capacity", "mem", 256, []any{lease1}, 5*60*1000),
					makeSyntheticQueuedLease(3, lease3, "client-b", "work", "q2", 2, 256, "none", "cpu_capacity", "cpu", 2, []any{lease1}, 14*60*1000),
				}
				sum["host"] = map[string]any{"warnings": 2, "alerts": 1}
			},
			wantClass: "headline-green",
			wantExact: "OK: 1 running, 2 waiting (longest 14m, CPU) — 2 warnings, 1 alert in last 24h",
		},
		// Pairwise precedence checks:
		{
			name: "precedence_rule1_beats_rule3",
			setup: func(h, s, m, sum map[string]any) {
				h["status"] = "failing"
				h["checks"] = []any{map[string]any{"check": "db_writable", "result": "failed"}}
				gpu := s["capacity"].(map[string]any)["gpu"].(map[string]any)
				gpu["scan"].(map[string]any)["unleased"] = []any{
					map[string]any{"pid": 999, "comm": "rogue", "cgroup": "/app.slice/r", "active": true, "first_seen": fixNow(), "engine_ns": nil, "vram_bytes": nil},
				}
			},
			wantClass: "headline-red",
			wantParts: []string{"FAILING: database not writable"},
			forbid:    []string{"ALERT: GPU used outside a lease"},
		},
		{
			name: "precedence_rule2_beats_rule3",
			setup: func(h, s, m, sum map[string]any) {
				s["recovering"] = true
				gpu := s["capacity"].(map[string]any)["gpu"].(map[string]any)
				gpu["scan"].(map[string]any)["unleased"] = []any{
					map[string]any{"pid": 999, "comm": "rogue", "cgroup": "/app.slice/r", "active": true, "first_seen": fixNow(), "engine_ns": nil, "vram_bytes": nil},
				}
			},
			wantClass: "headline-amber",
			wantParts: []string{"RECOVERING: grants wait for slice checks"},
			forbid:    []string{"ALERT: GPU used outside a lease"},
		},
		{
			name: "precedence_rule3_beats_rule4",
			setup: func(h, s, m, sum map[string]any) {
				h["status"] = "degraded"
				h["checks"] = []any{map[string]any{"check": "dbus_reachable", "result": "failed"}}
				gpu := s["capacity"].(map[string]any)["gpu"].(map[string]any)
				gpu["scan"].(map[string]any)["unleased"] = []any{
					map[string]any{"pid": 777, "comm": "miner", "cgroup": "/app.slice/m", "active": true, "first_seen": fixNow(), "engine_ns": nil, "vram_bytes": nil},
				}
			},
			wantClass: "headline-red",
			wantParts: []string{"ALERT: GPU used outside a lease by miner (pid 777)"},
			forbid:    []string{"DEGRADED:"},
		},
		{
			name: "precedence_rule4_beats_rule5",
			setup: func(h, s, m, sum map[string]any) {
				h["status"] = "degraded"
				h["checks"] = []any{map[string]any{"check": "dbus_reachable", "result": "failed"}}
				s["leases"] = []any{
					makeSyntheticGrantedLease(1, lease1, "client-a", "work", "a", 2, 256, "none", true, "client_release"),
				}
			},
			wantClass: "headline-amber",
			wantParts: []string{"DEGRADED:"},
			forbid:    []string{"WARNING:"},
		},
		{
			name: "precedence_rule5_beats_rule6",
			setup: func(h, s, m, sum map[string]any) {
				s["leases"] = []any{
					makeSyntheticGrantedLease(1, lease1, "client-a", "work", "a", 2, 256, "none", true, "client_release"),
				}
				for _, sw := range s["switches"].([]any) {
					m := sw.(map[string]any)
					if m["key"] == "pause_bg" {
						m["value"] = 1
					}
				}
			},
			wantClass: "headline-amber",
			wantParts: []string{"WARNING:", "1 lease ended but processes still run"},
			forbid:    []string{"PAUSED:"},
		},
		{
			name: "precedence_rule6_beats_rule7",
			setup: func(h, s, m, sum map[string]any) {
				s["leases"] = []any{
					makeSyntheticGrantedLease(1, lease1, "client-a", "work", "a", 2, 256, "none", true, nil),
				}
				for _, sw := range s["switches"].([]any) {
					m := sw.(map[string]any)
					if m["key"] == "pause_bg" {
						m["value"] = 1
					}
				}
			},
			wantClass: "headline-amber",
			wantParts: []string{"PAUSED:", "bg"},
			forbid:    []string{"OK:"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
			tc.setup(hObj, sObj, mObj, sumObj)
			api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
			if tc.override != nil {
				tc.override(api)
			}
			r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
			if r.status != http.StatusOK {
				t.Fatalf("status = %d, want 200; body:\n%s", r.status, r.body)
			}
			toneClass, headlineText, ok := extractHeadline(r.body)
			if !ok {
				t.Fatalf("missing headline element with headline-* tone class in HTML:\n%s", r.body)
			}
			if toneClass != tc.wantClass {
				t.Errorf("headline tone class = %q, want %q (headline: %q)", toneClass, tc.wantClass, headlineText)
			}
			if tc.wantExact != "" && headlineText != tc.wantExact {
				t.Errorf("headline = %q, want %q", headlineText, tc.wantExact)
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(headlineText, part) {
					t.Errorf("headline %q missing %q", headlineText, part)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(headlineText, bad) {
					t.Errorf("headline %q contains forbidden %q", headlineText, bad)
				}
			}
		})
	}

	// End-to-end check on a live daemon with pause_bg set and D-Bus down.
	t.Run("live_daemon_pause_and_dbus_down", func(t *testing.T) {
		h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeCgroup })
		rIdle := doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
		if rIdle.status != http.StatusOK || !strings.Contains(rIdle.body, "OK: idle") || !hasClass(rIdle.body, "headline-green") {
			t.Fatalf("idle live render = %d, want green OK: idle;\n%s", rIdle.status, rIdle.body)
		}
		h.setSwitch("pause_bg", 1, "ops", "maintenance")
		rPaused := doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
		if rPaused.status != http.StatusOK || !strings.Contains(rPaused.body, "PAUSED:") || !strings.Contains(rPaused.body, "bg") || !hasClass(rPaused.body, "headline-amber") {
			t.Fatalf("paused live render = %d, want amber PAUSED: bg;\n%s", rPaused.status, rPaused.body)
		}
	})
}

// TestUICapacityRunningAndWaitingViews covers AC-6: 3 granted leases (a, b, unlabeled),
// 2 queued leases (cpu_capacity with <b>x</b> escaped, gpu_held), switch audit fields,
// header clock/instance metadata, capacity/running/waiting details, and >50 queued truncation.
func TestUICapacityRunningAndWaitingViews(t *testing.T) {
	t.Run("live_capacity_running_waiting_and_escaping", func(t *testing.T) {
		h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeCgroup })
		sa := h.openSession("client-a", 600)
		sb := h.openSession("client-b", 600)
		sad := h.openSession("adhoc", 600)

		// 3 granted leases filling all 12 CPU tokens and the exclusive GPU:
		idA, _ := h.submitLease(sa, leaseReq("r-a", "prod", 4, 1024, "exclusive", "a"))
		h.awaitLeaseState(idA, "granted")
		h.host.placeUnit(leaseSlice("prod", idA), "job-a.service", selfPID)
		if cr := h.confirmLease(idA); cr.status != http.StatusOK {
			t.Fatalf("confirm lease a: %d %s", cr.status, cr.raw)
		}

		idB, _ := h.submitLease(sb, leaseReq("r-b", "work", 4, 512, "none", "b"))
		h.awaitLeaseState(idB, "granted") // intentionally unconfirmed -> "granted, not started"

		idU, _ := h.submitLease(sad, leaseReq("r-u", "bg", 4, 512, "none", ""))
		h.awaitLeaseState(idU, "granted") // nil label -> "unlabeled"

		// 2 queued leases: one blocked by cpu_capacity with HTML-special label, one blocked by gpu_held.
		idQ1, r1 := h.submitLease(sa, leaseReq("r-q1", "work", 2, 0, "none", "<b>x</b>"))
		if r1.status != http.StatusCreated {
			t.Fatalf("submit q1: %d %s", r1.status, r1.raw)
		}
		h.awaitLeaseState(idQ1, "queued")

		idQ2, r2 := h.submitLease(sb, leaseReq("r-q2", "prod", 0, 0, "exclusive", "gpu-waiter"))
		if r2.status != http.StatusCreated {
			t.Fatalf("submit q2: %d %s", r2.status, r2.raw)
		}
		h.awaitLeaseState(idQ2, "queued")

		// One audited switch row.
		h.setSwitch("pause_bg", 1, "ops", "maintenance")
		h.clk.Advance(5 * time.Second)

		r := doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
		if r.status != http.StatusOK {
			t.Fatalf("GET /ui/ = %d, want 200; body:\n%s", r.status, r.body)
		}
		checkHTMLHygiene(t, "AC-6 dashboard", r.body)

		for _, want := range []string{
			testHostID,
			"cgroup",
			"2.2.0",
			"12 / 12 tokens",
			"<meter",
			"available",
			"held by a (client-a)",
			"client-a",
			"client-b",
			"adhoc",
			"granted, not started",
			"unlabeled",
			"pause_bg",
			"ops",
			"maintenance",
			"&lt;b&gt;x&lt;/b&gt;",
			"gpu-waiter",
			"GPU held by a",
			"needs 2 more CPU tokens",
		} {
			if !strings.Contains(r.body, want) {
				t.Errorf("AC-6 dashboard missing %q", want)
			}
		}
		if strings.Contains(r.body, "<b>x</b>") {
			t.Errorf("AC-6 dashboard contains unescaped <b>x</b>")
		}
	})

	t.Run("dashboard_details_header_capacity_running_waiting", func(t *testing.T) {
		clk := newFakeClock()
		const (
			longLabel = "long-label-0123456789-abcdefghijklmnopqrstuvwxyz-56chars"
			leaseLong = "0193a6e9-2222-7aaa-8bbb-ccccdddd0011"
			leaseDrn  = "0193a6e9-2222-7aaa-8bbb-ccccdddd0012"
			leaseQ1   = "0193a6e9-2222-7aaa-8bbb-ccccdddd0013"
			leaseQ2   = "0193a6e9-2222-7aaa-8bbb-ccccdddd0014"
		)
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		capObj := sObj["capacity"].(map[string]any)
		capObj["cpu"] = map[string]any{"capacity_tokens": 10, "charged_tokens": 12, "free_tokens": -2}
		capObj["mem"] = map[string]any{
			"total_mib": 46080, "reserve_mib": 8192, "budget_mib": 37888,
			"charged_mib": 18432, "free_mib": 19456, "available_mib": 22630,
		}
		sObj["psi"] = map[string]any{"cpu_some_avg10_bp": 320, "mem_some_avg10_bp": 10}

		lg := makeSyntheticGrantedLease(1, leaseLong, "client-a", "work", longLabel, 6, 1024, "none", true, nil)
		lg["waited_ms"] = 45000
		dr := makeSyntheticGrantedLease(2, leaseDrn, "client-b", "prod", "drain-job", 6, 512, "none", true, "operator_revoke")
		q1 := makeSyntheticQueuedLease(1, leaseQ1, "client-a", "work", "q-deadline", 3, 256, "exclusive", "cpu_capacity", "cpu", 3, []any{leaseLong}, 90*1000)
		q1Wait := q1["wait"].(map[string]any)
		q1Wait["wait_deadline_at"] = t0Wall.Add(2*time.Hour + 10*time.Minute).Format("2006-01-02T15:04:05.000Z")
		q1Wait["reasons"] = []any{
			map[string]any{"reason": "cpu_capacity", "resource": "cpu", "short_by": 3, "blocked_by": []any{leaseLong}, "eta_at": nil},
			map[string]any{"reason": "class_paused", "resource": nil, "short_by": nil, "blocked_by": []any{}, "eta_at": nil},
		}
		q2 := makeSyntheticQueuedLease(2, leaseQ2, "client-b", "bg", "q-never", 1, 128, "none", "class_paused", nil, nil, []any{}, 30*1000)
		sObj["leases"] = []any{lg, dr, q1, q2}

		api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
		uiHandler := ui.New(api, clk)
		r := renderHandler(t, uiHandler, "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("details render = %d, want 200; body:\n%s", r.status, r.body)
		}

		// Header: relative started time from injected clock, 8-hex instance and UTC time in title.
		visible := stripHTMLTags(r.body)
		if !strings.Contains(visible, "started 3d ago") {
			t.Errorf("header missing 'started 3d ago' derived from injected clock")
		}
		hasInstanceTitle, hasStartUTCTitle, hasFullLabelTitle, hasDeadlineUTCTitle, hasAllReasonsTitle := false, false, false, false, false
		for _, tag := range scanHTMLTags(r.body) {
			if tag.closing {
				continue
			}
			title, ok := tag.attr("title")
			if !ok {
				continue
			}
			if strings.Contains(title, "0193a5c0") {
				hasInstanceTitle = true
			}
			if strings.Contains(title, "2026-11-26") && strings.Contains(title, "08:00:00") {
				hasStartUTCTitle = true
			}
			if title == longLabel {
				hasFullLabelTitle = true
			}
			if strings.Contains(title, "10:10:00") {
				hasDeadlineUTCTitle = true
			}
			if strings.Contains(title, "CPU") && strings.Contains(strings.ToLower(title), "paused") {
				hasAllReasonsTitle = true
			}
		}
		if !hasInstanceTitle {
			t.Errorf("missing title attribute with 8-hex instance prefix '0193a5c0'")
		}
		if !hasStartUTCTitle {
			t.Errorf("missing title attribute with UTC started_at timestamp (2026-11-26 08:00:00)")
		}
		if !hasFullLabelTitle {
			t.Errorf("long running label missing full title=%q", longLabel)
		}
		if !hasDeadlineUTCTitle {
			t.Errorf("waiting timeout missing UTC title attribute (10:10:00)")
		}
		if !hasAllReasonsTitle {
			t.Errorf("waiting reason cell missing title attribute listing all reasons (CPU + paused)")
		}

		// Advance injected clock by 1 day and verify relative time updates.
		clk.StepWall(24 * time.Hour)
		rLater := renderHandler(t, uiHandler, "GET", "/ui/", nil)
		if rLater.status != http.StatusOK || !strings.Contains(stripHTMLTags(rLater.body), "started 4d ago") {
			t.Errorf("after advancing injected clock 24h, header did not update to 'started 4d ago'")
		}

		// Capacity: CPU over-capacity, memory GiB + available, PSI percentages.
		for _, want := range []string{"12 / 10 tokens", "over by 2", "18.0", "37.0", "22.1", "available", "3.2", "0.1"} {
			if !strings.Contains(visible, want) {
				t.Errorf("capacity section missing %q", want)
			}
		}

		// Running label truncated at 48 chars in visible text (ellipsis), full preserved in title above.
		if strings.Contains(visible, "56chars") {
			t.Errorf("56-char label was not truncated in visible text")
		}
		if !strings.Contains(visible, "long-label-0123456789-abcdefghijklmnopqrstuvwxy") ||
			(!strings.Contains(visible, "…") && !strings.Contains(visible, "...")) {
			t.Errorf("truncated label missing prefix and ellipsis in visible text")
		}

		// Verify Running and Waiting table columns and values.
		tables := extractTables(r.body)
		findTable := func(headerSubstr string) *htmlTable {
			want := strings.ToLower(headerSubstr)
			for i := range tables {
				for _, h := range tables[i].headers {
					if strings.Contains(strings.ToLower(h.text), want) {
						return &tables[i]
					}
				}
			}
			return nil
		}
		runTbl := findTable("held")
		if runTbl == nil {
			t.Errorf("running table missing 'Held' column header")
		} else {
			hasWaitedHdr := false
			for _, h := range runTbl.headers {
				if strings.Contains(strings.ToLower(h.text), "waited") {
					hasWaitedHdr = true
				}
			}
			if !hasWaitedHdr {
				t.Errorf("running table missing 'Waited' column header")
			}
			for _, want := range []string{"45s", "4m", "draining", "revoke"} {
				if !strings.Contains(strings.ToLower(runTbl.rawText), strings.ToLower(want)) {
					t.Errorf("running table missing %q", want)
				}
			}
		}

		waitTbl := findTable("times out")
		if waitTbl == nil {
			t.Errorf("waiting table missing 'Times out' column header")
		} else {
			hasPosHdr, hasGPUHdr := false, false
			for _, h := range waitTbl.headers {
				ht := strings.ToLower(strings.TrimSpace(h.text))
				if ht == "#" {
					hasPosHdr = true
				}
				if strings.Contains(ht, "gpu") {
					hasGPUHdr = true
				}
			}
			if !hasPosHdr {
				t.Errorf("waiting table missing '#' queue-position column header")
			}
			if !hasGPUHdr {
				t.Errorf("waiting table missing 'GPU' column header")
			}
			for _, want := range []string{"needs 3 more CPU tokens", "2h 10m", "never"} {
				if !strings.Contains(waitTbl.rawText, want) {
					t.Errorf("waiting table missing %q", want)
				}
			}
		}

		// GPU absent + null PSI render explicit fallback strings.
		h2, s2, m2, sum2 := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		gpu2 := s2["capacity"].(map[string]any)["gpu"].(map[string]any)
		gpu2["present"] = false
		gpu2["render_minor"] = nil
		s2["psi"] = nil
		rNoGPU := renderHandler(t, ui.New(newFakeReadAPI(t, h2, s2, m2, sum2), newFakeClock()), "GET", "/ui/", nil)
		if rNoGPU.status != http.StatusOK {
			t.Fatalf("no-GPU render = %d, want 200", rNoGPU.status)
		}
		visNoGPU := stripHTMLTags(rNoGPU.body)
		if !strings.Contains(visNoGPU, "none on this host") {
			t.Errorf("absent GPU missing 'none on this host'")
		}
		psiIdx := strings.Index(strings.ToLower(visNoGPU), "psi")
		if psiIdx < 0 || !strings.Contains(visNoGPU[psiIdx:], "—") {
			t.Errorf("null PSI missing PSI label and '—'")
		}

		// GPU scan unavailable renders explicit message.
		h3, s3, m3, sum3 := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		gpu3 := s3["capacity"].(map[string]any)["gpu"].(map[string]any)
		gpu3["scan"] = map[string]any{"scan_scope": "unavailable", "scanned_at": nil, "unleased": []any{}}
		rScanUnavail := renderHandler(t, ui.New(newFakeReadAPI(t, h3, s3, m3, sum3), newFakeClock()), "GET", "/ui/", nil)
		if rScanUnavail.status != http.StatusOK {
			t.Fatalf("scan-unavailable render = %d, want 200", rScanUnavail.status)
		}
		if !strings.Contains(strings.ToLower(stripHTMLTags(rScanUnavail.body)), "scan unavailable") {
			t.Errorf("unavailable GPU scan missing 'scan unavailable'")
		}
	})

	t.Run("queued_over_50_shows_n_more", func(t *testing.T) {
		clk := newFakeClock()
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		var leases []any
		for i := 1; i <= 55; i++ {
			id := fmt.Sprintf("0193a6e9-2222-7aaa-8bbb-ccccdddd%04d", i)
			leases = append(leases, makeSyntheticQueuedLease(i, id, "client-a", "work", fmt.Sprintf("waiter-%02d", i), 1, 0, "none", "cpu_capacity", "cpu", 1, []any{}, i*1000))
		}
		sObj["leases"] = leases
		api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
		r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("55 queued render = %d, want 200", r.status)
		}
		if !strings.Contains(r.body, "5 more") {
			t.Errorf("55 queued leases missing '5 more' overflow indicator")
		}
		if strings.Contains(r.body, "waiter-55") {
			t.Errorf("55th queued lease rendered past the 50-row cap")
		}
	})
}

// TestUINotableEventsFactsAndTruncation covers AC-9: per-kind event facts, open-now items,
// newest-first ordering, and 50-row truncation with "N more in this period".
func TestUINotableEventsFactsAndTruncation(t *testing.T) {
	clk := newFakeClock()
	const leaseID = "0193a6e9-2222-7aaa-8bbb-ccccdddd0001"
	mkEv := func(seq int, ago time.Duration, kind, sev string, withLease bool, payload map[string]any) map[string]any {
		ev := map[string]any{
			"seq":         seq,
			"event_id":    fmt.Sprintf("0193a6f3-aaaa-7bbb-8ccc-dddddddd%04d", seq),
			"at":          t0Wall.Add(-ago).Format("2006-01-02T15:04:05.000Z"),
			"instance_id": fixInstanceID,
			"host_id":     testHostID,
			"kind":        kind,
			"severity":    sev,
			"payload":     payload,
		}
		if withLease {
			ev["lease_id"] = leaseID
			ev["session_id"] = fixSessionID
		}
		return ev
	}

	t.Run("all_kinds_facts_open_now_and_newest_first", func(t *testing.T) {
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		// Keep the lease referenced by notable events live so lease label/tenant can be resolved.
		sObj["leases"] = []any{
			makeSyntheticGrantedLease(1, leaseID, "client-a", "work", "throttled-job", 2, 1024, "none", true, nil),
		}
		// Open-now items in status.
		sObj["capacity"].(map[string]any)["gpu"].(map[string]any)["scan"].(map[string]any)["unleased"] = []any{
			map[string]any{"pid": 8811, "comm": "livegpu", "cgroup": "/app.slice/livegpu", "active": true, "first_seen": fixNow(), "engine_ns": 5000, "vram_bytes": 268435456},
		}
		sObj["unleased_slices"] = []any{
			map[string]any{"unit": "res-work-L0193a6e922227aaa8bbbccccdddd0088.slice", "populated": true, "first_seen": fixNow()},
		}

		// Newest first (seq 109 down to 101).
		notable := []any{
			mkEv(109, 1*time.Minute, "gpu_unleased_detected", "alert", false, map[string]any{
				"holders": []any{
					map[string]any{"pid": 5432, "comm": "roguegpu", "cgroup": "/app.slice/rogue", "active": true, "first_seen": fixNow(), "engine_ns": 1000, "vram_bytes": 536870912},
					map[string]any{"pid": 5433, "comm": "secondgpu", "cgroup": "/app.slice/second", "active": false, "first_seen": fixNow(), "engine_ns": nil, "vram_bytes": nil},
				},
			}),
			mkEv(108, 2*time.Minute, "lease_mem_throttled", "warning", true, map[string]any{
				"mem_high_events": 0, "mem_max_events": 17, "mem_oom_kills": 3, "mem_high_mib": 1024, "mem_current_bytes": 734003200,
			}),
			mkEv(107, 3*time.Minute, "lease_zombie", "warning", true, map[string]any{
				"since": t0Wall.Add(-15 * time.Minute).Format("2006-01-02T15:04:05.000Z"), "overdue_s": 720,
			}),
			mkEv(106, 4*time.Minute, "hold_overdue", "warning", true, map[string]any{
				"since": t0Wall.Add(-2 * time.Hour).Format("2006-01-02T15:04:05.000Z"), "overdue_s": 7200,
			}),
			mkEv(105, 5*time.Minute, "lease_wait_long", "warning", true, map[string]any{
				"since": t0Wall.Add(-5 * time.Hour).Format("2006-01-02T15:04:05.000Z"), "overdue_s": 18000,
			}),
			mkEv(104, 6*time.Minute, "enforcement_error", "alert", false, map[string]any{
				"operation": "start_unit", "unit": "res-prod-L0193a6e922227aaa8bbbccccdddd0001.slice", "dbus_error": "org.freedesktop.DBus.Error.Timeout",
			}),
			mkEv(103, 7*time.Minute, "lease_confirm_denied", "warning", true, map[string]any{
				"cause": "not_placed", "lease_state": "granted", "peer_pid": 99123,
			}),
			mkEv(102, 8*time.Minute, "orphan_slice", "warning", false, map[string]any{
				"unit": "res-bg-L0193a6e922227aaa8bbbccccdddd0077.slice", "populated": true, "first_seen": fixNow(),
			}),
			mkEv(101, 9*time.Minute, "writer_stall", "warning", false, map[string]any{
				"stall_ms": 2345, "sessions_extended": 3,
			}),
		}
		sumObj["notable"] = notable
		sumObj["notable_total"] = len(notable)
		sumObj["host"] = map[string]any{"warnings": 2, "alerts": 2}

		api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
		r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("notable render = %d, want 200; body:\n%s", r.status, r.body)
		}
		for _, want := range []string{
			"livegpu", "8811", "now",
			"roguegpu", "5432", "/app.slice/rogue", "active", "512",
			"secondgpu", "5433", "/app.slice/second",
			"17", "3", "OOM", "700",
			"start_unit", "org.freedesktop.DBus.Error.Timeout",
			"not_placed", "99123",
			"res-bg-L0193a6e922227aaa8bbbccccdddd0077.slice",
			"2345",
		} {
			if !strings.Contains(r.body, want) {
				t.Errorf("notable events missing fact %q", want)
			}
		}

		// Notable table must include Severity and lease/host columns with explicit words.
		var notableTbl *htmlTable
		for _, tbl := range extractTables(r.body) {
			if strings.Contains(tbl.rawText, "roguegpu") {
				tCopy := tbl
				notableTbl = &tCopy
				break
			}
		}
		if notableTbl == nil {
			t.Fatalf("could not find notable events table containing roguegpu")
		}
		hasSeverityHdr := false
		for _, h := range notableTbl.headers {
			if strings.Contains(strings.ToLower(h.text), "severity") {
				hasSeverityHdr = true
			}
		}
		if !hasSeverityHdr {
			t.Errorf("notable events table missing 'Severity' column header")
		}
		ntLower := strings.ToLower(notableTbl.rawText)
		for _, want := range []string{"alert", "warning", "host", "throttled-job", "active", "512", "secondgpu", "5433", "/app.slice/second"} {
			if !strings.Contains(ntLower, want) {
				t.Errorf("notable events table missing %q", want)
			}
		}
		foundMemRow := false
		for _, row := range notableTbl.rows {
			var cells []string
			for _, c := range row {
				cells = append(cells, c.text)
			}
			joined := strings.Join(cells, " ")
			if strings.Contains(strings.ToLower(joined), "oom") {
				foundMemRow = true
				for _, want := range []string{"17", "3", "700"} {
					if !strings.Contains(joined, want) {
						t.Errorf("lease_mem_throttled row %q missing %q", joined, want)
					}
				}
			}
		}
		if !foundMemRow {
			t.Errorf("notable events table missing lease_mem_throttled row mentioning OOM")
		}

		idxNewest := strings.Index(r.body, "roguegpu")
		idxOldest := strings.Index(r.body, "2345")
		if idxNewest < 0 || idxOldest < 0 || idxNewest > idxOldest {
			t.Errorf("notable events not newest-first: roguegpu at %d, writer_stall 2345 at %d", idxNewest, idxOldest)
		}
	})

	t.Run("over_50_shows_n_more_in_this_period", func(t *testing.T) {
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		var notable []any
		for i := 50; i >= 1; i-- {
			notable = append(notable, mkEv(i, time.Duration(51-i)*time.Minute, "writer_stall", "warning", false, map[string]any{
				"stall_ms": 1100 + i, "sessions_extended": 1,
			}))
		}
		sumObj["notable"] = notable
		sumObj["notable_total"] = 55
		sumObj["host"] = map[string]any{"warnings": 55, "alerts": 0}
		api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
		r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("55 notable render = %d, want 200", r.status)
		}
		if !strings.Contains(r.body, "5 more in this period") {
			t.Errorf("missing '5 more in this period' overflow notice")
		}
	})

	t.Run("history_table_ended_as_host_other_and_total_rows", func(t *testing.T) {
		findHistoryTable := func(body string) *htmlTable {
			for _, tbl := range extractTables(body) {
				for _, h := range tbl.headers {
					if strings.Contains(strings.ToLower(h.text), "leases") {
						tCopy := tbl
						return &tCopy
					}
				}
			}
			return nil
		}
		rowContains := func(tbl *htmlTable, parts ...string) bool {
			for _, row := range tbl.rows {
				var cells []string
				for _, c := range row {
					cells = append(cells, strings.ToLower(c.text))
				}
				joined := strings.Join(cells, " ")
				all := true
				for _, p := range parts {
					if !strings.Contains(joined, strings.ToLower(p)) {
						all = false
						break
					}
				}
				if all {
					return true
				}
			}
			return false
		}

		// Non-empty groups + other + host.
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		sumObj["leases"] = 50
		sumObj["groups"] = []any{
			map[string]any{
				"tenant": "client-a", "label": "train", "leases": 43,
				"ended_by_reason": map[string]any{"client_release": 40, "wait_timeout": 2, "session_expired": 1},
				"wait_ms":         map[string]any{"median": 1000, "p95": 5000, "max": 8000},
				"hold_ms":         map[string]any{"median": 60000, "max": 120000},
				"warnings": 2, "alerts": 0,
			},
		}
		sumObj["other"] = map[string]any{
			"group_count": 3, "leases": 7,
			"ended_by_reason": map[string]any{"client_release": 7},
			"wait_ms":         map[string]any{"median": 500, "p95": 900, "max": 1000},
			"hold_ms":         map[string]any{"median": 30000, "max": 40000},
			"warnings": 1, "alerts": 0,
		}
		sumObj["host"] = map[string]any{"warnings": 4, "alerts": 1}

		r := renderHandler(t, ui.New(newFakeReadAPI(t, hObj, sObj, mObj, sumObj), clk), "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("history render = %d, want 200", r.status)
		}
		histTbl := findHistoryTable(r.body)
		if histTbl == nil {
			t.Fatalf("missing history summary table")
		}
		hasEndedHdr, hasP95Hdr := false, false
		for _, h := range histTbl.headers {
			ht := strings.ToLower(h.text)
			if strings.Contains(ht, "ended") {
				hasEndedHdr = true
			}
			if strings.Contains(ht, "p95") {
				hasP95Hdr = true
			}
		}
		if !hasEndedHdr {
			t.Errorf("history table missing 'Ended as' column header")
		}
		if !hasP95Hdr {
			t.Errorf("history table missing separate 'p95' column header")
		}
		for _, want := range []string{"40 released", "2 timed out", "1 expired"} {
			if !strings.Contains(strings.ToLower(histTbl.rawText), want) {
				t.Errorf("history table missing ended_by_reason %q", want)
			}
		}
		if !rowContains(histTbl, "3 other", "7") {
			t.Errorf("history table missing '3 other ...' remainder row")
		}
		if !rowContains(histTbl, "host", "4", "1") {
			t.Errorf("history table missing 'host' row with 4 warnings and 1 alert")
		}
		if !rowContains(histTbl, "total", "50") {
			t.Errorf("history table missing 'total' row with 50 leases")
		}

		// Empty groups must still render the history table with host and total rows.
		h2, s2, m2, sum2 := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		sum2["host"] = map[string]any{"warnings": 4, "alerts": 1}
		rEmpty := renderHandler(t, ui.New(newFakeReadAPI(t, h2, s2, m2, sum2), clk), "GET", "/ui/", nil)
		if rEmpty.status != http.StatusOK {
			t.Fatalf("empty-groups history render = %d, want 200", rEmpty.status)
		}
		histEmpty := findHistoryTable(rEmpty.body)
		if histEmpty == nil {
			t.Fatalf("history table hidden when groups is empty; must still render host and total rows")
		}
		if !rowContains(histEmpty, "host", "4", "1") {
			t.Errorf("empty-groups history table missing 'host' row")
		}
		if !rowContains(histEmpty, "total") {
			t.Errorf("empty-groups history table missing 'total' row")
		}
	})
}

// TestUIPartialFailureAndUndecodableReads covers AC-11: a failed or undecodable read renders
// its block error while other blocks still render; never fake zeros; summary failure omits headline suffix.
func TestUIPartialFailureAndUndecodableReads(t *testing.T) {
	clk := newFakeClock()
	const lease1 = "0193a6e9-2222-7aaa-8bbb-ccccdddd0001"

	t.Run("summary_500_renders_error_and_omits_headline_suffix", func(t *testing.T) {
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		sObj["leases"] = []any{
			makeSyntheticGrantedLease(1, lease1, "client-a", "work", "still-visible", 2, 256, "none", true, nil),
		}
		// Add an unleased GPU holder (which takes the headline via rule 3) AND an unleased slice
		// so the slice can only appear via the open-now list rendered from /v1/status.
		sObj["capacity"].(map[string]any)["gpu"].(map[string]any)["scan"].(map[string]any)["unleased"] = []any{
			map[string]any{"pid": 7744, "comm": "opennowgpu", "cgroup": "/app.slice/opennow", "active": true, "first_seen": fixNow(), "engine_ns": 100, "vram_bytes": 1024},
		}
		sObj["unleased_slices"] = []any{
			map[string]any{"unit": "res-work-L0193a6e922227aaa8bbbccccdddd0077.slice", "populated": true, "first_seen": fixNow()},
		}
		api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
		errJSON, _ := json.Marshal(map[string]any{"code": "internal", "message": "summary db busy"})
		api.summary = func(string) (int, []byte) { return 500, errJSON }

		r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("partial failure status = %d, want 200", r.status)
		}
		if !strings.Contains(r.body, "500 internal: summary db busy") {
			t.Errorf("summary error not displayed: want '500 internal: summary db busy'")
		}
		if !strings.Contains(r.body, "still-visible") {
			t.Errorf("running block did not render when summary failed")
		}
		if !strings.Contains(r.body, "res-work-L0193a6e922227aaa8bbbccccdddd0077.slice") {
			t.Errorf("open-now items from /v1/status were hidden when /v1/summary failed")
		}
		for _, bad := range []string{"No warnings or alerts", "0 warnings", "in last 24h"} {
			if strings.Contains(r.body, bad) {
				t.Errorf("summary failure leaked %q instead of error", bad)
			}
		}
	})

	t.Run("status_503_renders_error_while_summary_renders", func(t *testing.T) {
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		sumObj["leases"] = 3
		sumObj["groups"] = []any{
			map[string]any{
				"tenant": "client-a", "label": "hist-job", "leases": 3,
				"ended_by_reason": map[string]any{"client_release": 3},
				"wait_ms": map[string]any{"median": 100, "p95": 200, "max": 200},
				"hold_ms": map[string]any{"median": 500, "max": 900},
				"warnings": 0, "alerts": 0,
			},
		}
		api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
		errJSON, _ := json.Marshal(map[string]any{"code": "daemon_recovering", "message": "phase A", "retry_after_s": 1})
		api.status = func() (int, []byte) { return 503, errJSON }

		r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("status 503 render = %d, want 200", r.status)
		}
		if !strings.Contains(r.body, "503 daemon_recovering: phase A") {
			t.Errorf("status 503 error not rendered")
		}
		if !strings.Contains(r.body, "hist-job") {
			t.Errorf("summary block did not render when status returned 503")
		}
		if strings.Contains(r.body, "Nothing running.") {
			t.Errorf("rendered 'Nothing running.' instead of status error")
		}
	})

	t.Run("undecodable_metrics_shows_unknown_format_message", func(t *testing.T) {
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		sObj["leases"] = []any{
			makeSyntheticGrantedLease(1, lease1, "client-a", "work", "alive-row", 2, 256, "none", true, nil),
		}
		api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
		api.metrics = func() (int, []byte) { return 200, []byte(`{"not_metrics":true}`) }

		r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("undecodable metrics render = %d, want 200", r.status)
		}
		if !strings.Contains(r.body, "hostres answered in a format this page does not know") {
			t.Errorf("missing undecodable message in HTML")
		}
		if !strings.Contains(r.body, "alive-row") {
			t.Errorf("running block missing when metrics was undecodable")
		}
	})

	t.Run("undecodable_health_shows_unknown_format_message", func(t *testing.T) {
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
		api.health = func() (int, []byte) { return 200, []byte("{broken json") }

		r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("undecodable health render = %d, want 200", r.status)
		}
		if !strings.Contains(r.body, "hostres answered in a format this page does not know") {
			t.Errorf("missing undecodable message when health was invalid JSON")
		}
	})

	t.Run("undecodable_status_shows_unknown_format_message", func(t *testing.T) {
		hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
		sumObj["leases"] = 2
		sumObj["groups"] = []any{
			map[string]any{
				"tenant": "client-a", "label": "hist-survives", "leases": 2,
				"ended_by_reason": map[string]any{"client_release": 2},
				"wait_ms":         map[string]any{"median": 100, "p95": 200, "max": 200},
				"hold_ms":         map[string]any{"median": 500, "max": 900},
				"warnings": 0, "alerts": 0,
			},
		}
		api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
		api.status = func() (int, []byte) { return 200, []byte("{broken status json") }

		r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
		if r.status != http.StatusOK {
			t.Fatalf("undecodable status render = %d, want 200", r.status)
		}
		if !strings.Contains(r.body, "hostres answered in a format this page does not know") {
			t.Errorf("missing undecodable message when status was invalid JSON")
		}
		if !strings.Contains(r.body, "hist-survives") {
			t.Errorf("summary block missing when status was undecodable")
		}
	})
}

// TestUIAuthIgnoredAndResponsiveMarkup covers AC-12: Authorization header is ignored (same bytes)
// and never logged; viewport meta exists; numeric cells use td.num; every table sits inside .scroll;
// .opt marks optional table columns (tenant, class, GPU, p95, times out) on <th>/<td> and CSS hides
// .opt with display:none inside @media (max-width: 600px).
func TestUIAuthIgnoredAndResponsiveMarkup(t *testing.T) {
	h := newHarness(t, func(o *harnessOpts) { o.mode = contractv1.ModeCgroup })
	s := h.openSession("client-a", 600)

	// Seed one released lease (history table), one full-capacity granted lease (running table),
	// and one queued lease (waiting table) so all optional columns appear on the rendered page.
	idHist, rHist := h.submitLease(s, leaseReq("m-hist", "work", 1, 64, "none", "hist-resp"))
	if rHist.status != http.StatusCreated {
		t.Fatalf("submit hist-resp: %d %s", rHist.status, rHist.raw)
	}
	h.awaitLeaseState(idHist, "granted")
	h.releaseLease(s, idHist, "success")
	h.awaitLeaseState(idHist, "released")

	idRun, rRun := h.submitLease(s, leaseReq("m-run", "work", 12, 256, "exclusive", "run-resp"))
	if rRun.status != http.StatusCreated {
		t.Fatalf("submit run-resp: %d %s", rRun.status, rRun.raw)
	}
	h.awaitLeaseState(idRun, "granted")

	idWait, rWait := h.submitLease(s, leaseReq("m-wait", "work", 2, 256, "none", "wait-resp"))
	if rWait.status != http.StatusCreated {
		t.Fatalf("submit wait-resp: %d %s", rWait.status, rWait.raw)
	}
	h.awaitLeaseState(idWait, "queued")

	const secretToken = "ui-secret-bearer-token-987654321"
	rPlain := doUI(t, h.uiCli, "GET", "/ui/", nil, nil)
	rAuth := doUI(t, h.uiCli, "GET", "/ui/", nil, map[string]string{"Authorization": "Bearer " + secretToken})
	if rPlain.status != http.StatusOK || rAuth.status != http.StatusOK {
		t.Fatalf("status plain=%d auth=%d, want 200", rPlain.status, rAuth.status)
	}
	if rPlain.body != rAuth.body {
		t.Errorf("Authorization header changed rendered bytes")
	}
	if strings.Contains(h.logSink.String(), secretToken) {
		t.Errorf("Authorization token leaked into daemon logs")
	}

	// Verify viewport meta, td.num, .opt on <th>/<td> (never <p>), and every <table> inside .scroll.
	hasViewport := false
	hasTDNum := false
	hasTDOpt := false
	tables := 0
	var stack []bool // whether each open element has class "scroll"
	scrollDepth := 0
	for _, tag := range scanHTMLTags(rPlain.body) {
		if tag.closing {
			if len(stack) > 0 {
				if stack[len(stack)-1] {
					scrollDepth--
				}
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if tag.name == "meta" {
			name, _ := tag.attr("name")
			cnt, _ := tag.attr("content")
			lc := strings.ReplaceAll(strings.ToLower(cnt), " ", "")
			if strings.EqualFold(name, "viewport") && strings.Contains(lc, "width=device-width") && strings.Contains(lc, "initial-scale=1") {
				hasViewport = true
			}
		}
		if tag.name == "p" && tag.hasClass("opt") {
			t.Errorf("<p> element carries class=\"opt\"; .opt must mark optional table columns (<th>/<td>)")
		}
		if tag.name == "td" {
			if tag.hasClass("num") {
				hasTDNum = true
			}
			if tag.hasClass("opt") {
				hasTDOpt = true
			}
		}
		if tag.name == "table" {
			tables++
			if scrollDepth == 0 {
				t.Errorf("<table> #%d is not wrapped inside a .scroll container", tables)
			}
		}
		if htmlVoidTags[tag.name] {
			continue
		}
		isScroll := tag.hasClass("scroll")
		if isScroll {
			scrollDepth++
		}
		stack = append(stack, isScroll)
	}
	if !hasViewport {
		t.Error("missing <meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">")
	}
	if tables < 3 {
		t.Errorf("expected at least 3 tables (running, waiting, history), got %d", tables)
	}
	if !hasTDNum {
		t.Error("expected numeric cells with <td class=\"num\">")
	}
	if !hasTDOpt {
		t.Error("expected optional table cells with <td class=\"...opt...\">")
	}

	var optHeaders []string
	for _, tbl := range extractTables(rPlain.body) {
		for _, hdr := range tbl.headers {
			if hdr.tag.hasClass("opt") {
				optHeaders = append(optHeaders, strings.ToLower(strings.TrimSpace(hdr.text)))
			}
		}
	}
	for _, wantCol := range []string{"tenant", "class", "gpu", "p95", "times out"} {
		found := false
		for _, hText := range optHeaders {
			if strings.Contains(hText, wantCol) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("optional table column %q missing <th class=\"...opt...\"> (found opt headers: %v)", wantCol, optHeaders)
		}
	}

	css := doUI(t, h.uiCli, "GET", "/ui/static/hostres.css", nil, nil)
	if css.status != http.StatusOK {
		t.Fatalf("GET /ui/static/hostres.css = %d, want 200", css.status)
	}
	compactCSS := strings.ReplaceAll(strings.ToLower(css.body), " ", "")
	for _, want := range []string{".scroll", "tabular-nums"} {
		if !strings.Contains(compactCSS, want) {
			t.Errorf("hostres.css missing %q", want)
		}
	}
	if !hasMediaRule(css.body, "max-width:600px", ".opt", "display:none") {
		t.Errorf("hostres.css must hide .opt with display:none inside @media (max-width: 600px)")
	}
}
