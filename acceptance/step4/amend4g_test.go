package acceptance_test

// Regression scenarios for review 0013 and plan/f2-04g-fix.md, Part 1.

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
)

func TestPhaseBFindsSlicesOmittedFromListUnits(t *testing.T) {
	t.Run("charged GPU orphan", func(t *testing.T) {
		h := newHarness(t)
		v, g := h.open("variants", 600), h.open("video-studio", 600)
		slice := h.makeGPUOrphan(v)
		h.host.omitUnitFromList(slice)
		h.restart(time.Second)

		// The try-once lease has ended. Only the recovered orphan can block this grant.
		n := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
		wantState(t, n, "queued", "")
		wantReason(t, primary(t, n), "gpu_held", "gpu", 1)
		if c := h.chargedTokens(); c != 4 {
			t.Fatalf("charged CPU tokens after restart = %d, want 4 for %s", c, slice)
		}
		for _, row := range list(t, h.status(), "unleased_slices") {
			if row["unit"] == slice {
				return
			}
		}
		t.Fatalf("status.unleased_slices is missing %s after restart", slice)
	})

	t.Run("cgroup directory without a database row", func(t *testing.T) {
		h := newHarness(t)
		h.stop()
		slice := leaseSlice("work", "0193a5c0-0000-7000-8000-00000000e013")
		h.host.createSlice(slice, 100, unset, unset)
		h.host.omitUnitFromList(slice)
		mark := h.host.mark()
		h.start()
		if _, present := h.host.unitProps(slice); present {
			t.Fatalf("phase B left the empty slice %s whose directory was present on startup", slice)
		}
		h.host.awaitStopped(t, mark, slice)
	})
}

func TestSlotsRestartRefusesSurvivingCgroupOrphan(t *testing.T) {
	h := newHarness(t)
	v, g := h.open("variants", 600), h.open("video-studio", 600)
	slice := h.makeGPUOrphan(v)
	h.stop()
	h.openStore()
	starts := h.dbInt("SELECT count(*) FROM daemon_starts")
	h.cfg.Mode = contractv1.ModeSlots
	if err := h.tryStart(); err == nil {
		n := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
		t.Fatalf("same-boot switch to slots accepted with charged orphan %s, next GPU request is %s", slice, n["state"])
	}
	if n := h.dbInt("SELECT count(*) FROM daemon_starts"); n != starts {
		t.Fatalf("refused switch recorded a daemon start: count %d, want %d", n, starts)
	}
	h.stop()

	// The same config becomes usable once cgroup recovery has cleaned up the orphan.
	h.cfg.Mode = contractv1.ModeCgroup
	h.host.unitExits(slice, "stray.scope")
	h.start()
	if c := h.chargedTokens(); c != 0 {
		t.Fatalf("charged CPU tokens after orphan cleanup = %d, want 0", c)
	}
	h.stop()
	h.cfg.Mode = contractv1.ModeSlots
	if err := h.tryStart(); err != nil {
		t.Fatalf("start slots after orphan cleanup: %v", err)
	}
	h.acquire(g, leaseReq("next", "prod", 1, 0, "exclusive"))
}

func TestRecreatedSliceCountersStayLostAfterRestart(t *testing.T) {
	h := newHarness(t)
	f := h.open("faro", 600)
	l := h.acquire(f, leaseReq("L", "work", 2, 0, "none"))
	id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
	h.host.setUsage(slice, usage{cpuUsec: 900, peak: 8192})

	mark := h.host.mark()
	h.host.removeSlice(slice)
	h.host.awaitCall(t, mark, "StartTransientUnit", slice, true)
	h.awaitVerified(id)
	h.host.setUsage(slice, usage{cpuUsec: 51, peak: 1024})
	h.restart(time.Second)
	wantState(t, h.getLease(f, id), "granted", "")

	r := h.release(f, id, "success")
	ok2xx(t, r, "release after restart")
	wantState(t, r.obj, "released", "client_release")
	resetUsage(t, r.obj["usage"])
	checkTerminalEvent(t, h, f, id, "lease_released", "granted")
}

func TestThrottleGrowthSurvivesRestart(t *testing.T) {
	for _, failCommit := range []bool{false, true} {
		name := "growth during downtime"
		if failCommit {
			name = "failed alert commit"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			f := h.open("faro", 600)
			l := h.acquire(f, leaseReq("L", "work", 2, 1024, "none"))
			id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
			before := h.maxEventSeq()
			if failCommit {
				h.st.FailNextCommit(errInjected)
				h.host.bumpMemEvents(slice, 1, 0, 0, int64(1024*mib))
				h.awaitFatal()
				h.stop()
			} else {
				h.stop()
				h.host.growMemEventsUnseen(slice, 1, 0, 0, int64(1024*mib))
			}
			h.clk.Advance(time.Second)
			h.start()
			if n := num(t, h.metrics(), "alerts", "lease_mem_throttled"); n != 1 {
				t.Fatalf("alerts.lease_mem_throttled after the recovering start = %d, want 1", n)
			}
			h.restart(time.Second) // the same high value is sampled again
			r := h.release(f, id, "success")
			ok2xx(t, r, "release after recovery")
			wantState(t, r.obj, "released", "client_release")
			if n := num(t, r.obj, "usage", "mem_high_events"); n != 1 {
				t.Fatalf("receipt high counter = %d, want 1", n)
			}
			ev := one(t, eventsOf(h.eventsSince(before), "lease_mem_throttled", id), "throttle warning across both restarts")
			if ev["severity"] != "warning" || num(t, ev, "payload", "mem_high_events") != 1 {
				t.Fatalf("recovered throttle warning = %s, want warning with high=1", dump(ev))
			}
			metrics := h.metrics()
			if has(metrics, "alerts", "lease_mem_throttled") && num(t, metrics, "alerts", "lease_mem_throttled") != 0 {
				t.Fatalf("alerts.lease_mem_throttled after the second restart = %v, want absent or 0", get(metrics, "alerts", "lease_mem_throttled"))
			}
		})
	}
}

func TestConfirmInvalidatesStaleTerminalObservation(t *testing.T) {
	for _, op := range []struct {
		name, reason string
		finish       func(*harness, sess, string) reply
	}{
		{"release", "client_release", func(h *harness, s sess, id string) reply { return h.release(s, id, "success") }},
		{"session close", "session_closed", func(h *harness, s sess, _ string) reply { return h.closeSession(s, "success") }},
	} {
		for _, phase := range []string{"first confirm", "replayed confirm"} {
			t.Run(op.name+"/"+phase, func(t *testing.T) {
				h := newHarness(t)
				f, g := h.open("faro", 600), h.open("video-studio", 600)
				l := h.acquire(f, leaseReq("L", "work", 1, 0, "exclusive"))
				id, slice := str(t, l, "lease_id"), str(t, l, "grant", "slice")
				const unit = "payload.scope"
				var confirmedAt string
				if phase == "replayed confirm" {
					h.placeIn(l, unit)
					r := h.confirm(id)
					ok2xx(t, r, "initial confirm")
					confirmedAt = str(t, r.obj, "confirmed_at")
					h.host.unitExits(slice, unit)
					h.clk.Advance(time.Second)
				}
				n := h.submitOK(g, leaseReq("next", "prod", 1, 0, "exclusive"))
				nextID := str(t, n, "lease_id")
				wantState(t, n, "queued", "")

				// Freeze the empty population sample after the fake takes it. The slice
				// stays the same while a payload enters it and successfully confirms.
				gate := h.host.gateCgroupRead(slicePath(slice) + "/cgroup.events")
				resume := sync.OnceFunc(func() { close(gate.resume) })
				defer resume()
				done := make(chan reply, 1)
				go func() { done <- op.finish(h, f, id) }()
				select {
				case <-gate.entered:
				case <-time.After(livenessLimit):
					t.Fatalf("%s did not sample the lease slice", op.name)
				}
				h.placeIn(l, unit)
				r := h.confirm(id)
				ok2xx(t, r, phase+" while terminal operation is sampling")
				if got := str(t, r.obj, "confirmed_at"); confirmedAt != "" && got != confirmedAt {
					t.Fatalf("replayed confirmed_at = %v, want %v", got, confirmedAt)
				}
				resume()
				ok2xx(t, recv(t, done, op.name), op.name)
				wantState(t, h.getLease(f, id), "draining", op.reason)
				n = h.getLease(g, nextID)
				wantState(t, n, "queued", "")
				wantReason(t, primary(t, n), "gpu_held", "gpu", 1, id)

				h.host.unitExits(slice, unit)
				wantState(t, h.awaitState(f, id, "released"), "released", op.reason)
				h.awaitState(g, nextID, "granted")
			})
		}
	}
}

func TestCrashResponseRejectsTruncatedSuccess(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))}
	if err := validateCrashResponse(resp); err == nil || !strings.Contains(err.Error(), "HTTP 200") {
		t.Fatalf("validation of HTTP 200 with a truncated body = %v, want HTTP status rejection", err)
	}
}
