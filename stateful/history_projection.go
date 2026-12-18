package stateful

// projection filters a slice while preserving exact mapping back to original indices.
// When all elements are kept, it reuses src directly with zero extra slice allocations.
type projection[T any] struct {
	values  []T
	indices []int // nil when identity projection (every element kept)
}

func project[T any](src []T, keep func(T) bool) projection[T] {
	for i, v := range src {
		if !keep(v) {
			values := make([]T, 0, len(src)-1)
			indices := make([]int, 0, len(src)-1)
			values = append(values, src[:i]...)
			for j := range i {
				indices = append(indices, j)
			}
			for j := i + 1; j < len(src); j++ {
				if keep(src[j]) {
					values = append(values, src[j])
					indices = append(indices, j)
				}
			}
			return projection[T]{values: values, indices: indices}
		}
	}
	return projection[T]{values: src}
}

func (p projection[T]) Values() []T {
	return p.values
}

func (p projection[T]) Len() int {
	return len(p.values)
}

func (p projection[T]) OriginalIndex(i int) int {
	if p.indices == nil {
		return i
	}
	return p.indices[i]
}

func (p projection[T]) Remap(indices []int) []int {
	if p.indices == nil || len(indices) == 0 {
		return indices
	}
	remapped := make([]int, len(indices))
	for i, fi := range indices {
		remapped[i] = p.indices[fi]
	}
	return remapped
}
