package codegen

import (
	"fmt"
	"go/types"
	"strings"
)

// analyzeSiblingSCCs analyzes sibling struct dependencies using Tarjan's strongly connected
// components (SCC) algorithm, stopping at ignored and custom-generated fields.
//   - Size-1 canonical SCCs (non-recursive structs, direct self-recursion, and alias pairs like
//     `type NodeAlias = Node`) keep the existing non-recursive / gen.Recursive codegen path.
//   - Size >= 2 canonical SCCs (mutual recursion like `Expr <-> CallExpr`) are registered in
//     g.mutualSCC and emitted via shared depth-bounded helpers using Source.Node, provided all
//     cycle edges are guarded (pointer, slice/map with min_len=0, or array of guarded types)
//     and non-generic.
func canonicalSCCKey(t types.Type) string {
	u := types.Unalias(t)
	if named, ok := u.(*types.Named); ok {
		if named.TypeArgs() == nil || named.TypeArgs().Len() == 0 {
			orig := named.Origin()
			if orig.Obj().Pkg() != nil {
				return orig.Obj().Pkg().Path() + "." + orig.Obj().Name()
			}
			return orig.Obj().Name()
		}
	}
	return types.TypeString(u, nil)
}

func (g *generator) analyzeSiblingSCCs(targets []*structTarget) error {
	// Exclude non-sibling named variants from Tarjan's SCC vertex set so
	// named variants never corrupt mutual SCC graphs.
	sccTargets := make([]*structTarget, 0, len(targets))
	for _, tgt := range targets {
		if tgt == nil || tgt.obj == nil || !g.siblingSet[tgt] {
			continue
		}
		sccTargets = append(sccTargets, tgt)
	}

	adj := make(map[*structTarget][]*structTarget, len(sccTargets))
	canonicalKey := make(map[*structTarget]string, len(sccTargets))
	var keyOrder []string
	seenKey := make(map[string]bool, len(sccTargets))

	for _, tgt := range sccTargets {
		ck := canonicalSCCKey(tgt.typ)
		canonicalKey[tgt] = ck
		if !seenKey[ck] {
			seenKey[ck] = true
			keyOrder = append(keyOrder, ck)
		}

		unaliased := types.Unalias(tgt.typ)
		st, ok := unaliased.Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range st.NumFields() {
			f := st.Field(i)
			if f.Name() == "_" {
				continue
			}
			if !f.Exported() && !g.isInOutPkg(f.Pkg()) && tgt.skipUnexported {
				continue
			}
			fc := effectiveFieldConstraint(tgt, i)
			if fc.Ignore || fc.CustomIdent != "" {
				continue
			}
			g.collectSiblingRefs(f.Type(), map[types.Type]bool{}, func(ref *structTarget) {
				adj[tgt] = append(adj[tgt], ref)
			})
		}
	}

	// Build directed graph over canonical keys (ignoring self-loops).
	keyAdj := make(map[string][]string, len(keyOrder))
	keyEdgeSeen := make(map[string]map[string]bool, len(keyOrder))
	for _, u := range sccTargets {
		uk := canonicalKey[u]
		if uk == "" {
			continue
		}
		for _, v := range adj[u] {
			vk := canonicalKey[v]
			if vk == "" || vk == uk {
				continue
			}
			if keyEdgeSeen[uk] == nil {
				keyEdgeSeen[uk] = make(map[string]bool)
			}
			if !keyEdgeSeen[uk][vk] {
				keyEdgeSeen[uk][vk] = true
				keyAdj[uk] = append(keyAdj[uk], vk)
			}
		}
	}

	// Tarjan's SCC algorithm over keyOrder.
	index := 0
	indices := make(map[string]int, len(keyOrder))
	lowlink := make(map[string]int, len(keyOrder))
	onStack := make(map[string]bool, len(keyOrder))
	var stack []string
	var mutualSCCs [][]string

	var strongConnect func(v string)
	strongConnect = func(v string) {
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
			var comp []string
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
	if g.outScope != nil {
		for _, name := range g.outScope.Names() {
			usedHelpers[name] = true
		}
	}
	for name := range g.declared {
		usedHelpers[name] = true
	}

	for _, compKeys := range mutualSCCs {
		keySet := make(map[string]bool, len(compKeys))
		for _, k := range compKeys {
			keySet[k] = true
		}
		// Collect members in deterministic target order.
		var members []*structTarget
		var memberNames []string
		for _, tgt := range sccTargets {
			if keySet[canonicalKey[tgt]] {
				members = append(members, tgt)
				memberNames = append(memberNames, tgt.stem)
			}
		}
		for _, m := range members {
			if tps := typeParamsOf(m.typ); tps != nil && tps.Len() > 0 {
				return fmt.Errorf("homun gen: generic mutually recursive struct cycle detected (%s); break the cycle with spec.Custom(&x.<Field>, fn) or spec.Ignore(&x.<Field>)",
					strings.Join(memberNames, " <-> "))
			}
		}
		sccSet := make(map[*structTarget]bool, len(members))
		for _, m := range members {
			sccSet[m] = true
		}
		for _, m := range members {
			g.mutualSCC[m] = sccSet
			hName := uniqueIdent("_homunGenDepth"+m.stem, usedHelpers)
			if err := g.declareTopLevel(hName); err != nil {
				return err
			}
			g.mutualHelper[m] = hName
		}
	}
	return nil
}

func (g *generator) collectSiblingRefs(t types.Type, seen map[types.Type]bool, emit func(*structTarget)) {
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
		if sib := g.lookupSiblingObj(alias.Obj()); sib != nil {
			emit(sib)
			if sibTPs := typeParamsOf(sib.typ); sibTPs != nil && sibTPs.Len() > 0 {
				if targs := alias.TypeArgs(); targs != nil {
					for ta := range targs.Types() {
						g.collectSiblingRefs(ta, seen, emit)
					}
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
		if sib := g.lookupSiblingNamed(named); sib != nil {
			emit(sib)
			if sibTPs := typeParamsOf(sib.typ); sibTPs != nil && sibTPs.Len() > 0 {
				if targs := named.TypeArgs(); targs != nil {
					for ta := range targs.Types() {
						g.collectSiblingRefs(ta, seen, emit)
					}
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
