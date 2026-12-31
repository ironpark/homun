package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/homun/cmd/homun/internal/replaytoken"
)

const (
	maxCorpusFileBytes = 4 << 20  // 4 MiB
	maxPruneEventBytes = 32 << 20 // 32 MiB
	defaultMaxDraws    = 100_000
)

type tokenStatus int

const (
	statusValid tokenStatus = iota
	statusCorruptV1
	statusUnknownVersion
	statusForeign
	statusUnsupported
	statusReadError
)

type parsedCorpusToken struct {
	Status     tokenStatus
	Version    string
	PropHash   uint32
	Count      int
	SchemaHash uint64
	Canonical  string // normalized canonical token for dedup
	RawBytes   []byte
	Info       os.FileInfo
	Reason     string
}

// inspectCorpusFile classifies a .replay file conservatively:
//   - Only files starting with "v1:" that fail strict v1 varint decoding are marked statusCorruptV1.
//   - Future versions ("v2:..."), unrelated non-v1 files, I/O/permission errors, and files exceeding
//     size/choice limits are NEVER marked corrupt and are preserved with a warning.
func inspectCorpusFile(path string) parsedCorpusToken {
	rawBytes, info, err := readRegularFileBounded(path, maxCorpusFileBytes)
	if err != nil {
		return parsedCorpusToken{Status: statusReadError, Reason: err.Error()}
	}
	tok := parseCorpusToken(string(rawBytes))
	tok.RawBytes = rawBytes
	tok.Info = info
	return tok
}

func parseCorpusToken(raw string) parsedCorpusToken {
	pt := replaytoken.Parse(raw, replaytoken.ParseOptions{MaxChoices: defaultMaxDraws})
	var st tokenStatus
	switch pt.Status {
	case replaytoken.StatusValid:
		st = statusValid
	case replaytoken.StatusCorruptV1:
		st = statusCorruptV1
	case replaytoken.StatusUnknownVersion:
		st = statusUnknownVersion
	case replaytoken.StatusTooManyChoices:
		st = statusUnsupported
	default:
		st = statusForeign
	}
	return parsedCorpusToken{
		Status:     st,
		Version:    pt.Version,
		PropHash:   pt.PropHash,
		Count:      pt.Count,
		SchemaHash: pt.SchemaHash,
		Canonical:  pt.Canonical,
		Reason:     pt.Reason,
	}
}

func runCorpus(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("homun corpus: specify a subcommand: list or prune")
	}
	switch args[0] {
	case "list":
		return runCorpusList(args[1:], stdout)
	case "prune":
		return runCorpusPrune(args[1:], stdout)
	default:
		return fmt.Errorf("homun corpus: unknown subcommand %q (expected \"list\" or \"prune\")", args[0])
	}
}

func runCorpusList(args []string, stdout io.Writer) error {
	fsFlag := flag.NewFlagSet("homun corpus list", flag.ContinueOnError)
	dirFlag := fsFlag.String("dir", filepath.Join("testdata", "homun"), "corpus root directory")
	if err := fsFlag.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fsFlag.NArg() > 0 {
		return fmt.Errorf("homun corpus list: unexpected positional argument(s): %s", strings.Join(fsFlag.Args(), " "))
	}

	files, err := collectReplayFiles(*dirFlag)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(stdout, "no corpus directory at %s\n", *dirFlag)
			return nil
		}
		return err
	}
	if len(files) == 0 {
		fmt.Fprintf(stdout, "no .replay files found under %s\n", *dirFlag)
		return nil
	}

	for _, path := range files {
		rel, _ := filepath.Rel(*dirFlag, path)
		tok := inspectCorpusFile(path)
		switch tok.Status {
		case statusValid:
			fmt.Fprintf(stdout, "%s\tprop=%08x\tchoices=%d\tschema=%016x\n", rel, tok.PropHash, tok.Count, tok.SchemaHash)
		case statusCorruptV1:
			fmt.Fprintf(stdout, "%s\tCORRUPT (%s)\n", rel, tok.Reason)
		default:
			fmt.Fprintf(stdout, "%s\tSKIPPED (%s)\n", rel, tok.Reason)
		}
	}
	return nil
}

func runCorpusPrune(args []string, stdout io.Writer) error {
	fsFlag := flag.NewFlagSet("homun corpus prune", flag.ContinueOnError)
	defaultDir := filepath.Join("testdata", "homun")
	dirFlag := fsFlag.String("dir", defaultDir, "corpus root directory (static mode only)")
	dryRun := fsFlag.Bool("dry-run", false, "print files that would be removed without deleting them")
	staleFlag := fsFlag.Bool("stale", false, "also run `go test -count=1 <pkg>` with HOMUN_CORPUS_PRUNE to prune schema-stale entries")
	pkgFlag := fsFlag.String("pkg", "./...", "Go package pattern for -stale mode (default \"./...\")")
	if err := fsFlag.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fsFlag.NArg() > 0 {
		return fmt.Errorf("homun corpus prune: unexpected positional argument(s): %s", strings.Join(fsFlag.Args(), " "))
	}
	dirExplicit := false
	fsFlag.Visit(func(f *flag.Flag) {
		if f.Name == "dir" {
			dirExplicit = true
		}
	})
	if *staleFlag {
		if dirExplicit && filepath.Clean(*dirFlag) != filepath.Clean(defaultDir) {
			return fmt.Errorf("homun corpus prune: -stale cannot be combined with custom -dir=%q (runtime tests resolve each package's testdata/homun)", *dirFlag)
		}
		if _, err := validatePkgPattern("homun corpus prune", *pkgFlag); err != nil {
			return err
		}
		if !*dryRun && isCIEnv() {
			return errors.New("homun corpus prune: refusing to delete stale corpus entries in CI (pass -dry-run to preview)")
		}
	}

	absRoot, err := filepath.Abs(*dirFlag)
	if err != nil {
		return err
	}
	files, err := collectReplayFiles(absRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if !*staleFlag {
				fmt.Fprintf(stdout, "no corpus directory at %s\n", *dirFlag)
				return nil
			}
			files = nil
		} else {
			return err
		}
	}

	type pruneItem struct {
		path      string
		rel       string
		origInfo  os.FileInfo
		reason    string
		rawBytes  []byte
		keepPath  string // non-empty for duplicate removals
		keepRel   string
		keepInfo  os.FileInfo
		keepBytes []byte
	}
	type keptCorpusFile struct {
		path  string
		rel   string
		info  os.FileInfo
		bytes []byte
	}
	var toPrune []pruneItem
	var warnings int
	seenByDir := make(map[string]map[string]keptCorpusFile)

	for _, path := range files {
		rel, _ := filepath.Rel(absRoot, path)
		tok := inspectCorpusFile(path)
		origInfo := tok.Info
		switch tok.Status {
		case statusCorruptV1:
			toPrune = append(toPrune, pruneItem{
				path:     path,
				rel:      rel,
				origInfo: origInfo,
				reason:   fmt.Sprintf("corrupt v1: %s", tok.Reason),
				rawBytes: tok.RawBytes,
			})
		case statusValid:
			parent := filepath.Dir(path)
			if seenByDir[parent] == nil {
				seenByDir[parent] = make(map[string]keptCorpusFile)
			}
			if prev, dup := seenByDir[parent][tok.Canonical]; dup {
				toPrune = append(toPrune, pruneItem{
					path:      path,
					rel:       rel,
					origInfo:  origInfo,
					reason:    fmt.Sprintf("duplicate of %s", filepath.Base(prev.path)),
					rawBytes:  tok.RawBytes,
					keepPath:  prev.path,
					keepRel:   prev.rel,
					keepInfo:  prev.info,
					keepBytes: prev.bytes,
				})
				continue
			}
			seenByDir[parent][tok.Canonical] = keptCorpusFile{
				path:  path,
				rel:   rel,
				info:  origInfo,
				bytes: tok.RawBytes,
			}
		default:
			// Preserve unknown versions, non-v1 foreign files, oversized/unreadable files.
			warnings++
			fmt.Fprintf(stdout, "warning: preserving %s (%s)\n", rel, tok.Reason)
		}
	}

	var corpusRoot *os.Root
	if !*dryRun && len(toPrune) > 0 {
		var rErr error
		corpusRoot, rErr = os.OpenRoot(absRoot)
		if rErr != nil {
			return fmt.Errorf("homun corpus prune: open root %s: %w", absRoot, rErr)
		}
		defer corpusRoot.Close()
	}

	// Track only direct parent directories of files actually targeted for pruning.
	prunedCountByDir := make(map[string]int)
	for _, item := range toPrune {
		rel := item.rel
		parent := filepath.Dir(item.path)
		if *dryRun {
			fmt.Fprintf(stdout, "[dry-run] prune %s (%s)\n", rel, item.reason)
			prunedCountByDir[parent]++
			continue
		}
		// Confine verification and deletion inside os.Root(absRoot) and re-check file identity + bytes.
		fi, err := corpusRoot.Lstat(rel)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() || (item.origInfo != nil && !os.SameFile(item.origInfo, fi)) {
			fmt.Fprintf(stdout, "warning: skipping %s (identity or type changed during prune)\n", rel)
			continue
		}
		cur, err := readRootFileBounded(corpusRoot, rel, maxCorpusFileBytes)
		if err != nil || !bytes.Equal(cur, item.rawBytes) {
			fmt.Fprintf(stdout, "warning: skipping %s (changed during prune)\n", rel)
			continue
		}
		if item.keepRel != "" {
			kfi, err := corpusRoot.Lstat(item.keepRel)
			if err != nil || kfi.Mode()&os.ModeSymlink != 0 || !kfi.Mode().IsRegular() || (item.keepInfo != nil && !os.SameFile(item.keepInfo, kfi)) {
				fmt.Fprintf(stdout, "warning: skipping %s (kept original %s identity changed)\n", rel, filepath.Base(item.keepPath))
				continue
			}
			keepCur, err := readRootFileBounded(corpusRoot, item.keepRel, maxCorpusFileBytes)
			if err != nil || !bytes.Equal(keepCur, item.keepBytes) {
				fmt.Fprintf(stdout, "warning: skipping %s (kept original %s changed)\n", rel, filepath.Base(item.keepPath))
				continue
			}
		}
		if err := corpusRoot.Remove(rel); err != nil {
			return fmt.Errorf("homun corpus prune: remove %s: %w", item.path, err)
		}
		fmt.Fprintf(stdout, "pruned %s (%s)\n", rel, item.reason)
		prunedCountByDir[parent]++
	}

	// Remove ONLY direct parent subdirectories that became empty due to THIS prune run.
	var candidateDirs []string
	for dir := range prunedCountByDir {
		if dir != absRoot {
			candidateDirs = append(candidateDirs, dir)
		}
	}
	slices.Sort(candidateDirs)
	for _, dir := range candidateDirs {
		relDir, _ := filepath.Rel(absRoot, dir)
		if *dryRun {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			if len(entries) == prunedCountByDir[dir] {
				fmt.Fprintf(stdout, "[dry-run] rmdir %s (empty after prune)\n", relDir)
			}
			continue
		}
		if corpusRoot != nil {
			df, err := corpusRoot.Open(relDir)
			if err != nil {
				continue
			}
			entries, rErr := df.ReadDir(1)
			_ = df.Close()
			if !errors.Is(rErr, io.EOF) || len(entries) > 0 {
				continue
			}
			if err := corpusRoot.Remove(relDir); err == nil {
				fmt.Fprintf(stdout, "rmdir %s (empty after prune)\n", relDir)
			}
		}
	}

	if len(toPrune) == 0 && warnings == 0 && !*staleFlag {
		fmt.Fprintf(stdout, "corpus clean (%d valid .replay files)\n", len(files))
	}
	if *staleFlag {
		if err := runStalePruneViaGoTest(strings.TrimSpace(*pkgFlag), *dryRun, stdout); err != nil {
			return err
		}
	}
	return nil
}

func isCIEnv() bool {
	v := strings.TrimSpace(os.Getenv("CI"))
	return v != "" && !strings.EqualFold(v, "false") && v != "0"
}

func runStalePruneViaGoTest(pkgPattern string, dryRun bool, stdout io.Writer) error {
	evFile, err := os.CreateTemp("", "homun-prune-events-*")
	if err != nil {
		return fmt.Errorf("homun corpus prune -stale: create events file: %w", err)
	}
	evPath := evFile.Name()
	_ = evFile.Close()
	defer os.Remove(evPath)

	env := sanitizedHomunEnv()
	// Always execute `go test` in read-only dry-run mode and aggregate events across ALL tests
	// and sequential subtests before removing any file, so a shared WithPropID in a later
	// subtest can protect corpus files before deletion occurs.
	env = append(env,
		"HOMUN_CORPUS_PRUNE=dry-run",
		"HOMUN_CORPUS_PRUNE_EVENTS="+evPath,
		"HOMUN_NO_CACHE=1",
	)

	cmd := exec.Command("go", "test", "-count=1", pkgPattern)
	cmd.Env = env
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		return fmt.Errorf("homun corpus prune -stale: go test %s failed: %w\n%s", pkgPattern, runErr, string(out))
	}

	evBytes, _, err := readRegularFileBounded(evPath, maxPruneEventBytes)
	if err != nil {
		return fmt.Errorf("homun corpus prune -stale: read events file: %w", err)
	}

	type corpusPruneEvent struct {
		Kind       string `json:"kind"`
		AbsPath    string `json:"abs_path"`
		BaseDir    string `json:"base_dir"`
		PropSubdir string `json:"prop_subdir"`
		FileName   string `json:"file_name"`
		PropID     string `json:"prop_id"`
		Reason     string `json:"reason"`
	}
	protected := make(map[string]bool)
	dupPropIDs := make(map[string]bool)
	seenStale := make(map[string]bool)
	var staleList []corpusPruneEvent

	for line := range strings.SplitSeq(string(evBytes), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev corpusPruneEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		switch ev.Kind {
		case "PROTECT":
			if ev.AbsPath != "" {
				protected[ev.AbsPath] = true
			}
		case "DUP_PROPID":
			if ev.PropID != "" {
				dupPropIDs[ev.PropID] = true
			}
		case "STALE":
			if ev.AbsPath != "" && ev.BaseDir != "" && ev.PropSubdir != "" && ev.FileName != "" && !seenStale[ev.AbsPath] {
				seenStale[ev.AbsPath] = true
				staleList = append(staleList, ev)
			}
		}
	}
	slices.SortFunc(staleList, func(a, b corpusPruneEvent) int {
		return cmp.Compare(a.AbsPath, b.AbsPath)
	})

	acted := 0
	for _, st := range staleList {
		if protected[st.AbsPath] {
			fmt.Fprintf(stdout, "preserving %s (validated by another Check in this run)\n", st.AbsPath)
			continue
		}
		if dupPropIDs[st.PropID] {
			fmt.Fprintf(stdout, "preserving %s (duplicate WithPropID %q across multiple call sites)\n", st.AbsPath, st.PropID)
			continue
		}
		if dryRun {
			fmt.Fprintf(stdout, "[dry-run] prune stale %s (%s)\n", st.AbsPath, st.Reason)
			acted++
			continue
		}
		if err := removeStaleEventConfined(st.BaseDir, st.PropSubdir, st.FileName); err != nil {
			fmt.Fprintf(stdout, "warning: failed to prune %s: %v\n", st.AbsPath, err)
			continue
		}
		fmt.Fprintf(stdout, "pruned stale %s (%s)\n", st.AbsPath, st.Reason)
		acted++
	}
	if acted == 0 {
		fmt.Fprintf(stdout, "no stale corpus entries found in %s\n", pkgPattern)
	}
	return nil
}

func isSafeSingleSegment(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return filepath.Base(name) == name
}

func removeStaleEventConfined(baseDir, propSubdir, fileName string) error {
	if baseDir == "" {
		return errors.New("empty corpus baseDir")
	}
	if !isSafeSingleSegment(propSubdir) {
		return fmt.Errorf("invalid property corpus subdirectory %q", propSubdir)
	}
	if !isSafeSingleSegment(fileName) || !strings.HasSuffix(fileName, ".replay") {
		return fmt.Errorf("refusing to prune invalid corpus file name %q", fileName)
	}
	baseInfo, err := os.Lstat(baseDir)
	if err != nil {
		return err
	}
	if baseInfo.Mode()&os.ModeSymlink != 0 || !baseInfo.IsDir() {
		return errors.New("refusing to prune inside symlink or non-directory base path")
	}
	baseRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		return err
	}
	defer baseRoot.Close()
	dirInfo, err := baseRoot.Lstat(propSubdir)
	if err != nil {
		return err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return errors.New("refusing to prune inside symlink or non-directory path")
	}
	propRoot, err := baseRoot.OpenRoot(propSubdir)
	if err != nil {
		return err
	}
	defer propRoot.Close()
	fi, err := propRoot.Lstat(fileName)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return errors.New("refusing to prune non-regular or symlink file")
	}
	return propRoot.Remove(fileName)
}

func collectReplayFiles(root string) ([]string, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("homun corpus: %s is not a directory", root)
	}
	var files []string
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".replay") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	return files, nil
}
