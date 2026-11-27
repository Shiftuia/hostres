package contractv1

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Shiftuia/hostres/contracts"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// DefaultMaxMessageBytes is the default (and maximum) byte budget enforced before parsing any wire message (1 MiB).
const DefaultMaxMessageBytes = 1 << 20

const (
	schemaBaseURL      = "https://hostres.invalid/contracts/v1/"
	maxJSONDepth       = 64
	maxNumberBytes     = 32
	maxNumberExponent  = 1000
	maxErrorValueBytes = 64
	maxErrorTotalBytes = 256
)

var compiledSchemas map[string]*jsonschema.Schema
var compiledLenientSchemas map[string]*jsonschema.Schema

func init() {
	var err error
	if compiledSchemas, err = compileEmbeddedSchemas(nil); err != nil {
		panic(fmt.Sprintf("contractv1: compile embedded schemas: %v", err))
	}
	if compiledLenientSchemas, err = compileLenientEmbeddedSchemas(); err != nil {
		panic(fmt.Sprintf("contractv1: compile lenient embedded schemas: %v", err))
	}
}

func compileEmbeddedSchemas(overrides map[string][]byte) (map[string]*jsonschema.Schema, error) {
	entries, err := fs.ReadDir(contracts.V1, "v1")
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	c.UseRegexpEngine(func(string) (jsonschema.Regexp, error) {
		return nil, errors.New("regex forbidden (NFR-17)")
	})
	registerProjectFormats(c)

	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".schema.json") {
			continue
		}
		data, ok := overrides[e.Name()]
		if !ok {
			if data, err = fs.ReadFile(contracts.V1, path.Join("v1", e.Name())); err != nil {
				return nil, err
			}
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if err := c.AddResource(schemaBaseURL+e.Name(), doc); err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		names = append(names, e.Name())
	}

	out := make(map[string]*jsonschema.Schema, len(names))
	for _, name := range names {
		if name == "common.schema.json" {
			continue
		}
		sch, err := c.Compile(schemaBaseURL + name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		out[name] = sch
	}
	return out, nil
}

func clampMaxBytes(maxBytes int) int {
	if maxBytes <= 0 || maxBytes > DefaultMaxMessageBytes {
		return DefaultMaxMessageBytes
	}
	return maxBytes
}

func truncateBytes(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	const ellipsis = "..."
	if maxLen <= len(ellipsis) {
		return ellipsis[:maxLen]
	}
	n := maxLen - len(ellipsis)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + ellipsis
}

func truncateValue(s string) string {
	return truncateBytes(s, maxErrorValueBytes)
}

type boundedError struct {
	msg   string
	cause error
}

func (e *boundedError) Error() string { return e.msg }
func (e *boundedError) Unwrap() error { return e.cause }

func boundError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if len(msg) <= maxErrorTotalBytes {
		return err
	}
	return &boundedError{msg: truncateBytes(msg, maxErrorTotalBytes), cause: err}
}

// readBounded reads from r up to limit bytes without ever buffering past limit bytes.
// If r contains at least limit+1 bytes, it returns an error immediately after the (limit+1)th byte.
func readBounded(r io.Reader, limit int) ([]byte, error) {
	if r == nil {
		return nil, errors.New("nil reader")
	}
	var out []byte
	var chunk [4096]byte
	for len(out) < limit {
		want := min(len(chunk), limit-len(out))
		n, err := r.Read(chunk[:want])
		if n > 0 {
			if len(out)+n > cap(out) {
				newCap := min(max(cap(out)*2, 512, len(out)+n), limit)
				grown := make([]byte, len(out), newCap)
				copy(grown, out)
				out = grown
			}
			out = append(out, chunk[:n]...)
		}
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if n, err := io.CopyN(io.Discard, r, 1); n > 0 {
		return nil, fmt.Errorf("input exceeds limit of %d bytes", limit)
	} else if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return out, nil
}

func parseHex4(b []byte) (uint16, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var v uint16
	for i := range 4 {
		c := b[i]
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= uint16(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

func isJSONNumberByte(c byte) bool {
	return (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E'
}

// validateJSONLexical scans UTF-8 validated JSON bytes in a single zero-alloc pass to:
// 1. reject unpaired UTF-16 \uXXXX surrogate escapes before encoding/json replaces them with U+FFFD (R2-4), and
// 2. reject number literals longer than maxNumberBytes (32) before json.Decoder buffers them (R2-2).
func validateJSONLexical(data []byte) error {
	for i := 0; i < len(data); {
		c := data[i]
		if c == '"' {
			i++
			for i < len(data) {
				b := data[i]
				if b == '"' {
					i++
					break
				}
				if b != '\\' {
					i++
					continue
				}
				if i+1 >= len(data) {
					return nil
				}
				if data[i+1] != 'u' {
					i += 2
					continue
				}
				r1, ok := parseHex4(data[i+2:])
				if !ok {
					i += 2
					continue
				}
				if r1 >= 0xDC00 && r1 <= 0xDFFF {
					return errors.New("invalid UTF-8: unpaired low surrogate escape")
				}
				if r1 >= 0xD800 && r1 <= 0xDBFF {
					if i+12 > len(data) || data[i+6] != '\\' || data[i+7] != 'u' {
						return errors.New("invalid UTF-8: unpaired high surrogate escape")
					}
					r2, ok2 := parseHex4(data[i+8:])
					if !ok2 || r2 < 0xDC00 || r2 > 0xDFFF {
						return errors.New("invalid UTF-8: unpaired high surrogate escape")
					}
					i += 12
					continue
				}
				i += 6
			}
			continue
		}
		if (c >= '0' && c <= '9') || c == '-' {
			start := i
			i++
			for i < len(data) && isJSONNumberByte(data[i]) {
				i++
				if i-start > maxNumberBytes {
					return fmt.Errorf("number literal exceeds %d bytes: %q", maxNumberBytes, truncateValue(string(data[start:i])))
				}
			}
			continue
		}
		i++
	}
	return nil
}

// parseStrictObject parses one JSON object in a single pass with UseNumber(), enforcing
// a lowerable maxBytes cap, valid UTF-8 (no invalid bytes or lone surrogates), bounded
// number literals (<= 32 bytes), no duplicate keys, and RFC 8259 trailing bytes.
func parseStrictObject(data []byte, maxBytes int) (map[string]any, error) {
	limit := clampMaxBytes(maxBytes)
	if len(data) > limit {
		return nil, fmt.Errorf("input size %d exceeds limit %d bytes", len(data), limit)
	}
	if err := validateJSONLexical(data); err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, errors.New("input is not valid UTF-8")
	}
	dec := json.NewDecoder(io.LimitReader(bytes.NewReader(data), int64(limit)))
	dec.UseNumber()
	val, err := parseValue(dec, 0)
	if err != nil {
		return nil, err
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, errors.New("JSON input must be an object")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON object")
	}
	if off := dec.InputOffset(); off >= 0 && int(off) < len(data) {
		for _, b := range data[off:] {
			if b != ' ' && b != '\t' && b != '\n' && b != '\r' {
				return nil, fmt.Errorf("invalid trailing byte 0x%02x", b)
			}
		}
	}
	return obj, nil
}

func parseValue(dec *json.Decoder, depth int) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case json.Delim:
		if depth >= maxJSONDepth {
			return nil, errors.New("JSON nesting depth exceeded")
		}
		if v == '{' {
			obj := make(map[string]any)
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := k.(string)
				if !ok {
					return nil, errors.New("expected string object key")
				}
				if _, dup := obj[key]; dup {
					return nil, fmt.Errorf("duplicate member name %q", truncateValue(key))
				}
				if obj[key], err = parseValue(dec, depth+1); err != nil {
					return nil, err
				}
			}
			if end, err := dec.Token(); err != nil || end != json.Delim('}') {
				return nil, errors.New("expected closing '}'")
			}
			return obj, nil
		}
		if v != '[' {
			return nil, fmt.Errorf("unexpected delimiter %q", v)
		}
		arr := make([]any, 0)
		for dec.More() {
			elem, err := parseValue(dec, depth+1)
			if err != nil {
				return nil, err
			}
			arr = append(arr, elem)
		}
		if end, err := dec.Token(); err != nil || end != json.Delim(']') {
			return nil, errors.New("expected closing ']'")
		}
		return arr, nil
	case json.Number:
		if len(v) > maxNumberBytes {
			return nil, fmt.Errorf("number literal exceeds %d bytes: %q", maxNumberBytes, truncateValue(string(v)))
		}
		if idx := strings.IndexAny(string(v), "eE"); idx >= 0 {
			if exp, err := strconv.Atoi(string(v)[idx+1:]); err != nil || exp > maxNumberExponent || exp < -maxNumberExponent {
				return nil, fmt.Errorf("number exponent out of bounds in %q", truncateValue(string(v)))
			}
		}
		return v, nil
	default:
		return v, nil
	}
}

func effectiveDefault(sch *jsonschema.Schema) (any, bool) {
	cur := sch
	for range 32 {
		if cur == nil {
			return nil, false
		}
		if cur.Default != nil {
			return *cur.Default, true
		}
		cur = cur.Ref
	}
	return nil, false
}

func cloneDefaultValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneDefaultValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = cloneDefaultValue(val)
		}
		return out
	case int:
		return json.Number(strconv.Itoa(x))
	case int64:
		return json.Number(strconv.FormatInt(x, 10))
	case float64:
		return json.Number(strconv.FormatFloat(x, 'g', -1, 64))
	default:
		return x
	}
}

// applySchemaDefaults inserts compiled schema default values for absent object properties
// before typed struct construction (R2-1).
func applySchemaDefaults(sch *jsonschema.Schema, v any) {
	if sch == nil || v == nil {
		return
	}
	if sch.Ref != nil {
		applySchemaDefaults(sch.Ref, v)
	}
	switch x := v.(type) {
	case map[string]any:
		for k, propSch := range sch.Properties {
			if child, ok := x[k]; ok {
				applySchemaDefaults(propSch, child)
			} else if def, ok := effectiveDefault(propSch); ok {
				x[k] = cloneDefaultValue(def)
			}
		}
		for _, sub := range sch.AllOf {
			applySchemaDefaults(sub, v)
		}
		for _, sub := range sch.OneOf {
			if sub != nil && sub.Validate(v) == nil {
				applySchemaDefaults(sub, v)
			}
		}
		for _, sub := range sch.AnyOf {
			if sub != nil && sub.Validate(v) == nil {
				applySchemaDefaults(sub, v)
			}
		}
		if sch.If != nil {
			if sch.If.Validate(v) == nil {
				applySchemaDefaults(sch.Then, v)
			} else {
				applySchemaDefaults(sch.Else, v)
			}
		}
	case []any:
		itemSch := sch.Items2020
		if itemSch == nil {
			itemSch, _ = sch.Items.(*jsonschema.Schema)
		}
		if itemSch != nil {
			for _, elem := range x {
				applySchemaDefaults(itemSch, elem)
			}
		}
	}
}

// parseExactInt64 converts a validated JSON integer spelling (such as "60", "60.0",
// "6e1", or "9223372036854775807") into an exact int64 without big.Rat expansion.
func parseExactInt64(n json.Number) (int64, error) {
	s := string(n)
	if !strings.ContainsAny(s, ".eE") {
		return strconv.ParseInt(s, 10, 64)
	}
	neg, mantissa, exp := strings.HasPrefix(s, "-"), strings.TrimPrefix(s, "-"), 0
	if idx := strings.IndexAny(mantissa, "eE"); idx >= 0 {
		var err error
		if exp, err = strconv.Atoi(mantissa[idx+1:]); err != nil {
			return 0, fmt.Errorf("invalid exponent in %q", truncateValue(s))
		}
		mantissa = mantissa[:idx]
	}
	intPart, fracPart, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(intPart+fracPart, "0")
	exp -= len(fracPart)
	if digits == "" {
		return 0, nil
	}
	if exp < 0 {
		if -exp > len(digits) || strings.TrimRight(digits[len(digits)+exp:], "0") != "" {
			return 0, fmt.Errorf("%q is not an integer", truncateValue(s))
		}
		digits, exp = digits[:len(digits)+exp], 0
	}
	if len(digits)+exp > 19 {
		return 0, fmt.Errorf("integer %q overflows int64", truncateValue(s))
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(digits)
	b.WriteString(strings.Repeat("0", exp))
	return strconv.ParseInt(b.String(), 10, 64)
}

var waitReasonType = reflect.TypeFor[WaitReason]()

// populateValue builds a typed Go value strictly from the validated token tree.
// When lenient is true, unknown WaitReason values from a newer minor contract version
// are normalized to "unknown" (contracts/README.md; wait-status.schema.json).
func populateValue(dst reflect.Value, src any, lenient bool) error {
	if src == nil {
		dst.SetZero()
		return nil
	}
	switch dst.Kind() {
	case reflect.Interface:
		dst.Set(reflect.ValueOf(src))
	case reflect.Pointer:
		elem := reflect.New(dst.Type().Elem())
		if err := populateValue(elem.Elem(), src, lenient); err != nil {
			return err
		}
		dst.Set(elem.Convert(dst.Type()))
	case reflect.Struct:
		m, ok := src.(map[string]any)
		if !ok {
			return fmt.Errorf("unexpected %T for %s", src, dst.Type())
		}
		for i := range dst.Type().NumField() {
			name, _, _ := strings.Cut(dst.Type().Field(i).Tag.Get("json"), ",")
			if val, ok := m[name]; name != "" && name != "-" && ok {
				if err := populateValue(dst.Field(i), val, lenient); err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
			}
		}
	case reflect.Map:
		m, ok := src.(map[string]any)
		if !ok {
			return fmt.Errorf("unexpected %T for %s", src, dst.Type())
		}
		out := reflect.MakeMapWithSize(dst.Type(), len(m))
		for k, v := range m {
			ev := reflect.New(dst.Type().Elem()).Elem()
			if err := populateValue(ev, v, lenient); err != nil {
				return fmt.Errorf("%s: %w", truncateValue(k), err)
			}
			out.SetMapIndex(reflect.ValueOf(k), ev)
		}
		dst.Set(out)
	case reflect.Slice:
		arr, ok := src.([]any)
		if !ok {
			return fmt.Errorf("unexpected %T for %s", src, dst.Type())
		}
		out := reflect.MakeSlice(dst.Type(), len(arr), len(arr))
		for i, v := range arr {
			if err := populateValue(out.Index(i), v, lenient); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
		dst.Set(out)
	case reflect.String:
		if s, ok := src.(string); ok {
			if lenient && dst.Type() == waitReasonType && !isKnownWaitReason(WaitReason(s)) {
				s = "unknown"
			}
			dst.SetString(s)
		} else {
			return fmt.Errorf("unexpected %T for %s", src, dst.Type())
		}
	case reflect.Bool:
		if b, ok := src.(bool); ok {
			dst.SetBool(b)
		} else {
			return fmt.Errorf("unexpected %T for %s", src, dst.Type())
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		n, ok := src.(json.Number)
		if !ok {
			return fmt.Errorf("unexpected %T for %s", src, dst.Type())
		}
		if v, err := parseExactInt64(n); err != nil || dst.OverflowInt(v) {
			return fmt.Errorf("invalid integer %q for %s", truncateValue(string(n)), dst.Type())
		} else {
			dst.SetInt(v)
		}
	case reflect.Float32, reflect.Float64:
		n, ok := src.(json.Number)
		if !ok {
			return fmt.Errorf("unexpected %T for %s", src, dst.Type())
		}
		if v, err := strconv.ParseFloat(string(n), dst.Type().Bits()); err != nil {
			return fmt.Errorf("invalid float %q for %s", truncateValue(string(n)), dst.Type())
		} else {
			dst.SetFloat(v)
		}
	default:
		return fmt.Errorf("unsupported target type %s", dst.Type())
	}
	return nil
}

type boundedValidationError struct {
	msg string
	err *jsonschema.ValidationError
}

func (e *boundedValidationError) Error() string { return e.msg }
func (e *boundedValidationError) Unwrap() error { return e.err }

func formatInstanceLocation(loc []string) string {
	if len(loc) == 0 {
		return "/"
	}
	var b strings.Builder
	for _, seg := range loc {
		b.WriteByte('/')
		seg = strings.ReplaceAll(seg, "~", "~0")
		seg = strings.ReplaceAll(seg, "/", "~1")
		b.WriteString(truncateValue(seg))
	}
	return b.String()
}

func wrapValidationError(err error) error {
	if err == nil {
		return nil
	}
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return errors.New(truncateBytes(err.Error(), maxErrorTotalBytes))
	}
	leaf := ve
	for len(leaf.Causes) > 0 {
		leaf = leaf.Causes[0]
	}
	ptr := formatInstanceLocation(leaf.InstanceLocation)
	kw := "schema"
	if leaf.ErrorKind != nil {
		if kp := leaf.ErrorKind.KeywordPath(); len(kp) > 0 {
			kw = strings.Join(kp, "/")
		}
	}
	msg := fmt.Sprintf("validation failed at %s (%s)", ptr, kw)
	if len(msg) > maxErrorTotalBytes {
		msg = truncateBytes(msg, maxErrorTotalBytes)
	}
	return &boundedValidationError{msg: msg, err: ve}
}

func decodeWithSchema[T any](sch *jsonschema.Schema, data []byte, maxBytes int) (*T, error) {
	return decodeWithSchemaMode[T](sch, data, maxBytes, false)
}

func decodeWithSchemaMode[T any](sch *jsonschema.Schema, data []byte, maxBytes int, lenient bool) (*T, error) {
	obj, err := parseStrictObject(data, maxBytes)
	if err != nil {
		return nil, boundError(err)
	}
	if err := sch.Validate(obj); err != nil {
		return nil, wrapValidationError(err)
	}
	applySchemaDefaults(sch, obj)
	var out T
	if err := populateValue(reflect.ValueOf(&out).Elem(), obj, lenient); err != nil {
		return nil, boundError(err)
	}
	return &out, nil
}
