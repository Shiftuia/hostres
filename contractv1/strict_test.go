package contractv1_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/santhosh-tekuri/jsonschema/v6"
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

	t.Run("R2-1 session-open defaults applied", func(t *testing.T) {
		v, err := contractv1.Decode("session-open.schema.json", []byte(`{"tenant":"adhoc","holder":"x"}`))
		if err != nil {
			t.Fatalf("decode session-open without defaults: %v", err)
		}
		so := v.(*contractv1.SessionOpen)
		if so.TTLS != 60 || so.BindPeer {
			t.Fatalf("got TTLS=%d BindPeer=%v, want 60 / false", so.TTLS, so.BindPeer)
		}
		out, err := json.Marshal(so)
		if err != nil || !bytes.Contains(out, []byte(`"ttl_s":60`)) {
			t.Fatalf("re-marshaled session-open lost ttl_s=60: err=%v out=%s", err, out)
		}
	})

	t.Run("R2-3 error messages bounded to <= 64 bytes per echoed value", func(t *testing.T) {
		bigStr := strings.Repeat("a", 900_000)
		bigKey := strings.Repeat("k", 400_000)
		bigNum := strings.Repeat("9", 800_000)
		health := loadFixture(t, "health/ok.json")
		cases := []struct {
			name      string
			schema    string
			body      []byte
			isSchema  bool
			echoProbe string
		}{
			{"900KB host_id", "health.schema.json", bytes.Replace(health, []byte(`"homeserver"`), []byte(`"`+bigStr+`"`), 1), true, strings.Repeat("a", 65)},
			{"900KB instance_id", "health.schema.json", bytes.Replace(health, []byte(`"0193a5c0-0000-7000-8000-000000000003"`), []byte(`"`+bigStr+`"`), 1), true, strings.Repeat("a", 65)},
			{"900KB started_at", "health.schema.json", bytes.Replace(health, []byte(`"2026-11-26T08:00:00.000Z"`), []byte(`"`+bigStr+`"`), 1), true, strings.Repeat("a", 65)},
			{"900KB unknown key", "heartbeat-request.schema.json", []byte(`{"` + bigStr + `":1}`), true, strings.Repeat("a", 65)},
			{"400KB duplicate key", "heartbeat-request.schema.json", []byte(`{"` + bigKey + `":1,"` + bigKey + `":2}`), false, strings.Repeat("k", 65)},
			{"800KB number e9999", "session-open.schema.json", []byte(`{"tenant":"adhoc","holder":"x","ttl_s":` + bigNum + `e9999}`), false, strings.Repeat("9", 65)},
			{"800KB number literal", "session-open.schema.json", []byte(`{"tenant":"adhoc","holder":"x","ttl_s":` + bigNum + `}`), false, strings.Repeat("9", 65)},
		}
		for _, tc := range cases {
			_, err := contractv1.Decode(tc.schema, tc.body)
			if err == nil {
				t.Errorf("%s: expected error, got nil", tc.name)
				continue
			}
			msg := err.Error()
			if len(msg) > 256 {
				t.Errorf("%s: error too long (%d bytes): %s", tc.name, len(msg), msg[:120])
			}
			if strings.Contains(msg, tc.echoProbe) {
				t.Errorf("%s: error echoed >64 bytes of input: %s", tc.name, msg)
			}
			if tc.isSchema {
				var ve *jsonschema.ValidationError
				if !errors.As(err, &ve) {
					t.Errorf("%s: errors.As(*jsonschema.ValidationError) failed for %v", tc.name, err)
				}
			}
		}
		if _, err := contractv1.ParseTimestamp(contractv1.Timestamp(bigStr)); err == nil || len(err.Error()) > 128 {
			t.Errorf("ParseTimestamp error not bounded: %v", err)
		}
	})

	t.Run("R3-11 256-byte error ceiling holds for escaped NULs and ellipsis", func(t *testing.T) {
		nulKey := strings.Repeat(`\u0000`, 64)
		dupNul := []byte(`{"` + nulKey + `":1,"` + nulKey + `":2}`)
		if _, err := contractv1.Decode("heartbeat-request.schema.json", dupNul); err == nil {
			t.Fatal("accepted duplicate 64-NUL key")
		} else if len(err.Error()) > 256 {
			t.Errorf("duplicate 64-NUL key error length = %d > 256: %q", len(err.Error()), err.Error())
		}

		// Long validation pointer (>256 bytes before truncation) must be <= 256 including "...".
		deep := strings.Repeat(`{"a":`, 40) + `1` + strings.Repeat(`}`, 40)
		if _, err := contractv1.Decode("heartbeat-request.schema.json", []byte(deep)); err == nil {
			t.Fatal("accepted deeply nested unknown object")
		} else if len(err.Error()) > 256 {
			t.Errorf("deep validation error length = %d > 256: %q", len(err.Error()), err.Error())
		}

		// Long event payload path (>256 bytes after truncation of individual 64-byte segments)
		// must still bound the total message to <= 256 bytes including "..." and preserve ValidationError.
		ev := loadFixture(t, "event/lease-granted.json")
		longPath := `{"` + strings.Repeat("p", 80) + `":{"` + strings.Repeat("q", 80) + `":{"` + strings.Repeat("r", 80) + `":{"` + strings.Repeat("s", 80) + `":1}}}}`
		badEv := bytes.Replace(ev, []byte(`"payload": {`), []byte(`"payload": {"extra": `+longPath+`,`), 1)
		if _, err := contractv1.Decode("event.schema.json", badEv); err == nil {
			t.Fatal("accepted event with unknown nested payload")
		} else {
			if len(err.Error()) > 256 {
				t.Errorf("long-path validation error length = %d > 256: %q", len(err.Error()), err.Error())
			}
			var ve *jsonschema.ValidationError
			if !errors.As(err, &ve) {
				t.Errorf("errors.As(*jsonschema.ValidationError) failed: %v", err)
			}
		}

		if _, err := contractv1.ParseTimestamp(contractv1.Timestamp(strings.Repeat("\x00", 64))); err == nil || len(err.Error()) > 256 {
			t.Errorf("ParseTimestamp 64-NUL error length > 256 or nil: %v", err)
		}
	})

	t.Run("R2-4 invalid UTF-8 and lone surrogates rejected", func(t *testing.T) {
		for _, bad := range [][]byte{
			[]byte("{\"tenant\":\"adhoc\",\"holder\":\"\xff\xfe\"}"),
			[]byte("{\"tenant\":\"adhoc\",\"holder\":\"\xff\"}"),
			[]byte(`{"tenant":"adhoc","holder":"\ud800"}`),
			[]byte(`{"tenant":"adhoc","holder":"\udc00"}`),
			[]byte(`{"tenant":"adhoc","holder":"\ud800\ud800"}`),
			[]byte(`{"tenant":"adhoc","holder":"\ud800\u0041"}`),
			[]byte(`{"\ud800":1}`),
		} {
			if _, err := contractv1.Decode("session-open.schema.json", bad); err == nil {
				t.Errorf("accepted invalid UTF-8/surrogate input %q", bad)
			}
		}
		for _, good := range []struct {
			body, wantHolder string
		}{
			{`{"tenant":"adhoc","holder":"\ud83d\ude00"}`, "\U0001f600"},
			{`{"tenant":"adhoc","holder":"\\ud800"}`, `\ud800`},
			{`{"tenant":"adhoc","holder":"\ufffd"}`, "\ufffd"},
		} {
			v, err := contractv1.Decode("session-open.schema.json", []byte(good.body))
			if err != nil {
				t.Errorf("rejected valid UTF-8 input %s: %v", good.body, err)
				continue
			}
			if got := string(v.(*contractv1.SessionOpen).Holder); got != good.wantHolder {
				t.Errorf("holder = %q, want %q", got, good.wantHolder)
			}
		}
	})

	t.Run("R2-5 unbounded integer overflow rejected by schema", func(t *testing.T) {
		usage := loadFixture(t, "usage-summary/render.json")
		over := bytes.Replace(usage, []byte(`"cpu_usec": 5821000000`), []byte(`"cpu_usec": 9223372036854775808`), 1)
		if bytes.Equal(usage, over) {
			t.Fatal("cpu_usec replace did not match")
		}
		_, err := contractv1.Decode("usage-summary.schema.json", over)
		if err == nil {
			t.Fatal("accepted usage-summary cpu_usec = 2^63")
		}
		var ve *jsonschema.ValidationError
		if !errors.As(err, &ve) {
			t.Fatalf("expected schema ValidationError for cpu_usec=2^63, got %T: %v", err, err)
		}
		status := loadFixture(t, "status/variants-waits-for-render.json")
		under := bytes.Replace(status, []byte(`"free_tokens": 4`), []byte(`"free_tokens": -9223372036854775809`), 1)
		if bytes.Equal(status, under) {
			t.Fatal("free_tokens replace did not match")
		}
		if _, err := contractv1.Decode("status.schema.json", under); err == nil {
			t.Fatal("accepted status free_tokens = -2^63 - 1")
		} else if !errors.As(err, &ve) {
			t.Fatalf("expected schema ValidationError for free_tokens underflow, got %T: %v", err, err)
		}
	})

	t.Run("R2-6 and R-7 cap cannot be raised and bounded reader stops at cap", func(t *testing.T) {
		big := append(bytes.Repeat([]byte(" "), 5<<20), '{', '}')
		if _, err := contractv1.DecodeWithLimit("heartbeat-request.schema.json", big, 64<<20); err == nil {
			t.Fatal("DecodeWithLimit allowed raising cap above DefaultMaxMessageBytes")
		}
		for _, tc := range []struct {
			name     string
			limitArg int
			maxRead  int
		}{
			{"tighter 1 KiB cap", 1024, 1025},
			{"attempted 64 MiB raise clamped to 1 MiB", 64 << 20, contractv1.DefaultMaxMessageBytes + 1},
		} {
			r := &countingSpaceReader{}
			if _, err := contractv1.DecodeReaderWithLimit("heartbeat-request.schema.json", r, tc.limitArg); err == nil {
				t.Errorf("%s: expected error from infinite reader", tc.name)
			}
			if r.read > tc.maxRead {
				t.Errorf("%s: reader consumed %d bytes, want <= %d", tc.name, r.read, tc.maxRead)
			}
		}
		if _, err := contractv1.DecodeReader("heartbeat-request.schema.json", strings.NewReader(`{}`)); err != nil {
			t.Fatalf("DecodeReader rejected valid empty object: %v", err)
		}
	})

	t.Run("R2-8 shared URI fixtures match Go and Python", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("..", "contracts", "uri-fixtures.json"))
		if err != nil {
			t.Fatalf("read uri-fixtures.json: %v", err)
		}
		var fx struct {
			Valid   []string `json:"valid"`
			Invalid []string `json:"invalid"`
		}
		if err := json.Unmarshal(raw, &fx); err != nil {
			t.Fatalf("parse uri-fixtures.json: %v", err)
		}
		grant := loadFixture(t, "grant/slots.json")
		const origURI = `"unix:///run/user/1000/hostres/hostres.sock"`
		for _, u := range fx.Valid {
			quoted, _ := json.Marshal(u)
			body := bytes.Replace(grant, []byte(origURI), quoted, 1)
			if _, err := contractv1.Decode("grant.schema.json", body); err != nil {
				t.Errorf("rejected valid URI %q: %v", u, err)
			}
		}
		for _, u := range fx.Invalid {
			quoted, _ := json.Marshal(u)
			body := bytes.Replace(grant, []byte(origURI), quoted, 1)
			if _, err := contractv1.Decode("grant.schema.json", body); err == nil {
				t.Errorf("accepted invalid URI %q", u)
			}
		}
	})

	t.Run("R2-9 Decode accessor is unforgeable via Decoders map mutation", func(t *testing.T) {
		orig := contractv1.Decoders["heartbeat-request.schema.json"]
		contractv1.Decoders["heartbeat-request.schema.json"] = nil
		t.Cleanup(func() { contractv1.Decoders["heartbeat-request.schema.json"] = orig })
		if _, err := contractv1.Decode("heartbeat-request.schema.json", []byte(`{}`)); err != nil {
			t.Fatalf("Decode affected by Decoders mutation: %v", err)
		}
	})
}

type countingSpaceReader struct{ read int }

func (r *countingSpaceReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	r.read += len(p)
	return len(p), nil
}

// TestLargeNumberLiteralRejectedFast verifies R2-2 / AC-3: a 1 MB integer or fractional
// number literal is rejected before schema validation in well under 10 ms.
func TestLargeNumberLiteralRejectedFast(t *testing.T) {
	prefix := []byte(`{"tenant":"adhoc","holder":"x","ttl_s":`)
	cases := []struct {
		name string
		body []byte
	}{
		{"1MB integer literal", append(append(append([]byte(nil), prefix...), bytes.Repeat([]byte("9"), 1_000_000)...), '}')},
		{"1MB fractional literal", append(append(append(append([]byte(nil), prefix...), '0', '.'), bytes.Repeat([]byte("1"), 1_000_000)...), '}')},
		{"33-byte number literal", append(append(append([]byte(nil), prefix...), bytes.Repeat([]byte("9"), 33)...), '}')},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			_, err := contractv1.Decode("session-open.schema.json", tc.body)
			elapsed := time.Since(start)
			if err == nil {
				t.Fatalf("accepted %s", tc.name)
			}
			if elapsed >= 10*time.Millisecond {
				t.Fatalf("%s took %v, want < 10ms", tc.name, elapsed)
			}
			t.Logf("%s rejected in %v: %v", tc.name, elapsed, err)
		})
	}
}

func BenchmarkReject1MBIntegerLiteral(b *testing.B) {
	body := append([]byte(`{"tenant":"adhoc","holder":"x","ttl_s":`), bytes.Repeat([]byte("9"), 1_000_000)...)
	body = append(body, '}')
	b.ResetTimer()
	for b.Loop() {
		if _, err := contractv1.Decode("session-open.schema.json", body); err == nil {
			b.Fatal("expected error")
		}
	}
}
