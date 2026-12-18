package overlay

import (
	"fmt"
	"go/token"
	"go/types"
	"math/rand/v2"
	"strings"
	"testing"
)

type typeUniverse struct {
	intT     types.Type
	stringT  types.Type
	boolT    types.Type
	sliceT   types.Type
	myBoolT  types.Type
	myIntT   types.Type
	mySliceT types.Type

	// Valid terms for random generation:
	// exact terms can be any concrete type; tilde terms use underlying types only (valid Go).
	allTerms []normTerm
	// Probe types (including distinct defined types) for extensional membership verification.
	probeTypes []types.Type
}

func newTypeUniverse() typeUniverse {
	pkg := types.NewPackage("example.com/pbt", "pbt")
	mkDefined := func(name string, under types.Type) types.Type {
		obj := types.NewTypeName(token.NoPos, pkg, name, nil)
		return types.NewNamed(obj, under, nil)
	}

	intT := types.Typ[types.Int]
	stringT := types.Typ[types.String]
	boolT := types.Typ[types.Bool]
	sliceT := types.NewSlice(intT)

	myBoolT := mkDefined("MyBool", boolT)
	myIntT := mkDefined("MyInt", intT)
	mySliceT := mkDefined("MySlice", sliceT)

	otherBoolT := mkDefined("OtherBool", boolT)
	otherIntT := mkDefined("OtherInt", intT)
	otherStringT := mkDefined("OtherString", stringT)
	otherSliceT := mkDefined("OtherSlice", sliceT)

	u := typeUniverse{
		intT:     intT,
		stringT:  stringT,
		boolT:    boolT,
		sliceT:   sliceT,
		myBoolT:  myBoolT,
		myIntT:   myIntT,
		mySliceT: mySliceT,
		allTerms: []normTerm{
			{typ: intT, tilde: false},
			{typ: stringT, tilde: false},
			{typ: boolT, tilde: false},
			{typ: sliceT, tilde: false},
			{typ: myBoolT, tilde: false},
			{typ: myIntT, tilde: false},
			{typ: mySliceT, tilde: false},
			{typ: intT, tilde: true},
			{typ: stringT, tilde: true},
			{typ: boolT, tilde: true},
			{typ: sliceT, tilde: true},
		},
		probeTypes: []types.Type{
			intT, stringT, boolT, sliceT,
			myBoolT, myIntT, mySliceT,
			otherBoolT, otherIntT, otherStringT, otherSliceT,
		},
	}
	return u
}

func (u typeUniverse) randomTypeSet(rng *rand.Rand) normTypeSet {
	switch rng.IntN(10) {
	case 0:
		// Unrestricted (`any`).
		return normTypeSet{all: true, comparable: false}
	case 1:
		// Comparable-only (`comparable`).
		return normTypeSet{all: true, comparable: true}
	case 2:
		// Empty type set (`interface{ int; string }`).
		return normTypeSet{all: false, comparable: rng.IntN(2) == 0}
	default:
		// Finite union of normalized terms.
		comp := rng.IntN(3) == 0
		n := rng.IntN(5) // 0..4 terms
		var terms []normTerm
		for range n {
			cand := u.allTerms[rng.IntN(len(u.allTerms))]
			if comp && !types.Comparable(cand.typ) {
				continue
			}
			if !containsTerm(terms, cand) {
				terms = append(terms, cand)
			}
		}
		return normTypeSet{all: false, comparable: comp, terms: terms}
	}
}

// canonicalTerms returns a deduplicated slice of normalized terms with subsumed exact terms
// removed (e.g., `MyInt` is subsumed by `~int`).
func canonicalTerms(ts normTypeSet) []normTerm {
	var base []normTerm
	for _, term := range ts.terms {
		if ts.comparable && !types.Comparable(term.typ) {
			continue
		}
		norm := term
		if norm.tilde {
			norm.typ = norm.typ.Underlying()
		}
		if !containsTerm(base, norm) {
			base = append(base, norm)
		}
	}
	var out []normTerm
	for _, term := range base {
		if !term.tilde {
			subsumed := false
			for _, other := range base {
				if other.tilde && types.Identical(term.typ.Underlying(), other.typ.Underlying()) {
					subsumed = true
					break
				}
			}
			if subsumed {
				continue
			}
		}
		out = append(out, term)
	}
	return out
}

func equalNormTypeSet(a, b normTypeSet) bool {
	if a.all != b.all {
		return false
	}
	if a.all {
		return a.comparable == b.comparable
	}
	ca := canonicalTerms(a)
	cb := canonicalTerms(b)
	if len(ca) != len(cb) {
		return false
	}
	for _, ta := range ca {
		if !containsTerm(cb, ta) {
			return false
		}
	}
	return true
}

func formatTypeSet(ts normTypeSet) string {
	if ts.all {
		if ts.comparable {
			return "comparable"
		}
		return "any"
	}
	if len(ts.terms) == 0 {
		if ts.comparable {
			return "empty(comparable)"
		}
		return "empty"
	}
	parts := make([]string, len(ts.terms))
	for i, term := range ts.terms {
		prefix := ""
		if term.tilde {
			prefix = "~"
		}
		parts[i] = prefix + term.typ.String()
	}
	compNote := ""
	if ts.comparable {
		compNote = "comparable&"
	}
	return fmt.Sprintf("%s{%s}", compNote, strings.Join(parts, " | "))
}

func containsConcreteType(ts normTypeSet, t types.Type) bool {
	if ts.all {
		return !ts.comparable || types.Comparable(t)
	}
	if ts.comparable && !types.Comparable(t) {
		return false
	}
	for _, term := range ts.terms {
		if term.tilde {
			if types.Identical(t.Underlying(), term.typ.Underlying()) {
				return true
			}
		} else if types.Identical(t, term.typ) {
			return true
		}
	}
	return false
}

func TestTypeSetAlgebraLawsPBT(t *testing.T) {
	u := newTypeUniverse()
	empty := normTypeSet{}
	unrestricted := normTypeSet{all: true}

	const (
		seed1  = uint64(0x5eed123456789abc)
		seed2  = uint64(0xdef0123456789abc)
		trials = 1000
	)
	rng := rand.New(rand.NewPCG(seed1, seed2))

	for i := range trials {
		a := u.randomTypeSet(rng)
		b := u.randomTypeSet(rng)
		c := u.randomTypeSet(rng)

		fail := func(law string, lhs, rhs normTypeSet) {
			t.Fatalf("seed=(%#x,%#x) trial=%d violated %s:\n  a=%s\n  b=%s\n  c=%s\n  lhs=%s\n  rhs=%s",
				seed1, seed2, i, law, formatTypeSet(a), formatTypeSet(b), formatTypeSet(c),
				formatTypeSet(lhs), formatTypeSet(rhs))
		}

		// Commutativity
		if lhs, rhs := unionTypeSets(a, b), unionTypeSets(b, a); !equalNormTypeSet(lhs, rhs) {
			fail("union commutativity", lhs, rhs)
		}
		if lhs, rhs := intersectTypeSets(a, b), intersectTypeSets(b, a); !equalNormTypeSet(lhs, rhs) {
			fail("intersect commutativity", lhs, rhs)
		}

		// Idempotence
		if lhs := unionTypeSets(a, a); !equalNormTypeSet(lhs, a) {
			fail("union idempotence", lhs, a)
		}
		if lhs := intersectTypeSets(a, a); !equalNormTypeSet(lhs, a) {
			fail("intersect idempotence", lhs, a)
		}

		// Associativity
		if lhs, rhs := unionTypeSets(unionTypeSets(a, b), c), unionTypeSets(a, unionTypeSets(b, c)); !equalNormTypeSet(lhs, rhs) {
			fail("union associativity", lhs, rhs)
		}
		if lhs, rhs := intersectTypeSets(intersectTypeSets(a, b), c), intersectTypeSets(a, intersectTypeSets(b, c)); !equalNormTypeSet(lhs, rhs) {
			fail("intersect associativity", lhs, rhs)
		}

		// Identity / Absorbing laws
		if lhs := unionTypeSets(a, empty); !equalNormTypeSet(lhs, a) {
			fail("union identity with empty", lhs, a)
		}
		if lhs := intersectTypeSets(a, empty); !equalNormTypeSet(lhs, empty) {
			fail("intersect absorbing with empty", lhs, empty)
		}
		if lhs := unionTypeSets(a, unrestricted); !equalNormTypeSet(lhs, unrestricted) {
			fail("union absorbing with unrestricted", lhs, unrestricted)
		}
		if lhs := intersectTypeSets(a, unrestricted); !equalNormTypeSet(lhs, a) {
			fail("intersect identity with unrestricted", lhs, a)
		}

		// Extensional membership soundness on concrete probe types.
		interAB := intersectTypeSets(a, b)
		unionAB := unionTypeSets(a, b)
		for _, pt := range u.probeTypes {
			inA := containsConcreteType(a, pt)
			inB := containsConcreteType(b, pt)
			if got := containsConcreteType(interAB, pt); got != (inA && inB) {
				t.Fatalf("seed=(%#x,%#x) trial=%d intersect membership mismatch for %s:\n  a=%s\n  b=%s\n  inter=%s\n  got=%v want=%v",
					seed1, seed2, i, pt, formatTypeSet(a), formatTypeSet(b), formatTypeSet(interAB), got, inA && inB)
			}
			if (inA || inB) && !containsConcreteType(unionAB, pt) {
				t.Fatalf("seed=(%#x,%#x) trial=%d union dropped member %s:\n  a=%s\n  b=%s\n  union=%s",
					seed1, seed2, i, pt, formatTypeSet(a), formatTypeSet(b), formatTypeSet(unionAB))
			}
		}
	}

	t.Run("comparable_union_regression", func(t *testing.T) {
		compOnly := normTypeSet{all: true, comparable: true}
		justInt := normTypeSet{terms: []normTerm{{typ: u.intT}}}
		boolOrSlice := normTypeSet{terms: []normTerm{{typ: u.boolT, tilde: true}, {typ: u.sliceT}}}

		if got := unionTypeSets(compOnly, empty); !equalNormTypeSet(got, compOnly) {
			t.Fatalf("union(comparable, empty) = %s, want comparable", formatTypeSet(got))
		}
		if got := unionTypeSets(compOnly, justInt); !equalNormTypeSet(got, compOnly) {
			t.Fatalf("union(comparable, {int}) = %s, want comparable", formatTypeSet(got))
		}
		// Intersecting union(comparable, empty) with (~bool | []int) must still filter out []int.
		inter := intersectTypeSets(unionTypeSets(compOnly, empty), boolOrSlice)
		want := normTypeSet{comparable: true, terms: []normTerm{{typ: u.boolT, tilde: true}}}
		if !equalNormTypeSet(inter, want) {
			t.Fatalf("intersect(union(comparable, empty), ~bool|[]int) = %s, want %s", formatTypeSet(inter), formatTypeSet(want))
		}
	})
}
