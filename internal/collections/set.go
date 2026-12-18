package collections

// Set is a minimal generic set backed by a Go map.
type Set[T comparable] map[T]struct{}

// NewSet allocates a Set with optional initial capacity hint.
func NewSet[T comparable](capHint int) Set[T] {
	if capHint > 0 {
		return make(Set[T], capHint)
	}
	return make(Set[T])
}

// Add inserts v into s, returning true if v was not already present.
func (s Set[T]) Add(v T) bool {
	if _, exists := s[v]; exists {
		return false
	}
	s[v] = struct{}{}
	return true
}

// Has reports whether v is in s.
func (s Set[T]) Has(v T) bool {
	_, ok := s[v]
	return ok
}

// Delete removes v from s.
func (s Set[T]) Delete(v T) {
	delete(s, v)
}

// Len returns the number of elements in s.
func (s Set[T]) Len() int {
	return len(s)
}
