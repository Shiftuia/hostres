package contractv1

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/Shiftuia/hostres/contracts"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func compileLenientEmbeddedSchemas() (map[string]*jsonschema.Schema, error) {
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
		data, err := fs.ReadFile(contracts.V1, path.Join("v1", e.Name()))
		if err != nil {
			return nil, err
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		relaxLenientSchema(e.Name(), doc, false)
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

func isOpenCommonDef(name string) bool {
	switch name {
	case "wait_reason", "error_code", "end_reason", "pending_end_reason", "session_end_reason", "switch_key":
		return true
	default:
		return false
	}
}

func relaxStringEnumNode(node any) {
	m, ok := node.(map[string]any)
	if !ok {
		return
	}
	_, hasEnum := m["enum"]
	_, hasConst := m["const"]
	if !hasEnum && !hasConst {
		return
	}
	delete(m, "enum")
	delete(m, "const")
	m["type"] = "string"
	m["minLength"] = float64(1)
}

// relaxLenientSchema relaxes closed-object additionalProperties and daemon-sent extensible
// enums for client-side forward-compatible decoding of minor hostres.v1 versions
// (the wire contract's compatibility rule). Known fields keep all type, format, range, and required rules, and
// conditional "if" predicates stay unchanged so known enum branches still apply.
func relaxLenientSchema(schemaName string, node any, inIf bool) {
	m, ok := node.(map[string]any)
	if !ok {
		return
	}
	if !inIf {
		if ap, ok := m["additionalProperties"].(bool); ok && !ap {
			delete(m, "additionalProperties")
		}
	}
	if props, ok := m["properties"].(map[string]any); ok {
		for propName, propSchema := range props {
			if !inIf {
				if propName == "end_reason" {
					relaxStringEnumNode(propSchema)
				}
				if schemaName == "health.schema.json" && propName == "check" {
					relaxStringEnumNode(propSchema)
				}
			}
			relaxLenientSchema(schemaName, propSchema, inIf)
		}
	}
	if defs, ok := m["$defs"].(map[string]any); ok {
		for defName, defSchema := range defs {
			if schemaName == "common.schema.json" && isOpenCommonDef(defName) {
				relaxStringEnumNode(defSchema)
			}
			if schemaName == "event.schema.json" && defName == "kind" {
				relaxStringEnumNode(defSchema)
			}
			relaxLenientSchema(schemaName, defSchema, false)
		}
	}
	if items, ok := m["items"]; ok {
		relaxLenientSchema(schemaName, items, inIf)
	}
	if ifNode, ok := m["if"]; ok {
		relaxLenientSchema(schemaName, ifNode, true)
	}
	for _, kw := range []string{"then", "else", "not"} {
		if sub, ok := m[kw]; ok {
			relaxLenientSchema(schemaName, sub, inIf)
		}
	}
	for _, kw := range []string{"allOf", "anyOf", "oneOf"} {
		if list, ok := m[kw].([]any); ok {
			for _, elem := range list {
				relaxLenientSchema(schemaName, elem, inIf)
			}
		}
	}
}

func isKnownWaitReason(r WaitReason) bool {
	switch r {
	case WaitReasonDaemonRecovering,
		WaitReasonEnforcementUnavailable,
		WaitReasonClassPaused,
		WaitReasonInteractiveTenantLimit,
		WaitReasonReservedForEarlier,
		WaitReasonGPUHeld,
		WaitReasonGPULockDelay,
		WaitReasonCPUCapacity,
		WaitReasonMemCapacity,
		WaitReasonMemLiveFloor,
		WaitReasonGrantPreparing:
		return true
	default:
		return false
	}
}
