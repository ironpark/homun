// Package valfmt formats arbitrary Go values concisely and deterministically for
// counterexample reports, action descriptions, and observation summaries.
package valfmt

import (
	"cmp"
	"encoding"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxDepth           = 8
	maxCollectionElems = 64
)

var (
	byteSliceType = reflect.TypeFor[[]byte]()
	timeType      = reflect.TypeFor[time.Time]()
)

// Format renders v as a readable, deterministic string matching homun's drawn-value formatting
// while preventing stack overflows on cyclic containers/pointers, recovering from panicking
// String/Error methods, and avoiding raw heap pointer address leaks.
func Format(v any) string {
	if v == nil {
		return "<nil>"
	}
	return formatReflect(reflect.ValueOf(v), 0)
}

func safeCallString(fn func() string) (out string, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			out = fmt.Sprintf("<panic: %v>", r)
		}
	}()
	return fn(), false
}

func formatReflect(rv reflect.Value, depth int) string {
	if !rv.IsValid() {
		return "<nil>"
	}

	kind := rv.Kind()

	// Unwrap interfaces first.
	if kind == reflect.Interface {
		if rv.IsNil() {
			return "<nil>"
		}
		return formatReflect(rv.Elem(), depth)
	}

	// Handle nil pointers before interface assertions (typed-nil pointers can panic in String/Error).
	if kind == reflect.Pointer && rv.IsNil() {
		return fmt.Sprintf("(%s)(nil)", rv.Type().String())
	}

	// Interface-based formatting for exported / interfaceable values.
	if rv.CanInterface() {
		v := rv.Interface()

		if rv.Type() == timeType {
			return v.(time.Time).Format(time.RFC3339Nano)
		}
		if rv.Type() == byteSliceType {
			b := v.([]byte)
			if b == nil {
				return "[]byte(nil)"
			}
			if utf8.Valid(b) {
				return fmt.Sprintf("[]byte(%q)", string(b))
			}
			return fmt.Sprintf("%#v", b)
		}
		if errVal, ok := v.(error); ok {
			msg, panicked := safeCallString(errVal.Error)
			if panicked {
				return fmt.Sprintf("error(%s)", msg)
			}
			return fmt.Sprintf("error(%q)", msg)
		}
		if kind == reflect.Pointer {
			if s, ok := v.(fmt.Stringer); ok {
				str, _ := safeCallString(s.String)
				return fmt.Sprintf("%s (%s)", str, rv.Type().String())
			}
		} else {
			// Format readable encoding.TextMarshaler values (netip.Addr, netip.Prefix, uuid.UUID, etc.)
			// even when represented as opaque structs so internal pointer addresses never leak.
			if _, isText := v.(encoding.TextMarshaler); isText {
				if s, ok := v.(fmt.Stringer); ok {
					str, _ := safeCallString(s.String)
					return fmt.Sprintf("%s (%s)", str, rv.Type().String())
				}
			}
			// Format non-struct fmt.Stringer types (time.Duration, named enums, etc.) cleanly.
			if kind != reflect.Struct {
				if s, ok := v.(fmt.Stringer); ok {
					str, _ := safeCallString(s.String)
					return fmt.Sprintf("%s (%s)", str, rv.Type().String())
				}
			}
		}
	}

	switch kind {
	case reflect.Pointer:
		if depth >= maxDepth {
			return fmt.Sprintf("(%s)(...)", rv.Type().String())
		}
		return "&" + formatReflect(rv.Elem(), depth+1)

	case reflect.Func:
		return "<func>"

	case reflect.Chan:
		return "<chan>"

	case reflect.UnsafePointer:
		return "<unsafe.Pointer>"

	case reflect.Bool:
		return strconv.FormatBool(rv.Bool())

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(rv.Int(), 10)

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(rv.Uint(), 10)

	case reflect.Float32:
		return strconv.FormatFloat(rv.Float(), 'g', -1, 32)

	case reflect.Float64:
		return strconv.FormatFloat(rv.Float(), 'g', -1, 64)

	case reflect.Complex64:
		return strconv.FormatComplex(rv.Complex(), 'g', -1, 64)

	case reflect.Complex128:
		return strconv.FormatComplex(rv.Complex(), 'g', -1, 128)

	case reflect.String:
		return strconv.Quote(rv.String())

	case reflect.Slice:
		if rv.IsNil() {
			return fmt.Sprintf("%s(nil)", rv.Type().String())
		}
		if depth >= maxDepth {
			return fmt.Sprintf("%s{...}", rv.Type().String())
		}
		return formatSequence(rv, depth)

	case reflect.Array:
		if depth >= maxDepth {
			return fmt.Sprintf("%s{...}", rv.Type().String())
		}
		return formatSequence(rv, depth)

	case reflect.Map:
		if rv.IsNil() {
			return fmt.Sprintf("%s(nil)", rv.Type().String())
		}
		if depth >= maxDepth {
			return fmt.Sprintf("%s{...}", rv.Type().String())
		}
		return formatMap(rv, depth)

	case reflect.Struct:
		if depth >= maxDepth {
			return fmt.Sprintf("%s{...}", rv.Type().String())
		}
		return formatStruct(rv, depth)

	default:
		if rv.CanInterface() {
			return fmt.Sprintf("%#v", rv.Interface())
		}
		return fmt.Sprintf("<%s>", rv.Type().String())
	}
}

func formatSequence(rv reflect.Value, depth int) string {
	var b strings.Builder
	b.WriteString(rv.Type().String())
	b.WriteByte('{')
	n := rv.Len()
	limit := min(n, maxCollectionElems)
	for i := range limit {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(formatReflect(rv.Index(i), depth+1))
	}
	if n > limit {
		b.WriteString(", ...")
	}
	b.WriteByte('}')
	return b.String()
}

type mapEntry struct {
	k string
	v string
}

func formatMap(rv reflect.Value, depth int) string {
	entries := make([]mapEntry, 0, rv.Len())
	iter := rv.MapRange()
	for iter.Next() {
		entries = append(entries, mapEntry{
			k: formatReflect(iter.Key(), depth+1),
			v: formatReflect(iter.Value(), depth+1),
		})
	}
	slices.SortFunc(entries, func(a, b mapEntry) int {
		if c := cmp.Compare(a.k, b.k); c != 0 {
			return c
		}
		return cmp.Compare(a.v, b.v)
	})
	var b strings.Builder
	b.WriteString(rv.Type().String())
	b.WriteByte('{')
	limit := min(len(entries), maxCollectionElems)
	for i := range limit {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(entries[i].k)
		b.WriteByte(':')
		b.WriteString(entries[i].v)
	}
	if len(entries) > limit {
		b.WriteString(", ...")
	}
	b.WriteByte('}')
	return b.String()
}

func formatStruct(rv reflect.Value, depth int) string {
	rt := rv.Type()
	var b strings.Builder
	b.WriteString(rt.String())
	b.WriteByte('{')
	for i := range rt.NumField() {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(rt.Field(i).Name)
		b.WriteByte(':')
		b.WriteString(formatReflect(rv.Field(i), depth+1))
	}
	b.WriteByte('}')
	return b.String()
}
