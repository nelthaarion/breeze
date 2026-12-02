package observability

import (
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nelthaarion/breeze/v2/diag"
)

// maxPayloadChars bounds the rendered payload string. Event payloads are
// arbitrary application structs; without a cap, one fat event could fill
// the ring buffer on its own.
const maxPayloadChars = 512

// describePayload renders an event payload to a short, safe string.
//
// # Why this is not json.Marshal
//
// Marshalling would serialise every exported field, including the ones
// named "Password" or "Token", straight into a buffer the dashboard
// renders. This walks the struct field by field instead and redacts any
// field whose *name* looks sensitive, so a credential never reaches the
// ring buffer in the first place.
//
// Reflection here is deliberate and safe: it runs only when payload
// capture is explicitly enabled, and only once per dispatch — never on
// the default hot path.
func describePayload(v any) string {
	if v == nil {
		return ""
	}
	var sb strings.Builder
	writeValue(&sb, reflect.ValueOf(v), 0, 0)
	s := sb.String()
	if len(s) > maxPayloadChars {
		return truncateUTF8(s, maxPayloadChars) + "…"
	}
	return s
}

// truncateUTF8 shortens s to at most n bytes without cutting a multi-byte
// character in half. Slicing at a byte offset produced invalid UTF-8 whenever the
// cut fell inside a character, which the JSON encoder then replaced with U+FFFD
// in the middle of a payload the dashboard was about to render.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// maxDepth bounds recursion so a self-referential structure cannot
// produce an unbounded string.
const maxDepth = 3

// maxHops bounds a chain of pointers and interfaces. They cost no depth — a *T is
// rendered as the T — so depth alone cannot stop a chain that never reaches a
// struct: p := new(any); *p = p is a pointer to an interface holding itself, and
// before this limit rendering it recursed until the goroutine's stack ran out,
// which Go does not let a program recover from.
const maxHops = 8

var (
	timeType     = reflect.TypeOf(time.Time{})
	durationType = reflect.TypeOf(time.Duration(0))
)

// writeValue renders one value, redacting sensitive struct fields.
func writeValue(sb *strings.Builder, v reflect.Value, depth, hops int) {
	if depth > maxDepth {
		sb.WriteString("…")
		return
	}
	if !v.IsValid() {
		sb.WriteString("<nil>")
		return
	}

	// Two standard types that read badly through the generic walk: a time.Time has
	// only unexported fields and rendered as "Time{}", and a time.Duration is an
	// int64 and rendered as a count of nanoseconds nobody can read. Both are
	// rendered from their type, never by calling a method on a value the
	// application defined.
	switch v.Type() {
	case timeType:
		if v.CanInterface() {
			if t, ok := v.Interface().(time.Time); ok {
				sb.WriteString(t.UTC().Format(time.RFC3339))
				return
			}
		}
	case durationType:
		sb.WriteString(diag.HumanDuration(time.Duration(v.Int())))
		return
	}

	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			sb.WriteString("<nil>")
			return
		}
		if hops >= maxHops {
			sb.WriteString("…")
			return
		}
		writeValue(sb, v.Elem(), depth, hops+1)

	case reflect.Struct:
		t := v.Type()
		sb.WriteString(t.Name())
		sb.WriteByte('{')
		first := true
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if f.PkgPath != "" {
				continue // unexported
			}
			if !first {
				sb.WriteString(", ")
			}
			first = false
			sb.WriteString(f.Name)
			sb.WriteByte(':')
			if IsSensitive(f.Name) {
				sb.WriteString(maskedValue)
				continue
			}
			writeValue(sb, v.Field(i), depth+1, 0)
		}
		sb.WriteByte('}')

	case reflect.Slice, reflect.Array:
		// Length only: the contents of a large slice are rarely useful in
		// a live stream and can be arbitrarily big.
		sb.WriteString("[")
		sb.WriteString(strconv.Itoa(v.Len()))
		sb.WriteString(" items]")

	case reflect.Map:
		sb.WriteString("{")
		sb.WriteString(strconv.Itoa(v.Len()))
		sb.WriteString(" keys}")

	case reflect.String:
		s := v.String()
		if len(s) > 64 {
			s = truncateUTF8(s, 64) + "…"
		}
		sb.WriteString(strconv.Quote(s))

	case reflect.Bool:
		sb.WriteString(strconv.FormatBool(v.Bool()))

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		sb.WriteString(strconv.FormatInt(v.Int(), 10))

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		sb.WriteString(strconv.FormatUint(v.Uint(), 10))

	case reflect.Float32, reflect.Float64:
		sb.WriteString(strconv.FormatFloat(v.Float(), 'g', -1, 64))

	default:
		fmt.Fprintf(sb, "%v", v.Interface())
	}
}
