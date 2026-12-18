package linearize

import (
	"cmp"
	"slices"
)

type historyStats struct {
	minSeq          int64
	maxSeq          int64
	workers         []int
	maxWorker       int
	completedCount  int
	incompleteCount int
}

func computeHistoryStats[M any](ops []Op[M]) historyStats {
	st := historyStats{maxWorker: -1}
	if len(ops) == 0 {
		return st
	}
	workerSet := make(map[int]struct{})
	for i, op := range ops {
		if op.Incomplete {
			st.incompleteCount++
		} else {
			st.completedCount++
		}
		if i == 0 || op.CallSeq < st.minSeq {
			st.minSeq = op.CallSeq
		}
		end := op.ReturnSeq
		if op.Incomplete || end < op.CallSeq {
			end = op.CallSeq
		}
		if i == 0 || end > st.maxSeq {
			st.maxSeq = end
		}
		if op.Worker > st.maxWorker {
			st.maxWorker = op.Worker
		}
		workerSet[op.Worker] = struct{}{}
	}
	st.workers = make([]int, 0, len(workerSet))
	for w := range workerSet {
		st.workers = append(st.workers, w)
	}
	slices.Sort(st.workers)
	return st
}

// groupOpsByWorker buckets operation indices by worker in O(N) and sorts each worker's
// operations by (CallSeq, ID, slice index) deterministically.
func groupOpsByWorker[M any](ops []Op[M], workers []int) map[int][]int {
	buckets := make(map[int][]int, len(workers))
	for idx, op := range ops {
		buckets[op.Worker] = append(buckets[op.Worker], idx)
	}
	for _, w := range workers {
		wIndices := buckets[w]
		slices.SortFunc(wIndices, func(a, b int) int {
			if c := cmp.Compare(ops[a].CallSeq, ops[b].CallSeq); c != 0 {
				return c
			}
			if c := cmp.Compare(ops[a].ID, ops[b].ID); c != 0 {
				return c
			}
			return cmp.Compare(a, b)
		})
	}
	return buckets
}
