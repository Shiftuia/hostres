package contractv1_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
)

func loadFixture(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "contracts", "examples", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read fixture %s: %v", rel, err)
	}
	return b
}

func TestRegressions(t *testing.T) {
	t.Run("R-1 exact int above 2^53", func(t *testing.T) {
		const bigSeq = "9007199254740993"
		raw := bytes.Replace(loadFixture(t, "switch-record/capacity.json"), []byte(`"switch_seq": 3`), []byte(`"switch_seq": `+bigSeq), 1)
		v, err := contractv1.Decoders["switch-record.schema.json"](raw)
		if err != nil {
			t.Fatalf("decode switch-record: %v", err)
		}
		sr := v.(*contractv1.SwitchRecord)
		if sr.SwitchSeq == nil || int64(*sr.SwitchSeq) != 9007199254740993 {
			t.Fatalf("SwitchSeq = %#v", sr.SwitchSeq)
		}
		out, err := json.Marshal(sr)
		if err != nil || !bytes.Contains(out, []byte(`"switch_seq":`+bigSeq)) {
			t.Fatalf("lost precision on switch_seq: err=%v out=%s", err, out)
		}
		if _, err := contractv1.Decoders["switch-record.schema.json"](out); err != nil {
			t.Fatalf("re-decode switch-record: %v", err)
		}
		evRaw := bytes.Replace(loadFixture(t, "event/switch-changed-pause.json"), []byte(`"switch_seq": 8`), []byte(`"switch_seq": `+bigSeq), 1)
		evVal, err := contractv1.Decoders["event.schema.json"](evRaw)
		if err != nil {
			t.Fatalf("decode event: %v", err)
		}
		if evOut, err := json.Marshal(evVal.(*contractv1.EventRecord)); err != nil || !bytes.Contains(evOut, []byte(`"switch_seq":`+bigSeq)) {
			t.Fatalf("lost precision in event payload: err=%v out=%s", err, evOut)
		}
	})

	t.Run("R-2 decimal integer 60.0 and int64 seq max", func(t *testing.T) {
		v, err := contractv1.Decoders["session-open.schema.json"]([]byte(`{"tenant":"adhoc","holder":"x","ttl_s":60.0}`))
		if err != nil || v.(*contractv1.SessionOpen).TTLS != 60 {
			t.Fatalf("ttl_s 60.0: got (%#v, %v)", v, err)
		}
		capRaw := loadFixture(t, "switch-record/capacity.json")
		if _, err := contractv1.Decoders["switch-record.schema.json"](bytes.Replace(capRaw, []byte(`"switch_seq": 3`), []byte(`"switch_seq": 9223372036854775807`), 1)); err != nil {
			t.Fatalf("rejected int64 max switch_seq: %v", err)
		}
		if _, err := contractv1.Decoders["switch-record.schema.json"](bytes.Replace(capRaw, []byte(`"switch_seq": 3`), []byte(`"switch_seq": 9223372036854775808`), 1)); err == nil {
			t.Fatal("accepted switch_seq above int64 maximum")
		}
	})

	t.Run("R-3 UUIDv4 rejected for broker IDs and allowed for boot_id", func(t *testing.T) {
		for _, id := range []string{"550e8400-e29b-41d4-a716-446655440000", "0193a6f0-2a00-7b11-0c22-0d33e44f0001"} {
			if _, err := contractv1.Decoders["error.schema.json"]([]byte(`{"code":"internal","message":"","lease_id":"` + id + `"}`)); err == nil {
				t.Errorf("accepted non-UUIDv7 lease_id %s", id)
			}
		}
		if _, err := contractv1.Decoders["status.schema.json"](loadFixture(t, "status/variants-waits-for-render.json")); err != nil {
			t.Fatalf("rejected valid UUIDv4 boot_id: %v", err)
		}
	})

	t.Run("R-5 duplicate keys rejected", func(t *testing.T) {
		for _, tc := range []struct{ schema, body string }{
			{"session-open.schema.json", `{"tenant":"adhoc","tenant":"adhoc","holder":"x"}`},
			{"heartbeat-request.schema.json", `{"a":1,"a":2}`},
			{"lease-request.schema.json", `{"request_id":"r","class":"work","cpu_tokens":1,"mem_mib":0,"gpu":"none","cpu_tokens":1}`},
		} {
			if _, err := contractv1.Decoders[tc.schema]([]byte(tc.body)); err == nil {
				t.Errorf("%s accepted duplicate keys", tc.schema)
			}
		}
		dupEv := strings.Replace(string(loadFixture(t, "event/lease-granted.json")), `"payload": {`, `"payload": {"x":1}, "payload": {`, 1)
		if _, err := contractv1.Decoders["event.schema.json"]([]byte(dupEv)); err == nil {
			t.Error("event accepted duplicate payload key")
		}
	})

	t.Run("R-6 timestamp offsets and verbatim round-trip", func(t *testing.T) {
		hb := loadFixture(t, "heartbeat-response/faro-resumed-after-restart.json")
		for _, bad := range []string{"2026-11-26T09:12:00+24:00", "2026-11-26T09:12:00-24:00", "2026-11-26T09:12:00+00:60"} {
			if _, err := contractv1.Decoders["heartbeat-response.schema.json"](bytes.Replace(hb, []byte("2026-11-26T09:12:00.000Z"), []byte(bad), 1)); err == nil {
				t.Errorf("accepted invalid offset %s", bad)
			}
		}
		for _, keep := range []string{"2026-11-26T09:12:00Z", "2026-11-26T09:12:00.123456789012Z"} {
			v, err := contractv1.Decoders["heartbeat-response.schema.json"](bytes.Replace(hb, []byte("2026-11-26T09:12:00.000Z"), []byte(keep), 1))
			if err != nil {
				t.Fatalf("rejected valid timestamp %s: %v", keep, err)
			}
			if out, err := json.Marshal(v); err != nil || !bytes.Contains(out, []byte(`"expires_at":"`+keep+`"`)) {
				t.Errorf("timestamp %s mutated: err=%v out=%s", keep, err, out)
			}
		}
		if got := contractv1.FormatTimestamp(time.Date(2026, 11, 26, 9, 12, 0, 5_000_000, time.FixedZone("EET", 7200))); got != "2026-11-26T07:12:00.005Z" {
			t.Errorf("FormatTimestamp = %q", got)
		}
	})

	t.Run("R-7 byte budget and extreme exponent guard", func(t *testing.T) {
		if _, err := contractv1.DecodeWithLimit("heartbeat-request.schema.json", []byte(`{}`), 1); err == nil {
			t.Error("DecodeWithLimit accepted oversized input")
		}
		if _, err := contractv1.Decoders["heartbeat-request.schema.json"](append(bytes.Repeat([]byte(" "), contractv1.DefaultMaxMessageBytes), '{', '}')); err == nil {
			t.Error("Decoders accepted oversized input")
		}
		if _, err := contractv1.Decoders["session-open.schema.json"]([]byte(`{"tenant":"adhoc","holder":"x","ttl_s":1e10000000}`)); err == nil {
			t.Error("accepted extreme exponent")
		}
	})

	t.Run("R-8 trailing vertical tab and URI raw space rejected", func(t *testing.T) {
		if _, err := contractv1.Decoders["heartbeat-request.schema.json"]([]byte("{}\x0b")); err == nil {
			t.Error("accepted trailing vertical tab 0x0b")
		}
		grant := loadFixture(t, "grant/slots.json")
		for _, badURI := range []string{"unix:///tmp/a b", "unix:///tmp/%2", "unix:///tmp/%ZZ"} {
			if _, err := contractv1.Decoders["grant.schema.json"](bytes.Replace(grant, []byte("unix:///run/user/1000/hostres/hostres.sock"), []byte(badURI), 1)); err == nil {
				t.Errorf("accepted invalid URI %q", badURI)
			}
		}
	})

	t.Run("R-9 and R-10 root types and explicit nil interface on error", func(t *testing.T) {
		if v, err := contractv1.Decoders["error.schema.json"]([]byte(`{}`)); err == nil || v != nil {
			t.Fatalf("on error got (%#v, %v), want (nil, error)", v, err)
		}
		for _, tc := range []struct {
			schema, fixture string
			ok              func(any) bool
		}{
			{"error.schema.json", "error/tombstone.json", func(v any) bool { _, ok := v.(*contractv1.ErrorReply); return ok }},
			{"event.schema.json", "event/lease-granted.json", func(v any) bool { _, ok := v.(*contractv1.EventRecord); return ok }},
			{"lease.schema.json", "lease/variants-queued.json", func(v any) bool { _, ok := v.(*contractv1.LeaseView); return ok }},
			{"session.schema.json", "session/opened.json", func(v any) bool { _, ok := v.(*contractv1.SessionView); return ok }},
		} {
			if got, err := contractv1.Decoders[tc.schema](loadFixture(t, tc.fixture)); err != nil || !tc.ok(got) {
				t.Errorf("%s decoded to (%T, %v)", tc.schema, got, err)
			}
		}
	})
}
