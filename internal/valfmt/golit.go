package valfmt

import (
	"cmp"
	"fmt"
	"math"
	"net/netip"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"
)

type goLitState struct {
	localPkg string
	active   map[visitKey]bool
	nodes    int
	bytes    int
	exact    bool
}

func (st *goLitState) budgetExceeded() bool {
	return st.nodes >= maxTotalNodes || st.bytes >= maxOutputBytes
}

func (st *goLitState) charge(s string) string {
	st.bytes += len(s)
	return s
}

// GoLiteral formats v as a syntactically valid, compilable Go expression suitable for
// standalone reproducer tests (e.g. `homun replay -emit-go`).
//
// Invariants:
//   - Always returns a syntactically valid, typed Go expression even when exact == false
//     (never emits bare `...`, comment-only placeholders, or untyped `nil` for `x := ...`).
//   - Cycle-safe, node/depth/output-budget-bounded, panic-recovering, and free of raw
//     0x... heap pointer addresses.
//   - Strips localPkg + "." prefixes, module directory prefixes inside generic type
//     arguments `[...]`, and Go unified-IR vargen suffixes (`·N`) while preserving struct tags.
func GoLiteral(v any, localPkg string) (lit string, exact bool) {
	if v == nil {
		return "any(nil)", true
	}
	rv := reflect.ValueOf(v)
	if !rv.IsValid() {
		return "any(nil)", true
	}
	st := &goLitState{
		localPkg: strings.TrimSpace(localPkg),
		active:   make(map[visitKey]bool),
		exact:    true,
	}
	defer func() {
		if r := recover(); r != nil {
			lit = fmt.Sprintf("any(nil) /* panic: %T */", r)
			exact = false
		}
	}()
	lit = st.format(rv, 0)
	return lit, st.exact
}

func (st *goLitState) typeName(rt reflect.Type) string {
	return formatGoTypeName(rt, st.localPkg)
}

func formatGoTypeName(rt reflect.Type, localPkg string) string {
	if rt == nil {
		return "any"
	}
	if rt == byteSliceType {
		return "[]byte"
	}
	return sanitizeGoTypeString(rt.String(), localPkg)
}

// sanitizeGoTypeString strips full import paths inside generic type arguments
// (e.g. "pkg.Box[github.com/a/b/c.Item]" -> "pkg.Box[c.Item]"), strips Go unified-IR
// vargen suffixes ("item·1" -> "item"), removes localPkg + "." qualifiers, and leaves
// quoted struct tags intact even when they contain '/'.
func sanitizeGoTypeString(s, localPkg string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		ch := s[i]
		// Copy quoted struct tag strings verbatim (respecting backslash escapes).
		if ch == '"' {
			b.WriteByte(ch)
			i++
			for i < len(s) {
				c := s[i]
				b.WriteByte(c)
				i++
				if c == '\\' && i < len(s) {
					b.WriteByte(s[i])
					i++
					continue
				}
				if c == '"' {
					break
				}
			}
			continue
		}
		if isTypeDelim(ch) {
			b.WriteByte(ch)
			i++
			continue
		}
		start := i
		for i < len(s) && s[i] != '"' && !isTypeDelim(s[i]) {
			i++
		}
		tok := s[start:i]
		if slash := strings.LastIndexByte(tok, '/'); slash >= 0 {
			tok = tok[slash+1:]
		}
		tok = stripVargenSuffix(tok)
		if localPkg != "" {
			tok = strings.TrimPrefix(tok, localPkg+".")
		}
		b.WriteString(tok)
	}
	return b.String()
}

func isTypeDelim(c byte) bool {
	switch c {
	case '[', ']', '*', ',', ' ', '{', '}', ';', '(', ')':
		return true
	default:
		return false
	}
}

func stripVargenSuffix(tok string) string {
	// Go unified IR appends U+00B7 ('·') + digits for function-local defined types inside generics.
	if idx := strings.Index(tok, "\u00b7"); idx >= 0 {
		return tok[:idx]
	}
	return tok
}

func isNamedBasicType(rt reflect.Type) bool {
	return rt.PkgPath() != ""
}

func typedNilExpr(typeName string) string {
	if typeName == "interface {}" || typeName == "any" {
		return "any(nil)"
	}
	return fmt.Sprintf("(%s)(nil)", typeName)
}

func (st *goLitState) zeroExpr(rt reflect.Type, reason string) string {
	st.exact = false
	comment := fmt.Sprintf(" /* %s */", strings.ReplaceAll(reason, "*/", "* /"))
	switch rt.Kind() {
	case reflect.Bool:
		if isNamedBasicType(rt) {
			return st.charge(fmt.Sprintf("%s(false)%s", st.typeName(rt), comment))
		}
		return st.charge("false" + comment)
	case reflect.String:
		if isNamedBasicType(rt) {
			return st.charge(fmt.Sprintf(`%s("")%s`, st.typeName(rt), comment))
		}
		return st.charge(`""` + comment)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		if isNamedBasicType(rt) || rt.Kind() != reflect.Int {
			return st.charge(fmt.Sprintf("%s(0)%s", st.typeName(rt), comment))
		}
		return st.charge("0" + comment)
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice, reflect.UnsafePointer:
		return st.charge(typedNilExpr(st.typeName(rt)) + comment)
	case reflect.Struct, reflect.Array:
		return st.charge(st.typeName(rt) + "{}" + comment)
	default:
		return st.charge("any(nil)" + comment)
	}
}

func formatFloatExpr(f float64, bitSize int) string {
	switch {
	case math.IsNaN(f):
		return "math.NaN()"
	case math.IsInf(f, 1):
		return "math.Inf(1)"
	case math.IsInf(f, -1):
		return "math.Inf(-1)"
	case f == 0 && math.Signbit(f):
		return "math.Copysign(0, -1)"
	default:
		return strconv.FormatFloat(f, 'g', -1, bitSize)
	}
}

func (st *goLitState) quoteGoStringLiteral(s string) string {
	const maxQuotedBytes = maxOutputBytes / 2
	prefix := s
	if len(prefix) > maxQuotedBytes {
		st.exact = false
		cut := maxQuotedBytes
		for cut > 0 && !utf8.RuneStart(prefix[cut]) {
			cut--
		}
		prefix = prefix[:cut]
	} else if q := strconv.Quote(prefix); len(q) <= maxQuotedBytes {
		return q
	}
	st.exact = false
	if len(prefix) == 0 {
		return fmt.Sprintf(`"" /* +%d bytes omitted */`, len(s))
	}
	// Binary search the longest valid UTF-8 prefix of prefix whose strconv.Quote fits in maxQuotedBytes.
	lo, hi := 0, len(prefix)-1
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		n := mid
		for n > lo && n < len(prefix) && !utf8.RuneStart(prefix[n]) {
			n--
		}
		if n == lo && mid < len(prefix) {
			// Advance past a single multi-byte rune only if it still fits.
			_, sz := utf8.DecodeRuneInString(prefix[lo:])
			if lo+sz <= hi && len(strconv.Quote(prefix[:lo+sz])) <= maxQuotedBytes {
				lo += sz
				continue
			}
			break
		}
		if len(strconv.Quote(prefix[:n])) <= maxQuotedBytes {
			lo = n
		} else {
			hi = n - 1
		}
	}
	return fmt.Sprintf("%s /* +%d bytes omitted */", strconv.Quote(prefix[:lo]), len(s)-lo)
}

func (st *goLitState) format(rv reflect.Value, depth int) string {
	if !rv.IsValid() {
		return st.charge("any(nil)")
	}
	rt := rv.Type()
	if st.budgetExceeded() || depth > maxDepth {
		return st.zeroExpr(rt, "truncated")
	}
	st.nodes++

	kind := rv.Kind()
	if kind == reflect.Interface {
		if rv.IsNil() {
			return st.charge(typedNilExpr(st.typeName(rt)))
		}
		return st.format(rv.Elem(), depth)
	}

	if wv, ok := readWellKnownStdlib(rv); ok {
		if s, handled := st.formatWellKnown(wv); handled {
			return st.charge(s)
		}
	}

	switch kind {
	case reflect.Bool:
		val := strconv.FormatBool(rv.Bool())
		if isNamedBasicType(rt) {
			return st.charge(fmt.Sprintf("%s(%s)", st.typeName(rt), val))
		}
		return st.charge(val)

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		val := strconv.FormatInt(rv.Int(), 10)
		if isNamedBasicType(rt) || kind != reflect.Int {
			return st.charge(fmt.Sprintf("%s(%s)", st.typeName(rt), val))
		}
		return st.charge(val)

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		val := strconv.FormatUint(rv.Uint(), 10)
		return st.charge(fmt.Sprintf("%s(%s)", st.typeName(rt), val))

	case reflect.Float32, reflect.Float64:
		bitSize := 64
		if kind == reflect.Float32 {
			bitSize = 32
		}
		expr := formatFloatExpr(rv.Float(), bitSize)
		if isNamedBasicType(rt) || kind == reflect.Float32 {
			return st.charge(fmt.Sprintf("%s(%s)", st.typeName(rt), expr))
		}
		return st.charge(expr)

	case reflect.Complex64, reflect.Complex128:
		c := rv.Complex()
		bitSize := 64
		if kind == reflect.Complex64 {
			bitSize = 32
		}
		re := formatFloatExpr(real(c), bitSize)
		im := formatFloatExpr(imag(c), bitSize)
		expr := fmt.Sprintf("complex(%s, %s)", re, im)
		if isNamedBasicType(rt) || kind == reflect.Complex64 {
			return st.charge(fmt.Sprintf("%s(%s)", st.typeName(rt), expr))
		}
		return st.charge(expr)

	case reflect.String:
		q := st.quoteGoStringLiteral(rv.String())
		if isNamedBasicType(rt) {
			return st.charge(fmt.Sprintf("%s(%s)", st.typeName(rt), q))
		}
		return st.charge(q)

	case reflect.Pointer:
		if rv.IsNil() {
			return st.charge(typedNilExpr(st.typeName(rt)))
		}
		vk := visitKey{typ: rt, ptr: rv.Pointer()}
		if st.active[vk] {
			return st.zeroExpr(rt, "cycle")
		}
		st.active[vk] = true
		defer delete(st.active, vk)

		elem := rv.Elem()
		elemType := elem.Type()
		if st.budgetExceeded() || depth+1 > maxDepth {
			st.exact = false
			return st.charge(fmt.Sprintf("new(%s) /* truncated */", st.typeName(elemType)))
		}
		switch elem.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Chan, reflect.Func, reflect.UnsafePointer:
			if elem.IsNil() {
				return st.charge(fmt.Sprintf("new(%s)", st.typeName(elemType)))
			}
		case reflect.Interface:
			if elem.IsNil() {
				return st.charge(fmt.Sprintf("new(%s)", st.typeName(elemType)))
			}
			inner := st.format(elem, depth+1)
			return st.charge(fmt.Sprintf("new(%s(%s))", st.typeName(elemType), inner))
		}

		inner := st.format(elem, depth+1)
		// Only take `&` of an actual composite literal ending with `}` (not conversions
		// like `[]byte("hi")`, stdlib constructors like `time.Date(...)`, or typed nils).
		switch elem.Kind() {
		case reflect.Struct, reflect.Array, reflect.Slice, reflect.Map:
			if !isWellKnownStdlibType(elemType) && strings.HasSuffix(strings.TrimSpace(inner), "}") {
				return st.charge("&" + inner)
			}
		}
		return st.charge(fmt.Sprintf("new(%s)", inner))

	case reflect.Slice:
		if rv.IsNil() {
			return st.charge(typedNilExpr(st.typeName(rt)))
		}
		n := rv.Len()
		typeName := st.typeName(rt)
		if rt.Elem().Kind() == reflect.Uint8 && rt.Elem().PkgPath() == "" {
			return st.formatByteSlice(rv, typeName)
		}
		if n == 0 {
			return st.charge(typeName + "{}")
		}
		vk := visitKey{typ: rt, ptr: rv.Pointer(), length: n}
		if st.active[vk] {
			return st.zeroExpr(rt, "cycle")
		}
		st.active[vk] = true
		defer delete(st.active, vk)

		return st.formatSeqLiteral(rv, typeName, depth)

	case reflect.Array:
		typeName := st.typeName(rt)
		if rt.Elem().Kind() == reflect.Uint8 && rt.Elem().PkgPath() == "" {
			return st.formatByteArray(rv, typeName)
		}
		if rv.IsZero() {
			return st.charge(typeName + "{}")
		}
		return st.formatSeqLiteral(rv, typeName, depth)

	case reflect.Map:
		if rv.IsNil() {
			return st.charge(typedNilExpr(st.typeName(rt)))
		}
		typeName := st.typeName(rt)
		if rv.Len() == 0 {
			return st.charge(typeName + "{}")
		}
		vk := visitKey{typ: rt, ptr: rv.Pointer()}
		if st.active[vk] {
			return st.zeroExpr(rt, "cycle")
		}
		st.active[vk] = true
		defer delete(st.active, vk)

		type mapKV struct {
			kStr string
			vStr string
		}
		const maxSortScan = maxCollectionElems * 2
		total := rv.Len()
		if total > maxSortScan {
			st.exact = false
			return st.charge(fmt.Sprintf("%s{/* +%d entries omitted */}", typeName, total))
		}
		type keyedVal struct {
			sortKey string
			sortVal string
			k       reflect.Value
			v       reflect.Value
		}
		sortedKeys := make([]keyedVal, 0, total)
		iter := rv.MapRange()
		for iter.Next() {
			k := iter.Key()
			v := iter.Value()
			sortedKeys = append(sortedKeys, keyedVal{
				sortKey: formatValue(k),
				k:       k,
				v:       v,
			})
		}
		// Tie-break colliding formatted keys (e.g. distinct pointers or NaN floats) by value.
		keyCounts := make(map[string]int, len(sortedKeys))
		for _, kv := range sortedKeys {
			keyCounts[kv.sortKey]++
		}
		for i := range sortedKeys {
			if keyCounts[sortedKeys[i].sortKey] > 1 {
				sortedKeys[i].sortVal = formatValue(sortedKeys[i].v)
			}
		}
		slices.SortFunc(sortedKeys, func(a, b keyedVal) int {
			if d := cmp.Compare(a.sortKey, b.sortKey); d != 0 {
				return d
			}
			return cmp.Compare(a.sortVal, b.sortVal)
		})

		entries := make([]mapKV, 0, min(len(sortedKeys), maxCollectionElems))
		limit := min(len(sortedKeys), maxCollectionElems)
		for i := range limit {
			if st.budgetExceeded() {
				limit = i
				break
			}
			kLit := st.format(sortedKeys[i].k, depth+1)
			vLit := st.format(sortedKeys[i].v, depth+1)
			entries = append(entries, mapKV{kStr: kLit, vStr: vLit})
		}
		var b strings.Builder
		b.WriteString(typeName)
		b.WriteByte('{')
		for i, e := range entries {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(e.kStr)
			b.WriteString(": ")
			b.WriteString(e.vStr)
		}
		if limit < len(sortedKeys) {
			st.exact = false
			if len(entries) > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "/* +%d entries omitted */", len(sortedKeys)-limit)
		}
		b.WriteByte('}')
		return st.charge(b.String())

	case reflect.Struct:
		typeName := st.typeName(rt)
		var b strings.Builder
		b.WriteString(typeName)
		b.WriteByte('{')
		written := 0
		omittedUnexported := 0
		omittedBudget := 0
		for i := range rt.NumField() {
			sf := rt.Field(i)
			fv := rv.Field(i)
			if !sf.IsExported() {
				if !fv.IsZero() {
					omittedUnexported++
				}
				continue
			}
			if fv.IsZero() {
				continue
			}
			if st.budgetExceeded() {
				omittedBudget = rt.NumField() - i
				break
			}
			if written > 0 {
				b.WriteString(", ")
			}
			b.WriteString(sf.Name)
			b.WriteString(": ")
			b.WriteString(st.format(fv, depth+1))
			written++
		}
		if omittedUnexported > 0 {
			st.exact = false
			if written > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "/* %d unexported field(s) omitted */", omittedUnexported)
		}
		if omittedBudget > 0 {
			st.exact = false
			if written > 0 || omittedUnexported > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "/* +%d field(s) omitted */", omittedBudget)
		}
		b.WriteByte('}')
		return st.charge(b.String())

	default:
		return st.zeroExpr(rt, "unrepresentable "+rt.Kind().String())
	}
}

func (st *goLitState) formatWellKnown(wv any) (string, bool) {
	switch v := wv.(type) {
	case time.Duration:
		return fmt.Sprintf("time.Duration(%d)", int64(v)), true
	case time.Time:
		name, off := v.Zone()
		if v.IsZero() && off == 0 {
			return "time.Time{}", true
		}
		locExpr := "time.UTC"
		if off != 0 || (name != "" && name != "UTC") {
			locExpr = fmt.Sprintf("time.FixedZone(%q, %d)", name, off)
		}
		return fmt.Sprintf("time.Date(%d, time.Month(%d), %d, %d, %d, %d, %d, %s)",
			v.Year(), int(v.Month()), v.Day(), v.Hour(), v.Minute(), v.Second(), v.Nanosecond(), locExpr), true
	case netip.Addr:
		if !v.IsValid() {
			return "netip.Addr{}", true
		}
		return fmt.Sprintf("netip.MustParseAddr(%q)", v.String()), true
	case netip.AddrPort:
		if !v.IsValid() {
			return "netip.AddrPort{}", true
		}
		return fmt.Sprintf("netip.MustParseAddrPort(%q)", v.String()), true
	case netip.Prefix:
		if !v.IsValid() {
			return "netip.Prefix{}", true
		}
		return fmt.Sprintf("netip.MustParsePrefix(%q)", v.String()), true
	case uuid.UUID:
		if v == (uuid.UUID{}) {
			return "uuid.UUID{}", true
		}
		return fmt.Sprintf("uuid.MustParse(%q)", v.String()), true
	default:
		return "", false
	}
}

func (st *goLitState) formatByteSlice(rv reflect.Value, typeName string) string {
	if rv.Type() == byteSliceType {
		typeName = "[]byte"
	}
	n := rv.Len()
	if n == 0 {
		return st.charge(typeName + "{}")
	}
	limit := min(n, maxCollectionElems)
	raw := make([]byte, limit)
	for i := range limit {
		raw[i] = byte(rv.Index(i).Uint())
	}
	if limit == n && n <= 64 && isPrintableASCII(raw) {
		return st.charge(fmt.Sprintf("%s(%s)", typeName, strconv.Quote(string(raw))))
	}
	var b strings.Builder
	b.WriteString(typeName)
	b.WriteByte('{')
	for i, bt := range raw {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "0x%02x", bt)
	}
	if limit < n {
		st.exact = false
		fmt.Fprintf(&b, ", /* +%d bytes omitted */", n-limit)
	}
	b.WriteByte('}')
	return st.charge(b.String())
}

func (st *goLitState) formatByteArray(rv reflect.Value, typeName string) string {
	n := rv.Len()
	if rv.IsZero() {
		return st.charge(typeName + "{}")
	}
	limit := min(n, maxCollectionElems)
	var b strings.Builder
	b.WriteString(typeName)
	b.WriteByte('{')
	for i := range limit {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "0x%02x", byte(rv.Index(i).Uint()))
	}
	if limit < n {
		st.exact = false
		fmt.Fprintf(&b, ", /* +%d bytes omitted */", n-limit)
	}
	b.WriteByte('}')
	return st.charge(b.String())
}

func (st *goLitState) formatSeqLiteral(rv reflect.Value, typeName string, depth int) string {
	n := rv.Len()
	limit := min(n, maxCollectionElems)
	var b strings.Builder
	b.WriteString(typeName)
	b.WriteByte('{')
	written := 0
	for i := range limit {
		if st.budgetExceeded() {
			limit = i
			break
		}
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(st.format(rv.Index(i), depth+1))
		written++
	}
	if limit < n {
		st.exact = false
		if written > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "/* +%d elements omitted */", n-limit)
	}
	b.WriteByte('}')
	return st.charge(b.String())
}

func isPrintableASCII(b []byte) bool {
	for _, c := range b {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}
