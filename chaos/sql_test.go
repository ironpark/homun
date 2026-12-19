package chaos_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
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
