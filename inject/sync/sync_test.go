package sync_test

import (
	"context"
	stdsync "sync"
	"testing"

	"github.com/ironpark/homun"
	injectsync "github.com/ironpark/homun/inject/sync"
	"github.com/ironpark/homun/sched"
)

type embeddedHolder struct {
	injectsync.Mutex
	val int
}

var _ stdsync.Locker = (*injectsync.Mutex)(nil)
var _ stdsync.Locker = (*injectsync.RWMutex)(nil)

func TestInjectSyncAliasesAndControlledRun(t *testing.T) {
	// Embedded field name stays `Mutex`, works unbound.
	h := &embeddedHolder{}
	h.Mutex.Lock()
	h.val = 1
	h.Mutex.Unlock()

	// Works inside sched.Run with exact type identity to sched.Mutex / sched.WaitGroup / sched.Once.
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			var (
				mu   injectsync.Mutex
				rw   injectsync.RWMutex
				wg   injectsync.WaitGroup
				once injectsync.Once
				sum  int
			)
			initVal := injectsync.OnceValue(func() int { return 10 })
			for range 2 {
				wg.Go(func() {
					once.Do(func() {})
					rw.RLock()
					v := initVal()
					rw.RUnlock()
					mu.Lock()
					sum += v
					mu.Unlock()
				})
			}
			wg.Wait()
			if sum != 20 {
				ht.Fatalf("sum = %d, want 20", sum)
			}
		})
	}, homun.WithChecks(4), homun.WithSeed(1), homun.WithNoCache())
}
