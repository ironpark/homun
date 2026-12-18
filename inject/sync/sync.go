// Package sync is a stdlib-shaped shim used by `homun test -inject=sched` overlays to route
// synchronization primitives (Mutex, RWMutex, WaitGroup, Once, OnceFunc, OnceValue, OnceValues)
// to github.com/ironpark/homun/sched with zero-overhead fallback to Go's stdlib sync outside
// controlled sched.Run bubbles.
//
// Its exported type aliases intentionally match Go's standard sync package names so overlay
// instrumentation requires only a qualifier swap (preserving embedded field names such as
// `struct{ sync.Mutex }` and exact line numbers).
package sync

import "github.com/ironpark/homun/sched"

// Mutex aliases sched.Mutex so embedded `sync.Mutex` fields keep field name `Mutex`.
type Mutex = sched.Mutex

// RWMutex aliases sched.RWMutex so embedded `sync.RWMutex` fields keep field name `RWMutex`.
type RWMutex = sched.RWMutex

// WaitGroup aliases sched.WaitGroup so embedded `sync.WaitGroup` fields keep field name `WaitGroup`.
type WaitGroup = sched.WaitGroup

// Once aliases sched.Once so embedded `sync.Once` fields keep field name `Once`.
type Once = sched.Once

// OnceFunc delegates to sched.OnceFunc.
func OnceFunc(f func()) func() {
	return sched.OnceFunc(f)
}

// OnceValue delegates to sched.OnceValue.
func OnceValue[T any](f func() T) func() T {
	return sched.OnceValue(f)
}

// OnceValues delegates to sched.OnceValues.
func OnceValues[T1, T2 any](f func() (T1, T2)) func() (T1, T2) {
	return sched.OnceValues(f)
}
