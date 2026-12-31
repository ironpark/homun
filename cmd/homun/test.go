package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/homun/cmd/homun/internal/overlay"
)

type exitCodeError struct {
	code int
	msg  string
}

func (e *exitCodeError) Error() string { return e.msg }

type testCLIOptions struct {
	injectOS          bool
	injectTime        bool
	injectSched       bool
	injectNet         bool
	injectRand        bool
	injectCover       bool
	injectDeps        bool
	injectGranularity string
	injectPkgs        []string
	buildFlags        []string
	keepOverlay       bool
	dryRun            bool
	help              bool
	goTestArgs        []string
}

var injectTargetSetters = map[string]func(*testCLIOptions){
	"os":    func(o *testCLIOptions) { o.injectOS = true },
	"time":  func(o *testCLIOptions) { o.injectTime = true },
	"sched": func(o *testCLIOptions) { o.injectSched = true },
	"net":   func(o *testCLIOptions) { o.injectNet = true },
	"rand":  func(o *testCLIOptions) { o.injectRand = true },
	"all": func(o *testCLIOptions) {
		o.injectOS = true
		o.injectTime = true
		o.injectSched = true
		o.injectNet = true
		o.injectRand = true
	},
}

// goTestValueFlags lists standard `go test` flags that consume the following argument
// when written without `=` (e.g. `-run TestFoo`).
var goTestValueFlags = map[string]bool{
	"asmflags":             true,
	"bench":                true,
	"benchtime":            true,
	"blockprofile":         true,
	"blockprofilerate":     true,
	"buildmode":            true,
	"compiler":             true,
	"count":                true,
	"covermode":            true,
	"coverpkg":             true,
	"coverprofile":         true,
	"cpu":                  true,
	"cpuprofile":           true,
	"exec":                 true,
	"fuzz":                 true,
	"fuzzminimizetime":     true,
	"fuzztime":             true,
	"gccgoflags":           true,
	"gcflags":              true,
	"installsuffix":        true,
	"ldflags":              true,
	"list":                 true,
	"memprofile":           true,
	"memprofilerate":       true,
	"mod":                  true,
	"modfile":              true,
	"mutexprofile":         true,
	"mutexprofilefraction": true,
	"o":                    true,
	"outputdir":            true,
	"p":                    true,
	"parallel":             true,
	"pgo":                  true,
	"pkgdir":               true,
	"run":                  true,
	"shuffle":              true,
	"skip":                 true,
	"tags":                 true,
	"timeout":              true,
	"toolexec":             true,
	"trace":                true,
	"vet":                  true,
}

// goTestBinaryValueFlags lists `-test.<flag>` testing binary flags that consume the
// following argument when written without `=`.
var goTestBinaryValueFlags = map[string]bool{
	"bench":                true,
	"benchtime":            true,
	"blockprofile":         true,
	"blockprofilerate":     true,
	"count":                true,
	"coverprofile":         true,
	"cpu":                  true,
	"cpuprofile":           true,
	"fuzz":                 true,
	"fuzzcachedir":         true,
	"fuzzminimizetime":     true,
	"fuzztime":             true,
	"gocoverdir":           true,
	"list":                 true,
	"memprofile":           true,
	"memprofilerate":       true,
	"mutexprofile":         true,
	"mutexprofilefraction": true,
	"outputdir":            true,
	"parallel":             true,
	"run":                  true,
	"shuffle":              true,
	"skip":                 true,
	"timeout":              true,
	"trace":                true,
}

func isGoTestValueFlag(name string) bool {
	if goTestValueFlags[name] {
		return true
	}
	rest, ok := strings.CutPrefix(name, "test.")
	return ok && goTestBinaryValueFlags[rest]
}

// mirroredBuildBoolFlags are `go test` boolean flags that change build constraints or
// compiled file sets and must be mirrored into packages.Config.BuildFlags.
var mirroredBuildBoolFlags = map[string]bool{
	"race": true,
	"msan": true,
	"asan": true,
}

// mirroredBuildValueFlags are `go test` value flags that change build constraints or
// module resolution and must be mirrored into packages.Config.BuildFlags.
var mirroredBuildValueFlags = map[string]bool{
	"tags":    true,
	"mod":     true,
	"modfile": true,
}

func runTest(args []string, stdout, stderr io.Writer) error {
	return runTestInDir(args, ".", stdout, stderr)
}

func runTestInDir(args []string, dir string, stdout, stderr io.Writer) error {
	goflags := os.Getenv("GOFLAGS")
	if goflagsHasFlag(goflags, "overlay") {
		return errors.New("homun test: GOFLAGS contains -overlay, which conflicts with homun test -inject")
	}
	if goflagsHasFlag(goflags, "C") {
		return errors.New("homun test: GOFLAGS contains -C, which is not supported; run homun test from the target directory")
	}
	if goflagsCoverEnabled(goflags) {
		return errors.New("homun test: GOFLAGS contains -cover, which bypasses -inject overlays because Go's cover tool instruments original un-overlaid files (use -inject-cover for overlay-level coverage)")
	}
	for _, cf := range []string{"coverpkg", "coverprofile", "covermode", "test.coverprofile"} {
		if goflagsHasFlag(goflags, cf) {
			return fmt.Errorf("homun test: GOFLAGS contains -%s, which bypasses -inject overlays because Go's cover tool instruments original un-overlaid files (use -inject-cover for overlay-level coverage)", cf)
		}
	}

	opts, err := parseTestArgs(args)
	if err != nil {
		return err
	}
	if opts.help {
		printTestUsage(stderr)
		return nil
	}
	if !opts.injectOS && !opts.injectTime && !opts.injectSched && !opts.injectNet && !opts.injectRand {
		return errors.New("homun test: -inject is required (e.g. -inject=os, -inject=time, -inject=sched, -inject=net, -inject=rand, or -inject=all)")
	}

	testPkgs := extractPackageArgs(opts.goTestArgs)
	if len(testPkgs) == 0 {
		testPkgs = []string{"."}
	}
	targetPkgs := opts.injectPkgs
	if len(targetPkgs) == 0 {
		targetPkgs = testPkgs
	}

	tmpDir, err := os.MkdirTemp("", "homun-overlay-*")
	if err != nil {
		return fmt.Errorf("homun test: create temp dir: %w", err)
	}
	if !opts.keepOverlay {
		defer os.RemoveAll(tmpDir)
	}

	res, err := overlay.Build(overlay.Options{
		Dir:         dir,
		Packages:    targetPkgs,
		TestPkgs:    testPkgs,
		BuildFlags:  opts.buildFlags,
		InjectOS:    opts.injectOS,
		InjectTime:  opts.injectTime,
		InjectSched: opts.injectSched,
		InjectNet:   opts.injectNet,
		InjectRand:  opts.injectRand,
		InjectCover: opts.injectCover,
		InjectDeps:  opts.injectDeps,
		Granularity: opts.injectGranularity,
		OutDir:      tmpDir,
	})
	if err != nil {
		if opts.keepOverlay {
			fmt.Fprintf(stderr, "homun test: kept overlay dir %s\n", tmpDir)
		}
		return err
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "homun test: warning: %s\n", w)
	}

	if opts.dryRun {
		printOverlaySummary(stdout, res, opts.keepOverlay)
		return nil
	}
	if res.RewriteCount == 0 {
		fmt.Fprintf(stderr, "homun test: warning: 0 rewrites applied (verify -inject-pkg matches target packages)\n")
	}

	goArgs := make([]string, 0, len(opts.goTestArgs)+2)
	goArgs = append(goArgs, "test", "-overlay="+res.OverlayFile)
	goArgs = append(goArgs, opts.goTestArgs...)

	cmd := exec.Command("go", goArgs...)
	cmd.Dir = dir
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.Stdin = os.Stdin
	runErr := cmd.Run()

	if opts.keepOverlay {
		printOverlaySummary(stderr, res, true)
	}
	if runErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
			code := exitErr.ExitCode()
			return &exitCodeError{
				code: code,
				msg:  fmt.Sprintf("homun test: go test failed (exit %d)", code),
			}
		}
		return fmt.Errorf("homun test: run go test: %w", runErr)
	}
	return nil
}

func goflagsHasFlag(goflags, flagName string) bool {
	for _, f := range splitQuotedGOFLAGS(goflags) {
		name, _, _, isFlag := splitFlag(f)
		if isFlag && name == flagName {
			return true
		}
	}
	return false
}

func goflagsCoverEnabled(goflags string) bool {
	for _, f := range splitQuotedGOFLAGS(goflags) {
		name, val, hasEq, isFlag := splitFlag(f)
		if isFlag && name == "cover" {
			if !hasEq {
				return true
			}
			b, err := strconv.ParseBool(val)
			if err != nil || b {
				return true
			}
		}
	}
	return false
}

// splitQuotedGOFLAGS splits s like cmd/go's internal/quoted.Split: on Unicode whitespace
// outside '...' and "...", unquoting paired quotes. On unmatched quotes it falls back to strings.Fields.
func splitQuotedGOFLAGS(s string) []string {
	var args []string
	i := 0
	for {
		for i < len(s) {
			r, size := utf8.DecodeRuneInString(s[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += size
		}
		if i >= len(s) {
			break
		}
		var b strings.Builder
		var quote byte
		for i < len(s) {
			if quote != 0 {
				if s[i] == quote {
					quote = 0
					i++
					continue
				}
				b.WriteByte(s[i])
				i++
				continue
			}
			r, size := utf8.DecodeRuneInString(s[i:])
			if unicode.IsSpace(r) {
				break
			}
			if s[i] == '\'' || s[i] == '"' {
				quote = s[i]
				i++
				continue
			}
			b.WriteString(s[i : i+size])
			i += size
		}
		if quote != 0 {
			return strings.Fields(s)
		}
		args = append(args, b.String())
	}
	return args
}

func parseTestArgs(args []string) (testCLIOptions, error) {
	var opts testCLIOptions
	stopHomunFlags := false

	for i := 0; i < len(args); i++ {
		arg := args[i]

		// `-args` / `--args` passes all remaining arguments directly to the test binary;
		// never mirror or validate anything after it regardless of `--`.
		if arg == "-args" || arg == "--args" {
			opts.goTestArgs = append(opts.goTestArgs, args[i:]...)
			break
		}
		if !stopHomunFlags && arg == "--" {
			stopHomunFlags = true
			continue
		}

		name, val, hasEq, isFlag := splitFlag(arg)
		if !isFlag {
			opts.goTestArgs = append(opts.goTestArgs, arg)
			continue
		}

		// Always enforce conflicting go-test flag checks even after `--`.
		if name == "overlay" {
			return opts, errors.New("homun test: cannot combine user -overlay flag with homun test -inject")
		}
		if name == "cover" {
			enabled, err := parseBoolFlag(name, val, hasEq)
			if err != nil {
				return opts, err
			}
			if enabled {
				return opts, errors.New("homun test: -cover cannot be combined with -inject because Go's cover tool instruments original un-overlaid files and bypasses -inject (use -inject-cover for overlay-level coverage)")
			}
		}
		if name == "coverpkg" || name == "coverprofile" || name == "covermode" || name == "test.coverprofile" {
			return opts, fmt.Errorf("homun test: -%s cannot be combined with -inject because Go's cover tool instruments original un-overlaid files and bypasses -inject (use -inject-cover for overlay-level coverage)", name)
		}
		if name == "C" {
			return opts, errors.New("homun test: -C is not supported; run homun test from the target directory")
		}

		if stopHomunFlags {
			if mirroredBuildValueFlags[name] && !hasEq && i+1 >= len(args) {
				return opts, fmt.Errorf("homun test: -%s requires a value", name)
			}
			opts.goTestArgs = append(opts.goTestArgs, arg)
			mirrorGoTestFlag(&opts, args, &i)
			continue
		}

		switch name {
		case "h", "help":
			opts.help = true
			return opts, nil
		case "inject":
			if !hasEq {
				if i+1 >= len(args) {
					return opts, errors.New("homun test: -inject requires a value (e.g. -inject=os,time,sched,net,rand)")
				}
				i++
				val = args[i]
			}
			for _, tok := range splitCSV(val) {
				setter, ok := injectTargetSetters[strings.ToLower(tok)]
				if !ok {
					return opts, fmt.Errorf("homun test: unknown -inject target %q (supported: os, time, sched, net, rand, all)", tok)
				}
				setter(&opts)
			}
		case "inject-pkg":
			if !hasEq {
				if i+1 >= len(args) {
					return opts, errors.New("homun test: -inject-pkg requires a value (e.g. -inject-pkg=./...)")
				}
				i++
				val = args[i]
			}
			opts.injectPkgs = append(opts.injectPkgs, splitCSV(val)...)
		case "inject-deps":
			b, err := parseBoolFlag(name, val, hasEq)
			if err != nil {
				return opts, err
			}
			opts.injectDeps = b
		case "inject-cover":
			b, err := parseBoolFlag(name, val, hasEq)
			if err != nil {
				return opts, err
			}
			opts.injectCover = b
		case "inject-granularity":
			if !hasEq {
				if i+1 >= len(args) {
					return opts, errors.New("homun test: -inject-granularity requires a value (supported: sync, atomic)")
				}
				i++
				val = args[i]
			}
			g := strings.ToLower(strings.TrimSpace(val))
			if g != "sync" && g != "atomic" {
				return opts, fmt.Errorf("homun test: unknown -inject-granularity %q (supported: sync, atomic)", val)
			}
			opts.injectGranularity = g
		case "keep-overlay":
			b, err := parseBoolFlag(name, val, hasEq)
			if err != nil {
				return opts, err
			}
			opts.keepOverlay = b
		case "dry-run":
			b, err := parseBoolFlag(name, val, hasEq)
			if err != nil {
				return opts, err
			}
			opts.dryRun = b
		default:
			if mirroredBuildValueFlags[name] && !hasEq && i+1 >= len(args) {
				return opts, fmt.Errorf("homun test: -%s requires a value", name)
			}
			opts.goTestArgs = append(opts.goTestArgs, arg)
			mirrorGoTestFlag(&opts, args, &i)
		}
	}
	if opts.injectGranularity == "" {
		opts.injectGranularity = "sync"
	}
	if opts.injectGranularity == "atomic" && !opts.injectSched {
		return opts, errors.New("homun test: -inject-granularity=atomic requires -inject=sched")
	}
	return opts, nil
}

// mirrorGoTestFlag mirrors build-affecting `go test` flags (-race, -msan, -asan, -tags,
// -mod, -modfile) into opts.buildFlags and advances *idx past space-separated flag values.
func mirrorGoTestFlag(opts *testCLIOptions, args []string, idx *int) {
	arg := args[*idx]
	name, _, hasEq, isFlag := splitFlag(arg)
	if !isFlag {
		return
	}
	if mirroredBuildBoolFlags[name] {
		opts.buildFlags = append(opts.buildFlags, arg)
		return
	}
	if mirroredBuildValueFlags[name] {
		if hasEq {
			opts.buildFlags = append(opts.buildFlags, arg)
		} else if *idx+1 < len(args) {
			*idx++
			val := args[*idx]
			opts.goTestArgs = append(opts.goTestArgs, val)
			opts.buildFlags = append(opts.buildFlags, arg, val)
		}
		return
	}
	if !hasEq && isGoTestValueFlag(name) && *idx+1 < len(args) {
		*idx++
		opts.goTestArgs = append(opts.goTestArgs, args[*idx])
	}
}

func splitFlag(arg string) (name, val string, hasEq, isFlag bool) {
	if !strings.HasPrefix(arg, "-") || arg == "-" || arg == "--" {
		return "", "", false, false
	}
	trimmed := strings.TrimPrefix(arg, "--")
	if trimmed == arg {
		trimmed = strings.TrimPrefix(arg, "-")
	}
	if eq := strings.IndexByte(trimmed, '='); eq >= 0 {
		return trimmed[:eq], trimmed[eq+1:], true, true
	}
	return trimmed, "", false, true
}

func parseBoolFlag(name, val string, hasEq bool) (bool, error) {
	if !hasEq {
		return true, nil
	}
	b, err := strconv.ParseBool(val)
	if err != nil {
		return false, fmt.Errorf("homun test: invalid boolean value %q for -%s", val, name)
	}
	return b, nil
}

func extractPackageArgs(goTestArgs []string) []string {
	var pkgs []string
	for i := 0; i < len(goTestArgs); i++ {
		arg := goTestArgs[i]
		if arg == "-args" || arg == "--args" || arg == "--" {
			break
		}
		name, _, hasEq, isFlag := splitFlag(arg)
		if isFlag {
			if !hasEq && isGoTestValueFlag(name) && i+1 < len(goTestArgs) {
				i++
			}
			continue
		}
		pkgs = append(pkgs, arg)
	}
	return pkgs
}

func printOverlaySummary(w io.Writer, res *overlay.Result, keep bool) {
	if keep {
		fmt.Fprintf(w, "homun test: overlay written to %s\n", res.OverlayFile)
	}
	fmt.Fprintf(w, "homun test: instrumented %d file(s), %d rewrite(s)\n", len(res.Replaced), res.RewriteCount)
	origs := make([]string, 0, len(res.Replaced))
	for orig := range res.Replaced {
		origs = append(origs, orig)
	}
	slices.Sort(origs)
	for _, orig := range origs {
		if keep {
			fmt.Fprintf(w, "  %s -> %s\n", orig, res.Replaced[orig])
		} else {
			fmt.Fprintf(w, "  %s\n", orig)
		}
	}
}

func printTestUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage:
  homun test -inject=os,time,sched,net,rand [homun test flags] [--] [go test flags & packages...]

Runs `+"`go test -overlay=...`"+` with type-checked AST overlays that redirect stdlib os,
time, net, math/rand, and/or sync/go/channel concurrency operations in production packages
to github.com/ironpark/homun/{inject/*,sched,sim} without modifying source files on disk
(preserving exact line numbers and embedded field names).

Flags:
  -inject=<targets>             Comma-separated stdlib targets to inject: os, time, sched, net, rand, all (required)
  -inject-granularity=<level>   Scheduling preemption granularity under -inject=sched: sync (default) or atomic
  -inject-pkg=<patterns>        Comma-separated package patterns to instrument (default: go test packages or ".")
  -inject-deps                  Also instrument same-module non-stdlib transitive dependencies
  -inject-cover                 Inject overlay-level basic-block coverage counters (github.com/ironpark/homun/inject/cov)
  -keep-overlay                 Keep temporary overlay directory and print overlay.json path
  -dry-run                      Generate overlay and print instrumented files without running go test

All other flags (e.g. -v, -race, -run, -count, -tags) are forwarded to go test
(note: -cover/-coverpkg/-coverprofile are disallowed because Go's cover tool bypasses -overlay; use -inject-cover instead).`)
}
