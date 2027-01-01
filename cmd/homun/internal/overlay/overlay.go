// Package overlay builds type-checked Go compiler overlays (`go test -overlay`) that
// transparently redirect stdlib os, time, and sync/go/channel concurrency operations in
// target packages to github.com/ironpark/homun/{inject/*,sched} without modifying source
// files on disk.
package overlay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Options configures overlay generation for `homun test -inject`.
type Options struct {
	Dir         string   // Working directory for package loading (default ".").
	Packages    []string // Package patterns to instrument (e.g. ["./internal/wal"]).
	TestPkgs    []string // Optional test package patterns to re-typecheck (defaults to Packages).
	BuildFlags  []string // Build-affecting flags mirrored from `go test` (-tags, -race, -mod, ...).
	InjectOS    bool     // Rewrite stdlib os filesystem calls & os.File -> inject/os.
	InjectTime  bool     // Rewrite stdlib time calls & time.Timer -> inject/time.
	InjectSched bool     // Rewrite sync primitives, go statements, channels & runtime.Gosched -> sched.
	InjectNet   bool     // Rewrite stdlib net Listen/Dial/DialTimeout/Dialer/ListenConfig -> inject/net.
	InjectRand  bool     // Rewrite stdlib math/rand & math/rand/v2 top-level calls -> inject/math/rand*.
	InjectCover bool     // Inject overlay-level basic-block coverage counters via inject/cov.
	InjectDeps  bool     // Also instrument same-module non-stdlib transitive dependencies.
	Granularity string   // Scheduling granularity under InjectSched: "" or "sync" (default), or "atomic".
	OutDir      string   // Directory where rewritten files & overlay.json are written.
}

// Result describes the generated Go compiler overlay.
type Result struct {
	OverlayFile  string            // Path to generated overlay.json (`go test -overlay=...`).
	Replaced     map[string]string // Original abs path -> rewritten abs path.
	RewriteCount int               // Total AST references rewritten across all files.
	Warnings     []string          // Non-fatal diagnostics (e.g. skipped cgo packages).
}

// Build loads opts.Packages with full type information, rewrites matching stdlib os/time/sched
// references into opts.OutDir while preserving exact line numbers, writes opts.OutDir/overlay.json,
// and re-typechecks the overlaid package graph (including tests).
//
// When opts.InjectSched is enabled, in-package `*_test.go` files belonging to instrumented
// packages (`p.ForTest == p.PkgPath`) are also instrumented for `sched` (keeping external
// `*_test` packages uninstrumented) so tests sharing `sync` types or spawning goroutines
// inside `sched.Run` compile and stay tracked seamlessly.
func Build(opts Options) (*Result, error) {
	if !opts.InjectOS && !opts.InjectTime && !opts.InjectSched && !opts.InjectNet && !opts.InjectRand && !opts.InjectCover {
		return nil, fmt.Errorf("overlay: at least one injection target (os, time, sched, net, rand, or cover) must be enabled")
	}
	switch opts.Granularity {
	case "", "sync":
	case "atomic":
		if !opts.InjectSched {
			return nil, fmt.Errorf("overlay: Granularity=%q requires InjectSched", opts.Granularity)
		}
	default:
		return nil, fmt.Errorf("overlay: unknown Granularity %q (supported: sync, atomic)", opts.Granularity)
	}
	if len(opts.Packages) == 0 {
		return nil, fmt.Errorf("overlay: at least one target package pattern is required")
	}
	if opts.OutDir == "" {
		return nil, fmt.Errorf("overlay: OutDir must not be empty")
	}
	dir := opts.Dir
	if dir == "" {
		dir = "."
	}

	mode := packages.NeedName |
		packages.NeedFiles |
		packages.NeedCompiledGoFiles |
		packages.NeedSyntax |
		packages.NeedTypes |
		packages.NeedTypesInfo |
		packages.NeedImports |
		packages.NeedModule |
		packages.NeedForTest
	loadPatterns := slices.Clone(opts.Packages)
	loadTests := opts.InjectDeps || opts.InjectSched
	if opts.InjectDeps {
		mode |= packages.NeedDeps
	}

	cfg := &packages.Config{
		Mode:       mode,
		Dir:        dir,
		Tests:      loadTests,
		BuildFlags: slices.Clone(opts.BuildFlags),
	}
	loadedPkgs, err := packages.Load(cfg, loadPatterns...)
	if err != nil {
		return nil, fmt.Errorf("overlay: load packages: %w", err)
	}
	if len(loadedPkgs) == 0 {
		return nil, fmt.Errorf("overlay: no packages matched %v", loadPatterns)
	}

	targetPkgs := collectTargetPackages(loadedPkgs, opts.InjectDeps)
	for _, pkg := range targetPkgs {
		if len(pkg.Errors) > 0 {
			return nil, fmt.Errorf("overlay: package %s has errors: %v", pkg.PkgPath, pkg.Errors[0])
		}
	}
	// Also surface root load errors even if a root package was test-only.
	for _, pkg := range loadedPkgs {
		if len(pkg.Errors) > 0 {
			return nil, fmt.Errorf("overlay: package %s has errors: %v", pkg.PkgPath, pkg.Errors[0])
		}
	}

	if err := os.MkdirAll(opts.OutDir, 0o700); err != nil {
		return nil, fmt.Errorf("overlay: create output dir: %w", err)
	}
	if info, err := os.Lstat(opts.OutDir); err != nil {
		return nil, fmt.Errorf("overlay: stat output dir: %w", err)
	} else if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("overlay: output dir %s must be a real directory (not a symlink)", opts.OutDir)
	}

	replaced := make(map[string]string)
	rewrittenBytes := make(map[string][]byte)
	reverseMap := make(map[string]string) // absOut -> absOrig for diagnostic remapping
	var warnings []string
	totalRewrites := 0
	fileSeq := 0

	var inPkgTests map[string]*packages.Package
	if opts.InjectSched {
		inPkgTests = collectInPkgTestPackages(loadedPkgs)
	}
	handledInPkgTests := make(map[string]bool)

	processPkgFiles := func(pkg *packages.Package, onlyTestFiles bool, pkgUsedNames map[string]bool, fileOpts Options) error {
		if pkg == nil || pkg.TypesInfo == nil || pkg.Fset == nil {
			return nil
		}
		// Map real source files by cleaned absolute path so we never rewrite cache files.
		realGoFiles := make(map[string]bool, len(pkg.GoFiles))
		for _, gf := range pkg.GoFiles {
			if abs, err := filepath.Abs(gf); err == nil {
				realGoFiles[abs] = true
			}
		}

		for _, syntaxFile := range pkg.Syntax {
			tf := pkg.Fset.File(syntaxFile.Pos())
			if tf == nil {
				continue
			}
			origPath := tf.Name()
			if !strings.HasSuffix(origPath, ".go") {
				continue
			}
			isTestFile := strings.HasSuffix(origPath, "_test.go")
			if onlyTestFiles != isTestFile {
				continue
			}
			absOrig, err := filepath.Abs(origPath)
			if err != nil {
				return fmt.Errorf("overlay: abs path %q: %w", origPath, err)
			}
			if len(realGoFiles) > 0 && !realGoFiles[absOrig] {
				warnings = append(warnings, fmt.Sprintf("skipping non-source compiled file %s in %s", origPath, pkg.PkgPath))
				continue
			}
			if _, already := replaced[absOrig]; already {
				continue
			}

			rewritten, count, err := rewriteFile(pkg.Fset, syntaxFile, pkg.Types, pkg.TypesInfo, absOrig, pkgUsedNames, fileOpts)
			if err != nil {
				return err
			}
			if count == 0 {
				continue
			}

			fileSeq++
			outPath := filepath.Join(opts.OutDir, fmt.Sprintf("%03d_%s", fileSeq, filepath.Base(absOrig)))
			absOut, err := filepath.Abs(outPath)
			if err != nil {
				return fmt.Errorf("overlay: abs out path: %w", err)
			}
			if err := writeOverlayFileAtomic(absOut, rewritten); err != nil {
				return fmt.Errorf("overlay: write %s: %w", absOut, err)
			}
			replaced[absOrig] = absOut
			rewrittenBytes[absOrig] = rewritten
			reverseMap[absOut] = absOrig
			totalRewrites += count
		}
		return nil
	}

	for _, pkg := range targetPkgs {
		if shouldSkipPackage(pkg.PkgPath) {
			continue
		}
		tp := inPkgTests[pkg.PkgPath]
		if tp != nil {
			handledInPkgTests[pkg.PkgPath] = true
		}

		isCgo, err := packageUsesCgo(pkg)
		if err != nil {
			return nil, fmt.Errorf("overlay: inspect cgo imports in %s: %w", pkg.PkgPath, err)
		}
		if !isCgo && tp != nil {
			isCgo, err = packageUsesCgo(tp)
			if err != nil {
				return nil, fmt.Errorf("overlay: inspect cgo imports in %s (test): %w", tp.PkgPath, err)
			}
		}
		if isCgo {
			warnings = append(warnings, fmt.Sprintf("skipping cgo package %s", pkg.PkgPath))
			continue
		}

		pkgUsedNames := collectPackageIdentNames(pkg)
		if tp != nil {
			for name := range collectPackageIdentNames(tp) {
				pkgUsedNames[name] = true
			}
		}

		if err := processPkgFiles(pkg, false, pkgUsedNames, opts); err != nil {
			return nil, err
		}
		if opts.InjectSched && tp != nil {
			testOpts := opts
			testOpts.InjectOS = false
			testOpts.InjectTime = false
			testOpts.InjectNet = false
			testOpts.InjectRand = false
			testOpts.InjectCover = false
			if err := processPkgFiles(tp, true, pkgUsedNames, testOpts); err != nil {
				return nil, err
			}
		}
	}

	// Handle test-only in-package test variants (packages with only `*_test.go` in `package foo`).
	if opts.InjectSched && len(inPkgTests) > 0 {
		tpKeys := make([]string, 0, len(inPkgTests))
		for k := range inPkgTests {
			if !handledInPkgTests[k] {
				tpKeys = append(tpKeys, k)
			}
		}
		slices.Sort(tpKeys)
		for _, k := range tpKeys {
			tp := inPkgTests[k]
			if shouldSkipPackage(tp.PkgPath) {
				continue
			}
			isCgo, err := packageUsesCgo(tp)
			if err != nil {
				return nil, fmt.Errorf("overlay: inspect cgo imports in %s (test): %w", tp.PkgPath, err)
			}
			if isCgo {
				warnings = append(warnings, fmt.Sprintf("skipping cgo package %s", tp.PkgPath))
				continue
			}
			testOpts := opts
			testOpts.InjectOS = false
			testOpts.InjectTime = false
			testOpts.InjectNet = false
			testOpts.InjectRand = false
			testOpts.InjectCover = false
			if err := processPkgFiles(tp, true, collectPackageIdentNames(tp), testOpts); err != nil {
				return nil, err
			}
		}
	}

	// Re-typecheck the union of instrumented packages and test packages (plus transitive deps)
	// so cross-package *os.File / *time.Timer escapes, CLI/library skew, or missing
	// github.com/ironpark/homun go.mod requirements fail immediately at original file:line positions.
	if totalRewrites > 0 {
		verifyPkgs := mergePatterns(opts.Packages, opts.TestPkgs)
		if err := verifyOverlaidPackages(dir, verifyPkgs, opts.BuildFlags, rewrittenBytes, reverseMap); err != nil {
			return nil, err
		}
	}

	overlayReplace := make(map[string]string, len(replaced)*2)
	for orig, repl := range replaced {
		overlayReplace[orig] = repl
		if realOrig, err := filepath.EvalSymlinks(orig); err == nil && realOrig != orig {
			if _, exists := overlayReplace[realOrig]; !exists {
				overlayReplace[realOrig] = repl
			}
		}
	}
	overlayDoc := struct {
		Replace map[string]string `json:"Replace"`
	}{
		Replace: overlayReplace,
	}
	rawJSON, err := json.MarshalIndent(overlayDoc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("overlay: marshal overlay.json: %w", err)
	}
	overlayPath := filepath.Join(opts.OutDir, "overlay.json")
	if err := writeOverlayFileAtomic(overlayPath, rawJSON); err != nil {
		return nil, fmt.Errorf("overlay: write overlay.json: %w", err)
	}
	return &Result{
		OverlayFile:  overlayPath,
		Replaced:     replaced,
		RewriteCount: totalRewrites,
		Warnings:     warnings,
	}, nil
}

func mergePatterns(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func isProdPackage(p *packages.Package) bool {
	if p == nil || p.ForTest != "" {
		return false
	}
	// Synthetic test binary main packages generated by `go/packages` have Name == "main",
	// ID ending in ".test", and only a generated _testmain.go file in GoFiles (or none).
	// Ordinary modules named e.g. `example.test` have real user .go files.
	if p.Name == "main" && strings.HasSuffix(p.ID, ".test") {
		if len(p.GoFiles) == 0 || (len(p.GoFiles) == 1 && (filepath.Base(p.GoFiles[0]) == "_testmain.go" || !strings.HasSuffix(p.GoFiles[0], ".go"))) {
			return false
		}
	}
	return true
}

func isInPkgTestPackage(p *packages.Package) bool {
	return p != nil && p.ForTest != "" && p.ForTest == p.PkgPath
}

func collectInPkgTestPackages(loadedPkgs []*packages.Package) map[string]*packages.Package {
	out := make(map[string]*packages.Package)
	for _, p := range loadedPkgs {
		if isInPkgTestPackage(p) {
			if _, exists := out[p.PkgPath]; !exists {
				out[p.PkgPath] = p
			}
		}
	}
	return out
}

func collectTargetPackages(loadedPkgs []*packages.Package, includeDeps bool) []*packages.Package {
	if !includeDeps {
		var out []*packages.Package
		seen := make(map[string]bool)
		for _, p := range loadedPkgs {
			if isProdPackage(p) && !seen[p.PkgPath] {
				seen[p.PkgPath] = true
				out = append(out, p)
			}
		}
		return out
	}

	allowedMods := make(map[string]bool)
	for _, p := range loadedPkgs {
		if p != nil && p.Module != nil && p.Module.Path != "" {
			allowedMods[p.Module.Path] = true
		}
	}
	if len(allowedMods) == 0 {
		// GOPATH / non-module fallback: collect root production packages directly.
		var out []*packages.Package
		seen := make(map[string]bool)
		for _, p := range loadedPkgs {
			if isProdPackage(p) && !seen[p.PkgPath] {
				seen[p.PkgPath] = true
				out = append(out, p)
			}
		}
		return out
	}
	seenProd := make(map[string]bool)
	seenVisited := make(map[string]bool)
	var out []*packages.Package

	// Traverse the entire non-stdlib import graph (even through external helper modules) so
	// same-module packages reached via third-party/workspace wrappers are still discovered,
	// while only collecting packages belonging to allowedMods as rewrite candidates.
	var visit func(p *packages.Package)
	visit = func(p *packages.Package) {
		if p == nil || seenVisited[p.ID] {
			return
		}
		seenVisited[p.ID] = true
		if isProdPackage(p) && p.Module != nil && allowedMods[p.Module.Path] && !seenProd[p.PkgPath] {
			seenProd[p.PkgPath] = true
			out = append(out, p)
		}
		impKeys := make([]string, 0, len(p.Imports))
		for k := range p.Imports {
			impKeys = append(impKeys, k)
		}
		slices.Sort(impKeys)
		for _, k := range impKeys {
			dep := p.Imports[k]
			if dep != nil && dep.Module != nil {
				visit(dep)
			}
		}
	}
	for _, p := range loadedPkgs {
		visit(p)
	}
	return out
}

// packageUsesCgo inspects the raw source files listed in pkg.GoFiles via parser.ImportsOnly.
// go/packages strips "C" from pkg.Imports and compiles cgo files into preprocessed cache files
// whose Syntax no longer contains `import "C"`, so raw source inspection is required.
func packageUsesCgo(pkg *packages.Package) (bool, error) {
	fset := token.NewFileSet()
	for _, gf := range pkg.GoFiles {
		f, err := parser.ParseFile(fset, gf, nil, parser.ImportsOnly)
		if err != nil {
			return false, fmt.Errorf("parse imports of %s: %w", gf, err)
		}
		for _, imp := range f.Imports {
			if p, err := strconv.Unquote(imp.Path.Value); err == nil && p == "C" {
				return true, nil
			}
		}
	}
	return false, nil
}

func shouldSkipPackage(pkgPath string) bool {
	if pkgPath == "github.com/ironpark/homun" {
		return true
	}
	if strings.HasPrefix(pkgPath, "github.com/ironpark/homun/") {
		return !strings.HasPrefix(pkgPath, "github.com/ironpark/homun/examples/")
	}
	return false
}

func verifyOverlaidPackages(
	dir string,
	patterns []string,
	buildFlags []string,
	rewrittenBytes map[string][]byte,
	reverseMap map[string]string,
) error {
	overlayBytes := make(map[string][]byte, len(rewrittenBytes)*2)
	for orig, b := range rewrittenBytes {
		overlayBytes[orig] = b
		if realOrig, err := filepath.EvalSymlinks(orig); err == nil && realOrig != orig {
			if _, exists := overlayBytes[realOrig]; !exists {
				overlayBytes[realOrig] = b
			}
		}
	}

	cfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedTypes |
			packages.NeedFiles |
			packages.NeedImports |
			packages.NeedDeps,
		Dir:        dir,
		Tests:      true,
		BuildFlags: slices.Clone(buildFlags),
		Overlay:    overlayBytes,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return fmt.Errorf("overlay: re-typecheck failed: %w", err)
	}

	seenErr := make(map[string]bool)
	var errs []string
	packages.Visit(pkgs, nil, func(pkg *packages.Package) {
		for _, pe := range pkg.Errors {
			msg := pe.Error()
			for outPath, origPath := range reverseMap {
				msg = strings.ReplaceAll(msg, outPath, origPath)
			}
			if strings.Contains(msg, "no required module provides package github.com/ironpark/homun/") {
				msg += " (hint: ensure github.com/ironpark/homun is required in go.mod via `go get github.com/ironpark/homun`)"
			} else if strings.Contains(msg, "inconsistent vendoring") || (strings.Contains(msg, "cannot find package") && strings.Contains(msg, "github.com/ironpark/homun/")) {
				msg += " (hint: when using -mod=vendor, vendor github.com/ironpark/homun packages or run with -mod=readonly)"
			}
			if !seenErr[msg] {
				seenErr[msg] = true
				errs = append(errs, msg)
			}
		}
	})
	if len(errs) > 0 {
		return fmt.Errorf("overlay: type-check after instrumentation failed:\n  %s", strings.Join(errs, "\n  "))
	}
	return nil
}

func collectPackageIdentNames(pkg *packages.Package) map[string]bool {
	used := make(map[string]bool)
	if pkg.Types != nil && pkg.Types.Scope() != nil {
		for _, name := range pkg.Types.Scope().Names() {
			used[name] = true
		}
	}
	for _, f := range pkg.Syntax {
		ast.Inspect(f, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id != nil {
				used[id.Name] = true
			}
			return true
		})
	}
	return used
}

func pickHygienicAlias(base string, used map[string]bool) string {
	if !used[base] {
		return base
	}
	for i := 1; ; i++ {
		cand := fmt.Sprintf("%s_%d", base, i)
		if !used[cand] {
			return cand
		}
	}
}

// pickHygienicPrefix chooses a prefix (e.g. "__homun_go") such that no identifier in used
// equals the prefix or starts with prefix+"_", guaranteeing generated suffixed locals
// (`<prefix>_f`, `<prefix>_a0`, ...) never shadow user identifiers.
func pickHygienicPrefix(base string, used map[string]bool) string {
	collides := func(cand string) bool {
		if used[cand] {
			return true
		}
		pref := cand + "_"
		for name := range used {
			if strings.HasPrefix(name, pref) {
				return true
			}
		}
		return false
	}
	if !collides(base) {
		return base
	}
	for i := 1; ; i++ {
		cand := fmt.Sprintf("%s_%d", base, i)
		if !collides(cand) {
			return cand
		}
	}
}

// checkTypeAssertions rejects any type assertion (`x.(T)`) or type switch case (`case T:`)
// whose resolved go/types type (following aliases, pointers, interfaces, and composite types)
// mentions a rewritten stdlib type (`os.File`, `time.Timer`, or `sync.*`), preventing silent
// divergence for passthrough or uninstrumented handles (including aliases like `type F = *os.File`).
func checkTypeAssertions(fset *token.FileSet, file *ast.File, info *types.Info, origPath string, opts Options) error {
	var firstErr error
	checkExpr := func(expr ast.Expr) {
		if expr == nil || firstErr != nil {
			return
		}
		tv, ok := info.Types[expr]
		if !ok || tv.Type == nil {
			return
		}
		if pkgPath, symName, found := findRewrittenStdType(tv.Type, opts, make(map[types.Type]bool)); found {
			pos := fset.Position(expr.Pos())
			target := pkgPath
			if target == "sync" {
				target = "sched"
			}
			firstErr = fmt.Errorf("overlay: %s:%d: type assertion/switch on %s.%s is unsupported under -inject=%s (would silently diverge for passthrough/uninstrumented handles)", origPath, pos.Line, pkgPath, symName, target)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if firstErr != nil {
			return false
		}
		switch node := n.(type) {
		case *ast.TypeAssertExpr:
			checkExpr(node.Type)
		case *ast.TypeSwitchStmt:
			if node.Body != nil {
				for _, stmt := range node.Body.List {
					if cc, ok := stmt.(*ast.CaseClause); ok {
						for _, expr := range cc.List {
							checkExpr(expr)
						}
					}
				}
			}
		}
		return true
	})
	return firstErr
}

func findRewrittenStdType(t types.Type, opts Options, seen map[types.Type]bool) (string, string, bool) {
	if t == nil {
		return "", "", false
	}
	t = types.Unalias(t)
	if seen[t] {
		return "", "", false
	}
	seen[t] = true

	switch u := t.(type) {
	case *types.Named:
		if obj := u.Obj(); obj != nil && obj.Pkg() != nil {
			p := obj.Pkg().Path()
			n := obj.Name()
			if opts.InjectOS && p == "os" && (n == "File" || n == "Root") {
				return "os", n, true
			}
			if opts.InjectTime && p == "time" && (n == "Timer" || n == "Ticker") {
				return "time", n, true
			}
			if opts.InjectSched && p == "sync" && syncSymbolPolicy[n] == symRewrite {
				return "sync", n, true
			}
			if opts.InjectNet && p == "net" && (n == "Dialer" || n == "ListenConfig") {
				return "net", n, true
			}
		}
		// Inspect generic type arguments too (e.g. Box[*os.File]).
		if targs := u.TypeArgs(); targs != nil {
			for t := range targs.Types() {
				if p, n, ok := findRewrittenStdType(t, opts, seen); ok {
					return p, n, true
				}
			}
		}
		// Named interfaces match structurally in Go, so check their underlying interface methods/embeds.
		if iface, ok := u.Underlying().(*types.Interface); ok {
			if p, n, ok := findRewrittenStdType(iface, opts, seen); ok {
				return p, n, true
			}
		}
	case *types.Interface:
		for method := range u.Methods() {
			if p, n, ok := findRewrittenStdType(method.Type(), opts, seen); ok {
				return p, n, true
			}
		}
		for etyp := range u.EmbeddedTypes() {
			if p, n, ok := findRewrittenStdType(etyp, opts, seen); ok {
				return p, n, true
			}
		}
	case *types.Union:
		for term := range u.Terms() {
			if p, n, ok := findRewrittenStdType(term.Type(), opts, seen); ok {
				return p, n, true
			}
		}
	case *types.TypeParam:
		return findRewrittenStdType(u.Constraint(), opts, seen)
	case *types.Pointer:
		return findRewrittenStdType(u.Elem(), opts, seen)
	case *types.Slice:
		return findRewrittenStdType(u.Elem(), opts, seen)
	case *types.Array:
		return findRewrittenStdType(u.Elem(), opts, seen)
	case *types.Chan:
		return findRewrittenStdType(u.Elem(), opts, seen)
	case *types.Map:
		if p, n, ok := findRewrittenStdType(u.Key(), opts, seen); ok {
			return p, n, true
		}
		return findRewrittenStdType(u.Elem(), opts, seen)
	case *types.Struct:
		for field := range u.Fields() {
			if p, n, ok := findRewrittenStdType(field.Type(), opts, seen); ok {
				return p, n, true
			}
		}
	case *types.Signature:
		for v := range u.Params().Variables() {
			if p, n, ok := findRewrittenStdType(v.Type(), opts, seen); ok {
				return p, n, true
			}
		}
		for v := range u.Results().Variables() {
			if p, n, ok := findRewrittenStdType(v.Type(), opts, seen); ok {
				return p, n, true
			}
		}
	}
	return "", "", false
}

func rewriteFile(
	fset *token.FileSet,
	file *ast.File,
	typesPkg *types.Package,
	info *types.Info,
	origPath string,
	pkgUsedNames map[string]bool,
	opts Options,
) ([]byte, int, error) {
	src, err := os.ReadFile(origPath)
	if err != nil {
		return nil, 0, fmt.Errorf("overlay: read %s: %w", origPath, err)
	}
	tf := fset.File(file.Pos())
	if tf == nil {
		return nil, 0, fmt.Errorf("overlay: missing token.File for %s", origPath)
	}
	if tf.Size() != len(src) {
		return nil, 0, fmt.Errorf("overlay: source file %s changed on disk during analysis (parsed %d bytes, read %d bytes)", origPath, tf.Size(), len(src))
	}

	needsNodeEnv := (opts.InjectOS || opts.InjectTime || opts.InjectNet || opts.InjectRand) && !opts.InjectSched

	// Reject dot imports of instrumented stdlib packages and bypass packages.
	for _, imp := range file.Imports {
		if imp.Name == nil || imp.Name.Name != "." {
			continue
		}
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if (opts.InjectOS && (impPath == "os" || impPath == "path/filepath" || osBypassPackages[impPath] != nil)) ||
			((opts.InjectTime || opts.InjectSched || needsNodeEnv) && impPath == "time") ||
			(opts.InjectNet && (impPath == "net" || netBypassPackages[impPath] != nil)) ||
			(opts.InjectRand && (impPath == "math/rand" || impPath == "math/rand/v2" || randBypassPackages[impPath] != nil)) ||
			(opts.InjectSched && (impPath == "sync" || impPath == "runtime" || impPath == "context")) ||
			(opts.InjectSched && opts.Granularity == "atomic" && impPath == "sync/atomic") ||
			(needsNodeEnv && impPath == "context") {
			pos := fset.Position(imp.Pos())
			return nil, 0, fmt.Errorf("overlay: %s:%d: dot import of %q is unsupported under -inject", origPath, pos.Line, impPath)
		}
	}

	if err := checkTypeAssertions(fset, file, info, origPath, opts); err != nil {
		return nil, 0, err
	}

	osAlias := pickHygienicAlias("__homun_os", pkgUsedNames)
	filepathAlias := pickHygienicAlias("__homun_filepath", pkgUsedNames)
	timeAlias := pickHygienicAlias("__homun_time", pkgUsedNames)
	syncAlias := pickHygienicAlias("__homun_sync", pkgUsedNames)
	netAlias := pickHygienicAlias("__homun_net", pkgUsedNames)
	randV1Alias := pickHygienicAlias("__homun_randv1", pkgUsedNames)
	randV2Alias := pickHygienicAlias("__homun_randv2", pkgUsedNames)
	covAlias := pickHygienicAlias("__homun_cov", pkgUsedNames)
	schedAlias := pickHygienicAlias("__homun_sched", pkgUsedNames)
	simAlias := pickHygienicAlias("__homun_sim", pkgUsedNames)
	goVarPrefix := pickHygienicPrefix("__homun_go", pkgUsedNames)
	selectVarPrefix := pickHygienicPrefix("__homun_s", pkgUsedNames)

	var patches []bytePatch
	rewrittenIdents := make(map[*ast.Ident]bool)
	usedOSImport := false
	usedFilepathImport := false
	usedTimeImport := false
	usedSyncImport := false
	usedNetImport := false
	usedRandV1Import := false
	usedRandV2Import := false
	usedCovImport := false
	usedSchedImport := false
	usedSimImport := false
	var firstErr error

	ast.Inspect(file, func(n ast.Node) bool {
		if firstErr != nil {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}

		if opts.InjectOS || opts.InjectNet {
			var fn *types.Func
			if selInfo := info.Selections[sel]; selInfo != nil {
				fn, _ = selInfo.Obj().(*types.Func)
			}
			if fn == nil {
				fn, _ = info.Uses[sel.Sel].(*types.Func)
			}
			if opts.InjectNet {
				if typeKey, methodName, ok := matchBypassMethod(fn, netBypassMethods); ok {
					pos := fset.Position(sel.Pos())
					firstErr = fmt.Errorf("overlay: %s:%d: (*%s).%s bypasses sim.Transport and is unsupported under -inject=net (use net.Listen + srv.Serve instead)", origPath, pos.Line, typeKey, methodName)
					return false
				}
			}
			if opts.InjectOS {
				if typeKey, methodName, ok := matchBypassMethod(fn, osBypassMethods); ok {
					pos := fset.Position(sel.Pos())
					firstErr = fmt.Errorf("overlay: %s:%d: (*%s).%s bypasses sim.Disk by reading cert/key files from the host OS and is unsupported under -inject=os (load tls.Certificate via os.ReadFile and pass tls.Config instead)", origPath, pos.Line, typeKey, methodName)
					return false
				}
			}
		}

		if id, ok := sel.X.(*ast.Ident); ok {
			if pkgName, ok := info.Uses[id].(*types.PkgName); ok && pkgName != nil && pkgName.Imported() != nil {
				impPath := pkgName.Imported().Path()
				sym := sel.Sel.Name

				if opts.InjectOS {
					if bypassSyms, ok := osBypassPackages[impPath]; ok && bypassSyms[sym] {
						pos := fset.Position(sel.Pos())
						firstErr = fmt.Errorf("overlay: %s:%d: %s.%s bypasses sim.Disk and is unsupported under -inject=os", origPath, pos.Line, impPath, sym)
						return false
					}
				}
				if opts.InjectNet {
					if bypassSyms, ok := netBypassPackages[impPath]; ok && bypassSyms[sym] {
						pos := fset.Position(sel.Pos())
						firstErr = fmt.Errorf("overlay: %s:%d: %s.%s bypasses sim.Transport and is unsupported under -inject=net", origPath, pos.Line, impPath, sym)
						return false
					}
				}
				if opts.InjectRand {
					if bypassSyms, ok := randBypassPackages[impPath]; ok && bypassSyms[sym] {
						pos := fset.Position(sel.Pos())
						firstErr = fmt.Errorf("overlay: %s:%d: %s.%s bypasses deterministic RNG and is unsupported under -inject=rand", origPath, pos.Line, impPath, sym)
						return false
					}
				}

				var policy symbolAction
				var alias string
				var targetName string
				switch {
				case opts.InjectOS && impPath == "os":
					policy = osSymbolPolicy[sym]
					alias = osAlias
					targetName = "os"
				case opts.InjectOS && impPath == "path/filepath":
					policy = filepathSymbolPolicy[sym]
					alias = filepathAlias
					targetName = "os"
				case opts.InjectTime && impPath == "time":
					policy = timeSymbolPolicy[sym]
					alias = timeAlias
					targetName = "time"
				case opts.InjectNet && impPath == "net":
					policy = netSymbolPolicy[sym]
					alias = netAlias
					targetName = "net"
				case opts.InjectRand && impPath == "math/rand":
					policy = randV1SymbolPolicy[sym]
					alias = randV1Alias
					targetName = "rand"
				case opts.InjectRand && impPath == "math/rand/v2":
					policy = randV2SymbolPolicy[sym]
					alias = randV2Alias
					targetName = "rand"
				default:
					return true
				}

				switch policy {
				case symPassthrough:
					return true
				case symUnsupported:
					pos := fset.Position(sel.Pos())
					firstErr = fmt.Errorf("overlay: %s:%d: %s.%s is unsupported under -inject=%s (would diverge from simulated runtime)", origPath, pos.Line, impPath, sym, targetName)
					return false
				case symUnknown:
					pos := fset.Position(sel.Pos())
					firstErr = fmt.Errorf("overlay: %s:%d: unclassified stdlib symbol %s.%s under -inject=%s", origPath, pos.Line, impPath, sym, targetName)
					return false
				case symRewrite:
					// Patch ONLY the qualifier sel.X so newlines/comments between qualifier
					// and selector (`os.\nOpen`) and embedded field names (`*os.File`) are preserved.
					start := tf.Offset(id.Pos())
					end := tf.Offset(id.End())
					if start < 0 || end > len(src) || start >= end {
						return true
					}
					patches = append(patches, bytePatch{
						start: start,
						end:   end,
						repl:  alias,
					})
					rewrittenIdents[id] = true
					switch impPath {
					case "os":
						usedOSImport = true
					case "path/filepath":
						usedFilepathImport = true
					case "time":
						usedTimeImport = true
					case "net":
						usedNetImport = true
					case "math/rand":
						usedRandV1Import = true
					case "math/rand/v2":
						usedRandV2Import = true
					}
					return false
				}
			}
		}
		return true
	})

	if firstErr != nil {
		return nil, 0, firstErr
	}

	if opts.InjectCover {
		patches, usedCovImport = collectCovRewrites(file, typesPkg, info, src, tf, origPath, covAlias, patches)
	}

	var extraFileAliases map[string]string // predeclared basic name -> hygienic file-scope alias (e.g. "uint64" -> "__homun_t_uint64")
	if opts.InjectSched {
		var schedRewritten map[*ast.Ident]bool
		patches, usedSyncImport, usedSchedImport, schedRewritten, extraFileAliases, err = collectSchedRewrites(
			fset, file, typesPkg, info, src, tf, origPath, pkgUsedNames,
			opts, osAlias, timeAlias, syncAlias, netAlias, schedAlias, goVarPrefix, selectVarPrefix,
			&usedOSImport, &usedTimeImport, &usedNetImport, patches,
		)
		if err != nil {
			return nil, 0, err
		}
		for id := range schedRewritten {
			rewrittenIdents[id] = true
		}
	} else if needsNodeEnv {
		var nodeEnvRewritten map[*ast.Ident]bool
		patches, usedSimImport, nodeEnvRewritten, extraFileAliases, err = collectNodeEnvRewrites(
			fset, file, typesPkg, info, src, tf, origPath, pkgUsedNames,
			opts, osAlias, timeAlias, netAlias, simAlias, goVarPrefix,
			&usedOSImport, &usedTimeImport, &usedNetImport, patches,
		)
		if err != nil {
			return nil, 0, err
		}
		for id := range nodeEnvRewritten {
			rewrittenIdents[id] = true
		}
	}

	rewriteCount := len(patches)
	if rewriteCount == 0 {
		return nil, 0, nil
	}

	// Count any remaining non-rewritten references to each imported PkgName so imports that
	// became completely unused can be blanked in-place on the exact same line.
	remainingPkgUses := make(map[*types.PkgName]int)
	ast.Inspect(file, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || rewrittenIdents[id] {
			return true
		}
		if pkgName, ok := info.Uses[id].(*types.PkgName); ok && pkgName != nil {
			remainingPkgUses[pkgName]++
		}
		return true
	})

	for _, imp := range file.Imports {
		impPath, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			continue
		}
		if !((opts.InjectOS && (impPath == "os" || impPath == "path/filepath")) ||
			((opts.InjectTime || opts.InjectSched || needsNodeEnv) && impPath == "time") ||
			(opts.InjectNet && impPath == "net") ||
			(opts.InjectRand && (impPath == "math/rand" || impPath == "math/rand/v2")) ||
			(opts.InjectSched && (impPath == "sync" || impPath == "runtime" || impPath == "context")) ||
			(needsNodeEnv && impPath == "context")) {
			continue
		}
		if imp.Name != nil && imp.Name.Name == "_" {
			continue
		}
		var obj types.Object
		if imp.Name != nil {
			obj = info.Defs[imp.Name]
		} else {
			obj = info.Implicits[imp]
		}
		pkgName, ok := obj.(*types.PkgName)
		if !ok || pkgName == nil {
			continue
		}
		if remainingPkgUses[pkgName] == 0 {
			start := tf.Offset(imp.Pos())
			end := tf.Offset(imp.End())
			if start >= 0 && end <= len(src) && start < end {
				// Wrap preserved newlines in a block comment so Go's automatic semicolon
				// insertion after `_` never turns a multiline import spec into `_ ; "os"`.
				sep := " "
				if comment := preserveNewlinesComment(src[start:end]); comment != "" {
					sep = " " + comment + " "
				}
				patches = append(patches, bytePatch{
					start: start,
					end:   end,
					repl:  "_" + sep + imp.Path.Value,
				})
			}
		}
	}

	// Inject aliased shim imports right after `package <name>` on the exact same line so
	// every subsequent line number in the file remains 100% identical to the original source.
	var importStmts strings.Builder
	for _, spec := range []struct {
		used  bool
		alias string
		path  string
	}{
		{usedOSImport, osAlias, injectOSImportPath},
		{usedFilepathImport, filepathAlias, injectFilepathImportPath},
		{usedTimeImport, timeAlias, injectTimeImportPath},
		{usedSyncImport, syncAlias, injectSyncImportPath},
		{usedNetImport, netAlias, injectNetImportPath},
		{usedRandV1Import, randV1Alias, injectRandV1ImportPath},
		{usedRandV2Import, randV2Alias, injectRandV2ImportPath},
		{usedCovImport, covAlias, injectCovImportPath},
		{usedSchedImport, schedAlias, schedImportPath},
		{usedSimImport, simAlias, simImportPath},
	} {
		if spec.used {
			fmt.Fprintf(&importStmts, "; import %s %q", spec.alias, spec.path)
		}
	}
	pkgEnd := tf.Offset(file.Name.End())
	patches = append(patches, bytePatch{
		start: pkgEnd,
		end:   pkgEnd,
		order: patchOrderDefault,
		repl:  importStmts.String(),
	})

	// Append hygienic file-scope type aliases and/or overlay coverage activation right after
	// the final top-level declaration (zero newlines added, zero public API surface).
	if (len(extraFileAliases) > 0 || usedCovImport) && len(file.Decls) > 0 {
		lastDeclEnd := tf.Offset(file.Decls[len(file.Decls)-1].End())
		if lastDeclEnd > 0 && lastDeclEnd <= len(src) {
			var tailDecls strings.Builder
			if len(extraFileAliases) > 0 {
				keys := make([]string, 0, len(extraFileAliases))
				for k := range extraFileAliases {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for _, k := range keys {
					fmt.Fprintf(&tailDecls, "; type %s = %s", extraFileAliases[k], k)
				}
			}
			if usedCovImport {
				fmt.Fprintf(&tailDecls, "; var _ = %s.Enable()", covAlias)
			}
			patches = append(patches, bytePatch{
				start: lastDeclEnd,
				end:   lastDeclEnd,
				order: patchOrderDefault,
				repl:  tailDecls.String(),
			})
		}
	}

	// Apply patches in descending offset order (non-overlapping, deterministic tie-breaking).
	out := applyBytePatches(src, patches)

	// Hard invariant: exact newline count preservation.
	if origNL, outNL := bytes.Count(src, []byte("\n")), bytes.Count(out, []byte("\n")); origNL != outNL {
		return nil, 0, fmt.Errorf("overlay: internal error: newline count drifted in %s (%d -> %d)", origPath, origNL, outNL)
	}
	return out, rewriteCount, nil
}

// matchBypassMethod reports whether fn is a stdlib method listed in table.
func matchBypassMethod(fn *types.Func, table map[string]map[string]bool) (typeKey, methodName string, ok bool) {
	if fn == nil {
		return "", "", false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return "", "", false
	}
	recvType := types.Unalias(sig.Recv().Type())
	if ptr, ok := recvType.(*types.Pointer); ok {
		recvType = types.Unalias(ptr.Elem())
	}
	named, ok := recvType.(*types.Named)
	if !ok {
		return "", "", false
	}
	obj := named.Obj()
	if obj == nil || obj.Pkg() == nil {
		return "", "", false
	}
	typeKey = obj.Pkg().Path() + "." + obj.Name()
	methodName = fn.Name()
	if methods := table[typeKey]; methods[methodName] {
		return typeKey, methodName, true
	}
	return "", "", false
}

func writeOverlayFileAtomic(path string, data []byte) error {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular file or symlink %s", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".homun-overlay-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
