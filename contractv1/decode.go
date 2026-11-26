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

	"github.com/Shiftuia/hostres/contracts"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// DefaultMaxMessageBytes is the default byte budget enforced before parsing any wire message (1 MiB).
const DefaultMaxMessageBytes = 1 << 20

const (
	schemaBaseURL     = "https://hostres.invalid/contracts/v1/"
	maxJSONDepth      = 64
	maxNumberExponent = 1000
)

var compiledSchemas map[string]*jsonschema.Schema

func init() {
	var err error
	if compiledSchemas, err = compileEmbeddedSchemas(nil); err != nil {
		panic(fmt.Sprintf("contractv1: compile embedded schemas: %v", err))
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
		promoteXFormat(doc)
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

// promoteXFormat promotes project-specific "x-format" annotations (such as "uuidv7")
// into active "format" assertions in the in-memory schema copy passed to jsonschema/v6.
func promoteXFormat(node any) {
	switch n := node.(type) {
	case map[string]any:
		if xf, ok := n["x-format"].(string); ok {
			n["format"] = xf
		}
		for _, v := range n {
			promoteXFormat(v)
		}
	case []any:
		for _, v := range n {
			promoteXFormat(v)
		}
	}
}

// parseStrictObject parses one JSON object in a single pass with UseNumber(), enforcing
// maxBytes before allocation, rejecting duplicate keys at any depth, bounding exponents,
// and rejecting non-RFC-8259 trailing bytes on the original slice.
func parseStrictObject(data []byte, maxBytes int) (map[string]any, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxMessageBytes
	}
	if len(data) > maxBytes {
		return nil, fmt.Errorf("input size %d exceeds limit %d bytes", len(data), maxBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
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
					return nil, fmt.Errorf("duplicate member name %q", key)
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
		if idx := strings.IndexAny(string(v), "eE"); idx >= 0 {
			if exp, err := strconv.Atoi(string(v)[idx+1:]); err != nil || exp > maxNumberExponent || exp < -maxNumberExponent {
				return nil, fmt.Errorf("number exponent out of bounds in %q", v)
			}
		}
		return v, nil
	default:
		return v, nil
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
			return 0, fmt.Errorf("invalid exponent in %q", s)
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
			return 0, fmt.Errorf("%q is not an integer", s)
		}
		digits, exp = digits[:len(digits)+exp], 0
	}
	if len(digits)+exp > 19 {
		return 0, fmt.Errorf("integer %q overflows int64", s)
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(digits)
	b.WriteString(strings.Repeat("0", exp))
	return strconv.ParseInt(b.String(), 10, 64)
}

// populateValue builds a typed Go value strictly from the validated token tree.
func populateValue(dst reflect.Value, src any) error {
	if src == nil {
		dst.SetZero()
		return nil
	}
	switch dst.Kind() {
	case reflect.Interface:
		dst.Set(reflect.ValueOf(src))
	case reflect.Pointer:
		elem := reflect.New(dst.Type().Elem())
		if err := populateValue(elem.Elem(), src); err != nil {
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
				if err := populateValue(dst.Field(i), val); err != nil {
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
			if err := populateValue(ev, v); err != nil {
				return fmt.Errorf("%s: %w", k, err)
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
			if err := populateValue(out.Index(i), v); err != nil {
				return fmt.Errorf("[%d]: %w", i, err)
			}
		}
		dst.Set(out)
	case reflect.String:
		if s, ok := src.(string); ok {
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
			return fmt.Errorf("invalid integer %s for %s: %v", n, dst.Type(), err)
		} else {
			dst.SetInt(v)
		}
	case reflect.Float32, reflect.Float64:
		n, ok := src.(json.Number)
		if !ok {
			return fmt.Errorf("unexpected %T for %s", src, dst.Type())
		}
		if v, err := strconv.ParseFloat(string(n), dst.Type().Bits()); err != nil {
			return err
		} else {
			dst.SetFloat(v)
		}
	default:
		return fmt.Errorf("unsupported target type %s", dst.Type())
	}
	return nil
}

func decodeWithSchema[T any](sch *jsonschema.Schema, data []byte, maxBytes int) (*T, error) {
	obj, err := parseStrictObject(data, maxBytes)
	if err != nil {
		return nil, err
	}
	if err := sch.Validate(obj); err != nil {
		return nil, err
	}
	var out T
	if err := populateValue(reflect.ValueOf(&out).Elem(), obj); err != nil {
		return nil, err
	}
	return &out, nil
}
