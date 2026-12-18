package codegen

import (
	"bytes"
	"fmt"
	"go/types"
	"strings"
)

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
