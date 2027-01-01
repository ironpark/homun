package stateful

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/linearize"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/tracesite"
)

const defaultHistoryMaxNodes = 200_000

// ConsistencyModel selects the consistency semantics checked by History and RunParallel.
type ConsistencyModel uint8

const (
	// ConsistencyLinearizable (default) enforces real-time linearizability.
	ConsistencyLinearizable ConsistencyModel = iota
	// ConsistencySequential enforces per-worker program order while allowing cross-worker reordering.
	ConsistencySequential
	// ConsistencyCausal enforces per-worker program order plus explicit causal happens-before dependencies.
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

func (c ConsistencyModel) toLinearize() linearize.ConsistencyModel {
	switch c {
	case ConsistencyLinearizable:
		return linearize.ConsistencyLinearizable
	case ConsistencySequential:
		return linearize.ConsistencySequential
	case ConsistencyCausal:
		return linearize.ConsistencyCausal
	default:
		return linearize.ConsistencyModel(c)
	}
}

func (c ConsistencyModel) violationLabel() string {
	switch c {
	case ConsistencySequential:
		return "sequential consistency"
	case ConsistencyCausal:
		return "causal consistency"
	default:
		return "linearizability"
	}
}

// OpID identifies an operation recorded in a History.
type OpID int

// HistoryVerdict reports the outcome of a History linearizability check.
type HistoryVerdict uint8

const (
	// VerdictLinearizable means at least one valid sequential linearization exists.
	VerdictLinearizable HistoryVerdict = iota
	// VerdictNonLinearizable means the search exhaustively proved no valid linearization exists.
	VerdictNonLinearizable
	// VerdictUnknown means the deterministic MaxNodes budget was exhausted or a model hook panicked.
	VerdictUnknown
)

func (v HistoryVerdict) String() string {
	switch v {
	case VerdictLinearizable:
		return "linearizable"
	case VerdictNonLinearizable:
		return "non-linearizable"
	case VerdictUnknown:
		return "unknown"
	default:
		return fmt.Sprintf("verdict(%d)", v)
	}
}

// HistoryResult holds non-fatal diagnostics returned by History.Verify.
type HistoryResult struct {
	Verdict    HistoryVerdict
	Reason     string
	Nodes      int
	Timeline   string
	ModelPanic any
}

// HistoryConfig configures a deterministic linearizability History recorder.
//
// History reuses the same Model type and Observation/Step semantics as stateful.RunParallel,
// enabling single-driver DST simulations (sim.Network + sim.Disk inside homun.SyncTest) to
// verify overlapping async and indeterminate client operations deterministically without
// wall-clock timeout nondeterminism.
type HistoryConfig[M any] struct {
	InitModel  M
	CloneModel func(M) M         // Required: deep-copies model state per search branch.
	EqualModel func(a, b M) bool // Optional (recommended): enables failed-state memoization cache.
	HashModel  func(M) uint64    // Optional: bucket hash paired with EqualModel.
	// MaxNodes caps the deterministic backtracking search budget (default 200_000; <0 panics).
	// Wall-clock timeouts are intentionally disabled so shrinking and homun.Replay stay 100% deterministic.
	MaxNodes int
	// Now optionally supplies the simulation's virtual elapsed timestamp (e.g. net.Elapsed)
	// for cross-linking in homun ui traces. Logical CallSeq/ReturnSeq strictly govern
	// linearizability ordering; Now never affects the verdict and is never called lazily after
	// bubble teardown.
	Now func() time.Duration
	// Consistency selects the consistency model verified by History (default ConsistencyLinearizable).
	Consistency ConsistencyModel
}

type historyEntry[M any] struct {
	op       linearize.Op[M]
	returned bool
}

// History records overlapping async and indeterminate operations on a single DST driver
// goroutine and verifies linearizability via internal/linearize.
//
// Concurrency contract:
//   - All History methods must be invoked sequentially on the single DST driver goroutine
//     (e.g. inside action Invoke, sim.Config.Deliver, or Config.Final after Settle).
//   - Concurrent or re-entrant calls panic cleanly via an atomic driver guard so scheduler
//     nondeterminism never silently leaks into CallSeq/ReturnSeq.
//   - In sequential stateful.Run, do NOT return stateful.ObserveIndeterminate directly from
//     Action.Invoke (which discards the iteration); instead record ambiguous outcomes in
//     History via Call/Return/Record and return a normal Observe to the sequential driver.
type History[M any] struct {
	traceSites  tracesite.Recorder
	initModel   M
	cloneModel  func(M) M
	equalModel  func(a, b M) bool
	hashModel   func(M) uint64
	maxNodes    int
	now         func() time.Duration
	consistency ConsistencyModel

	inDriver atomic.Bool
	mu       sync.Mutex

	seq         int64
	gen         uint64
	idBase      int
	ops         []historyEntry[M]
	horizon     time.Duration
	title       string
	attachedT   *homun.T
	attachedBox *historyTraceBox[M]

	hasChecked    bool
	checkedGen    uint64
	cachedOps     []linearize.Op[M]
	cachedRes     linearize.Result[M]
	cachedHorizon time.Duration
}

// NewHistory creates a fresh History recorder. Panics if CloneModel is nil or MaxNodes < 0.
func NewHistory[M any](cfg HistoryConfig[M]) *History[M] {
	if cfg.CloneModel == nil {
		panic("stateful.NewHistory: HistoryConfig.CloneModel must not be nil")
	}
	if cfg.MaxNodes < 0 {
		panic("stateful.NewHistory: HistoryConfig.MaxNodes must not be negative")
	}
	if cfg.Consistency > ConsistencyCausal {
		panic(fmt.Sprintf("stateful.NewHistory: unknown ConsistencyModel %d", cfg.Consistency))
	}
	maxNodes := cfg.MaxNodes
	if maxNodes == 0 {
		maxNodes = defaultHistoryMaxNodes
	}
	return &History[M]{
		traceSites:  tracesite.New(),
		initModel:   cfg.CloneModel(cfg.InitModel),
		cloneModel:  cfg.CloneModel,
		equalModel:  cfg.EqualModel,
		hashModel:   cfg.HashModel,
		maxNodes:    maxNodes,
		now:         cfg.Now,
		consistency: cfg.Consistency,
	}
}

func (h *History[M]) enterDriver(op string) func() {
	if !h.inDriver.CompareAndSwap(false, true) {
		panic(fmt.Sprintf("stateful.History.%s: concurrent or re-entrant call detected (record History only on the single DST driver goroutine)", op))
	}
	return func() {
		h.inDriver.Store(false)
	}
}

func (h *History[M]) sampleNow() time.Duration {
	if h.now == nil {
		return 0
	}
	at := h.now()
	if at > h.horizon {
		h.horizon = at
	}
	return at
}

// Len returns the total number of operations currently recorded (completed + in-flight).
func (h *History[M]) Len() int {
	defer h.enterDriver("Len")()
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.ops)
}

func (h *History[M]) resolveDepsLocked(method string, deps []OpID) []int {
	if len(deps) == 0 {
		return nil
	}
	out := make([]int, 0, len(deps))
	for _, dep := range deps {
		idx := int(dep) - h.idBase
		if dep < 0 || idx < 0 || idx >= len(h.ops) {
			panic(fmt.Sprintf("stateful.History.%s: invalid or stale dependency OpID %d", method, dep))
		}
		if !slices.Contains(out, idx) {
			out = append(out, idx)
		}
	}
	return out
}

// Call records the start of an asynchronous operation on virtual client (use dense IDs 0..N-1).
//
// The operation starts in-flight (Incomplete = true). If it never receives a Return call:
//   - When ifLost != nil (e.g. a write whose ACK may have been dropped), the linearizer explores
//     both branches: either ifLost took effect at some point after Call, or it never took effect.
//   - When ifLost == nil (e.g. a read-only call whose reply was lost), the unresolved operation
//     is omitted from linearizability search (keeping traces intact with remapped indices).
func (h *History[M]) Call(client int, desc string, ifLost func(*M) error) OpID {
	return h.callWithDeps("Call", client, desc, ifLost, nil)
}

// CallWithDeps behaves like Call while attaching explicit causal predecessor operations
// enforced when HistoryConfig.Consistency is ConsistencyCausal.
func (h *History[M]) CallWithDeps(client int, desc string, ifLost func(*M) error, deps ...OpID) OpID {
	return h.callWithDeps("CallWithDeps", client, desc, ifLost, deps)
}

func (h *History[M]) callWithDeps(method string, client int, desc string, ifLost func(*M) error, deps []OpID) OpID {
	if client < 0 {
		panic(fmt.Sprintf("stateful.History.%s: client must not be negative", method))
	}
	defer h.enterDriver(method)()
	h.mu.Lock()
	defer h.mu.Unlock()

	depIndices := h.resolveDepsLocked(method, deps)
	h.seq++
	callSeq := h.seq
	at := h.sampleNow()
	id := OpID(h.idBase + len(h.ops))
	h.ops = append(h.ops, historyEntry[M]{
		op: linearize.Op[M]{
			Location:   h.traceSites.Location(),
			ID:         int(id),
			Worker:     client,
			CallSeq:    callSeq,
			CallAt:     at,
			Incomplete: true,
			Deps:       depIndices,
			Desc:       desc,
			Step:       ifLost,
		},
	})
	h.gen++
	h.hasChecked = false
	return id
}

// Return completes a previously started Call with obs.
//
// Pass Observe(desc, nil) for operations proven not to have taken effect (e.g. ErrNotLeader or
// ErrReadOnly). Pass ObserveIndeterminate(desc, step) to mark an operation whose outcome remains
// ambiguous after returning (e.g. RPC timeout); it stays Incomplete with step.
func (h *History[M]) Return(id OpID, obs Observation[M]) {
	if obs == nil {
		panic("stateful.History.Return: obs must not be nil")
	}
	defer h.enterDriver("Return")()

	if id < 0 {
		panic(fmt.Sprintf("stateful.History.Return: invalid or stale OpID %d", id))
	}
	// Evaluate obs.String() before mutating h.seq or ent so a panicking String() leaves History intact.
	obsStr := obs.String()
	isIndet := false
	if ic, ok := obs.(indeterminateChecker); ok {
		isIndet = ic.isIndeterminate()
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	idx := int(id) - h.idBase
	if idx < 0 || idx >= len(h.ops) {
		panic(fmt.Sprintf("stateful.History.Return: invalid or stale OpID %d", id))
	}
	ent := &h.ops[idx]
	if ent.returned {
		panic(fmt.Sprintf("stateful.History.Return: OpID %d already returned", id))
	}

	h.seq++
	retSeq := h.seq
	at := h.sampleNow()
	ent.returned = true
	ent.op.ReturnSeq = retSeq
	ent.op.ReturnAt = at
	ent.op.Desc = formatStep(ent.op.Desc, obsStr)
	ent.op.Step = obs.Step
	ent.op.Incomplete = isIndet
	h.gen++
	h.hasChecked = false
}

// Record records a synchronous operation (Call + Return) on virtual client.
// Passing ObserveIndeterminate records an ambiguous synchronous operation (e.g. a disk write
// interrupted by ErrPowerLoss) that stays Incomplete with obs.Step.
func (h *History[M]) Record(client int, obs Observation[M]) OpID {
	return h.recordWithDeps("Record", client, obs, nil)
}

// RecordWithDeps behaves like Record while attaching explicit causal predecessor operations
// enforced when HistoryConfig.Consistency is ConsistencyCausal.
func (h *History[M]) RecordWithDeps(client int, obs Observation[M], deps ...OpID) OpID {
	return h.recordWithDeps("RecordWithDeps", client, obs, deps)
}

func (h *History[M]) recordWithDeps(method string, client int, obs Observation[M], deps []OpID) OpID {
	if client < 0 {
		panic(fmt.Sprintf("stateful.History.%s: client must not be negative", method))
	}
	if obs == nil {
		panic(fmt.Sprintf("stateful.History.%s: obs must not be nil", method))
	}
	defer h.enterDriver(method)()

	obsStr := obs.String()
	isIndet := false
	if ic, ok := obs.(indeterminateChecker); ok {
		isIndet = ic.isIndeterminate()
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	depIndices := h.resolveDepsLocked(method, deps)
	h.seq++
	callSeq := h.seq
	at := h.sampleNow()
	retSeq := callSeq
	if !isIndet {
		h.seq++
		retSeq = h.seq
	}
	id := OpID(h.idBase + len(h.ops))
	h.ops = append(h.ops, historyEntry[M]{
		op: linearize.Op[M]{
			Location:   h.traceSites.Location(),
			ID:         int(id),
			Worker:     client,
			CallSeq:    callSeq,
			ReturnSeq:  retSeq,
			CallAt:     at,
			ReturnAt:   at,
			Incomplete: isIndet,
			Deps:       depIndices,
			Desc:       obsStr,
			Step:       obs.Step,
		},
		returned: true,
	})
	h.gen++
	h.hasChecked = false
	return id
}

func (h *History[M]) verifyLocked(final func(M) error, wantTimeline bool) ([]linearize.Op[M], linearize.Result[M], string, time.Duration) {
	horizon := max(h.sampleNow(), h.horizon)

	fullOps := make([]linearize.Op[M], len(h.ops))
	for i, ent := range h.ops {
		fullOps[i] = ent.op
	}
	// Omit unresolved read-only calls (Incomplete && Step == nil) from linearize.Check
	// so lost reads never poison the search with Unknown, while keeping them in fullOps
	// for complete timeline/UI diagnostics (zero extra allocs when none are omitted).
	proj := project(fullOps, func(op linearize.Op[M]) bool {
		return !(op.Incomplete && op.Step == nil)
	})
	checkOps := proj.Values()
	if proj.indices != nil && h.consistency == ConsistencyCausal {
		origToProj := make([]int, len(fullOps))
		for i := range origToProj {
			origToProj[i] = -1
		}
		for projIdx, origIdx := range proj.indices {
			origToProj[origIdx] = projIdx
		}
		needsRemap := false
		for _, op := range checkOps {
			if len(op.Deps) > 0 {
				needsRemap = true
				break
			}
		}
		if needsRemap {
			remappedOps := slices.Clone(checkOps)
			// Remap Deps from fullOps indices to projected indices, transitively bridging
			// through any omitted read-only operations so causal order is preserved.
			for i := range remappedOps {
				if len(remappedOps[i].Deps) == 0 {
					continue
				}
				var newDeps []int
				visited := make(map[int]bool)
				var walkDeps func(origDeps []int)
				walkDeps = func(origDeps []int) {
					for _, d := range origDeps {
						if d < 0 || d >= len(fullOps) || visited[d] {
							continue
						}
						visited[d] = true
						if pIdx := origToProj[d]; pIdx >= 0 {
							if pIdx != i && !slices.Contains(newDeps, pIdx) {
								newDeps = append(newDeps, pIdx)
							}
						} else {
							walkDeps(fullOps[d].Deps)
						}
					}
				}
				walkDeps(remappedOps[i].Deps)
				remappedOps[i].Deps = newDeps
			}
			checkOps = remappedOps
		}
	}

	res := linearize.Check(checkOps, linearize.Config[M]{
		InitModel:   h.initModel,
		CloneModel:  h.cloneModel,
		EqualModel:  h.equalModel,
		HashModel:   h.hashModel,
		MaxNodes:    h.maxNodes,
		Timeout:     -1, // Strictly deterministic MaxNodes budget; never wall-clock.
		FinalCheck:  final,
		Consistency: h.consistency.toLinearize(),
	})

	// Remap all diagnostic indices from filtered ops back to fullOps.
	res.Order = proj.Remap(res.Order)
	res.BestPrefix = proj.Remap(res.BestPrefix)
	if len(res.Blocked) > 0 && proj.indices != nil {
		remapped := make([]linearize.BlockedOp, len(res.Blocked))
		for i, b := range res.Blocked {
			remapped[i] = linearize.BlockedOp{OpIdx: proj.OriginalIndex(b.OpIdx), Err: b.Err}
		}
		res.Blocked = remapped
	}
	if res.ModelPanicOp >= 0 && res.ModelPanicOp < proj.Len() {
		origIdx := res.ModelPanicOp
		res.ModelPanicOp = proj.OriginalIndex(origIdx)
		if res.ModelPanic != nil {
			where := "Step"
			if strings.HasPrefix(res.Reason, fmt.Sprintf("model panic in op %d Step error.Error:", origIdx)) {
				where = "Step error.Error"
			}
			res.Reason = fmt.Sprintf("model panic in op %d (%s) %s: %v",
				res.ModelPanicOp, fullOps[res.ModelPanicOp].Desc, where, res.ModelPanic)
		}
	}

	var timeline string
	if wantTimeline || res.Verdict == linearize.NonLinearizable {
		timeline = linearize.FormatTimelineWithResult(fullOps, res)
	}

	h.hasChecked = true
	h.checkedGen = h.gen
	h.cachedOps = fullOps
	h.cachedRes = res
	h.cachedHorizon = horizon

	return fullOps, res, timeline, horizon
}

func mapVerdict(v linearize.Verdict) HistoryVerdict {
	switch v {
	case linearize.Linearizable:
		return VerdictLinearizable
	case linearize.NonLinearizable:
		return VerdictNonLinearizable
	default:
		return VerdictUnknown
	}
}

// Verify runs deterministic linearizability verification without failing a *homun.T.
// Optional final validates the quiescent final model state along candidate linearizations
// (must be a pure predicate over a frozen snapshot; it may run multiple times during DFS).
func (h *History[M]) Verify(final func(M) error) HistoryResult {
	defer h.enterDriver("Verify")()
	h.mu.Lock()
	_, res, timeline, _ := h.verifyLocked(final, true)
	h.mu.Unlock()
	return HistoryResult{
		Verdict:    mapVerdict(res.Verdict),
		Reason:     res.Reason,
		Nodes:      res.Nodes,
		Timeline:   timeline,
		ModelPanic: res.ModelPanic,
	}
}

func (h *History[M]) attachFrozenTrace(t *homun.T, title string, ops []linearize.Op[M], checked bool, res linearize.Result[M], hasClock bool, horizon time.Duration) {
	if t == nil {
		return
	}
	opts := linearize.TraceJSONOptions{}
	if hasClock {
		opts.Clock = "virtual"
		opts.Horizon = horizon
	}
	if tape.AttachHTMLTimelineWithPriority != nil {
		tape.AttachHTMLTimelineWithPriority(t, 20, func(propTitle, _, _ string) string {
			effective := title
			if effective == "" {
				effective = propTitle
			}
			return linearize.FormatHTMLTimeline(effective, nil, ops, checked, res)
		})
	} else {
		t.AttachHTMLTimeline(func(propTitle string) string {
			effective := title
			if effective == "" {
				effective = propTitle
			}
			return linearize.FormatHTMLTimeline(effective, nil, ops, checked, res)
		})
	}
	renderJSON := func(propTitle, replayToken, failure string) ([]byte, error) {
		effective := title
		if effective == "" {
			effective = propTitle
		}
		return linearize.MarshalTraceJSONWithOptions(effective, replayToken, failure, ops, checked, res, opts)
	}
	if tape.AttachTraceSection != nil {
		tape.AttachTraceSection(t, "linearize", renderJSON)
	} else {
		t.AttachTraceJSON(renderJSON)
	}
}

type historyTraceBox[M any] struct {
	mu       sync.Mutex
	title    string
	frozen   bool
	ops      []linearize.Op[M]
	checked  bool
	res      linearize.Result[M]
	hasClock bool
	horizon  time.Duration
}

func (b *historyTraceBox[M]) freezeFrom(h *History[M]) {
	ops, checked, res, hasClock, horizon := h.snapshotForTrace()
	b.mu.Lock()
	b.frozen = true
	b.ops = ops
	b.checked = checked
	b.res = res
	b.hasClock = hasClock
	b.horizon = horizon
	b.mu.Unlock()
}

func (b *historyTraceBox[M]) read(h *History[M]) (string, []linearize.Op[M], bool, linearize.Result[M], bool, time.Duration) {
	b.mu.Lock()
	if b.frozen {
		title, ops, checked, res, hasClock, horizon := b.title, b.ops, b.checked, b.res, b.hasClock, b.horizon
		b.mu.Unlock()
		return title, ops, checked, res, hasClock, horizon
	}
	title := b.title
	b.mu.Unlock()
	ops, checked, res, hasClock, horizon := h.snapshotForTrace()
	return title, ops, checked, res, hasClock, horizon
}

func (h *History[M]) snapshotForTrace() ([]linearize.Op[M], bool, linearize.Result[M], bool, time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hasChecked && h.checkedGen == h.gen {
		return h.cachedOps, true, h.cachedRes, h.now != nil, h.cachedHorizon
	}
	ops := make([]linearize.Op[M], len(h.ops))
	for i, ent := range h.ops {
		ops[i] = ent.op
	}
	return ops, false, linearize.Result[M]{}, h.now != nil, h.horizon
}

// AttachTrace registers lazy HTML (HOMUN_HTML_TIMELINE) and JSON (HOMUN_TRACE_JSON) trace
// exporters on t for this History. Call AttachTrace once (e.g. in AfterStep) so failures
// before Check still include the recorded operation history in homun ui bundles.
// On failing iterations, a t.Cleanup hook freezes the history snapshot before CloseSUT or
// subsequent shrink probes can Reset/mutate History; passing iterations incur zero copy cost.
// The lazy exporter reads only cached/recorded state and never invokes Verify, Step, or Now.
func (h *History[M]) AttachTrace(t *homun.T, title string) {
	if t == nil || h == nil {
		return
	}
	defer h.enterDriver("AttachTrace")()

	h.mu.Lock()
	if title != "" {
		h.title = title
	}
	effectiveTitle := h.title
	if h.attachedT == t && h.attachedBox != nil {
		box := h.attachedBox
		h.mu.Unlock()
		box.mu.Lock()
		if effectiveTitle != "" {
			box.title = effectiveTitle
		}
		box.mu.Unlock()
		return
	}
	box := &historyTraceBox[M]{title: effectiveTitle}
	h.attachedT = t
	h.attachedBox = box
	h.mu.Unlock()

	t.Cleanup(func() {
		if t.Failed() {
			box.freezeFrom(h)
		}
	})

	if tape.AttachHTMLTimelineWithPriority != nil {
		tape.AttachHTMLTimelineWithPriority(t, 20, func(propTitle, _, _ string) string {
			boxTitle, ops, checked, res, _, _ := box.read(h)
			effective := boxTitle
			if effective == "" {
				effective = propTitle
			}
			return linearize.FormatHTMLTimeline(effective, nil, ops, checked, res)
		})
	}
	renderJSON := func(propTitle, replayToken, failure string) ([]byte, error) {
		boxTitle, ops, checked, res, hasClock, horizon := box.read(h)
		effective := boxTitle
		if effective == "" {
			effective = propTitle
		}
		opts := linearize.TraceJSONOptions{}
		if hasClock {
			opts.Clock = "virtual"
			opts.Horizon = horizon
		}
		return linearize.MarshalTraceJSONWithOptions(effective, replayToken, failure, ops, checked, res, opts)
	}
	if tape.AttachTraceSection != nil {
		tape.AttachTraceSection(t, "linearize", renderJSON)
	} else {
		t.AttachTraceJSON(renderJSON)
	}
}

// Check verifies linearizability against t and automatically attaches the linearize trace section
// (which composes cleanly into a homun.trace.v1 kind="bundle" when sim.Network or sim.Disk traces
// are also attached).
//
// Outcome handling:
//   - Linearizable: keeps trace attachment live for subsequent operations and returns cleanly.
//   - NonLinearizable: freezes the failing snapshot, sets FailureID from final's
//     homun.WithFailureID error if present (otherwise "stateful:history:non_linearizable"),
//     and fails t with the annotated BestPrefix/Blocked ASCII timeline.
//   - Model panic: freezes the failing snapshot, sets FailureID("stateful:history:model_panic"),
//     and fails t as a harness error.
//   - Budget exhausted (Unknown): discards the iteration via t.Assume(false) so shrinking never
//     swaps a linearizability violation for a budget exhaustion.
func (h *History[M]) Check(t *homun.T, final func(M) error) {
	t.Helper()
	var (
		fullOps  []linearize.Op[M]
		res      linearize.Result[M]
		timeline string
		horizon  time.Duration
		hasClock bool
		title    string
	)
	func() {
		defer h.enterDriver("Check")()
		h.mu.Lock()
		fullOps, res, timeline, horizon = h.verifyLocked(final, false)
		hasClock = h.now != nil
		title = h.title
		h.mu.Unlock()
	}()

	switch res.Verdict {
	case linearize.Linearizable:
		// Keep trace attachment live (do not freeze mid-run checkpoints so later ops remain visible).
		h.AttachTrace(t, title)
		return
	case linearize.Unknown:
		if res.ModelPanic != nil {
			h.attachFrozenTrace(t, title, fullOps, true, res, hasClock, horizon)
			t.FailureID("stateful:history:model_panic")
			t.Fatalf("stateful history model/harness panic: %s", res.Reason)
			return
		}
		t.Assume(false)
	case linearize.NonLinearizable:
		h.attachFrozenTrace(t, title, fullOps, true, res, hasClock, horizon)
		if id, ok := homun.FailureIDOf(res.FinalErr); ok {
			t.FailureID(id)
		} else if h.consistency == ConsistencyLinearizable {
			t.FailureID("stateful:history:non_linearizable")
		} else {
			t.FailureID("stateful:history:non_" + h.consistency.String())
		}
		t.Fatalf("stateful history %s violation (%s, nodes=%d):\n%s",
			h.consistency.violationLabel(), res.Reason, res.Nodes, timeline)
	}
}

// FormatTimeline renders the ASCII timeline of currently recorded operations, annotated with
// BestPrefix and Blocked diagnostics if Verify/Check was called after the latest mutation.
func (h *History[M]) FormatTimeline() string {
	defer h.enterDriver("FormatTimeline")()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.hasChecked && h.checkedGen == h.gen {
		return linearize.FormatTimelineWithResult(h.cachedOps, h.cachedRes)
	}
	ops := make([]linearize.Op[M], len(h.ops))
	for i, ent := range h.ops {
		ops[i] = ent.op
	}
	return linearize.FormatTimeline(ops)
}

// MarshalTraceJSON encodes the current History (and cached check verdict if up-to-date)
// into homun.trace.v1 JSON.
func (h *History[M]) MarshalTraceJSON(title, replayToken, failure string) ([]byte, error) {
	defer h.enterDriver("MarshalTraceJSON")()
	h.mu.Lock()
	defer h.mu.Unlock()
	opts := linearize.TraceJSONOptions{}
	if h.now != nil {
		opts.Clock = "virtual"
		opts.Horizon = h.horizon
	}
	if h.hasChecked && h.checkedGen == h.gen {
		opts.Horizon = h.cachedHorizon
		return linearize.MarshalTraceJSONWithOptions(title, replayToken, failure, h.cachedOps, true, h.cachedRes, opts)
	}
	ops := make([]linearize.Op[M], len(h.ops))
	for i, ent := range h.ops {
		ops[i] = ent.op
	}
	return linearize.MarshalTraceJSONWithOptions(title, replayToken, failure, ops, false, linearize.Result[M]{}, opts)
}

// Reset clears all recorded operations and cached check state while preserving configuration.
// OpIDs continue monotonically across Reset so stale handles from prior generations are rejected.
func (h *History[M]) Reset() {
	defer h.enterDriver("Reset")()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.idBase += len(h.ops)
	h.seq = 0
	h.gen++
	h.ops = nil
	h.horizon = 0
	h.hasChecked = false
	h.cachedOps = nil
	h.cachedRes = linearize.Result[M]{}
	h.cachedHorizon = 0
	h.attachedT = nil
	h.attachedBox = nil
}
