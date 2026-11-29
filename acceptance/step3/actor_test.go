package acceptance_test

import (
	"net/http"
	"testing"
)

func TestFreeActorOnAdminAPI(t *testing.T) {
	h := newHarness(t)
	const actor = "client-a"
	set := func(who string) reply {
		return h.do(adminSocket, http.MethodPost, "/v1/admin/switches", "", "switch-set.schema.json",
			map[string]any{"key": "pause_work", "value": 1, "actor": who, "reason_code": "test"}, "switch-record.schema.json")
	}
	record := set(actor)
	ok2xx(t, record, "switch with a client-chosen actor")
	var current map[string]any
	for _, sw := range list(t, h.status(), "switches") {
		if sw["key"] == "pause_work" {
			current = sw
			break
		}
	}
	changed := one(t, eventsOf(h.allEvents(), "switch_changed", ""), "switch_changed")
	if record.obj["actor"] != actor || !jsonEqual(current, record.obj) || !jsonEqual(changed["payload"], record.obj) {
		t.Fatalf("actor must round-trip in the switch record, status and event: record %s, status %s, event %s",
			record.raw, dump(current), dump(changed["payload"]))
	}
	last := h.maxEventSeq()
	r := h.do(adminSocket, http.MethodPost, "/v1/admin/switches", "", "",
		[]byte(`{"key":"pause_work","value":0,"actor":"client.a","reason_code":"test"}`), "switch-record.schema.json")
	wantErr(t, r, "invalid_request")
	if got := h.maxEventSeq(); got != last {
		t.Errorf("invalid actor appended an event: seq %d, want %d", got, last)
	}

	s := h.open("adhoc", 60)
	queued := h.submitOK(s, leaseReq("revocable", "work", 1, 0, "none"))
	wantState(t, queued, "queued", "")
	id := str(t, queued, "lease_id")
	revoked := h.do(adminSocket, http.MethodPost, "/v1/admin/leases/"+id+"/revoke", "", "revoke-request.schema.json",
		map[string]any{"actor": actor, "reason_code": "test"}, "lease.schema.json")
	ok2xx(t, revoked, "revoke with a client-chosen actor")
	wantState(t, revoked.obj, "revoked", "operator_revoke")
}
