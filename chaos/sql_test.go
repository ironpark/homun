package chaos_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun/chaos"
)

type closerConnector struct {
	driver  driver.Driver
	closed  atomic.Int32
	connFn  func(context.Context) (driver.Conn, error)
	closeFn func() error
}

func (c *closerConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if c.connFn != nil {
		return c.connFn(ctx)
	}
	return &rollbackTrackingConn{}, nil
}

func (c *closerConnector) Driver() driver.Driver { return c.driver }

func (c *closerConnector) Close() error {
	c.closed.Add(1)
	if c.closeFn != nil {
		return c.closeFn()
	}
	return nil
}

type driverContextWithCloser struct {
	connector *closerConnector
}

func (d *driverContextWithCloser) Open(string) (driver.Conn, error) {
	return &rollbackTrackingConn{}, nil
}

func (d *driverContextWithCloser) OpenConnector(string) (driver.Connector, error) {
	return d.connector, nil
}

type rollbackTrackingConn struct {
	rollbacks atomic.Int32
	commits   atomic.Int32
}

func (c *rollbackTrackingConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}
func (c *rollbackTrackingConn) Close() error { return nil }
func (c *rollbackTrackingConn) Begin() (driver.Tx, error) {
	return &rollbackTrackingTx{conn: c}, nil
}
func (c *rollbackTrackingConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

type rollbackTrackingTx struct {
	conn *rollbackTrackingConn
}

func (tx *rollbackTrackingTx) Commit() error {
	tx.conn.commits.Add(1)
	return nil
}

func (tx *rollbackTrackingTx) Rollback() error {
	tx.conn.rollbacks.Add(1)
	return nil
}

func TestSQLConnectorClose(t *testing.T) {
	t.Run("WrapConnector_closes_underlying_closer", func(t *testing.T) {
		ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{})
		base := &closerConnector{driver: &driverContextWithCloser{}}
		db := sql.OpenDB(ctrl.WrapConnector(base))
		if err := db.Close(); err != nil {
			t.Fatalf("db.Close() error = %v", err)
		}
		if got := base.closed.Load(); got != 1 {
			t.Fatalf("underlying connector Close() calls = %d, want 1", got)
		}
	})

	t.Run("WrapDriver_DriverContext_closes_underlying_closer", func(t *testing.T) {
		ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{})
		inner := &closerConnector{}
		drv := &driverContextWithCloser{connector: inner}
		inner.driver = drv

		db := sql.OpenDB(ctrl.WrapDriver(drv, "test://dsn"))
		if err := db.PingContext(context.Background()); err != nil {
			t.Fatalf("db.PingContext() error = %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("db.Close() error = %v", err)
		}
		if got := inner.closed.Load(); got != 1 {
			t.Fatalf("underlying DriverContext connector Close() calls = %d, want 1", got)
		}
	})

	t.Run("WrapDriver_close_before_connect_is_safe", func(t *testing.T) {
		ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{})
		inner := &closerConnector{}
		drv := &driverContextWithCloser{connector: inner}
		inner.driver = drv

		db := sql.OpenDB(ctrl.WrapDriver(drv, "test://dsn"))
		if err := db.Close(); err != nil {
			t.Fatalf("db.Close() error = %v", err)
		}
		if got := inner.closed.Load(); got != 0 {
			t.Fatalf("unexpected Close() calls before OpenConnector: %d", got)
		}
	})
}

func TestSQLTxCommitAfterBadConnRollsBack(t *testing.T) {
	innerConn := &rollbackTrackingConn{}
	base := &closerConnector{
		driver: &driverContextWithCloser{},
		connFn: func(context.Context) (driver.Conn, error) {
			return innerConn, nil
		},
	}
	ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{}, chaos.SQLFault{Kind: chaos.SQLFaultBadConn})
	db := sql.OpenDB(ctrl.WrapConnector(base))
	defer db.Close()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("BeginTx() error = %v", err)
	}
	if _, err := tx.ExecContext(context.Background(), "INSERT INTO t VALUES (1)"); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("ExecContext() error = %v, want driver.ErrBadConn", err)
	}
	if err := tx.Commit(); !errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("Commit() error = %v, want driver.ErrBadConn", err)
	}
	if got := innerConn.commits.Load(); got != 0 {
		t.Fatalf("inner Commit() calls = %d, want 0", got)
	}
	if got := innerConn.rollbacks.Load(); got != 1 {
		t.Fatalf("inner Rollback() calls = %d, want 1", got)
	}
}

// skipFallbackConn implements ExecerContext and QueryerContext returning driver.ErrSkip
// so database/sql falls back to Prepare + Stmt, exercising SQLController.unpop.
type skipFallbackConn struct {
	stmtExecs   atomic.Int32
	stmtQueries atomic.Int32
}

func (c *skipFallbackConn) Prepare(string) (driver.Stmt, error) {
	return &skipFallbackStmt{conn: c}, nil
}
func (c *skipFallbackConn) Close() error { return nil }
func (c *skipFallbackConn) Begin() (driver.Tx, error) {
	return &rollbackTrackingTx{conn: &rollbackTrackingConn{}}, nil
}
func (c *skipFallbackConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, driver.ErrSkip
}
func (c *skipFallbackConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, driver.ErrSkip
}

type skipFallbackStmt struct{ conn *skipFallbackConn }

func (s *skipFallbackStmt) Close() error  { return nil }
func (s *skipFallbackStmt) NumInput() int { return -1 }
func (s *skipFallbackStmt) Exec([]driver.Value) (driver.Result, error) {
	s.conn.stmtExecs.Add(1)
	return driver.RowsAffected(1), nil
}
func (s *skipFallbackStmt) Query([]driver.Value) (driver.Rows, error) {
	s.conn.stmtQueries.Add(1)
	return &emptyRows{}, nil
}

type emptyRows struct{}

func (*emptyRows) Columns() []string         { return []string{"c"} }
func (*emptyRows) Close() error              { return nil }
func (*emptyRows) Next([]driver.Value) error { return io.EOF }

func TestSQLUnpopOnErrSkip(t *testing.T) {
	t.Run("exec_head0_prepend_none_and_ambiguous_no_double_count", func(t *testing.T) {
		// Single-item queue: popping empties queue (head resets to 0) -> unpop takes prepend path.
		for _, tc := range []struct {
			name          string
			fault         chaos.SQLFault
			wantErr       error
			wantInjected  int
			wantAmbiguous int
			wantByKind    int
		}{
			{
				name:       "none",
				fault:      chaos.SQLFault{Kind: chaos.SQLFaultNone},
				wantErr:    nil,
				wantByKind: 1,
			},
			{
				name:          "ambiguous",
				fault:         chaos.SQLFault{Kind: chaos.SQLFaultAmbiguousCommit},
				wantErr:       chaos.ErrSQLAmbiguousCommit,
				wantInjected:  1,
				wantAmbiguous: 1,
				wantByKind:    1,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				inner := &skipFallbackConn{}
				base := &closerConnector{
					driver: &driverContextWithCloser{},
					connFn: func(context.Context) (driver.Conn, error) { return inner, nil },
				}
				ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{}, tc.fault)
				db := sql.OpenDB(ctrl.WrapConnector(base))
				defer db.Close()

				_, err := db.ExecContext(context.Background(), "INSERT INTO t VALUES (1)")
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("ExecContext err = %v, want %v", err, tc.wantErr)
				}
				if inner.stmtExecs.Load() != 1 {
					t.Fatalf("stmtExecs = %d, want 1", inner.stmtExecs.Load())
				}
				st := ctrl.Stats()
				if st.Total != 1 || st.Injected != tc.wantInjected || st.Ambiguous != tc.wantAmbiguous || st.ByKind[tc.fault.Kind] != tc.wantByKind {
					t.Fatalf("unexpected stats (double count check): %+v", st)
				}
			})
		}
	})

	t.Run("exec_head_gt0_rewind_preserves_order_and_stats", func(t *testing.T) {
		// Two-item queue: popping item 0 advances head from 0 -> 1 (< len 2) -> unpop takes rewind path.
		inner := &skipFallbackConn{}
		base := &closerConnector{
			driver: &driverContextWithCloser{},
			connFn: func(context.Context) (driver.Conn, error) { return inner, nil },
		}
		ctrl := chaos.NewSQLController(
			chaos.SQLFaultConfig{},
			chaos.SQLFault{Kind: chaos.SQLFaultAmbiguousCommit},
			chaos.SQLFault{Kind: chaos.SQLFaultSerialization},
		)
		db := sql.OpenDB(ctrl.WrapConnector(base))
		defer db.Close()

		// 1st Exec hits ErrSkip on conn.ExecContext -> unpop(AmbiguousCommit, head=1->0) -> stmt.ExecContext consumes AmbiguousCommit.
		if _, err := db.ExecContext(context.Background(), "INSERT 1"); !errors.Is(err, chaos.ErrSQLAmbiguousCommit) {
			t.Fatalf("1st Exec err = %v, want ErrSQLAmbiguousCommit", err)
		}
		// 2nd Exec must see the queued Serialization fault (not lost or reordered).
		if _, err := db.ExecContext(context.Background(), "INSERT 2"); !errors.Is(err, chaos.ErrSQLSerialization) {
			t.Fatalf("2nd Exec err = %v, want ErrSQLSerialization", err)
		}
		st := ctrl.Stats()
		if st.Total != 2 || st.Injected != 2 || st.Ambiguous != 1 ||
			st.ByKind[chaos.SQLFaultAmbiguousCommit] != 1 || st.ByKind[chaos.SQLFaultSerialization] != 1 {
			t.Fatalf("unexpected stats after rewind: %+v", st)
		}
	})

	t.Run("query_errskip_head0_and_head_gt0_no_double_count", func(t *testing.T) {
		// head==0 (empty queue / single None) and head>0 (two items [None, QueryTimeout]).
		inner := &skipFallbackConn{}
		base := &closerConnector{
			driver: &driverContextWithCloser{},
			connFn: func(context.Context) (driver.Conn, error) { return inner, nil },
		}
		ctrl := chaos.NewSQLController(
			chaos.SQLFaultConfig{},
			chaos.SQLFault{Kind: chaos.SQLFaultNone},
			chaos.SQLFault{Kind: chaos.SQLFaultQueryTimeout},
		)
		db := sql.OpenDB(ctrl.WrapConnector(base))
		defer db.Close()

		rows, err := db.QueryContext(context.Background(), "SELECT 1")
		if err != nil {
			t.Fatalf("1st Query err = %v, want nil", err)
		}
		_ = rows.Close()

		if _, err := db.QueryContext(context.Background(), "SELECT 2"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("2nd Query err = %v, want DeadlineExceeded", err)
		}

		// Empty-queue Query hitting ErrSkip (fromQueue == false path in unpop).
		rows3, err := db.QueryContext(context.Background(), "SELECT 3")
		if err != nil {
			t.Fatalf("3rd Query err = %v, want nil", err)
		}
		_ = rows3.Close()

		if inner.stmtQueries.Load() != 2 {
			t.Fatalf("stmtQueries = %d, want 2", inner.stmtQueries.Load())
		}
		st := ctrl.Stats()
		if st.Total != 3 || st.Injected != 1 || st.ByKind[chaos.SQLFaultNone] != 2 || st.ByKind[chaos.SQLFaultQueryTimeout] != 1 {
			t.Fatalf("unexpected query unpop stats: %+v", st)
		}
	})
}

type failingBackendConn struct {
	execErr     error
	commitErr   error
	rollbackErr error
}

func (c *failingBackendConn) Prepare(string) (driver.Stmt, error) {
	return &failingBackendStmt{execErr: c.execErr}, nil
}
func (c *failingBackendConn) Close() error { return nil }
func (c *failingBackendConn) Begin() (driver.Tx, error) {
	return &failingBackendTx{commitErr: c.commitErr, rollbackErr: c.rollbackErr}, nil
}
func (c *failingBackendConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	if c.execErr != nil {
		return nil, c.execErr
	}
	return driver.RowsAffected(1), nil
}

type failingBackendStmt struct{ execErr error }

func (s *failingBackendStmt) Close() error  { return nil }
func (s *failingBackendStmt) NumInput() int { return -1 }
func (s *failingBackendStmt) Exec([]driver.Value) (driver.Result, error) {
	if s.execErr != nil {
		return nil, s.execErr
	}
	return driver.RowsAffected(1), nil
}
func (s *failingBackendStmt) Query([]driver.Value) (driver.Rows, error) { return &emptyRows{}, nil }

type failingBackendTx struct {
	commitErr   error
	rollbackErr error
}

func (tx *failingBackendTx) Commit() error   { return tx.commitErr }
func (tx *failingBackendTx) Rollback() error { return tx.rollbackErr }

func TestSQLInnerErrorsDuringAmbiguousCommitAndRollbackPoisoning(t *testing.T) {
	errGeneric := errors.New("backend boom")

	t.Run("ambiguous_commit_inner_error_does_not_record_ambiguous", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			innerErr  error
			wantValid bool
		}{
			{"generic_error_keeps_conn_valid", errGeneric, true},
			{"bad_conn_poisons_conn", driver.ErrBadConn, false},
		} {
			t.Run("tx_commit_"+tc.name, func(t *testing.T) {
				ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{}, chaos.SQLFault{Kind: chaos.SQLFaultAmbiguousCommit})
				base := &closerConnector{
					driver: &driverContextWithCloser{},
					connFn: func(context.Context) (driver.Conn, error) {
						return &failingBackendConn{commitErr: tc.innerErr}, nil
					},
				}
				conn, err := ctrl.WrapConnector(base).Connect(context.Background())
				if err != nil {
					t.Fatalf("Connect: %v", err)
				}
				defer conn.Close()

				tx, err := conn.Begin()
				if err != nil {
					t.Fatalf("Begin: %v", err)
				}
				if err := tx.Commit(); !errors.Is(err, tc.innerErr) {
					t.Fatalf("Commit err = %v, want %v", err, tc.innerErr)
				}
				val := conn.(driver.Validator)
				if got := val.IsValid(); got != tc.wantValid {
					t.Fatalf("IsValid() = %v, want %v", got, tc.wantValid)
				}
				st := ctrl.Stats()
				if st.Total != 1 || st.Injected != 0 || st.Ambiguous != 0 {
					t.Fatalf("expected Ambiguous=0 Injected=0 when inner Commit fails, got %+v", st)
				}
			})

			t.Run("conn_exec_"+tc.name, func(t *testing.T) {
				ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{}, chaos.SQLFault{Kind: chaos.SQLFaultAmbiguousCommit})
				base := &closerConnector{
					driver: &driverContextWithCloser{},
					connFn: func(context.Context) (driver.Conn, error) {
						return &failingBackendConn{execErr: tc.innerErr}, nil
					},
				}
				conn, err := ctrl.WrapConnector(base).Connect(context.Background())
				if err != nil {
					t.Fatalf("Connect: %v", err)
				}
				defer conn.Close()

				ec := conn.(driver.ExecerContext)
				if _, err := ec.ExecContext(context.Background(), "INSERT", nil); !errors.Is(err, tc.innerErr) {
					t.Fatalf("ExecContext err = %v, want %v", err, tc.innerErr)
				}
				val := conn.(driver.Validator)
				if got := val.IsValid(); got != tc.wantValid {
					t.Fatalf("IsValid() = %v, want %v", got, tc.wantValid)
				}
				st := ctrl.Stats()
				if st.Total != 1 || st.Injected != 0 || st.Ambiguous != 0 {
					t.Fatalf("expected Ambiguous=0 Injected=0 when inner ExecContext fails, got %+v", st)
				}
			})
		}
	})

	t.Run("tx_rollback_error_during_serialization_and_timeout_poisons_conn", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			kind    chaos.SQLFaultKind
			wantErr error
		}{
			{"serialization", chaos.SQLFaultSerialization, chaos.ErrSQLSerialization},
			{"query_timeout", chaos.SQLFaultQueryTimeout, context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{}, chaos.SQLFault{Kind: tc.kind})
				base := &closerConnector{
					driver: &driverContextWithCloser{},
					connFn: func(context.Context) (driver.Conn, error) {
						return &failingBackendConn{rollbackErr: errors.New("rollback broken")}, nil
					},
				}
				conn, err := ctrl.WrapConnector(base).Connect(context.Background())
				if err != nil {
					t.Fatalf("Connect: %v", err)
				}
				defer conn.Close()

				tx, err := conn.Begin()
				if err != nil {
					t.Fatalf("Begin: %v", err)
				}
				if err := tx.Commit(); !errors.Is(err, tc.wantErr) {
					t.Fatalf("Commit err = %v, want %v", err, tc.wantErr)
				}
				if conn.(driver.Validator).IsValid() {
					t.Fatalf("expected conn to be poisoned (IsValid==false) after inner Rollback error")
				}
			})
		}
	})
}

// minimalDriverConn implements ONLY driver.Conn + driver.Stmt (no ExecerContext/StmtExecContext).
type minimalDriverConn struct{}

func (*minimalDriverConn) Prepare(string) (driver.Stmt, error) { return &minimalDriverStmt{}, nil }
func (*minimalDriverConn) Close() error                        { return nil }
func (*minimalDriverConn) Begin() (driver.Tx, error)           { return &failingBackendTx{}, nil }

type minimalDriverStmt struct{}

func (*minimalDriverStmt) Close() error  { return nil }
func (*minimalDriverStmt) NumInput() int { return -1 }
func (*minimalDriverStmt) Exec([]driver.Value) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}
func (*minimalDriverStmt) Query([]driver.Value) (driver.Rows, error) { return &emptyRows{}, nil }

func TestSQLNamedParamsRejectedOnMinimalStmt(t *testing.T) {
	ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{})
	base := &closerConnector{
		driver: &driverContextWithCloser{},
		connFn: func(context.Context) (driver.Conn, error) { return &minimalDriverConn{}, nil },
	}
	db := sql.OpenDB(ctrl.WrapConnector(base))
	defer db.Close()

	_, err := db.ExecContext(context.Background(), "INSERT INTO t VALUES (@k)", sql.Named("k", 42))
	if err == nil || !strings.Contains(err.Error(), "named parameters") {
		t.Fatalf("ExecContext with named param: err = %v, want named parameters error", err)
	}

	_, err = db.QueryContext(context.Background(), "SELECT @k", sql.Named("k", 42))
	if err == nil || !strings.Contains(err.Error(), "named parameters") {
		t.Fatalf("QueryContext with named param: err = %v, want named parameters error", err)
	}
}

func TestSQLControllerQueueCompactionChurn(t *testing.T) {
	const totalFaults = 140 // > 64*2 to guarantee head > 64 && head*2 >= len(queue) compaction
	ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{})
	pattern := []chaos.SQLFaultKind{
		chaos.SQLFaultNone,
		chaos.SQLFaultSerialization,
		chaos.SQLFaultQueryTimeout,
	}
	for i := range totalFaults {
		ctrl.Enqueue(chaos.SQLFault{Kind: pattern[i%len(pattern)]})
	}

	base := &closerConnector{
		driver: &driverContextWithCloser{},
		connFn: func(context.Context) (driver.Conn, error) { return &rollbackTrackingConn{}, nil },
	}
	db := sql.OpenDB(ctrl.WrapConnector(base))
	defer db.Close()

	for i := range totalFaults {
		wantKind := pattern[i%len(pattern)]
		_, err := db.ExecContext(context.Background(), "INSERT")
		switch wantKind {
		case chaos.SQLFaultNone:
			if err != nil {
				t.Fatalf("step %d: got err %v, want nil", i, err)
			}
		case chaos.SQLFaultSerialization:
			if !errors.Is(err, chaos.ErrSQLSerialization) {
				t.Fatalf("step %d: got err %v, want ErrSQLSerialization", i, err)
			}
		case chaos.SQLFaultQueryTimeout:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("step %d: got err %v, want DeadlineExceeded", i, err)
			}
		}
	}

	st := ctrl.Stats()
	if st.Total != totalFaults {
		t.Fatalf("st.Total = %d, want %d", st.Total, totalFaults)
	}
	wantNone := (totalFaults + 2) / 3
	if st.ByKind[chaos.SQLFaultNone] != wantNone || st.Injected != totalFaults-wantNone {
		t.Fatalf("unexpected compacted stats: %+v", st)
	}
}

func TestSQLInvalidArgPanics(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected panic, did not panic", name)
				}
			}()
			fn()
		})
	}

	var nilCtrl *chaos.SQLController
	ctrl := chaos.NewSQLController(chaos.SQLFaultConfig{})
	baseConn := &closerConnector{driver: &driverContextWithCloser{}}

	mustPanic("GenSQLFault_neg_NoneWeight", func() { chaos.GenSQLFault(chaos.SQLFaultConfig{NoneWeight: -1}) })
	mustPanic("GenSQLFault_neg_BadConnWeight", func() { chaos.GenSQLFault(chaos.SQLFaultConfig{BadConnWeight: -1}) })
	mustPanic("GenSQLFault_neg_SerializationWeight", func() { chaos.GenSQLFault(chaos.SQLFaultConfig{SerializationWeight: -1}) })
	mustPanic("GenSQLFault_neg_QueryTimeoutWeight", func() { chaos.GenSQLFault(chaos.SQLFaultConfig{QueryTimeoutWeight: -1}) })
	mustPanic("GenSQLFault_neg_AmbiguousCommitWeight", func() { chaos.GenSQLFault(chaos.SQLFaultConfig{AmbiguousCommitWeight: -1}) })
	mustPanic("WrapConnector_nil_ctrl", func() { nilCtrl.WrapConnector(baseConn) })
	mustPanic("WrapConnector_nil_base", func() { ctrl.WrapConnector(nil) })
	mustPanic("WrapDriver_nil_ctrl", func() { nilCtrl.WrapDriver(&driverContextWithCloser{}, "dsn") })
	mustPanic("WrapDriver_nil_base", func() { ctrl.WrapDriver(nil, "dsn") })
	mustPanic("SQLFaultAction_nil_getCtrl", func() {
		chaos.SQLFaultAction[struct{}, struct{}](nil, chaos.DefaultSQLFaultConfig())
	})
	mustPanic("SQLFaultAction_neg_ActionWeight", func() {
		chaos.SQLFaultAction[struct{}, struct{}](func(struct{}) *chaos.SQLController { return ctrl }, chaos.SQLFaultConfig{ActionWeight: -1})
	})
}
