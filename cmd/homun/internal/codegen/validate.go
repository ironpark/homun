package codegen

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func hasGeneratedHeader(src []byte) bool {
	// Match an exact whole header line (after optional leading //go:build or // +build
	// preamble lines), never a prefix match on a modified/hand-written first line.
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

// validateOutputsWithTypes type-checks and compiles all proposed generated files
// simultaneously via `go list -overlay=... -compiled -test -export -e -json`,
// leveraging the Go build cache (avoiding re-parsing stdlib/module dependencies
// from source under overlays) while requiring zero compile/type errors across
// all packages, test compilation units, and transitive dependencies before writing to disk.
func validateOutputsWithTypes(absDir string, overlays map[string][]byte, buildFlags []string) error {
	tmpDir, err := os.MkdirTemp("", "homun-gen-val-*")
	if err != nil {
		return fmt.Errorf("homun gen: create validation temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	replace := make(map[string]string, len(overlays))
	reverseReplace := make(map[string]string, len(overlays))
	expected := make(map[string]string, len(overlays))
	aliasToExpected := make(map[string]string, len(overlays)*2)
	found := make(map[string]bool, len(overlays))

	evalAbsDir, evalErr := filepath.EvalSymlinks(absDir)

	idx := 0
	for origPath, content := range overlays {
		cleanOrig := filepath.Clean(origPath)
		base := filepath.Base(cleanOrig)
		expected[cleanOrig] = base
		aliasToExpected[cleanOrig] = cleanOrig
		if evalErr == nil && evalAbsDir != "" {
			aliasToExpected[filepath.Clean(filepath.Join(evalAbsDir, base))] = cleanOrig
		}

		tmpFile := filepath.Join(tmpDir, fmt.Sprintf("%d_%s", idx, base))
		idx++
		if err := os.WriteFile(tmpFile, content, 0o600); err != nil {
			return fmt.Errorf("homun gen: write validation overlay %s: %w", base, err)
		}
		replace[cleanOrig] = tmpFile
		reverseReplace[filepath.Clean(tmpFile)] = cleanOrig
	}

	overlayPayload, err := json.Marshal(struct {
		Replace map[string]string `json:"Replace"`
	}{Replace: replace})
	if err != nil {
		return fmt.Errorf("homun gen: marshal validation overlay: %w", err)
	}
	overlayPath := filepath.Join(tmpDir, "overlay.json")
	if err := os.WriteFile(overlayPath, overlayPayload, 0o600); err != nil {
		return fmt.Errorf("homun gen: write validation overlay.json: %w", err)
	}

	args := []string{"list", "-overlay=" + overlayPath, "-compiled", "-test", "-export", "-e", "-json"}
	args = append(args, buildFlags...)
	args = append(args, ".")

	cmd := exec.Command("go", args...)
	cmd.Dir = absDir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()

	type goListErr struct {
		Pos string `json:"Pos"`
		Err string `json:"Err"`
	}
	type goListPkg struct {
		Dir             string      `json:"Dir"`
		CompiledGoFiles []string    `json:"CompiledGoFiles"`
		TestGoFiles     []string    `json:"TestGoFiles"`
		XTestGoFiles    []string    `json:"XTestGoFiles"`
		Error           *goListErr  `json:"Error"`
		DepsErrors      []goListErr `json:"DepsErrors"`
	}

	var genErrs []string
	seenErr := make(map[string]bool)
	recordErr := func(pos, msg string) {
		msg = strings.TrimSpace(msg)
		if msg == "" {
			return
		}
		line := msg
		if pos != "" {
			line = fmt.Sprintf("%s: %s", pos, msg)
		}
		if !seenErr[line] {
			seenErr[line] = true
			genErrs = append(genErrs, line)
		}
	}

	markFile := func(pkgDir, f string) {
		if f == "" {
			return
		}
		cf := filepath.Clean(f)
		if !filepath.IsAbs(cf) && pkgDir != "" {
			cf = filepath.Clean(filepath.Join(pkgDir, cf))
		}
		if orig, ok := reverseReplace[cf]; ok {
			cf = orig
		}
		if canon, ok := aliasToExpected[cf]; ok {
			found[canon] = true
		}
	}

	dec := json.NewDecoder(&stdout)
	for {
		var p goListPkg
		if decErr := dec.Decode(&p); decErr != nil {
			if errors.Is(decErr, io.EOF) {
				break
			}
			if runErr != nil {
				return fmt.Errorf("homun gen: type-check load failed: %w: %s", runErr, strings.TrimSpace(stderr.String()))
			}
			return fmt.Errorf("homun gen: decode go list output: %w", decErr)
		}
		for _, f := range p.CompiledGoFiles {
			markFile(p.Dir, f)
		}
		for _, f := range p.TestGoFiles {
			markFile(p.Dir, f)
		}
		for _, f := range p.XTestGoFiles {
			markFile(p.Dir, f)
		}
		if p.Error != nil {
			recordErr(p.Error.Pos, p.Error.Err)
		}
		for _, de := range p.DepsErrors {
			recordErr(de.Pos, de.Err)
		}
	}

	if runErr != nil && len(genErrs) == 0 {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return fmt.Errorf("homun gen: type-check load failed: %w", runErr)
		}
		return fmt.Errorf("homun gen: generated code failed go/types validation:\n  %s", msg)
	}

	for cleanOut, base := range expected {
		if !found[cleanOut] {
			return fmt.Errorf("homun gen: generated file %s was not included in package compilation unit", base)
		}
	}
	if len(genErrs) > 0 {
		return fmt.Errorf("homun gen: generated code failed go/types validation:\n  %s", strings.Join(genErrs, "\n  "))
	}
	return nil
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
