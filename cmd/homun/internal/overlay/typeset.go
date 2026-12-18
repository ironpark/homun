package overlay

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

func isDefinedBoolType(t types.Type) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if t == types.Typ[types.Bool] {
		return false
	}
	if basic, ok := t.Underlying().(*types.Basic); ok && basic.Kind() == types.Bool {
		return true
	}
	if tp, ok := t.(*types.TypeParam); ok {
		if iface, ok := tp.Constraint().Underlying().(*types.Interface); ok {
			return interfaceRestrictsTo(iface, isUnderlyingBool)
		}
	}
	return false
}

func isUnderlyingBool(t types.Type) bool {
	b, ok := types.Unalias(t).Underlying().(*types.Basic)
	return ok && b.Kind() == types.Bool
}

func isUnderlyingChan(t types.Type) bool {
	_, ok := types.Unalias(t).Underlying().(*types.Chan)
	return ok
}

type normTerm struct {
	typ   types.Type
	tilde bool
}

type normTypeSet struct {
	all        bool // unconstrained (e.g. any, comparable, method-only interface)
	comparable bool // restricted to comparable types (`comparable` constraint)
	terms      []normTerm
}

// interfaceRestrictsTo computes the exact normalized Go type-set intersection of iface
// (handling nested interfaces, union-of-interfaces like `B1 | B2`, multi-union intersections
// like `interface{ ~bool|~string; ~bool|~int }`, `comparable` filtering, and diamond embeddings)
// and reports whether the resulting non-empty type set satisfies pred for every term.
func interfaceRestrictsTo(iface *types.Interface, pred func(types.Type) bool) bool {
	ts := computeInterfaceTypeSet(iface, make(map[types.Type]*normTypeSet))
	if ts.all || len(ts.terms) == 0 {
		return false
	}
	for _, term := range ts.terms {
		if !pred(term.typ) {
			return false
		}
	}
	return true
}

func computeInterfaceTypeSet(iface *types.Interface, memo map[types.Type]*normTypeSet) normTypeSet {
	if iface == nil {
		return normTypeSet{all: true}
	}
	if iface.NumEmbeddeds() == 0 {
		return normTypeSet{all: true, comparable: iface.IsComparable()}
	}
	if cached, ok := memo[iface]; ok {
		if cached == nil {
			return normTypeSet{all: true} // cycle guard
		}
		return *cached
	}
	memo[iface] = nil

	acc := normTypeSet{all: true, comparable: iface.IsComparable()}
	for i := range iface.NumEmbeddeds() {
		embTS := computeTypeSetOf(iface.EmbeddedType(i), false, memo)
		acc = intersectTypeSets(acc, embTS)
	}
	if acc.comparable && !acc.all {
		acc.terms = filterComparableTerms(acc.terms)
	}
	res := acc
	memo[iface] = &res
	return res
}

func computeTypeSetOf(t types.Type, tilde bool, memo map[types.Type]*normTypeSet) normTypeSet {
	t = types.Unalias(t)
	switch u := t.(type) {
	case *types.Union:
		var out normTypeSet
		for i := range u.Len() {
			term := u.Term(i)
			sub := computeTypeSetOf(term.Type(), term.Tilde(), memo)
			if i == 0 {
				out = sub
			} else {
				out = unionTypeSets(out, sub)
			}
		}
		return out
	case *types.Interface:
		return computeInterfaceTypeSet(u, memo)
	default:
		if !tilde {
			if sub, ok := u.Underlying().(*types.Interface); ok {
				return computeInterfaceTypeSet(sub, memo)
			}
		}
		return normTypeSet{terms: []normTerm{{typ: u, tilde: tilde}}}
	}
}

func isComparableTypeSet(ts normTypeSet) bool {
	if ts.all {
		return ts.comparable
	}
	if ts.comparable {
		return true
	}
	for _, term := range ts.terms {
		if !types.Comparable(term.typ) {
			return false
		}
	}
	return true
}

func unionTypeSets(a, b normTypeSet) normTypeSet {
	comp := isComparableTypeSet(a) && isComparableTypeSet(b)
	if a.all || b.all {
		return normTypeSet{all: true, comparable: comp}
	}
	terms := make([]normTerm, 0, len(a.terms)+len(b.terms))
	terms = append(terms, a.terms...)
	for _, bt := range b.terms {
		if !containsTerm(terms, bt) {
			terms = append(terms, bt)
		}
	}
	return normTypeSet{comparable: comp, terms: terms}
}

func intersectTypeSets(a, b normTypeSet) normTypeSet {
	comp := a.comparable || b.comparable
	if a.all && b.all {
		return normTypeSet{all: true, comparable: comp}
	}
	if a.all {
		terms := b.terms
		if comp {
			terms = filterComparableTerms(terms)
		}
		return normTypeSet{comparable: comp, terms: terms}
	}
	if b.all {
		terms := a.terms
		if comp {
			terms = filterComparableTerms(terms)
		}
		return normTypeSet{comparable: comp, terms: terms}
	}
	var out []normTerm
	for _, at := range a.terms {
		for _, bt := range b.terms {
			if inter, ok := intersectTerm(at, bt); ok {
				if comp && !types.Comparable(inter.typ) {
					continue
				}
				if !containsTerm(out, inter) {
					out = append(out, inter)
				}
			}
		}
	}
	return normTypeSet{comparable: comp, terms: out}
}

func filterComparableTerms(terms []normTerm) []normTerm {
	var out []normTerm
	for _, term := range terms {
		if types.Comparable(term.typ) {
			out = append(out, term)
		}
	}
	return out
}

func intersectTerm(a, b normTerm) (normTerm, bool) {
	switch {
	case a.tilde && b.tilde:
		if types.Identical(a.typ.Underlying(), b.typ.Underlying()) {
			return normTerm{typ: a.typ.Underlying(), tilde: true}, true
		}
	case a.tilde && !b.tilde:
		if types.Identical(b.typ.Underlying(), a.typ.Underlying()) {
			return normTerm{typ: b.typ, tilde: false}, true
		}
	case !a.tilde && b.tilde:
		if types.Identical(a.typ.Underlying(), b.typ.Underlying()) {
			return normTerm{typ: a.typ, tilde: false}, true
		}
	default:
		if types.Identical(a.typ, b.typ) {
			return normTerm{typ: a.typ, tilde: false}, true
		}
	}
	return normTerm{}, false
}

func containsTerm(list []normTerm, target normTerm) bool {
	for _, item := range list {
		if item.tilde == target.tilde && types.Identical(item.typ, target.typ) {
			return true
		}
	}
	return false
}

func commaOkDefinedBoolWitness(
	lhsOk ast.Expr,
	explicitSpecType ast.Expr,
	usePos token.Pos,
	tnCtx *typeNameCtx,
	src []byte,
	tf *token.File,
) (witness string, skipRaw bool) {
	if lhsOk == nil {
		return "", false
	}
	// In `AssignStmt` (`_, _ = <-ch`), blank `_` accepts plain `bool`; however in `ValueSpec`
	// with an explicit type (`var v, _ Flag = <-ch`), Go still checks assignability to `Flag`!
	if explicitSpecType == nil {
		if id, ok := ast.Unparen(lhsOk).(*ast.Ident); ok && id.Name == "_" {
			return "", false
		}
	}
	info := tnCtx.info
	var okType types.Type
	if explicitSpecType != nil {
		if tv, ok := info.Types[explicitSpecType]; ok {
			okType = tv.Type
		}
	} else if tv, ok := info.Types[lhsOk]; ok && tv.Type != nil {
		okType = tv.Type
	} else if id, ok := ast.Unparen(lhsOk).(*ast.Ident); ok {
		if obj := info.Uses[id]; obj != nil {
			okType = obj.Type()
		} else if obj := info.Defs[id]; obj != nil {
			okType = obj.Type()
		}
	}
	if !isDefinedBoolType(okType) {
		return "", false
	}
	// Simple variable identifier (`_, ok = <-ch`): `&ok` infers B without reading ok (zero race!).
	if explicitSpecType == nil {
		if id, ok := ast.Unparen(lhsOk).(*ast.Ident); ok && id.Name != "_" {
			return "&" + id.Name, false
		}
	}
	// Resolve via nameableTypeAt FIRST (so rewritten stdlib type args like `GenFlag[sync.Mutex]`
	// emit `GenFlag[__homun_sync.Mutex]` instead of stale `sync.Mutex`!).
	if tn, ok := nameableTypeAt(okType, usePos, tnCtx); ok {
		return "&((&struct{ x " + tn + " }{}).x)", false
	}
	// Fallback for ValueSpec with explicit type syntax (e.g. local/complex type syntax).
	if explicitSpecType != nil {
		tStart := tf.Offset(explicitSpecType.Pos())
		tEnd := tf.Offset(explicitSpecType.End())
		if tStart >= 0 && tEnd <= len(src) && tStart < tEnd {
			rawType := strings.TrimSpace(string(src[tStart:tEnd]))
			if flat, _, ok := flattenGoExprWithLines(rawType, 0, 0); ok {
				return "&((&struct{ x " + flat + " }{}).x)", false
			}
		}
	}
	// Unnameable external unexported defined bool on non-ident LHS (e.g. `_, hs.Ok = <-ch`
	// where `hs.Ok` has an unexported type from another package): leave receive raw rather than
	// emitting a non-assignable `bool` from `Recv2` (raw `<-ch` remains durably blocking in synctest).
	return "", true
}
