package codegen

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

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

type diskScanResult struct {
	specTestFiles []string
	inPkgName     string
	extPkgName    string
}

func parseBuildTags(raw string) (tags []string, expr string, err error) {
	if raw == "" {
		return nil, "", nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "", errors.New("homun gen: -tags must not be empty whitespace")
	}
	seen := make(map[string]bool)
	for commaSeg := range strings.SplitSeq(trimmed, ",") {
		fields := strings.Fields(commaSeg)
		if len(fields) == 0 {
			return nil, "", fmt.Errorf("homun gen: invalid -tags %q (empty tag entry)", raw)
		}
		for _, t := range fields {
			for _, r := range t {
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '.' {
					return nil, "", fmt.Errorf("homun gen: invalid build tag %q (allowed characters: Unicode letters, digits, '_', '.')", t)
				}
			}
			if !seen[t] {
				seen[t] = true
				tags = append(tags, t)
			}
		}
	}
	expr = strings.Join(tags, " && ")
	if _, err := constraint.Parse("//go:build " + expr); err != nil {
		return nil, "", fmt.Errorf("homun gen: invalid build constraint %q: %w", expr, err)
	}
	return tags, expr, nil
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
		// Skip ONLY the two fixed generated outputs when they carry the exact generated header.
		if (name == defaultInPkgSpecOut || name == defaultExtPkgSpecOut) && hasGeneratedHeader(data) {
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
	inBlockComment := false
	for len(rest) > 0 {
		line, after, found := bytes.Cut(rest, []byte("\n"))
		rawLine := string(line)
		cleaned := stripLineBlockComments(rawLine, &inBlockComment)
		trimmed := strings.TrimSpace(cleaned)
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

func stripLineBlockComments(line string, inBlock *bool) string {
	var b strings.Builder
	b.Grow(len(line))
	for i := 0; i < len(line); {
		if *inBlock {
			end := strings.Index(line[i:], "*/")
			if end < 0 {
				break
			}
			*inBlock = false
			i += end + 2
			continue
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '/' {
			b.WriteString(line[i:])
			break
		}
		if i+1 < len(line) && line[i] == '/' && line[i+1] == '*' {
			*inBlock = true
			i += 2
			continue
		}
		b.WriteByte(line[i])
		i++
	}
	return b.String()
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
