package codegen

import (
	"bytes"
	"fmt"
	"go/types"
	"math"
	"strconv"
	"strings"
	"time"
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

func (g *generator) emitStruct(b *bytes.Buffer, typeName string) error {
	obj := g.srcPkg.Scope().Lookup(typeName)
	if obj == nil {
		return fmt.Errorf("homun gen: type %q not found in package %s (note: types defined in *_test.go are not loaded)", typeName, g.srcPkg.Name())
	}
	tn, ok := obj.(*types.TypeName)
	if !ok {
		return fmt.Errorf("homun gen: %q is not a type", typeName)
	}
	unaliased := types.Unalias(tn.Type())
	named, _ := unaliased.(*types.Named)
	st, ok := unaliased.Underlying().(*types.Struct)
	if !ok {
		return fmt.Errorf("homun gen: %q is not a struct type", typeName)
	}

	if !tn.Exported() && !g.samePkg {
		return fmt.Errorf("homun gen: type %q is unexported and cannot be generated into package %s", typeName, g.outPkg)
	}

	tps, err := g.extractTypeParamsFromType(tn.Type(), typeName)
	if err != nil {
		return err
	}
	tpDecl := formatTypeParamDecl(tps)
	tpArgs := formatTypeParamArgs(tps)

	tpSet := make(map[string]bool, len(tps))
	tpGenVars := make(map[string]string, len(tps))
	usedParamVars := make(map[string]bool, len(tps))
	genParamDecls := make([]string, 0, len(tps))
	for _, tp := range tps {
		tpSet[tp.name] = true
		vname := uniqueIdent("gen"+tp.name, usedParamVars)
		tpGenVars[tp.name] = vname
		genParamDecls = append(genParamDecls, fmt.Sprintf("%s %s.Gen[%s]", vname, g.homunAlias, tp.name))
	}
	g.typeParamGenVars = tpGenVars
	defer func() { g.typeParamGenVars = nil }()

	recvName := "g"
	for tpSet[recvName] {
		recvName += "g"
	}
	srcName := "s"
	for tpSet[srcName] || srcName == recvName {
		srcName += "s"
	}

	typeExpr := g.namedTypeExpr(typeName, tps)
	gensName := typeName + "Gens"
	if err := g.declareTopLevel(gensName); err != nil {
		return err
	}
	if err := g.declareTopLevel("Default" + gensName); err != nil {
		return err
	}

	type fieldIR struct {
		name          string
		typeExpr      string
		genExpr       string
		recursive     bool
		mutualTargets []string
		mutualVarBy   map[string]string
	}

	rootVisitKey := unaliased
	if named != nil {
		rootVisitKey = named.Origin()
	}

	pkgReserved := make(map[string]bool, len(tpSet)+len(g.imports.byAlias)+16)
	pkgReserved[recvName] = true
	pkgReserved[srcName] = true
	pkgReserved[typeName] = true
	pkgReserved[gensName] = true
	pkgReserved[g.srcPkg.Name()] = true
	for tp := range tpSet {
		pkgReserved[tp] = true
	}
	for _, name := range g.srcPkg.Scope().Names() {
		pkgReserved[name] = true
	}
	for alias := range g.imports.byAlias {
		pkgReserved[alias] = true
	}

	subName := uniqueIdent("_sub", pkgReserved)
	mutualSCC := g.mutualSCC[typeName]

	fields := make([]fieldIR, 0, st.NumFields())
	usedFieldNames := make(map[string]bool, st.NumFields()+1)
	usedFieldNames["Gen"] = true
	hasRecursiveField := false
	for i := range st.NumFields() {
		f := st.Field(i)
		if f.Name() == "_" {
			continue // Blank padding fields cannot be addressed or initialized by name.
		}
		rawTag, err := LookupHomunStructTag(st.Tag(i))
		if err != nil {
			return fmt.Errorf("homun gen: %s.%s: %w", typeName, f.Name(), err)
		}
		ft, err := ParseFieldTag(rawTag)
		if err != nil {
			return fmt.Errorf("homun gen: %s.%s: %w", typeName, f.Name(), err)
		}
		if ft.Ignore {
			continue
		}
		if f.Name() == "Gen" {
			return fmt.Errorf("homun gen: %s.Gen collides with generated method (%s).Gen(); mark `homun:\"-\"` or rename field", typeName, gensName)
		}
		if !f.Exported() && !g.samePkg {
			return fmt.Errorf("homun gen: %s.%s is unexported and cannot be populated from package %s (mark `homun:\"-\"` or generate in package %s)",
				typeName, f.Name(), g.outPkg, g.srcPkg.Name())
		}
		if err := g.checkVisibleFromOutPkg(f.Type(), map[types.Type]bool{}); err != nil {
			return fmt.Errorf("homun gen: %s.%s: %w", typeName, f.Name(), err)
		}

		var tracker *mutualTracker
		if mutualSCC != nil {
			reserveCopy := make(map[string]bool, len(pkgReserved)+4)
			for k := range pkgReserved {
				reserveCopy[k] = true
			}
			tracker = &mutualTracker{
				scc:     mutualSCC,
				varBy:   make(map[string]string),
				reserve: reserveCopy,
			}
		}

		selfCtx := &selfRecCtx{
			rootName:   typeName,
			rootType:   unaliased,
			rootNamed:  named,
			rootOrigin: rootVisitKey,
			subVar:     subName,
			mutual:     tracker,
		}
		genExpr, err := g.genExprForTypeRec(f.Type(), ft, map[types.Type]bool{rootVisitKey: true}, true, selfCtx)
		if err != nil {
			return fmt.Errorf("homun gen: %s.%s: %w", typeName, f.Name(), err)
		}
		usedFieldNames[f.Name()] = true
		var mutualTargets []string
		var mutualVarBy map[string]string
		isRec := selfCtx.usedSelf
		if tracker != nil && len(tracker.used) > 0 {
			mutualTargets = tracker.used
			mutualVarBy = tracker.varBy
			isRec = true
		}
		if isRec {
			hasRecursiveField = true
		}
		fields = append(fields, fieldIR{
			name:          f.Name(),
			typeExpr:      g.typeString(f.Type()),
			genExpr:       genExpr,
			recursive:     isRec,
			mutualTargets: mutualTargets,
			mutualVarBy:   mutualVarBy,
		})
	}

	depthField := ""
	if hasRecursiveField || mutualSCC != nil {
		if !usedFieldNames["MaxDepth"] {
			depthField = "MaxDepth"
		} else {
			depthField = uniqueIdent("RecursiveMaxDepth", usedFieldNames)
		}
	}

	fmt.Fprintf(b, "// %s holds per-field generators for %s.\n", gensName, typeName)
	fmt.Fprintf(b, "type %s%s struct {\n", gensName, tpDecl)
	for _, f := range fields {
		if mutualSCC != nil && len(f.mutualTargets) > 0 {
			var paramTypes []string
			for _, tgt := range f.mutualTargets {
				paramTypes = append(paramTypes, fmt.Sprintf("%s.Gen[%s]", g.homunAlias, g.namedTypeExpr(tgt, nil)))
			}
			fmt.Fprintf(b, "\t%s func(%s) %s.Gen[%s]\n", f.name, strings.Join(paramTypes, ", "), g.homunAlias, f.typeExpr)
		} else if f.recursive {
			fmt.Fprintf(b, "\t%s func(%s.Gen[%s]) %s.Gen[%s]\n", f.name, g.homunAlias, typeExpr, g.homunAlias, f.typeExpr)
		} else {
			fmt.Fprintf(b, "\t%s %s.Gen[%s]\n", f.name, g.homunAlias, f.typeExpr)
		}
	}
	if depthField != "" {
		fmt.Fprintf(b, "\t%s int\n", depthField)
	}
	fmt.Fprintf(b, "}\n\n")

	fmt.Fprintf(b, "// Default%s returns default generators derived from %s's types and homun tags.\n", gensName, typeName)
	fmt.Fprintf(b, "func Default%s%s(%s) %s%s {\n", gensName, tpDecl, strings.Join(genParamDecls, ", "), gensName, tpArgs)
	fmt.Fprintf(b, "\treturn %s%s{\n", gensName, tpArgs)
	for _, f := range fields {
		if mutualSCC != nil && len(f.mutualTargets) > 0 {
			var paramDecls []string
			for _, tgt := range f.mutualTargets {
				paramDecls = append(paramDecls, fmt.Sprintf("%s %s.Gen[%s]", f.mutualVarBy[tgt], g.homunAlias, g.namedTypeExpr(tgt, nil)))
			}
			fmt.Fprintf(b, "\t\t%s: func(%s) %s.Gen[%s] {\n", f.name, strings.Join(paramDecls, ", "), g.homunAlias, f.typeExpr)
			fmt.Fprintf(b, "\t\t\treturn %s\n", f.genExpr)
			fmt.Fprintf(b, "\t\t},\n")
		} else if f.recursive {
			fmt.Fprintf(b, "\t\t%s: func(%s %s.Gen[%s]) %s.Gen[%s] {\n", f.name, subName, g.homunAlias, typeExpr, g.homunAlias, f.typeExpr)
			fmt.Fprintf(b, "\t\t\treturn %s\n", f.genExpr)
			fmt.Fprintf(b, "\t\t},\n")
		} else {
			fmt.Fprintf(b, "\t\t%s: %s,\n", f.name, f.genExpr)
		}
	}
	if depthField != "" {
		fmt.Fprintf(b, "\t\t%s: 4,\n", depthField)
	}
	fmt.Fprintf(b, "\t}\n}\n\n")

	fmt.Fprintf(b, "// Gen combines the field generators into a %s.Gen[%s].\n", g.homunAlias, typeExpr)
	fmt.Fprintf(b, "func (%s %s%s) Gen() %s.Gen[%s] {\n", recvName, gensName, tpArgs, g.homunAlias, typeExpr)
	if mutualSCC != nil {
		for _, f := range fields {
			if len(f.mutualTargets) > 0 {
				fmt.Fprintf(b, "\tif %s.%s == nil {\n\t\tpanic(\"homun: %s.%s must not be nil\")\n\t}\n", recvName, f.name, gensName, f.name)
			}
		}
		helperName := g.mutualHelper[typeName]
		fmt.Fprintf(b, "\treturn %s(%s, %s.%s)\n}\n\n", helperName, recvName, recvName, depthField)

		usedLocals := make(map[string]bool, len(pkgReserved)+len(g.imports.byAlias)+4)
		for k := range pkgReserved {
			usedLocals[k] = true
		}
		for alias := range g.imports.byAlias {
			usedLocals[alias] = true
		}
		depthVar := uniqueIdent("_depth", usedLocals)
		outVar := uniqueIdent("_out", usedLocals)
		fmt.Fprintf(b, "func %s(%s %s, %s int) %s.Gen[%s] {\n", helperName, recvName, gensName, depthVar, g.homunAlias, typeExpr)
		fmt.Fprintf(b, "\tif %s <= 0 {\n", depthVar)
		fmt.Fprintf(b, "\t\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, srcName, g.homunAlias, typeExpr)
		fmt.Fprintf(b, "\t\t\treturn %s{\n", typeExpr)
		for _, f := range fields {
			if len(f.mutualTargets) > 0 {
				continue
			}
			fmt.Fprintf(b, "\t\t\t\t%s: %s.Draw(%s.%s),\n", f.name, srcName, recvName, f.name)
		}
		fmt.Fprintf(b, "\t\t\t}\n\t\t})\n\t}\n")
		fmt.Fprintf(b, "\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, srcName, g.homunAlias, typeExpr)
		fmt.Fprintf(b, "\t\tvar %s %s\n", outVar, typeExpr)
		fmt.Fprintf(b, "\t\t%s.Node(%q, func() {\n", srcName, typeName)
		fmt.Fprintf(b, "\t\t\t%s = %s{\n", outVar, typeExpr)
		for _, f := range fields {
			if len(f.mutualTargets) > 0 {
				var callArgs []string
				for _, tgt := range f.mutualTargets {
					if tgt == typeName {
						callArgs = append(callArgs, fmt.Sprintf("%s(%s, %s-1)", helperName, recvName, depthVar))
					} else {
						callArgs = append(callArgs, fmt.Sprintf("%s(Default%sGens(), %s-1)", g.mutualHelper[tgt], tgt, depthVar))
					}
				}
				fmt.Fprintf(b, "\t\t\t\t%s: %s.Draw(%s.%s(%s)),\n", f.name, srcName, recvName, f.name, strings.Join(callArgs, ", "))
			} else {
				fmt.Fprintf(b, "\t\t\t\t%s: %s.Draw(%s.%s),\n", f.name, srcName, recvName, f.name)
			}
		}
		fmt.Fprintf(b, "\t\t\t}\n\t\t})\n")
		fmt.Fprintf(b, "\t\treturn %s\n\t})\n}\n\n", outVar)
	} else if !hasRecursiveField {
		fmt.Fprintf(b, "\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, srcName, g.homunAlias, typeExpr)
		fmt.Fprintf(b, "\t\treturn %s{\n", typeExpr)
		for _, f := range fields {
			fmt.Fprintf(b, "\t\t\t%s: %s.Draw(%s.%s),\n", f.name, srcName, recvName, f.name)
		}
		fmt.Fprintf(b, "\t\t}\n\t})\n}\n\n")
	} else {
		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		usedLocals := make(map[string]bool, len(pkgReserved)+len(g.imports.byAlias)+4)
		for k := range pkgReserved {
			usedLocals[k] = true
		}
		for alias := range g.imports.byAlias {
			usedLocals[alias] = true
		}
		usedLocals[subName] = true
		for _, f := range fields {
			if f.recursive {
				fmt.Fprintf(b, "\tif %s.%s == nil {\n\t\tpanic(\"homun: %s.%s must not be nil\")\n\t}\n", recvName, f.name, gensName, f.name)
			}
		}
		baseVar := uniqueIdent("_base", usedLocals)
		fmt.Fprintf(b, "\t%s := %s.Custom(func(%s *%s.Source) %s {\n", baseVar, g.homunAlias, srcName, g.homunAlias, typeExpr)
		fmt.Fprintf(b, "\t\treturn %s{\n", typeExpr)
		for _, f := range fields {
			if f.recursive {
				continue
			}
			fmt.Fprintf(b, "\t\t\t%s: %s.Draw(%s.%s),\n", f.name, srcName, recvName, f.name)
		}
		fmt.Fprintf(b, "\t\t}\n\t})\n")
		fmt.Fprintf(b, "\treturn %s.Recursive(%s.%s, %s, func(%s %s.Gen[%s]) %s.Gen[%s] {\n",
			genAlias, recvName, depthField, baseVar, subName, g.homunAlias, typeExpr, g.homunAlias, typeExpr)
		recVars := make(map[string]string)
		for _, f := range fields {
			if f.recursive {
				v := uniqueIdent("_rec"+f.name, usedLocals)
				recVars[f.name] = v
				fmt.Fprintf(b, "\t\t%s := %s.%s(%s)\n", v, recvName, f.name, subName)
			}
		}
		fmt.Fprintf(b, "\t\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, srcName, g.homunAlias, typeExpr)
		fmt.Fprintf(b, "\t\t\treturn %s{\n", typeExpr)
		for _, f := range fields {
			if f.recursive {
				fmt.Fprintf(b, "\t\t\t\t%s: %s.Draw(%s),\n", f.name, srcName, recVars[f.name])
			} else {
				fmt.Fprintf(b, "\t\t\t\t%s: %s.Draw(%s.%s),\n", f.name, srcName, recvName, f.name)
			}
		}
		fmt.Fprintf(b, "\t\t\t}\n\t\t})\n\t})\n}\n\n")
	}

	return nil
}

type mutualTracker struct {
	scc     map[string]bool
	used    []string
	varBy   map[string]string
	reserve map[string]bool
}

func (m *mutualTracker) record(target string) string {
	if v, ok := m.varBy[target]; ok {
		return v
	}
	v := uniqueIdent("_sub"+target, m.reserve)
	m.varBy[target] = v
	m.used = append(m.used, target)
	return v
}

type selfRecCtx struct {
	rootName    string
	rootType    types.Type
	rootNamed   *types.Named
	rootOrigin  types.Type
	subVar      string
	guarded     bool
	blockReason string
	usedSelf    bool
	mutual      *mutualTracker
}

func (c *selfRecCtx) child(guarded bool, blockReason string) *selfRecCtx {
	if c == nil {
		return nil
	}
	br := c.blockReason
	if br == "" {
		br = blockReason
	}
	return &selfRecCtx{
		rootName:    c.rootName,
		rootType:    c.rootType,
		rootNamed:   c.rootNamed,
		rootOrigin:  c.rootOrigin,
		subVar:      c.subVar,
		guarded:     guarded,
		blockReason: br,
		mutual:      c.mutual,
	}
}

func (c *selfRecCtx) matchesUniformSelf(unaliased types.Type) bool {
	if c.rootType != nil && types.Identical(unaliased, c.rootType) {
		return true
	}
	if c.rootNamed == nil {
		return types.Identical(unaliased, c.rootOrigin)
	}
	elemNamed, ok := unaliased.(*types.Named)
	if !ok || elemNamed.Origin() != c.rootNamed.Origin() {
		return false
	}
	rootTPs := c.rootNamed.TypeParams()
	if rootTPs == nil || rootTPs.Len() == 0 {
		return elemNamed.TypeArgs() == nil || elemNamed.TypeArgs().Len() == 0
	}
	elemTAs := elemNamed.TypeArgs()
	if elemTAs == nil || elemTAs.Len() != rootTPs.Len() {
		return false
	}
	for i := range rootTPs.Len() {
		if !types.Identical(elemTAs.At(i), rootTPs.At(i)) {
			return false
		}
	}
	return true
}

func (g *generator) genExprForType(t types.Type, ft FieldTag, visiting map[types.Type]bool, isStructField bool) (string, error) {
	return g.genExprForTypeRec(t, ft, visiting, isStructField, nil)
}

func (g *generator) genExprForTypeRec(t types.Type, ft FieldTag, visiting map[types.Type]bool, isStructField bool, selfRec *selfRecCtx) (string, error) {
	if ft.Custom != "" {
		g.customFns[ft.Custom] = true
		return ft.Custom + "()", nil
	}

	unaliased := types.Unalias(t)
	if tp, ok := unaliased.(*types.TypeParam); ok {
		if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
			return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on generic type parameter %s", tp.Obj().Name())
		}
		if vname, ok := g.typeParamGenVars[tp.Obj().Name()]; ok {
			return vname, nil
		}
		return "", fmt.Errorf("unexpected generic type parameter %s", tp.Obj().Name())
	}

	visitKey := unaliased
	if named, ok := unaliased.(*types.Named); ok {
		visitKey = named.Origin()
	}
	if visiting[visitKey] {
		if selfRec != nil && visitKey == selfRec.rootOrigin {
			if selfRec.blockReason != "" {
				return "", fmt.Errorf("recursive type %s: %s; use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t), selfRec.blockReason)
			}
			if !selfRec.guarded {
				return "", fmt.Errorf("unguarded recursive type %s cannot terminate at leaf depth; wrap in pointer/slice/map with min_len=0 or use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
			}
			if !selfRec.matchesUniformSelf(unaliased) {
				return "", fmt.Errorf("non-uniform recursive type %s requires `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
			}
			if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on recursive struct field %s", g.typeString(t))
			}
			if selfRec.mutual != nil && selfRec.mutual.scc[selfRec.rootName] {
				return selfRec.mutual.record(selfRec.rootName), nil
			}
			selfRec.usedSelf = true
			return selfRec.subVar, nil
		}
		return "", fmt.Errorf("recursive type %s requires `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
	}

	// Walk type alias chains step-by-step BEFORE full unaliasing so both direct sibling
	// aliases (`-type=ItemAlias,Container`) and alias chains (`Other = ItemAlias = Item`)
	// delegate to the first requested sibling alias generator.
	for cur := t; cur != nil; {
		alias, ok := cur.(*types.Alias)
		if !ok {
			break
		}
		if alias.Obj().Pkg() != nil && alias.Obj().Pkg().Path() == g.srcPkg.Path() && g.siblings[alias.Obj().Name()] {
			objName := alias.Obj().Name()
			if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on struct field %s", objName)
			}
			if selfRec != nil && selfRec.mutual != nil && selfRec.mutual.scc[objName] {
				if selfRec.blockReason != "" {
					return "", fmt.Errorf("recursive type %s: %s; use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t), selfRec.blockReason)
				}
				if !selfRec.guarded {
					return "", fmt.Errorf("unguarded recursive type %s cannot terminate at leaf depth; wrap in pointer/slice/map with min_len=0 or use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
				}
				return selfRec.mutual.record(objName), nil
			}
			if targs := alias.TypeArgs(); targs != nil && targs.Len() > 0 {
				var typeArgStrs, genArgStrs []string
				for ta := range targs.Types() {
					typeArgStrs = append(typeArgStrs, g.typeString(ta))
					var childSelf *selfRecCtx
					if selfRec != nil && selfRec.guarded {
						childSelf = selfRec.child(true, "")
					}
					ge, err := g.genExprForTypeRec(ta, FieldTag{}, visiting, isStructField, childSelf)
					if err != nil {
						return "", err
					}
					if childSelf != nil && childSelf.usedSelf {
						selfRec.usedSelf = true
					}
					genArgStrs = append(genArgStrs, ge)
				}
				return fmt.Sprintf("Default%sGens[%s](%s).Gen()", objName, strings.Join(typeArgStrs, ", "), strings.Join(genArgStrs, ", ")), nil
			}
			return fmt.Sprintf("Default%sGens().Gen()", objName), nil
		}
		cur = alias.Rhs()
	}

	// Recognize well-known Go 1.27 standard library types and sibling structs after unwrapping type aliases.
	if named, ok := unaliased.(*types.Named); ok && named.Obj().Pkg() != nil {
		pkgPath := named.Obj().Pkg().Path()
		objName := named.Obj().Name()
		switch {
		case pkgPath == "uuid" && objName == "UUID":
			if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on uuid.UUID")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".UUIDv4()", nil
		case pkgPath == "net/netip" && objName == "Addr":
			if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on netip.Addr")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".IPAddr()", nil
		case pkgPath == "net/netip" && objName == "Prefix":
			if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on netip.Prefix")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".IPPrefix()", nil
		case pkgPath == "net/netip" && objName == "AddrPort":
			if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on netip.AddrPort")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return genAlias + ".AddrPort()", nil
		case pkgPath == "time" && objName == "Time":
			if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min_len/max_len/regex/oneof tags are not valid on time.Time")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			timeAlias := g.imports.add("time", "time")
			lo := time.Unix(0, 0).UTC()
			hi := time.Date(2035, 1, 1, 0, 0, 0, 0, time.UTC)
			if !ft.HasMin && !ft.HasMax {
				return fmt.Sprintf("%s.Time(%s.Unix(0, 0).UTC(), %s.Date(2035, 1, 1, 0, 0, 0, 0, %s.UTC))",
					genAlias, timeAlias, timeAlias, timeAlias), nil
			}
			if ft.HasMin {
				parsed, err := parseTimeBound(ft.MinRaw)
				if err != nil {
					return "", fmt.Errorf("invalid time min %q (expected RFC3339 or YYYY-MM-DD): %w", ft.MinRaw, err)
				}
				lo = parsed
				if !ft.HasMax && lo.After(hi) {
					return "", fmt.Errorf("time min (%s) exceeds default max (%s); specify an explicit max tag", lo.Format(time.RFC3339), hi.Format(time.RFC3339))
				}
			}
			if ft.HasMax {
				parsed, err := parseTimeBound(ft.MaxRaw)
				if err != nil {
					return "", fmt.Errorf("invalid time max %q (expected RFC3339 or YYYY-MM-DD): %w", ft.MaxRaw, err)
				}
				hi = parsed
				if !ft.HasMin && hi.Before(lo) {
					return "", fmt.Errorf("time max (%s) is below default min (%s); specify an explicit min tag", hi.Format(time.RFC3339), lo.Format(time.RFC3339))
				}
			}
			if lo.After(hi) {
				return "", fmt.Errorf("time min (%s) > max (%s)", lo.Format(time.RFC3339), hi.Format(time.RFC3339))
			}
			return fmt.Sprintf("%s.Time(%s.Unix(%d, %d).UTC(), %s.Unix(%d, %d).UTC())",
				genAlias, timeAlias, lo.Unix(), lo.Nanosecond(), timeAlias, hi.Unix(), hi.Nanosecond()), nil
		case pkgPath == "time" && objName == "Duration":
			if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min_len/max_len/regex/oneof tags are not valid on time.Duration")
			}
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			timeAlias := g.imports.add("time", "time")
			lo := -24 * time.Hour
			hi := 24 * time.Hour
			if ft.HasMin {
				d, err := time.ParseDuration(ft.MinRaw)
				if err != nil {
					return "", fmt.Errorf("invalid duration min %q: %w", ft.MinRaw, err)
				}
				lo = d
				if !ft.HasMax && lo > hi {
					return "", fmt.Errorf("duration min (%s) exceeds default max (%s); specify an explicit max tag", lo, hi)
				}
			}
			if ft.HasMax {
				d, err := time.ParseDuration(ft.MaxRaw)
				if err != nil {
					return "", fmt.Errorf("invalid duration max %q: %w", ft.MaxRaw, err)
				}
				hi = d
				if !ft.HasMin && hi < lo {
					return "", fmt.Errorf("duration max (%s) is below default min (%s); specify an explicit min tag", hi, lo)
				}
			}
			if lo > hi {
				return "", fmt.Errorf("duration min (%s) > max (%s)", lo, hi)
			}
			return fmt.Sprintf("%s.Duration(%s.Duration(%d), %s.Duration(%d))", genAlias, timeAlias, int64(lo), timeAlias, int64(hi)), nil
		}

		if pkgPath == g.srcPkg.Path() && g.siblings[objName] {
			if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
				return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on struct field %s", objName)
			}
			if selfRec != nil && selfRec.mutual != nil && selfRec.mutual.scc[objName] {
				if selfRec.blockReason != "" {
					return "", fmt.Errorf("recursive type %s: %s; use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t), selfRec.blockReason)
				}
				if !selfRec.guarded {
					return "", fmt.Errorf("unguarded recursive type %s cannot terminate at leaf depth; wrap in pointer/slice/map with min_len=0 or use `homun:\"custom=<fn>\"` or `homun:\"-\"`", g.typeString(t))
				}
				return selfRec.mutual.record(objName), nil
			}
			if targs := named.TypeArgs(); targs != nil && targs.Len() > 0 {
				var typeArgStrs, genArgStrs []string
				for ta := range targs.Types() {
					typeArgStrs = append(typeArgStrs, g.typeString(ta))
					var childSelf *selfRecCtx
					if selfRec != nil && selfRec.guarded {
						childSelf = selfRec.child(true, "")
					}
					ge, err := g.genExprForTypeRec(ta, FieldTag{}, visiting, isStructField, childSelf)
					if err != nil {
						return "", err
					}
					if childSelf != nil && childSelf.usedSelf {
						selfRec.usedSelf = true
					}
					genArgStrs = append(genArgStrs, ge)
				}
				return fmt.Sprintf("Default%sGens[%s](%s).Gen()", objName, strings.Join(typeArgStrs, ", "), strings.Join(genArgStrs, ", ")), nil
			}
			return fmt.Sprintf("Default%sGens().Gen()", objName), nil
		}
	}

	visiting[visitKey] = true
	defer delete(visiting, visitKey)

	typeExpr := g.typeString(t)
	_, isDefined := unaliased.(*types.Named)

	switch u := unaliased.Underlying().(type) {
	case *types.Basic:
		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		return g.genExprForBasic(unaliased, u, typeExpr, genAlias, ft)

	case *types.Pointer:
		if ft.HasMinLen || ft.HasMaxLen {
			// Allow len tags to pass down ONLY if element is string/slice/map.
			switch types.Unalias(u.Elem()).Underlying().(type) {
			case *types.Slice, *types.Map:
			case *types.Basic:
				if types.Unalias(u.Elem()).Underlying().(*types.Basic).Kind() != types.String {
					return "", fmt.Errorf("min_len/max_len tags are not valid on %s", typeExpr)
				}
			default:
				return "", fmt.Errorf("min_len/max_len tags are not valid on %s", typeExpr)
			}
		}
		childSelf := selfRec.child(true, "")
		elemExpr, err := g.genExprForTypeRec(u.Elem(), ft, visiting, isStructField, childSelf)
		if err != nil {
			return "", err
		}
		if childSelf != nil && childSelf.usedSelf {
			selfRec.usedSelf = true
		}
		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		base := fmt.Sprintf("%s.PtrOrNil(0.3, %s)", genAlias, elemExpr)
		if isDefined {
			underExpr := g.typeString(u)
			return fmt.Sprintf("%s.Map(func(v %s) %s { return %s(v) })", base, underExpr, typeExpr, typeExpr), nil
		}
		return base, nil

	case *types.Array:
		if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
			return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on fixed-length array type %s", typeExpr)
		}
		const maxAutoArrayLen = 1024
		if u.Len() > maxAutoArrayLen {
			return "", fmt.Errorf("array type %s has length %d exceeding automatic codegen limit (%d); use `homun:\"custom=<fn>\"` or `homun:\"-\"`",
				typeExpr, u.Len(), maxAutoArrayLen)
		}
		if u.Len() == 0 {
			genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
			return fmt.Sprintf("%s.Const(%s{})", genAlias, typeExpr), nil
		}
		childSelf := selfRec.child(selfRec != nil && selfRec.guarded, "")
		elemExpr, err := g.genExprForTypeRec(u.Elem(), FieldTag{}, visiting, isStructField, childSelf)
		if err != nil {
			return "", err
		}
		if childSelf != nil && childSelf.usedSelf {
			selfRec.usedSelf = true
		}
		return fmt.Sprintf("%s.Custom(func(_s *%s.Source) %s { var _out %s; for _i := range _out { _out[_i] = _s.Draw(%s) }; return _out })",
			g.homunAlias, g.homunAlias, typeExpr, typeExpr, elemExpr), nil

	case *types.Slice:
		if ft.HasMin || ft.HasMax || ft.HasRegex || ft.HasOneOf {
			return "", fmt.Errorf("min/max/regex/oneof tags are not valid on slice type %s (use min_len/max_len)", typeExpr)
		}
		minLen, maxLen := 0, 8
		if ft.HasMinLen {
			minLen = ft.MinLen
		}
		if ft.HasMaxLen {
			maxLen = ft.MaxLen
		}
		if !ft.HasMaxLen && minLen > maxLen {
			return "", fmt.Errorf("min_len (%d) exceeds default max_len (%d) on %s; specify an explicit max_len tag", minLen, maxLen, typeExpr)
		}

		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		var base string
		if basic, ok := types.Unalias(u.Elem()).(*types.Basic); ok && basic.Kind() == types.Byte {
			base = fmt.Sprintf("%s.Bytes(%d, %d)", genAlias, minLen, maxLen)
		} else {
			var childSelf *selfRecCtx
			if selfRec != nil {
				if minLen == 0 {
					childSelf = selfRec.child(true, "")
				} else if selfRec.guarded {
					childSelf = selfRec.child(true, "")
				} else {
					childSelf = selfRec.child(false, fmt.Sprintf("slice min_len=%d > 0 cannot terminate at leaf depth (set min_len=0)", minLen))
				}
			}
			elemExpr, err := g.genExprForTypeRec(u.Elem(), FieldTag{}, visiting, isStructField, childSelf)
			if err != nil {
				return "", err
			}
			if childSelf != nil && childSelf.usedSelf {
				selfRec.usedSelf = true
			}
			base = fmt.Sprintf("%s.SliceOf(%s, %d, %d)", genAlias, elemExpr, minLen, maxLen)
		}
		if isDefined {
			underExpr := g.typeString(u)
			return fmt.Sprintf("%s.Map(func(v %s) %s { return %s(v) })", base, underExpr, typeExpr, typeExpr), nil
		}
		return base, nil

	case *types.Map:
		if ft.HasMin || ft.HasMax || ft.HasRegex || ft.HasOneOf {
			return "", fmt.Errorf("min/max/regex/oneof tags are not valid on map type %s (use min_len/max_len)", typeExpr)
		}
		minLen, maxLen := 0, 8
		if ft.HasMinLen {
			minLen = ft.MinLen
		}
		if ft.HasMaxLen {
			maxLen = ft.MaxLen
		}
		if !ft.HasMaxLen && minLen > maxLen {
			return "", fmt.Errorf("min_len (%d) exceeds default max_len (%d) on %s; specify an explicit max_len tag", minLen, maxLen, typeExpr)
		}
		var childSelfK, childSelfV *selfRecCtx
		if selfRec != nil {
			if minLen == 0 || selfRec.guarded {
				childSelfK = selfRec.child(true, "")
				childSelfV = selfRec.child(true, "")
			} else {
				reason := fmt.Sprintf("map min_len=%d > 0 cannot terminate at leaf depth (set min_len=0)", minLen)
				childSelfK = selfRec.child(false, reason)
				childSelfV = selfRec.child(false, reason)
			}
		}
		kExpr, err := g.genExprForTypeRec(u.Key(), FieldTag{}, visiting, isStructField, childSelfK)
		if err != nil {
			return "", err
		}
		vExpr, err := g.genExprForTypeRec(u.Elem(), FieldTag{}, visiting, isStructField, childSelfV)
		if err != nil {
			return "", err
		}
		if (childSelfK != nil && childSelfK.usedSelf) || (childSelfV != nil && childSelfV.usedSelf) {
			selfRec.usedSelf = true
		}
		genAlias := g.imports.add("github.com/ironpark/homun/gen", "gen")
		base := fmt.Sprintf("%s.MapOf(%s, %s, %d, %d)", genAlias, kExpr, vExpr, minLen, maxLen)
		if isDefined {
			underExpr := g.typeString(u)
			return fmt.Sprintf("%s.Map(func(v %s) %s { return %s(v) })", base, underExpr, typeExpr, typeExpr), nil
		}
		return base, nil

	default:
		if isStructField {
			return "", fmt.Errorf("unsupported type %s (use `homun:\"custom=<fn>\"`, add to -type=..., or mark `homun:\"-\"`)", typeExpr)
		}
		return "", fmt.Errorf("unsupported parameter type %s (add struct type to -type=... or use a supported basic/collection type)", typeExpr)
	}
}

func (g *generator) genExprForBasic(unaliased types.Type, b *types.Basic, typeExpr, genAlias string, ft FieldTag) (string, error) {
	isNamed := unaliased != b

	switch b.Kind() {
	case types.Bool:
		if ft.HasMin || ft.HasMax || ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
			return "", fmt.Errorf("min/max/len/regex/oneof tags are not valid on bool type %s", typeExpr)
		}
		if isNamed {
			return fmt.Sprintf("%s.Bool().Map(func(v bool) %s { return %s(v) })", genAlias, typeExpr, typeExpr), nil
		}
		return genAlias + ".Bool()", nil

	case types.Int, types.Int8, types.Int16, types.Int32, types.Int64:
		if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex {
			return "", fmt.Errorf("min_len/max_len/regex tags are not valid on signed integer type %s", typeExpr)
		}
		bitSize, typeLo, typeHi := g.signedBitBounds(b.Kind())
		if ft.HasOneOf {
			var vals []string
			for _, raw := range ft.OneOf {
				v, err := strconv.ParseInt(strings.ReplaceAll(strings.TrimSpace(raw), "_", ""), 0, bitSize)
				if err != nil || v < typeLo || v > typeHi {
					return "", fmt.Errorf("invalid %s oneof option %q (out of range [%d, %d])", typeExpr, raw, typeLo, typeHi)
				}
				vals = append(vals, strconv.FormatInt(v, 10))
			}
			return fmt.Sprintf("%s.OneOf[%s](%s)", genAlias, typeExpr, strings.Join(vals, ", ")), nil
		}
		lo, hi := defaultSignedBounds(b.Kind())
		if ft.HasMin {
			v, err := strconv.ParseInt(strings.ReplaceAll(ft.MinRaw, "_", ""), 0, bitSize)
			if err != nil || v < typeLo || v > typeHi {
				return "", fmt.Errorf("invalid %s min %q (out of range [%d, %d])", typeExpr, ft.MinRaw, typeLo, typeHi)
			}
			lo = v
			if !ft.HasMax && lo > hi {
				return "", fmt.Errorf("min (%d) exceeds default max (%d) on %s; specify an explicit max tag", lo, hi, typeExpr)
			}
		}
		if ft.HasMax {
			v, err := strconv.ParseInt(strings.ReplaceAll(ft.MaxRaw, "_", ""), 0, bitSize)
			if err != nil || v < typeLo || v > typeHi {
				return "", fmt.Errorf("invalid %s max %q (out of range [%d, %d])", typeExpr, ft.MaxRaw, typeLo, typeHi)
			}
			hi = v
			if !ft.HasMin && hi < lo {
				return "", fmt.Errorf("max (%d) is below default min (%d) on %s; specify an explicit min tag", hi, lo, typeExpr)
			}
		}
		if lo > hi {
			return "", fmt.Errorf("min (%d) > max (%d)", lo, hi)
		}
		return fmt.Sprintf("%s.IntRange[%s](%d, %d)", genAlias, typeExpr, lo, hi), nil

	case types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64, types.Uintptr:
		if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex {
			return "", fmt.Errorf("min_len/max_len/regex tags are not valid on unsigned integer type %s", typeExpr)
		}
		bitSize, typeHi := g.unsignedBitBounds(b.Kind())
		if ft.HasOneOf {
			var vals []string
			for _, raw := range ft.OneOf {
				v, err := strconv.ParseUint(strings.ReplaceAll(strings.TrimSpace(raw), "_", ""), 0, bitSize)
				if err != nil || v > typeHi {
					return "", fmt.Errorf("invalid %s oneof option %q (out of range [0, %d])", typeExpr, raw, typeHi)
				}
				vals = append(vals, strconv.FormatUint(v, 10))
			}
			return fmt.Sprintf("%s.OneOf[%s](%s)", genAlias, typeExpr, strings.Join(vals, ", ")), nil
		}
		lo, hi := uint64(0), defaultUnsignedMax(b.Kind())
		if ft.HasMin {
			v, err := strconv.ParseUint(strings.ReplaceAll(ft.MinRaw, "_", ""), 0, bitSize)
			if err != nil || v > typeHi {
				return "", fmt.Errorf("invalid %s min %q (out of range [0, %d])", typeExpr, ft.MinRaw, typeHi)
			}
			lo = v
			if !ft.HasMax && lo > hi {
				return "", fmt.Errorf("min (%d) exceeds default max (%d) on %s; specify an explicit max tag", lo, hi, typeExpr)
			}
		}
		if ft.HasMax {
			v, err := strconv.ParseUint(strings.ReplaceAll(ft.MaxRaw, "_", ""), 0, bitSize)
			if err != nil || v > typeHi {
				return "", fmt.Errorf("invalid %s max %q (out of range [0, %d])", typeExpr, ft.MaxRaw, typeHi)
			}
			hi = v
		}
		if lo > hi {
			return "", fmt.Errorf("min (%d) > max (%d)", lo, hi)
		}
		return fmt.Sprintf("%s.UintRange[%s](%d, %d)", genAlias, typeExpr, lo, hi), nil

	case types.Float32, types.Float64:
		if ft.HasMinLen || ft.HasMaxLen || ft.HasRegex || ft.HasOneOf {
			return "", fmt.Errorf("min_len/max_len/regex/oneof tags are not valid on float type %s", typeExpr)
		}
		bitSize := 64
		if b.Kind() == types.Float32 {
			bitSize = 32
		}
		lo, hi := -1000.0, 1000.0
		if ft.HasMin {
			v, err := strconv.ParseFloat(strings.ReplaceAll(ft.MinRaw, "_", ""), bitSize)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return "", fmt.Errorf("invalid %s min %q (must be finite)", typeExpr, ft.MinRaw)
			}
			lo = v
			if !ft.HasMax && lo > hi {
				return "", fmt.Errorf("min (%g) exceeds default max (%g) on %s; specify an explicit max tag", lo, hi, typeExpr)
			}
		}
		if ft.HasMax {
			v, err := strconv.ParseFloat(strings.ReplaceAll(ft.MaxRaw, "_", ""), bitSize)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
				return "", fmt.Errorf("invalid %s max %q (must be finite)", typeExpr, ft.MaxRaw)
			}
			hi = v
			if !ft.HasMin && hi < lo {
				return "", fmt.Errorf("max (%g) is below default min (%g) on %s; specify an explicit min tag", hi, lo, typeExpr)
			}
		}
		if lo > hi {
			return "", fmt.Errorf("min (%g) > max (%g)", lo, hi)
		}
		return fmt.Sprintf("%s.FloatRange[%s](%s, %s)", genAlias, typeExpr,
			strconv.FormatFloat(lo, 'g', -1, bitSize),
			strconv.FormatFloat(hi, 'g', -1, bitSize)), nil

	case types.String:
		if ft.HasMin || ft.HasMax {
			return "", fmt.Errorf("min/max tags are not valid on string type %s (use min_len/max_len, regex, or oneof)", typeExpr)
		}
		if ft.HasOneOf {
			var quoted []string
			for _, opt := range ft.OneOf {
				quoted = append(quoted, strconv.Quote(opt))
			}
			return fmt.Sprintf("%s.OneOf[%s](%s)", genAlias, typeExpr, strings.Join(quoted, ", ")), nil
		}
		base := genAlias + ".StringAlphaNum(0, 16)"
		if ft.HasRegex {
			base = fmt.Sprintf("%s.StringRegex(%q)", genAlias, ft.Regex)
		} else if ft.HasMinLen || ft.HasMaxLen {
			minLen := ft.MinLen
			maxLen := ft.MaxLen
			if !ft.HasMaxLen {
				if minLen > 16 {
					return "", fmt.Errorf("min_len (%d) exceeds default max_len (16) on %s; specify an explicit max_len tag", minLen, typeExpr)
				}
				maxLen = 16
			}
			base = fmt.Sprintf("%s.StringAlphaNum(%d, %d)", genAlias, minLen, maxLen)
		}
		if isNamed {
			return fmt.Sprintf("%s.Map(func(v string) %s { return %s(v) })", base, typeExpr, typeExpr), nil
		}
		return base, nil

	default:
		return "", fmt.Errorf("unsupported basic type %s", typeExpr)
	}
}

func (g *generator) signedBitBounds(k types.BasicKind) (bits int, lo, hi int64) {
	switch k {
	case types.Int8:
		return 8, math.MinInt8, math.MaxInt8
	case types.Int16:
		return 16, math.MinInt16, math.MaxInt16
	case types.Int32:
		return 32, math.MinInt32, math.MaxInt32
	case types.Int:
		if g.sizes != nil && g.sizes.Sizeof(types.Typ[types.Int]) == 4 {
			return 32, math.MinInt32, math.MaxInt32
		}
		return 64, math.MinInt64, math.MaxInt64
	default:
		return 64, math.MinInt64, math.MaxInt64
	}
}

func defaultSignedBounds(k types.BasicKind) (int64, int64) {
	if k == types.Int8 {
		return -128, 127
	}
	return -1000, 1000
}

func (g *generator) unsignedBitBounds(k types.BasicKind) (bits int, hi uint64) {
	switch k {
	case types.Uint8:
		return 8, math.MaxUint8
	case types.Uint16:
		return 16, math.MaxUint16
	case types.Uint32:
		return 32, math.MaxUint32
	case types.Uint, types.Uintptr:
		if g.sizes != nil && g.sizes.Sizeof(types.Typ[k]) == 4 {
			return 32, math.MaxUint32
		}
		return 64, math.MaxUint64
	default:
		return 64, math.MaxUint64
	}
}

func parseTimeBound(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, time.DateOnly} {
		if parsed, err := time.Parse(layout, s); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot parse %q as RFC3339 or YYYY-MM-DD", raw)
}

func defaultUnsignedMax(k types.BasicKind) uint64 {
	if k == types.Uint8 {
		return 255
	}
	return 1000
}
