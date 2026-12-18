package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"strings"

	"github.com/ironpark/homun/cmd/homun/internal/codegen"
)

// version is overridden at release build time via -ldflags "-X main.version=...".
var version = "dev"

func resolvedVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return "dev"
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		var ec *exitCodeError
		if errors.As(err, &ec) && ec.code > 0 {
			os.Exit(ec.code)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}
	switch args[0] {
	case "gen":
		return runGen(args[1:])
	case "corpus":
		return runCorpus(args[1:], os.Stdout)
	case "replay":
		return runReplay(args[1:], os.Stdout)
	case "ui":
		return runUI(args[1:])
	case "test":
		return runTest(args[1:], os.Stdout, os.Stderr)
	case "version", "-v", "--version":
		fmt.Printf("homun %s\n", resolvedVersion())
		return nil
	case "-h", "--help", "help":
		printUsage()
		return nil
	default:
		return fmt.Errorf("homun: unknown subcommand %q (expected \"gen\", \"corpus\", \"replay\", \"ui\", \"test\", or \"version\")", args[0])
	}
}

type bundleFlagValues []string

func (b *bundleFlagValues) String() string {
	return strings.Join(*b, ";")
}

func (b *bundleFlagValues) Set(val string) error {
	if strings.TrimSpace(val) == "" {
		return errors.New("empty -bundle specification")
	}
	for part := range strings.SplitSeq(val, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("empty -bundle entry in %q", val)
		}
		*b = append(*b, part)
	}
	return nil
}

func runGen(args []string) error {
	fs := flag.NewFlagSet("homun gen", flag.ContinueOnError)
	typeFlag := fs.String("type", "", "comma-separated struct type names to generate Gens for")
	statefulFlag := fs.String("stateful", "", "comma-separated interface names to generate stateful suites for")
	skipMethodsFlag := fs.String("skip-methods", "", "comma-separated stateful methods to skip (Method or Iface.Method)")
	customArgsFlag := fs.String("custom-args", "", "comma-separated stateful methods requiring custom arg generators (Method or Iface.Method)")
	var bundlesFlag bundleFlagValues
	fs.Var(&bundlesFlag, "bundle", "repeatable or ';'-separated stateful handle pool bindings (Pool:Method.param[?],...; trailing '?' enables mixed Bundle.GenOr)")
	outFlag := fs.String("out", "", "output file path (default: <first>_homun_test.go)")
	pkgFlag := fs.String("pkg", "", "output package name (default: source package name)")
	dirFlag := fs.String("dir", ".", "target package directory")
	tagsFlag := fs.String("tags", "", "comma-separated build tags passed to go/packages and emitted as //go:build")
	checkFlag := fs.Bool("check", false, "exit non-zero if existing output file differs from generated code")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("homun gen: unexpected positional argument(s): %s", strings.Join(fs.Args(), " "))
	}

	opts := codegen.Options{
		Dir:         *dirFlag,
		Out:         *outFlag,
		Pkg:         *pkgFlag,
		Tags:        *tagsFlag,
		Types:       splitCSV(*typeFlag),
		Stateful:    splitCSV(*statefulFlag),
		SkipMethods: splitCSV(*skipMethodsFlag),
		CustomArgs:  splitCSV(*customArgsFlag),
		Bundles:     []string(bundlesFlag),
		Check:       *checkFlag,
	}
	_, _, err := codegen.Run(opts)
	return err
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `homun — Go 1.27+ property-based and stateful testing code generator

Usage:
  homun gen [flags]
  homun corpus <list|prune> [flags]
  homun replay [flags] <token-or-file>
  homun ui [flags] [trace.json]
  homun test -inject=os,time,sched [flags] [go test args...]
  homun version

gen Flags:
  (no -type/-stateful)       Auto-discover github.com/ironpark/homun/spec declarations in *_test.go
                             and emit gen_homun_test.go / ext_gen_homun_test.go
  -type=TypeA,TypeB          Generate struct Gens & Default<Type>Gens()
  -stateful=IfaceA,IfaceB    Generate interface stateful Model, Actions & SuiteBuilder
  -skip-methods=M1,I.M2      Skip stateful interface methods (unqualified only with one -stateful)
  -custom-args=M1,I.M2       Require custom arg generator (with optional Prepare<M> hook) for stateful methods
  -bundle=Pool:M.p,M2.p?     Bind stateful method params to stateful.Bundle pools (trailing '?' mixes live+synthetic via GenOr)
  -out=<filename>            Output file path (default: <first>_homun_test.go)
  -pkg=<pkgname>             Output package name (default: source package name)
  -dir=<dir>                 Target package directory (default: ".")
  -tags=<tag1,tag2>          Build tags for loading package and emitting //go:build constraint
  -check                     CI drift check (exit 1 if existing file differs)

corpus Flags:
  -dir=<dir>                 Corpus directory (default: "testdata/homun")
  -dry-run                   Preview deletions without removing files (prune only)
  -stale                     Run go test with HOMUN_CORPUS_PRUNE to prune stale entries (prune only)
  -pkg=<pattern>             Package pattern for -stale mode (default: "./...")

replay Flags:
  -snippet=<TestName>        Print a copy-pasteable Go regression test function calling homun.Replay
  -run=<pattern>             Execute go test -count=1 -v -run=<pattern> with HOMUN_REPLAY set
  -pkg=<pattern>             Package pattern for -run (default: "./...")
  -limit=<n>                 Max choice values to preview (default: 16)

ui Flags:
  -demo                      Launch with built-in DST, linearizability, and corpus demo data
  -corpus=<dir>              Corpus directory to scan for *.replay files (default: "testdata/homun")
  -render-png=<dir>          Render all tabs offscreen to PNG files in <dir> and exit

test Flags:
  -inject=<targets>          Comma-separated stdlib targets to inject via go test -overlay: os, time, sched, all
  -inject-pkg=<patterns>     Comma-separated package patterns to instrument (default: go test packages or ".")
  -inject-deps               Also instrument same-module non-stdlib transitive dependencies
  -keep-overlay              Keep temporary overlay directory and print overlay.json path
  -dry-run                   Print instrumented files without executing go test`)
}
