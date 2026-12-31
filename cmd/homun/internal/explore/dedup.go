package explore

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/homun/cmd/homun/internal/replaytoken"
)

const (
	maxTraceFileBytes = 32 * 1024 * 1024 // 32 MiB cap when staging a trace JSON
	maxSeedsTracked   = 16
)

type findingKey struct {
	pkg    string
	propID string
	sig    string
}

// FindingStore deduplicates and ranks findings across exploration rounds.
type FindingStore struct {
	maxFindings        int
	maxDraws           int
	stagingDir         string
	byKey              map[findingKey]*Finding
	dupPropIDs         map[string]bool // key: pkg+"\x00"+propID
	baselineKeys       map[findingKey]bool
	addedBaselineNew   int
	droppedBaselineNew int
	truncated          bool
	droppedAny         int
	droppedNew         int
	totalHits          int
}

func newFindingStore(maxFindings, maxDraws int, stagingDir string) *FindingStore {
	if maxFindings <= 0 {
		maxFindings = 100
	}
	return &FindingStore{
		maxFindings: maxFindings,
		maxDraws:    maxDraws,
		stagingDir:  stagingDir,
		byKey:       make(map[findingKey]*Finding),
		dupPropIDs:  make(map[string]bool),
	}
}

func (s *FindingStore) Truncated() bool         { return s.truncated }
func (s *FindingStore) DroppedAny() int         { return s.droppedAny }
func (s *FindingStore) DroppedNew() int         { return s.droppedNew }
func (s *FindingStore) AddedBaselineNew() int   { return s.addedBaselineNew }
func (s *FindingStore) DroppedBaselineNew() int { return s.droppedBaselineNew }
func (s *FindingStore) TotalHits() int          { return s.totalHits }

// SetBaselineKeys installs the baseline finding key set for tracking new-vs-baseline hits.
func (s *FindingStore) SetBaselineKeys(keys map[findingKey]bool) {
	if keys == nil {
		s.baselineKeys = make(map[findingKey]bool)
		return
	}
	s.baselineKeys = keys
}

// MarkDuplicatePropID records that (pkg, propID) was observed as a duplicate explicit WithPropID
// (including on passing checks) and propagates the flag to all stored findings for that propID.
func (s *FindingStore) MarkDuplicatePropID(pkg, propID string) {
	if propID == "" {
		return
	}
	s.dupPropIDs[pkg+"\x00"+propID] = true
	for k, f := range s.byKey {
		if k.pkg == pkg && k.propID == propID {
			f.DuplicatePropID = true
		}
	}
}

func (s *FindingStore) SortedFindings() []*Finding {
	out := make([]*Finding, 0, len(s.byKey))
	for _, f := range s.byKey {
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b *Finding) int {
		if c := strings.Compare(a.Package, b.Package); c != 0 {
			return c
		}
		if c := strings.Compare(a.PropID, b.PropID); c != 0 {
			return c
		}
		return strings.Compare(a.FailureSig, b.FailureSig)
	})
	return out
}

// AddRuntimeEvent merges a structured event emitted by root homun's HOMUN_EXPLORE_EVENTS.
// Returns true if this created a brand-new unique finding key.
func (s *FindingStore) AddRuntimeEvent(pkg string, round int, mode Mode, roundSeed uint64, ev runtimeEvent, roundTraceDir string) (isNew bool) {
	propID := ev.PropID
	if propID == "" {
		propID = ev.TestName
	}
	sig := ev.FailureSig
	if sig == "" {
		sig = ev.Kind
	}
	seed := ev.Seed
	if seed == 0 {
		seed = roundSeed
	}

	cand := &Finding{
		ID:              stableFindingSlug(pkg, propID, sig),
		Kind:            ev.Kind,
		Package:         pkg,
		PropID:          propID,
		TestName:        ev.TestName,
		FailureSig:      sig,
		Summary:         ev.Summary,
		Known:           ev.Known,
		AlsoFound:       ev.AlsoFound,
		Flaky:           ev.Flaky,
		ShrinkStatus:    ev.ShrinkStatus,
		OrigChoices:     ev.OrigChoices,
		MinChoices:      ev.MinChoices,
		Occurrences:     1,
		FirstRound:      round,
		BestRound:       round,
		BestMode:        string(mode),
		BestSeed:        seed,
		BestSeedHex:     formatSeedHex(seed),
		SeedsSeen:       []uint64{seed},
		ReplayToken:     strings.TrimSpace(ev.ReplayToken),
		ExplicitPropID:  ev.ExplicitPropID,
		DuplicatePropID: ev.DuplicatePropID,
		CorpusSubdir:    ev.CorpusSubdir,
		CustomCorpusDir: ev.CustomCorpusDir,
	}

	if cand.ReplayToken != "" {
		parsed := replaytoken.Parse(cand.ReplayToken, replaytoken.ParseOptions{
			MaxChoices:   s.maxDraws,
			StrictHexLen: true,
			DecodeValues: true,
		})
		if parsed.Status == replaytoken.StatusValid && parsed.PropHash == propHash(propID) {
			cand.ReplayToken = parsed.Canonical
			cand.DecodedCount = parsed.Count
			cand.DecodedValues = parsed.Values
			cand.MinChoices = parsed.Count
			cand.ValidToken = true
		} else {
			// Invalid or mismatched token: keep raw info as unverified without trusting token.
			cand.ReplayToken = ""
			cand.ValidToken = false
		}
	}

	return s.merge(cand, roundTraceDir, ev.TraceJSONFile)
}

// AddSynthesized merges a non-homun finding synthesized from test2json / process exit.
func (s *FindingStore) AddSynthesized(pkg string, round int, mode Mode, roundSeed uint64, kind, testName, sig, summary string) (isNew bool) {
	propID := testName
	if propID == "" {
		propID = "<package>"
	}
	if sig == "" {
		sig = kind
	}
	cand := &Finding{
		ID:          stableFindingSlug(pkg, propID, sig),
		Kind:        kind,
		Package:     pkg,
		PropID:      propID,
		TestName:    testName,
		FailureSig:  sig,
		Summary:     summary,
		Occurrences: 1,
		FirstRound:  round,
		BestRound:   round,
		BestMode:    string(mode),
		BestSeed:    roundSeed,
		BestSeedHex: formatSeedHex(roundSeed),
		SeedsSeen:   []uint64{roundSeed},
	}
	return s.merge(cand, "", "")
}

func (s *FindingStore) merge(cand *Finding, roundTraceDir, traceBasename string) (isNew bool) {
	s.totalHits++
	if cand.DuplicatePropID || s.dupPropIDs[cand.Package+"\x00"+cand.PropID] {
		cand.DuplicatePropID = true
		s.dupPropIDs[cand.Package+"\x00"+cand.PropID] = true
	}
	key := findingKey{pkg: cand.Package, propID: cand.PropID, sig: cand.FailureSig}
	existing, ok := s.byKey[key]
	if !ok {
		if len(s.byKey) >= s.maxFindings {
			s.truncated = true
			s.droppedAny++
			if !cand.Known {
				s.droppedNew++
			}
			if s.baselineKeys != nil && !s.baselineKeys[key] {
				s.droppedBaselineNew++
			}
			return false
		}
		if traceBasename != "" && roundTraceDir != "" {
			if staged, err := s.stageTraceFile(cand.ID, roundTraceDir, traceBasename); err == nil {
				cand.StagedTracePath = staged
			}
		}
		s.byKey[key] = cand
		if s.baselineKeys != nil && !s.baselineKeys[key] {
			s.addedBaselineNew++
		}
		return true
	}

	existing.Occurrences++
	if cand.BestSeed != 0 && len(existing.SeedsSeen) < maxSeedsTracked && !slices.Contains(existing.SeedsSeen, cand.BestSeed) {
		existing.SeedsSeen = append(existing.SeedsSeen, cand.BestSeed)
	}
	if cand.DuplicatePropID {
		existing.DuplicatePropID = true
	}

	candHasTrace := traceBasename != "" && roundTraceDir != "" && isSafeBasename(traceBasename)
	if candidateBeats(cand, candHasTrace, existing) {
		var staged string
		stageOK := false
		if candHasTrace {
			if p, err := s.stageTraceFile(existing.ID, roundTraceDir, traceBasename); err == nil {
				staged = p
				stageOK = true
			}
		}
		// If the candidate only won on the trace tie-breaker and staging failed, keep existing intact.
		onlyTraceTieBreak := qualityTier(cand) == qualityTier(existing) &&
			cand.ValidToken == existing.ValidToken &&
			(!cand.ValidToken || compareShortlex(cand.DecodedCount, cand.DecodedValues, existing.DecodedCount, existing.DecodedValues) == 0)
		if onlyTraceTieBreak && !stageOK {
			return false
		}
		if stageOK {
			existing.StagedTracePath = staged
		} else if existing.StagedTracePath != "" && !candHasTrace {
			// Winning token changed and has no trace; clear stale trace from previous token.
			_ = os.Remove(existing.StagedTracePath)
			existing.StagedTracePath = ""
		}
		existing.Kind = cand.Kind
		existing.TestName = cand.TestName
		existing.Summary = cand.Summary
		existing.Known = existing.Known || cand.Known
		existing.AlsoFound = cand.AlsoFound
		existing.Flaky = cand.Flaky
		existing.ShrinkStatus = cand.ShrinkStatus
		existing.OrigChoices = cand.OrigChoices
		existing.MinChoices = cand.MinChoices
		existing.BestRound = cand.BestRound
		existing.BestMode = cand.BestMode
		existing.BestSeed = cand.BestSeed
		existing.BestSeedHex = cand.BestSeedHex
		existing.ReplayToken = cand.ReplayToken
		existing.ValidToken = cand.ValidToken
		existing.DecodedCount = cand.DecodedCount
		existing.DecodedValues = cand.DecodedValues
		existing.ExplicitPropID = cand.ExplicitPropID
		existing.CorpusSubdir = cand.CorpusSubdir
		existing.CustomCorpusDir = cand.CustomCorpusDir
	}
	return false
}

// candidateBeats implements deterministic ranking:
//  1. Higher quality tier: primary verified-style (!flaky && !also_found) > also_found > flaky.
//  2. Valid v1: token over missing/invalid token.
//  3. Strictly shortlex-smaller Choice-Tape (Count, then decoded uint64 Values).
//  4. Tie-breaker: has trace JSON when existing does not.
func candidateBeats(cand *Finding, candHasTrace bool, cur *Finding) bool {
	ct := qualityTier(cand)
	et := qualityTier(cur)
	if ct != et {
		return ct > et
	}
	if cand.ValidToken != cur.ValidToken {
		return cand.ValidToken
	}
	if cand.ValidToken && cur.ValidToken {
		if cmp := compareShortlex(cand.DecodedCount, cand.DecodedValues, cur.DecodedCount, cur.DecodedValues); cmp != 0 {
			return cmp < 0
		}
	}
	return candHasTrace && cur.StagedTracePath == ""
}

func qualityTier(f *Finding) int {
	switch {
	case !f.Flaky && !f.AlsoFound:
		return 3
	case !f.Flaky && f.AlsoFound:
		return 2
	default:
		return 1
	}
}

func compareShortlex(countA int, valsA []uint64, countB int, valsB []uint64) int {
	if countA != countB {
		if countA < countB {
			return -1
		}
		return 1
	}
	n := min(len(valsA), len(valsB))
	for i := range n {
		if valsA[i] != valsB[i] {
			if valsA[i] < valsB[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// stageTraceFile safely reads basename from roundTraceDir via os.Root (rejecting symlinks
// and path traversal) and writes it atomically into s.stagingDir/<id>.trace.json.
func (s *FindingStore) stageTraceFile(id, roundTraceDir, basename string) (string, error) {
	if !isSafeBasename(basename) {
		return "", fmt.Errorf("unsafe trace basename %q", basename)
	}
	root, err := os.OpenRoot(roundTraceDir)
	if err != nil {
		return "", err
	}
	defer root.Close()

	lfi, err := root.Lstat(basename)
	if err != nil {
		return "", err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return "", fmt.Errorf("refusing non-regular trace file %q", basename)
	}
	f, err := root.Open(basename)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxTraceFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxTraceFileBytes {
		return "", fmt.Errorf("trace file %q exceeds %d bytes", basename, maxTraceFileBytes)
	}

	if err := os.MkdirAll(s.stagingDir, 0o700); err != nil {
		return "", err
	}
	dst := filepath.Join(s.stagingDir, id+".trace.json")
	if err := writeAtomicBytes(dst, data, 0o600); err != nil {
		return "", err
	}
	return dst, nil
}

func propHash(propID string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(propID))
	return h.Sum32()
}

func stableFindingSlug(pkg, propID, sig string) string {
	sum := sha256.Sum256([]byte(pkg + "\x00" + propID + "\x00" + sig))
	p1 := sanitizeSlugPart(propID, 28)
	p2 := sanitizeSlugPart(sig, 24)
	return p1 + "_" + p2 + "_" + hex.EncodeToString(sum[:4])
}

func sanitizeSlugPart(s string, maxLen int) string {
	var b strings.Builder
	prevUnderscore := false
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-':
			b.WriteRune(r)
			prevUnderscore = false
		default:
			if !prevUnderscore && b.Len() > 0 {
				b.WriteByte('_')
				prevUnderscore = true
			}
		}
		if b.Len() >= maxLen {
			break
		}
	}
	out := strings.Trim(b.String(), "_-")
	if out == "" {
		return "finding"
	}
	return out
}

func isSafeBasename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return filepath.Base(name) == name
}

func writeAtomicBytes(path string, data []byte, perm os.FileMode) error {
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
	tmp, err := os.CreateTemp(dir, ".homun-explore-*")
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
