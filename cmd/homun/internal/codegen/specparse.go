package codegen

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/constant"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"math"
	"os"
	"path/filepath"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/tools/go/packages"
)

const (
	specPkgPath          = "github.com/ironpark/homun/spec"
	defaultInPkgSpecOut  = "gen_homun_test.go"
	defaultExtPkgSpecOut = "ext_gen_homun_test.go"
)

var knownSpecFuncs = map[string]bool{
	"Struct":         true,
	"Stateful":       true,
	"Name":           true,
	"SkipUnexported": true,
	"Ignore":         true,
	"Range":          true,
	"Min":            true,
	"Max":            true,
	"TimeRange":      true,
	"TimeMin":        true,
	"TimeMax":        true,
	"Len":            true,
	"MinLen":         true,
	"MaxLen":         true,
	"Regex":          true,
	"OneOf":          true,
	"Custom":         true,
	"Skip":           true,
	"CustomArgs":     true,
	"Bundle":         true,
}

// Known Go GOOS and GOARCH values used to reject platform-specific spec filenames
// consistently on every host OS.
var knownGOOS = map[string]bool{
	"aix": true, "android": true, "darwin": true, "dragonfly": true, "freebsd": true,
	"hurd": true, "illumos": true, "ios": true, "js": true, "linux": true,
	"nacl": true, "netbsd": true, "openbsd": true, "plan9": true, "solaris": true,
	"wasip1": true, "windows": true, "zos": true, "unix": true,
}

var knownGOARCH = map[string]bool{
	"386": true, "amd64": true, "amd64p32": true, "arm": true, "armbe": true,
	"arm64": true, "arm64be": true, "loong64": true, "mips": true, "mipsle": true,
	"mips64": true, "mips64le": true, "mips64p32": true, "mips64p32le": true,
	"ppc": true, "ppc64": true, "ppc64le": true, "riscv": true, "riscv64": true,
	"s390": true, "s390x": true, "sparc": true, "sparc64": true, "wasm": true,
}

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
	if len(opts.SkipMethods) > 0 || len(opts.CustomArgs) > 0 || len(opts.Bundles) > 0 {
		return "", nil, errors.New("homun gen: -skip-methods, -custom-args, and -bundle require -stateful (in spec mode, use spec.Skip, spec.CustomArgs, and spec.Bundle)")
	}
	if opts.Out != "" {
		return "", nil, errors.New("homun gen: -out is not supported in spec discovery mode (spec outputs use fixed gen_homun_test.go / ext_gen_homun_test.go per package)")
	}
	if opts.Pkg != "" {
		return "", nil, errors.New("homun gen: -pkg is not supported in spec discovery mode (output package matches each spec file's package)")
	}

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

	// Only stub existing spec-owned output files (carrying exact specGeneratedHeader).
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
		if exists && hasSpecGeneratedHeader(data) {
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
			fmt.Fprintf(&stub, "%s\n\npackage %s\n", specGeneratedHeader, stubPkg)
			initialOverlay[absPath] = stub.Bytes()
		}
	}

	cfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedDeps |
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
		u, err := discoverSpecUnit(inPkgTest, plainPkg.PkgPath, dir, absDir, defaultInPkgSpecOut, false, existingOwned)
		if err != nil {
			return "", nil, err
		}
		if len(u.structTargets) > 0 || len(u.statefulTargets) > 0 {
			units = append(units, u)
		}
	}
	if extPkgTest != nil {
		u, err := discoverSpecUnit(extPkgTest, plainPkg.PkgPath, dir, absDir, defaultExtPkgSpecOut, true, existingOwned)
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
		return "", nil, fmt.Errorf("homun gen: no spec declarations found in %s (add `func _(x *MyStruct) { spec.Struct(x); ... }` in *_test.go, or specify -type/-stateful)", dir)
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
	if err := validateOutputsWithTypes(absDir, overlays, buildFlags, nil, true, true); err != nil {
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
			if !hasSpecGeneratedHeader(existing) {
				return out.outPath, out.formatted, fmt.Errorf("homun gen: %s is not spec-owned (missing exact header %q)", out.outPath, specGeneratedHeader)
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
		if exists && !hasSpecGeneratedHeader(existing) {
			return "", nil, fmt.Errorf("homun gen: refusing to overwrite file %s without exact spec-mode header (%s)", out.outPath, specGeneratedHeader)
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
	return p.Name == "main" && strings.HasSuffix(p.ID, ".test") && p.ForTest == ""
}

type diskScanResult struct {
	specTestFiles []string
	inPkgName     string
	extPkgName    string
}

// scanDiskSpecFiles inspects *.go files directly in absDir to:
//  1. Reject unreadable/symlinked *.go files instead of silently skipping them.
//  2. Reject non-test files importing homun/spec (even if excluded by build tags or carrying legacy headers).
//  3. Reject *_test.go spec files with platform-specific GOOS/GOARCH filename suffixes on EVERY host OS.
//  4. Verify //go:build and legacy // +build constraints match -tags after canonical normalization.
//  5. Record current non-owned internal and external package names for clean stubbing after package renames.
func scanDiskSpecFiles(absDir, expectedBuildKey, rawTagsFlag string) (diskScanResult, error) {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return diskScanResult{}, fmt.Errorf("homun gen: read dir %s: %w", absDir, err)
	}
	fset := token.NewFileSet()
	var res diskScanResult
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".go") {
			continue
		}
		fullPath := filepath.Join(absDir, name)
		data, exists, readErr := readRegularFileIfExists(fullPath)
		if readErr != nil {
			// Let the owned-output check below handle gen_homun_test.go / ext_gen_homun_test.go
			// so `-check` wraps symlink/non-regular output errors in ErrDrift consistently.
			if name == defaultInPkgSpecOut || name == defaultExtPkgSpecOut {
				continue
			}
			return diskScanResult{}, fmt.Errorf("homun gen: cannot read %s: %w", name, readErr)
		}
		if !exists {
			continue
		}
		// Skip ONLY the two fixed spec-owned outputs when they carry the exact spec header.
		if (name == defaultInPkgSpecOut || name == defaultExtPkgSpecOut) && hasSpecGeneratedHeader(data) {
			continue
		}
		f, parseErr := parser.ParseFile(fset, fullPath, data, parser.ImportsOnly|parser.ParseComments)
		if parseErr != nil {
			// Let packages.Load report detailed syntax errors.
			continue
		}
		if f.Name != nil && f.Name.Name != "" {
			if !strings.HasSuffix(name, "_test.go") {
				if res.inPkgName == "" {
					res.inPkgName = f.Name.Name
				}
			} else if res.inPkgName != "" && f.Name.Name != res.inPkgName {
				if res.extPkgName == "" {
					res.extPkgName = f.Name.Name
				}
			} else if strings.HasSuffix(f.Name.Name, "_test") {
				if res.extPkgName == "" {
					res.extPkgName = f.Name.Name
				}
			}
		}

		importsSpec := false
		for _, imp := range f.Imports {
			if unquoteImport(imp) == specPkgPath {
				importsSpec = true
				break
			}
		}
		if !importsSpec {
			continue
		}
		if !strings.HasSuffix(name, "_test.go") {
			return diskScanResult{}, fmt.Errorf("homun gen: %s: %q may only be imported in *_test.go files (production zero-leak invariant)", name, specPkgPath)
		}
		if suffix, hasPlatform := hasPlatformFilenameSuffix(name); hasPlatform {
			return diskScanResult{}, fmt.Errorf("homun gen: spec file %s has platform-specific filename suffix %q; remove the OS/arch suffix so generated spec output is portable across platforms", name, suffix)
		}
		fileConstraint, rawConstraint, err := extractFileBuildConstraint(data)
		if err != nil {
			return diskScanResult{}, fmt.Errorf("homun gen: %s: %w", name, err)
		}
		fileBuildKey := ""
		if fileConstraint != nil {
			fileBuildKey = canonicalConstraintKey(fileConstraint)
		}
		if fileBuildKey != expectedBuildKey {
			if expectedBuildKey == "" {
				return diskScanResult{}, fmt.Errorf("homun gen: spec file %s has build constraint %q which does not match unconditional generation (remove build tag or pass matching -tags)", name, rawConstraint)
			}
			return diskScanResult{}, fmt.Errorf("homun gen: spec file %s has build constraint %q which does not match -tags=%q (all spec files must share the same build context)", name, rawConstraint, rawTagsFlag)
		}
		res.specTestFiles = append(res.specTestFiles, fullPath)
	}
	slices.Sort(res.specTestFiles)
	return res, nil
}

// hasPlatformFilenameSuffix checks Go's filename GOOS/GOARCH constraint rules
// (e.g. foo_linux_test.go, foo_arm64_test.go, foo_darwin_arm64_test.go).
func hasPlatformFilenameSuffix(filename string) (string, bool) {
	stem := strings.TrimSuffix(filename, ".go")
	stem = strings.TrimSuffix(stem, "_test")
	parts := strings.Split(stem, "_")
	if len(parts) < 2 {
		return "", false
	}
	last := parts[len(parts)-1]
	if len(parts) >= 3 {
		prev := parts[len(parts)-2]
		if knownGOOS[prev] && knownGOARCH[last] {
			return "_" + prev + "_" + last, true
		}
	}
	if knownGOOS[last] || knownGOARCH[last] {
		return "_" + last, true
	}
	return "", false
}

// extractFileBuildConstraint parses //go:build or legacy // +build constraints
// appearing before the package clause.
func extractFileBuildConstraint(src []byte) (constraint.Expr, string, error) {
	var goBuild constraint.Expr
	var goBuildRaw string
	var plusBuilds []constraint.Expr
	var plusRaw []string

	rest := src
	for len(rest) > 0 {
		line, after, found := bytes.Cut(rest, []byte("\n"))
		trimmed := strings.TrimSpace(string(line))
		if strings.HasPrefix(trimmed, "package ") {
			break
		}
		if constraint.IsGoBuild(trimmed) {
			expr, err := constraint.Parse(trimmed)
			if err != nil {
				return nil, trimmed, fmt.Errorf("invalid build constraint %q: %w", trimmed, err)
			}
			goBuild = expr
			goBuildRaw = trimmed
		} else if constraint.IsPlusBuild(trimmed) {
			expr, err := constraint.Parse(trimmed)
			if err != nil {
				return nil, trimmed, fmt.Errorf("invalid build constraint %q: %w", trimmed, err)
			}
			plusBuilds = append(plusBuilds, expr)
			plusRaw = append(plusRaw, trimmed)
		}
		if !found {
			break
		}
		rest = after
	}
	if goBuild != nil {
		return goBuild, goBuildRaw, nil
	}
	if len(plusBuilds) == 0 {
		return nil, "", nil
	}
	combined := plusBuilds[0]
	for _, next := range plusBuilds[1:] {
		combined = &constraint.AndExpr{X: combined, Y: next}
	}
	return combined, strings.Join(plusRaw, "; "), nil
}

// canonicalConstraintKey normalizes conjunctions of build tags (sorting terms and
// deduplicating) so `-tags=b,a` and `//go:build a && b` compare equal.
func canonicalConstraintKey(expr constraint.Expr) string {
	if expr == nil {
		return ""
	}
	var terms []string
	var flatten func(constraint.Expr)
	flatten = func(e constraint.Expr) {
		switch x := e.(type) {
		case *constraint.AndExpr:
			flatten(x.X)
			flatten(x.Y)
		default:
			terms = append(terms, x.String())
		}
	}
	flatten(expr)
	slices.Sort(terms)
	terms = slices.Compact(terms)
	return strings.Join(terms, " && ")
}

func unquoteImport(imp *ast.ImportSpec) string {
	if imp == nil || imp.Path == nil {
		return ""
	}
	s, err := strconv.Unquote(imp.Path.Value)
	if err != nil {
		return ""
	}
	return s
}

func discoverSpecUnit(pkg *packages.Package, plainPkgPath, dir, absDir, outRelName string, isExtTest bool, existingOwned map[string]existingSpecOutput) (*specUnit, error) {
	// Reject any parse or package list errors in this compilation unit immediately.
	for _, e := range pkg.Errors {
		switch e.Kind {
		case packages.ParseError, packages.ListError:
			return nil, fmt.Errorf("homun gen: %s: %s", e.Pos, e.Msg)
		}
	}

	unit := &specUnit{
		pkg:        pkg,
		outPath:    filepath.Join(dir, outRelName),
		absOutPath: filepath.Join(absDir, outRelName),
		isExtTest:  isExtTest,
	}

	seenCanonicalStruct := make(map[string]string) // canonical key -> first file:line
	seenCanonicalIface := make(map[string]string)
	seenStructStem := make(map[string]string)
	seenIfaceStem := make(map[string]string)

	for _, file := range pkg.Syntax {
		fname := filepath.Clean(pkg.Fset.File(file.Pos()).Name())
		if !strings.HasSuffix(fname, "_test.go") {
			continue
		}
		if _, isStub := existingOwned[fname]; isStub {
			continue
		}

		specAliases, dotImported := findSpecImportAliases(file)

		// Reject any spec call or first-class spec function reference outside top-level `func _`.
		if err := rejectMisplacedSpecRefs(pkg, file, specAliases, dotImported); err != nil {
			return nil, err
		}

		for _, decl := range file.Decls {
			fnDecl, ok := decl.(*ast.FuncDecl)
			if !ok || fnDecl.Name == nil || fnDecl.Name.Name != "_" {
				continue
			}
			if fnDecl.Body == nil {
				continue
			}
			if !bodyReferencesSpec(pkg, fnDecl.Body, specAliases, dotImported) {
				continue
			}

			// Validate blank function signature.
			pos := pkg.Fset.Position(fnDecl.Pos())
			if fnDecl.Recv != nil {
				return nil, fmt.Errorf("homun gen: %s: spec declaration must be a top-level function without a receiver", pos)
			}
			if fnDecl.Type.Results != nil && len(fnDecl.Type.Results.List) > 0 {
				return nil, fmt.Errorf("homun gen: %s: spec declaration `func _` must not declare return values", pos)
			}
			paramIdent, paramObj, err := extractSingleSpecParam(pkg, fnDecl)
			if err != nil {
				return nil, err
			}
			if len(fnDecl.Body.List) == 0 {
				return nil, fmt.Errorf("homun gen: %s: empty spec declaration", pos)
			}

			// Extract type params declared on `func _[P1 C1, ...]`.
			funcTPs, err := extractFuncTypeParams(pkg, fnDecl)
			if err != nil {
				return nil, err
			}

			// First statement MUST be `spec.Struct(param, opts...)` or `spec.Stateful(param, opts...)`.
			markerCall, markerName, err := parseLeadingMarker(pkg, fnDecl.Body.List[0], paramIdent, paramObj, specAliases, dotImported)
			if err != nil {
				return nil, err
			}

			switch markerName {
			case "Struct":
				tgt, err := parseStructSpec(pkg, plainPkgPath, fnDecl, paramObj, funcTPs, markerCall, specAliases, dotImported)
				if err != nil {
					return nil, err
				}
				ck := canonicalTargetKey(tgt.typ)
				if prev, dup := seenCanonicalStruct[ck]; dup {
					return nil, fmt.Errorf("homun gen: %s: duplicate spec.Struct for %s (already declared at %s)", pos, tgt.obj.Name(), prev)
				}
				seenCanonicalStruct[ck] = pos.String()
				if prev, dup := seenStructStem[tgt.stem]; dup {
					return nil, fmt.Errorf("homun gen: %s: duplicate generated stem %q (already declared at %s; disambiguate with spec.Name(...))", pos, tgt.stem, prev)
				}
				seenStructStem[tgt.stem] = pos.String()
				unit.structTargets = append(unit.structTargets, tgt)

			case "Stateful":
				tgt, err := parseStatefulSpec(pkg, fnDecl, paramObj, funcTPs, markerCall, specAliases, dotImported)
				if err != nil {
					return nil, err
				}
				ck := canonicalTargetKey(tgt.typ)
				if prev, dup := seenCanonicalIface[ck]; dup {
					return nil, fmt.Errorf("homun gen: %s: duplicate spec.Stateful for %s (already declared at %s)", pos, tgt.obj.Name(), prev)
				}
				seenCanonicalIface[ck] = pos.String()
				if prev, dup := seenIfaceStem[tgt.stem]; dup {
					return nil, fmt.Errorf("homun gen: %s: duplicate generated stateful stem %q (already declared at %s; disambiguate with spec.Name(...))", pos, tgt.stem, prev)
				}
				seenIfaceStem[tgt.stem] = pos.String()
				unit.statefulTargets = append(unit.statefulTargets, tgt)

			default:
				return nil, fmt.Errorf("homun gen: %s: spec declaration must begin with spec.Struct or spec.Stateful, got spec.%s", pos, markerName)
			}
		}
	}

	// Deterministic ordering by generated stem (independent of file name or position).
	slices.SortFunc(unit.structTargets, func(a, b *structTarget) int {
		return strings.Compare(a.stem, b.stem)
	})
	slices.SortFunc(unit.statefulTargets, func(a, b *statefulTarget) int {
		return strings.Compare(a.stem, b.stem)
	})
	return unit, nil
}

func findSpecImportAliases(file *ast.File) (aliases map[string]bool, dotImported bool) {
	aliases = make(map[string]bool)
	for _, imp := range file.Imports {
		if unquoteImport(imp) != specPkgPath {
			continue
		}
		if imp.Name == nil {
			aliases["spec"] = true
		} else if imp.Name.Name == "." {
			dotImported = true
		} else if imp.Name.Name != "_" {
			aliases[imp.Name.Name] = true
		}
	}
	return aliases, dotImported
}

func rejectMisplacedSpecRefs(pkg *packages.Package, file *ast.File, specAliases map[string]bool, dotImported bool) error {
	for _, decl := range file.Decls {
		if fnDecl, ok := decl.(*ast.FuncDecl); ok && fnDecl.Name != nil && fnDecl.Name.Name == "_" && fnDecl.Recv == nil {
			continue
		}
		var badErr error
		ast.Inspect(decl, func(n ast.Node) bool {
			if badErr != nil {
				return false
			}
			switch x := n.(type) {
			case *ast.CallExpr:
				if name, isSpec := identifySpecCallCandidate(pkg, x, specAliases, dotImported); isSpec {
					pos := pkg.Fset.Position(x.Pos())
					badErr = fmt.Errorf("homun gen: %s: spec.%s must be declared inside a top-level `func _(x *T)` or `func _[P any](x *T[P])` spec function", pos, name)
					return false
				}
			case *ast.Ident:
				if obj := pkg.TypesInfo.Uses[x]; obj != nil {
					if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == specPkgPath {
						pos := pkg.Fset.Position(x.Pos())
						badErr = fmt.Errorf("homun gen: %s: spec.%s cannot be referenced as a value outside a top-level `func _` spec function", pos, fn.Name())
						return false
					}
				}
			}
			return true
		})
		if badErr != nil {
			return badErr
		}
	}
	return nil
}

func bodyReferencesSpec(pkg *packages.Package, body *ast.BlockStmt, specAliases map[string]bool, dotImported bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch x := n.(type) {
		case *ast.CallExpr:
			if _, ok := identifySpecCallCandidate(pkg, x, specAliases, dotImported); ok {
				found = true
				return false
			}
		case *ast.SelectorExpr:
			if id, ok := x.X.(*ast.Ident); ok && specAliases[id.Name] {
				if obj := pkg.TypesInfo.Uses[id]; obj == nil {
					found = true
					return false
				} else if pn, ok := obj.(*types.PkgName); ok && pn.Imported().Path() == specPkgPath {
					found = true
					return false
				}
			}
		case *ast.Ident:
			if obj := pkg.TypesInfo.Uses[x]; obj != nil {
				if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == specPkgPath {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

// identifySpecCallCandidate detects both resolved calls to github.com/ironpark/homun/spec
// and unresolved syntactic calls targeting an alias of that import (so typos like spec.Strcut
// never silently disappear during Pass 1, while dot-imported local shadowing funcs are ignored).
func identifySpecCallCandidate(pkg *packages.Package, call *ast.CallExpr, specAliases map[string]bool, dotImported bool) (string, bool) {
	fun := unwrapIndexExpr(call.Fun)
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		if obj := pkg.TypesInfo.Uses[f.Sel]; obj != nil {
			if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == specPkgPath {
				return fn.Name(), true
			}
		}
		if id, ok := f.X.(*ast.Ident); ok && specAliases[id.Name] {
			if obj := pkg.TypesInfo.Uses[id]; obj == nil {
				return f.Sel.Name, true
			} else if pn, ok := obj.(*types.PkgName); ok && pn.Imported().Path() == specPkgPath {
				return f.Sel.Name, true
			}
		}
	case *ast.Ident:
		if obj := pkg.TypesInfo.Uses[f]; obj != nil {
			if fn, ok := obj.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() == specPkgPath {
				return fn.Name(), true
			}
			// Resolved to a non-spec symbol (e.g. a shadowing local func `Len`): NOT a spec call.
			return "", false
		}
		if dotImported && knownSpecFuncs[f.Name] {
			return f.Name, true
		}
	}
	return "", false
}

// resolveSpecFunc strictly resolves call to a known *types.Func in github.com/ironpark/homun/spec
// and performs positive validation on its arity, Instances entry, and all argument types.
func resolveSpecFunc(pkg *packages.Package, call *ast.CallExpr, specAliases map[string]bool, dotImported bool) (string, error) {
	pos := pkg.Fset.Position(call.Pos())
	if call.Ellipsis.IsValid() {
		return "", fmt.Errorf("homun gen: %s: variadic slice expansion `...` is not supported in spec declarations", pos)
	}
	fun := unwrapIndexExpr(call.Fun)
	var calleeIdent *ast.Ident
	switch f := fun.(type) {
	case *ast.SelectorExpr:
		calleeIdent = f.Sel
		if id, ok := f.X.(*ast.Ident); ok {
			if obj := pkg.TypesInfo.Uses[id]; obj != nil {
				if pn, ok := obj.(*types.PkgName); !ok || pn.Imported().Path() != specPkgPath {
					if isBundleSpecBindCall(pkg, f) {
						return "", fmt.Errorf("homun gen: %s: assign `pool := spec.Bundle(...)` to a local variable before calling `.%s(...)`", pos, f.Sel.Name)
					}
					return "", fmt.Errorf("homun gen: %s: call does not resolve to %q", pos, specPkgPath)
				}
			}
		} else if isBundleSpecBindCall(pkg, f) {
			return "", fmt.Errorf("homun gen: %s: assign `pool := spec.Bundle(...)` to a local variable before calling `.%s(...)`", pos, f.Sel.Name)
		}
	case *ast.Ident:
		calleeIdent = f
	default:
		return "", fmt.Errorf("homun gen: %s: unsupported statement in spec declaration (expected spec.<Func>(...))", pos)
	}

	obj := pkg.TypesInfo.Uses[calleeIdent]
	if obj == nil {
		if cand, ok := identifySpecCallCandidate(pkg, call, specAliases, dotImported); ok {
			return "", fmt.Errorf("homun gen: %s: unresolved call spec.%s (check spelling, imports, or upgrade the homun CLI)", pos, cand)
		}
		return "", fmt.Errorf("homun gen: %s: unresolved call %s in spec declaration", pos, calleeIdent.Name)
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != specPkgPath {
		return "", fmt.Errorf("homun gen: %s: only %q calls are allowed inside a spec declaration", pos, specPkgPath)
	}
	if fn.Name() == "Bind" || fn.Name() == "BindMixed" {
		return "", fmt.Errorf("homun gen: %s: assign `pool := spec.Bundle(...)` to a local variable before calling `.%s(...)`", pos, fn.Name())
	}
	if !knownSpecFuncs[fn.Name()] {
		return "", fmt.Errorf("homun gen: %s: unsupported spec.%s (upgrade the homun CLI)", pos, fn.Name())
	}

	// Strict arity check against the resolved function signature (prevents any panics
	// on malformed calls like spec.Name() or spec.Range(&o.N, 1)).
	sig, ok := fn.Type().(*types.Signature)
	if !ok {
		return "", fmt.Errorf("homun gen: %s: unexpected non-signature type for spec.%s", pos, fn.Name())
	}
	nParams := sig.Params().Len()
	if sig.Variadic() {
		if len(call.Args) < nParams-1 {
			return "", fmt.Errorf("homun gen: %s: spec.%s expects at least %d argument(s), got %d", pos, fn.Name(), nParams-1, len(call.Args))
		}
	} else {
		if len(call.Args) != nParams {
			return "", fmt.Errorf("homun gen: %s: spec.%s expects %d argument(s), got %d", pos, fn.Name(), nParams, len(call.Args))
		}
	}

	// Positive validation: verify generic instantiation has no Typ[Invalid].
	if inst, ok := pkg.TypesInfo.Instances[calleeIdent]; ok {
		if inst.Type == nil || hasInvalidType(inst.Type, map[types.Type]bool{}) {
			return "", fmt.Errorf("homun gen: %s: spec.%s has invalid instantiated type (check imports and type errors)", pos, fn.Name())
		}
		if inst.TypeArgs != nil {
			for ta := range inst.TypeArgs.Types() {
				if hasInvalidType(ta, map[types.Type]bool{}) {
					return "", fmt.Errorf("homun gen: %s: spec.%s has invalid type argument", pos, fn.Name())
				}
			}
		}
	} else if sig.TypeParams() != nil && sig.TypeParams().Len() > 0 {
		return "", fmt.Errorf("homun gen: %s: spec.%s failed type inference (check argument types)", pos, fn.Name())
	}

	// Positive validation: every argument must have a recorded non-invalid type.
	for i, arg := range call.Args {
		tv, ok := pkg.TypesInfo.Types[arg]
		if !ok || tv.Type == nil || hasInvalidType(tv.Type, map[types.Type]bool{}) {
			return "", fmt.Errorf("homun gen: %s: spec.%s argument %d has unresolved or invalid type", pos, fn.Name(), i+1)
		}
	}

	return fn.Name(), nil
}

func isBundleSpecBindCall(pkg *packages.Package, sel *ast.SelectorExpr) bool {
	if sel.Sel.Name != "Bind" && sel.Sel.Name != "BindMixed" {
		return false
	}
	tv, ok := pkg.TypesInfo.Types[sel.X]
	if !ok || tv.Type == nil {
		return false
	}
	named, ok := types.Unalias(tv.Type).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == specPkgPath && named.Obj().Name() == "BundleSpec"
}

func unwrapIndexExpr(expr ast.Expr) ast.Expr {
	switch e := expr.(type) {
	case *ast.IndexExpr:
		return e.X
	case *ast.IndexListExpr:
		return e.X
	default:
		return expr
	}
}

func hasInvalidType(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return true
	}
	if t == types.Typ[types.Invalid] {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	switch x := t.(type) {
	case *types.Basic:
		return x.Kind() == types.Invalid
	case *types.Alias:
		if targs := x.TypeArgs(); targs != nil {
			for ta := range targs.Types() {
				if hasInvalidType(ta, seen) {
					return true
				}
			}
		}
		return hasInvalidType(x.Rhs(), seen)
	case *types.Named:
		if targs := x.TypeArgs(); targs != nil {
			for ta := range targs.Types() {
				if hasInvalidType(ta, seen) {
					return true
				}
			}
		}
		orig := x.Origin()
		if !seen[orig] {
			seen[orig] = true
			if hasInvalidType(orig.Underlying(), seen) {
				return true
			}
		}
		return false
	case *types.Pointer:
		return hasInvalidType(x.Elem(), seen)
	case *types.Slice:
		return hasInvalidType(x.Elem(), seen)
	case *types.Array:
		return hasInvalidType(x.Elem(), seen)
	case *types.Map:
		return hasInvalidType(x.Key(), seen) || hasInvalidType(x.Elem(), seen)
	case *types.Chan:
		return hasInvalidType(x.Elem(), seen)
	case *types.Signature:
		if x.Params() != nil {
			for p := range x.Params().Variables() {
				if hasInvalidType(p.Type(), seen) {
					return true
				}
			}
		}
		if x.Results() != nil {
			for r := range x.Results().Variables() {
				if hasInvalidType(r.Type(), seen) {
					return true
				}
			}
		}
		return false
	case *types.Struct:
		for f := range x.Fields() {
			if hasInvalidType(f.Type(), seen) {
				return true
			}
		}
		return false
	case *types.Interface:
		for m := range x.Methods() {
			if hasInvalidType(m.Type(), seen) {
				return true
			}
		}
		return false
	}
	return false
}

func extractSingleSpecParam(pkg *packages.Package, fnDecl *ast.FuncDecl) (*ast.Ident, *types.Var, error) {
	pos := pkg.Fset.Position(fnDecl.Pos())
	params := fnDecl.Type.Params
	if params == nil || len(params.List) != 1 || len(params.List[0].Names) != 1 {
		return nil, nil, fmt.Errorf("homun gen: %s: spec declaration `func _` must take exactly one named parameter (e.g. `func _(o *Order)`)", pos)
	}
	if _, isEllipsis := params.List[0].Type.(*ast.Ellipsis); isEllipsis {
		return nil, nil, fmt.Errorf("homun gen: %s: spec declaration parameter must not be variadic", pos)
	}
	ident := params.List[0].Names[0]
	if ident.Name == "_" {
		return nil, nil, fmt.Errorf("homun gen: %s: spec declaration parameter must be named (not `_`)", pos)
	}
	obj, ok := pkg.TypesInfo.Defs[ident].(*types.Var)
	if !ok || obj == nil || hasInvalidType(obj.Type(), map[types.Type]bool{}) {
		return nil, nil, fmt.Errorf("homun gen: %s: spec parameter %q has unresolved or invalid type", pos, ident.Name)
	}
	return ident, obj, nil
}

func extractFuncTypeParams(pkg *packages.Package, fnDecl *ast.FuncDecl) ([]*types.TypeParam, error) {
	if fnDecl.Type.TypeParams == nil || len(fnDecl.Type.TypeParams.List) == 0 {
		return nil, nil
	}
	var out []*types.TypeParam
	for _, field := range fnDecl.Type.TypeParams.List {
		for _, ident := range field.Names {
			tn, ok := pkg.TypesInfo.Defs[ident].(*types.TypeName)
			if !ok || tn == nil {
				return nil, fmt.Errorf("homun gen: %s: unresolved type parameter %q", pkg.Fset.Position(ident.Pos()), ident.Name)
			}
			tp, ok := tn.Type().(*types.TypeParam)
			if !ok || hasInvalidType(tp.Constraint(), map[types.Type]bool{}) {
				return nil, fmt.Errorf("homun gen: %s: invalid type parameter %q", pkg.Fset.Position(ident.Pos()), ident.Name)
			}
			out = append(out, tp)
		}
	}
	return out, nil
}

func parseLeadingMarker(pkg *packages.Package, stmt ast.Stmt, paramIdent *ast.Ident, paramObj *types.Var, specAliases map[string]bool, dotImported bool) (*ast.CallExpr, string, error) {
	pos := pkg.Fset.Position(stmt.Pos())
	exprStmt, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return nil, "", fmt.Errorf("homun gen: %s: first statement in spec `func _` must be `spec.Struct(%s, ...)` or `spec.Stateful(%s, ...)`", pos, paramIdent.Name, paramIdent.Name)
	}
	call, ok := exprStmt.X.(*ast.CallExpr)
	if !ok {
		return nil, "", fmt.Errorf("homun gen: %s: first statement in spec `func _` must be `spec.Struct(%s, ...)` or `spec.Stateful(%s, ...)`", pos, paramIdent.Name, paramIdent.Name)
	}
	name, err := resolveSpecFunc(pkg, call, specAliases, dotImported)
	if err != nil {
		return nil, "", err
	}
	if name != "Struct" && name != "Stateful" {
		return nil, "", fmt.Errorf("homun gen: %s: first statement in spec `func _` must be `spec.Struct(%s, ...)` or `spec.Stateful(%s, ...)`, got `spec.%s`", pos, paramIdent.Name, paramIdent.Name, name)
	}
	if len(call.Args) == 0 {
		return nil, "", fmt.Errorf("homun gen: %s: spec.%s requires target parameter %q as first argument", pos, name, paramIdent.Name)
	}
	argIdent, ok := call.Args[0].(*ast.Ident)
	if !ok || pkg.TypesInfo.Uses[argIdent] != paramObj {
		return nil, "", fmt.Errorf("homun gen: %s: first argument to spec.%s must be the spec parameter %q", pos, name, paramIdent.Name)
	}
	return call, name, nil
}

// extractTargetTypeName resolves the target *types.TypeName and its canonical uninstantiated
// type from targetTyp, enforcing 1-to-1 ordered type parameter matching for generic specs.
func extractTargetTypeName(pkg *packages.Package, pos token.Pos, targetTyp types.Type, funcTPs []*types.TypeParam) (*types.TypeName, types.Type, error) {
	p := pkg.Fset.Position(pos)
	switch x := targetTyp.(type) {
	case *types.Alias:
		targs := x.TypeArgs()
		if err := verifyTypeParamMatch(p, x.Obj().Name(), targs, funcTPs); err != nil {
			return nil, nil, err
		}
		return x.Obj(), x.Obj().Type(), nil
	case *types.Named:
		targs := x.TypeArgs()
		if err := verifyTypeParamMatch(p, x.Obj().Name(), targs, funcTPs); err != nil {
			return nil, nil, err
		}
		return x.Obj(), x.Origin(), nil
	default:
		return nil, nil, fmt.Errorf("homun gen: %s: spec target must be a named struct or interface type, got %s", p, targetTyp)
	}
}

func verifyTypeParamMatch(pos token.Position, name string, targs *types.TypeList, funcTPs []*types.TypeParam) error {
	if len(funcTPs) == 0 {
		if targs != nil && targs.Len() > 0 {
			return fmt.Errorf("homun gen: %s: concrete generic instantiation %s[...] is not supported yet; write a generic spec `func _[T ...](x *%s[T])` or declare a type alias", pos, name, name)
		}
		return nil
	}
	if targs == nil || targs.Len() != len(funcTPs) {
		return fmt.Errorf("homun gen: %s: generic spec type arguments on %s must match `func _` type parameters 1-to-1 in declaration order", pos, name)
	}
	for i, tp := range funcTPs {
		if !types.Identical(targs.At(i), tp) {
			return fmt.Errorf("homun gen: %s: generic spec type argument %d on %s must be %s (in declaration order; partial, reordered, or repeated instantiations are not supported)", pos, i+1, name, tp.Obj().Name())
		}
	}
	return nil
}

func canonicalTargetKey(t types.Type) string {
	return canonicalSCCKey(t)
}

func buildFuncToDeclTPMap(funcTPs []*types.TypeParam, declTyp types.Type) map[*types.TypeParam]types.Type {
	if len(funcTPs) == 0 {
		return nil
	}
	declTPs := typeParamsOf(declTyp)
	if declTPs == nil || declTPs.Len() != len(funcTPs) {
		return nil
	}
	m := make(map[*types.TypeParam]types.Type, len(funcTPs))
	for i, ftp := range funcTPs {
		m[ftp] = declTPs.At(i)
	}
	return m
}

// substituteTypeParams recursively replaces spec-function type parameters (e.g. `E`)
// with the target declaration's canonical type parameters (e.g. `T`) so emitted
// `spec.Custom` generic type arguments bind cleanly in `Default<Stem>Gens[T any]`.
func substituteTypeParams(t types.Type, tpMap map[*types.TypeParam]types.Type) types.Type {
	if len(tpMap) == 0 || t == nil {
		return t
	}
	switch x := t.(type) {
	case *types.TypeParam:
		if repl, ok := tpMap[x]; ok {
			return repl
		}
		return x
	case *types.Pointer:
		elem := substituteTypeParams(x.Elem(), tpMap)
		if elem == x.Elem() {
			return x
		}
		return types.NewPointer(elem)
	case *types.Slice:
		elem := substituteTypeParams(x.Elem(), tpMap)
		if elem == x.Elem() {
			return x
		}
		return types.NewSlice(elem)
	case *types.Array:
		elem := substituteTypeParams(x.Elem(), tpMap)
		if elem == x.Elem() {
			return x
		}
		return types.NewArray(elem, x.Len())
	case *types.Map:
		k := substituteTypeParams(x.Key(), tpMap)
		v := substituteTypeParams(x.Elem(), tpMap)
		if k == x.Key() && v == x.Elem() {
			return x
		}
		return types.NewMap(k, v)
	case *types.Chan:
		elem := substituteTypeParams(x.Elem(), tpMap)
		if elem == x.Elem() {
			return x
		}
		return types.NewChan(x.Dir(), elem)
	case *types.Alias:
		targs := x.TypeArgs()
		if targs == nil || targs.Len() == 0 {
			return x
		}
		newArgs := make([]types.Type, targs.Len())
		changed := false
		for i := range targs.Len() {
			a := targs.At(i)
			na := substituteTypeParams(a, tpMap)
			newArgs[i] = na
			if na != a {
				changed = true
			}
		}
		if !changed {
			return x
		}
		if inst, err := types.Instantiate(nil, x.Origin(), newArgs, false); err == nil {
			return inst
		}
		return x
	case *types.Named:
		targs := x.TypeArgs()
		if targs == nil || targs.Len() == 0 {
			return x
		}
		newArgs := make([]types.Type, targs.Len())
		changed := false
		for i := range targs.Len() {
			a := targs.At(i)
			na := substituteTypeParams(a, tpMap)
			newArgs[i] = na
			if na != a {
				changed = true
			}
		}
		if !changed {
			return x
		}
		if inst, err := types.Instantiate(nil, x.Origin(), newArgs, false); err == nil {
			return inst
		}
		return x
	default:
		return t
	}
}

func parseStructSpec(
	pkg *packages.Package,
	plainPkgPath string,
	fnDecl *ast.FuncDecl,
	paramObj *types.Var,
	funcTPs []*types.TypeParam,
	markerCall *ast.CallExpr,
	specAliases map[string]bool,
	dotImported bool,
) (*structTarget, error) {
	pos := pkg.Fset.Position(fnDecl.Pos())
	ptr, ok := types.Unalias(paramObj.Type()).(*types.Pointer)
	if !ok {
		return nil, fmt.Errorf("homun gen: %s: spec.Struct parameter must be a pointer to a struct (e.g. `func _(o *Order)`)", pos)
	}
	tn, declTyp, err := extractTargetTypeName(pkg, fnDecl.Pos(), ptr.Elem(), funcTPs)
	if err != nil {
		return nil, err
	}
	unaliased := types.Unalias(declTyp)
	st, ok := unaliased.Underlying().(*types.Struct)
	if !ok {
		return nil, fmt.Errorf("homun gen: %s: spec.Struct target %s is not a struct type", pos, tn.Name())
	}

	// Positive validation: ensure no struct field has Typ[Invalid] (e.g. test-only struct
	// referencing an ungenerated symbol).
	for i := range st.NumFields() {
		if hasInvalidType(st.Field(i).Type(), map[types.Type]bool{}) {
			return nil, fmt.Errorf("homun gen: %s: struct %s field %s has unresolved or invalid type", pos, tn.Name(), st.Field(i).Name())
		}
	}

	// Strict tag-mix policy for structs declared in the current package (where the author
	// owns the struct and can remove tags). External-package structs may carry tags the
	// caller cannot edit, so spec.Struct cleanly overrides them.
	if tn.Pkg() != nil && tn.Pkg().Path() == plainPkgPath {
		if err := checkNoStructTagMix(pos, paramObj.Name(), tn.Name(), st); err != nil {
			return nil, err
		}
	}

	tpMap := buildFuncToDeclTPMap(funcTPs, declTyp)

	tgt := &structTarget{
		stem:        tn.Name(),
		nodeLabel:   tn.Name(),
		obj:         tn,
		typ:         declTyp,
		constraints: make(map[int]FieldConstraint),
		fromSpec:    true,
	}

	// Parse StructOption arguments on spec.Struct(o, opts...).
	seenName := false
	seenSkipUnexp := false
	for _, optExpr := range markerCall.Args[1:] {
		optCall, ok := optExpr.(*ast.CallExpr)
		if !ok {
			return nil, fmt.Errorf("homun gen: %s: spec.Struct option must be a direct call (e.g. spec.Name(...) or spec.SkipUnexported())", pkg.Fset.Position(optExpr.Pos()))
		}
		optName, err := resolveSpecFunc(pkg, optCall, specAliases, dotImported)
		if err != nil {
			return nil, err
		}
		switch optName {
		case "Name":
			if seenName {
				return nil, fmt.Errorf("homun gen: %s: duplicate spec.Name option", pkg.Fset.Position(optCall.Pos()))
			}
			stem, err := evalStringConst(pkg, optCall.Args[0], "spec.Name")
			if err != nil {
				return nil, err
			}
			if !token.IsIdentifier(stem) || stem == "_" {
				return nil, fmt.Errorf("homun gen: %s: spec.Name(%q) must be a valid Go identifier", pkg.Fset.Position(optCall.Pos()), stem)
			}
			tgt.stem = stem
			seenName = true
		case "SkipUnexported":
			if seenSkipUnexp {
				return nil, fmt.Errorf("homun gen: %s: duplicate spec.SkipUnexported option", pkg.Fset.Position(optCall.Pos()))
			}
			tgt.skipUnexported = true
			seenSkipUnexp = true
		default:
			return nil, fmt.Errorf("homun gen: %s: spec.%s is not a valid spec.Struct option", pkg.Fset.Position(optCall.Pos()), optName)
		}
	}

	// Track per-field rule applications and source positions for conflict diagnostics.
	type ruleRec struct {
		kind string
		pos  token.Position
	}
	fieldRules := make(map[int][]ruleRec)
	checkConflict := func(fieldIdx int, fieldName, kind string, curPos token.Position) error {
		prevs := fieldRules[fieldIdx]
		for _, prev := range prevs {
			compatible := (prev.kind == "Min" && kind == "Max") ||
				(prev.kind == "Max" && kind == "Min") ||
				(prev.kind == "TimeMin" && kind == "TimeMax") ||
				(prev.kind == "TimeMax" && kind == "TimeMin") ||
				(prev.kind == "MinLen" && kind == "MaxLen") ||
				(prev.kind == "MaxLen" && kind == "MinLen")
			if !compatible {
				return fmt.Errorf("homun gen: %s: conflicting/duplicate rule spec.%s on %s.%s (conflicts with spec.%s at %s)",
					curPos, kind, tgt.stem, fieldName, prev.kind, prev.pos)
			}
		}
		fieldRules[fieldIdx] = append(prevs, ruleRec{kind: kind, pos: curPos})
		return nil
	}

	// Parse subsequent statements in the spec body.
	for _, stmt := range fnDecl.Body.List[1:] {
		stmtPos := pkg.Fset.Position(stmt.Pos())
		exprStmt, ok := stmt.(*ast.ExprStmt)
		if !ok {
			return nil, fmt.Errorf("homun gen: %s: only direct spec.* rule calls are allowed in spec.Struct body", stmtPos)
		}
		call, ok := exprStmt.X.(*ast.CallExpr)
		if !ok {
			return nil, fmt.Errorf("homun gen: %s: only direct spec.* rule calls are allowed in spec.Struct body", stmtPos)
		}
		ruleName, err := resolveSpecFunc(pkg, call, specAliases, dotImported)
		if err != nil {
			return nil, err
		}
		if ruleName == "Struct" || ruleName == "Stateful" {
			return nil, fmt.Errorf("homun gen: %s: duplicate marker spec.%s inside spec body (declare one spec per `func _`)", stmtPos, ruleName)
		}
		if ruleName == "Skip" || ruleName == "CustomArgs" || ruleName == "Bundle" {
			return nil, fmt.Errorf("homun gen: %s: spec.%s is only valid inside spec.Stateful", stmtPos, ruleName)
		}
		if ruleName == "Name" || ruleName == "SkipUnexported" {
			return nil, fmt.Errorf("homun gen: %s: pass spec.%s as an option to spec.Struct(%s, spec.%s(...))", stmtPos, ruleName, paramObj.Name(), ruleName)
		}

		fieldIdx, fieldVar, err := resolveDirectFieldPtr(pkg, call.Args[0], paramObj, st)
		if err != nil {
			return nil, err
		}
		if err := checkConflict(fieldIdx, fieldVar.Name(), ruleName, stmtPos); err != nil {
			return nil, err
		}
		fc := tgt.constraints[fieldIdx]
		fc.Pos = stmtPos

		switch ruleName {
		case "Ignore":
			fc.Ignore = true

		case "Range":
			minVal, err := evalNumericConst(pkg, call.Args[1], "spec.Range min")
			if err != nil {
				return nil, err
			}
			maxVal, err := evalNumericConst(pkg, call.Args[2], "spec.Range max")
			if err != nil {
				return nil, err
			}
			fc.HasMin = true
			fc.MinConst = minVal
			fc.MinRaw = minVal.ExactString()
			fc.HasMax = true
			fc.MaxConst = maxVal
			fc.MaxRaw = maxVal.ExactString()

		case "Min":
			minVal, err := evalNumericConst(pkg, call.Args[1], "spec.Min")
			if err != nil {
				return nil, err
			}
			fc.HasMin = true
			fc.MinConst = minVal
			fc.MinRaw = minVal.ExactString()

		case "Max":
			maxVal, err := evalNumericConst(pkg, call.Args[1], "spec.Max")
			if err != nil {
				return nil, err
			}
			fc.HasMax = true
			fc.MaxConst = maxVal
			fc.MaxRaw = maxVal.ExactString()

		case "TimeRange":
			minStr, err := evalStringConst(pkg, call.Args[1], "spec.TimeRange min")
			if err != nil {
				return nil, err
			}
			maxStr, err := evalStringConst(pkg, call.Args[2], "spec.TimeRange max")
			if err != nil {
				return nil, err
			}
			lo, err := parseTimeBound(minStr)
			if err != nil {
				return nil, fmt.Errorf("homun gen: %s: spec.TimeRange min %q: %w", stmtPos, minStr, err)
			}
			hi, err := parseTimeBound(maxStr)
			if err != nil {
				return nil, fmt.Errorf("homun gen: %s: spec.TimeRange max %q: %w", stmtPos, maxStr, err)
			}
			fc.HasTimeMin = true
			fc.TimeMin = lo
			fc.HasTimeMax = true
			fc.TimeMax = hi

		case "TimeMin":
			minStr, err := evalStringConst(pkg, call.Args[1], "spec.TimeMin")
			if err != nil {
				return nil, err
			}
			lo, err := parseTimeBound(minStr)
			if err != nil {
				return nil, fmt.Errorf("homun gen: %s: spec.TimeMin %q: %w", stmtPos, minStr, err)
			}
			fc.HasTimeMin = true
			fc.TimeMin = lo

		case "TimeMax":
			maxStr, err := evalStringConst(pkg, call.Args[1], "spec.TimeMax")
			if err != nil {
				return nil, err
			}
			hi, err := parseTimeBound(maxStr)
			if err != nil {
				return nil, fmt.Errorf("homun gen: %s: spec.TimeMax %q: %w", stmtPos, maxStr, err)
			}
			fc.HasTimeMax = true
			fc.TimeMax = hi

		case "Len":
			if err := checkLenTargetType(stmtPos, fieldVar); err != nil {
				return nil, err
			}
			lo, err := evalNonNegIntConst(pkg, call.Args[1], "spec.Len min")
			if err != nil {
				return nil, err
			}
			hi, err := evalNonNegIntConst(pkg, call.Args[2], "spec.Len max")
			if err != nil {
				return nil, err
			}
			if lo > hi {
				return nil, fmt.Errorf("homun gen: %s: spec.Len min (%d) > max (%d)", stmtPos, lo, hi)
			}
			fc.HasMinLen = true
			fc.MinLen = lo
			fc.HasMaxLen = true
			fc.MaxLen = hi

		case "MinLen":
			if err := checkLenTargetType(stmtPos, fieldVar); err != nil {
				return nil, err
			}
			lo, err := evalNonNegIntConst(pkg, call.Args[1], "spec.MinLen")
			if err != nil {
				return nil, err
			}
			if fc.HasMaxLen && lo > fc.MaxLen {
				return nil, fmt.Errorf("homun gen: %s: spec.MinLen (%d) > spec.MaxLen (%d)", stmtPos, lo, fc.MaxLen)
			}
			fc.HasMinLen = true
			fc.MinLen = lo

		case "MaxLen":
			if err := checkLenTargetType(stmtPos, fieldVar); err != nil {
				return nil, err
			}
			hi, err := evalNonNegIntConst(pkg, call.Args[1], "spec.MaxLen")
			if err != nil {
				return nil, err
			}
			if fc.HasMinLen && fc.MinLen > hi {
				return nil, fmt.Errorf("homun gen: %s: spec.MinLen (%d) > spec.MaxLen (%d)", stmtPos, fc.MinLen, hi)
			}
			fc.HasMaxLen = true
			fc.MaxLen = hi

		case "Regex":
			pat, err := evalStringConst(pkg, call.Args[1], "spec.Regex")
			if err != nil {
				return nil, err
			}
			if _, err := syntax.Parse(pat, syntax.Perl); err != nil {
				return nil, fmt.Errorf("homun gen: %s: invalid regex %q: %w", stmtPos, pat, err)
			}
			fc.HasRegex = true
			fc.Regex = pat

		case "OneOf":
			if len(call.Args) < 2 {
				return nil, fmt.Errorf("homun gen: %s: spec.OneOf requires at least one constant value", stmtPos)
			}
			wantKind, err := expectedOneOfConstKind(stmtPos, fieldVar)
			if err != nil {
				return nil, err
			}
			vals := make([]constant.Value, 0, len(call.Args)-1)
			for i, arg := range call.Args[1:] {
				tv := pkg.TypesInfo.Types[arg]
				if tv.Value == nil {
					return nil, fmt.Errorf("homun gen: %s: spec.OneOf value %d must be a compile-time constant", pkg.Fset.Position(arg.Pos()), i+1)
				}
				if tv.Value.Kind() != wantKind {
					return nil, fmt.Errorf("homun gen: %s: spec.OneOf value %d (%v) does not match field type %s", pkg.Fset.Position(arg.Pos()), i+1, tv.Value, fieldVar.Type())
				}
				vals = append(vals, tv.Value)
			}
			fc.HasOneOf = true
			fc.OneOfConst = vals

		case "Custom":
			customPkg, customPkgName, customIdent, customTArgs, err := resolveCustomFuncArg(pkg, call.Args[1], tpMap)
			if err != nil {
				return nil, err
			}
			fc.CustomPkg = customPkg
			fc.CustomPkgName = customPkgName
			fc.CustomIdent = customIdent
			fc.CustomTypeArgTypes = customTArgs

		default:
			return nil, fmt.Errorf("homun gen: %s: unsupported spec.%s in spec.Struct", stmtPos, ruleName)
		}

		tgt.constraints[fieldIdx] = fc
	}

	return tgt, nil
}

func expectedOneOfConstKind(pos token.Position, fieldVar *types.Var) (constant.Kind, error) {
	b, ok := types.Unalias(fieldVar.Type()).Underlying().(*types.Basic)
	if !ok {
		return constant.Unknown, fmt.Errorf("homun gen: %s: spec.OneOf is not valid on field type %s", pos, fieldVar.Type())
	}
	switch b.Kind() {
	case types.String:
		return constant.String, nil
	case types.Int, types.Int8, types.Int16, types.Int32, types.Int64,
		types.Uint, types.Uint8, types.Uint16, types.Uint32, types.Uint64, types.Uintptr:
		return constant.Int, nil
	default:
		return constant.Unknown, fmt.Errorf("homun gen: %s: spec.OneOf is only valid on string or integer fields (got %s)", pos, fieldVar.Type())
	}
}

func checkNoStructTagMix(pos token.Position, paramName, typeName string, st *types.Struct) error {
	var hints []string
	for i := range st.NumFields() {
		f := st.Field(i)
		if f.Name() == "_" {
			continue
		}
		rawTag, err := LookupHomunStructTag(st.Tag(i))
		if err != nil {
			return fmt.Errorf("homun gen: %s: struct %s has malformed `homun:\"\"` tag on field %s (%w); remove struct tags when using spec.Struct",
				pos, typeName, f.Name(), err)
		}
		if strings.TrimSpace(rawTag) == "" {
			continue
		}
		ft, parseErr := ParseFieldTag(rawTag)
		if parseErr != nil {
			hints = append(hints, fmt.Sprintf("  // %s: homun:%q", f.Name(), rawTag))
			continue
		}
		hints = append(hints, tagToSpecHints(paramName, f, ft)...)
	}
	if len(hints) == 0 {
		return nil
	}
	return fmt.Errorf("homun gen: %s: struct %s mixes `homun:\"\"` struct tags with spec.Struct (remove struct tags to keep a single source of truth).\nSuggested spec migration:\n%s",
		pos, typeName, strings.Join(hints, "\n"))
}

func tagToSpecHints(param string, f *types.Var, ft FieldTag) []string {
	ref := "&" + param + "." + f.Name()
	if ft.Ignore {
		return []string{fmt.Sprintf("  spec.Ignore(%s)", ref)}
	}
	if ft.Custom != "" {
		return []string{fmt.Sprintf("  spec.Custom(%s, %s)", ref, ft.Custom)}
	}
	// Legacy tags pass through pointers (*int, *string), which spec.Range/Len/Regex cannot target directly.
	if _, isPtr := types.Unalias(f.Type()).Underlying().(*types.Pointer); isPtr {
		return []string{fmt.Sprintf("  // pointer field %s: use spec.Custom(%s, gen%s) for element constraints", f.Name(), ref, f.Name())}
	}
	var out []string
	isTime := false
	isDur := false
	if named, ok := types.Unalias(f.Type()).(*types.Named); ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "time" {
		isTime = named.Obj().Name() == "Time"
		isDur = named.Obj().Name() == "Duration"
	}
	if isTime {
		if ft.HasMin && ft.HasMax {
			out = append(out, fmt.Sprintf("  spec.TimeRange(%s, %q, %q)", ref, ft.MinRaw, ft.MaxRaw))
		} else if ft.HasMin {
			out = append(out, fmt.Sprintf("  spec.TimeMin(%s, %q)", ref, ft.MinRaw))
		} else if ft.HasMax {
			out = append(out, fmt.Sprintf("  spec.TimeMax(%s, %q)", ref, ft.MaxRaw))
		}
	} else if isDur {
		minExpr := formatDurationHint(ft.MinRaw)
		maxExpr := formatDurationHint(ft.MaxRaw)
		if ft.HasMin && ft.HasMax {
			out = append(out, fmt.Sprintf("  spec.Range(%s, %s, %s)", ref, minExpr, maxExpr))
		} else if ft.HasMin {
			out = append(out, fmt.Sprintf("  spec.Min(%s, %s)", ref, minExpr))
		} else if ft.HasMax {
			out = append(out, fmt.Sprintf("  spec.Max(%s, %s)", ref, maxExpr))
		}
	} else {
		if ft.HasMin && ft.HasMax {
			out = append(out, fmt.Sprintf("  spec.Range(%s, %s, %s)", ref, ft.MinRaw, ft.MaxRaw))
		} else if ft.HasMin {
			out = append(out, fmt.Sprintf("  spec.Min(%s, %s)", ref, ft.MinRaw))
		} else if ft.HasMax {
			out = append(out, fmt.Sprintf("  spec.Max(%s, %s)", ref, ft.MaxRaw))
		}
	}
	if ft.HasMinLen && ft.HasMaxLen {
		out = append(out, fmt.Sprintf("  spec.Len(%s, %d, %d)", ref, ft.MinLen, ft.MaxLen))
	} else if ft.HasMinLen {
		out = append(out, fmt.Sprintf("  spec.MinLen(%s, %d)", ref, ft.MinLen))
	} else if ft.HasMaxLen {
		out = append(out, fmt.Sprintf("  spec.MaxLen(%s, %d)", ref, ft.MaxLen))
	}
	if ft.HasRegex {
		out = append(out, fmt.Sprintf("  spec.Regex(%s, %q)", ref, ft.Regex))
	}
	if ft.HasOneOf {
		var vals []string
		isStr := false
		if b, ok := types.Unalias(f.Type()).Underlying().(*types.Basic); ok && b.Kind() == types.String {
			isStr = true
		}
		for _, v := range ft.OneOf {
			if isStr {
				vals = append(vals, strconv.Quote(v))
			} else {
				vals = append(vals, v)
			}
		}
		out = append(out, fmt.Sprintf("  spec.OneOf(%s, %s)", ref, strings.Join(vals, ", ")))
	}
	return out
}

func formatDurationHint(raw string) string {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Sprintf("time.Duration(%q)", raw)
	}
	if d == 0 {
		return "0"
	}
	for _, u := range []struct {
		unit time.Duration
		name string
	}{
		{time.Hour, "time.Hour"},
		{time.Minute, "time.Minute"},
		{time.Second, "time.Second"},
		{time.Millisecond, "time.Millisecond"},
		{time.Microsecond, "time.Microsecond"},
		{time.Nanosecond, "time.Nanosecond"},
	} {
		if d%u.unit == 0 {
			n := int64(d / u.unit)
			if n == 1 {
				return u.name
			}
			return fmt.Sprintf("%d*%s", n, u.name)
		}
	}
	return fmt.Sprintf("time.Duration(%d)", int64(d))
}

func resolveDirectFieldPtr(pkg *packages.Package, expr ast.Expr, paramObj *types.Var, st *types.Struct) (int, *types.Var, error) {
	pos := pkg.Fset.Position(expr.Pos())
	unary, ok := expr.(*ast.UnaryExpr)
	if !ok || unary.Op != token.AND {
		return -1, nil, fmt.Errorf("homun gen: %s: first argument must be a direct field pointer `&%s.<Field>`", pos, paramObj.Name())
	}
	sel, ok := unary.X.(*ast.SelectorExpr)
	if !ok {
		return -1, nil, fmt.Errorf("homun gen: %s: first argument must be a direct field pointer `&%s.<Field>`", pos, paramObj.Name())
	}
	baseIdent, ok := sel.X.(*ast.Ident)
	if !ok || pkg.TypesInfo.Uses[baseIdent] != paramObj {
		return -1, nil, fmt.Errorf("homun gen: %s: field pointer must select directly on spec parameter `&%s.<Field>` (nested paths like `&%s.Inner.X` are not supported; declare a sibling spec for the inner struct)", pos, paramObj.Name(), paramObj.Name())
	}
	selection := pkg.TypesInfo.Selections[sel]
	if selection == nil || selection.Kind() != types.FieldVal {
		return -1, nil, fmt.Errorf("homun gen: %s: `&%s.%s` does not resolve to a struct field", pos, paramObj.Name(), sel.Sel.Name)
	}
	idx := selection.Index()
	if len(idx) != 1 {
		return -1, nil, fmt.Errorf("homun gen: %s: `&%s.%s` is a promoted embedded field; constrain the embedded field directly or declare a sibling spec for the embedded struct", pos, paramObj.Name(), sel.Sel.Name)
	}
	fi := idx[0]
	if fi < 0 || fi >= st.NumFields() {
		return -1, nil, fmt.Errorf("homun gen: %s: field index out of range for %s", pos, sel.Sel.Name)
	}
	return fi, st.Field(fi), nil
}

func checkLenTargetType(pos token.Position, fieldVar *types.Var) error {
	switch u := types.Unalias(fieldVar.Type()).Underlying().(type) {
	case *types.Slice, *types.Map:
		return nil
	case *types.Basic:
		if u.Kind() == types.String {
			return nil
		}
	}
	return fmt.Errorf("homun gen: %s: spec.Len/MinLen/MaxLen is only valid on string, slice, or map fields (got %s)", pos, fieldVar.Type())
}

func evalNumericConst(pkg *packages.Package, expr ast.Expr, label string) (constant.Value, error) {
	tv := pkg.TypesInfo.Types[expr]
	if tv.Value == nil || (tv.Value.Kind() != constant.Int && tv.Value.Kind() != constant.Float) {
		return nil, fmt.Errorf("homun gen: %s: %s must be a compile-time numeric constant", pkg.Fset.Position(expr.Pos()), label)
	}
	return tv.Value, nil
}

func evalStringConst(pkg *packages.Package, expr ast.Expr, label string) (string, error) {
	tv := pkg.TypesInfo.Types[expr]
	if tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", fmt.Errorf("homun gen: %s: %s must be a compile-time string constant", pkg.Fset.Position(expr.Pos()), label)
	}
	return constant.StringVal(tv.Value), nil
}

func evalNonNegIntConst(pkg *packages.Package, expr ast.Expr, label string) (int, error) {
	tv := pkg.TypesInfo.Types[expr]
	if tv.Value == nil || tv.Value.Kind() != constant.Int {
		return 0, fmt.Errorf("homun gen: %s: %s must be a compile-time integer constant", pkg.Fset.Position(expr.Pos()), label)
	}
	v, ok := constant.Int64Val(tv.Value)
	if !ok || v < 0 || uint64(v) > uint64(math.MaxInt) {
		return 0, fmt.Errorf("homun gen: %s: %s must be a non-negative integer constant fitting in int", pkg.Fset.Position(expr.Pos()), label)
	}
	return int(v), nil
}

func resolveCustomFuncArg(pkg *packages.Package, expr ast.Expr, tpMap map[*types.TypeParam]types.Type) (pkgPath, pkgName, ident string, typeArgs []types.Type, err error) {
	pos := pkg.Fset.Position(expr.Pos())
	var baseExpr ast.Expr
	switch e := expr.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		baseExpr = e
	case *ast.IndexExpr:
		baseExpr = e.X
	case *ast.IndexListExpr:
		baseExpr = e.X
	default:
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom requires a package-level or imported function identifier (closures, variables, and method values are not supported)", pos)
	}

	var fnIdent *ast.Ident
	switch b := baseExpr.(type) {
	case *ast.Ident:
		fnIdent = b
	case *ast.SelectorExpr:
		// Reject method values (`x.Method`); only package-qualified functions (`pkg.Fn`) are allowed.
		if pkg.TypesInfo.Selections[b] != nil {
			return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom does not accept method values; pass a package-level or imported function", pos)
		}
		fnIdent = b.Sel
	default:
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom requires a package-level or imported function identifier", pos)
	}

	obj := pkg.TypesInfo.Uses[fnIdent]
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom argument must resolve to a function declaration (not a variable or closure)", pos)
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() != nil {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom argument must be a package-level function without a receiver", pos)
	}
	if sig.Params().Len() != 0 || sig.Results().Len() != 1 {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom function %s must have signature func() homun.Gen[T]", pos, fn.Name())
	}
	if fn.Pkg() == nil {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom does not accept builtin functions", pos)
	}

	// Read Instances unconditionally for generic helper functions so both explicit
	// (`genList[E]`) and Go-inferred (`genList`) instantiations emit valid type arguments,
	// substituting alpha-renamed spec type parameters (`E` -> `T`).
	if sig.TypeParams() != nil && sig.TypeParams().Len() > 0 {
		inst, ok := pkg.TypesInfo.Instances[fnIdent]
		if !ok || inst.TypeArgs == nil || inst.TypeArgs.Len() != sig.TypeParams().Len() {
			return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom generic function %s failed type instantiation", pos, fn.Name())
		}
		typeArgs = make([]types.Type, 0, inst.TypeArgs.Len())
		for ta := range inst.TypeArgs.Types() {
			if hasInvalidType(ta, map[types.Type]bool{}) {
				return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom generic type argument is invalid", pos)
			}
			typeArgs = append(typeArgs, substituteTypeParams(ta, tpMap))
		}
	}

	if fn.Pkg().Path() != pkg.Types.Path() && !fn.Exported() {
		return "", "", "", nil, fmt.Errorf("homun gen: %s: spec.Custom function %s.%s is unexported", pos, fn.Pkg().Name(), fn.Name())
	}
	return fn.Pkg().Path(), fn.Pkg().Name(), fn.Name(), typeArgs, nil
}

func parseStatefulSpec(
	pkg *packages.Package,
	fnDecl *ast.FuncDecl,
	paramObj *types.Var,
	funcTPs []*types.TypeParam,
	markerCall *ast.CallExpr,
	specAliases map[string]bool,
	dotImported bool,
) (*statefulTarget, error) {
	pos := pkg.Fset.Position(fnDecl.Pos())
	tn, declTyp, err := extractTargetTypeName(pkg, fnDecl.Pos(), paramObj.Type(), funcTPs)
	if err != nil {
		return nil, err
	}
	unaliased := types.Unalias(declTyp)
	iface, ok := unaliased.Underlying().(*types.Interface)
	if !ok {
		return nil, fmt.Errorf("homun gen: %s: spec.Stateful target %s is not an interface type", pos, tn.Name())
	}
	if !iface.IsMethodSet() {
		return nil, fmt.Errorf("homun gen: %s: constraint-only interface %q is not supported", pos, tn.Name())
	}
	if iface.NumMethods() == 0 {
		return nil, fmt.Errorf("homun gen: %s: interface %q has no methods", pos, tn.Name())
	}
	for m := range iface.Methods() {
		if hasInvalidType(m.Type(), map[types.Type]bool{}) {
			return nil, fmt.Errorf("homun gen: %s: interface %s method %s has unresolved or invalid type", pos, tn.Name(), m.Name())
		}
	}

	tgt := &statefulTarget{
		stem:        tn.Name(),
		obj:         tn,
		typ:         declTyp,
		skipMethods: make(map[string]bool),
		customArgs:  make(map[string]bool),
		fromSpec:    true,
	}

	// Parse StatefulOption arguments on spec.Stateful(s, opts...).
	seenName := false
	for _, optExpr := range markerCall.Args[1:] {
		optCall, ok := optExpr.(*ast.CallExpr)
		if !ok {
			return nil, fmt.Errorf("homun gen: %s: spec.Stateful option must be a direct call (e.g. spec.Name(...))", pkg.Fset.Position(optExpr.Pos()))
		}
		optName, err := resolveSpecFunc(pkg, optCall, specAliases, dotImported)
		if err != nil {
			return nil, err
		}
		if optName != "Name" {
			return nil, fmt.Errorf("homun gen: %s: spec.%s is not a valid spec.Stateful option", pkg.Fset.Position(optCall.Pos()), optName)
		}
		if seenName {
			return nil, fmt.Errorf("homun gen: %s: duplicate spec.Name option", pkg.Fset.Position(optCall.Pos()))
		}
		stem, err := evalStringConst(pkg, optCall.Args[0], "spec.Name")
		if err != nil {
			return nil, err
		}
		if !token.IsIdentifier(stem) || stem == "_" {
			return nil, fmt.Errorf("homun gen: %s: spec.Name(%q) must be a valid Go identifier", pkg.Fset.Position(optCall.Pos()), stem)
		}
		tgt.stem = stem
		seenName = true
	}

	// Build interface method lookup map by method name (instantiated generic interfaces
	// produce distinct *types.Func objects, so matching by method name after MethodVal check is exact).
	ifaceMethods := make(map[string]*types.Func, iface.NumMethods())
	for m := range iface.Methods() {
		ifaceMethods[m.Name()] = m
	}

	type bundleVarState struct {
		poolIndex int
		rawName   string
	}
	bundleVars := make(map[*types.Var]*bundleVarState)
	seenExportedPool := make(map[string]string)
	type paramKey struct {
		method string
		param  string
	}
	seenParamBind := make(map[paramKey]string)

	for _, stmt := range fnDecl.Body.List[1:] {
		stmtPos := pkg.Fset.Position(stmt.Pos())
		switch s := stmt.(type) {
		case *ast.AssignStmt:
			if s.Tok != token.DEFINE || len(s.Lhs) != 1 || len(s.Rhs) != 1 {
				return nil, fmt.Errorf("homun gen: %s: only `pool := spec.Bundle(\"Name\")` bindings are allowed in spec.Stateful body", stmtPos)
			}
			lhsIdent, ok := s.Lhs[0].(*ast.Ident)
			if !ok || lhsIdent.Name == "_" {
				return nil, fmt.Errorf("homun gen: %s: spec.Bundle must be assigned to a named local variable", stmtPos)
			}
			rhsCall, ok := s.Rhs[0].(*ast.CallExpr)
			if !ok {
				return nil, fmt.Errorf("homun gen: %s: only `pool := spec.Bundle(\"Name\")` bindings are allowed in spec.Stateful body", stmtPos)
			}
			fnName, err := resolveSpecFunc(pkg, rhsCall, specAliases, dotImported)
			if err != nil {
				return nil, err
			}
			if fnName != "Bundle" {
				return nil, fmt.Errorf("homun gen: %s: only `pool := spec.Bundle(\"Name\")` may be assigned in spec.Stateful body", stmtPos)
			}
			poolName, err := evalStringConst(pkg, rhsCall.Args[0], "spec.Bundle")
			if err != nil {
				return nil, err
			}
			if !token.IsIdentifier(poolName) || poolName == "_" {
				return nil, fmt.Errorf("homun gen: %s: invalid spec.Bundle pool name %q (must be a valid Go identifier)", stmtPos, poolName)
			}
			exportedPool := exportIdent(poolName)
			if prev, dup := seenExportedPool[exportedPool]; dup {
				return nil, fmt.Errorf("homun gen: %s: duplicate spec.Bundle pool %q on %s (collides with %q as Bundle%s)", stmtPos, poolName, tgt.stem, prev, exportedPool)
			}
			seenExportedPool[exportedPool] = poolName
			vObj, ok := pkg.TypesInfo.Defs[lhsIdent].(*types.Var)
			if !ok || vObj == nil {
				return nil, fmt.Errorf("homun gen: %s: unresolved bundle variable %q", stmtPos, lhsIdent.Name)
			}
			idx := len(tgt.bundles)
			tgt.bundles = append(tgt.bundles, bundlePoolSpec{
				rawName:      poolName,
				exportedName: exportedPool,
				iface:        tgt.stem,
			})
			bundleVars[vObj] = &bundleVarState{poolIndex: idx, rawName: poolName}

		case *ast.ExprStmt:
			call, ok := s.X.(*ast.CallExpr)
			if !ok {
				return nil, fmt.Errorf("homun gen: %s: only spec.Skip, spec.CustomArgs, and pool.Bind/BindMixed calls are allowed in spec.Stateful body", stmtPos)
			}
			// Check if this is `poolVar.Bind(...)` or `poolVar.BindMixed(...)`.
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if recvIdent, ok := sel.X.(*ast.Ident); ok {
					if vObj, ok := pkg.TypesInfo.Uses[recvIdent].(*types.Var); ok {
						if bv, isBundle := bundleVars[vObj]; isBundle {
							if sel.Sel.Name != "Bind" && sel.Sel.Name != "BindMixed" {
								return nil, fmt.Errorf("homun gen: %s: unsupported method %s on spec.BundleSpec (expected Bind or BindMixed)", stmtPos, sel.Sel.Name)
							}
							if call.Ellipsis.IsValid() || len(call.Args) != 2 {
								return nil, fmt.Errorf("homun gen: %s: %s.%s expects (method, paramName)", stmtPos, recvIdent.Name, sel.Sel.Name)
							}
							methodName, err := resolveInterfaceMethodVal(pkg, call.Args[0], paramObj, ifaceMethods)
							if err != nil {
								return nil, err
							}
							paramName, err := evalStringConst(pkg, call.Args[1], "Bundle."+sel.Sel.Name+" param")
							if err != nil {
								return nil, err
							}
							if paramName == "_" {
								return nil, fmt.Errorf("homun gen: %s: cannot bind blank parameter \"_\"; use positional names arg0, arg1, ... for unnamed parameters", stmtPos)
							}
							if err := validateMethodParamName(stmtPos, tgt.stem, ifaceMethods[methodName], paramName); err != nil {
								return nil, err
							}
							pk := paramKey{method: methodName, param: paramName}
							if prevPool, dup := seenParamBind[pk]; dup {
								return nil, fmt.Errorf("homun gen: %s: duplicate bundle binding for %s.%s.%s (already bound to pool %q)", stmtPos, tgt.stem, methodName, paramName, prevPool)
							}
							seenParamBind[pk] = bv.rawName
							tgt.bundles[bv.poolIndex].selectors = append(tgt.bundles[bv.poolIndex].selectors, bundleSelectorSpec{
								iface:  tgt.stem,
								method: methodName,
								param:  paramName,
								mixed:  sel.Sel.Name == "BindMixed",
							})
							continue
						}
					}
				}
			}

			fnName, err := resolveSpecFunc(pkg, call, specAliases, dotImported)
			if err != nil {
				return nil, err
			}
			switch fnName {
			case "Skip":
				methodName, err := resolveInterfaceMethodVal(pkg, call.Args[0], paramObj, ifaceMethods)
				if err != nil {
					return nil, err
				}
				if tgt.skipMethods[methodName] {
					return nil, fmt.Errorf("homun gen: %s: duplicate spec.Skip on %s.%s", stmtPos, tgt.stem, methodName)
				}
				if tgt.customArgs[methodName] {
					return nil, fmt.Errorf("homun gen: %s: %s.%s cannot appear in both spec.Skip and spec.CustomArgs", stmtPos, tgt.stem, methodName)
				}
				tgt.skipMethods[methodName] = true

			case "CustomArgs":
				methodName, err := resolveInterfaceMethodVal(pkg, call.Args[0], paramObj, ifaceMethods)
				if err != nil {
					return nil, err
				}
				if tgt.customArgs[methodName] {
					return nil, fmt.Errorf("homun gen: %s: duplicate spec.CustomArgs on %s.%s", stmtPos, tgt.stem, methodName)
				}
				if tgt.skipMethods[methodName] {
					return nil, fmt.Errorf("homun gen: %s: %s.%s cannot appear in both spec.Skip and spec.CustomArgs", stmtPos, tgt.stem, methodName)
				}
				tgt.customArgs[methodName] = true

			default:
				return nil, fmt.Errorf("homun gen: %s: spec.%s is not valid inside spec.Stateful body", stmtPos, fnName)
			}

		default:
			return nil, fmt.Errorf("homun gen: %s: unsupported statement in spec.Stateful body", stmtPos)
		}
	}

	// Cross-check bundle pools: non-empty and no conflicts with Skip/CustomArgs.
	for _, pool := range tgt.bundles {
		if len(pool.selectors) == 0 {
			return nil, fmt.Errorf("homun gen: %s: spec.Bundle(%q) has no Bind/BindMixed selectors", pos, pool.rawName)
		}
		for _, sel := range pool.selectors {
			if tgt.skipMethods[sel.method] {
				return nil, fmt.Errorf("homun gen: %s: spec.Bundle(%q) cannot bind skipped method %s.%s", pos, pool.rawName, tgt.stem, sel.method)
			}
			if tgt.customArgs[sel.method] {
				return nil, fmt.Errorf("homun gen: %s: spec.Bundle(%q) cannot be combined with spec.CustomArgs on %s.%s", pos, pool.rawName, tgt.stem, sel.method)
			}
		}
	}

	return tgt, nil
}

func resolveInterfaceMethodVal(pkg *packages.Package, expr ast.Expr, paramObj *types.Var, ifaceMethods map[string]*types.Func) (string, error) {
	pos := pkg.Fset.Position(expr.Pos())
	sel, ok := expr.(*ast.SelectorExpr)
	if !ok {
		return "", fmt.Errorf("homun gen: %s: expected method value `%s.<Method>`", pos, paramObj.Name())
	}
	baseIdent, ok := sel.X.(*ast.Ident)
	if !ok || pkg.TypesInfo.Uses[baseIdent] != paramObj {
		return "", fmt.Errorf("homun gen: %s: method reference must be a method value on spec receiver `%s.<Method>` (not a method expression or other value)", pos, paramObj.Name())
	}
	selection := pkg.TypesInfo.Selections[sel]
	if selection == nil || selection.Kind() != types.MethodVal {
		return "", fmt.Errorf("homun gen: %s: `%s.%s` is not a method value", pos, paramObj.Name(), sel.Sel.Name)
	}
	methodName := sel.Sel.Name
	if _, ok := ifaceMethods[methodName]; !ok {
		return "", fmt.Errorf("homun gen: %s: method %s does not exist on target interface", pos, methodName)
	}
	return methodName, nil
}

func validateMethodParamName(pos token.Position, ifaceStem string, fn *types.Func, want string) error {
	sig := fn.Type().(*types.Signature)
	pTuple := sig.Params()
	startIdx := 0
	if pTuple.Len() > 0 && isContextType(pTuple.At(0).Type()) {
		if pTuple.At(0).Name() == want {
			return fmt.Errorf("homun gen: %s: cannot bind leading context.Context parameter %q on %s.%s", pos, want, ifaceStem, fn.Name())
		}
		startIdx = 1
	}
	var bindable []string
	for p := startIdx; p < pTuple.Len(); p++ {
		rn := pTuple.At(p).Name()
		posName := fmt.Sprintf("arg%d", p-startIdx)
		if rn != "" && rn != "_" {
			bindable = append(bindable, rn)
			if rn == want {
				return nil
			}
		} else {
			bindable = append(bindable, posName)
			if posName == want {
				return nil
			}
		}
	}
	if len(bindable) == 0 {
		return fmt.Errorf("homun gen: %s: %s.%s has no bindable parameters", pos, ifaceStem, fn.Name())
	}
	return fmt.Errorf("homun gen: %s: %s.%s has no parameter %q (bindable parameters: %s)",
		pos, ifaceStem, fn.Name(), want, strings.Join(bindable, ", "))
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
		relPkg:           pkg.Types,
		sizes:            pkg.TypesSizes,
		outPkg:           pkg.Name,
		outPkgPath:       pkg.Types.Path(),
		outScope:         outScope,
		outFset:          pkg.Fset,
		fromSpec:         true,
		imports:          newImportSet(reserved),
		siblingsByObj:    make(map[*types.TypeName]*structTarget, len(u.structTargets)),
		siblingsByOrigin: make(map[*types.TypeName]*structTarget, len(u.structTargets)),
		declared:         make(map[string]bool),
		customFns:        make(map[string]bool),
		skipMethods:      make(map[string]map[string]bool),
		customArgs:       make(map[string]map[string]bool),
		bundles:          make(map[string][]bundlePoolSpec),
		mutualSCC:        make(map[*structTarget]map[*structTarget]bool),
		mutualHelper:     make(map[*structTarget]string),
	}
	for _, st := range u.structTargets {
		g.registerStructTarget(st)
	}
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
	fmt.Fprintf(&full, "%s\n\n", specGeneratedHeader)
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
