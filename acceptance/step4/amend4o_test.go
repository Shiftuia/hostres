package acceptance_test

// Amendment 4o: a removal notification can be late. It then names an earlier slice and reaches the daemon after
// the next preparation of the same slice name has begun. When that notification is the only thing against the
// running preparation (the slice is there, empty, with the right limits), the daemon looks at the slice again at
// once and grants: no enforcement_error, no 5 s retry mark, no timed-out try-once. A slice that really is gone
// still fails its preparation.

import (
	"net/http"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/daemon"
)

// delayRemoval takes the watches under slice out of the fake notifier, so removing the slice sends nothing yet.
// deliver sends the removal events the notifier would have sent.
func (f *fakeHost) delayRemoval(t testing.TB, slice string) (deliver func()) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	w := f.watcher
	var held []string
	for _, file := range []string{"cgroup.events", "memory.events"} {
		p := slicePath(slice) + "/" + file
		if !w.paths[p] {
			t.Fatalf("the daemon does not watch %s, so its removal cannot be delayed", p)
		}
		delete(w.paths, p)
		held = append(held, p)
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range held {
			w.sendLocked(daemon.CgroupEvent{Path: p, Removed: true})
		}
	}
}

// lateRemoval is the notifier reporting the removal of an earlier slice of this name; the slice that has the name
// now is not touched.
func (f *fakeHost) lateRemoval(slice string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, file := range []string{"cgroup.events", "memory.events"} {
		f.watcher.sendLocked(daemon.CgroupEvent{Path: slicePath(slice) + "/" + file, Removed: true})
	}
}

// awaitCaptured waits until the fake has sampled the properties it now holds back.
func awaitCaptured(t testing.TB, g *inspectionReplyGate) {
	t.Helper()
	limit := time.NewTimer(livenessLimit)
	defer limit.Stop()
	select {
	case <-g.captured:
	case <-limit.C:
		t.Fatalf("no inspection of the prepared slice within %v", livenessLimit)
	}
}

func newInspectionGate() *inspectionReplyGate {
	return &inspectionReplyGate{captured: make(chan string, 1), resume: make(chan struct{})}
}

// wantGrantNotFailure waits for the commit that decides the preparation of id and requires it to be the grant.
// Waiting for either event makes a failed preparation fail the test at once, with the clock standing still.
func (h *harness) wantGrantNotFailure(since int64, id string) {
	h.t.Helper()
	e := h.waitEvent(since, "the grant or the failure of the running preparation", func(e map[string]any) bool {
		return e["kind"] == "enforcement_error" || (e["kind"] == "lease_granted" && e["lease_id"] == id)
	})
	if e["kind"] != "lease_granted" {
		h.t.Fatalf("a late removal notification failed the running preparation: %s", dump(e))
	}
}

// wantUsableGrant: the grant stands like any other. It is recorded verified, its slice was not stopped after
// mark, and a placed payload can confirm it.
func (h *harness) wantUsableGrant(s sess, id, slice string, mark uint64) {
	h.t.Helper()
	lv := h.awaitState(s, id, "granted")
	h.awaitVerified(id)
	if n := len(h.host.callsSince(mark, "StopUnit", slice)); n != 0 {
		h.t.Fatalf("%d StopUnit of the granted slice after the late notification, want none", n)
	}
	h.placeIn(lv, "client-a-run.service")
	ok2xx(h.t, h.confirm(id), "confirm after a late removal notification")
}

func TestLateRemovalNotificationDoesNotFailAPreparation(t *testing.T) {
	// The whole sequence: a preparation fails, its cleanup removes the slice, the notifier holds the removal back,
	// and it arrives while the retry is inspecting the new slice of the same name.
	t.Run("the removal of the previous attempt's slice arrives during the retry", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		stopGate := make(chan struct{})
		h.host.setFailSet(true) // wrong properties cannot be corrected: preparation fails closed and stops its slice
		h.host.queuePlan(jobPlan{wrongProps: true, stopGate: stopGate})
		mark, start0 := h.host.mark(), h.maxEventSeq()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
		L, first := h.startedPrep(mark, v, "L", "work")
		recv(t, sub, "submit L")
		h.awaitReason(v, L, "enforcement_unavailable")
		h.host.awaitCall(t, first.seq, "StopUnit", first.unit, false)
		deliver := h.host.delayRemoval(t, first.unit)
		h.host.setFailSet(false)
		close(stopGate)
		stopped := h.host.awaitStopped(t, first.seq, first.unit)

		gate := newInspectionGate()
		h.host.setPlan(first.unit, jobPlan{inspectReply: gate})
		h.clk.Advance(5 * time.Second) // the failed first attempt's retry
		awaitCaptured(t, gate)
		if n := len(h.host.callsSince(stopped.seq, "StartTransientUnit", first.unit)); n != 1 {
			t.Fatalf("%d starts of L's slice after its stop, want the one retry", n)
		}
		before := h.maxEventSeq()
		deliver()
		h.status() // an event delivered before a call is handled before that call is answered
		after := h.host.mark()
		close(gate.resume)

		h.wantGrantNotFailure(before, L)
		if len(h.host.callsSince(after, "GetUnitProperties", first.unit)) == 0 {
			t.Fatal("granted on properties read before the removal notification: want the slice inspected again")
		}
		h.wantUsableGrant(v, L, first.unit, after)
		evs := h.eventsSince(start0)
		one(t, eventsOf(evs, "lease_granted", L), "lease_granted")
		one(t, eventsOf(evs, "enforcement_error", ""), "enforcement_error (the first attempt's only)")
	})

	t.Run("it arrives while the start job is pending", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		h.host.queuePlan(jobPlan{holdJob: time.Second})
		mark, before := h.host.mark(), h.maxEventSeq()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
		L, start := h.startedPrep(mark, v, "L", "work")
		h.host.awaitCall(t, mark, "StartTransientUnit", start.unit, true)
		h.host.lateRemoval(start.unit)
		h.status()
		after := h.host.mark()
		h.clk.Advance(time.Second) // the job ends

		h.wantGrantNotFailure(before, L)
		r := recv(t, sub, "submit L")
		if r.status != http.StatusCreated || r.obj["state"] != "granted" {
			t.Fatalf("submit reply: %v, want 201 granted", r)
		}
		h.wantUsableGrant(v, L, start.unit, after)
		if n := len(eventsOf(h.eventsSince(before), "enforcement_error", "")); n != 0 {
			t.Fatalf("%d enforcement_error, want none", n)
		}
	})

	t.Run("a try-once request is granted", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		gate := newInspectionGate()
		h.host.queuePlan(jobPlan{inspectReply: gate})
		mark, before := h.host.mark(), h.maxEventSeq()
		sub := h.submitAsync(v, leaseReq("T", "work", 1, 0, "none", "wait_timeout_s", 0))
		T, start := h.startedPrep(mark, v, "T", "work")
		awaitCaptured(t, gate)
		h.host.lateRemoval(start.unit)
		h.status()
		after := h.host.mark()
		close(gate.resume)

		r := recv(t, sub, "submit T")
		if r.status != http.StatusCreated || r.obj["state"] != "granted" {
			t.Fatalf("try-once reply after a late removal notification: %v, want 201 granted", r)
		}
		if len(h.host.callsSince(after, "GetUnitProperties", start.unit)) == 0 {
			t.Fatal("granted on properties read before the removal notification: want the slice inspected again")
		}
		h.wantUsableGrant(v, T, start.unit, after)
		evs := h.eventsSince(before)
		one(t, eventsOf(evs, "lease_granted", T), "lease_granted")
		if n := len(eventsOf(evs, "enforcement_error", "")); n != 0 {
			t.Fatalf("%d enforcement_error, want none", n)
		}
	})

	// The other side of the rule: here the notification is true, the slice fails its other checks too, and the
	// properties read before the removal must not grant it.
	t.Run("a slice really removed during its inspection still fails the preparation", func(t *testing.T) {
		h := newHarness(t)
		v := h.open("client-c", 600)
		gate := newInspectionGate()
		h.host.queuePlan(jobPlan{inspectReply: gate})
		mark, before := h.host.mark(), h.maxEventSeq()
		sub := h.submitAsync(v, leaseReq("L", "work", 4, 0, "none"))
		L, start := h.startedPrep(mark, v, "L", "work")
		awaitCaptured(t, gate)
		h.host.removeSlice(start.unit)
		h.status()
		close(gate.resume)

		r := recv(t, sub, "submit L")
		if r.status != http.StatusCreated || r.obj["state"] != "queued" {
			t.Fatalf("submit reply after the slice vanished: %v, want 201 queued", r)
		}
		h.awaitReason(v, L, "enforcement_unavailable")
		evs := h.eventsSince(before)
		one(t, eventsOf(evs, "enforcement_error", ""), "enforcement_error")
		if n := len(eventsOf(evs, "lease_granted", L)); n != 0 {
			t.Fatal("lease_granted for a slice that was removed during its inspection")
		}
		h.clk.Advance(5 * time.Second)
		h.awaitState(v, L, "granted")
	})
}
