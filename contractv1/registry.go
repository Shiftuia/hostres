// Package contractv1 holds the generated hostres.v1 wire models and strict decoders.
//
// Decode, DecodeWithLimit, DecodeReader, DecodeReaderWithLimit, and DecoderFor are the only
// supported wire entry points for decoding hostres.v1 messages. The generated model types live in
// the validator-free leaf package contractv1/types (aliased here), carry no UnmarshalJSON
// validation methods, and must not be decoded directly from untrusted bytes with json.Unmarshal.
//
// HTTP handlers reading untrusted request bodies should use DecodeReader / DecodeReaderWithLimit
// and/or wrap the request body in http.MaxBytesReader with the same limit (at most
// DefaultMaxMessageBytes = 1 MiB) so nothing is buffered past the cap.
package contractv1

import (
	"fmt"
	"io"
)

type boundedDecoder func(data []byte, maxBytes int) (any, error)

func makeBoundedDecoder[T any](schemaName string, lenient bool) boundedDecoder {
	return func(data []byte, maxBytes int) (any, error) {
		schemas := compiledSchemas
		if lenient {
			schemas = compiledLenientSchemas
		}
		sch, ok := schemas[schemaName]
		if !ok {
			return nil, boundError(fmt.Errorf("unknown schema %q", truncateValue(schemaName)))
		}
		v, err := decodeWithSchemaMode[T](sch, data, maxBytes, lenient)
		if err != nil {
			return nil, err
		}
		return v, nil
	}
}

func buildDecoderMap(lenient bool) map[string]boundedDecoder {
	return map[string]boundedDecoder{
		"error.schema.json":              makeBoundedDecoder[ErrorReply]("error.schema.json", lenient),
		"event.schema.json":              makeBoundedDecoder[EventRecord]("event.schema.json", lenient),
		"grant.schema.json":              makeBoundedDecoder[Grant]("grant.schema.json", lenient),
		"health.schema.json":             makeBoundedDecoder[Health]("health.schema.json", lenient),
		"heartbeat-request.schema.json":  makeBoundedDecoder[HeartbeatRequest]("heartbeat-request.schema.json", lenient),
		"heartbeat-response.schema.json": makeBoundedDecoder[HeartbeatResponse]("heartbeat-response.schema.json", lenient),
		"lease-request.schema.json":      makeBoundedDecoder[LeaseRequest]("lease-request.schema.json", lenient),
		"lease.schema.json":              makeBoundedDecoder[LeaseView]("lease.schema.json", lenient),
		"metrics.schema.json":            makeBoundedDecoder[Metrics]("metrics.schema.json", lenient),
		"release-receipt.schema.json":    makeBoundedDecoder[ReleaseReceipt]("release-receipt.schema.json", lenient),
		"release-request.schema.json":    makeBoundedDecoder[ReleaseRequest]("release-request.schema.json", lenient),
		"revoke-request.schema.json":     makeBoundedDecoder[RevokeRequest]("revoke-request.schema.json", lenient),
		"session-close.schema.json":      makeBoundedDecoder[SessionClose]("session-close.schema.json", lenient),
		"session-open.schema.json":       makeBoundedDecoder[SessionOpen]("session-open.schema.json", lenient),
		"session.schema.json":            makeBoundedDecoder[SessionView]("session.schema.json", lenient),
		"status.schema.json":             makeBoundedDecoder[Status]("status.schema.json", lenient),
		"summary.schema.json":            makeBoundedDecoder[Summary]("summary.schema.json", lenient),
		"switch-record.schema.json":      makeBoundedDecoder[SwitchRecord]("switch-record.schema.json", lenient),
		"switch-set.schema.json":         makeBoundedDecoder[SwitchSet]("switch-set.schema.json", lenient),
		"usage-summary.schema.json":      makeBoundedDecoder[UsageSummary]("usage-summary.schema.json", lenient),
		"wait-status.schema.json":        makeBoundedDecoder[WaitStatus]("wait-status.schema.json", lenient),
	}
}

var (
	boundedDecoders        = buildDecoderMap(false)
	boundedLenientDecoders = buildDecoderMap(true)
)

// decoders maps each message schema file name of contracts/v1 to its strict wire decoder
// using DefaultMaxMessageBytes. It is unexported so no importer can replace a decoder.
var decoders = func() map[string]func([]byte) (any, error) {
	out := make(map[string]func([]byte) (any, error), len(boundedDecoders))
	for name, dec := range boundedDecoders {
		out[name] = func(data []byte) (any, error) { return dec(data, DefaultMaxMessageBytes) }
	}
	return out
}()

// DecoderFor returns the strict decoder registered for a message schema file name of contracts/v1.
// ok is false for any other name, including "common.schema.json". The registry map behind it is unexported.
func DecoderFor(name string) (func([]byte) (any, error), bool) {
	dec, ok := decoders[name]
	return dec, ok
}

// Decode strictly validates and decodes a hostres.v1 message against schema using
// DefaultMaxMessageBytes. Unlike DecoderFor, it reads the bounded registry directly.
func Decode(schema string, data []byte) (any, error) {
	return DecodeWithLimit(schema, data, DefaultMaxMessageBytes)
}

// DecodeWithLimit strictly validates and decodes a hostres.v1 message against schema,
// enforcing a byte budget of min(maxBytes, DefaultMaxMessageBytes) (<= 0 uses
// DefaultMaxMessageBytes). maxBytes can only lower the 1 MiB cap, never raise it.
func DecodeWithLimit(schema string, data []byte, maxBytes int) (any, error) {
	if dec, ok := boundedDecoders[schema]; ok {
		return dec(data, maxBytes)
	}
	return nil, boundError(fmt.Errorf("unknown schema %q", truncateValue(schema)))
}

// DecodeReader strictly validates and decodes one hostres.v1 message from r using
// DefaultMaxMessageBytes without buffering past the cap.
func DecodeReader(schema string, r io.Reader) (any, error) {
	return DecodeReaderWithLimit(schema, r, DefaultMaxMessageBytes)
}

// DecodeReaderWithLimit strictly validates and decodes one hostres.v1 message from r,
// reading through a bounded reader capped at min(maxBytes, DefaultMaxMessageBytes)
// (<= 0 uses DefaultMaxMessageBytes) so nothing is buffered past the cap.
func DecodeReaderWithLimit(schema string, r io.Reader, maxBytes int) (any, error) {
	dec, ok := boundedDecoders[schema]
	if !ok {
		return nil, boundError(fmt.Errorf("unknown schema %q", truncateValue(schema)))
	}
	data, err := readBounded(r, clampMaxBytes(maxBytes))
	if err != nil {
		return nil, boundError(err)
	}
	return dec(data, maxBytes)
}

// DecodeLenient validates known fields strictly and ignores additive unknown fields
// (and accepts newer minor daemon-sent enum values) for client-side decoding of replies
// and events (R4-15). Daemon handlers must use Decode / DecodeReader.
func DecodeLenient(schema string, data []byte) (any, error) {
	return DecodeLenientWithLimit(schema, data, DefaultMaxMessageBytes)
}

// DecodeLenientWithLimit is DecodeLenient with a lowerable byte cap of min(maxBytes, DefaultMaxMessageBytes).
func DecodeLenientWithLimit(schema string, data []byte, maxBytes int) (any, error) {
	if dec, ok := boundedLenientDecoders[schema]; ok {
		return dec(data, maxBytes)
	}
	return nil, boundError(fmt.Errorf("unknown schema %q", truncateValue(schema)))
}

// DecodeReaderLenient reads at most DefaultMaxMessageBytes from r and decodes leniently for client use.
func DecodeReaderLenient(schema string, r io.Reader) (any, error) {
	return DecodeReaderLenientWithLimit(schema, r, DefaultMaxMessageBytes)
}

// DecodeReaderLenientWithLimit reads at most min(maxBytes, DefaultMaxMessageBytes) from r
// and decodes leniently for client use.
func DecodeReaderLenientWithLimit(schema string, r io.Reader, maxBytes int) (any, error) {
	dec, ok := boundedLenientDecoders[schema]
	if !ok {
		return nil, boundError(fmt.Errorf("unknown schema %q", truncateValue(schema)))
	}
	data, err := readBounded(r, clampMaxBytes(maxBytes))
	if err != nil {
		return nil, boundError(err)
	}
	return dec(data, maxBytes)
}
