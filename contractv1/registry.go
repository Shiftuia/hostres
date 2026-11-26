// Package contractv1 holds the generated hostres.v1 wire models and strict decoders.
//
// Decoders and DecodeWithLimit are the only supported wire entry points for decoding
// hostres.v1 messages. The generated model types in types_gen.go carry no UnmarshalJSON
// validation methods and must not be decoded directly from untrusted bytes with json.Unmarshal.
package contractv1

import "fmt"

type boundedDecoder func(data []byte, maxBytes int) (any, error)

func makeBoundedDecoder[T any](schemaName string) boundedDecoder {
	return func(data []byte, maxBytes int) (any, error) {
		sch, ok := compiledSchemas[schemaName]
		if !ok {
			return nil, fmt.Errorf("unknown schema %q", schemaName)
		}
		v, err := decodeWithSchema[T](sch, data, maxBytes)
		if err != nil {
			return nil, err
		}
		return v, nil
	}
}

var boundedDecoders = map[string]boundedDecoder{
	"error.schema.json":              makeBoundedDecoder[ErrorReply]("error.schema.json"),
	"event.schema.json":              makeBoundedDecoder[EventRecord]("event.schema.json"),
	"grant.schema.json":              makeBoundedDecoder[Grant]("grant.schema.json"),
	"health.schema.json":             makeBoundedDecoder[Health]("health.schema.json"),
	"heartbeat-request.schema.json":  makeBoundedDecoder[HeartbeatRequest]("heartbeat-request.schema.json"),
	"heartbeat-response.schema.json": makeBoundedDecoder[HeartbeatResponse]("heartbeat-response.schema.json"),
	"lease-request.schema.json":      makeBoundedDecoder[LeaseRequest]("lease-request.schema.json"),
	"lease.schema.json":              makeBoundedDecoder[LeaseView]("lease.schema.json"),
	"metrics.schema.json":            makeBoundedDecoder[Metrics]("metrics.schema.json"),
	"release-receipt.schema.json":    makeBoundedDecoder[ReleaseReceipt]("release-receipt.schema.json"),
	"release-request.schema.json":    makeBoundedDecoder[ReleaseRequest]("release-request.schema.json"),
	"revoke-request.schema.json":     makeBoundedDecoder[RevokeRequest]("revoke-request.schema.json"),
	"session-close.schema.json":      makeBoundedDecoder[SessionClose]("session-close.schema.json"),
	"session-open.schema.json":       makeBoundedDecoder[SessionOpen]("session-open.schema.json"),
	"session.schema.json":            makeBoundedDecoder[SessionView]("session.schema.json"),
	"status.schema.json":             makeBoundedDecoder[Status]("status.schema.json"),
	"switch-record.schema.json":      makeBoundedDecoder[SwitchRecord]("switch-record.schema.json"),
	"switch-set.schema.json":         makeBoundedDecoder[SwitchSet]("switch-set.schema.json"),
	"usage-summary.schema.json":      makeBoundedDecoder[UsageSummary]("usage-summary.schema.json"),
	"wait-status.schema.json":        makeBoundedDecoder[WaitStatus]("wait-status.schema.json"),
}

// DecodeWithLimit strictly validates and decodes a hostres.v1 message against schema,
// rejecting inputs larger than maxBytes before parsing (<= 0 uses DefaultMaxMessageBytes).
func DecodeWithLimit(schema string, data []byte, maxBytes int) (any, error) {
	if dec, ok := boundedDecoders[schema]; ok {
		return dec(data, maxBytes)
	}
	return nil, fmt.Errorf("unknown schema %q", schema)
}

// Decoders maps each message schema file name of contracts/v1 to its strict wire decoder
// using DefaultMaxMessageBytes; handlers needing a tighter budget call DecodeWithLimit.
var Decoders = func() map[string]func([]byte) (any, error) {
	out := make(map[string]func([]byte) (any, error), len(boundedDecoders))
	for name, dec := range boundedDecoders {
		out[name] = func(data []byte) (any, error) { return dec(data, DefaultMaxMessageBytes) }
	}
	return out
}()
