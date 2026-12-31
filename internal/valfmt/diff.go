package valfmt

import (
	"cmp"
	"encoding"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"
)

const (
	maxDiffDepth   = 8
	maxDiffLines   = 16
	maxDiffNodes   = 4096
	maxDiffMapKeys = 128
	maxDiffBytes   = 8192
)

type diffVisitKey struct {
	typ     reflect.Type
	refPtr  uintptr
	candPtr uintptr
	refLen  int
	candLen int
}

type diffState struct {
	active    map[diffVisitKey]bool
	lines     []string
	nodes     int
	maxNodes  int
	bytes     int
	truncated bool
}

func (st *diffState) nodeLimit() int {
	if st.maxNodes > 0 {
		return st.maxNodes
	}
	return maxDiffNodes
}

// Diff computes a concise, deterministic, path-level structural diff between ref and cand.
//
// It returns "" when both values are structurally equal or when both are top-level atomic
// leaves (primitives, strings, []byte, time.Time, error, etc.) where printing ref and cand
// side-by-side is already clear. Maps exceeding maxDiffMapKeys entries emit a deterministic
// summary line instead of sampling a random key subset.
//
// Diff obeys the same safety invariants as Format: active-path cycle detection, bounded
// depth/nodes/lines/bytes, panic-safe leaf comparison and formatting, and zero raw pointer
// address leaks.
func Diff(ref, cand any) (out string) {
	defer func() {
		if recover() != nil {
			out = ""
		}
	}()
	if ref == nil && cand == nil {
		return ""
	}
	r := reflect.ValueOf(ref)
	c := reflect.ValueOf(cand)
	if !r.IsValid() || !c.IsValid() {
		return ""
	}
	// Do not emit a redundant pathless diff for top-level atomic leaves, nil pointers, or differing top-level types.
	if r.Type() != c.Type() || isAtomicLeaf(r) || isAtomicLeaf(c) {
		return ""
	}
	if r.Kind() == reflect.Pointer && (r.IsNil() || c.IsNil()) {
		return ""
	}

	st := &diffState{
		active: make(map[diffVisitKey]bool),
	}
	st.diff("", r, c, 0, false)
	if len(st.lines) == 0 {
		return ""
	}
	var b strings.Builder
	for i, line := range st.lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	if st.truncated {
		b.WriteString("\n... (more differences omitted)")
	}
	return b.String()
}

func (st *diffState) addLine(line string) {
	if len(st.lines) >= maxDiffLines || (len(st.lines) > 0 && st.bytes+len(line) > maxDiffBytes) {
		st.truncated = true
		return
	}
	if len(line) > maxDiffBytes {
		line = truncateUTF8(line, maxDiffBytes)
		st.truncated = true
	}
	st.bytes += len(line)
	st.lines = append(st.lines, line)
}

func (st *diffState) limitReached() bool {
	if len(st.lines) >= maxDiffLines || st.nodes >= st.nodeLimit() || st.bytes >= maxDiffBytes {
		st.truncated = true
		return true
	}
	return false
}

func pathLabel(path string) string {
	if path == "" {
		return "<root>"
	}
	return path
}

func joinField(path, field string) string {
	if path == "" {
		return "." + field
	}
	return path + "." + field
}

func joinIndex(path string, idx int) string {
	return fmt.Sprintf("%s[%d]", path, idx)
}

func joinMapKey(path, keyStr string) string {
	return fmt.Sprintf("%s[%s]", path, keyStr)
}

func isAtomicLeaf(rv reflect.Value) bool {
	return isAtomicLeafScoped(rv, false)
}

func isAtomicLeafScoped(rv reflect.Value, unexported bool) bool {
	if !rv.IsValid() {
		return true
	}
	kind := rv.Kind()
	switch kind {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128,
		reflect.String,
		reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return true
	}
	if isWellKnownStdlibType(rv.Type()) || rv.Type() == byteSliceType {
		return true
	}
	if !unexported && rv.CanInterface() {
		if kind == reflect.Pointer && rv.IsNil() {
			return false
		}
		v := rv.Interface()
		if _, isErr := v.(error); isErr {
			return true
		}
		if kind == reflect.Struct {
			if _, isText := v.(encoding.TextMarshaler); isText {
				return true
			}
		}
	}
	return false
}

func (st *diffState) diff(path string, r, c reflect.Value, depth int, unexported bool) {
	if st.limitReached() {
		return
	}
	st.nodes++

	if !r.IsValid() && !c.IsValid() {
		return
	}
	if !r.IsValid() || !c.IsValid() {
		st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), formatValueScoped(r, unexported), formatValueScoped(c, unexported)))
		return
	}

	// Unwrap interfaces.
	if r.Kind() == reflect.Interface || c.Kind() == reflect.Interface {
		rNil := r.Kind() == reflect.Interface && r.IsNil()
		cNil := c.Kind() == reflect.Interface && c.IsNil()
		if rNil && cNil {
			return
		}
		if rNil || cNil {
			st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), formatValueScoped(r, unexported), formatValueScoped(c, unexported)))
			return
		}
		if r.Kind() == reflect.Interface {
			r = r.Elem()
		}
		if c.Kind() == reflect.Interface {
			c = c.Elem()
		}
	}

	if r.Type() != c.Type() {
		st.addLine(fmt.Sprintf("%s: type %s != %s (%s != %s)",
			pathLabel(path), r.Type().String(), c.Type().String(), formatValueScoped(r, unexported), formatValueScoped(c, unexported)))
		return
	}

	// Special atomic types (time.Time, []byte, error, well-known stdlib, encoding.TextMarshaler structs).
	if r.Type() == timeType {
		if rv, rok := readWellKnownStdlib(r); rok {
			if cv, cok := readWellKnownStdlib(c); cok {
				rt := rv.(time.Time)
				ct := cv.(time.Time)
				rs := formatValueScoped(r, unexported)
				cs := formatValueScoped(c, unexported)
				if !rt.Equal(ct) || rs != cs {
					st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), rs, cs))
				}
				return
			}
		}
	}
	if r.Type() == byteSliceType {
		rb := r.Bytes()
		cb := c.Bytes()
		if (rb == nil) != (cb == nil) || !slices.Equal(rb, cb) {
			st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), formatValueScoped(r, unexported), formatValueScoped(c, unexported)))
		}
		return
	}
	if isAtomicLeafScoped(r, unexported) || isAtomicLeafScoped(c, unexported) {
		if !atomicEqualScoped(r, c, unexported) {
			st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), formatValueScoped(r, unexported), formatValueScoped(c, unexported)))
		}
		return
	}

	if depth >= maxDiffDepth {
		rs := formatValueScoped(r, unexported)
		cs := formatValueScoped(c, unexported)
		if rs != cs {
			st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), rs, cs))
		}
		return
	}

	switch r.Kind() {
	case reflect.Pointer:
		if r.IsNil() && c.IsNil() {
			return
		}
		if r.IsNil() || c.IsNil() {
			st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), formatValueScoped(r, unexported), formatValueScoped(c, unexported)))
			return
		}
		if r.Pointer() == c.Pointer() {
			return
		}
		key := diffVisitKey{typ: r.Type(), refPtr: r.Pointer(), candPtr: c.Pointer()}
		if st.active[key] {
			return
		}
		st.active[key] = true
		defer delete(st.active, key)
		st.diff(path, r.Elem(), c.Elem(), depth+1, unexported)

	case reflect.Struct:
		r = makeAddressableCopy(r)
		c = makeAddressableCopy(c)
		rt := r.Type()
		for i := range rt.NumField() {
			if st.limitReached() {
				return
			}
			f := rt.Field(i)
			rf := r.Field(i)
			cf := c.Field(i)
			fieldUnexported := unexported || !f.IsExported()
			if fieldUnexported {
				if !rf.CanInterface() && rf.CanAddr() {
					rf = reflect.NewAt(rf.Type(), rf.Addr().UnsafePointer()).Elem()
				}
				if !cf.CanInterface() && cf.CanAddr() {
					cf = reflect.NewAt(cf.Type(), cf.Addr().UnsafePointer()).Elem()
				}
			}
			st.diff(joinField(path, f.Name), rf, cf, depth+1, fieldUnexported)
		}

	case reflect.Slice:
		if r.IsNil() != c.IsNil() {
			st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), formatValueScoped(r, unexported), formatValueScoped(c, unexported)))
			return
		}
		rLen, cLen := r.Len(), c.Len()
		if rLen > 0 && cLen > 0 {
			if rLen == cLen && r.Pointer() == c.Pointer() {
				return
			}
			key := diffVisitKey{typ: r.Type(), refPtr: r.Pointer(), candPtr: c.Pointer(), refLen: rLen, candLen: cLen}
			if st.active[key] {
				return
			}
			st.active[key] = true
			defer delete(st.active, key)
		}
		st.diffSequence(path, r, c, depth, unexported)

	case reflect.Array:
		r = makeAddressableCopy(r)
		c = makeAddressableCopy(c)
		st.diffSequence(path, r, c, depth, unexported)

	case reflect.Map:
		if r.IsNil() != c.IsNil() {
			st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), formatValueScoped(r, unexported), formatValueScoped(c, unexported)))
			return
		}
		if r.IsNil() && c.IsNil() {
			return
		}
		if r.Pointer() == c.Pointer() {
			return
		}
		key := diffVisitKey{typ: r.Type(), refPtr: r.Pointer(), candPtr: c.Pointer()}
		if st.active[key] {
			return
		}
		st.active[key] = true
		defer delete(st.active, key)
		st.diffMap(path, r, c, depth, unexported)

	default:
		rs := formatValueScoped(r, unexported)
		cs := formatValueScoped(c, unexported)
		if rs != cs {
			st.addLine(fmt.Sprintf("%s: %s != %s", pathLabel(path), rs, cs))
		}
	}
}

func (st *diffState) diffSequence(path string, r, c reflect.Value, depth int, unexported bool) {
	rLen, cLen := r.Len(), c.Len()
	if rLen != cLen {
		st.addLine(fmt.Sprintf("%s: len %d != %d", pathLabel(path), rLen, cLen))
	}
	common := min(rLen, cLen)
	for i := range common {
		if st.limitReached() {
			return
		}
		st.diff(joinIndex(path, i), r.Index(i), c.Index(i), depth+1, unexported)
	}
	if rLen > common {
		for i := common; i < rLen; i++ {
			if st.limitReached() {
				return
			}
			st.addLine(fmt.Sprintf("%s: %s != <missing>", joinIndex(path, i), formatValueScoped(r.Index(i), unexported)))
		}
	} else if cLen > common {
		for i := common; i < cLen; i++ {
			if st.limitReached() {
				return
			}
			st.addLine(fmt.Sprintf("%s: <missing> != %s", joinIndex(path, i), formatValueScoped(c.Index(i), unexported)))
		}
	}
}

type diffMapKey struct {
	keyStr     string
	keyTypeStr string
	rValStr    string
	cValStr    string
	rVal       reflect.Value
	cVal       reflect.Value
	inRef      bool
	inCand     bool
}

func (st *diffState) diffMap(path string, r, c reflect.Value, depth int, unexported bool) {
	if r.Len() > maxDiffMapKeys || c.Len() > maxDiffMapKeys {
		// For equal-length large maps within the node budget, verify whether all entries
		// match before emitting an omission summary so identical large maps stay silent.
		if r.Len() == c.Len() && r.Len() <= maxDiffNodes && st.largeMapsEqual(r, c, depth, unexported) {
			return
		}
		st.addLine(fmt.Sprintf("%s: map diff omitted (len %d vs %d exceeds %d-key limit)",
			pathLabel(path), r.Len(), c.Len(), maxDiffMapKeys))
		return
	}

	entries := make([]diffMapKey, 0, r.Len()+c.Len())

	rIter := r.MapRange()
	for rIter.Next() {
		k := rIter.Key()
		cv := c.MapIndex(k)
		inCand := cv.IsValid()
		keyType := k.Type().String()
		if k.Kind() == reflect.Interface && !k.IsNil() {
			keyType = k.Elem().Type().String()
		}
		entries = append(entries, diffMapKey{
			keyStr:     formatValueScoped(k, unexported),
			keyTypeStr: keyType,
			rVal:       rIter.Value(),
			cVal:       cv,
			inRef:      true,
			inCand:     inCand,
		})
	}

	cIter := c.MapRange()
	for cIter.Next() {
		k := cIter.Key()
		if r.MapIndex(k).IsValid() {
			continue
		}
		keyType := k.Type().String()
		if k.Kind() == reflect.Interface && !k.IsNil() {
			keyType = k.Elem().Type().String()
		}
		entries = append(entries, diffMapKey{
			keyStr:     formatValueScoped(k, unexported),
			keyTypeStr: keyType,
			cVal:       cIter.Value(),
			inCand:     true,
		})
	}

	// Detect colliding formatted keys (e.g., distinct pointer keys formatting identically or
	// interface keys with different concrete types) so tie-breaking is completely deterministic.
	keyCounts := make(map[string]int, len(entries))
	for _, e := range entries {
		keyCounts[e.keyStr]++
	}
	for i := range entries {
		if keyCounts[entries[i].keyStr] > 1 {
			if entries[i].inRef {
				entries[i].rValStr = formatValueScoped(entries[i].rVal, unexported)
			}
			if entries[i].inCand {
				entries[i].cValStr = formatValueScoped(entries[i].cVal, unexported)
			}
		}
	}

	slices.SortFunc(entries, func(a, b diffMapKey) int {
		if d := cmp.Compare(a.keyStr, b.keyStr); d != 0 {
			return d
		}
		if d := cmp.Compare(a.keyTypeStr, b.keyTypeStr); d != 0 {
			return d
		}
		if a.inRef != b.inRef {
			if a.inRef {
				return -1
			}
			return 1
		}
		if a.inCand != b.inCand {
			if a.inCand {
				return -1
			}
			return 1
		}
		if d := cmp.Compare(a.rValStr, b.rValStr); d != 0 {
			return d
		}
		return cmp.Compare(a.cValStr, b.cValStr)
	})

	for i := 0; i < len(entries); {
		if st.limitReached() {
			return
		}
		// Detect a contiguous tie-group where distinct keys format identically AND their
		// truncated value strings also tie (e.g. *int pointer keys pointing to [96]int arrays
		// sharing the same first 64 elements). Compute bounded sub-diffs for the group and
		// sort them deterministically before emitting into st's global line budget.
		j := i + 1
		if entries[i].inRef && entries[i].inCand {
			for j < len(entries) &&
				entries[j].inRef && entries[j].inCand &&
				entries[j].keyStr == entries[i].keyStr &&
				entries[j].keyTypeStr == entries[i].keyTypeStr &&
				entries[j].rValStr == entries[i].rValStr &&
				entries[j].cValStr == entries[i].cValStr {
				j++
			}
		}
		if j-i > 1 {
			kp := joinMapKey(path, entries[i].keyStr)
			remaining := st.nodeLimit() - st.nodes
			if remaining <= 0 {
				st.truncated = true
				return
			}
			perSubLimit := max(1, remaining/(j-i))
			type subResult struct {
				lines     []string
				joined    string
				truncated bool
			}
			results := make([]subResult, 0, j-i)
			totalSubNodes := 0
			for k := i; k < j; k++ {
				sub := &diffState{active: st.active, maxNodes: perSubLimit}
				sub.diff(kp, entries[k].rVal, entries[k].cVal, depth+1, unexported)
				totalSubNodes += sub.nodes
				if len(sub.lines) > 0 || sub.truncated {
					results = append(results, subResult{
						lines:     sub.lines,
						joined:    strings.Join(sub.lines, "\n"),
						truncated: sub.truncated,
					})
				}
			}
			st.nodes += totalSubNodes
			slices.SortFunc(results, func(a, b subResult) int {
				if d := cmp.Compare(a.joined, b.joined); d != 0 {
					return d
				}
				if a.truncated != b.truncated {
					if a.truncated {
						return 1
					}
					return -1
				}
				return 0
			})
			for _, res := range results {
				for _, ln := range res.lines {
					if len(st.lines) >= maxDiffLines || (len(st.lines) > 0 && st.bytes+len(ln) > maxDiffBytes) {
						st.truncated = true
						return
					}
					st.addLine(ln)
				}
				if res.truncated {
					st.truncated = true
				}
			}
			i = j
			continue
		}
		e := entries[i]
		kp := joinMapKey(path, e.keyStr)
		switch {
		case e.inRef && !e.inCand:
			st.addLine(fmt.Sprintf("%s: %s != <missing>", kp, formatValueScoped(e.rVal, unexported)))
		case !e.inRef && e.inCand:
			st.addLine(fmt.Sprintf("%s: <missing> != %s", kp, formatValueScoped(e.cVal, unexported)))
		default:
			st.diff(kp, e.rVal, e.cVal, depth+1, unexported)
		}
		i++
	}
}

func (st *diffState) largeMapsEqual(r, c reflect.Value, depth int, unexported bool) bool {
	origNodes := st.nodes
	chargeUnequal := func() {
		// Charge a map-order-independent budget so downstream field truncation is deterministic.
		st.nodes = min(maxDiffNodes, origNodes+r.Len())
	}
	iter := r.MapRange()
	for iter.Next() {
		if st.nodes >= maxDiffNodes {
			return false
		}
		st.nodes++
		cv := c.MapIndex(iter.Key())
		if !cv.IsValid() {
			chargeUnequal()
			return false
		}
		rv := iter.Value()
		if eq, ok := safeEqualValues(rv, cv); ok {
			if !eq {
				chargeUnequal()
				return false
			}
			continue
		}
		// Fall back to bounded sub-diff on non-comparable values (e.g. slices/maps).
		sub := &diffState{
			active: st.active,
			nodes:  st.nodes,
		}
		sub.diff("", rv, cv, depth+1, unexported)
		st.nodes = sub.nodes
		if len(sub.lines) > 0 || sub.truncated || st.nodes >= maxDiffNodes {
			if st.nodes < maxDiffNodes {
				chargeUnequal()
			}
			return false
		}
	}
	return st.nodes < maxDiffNodes
}

func safeEqualValues(r, c reflect.Value) (eq bool, ok bool) {
	defer func() {
		if recover() != nil {
			eq = false
			ok = false
		}
	}()
	if !r.Comparable() || !c.Comparable() {
		return false, false
	}
	return r.Equal(c), true
}

func atomicEqualScoped(r, c reflect.Value, unexported bool) bool {
	if r.Kind() == reflect.Pointer && (r.IsNil() || c.IsNil()) {
		return r.IsNil() && c.IsNil()
	}
	switch r.Kind() {
	case reflect.Bool:
		return r.Bool() == c.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return r.Int() == c.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return r.Uint() == c.Uint()
	case reflect.Float32, reflect.Float64:
		rf, cf := r.Float(), c.Float()
		if math.IsNaN(rf) || math.IsNaN(cf) {
			return false
		}
		return rf == cf
	case reflect.Complex64, reflect.Complex128:
		return r.Complex() == c.Complex()
	case reflect.String:
		return r.String() == c.String()
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return r.Pointer() == c.Pointer()
	}
	if rv, rok := readWellKnownStdlib(r); rok {
		if cv, cok := readWellKnownStdlib(c); cok {
			return rv == cv
		}
	}
	if !unexported && r.CanInterface() && c.CanInterface() {
		if rErr, ok := r.Interface().(error); ok {
			cErr := c.Interface().(error)
			rm, rp := safeCallString(rErr.Error)
			cm, cp := safeCallString(cErr.Error)
			return rp == cp && rm == cm && r.Type() == c.Type()
		}
		if eq, ok := safeEqualValues(r, c); ok {
			return eq
		}
	}
	return formatValueScoped(r, unexported) == formatValueScoped(c, unexported)
}
