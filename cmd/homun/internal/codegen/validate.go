package codegen

import (
	"bytes"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/packages"
)

func hasGeneratedHeader(src []byte) bool {
	if bytes.HasPrefix(src, []byte(generatedHeader)) {
		return true
	}
	// Also recognize files with a leading //go:build constraint line followed by generatedHeader.
	rest := src
	for range 4 {
		line, after, found := bytes.Cut(rest, []byte("\n"))
		trimmed := bytes.TrimSpace(line)
		if bytes.Equal(trimmed, []byte(generatedHeader)) {
			return true
		}
		if len(trimmed) > 0 && !bytes.HasPrefix(trimmed, []byte("//go:build ")) && !bytes.HasPrefix(trimmed, []byte("// +build ")) {
			return false
		}
		if !found {
			break
		}
		rest = after
	}
	return false
}

func sameDirPath(a, b string) bool {
	if a == b {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	if errA == nil && errB == nil {
		return os.SameFile(fa, fb)
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA == nil && errB == nil {
		return ra == rb
	}
	return false
}

func readRegularFileIfExists(path string) ([]byte, bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, true, fmt.Errorf("refusing non-regular or symlink file %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, true, err
	}
	return data, true, nil
}

func parsePackageClause(src []byte) string {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", src, parser.PackageClauseOnly)
	if err != nil || f == nil || f.Name == nil {
		return ""
	}
	return f.Name.Name
}

// validateGeneratedWithTypes type-checks the freshly generated file in memory against
// the target package (including its *_test.go files) before writing anything to disk.
func validateGeneratedWithTypes(absDir, absOutPath string, formatted []byte, buildFlags []string, customFns map[string]bool, strictCustom bool) error {
	cfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedDeps |
			packages.NeedTypes,
		Dir:        absDir,
		BuildFlags: buildFlags,
		Tests:      true,
		Overlay: map[string][]byte{
			absOutPath: formatted,
		},
	}
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		return fmt.Errorf("homun gen: type-check load failed: %w", err)
	}

	cleanOut := filepath.Clean(absOutPath)
	base := filepath.Base(cleanOut)
	foundInCompiled := false
	var genErrs []string

	for _, p := range pkgs {
		containsOut := false
		for _, f := range p.CompiledGoFiles {
			if filepath.Clean(f) == cleanOut {
				containsOut = true
				foundInCompiled = true
				break
			}
		}
		if !containsOut {
			continue
		}
		for _, e := range p.Errors {
			if !errorBelongsToFile(e.Pos, cleanOut, base) {
				continue
			}
			// Allow undefined custom=<fn> when scaffolding before the user writes their test helper,
			// except in strict `-check` mode where the codebase must already compile cleanly.
			if !strictCustom && isUnwrittenCustomFnError(e.Msg, customFns) {
				continue
			}
			genErrs = append(genErrs, fmt.Sprintf("%s: %s", e.Pos, e.Msg))
		}
	}
	if !foundInCompiled {
		return fmt.Errorf("homun gen: generated file %s was not included in package compilation unit", base)
	}
	if len(genErrs) > 0 {
		return fmt.Errorf("homun gen: generated code failed go/types validation:\n  %s", strings.Join(genErrs, "\n  "))
	}
	return nil
}

func errorBelongsToFile(pos, cleanAbsPath, base string) bool {
	if pos == "" {
		return false
	}
	// Format is usually "/abs/path/file.go:line:col" or "file.go:line:col".
	filePart := pos
	if idx := strings.IndexByte(pos, ':'); idx > 0 {
		// On Windows drive letters like C:\..., check after index 1.
		if idx == 1 && len(pos) > 2 && (pos[2] == '\\' || pos[2] == '/') {
			if next := strings.IndexByte(pos[2:], ':'); next >= 0 {
				filePart = pos[:2+next]
			}
		} else {
			filePart = pos[:idx]
		}
	}
	cleanPos := filepath.Clean(filePart)
	return cleanPos == cleanAbsPath || cleanPos == base
}

func isUnwrittenCustomFnError(msg string, customFns map[string]bool) bool {
	if len(customFns) == 0 {
		return false
	}
	const prefix = "undefined: "
	if !strings.HasPrefix(msg, prefix) {
		return false
	}
	ident := strings.TrimSpace(strings.TrimPrefix(msg, prefix))
	return customFns[ident]
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".homun-gen-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
