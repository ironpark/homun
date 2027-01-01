// Package linearize implements a Wing & Gong / Porcupine style backtracking
// linearizability checker over concurrent operation histories.
//
// Properties:
//   - Fast 64-op single-word bitmask path + dynamic multi-word bitset for > 64 operations.
//   - WGL earliest-return real-time bound pruning.
//   - Collision-safe memoization cache with zero-allocation inline FNV-1a hashing (requires
//     EqualModel; HashModel is used strictly as a bucket key).
//   - Guards ALL user hooks (Step, FinalCheck, CloneModel, EqualModel, HashModel) against panics.
//   - Classifies results strictly into Linearizable, NonLinearizable (with longest valid prefix
//     and blocked-op diagnostics), or Unknown (incomplete ops without Step, search budget/timeout
//     exhaustion, or model panic).
package linearize

import (
	"fmt"
	"math/bits"
	"slices"
	"time"
)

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

// ConsistencyModel defines the partial-order precedence relation enforced by Check.
type ConsistencyModel uint8

const (
	// ConsistencyLinearizable (default) enforces real-time order: op i precedes op j
	// whenever ReturnSeq(i) < CallSeq(j).
	ConsistencyLinearizable ConsistencyModel = iota
	// ConsistencySequential enforces per-worker program order only: op i precedes op j
	// whenever Worker(i) == Worker(j) and ReturnSeq(i) < CallSeq(j). Cross-worker
	// operations may be reordered freely even when non-overlapping in real time.
	ConsistencySequential
	// ConsistencyCausal enforces per-worker program order plus explicit causal
	// happens-before dependencies declared via Op.Deps, closed transitively.
	ConsistencyCausal
)

func (c ConsistencyModel) String() string {
	switch c {
	case ConsistencyLinearizable:
		return "linearizable"
	case ConsistencySequential:
		return "sequential"
	case ConsistencyCausal:
		return "causal"
	default:
		return fmt.Sprintf("consistency(%d)", c)
	}
}

// Op represents a single concurrent operation execution in a recorded history.
type Op[M any] struct {
	Location   string // Optional diagnostic call site, ignored by the search.
	ID         int
	Worker     int
	CallSeq    int64            // Monotonic logical call timestamp (shared atomic counter).
	ReturnSeq  int64            // Monotonic logical return timestamp (shared atomic counter).
	CallAt     time.Duration    // Optional virtual elapsed timestamp at Call (trace alignment only; never affects verdict).
	ReturnAt   time.Duration    // Optional virtual elapsed timestamp at Return (trace alignment only; never affects verdict).
	Incomplete bool             // True if the operation never returned cleanly (e.g. panicked or indeterminate).
	Deps       []int            // Optional explicit causal predecessor indices into ops (used by ConsistencyCausal).
	Desc       string           // Human-readable description for timeline output.
	Step       func(m *M) error // Reference model transition; nil == legal, error == illegal.
}

// BlockedOp describes an eligible next completed operation whose model Step failed
// at the deepest valid linearization prefix (Result.BestPrefix) during a non-linearizable search.
type BlockedOp struct {
	OpIdx int
	Err   string
}

// Config configures the linearizability/consistency search.
type Config[M any] struct {
	InitModel   M
	CloneModel  func(M) M         // Required: deep-copies model state per search branch.
	EqualModel  func(a, b M) bool // Optional: enables failed-state memoization cache when non-nil.
	HashModel   func(M) uint64    // Optional: bucket hash paired with EqualModel (0 if nil).
	MaxNodes    int               // Maximum search nodes visited (default 200_000).
	Timeout     time.Duration     // Wall-clock search cap (default 5s; <0 disables).
	FinalCheck  func(M) error     // Optional: quiescent final-state validation on complete linearizations.
	Consistency ConsistencyModel  // Optional consistency model (default ConsistencyLinearizable).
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
	Order        []int       // Indices into ops forming a valid linearization (when Linearizable).
	FinalModel   M           // Final model state along Order (when Linearizable).
	BestPrefix   []int       // Valid prefix maximizing completed ops, then total length (when NonLinearizable).
	Blocked      []BlockedOp // Eligible next completed ops rejected at BestPrefix (when NonLinearizable).
	FinalErr     error       // FinalCheck error matching BestPrefix when all completed ops linearized except FinalCheck failed.
	ModelPanic   any         // Non-nil if any model hook panicked (harness error, not SUT bug).
	ModelPanicOp int         // Index into ops that panicked (-1 if non-op hook panicked).
}

// Check determines whether ops satisfies cfg.Consistency (default ConsistencyLinearizable)
// with respect to cfg.InitModel and each op's Step.
func Check[M any](ops []Op[M], cfg Config[M]) Result[M] {
	if cfg.CloneModel == nil {
		panic("linearize.Check: Config.CloneModel must not be nil")
	}
	if cfg.Consistency > ConsistencyCausal {
		return Result[M]{
			Verdict:      Unknown,
			Reason:       fmt.Sprintf("unknown consistency model %d", cfg.Consistency),
			ModelPanicOp: -1,
		}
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
	if cfg.Consistency == ConsistencyCausal {
		for i, op := range ops {
			for _, dep := range op.Deps {
				if dep < 0 || dep >= n {
					return Result[M]{
						Verdict:      Unknown,
						Reason:       fmt.Sprintf("invalid causal dependency %d on op %d (%s): out of range [0, %d)", dep, i, op.Desc, n),
						ModelPanicOp: -1,
					}
				}
				if dep == i {
					return Result[M]{
						Verdict:      Unknown,
						Reason:       fmt.Sprintf("invalid causal dependency on op %d (%s): self-dependency", i, op.Desc),
						ModelPanicOp: -1,
					}
				}
			}
		}
	}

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
				errMsg, errPanicked, errPanicVal := safeErrorString(err)
				if errPanicked {
					return Result[M]{
						Verdict:      Unknown,
						Reason:       fmt.Sprintf("model panic in FinalCheck error.Error: %v", errPanicVal),
						ModelPanic:   errPanicVal,
						ModelPanicOp: -1,
					}
				}
				return Result[M]{
					Verdict:      NonLinearizable,
					Reason:       fmt.Sprintf("final invariant mismatch: %s", errMsg),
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
	// operations (by CallSeq, ID) so valid complete-only linearizations are found quickly
	// and WGL earliest-return pruning works in O(1) scan from the front.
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

	// Precompute precedence bitsets according to cfg.Consistency:
	//   - ConsistencyLinearizable: completed op i precedes j whenever ReturnSeq(i) < CallSeq(j).
	//   - ConsistencySequential: completed op i precedes j whenever Worker(i) == Worker(j) and ReturnSeq(i) < CallSeq(j).
	//   - ConsistencyCausal: per-worker program order plus explicit Op.Deps edges, transitively closed and cycle-checked.
	// Guard both memory (<= 32 MiB) and deadline so huge histories return Unknown cleanly.
	const maxPrecedenceBytes = 32 << 20
	words := (n + 63) / 64
	if int64(n)*int64(words)*8 > maxPrecedenceBytes {
		return Result[M]{
			Verdict:      Unknown,
			Reason:       fmt.Sprintf("history too large for precedence matrix (%d ops exceeds memory cap)", n),
			ModelPanicOp: -1,
		}
	}
	singleWord := words == 1
	sortedCall := make([]int64, n)
	sortedRet := make([]int64, n)
	sortedWorker := make([]int, n)
	origToPos := make([]int, n)
	for pos, idx := range sorted {
		sortedCall[pos] = ops[idx].CallSeq
		sortedRet[pos] = ops[idx].ReturnSeq
		sortedWorker[pos] = ops[idx].Worker
		origToPos[idx] = pos
	}

	var preds0 []uint64
	var preds [][]uint64
	var allCompletedMask, allMask uint64
	if singleWord {
		if numCompleted > 0 {
			allCompletedMask = ^uint64(0) >> uint(64-numCompleted)
		}
		allMask = ^uint64(0) >> uint(64-n)
		preds0 = make([]uint64, n)
	} else {
		flatPreds := make([]uint64, n*words)
		preds = make([][]uint64, n)
		for pos := range n {
			preds[pos] = flatPreds[pos*words : (pos+1)*words]
		}
	}

	if cfg.Consistency == ConsistencyCausal {
		succ := make([][]int, n)
		inDeg := make([]int, n)
		addEdge := func(u, v int) {
			if singleWord {
				bit := uint64(1) << uint(u)
				if (preds0[v] & bit) != 0 {
					return
				}
				preds0[v] |= bit
			} else {
				w, b := u/64, uint64(1)<<uint(u%64)
				if (preds[v][w] & b) != 0 {
					return
				}
				preds[v][w] |= b
			}
			succ[u] = append(succ[u], v)
			inDeg[v]++
		}
		for pos := range n {
			if isTimedOut() {
				return Result[M]{
					Verdict:      Unknown,
					Reason:       fmt.Sprintf("consistency check timed out during precedence matrix construction (%s)", timeout),
					ModelPanicOp: -1,
				}
			}
			callJ := sortedCall[pos]
			workerJ := sortedWorker[pos]
			for p := range numCompleted {
				if p != pos && sortedWorker[p] == workerJ && sortedRet[p] < callJ {
					addEdge(p, pos)
				}
			}
			for _, depOrig := range ops[sorted[pos]].Deps {
				addEdge(origToPos[depOrig], pos)
			}
		}

		// Kahn's topological pass validates acyclicity and computes full transitive closure.
		queue := make([]int, 0, n)
		for pos := range n {
			if inDeg[pos] == 0 {
				queue = append(queue, pos)
			}
		}
		visited := 0
		for head := 0; head < len(queue); head++ {
			if visited&255 == 0 && isTimedOut() {
				return Result[M]{
					Verdict:      Unknown,
					Reason:       fmt.Sprintf("consistency check timed out during causal closure (%s)", timeout),
					ModelPanicOp: -1,
				}
			}
			u := queue[head]
			visited++
			for _, v := range succ[u] {
				if singleWord {
					preds0[v] |= preds0[u] | (uint64(1) << uint(u))
				} else {
					bitsetOr(preds[v], preds[u])
					preds[v][u/64] |= uint64(1) << uint(u%64)
				}
				inDeg[v]--
				if inDeg[v] == 0 {
					queue = append(queue, v)
				}
			}
		}
		if visited < n {
			return Result[M]{
				Verdict:      Unknown,
				Reason:       "causal dependency cycle detected",
				ModelPanicOp: -1,
			}
		}
	} else {
		sameWorkerOnly := cfg.Consistency == ConsistencySequential
		for pos := range n {
			if isTimedOut() {
				return Result[M]{
					Verdict:      Unknown,
					Reason:       fmt.Sprintf("linearizability check timed out during precedence matrix construction (%s)", timeout),
					ModelPanicOp: -1,
				}
			}
			callJ := sortedCall[pos]
			workerJ := sortedWorker[pos]
			if singleWord {
				var mask uint64
				for p := range numCompleted {
					if p != pos && sortedRet[p] < callJ && (!sameWorkerOnly || sortedWorker[p] == workerJ) {
						mask |= uint64(1) << uint(p)
					}
				}
				preds0[pos] = mask
			} else {
				pMask := preds[pos]
				for p := range numCompleted {
					if p != pos && sortedRet[p] < callJ && (!sameWorkerOnly || sortedWorker[p] == workerJ) {
						pMask[p/64] |= uint64(1) << uint(p%64)
					}
				}
			}
		}
	}

	// WGL earliest-return pruning is sound strictly for real-time linearizability.
	useWGLPruning := cfg.Consistency == ConsistencyLinearizable

	var completed0 uint64
	var completed []uint64
	if !singleWord {
		completed = make([]uint64, words)
	}
	order := make([]int, 0, n)

	var cache *stateCache[M]
	if cfg.EqualModel != nil {
		cache = newStateCache(cfg.EqualModel, cfg.HashModel, defaultMaxCacheEntries)
	}

	nodes := 0
	budgetExhausted := false
	timedOut := false
	var (
		modelPanicked   bool
		modelPanicVal   any
		modelPanicOp    = -1
		modelPanicAt    string
		finalModel      M
		bestFinalErr    error
		bestFinalErrMsg string

		bestDoneCompleted = -1
		bestPrefixLen     = -1
		bestPrefix        []int
		bestBlocked       []BlockedOp
	)

	aborted := func() bool {
		return budgetExhausted || timedOut || modelPanicked
	}

	var dfs func(state M, doneCompleted int) bool
	dfs = func(state M, doneCompleted int) bool {
		if nodes&255 == 0 && isTimedOut() {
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
			errMsg, errPanicked, errPanicVal := safeErrorString(err)
			if errPanicked {
				modelPanicked = true
				modelPanicVal = errPanicVal
				modelPanicOp = -1
				modelPanicAt = "FinalCheck error.Error"
				return false
			}
			if doneCompleted > bestDoneCompleted || (doneCompleted == bestDoneCompleted && len(order) > bestPrefixLen) {
				bestDoneCompleted = doneCompleted
				bestPrefixLen = len(order)
				bestPrefix = append(bestPrefix[:0], order...)
				bestBlocked = nil
				bestFinalErr = err
				bestFinalErrMsg = errMsg
			} else if bestFinalErr == nil {
				bestFinalErr = err
				bestFinalErrMsg = errMsg
			}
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

		var (
			cacheKey        uint64
			cacheBucketFull bool
		)
		if cache != nil {
			var hit, panicked bool
			var pval any
			if singleWord {
				hit, cacheKey, cacheBucketFull, panicked, pval = cache.hasSingle(completed0, state)
			} else {
				hit, cacheKey, cacheBucketFull, panicked, pval = cache.has(completed, state)
			}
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

		var localBlocked []BlockedOp

		tryOp := func(pos int) (solved bool, stop bool) {
			idx := sorted[pos]
			next, panicked, pval := runClone(cfg.CloneModel, state)
			if panicked {
				modelPanicked = true
				modelPanicVal = pval
				modelPanicOp = -1
				modelPanicAt = "CloneModel"
				return false, true
			}

			err, panicked, pval := runStep(ops[idx].Step, &next)
			if panicked {
				modelPanicked = true
				modelPanicVal = pval
				modelPanicOp = idx
				modelPanicAt = fmt.Sprintf("op %d Step", idx)
				return false, true
			}
			if nodes&255 == 0 && isTimedOut() {
				timedOut = true
				return false, true
			}
			if err != nil {
				if pos < numCompleted && (doneCompleted > bestDoneCompleted || (doneCompleted == bestDoneCompleted && (len(order) > bestPrefixLen || (len(order) == bestPrefixLen && len(bestBlocked) == 0)))) {
					errMsg, errPanicked, errPanicVal := safeErrorString(err)
					if errPanicked {
						modelPanicked = true
						modelPanicVal = errPanicVal
						modelPanicOp = idx
						modelPanicAt = fmt.Sprintf("op %d Step error.Error", idx)
						return false, true
					}
					localBlocked = append(localBlocked, BlockedOp{OpIdx: idx, Err: errMsg})
				}
				return false, false
			}

			if singleWord {
				completed0 |= uint64(1) << uint(pos)
			} else {
				completed[pos/64] |= uint64(1) << uint(pos%64)
			}
			order = append(order, idx)
			nextDone := doneCompleted
			if pos < numCompleted {
				nextDone++
			}
			if dfs(next, nextDone) {
				return true, true
			}
			order = order[:len(order)-1]
			if singleWord {
				completed0 &^= uint64(1) << uint(pos)
			} else {
				completed[pos/64] &^= uint64(1) << uint(pos%64)
			}

			if aborted() {
				return false, true
			}
			return false, false
		}

		if singleWord {
			// WGL earliest-return bound in O(1): bit pos < numCompleted is sorted by ReturnSeq
			// ascending, so TZCNT on remaining completed ops yields the exact minimum ReturnSeq.
			remComp := allCompletedMask &^ completed0
			var minRet int64
			if useWGLPruning && remComp != 0 {
				minRet = sortedRet[bits.TrailingZeros64(remComp)]
			}
			for rem := allMask &^ completed0; rem != 0; rem &= rem - 1 {
				pos := bits.TrailingZeros64(rem)
				if useWGLPruning && remComp != 0 && sortedCall[pos] > minRet {
					if pos >= numCompleted {
						break
					}
					continue
				}
				if (preds0[pos] &^ completed0) != 0 {
					continue
				}
				solved, stop := tryOp(pos)
				if solved {
					return true
				}
				if stop {
					return false
				}
			}
		} else {
			hasMinRet := false
			var minRet int64
			if useWGLPruning && doneCompleted < numCompleted {
				for p := range numCompleted {
					if (completed[p/64] & (uint64(1) << uint(p%64))) == 0 {
						minRet = sortedRet[p]
						hasMinRet = true
						break
					}
				}
			}
			for pos := range n {
				if (completed[pos/64] & (uint64(1) << uint(pos%64))) != 0 {
					continue
				}
				if useWGLPruning && hasMinRet && sortedCall[pos] > minRet {
					if pos >= numCompleted {
						break
					}
					continue
				}
				if !bitsetSubset(preds[pos], completed) {
					continue
				}
				solved, stop := tryOp(pos)
				if solved {
					return true
				}
				if stop {
					return false
				}
			}
		}

		if !aborted() {
			if doneCompleted > bestDoneCompleted || (doneCompleted == bestDoneCompleted && len(order) > bestPrefixLen) {
				bestDoneCompleted = doneCompleted
				bestPrefixLen = len(order)
				bestPrefix = append(bestPrefix[:0], order...)
				bestBlocked = slices.Clone(localBlocked)
			} else if doneCompleted == bestDoneCompleted && len(order) == bestPrefixLen && len(bestBlocked) == 0 && len(localBlocked) > 0 {
				bestPrefix = append(bestPrefix[:0], order...)
				bestBlocked = slices.Clone(localBlocked)
			}
		}

		// Soundness: only cache states exhaustively proven to have no valid completion.
		// state is uniquely owned by this dfs frame and never mutated after backtracking,
		// so we store it directly using the key already computed by cache.has*.
		if !aborted() && cache != nil && !cache.isFull() && !cacheBucketFull {
			var cp bool
			var cpv any
			if singleWord {
				cp, cpv = cache.addSingleWithKey(cacheKey, completed0, state)
			} else {
				cp, cpv = cache.addWithKey(cacheKey, completed, state)
			}
			if cp {
				modelPanicked = true
				modelPanicVal = cpv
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
	if bestFinalErr != nil {
		return Result[M]{
			Verdict:      NonLinearizable,
			Reason:       fmt.Sprintf("valid linearization exists, but quiescent final invariant failed: %s", bestFinalErrMsg),
			Nodes:        nodes,
			BestPrefix:   bestPrefix,
			Blocked:      bestBlocked,
			FinalErr:     bestFinalErr,
			ModelPanicOp: -1,
		}
	}
	reason := "no valid sequential linearization satisfies real-time order and reference model"
	switch cfg.Consistency {
	case ConsistencySequential:
		reason = "no valid sequential order satisfies per-worker program order and reference model"
	case ConsistencyCausal:
		reason = "no valid causal order satisfies program/causal dependencies and reference model"
	}
	return Result[M]{
		Verdict:      NonLinearizable,
		Reason:       reason,
		Nodes:        nodes,
		BestPrefix:   bestPrefix,
		Blocked:      bestBlocked,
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

func safeErrorString(err error) (msg string, panicked bool, panicVal any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	return err.Error(), false, nil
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

func bitsetOr(dst, src []uint64) {
	for i := range dst {
		dst[i] |= src[i]
	}
}
