package chaos_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/chaos"
	"github.com/ironpark/homun/gen"
)

type pbtTrackingRT struct {
	payload []byte
	calls   atomic.Int64
}

func (rt *pbtTrackingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(bytes.NewReader(rt.payload)),
		Request:    req,
	}, nil
}

func TestHTTPController_PBT_ExactFaultSemantics(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		payload := ht.Draw("payload", gen.Bytes(1, 64))
		faults := ht.Draw("faults", gen.SliceOf(chaos.GenHTTPFault(chaos.DefaultHTTPFaultConfig()), 1, 16))
		extraCalls := ht.Draw("extra", gen.IntRange(0, 4))

		backend := &pbtTrackingRT{payload: payload}
		ctrl := chaos.NewHTTPController(faults...)
		rt := ctrl.Wrap(backend)

		var expectedBackendCalls int64
		var expectedInjected int
		var expectedAmbiguous int

		totalCalls := len(faults) + extraCalls
		for i := range totalCalls {
			var expected chaos.HTTPFault
			if i < len(faults) {
				expected = faults[i]
			}
			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://example.test/api", bytes.NewReader([]byte("req-body")))
			if err != nil {
				ht.Fatalf("NewRequest: %v", err)
			}
			beforeCalls := backend.calls.Load()
			resp, rtErr := rt.RoundTrip(req)
			afterCalls := backend.calls.Load()

			switch expected.Kind {
			case chaos.HTTPFaultNone:
				ht.Always("http_none_succeeds", rtErr == nil && resp != nil && resp.StatusCode == http.StatusOK)
				body, rErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				ht.Always("http_none_body_intact", rErr == nil && bytes.Equal(body, payload))
				ht.Always("http_none_invokes_backend", afterCalls == beforeCalls+1)
				expectedBackendCalls++

			case chaos.HTTPFaultStatus:
				wantCode := expected.StatusCode
				if wantCode <= 0 {
					wantCode = http.StatusServiceUnavailable
				}
				ht.Always("http_status_no_err", rtErr == nil && resp != nil && resp.StatusCode == wantCode)
				ht.Always("http_status_skips_backend", afterCalls == beforeCalls)
				if expected.RetryAfter != "" {
					ht.Always("http_status_retry_after", resp.Header.Get("Retry-After") == expected.RetryAfter)
				}
				_, rErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				ht.Always("http_status_body_readable", rErr == nil)
				expectedInjected++

			case chaos.HTTPFaultConnReset:
				ht.Always("http_conn_reset_err", errors.Is(rtErr, chaos.ErrHTTPConnReset) && resp == nil)
				ht.Always("http_conn_reset_skips_backend", afterCalls == beforeCalls)
				expectedInjected++

			case chaos.HTTPFaultTimeout:
				ht.Always("http_timeout_err", errors.Is(rtErr, context.DeadlineExceeded) && resp == nil)
				ht.Always("http_timeout_skips_backend", afterCalls == beforeCalls)
				expectedInjected++

			case chaos.HTTPFaultTruncatedBody:
				ht.Always("http_trunc_returns_resp", rtErr == nil && resp != nil)
				ht.Always("http_trunc_invokes_backend", afterCalls == beforeCalls+1)
				partial, rErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				wantLen := min(max(expected.TruncateBytes, 0), len(payload))
				ht.Always("http_trunc_eof", errors.Is(rErr, io.ErrUnexpectedEOF))
				ht.Always("http_trunc_prefix", len(partial) == wantLen && bytes.Equal(partial, payload[:wantLen]))
				expectedBackendCalls++
				expectedInjected++

			case chaos.HTTPFaultAmbiguousCommit:
				ht.Always("http_ambiguous_err", errors.Is(rtErr, chaos.ErrHTTPAmbiguousCommit) && resp == nil)
				ht.Always("http_ambiguous_invoked_backend", afterCalls == beforeCalls+1)
				expectedBackendCalls++
				expectedInjected++
				expectedAmbiguous++
			}
			ht.Sometimes("hit_status", expected.Kind == chaos.HTTPFaultStatus)
			ht.Sometimes("hit_conn_reset", expected.Kind == chaos.HTTPFaultConnReset)
			ht.Sometimes("hit_timeout", expected.Kind == chaos.HTTPFaultTimeout)
			ht.Sometimes("hit_truncated", expected.Kind == chaos.HTTPFaultTruncatedBody)
			ht.Sometimes("hit_ambiguous", expected.Kind == chaos.HTTPFaultAmbiguousCommit)
		}

		st := ctrl.Stats()
		ht.Always("http_backend_count", backend.calls.Load() == expectedBackendCalls)
		ht.Always("http_stats_total", st.Total == totalCalls)
		ht.Always("http_stats_injected", st.Injected == expectedInjected)
		ht.Always("http_stats_ambiguous", st.Ambiguous == expectedAmbiguous)
		sumByKind := 0
		for _, n := range st.ByKind {
			sumByKind += n
		}
		ht.Always("http_stats_bykind_total", sumByKind == st.Total)
		ht.Always("http_stats_bykind_injected", sumByKind-st.ByKind[chaos.HTTPFaultNone] == st.Injected)
	}, homun.WithChecks(80), homun.WithWorkers(4), homun.WithExpectReached(
		"hit_status", "hit_conn_reset", "hit_timeout", "hit_truncated", "hit_ambiguous",
	))
}

type pbtSQLConnector struct {
	commits atomic.Int64
	execs   atomic.Int64
}

func (c *pbtSQLConnector) Connect(context.Context) (driver.Conn, error) {
	return &pbtSQLConn{c: c}, nil
}
func (c *pbtSQLConnector) Driver() driver.Driver { return nil }

type pbtSQLConn struct{ c *pbtSQLConnector }

func (m *pbtSQLConn) Prepare(string) (driver.Stmt, error) { return &pbtSQLStmt{c: m.c}, nil }
func (m *pbtSQLConn) Close() error                        { return nil }
func (m *pbtSQLConn) Begin() (driver.Tx, error)           { return &pbtSQLTx{c: m.c}, nil }
func (m *pbtSQLConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	m.c.execs.Add(1)
	return driver.RowsAffected(1), nil
}

type pbtSQLStmt struct{ c *pbtSQLConnector }

func (s *pbtSQLStmt) Close() error  { return nil }
func (s *pbtSQLStmt) NumInput() int { return 0 }
func (s *pbtSQLStmt) Exec([]driver.Value) (driver.Result, error) {
	s.c.execs.Add(1)
	return driver.RowsAffected(1), nil
}
func (s *pbtSQLStmt) Query([]driver.Value) (driver.Rows, error) { return nil, errors.New("unused") }

type pbtSQLTx struct{ c *pbtSQLConnector }

func (tx *pbtSQLTx) Commit() error {
	tx.c.commits.Add(1)
	return nil
}
func (tx *pbtSQLTx) Rollback() error { return nil }

func TestSQLController_PBT_ExactFaultSemantics(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		faults := ht.Draw("faults", gen.SliceOf(chaos.GenSQLFault(chaos.DefaultSQLFaultConfig()), 1, 12))
		cfg := chaos.DefaultSQLFaultConfig()
		base := &pbtSQLConnector{}
		ctrl := chaos.NewSQLController(cfg)
		db := sql.OpenDB(ctrl.WrapConnector(base))
		defer db.Close()

		var expectedCommits int64
		for _, f := range faults {
			tx, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				ht.Fatalf("BeginTx with empty queue failed: %v", err)
			}
			beforeCommit := base.commits.Load()
			ctrl.SetSchedule(f)
			cErr := tx.Commit()
			afterCommit := base.commits.Load()

			switch f.Kind {
			case chaos.SQLFaultNone:
				ht.Always("sql_none_commits", cErr == nil && afterCommit == beforeCommit+1)
				expectedCommits++
			case chaos.SQLFaultBadConn:
				ht.Always("sql_bad_conn_no_commit", errors.Is(cErr, driver.ErrBadConn) && afterCommit == beforeCommit)
			case chaos.SQLFaultSerialization:
				ht.Always("sql_serial_no_commit", errors.Is(cErr, chaos.ErrSQLSerialization) && afterCommit == beforeCommit)
			case chaos.SQLFaultQueryTimeout:
				ht.Always("sql_timeout_no_commit", errors.Is(cErr, context.DeadlineExceeded) && afterCommit == beforeCommit)
			case chaos.SQLFaultAmbiguousCommit:
				ht.Always("sql_ambiguous_committed", cErr != nil && afterCommit == beforeCommit+1)
				expectedCommits++
			}
			ctrl.Clear()
			ht.Sometimes("sql_hit_bad_conn", f.Kind == chaos.SQLFaultBadConn)
			ht.Sometimes("sql_hit_serial", f.Kind == chaos.SQLFaultSerialization)
			ht.Sometimes("sql_hit_timeout", f.Kind == chaos.SQLFaultQueryTimeout)
			ht.Sometimes("sql_hit_ambiguous", f.Kind == chaos.SQLFaultAmbiguousCommit)
		}

		st := ctrl.Stats()
		ht.Always("sql_commits_exact", base.commits.Load() == expectedCommits)
		ht.Always("sql_stats_total", st.Total == len(faults))
		sumByKind := 0
		for _, n := range st.ByKind {
			sumByKind += n
		}
		ht.Always("sql_stats_bykind_total", sumByKind == st.Total)
		ht.Always("sql_stats_bykind_injected", sumByKind-st.ByKind[chaos.SQLFaultNone] == st.Injected)
	}, homun.WithChecks(60), homun.WithWorkers(4), homun.WithExpectReached(
		"sql_hit_bad_conn", "sql_hit_serial", "sql_hit_timeout", "sql_hit_ambiguous",
	))
}

func TestChaos_ReviewRegressions(t *testing.T) {
	// H2: autocommit db.Exec with SQLFaultAmbiguousCommit must execute ONCE and return ErrSQLAmbiguousCommit
	// (never silently retried twice by database/sql's ErrBadConn retry loop).
	base := &pbtSQLConnector{}
	ctrl := chaos.NewSQLController(chaos.DefaultSQLFaultConfig(), chaos.SQLFault{Kind: chaos.SQLFaultAmbiguousCommit})
	db := sql.OpenDB(ctrl.WrapConnector(base))
	defer db.Close()

	_, err := db.ExecContext(context.Background(), "INSERT INTO t VALUES (1)")
	if !errors.Is(err, chaos.ErrSQLAmbiguousCommit) {
		t.Fatalf("H2: expected ErrSQLAmbiguousCommit on autocommit Exec, got %v", err)
	}
	if got := base.execs.Load(); got != 1 {
		t.Fatalf("H2: expected exactly 1 backend Exec (no ErrBadConn silent retry), got %d", got)
	}

	// M6: queued AmbiguousCommit must not head-of-line block a subsequent Serialization fault on Query.
	ctrl2 := chaos.NewSQLController(
		chaos.DefaultSQLFaultConfig(),
		chaos.SQLFault{Kind: chaos.SQLFaultAmbiguousCommit},
		chaos.SQLFault{Kind: chaos.SQLFaultSerialization},
	)
	db2 := sql.OpenDB(ctrl2.WrapConnector(&pbtSQLConnector{}))
	defer db2.Close()
	if _, err := db2.QueryContext(context.Background(), "SELECT 1"); !errors.Is(err, chaos.ErrSQLSerialization) {
		t.Fatalf("M6: expected Serialization fault on Query despite leading AmbiguousCommit, got %v", err)
	}

	// L4 + N2: CloseIdleConnections delegation and empty body on HEAD / 204.
	var closedIdle atomic.Bool
	httpCtrl := chaos.NewHTTPController(
		chaos.HTTPFault{Kind: chaos.HTTPFaultStatus, StatusCode: http.StatusNoContent},
		chaos.HTTPFault{Kind: chaos.HTTPFaultStatus, StatusCode: http.StatusServiceUnavailable},
	)
	rt := httpCtrl.Wrap(&idleClosingRT{closed: &closedIdle})
	client := &http.Client{Transport: rt}
	client.CloseIdleConnections()
	if !closedIdle.Load() {
		t.Fatalf("L4: expected CloseIdleConnections to delegate to base RoundTripper")
	}
	req204, _ := http.NewRequest(http.MethodGet, "http://example.test/204", nil)
	resp204, err := rt.RoundTrip(req204)
	if err != nil || resp204.StatusCode != http.StatusNoContent || resp204.ContentLength != 0 {
		t.Fatalf("N2: unexpected 204 response: resp=%+v err=%v", resp204, err)
	}
	b204, _ := io.ReadAll(resp204.Body)
	_ = resp204.Body.Close()
	if len(b204) != 0 {
		t.Fatalf("N2: expected empty 204 body, got %q", string(b204))
	}
	reqHead, _ := http.NewRequest(http.MethodHead, "http://example.test/head", nil)
	respHead, err := rt.RoundTrip(reqHead)
	if err != nil || respHead.ContentLength != 0 {
		t.Fatalf("N2: unexpected HEAD response: resp=%+v err=%v", respHead, err)
	}
	bHead, _ := io.ReadAll(respHead.Body)
	_ = respHead.Body.Close()
	if len(bHead) != 0 {
		t.Fatalf("N2: expected empty HEAD body, got %q", string(bHead))
	}
}

type idleClosingRT struct {
	closed *atomic.Bool
}

func (r *idleClosingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: req}, nil
}

func (r *idleClosingRT) CloseIdleConnections() {
	r.closed.Store(true)
}
