// Package valfmt formats arbitrary Go values concisely and deterministically for
// counterexample reports, action descriptions, and observation summaries.
package valfmt

import (
	"encoding"
	"fmt"
	"reflect"
	"time"
	"unicode/utf8"
)

const maxPointerDepth = 8

// Format renders v as a readable, deterministic string matching homun's drawn-value formatting
// while safely formatting functions and channels without leaking pointer addresses.
func Format(v any) string {
	return formatDepth(v, 0)
}

func formatDepth(v any, depth int) string {
	if v == nil {
		return "<nil>"
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return fmt.Sprintf("(%T)(nil)", v)
		}
		if s, ok := v.(fmt.Stringer); ok {
			return fmt.Sprintf("%s (%T)", s.String(), v)
		}
		if depth >= maxPointerDepth {
			return fmt.Sprintf("(%T)(...)", v)
		}
		return fmt.Sprintf("&%s", formatDepth(rv.Elem().Interface(), depth+1))
	}
	if tm, ok := v.(time.Time); ok {
		return tm.Format(time.RFC3339Nano)
	}
	if b, ok := v.([]byte); ok {
		if b == nil {
			return "[]byte(nil)"
		}
		if utf8.Valid(b) {
			return fmt.Sprintf("[]byte(%q)", string(b))
		}
		return fmt.Sprintf("%#v", b)
	}
	// Format readable encoding.TextMarshaler values (netip.Addr, netip.Prefix, uuid.UUID, etc.)
	// even when represented as opaque structs so internal pointer addresses never leak into reports.
	if _, isText := v.(encoding.TextMarshaler); isText {
		if s, ok := v.(fmt.Stringer); ok {
			return fmt.Sprintf("%s (%T)", s.String(), v)
		}
	}
	// Format non-struct fmt.Stringer types (time.Duration, named enums, etc.) cleanly.
	if s, ok := v.(fmt.Stringer); ok && rv.Kind() != reflect.Struct {
		return fmt.Sprintf("%s (%T)", s.String(), v)
	}
	switch rv.Kind() {
	case reflect.Func:
		return "<func>"
	case reflect.Chan:
		return "<chan>"
	}
	return fmt.Sprintf("%#v", v)
}
