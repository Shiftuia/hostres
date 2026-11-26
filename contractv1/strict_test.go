package contractv1_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
)

func TestTimestampRoundTripFormats(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{`"2026-11-26T08:00:00.000Z"`, `"2026-11-26T08:00:00.000Z"`},
		{`"2026-11-26T09:50:00.300Z"`, `"2026-11-26T09:50:00.300Z"`},
		{`"2026-11-26T10:00:00+02:00"`, `"2026-11-26T10:00:00.000+02:00"`},
		{`"2026-11-26T10:00:00.123456Z"`, `"2026-11-26T10:00:00.123456Z"`},
	}
	for _, tc := range cases {
		var ts contractv1.Timestamp
		if err := json.Unmarshal([]byte(tc.in), &ts); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.in, err)
		}
		got, err := json.Marshal(ts)
		if err != nil {
			t.Fatalf("marshal %s: %v", tc.in, err)
		}
		if string(got) != tc.want {
			t.Errorf("round-trip %s = %s, want %s", tc.in, got, tc.want)
		}
	}

	for _, bad := range []string{
		`null`,
		`123`,
		`"2026-11-26T10:00:00"`,
		`"2026-11-26 10:00:00Z"`,
		`"2026-11-26T10:00:00.Z"`,
		`"2026-13-01T00:00:00Z"`,
	} {
		var ts contractv1.Timestamp
		if err := json.Unmarshal([]byte(bad), &ts); err == nil {
			t.Errorf("Timestamp.UnmarshalJSON accepted invalid input %s", bad)
		}
	}
}

func TestStrictDecoderEdgeCases(t *testing.T) {
	t.Run("session-open rejects null ttl_s and bind_peer", func(t *testing.T) {
		dec := contractv1.Decoders["session-open.schema.json"]
		for _, body := range []string{
			`{"tenant":"adhoc","holder":"cli","ttl_s":null}`,
			`{"tenant":"adhoc","holder":"cli","bind_peer":null}`,
		} {
			if _, err := dec([]byte(body)); err == nil {
				t.Errorf("accepted %s", body)
			}
		}
	})

	t.Run("wait-status rejects duplicate blocked_by", func(t *testing.T) {
		dec := contractv1.Decoders["wait-status.schema.json"]
		body := `{
			"position": 1,
			"class_position": 1,
			"eligible_wait_ms": 0,
			"wait_deadline_at": null,
			"wait_ms_by_reason": {},
			"reasons": [{
				"reason": "gpu_held",
				"resource": "gpu",
				"short_by": 1,
				"blocked_by": [
					"0193a6f0-2a00-7b11-9c22-0d33e44f0001",
					"0193a6f0-2a00-7b11-9c22-0d33e44f0001"
				],
				"eta_at": null
			}]
		}`
		if _, err := dec([]byte(body)); err == nil {
			t.Error("accepted duplicate UUID in blocked_by")
		}
	})

	t.Run("usage-summary measured true allows null psi but requires cpu_usec", func(t *testing.T) {
		dec := contractv1.Decoders["usage-summary.schema.json"]
		okBody := `{
			"measured": true,
			"wall_ms": 100,
			"cpu_usec": 10,
			"mem_peak_bytes": 1024,
			"cpu_pressure_some_usec": null,
			"mem_pressure_some_usec": null,
			"mem_high_events": 0,
			"mem_max_events": 0,
			"mem_oom_kills": 0
		}`
		if _, err := dec([]byte(okBody)); err != nil {
			t.Errorf("rejected valid measured usage-summary with null PSI: %v", err)
		}
		badBody := strings.Replace(okBody, `"cpu_usec": 10`, `"cpu_usec": null`, 1)
		if _, err := dec([]byte(badBody)); err == nil {
			t.Error("accepted measured usage-summary with null cpu_usec")
		}
	})

	t.Run("lease-request preserves wait_timeout_s zero", func(t *testing.T) {
		dec := contractv1.Decoders["lease-request.schema.json"]
		body := `{"request_id":"req-1","class":"work","cpu_tokens":1,"mem_mib":0,"gpu":"none","wait_timeout_s":0}`
		v, err := dec([]byte(body))
		if err != nil {
			t.Fatalf("decode failed: %v", err)
		}
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal failed: %v", err)
		}
		if !strings.Contains(string(out), `"wait_timeout_s":0`) {
			t.Errorf("wait_timeout_s:0 was lost on marshal: %s", out)
		}
	})
}
