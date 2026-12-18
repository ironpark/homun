package valfmt_test

import (
	"errors"
	"math"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/valfmt"
)

var rawHexPtrRE = regexp.MustCompile(`0x[0-9a-f]{6,}`)

// sanitizeNoHexPrefix ensures randomly generated leaf strings do not accidentally
// contain literal "0x" substrings that would masquerade as raw heap pointer leaks.
func sanitizeNoHexPrefix(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "0x", "0_"), "0X", "0_")
}

func sanitizeBytesNoHexPrefix(b []byte) []byte {
	if b == nil {
		return nil
	}
	out := slices.Clone(b)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == '0' && (out[i+1] == 'x' || out[i+1] == 'X') {
			out[i+1] = '_'
		}
	}
	return out
}

type pbtLeaf struct {
	ID    int
	Tag   string
	Score float64
	When  time.Time
	Raw   []byte
	Addr  netip.Addr
}

type pbtBox struct {
	Label   string
	Payload any
}

type pbtPair struct {
	Left  any
	Right any
}

type pbtNode struct {
	ID    int
	Label string
	Score float64
	When  time.Time
	Raw   []byte
	Next  *pbtNode
	Kids  []*pbtNode
	Meta  map[string]any
}

type pbtRecord struct {
	Count  int
	Flag   bool
	Name   string
	Score  float64
	When   time.Time
	Raw    []byte
	Ptr    *int
	Nested pbtLeaf
	Items  []pbtLeaf
	Tags   map[string]any
	Extra  any
	Graph  *pbtNode
}

type pbtPanicStringer struct{}

func (pbtPanicStringer) String() string { panic(new(int)) }

type pbtPanicError struct{}

func (pbtPanicError) Error() string { panic(new(string)) }

func genSafeString(maxLen int) homun.Gen[string] {
	return gen.OneOfGen(
		gen.StringAlphaNum(0, maxLen),
		gen.StringUTF8Edge(0, maxLen).Map(sanitizeNoHexPrefix),
	)
}

func genSafeBytes(maxLen int) homun.Gen[[]byte] {
	return gen.OneOfGen(
		gen.Const([]byte(nil)),
		gen.Const([]byte{}),
		genSafeString(maxLen).Map(func(s string) []byte { return []byte(s) }),
		gen.Bytes(1, maxLen).Map(sanitizeBytesNoHexPrefix),
	)
}

func genFloat64Special(allowNaN bool) homun.Gen[float64] {
	negZero := math.Copysign(0, -1)
	if allowNaN {
		return gen.Weighted(
			gen.Weight(4, gen.Float64(gen.WithSpecialFloats())),
			gen.Weight(1, gen.Const(math.NaN())),
			gen.Weight(1, gen.Const(math.Inf(1))),
			gen.Weight(1, gen.Const(math.Inf(-1))),
			gen.Weight(1, gen.Const(negZero)),
		)
	}
	return gen.Weighted(
		gen.Weight(4, gen.Float64()),
		gen.Weight(1, gen.Const(math.Inf(1))),
		gen.Weight(1, gen.Const(math.Inf(-1))),
		gen.Weight(1, gen.Const(negZero)),
	)
}

var (
	minPBTTime = time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)
	maxPBTTime = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
)

func genPBTTime() homun.Gen[time.Time] {
	return gen.Time(minPBTTime, maxPBTTime)
}

func genPBTLeaf(allowNaN bool) homun.Gen[pbtLeaf] {
	return homun.Custom(func(s *homun.Source) pbtLeaf {
		return pbtLeaf{
			ID:    s.Draw(gen.IntRange(-1000, 1000)),
			Tag:   s.Draw(genSafeString(16)),
			Score: s.Draw(genFloat64Special(allowNaN)),
			When:  s.Draw(genPBTTime()),
			Raw:   s.Draw(genSafeBytes(24)),
			Addr:  s.Draw(gen.IPAddr()),
		}
	})
}

func genAnyRecursive(allowNaN bool) homun.Gen[any] {
	base := gen.OneOfGen(
		gen.Const[any](nil),
		gen.Bool().Map(func(v bool) any { return v }),
		gen.IntRange(-500, 500).Map(func(v int) any { return v }),
		genFloat64Special(allowNaN).Map(func(v float64) any { return v }),
		genSafeString(24).Map(func(v string) any { return v }),
		genSafeBytes(24).Map(func(v []byte) any { return v }),
		genPBTTime().Map(func(v time.Time) any { return v }),
		gen.PtrOrNil(0.3, gen.IntRange(-50, 50)).Map(func(v *int) any { return v }),
		genPBTLeaf(allowNaN).Map(func(v pbtLeaf) any { return v }),
	)
	return gen.Recursive(3, base, func(inner homun.Gen[any]) homun.Gen[any] {
		return gen.OneOfGen(
			gen.SliceOf(inner, 0, 4).Map(func(xs []any) any { return xs }),
			gen.MapOf(genSafeString(8), inner, 0, 5).Map(func(m map[string]any) any { return m }),
			homun.Custom(func(s *homun.Source) any {
				return &pbtBox{
					Label:   s.Draw(genSafeString(10)),
					Payload: s.Draw(inner),
				}
			}),
			homun.Custom(func(s *homun.Source) any {
				return pbtPair{
					Left:  s.Draw(inner),
					Right: s.Draw(inner),
				}
			}),
		)
	})
}

func genNodeTree(allowNaN bool) homun.Gen[*pbtNode] {
	anyGen := genAnyRecursive(allowNaN)
	base := homun.Custom(func(s *homun.Source) *pbtNode {
		return &pbtNode{
			ID:    s.Draw(gen.IntRange(0, 100)),
			Label: s.Draw(genSafeString(12)),
			Score: s.Draw(genFloat64Special(allowNaN)),
			When:  s.Draw(genPBTTime()),
			Raw:   s.Draw(genSafeBytes(16)),
			Meta:  s.Draw(gen.MapOf(genSafeString(6), anyGen, 0, 3)),
		}
	})
	return gen.Recursive(3, base, func(inner homun.Gen[*pbtNode]) homun.Gen[*pbtNode] {
		return homun.Custom(func(s *homun.Source) *pbtNode {
			n := s.Draw(base)
			if s.Draw(gen.Bool()) {
				n.Next = s.Draw(inner)
			}
			n.Kids = s.Draw(gen.SliceOf(inner, 0, 3))
			return n
		})
	})
}

// wireBackEdges deterministically wires optional cyclic back-edges to ancestor nodes
// using draws from s. Returns true if at least one cycle was introduced.
func wireBackEdges(s *homun.Source, root *pbtNode) bool {
	if root == nil {
		return false
	}
	cycled := false
	var walk func(n *pbtNode, ancestors []*pbtNode)
	walk = func(n *pbtNode, ancestors []*pbtNode) {
		if n == nil {
			return
		}
		path := append(ancestors, n)
		// Recurse first along existing tree edges before wiring cycles.
		if n.Next != nil {
			walk(n.Next, path)
		}
		for _, kid := range n.Kids {
			walk(kid, path)
		}
		// Wire optional back-edge on Next.
		if n.Next == nil && s.Draw(gen.IntRange(0, 2)) == 1 {
			target := path[s.Draw(gen.IntRange(0, len(path)-1))]
			n.Next = target
			cycled = true
		}
		// Wire optional back-edge inside Kids.
		if s.Draw(gen.IntRange(0, 3)) == 1 {
			target := path[s.Draw(gen.IntRange(0, len(path)-1))]
			n.Kids = append(n.Kids, target)
			cycled = true
		}
		// Wire optional back-edge inside Meta (including self-referential map).
		mode := s.Draw(gen.IntRange(0, 4))
		if mode == 1 {
			if n.Meta == nil {
				n.Meta = make(map[string]any)
			}
			n.Meta["ancestor"] = path[s.Draw(gen.IntRange(0, len(path)-1))]
			cycled = true
		} else if mode == 2 {
			if n.Meta == nil {
				n.Meta = make(map[string]any)
			}
			n.Meta["self_map"] = n.Meta
			cycled = true
		}
	}
	walk(root, nil)
	return cycled
}

func genCyclicNode(allowNaN bool) homun.Gen[*pbtNode] {
	treeGen := genNodeTree(allowNaN)
	return homun.Custom(func(s *homun.Source) *pbtNode {
		root := s.Draw(treeGen)
		wireBackEdges(s, root)
		return root
	})
}

func genPBTRecord(allowNaN, allowCycle bool) homun.Gen[pbtRecord] {
	leafGen := genPBTLeaf(allowNaN)
	anyGen := genAnyRecursive(allowNaN)
	treeGen := genNodeTree(allowNaN)
	return homun.Custom(func(s *homun.Source) pbtRecord {
		var graph *pbtNode
		if s.Draw(gen.Bool()) {
			graph = s.Draw(treeGen)
			if allowCycle {
				wireBackEdges(s, graph)
			}
		}
		return pbtRecord{
			Count:  s.Draw(gen.IntRange(-1000, 1000)),
			Flag:   s.Draw(gen.Bool()),
			Name:   s.Draw(genSafeString(20)),
			Score:  s.Draw(genFloat64Special(allowNaN)),
			When:   s.Draw(genPBTTime()),
			Raw:    s.Draw(genSafeBytes(24)),
			Ptr:    s.Draw(gen.PtrOrNil(0.3, gen.IntRange(-100, 100))),
			Nested: s.Draw(leafGen),
			Items:  s.Draw(gen.SliceOf(leafGen, 0, 4)),
			Tags:   s.Draw(gen.MapOf(genSafeString(8), anyGen, 0, 5)),
			Extra:  s.Draw(anyGen),
			Graph:  graph,
		}
	})
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case nil, bool, int, float64, string, time.Time, netip.Addr:
		return x
	case []byte:
		return slices.Clone(x)
	case *int:
		if x == nil {
			return (*int)(nil)
		}
		cp := *x
		return &cp
	case pbtLeaf:
		return cloneLeaf(x)
	case []any:
		if x == nil {
			return ([]any)(nil)
		}
		out := make([]any, len(x))
		for i := range x {
			out[i] = cloneAny(x[i])
		}
		return out
	case map[string]any:
		if x == nil {
			return (map[string]any)(nil)
		}
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = cloneAny(val)
		}
		return out
	case *pbtBox:
		if x == nil {
			return (*pbtBox)(nil)
		}
		return &pbtBox{Label: x.Label, Payload: cloneAny(x.Payload)}
	case pbtPair:
		return pbtPair{Left: cloneAny(x.Left), Right: cloneAny(x.Right)}
	default:
		return x
	}
}

func cloneLeaf(l pbtLeaf) pbtLeaf {
	l.Raw = slices.Clone(l.Raw)
	return l
}

func cloneNodeAcyclic(n *pbtNode) *pbtNode {
	if n == nil {
		return nil
	}
	out := &pbtNode{
		ID:    n.ID,
		Label: n.Label,
		Score: n.Score,
		When:  n.When,
		Raw:   slices.Clone(n.Raw),
		Next:  cloneNodeAcyclic(n.Next),
	}
	if n.Kids != nil {
		out.Kids = make([]*pbtNode, len(n.Kids))
		for i, k := range n.Kids {
			out.Kids[i] = cloneNodeAcyclic(k)
		}
	}
	if n.Meta != nil {
		out.Meta = make(map[string]any, len(n.Meta))
		for k, v := range n.Meta {
			out.Meta[k] = cloneAny(v)
		}
	}
	return out
}

func cloneRecordAcyclic(r pbtRecord) pbtRecord {
	out := r
	out.Raw = slices.Clone(r.Raw)
	if r.Ptr != nil {
		cp := *r.Ptr
		out.Ptr = &cp
	}
	out.Nested = cloneLeaf(r.Nested)
	if r.Items != nil {
		out.Items = make([]pbtLeaf, len(r.Items))
		for i := range r.Items {
			out.Items[i] = cloneLeaf(r.Items[i])
		}
	}
	if r.Tags != nil {
		out.Tags = make(map[string]any, len(r.Tags))
		for k, v := range r.Tags {
			out.Tags[k] = cloneAny(v)
		}
	}
	out.Extra = cloneAny(r.Extra)
	out.Graph = cloneNodeAcyclic(r.Graph)
	return out
}

func mutateDifferentFloat(f float64) float64 {
	if math.IsNaN(f) {
		return 0.0
	}
	if math.IsInf(f, 0) {
		return 1.5
	}
	next := f + 1.0
	if next == f {
		return 0.0
	}
	return next
}

func mutateDifferentTime(tm time.Time) time.Time {
	if tm.Year() > 9000 {
		return tm.Add(-time.Second)
	}
	return tm.Add(time.Second)
}

func TestFormatSafetyDeterminismAndNoPointerLeakPBT(t *testing.T) {
	anyGen := genAnyRecursive(true)
	cyclicGen := genCyclicNode(true)
	recordGen := genPBTRecord(true, true)

	wideMapGen := homun.Custom(func(s *homun.Source) any {
		n := s.Draw(gen.IntRange(15, 140))
		kind := s.Draw(gen.IntRange(0, 3))
		switch kind {
		case 0:
			// Many string keys with varied values.
			m := make(map[string]any, n)
			for i := range n {
				k := s.Draw(genSafeString(8)) + "_" + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
				m[k] = s.Draw(gen.IntRange(-50, 50))
			}
			return m
		case 1:
			// Colliding *int keys pointing to equal values.
			m := make(map[*int]int, n)
			for i := range n {
				p := new(int)
				*p = s.Draw(gen.IntRange(0, 3))
				m[p] = i
			}
			return m
		case 2:
			// Map with some very long string keys near the scratch output budget.
			kCount := s.Draw(gen.IntRange(3, 8))
			m := make(map[string]int, kCount)
			for i := range kCount {
				sz := s.Draw(gen.OneOf(4, 16, 2500, 3800))
				prefix := string(rune('a'+i)) + "_"
				m[prefix+strings.Repeat("k", sz)] = i
			}
			return m
		default:
			// Colliding *int keys with large string values near the tie-break budget.
			kCount := s.Draw(gen.IntRange(2, 6))
			m := make(map[*int]string, kCount)
			for i := range kCount {
				p := new(int)
				*p = 1
				sz := s.Draw(gen.OneOf(8, 2500, 3800))
				m[p] = string(rune('a'+i)) + strings.Repeat("v", sz)
			}
			return m
		}
	})

	specialGen := homun.Custom(func(s *homun.Source) any {
		switch s.Draw(gen.IntRange(0, 4)) {
		case 0:
			return &pbtPanicStringer{}
		case 1:
			return pbtPanicError{}
		case 2:
			return errors.New(s.Draw(genSafeString(32)))
		case 3:
			// Self-referential slice.
			sl := make([]any, s.Draw(gen.IntRange(1, 5)))
			for i := range sl {
				sl[i] = sl
			}
			return sl
		default:
			return struct {
				Fn func()
				Ch chan int
				P  *int
			}{
				Fn: func() {},
				Ch: make(chan int),
				P:  new(int),
			}
		}
	})

	valueGen := gen.Weighted(
		gen.Weight(3, anyGen),
		gen.Weight(3, cyclicGen.Map(func(n *pbtNode) any { return n })),
		gen.Weight(3, recordGen.Map(func(r pbtRecord) any { return r })),
		gen.Weight(2, wideMapGen),
		gen.Weight(1, specialGen),
	)

	const maxSafeLen = 64 * 1024

	homun.Check(t, func(t *homun.T) {
		v := t.Draw("v", valueGen)

		first := valfmt.Format(v)
		t.Cover("has_cycle", 5, strings.Contains(first, "<cycle>"))
		t.Cover("has_nan_or_inf", 5, strings.Contains(first, "NaN") || strings.Contains(first, "Inf"))
		t.Cover("has_map", 15, strings.Contains(first, "map["))

		if len(first) > maxSafeLen {
			t.Fatalf("Format output exceeded bound (%d > %d): prefix=%q", len(first), maxSafeLen, first[:min(len(first), 200)])
		}
		if !utf8.ValidString(first) {
			t.Fatalf("Format output is not valid UTF-8: len=%d", len(first))
		}
		if match := rawHexPtrRE.FindString(first); match != "" {
			t.Fatalf("Format leaked raw pointer address %q in:\n%s", match, first[:min(len(first), 400)])
		}

		// Repeat formatting multiple times to expose Go map iteration randomization bugs.
		for rep := range 12 {
			got := valfmt.Format(v)
			if got != first {
				t.Fatalf("Format non-deterministic on repeat %d:\nfirst (len=%d): %s\ngot   (len=%d): %s",
					rep+1, len(first), first[:min(len(first), 300)], len(got), got[:min(len(got), 300)])
			}
		}
	}, homun.WithChecks(200), homun.WithNoCache())
}

func TestDiffReflexivitySymmetryAndSafetyPBT(t *testing.T) {
	cyclicWithNaNGen := genCyclicNode(true)
	acyclicNoNaNGen := genPBTRecord(false, false)
	cyclicAnyRecordGen := genPBTRecord(true, true)

	const maxSafeDiffLen = 32 * 1024

	assertSafeAndDeterministic := func(t *homun.T, label string, a, b any) string {
		first := valfmt.Diff(a, b)
		if len(first) > maxSafeDiffLen {
			t.Fatalf("%s: Diff exceeded length bound (%d > %d)", label, len(first), maxSafeDiffLen)
		}
		if !utf8.ValidString(first) {
			t.Fatalf("%s: Diff produced invalid UTF-8", label)
		}
		if match := rawHexPtrRE.FindString(first); match != "" {
			t.Fatalf("%s: Diff leaked raw pointer address %q in:\n%s", label, match, first)
		}
		for rep := range 4 {
			if got := valfmt.Diff(a, b); got != first {
				t.Fatalf("%s: Diff non-deterministic on repeat %d:\nfirst:\n%s\ngot:\n%s", label, rep+1, first, got)
			}
		}
		return first
	}

	homun.Check(t, func(t *homun.T) {
		// 1. Reflexivity on cyclic pointer graphs (including NaN inside structs/slices/maps).
		cyc := t.Draw("cyclic_node", cyclicWithNaNGen)
		if d := assertSafeAndDeterministic(t, "Diff(cyc, cyc)", cyc, cyc); d != "" {
			t.Fatalf("expected empty Diff(cyc, cyc) on cyclic graph, got:\n%s", d)
		}

		// 2. Reflexivity on arbitrary cyclic/NaN-containing records:
		//    - NaN-free records (including +Inf, -Inf, -0.0, time.Time, cyclic graphs) must diff to "".
		//    - Direct NaN value fields intentionally report "NaN != NaN" (matching reflect.DeepEqual).
		recAny := t.Draw("rec_any", cyclicAnyRecordGen)
		dSelf := assertSafeAndDeterministic(t, "Diff(rec_any, rec_any)", recAny, recAny)
		if dSelf != "" && !strings.Contains(dSelf, "NaN != NaN") {
			t.Fatalf("expected Diff(rec_any, rec_any) to be empty or report only NaN != NaN, got:\n%s", dSelf)
		}

		// 3. Pairwise (a, b) of the same composite struct type (NaN-free acyclic).
		a := t.Draw("a", acyclicNoNaNGen)
		b := t.Draw("b", acyclicNoNaNGen)

		// Self-diff on NaN-free composite struct is always "".
		if da := assertSafeAndDeterministic(t, "Diff(a, a)", a, a); da != "" {
			t.Fatalf("expected empty Diff(a, a), got:\n%s", da)
		}

		dab := assertSafeAndDeterministic(t, "Diff(a, b)", a, b)
		dba := assertSafeAndDeterministic(t, "Diff(b, a)", b, a)

		if reflect.DeepEqual(a, b) {
			if dab != "" {
				t.Fatalf("reflect.DeepEqual(a, b) is true, but Diff(a, b) != \"\":\n%s", dab)
			}
			if dba != "" {
				t.Fatalf("reflect.DeepEqual(a, b) is true, but Diff(b, a) != \"\":\n%s", dba)
			}
		}

		// 4. Deep-cloned structural equality (distinct pointers/slices/maps): must diff to "".
		aClone := cloneRecordAcyclic(a)
		if !reflect.DeepEqual(a, aClone) {
			t.Fatalf("cloneRecordAcyclic did not produce DeepEqual copy")
		}
		if dc := assertSafeAndDeterministic(t, "Diff(a, aClone)", a, aClone); dc != "" {
			t.Fatalf("structurally equal clone produced non-empty Diff:\n%s", dc)
		}

		// 5. Leaf mutation symmetry: mutating any leaf field yields non-empty Diff in both directions.
		aMut := cloneRecordAcyclic(a)
		fieldChoice := t.Draw("mutate_field", gen.IntRange(0, 6))
		switch fieldChoice {
		case 0:
			aMut.Count++
		case 1:
			aMut.Flag = !aMut.Flag
		case 2:
			aMut.Name += "!"
		case 3:
			aMut.Score = mutateDifferentFloat(aMut.Score)
		case 4:
			aMut.When = mutateDifferentTime(aMut.When)
		case 5:
			aMut.Raw = append(slices.Clone(aMut.Raw), 'z')
		case 6:
			aMut.Nested.ID++
		}

		dm1 := assertSafeAndDeterministic(t, "Diff(a, aMut)", a, aMut)
		dm2 := assertSafeAndDeterministic(t, "Diff(aMut, a)", aMut, a)
		if dm1 == "" {
			t.Fatalf("expected non-empty Diff(a, aMut) after mutating field %d", fieldChoice)
		}
		if dm2 == "" {
			t.Fatalf("expected non-empty Diff(aMut, a) after mutating field %d", fieldChoice)
		}

		// Also verify Diff on cyclic graphs against each other is safe and deterministic.
		cyc2 := t.Draw("cyclic_node_2", cyclicWithNaNGen)
		_ = assertSafeAndDeterministic(t, "Diff(cyc, cyc2)", cyc, cyc2)
		_ = assertSafeAndDeterministic(t, "Diff(cyc2, cyc)", cyc2, cyc)

		t.Cover("self_nan_reported", 5, strings.Contains(dSelf, "NaN != NaN"))
		t.Cover("cyclic_graph_present", 15, strings.Contains(valfmt.Format(cyc), "<cycle>"))
		t.Cover("distinct_pair_diff", 20, dab != "")
	}, homun.WithChecks(100), homun.WithNoCache())
}
