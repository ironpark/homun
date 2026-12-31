package chaos

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestSQLController_UnpopPreservesOrderAndRespectsEpoch(t *testing.T) {
	c := NewSQLController(DefaultSQLFaultConfig(),
		SQLFault{Kind: SQLFaultAmbiguousCommit},
		SQLFault{Kind: SQLFaultNone},
	)
	f, off, ep := c.pop(false)
	if f.Kind != SQLFaultNone || off != 1 {
		t.Fatalf("got (%v, off=%d), want (None, off=1)", f.Kind, off)
	}
	c.unpop(f, off, ep)
	if len(c.queue) != 2 || c.queue[0].Kind != SQLFaultAmbiguousCommit || c.queue[1].Kind != SQLFaultNone {
		t.Fatalf("queue reordered after unpop: %+v", c.queue)
	}

	// Clearing advances epoch so stale unpop does not resurrect fault.
	f2, off2, ep2 := c.pop(true)
	c.Clear()
	c.unpop(f2, off2, ep2)
	if len(c.queue) != 0 {
		t.Fatalf("stale unpop resurrected fault after Clear: %+v", c.queue)
	}
}

func TestZeroValueControllersSafe(t *testing.T) {
	var hc HTTPController
	if got := hc.pop(); got.Kind != HTTPFaultNone {
		t.Fatalf("HTTPController zero pop = %v", got.Kind)
	}
	hc.recordTruncated()
	hc.recordAmbiguous()

	var sc SQLController
	if got, _, _ := sc.pop(true); got.Kind != SQLFaultNone {
		t.Fatalf("SQLController zero pop = %v", got.Kind)
	}
	if !errors.Is(sc.serErr(), ErrSQLSerialization) {
		t.Fatalf("SQLController zero serErr = %v", sc.serErr())
	}
}

type mockDC struct {
	driver.Driver
	opened int
	closed int
	mu     sync.Mutex
}

func (m *mockDC) Open(string) (driver.Conn, error) { return nil, errors.New("unused") }
func (m *mockDC) OpenConnector(string) (driver.Connector, error) {
	m.mu.Lock()
	m.opened++
	m.mu.Unlock()
	return &mockConnCloser{parent: m}, nil
}

type mockConnCloser struct {
	parent *mockDC
}

func (mc *mockConnCloser) Connect(context.Context) (driver.Conn, error) {
	return nil, errors.New("stub")
}
func (mc *mockConnCloser) Driver() driver.Driver { return mc.parent }
func (mc *mockConnCloser) Close() error {
	mc.parent.mu.Lock()
	mc.parent.closed++
	mc.parent.mu.Unlock()
	return nil
}

func TestChaosDriverConnector_ConcurrentConnectClose(t *testing.T) {
	md := &mockDC{}
	c := NewSQLController(DefaultSQLFaultConfig()).WrapDriver(md, "dsn").(*chaosDriverConnector)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, _ = c.Connect(context.Background())
		})
	}
	wg.Go(func() {
		_ = c.Close()
	})
	wg.Wait()
	_ = c.Close()
	md.mu.Lock()
	defer md.mu.Unlock()
	if md.closed != md.opened {
		t.Fatalf("connector leak or double-close: opened=%d closed=%d", md.opened, md.closed)
	}
}

func TestTruncatedReadCloser_ConcurrentReadCloseNoRace(t *testing.T) {
	body := &truncatedReadCloser{
		rc:        io.NopCloser(strings.NewReader(strings.Repeat("x", 1024))),
		remaining: 64,
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		buf := make([]byte, 16)
		for {
			_, err := body.Read(buf)
			if err != nil {
				return
			}
		}
	})
	wg.Go(func() {
		_ = body.Close()
	})
	wg.Wait()
	_ = http.ErrBodyReadAfterClose
}
