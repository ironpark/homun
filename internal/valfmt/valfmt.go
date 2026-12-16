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
	maxTotalNodes      = 256
	maxOutputBytes     = 8192
)

var (
	byteSliceType = reflect.TypeFor[[]byte]()
	timeType      = reflect.TypeFor[time.Time]()
)

type visitKey struct {
	typ    reflect.Type
	ptr    uintptr
	length int
}

type fmtState struct {
	active map[visitKey]bool
	nodes  int
	bytes  int
}

func (st *fmtState) budgetExceeded() bool {
	return st.nodes >= maxTotalNodes || st.bytes >= maxOutputBytes
}

func (st *fmtState) charge(s string) string {
	st.bytes += len(s)
	return s
}

// Format renders v as a readable, deterministic string matching homun's drawn-value formatting
// while breaking cycles on the active recursion path, enforcing node/output budgets against
// exponential DAG blowups, recovering from panicking String/Error methods without leaking
// heap addresses, and avoiding raw pointer address leaks.
func Format(v any) string {
	if v == nil {
		return "<nil>"
	}
	st := &fmtState{
		active: make(map[visitKey]bool),
	}
	return st.format(reflect.ValueOf(v), 0)
}

func safeCallString(fn func() string) (out string, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			// Report only the panic type (never %v) so panicking with a pointer or cyclic
			// container cannot leak heap addresses or re-enter formatting recursively.
			out = fmt.Sprintf("<panic: %T>", r)
		}
	}()
	return fn(), false
}

func (st *fmtState) format(rv reflect.Value, depth int) string {
	if !rv.IsValid() {
		return st.charge("<nil>")
	}
	if st.budgetExceeded() {
		return "..."
	}
	st.nodes++

	kind := rv.Kind()

	// Unwrap interfaces first.
	if kind == reflect.Interface {
		if rv.IsNil() {
			return st.charge("<nil>")
		}
		return st.format(rv.Elem(), depth)
	}

	// Handle nil pointers before interface assertions (typed-nil pointers can panic in String/Error).
	if kind == reflect.Pointer && rv.IsNil() {
		return st.charge(fmt.Sprintf("(%s)(nil)", rv.Type().String()))
	}

	// Interface-based formatting for exported / interfaceable values.
	if rv.CanInterface() {
		v := rv.Interface()

		if rv.Type() == timeType {
			return st.charge(v.(time.Time).Format(time.RFC3339Nano))
		}
		if rv.Type() == byteSliceType {
			b := v.([]byte)
			if b == nil {
				return st.charge("[]byte(nil)")
			}
			if len(b) > maxOutputBytes/2 {
				b = b[:maxOutputBytes/2]
				if utf8.Valid(b) {
					return st.charge(fmt.Sprintf("[]byte(%q...)", string(b)))
				}
				return st.charge(fmt.Sprintf("[]byte{..., len=%d}", rv.Len()))
			}
			if utf8.Valid(b) {
				return st.charge(fmt.Sprintf("[]byte(%q)", string(b)))
			}
			return st.charge(fmt.Sprintf("%#v", b))
		}
		if errVal, ok := v.(error); ok {
			msg, panicked := safeCallString(errVal.Error)
			if panicked {
				return st.charge(fmt.Sprintf("error(%s)", msg))
			}
			return st.charge(fmt.Sprintf("error(%q)", msg))
		}
		if kind == reflect.Pointer {
			if s, ok := v.(fmt.Stringer); ok {
				str, _ := safeCallString(s.String)
				return st.charge(fmt.Sprintf("%s (%s)", str, rv.Type().String()))
			}
		} else {
			// Format readable encoding.TextMarshaler values (netip.Addr, netip.Prefix, uuid.UUID, etc.)
			// even when represented as opaque structs so internal pointer addresses never leak.
			if _, isText := v.(encoding.TextMarshaler); isText {
				if s, ok := v.(fmt.Stringer); ok {
					str, _ := safeCallString(s.String)
					return st.charge(fmt.Sprintf("%s (%s)", str, rv.Type().String()))
				}
			}
			// Format non-struct fmt.Stringer types (time.Duration, named enums, etc.) cleanly.
			if kind != reflect.Struct {
				if s, ok := v.(fmt.Stringer); ok {
					str, _ := safeCallString(s.String)
					return st.charge(fmt.Sprintf("%s (%s)", str, rv.Type().String()))
				}
			}
		}
	}

	switch kind {
	case reflect.Pointer:
		key := visitKey{typ: rv.Type(), ptr: rv.Pointer()}
		if st.active[key] {
			return st.charge(fmt.Sprintf("(%s)(<cycle>)", rv.Type().String()))
		}
		if depth >= maxDepth {
			return st.charge(fmt.Sprintf("(%s)(...)", rv.Type().String()))
		}
		st.active[key] = true
		defer delete(st.active, key)
		return st.charge("&") + st.format(rv.Elem(), depth+1)

	case reflect.Func:
		return st.charge("<func>")

	case reflect.Chan:
		return st.charge("<chan>")

	case reflect.UnsafePointer:
		return st.charge("<unsafe.Pointer>")

	case reflect.Bool:
		return st.charge(strconv.FormatBool(rv.Bool()))

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return st.charge(strconv.FormatInt(rv.Int(), 10))

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return st.charge(strconv.FormatUint(rv.Uint(), 10))

	case reflect.Float32:
		return st.charge(strconv.FormatFloat(rv.Float(), 'g', -1, 32))

	case reflect.Float64:
		return st.charge(strconv.FormatFloat(rv.Float(), 'g', -1, 64))

	case reflect.Complex64:
		return st.charge(strconv.FormatComplex(rv.Complex(), 'g', -1, 64))

	case reflect.Complex128:
		return st.charge(strconv.FormatComplex(rv.Complex(), 'g', -1, 128))

	case reflect.String:
		s := rv.String()
		if len(s) > maxOutputBytes/2 {
			return st.charge(strconv.Quote(s[:maxOutputBytes/2]) + "...")
		}
		return st.charge(strconv.Quote(s))

	case reflect.Slice:
		if rv.IsNil() {
			return st.charge(fmt.Sprintf("%s(nil)", rv.Type().String()))
		}
		if rv.Len() > 0 {
			key := visitKey{typ: rv.Type(), ptr: rv.Pointer(), length: rv.Len()}
			if st.active[key] {
				return st.charge(fmt.Sprintf("%s(<cycle>)", rv.Type().String()))
			}
			if depth >= maxDepth {
				return st.charge(fmt.Sprintf("%s{...}", rv.Type().String()))
			}
			st.active[key] = true
			defer delete(st.active, key)
		} else if depth >= maxDepth {
			return st.charge(fmt.Sprintf("%s{...}", rv.Type().String()))
		}
		return st.formatSequence(rv, depth)

	case reflect.Array:
		if depth >= maxDepth {
			return st.charge(fmt.Sprintf("%s{...}", rv.Type().String()))
		}
		return st.formatSequence(rv, depth)

	case reflect.Map:
		if rv.IsNil() {
			return st.charge(fmt.Sprintf("%s(nil)", rv.Type().String()))
		}
		key := visitKey{typ: rv.Type(), ptr: rv.Pointer()}
		if st.active[key] {
			return st.charge(fmt.Sprintf("%s(<cycle>)", rv.Type().String()))
		}
		if depth >= maxDepth {
			return st.charge(fmt.Sprintf("%s{...}", rv.Type().String()))
		}
		st.active[key] = true
		defer delete(st.active, key)
		return st.formatMap(rv, depth)

	case reflect.Struct:
		if depth >= maxDepth {
			return st.charge(fmt.Sprintf("%s{...}", rv.Type().String()))
		}
		return st.formatStruct(rv, depth)

	default:
		return st.charge(fmt.Sprintf("<%s>", rv.Type().String()))
	}
}

func (st *fmtState) formatSequence(rv reflect.Value, depth int) string {
	var b strings.Builder
	b.WriteString(rv.Type().String())
	b.WriteByte('{')
	st.bytes += b.Len()
	n := rv.Len()
	limit := min(n, maxCollectionElems)
	truncated := n > limit
	for i := range limit {
		if st.budgetExceeded() {
			truncated = true
			break
		}
		if i > 0 {
			b.WriteString(", ")
			st.bytes += 2
		}
		b.WriteString(st.format(rv.Index(i), depth+1))
	}
	if truncated {
		if b.Len() > len(rv.Type().String())+1 {
			b.WriteString(", ...")
		} else {
			b.WriteString("...")
		}
		st.bytes += 5
	}
	b.WriteByte('}')
	st.bytes++
	return b.String()
}

type mapKeyEntry struct {
	keyStr string
	keyVal reflect.Value
}

func (st *fmtState) formatMap(rv reflect.Value, depth int) string {
	const maxSortScan = maxCollectionElems * 2
	total := rv.Len()
	scanLimit := min(total, maxSortScan)
	keys := make([]mapKeyEntry, 0, scanLimit)
	iter := rv.MapRange()
	extra := total > scanLimit
	for iter.Next() {
		if len(keys) >= scanLimit || st.budgetExceeded() {
			extra = true
			break
		}
		k := iter.Key()
		keys = append(keys, mapKeyEntry{
			keyStr: st.format(k, depth+1),
			keyVal: k,
		})
	}
	slices.SortFunc(keys, func(a, b mapKeyEntry) int {
		return cmp.Compare(a.keyStr, b.keyStr)
	})

	var b strings.Builder
	b.WriteString(rv.Type().String())
	b.WriteByte('{')
	st.bytes += b.Len()
	limit := min(len(keys), maxCollectionElems)
	truncated := extra || len(keys) > limit
	wroteAny := false
	for i := range limit {
		if st.budgetExceeded() {
			truncated = true
			break
		}
		if wroteAny {
			b.WriteString(", ")
			st.bytes += 2
		}
		b.WriteString(keys[i].keyStr)
		b.WriteByte(':')
		st.bytes++
		b.WriteString(st.format(rv.MapIndex(keys[i].keyVal), depth+1))
		wroteAny = true
	}
	if truncated {
		if wroteAny {
			b.WriteString(", ...")
		} else {
			b.WriteString("...")
		}
		st.bytes += 5
	}
	b.WriteByte('}')
	st.bytes++
	return b.String()
}

func (st *fmtState) formatStruct(rv reflect.Value, depth int) string {
	rt := rv.Type()
	var b strings.Builder
	b.WriteString(rt.String())
	b.WriteByte('{')
	st.bytes += b.Len()
	truncated := false
	wroteAny := false
	for i := range rt.NumField() {
		if st.budgetExceeded() {
			truncated = true
			break
		}
		if wroteAny {
			b.WriteString(", ")
			st.bytes += 2
		}
		name := rt.Field(i).Name
		b.WriteString(name)
		b.WriteByte(':')
		st.bytes += len(name) + 1
		b.WriteString(st.format(rv.Field(i), depth+1))
		wroteAny = true
	}
	if truncated {
		if wroteAny {
			b.WriteString(", ...")
		} else {
			b.WriteString("...")
		}
		st.bytes += 5
	}
	b.WriteByte('}')
	st.bytes++
	return b.String()
}
