package explore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

func validateAndNormalizeOptions(opts Options) (parsedInject, bool, Options, error) {
	if opts.Mode == "" {
		opts.Mode = ModeMixed
	}
	switch opts.Mode {
	case ModeMixed, ModeAdaptive, ModeDefault, ModeSwarm, ModeCoverage:
	default:
		return parsedInject{}, false, opts, fmt.Errorf("homun explore: invalid -mode %q (valid: mixed, adaptive, default, swarm, coverage)", opts.Mode)
	}

	if opts.FailOn == "" {
		opts.FailOn = FailOnAny
	}
	switch opts.FailOn {
	case FailOnAny, FailOnNew:
	default:
		return parsedInject{}, false, opts, fmt.Errorf("homun explore: invalid -fail-on %q (valid: any, new)", opts.FailOn)
	}

	if opts.Duration < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -duration must be >= 0")
	}
	if opts.Rounds < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -rounds must be >= 0")
	}
	if opts.Duration == 0 && opts.Rounds == 0 {
		opts.Rounds = defaultRounds
	}
	if opts.Checks < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -checks must be >= 0")
	}
	if opts.Workers < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -workers must be >= 0")
	}
	if opts.Parallel < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -p must be >= 0")
	}
	if opts.Parallel == 0 {
		opts.Parallel = 1
	}
	if opts.MaxFailures < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -max-failures must be >= 0")
	}
	if opts.MaxFailures == 0 {
		opts.MaxFailures = defaultMaxFailures
	}
	if opts.MaxFindings < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -max-findings must be >= 0")
	}
	if opts.MaxFindings == 0 {
		opts.MaxFindings = defaultMaxFindings
	}
	if opts.RoundTimeout < 0 {
		return parsedInject{}, false, opts, errors.New("homun explore: -round-timeout must be >= 0")
	}
	if opts.RoundTimeout == 0 {
		opts.RoundTimeout = defaultRoundTimeout
	}

	for _, p := range opts.Packages {
		if strings.HasPrefix(strings.TrimSpace(p), "-") {
			return parsedInject{}, false, opts, fmt.Errorf("homun explore: invalid package pattern %q", p)
		}
	}
	if len(opts.Packages) == 0 {
		opts.Packages = []string{"./..."}
	}

	inj, err := parseInjectOptions(opts)
	if err != nil {
		return parsedInject{}, false, opts, err
	}

	goflags := os.Getenv("GOFLAGS")
	effectiveCover := opts.Cover
	if !opts.CoverSet {
		effectiveCover = opts.Mode == ModeMixed || opts.Mode == ModeAdaptive || opts.Mode == ModeCoverage
	}
	if inj.enabled {
		if goflagsHasFlag(goflags, "overlay") {
			return parsedInject{}, false, opts, errors.New("homun explore: GOFLAGS contains -overlay, which conflicts with -inject")
		}
		for _, cf := range []string{"cover", "coverpkg", "coverprofile", "covermode", "test.coverprofile"} {
			if goflagsHasFlag(goflags, cf) {
				return parsedInject{}, false, opts, fmt.Errorf("homun explore: GOFLAGS contains -%s, which bypasses -inject overlays in Go", cf)
			}
		}
		if opts.CoverPkg != "" {
			return parsedInject{}, false, opts, errors.New("homun explore: -coverpkg cannot be combined with -inject because Go's cover tool instruments original un-overlaid files and bypasses -inject")
		}
		opts.Cover = effectiveCover
		return inj, effectiveCover, opts, nil
	}

	if opts.CoverPkg != "" && !effectiveCover {
		return parsedInject{}, false, opts, errors.New("homun explore: -coverpkg requires -cover")
	}
	opts.Cover = effectiveCover
	return inj, effectiveCover, opts, nil
}

func parseInjectOptions(opts Options) (parsedInject, error) {
	var inj parsedInject
	raw := strings.TrimSpace(opts.Inject)
	if raw == "" {
		if len(opts.InjectPkgs) > 0 || opts.InjectDeps || opts.InjectGranularity != "" {
			return inj, errors.New("homun explore: -inject-pkg, -inject-deps, and -inject-granularity require -inject")
		}
		return inj, nil
	}
	inj.enabled = true
	seen := make(map[string]bool)
	for part := range strings.SplitSeq(raw, ",") {
		t := strings.TrimSpace(part)
		if t == "" {
			continue
		}
		switch t {
		case "os":
			inj.injectOS = true
		case "time":
			inj.injectTime = true
		case "sched":
			inj.injectSched = true
		case "net":
			inj.injectNet = true
		case "rand":
			inj.injectRand = true
		case "all":
			inj.injectOS = true
			inj.injectTime = true
			inj.injectSched = true
			inj.injectNet = true
			inj.injectRand = true
		default:
			return inj, fmt.Errorf("homun explore: unknown -inject target %q (valid: os, time, sched, net, rand, all)", t)
		}
		if !seen[t] {
			seen[t] = true
			inj.targets = append(inj.targets, t)
		}
	}
	if len(inj.targets) == 0 {
		return inj, errors.New("homun explore: -inject must specify at least one target")
	}
	gran := strings.TrimSpace(opts.InjectGranularity)
	if gran != "" {
		if gran != "sync" && gran != "atomic" {
			return inj, fmt.Errorf("homun explore: invalid -inject-granularity %q (valid: sync, atomic)", gran)
		}
		if !inj.injectSched {
			return inj, errors.New("homun explore: -inject-granularity requires -inject=sched (or all)")
		}
		inj.granularity = gran
	}
	return inj, nil
}

func checkNativeExecutionTarget() error {
	if goos := strings.TrimSpace(os.Getenv("GOOS")); goos != "" && goos != runtime.GOOS {
		return fmt.Errorf("homun explore: cannot execute cross-compiled test binaries (GOOS=%s != host %s)", goos, runtime.GOOS)
	}
	if goarch := strings.TrimSpace(os.Getenv("GOARCH")); goarch != "" && goarch != runtime.GOARCH {
		return fmt.Errorf("homun explore: cannot execute cross-compiled test binaries (GOARCH=%s != host %s)", goarch, runtime.GOARCH)
	}
	return nil
}

func discoverPackages(ctx context.Context, opts Options) (runnable []pkgInfo, skipped []string, err error) {
	args := []string{"list", "-json"}
	if opts.Tags != "" {
		args = append(args, "-tags="+opts.Tags)
	}
	if opts.Race {
		args = append(args, "-race")
	}
	args = append(args, "--")
	args = append(args, opts.Packages...)

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = opts.Dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, nil, fmt.Errorf("homun explore: go list failed: %s", msg)
	}

	seen := make(map[string]bool)
	dec := json.NewDecoder(&stdout)
	for {
		var p pkgInfo
		if err := dec.Decode(&p); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, nil, fmt.Errorf("homun explore: decode go list output: %w", err)
		}
		if p.ImportPath == "" || seen[p.ImportPath] {
			continue
		}
		seen[p.ImportPath] = true
		if len(p.TestGoFiles) == 0 && len(p.XTestGoFiles) == 0 {
			skipped = append(skipped, p.ImportPath)
			continue
		}
		runnable = append(runnable, p)
	}
	slices.SortFunc(runnable, func(a, b pkgInfo) int {
		return strings.Compare(a.ImportPath, b.ImportPath)
	})
	slices.Sort(skipped)
	return runnable, skipped, nil
}

func discoverModuleRoot(ctx context.Context, dir string) string {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-f", "{{.Dir}}")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		return ""
	}
	return strings.TrimSpace(lines[0])
}

func resolveTest2JSON(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "tool", "-n", "test2json")
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", errors.New(msg)
	}
	p := strings.TrimSpace(stdout.String())
	if p == "" {
		return "", errors.New("empty path from go tool -n test2json")
	}
	return p, nil
}

func compileTestBinary(ctx context.Context, opts Options, importPath, binPath, overlayFile string, cover bool) error {
	args := []string{"test", "-c", "-o", binPath}
	if overlayFile != "" {
		args = append(args, "-overlay="+overlayFile)
	}
	if opts.Tags != "" {
		args = append(args, "-tags="+opts.Tags)
	}
	if opts.Race {
		args = append(args, "-race")
	}
	if cover {
		args = append(args, "-cover")
		if opts.CoverPkg != "" {
			args = append(args, "-coverpkg="+opts.CoverPkg)
		}
	}
	// Do NOT pass `--` before importPath: in `go test -c`, `--` starts test-binary args
	// rather than package patterns, which would cause `go test -c` to compile `.` instead.
	args = append(args, importPath)

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = opts.Dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("homun explore: compile %s failed:\n%s", importPath, msg)
	}
	return nil
}

func goflagsHasFlag(goflags, flagName string) bool {
	for _, field := range splitQuotedGOFLAGS(goflags) {
		trimmed := strings.TrimLeft(field, "-")
		if trimmed == "" || trimmed == field {
			continue
		}
		name, _, _ := strings.Cut(trimmed, "=")
		if name == flagName {
			return true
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
