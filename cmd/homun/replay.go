package main

import (
	"bytes"
	"crypto/sha256"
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
