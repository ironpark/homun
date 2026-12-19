package chaos

import (
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/stateful"
)

// Stats snapshots fault-injection counters and queue depth observed by a Controller.
type Stats[F comparable] struct {
	// Total is the total number of Next and NextFor calls observed.
	Total int
	// Injected is the number of Next and NextFor calls that returned a non-zero fault.
	Injected int
	// Pending is the number of remaining queued faults across global and per-operation queues.
	Pending int
	// ByFault records the count per returned fault value, including the zero value.
	ByFault map[F]int
}

type faultQueue[F comparable] struct {
	items []F
	head  int
}

func (q *faultQueue[F]) len() int {
	return len(q.items) - q.head
}

func (q *faultQueue[F]) push(faults ...F) {
	if len(faults) == 0 {
		return
	}
	q.items = append(q.items, faults...)
}

func (q *faultQueue[F]) replace(faults ...F) {
	q.head = 0
	if len(faults) == 0 {
		q.items = nil
		return
	}
	q.items = slices.Clone(faults)
}

func (q *faultQueue[F]) clear() {
	q.items = nil
	q.head = 0
}

func (q *faultQueue[F]) pop() (F, bool) {
	var zero F
	if q.head >= len(q.items) {
		return zero, false
	}
	f := q.items[q.head]
	q.items[q.head] = zero
	q.head++
	if q.head >= len(q.items) {
		q.items = nil
		q.head = 0
	} else if q.head > 64 && q.head*2 >= len(q.items) {
		rem := make([]F, len(q.items)-q.head)
		copy(rem, q.items[q.head:])
		q.items = rem
		q.head = 0
	}
	return f, true
}

// Controller manages mutex-guarded FIFO global and per-operation fault schedules for
// custom user interfaces (such as gRPC clients, caches, queues, or storage wrappers).
//
// Define fault type F so its zero value represents "no fault"; Choice-Tape shortlex
// shrinking naturally eliminates unneeded faults toward zero.
//
// The zero value of Controller[F] is ready to use. Controller never holds a *homun.Source
// and is safe for concurrent use across goroutines and homun.WithWorkers(n > 1).
type Controller[F comparable] struct {
	mu       sync.Mutex
	global   faultQueue[F]
	opQueues map[string]*faultQueue[F]
	total    int
	injected int
	byFault  map[F]int
}

// NewController creates a new Controller pre-populated with schedule in its global FIFO queue.
func NewController[F comparable](schedule ...F) *Controller[F] {
	c := &Controller[F]{
		byFault: make(map[F]int),
	}
	if len(schedule) > 0 {
		c.global.replace(schedule...)
	}
	return c
}

// Arm appends faults to the end of the global FIFO queue.
func (c *Controller[F]) Arm(faults ...F) {
	if len(faults) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.global.push(faults...)
}

// ArmFor appends faults to op's dedicated FIFO queue.
// If op is empty, ArmFor delegates to Arm.
func (c *Controller[F]) ArmFor(op string, faults ...F) {
	if op == "" {
		c.Arm(faults...)
		return
	}
	if len(faults) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.opQueues == nil {
		c.opQueues = make(map[string]*faultQueue[F])
	}
	q := c.opQueues[op]
	if q == nil {
		q = &faultQueue[F]{}
		c.opQueues[op] = q
	}
	q.push(faults...)
}

// SetSchedule replaces the global FIFO queue with a defensive copy of faults.
// Per-operation queues and Stats counters are preserved.
func (c *Controller[F]) SetSchedule(faults ...F) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.global.replace(faults...)
}

// Clear removes all pending faults from both global and per-operation queues
// without resetting Stats.
func (c *Controller[F]) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.global.clear()
	c.opQueues = nil
}

// Next pops and returns the next fault from the global FIFO queue, or the zero value
// of F if the queue is empty. It updates Total, Injected (when non-zero), and ByFault.
func (c *Controller[F]) Next() F {
	c.mu.Lock()
	defer c.mu.Unlock()
	f, _ := c.global.pop()
	return c.recordLocked(f)
}

// NextFor pops and returns the next fault for op. If op is non-empty and op's dedicated
// queue is non-empty, it pops from op's queue; otherwise it falls back to the global FIFO
// queue (or returns the zero value of F if both are empty). It updates Total, Injected
// (when non-zero), and ByFault.
func (c *Controller[F]) NextFor(op string) F {
	c.mu.Lock()
	defer c.mu.Unlock()
	if op != "" {
		if q, ok := c.opQueues[op]; ok {
			if f, popped := q.pop(); popped {
				if q.len() == 0 {
					delete(c.opQueues, op)
				}
				return c.recordLocked(f)
			}
		}
	}
	f, _ := c.global.pop()
	return c.recordLocked(f)
}

func (c *Controller[F]) recordLocked(f F) F {
	var zero F
	c.total++
	if f != zero {
		c.injected++
	}
	if c.byFault == nil {
		c.byFault = make(map[F]int)
	}
	c.byFault[f]++
	return f
}

// Stats returns a thread-safe snapshot of fault-injection counters and pending queue depth.
func (c *Controller[F]) Stats() Stats[F] {
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := c.global.len()
	for _, q := range c.opQueues {
		pending += q.len()
	}
	byFault := make(map[F]int, len(c.byFault))
	maps.Copy(byFault, c.byFault)
	return Stats[F]{
		Total:    c.total,
		Injected: c.injected,
		Pending:  pending,
		ByFault:  byFault,
	}
}

// FaultAction builds a stateful.ActionSpec that draws a fault from faultGen and arms it
// onto the SUT's *Controller[F] via Arm. If getCtrl(sut) returns nil, the action is a no-op
// returning "no-controller".
//
// name defaults to "chaos:Fault" when empty; weight defaults to 1 when 0.
// FaultAction panics if getCtrl is nil, faultGen is zero, or weight is negative.
//
// It is safe for sequential stateful.Run, concurrent stateful.RunParallel, and
// homun.WithWorkers(n > 1) because Controller is mutex-guarded and never holds *homun.Source.
func FaultAction[S any, M any, F comparable](
	name string,
	weight int,
	getCtrl func(S) *Controller[F],
	faultGen homun.Gen[F],
) stateful.ActionSpec[S, M] {
	if getCtrl == nil {
		panic("chaos.FaultAction: getCtrl must not be nil")
	}
	if faultGen.IsZero() {
		panic("chaos.FaultAction: faultGen must not be zero")
	}
	if weight < 0 {
		panic(fmt.Sprintf("chaos.FaultAction: weight must not be negative (%d)", weight))
	}
	if name == "" {
		name = "chaos:Fault"
	}
	if weight == 0 {
		weight = 1
	}
	return stateful.StaticRule(
		name,
		weight,
		faultGen,
		func(sut S, fault F) string {
			ctrl := getCtrl(sut)
			if ctrl == nil {
				return "no-controller"
			}
			ctrl.Arm(fault)
			return fmt.Sprintf("%v", fault)
		},
		func(_ *M, _ F, _ string) error { return nil },
		stateful.RuleOpts[M, F]{
			Format: func(fault F) string {
				return fmt.Sprintf("%s(%v)", name, fault)
			},
		},
	)
}
