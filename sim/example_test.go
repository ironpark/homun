package sim_test

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun/sim"
)

func ExampleNew() {
	// sim.New runs inside homun.SyncTest or testing/synctest.Test so virtual timers
	// advance instantaneously while messages are delivered deterministically.
	var delivered []string
	synctest.Test(&testing.T{}, func(*testing.T) {
		net := sim.New(sim.Config[string]{
			Nodes: []sim.NodeID{"n0", "n1"},
			Deliver: func(env sim.Envelope[string]) {
				delivered = append(delivered, fmt.Sprintf("%s->%s:%s", env.From, env.To, env.Payload))
			},
		})
		net.SetDelay("n0", "n1", 100*time.Millisecond)
		net.Send("n0", "n1", "ping")
		net.Settle()

		// Not deliverable yet before virtual clock advances 100ms.
		nBefore, _ := net.DeliverDue(4)
		net.Advance(100 * time.Millisecond)
		nAfter, _ := net.DeliverDue(4)
		fmt.Printf("before=%d after=%d got=%v\n", nBefore, nAfter, delivered)
	})
	// Output:
	// before=0 after=1 got=[n0->n1:ping]
}
