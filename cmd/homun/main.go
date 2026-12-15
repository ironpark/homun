package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/ironpark/homun/cmd/homun/internal/codegen"
)

// version is overridden at release build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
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
	case "version", "-v", "--version":
		fmt.Printf("homun %s\n", version)
		return nil
	case "-h", "--help", "help":
		printUsage()
		return nil
	default:
		return fmt.Errorf("homun: unknown subcommand %q (expected \"gen\" or \"corpus\")", args[0])
	}
}

func runGen(args []string) error {
	fs := flag.NewFlagSet("homun gen", flag.ContinueOnError)
	typeFlag := fs.String("type", "", "comma-separated struct type names to generate Gens for")
	statefulFlag := fs.String("stateful", "", "comma-separated interface names to generate stateful suites for")
	skipMethodsFlag := fs.String("skip-methods", "", "comma-separated stateful methods to skip (Method or Iface.Method)")
	customArgsFlag := fs.String("custom-args", "", "comma-separated stateful methods requiring custom arg generators (Method or Iface.Method)")
	outFlag := fs.String("out", "", "output file path (default: <first>_homun_test.go)")
	pkgFlag := fs.String("pkg", "", "output package name (default: source package name)")
	dirFlag := fs.String("dir", ".", "target package directory")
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
		Types:       splitCSV(*typeFlag),
		Stateful:    splitCSV(*statefulFlag),
		SkipMethods: splitCSV(*skipMethodsFlag),
		CustomArgs:  splitCSV(*customArgsFlag),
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
  homun version

gen Flags:
  -type=TypeA,TypeB          Generate struct Gens & Default<Type>Gens()
  -stateful=IfaceA,IfaceB    Generate interface stateful Model, Actions & SuiteBuilder
  -skip-methods=M1,I.M2      Skip stateful interface methods (unqualified only with one -stateful)
  -custom-args=M1,I.M2       Require custom arg generator (with optional Prepare<M> hook) for stateful methods
  -out=<filename>            Output file path (default: <first>_homun_test.go)
  -pkg=<pkgname>             Output package name (default: source package name)
  -dir=<dir>                 Target package directory (default: ".")
  -check                     CI drift check (exit 1 if existing file differs)

corpus Flags:
  -dir=<dir>                 Corpus directory (default: "testdata/homun")
  -dry-run                   Preview deletions without removing files (prune only)
  -stale                     Run go test with HOMUN_CORPUS_PRUNE to prune stale entries (prune only)
  -pkg=<pattern>             Package pattern for -stale mode (default: "./...")`)
}
