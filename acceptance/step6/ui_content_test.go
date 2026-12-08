package acceptance_test

// The page content: headline rules and precedence, partial failure and undecodable reads, and the
// source of a notable event whose lease has ended.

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

// TestUIHeadlineRulesAndPrecedence checks all 7 headline rules, tone classes,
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
			name:  "rule2_starting_503",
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

// TestUIPartialFailureAndUndecodableReads checks that a failed or undecodable read renders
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
		for _, bad := range []string{"No warnings or alerts", "0 warnings", "in last 24h", `id="history"`} {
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
				"wait_ms":         map[string]any{"median": 100, "p95": 200, "max": 200},
				"hold_ms":         map[string]any{"median": 500, "max": 900},
				"warnings":        0, "alerts": 0,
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
		for _, bad := range []string{"Nothing running", `id="switches"`} {
			if strings.Contains(r.body, bad) {
				t.Errorf("status failure rendered %q instead of only its error", bad)
			}
		}
	})

	// An undecodable reply shows the unknown-format message in place of its block; the other blocks render.
	for _, tc := range []struct {
		name, survivor string
		breakRead      func(api *fakeReadAPI)
	}{
		{"undecodable_metrics", "alive-row", func(api *fakeReadAPI) {
			api.metrics = func() (int, []byte) { return 200, []byte(`{"not_metrics":true}`) }
		}},
		{"undecodable_health", "alive-row", func(api *fakeReadAPI) {
			api.health = func() (int, []byte) { return 200, []byte("{broken json") }
		}},
		{"undecodable_status", "hist-survives", func(api *fakeReadAPI) {
			api.status = func() (int, []byte) { return 200, []byte("{broken status json") }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hObj, sObj, mObj, sumObj := baseHealthObj(), baseStatusObj(), baseMetricsObj(), baseSummaryObj("24h")
			sObj["leases"] = []any{
				makeSyntheticGrantedLease(1, lease1, "client-a", "work", "alive-row", 2, 256, "none", true, nil),
			}
			sumObj["leases"] = 2
			sumObj["groups"] = []any{map[string]any{
				"tenant": "client-a", "label": "hist-survives", "leases": 2,
				"ended_by_reason": map[string]any{"client_release": 2},
				"wait_ms":         map[string]any{"median": 100, "p95": 200, "max": 200},
				"hold_ms":         map[string]any{"median": 500, "max": 900},
				"warnings":        0, "alerts": 0,
			}}
			api := newFakeReadAPI(t, hObj, sObj, mObj, sumObj)
			tc.breakRead(api)
			r := renderHandler(t, ui.New(api, clk), "GET", "/ui/", nil)
			if r.status != http.StatusOK {
				t.Fatalf("render = %d, want 200", r.status)
			}
			if !strings.Contains(r.body, "hostres answered in a format this page does not know") {
				t.Errorf("missing the unknown-format message")
			}
			if !strings.Contains(r.body, tc.survivor) {
				t.Errorf("block holding %q missing beside the undecodable read", tc.survivor)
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
