package contractv1_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/Shiftuia/hostres/contractv1"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type failingReader struct {
	err error
}

func (r failingReader) Read([]byte) (int, error) {
	return 0, r.err
}

// TestR4_24_DecodeReaderBoundsWrappedValidationError verifies review 0008 R4-24:
// a reader error wrapping a prior schema validation error with a long outer message
// must still be bounded to <= 256 bytes while preserving the underlying validation cause.
func TestR4_24_DecodeReaderBoundsWrappedValidationError(t *testing.T) {
	_, priorErr := contractv1.Decode("heartbeat-request.schema.json", []byte(`{"bad":1}`))
	if priorErr == nil {
		t.Fatal("expected prior schema validation error")
	}

	wrappedErr := fmt.Errorf("outer context %s: %w", strings.Repeat("x", 512), priorErr)
	if len(wrappedErr.Error()) <= 256 {
		t.Fatalf("test setup error: wrappedErr len = %d", len(wrappedErr.Error()))
	}

	for _, tc := range []struct {
		name   string
		decode func() (any, error)
	}{
		{"DecodeReader", func() (any, error) {
			return contractv1.DecodeReader("heartbeat-request.schema.json", failingReader{err: wrappedErr})
		}},
		{"DecodeReaderLenient", func() (any, error) {
			return contractv1.DecodeReaderLenient("heartbeat-request.schema.json", failingReader{err: wrappedErr})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.decode()
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if len(err.Error()) > 256 {
				t.Errorf("error length = %d > 256: %q", len(err.Error()), err.Error())
			}
			if !strings.HasSuffix(err.Error(), "...") {
				t.Errorf("expected truncated ellipsis suffix, got %q", err.Error())
			}
			var ve *jsonschema.ValidationError
			if !errors.As(err, &ve) {
				t.Errorf("errors.As(*jsonschema.ValidationError) failed: %v", err)
			}
		})
	}

	t.Run("long plain UTF-8 reader error", func(t *testing.T) {
		sentinel := errors.New("boom")
		longUTF8 := fmt.Errorf("read %s: %w", strings.Repeat("界", 150), sentinel)
		_, err := contractv1.DecodeReader("heartbeat-request.schema.json", failingReader{err: longUTF8})
		if err == nil {
			t.Fatal("expected error")
		}
		if len(err.Error()) > 256 {
			t.Errorf("error length = %d > 256", len(err.Error()))
		}
		if !errors.Is(err, sentinel) {
			t.Errorf("errors.Is lost sentinel cause: %v", err)
		}
	})
}

// TestR4_15_LenientDecodeMode verifies review 0008 R4-15:
// DecodeLenient accepts additive unknown fields and unknown daemon-sent enum values
// from newer minor versions, normalizes unknown wait_reason to "unknown", preserves
// exact 64-bit integers, and still strictly validates known fields, while strict Decode
// remains unchanged.
func TestR4_15_LenientDecodeMode(t *testing.T) {
	t.Run("additive unknown fields at root and nested depths", func(t *testing.T) {
		health := loadFixture(t, "health/ok.json")
		healthExtra := bytes.Replace(health, []byte(`"status": "ok",`), []byte(`"status": "ok", "x_future": {"k": 1},`), 1)
		if _, err := contractv1.Decode("health.schema.json", healthExtra); err == nil {
			t.Fatal("strict Decode accepted additive field on health")
		}
		v, err := contractv1.DecodeLenient("health.schema.json", healthExtra)
		if err != nil {
			t.Fatalf("DecodeLenient rejected additive field on health: %v", err)
		}
		if v.(*contractv1.Health).Status != contractv1.HealthStatusOk {
			t.Fatalf("decoded status = %q", v.(*contractv1.Health).Status)
		}

		hb := loadFixture(t, "heartbeat-response/faro-resumed-after-restart.json")
		hbExtra := bytes.Replace(hb, []byte(`"state": "active",`), []byte(`"state": "active", "x_future": 15,`), 1)
		if _, err := contractv1.Decode("heartbeat-response.schema.json", hbExtra); err == nil {
			t.Fatal("strict Decode accepted additive x_future on heartbeat-response")
		}
		if _, err := contractv1.DecodeReaderLenient("heartbeat-response.schema.json", bytes.NewReader(hbExtra)); err != nil {
			t.Fatalf("DecodeReaderLenient rejected additive x_future: %v", err)
		}

		metrics := loadFixture(t, "metrics/since-start.json")
		metricsExtra := bytes.Replace(metrics, []byte(`"alerts": {`), []byte(`"alerts": {"future_alert": 3, `), 1)
		if _, err := contractv1.Decode("metrics.schema.json", metricsExtra); err == nil {
			t.Fatal("strict Decode accepted unknown alert key in metrics")
		}
		if _, err := contractv1.DecodeLenient("metrics.schema.json", metricsExtra); err != nil {
			t.Fatalf("DecodeLenient rejected unknown alert key in metrics: %v", err)
		}
	})

	t.Run("unknown wait_reason decodes as unknown and unknown wait_ms_by_reason key is ignored", func(t *testing.T) {
		lvRaw := loadFixture(t, "lease/variants-queued.json")
		mod := bytes.Replace(lvRaw, []byte(`"reason": "gpu_held"`), []byte(`"reason": "future_quota", "x_detail": "cap"`), 1)
		mod = bytes.Replace(mod, []byte(`"wait_ms_by_reason": {`), []byte(`"wait_ms_by_reason": {"future_quota": 500, `), 1)
		if _, err := contractv1.Decode("lease.schema.json", mod); err == nil {
			t.Fatal("strict Decode accepted unknown wait_reason")
		}
		v, err := contractv1.DecodeLenient("lease.schema.json", mod)
		if err != nil {
			t.Fatalf("DecodeLenient rejected unknown wait_reason: %v", err)
		}
		lv := v.(*contractv1.LeaseView)
		if lv.Wait == nil || len(lv.Wait.Reasons) == 0 {
			t.Fatalf("missing wait reasons: %+v", lv.Wait)
		}
		if got := lv.Wait.Reasons[0].Reason; got != contractv1.WaitReason("unknown") {
			t.Errorf("unknown wait_reason decoded as %q, want %q", got, "unknown")
		}
	})

	t.Run("unknown error_code preserves code and known fields", func(t *testing.T) {
		raw := []byte(`{"code":"future_rate_limit","message":"slow down","retry_after_s":4,"x_hint":"wait"}`)
		if _, err := contractv1.Decode("error.schema.json", raw); err == nil {
			t.Fatal("strict Decode accepted unknown error_code")
		}
		v, err := contractv1.DecodeLenient("error.schema.json", raw)
		if err != nil {
			t.Fatalf("DecodeLenient rejected unknown error_code: %v", err)
		}
		er := v.(*contractv1.ErrorReply)
		if er.Code != contractv1.ErrorCode("future_rate_limit") || er.Message != "slow down" || er.RetryAfterS == nil || *er.RetryAfterS != 4 {
			t.Fatalf("unexpected ErrorReply: %+v", er)
		}
	})

	t.Run("unknown event kind preserves severity and exact 64-bit integers", func(t *testing.T) {
		const bigInt = "9007199254740993"
		raw := []byte(`{
			"seq": ` + bigInt + `,
			"event_id": "0193a6f3-aaaa-7bbb-8ccc-dddddddd1203",
			"at": "2026-11-26T09:12:00.000Z",
			"instance_id": "0193a5c0-0000-7000-8000-000000000003",
			"host_id": "testhost",
			"kind": "future_warning_kind",
			"severity": "warning",
			"x_extra": true,
			"payload": {"big_seq": ` + bigInt + `}
		}`)
		if _, err := contractv1.Decode("event.schema.json", raw); err == nil {
			t.Fatal("strict Decode accepted unknown event kind")
		}
		v, err := contractv1.DecodeLenient("event.schema.json", raw)
		if err != nil {
			t.Fatalf("DecodeLenient rejected unknown event kind: %v", err)
		}
		ev := v.(*contractv1.EventRecord)
		if int64(ev.Seq) != 9007199254740993 || ev.Kind != contractv1.Kind("future_warning_kind") || ev.Severity != contractv1.SeverityWarning {
			t.Fatalf("unexpected EventRecord: %+v", ev)
		}
		num, ok := ev.Payload["big_seq"].(json.Number)
		if !ok || string(num) != bigInt {
			t.Fatalf("payload big_seq = %#v (%T), want json.Number(%s)", ev.Payload["big_seq"], ev.Payload["big_seq"], bigInt)
		}
	})

	t.Run("unknown end_reason accepted on lease and release-receipt", func(t *testing.T) {
		rel := loadFixture(t, "lease/render-released.json")
		mod := bytes.Replace(rel, []byte(`"end_reason": "client_release"`), []byte(`"end_reason": "future_end_reason"`), 1)
		if _, err := contractv1.Decode("lease.schema.json", mod); err == nil {
			t.Fatal("strict Decode accepted unknown end_reason")
		}
		v, err := contractv1.DecodeLenient("lease.schema.json", mod)
		if err != nil {
			t.Fatalf("DecodeLenient rejected unknown end_reason: %v", err)
		}
		lv := v.(*contractv1.LeaseView)
		if lv.EndReason == nil || *lv.EndReason != contractv1.EndReason("future_end_reason") {
			t.Fatalf("EndReason = %v", lv.EndReason)
		}
	})

	t.Run("known field rules remain strict in DecodeLenient", func(t *testing.T) {
		health := loadFixture(t, "health/ok.json")
		for _, tc := range []struct {
			name   string
			schema string
			body   []byte
		}{
			{"invalid uuidv7", "health.schema.json", bytes.Replace(health, []byte("0193a5c0-0000-7000-8000-000000000003"), []byte("550e8400-e29b-41d4-a716-446655440000"), 1)},
			{"invalid timestamp", "health.schema.json", bytes.Replace(health, []byte("2026-11-26T08:00:00.000Z"), []byte("not-a-time"), 1)},
			{"wrong contract major", "health.schema.json", bytes.Replace(health, []byte(`"major": 1`), []byte(`"major": 2`), 1)},
			{"duplicate keys", "error.schema.json", []byte(`{"code":"internal","code":"internal","message":"x"}`)},
			{"missing required code", "error.schema.json", []byte(`{"message":"x"}`)},
			{"known daemon_recovering missing retry_after_s", "error.schema.json", []byte(`{"code":"daemon_recovering","message":"wait"}`)},
		} {
			if _, err := contractv1.DecodeLenient(tc.schema, tc.body); err == nil {
				t.Errorf("%s: DecodeLenient accepted invalid known field", tc.name)
			}
		}
	})
}
