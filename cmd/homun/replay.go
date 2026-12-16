package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"go/token"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type decodedReplayInfo struct {
	Raw        string
	Version    string
	PropHash   string
	Count      int
	SchemaHash string
	Values     []uint64
}

func runReplay(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("homun replay", flag.ContinueOnError)
	snippetFlag := fs.String("snippet", "", "emit a copy-pasteable Go regression test function with this name (e.g. TestSortRegression)")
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
				return errors.New("homun replay: expected exactly one replay token or .replay file path (note: flags like -snippet and -run must appear before the token/file)")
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

	if *snippetFlag != "" && *runFlag != "" {
		return errors.New("homun replay: -snippet and -run are mutually exclusive")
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

	if *runFlag != "" {
		pkgPat := strings.TrimSpace(*pkgFlag)
		if pkgPat == "" || strings.HasPrefix(pkgPat, "-") {
			return fmt.Errorf("homun replay: invalid -pkg pattern %q", pkgPat)
		}
		// Strip inherited HOMUN_* env vars (except HOMUN_MAX_DRAWS) so parent settings such
		// as HOMUN_CORPUS_PRUNE, HOMUN_SAVE_CORPUS, HOMUN_SEED, or HOMUN_CHECKS cannot hijack
		// or mutate corpus state during strict replay execution.
		var env []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "HOMUN_") && !strings.HasPrefix(kv, "HOMUN_MAX_DRAWS=") {
				continue
			}
			env = append(env, kv)
		}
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
		wantPrefix := "REPLAY_RUN\t" + hex.EncodeToString(wantDigest[:]) + "\t"
		evBytes, _ := os.ReadFile(evPath)
		replayed := false
		for _, line := range strings.Split(string(evBytes), "\n") {
			if strings.HasPrefix(line, wantPrefix) {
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
	b, readErr := readRegularFileBounded(arg, maxCorpusFileBytes)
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
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 5 {
		return decodedReplayInfo{}, errors.New("invalid replay format (expected 5 colon-separated fields)")
	}
	if parts[0] != "v1" {
		return decodedReplayInfo{}, fmt.Errorf("unsupported replay version %q (expected v1)", parts[0])
	}
	if len(parts[1]) != 8 {
		return decodedReplayInfo{}, fmt.Errorf("invalid prop hash length %q", parts[1])
	}
	if _, err := strconv.ParseUint(parts[1], 16, 32); err != nil {
		return decodedReplayInfo{}, fmt.Errorf("invalid prop hash %q: %w", parts[1], err)
	}
	count, err := strconv.Atoi(parts[2])
	if err != nil || count < 0 {
		return decodedReplayInfo{}, fmt.Errorf("invalid choice count %q", parts[2])
	}
	if len(parts[3]) != 16 {
		return decodedReplayInfo{}, fmt.Errorf("invalid schema hash length %q", parts[3])
	}
	if _, err := strconv.ParseUint(parts[3], 16, 64); err != nil {
		return decodedReplayInfo{}, fmt.Errorf("invalid schema hash %q: %w", parts[3], err)
	}
	payload, err := hex.DecodeString(parts[4])
	if err != nil {
		return decodedReplayInfo{}, fmt.Errorf("invalid hex payload: %w", err)
	}
	// Every encoded uvarint consumes at least 1 byte, so count cannot exceed len(payload).
	if count > len(payload) {
		return decodedReplayInfo{}, fmt.Errorf("choice count %d exceeds payload byte length %d", count, len(payload))
	}
	vals := make([]uint64, 0, min(count, 1024))
	rem := payload
	for i := range count {
		v, n := binary.Uvarint(rem)
		if n <= 0 {
			return decodedReplayInfo{}, fmt.Errorf("truncated or overflowing varint at choice %d", i)
		}
		vals = append(vals, v)
		rem = rem[n:]
	}
	if len(rem) != 0 {
		return decodedReplayInfo{}, fmt.Errorf("trailing %d undecoded payload byte(s)", len(rem))
	}
	return decodedReplayInfo{
		Raw:        strings.TrimSpace(raw),
		Version:    parts[0],
		PropHash:   strings.ToLower(parts[1]),
		Count:      count,
		SchemaHash: strings.ToLower(parts[3]),
		Values:     vals,
	}, nil
}
