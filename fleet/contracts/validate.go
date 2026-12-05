package contracts

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2/fleet"
	"github.com/nelthaarion/breeze/v2/scalar"
)

// Validate checks the focused JSON-Schema subset Breeze itself emits:
// object/array/scalar types, required, enum, and additionalProperties. It does
// not claim general JSON Schema compliance.
//
// # Deliberate deviation: santhosh-tekuri/jsonschema/v6 is not used
//
// A full JSON Schema library was explicitly approved for this job earlier in the
// project. It is deliberately not used here. That is a real deviation from an
// approval, and it is written down rather than left for a reader to infer from a
// missing import.
//
// The reason is the standing rule that a new module dependency needs a
// justification. The documents this validator checks are not arbitrary
// third-party schemas: they are the OpenAPI documents the scalar package
// generates, by reflection over Go structs, in this same repository. That
// generator emits types, required, enum and additionalProperties and nothing
// else, so the four rules below cover the whole of the real input. A
// general-purpose validator would add a dependency to gain coverage of keywords
// our own generator cannot currently produce.
//
// What that costs, stated so it is not discovered by surprise:
//
//   - No $ref resolution. A schema that points elsewhere is not followed, and
//     the referenced constraints are therefore not checked. No file in this
//     repository emits $ref today (verified repo-wide, including the fleet test
//     fixtures and cmd/fleet-example), which is what makes this a bounded
//     limitation rather than a silent hole.
//   - No full 2020-12 semantics: no allOf/anyOf/oneOf/not, no numeric bounds
//     (minimum, multipleOf), no string bounds (minLength, pattern, format), no
//     array bounds (minItems, uniqueItems), and no conditional applicators.
//
// The guarantee is therefore one-directional, which is the part worth being
// precise about: a reported violation is a real violation, but silence is not
// proof of conformance against a schema richer than the subset above.
//
// If Breeze ever validates externally authored OpenAPI documents, or scalar
// starts emitting $ref for nested structs, the input class has changed and this
// decision should be revisited in favour of the library.
func Validate(span fleet.Span, caller string, op scalar.Operation, now int64) []Violation {
	var out []Violation
	if len(span.RequestPayload) > 0 && op.RequestBody != nil {
		if schema := mediaSchema(op.RequestBody.Content); schema != nil {
			out = append(out, validatePayload(span, caller, "request", span.RequestPayload, schema, now)...)
		}
	}
	if len(span.ResponsePayload) > 0 {
		resp, ok := responseFor(op, span.Status)
		if ok {
			if schema := mediaSchema(resp.Content); schema != nil {
				out = append(out, validatePayload(span, caller, "response", span.ResponsePayload, schema, now)...)
			}
		}
	}
	return out
}

func mediaSchema(content map[string]scalar.MediaType) *scalar.Schema {
	if mt, ok := content["application/json"]; ok {
		return mt.Schema
	}
	for _, mt := range content {
		return mt.Schema
	}
	return nil
}

func responseFor(op scalar.Operation, status int) (scalar.Response, bool) {
	if r, ok := op.Responses[strconv.Itoa(status)]; ok {
		return r, true
	}
	if r, ok := op.Responses[strconv.Itoa(status/100)+"XX"]; ok {
		return r, true
	}
	r, ok := op.Responses["default"]
	return r, ok
}

func validatePayload(span fleet.Span, caller, direction string, raw json.RawMessage, schema *scalar.Schema, now int64) []Violation {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return []Violation{makeViolation(span, caller, direction, "", "type", schema.Type, "invalid JSON", "error", now)}
	}
	var out []Violation
	walkSchema(span, caller, direction, "", value, schema, now, &out)
	return out
}

// maxViolationsPerPayload bounds what one payload can report. A body with thousands of
// unknown fields would otherwise produce thousands of violations — each one built,
// deduplicated and stored — from a single request.
const maxViolationsPerPayload = 25

// maxViolationText bounds the expected/observed strings of a violation, which can
// otherwise be as large as an enum list or an offending value.
const maxViolationText = 128

func walkSchema(span fleet.Span, caller, direction, path string, value any, schema *scalar.Schema, now int64, out *[]Violation) {
	if schema == nil || len(*out) >= maxViolationsPerPayload {
		return
	}
	if !typeMatches(schema.Type, value) {
		*out = append(*out, makeViolation(span, caller, direction, path, "type", schema.Type, observedType(value), "error", now))
		return
	}
	if len(schema.Enum) > 0 {
		found := false
		for _, candidate := range schema.Enum {
			if enumEqual(candidate, value) {
				found = true
				break
			}
		}
		if !found {
			*out = append(*out, makeViolation(span, caller, direction, path, "enum", fmt.Sprint(schema.Enum), fmt.Sprint(value), "error", now))
		}
	}
	switch typed := value.(type) {
	case map[string]any:
		for _, required := range schema.Required {
			if _, ok := typed[required]; !ok {
				*out = append(*out, makeViolation(span, caller, direction, pointer(path, required), "required", "present", "missing", "error", now))
			}
		}
		for key, child := range typed {
			if len(*out) >= maxViolationsPerPayload {
				return
			}
			childSchema, known := schema.Properties[key]
			if !known {
				severity := "warning"
				if schema.AdditionalProperties != nil && !*schema.AdditionalProperties {
					severity = "error"
				}
				*out = append(*out, makeViolation(span, caller, direction, pointer(path, key), "additionalProperties", "declared property", "unknown field", severity, now))
				continue
			}
			walkSchema(span, caller, direction, pointer(path, key), child, childSchema, now, out)
		}
	case []any:
		if schema.Items == nil {
			return // nothing to check the elements against; skip building their paths
		}
		for i, child := range typed {
			if len(*out) >= maxViolationsPerPayload {
				return
			}
			walkSchema(span, caller, direction, pointer(path, strconv.Itoa(i)), child, schema.Items, now, out)
		}
	}
}

// enumEqual reports whether value is one of the schema's enumerated candidates.
//
// Numbers are compared as numbers: a payload carrying 1.0 (which many encoders write
// for a whole float) is the enumerated value 1, and the previous comparison of their
// printed forms reported it as a violation. Strings compare directly, without the
// formatting round trip that this check, run on every enum field of every validated
// span, used to pay twice per candidate.
func enumEqual(candidate, value any) bool {
	if n, ok := value.(json.Number); ok {
		if vf, err := strconv.ParseFloat(string(n), 64); err == nil {
			if cf, ok := asFloat(candidate); ok {
				return cf == vf
			}
		}
	}
	if vs, ok := value.(string); ok {
		if cs, ok := candidate.(string); ok {
			return cs == vs
		}
	}
	return fmt.Sprint(candidate) == fmt.Sprint(value)
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := strconv.ParseFloat(string(n), 64)
		return f, err == nil
	}
	return 0, false
}

func typeMatches(expected string, v any) bool {
	if expected == "" {
		return true
	}
	switch expected {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		if _, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
			return true
		}
		// 1.0 and 1e3 are integers as far as JSON Schema is concerned, and encoders
		// that write floats for whole numbers produce them routinely.
		f, err := strconv.ParseFloat(n.String(), 64)
		return err == nil && f == math.Trunc(f) && math.Abs(f) < 1<<53
	case "null":
		return v == nil
	}
	return true
}

func observedType(v any) string {
	switch v.(type) {
	case map[string]any:
		return "object"
	case []any:
		return "array"
	case string:
		return "string"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	case nil:
		return "null"
	}
	return fmt.Sprintf("%T", v)
}

// pointerEscaper is built once: a strings.Replacer allocates its lookup tables, and
// pointer runs for every key of every object in every validated payload.
var pointerEscaper = strings.NewReplacer("~", "~0", "/", "~1")

func pointer(base, key string) string {
	if strings.ContainsAny(key, "~/") {
		key = pointerEscaper.Replace(key)
	}
	return base + "/" + key
}

func makeViolation(s fleet.Span, caller, direction, path, rule, expected, observed, severity string, now int64) Violation {
	return Violation{TraceID: s.TraceID, SpanID: s.SpanID, Caller: caller, Callee: s.Service, Route: s.Route, Direction: direction, Path: path, Rule: rule, Expected: clipText(expected), Observed: clipText(observed), Severity: severity, Timestamp: now}
}

// clipText shortens s to maxViolationText bytes on a rune boundary.
func clipText(s string) string {
	if len(s) <= maxViolationText {
		return s
	}
	cut := maxViolationText
	for i := 0; i < 3 && cut > 0 && s[cut]&0xC0 == 0x80; i++ {
		cut--
	}
	return s[:cut] + "…"
}
