// Package linearize implements a Wing & Gong / Porcupine style backtracking
// linearizability checker over concurrent operation histories.
//
// Properties:
//   - Dynamic multi-word bitset supports histories with > 64 operations.
//   - Collision-safe memoization cache requires EqualModel (disabled when EqualModel == nil);
//     HashModel is used strictly as a bucket key.
//   - Guards ALL user hooks (Step, FinalCheck, CloneModel, EqualModel, HashModel) against panics.
//   - Classifies results strictly into Linearizable, NonLinearizable, or Unknown
//     (incomplete ops, search budget/timeout exhaustion, or model panic).
package linearize

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"slices"
	"time"
)

// Verdict classifies a linearizability check result.
type Verdict uint8

const (
	// Linearizable means at least one valid sequential linearization exists.
	Linearizable Verdict = iota
	// NonLinearizable means the search exhaustively proved no valid linearization exists.
	NonLinearizable
	// Unknown means linearizability could not be determined (incomplete op, search budget/timeout, or model panic).
	Unknown
)

func (v Verdict) String() string {
	switch v {
	case Linearizable:
		return "linearizable"
	case NonLinearizable:
		return "non-linearizable"
	case Unknown:
		return "unknown"
	default:
		return fmt.Sprintf("verdict(%d)", v)
	}
}

// Op represents a single concurrent operation execution in a recorded history.
type Op[M any] struct {
	ID         int
	Worker     int
	CallSeq    int64            // Monotonic logical call timestamp (shared atomic counter).
	ReturnSeq  int64            // Monotonic logical return timestamp (shared atomic counter).
	Incomplete bool             // True if the operation never returned cleanly (e.g. panicked).
	Desc       string           // Human-readable description for timeline output.
	Step       func(m *M) error // Reference model transition; nil == legal, error == illegal.
}

// Config configures the linearizability search.
type Config[M any] struct {
	InitModel  M
	CloneModel func(M) M         // Required: deep-copies model state per search branch.
	EqualModel func(a, b M) bool // Optional: enables failed-state memoization cache when non-nil.
	HashModel  func(M) uint64    // Optional: bucket hash paired with EqualModel (0 if nil).
	MaxNodes   int               // Maximum search nodes visited (default 200_000).
	Timeout    time.Duration     // Wall-clock search cap (default 5s; <0 disables).
	FinalCheck func(M) error     // Optional: quiescent final-state validation on complete linearizations.
}

const (
	defaultMaxNodes        = 200_000
	defaultTimeout         = 5 * time.Second
	defaultMaxCacheEntries = 100_000
)

// Result contains the linearizability verdict and search diagnostics.
type Result[M any] struct {
	Verdict      Verdict
	Reason       string
	Nodes        int
	Order        []int // Indices into ops forming a valid linearization (when Linearizable).
	FinalModel   M     // Final model state along Order (when Linearizable).
	FinalErr     error // Last FinalCheck error when a valid linearization existed except FinalCheck failed.
	ModelPanic   any   // Non-nil if any model hook panicked (harness error, not SUT bug).
	ModelPanicOp int   // Index into ops that panicked (-1 if non-op hook panicked).
}

// Check determines whether ops is linearizable with respect to cfg.InitModel and each op's Step.
func Check[M any](ops []Op[M], cfg Config[M]) Result[M] {
	if cfg.CloneModel == nil {
		panic("linearize.Check: Config.CloneModel must not be nil")
	}
	maxNodes := cfg.MaxNodes
	if maxNodes <= 0 {
		maxNodes = defaultMaxNodes
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}

	isTimedOut := func() bool {
		return !deadline.IsZero() && time.Now().After(deadline)
	}

	// Validate history completeness and logical timestamp sanity.
	// Incomplete ops WITH a Step are indeterminate/in-flight operations (e.g. timed-out RPCs):
	// they may either linearize at any point after CallSeq or not take effect at all.
	// Incomplete ops WITHOUT a Step (e.g. panicked/deadlocked worker) remain opaque Unknown.
	numCompleted := 0
	for i, op := range ops {
		if op.Step == nil {
			if op.Incomplete {
				return Result[M]{
					Verdict:      Unknown,
					Reason:       fmt.Sprintf("incomplete operation %d (%s) has no model transition", i, op.Desc),
					ModelPanicOp: -1,
				}
			}
			return Result[M]{
				Verdict:      Unknown,
				Reason:       fmt.Sprintf("nil Step for op %d (%s)", i, op.Desc),
				ModelPanicOp: -1,
			}
		}
		if !op.Incomplete {
			if op.ReturnSeq < op.CallSeq {
				return Result[M]{
					Verdict:      Unknown,
					Reason:       fmt.Sprintf("invalid timestamps for op %d (%s): return %d < call %d", i, op.Desc, op.ReturnSeq, op.CallSeq),
					ModelPanicOp: -1,
				}
			}
			numCompleted++
		}
	}

	n := len(ops)
	initCopy, panicked, pval := runClone(cfg.CloneModel, cfg.InitModel)
	if panicked {
		return Result[M]{
			Verdict:      Unknown,
			Reason:       fmt.Sprintf("model panic in CloneModel: %v", pval),
			ModelPanic:   pval,
			ModelPanicOp: -1,
		}
	}

	if n == 0 {
		if cfg.FinalCheck != nil {
			err, panicked, pval := runFinalCheck(cfg.FinalCheck, initCopy)
			if panicked {
				return Result[M]{
					Verdict:      Unknown,
					Reason:       fmt.Sprintf("model panic in FinalCheck: %v", pval),
					ModelPanic:   pval,
					ModelPanicOp: -1,
				}
			}
			if isTimedOut() {
				return Result[M]{
					Verdict:      Unknown,
					Reason:       fmt.Sprintf("linearizability search timed out after %v", timeout),
					ModelPanicOp: -1,
				}
			}
			if err != nil {
				return Result[M]{
					Verdict:      NonLinearizable,
					Reason:       fmt.Sprintf("final invariant mismatch: %v", err),
					FinalErr:     err,
					ModelPanicOp: -1,
				}
			}
		}
		return Result[M]{
			Verdict:      Linearizable,
			FinalModel:   initCopy,
			ModelPanicOp: -1,
		}
	}

	// Order completed operations first (by ReturnSeq, CallSeq, ID), followed by incomplete
	// operations (by CallSeq, ID) so valid complete-only linearizations are found quickly.
	sorted := make([]int, n)
	for i := range n {
		sorted[i] = i
	}
	slices.SortFunc(sorted, func(a, b int) int {
		if ops[a].Incomplete != ops[b].Incomplete {
			if !ops[a].Incomplete {
				return -1
			}
			return 1
		}
		if !ops[a].Incomplete && ops[a].ReturnSeq != ops[b].ReturnSeq {
			if ops[a].ReturnSeq < ops[b].ReturnSeq {
				return -1
			}
			return 1
		}
		if ops[a].CallSeq != ops[b].CallSeq {
			if ops[a].CallSeq < ops[b].CallSeq {
				return -1
			}
			return 1
		}
		return a - b
	})

	// Precompute real-time precedence bitsets: preds[j] contains every COMPLETED op i with
	// ReturnSeq(i) < CallSeq(j). Incomplete ops have no return barrier and never precede other ops.
	// Guard both memory (<= 32 MiB) and deadline so huge histories return Unknown cleanly.
	const maxPrecedenceBytes = 32 << 20
	words := (n + 63) / 64
	if int64(n)*int64(words)*8 > maxPrecedenceBytes {
		return Result[M]{
			Verdict: Unknown,
			Reason:  fmt.Sprintf("history too large for precedence matrix (%d ops exceeds memory cap)", n),
		}
	}
	preds := make([][]uint64, n)
	for j := range n {
		if isTimedOut() {
			return Result[M]{
				Verdict: Unknown,
				Reason:  fmt.Sprintf("linearizability check timed out during precedence matrix construction (%s)", timeout),
			}
		}
		p := make([]uint64, words)
		for i := range n {
			if i != j && !ops[i].Incomplete && ops[i].ReturnSeq < ops[j].CallSeq {
				p[i/64] |= 1 << uint(i%64)
			}
		}
		preds[j] = p
	}

	completed := make([]uint64, words)
	order := make([]int, 0, n)

	var cache *stateCache[M]
	if cfg.EqualModel != nil {
		cache = newStateCache(cfg.EqualModel, cfg.HashModel, defaultMaxCacheEntries)
	}

	nodes := 0
	budgetExhausted := false
	timedOut := false
	var (
		modelPanicked bool
		modelPanicVal any
		modelPanicOp  = -1
		modelPanicAt  string
		finalModel    M
		lastFinalErr  error
	)

	aborted := func() bool {
		return budgetExhausted || timedOut || modelPanicked
	}

	var dfs func(state M, doneCompleted int) bool
	dfs = func(state M, doneCompleted int) bool {
		if isTimedOut() {
			timedOut = true
			return false
		}
		if doneCompleted == numCompleted {
			if cfg.FinalCheck == nil {
				finalModel = state
				return true
			}
			err, panicked, pval := runFinalCheck(cfg.FinalCheck, state)
			if panicked {
				modelPanicked = true
				modelPanicVal = pval
				modelPanicOp = -1
				modelPanicAt = "FinalCheck"
				return false
			}
			if isTimedOut() {
				timedOut = true
				return false
			}
			if err == nil {
				finalModel = state
				return true
			}
			lastFinalErr = err
			// If all operations (completed + incomplete) have already been applied, backtrack.
			if len(order) == n {
				return false
			}
			// Otherwise continue exploring remaining eligible incomplete operations so an
			// in-flight write can take effect to satisfy FinalCheck.
		}

		if nodes >= maxNodes {
			budgetExhausted = true
			return false
		}
		nodes++

		if cache != nil {
			hit, panicked, pval := cache.has(completed, state)
			if panicked {
				modelPanicked = true
				modelPanicVal = pval
				modelPanicOp = -1
				modelPanicAt = "EqualModel/HashModel"
				return false
			}
			if hit {
				return false
			}
		}

		for _, idx := range sorted {
			if isTimedOut() {
				timedOut = true
				return false
			}
			w := idx / 64
			bit := uint64(1) << uint(idx%64)
			if (completed[w] & bit) != 0 {
				continue
			}
			if !bitsetSubset(preds[idx], completed) {
				continue
			}

			next, panicked, pval := runClone(cfg.CloneModel, state)
			if panicked {
				modelPanicked = true
				modelPanicVal = pval
				modelPanicOp = -1
				modelPanicAt = "CloneModel"
				return false
			}

			err, panicked, pval := runStep(ops[idx].Step, &next)
			if panicked {
				modelPanicked = true
				modelPanicVal = pval
				modelPanicOp = idx
				modelPanicAt = fmt.Sprintf("op %d Step", idx)
				return false
			}
			if isTimedOut() {
				timedOut = true
				return false
			}
			if err != nil {
				continue
			}

			completed[w] |= bit
			order = append(order, idx)
			nextDone := doneCompleted
			if !ops[idx].Incomplete {
				nextDone++
			}
			if dfs(next, nextDone) {
				return true
			}
			order = order[:len(order)-1]
			completed[w] &^= bit

			if aborted() {
				return false
			}
		}

		// Soundness: only cache states exhaustively proven to have no valid completion.
		if !aborted() && cache != nil {
			cloned, panicked, pval := runClone(cfg.CloneModel, state)
			if panicked {
				modelPanicked = true
				modelPanicVal = pval
				modelPanicOp = -1
				modelPanicAt = "CloneModel"
				return false
			}
			if panicked, pval := cache.add(completed, cloned); panicked {
				modelPanicked = true
				modelPanicVal = pval
				modelPanicOp = -1
				modelPanicAt = "EqualModel/HashModel"
				return false
			}
		}
		return false
	}

	if dfs(initCopy, 0) {
		return Result[M]{
			Verdict:      Linearizable,
			Nodes:        nodes,
			Order:        order,
			FinalModel:   finalModel,
			ModelPanicOp: -1,
		}
	}

	if modelPanicked {
		return Result[M]{
			Verdict:      Unknown,
			Reason:       fmt.Sprintf("model panic in %s: %v", modelPanicAt, modelPanicVal),
			Nodes:        nodes,
			ModelPanic:   modelPanicVal,
			ModelPanicOp: modelPanicOp,
		}
	}
	if timedOut {
		return Result[M]{
			Verdict:      Unknown,
			Reason:       fmt.Sprintf("linearizability search timed out after %v (%d nodes)", timeout, nodes),
			Nodes:        nodes,
			ModelPanicOp: -1,
		}
	}
	if budgetExhausted {
		return Result[M]{
			Verdict:      Unknown,
			Reason:       fmt.Sprintf("linearizability search exceeded MaxNodes (%d)", maxNodes),
			Nodes:        nodes,
			ModelPanicOp: -1,
		}
	}
	if lastFinalErr != nil {
		return Result[M]{
			Verdict:      NonLinearizable,
			Reason:       fmt.Sprintf("valid linearization exists, but quiescent final invariant failed: %v", lastFinalErr),
			Nodes:        nodes,
			FinalErr:     lastFinalErr,
			ModelPanicOp: -1,
		}
	}
	return Result[M]{
		Verdict:      NonLinearizable,
		Reason:       "no valid sequential linearization satisfies real-time order and reference model",
		Nodes:        nodes,
		ModelPanicOp: -1,
	}
}

func runClone[M any](clone func(M) M, m M) (out M, panicked bool, panicVal any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	return clone(m), false, nil
}

func runStep[M any](step func(*M) error, m *M) (err error, panicked bool, panicVal any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	return step(m), false, nil
}

func runFinalCheck[M any](check func(M) error, m M) (err error, panicked bool, panicVal any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	return check(m), false, nil
}

func bitsetSubset(sub, super []uint64) bool {
	for i := range sub {
		if (sub[i] &^ super[i]) != 0 {
			return false
		}
	}
	return true
}

type cacheEntry[M any] struct {
	bits  []uint64
	model M
}

type stateCache[M any] struct {
	equal   func(a, b M) bool
	hash    func(M) uint64
	buckets map[uint64][]cacheEntry[M]
	count   int
	maxSize int
}

func newStateCache[M any](equal func(a, b M) bool, hash func(M) uint64, maxSize int) *stateCache[M] {
	return &stateCache[M]{
		equal:   equal,
		hash:    hash,
		buckets: make(map[uint64][]cacheEntry[M]),
		maxSize: maxSize,
	}
}

func (c *stateCache[M]) bucketKey(bits []uint64, m M) (key uint64, panicked bool, panicVal any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	h := fnv.New64a()
	var buf [8]byte
	for _, w := range bits {
		binary.LittleEndian.PutUint64(buf[:], w)
		_, _ = h.Write(buf[:])
	}
	if c.hash != nil {
		binary.LittleEndian.PutUint64(buf[:], c.hash(m))
		_, _ = h.Write(buf[:])
	}
	return h.Sum64(), false, nil
}

func (c *stateCache[M]) has(bits []uint64, m M) (hit bool, panicked bool, panicVal any) {
	k, p, pv := c.bucketKey(bits, m)
	if p {
		return false, true, pv
	}
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	for _, entry := range c.buckets[k] {
		if slices.Equal(entry.bits, bits) && c.equal(entry.model, m) {
			return true, false, nil
		}
	}
	return false, false, nil
}

func (c *stateCache[M]) add(bits []uint64, m M) (panicked bool, panicVal any) {
	if c.count >= c.maxSize {
		return false, nil
	}
	k, p, pv := c.bucketKey(bits, m)
	if p {
		return true, pv
	}
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	for _, entry := range c.buckets[k] {
		if slices.Equal(entry.bits, bits) && c.equal(entry.model, m) {
			return false, nil
		}
	}
	c.buckets[k] = append(c.buckets[k], cacheEntry[M]{
		bits:  slices.Clone(bits),
		model: m,
	})
	c.count++
	return false, nil
}
