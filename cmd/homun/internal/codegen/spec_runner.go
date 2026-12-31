package codegen

import (
	"bytes"
	"fmt"
	"go/build/constraint"
	"go/format"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	specPkgPath          = "github.com/ironpark/homun/spec"
	defaultInPkgSpecOut  = "gen_homun_test.go"
	defaultExtPkgSpecOut = "ext_gen_homun_test.go"
)

type existingSpecOutput struct {
	absPath string
	relName string
	content []byte
	pkgName string
}

type specUnit struct {
	pkg             *packages.Package
	outPath         string
	absOutPath      string
	structTargets   []*structTarget
	statefulTargets []*statefulTarget
	isExtTest       bool
}

// runSpecMode discovers programmatic `github.com/ironpark/homun/spec` declarations in
// `*_test.go` files, validates them with positive Pass 1 + multi-file Pass 2 type-checking,
// and emits (or checks) `gen_homun_test.go` / `ext_gen_homun_test.go`.
func runSpecMode(opts Options) (string, []byte, error) {
	buildTags, buildExpr, err := parseBuildTags(opts.Tags)
	if err != nil {
		return "", nil, err
	}
	var expectedBuildKey string
	if buildExpr != "" {
		parsed, err := constraint.Parse("//go:build " + buildExpr)
		if err != nil {
			return "", nil, fmt.Errorf("homun gen: invalid build constraint %q: %w", buildExpr, err)
		}
		expectedBuildKey = canonicalConstraintKey(parsed)
	}
	var buildFlags []string
	if len(buildTags) > 0 {
		buildFlags = []string{"-tags=" + strings.Join(buildTags, ",")}
	}
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, fmt.Errorf("homun gen: resolve directory %s: %w", dir, err)
	}

	// Pre-scan all *.go files on disk in absDir to:
	//  1. Discover current real package names (so stale owned files after a package rename
	//     get stubbed with the new package name rather than causing "found packages old and new").
	//  2. Reject non-test files importing homun/spec, platform-suffixed spec files, and
	//     mismatched //go:build or // +build constraints on every host OS.
	diskInfo, err := scanDiskSpecFiles(absDir, expectedBuildKey, opts.Tags)
	if err != nil {
		return "", nil, err
	}

	// Only stub existing homun-gen-owned output files (carrying exact generatedHeader).
	// Legacy flag-mode files (`generatedHeader`) are NEVER stubbed so collisions stay visible.
	initialOverlay := make(map[string][]byte)
	existingOwned := make(map[string]existingSpecOutput)
	for _, entry := range []struct {
		relName    string
		curPkgName string
	}{
		{defaultInPkgSpecOut, diskInfo.inPkgName},
		{defaultExtPkgSpecOut, diskInfo.extPkgName},
	} {
		absPath := filepath.Join(absDir, entry.relName)
		data, exists, readErr := readRegularFileIfExists(absPath)
		if readErr != nil {
			if opts.Check {
				return filepath.Join(dir, entry.relName), nil, fmt.Errorf("%w: %s (%v)", ErrDrift, entry.relName, readErr)
			}
			return "", nil, fmt.Errorf("homun gen: cannot read %s: %w", entry.relName, readErr)
		}
		if exists && hasGeneratedHeader(data) {
			stubPkg := entry.curPkgName
			if stubPkg == "" {
				stubPkg = parsePackageClause(data)
			}
			existingOwned[absPath] = existingSpecOutput{
				absPath: absPath,
				relName: entry.relName,
				content: data,
				pkgName: stubPkg,
			}
			if stubPkg == "" {
				return "", nil, fmt.Errorf("homun gen: owned spec file %s has unreadable package clause", entry.relName)
			}
			var stub bytes.Buffer
			if buildExpr != "" {
				fmt.Fprintf(&stub, "//go:build %s\n\n", buildExpr)
			}
			fmt.Fprintf(&stub, "%s\n\npackage %s\n", generatedHeader, stubPkg)
			initialOverlay[absPath] = stub.Bytes()
		}
	}

	cfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedTypes |
			packages.NeedTypesSizes |
			packages.NeedSyntax |
			packages.NeedTypesInfo |
			packages.NeedForTest,
		Dir:        absDir,
		BuildFlags: buildFlags,
		Tests:      true,
		Overlay:    initialOverlay,
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		return "", nil, fmt.Errorf("homun gen: load package in %s: %w", dir, err)
	}
	if len(pkgs) == 0 {
		return "", nil, fmt.Errorf("homun gen: no Go packages found in %s", dir)
	}

	var plainPkg *packages.Package
	for _, p := range pkgs {
		if isSyntheticTestMain(p) {
			continue
		}
		if p.ForTest == "" {
			plainPkg = p
			break
		}
	}
	if plainPkg == nil {
		return "", nil, fmt.Errorf("homun gen: no non-test Go package found in %s (test-only directories without a production package are not supported)", dir)
	}
	var inPkgTest, extPkgTest *packages.Package
	for _, p := range pkgs {
		if isSyntheticTestMain(p) || p.ForTest == "" {
			continue
		}
		if p.Name == plainPkg.Name {
			inPkgTest = p
		} else {
			extPkgTest = p
		}
	}

	// Check production package and its transitive dependencies have zero errors and never import homun/spec.
	for _, f := range plainPkg.Syntax {
		for _, imp := range f.Imports {
			if unquoteImport(imp) == specPkgPath {
				pos := plainPkg.Fset.Position(imp.Pos())
				return "", nil, fmt.Errorf("homun gen: %s: %q may only be imported in *_test.go files (production zero-leak invariant)", pos, specPkgPath)
			}
		}
	}
	if len(plainPkg.Errors) > 0 {
		return "", nil, fmt.Errorf("homun gen: package %s has compile errors: %v", plainPkg.Name, plainPkg.Errors[0])
	}
	var depErr error
	packages.Visit([]*packages.Package{plainPkg}, func(p *packages.Package) bool {
		if depErr != nil {
			return false
		}
		if p != plainPkg && len(p.Errors) > 0 {
			depErr = fmt.Errorf("homun gen: dependency %s has compile errors: %v", p.PkgPath, p.Errors[0])
			return false
		}
		return true
	}, nil)
	if depErr != nil {
		return "", nil, depErr
	}

	// Ensure every on-disk *_test.go file importing homun/spec was included in the loaded
	// compilation units.
	loadedTestFiles := make(map[string]bool)
	for _, tp := range []*packages.Package{inPkgTest, extPkgTest} {
		if tp == nil {
			continue
		}
		for _, f := range tp.CompiledGoFiles {
			loadedTestFiles[filepath.Clean(f)] = true
		}
	}
	for _, specFile := range diskInfo.specTestFiles {
		if !loadedTestFiles[filepath.Clean(specFile)] {
			return "", nil, fmt.Errorf("homun gen: spec file %s is excluded from the active build context; remove platform/build restrictions or pass matching -tags",
				filepath.Base(specFile))
		}
	}

	var units []*specUnit
	if inPkgTest != nil {
		u, err := discoverSpecUnit(inPkgTest, dir, absDir, defaultInPkgSpecOut, false, existingOwned)
		if err != nil {
			return "", nil, err
		}
		if len(u.structTargets) > 0 || len(u.statefulTargets) > 0 {
			units = append(units, u)
		}
	}
	if extPkgTest != nil {
		u, err := discoverSpecUnit(extPkgTest, dir, absDir, defaultExtPkgSpecOut, true, existingOwned)
		if err != nil {
			return "", nil, err
		}
		if len(u.structTargets) > 0 || len(u.statefulTargets) > 0 {
			units = append(units, u)
		}
	}

	// Diagnose orphaned spec outputs when specs were removed.
	generatedAbs := make(map[string]bool, len(units))
	for _, u := range units {
		generatedAbs[u.absOutPath] = true
	}
	var orphanPaths []string
	for absPath := range existingOwned {
		if !generatedAbs[absPath] {
			orphanPaths = append(orphanPaths, absPath)
		}
	}
	slices.Sort(orphanPaths)
	if len(orphanPaths) > 0 {
		first := existingOwned[orphanPaths[0]]
		if opts.Check {
			return filepath.Join(dir, first.relName), nil, fmt.Errorf("%w: orphaned spec output %s has no remaining spec declarations; delete it", ErrDrift, first.relName)
		}
		return "", nil, fmt.Errorf("homun gen: orphaned spec output %s has no remaining spec declarations; delete it", first.relName)
	}

	if len(units) == 0 {
		return "", nil, fmt.Errorf("homun gen: no spec declarations found in %s (add `func _(x *MyStruct) { spec.Struct(x); ... }` or `func _(s MyIface) { spec.Stateful(s); ... }` in *_test.go)", dir)
	}

	// Emit all units deterministically into memory first.
	overlays := make(map[string][]byte, len(units))
	type renderedOutput struct {
		outPath    string
		absOutPath string
		formatted  []byte
	}
	outputs := make([]renderedOutput, 0, len(units))

	for _, u := range units {
		formatted, err := emitSpecUnit(u, buildExpr)
		if err != nil {
			return u.outPath, formatted, err
		}
		overlays[u.absOutPath] = formatted
		outputs = append(outputs, renderedOutput{
			outPath:    u.outPath,
			absOutPath: u.absOutPath,
			formatted:  formatted,
		})
	}

	// Pass 2: Mandatory multi-file go/types verification across ALL packages/test variants
	// and transitive dependencies before touching disk.
	if err := validateOutputsWithTypes(absDir, overlays, buildFlags); err != nil {
		return "", nil, err
	}

	if opts.Check {
		for _, out := range outputs {
			existing, exists, readErr := readRegularFileIfExists(out.outPath)
			if readErr != nil {
				return out.outPath, out.formatted, fmt.Errorf("%w: %s (%v)", ErrDrift, out.outPath, readErr)
			}
			if !exists {
				return out.outPath, out.formatted, fmt.Errorf("%w: %s (%v)", ErrDrift, out.outPath, os.ErrNotExist)
			}
			if !hasGeneratedHeader(existing) {
				return out.outPath, out.formatted, fmt.Errorf("homun gen: %s is not generated by homun gen (missing exact header %q)", out.outPath, generatedHeader)
			}
			if !bytes.Equal(existing, out.formatted) {
				return out.outPath, out.formatted, fmt.Errorf("%w: %s differs from freshly generated output", ErrDrift, out.outPath)
			}
		}
		return outputs[0].outPath, outputs[0].formatted, nil
	}

	// Safety guard + snapshot pre-existing files so multi-output writes can roll back
	// if a subsequent file write fails.
	type prevSnapshot struct {
		path    string
		existed bool
		data    []byte
	}
	snapshots := make([]prevSnapshot, len(outputs))
	for i, out := range outputs {
		existing, exists, readErr := readRegularFileIfExists(out.outPath)
		if readErr != nil {
			return "", nil, fmt.Errorf("homun gen: cannot verify existing file %s before overwrite: %w", out.outPath, readErr)
		}
		if exists && !hasGeneratedHeader(existing) {
			return "", nil, fmt.Errorf("homun gen: refusing to overwrite non-generated file %s (missing exact header %q)", out.outPath, generatedHeader)
		}
		snapshots[i] = prevSnapshot{path: out.outPath, existed: exists, data: existing}
	}

	for i, out := range outputs {
		if err := writeAtomic(out.outPath, out.formatted); err != nil {
			// Best-effort rollback of any previously committed outputs in this batch.
			for j := i - 1; j >= 0; j-- {
				if snapshots[j].existed {
					_ = writeAtomic(snapshots[j].path, snapshots[j].data)
				} else {
					_ = os.Remove(snapshots[j].path)
				}
			}
			return "", nil, err
		}
	}
	return outputs[0].outPath, outputs[0].formatted, nil
}

func isSyntheticTestMain(p *packages.Package) bool {
	if p == nil || p.Name != "main" || !strings.HasSuffix(p.ID, ".test") || p.ForTest != "" {
		return false
	}
	for _, gf := range p.GoFiles {
		if filepath.Base(gf) != "_testmain.go" {
			return false
		}
	}
	return true
}

func emitSpecUnit(u *specUnit, buildExpr string) ([]byte, error) {
	pkg := u.pkg
	reserved := map[string]bool{
		"m": true, "s": true, "g": true, "a": true, "b": true,
		"sut": true, "spec": true, "v": true,
		"args": true, "desc": true, "gens": true, "callArgs": true,
	}
	outScope := pkg.Types.Scope()
	for _, name := range outScope.Names() {
		reserved[name] = true
	}
	for _, st := range u.structTargets {
		if tps := typeParamsOf(st.typ); tps != nil {
			for tp := range tps.TypeParams() {
				reserved[tp.Obj().Name()] = true
			}
		}
	}
	for _, sf := range u.statefulTargets {
		if tps := typeParamsOf(sf.typ); tps != nil {
			for tp := range tps.TypeParams() {
				reserved[tp.Obj().Name()] = true
			}
		}
	}

	g := &generator{
		relPkg:             pkg.Types,
		sizes:              pkg.TypesSizes,
		outPkg:             pkg.Name,
		outPkgPath:         pkg.Types.Path(),
		outScope:           outScope,
		outFset:            pkg.Fset,
		imports:            newImportSet(reserved),
		siblingsByObj:      make(map[*types.TypeName]*structTarget, len(u.structTargets)),
		siblingsByOrigin:   make(map[*types.TypeName]*structTarget, len(u.structTargets)),
		siblingsByConcrete: make(map[string]*structTarget),
		ambiguousSiblings:  make(map[string][]string),
		siblingSet:         make(map[*structTarget]bool, len(u.structTargets)),
		declared:           make(map[string]bool),
		mutualSCC:          make(map[*structTarget]map[*structTarget]bool),
		mutualHelper:       make(map[*structTarget]string),
	}
	g.registerStructTargets(u.structTargets)
	g.homunAlias = g.imports.add("github.com/ironpark/homun", "homun")

	if err := g.analyzeSiblingSCCs(u.structTargets); err != nil {
		return nil, err
	}

	var body bytes.Buffer
	for _, st := range u.structTargets {
		if err := g.emitStruct(&body, st); err != nil {
			return nil, err
		}
	}
	for _, sf := range u.statefulTargets {
		if err := g.emitStateful(&body, sf); err != nil {
			return nil, err
		}
	}
	if g.needsMutableReflectHelper {
		g.emitMutableReflectHelper(&body)
	}
	if g.needsUnsafeBundleReflectHelper {
		g.emitUnsafeBundleReflectHelper(&body)
	}

	var full bytes.Buffer
	if buildExpr != "" {
		fmt.Fprintf(&full, "//go:build %s\n\n", buildExpr)
	}
	fmt.Fprintf(&full, "%s\n\n", generatedHeader)
	fmt.Fprintf(&full, "package %s\n\n", pkg.Name)
	g.imports.write(&full)
	fmt.Fprintf(&full, "var _ = %s.CodegenV1\n\n", g.homunAlias)
	full.Write(body.Bytes())

	formatted, err := format.Source(full.Bytes())
	if err != nil {
		return full.Bytes(), fmt.Errorf("homun gen: gofmt failed: %w\n--- raw output ---\n%s", err, full.String())
	}
	return formatted, nil
}
