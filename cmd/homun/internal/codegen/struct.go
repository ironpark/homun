package codegen

import (
	"bytes"
	"fmt"
	"go/types"
	"strings"
)

func (g *generator) emitStruct(b *bytes.Buffer, tgt *structTarget) error {
	tn := tgt.obj
	stem := tgt.stem
	unaliased := types.Unalias(tgt.typ)
	named, _ := unaliased.(*types.Named)
	st, ok := unaliased.Underlying().(*types.Struct)
	if !ok {
		return fmt.Errorf("homun gen: %q is not a struct type", stem)
	}

	if !tn.Exported() && !g.isInOutPkg(tn.Pkg()) {
		return fmt.Errorf("homun gen: type %q is unexported and cannot be generated into package %s", tn.Name(), g.outPkg)
	}
	if err := g.checkVisibleFromOutPkg(tgt.typ, map[types.Type]bool{}); err != nil {
		return fmt.Errorf("homun gen: %s: %w", stem, err)
	}

	if !tgt.isPtr {
		if reason, bad := hasNoCopyLock(unaliased, map[string]bool{}); bad {
			return fmt.Errorf("homun gen: %s contains no-copy lock type (%s); value-typed homun.Gen[%s] would violate copylocks (use spec.PtrStruct for pointer-typed generation)",
				stem, reason, g.formatTypeForError(tgt.typ))
		}
	}

	tps, err := g.extractTypeParamsFromType(tgt.typ, stem)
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

	typeExpr := g.structTypeExpr(tgt, tps)
	genTypeExpr := g.structGenTypeExpr(tgt, tps)
	gensName := stem + "Gens"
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
		mutualTargets []*structTarget
		mutualVarBy   map[*structTarget]string
	}

	rootVisitKey := unaliased
	if named != nil {
		rootVisitKey = named.Origin()
	}

	pkgReserved := make(map[string]bool, len(tpSet)+len(g.imports.byAlias)+16)
	pkgReserved[recvName] = true
	pkgReserved[srcName] = true
	pkgReserved[stem] = true
	pkgReserved[tn.Name()] = true
	pkgReserved[gensName] = true
	if g.relPkg != nil {
		pkgReserved[g.relPkg.Name()] = true
	}
	for tp := range tpSet {
		pkgReserved[tp] = true
	}
	if g.outScope != nil {
		for _, name := range g.outScope.Names() {
			pkgReserved[name] = true
		}
	}
	for alias := range g.imports.byAlias {
		pkgReserved[alias] = true
	}

	subName := uniqueIdent("_sub", pkgReserved)
	mutualSCC := g.mutualSCC[tgt]

	fields := make([]fieldIR, 0, st.NumFields())
	usedFieldNames := make(map[string]bool, st.NumFields()+1)
	usedFieldNames["Gen"] = true
	hasRecursiveField := false
	var skippedUnexported []string
	for i := range st.NumFields() {
		f := st.Field(i)
		if f.Name() == "_" {
			continue // Blank padding fields cannot be addressed or initialized by name.
		}
		fc := effectiveFieldConstraint(tgt, i)
		if fc.Ignore {
			continue
		}
		if f.Name() == "Gen" {
			return fmt.Errorf("homun gen: %s.Gen collides with generated method (%s).Gen(); exclude with spec.Ignore(&x.Gen) or rename field", stem, gensName)
		}
		if !f.Exported() && !g.isInOutPkg(f.Pkg()) {
			if tgt.skipUnexported {
				skippedUnexported = append(skippedUnexported, f.Name())
				continue
			}
			srcPkgName := ""
			if f.Pkg() != nil {
				srcPkgName = f.Pkg().Name()
			}
			return fmt.Errorf("homun gen: %s.%s is unexported and cannot be populated from package %s (pass spec.SkipUnexported() for plain-data structs, or declare the spec in package %s)",
				stem, f.Name(), g.outPkg, srcPkgName)
		}
		if err := g.checkVisibleFromOutPkg(f.Type(), map[types.Type]bool{}); err != nil {
			return fmt.Errorf("homun gen: %s.%s: %w", stem, f.Name(), err)
		}
		if tgt.isPtr {
			if reason, bad := hasNoCopyLock(f.Type(), map[string]bool{}); bad {
				return fmt.Errorf("homun gen: %s.%s contains no-copy lock type (%s) and cannot be assigned by value; exclude with spec.Ignore(&x.%s)",
					stem, f.Name(), reason, f.Name())
			}
		}

		var tracker *mutualTracker
		if mutualSCC != nil {
			reserveCopy := make(map[string]bool, len(pkgReserved)+4)
			for k := range pkgReserved {
				reserveCopy[k] = true
			}
			tracker = &mutualTracker{
				scc:     mutualSCC,
				varBy:   make(map[*structTarget]string),
				reserve: reserveCopy,
			}
		}

		selfCtx := &selfRecCtx{
			rootTarget: tgt,
			rootType:   unaliased,
			rootNamed:  named,
			rootOrigin: rootVisitKey,
			subVar:     subName,
			mutual:     tracker,
		}
		genExpr, err := g.genExprForTypeRec(f.Type(), fc, map[types.Type]bool{rootVisitKey: true}, true, selfCtx)
		if err != nil {
			if fc.Pos.IsValid() {
				return fmt.Errorf("homun gen: %s: %s.%s: %w", fc.Pos, stem, f.Name(), err)
			}
			return fmt.Errorf("homun gen: %s.%s: %w", stem, f.Name(), err)
		}
		usedFieldNames[f.Name()] = true
		var mutualTargets []*structTarget
		var mutualVarBy map[*structTarget]string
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

	fmt.Fprintf(b, "// %s holds per-field generators for %s.\n", gensName, stem)
	if len(skippedUnexported) > 0 {
		fmt.Fprintf(b, "// Unexported fields skipped via spec.SkipUnexported(): %s.\n", strings.Join(skippedUnexported, ", "))
	}
	fmt.Fprintf(b, "type %s%s struct {\n", gensName, tpDecl)
	for _, f := range fields {
		if mutualSCC != nil && len(f.mutualTargets) > 0 {
			var paramTypes []string
			for _, mt := range f.mutualTargets {
				paramTypes = append(paramTypes, fmt.Sprintf("%s.Gen[%s]", g.homunAlias, g.structGenTypeExpr(mt, nil)))
			}
			fmt.Fprintf(b, "\t%s func(%s) %s.Gen[%s]\n", f.name, strings.Join(paramTypes, ", "), g.homunAlias, f.typeExpr)
		} else if f.recursive {
			fmt.Fprintf(b, "\t%s func(%s.Gen[%s]) %s.Gen[%s]\n", f.name, g.homunAlias, genTypeExpr, g.homunAlias, f.typeExpr)
		} else {
			fmt.Fprintf(b, "\t%s %s.Gen[%s]\n", f.name, g.homunAlias, f.typeExpr)
		}
	}
	if depthField != "" {
		fmt.Fprintf(b, "\t%s int\n", depthField)
	}
	fmt.Fprintf(b, "}\n\n")

	fmt.Fprintf(b, "// Default%s returns default generators derived from %s's types and homun specs.\n", gensName, stem)
	fmt.Fprintf(b, "func Default%s%s(%s) %s%s {\n", gensName, tpDecl, strings.Join(genParamDecls, ", "), gensName, tpArgs)
	fmt.Fprintf(b, "\treturn %s%s{\n", gensName, tpArgs)
	for _, f := range fields {
		if mutualSCC != nil && len(f.mutualTargets) > 0 {
			var paramDecls []string
			for _, mt := range f.mutualTargets {
				paramDecls = append(paramDecls, fmt.Sprintf("%s %s.Gen[%s]", f.mutualVarBy[mt], g.homunAlias, g.structGenTypeExpr(mt, nil)))
			}
			fmt.Fprintf(b, "\t\t%s: func(%s) %s.Gen[%s] {\n", f.name, strings.Join(paramDecls, ", "), g.homunAlias, f.typeExpr)
			fmt.Fprintf(b, "\t\t\treturn %s\n", f.genExpr)
			fmt.Fprintf(b, "\t\t},\n")
		} else if f.recursive {
			fmt.Fprintf(b, "\t\t%s: func(%s %s.Gen[%s]) %s.Gen[%s] {\n", f.name, subName, g.homunAlias, genTypeExpr, g.homunAlias, f.typeExpr)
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

	fmt.Fprintf(b, "// Gen combines the field generators into a %s.Gen[%s].\n", g.homunAlias, genTypeExpr)
	fmt.Fprintf(b, "func (%s %s%s) Gen() %s.Gen[%s] {\n", recvName, gensName, tpArgs, g.homunAlias, genTypeExpr)
	if mutualSCC != nil {
		for _, f := range fields {
			if len(f.mutualTargets) > 0 {
				fmt.Fprintf(b, "\tif %s.%s == nil {\n\t\tpanic(\"homun: %s.%s must not be nil\")\n\t}\n", recvName, f.name, gensName, f.name)
			}
		}
		helperName := g.mutualHelper[tgt]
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
		fmt.Fprintf(b, "func %s(%s %s, %s int) %s.Gen[%s] {\n", helperName, recvName, gensName, depthVar, g.homunAlias, genTypeExpr)
		fmt.Fprintf(b, "\tif %s <= 0 {\n", depthVar)
		fmt.Fprintf(b, "\t\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, srcName, g.homunAlias, genTypeExpr)
		if tgt.isPtr {
			fmt.Fprintf(b, "\t\t\t%s := new(%s)\n", outVar, typeExpr)
			for _, f := range fields {
				if len(f.mutualTargets) > 0 {
					continue
				}
				fmt.Fprintf(b, "\t\t\t%s.%s = %s.Draw(%s.%s)\n", outVar, f.name, srcName, recvName, f.name)
			}
			fmt.Fprintf(b, "\t\t\treturn %s\n\t\t})\n\t}\n", outVar)
		} else {
			fmt.Fprintf(b, "\t\t\treturn %s{\n", typeExpr)
			for _, f := range fields {
				if len(f.mutualTargets) > 0 {
					continue
				}
				fmt.Fprintf(b, "\t\t\t\t%s: %s.Draw(%s.%s),\n", f.name, srcName, recvName, f.name)
			}
			fmt.Fprintf(b, "\t\t\t}\n\t\t})\n\t}\n")
		}
		fmt.Fprintf(b, "\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, srcName, g.homunAlias, genTypeExpr)
		if tgt.isPtr {
			fmt.Fprintf(b, "\t\t%s := new(%s)\n", outVar, typeExpr)
			fmt.Fprintf(b, "\t\t%s.Node(%q, func() {\n", srcName, tgt.nodeLabel)
			for _, f := range fields {
				if len(f.mutualTargets) > 0 {
					var callArgs []string
					for _, mt := range f.mutualTargets {
						if mt == tgt {
							callArgs = append(callArgs, fmt.Sprintf("%s(%s, %s-1)", helperName, recvName, depthVar))
						} else {
							callArgs = append(callArgs, fmt.Sprintf("%s(Default%sGens(), %s-1)", g.mutualHelper[mt], mt.stem, depthVar))
						}
					}
					fmt.Fprintf(b, "\t\t\t%s.%s = %s.Draw(%s.%s(%s))\n", outVar, f.name, srcName, recvName, f.name, strings.Join(callArgs, ", "))
				} else {
					fmt.Fprintf(b, "\t\t\t%s.%s = %s.Draw(%s.%s)\n", outVar, f.name, srcName, recvName, f.name)
				}
			}
			fmt.Fprintf(b, "\t\t})\n")
			fmt.Fprintf(b, "\t\treturn %s\n\t})\n}\n\n", outVar)
		} else {
			fmt.Fprintf(b, "\t\tvar %s %s\n", outVar, typeExpr)
			fmt.Fprintf(b, "\t\t%s.Node(%q, func() {\n", srcName, tgt.nodeLabel)
			fmt.Fprintf(b, "\t\t\t%s = %s{\n", outVar, typeExpr)
			for _, f := range fields {
				if len(f.mutualTargets) > 0 {
					var callArgs []string
					for _, mt := range f.mutualTargets {
						if mt == tgt {
							callArgs = append(callArgs, fmt.Sprintf("%s(%s, %s-1)", helperName, recvName, depthVar))
						} else {
							callArgs = append(callArgs, fmt.Sprintf("%s(Default%sGens(), %s-1)", g.mutualHelper[mt], mt.stem, depthVar))
						}
					}
					fmt.Fprintf(b, "\t\t\t\t%s: %s.Draw(%s.%s(%s)),\n", f.name, srcName, recvName, f.name, strings.Join(callArgs, ", "))
				} else {
					fmt.Fprintf(b, "\t\t\t\t%s: %s.Draw(%s.%s),\n", f.name, srcName, recvName, f.name)
				}
			}
			fmt.Fprintf(b, "\t\t\t}\n\t\t})\n")
			fmt.Fprintf(b, "\t\treturn %s\n\t})\n}\n\n", outVar)
		}
	} else if !hasRecursiveField {
		fmt.Fprintf(b, "\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, srcName, g.homunAlias, genTypeExpr)
		if tgt.isPtr {
			usedLocals := make(map[string]bool, len(pkgReserved)+len(g.imports.byAlias)+4)
			for k := range pkgReserved {
				usedLocals[k] = true
			}
			for alias := range g.imports.byAlias {
				usedLocals[alias] = true
			}
			outVar := uniqueIdent("_out", usedLocals)
			fmt.Fprintf(b, "\t\t%s := new(%s)\n", outVar, typeExpr)
			for _, f := range fields {
				fmt.Fprintf(b, "\t\t%s.%s = %s.Draw(%s.%s)\n", outVar, f.name, srcName, recvName, f.name)
			}
			fmt.Fprintf(b, "\t\treturn %s\n\t})\n}\n\n", outVar)
		} else {
			fmt.Fprintf(b, "\t\treturn %s{\n", typeExpr)
			for _, f := range fields {
				fmt.Fprintf(b, "\t\t\t%s: %s.Draw(%s.%s),\n", f.name, srcName, recvName, f.name)
			}
			fmt.Fprintf(b, "\t\t}\n\t})\n}\n\n")
		}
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
		outVar := uniqueIdent("_out", usedLocals)
		fmt.Fprintf(b, "\t%s := %s.Custom(func(%s *%s.Source) %s {\n", baseVar, g.homunAlias, srcName, g.homunAlias, genTypeExpr)
		if tgt.isPtr {
			fmt.Fprintf(b, "\t\t%s := new(%s)\n", outVar, typeExpr)
			for _, f := range fields {
				if f.recursive {
					continue
				}
				fmt.Fprintf(b, "\t\t%s.%s = %s.Draw(%s.%s)\n", outVar, f.name, srcName, recvName, f.name)
			}
			fmt.Fprintf(b, "\t\treturn %s\n\t})\n", outVar)
		} else {
			fmt.Fprintf(b, "\t\treturn %s{\n", typeExpr)
			for _, f := range fields {
				if f.recursive {
					continue
				}
				fmt.Fprintf(b, "\t\t\t%s: %s.Draw(%s.%s),\n", f.name, srcName, recvName, f.name)
			}
			fmt.Fprintf(b, "\t\t}\n\t})\n")
		}
		fmt.Fprintf(b, "\treturn %s.Recursive(%s.%s, %s, func(%s %s.Gen[%s]) %s.Gen[%s] {\n",
			genAlias, recvName, depthField, baseVar, subName, g.homunAlias, genTypeExpr, g.homunAlias, genTypeExpr)
		recVars := make(map[string]string)
		for _, f := range fields {
			if f.recursive {
				v := uniqueIdent("_rec"+f.name, usedLocals)
				recVars[f.name] = v
				fmt.Fprintf(b, "\t\t%s := %s.%s(%s)\n", v, recvName, f.name, subName)
			}
		}
		fmt.Fprintf(b, "\t\treturn %s.Custom(func(%s *%s.Source) %s {\n", g.homunAlias, srcName, g.homunAlias, genTypeExpr)
		if tgt.isPtr {
			fmt.Fprintf(b, "\t\t\t%s := new(%s)\n", outVar, typeExpr)
			for _, f := range fields {
				if f.recursive {
					fmt.Fprintf(b, "\t\t\t%s.%s = %s.Draw(%s)\n", outVar, f.name, srcName, recVars[f.name])
				} else {
					fmt.Fprintf(b, "\t\t\t%s.%s = %s.Draw(%s.%s)\n", outVar, f.name, srcName, recvName, f.name)
				}
			}
			fmt.Fprintf(b, "\t\t\treturn %s\n\t\t})\n\t})\n}\n\n", outVar)
		} else {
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
	}

	return nil
}
