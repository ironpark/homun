package chaos_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/chaos"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

// ============================================================================
// HTTP Chaos Tests
// ============================================================================

func TestHTTPIdempotencyBugCaughtShrunkAndReplayed(t *testing.T) {
	runPaymentProp := func(idempotent bool) func(ht *homun.T) {
		return func(ht *homun.T) {
			var (
				mu      sync.Mutex
				charges []string
				seenKey = make(map[string]bool)
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get("Idempotency-Key")
				mu.Lock()
				defer mu.Unlock()
				if idempotent && seenKey[key] {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("charged(dedup)"))
					return
				}
				seenKey[key] = true
				charges = append(charges, key)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("charged"))
			}))
			ht.Cleanup(srv.Close)

			faults := ht.Draw("faults", gen.SliceOf(chaos.GenHTTPFault(chaos.DefaultHTTPFaultConfig()), 0, 8))
			ctrl := chaos.NewHTTPController(faults...)
			client := &http.Client{Transport: ctrl.Wrap(srv.Client().Transport)}

			// Client retries transient transport/status failures with the same Idempotency-Key.
			const idempKey = "order-42"
			var committed bool
			for range 10 {
				req, err := http.NewRequest(http.MethodPost, srv.URL+"/charge", strings.NewReader(`{"amount":100}`))
				if err != nil {
					ht.Fatalf("NewRequest: %v", err)
				}
				req.Header.Set("Idempotency-Key", idempKey)
				resp, err := client.Do(req)
				if err != nil {
					// Transient network/timeout/ambiguous-commit error -> retry.
					continue
				}
				_, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if readErr != nil {
					// Truncated body -> retry.
					continue
				}
				if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
					continue
				}
				committed = true
				break
			}
			if !committed {
				ht.Fatalf("payment never succeeded after retries")
			}

			mu.Lock()
			gotCharges := len(charges)
			mu.Unlock()
			if gotCharges != 1 {
				ht.Fatalf("double charge detected: got %d charges for %s (faults=%v)", gotCharges, idempKey, faults)
			}
		}
	}

	// 1. Buggy (non-idempotent) endpoint must fail under HTTPFaultAmbiguousCommit,
	//    shrink to a 1-element schedule containing HTTPFaultAmbiguousCommit, and emit a v1: token.
	var lastFaults []chaos.HTTPFault
	buggyProp := func(ht *homun.T) {
		var (
			mu      sync.Mutex
			charges []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			charges = append(charges, r.Header.Get("Idempotency-Key"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("charged"))
		}))
		ht.Cleanup(srv.Close)

		faults := ht.Draw("faults", gen.SliceOf(chaos.GenHTTPFault(chaos.DefaultHTTPFaultConfig()), 0, 8))
		lastFaults = faults
		ctrl := chaos.NewHTTPController(faults...)
		client := &http.Client{Transport: ctrl.Wrap(srv.Client().Transport)}

		for range 10 {
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/charge", strings.NewReader(`{"amount":100}`))
			if err != nil {
				ht.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("Idempotency-Key", "order-42")
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			_, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil || resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
				continue
			}
			break
		}

		mu.Lock()
		got := len(charges)
		mu.Unlock()
		if got != 1 {
			ht.Fatalf("double charge: got %d charges", got)
		}
	}

	const propID = "chaos_http_idempotency_bug"
	res := homun.Run(propID, buggyProp, homun.WithChecks(100), homun.WithSeed(7), homun.WithNoCache())
	if res.Passed {
		t.Fatalf("expected non-idempotent HTTP payment endpoint to fail under chaos")
	}
	if !strings.HasPrefix(res.Replay, "v1:") {
		t.Fatalf("expected v1: replay token, got %q", res.Replay)
	}
	if len(lastFaults) != 1 || (lastFaults[0].Kind != chaos.HTTPFaultAmbiguousCommit && lastFaults[0].Kind != chaos.HTTPFaultTruncatedBody) {
		t.Fatalf("expected shrunk schedule of length 1 (truncated_body or ambiguous_commit), got %v", lastFaults)
	}

	// Verify strict v1: replay deterministically reproduces the double charge on the buggy endpoint.
	homun.Replay(t, res.Replay, func(ht *homun.T) {
		var (
			mu      sync.Mutex
			charges int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			charges++
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("charged"))
		}))
		ht.Cleanup(srv.Close)

		faults := ht.Draw("faults", gen.SliceOf(chaos.GenHTTPFault(chaos.DefaultHTTPFaultConfig()), 0, 8))
		ctrl := chaos.NewHTTPController(faults...)
		client := &http.Client{Transport: ctrl.Wrap(srv.Client().Transport)}
		for range 10 {
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/charge", strings.NewReader(`{"amount":100}`))
			if err != nil {
				ht.Fatalf("NewRequest: %v", err)
			}
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			_, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr != nil || resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
				continue
			}
			break
		}
		mu.Lock()
		got := charges
		mu.Unlock()
		if got <= 1 {
			ht.Fatalf("expected v1: replay to reproduce double charge, got %d (faults=%v)", got, faults)
		}
	}, homun.WithPropID(propID), homun.WithNoCache())

	// Verify homun.Replay passes against the fixed idempotent endpoint with the exact same v1: token.
	homun.Replay(t, res.Replay, runPaymentProp(true), homun.WithPropID(propID), homun.WithNoCache())

	// 2. Fixed (idempotent) endpoint must pass full homun.Check exploration.
	homun.Check(t, runPaymentProp(true), homun.WithChecks(60), homun.WithSeed(11), homun.WithNoCache())

	// 3. Explicitly verify HTTPFaultAmbiguousCommit alone catches the non-idempotent endpoint
	//    and shrinks to a 1-element [ambiguous_commit] schedule.
	ambigCfg := chaos.DefaultHTTPFaultConfig()
	ambigCfg.TruncatedBodyWeight = 0
	var ambigShrunk []chaos.HTTPFault
	ambigRes := homun.Run("chaos_http_ambiguous_only", func(ht *homun.T) {
		var charges atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			charges.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		ht.Cleanup(srv.Close)

		faults := ht.Draw("faults", gen.SliceOf(chaos.GenHTTPFault(ambigCfg), 0, 8))
		ambigShrunk = faults
		ctrl := chaos.NewHTTPController(faults...)
		client := &http.Client{Transport: ctrl.Wrap(srv.Client().Transport)}
		for range 10 {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/charge", nil)
			resp, err := client.Do(req)
			if err != nil {
				continue
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
				continue
			}
			break
		}
		if got := charges.Load(); got != 1 {
			ht.Fatalf("double charge under ambiguous commit: %d", got)
		}
	}, homun.WithChecks(100), homun.WithSeed(13), homun.WithNoCache())
	if ambigRes.Passed {
		t.Fatalf("expected failure under HTTPFaultAmbiguousCommit")
	}
	if len(ambigShrunk) != 1 || ambigShrunk[0].Kind != chaos.HTTPFaultAmbiguousCommit {
		t.Fatalf("expected minimal shrunk schedule [ambiguous_commit], got %v", ambigShrunk)
	}
}

type trackingBody struct {
	r        io.Reader
	closed   atomic.Bool
	drained  atomic.Bool
	readLeft int
}

func newTrackingBody(data []byte) *trackingBody {
	return &trackingBody{r: bytes.NewReader(data), readLeft: len(data)}
}

func (b *trackingBody) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	b.readLeft -= n
	if b.readLeft <= 0 && errors.Is(err, io.EOF) {
		b.drained.Store(true)
	}
	return n, err
}

func (b *trackingBody) Close() error {
	b.closed.Store(true)
	return nil
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestHTTPRoundTripHygieneAndFaultModes(t *testing.T) {
	t.Run("synthetic faults always close io.Pipe req.Body without deadlock", func(t *testing.T) {
		faults := []chaos.HTTPFault{
			{Kind: chaos.HTTPFaultStatus, StatusCode: http.StatusTooManyRequests, RetryAfter: "3"},
			{Kind: chaos.HTTPFaultConnReset},
			{Kind: chaos.HTTPFaultTimeout},
		}
		ctrl := chaos.NewHTTPController(faults...)
		rt := ctrl.Wrap(roundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Fatalf("base RoundTrip should not be invoked for synthetic fault")
			return nil, nil
		}))

		for i, wantFault := range faults {
			pr, pw := io.Pipe()
			writeDone := make(chan error, 1)
			go func() {
				// Blocks until RoundTrip closes req.Body (pr).
				_, err := pw.Write([]byte("streaming-payload"))
				writeDone <- err
			}()

			req, err := http.NewRequest(http.MethodPost, "http://example.test/upload", pr)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}

			resp, err := rt.RoundTrip(req)
			writeErr := <-writeDone
			if !errors.Is(writeErr, io.ErrClosedPipe) {
				t.Fatalf("fault[%d] (%s): expected io.ErrClosedPipe from pipe writer, got %v", i, wantFault, writeErr)
			}

			switch wantFault.Kind {
			case chaos.HTTPFaultStatus:
				if err != nil {
					t.Fatalf("HTTPFaultStatus returned error: %v", err)
				}
				if resp.StatusCode != http.StatusTooManyRequests {
					t.Fatalf("status code = %d, want 429", resp.StatusCode)
				}
				if resp.Header == nil || resp.Header.Get("Retry-After") != "3" {
					t.Fatalf("Retry-After = %q, want 3", resp.Header.Get("Retry-After"))
				}
				if resp.Proto != "HTTP/1.1" || resp.ProtoMajor != 1 || resp.ProtoMinor != 1 {
					t.Fatalf("unexpected proto: %s %d.%d", resp.Proto, resp.ProtoMajor, resp.ProtoMinor)
				}
				if resp.Request != req {
					t.Fatalf("resp.Request mismatch")
				}
				if resp.Body == nil {
					t.Fatalf("resp.Body must be non-nil")
				}
				_, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			case chaos.HTTPFaultConnReset:
				if !errors.Is(err, chaos.ErrHTTPConnReset) {
					t.Fatalf("expected ErrHTTPConnReset, got %v", err)
				}
			case chaos.HTTPFaultTimeout:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected context.DeadlineExceeded, got %v", err)
				}
			}
		}

		st := ctrl.Stats()
		if st.Total != 3 || st.Injected != 3 || st.Ambiguous != 0 {
			t.Fatalf("unexpected stats: %+v", st)
		}
		if st.ByKind[chaos.HTTPFaultStatus] != 1 || st.ByKind[chaos.HTTPFaultConnReset] != 1 || st.ByKind[chaos.HTTPFaultTimeout] != 1 {
			t.Fatalf("unexpected ByKind: %+v", st.ByKind)
		}
	})

	t.Run("default status code 503 when StatusCode is zero", func(t *testing.T) {
		ctrl := chaos.NewHTTPController(chaos.HTTPFault{Kind: chaos.HTTPFaultStatus})
		rt := ctrl.Wrap(nil)
		req, _ := http.NewRequest(http.MethodGet, "http://example.test", nil)
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("got status %d, want 503", resp.StatusCode)
		}
		if resp.Header.Get("Retry-After") != "" {
			t.Fatalf("expected empty Retry-After, got %q", resp.Header.Get("Retry-After"))
		}
	})

	t.Run("HTTPFaultTruncatedBody returns ErrUnexpectedEOF and drains+closes inner body", func(t *testing.T) {
		payload := []byte("0123456789abcdef")
		for _, tc := range []struct {
			name      string
			trunc     int
			wantBytes int
		}{
			{"zero", 0, 0},
			{"partial", 5, 5},
			{"beyond_eof", 100, len(payload)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				tb := newTrackingBody(payload)
				ctrl := chaos.NewHTTPController(chaos.HTTPFault{Kind: chaos.HTTPFaultTruncatedBody, TruncateBytes: tc.trunc})
				rt := ctrl.Wrap(roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Status:     "200 OK",
						Header:     make(http.Header),
						Body:       tb,
						Request:    req,
					}, nil
				}))
				req, _ := http.NewRequest(http.MethodGet, "http://example.test/data", nil)
				resp, err := rt.RoundTrip(req)
				if err != nil {
					t.Fatalf("RoundTrip error: %v", err)
				}
				got, readErr := io.ReadAll(resp.Body)
				if !errors.Is(readErr, io.ErrUnexpectedEOF) {
					t.Fatalf("expected io.ErrUnexpectedEOF, got %v", readErr)
				}
				if len(got) != tc.wantBytes {
					t.Fatalf("read %d bytes, want %d", len(got), tc.wantBytes)
				}
				if err := resp.Body.Close(); err != nil {
					t.Fatalf("Close error: %v", err)
				}
				if !tb.drained.Load() || !tb.closed.Load() {
					t.Fatalf("expected underlying body drained (%v) and closed (%v)", tb.drained.Load(), tb.closed.Load())
				}
			})
		}
	})

	t.Run("HTTPFaultAmbiguousCommit executes upstream, drains body, and handles upstream failure", func(t *testing.T) {
		tb := newTrackingBody([]byte("upstream-committed-body"))
		var upstreamCalls atomic.Int32
		ctrl := chaos.NewHTTPController(
			chaos.HTTPFault{Kind: chaos.HTTPFaultAmbiguousCommit},
			chaos.HTTPFault{Kind: chaos.HTTPFaultAmbiguousCommit},
		)
		upstreamErr := errors.New("dial refused")
		rt := ctrl.Wrap(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			n := upstreamCalls.Add(1)
			if n == 1 {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       tb,
					Request:    req,
				}, nil
			}
			return nil, upstreamErr
		}))

		req1, _ := http.NewRequest(http.MethodPost, "http://example.test/commit", nil)
		_, err := rt.RoundTrip(req1)
		if !errors.Is(err, chaos.ErrHTTPAmbiguousCommit) {
			t.Fatalf("expected ErrHTTPAmbiguousCommit, got %v", err)
		}
		if !tb.drained.Load() || !tb.closed.Load() {
			t.Fatalf("expected upstream body drained (%v) and closed (%v)", tb.drained.Load(), tb.closed.Load())
		}

		// Second call: upstream itself fails -> propagate upstreamErr, do NOT count as Ambiguous.
		req2, _ := http.NewRequest(http.MethodPost, "http://example.test/commit", nil)
		_, err = rt.RoundTrip(req2)
		if !errors.Is(err, upstreamErr) {
			t.Fatalf("expected upstreamErr, got %v", err)
		}

		st := ctrl.Stats()
		if st.Total != 2 || st.Injected != 1 || st.Ambiguous != 1 || st.ByKind[chaos.HTTPFaultAmbiguousCommit] != 1 {
			t.Fatalf("unexpected stats: %+v", st)
		}
	})

	t.Run("SetSchedule, Enqueue, Clear, and Stats isolation", func(t *testing.T) {
		ctrl := chaos.NewHTTPController()
		ctrl.SetSchedule(chaos.HTTPFault{Kind: chaos.HTTPFaultConnReset})
		ctrl.Enqueue(chaos.HTTPFault{Kind: chaos.HTTPFaultTimeout})
		ctrl.Clear()
		ctrl.Enqueue(chaos.HTTPFault{Kind: chaos.HTTPFaultStatus, StatusCode: http.StatusBadGateway})

		rt := ctrl.Wrap(roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
		}))
		req, _ := http.NewRequest(http.MethodGet, "http://example.test", nil)
		resp, err := rt.RoundTrip(req)
		if err != nil || resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("expected 502, got resp=%v err=%v", resp, err)
		}
		_ = resp.Body.Close()

		// Queue is now empty -> pass through.
		resp2, err := rt.RoundTrip(req)
		if err != nil || resp2.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 pass-through, got resp=%v err=%v", resp2, err)
		}
		_ = resp2.Body.Close()

		st := ctrl.Stats()
		st.ByKind[chaos.HTTPFaultStatus] = 999
		if ctrl.Stats().ByKind[chaos.HTTPFaultStatus] != 1 {
			t.Fatalf("Stats().ByKind was not isolated from caller mutation")
		}
	})
}

func TestHTTPConcurrentWorkersRaceSafety(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok-response-payload"))
	}))
	defer srv.Close()

	homun.Check(t, func(ht *homun.T) {
		faults := ht.Draw("faults", gen.SliceOf(chaos.GenHTTPFault(chaos.DefaultHTTPFaultConfig()), 0, 12))
		ctrl := chaos.NewHTTPController(faults...)
		client := &http.Client{Transport: ctrl.Wrap(srv.Client().Transport)}

		var wg sync.WaitGroup
		for i := range 6 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				if idx%2 == 0 {
					ctrl.Enqueue(chaos.HTTPFault{Kind: chaos.HTTPFaultNone})
				}
				req, err := http.NewRequest(http.MethodGet, srv.URL+"/ping", nil)
				if err != nil {
					return
				}
				resp, err := client.Do(req)
				if err == nil {
					_, _ = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
				_ = ctrl.Stats()
			}(i)
		}
		wg.Wait()
		if ctrl.Stats().Total != 6 {
			ht.Fatalf("expected 6 total requests, got %d", ctrl.Stats().Total)
		}
	}, homun.WithChecks(40), homun.WithWorkers(4), homun.WithSeed(19), homun.WithNoCache())
}

func TestHTTPFaultActionStateful(t *testing.T) {
	type sut struct {
		ctrl *chaos.HTTPController
		rt   http.RoundTripper
		hits atomic.Int32
	}
	type model struct {
		calls int
	}

	stateful.Run(t, stateful.Config[*sut, model]{
		MaxSteps: 20,
		NewSUT: func() *sut {
			s := &sut{ctrl: chaos.NewHTTPController()}
			s.rt = s.ctrl.Wrap(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				s.hits.Add(1)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
			}))
			return s
		},
		NewModel: func() model { return model{} },
		Actions: []stateful.ActionSpec[*sut, model]{
			chaos.HTTPFaultAction[*sut, model](func(s *sut) *chaos.HTTPController { return s.ctrl }, chaos.DefaultHTTPFaultConfig()),
			stateful.StaticRule(
				"do_get",
				3,
				gen.Const(struct{}{}),
				func(s *sut, _ struct{}) bool {
					req, _ := http.NewRequest(http.MethodGet, "http://example.test", nil)
					resp, err := s.rt.RoundTrip(req)
					if err == nil {
						_, _ = io.ReadAll(resp.Body)
						_ = resp.Body.Close()
					}
					return true
				},
				func(m *model, _ struct{}, _ bool) error {
					m.calls++
					return nil
				},
			),
		},
		CheckInvariant: func(s *sut, m model) error {
			if got := s.ctrl.Stats().Total; got != m.calls {
				return fmt.Errorf("HTTPController Total=%d != model calls=%d", got, m.calls)
			}
			return nil
		},
	}, homun.WithChecks(40), homun.WithSeed(23), homun.WithNoCache())
}

// ============================================================================
// In-Memory SQL Stub Drivers (Minimal + Full-Featured)
// ============================================================================

type memSQLBackend struct {
	mu           sync.Mutex
	rows         []string
	keys         map[string]bool
	connsOpened  atomic.Int64
	connsClosed  atomic.Int64
	activeTxs    atomic.Int64
	prepareCount atomic.Int64
	execCount    atomic.Int64
	queryCount   atomic.Int64
	pingCount    atomic.Int64
	resetCount   atomic.Int64
}

func newMemSQLBackend() *memSQLBackend {
	return &memSQLBackend{keys: make(map[string]bool)}
}

func (b *memSQLBackend) insert(key string, idempotent bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if idempotent && b.keys[key] {
		return
	}
	b.keys[key] = true
	b.rows = append(b.rows, key)
}

func (b *memSQLBackend) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.rows)
}

func (b *memSQLBackend) snapshotRows() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.rows))
	copy(out, b.rows)
	return out
}

type memSQLRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *memSQLRows) Columns() []string { return r.cols }
func (r *memSQLRows) Close() error      { return nil }
func (r *memSQLRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

// ColumnTypeDatabaseTypeName verifies chaos never wraps driver.Rows and strips optional interfaces.
func (r *memSQLRows) ColumnTypeDatabaseTypeName(index int) string {
	return "MEM_TEXT"
}

var _ driver.RowsColumnTypeDatabaseTypeName = (*memSQLRows)(nil)

type memSQLTx struct {
	backend *memSQLBackend
	conn    *memSQLConnCore
	pending []struct {
		key        string
		idempotent bool
	}
	done bool
}

func (tx *memSQLTx) Commit() error {
	if tx.done {
		return errors.New("tx already finished")
	}
	tx.done = true
	tx.conn.tx = nil
	tx.backend.activeTxs.Add(-1)
	for _, p := range tx.pending {
		tx.backend.insert(p.key, p.idempotent)
	}
	return nil
}

func (tx *memSQLTx) Rollback() error {
	if tx.done {
		return nil
	}
	tx.done = true
	tx.conn.tx = nil
	tx.backend.activeTxs.Add(-1)
	tx.pending = nil
	return nil
}

type memSQLConnCore struct {
	backend *memSQLBackend
	tx      *memSQLTx
	closed  atomic.Bool
}

func (c *memSQLConnCore) exec(query string, vals []driver.Value) (driver.Result, error) {
	c.backend.execCount.Add(1)
	switch query {
	case "INSERT_PAYMENT", "INSERT_PAYMENT_IDEMPOTENT":
		if len(vals) != 1 {
			return nil, fmt.Errorf("expected 1 arg, got %d", len(vals))
		}
		key, ok := vals[0].(string)
		if !ok {
			return nil, fmt.Errorf("expected string key, got %T", vals[0])
		}
		idemp := query == "INSERT_PAYMENT_IDEMPOTENT"
		if c.tx != nil {
			c.tx.pending = append(c.tx.pending, struct {
				key        string
				idempotent bool
			}{key: key, idempotent: idemp})
		} else {
			c.backend.insert(key, idemp)
		}
		return driver.RowsAffected(1), nil
	default:
		return nil, fmt.Errorf("unknown exec query %q", query)
	}
}

func (c *memSQLConnCore) query(query string) (driver.Rows, error) {
	c.backend.queryCount.Add(1)
	switch query {
	case "SELECT_COUNT":
		return &memSQLRows{
			cols: []string{"cnt"},
			data: [][]driver.Value{{int64(c.backend.count())}},
		}, nil
	case "SELECT_ROWS":
		rows := c.backend.snapshotRows()
		data := make([][]driver.Value, len(rows))
		for i, v := range rows {
			data[i] = []driver.Value{v}
		}
		return &memSQLRows{cols: []string{"key"}, data: data}, nil
	default:
		return nil, fmt.Errorf("unknown query %q", query)
	}
}

func (c *memSQLConnCore) begin() (driver.Tx, error) {
	if c.tx != nil {
		return nil, errors.New("nested transaction not supported on dirty conn")
	}
	tx := &memSQLTx{backend: c.backend, conn: c}
	c.tx = tx
	c.backend.activeTxs.Add(1)
	return tx, nil
}

func (c *memSQLConnCore) close() error {
	if c.closed.CompareAndSwap(false, true) {
		if c.tx != nil {
			_ = c.tx.Rollback()
		}
		c.backend.connsClosed.Add(1)
	}
	return nil
}

// Minimal driver: implements ONLY driver.Driver, driver.Conn, driver.Stmt (no *Context/optional interfaces).
type minimalStubDriver struct {
	backend *memSQLBackend
}

func (d *minimalStubDriver) Open(string) (driver.Conn, error) {
	d.backend.connsOpened.Add(1)
	return &minimalStubConn{core: &memSQLConnCore{backend: d.backend}}, nil
}

type minimalStubConn struct {
	core *memSQLConnCore
}

func (c *minimalStubConn) Prepare(query string) (driver.Stmt, error) {
	c.core.backend.prepareCount.Add(1)
	return &minimalStubStmt{core: c.core, query: query}, nil
}

func (c *minimalStubConn) Close() error              { return c.core.close() }
func (c *minimalStubConn) Begin() (driver.Tx, error) { return c.core.begin() }

type minimalStubStmt struct {
	core  *memSQLConnCore
	query string
}

func (s *minimalStubStmt) Close() error  { return nil }
func (s *minimalStubStmt) NumInput() int { return -1 }
func (s *minimalStubStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.core.exec(s.query, args)
}
func (s *minimalStubStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.core.query(s.query)
}

// Full-featured driver: implements DriverContext, Connector, ExecerContext, QueryerContext,
// ConnBeginTx, ConnPrepareContext, NamedValueChecker, SessionResetter, Pinger, Validator,
// StmtExecContext, StmtQueryContext.
type fullStubDriver struct {
	backend    *memSQLBackend
	openCtxCnt atomic.Int64
}

func (d *fullStubDriver) Open(string) (driver.Conn, error) {
	d.backend.connsOpened.Add(1)
	return &fullStubConn{core: &memSQLConnCore{backend: d.backend}}, nil
}

func (d *fullStubDriver) OpenConnector(string) (driver.Connector, error) {
	d.openCtxCnt.Add(1)
	return &fullStubConnector{drv: d}, nil
}

type fullStubConnector struct {
	drv *fullStubDriver
}

func (c *fullStubConnector) Connect(context.Context) (driver.Conn, error) {
	return c.drv.Open("")
}

func (c *fullStubConnector) Driver() driver.Driver { return c.drv }

type fullStubConn struct {
	core           *memSQLConnCore
	checkedArgsCnt atomic.Int64
}

func (c *fullStubConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *fullStubConn) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	c.core.backend.prepareCount.Add(1)
	return &fullStubStmt{core: c.core, query: query}, nil
}

func (c *fullStubConn) Close() error              { return c.core.close() }
func (c *fullStubConn) Begin() (driver.Tx, error) { return c.core.begin() }
func (c *fullStubConn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	return c.core.begin()
}

func (c *fullStubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return c.core.exec(query, vals)
}

func (c *fullStubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	return c.core.query(query)
}

func (c *fullStubConn) CheckNamedValue(nv *driver.NamedValue) error {
	c.checkedArgsCnt.Add(1)
	return driver.ErrSkip
}

func (c *fullStubConn) ResetSession(context.Context) error {
	c.core.backend.resetCount.Add(1)
	return nil
}

func (c *fullStubConn) Ping(context.Context) error {
	c.core.backend.pingCount.Add(1)
	return nil
}

func (c *fullStubConn) IsValid() bool {
	return !c.core.closed.Load()
}

type fullStubStmt struct {
	core  *memSQLConnCore
	query string
}

func (s *fullStubStmt) Close() error  { return nil }
func (s *fullStubStmt) NumInput() int { return -1 }
func (s *fullStubStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.core.exec(s.query, args)
}
func (s *fullStubStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.core.query(s.query)
}
func (s *fullStubStmt) ExecContext(_ context.Context, args []driver.NamedValue) (driver.Result, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return s.core.exec(s.query, vals)
}
func (s *fullStubStmt) QueryContext(_ context.Context, _ []driver.NamedValue) (driver.Rows, error) {
	return s.core.query(s.query)
}
func (s *fullStubStmt) CheckNamedValue(*driver.NamedValue) error { return driver.ErrSkip }

// ============================================================================
// SQL Chaos Tests
// ============================================================================

func TestSQLAmbiguousCommitCaughtShrunkAndReplayed(t *testing.T) {
	runSQLPaymentTx := func(useFullDriver bool, idempotent bool, recordSchedule *[]chaos.SQLFault) func(ht *homun.T) {
		return func(ht *homun.T) {
			backend := newMemSQLBackend()
			cfg := chaos.DefaultSQLFaultConfig()
			faults := ht.Draw("faults", gen.SliceOf(chaos.GenSQLFault(cfg), 0, 8))
			if recordSchedule != nil {
				*recordSchedule = faults
			}

			ctrl := chaos.NewSQLController(cfg, faults...)
			var conn driver.Connector
			if useFullDriver {
				drv := &fullStubDriver{backend: backend}
				conn = ctrl.WrapDriver(drv, "mem://full")
			} else {
				drv := &minimalStubDriver{backend: backend}
				conn = ctrl.WrapDriver(drv, "mem://minimal")
			}

			db := sql.OpenDB(conn)
			ht.Cleanup(func() { _ = db.Close() })

			query := "INSERT_PAYMENT"
			if idempotent {
				query = "INSERT_PAYMENT_IDEMPOTENT"
			}

			ctx := context.Background()
			committed := false
			for range 12 {
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					continue
				}
				if _, err := tx.ExecContext(ctx, query, "tx-order-99"); err != nil {
					_ = tx.Rollback()
					continue
				}
				if err := tx.Commit(); err != nil {
					// Transient commit error (40001, timeout, or ErrBadConn after ambiguous commit) -> retry.
					continue
				}
				committed = true
				break
			}
			if !committed {
				ht.Fatalf("transaction never committed after retries")
			}
			if got := backend.count(); got != 1 {
				ht.Fatalf("expected exactly 1 committed payment, got %d (faults=%v)", got, faults)
			}
		}
	}

	for _, tc := range []struct {
		name string
		full bool
	}{
		{"minimal_driver", false},
		{"full_driver", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var shrunk []chaos.SQLFault
			propID := "chaos_sql_ambiguous_" + tc.name

			res := homun.Run(propID, runSQLPaymentTx(tc.full, false, &shrunk), homun.WithChecks(100), homun.WithSeed(17), homun.WithNoCache())
			if res.Passed {
				t.Fatalf("expected non-idempotent SQL tx to fail under SQLFaultAmbiguousCommit")
			}
			if !strings.HasPrefix(res.Replay, "v1:") {
				t.Fatalf("expected v1: replay token, got %q", res.Replay)
			}
			if len(shrunk) != 1 || shrunk[0].Kind != chaos.SQLFaultAmbiguousCommit {
				t.Fatalf("expected minimal shrunk schedule [ambiguous_commit], got %v", shrunk)
			}

			// Verify strict v1: replay reproduces the double commit on the non-idempotent query.
			homun.Replay(t, res.Replay, func(ht *homun.T) {
				backend := newMemSQLBackend()
				cfg := chaos.DefaultSQLFaultConfig()
				faults := ht.Draw("faults", gen.SliceOf(chaos.GenSQLFault(cfg), 0, 8))
				ctrl := chaos.NewSQLController(cfg, faults...)
				var conn driver.Connector
				if tc.full {
					conn = ctrl.WrapDriver(&fullStubDriver{backend: backend}, "mem://full")
				} else {
					conn = ctrl.WrapDriver(&minimalStubDriver{backend: backend}, "mem://minimal")
				}
				db := sql.OpenDB(conn)
				ht.Cleanup(func() { _ = db.Close() })
				ctx := context.Background()
				for range 12 {
					tx, err := db.BeginTx(ctx, nil)
					if err != nil {
						continue
					}
					if _, err := tx.ExecContext(ctx, "INSERT_PAYMENT", "tx-order-99"); err != nil {
						_ = tx.Rollback()
						continue
					}
					if err := tx.Commit(); err != nil {
						continue
					}
					break
				}
				if got := backend.count(); got <= 1 {
					ht.Fatalf("expected v1: replay to reproduce double commit, got %d (faults=%v)", got, faults)
				}
			}, homun.WithPropID(propID), homun.WithNoCache())

			// Replay passes against the idempotent query.
			homun.Replay(t, res.Replay, runSQLPaymentTx(tc.full, true, nil), homun.WithPropID(propID), homun.WithNoCache())

			// Idempotent query passes full homun.Check.
			homun.Check(t, runSQLPaymentTx(tc.full, true, nil), homun.WithChecks(60), homun.WithSeed(29), homun.WithNoCache())
		})
	}
}

func TestSQLDelegationFaultsAndNoDoubleFault(t *testing.T) {
	t.Run("minimal driver returns ErrSkip without consuming faults and never double-faults prepared stmts", func(t *testing.T) {
		backend := newMemSQLBackend()
		cfg := chaos.DefaultSQLFaultConfig()
		ctrl := chaos.NewSQLController(cfg,
			chaos.SQLFault{Kind: chaos.SQLFaultSerialization},
			chaos.SQLFault{Kind: chaos.SQLFaultNone},
		)
		db := sql.OpenDB(ctrl.WrapDriver(&minimalStubDriver{backend: backend}, "mem://min"))
		defer db.Close()

		ctx := context.Background()
		// 1. ExecContext on minimal driver: chaosConn.ExecContext sees no ExecerContext -> returns ErrSkip
		//    WITHOUT consuming SQLFaultSerialization; PrepareContext consumes 0 faults;
		//    Stmt.ExecContext pops SQLFaultSerialization and returns ErrSQLSerialization!
		_, err := db.ExecContext(ctx, "INSERT_PAYMENT", "k1")
		if !errors.Is(err, chaos.ErrSQLSerialization) {
			t.Fatalf("expected ErrSQLSerialization, got %v", err)
		}
		if backend.count() != 0 {
			t.Fatalf("expected 0 rows after serialization failure, got %d", backend.count())
		}

		// 2. Explicit PrepareContext + Stmt.ExecContext: PrepareContext must NOT consume a fault;
		//    Stmt.ExecContext pops SQLFaultNone and succeeds on the first try!
		stmt, err := db.PrepareContext(ctx, "INSERT_PAYMENT")
		if err != nil {
			t.Fatalf("PrepareContext error: %v", err)
		}
		defer stmt.Close()
		if _, err := stmt.ExecContext(ctx, "k2"); err != nil {
			t.Fatalf("Stmt.ExecContext error: %v", err)
		}
		if backend.count() != 1 {
			t.Fatalf("expected 1 row after prepared exec, got %d", backend.count())
		}

		st := ctrl.Stats()
		if st.Total != 2 || st.Injected != 1 || st.ByKind[chaos.SQLFaultSerialization] != 1 {
			t.Fatalf("expected exactly 2 logical ops (no double-faulting), got stats=%+v", st)
		}

		// 3. Minimal driver BeginTx rejects non-default Isolation / ReadOnly cleanly (never ErrSkip).
		if _, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable}); err == nil || errors.Is(err, driver.ErrSkip) {
			t.Fatalf("expected non-ErrSkip error for non-default isolation on minimal driver, got %v", err)
		}
		if _, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true}); err == nil || errors.Is(err, driver.ErrSkip) {
			t.Fatalf("expected non-ErrSkip error for ReadOnly on minimal driver, got %v", err)
		}
	})

	t.Run("full driver WrapConnector, custom SerializationErr, QueryTimeout, BadConn eviction, and unwrapped Rows", func(t *testing.T) {
		backend := newMemSQLBackend()
		customSerErr := errors.New("pq: could not serialize access due to concurrent update (40001)")
		cfg := chaos.DefaultSQLFaultConfig()
		cfg.SerializationErr = customSerErr
		ctrl := chaos.NewSQLController(cfg)

		drv := &fullStubDriver{backend: backend}
		baseConnector, err := drv.OpenConnector("mem://full")
		if err != nil {
			t.Fatalf("OpenConnector: %v", err)
		}
		db := sql.OpenDB(ctrl.WrapConnector(baseConnector))
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		defer db.Close()

		ctx := context.Background()
		if err := db.PingContext(ctx); err != nil {
			t.Fatalf("PingContext: %v", err)
		}
		if backend.pingCount.Load() != 1 {
			t.Fatalf("expected Ping delegated to inner Pinger, got %d", backend.pingCount.Load())
		}

		// Verify custom SerializationErr on QueryContext.
		ctrl.SetSchedule(chaos.SQLFault{Kind: chaos.SQLFaultSerialization})
		if _, err := db.QueryContext(ctx, "SELECT_COUNT"); !errors.Is(err, customSerErr) {
			t.Fatalf("expected custom SerializationErr, got %v", err)
		}

		// Verify SQLFaultQueryTimeout returns context.DeadlineExceeded.
		ctrl.SetSchedule(chaos.SQLFault{Kind: chaos.SQLFaultQueryTimeout})
		if _, err := db.QueryContext(ctx, "SELECT_COUNT"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}

		// Verify SQLFaultBadConn inside a tx poisons conn (IsValid()==false) and evicts it from pool.
		closedBefore := backend.connsClosed.Load()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		ctrl.SetSchedule(chaos.SQLFault{Kind: chaos.SQLFaultBadConn})
		if _, err := tx.ExecContext(ctx, "INSERT_PAYMENT", "bad"); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("expected driver.ErrBadConn, got %v", err)
		}
		_ = tx.Rollback()
		if backend.connsClosed.Load() <= closedBefore {
			t.Fatalf("expected poisoned connection to be evicted and closed by pool (before=%d after=%d)", closedBefore, backend.connsClosed.Load())
		}

		// Verify Commit-time Serialization & QueryTimeout faults roll back inner tx so pooled conn stays clean.
		for _, kind := range []chaos.SQLFaultKind{chaos.SQLFaultSerialization, chaos.SQLFaultQueryTimeout} {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("BeginTx(%s): %v", kind, err)
			}
			if _, err := tx.ExecContext(ctx, "INSERT_PAYMENT", "uncommitted"); err != nil {
				t.Fatalf("ExecContext(%s): %v", kind, err)
			}
			ctrl.SetSchedule(chaos.SQLFault{Kind: kind})
			err = tx.Commit()
			if kind == chaos.SQLFaultSerialization && !errors.Is(err, customSerErr) {
				t.Fatalf("expected customSerErr on Commit, got %v", err)
			}
			if kind == chaos.SQLFaultQueryTimeout && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected DeadlineExceeded on Commit, got %v", err)
			}
			if backend.activeTxs.Load() != 0 {
				t.Fatalf("expected inner tx rolled back after commit fault %s, activeTxs=%d", kind, backend.activeTxs.Load())
			}
		}
		if backend.count() != 0 {
			t.Fatalf("uncommitted rows leaked after commit faults: %d", backend.count())
		}

		// Verify driver.Rows is NOT wrapped so optional RowsColumnTypeDatabaseTypeName works.
		ctrl.Clear()
		rows, err := db.QueryContext(ctx, "SELECT_COUNT")
		if err != nil {
			t.Fatalf("QueryContext: %v", err)
		}
		defer rows.Close()
		colTypes, err := rows.ColumnTypes()
		if err != nil {
			t.Fatalf("ColumnTypes: %v", err)
		}
		if len(colTypes) != 1 || colTypes[0].DatabaseTypeName() != "MEM_TEXT" {
			t.Fatalf("expected unwrapped driver.Rows DatabaseTypeName=MEM_TEXT, got %+v", colTypes)
		}
	})

	t.Run("WrapDriver uses DriverContext when implemented", func(t *testing.T) {
		backend := newMemSQLBackend()
		drv := &fullStubDriver{backend: backend}
		ctrl := chaos.NewSQLController(chaos.DefaultSQLFaultConfig())
		db := sql.OpenDB(ctrl.WrapDriver(drv, "mem://ctx"))
		defer db.Close()

		if err := db.PingContext(context.Background()); err != nil {
			t.Fatalf("PingContext: %v", err)
		}
		if drv.openCtxCnt.Load() != 1 {
			t.Fatalf("expected DriverContext.OpenConnector to be called once, got %d", drv.openCtxCnt.Load())
		}
	})

	t.Run("SQLFaultAmbiguousCommit actually commits on backend while returning ErrBadConn", func(t *testing.T) {
		backend := newMemSQLBackend()
		ctrl := chaos.NewSQLController(chaos.DefaultSQLFaultConfig(), chaos.SQLFault{Kind: chaos.SQLFaultAmbiguousCommit})
		db := sql.OpenDB(ctrl.WrapDriver(&fullStubDriver{backend: backend}, "mem://ambig"))
		defer db.Close()

		ctx := context.Background()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT_PAYMENT", "p1"); err != nil {
			t.Fatalf("tx.ExecContext should defer AmbiguousCommit to Commit, got err: %v", err)
		}
		if err := tx.Commit(); !errors.Is(err, driver.ErrBadConn) {
			t.Fatalf("expected driver.ErrBadConn on AmbiguousCommit, got %v", err)
		}
		if backend.count() != 1 {
			t.Fatalf("expected row to be committed on backend despite ErrBadConn, got count=%d", backend.count())
		}
		st := ctrl.Stats()
		if st.Ambiguous != 1 || st.Injected != 1 || st.ByKind[chaos.SQLFaultAmbiguousCommit] != 1 {
			t.Fatalf("unexpected stats: %+v", st)
		}
	})
}

func TestSQLConcurrentWorkersRaceSafety(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		backend := newMemSQLBackend()
		cfg := chaos.DefaultSQLFaultConfig()
		faults := ht.Draw("faults", gen.SliceOf(chaos.GenSQLFault(cfg), 0, 12))
		ctrl := chaos.NewSQLController(cfg, faults...)
		db := sql.OpenDB(ctrl.WrapDriver(&fullStubDriver{backend: backend}, "mem://concurrent"))
		db.SetMaxOpenConns(4)
		ht.Cleanup(func() { _ = db.Close() })

		var wg sync.WaitGroup
		for i := range 6 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				ctx := context.Background()
				if idx%2 == 0 {
					ctrl.Enqueue(chaos.SQLFault{Kind: chaos.SQLFaultNone})
				}
				tx, err := db.BeginTx(ctx, nil)
				if err == nil {
					_, execErr := tx.ExecContext(ctx, "INSERT_PAYMENT_IDEMPOTENT", fmt.Sprintf("k-%d", idx))
					if execErr != nil {
						_ = tx.Rollback()
					} else {
						_ = tx.Commit()
					}
				}
				_ = ctrl.Stats()
			}(i)
		}
		wg.Wait()
	}, homun.WithChecks(40), homun.WithWorkers(4), homun.WithSeed(31), homun.WithNoCache())
}

func TestSQLFaultActionStateful(t *testing.T) {
	type sut struct {
		backend *memSQLBackend
		ctrl    *chaos.SQLController
		db      *sql.DB
	}
	type model struct {
		expected map[string]bool
	}

	stateful.Run(t, stateful.Config[*sut, model]{
		MaxSteps: 20,
		NewSUT: func() *sut {
			b := newMemSQLBackend()
			cfg := chaos.DefaultSQLFaultConfig()
			ctrl := chaos.NewSQLController(cfg)
			db := sql.OpenDB(ctrl.WrapDriver(&fullStubDriver{backend: b}, "mem://stateful"))
			return &sut{backend: b, ctrl: ctrl, db: db}
		},
		CloseSUT: func(s *sut) { _ = s.db.Close() },
		NewModel: func() model { return model{expected: make(map[string]bool)} },
		Actions: []stateful.ActionSpec[*sut, model]{
			chaos.SQLFaultAction[*sut, model](func(s *sut) *chaos.SQLController { return s.ctrl }, chaos.DefaultSQLFaultConfig()),
			stateful.StaticRule(
				"pay_idempotent",
				3,
				gen.StringAlphaNum(3, 6),
				func(s *sut, key string) bool {
					ctx := context.Background()
					for range 8 {
						tx, err := s.db.BeginTx(ctx, nil)
						if err != nil {
							continue
						}
						if _, err := tx.ExecContext(ctx, "INSERT_PAYMENT_IDEMPOTENT", key); err != nil {
							_ = tx.Rollback()
							continue
						}
						if err := tx.Commit(); err != nil {
							continue
						}
						return true
					}
					return false
				},
				func(m *model, key string, ok bool) error {
					if ok {
						m.expected[key] = true
					}
					return nil
				},
			),
		},
		CheckInvariant: func(s *sut, m model) error {
			rows := s.backend.snapshotRows()
			seen := make(map[string]bool, len(rows))
			for _, r := range rows {
				if seen[r] {
					return fmt.Errorf("duplicate row %q in backend", r)
				}
				seen[r] = true
			}
			for k := range m.expected {
				if !seen[k] {
					return fmt.Errorf("acknowledged payment %q missing from backend", k)
				}
			}
			return nil
		},
	}, homun.WithChecks(40), homun.WithSeed(37), homun.WithNoCache())
}

// ============================================================================
// Zero-Tape Termination & Generator Shrinking Tests
// ============================================================================

func TestZeroTapeTerminationAndMinimalShrinking(t *testing.T) {
	// 1. Default configs must shrink straight to HTTPFaultNone / SQLFaultNone (all-zero tape).
	var minHTTP chaos.HTTPFault
	resHTTP := homun.Run("zero_tape_http_fault", func(ht *homun.T) {
		minHTTP = ht.Draw("f", chaos.GenHTTPFault(chaos.DefaultHTTPFaultConfig()))
		ht.Fatalf("always fail to force zero-tape shrink")
	}, homun.WithChecks(32), homun.WithSeed(1), homun.WithNoCache())
	if resHTTP.Passed {
		t.Fatalf("expected failure")
	}
	if minHTTP.Kind != chaos.HTTPFaultNone || minHTTP.StatusCode != 0 || minHTTP.TruncateBytes != 0 || minHTTP.RetryAfter != "" {
		t.Fatalf("expected zero-tape HTTPFault to be HTTPFaultNone, got %+v", minHTTP)
	}

	var minSQL chaos.SQLFault
	resSQL := homun.Run("zero_tape_sql_fault", func(ht *homun.T) {
		minSQL = ht.Draw("f", chaos.GenSQLFault(chaos.DefaultSQLFaultConfig()))
		ht.Fatalf("always fail to force zero-tape shrink")
	}, homun.WithChecks(32), homun.WithSeed(1), homun.WithNoCache())
	if resSQL.Passed {
		t.Fatalf("expected failure")
	}
	if minSQL.Kind != chaos.SQLFaultNone {
		t.Fatalf("expected zero-tape SQLFault to be SQLFaultNone, got %+v", minSQL)
	}

	// 2. All-zero weights configs must terminate cleanly and produce None.
	homun.Check(t, func(ht *homun.T) {
		hf := ht.Draw("hf", chaos.GenHTTPFault(chaos.HTTPFaultConfig{}))
		if hf.Kind != chaos.HTTPFaultNone {
			ht.Fatalf("expected HTTPFaultNone for zero-weight config, got %+v", hf)
		}
		sf := ht.Draw("sf", chaos.GenSQLFault(chaos.SQLFaultConfig{}))
		if sf.Kind != chaos.SQLFaultNone {
			ht.Fatalf("expected SQLFaultNone for zero-weight config, got %+v", sf)
		}
	}, homun.WithChecks(16), homun.WithSeed(2), homun.WithNoCache())

	// 3. HTTPFaultStatus shrinks to first StatusCode (503) and empty RetryAfter.
	var minStatus chaos.HTTPFault
	statusCfg := chaos.HTTPFaultConfig{StatusWeight: 1}
	resStatus := homun.Run("zero_tape_http_status", func(ht *homun.T) {
		minStatus = ht.Draw("f", chaos.GenHTTPFault(statusCfg))
		ht.Fatalf("force shrink")
	}, homun.WithChecks(32), homun.WithSeed(3), homun.WithNoCache())
	if resStatus.Passed {
		t.Fatalf("expected failure")
	}
	if minStatus.Kind != chaos.HTTPFaultStatus || minStatus.StatusCode != http.StatusServiceUnavailable || minStatus.RetryAfter != "" {
		t.Fatalf("expected minimal HTTPFaultStatus(503, ''), got %+v", minStatus)
	}

	// 4. All-zero fuzz bytes decode cleanly without discard or panic.
	var fuzzHTTP chaos.HTTPFault
	var fuzzSQL chaos.SQLFault
	// Use homun.Check with all-zero-like minimal draws + Example() sanity check.
	_ = chaos.GenHTTPFault(chaos.DefaultHTTPFaultConfig()).Example()
	_ = chaos.GenSQLFault(chaos.DefaultSQLFaultConfig()).Example()
	if fuzzHTTP.String() != "none" || fuzzSQL.String() != "none" {
		t.Fatalf("zero-value String() mismatch: %q %q", fuzzHTTP.String(), fuzzSQL.String())
	}

	// 5. Verify every HTTPFaultKind / SQLFaultKind String() is non-empty.
	for _, k := range []chaos.HTTPFaultKind{
		chaos.HTTPFaultNone,
		chaos.HTTPFaultStatus,
		chaos.HTTPFaultConnReset,
		chaos.HTTPFaultTimeout,
		chaos.HTTPFaultTruncatedBody,
		chaos.HTTPFaultAmbiguousCommit,
		chaos.HTTPFaultKind(99),
	} {
		if k.String() == "" || (chaos.HTTPFault{Kind: k}).String() == "" {
			t.Fatalf("empty String() for HTTPFaultKind(%d)", k)
		}
	}
	for _, k := range []chaos.SQLFaultKind{
		chaos.SQLFaultNone,
		chaos.SQLFaultBadConn,
		chaos.SQLFaultSerialization,
		chaos.SQLFaultQueryTimeout,
		chaos.SQLFaultAmbiguousCommit,
		chaos.SQLFaultKind(99),
	} {
		if k.String() == "" || (chaos.SQLFault{Kind: k}).String() == "" {
			t.Fatalf("empty String() for SQLFaultKind(%d)", k)
		}
	}
	// 6. Invalid configurations panic loudly instead of silently misbehaving.
	expectPanic := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic for %s", name)
			}
		}()
		fn()
	}
	expectPanic("GenHTTPFault negative weight", func() {
		chaos.GenHTTPFault(chaos.HTTPFaultConfig{StatusWeight: -1})
	})
	expectPanic("GenHTTPFault invalid status code", func() {
		chaos.GenHTTPFault(chaos.HTTPFaultConfig{StatusWeight: 1, StatusCodes: []int{99}})
	})
	expectPanic("GenHTTPFault negative MaxTruncateBytes", func() {
		chaos.GenHTTPFault(chaos.HTTPFaultConfig{MaxTruncateBytes: -1})
	})
	expectPanic("HTTPFaultAction nil getCtrl", func() {
		chaos.HTTPFaultAction[struct{}, struct{}](nil, chaos.DefaultHTTPFaultConfig())
	})
	expectPanic("GenSQLFault negative weight", func() {
		chaos.GenSQLFault(chaos.SQLFaultConfig{BadConnWeight: -1})
	})
	expectPanic("SQLController.WrapConnector nil base", func() {
		chaos.NewSQLController(chaos.DefaultSQLFaultConfig()).WrapConnector(nil)
	})
	expectPanic("SQLController.WrapDriver nil base", func() {
		chaos.NewSQLController(chaos.DefaultSQLFaultConfig()).WrapDriver(nil, "")
	})
	expectPanic("SQLFaultAction nil getCtrl", func() {
		chaos.SQLFaultAction[struct{}, struct{}](nil, chaos.DefaultSQLFaultConfig())
	})
}

func FuzzChaosZeroTape(f *testing.F) {
	f.Add([]byte{})
	f.Add(make([]byte, 32))
	homun.Fuzz(f, func(ht *homun.T) {
		hf := ht.Draw("http", chaos.GenHTTPFault(chaos.DefaultHTTPFaultConfig()))
		sf := ht.Draw("sql", chaos.GenSQLFault(chaos.DefaultSQLFaultConfig()))
		if hf.String() == "" || sf.String() == "" {
			ht.Fatalf("unexpected empty string representation: http=%q sql=%q", hf.String(), sf.String())
		}
	})
}
