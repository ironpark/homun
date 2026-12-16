package main

import (
	"fmt"
	"math"
	"slices"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"pgregory.net/rapid"
)

// maxLen bounds every variable-length list in both libraries. homun requires an
// explicit upper bound, so rapid gets the same one to keep the search spaces identical.
const maxLen = 100

// Prop is the library-neutral half of a challenge: the property under test, how to
// render a counterexample, and what counts as an optimal (fully shrunk) result.
type Prop[T any] struct {
	Pre     func(T) bool   // optional precondition (Assume / Skip when false)
	Holds   func(T) bool   // the (deliberately false) property
	Show    func(T) string // canonical, library-neutral rendering
	Optimal func(T) bool   // library-neutral optimality criterion
	Minimal T              // a known optimal counterexample, used by self-tests
}

// Challenge is one shrinking-challenge entry with a runner per library.
type Challenge struct {
	Suite    string // "challenge" (jlink/shrinking-challenge) or "quality" (Hypothesis)
	Name     string
	Desc     string
	Optimum  string // human-readable optimality criterion
	Runners  map[string]func(seed uint64, o Options) Trial
	SelfTest func() error      // checks Minimal against Pre, Holds and Optimal (nil if none)
	Check    func(v any) error // checks an arbitrary value of the challenge's type the same way
}

func define[T any](name, desc, optimum string, p Prop[T], hg func() homun.Gen[T], rg func() *rapid.Generator[T]) Challenge {
	c := Challenge{
		Name:    name,
		Desc:    desc,
		Optimum: optimum,
		Runners: map[string]func(uint64, Options) Trial{
			"homun": func(seed uint64, o Options) Trial { return runHomun(name, hg(), p, seed, o) },
			"rapid": func(seed uint64, o Options) Trial { return runRapid(name, rg(), p, seed, o) },
		},
	}
	c.Check = func(v any) error {
		m, ok := v.(T)
		if !ok {
			return fmt.Errorf("%s: example has type %T, want %T", name, v, *new(T))
		}
		if p.Pre != nil && !p.Pre(m) {
			return fmt.Errorf("%s: example %s violates the precondition", name, p.Show(m))
		}
		if p.Holds(m) {
			return fmt.Errorf("%s: example %s does not falsify the property", name, p.Show(m))
		}
		if !p.Optimal(m) {
			return fmt.Errorf("%s: example %s is not judged optimal", name, p.Show(m))
		}
		return nil
	}
	c.SelfTest = func() error { return c.Check(p.Minimal) }
	return c
}

// Challenges lists every entry of https://github.com/jlink/shrinking-challenge.
func Challenges() []Challenge {
	cs := []Challenge{
		bound5(),
		largeUnionList(),
		reverse(),
		calculator(),
		lengthList(),
		difference("difference_must_not_be_zero", "x >= 10 implies |x-y| != 0", 10, 10,
			func(d int) bool { return d == 0 }),
		difference("difference_must_not_be_small", "x >= 10 implies |x-y| not in [1, 4]", 10, 6,
			func(d int) bool { return d >= 1 && d <= 4 }),
		difference("difference_must_not_be_one", "x >= 10 implies |x-y| != 1", 10, 9,
			func(d int) bool { return d == 1 }),
		binheap(),
		coupling(),
		deletion(),
		distinct(),
		nestedLists(),
	}
	for i := range cs {
		cs[i].Suite = "challenge"
	}
	return cs
}

// ---------------------------------------------------------------------------
// bound5

func sum16(s []int16) int16 {
	var n int16
	for _, v := range s {
		n += v
	}
	return n
}

func bound5() Challenge {
	return define("bound5",
		"5 lists of int16, each summing (with overflow) below 256; total sum must stay below 1280",
		"two singleton lists holding -1 and -32768, the other three empty (any positions)",
		Prop[[][]int16]{
			Holds: func(x [][]int16) bool {
				var n int16
				for _, s := range x {
					n += sum16(s)
				}
				return n < 5*256
			},
			Show: func(x [][]int16) string { return fmt.Sprint(x) },
			Optimal: func(x [][]int16) bool {
				var vals []int16
				for _, s := range x {
					switch len(s) {
					case 0:
					case 1:
						vals = append(vals, s[0])
					default:
						return false
					}
				}
				slices.Sort(vals)
				return slices.Equal(vals, []int16{-32768, -1})
			},
			Minimal: [][]int16{{}, {}, {}, {-1}, {-32768}},
		},
		func() homun.Gen[[][]int16] {
			inner := gen.SliceOf(gen.Int16(), 0, maxLen).Filter(func(s []int16) bool { return sum16(s) < 256 })
			return gen.SliceOf(inner, 5, 5)
		},
		func() *rapid.Generator[[][]int16] {
			inner := rapid.SliceOfN(rapid.Int16(), 0, maxLen).Filter(func(s []int16) bool { return sum16(s) < 256 })
			return rapid.SliceOfN(inner, 5, 5)
		},
	)
}

// ---------------------------------------------------------------------------
// large union list

func largeUnionList() Challenge {
	return define("large_union_list",
		"list of lists of int; at most 4 distinct integers across all lists",
		"a single inner list of 5 elements, all with |v| <= 4",
		Prop[[][]int]{
			Holds: func(x [][]int) bool {
				seen := map[int]bool{}
				for _, s := range x {
					for _, v := range s {
						seen[v] = true
					}
				}
				return len(seen) <= 4
			},
			Show: func(x [][]int) string { return fmt.Sprint(x) },
			Optimal: func(x [][]int) bool {
				if len(x) != 1 || len(x[0]) != 5 {
					return false
				}
				for _, v := range x[0] {
					if v < -4 || v > 4 {
						return false
					}
				}
				return true
			},
			Minimal: [][]int{{0, 1, -1, 2, -2}},
		},
		func() homun.Gen[[][]int] { return gen.SliceOf(gen.SliceOf(gen.Int(), 0, maxLen), 0, maxLen) },
		func() *rapid.Generator[[][]int] {
			return rapid.SliceOfN(rapid.SliceOfN(rapid.Int(), 0, maxLen), 0, maxLen)
		},
	)
}

// ---------------------------------------------------------------------------
// reverse

func reverse() Challenge {
	return define("reverse",
		"reversing a list of int yields the same list",
		"two elements, one 0 and one ±1 (e.g. [0 1])",
		Prop[[]int]{
			Holds: func(x []int) bool {
				r := slices.Clone(x)
				slices.Reverse(r)
				return slices.Equal(x, r)
			},
			Show: func(x []int) string { return fmt.Sprint(x) },
			Optimal: func(x []int) bool {
				return len(x) == 2 && abs(x[0])+abs(x[1]) == 1
			},
			Minimal: []int{0, 1},
		},
		func() homun.Gen[[]int] { return gen.SliceOf(gen.Int(), 0, maxLen) },
		func() *rapid.Generator[[]int] { return rapid.SliceOfN(rapid.Int(), 0, maxLen) },
	)
}

// ---------------------------------------------------------------------------
// calculator

// Expr is a calculator expression: a literal (Op == 0) or Op in {'+', '/'}.
type Expr struct {
	Op   byte
	Val  int
	L, R *Expr
}

func (e *Expr) String() string {
	if e.Op == 0 {
		return fmt.Sprint(e.Val)
	}
	return fmt.Sprintf("(%c %s %s)", e.Op, e.L, e.R)
}

func (e *Expr) size() int {
	if e.Op == 0 {
		return 1
	}
	return 1 + e.L.size() + e.R.size()
}

// noLiteralZeroDivisor reports whether no subterm has the literal form x / 0.
func noLiteralZeroDivisor(e *Expr) bool {
	if e.Op == 0 {
		return true
	}
	if e.Op == '/' && e.R.Op == 0 && e.R.Val == 0 {
		return false
	}
	return noLiteralZeroDivisor(e.L) && noLiteralZeroDivisor(e.R)
}

// evaluate returns false on a division by zero.
func evaluate(e *Expr) (int, bool) {
	if e.Op == 0 {
		return e.Val, true
	}
	l, ok := evaluate(e.L)
	if !ok {
		return 0, false
	}
	r, ok := evaluate(e.R)
	if !ok {
		return 0, false
	}
	if e.Op == '+' {
		return l + r, true
	}
	if r == 0 {
		return 0, false
	}
	return l / r, true
}

func lit(v int) *Expr                { return &Expr{Val: v} }
func node(op byte, l, r *Expr) *Expr { return &Expr{Op: op, L: l, R: r} }

func calculator() Challenge {
	return define("calculator",
		"expressions without a literal x/0 subterm evaluate without division by zero",
		"5 nodes: a division whose divisor evaluates to zero, e.g. (/ 0 (+ 0 0))",
		Prop[*Expr]{
			Pre:     noLiteralZeroDivisor,
			Holds:   func(e *Expr) bool { _, ok := evaluate(e); return ok },
			Show:    func(e *Expr) string { return e.String() },
			Optimal: func(e *Expr) bool { return e.size() == 5 },
			Minimal: node('/', lit(0), node('+', lit(0), lit(0))),
		},
		func() homun.Gen[*Expr] {
			leaf := gen.Int().Map(lit)
			return gen.Recursive(8, leaf, func(sub homun.Gen[*Expr]) homun.Gen[*Expr] {
				return homun.Custom(func(s *homun.Source) *Expr {
					op := s.Draw(gen.OneOf[byte]('+', '/'))
					return node(op, s.Draw(sub), s.Draw(sub))
				})
			})
		},
		func() *rapid.Generator[*Expr] {
			// Same 3:2 leaf/branch mix as the jqwik reference so the tree stays finite.
			var expr *rapid.Generator[*Expr]
			sub := rapid.Deferred(func() *rapid.Generator[*Expr] { return expr })
			leaf := rapid.Map(rapid.Int(), lit)
			branch := func(op byte) *rapid.Generator[*Expr] {
				return rapid.Custom(func(t *rapid.T) *Expr { return node(op, sub.Draw(t, "l"), sub.Draw(t, "r")) })
			}
			expr = rapid.OneOf(leaf, leaf, leaf, branch('+'), branch('/'))
			return expr
		},
	)
}

// ---------------------------------------------------------------------------
// length list

func lengthList() Challenge {
	return define("lengthlist",
		"length in [1, 100] drawn first (bind), elements in [0, 1000]; max element must stay below 900",
		"[900]",
		Prop[[]int]{
			Holds:   func(x []int) bool { return slices.Max(x) < 900 },
			Show:    func(x []int) string { return fmt.Sprint(x) },
			Optimal: func(x []int) bool { return slices.Equal(x, []int{900}) },
			Minimal: []int{900},
		},
		func() homun.Gen[[]int] {
			return gen.IntRange(1, 100).FlatMap(func(n int) homun.Gen[[]int] {
				return gen.SliceOf(gen.IntRange(0, 1000), n, n)
			})
		},
		func() *rapid.Generator[[]int] {
			return rapid.Custom(func(t *rapid.T) []int {
				n := rapid.IntRange(1, 100).Draw(t, "n")
				return rapid.SliceOfN(rapid.IntRange(0, 1000), n, n).Draw(t, "xs")
			})
		},
	)
}

// ---------------------------------------------------------------------------
// difference (3 variants)

// Pair is two positive integers.
type Pair struct{ X, Y int }

func difference(name, desc string, wantX, wantY int, bad func(d int) bool) Challenge {
	return define(name, desc, fmt.Sprintf("(%d, %d)", wantX, wantY),
		Prop[Pair]{
			Holds:   func(p Pair) bool { return p.X < 10 || !bad(abs(p.X-p.Y)) },
			Show:    func(p Pair) string { return fmt.Sprintf("(%d, %d)", p.X, p.Y) },
			Optimal: func(p Pair) bool { return p.X == wantX && p.Y == wantY },
			Minimal: Pair{wantX, wantY},
		},
		func() homun.Gen[Pair] {
			pos := gen.IntRange(1, math.MaxInt)
			return homun.Custom(func(s *homun.Source) Pair { return Pair{s.Draw(pos), s.Draw(pos)} })
		},
		func() *rapid.Generator[Pair] {
			pos := rapid.IntMin(1)
			return rapid.Custom(func(t *rapid.T) Pair { return Pair{pos.Draw(t, "x"), pos.Draw(t, "y")} })
		},
	)
}

// ---------------------------------------------------------------------------
// binheap

// Heap is a (possibly nil) binary heap node; children hold keys >= Head.
type Heap struct {
	Head        int
	Left, Right *Heap
}

func (h *Heap) String() string {
	if h == nil {
		return "None"
	}
	return fmt.Sprintf("(%d, %s, %s)", h.Head, h.Left, h.Right)
}

func (h *Heap) size() int {
	if h == nil {
		return 0
	}
	return 1 + h.Left.size() + h.Right.size()
}

func heapToList(h *Heap) []int {
	var out []int
	stack := []*Heap{h}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if n == nil {
			continue
		}
		out = append(out, n.Head)
		stack = append(stack, n.Left, n.Right)
	}
	return out
}

func mergeHeaps(a, b *Heap) *Heap {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case a.Head <= b.Head:
		return &Heap{a.Head, mergeHeaps(a.Right, b), a.Left}
	default:
		return &Heap{b.Head, mergeHeaps(b.Right, a), b.Left}
	}
}

// wrongToSortedList is the deliberately buggy conversion from the original benchmark.
func wrongToSortedList(h *Heap) []int {
	if h == nil {
		return nil
	}
	return append([]int{h.Head}, heapToList(mergeHeaps(h.Left, h.Right))...)
}

func binheap() Challenge {
	return define("binheap",
		"a wrong heap-to-sorted-list conversion must still produce the sorted elements",
		"a heap with 4 nodes, e.g. (0, None, (0, (0, None, None), (1, None, None)))",
		Prop[*Heap]{
			Holds: func(h *Heap) bool {
				l2 := wrongToSortedList(h)
				if !slices.IsSorted(l2) {
					return false
				}
				l1 := heapToList(h)
				slices.Sort(l1)
				return slices.Equal(l1, l2)
			},
			Show:    func(h *Heap) string { return h.String() },
			Optimal: func(h *Heap) bool { return h.size() == 4 },
			Minimal: &Heap{0, nil, &Heap{0, &Heap{0, nil, nil}, &Heap{1, nil, nil}}},
		},
		func() homun.Gen[*Heap] { return homunHeap(0) },
		func() *rapid.Generator[*Heap] { return rapidHeap(0) },
	)
}

// homunHeap mirrors the reference generator: nil with probability 3/4, otherwise a
// key >= minKey with two sub-heaps keyed from it.
func homunHeap(minKey int) homun.Gen[*Heap] {
	return homun.Custom(func(s *homun.Source) *Heap {
		var out *Heap
		s.Node("heap", func() {
			if !s.DrawBool(0.25) {
				return
			}
			k := s.Draw(gen.IntRange(minKey, math.MaxInt))
			out = &Heap{k, s.Draw(homunHeap(k)), s.Draw(homunHeap(k))}
		})
		return out
	})
}

func rapidHeap(minKey int) *rapid.Generator[*Heap] {
	return rapid.Custom(func(t *rapid.T) *Heap {
		// 0..2 -> nil, 3 -> node: shrinking toward 0 favours nil, as in the reference.
		if rapid.IntRange(0, 3).Draw(t, "kind") < 3 {
			return nil
		}
		k := rapid.IntMin(minKey).Draw(t, "head")
		return &Heap{k, rapidHeap(k).Draw(t, "left"), rapidHeap(k).Draw(t, "right")}
	})
}

// ---------------------------------------------------------------------------
// coupling

func allBelowLen(s []int) bool {
	for _, v := range s {
		if v >= len(s) {
			return false
		}
	}
	return true
}

func coupling() Challenge {
	return define("coupling",
		"list of ints in [0, 10], each < len; no i != j with x[x[i]] == i",
		"[1 0]",
		Prop[[]int]{
			Holds: func(x []int) bool {
				for i, j := range x {
					if i != j && x[j] == i {
						return false
					}
				}
				return true
			},
			Show:    func(x []int) string { return fmt.Sprint(x) },
			Optimal: func(x []int) bool { return slices.Equal(x, []int{1, 0}) },
			Minimal: []int{1, 0},
		},
		func() homun.Gen[[]int] { return gen.SliceOf(gen.IntRange(0, 10), 0, maxLen).Filter(allBelowLen) },
		func() *rapid.Generator[[]int] {
			return rapid.SliceOfN(rapid.IntRange(0, 10), 0, maxLen).Filter(allBelowLen)
		},
	)
}

// ---------------------------------------------------------------------------
// deletion

// Deletion is a list plus an index into it.
type Deletion struct {
	Xs []int
	N  int
}

func deletion() Challenge {
	return define("deletion",
		"removing x[n] (first occurrence only) leaves no copy of it in the list",
		"([0 0], 0)",
		Prop[Deletion]{
			Holds: func(d Deletion) bool {
				r := d.Xs[d.N]
				rest := slices.Delete(slices.Clone(d.Xs), d.N, d.N+1)
				return !slices.Contains(rest, r)
			},
			Show: func(d Deletion) string { return fmt.Sprintf("(%v, %d)", d.Xs, d.N) },
			Optimal: func(d Deletion) bool {
				return slices.Equal(d.Xs, []int{0, 0}) && d.N == 0
			},
			Minimal: Deletion{[]int{0, 0}, 0},
		},
		func() homun.Gen[Deletion] {
			return homun.Custom(func(s *homun.Source) Deletion {
				xs := s.Draw(gen.SliceOf(gen.Int(), 1, maxLen))
				return Deletion{xs, s.Draw(gen.IntRange(0, len(xs)-1))}
			})
		},
		func() *rapid.Generator[Deletion] {
			return rapid.Custom(func(t *rapid.T) Deletion {
				xs := rapid.SliceOfN(rapid.Int(), 1, maxLen).Draw(t, "xs")
				return Deletion{xs, rapid.IntRange(0, len(xs)-1).Draw(t, "n")}
			})
		},
	)
}

// ---------------------------------------------------------------------------
// distinct

func distinct() Challenge {
	return define("distinct",
		"a list of ints has fewer than 3 distinct elements",
		"3 elements with |a|+|b|+|c| <= 3 (e.g. [0 1 -1] or [0 1 2])",
		Prop[[]int]{
			Holds: func(x []int) bool {
				seen := map[int]bool{}
				for _, v := range x {
					seen[v] = true
				}
				return len(seen) < 3
			},
			Show: func(x []int) string { return fmt.Sprint(x) },
			Optimal: func(x []int) bool {
				if len(x) != 3 {
					return false
				}
				return abs(x[0])+abs(x[1])+abs(x[2]) <= 3
			},
			Minimal: []int{0, 1, -1},
		},
		func() homun.Gen[[]int] { return gen.SliceOf(gen.Int(), 0, maxLen) },
		func() *rapid.Generator[[]int] { return rapid.SliceOfN(rapid.Int(), 0, maxLen) },
	)
}

// ---------------------------------------------------------------------------
// nested lists

func nestedLists() Challenge {
	return define("nestedlists",
		"list of lists of zeros; total length must be at most 10",
		"a single inner list of 11 zeros",
		Prop[[][]int]{
			Holds: func(x [][]int) bool {
				n := 0
				for _, s := range x {
					n += len(s)
				}
				return n <= 10
			},
			Show:    func(x [][]int) string { return fmt.Sprint(x) },
			Optimal: func(x [][]int) bool { return len(x) == 1 && len(x[0]) == 11 },
			Minimal: [][]int{make([]int, 11)},
		},
		func() homun.Gen[[][]int] {
			return gen.SliceOf(gen.SliceOf(gen.IntRange(0, 0), 0, maxLen), 0, maxLen)
		},
		func() *rapid.Generator[[][]int] {
			return rapid.SliceOfN(rapid.SliceOfN(rapid.IntRange(0, 0), 0, maxLen), 0, maxLen)
		},
	)
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
