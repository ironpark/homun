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
	return formatValue(reflect.ValueOf(v))
}

func formatValue(rv reflect.Value) string {
	if !rv.IsValid() {
		return "<nil>"
	}
	st := &fmtState{
		active: make(map[visitKey]bool),
	}
	return st.format(rv, 0)
}

func truncateUTF8(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	// Trim at a valid UTF-8 boundary when possible.
	n := limit
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	if n == 0 {
		n = limit
	}
	return s[:n] + "..."
}

func truncateUserString(s string) string {
	return truncateUTF8(s, maxOutputBytes/2)
}

func quoteCapped(s string) string {
	q := strconv.Quote(truncateUserString(s))
	if len(q) <= maxOutputBytes/2 {
		return q
	}
	return truncateUTF8(q, maxOutputBytes/2)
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
	return truncateUserString(fn()), false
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
			return st.charge(fmt.Sprintf("error(%s)", quoteCapped(msg)))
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
		return st.charge(quoteCapped(rv.String()))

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
	valStr string
	hasVal bool
	keyVal reflect.Value
}

func (st *fmtState) formatMap(rv reflect.Value, depth int) string {
	const maxSortScan = maxCollectionElems * 2
	total := rv.Len()
	if total > maxSortScan {
		return st.charge(fmt.Sprintf("%s{len=%d, ...}", rv.Type().String(), total))
	}
	keys := make([]mapKeyEntry, 0, total)
	iter := rv.MapRange()
	extra := false
	for iter.Next() {
		if st.budgetExceeded() {
			extra = true
			break
		}
		k := iter.Key()
		keys = append(keys, mapKeyEntry{
			keyStr: st.format(k, depth+1),
			keyVal: k,
		})
	}
	// When multiple distinct keys format to the same keyStr (e.g. *int pointers with equal
	// dereferenced values), include formatted value strings as a deterministic tie-breaker.
	keyCounts := make(map[string]int, len(keys))
	for _, ke := range keys {
		keyCounts[ke.keyStr]++
	}
	// Use a dedicated bounded scratch state (sharing st.active for cycle safety) for tie-break
	// sorting so wide colliding maps do not exhaust the main output budget before emitting entries.
	var tieSt *fmtState
	tieExhausted := false
	for i := range keys {
		if keyCounts[keys[i].keyStr] > 1 {
			if tieSt == nil {
				tieSt = &fmtState{active: st.active}
			}
			if tieSt.budgetExceeded() {
				tieExhausted = true
				break
			}
			keys[i].valStr = tieSt.format(rv.MapIndex(keys[i].keyVal), depth+1)
			keys[i].hasVal = true
		}
	}
	if tieExhausted {
		// Drop partial tie-break strings so sort order never depends on MapRange order.
		for i := range keys {
			keys[i].valStr = ""
			keys[i].hasVal = false
		}
	}
	slices.SortFunc(keys, func(a, b mapKeyEntry) int {
		if d := cmp.Compare(a.keyStr, b.keyStr); d != 0 {
			return d
		}
		return cmp.Compare(a.valStr, b.valStr)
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
		if keys[i].hasVal {
			st.nodes++
			b.WriteString(st.charge(keys[i].valStr))
		} else {
			b.WriteString(st.format(rv.MapIndex(keys[i].keyVal), depth+1))
		}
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
