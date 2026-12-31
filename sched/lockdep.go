package sched

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

const (
	maxLockDepHeldDepth        = 64
	maxLockDepEdges            = 4096
	maxLockDepWitnessesPerEdge = 32
)

// LockOrderWarning reports a Goodlock potential lock-order inversion between two
// distinct workers whose held-lock gate sets are disjoint.
type LockOrderWarning struct {
	LockA   string
	LockB   string
	Worker1 string
	Site1   string
	Worker2 string
	Site2   string
}

type heldLock struct {
	lockPtr any
	lockID  string
	write   bool
	pc      uintptr
}

type lockEdgeKey struct {
	from string
	to   string
}

type lockEdgeWitness struct {
	workerPath string
	aWrite     bool
	bWrite     bool
	gates      []string // sorted distinct lock IDs held before A (excluding A and B)
	heldPC     uintptr
	acqPC      uintptr
}

func (w *worker) addHeldLock(lockPtr any, lockID string, write bool, pc uintptr) {
	if lockID == "" {
		return
	}
	w.heldOrder = append(w.heldOrder, heldLock{
		lockPtr: lockPtr,
		lockID:  lockID,
		write:   write,
		pc:      pc,
	})
}

func (w *worker) removeHeldLock(lockPtr any, write bool) {
	for i, h := range slices.Backward(w.heldOrder) {
		if h.lockPtr == lockPtr && h.write == write {
			w.heldOrder = slices.Delete(w.heldOrder, i, i+1)
			return
		}
	}
}

func (w *worker) removeAllHeldLock(lockPtr any, write bool) {
	if len(w.heldOrder) == 0 {
		return
	}
	w.heldOrder = slices.DeleteFunc(w.heldOrder, func(h heldLock) bool {
		return h.lockPtr == lockPtr && h.write == write
	})
}

// recordLockOrderAttemptLocked records Goodlock directed edges (A -> B) for every lock A
// currently held by w when w attempts a blocking Lock/RLock on B (A != B).
func (s *Scheduler) recordLockOrderAttemptLocked(w *worker, lockPtr any, bID string, bWrite bool, acqPC uintptr) {
	if !s.cfg.DetectLockOrder || s.aborted || s.traceFrozen || bID == "" || len(w.heldOrder) == 0 {
		return
	}
	if s.lockEdges == nil {
		s.lockEdges = make(map[lockEdgeKey][]lockEdgeWitness)
	}
	startIdx := 0
	if len(w.heldOrder) > maxLockDepHeldDepth {
		startIdx = len(w.heldOrder) - maxLockDepHeldDepth
	}
	for i := startIdx; i < len(w.heldOrder); i++ {
		a := w.heldOrder[i]
		if a.lockPtr == lockPtr || a.lockID == "" || a.lockID == bID {
			continue
		}
		var gates []string
		for j := range i {
			// Only exclusive write holds serialize two workers and form a mutual-exclusion gate;
			// concurrent RLock holds cannot prevent an AB/BA deadlock.
			if !w.heldOrder[j].write {
				continue
			}
			gid := w.heldOrder[j].lockID
			if gid == "" || gid == a.lockID || gid == bID {
				continue
			}
			gates = append(gates, gid)
		}
		if len(gates) > 1 {
			slices.Sort(gates)
			gates = slices.Compact(gates)
		}
		key := lockEdgeKey{from: a.lockID, to: bID}
		existing, exists := s.lockEdges[key]
		if !exists && len(s.lockEdges) >= maxLockDepEdges {
			continue
		}
		if len(existing) >= maxLockDepWitnessesPerEdge {
			continue
		}
		cand := lockEdgeWitness{
			workerPath: w.pathStr,
			aWrite:     a.write,
			bWrite:     bWrite,
			gates:      gates,
			heldPC:     a.pc,
			acqPC:      acqPC,
		}
		dup := false
		for _, ex := range existing {
			if ex.workerPath == cand.workerPath &&
				ex.aWrite == cand.aWrite &&
				ex.bWrite == cand.bWrite &&
				ex.heldPC == cand.heldPC &&
				ex.acqPC == cand.acqPC &&
				slices.Equal(ex.gates, cand.gates) {
				dup = true
				break
			}
		}
		if !dup {
			s.lockEdges[key] = append(existing, cand)
		}
	}
}

func cloneLockEdgesLocked(edges map[lockEdgeKey][]lockEdgeWitness) map[lockEdgeKey][]lockEdgeWitness {
	if len(edges) == 0 {
		return nil
	}
	out := make(map[lockEdgeKey][]lockEdgeWitness, len(edges))
	for k, ws := range edges {
		copied := make([]lockEdgeWitness, len(ws))
		for i, w := range ws {
			w.gates = slices.Clone(w.gates)
			copied[i] = w
		}
		out[k] = copied
	}
	return out
}

func disjointSortedStrings(a, b []string) bool {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch cmp.Compare(a[i], b[j]) {
		case 0:
			return false
		case -1:
			i++
		default:
			j++
		}
	}
	return true
}

func splitLockID(id string) (prefix string, num int, ok bool) {
	i := 0
	for i < len(id) && (id[i] < '0' || id[i] > '9') {
		i++
	}
	if i == 0 || i == len(id) {
		return "", 0, false
	}
	n, err := strconv.Atoi(id[i:])
	if err != nil {
		return "", 0, false
	}
	return id[:i], n, true
}

func compareLockID(a, b string) int {
	pa, na, oka := splitLockID(a)
	pb, nb, okb := splitLockID(b)
	if oka && okb {
		if c := cmp.Compare(pa, pb); c != 0 {
			return c
		}
		return cmp.Compare(na, nb)
	}
	return cmp.Compare(a, b)
}

func formatLockSiteCached(heldPC, acqPC uintptr, cache map[uintptr]string) string {
	lookup := func(pc uintptr) string {
		if loc, ok := cache[pc]; ok {
			return loc
		}
		loc := symbolizePC(pc)
		if loc == "" {
			loc = "<unknown>"
		}
		cache[pc] = loc
		return loc
	}
	return lookup(heldPC) + " -> " + lookup(acqPC)
}

func compareLockOrderWarning(a, b LockOrderWarning) int {
	if c := cmp.Compare(a.Site1, b.Site1); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Site2, b.Site2); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Worker1, b.Worker1); c != 0 {
		return c
	}
	return cmp.Compare(a.Worker2, b.Worker2)
}

func computeLockOrderWarnings(edges map[lockEdgeKey][]lockEdgeWitness) []LockOrderWarning {
	if len(edges) == 0 {
		return nil
	}
	type pair struct {
		a, b string
	}
	var pairs []pair
	for k := range edges {
		if compareLockID(k.from, k.to) >= 0 {
			continue
		}
		if _, hasRev := edges[lockEdgeKey{from: k.to, to: k.from}]; hasRev {
			pairs = append(pairs, pair{a: k.from, b: k.to})
		}
	}
	if len(pairs) == 0 {
		return nil
	}
	slices.SortFunc(pairs, func(x, y pair) int {
		if c := compareLockID(x.a, y.a); c != 0 {
			return c
		}
		return compareLockID(x.b, y.b)
	})

	symCache := make(map[uintptr]string)
	var warnings []LockOrderWarning
	for _, p := range pairs {
		fwd := edges[lockEdgeKey{from: p.a, to: p.b}]
		rev := edges[lockEdgeKey{from: p.b, to: p.a}]
		var best LockOrderWarning
		found := false
		for _, w1 := range fwd {
			for _, w2 := range rev {
				if w1.workerPath == w2.workerPath {
					continue
				}
				// Suppress ONLY when BOTH sides of an inversion are pure read-read.
				if !w1.aWrite && !w1.bWrite && !w2.aWrite && !w2.bWrite {
					continue
				}
				if !disjointSortedStrings(w1.gates, w2.gates) {
					continue
				}
				cand := LockOrderWarning{
					LockA:   p.a,
					LockB:   p.b,
					Worker1: w1.workerPath,
					Site1:   formatLockSiteCached(w1.heldPC, w1.acqPC, symCache),
					Worker2: w2.workerPath,
					Site2:   formatLockSiteCached(w2.heldPC, w2.acqPC, symCache),
				}
				if !found || compareLockOrderWarning(cand, best) < 0 {
					best = cand
					found = true
				}
			}
		}
		if found {
			warnings = append(warnings, best)
		}
	}
	return warnings
}

func minCanonicalLockOrderSitePair(warnings []LockOrderWarning) string {
	best := ""
	for i, w := range warnings {
		s1, s2 := w.Site1, w.Site2
		if s2 < s1 {
			s1, s2 = s2, s1
		}
		pair := s1 + " | " + s2
		if i == 0 || pair < best {
			best = pair
		}
	}
	return best
}

func formatLockOrderWarnings(warnings []LockOrderWarning) string {
	var b strings.Builder
	fmt.Fprintf(&b, "sched: potential lock-order inversion detected (%d warning(s)):", len(warnings))
	for _, w := range warnings {
		fmt.Fprintf(&b, "\n  %s <-> %s: worker[%s] (%s) vs worker[%s] (%s)",
			w.LockA, w.LockB, w.Worker1, w.Site1, w.Worker2, w.Site2)
	}
	return b.String()
}
