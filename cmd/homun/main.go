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
	case "svg":
		return runSVG(args[1:], os.Stdout, os.Stderr)
	case "test":
		return runTest(args[1:], os.Stdout, os.Stderr)
	case "explore":
		return runExplore(args[1:], os.Stdout, os.Stderr)
	case "version", "-v", "--version":
		fmt.Printf("homun %s\n", resolvedVersion())
		return nil
	case "-h", "--help", "help":
		printUsage()
		return nil
	default:
		return fmt.Errorf("homun: unknown subcommand %q (expected \"gen\", \"corpus\", \"replay\", \"ui\", \"svg\", \"test\", \"explore\", or \"version\")", args[0])
	}
}

func runGen(args []string) error {
	fs := flag.NewFlagSet("homun gen", flag.ContinueOnError)
	dirFlag := fs.String("dir", ".", "target package directory")
	tagsFlag := fs.String("tags", "", "comma-separated build tags passed to go/packages and emitted as //go:build")
	checkFlag := fs.Bool("check", false, "exit non-zero if existing generated file differs from fresh output")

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
		Dir:   *dirFlag,
		Tags:  *tagsFlag,
		Check: *checkFlag,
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
  homun svg [flags] <trace.json | -demo>
  homun test -inject=os,time,sched,net,rand [flags] [go test args...]
  homun explore [flags] [packages...]
  homun version

gen Flags:
  (discovers github.com/ironpark/homun/spec declarations in *_test.go and emits
   gen_homun_test.go / ext_gen_homun_test.go)
  -dir=<dir>                 Target package directory (default: ".")
  -tags=<tag1,tag2>          Build tags for loading package and emitting //go:build constraint
  -check                     CI drift check (exit 1 if existing file differs or is orphaned)

corpus Flags:
  -dir=<dir>                 Corpus directory (default: "testdata/homun")
  -dry-run                   Preview deletions without removing files (prune only)
  -stale                     Run go test with HOMUN_CORPUS_PRUNE to prune stale entries (prune only)
  -pkg=<pattern>             Package pattern for -stale mode (default: "./...")

replay Flags:
  -snippet=<TestName>        Print a copy-pasteable Go regression test function calling homun.Replay
  -emit-go=<TestName>        Capture replay trace via -run and emit a standalone zero-homun Go test
  -out=<path>                Output file path for -emit-go (default: stdout)
  -run=<pattern>             Execute go test -count=1 -v -run=<pattern> with HOMUN_REPLAY set
  -pkg=<pattern>             Package pattern for -run / -emit-go (default: "./...")
  -limit=<n>                 Max choice values to preview (default: 16)

ui Flags:
  -demo                      Launch with built-in demo traces for all six tabs
  -explore=<report.json>     Load a homun explore report.json (homun.explore.v1) for triage
  -lang=<auto|en|ko|ja>       Interface language (default: system, fallback: en)
  -source-root=<dir>         Show Go source at recorded file:line locations
  -corpus=<dir>              Corpus directory to scan for *.replay files (default: "testdata/homun")
  -render-png=<dir>          Render all tabs offscreen to PNG files in <dir> and exit

svg Flags:
  -o=<path>                  Output SVG file path (default or "-" writes to stdout)
  -theme=<auto|dark|light>   Color theme (default: auto via prefers-color-scheme)
  -section=<name>            Section to render: all (default), dst, linearize, disk, sched
  -width=<px>                SVG width in pixels (default: 1120, range: 640..2400)
  -max-events=<n>            Max events shown per timeline section (default: 60, range: 10..500)
  -title=<text>              Optional diagram title override
  -demo                      Render built-in demo traces across all trace kinds

test Flags:
  -inject=<targets>          Comma-separated stdlib targets to inject via go test -overlay: os, time, sched, net, rand, all
  -inject-pkg=<patterns>     Comma-separated package patterns to instrument (default: go test packages or ".")
  -inject-deps               Also instrument same-module non-stdlib transitive dependencies
  -inject-cover              Inject overlay-level basic-block coverage counters (inject/cov)
  -inject-granularity=<g>    Scheduling granularity for -inject=sched: sync (default) or atomic
  -keep-overlay              Keep temporary overlay directory and print overlay.json path
  -dry-run                   Print instrumented files without executing go test

explore Flags:
  -duration=<dur>            Wall-clock exploration budget (e.g. 10m, 1h; default 0)
  -rounds=<n>                Max rounds (default 10 when -duration=0; 0 = unlimited with -duration)
  -checks=<n>                Per-property HOMUN_CHECKS override (0 = test default)
  -workers=<n>               Per-property HOMUN_WORKERS override for non-coverage rounds
  -p=<n>                     Packages executed concurrently per round (default 1)
  -max-failures=<n>          HOMUN_MAX_FAILURES per property per round (default 5)
  -max-findings=<n>          Max unique deduplicated findings retained (default 100)
  -mode=<mode>               Strategy schedule: mixed (default), adaptive, default, swarm, coverage
  -seed=<uint64>             Master seed (0 = random non-zero seed)
  -run=<regex>               Filter tests via -test.run
  -skip=<regex>              Skip tests via -test.skip
  -round-timeout=<dur>       Per-package per-round timeout (default 2m; never clamped to -duration)
  -fail-fast                 Stop after the first round that discovers a new finding
  -fail-on=<any|new>         Exit-1 policy: any (default) or new (vs baseline or known corpus)
  -baseline=<report.json>    Previous homun.explore.v1 report.json for baseline regression diff
  -out=<dir>                 Write report.json, report.md, and findings/* artifacts
  -sarif=<path>              Write SARIF 2.1.0 JSON report (works with or without -out)
  -frontier-dir=<dir>        Persist coverage-guided frontier seeds across runs (HOMUN_FRONTIER_DIR)
  -summary=<github|path>     Append Markdown report to $GITHUB_STEP_SUMMARY or write to file
  -save-corpus               Promote verified primary non-flaky tokens into testdata/homun/
  -tags=<tags>               Build tags for compilation and overlay
  -race                      Compile test binaries with -race
  -cover                     Enable coverage guidance (Go -cover normally; overlay inject/cov when -inject is set; auto in mixed/adaptive/coverage)
  -coverpkg=<patterns>       Coverage package patterns (requires -cover; disallowed with -inject)
  -inject=<targets>          Optional stdlib injection targets (os, time, sched, net, rand, all)
  -inject-pkg=<patterns>     Packages to instrument when -inject is set
  -inject-deps               Also instrument same-module dependencies when -inject is set
  -inject-granularity=<g>    Scheduling granularity when -inject=sched: sync or atomic
  -v                         Stream per-round progress to stderr`)
}
