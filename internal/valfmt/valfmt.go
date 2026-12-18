// Package valfmt formats arbitrary Go values concisely and deterministically for
// counterexample reports, action descriptions, and observation summaries.
package valfmt

import (
	"cmp"
	"encoding"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"
)

const (
	maxDepth           = 8
	maxCollectionElems = 64
	maxTotalNodes      = 256
	maxOutputBytes     = 8192
)

var (
	byteSliceType     = reflect.TypeFor[[]byte]()
	timeType          = reflect.TypeFor[time.Time]()
	durationType      = reflect.TypeFor[time.Duration]()
	netipAddrType     = reflect.TypeFor[netip.Addr]()
	netipAddrPortType = reflect.TypeFor[netip.AddrPort]()
	netipPrefixType   = reflect.TypeFor[netip.Prefix]()
	uuidType          = reflect.TypeFor[uuid.UUID]()
)

func isWellKnownStdlibType(t reflect.Type) bool {
	switch t {
	case timeType, durationType, netipAddrType, netipAddrPortType, netipPrefixType, uuidType:
		return true
	default:
		return false
	}
}

// readWellKnownStdlib safely extracts an immutable stdlib value even from an unexported
// struct field (when addressable or primitive/array-backed), without ever invoking arbitrary
// user methods on unexported types.
func readWellKnownStdlib(rv reflect.Value) (any, bool) {
	if !rv.IsValid() || !isWellKnownStdlibType(rv.Type()) {
		return nil, false
	}
	if rv.CanInterface() {
		return rv.Interface(), true
	}
	switch rv.Type() {
	case durationType:
		return time.Duration(rv.Int()), true
	case uuidType:
		var u uuid.UUID
		for i := range len(u) {
			u[i] = byte(rv.Index(i).Uint())
		}
		return u, true
	case timeType, netipAddrType, netipAddrPortType, netipPrefixType:
		if rv.CanAddr() {
			return reflect.NewAt(rv.Type(), rv.Addr().UnsafePointer()).Elem().Interface(), true
		}
	}
	return nil, false
}

func makeAddressableCopy(rv reflect.Value) reflect.Value {
	if rv.CanAddr() || !rv.CanInterface() {
		return rv
	}
	cp := reflect.New(rv.Type()).Elem()
	cp.Set(rv)
	return cp
}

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
	return formatValueScoped(rv, false)
}

func formatValueScoped(rv reflect.Value, unexported bool) string {
	if !rv.IsValid() {
		return "<nil>"
	}
	st := &fmtState{
		active: make(map[visitKey]bool),
	}
	return st.format(rv, 0, unexported)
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

func (st *fmtState) format(rv reflect.Value, depth int, unexported bool) string {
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
		return st.format(rv.Elem(), depth, unexported)
	}

	// Handle nil pointers before interface assertions (typed-nil pointers can panic in String/Error).
	if kind == reflect.Pointer && rv.IsNil() {
		return st.charge(fmt.Sprintf("(%s)(nil)", rv.Type().String()))
	}

	// Handle well-known immutable stdlib value types even inside unexported struct/interface/map fields
	// so netip.AddrPort, netip.Addr, netip.Prefix, time.Time, time.Duration, and uuid.UUID
	// never dump internal uint128 / unique.Handle / wall-clock fields.
	if wv, ok := readWellKnownStdlib(rv); ok {
		if tm, isTime := wv.(time.Time); isTime {
			return st.charge(tm.Format(time.RFC3339Nano))
		}
		if s, isStr := wv.(fmt.Stringer); isStr {
			str, _ := safeCallString(s.String)
			return st.charge(fmt.Sprintf("%s (%s)", str, rv.Type().String()))
		}
	}

	// Format []byte uniformly even inside unexported struct fields without invoking user methods,
	// keeping output strictly bounded under maxOutputBytes and trimming UTF-8 on rune boundaries.
	if rv.Type() == byteSliceType {
		return st.charge(formatByteSlice(rv.Bytes()))
	}

	// Interface-based formatting for exported / interfaceable values ONLY (never invoke arbitrary
	// user String/Error/TextMarshaler methods on values reached through an unexported struct field).
	if !unexported && rv.CanInterface() {
		v := rv.Interface()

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
		return st.charge("&") + st.format(rv.Elem(), depth+1, unexported)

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
		return st.formatSequence(rv, depth, unexported)

	case reflect.Array:
		if depth >= maxDepth {
			return st.charge(fmt.Sprintf("%s{...}", rv.Type().String()))
		}
		return st.formatSequence(rv, depth, unexported)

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
		return st.formatMap(rv, depth, unexported)

	case reflect.Struct:
		if depth >= maxDepth {
			return st.charge(fmt.Sprintf("%s{...}", rv.Type().String()))
		}
		return st.formatStruct(rv, depth, unexported)

	default:
		return st.charge(fmt.Sprintf("<%s>", rv.Type().String()))
	}
}

func (st *fmtState) formatSequence(rv reflect.Value, depth int, unexported bool) string {
	if rv.Kind() == reflect.Array {
		rv = makeAddressableCopy(rv)
	}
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
		b.WriteString(st.format(rv.Index(i), depth+1, unexported))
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

func formatByteSlice(b []byte) string {
	if b == nil {
		return "[]byte(nil)"
	}
	origLen := len(b)
	const maxBytes = maxOutputBytes / 2
	if origLen > maxBytes {
		n := maxBytes
		for n > 0 && !utf8.RuneStart(b[n]) {
			n--
		}
		if n == 0 {
			n = maxBytes
		}
		if utf8.Valid(b[:n]) {
			return fmt.Sprintf("[]byte(%s...)", quoteCapped(string(b[:n])))
		}
		return fmt.Sprintf("[]byte{..., len=%d}", origLen)
	}
	if utf8.Valid(b) {
		return fmt.Sprintf("[]byte(%s)", quoteCapped(string(b)))
	}
	if origLen <= maxCollectionElems {
		return fmt.Sprintf("%#v", b)
	}
	return fmt.Sprintf("[]byte{..., len=%d}", origLen)
}

type mapKeyEntry struct {
	keyStr string
	valStr string
	hasVal bool
	keyVal reflect.Value
	valVal reflect.Value
}

func (st *fmtState) formatMap(rv reflect.Value, depth int, unexported bool) string {
	const maxSortScan = maxCollectionElems * 2
	total := rv.Len()
	if total > maxSortScan {
		return st.charge(fmt.Sprintf("%s{len=%d, ...}", rv.Type().String(), total))
	}
	// Format keys inside a dedicated bounded scratch state (sharing st.active for cycle safety)
	// so wide compound-key maps cannot exhaust st's main budget during randomized MapRange order.
	// Check budget AFTER each key as well so whether we fall back to {len=N, ...} never depends
	// on whether a large key happened to be visited last by MapRange.
	keySt := &fmtState{active: st.active}
	keys := make([]mapKeyEntry, 0, total)
	iter := rv.MapRange()
	for iter.Next() {
		k := iter.Key()
		v := iter.Value()
		keyStr := keySt.format(k, depth+1, unexported)
		if keySt.budgetExceeded() {
			return st.charge(fmt.Sprintf("%s{len=%d, ...}", rv.Type().String(), total))
		}
		keys = append(keys, mapKeyEntry{
			keyStr: keyStr,
			keyVal: k,
			valVal: v,
		})
	}
	// When multiple distinct keys format to the same keyStr (e.g. *int pointers with equal
	// dereferenced values, or NaN float keys), include formatted value strings as a deterministic tie-breaker.
	keyCounts := make(map[string]int, len(keys))
	for _, ke := range keys {
		keyCounts[ke.keyStr]++
	}
	// Use a dedicated bounded scratch state (sharing st.active for cycle safety) for tie-break
	// sorting so wide colliding maps do not exhaust the main output budget before emitting entries.
	// Check budget AFTER each tie-break value and fall back to {len=N, ...} if exhausted so
	// colliding entries can never be emitted in randomized MapRange order.
	var tieSt *fmtState
	for i := range keys {
		if keyCounts[keys[i].keyStr] > 1 {
			if tieSt == nil {
				tieSt = &fmtState{active: st.active}
			}
			keys[i].valStr = tieSt.format(keys[i].valVal, depth+1, unexported)
			if tieSt.budgetExceeded() {
				return st.charge(fmt.Sprintf("%s{len=%d, ...}", rv.Type().String(), total))
			}
			keys[i].hasVal = true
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
	truncated := len(keys) > limit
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
		st.nodes++
		b.WriteString(st.charge(keys[i].keyStr))
		b.WriteByte(':')
		st.bytes++
		if keys[i].hasVal {
			st.nodes++
			b.WriteString(st.charge(keys[i].valStr))
		} else {
			b.WriteString(st.format(keys[i].valVal, depth+1, unexported))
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

func (st *fmtState) formatStruct(rv reflect.Value, depth int, unexported bool) string {
	rv = makeAddressableCopy(rv)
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
		sf := rt.Field(i)
		name := sf.Name
		b.WriteString(name)
		b.WriteByte(':')
		st.bytes += len(name) + 1
		fv := rv.Field(i)
		fieldUnexported := unexported || !sf.IsExported()
		if fieldUnexported && !fv.CanInterface() && fv.CanAddr() {
			// Obtain a readable view strictly for traversing containers (interface/map/struct)
			// to reach well-known stdlib value types; fieldUnexported=true guarantees arbitrary
			// user String/Error/TextMarshaler methods are NEVER invoked on unexported fields.
			fv = reflect.NewAt(fv.Type(), fv.Addr().UnsafePointer()).Elem()
		}
		b.WriteString(st.format(fv, depth+1, fieldUnexported))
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
