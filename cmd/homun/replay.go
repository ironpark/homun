package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/homun/cmd/homun/internal/replaytoken"
)

type decodedReplayInfo struct {
	Raw        string
	Version    string
	PropHash   string
	Count      int
	SchemaHash string
	Values     []uint64
}

type capturedReplayDraw struct {
	Label string `json:"label"`
	Type  string `json:"type"`
	GoLit string `json:"go_lit"`
	Exact bool   `json:"exact"`
	Text  string `json:"text"`
}

type capturedReplayStep struct {
	Step   int    `json:"step"`
	Action string `json:"action"`
	Desc   string `json:"desc"`
	Obs    string `json:"obs,omitempty"`
}

type capturedReplayTrace struct {
	PropID     string               `json:"prop_id"`
	TestName   string               `json:"test_name"`
	PkgName    string               `json:"pkg_name,omitempty"`
	Token      string               `json:"token"`
	Outcome    string               `json:"outcome"`
	FailureSig string               `json:"failure_sig,omitempty"`
	FailureMsg string               `json:"failure_msg,omitempty"`
	Draws      []capturedReplayDraw `json:"draws,omitempty"`
	Steps      []capturedReplayStep `json:"steps,omitempty"`
	Logs       []string             `json:"logs,omitempty"`
}

func runReplay(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("homun replay", flag.ContinueOnError)
	snippetFlag := fs.String("snippet", "", "emit a copy-pasteable Go regression test function with this name (e.g. TestSortRegression)")
	emitGoFlag := fs.String("emit-go", "", "run -run with replay trace capture and emit a standalone zero-homun Go test function with this name")
	outFlag := fs.String("out", "", "optional output file path for -emit-go (default: stdout)")
	runFlag := fs.String("run", "", "run `go test -count=1 -v -run=<pattern>` with HOMUN_REPLAY set to the token")
	pkgFlag := fs.String("pkg", "./...", "package pattern for -run (default \"./...\")")
	limitFlag := fs.Int("limit", 16, "maximum number of decoded choice values to preview")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 1 {
		for _, a := range fs.Args()[min(1, fs.NArg()):] {
			if strings.HasPrefix(a, "-") {
				return errors.New("homun replay: expected exactly one replay token or .replay file path (note: flags like -snippet, -emit-go, and -run must appear before the token/file)")
			}
		}
		return errors.New("homun replay: expected exactly one replay token or .replay file path")
	}

	rawInput := strings.TrimSpace(fs.Arg(0))
	rawToken, sourceDesc, err := loadReplayInput(rawInput)
	if err != nil {
		return err
	}

	info, err := parseReplayTokenDetailed(rawToken)
	if err != nil {
		return fmt.Errorf("homun replay: %w", err)
	}

	if *snippetFlag != "" && (*runFlag != "" || *emitGoFlag != "") {
		return errors.New("homun replay: -snippet cannot be combined with -run or -emit-go")
	}
	if *outFlag != "" && *emitGoFlag == "" {
		return errors.New("homun replay: -out requires -emit-go")
	}
	if *emitGoFlag != "" && *runFlag == "" {
		return errors.New("homun replay: -emit-go requires -run=<pattern> to capture drawn values/steps")
	}

	if *snippetFlag != "" {
		fnName := strings.TrimSpace(*snippetFlag)
		if !isValidGoTestFuncName(fnName) {
			return fmt.Errorf("homun replay: -snippet %q must be a valid Go Test* function identifier", fnName)
		}
		fmt.Fprintf(stdout, "func %s(t *testing.T) {\n", fnName)
		fmt.Fprintf(stdout, "\thomun.Replay(t, %q, myProperty, homun.WithIgnorePropHash())\n", info.Raw)
		fmt.Fprintf(stdout, "}\n")
		return nil
	}

	if *emitGoFlag != "" {
		fnName := strings.TrimSpace(*emitGoFlag)
		if !isValidGoTestFuncName(fnName) {
			return fmt.Errorf("homun replay: -emit-go %q must be a valid Go Test* function identifier", fnName)
		}
		return runReplayEmitGo(info, *runFlag, *pkgFlag, fnName, strings.TrimSpace(*outFlag), stdout)
	}

	if *runFlag != "" {
		pkgPat, err := validatePkgPattern("homun replay", *pkgFlag)
		if err != nil {
			return err
		}
		// Strip inherited HOMUN_* env vars (except HOMUN_MAX_DRAWS) so parent settings such
		// as HOMUN_CORPUS_PRUNE, HOMUN_SAVE_CORPUS, HOMUN_SEED, or HOMUN_CHECKS cannot hijack
		// or mutate corpus state during strict replay execution.
		env := sanitizedHomunEnv()
		// Record structured REPLAY_RUN events from the runtime into a private temp file so
		// multi-package runs (`-pkg=./...` with sibling `[no test files]` packages) succeed
		// whenever the target replay actually executed, while mismatched PropHash or no-test
		// runs fail loudly instead of exiting 0.
		evFile, err := os.CreateTemp("", "homun-replay-events-*")
		if err != nil {
			return fmt.Errorf("homun replay: create events file: %w", err)
		}
		evPath := evFile.Name()
		_ = evFile.Close()
		defer func() { _ = os.Remove(evPath) }()

		env = append(env,
			"HOMUN_REPLAY="+info.Raw,
			"HOMUN_REPLAY_EVENTS="+evPath,
			"HOMUN_NO_CACHE=1",
		)
		var captured bytes.Buffer
		w := io.MultiWriter(stdout, &captured)
		cmd := exec.Command("go", "test", "-count=1", "-v", "-run="+*runFlag, pkgPat)
		cmd.Env = env
		cmd.Stdout = w
		cmd.Stderr = w
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("homun replay: go test failed: %w", err)
		}
		wantDigest := sha256.Sum256([]byte(info.Raw))
		wantHex := hex.EncodeToString(wantDigest[:])
		evBytes, _, _ := readRegularFileBounded(evPath, 32<<20)
		type replayEvent struct {
			Kind        string `json:"kind"`
			TokenSHA256 string `json:"token_sha256"`
			PropID      string `json:"prop_id"`
		}
		replayed := false
		for line := range strings.SplitSeq(string(evBytes), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var ev replayEvent
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Kind == "REPLAY_RUN" && ev.TokenSHA256 == wantHex {
				replayed = true
				break
			}
		}
		if !replayed {
			if !strings.Contains(captured.String(), "=== RUN ") {
				return fmt.Errorf("homun replay: -run %q matched no tests in %s", *runFlag, pkgPat)
			}
			return fmt.Errorf("homun replay: -run %q ran test(s) but no property consumed replay prop_hash %s (check -run pattern or prop_hash)", *runFlag, info.PropHash)
		}
		return nil
	}

	// Default: inspect decoded metadata & choice values.
	fmt.Fprintf(stdout, "source:     %s\n", sourceDesc)
	fmt.Fprintf(stdout, "version:    %s\n", info.Version)
	fmt.Fprintf(stdout, "prop_hash:  %s\n", info.PropHash)
	fmt.Fprintf(stdout, "choices:    %d\n", info.Count)
	fmt.Fprintf(stdout, "schema:     %s\n", info.SchemaHash)
	previewN := info.Count
	if *limitFlag >= 0 && previewN > *limitFlag {
		previewN = *limitFlag
	}
	if previewN > 0 {
		parts := make([]string, previewN)
		for i := range previewN {
			parts[i] = strconv.FormatUint(info.Values[i], 10)
		}
		suffix := ""
		if previewN < info.Count {
			suffix = fmt.Sprintf(" ... (+%d more)", info.Count-previewN)
		}
		fmt.Fprintf(stdout, "values:     [%s]%s\n", strings.Join(parts, ", "), suffix)
	}
	fmt.Fprintf(stdout, "token:      %s\n", info.Raw)
	return nil
}

func runReplayEmitGo(info decodedReplayInfo, runPat, rawPkgPat, fnName, outPath string, stdout io.Writer) error {
	pkgPat, err := validatePkgPattern("homun replay", rawPkgPat)
	if err != nil {
		return err
	}

	evFile, err := os.CreateTemp("", "homun-replay-events-*")
	if err != nil {
		return fmt.Errorf("homun replay: create events file: %w", err)
	}
	evPath := evFile.Name()
	_ = evFile.Close()
	defer func() { _ = os.Remove(evPath) }()

	traceFile, err := os.CreateTemp("", "homun-replay-trace-*.jsonl")
	if err != nil {
		return fmt.Errorf("homun replay: create trace file: %w", err)
	}
	tracePath := traceFile.Name()
	_ = traceFile.Close()
	defer func() { _ = os.Remove(tracePath) }()

	localPkg := detectSinglePackageName(pkgPat)
	env := sanitizedHomunEnv()
	env = append(env,
		"HOMUN_REPLAY="+info.Raw,
		"HOMUN_REPLAY_EVENTS="+evPath,
		"HOMUN_REPLAY_TRACE="+tracePath,
		"HOMUN_NO_CACHE=1",
	)
	if localPkg != "" {
		env = append(env, "HOMUN_REPLAY_LOCAL_PKG="+localPkg)
	}

	var captured bytes.Buffer
	cmd := exec.Command("go", "test", "-count=1", "-v", "-run="+runPat, pkgPat)
	cmd.Env = env
	cmd.Stdout = &captured
	cmd.Stderr = &captured
	runErr := cmd.Run()

	traceBytes, _, _ := readRegularFileBounded(tracePath, 32<<20)
	var traces []capturedReplayTrace
	for line := range strings.SplitSeq(string(traceBytes), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec capturedReplayTrace
		if uErr := json.Unmarshal([]byte(line), &rec); uErr == nil {
			if rec.Token == info.Raw {
				traces = append(traces, rec)
			}
		}
	}

	if len(traces) == 0 {
		if runErr != nil {
			return fmt.Errorf("homun replay -emit-go: go test failed before capturing replay trace (%v):\n%s", runErr, strings.TrimSpace(captured.String()))
		}
		return fmt.Errorf("homun replay -emit-go: -run %q in %s did not capture any replay trace for prop_hash %s", runPat, pkgPat, info.PropHash)
	}
	if len(traces) > 1 {
		names := make([]string, len(traces))
		for i, tr := range traces {
			names[i] = fmt.Sprintf("%s (prop=%s)", tr.TestName, tr.PropID)
		}
		return fmt.Errorf("homun replay -emit-go: matched %d replay executions (%s); narrow -run '^TestExact$' or -pkg", len(traces), strings.Join(names, ", "))
	}

	rendered, err := renderStandaloneReproducer(fnName, traces[0], outPath != "")
	if err != nil {
		return fmt.Errorf("homun replay -emit-go: format generated Go code: %w", err)
	}
	if outPath != "" {
		if err := writeFileAtomicNoSymlink(outPath, []byte(rendered), 0o644); err != nil {
			return fmt.Errorf("homun replay -emit-go: write %s: %w", outPath, err)
		}
		fmt.Fprintf(stdout, "wrote standalone reproducer %s to %s\n", fnName, outPath)
		return nil
	}
	_, err = io.WriteString(stdout, rendered)
	return err
}

func detectReproImports(bodyStr string) map[string]bool {
	used := make(map[string]bool)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "repro.go", "package repro\n\n"+bodyStr, 0)
	if err != nil {
		return used
	}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok || id.Obj != nil {
			return true
		}
		switch id.Name {
		case "math", "netip", "time", "uuid":
			used[id.Name] = true
		}
		return true
	})
	return used
}

func writeFileAtomicNoSymlink(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if lfi, err := os.Lstat(path); err == nil {
		if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
			return fmt.Errorf("refusing to overwrite non-regular or symlink file %s", path)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".homun-repro-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func detectSinglePackageName(pkgPat string) string {
	if strings.Contains(pkgPat, "...") {
		return ""
	}
	cmd := exec.Command("go", "list", "-f", "{{.Name}}", pkgPat)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 1 {
		return ""
	}
	return strings.TrimSpace(lines[0])
}

func sanitizeSingleLineComment(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func renderStandaloneReproducer(fnName string, rec capturedReplayTrace, fullFile bool) (string, error) {
	var body strings.Builder
	fmt.Fprintf(&body, "// Standalone reproducer exported by `homun replay -emit-go` (zero homun imports).\n")
	fmt.Fprintf(&body, "// Original test:     %s (prop=%s)\n", sanitizeSingleLineComment(rec.TestName), sanitizeSingleLineComment(rec.PropID))
	if rec.FailureSig != "" {
		fmt.Fprintf(&body, "// Failure signature: %s\n", sanitizeSingleLineComment(rec.FailureSig))
	}
	if rec.FailureMsg != "" {
		fmt.Fprintf(&body, "// Failure summary:   %s\n", sanitizeSingleLineComment(rec.FailureMsg))
	}
	fmt.Fprintf(&body, "// Replay token:      %s\n", sanitizeSingleLineComment(rec.Token))
	fmt.Fprintf(&body, "func %s(t *testing.T) {\n", fnName)

	used := map[string]bool{
		"t":    true,
		fnName: true,
	}

	if len(rec.Draws) > 0 {
		body.WriteString("\t// Drawn inputs:\n")
		for _, d := range rec.Draws {
			varName := allocateGoIdent(d.Label, used)
			if d.Label != varName {
				fmt.Fprintf(&body, "\t// draw %q (%s)\n", sanitizeSingleLineComment(d.Label), sanitizeSingleLineComment(d.Type))
			}
			lit := strings.TrimSpace(d.GoLit)
			if lit == "" {
				lit = "any(nil) /* unavailable */"
			}
			fmt.Fprintf(&body, "\t%s := %s\n", varName, lit)
			if !d.Exact && d.Text != "" {
				fmt.Fprintf(&body, "\t// note: non-exact Go literal; full formatted value: %s\n", sanitizeSingleLineComment(d.Text))
			}
			fmt.Fprintf(&body, "\t_ = %s\n", varName)
		}
		body.WriteByte('\n')
	}

	if len(rec.Steps) > 0 {
		fmt.Fprintf(&body, "\t// Executed stateful sequence (%d steps):\n", len(rec.Steps))
		for _, st := range rec.Steps {
			desc := sanitizeSingleLineComment(st.Desc)
			obs := sanitizeSingleLineComment(st.Obs)
			if obs != "" && obs != desc {
				fmt.Fprintf(&body, "\t//   %d. %s -> %s\n", st.Step, desc, obs)
			} else {
				fmt.Fprintf(&body, "\t//   %d. %s\n", st.Step, desc)
			}
		}
		body.WriteByte('\n')
	} else if len(rec.Draws) == 0 && len(rec.Logs) > 0 {
		body.WriteString("\t// Captured logs:\n")
		for _, l := range rec.Logs {
			for line := range strings.SplitSeq(strings.TrimRight(l, "\r\n"), "\n") {
				fmt.Fprintf(&body, "\t//   %s\n", sanitizeSingleLineComment(line))
			}
		}
		body.WriteByte('\n')
	}

	if len(rec.Steps) > 0 {
		body.WriteString("\t// TODO: replay the steps above against a fresh SUT and assert the failing invariant.\n")
	} else {
		body.WriteString("\t// TODO: invoke your system under test with the inputs above and assert the failing invariant.\n")
	}
	body.WriteString("}\n")

	bodyStr := body.String()
	if fullFile {
		pkgName := strings.TrimSpace(rec.PkgName)
		if pkgName == "" || !token.IsIdentifier(pkgName) {
			pkgName = "repro_test"
		}
		imports := []string{"testing"}
		used := detectReproImports(bodyStr)
		for _, spec := range []struct {
			ident string
			path  string
		}{
			{"math", "math"},
			{"netip", "net/netip"},
			{"time", "time"},
			{"uuid", "uuid"},
		} {
			if used[spec.ident] {
				imports = append(imports, spec.path)
			}
		}
		var fileBuf strings.Builder
		fmt.Fprintf(&fileBuf, "package %s\n\nimport (\n", pkgName)
		for _, imp := range imports {
			fmt.Fprintf(&fileBuf, "\t%q\n", imp)
		}
		fileBuf.WriteString(")\n\n")
		fileBuf.WriteString(bodyStr)
		formatted, err := format.Source([]byte(fileBuf.String()))
		if err != nil {
			return "", err
		}
		return string(formatted), nil
	}

	// Format through go/format.Source wrapped in a temporary package header to guarantee
	// syntactically valid, gofmt-clean Go code.
	wrapped := "package repro\n\n" + bodyStr
	formatted, err := format.Source([]byte(wrapped))
	if err != nil {
		return "", err
	}
	out := strings.TrimPrefix(string(formatted), "package repro\n\n")
	return out, nil
}

var predeclaredGoIdents = map[string]bool{
	"any": true, "append": true, "bool": true, "byte": true, "cap": true, "clear": true,
	"close": true, "comparable": true, "complex": true, "complex64": true, "complex128": true,
	"copy": true, "delete": true, "error": true, "false": true, "float32": true, "float64": true,
	"imag": true, "int": true, "int8": true, "int16": true, "int32": true, "int64": true,
	"iota": true, "len": true, "make": true, "max": true, "min": true, "new": true,
	"nil": true, "panic": true, "print": true, "println": true, "real": true, "recover": true,
	"rune": true, "string": true, "true": true, "uint": true, "uint8": true, "uint16": true,
	"uint32": true, "uint64": true, "uintptr": true,
}

func allocateGoIdent(label string, used map[string]bool) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(label) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	base := strings.Trim(b.String(), "_")
	if base == "" {
		base = "val"
	}
	first, _ := utf8.DecodeRuneInString(base)
	if !unicode.IsLetter(first) && first != '_' {
		base = "v_" + base
	}
	if !token.IsIdentifier(base) || token.IsKeyword(base) || predeclaredGoIdents[base] {
		base = "v_" + base
	}
	cand := base
	for n := 2; used[cand]; n++ {
		cand = fmt.Sprintf("%s%d", base, n)
	}
	used[cand] = true
	return cand
}

func isValidGoTestFuncName(name string) bool {
	if !token.IsIdentifier(name) || !strings.HasPrefix(name, "Test") {
		return false
	}
	if len(name) == len("Test") {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[len("Test"):])
	return !unicode.IsLower(r)
}

func loadReplayInput(arg string) (rawToken, sourceDesc string, err error) {
	if strings.HasPrefix(arg, "v1:") {
		return arg, "inline token", nil
	}
	b, _, readErr := readRegularFileBounded(arg, maxCorpusFileBytes)
	if readErr != nil {
		return "", "", fmt.Errorf("homun replay: %q is neither a v1: token nor a readable regular file: %w", arg, readErr)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", "", fmt.Errorf("homun replay: %s is empty", arg)
	}
	return s, arg, nil
}

func parseReplayTokenDetailed(raw string) (decodedReplayInfo, error) {
	pt := replaytoken.Parse(raw, replaytoken.ParseOptions{
		StrictHexLen: true,
		DecodeValues: true,
	})
	if pt.Status != replaytoken.StatusValid {
		return decodedReplayInfo{}, errors.New(pt.Reason)
	}
	return decodedReplayInfo{
		Raw:        pt.Raw,
		Version:    pt.Version,
		PropHash:   pt.PropHashHex,
		Count:      pt.Count,
		SchemaHash: pt.SchemaHashHex,
		Values:     pt.Values,
	}, nil
}
