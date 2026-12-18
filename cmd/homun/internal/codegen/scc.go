package codegen

import (
	"fmt"
	"go/types"
	"strings"
)

// analyzeSiblingSCCs analyzes sibling struct dependencies using Tarjan's strongly connected
// components (SCC) algorithm, stopping at `homun:"-"` and `homun:"custom=..."`.
//   - Size-1 canonical SCCs (non-recursive structs, direct self-recursion, and alias pairs like
//     `type NodeAlias = Node`) keep the existing non-recursive / gen.Recursive codegen path.
//   - Size >= 2 canonical SCCs (mutual recursion like `Expr <-> CallExpr`) are registered in
//     g.mutualSCC and emitted via shared depth-bounded helpers using Source.Node, provided all
//     cycle edges are guarded (pointer, slice/map with min_len=0, or array of guarded types)
//     and non-generic.
func (g *generator) analyzeSiblingSCCs(typeNames []string) error {
	adj := make(map[string][]string, len(typeNames))
	canonicalKey := make(map[string]types.Type, len(typeNames))
	var keyOrder []types.Type
	seenKey := make(map[types.Type]bool, len(typeNames))
	keyMembers := make(map[types.Type][]string, len(typeNames))

	for _, tname := range typeNames {
		obj := g.srcPkg.Scope().Lookup(tname)
		if obj == nil {
			continue
		}
		tn, ok := obj.(*types.TypeName)
		if !ok {
			continue
		}
		unaliased := types.Unalias(tn.Type())
		var ck types.Type = unaliased
		if named, ok := unaliased.(*types.Named); ok {
			ck = named.Origin()
		}
		canonicalKey[tname] = ck
		if !seenKey[ck] {
			seenKey[ck] = true
			keyOrder = append(keyOrder, ck)
		}
		keyMembers[ck] = append(keyMembers[ck], tname)

		st, ok := unaliased.Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range st.NumFields() {
			f := st.Field(i)
			if f.Name() == "_" {
				continue
			}
			rawTag, err := LookupHomunStructTag(st.Tag(i))
			if err != nil {
				return fmt.Errorf("homun gen: %s.%s: %w", tname, f.Name(), err)
			}
			ft, err := ParseFieldTag(rawTag)
			if err != nil || ft.Ignore || ft.Custom != "" {
				continue
			}
			g.collectSiblingRefs(f.Type(), map[types.Type]bool{}, func(ref string) {
				adj[tname] = append(adj[tname], ref)
			})
		}
	}

	// Build directed graph over canonical keys (ignoring self-loops).
	keyAdj := make(map[types.Type][]types.Type, len(keyOrder))
	keyEdgeSeen := make(map[types.Type]map[types.Type]bool, len(keyOrder))
	for _, u := range typeNames {
		uk := canonicalKey[u]
		if uk == nil {
			continue
		}
		for _, v := range adj[u] {
			vk := canonicalKey[v]
			if vk == nil || vk == uk {
				continue
			}
			if keyEdgeSeen[uk] == nil {
				keyEdgeSeen[uk] = make(map[types.Type]bool)
			}
			if !keyEdgeSeen[uk][vk] {
				keyEdgeSeen[uk][vk] = true
				keyAdj[uk] = append(keyAdj[uk], vk)
			}
		}
	}

	// Tarjan's SCC algorithm over keyOrder.
	index := 0
	indices := make(map[types.Type]int, len(keyOrder))
	lowlink := make(map[types.Type]int, len(keyOrder))
	onStack := make(map[types.Type]bool, len(keyOrder))
	var stack []types.Type
	var mutualSCCs [][]types.Type

	var strongConnect func(v types.Type)
	strongConnect = func(v types.Type) {
		index++
		indices[v] = index
		lowlink[v] = index
		stack = append(stack, v)
		onStack[v] = true

		for _, w := range keyAdj[v] {
			if indices[w] == 0 {
				strongConnect(w)
				if lowlink[w] < lowlink[v] {
					lowlink[v] = lowlink[w]
				}
			} else if onStack[w] {
				if indices[w] < lowlink[v] {
					lowlink[v] = indices[w]
				}
			}
		}

		if lowlink[v] == indices[v] {
			var comp []types.Type
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			if len(comp) >= 2 {
				mutualSCCs = append(mutualSCCs, comp)
			}
		}
	}
	for _, k := range keyOrder {
		if indices[k] == 0 {
			strongConnect(k)
		}
	}

	if len(mutualSCCs) == 0 {
		return nil
	}

	// Reserve existing package-level identifiers so helper names never collide.
	usedHelpers := make(map[string]bool)
	for _, name := range g.srcPkg.Scope().Names() {
		usedHelpers[name] = true
	}
	for name := range g.declared {
		usedHelpers[name] = true
	}

	for _, compKeys := range mutualSCCs {
		keySet := make(map[types.Type]bool, len(compKeys))
		for _, k := range compKeys {
			keySet[k] = true
		}
		// Collect members in deterministic -type order.
		var members []string
		for _, tname := range typeNames {
			if keySet[canonicalKey[tname]] {
				members = append(members, tname)
			}
		}
		for _, m := range members {
			obj := g.srcPkg.Scope().Lookup(m)
			if tn, ok := obj.(*types.TypeName); ok {
				if tps := typeParamsOf(tn.Type()); tps != nil && tps.Len() > 0 {
					return fmt.Errorf("homun gen: generic mutually recursive struct cycle detected (%s); break the cycle with `homun:\"custom=<fn>\"` or `homun:\"-\"`",
						strings.Join(members, " <-> "))
				}
			}
		}
		sccSet := make(map[string]bool, len(members))
		for _, m := range members {
			sccSet[m] = true
		}
		for _, m := range members {
			g.mutualSCC[m] = sccSet
			hName := uniqueIdent("_homunGenDepth"+m, usedHelpers)
			if err := g.declareTopLevel(hName); err != nil {
				return err
			}
			g.mutualHelper[m] = hName
		}
	}
	return nil
}

func (g *generator) collectSiblingRefs(t types.Type, seen map[types.Type]bool, emit func(string)) {
	if t == nil {
		return
	}
	// Walk type alias chains step-by-step BEFORE full unaliasing so both direct sibling
	// aliases (`-type=ItemAlias,Container`) and alias chains (`Other = ItemAlias = Item`)
	// resolve to the first requested sibling alias in the chain.
	for cur := t; cur != nil; {
		alias, ok := cur.(*types.Alias)
		if !ok {
			break
		}
		if alias.Obj().Pkg() != nil && alias.Obj().Pkg().Path() == g.srcPkg.Path() && g.siblings[alias.Obj().Name()] {
			emit(alias.Obj().Name())
			if targs := alias.TypeArgs(); targs != nil {
				for ta := range targs.Types() {
					g.collectSiblingRefs(ta, seen, emit)
				}
			}
			return
		}
		cur = alias.Rhs()
	}
	u := types.Unalias(t)
	if _, isTP := u.(*types.TypeParam); isTP {
		return
	}
	if named, ok := u.(*types.Named); ok {
		orig := named.Origin()
		if named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == g.srcPkg.Path() && g.siblings[named.Obj().Name()] {
			emit(named.Obj().Name())
			if targs := named.TypeArgs(); targs != nil {
				for ta := range targs.Types() {
					g.collectSiblingRefs(ta, seen, emit)
				}
			}
			return
		}
		if seen[orig] {
			return
		}
		seen[orig] = true
		if targs := named.TypeArgs(); targs != nil {
			for ta := range targs.Types() {
				g.collectSiblingRefs(ta, seen, emit)
			}
		}
	} else {
		if seen[u] {
			return
		}
		seen[u] = true
	}
	switch x := u.Underlying().(type) {
	case *types.Pointer:
		g.collectSiblingRefs(x.Elem(), seen, emit)
	case *types.Slice:
		g.collectSiblingRefs(x.Elem(), seen, emit)
	case *types.Array:
		g.collectSiblingRefs(x.Elem(), seen, emit)
	case *types.Map:
		g.collectSiblingRefs(x.Key(), seen, emit)
		g.collectSiblingRefs(x.Elem(), seen, emit)
	}
}
