package chaos

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

// ErrSQLSerialization is the default error returned when SQLFaultSerialization fires.
// Override per controller via SQLFaultConfig.SerializationErr to match driver-specific
// SQLSTATE error types (e.g. pgconn.PgError or sqlite3.Error).
var ErrSQLSerialization = errors.New("chaos: sql serialization failure (SQLSTATE 40001)")

// ErrSQLAmbiguousCommit is returned on autocommit Exec when SQLFaultAmbiguousCommit fires
// after the backend already committed the statement. Returning a non-ErrBadConn error prevents
// database/sql's transparent DB.retry loop from silently re-executing the statement while
// still poisoning the connection (IsValid() == false).
var ErrSQLAmbiguousCommit = errors.New("chaos: sql response lost after backend execution (ambiguous commit)")

// SQLFaultKind classifies a database/sql/driver fault injected by SQLController.
//
// Zero is SQLFaultNone so Choice-Tape shortlex shrinking naturally eliminates
// unneeded faults toward minimal failing schedules.
type SQLFaultKind uint8

const (
	SQLFaultNone SQLFaultKind = iota
	SQLFaultBadConn
	SQLFaultSerialization
	SQLFaultQueryTimeout
	SQLFaultAmbiguousCommit
)

// String returns a concise, human-readable label for k.
func (k SQLFaultKind) String() string {
	switch k {
	case SQLFaultNone:
		return "none"
	case SQLFaultBadConn:
		return "bad_conn"
	case SQLFaultSerialization:
		return "serialization"
	case SQLFaultQueryTimeout:
		return "query_timeout"
	case SQLFaultAmbiguousCommit:
		return "ambiguous_commit"
	default:
		return fmt.Sprintf("SQLFaultKind(%d)", uint8(k))
	}
}

// SQLFault describes a single fault to inject on an intercepted SQL operation.
type SQLFault struct {
	Kind SQLFaultKind
}

// String returns a concise description of f suitable for failure reports and stateful traces.
func (f SQLFault) String() string {
	return f.Kind.String()
}

// SQLFaultConfig configures GenSQLFault, NewSQLController, and SQLFaultAction.
//
// Start from DefaultSQLFaultConfig() and override individual fields.
// Set any weight to 0 to disable that fault kind; negative weights panic.
type SQLFaultConfig struct {
	NoneWeight            int
	BadConnWeight         int
	SerializationWeight   int
	QueryTimeoutWeight    int
	AmbiguousCommitWeight int

	// SerializationErr overrides the error returned for SQLFaultSerialization.
	// Defaults to ErrSQLSerialization ("SQLSTATE 40001") when nil.
	SerializationErr error

	// ActionWeight configures the stateful action weight in SQLFaultAction (0 defaults to 1).
	ActionWeight int
}

// DefaultSQLFaultConfig returns a balanced, shrink-friendly SQLFaultConfig with
// SQLFaultNone at choice index 0 and coverage across bad connections, serialization
// failures, query timeouts, and ambiguous commits.
func DefaultSQLFaultConfig() SQLFaultConfig {
	return SQLFaultConfig{
		NoneWeight:            6,
		BadConnWeight:         2,
		SerializationWeight:   2,
		QueryTimeoutWeight:    1,
		AmbiguousCommitWeight: 2,
		ActionWeight:          2,
	}
}

// GenSQLFault returns a Choice-Tape generator for SQLFault configured by cfg.
//
// With DefaultSQLFaultConfig() (or any config with NoneWeight > 0, or all weights == 0),
// an all-zero tape decodes to SQLFault{Kind: SQLFaultNone}.
func GenSQLFault(cfg SQLFaultConfig) homun.Gen[SQLFault] {
	for _, w := range []struct {
		name string
		val  int
	}{
		{"NoneWeight", cfg.NoneWeight},
		{"BadConnWeight", cfg.BadConnWeight},
		{"SerializationWeight", cfg.SerializationWeight},
		{"QueryTimeoutWeight", cfg.QueryTimeoutWeight},
		{"AmbiguousCommitWeight", cfg.AmbiguousCommitWeight},
	} {
		if w.val < 0 {
			panic(fmt.Sprintf("chaos.GenSQLFault: %s must not be negative (%d)", w.name, w.val))
		}
	}

	var (
		kinds   []SQLFaultKind
		weights []int
	)
	add := func(k SQLFaultKind, w int) {
		if w > 0 {
			kinds = append(kinds, k)
			weights = append(weights, w)
		}
	}
	add(SQLFaultNone, cfg.NoneWeight)
	add(SQLFaultBadConn, cfg.BadConnWeight)
	add(SQLFaultSerialization, cfg.SerializationWeight)
	add(SQLFaultQueryTimeout, cfg.QueryTimeoutWeight)
	add(SQLFaultAmbiguousCommit, cfg.AmbiguousCommitWeight)

	if len(kinds) == 0 {
		return gen.Const(SQLFault{Kind: SQLFaultNone})
	}

	return homun.Custom(func(s *homun.Source) SQLFault {
		return SQLFault{Kind: kinds[s.DrawWeighted(weights)]}
	})
}

// SQLStats snapshots fault-injection counters observed by a SQLController.
type SQLStats struct {
	Total     int
	Injected  int
	Ambiguous int
	ByKind    map[SQLFaultKind]int
}

// SQLController manages a mutex-guarded FIFO fault schedule for wrapped database/sql/driver
// connectors and drivers. It never holds a *homun.Source and is safe for concurrent use
// across database/sql connection pools and homun.WithWorkers(n > 1).
type SQLController struct {
	serializationErr error

	mu        sync.Mutex
	queue     []SQLFault
	head      int
	epoch     uint64
	total     int
	injected  int
	ambiguous int
	byKind    map[SQLFaultKind]int
}

func (c *SQLController) serErr() error {
	if c.serializationErr != nil {
		return c.serializationErr
	}
	return ErrSQLSerialization
}

func (c *SQLController) recordKindLocked(k SQLFaultKind) {
	if c.byKind == nil {
		c.byKind = make(map[SQLFaultKind]int)
	}
	c.byKind[k]++
}

// NewSQLController creates a new SQLController configured by cfg and pre-populated with schedule.
func NewSQLController(cfg SQLFaultConfig, schedule ...SQLFault) *SQLController {
	serErr := cfg.SerializationErr
	if serErr == nil {
		serErr = ErrSQLSerialization
	}
	c := &SQLController{
		serializationErr: serErr,
		byKind:           make(map[SQLFaultKind]int),
	}
	if len(schedule) > 0 {
		c.queue = slices.Clone(schedule)
	}
	return c
}

// SetSchedule replaces the pending fault queue with a defensive copy of faults.
func (c *SQLController) SetSchedule(faults ...SQLFault) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.head = 0
	c.epoch++
	if len(faults) == 0 {
		c.queue = nil
		return
	}
	c.queue = slices.Clone(faults)
}

// Enqueue appends fault to the end of the pending fault queue.
func (c *SQLController) Enqueue(fault SQLFault) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = append(c.queue, fault)
}

// Clear removes all pending faults from the queue without resetting Stats.
func (c *SQLController) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = nil
	c.head = 0
	c.epoch++
}

// Stats returns a thread-safe snapshot of fault-injection statistics.
func (c *SQLController) Stats() SQLStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	byKind := make(map[SQLFaultKind]int, len(c.byKind))
	maps.Copy(byKind, c.byKind)
	return SQLStats{
		Total:     c.total,
		Injected:  c.injected,
		Ambiguous: c.ambiguous,
		ByKind:    byKind,
	}
}

// WrapConnector returns a driver.Connector that injects faults scheduled on c into
// connections produced by base. Pass the returned connector directly to sql.OpenDB
// with zero global sql.Register pollution.
func (c *SQLController) WrapConnector(base driver.Connector) driver.Connector {
	if c == nil {
		panic("chaos: SQLController.WrapConnector called on nil controller")
	}
	if base == nil {
		panic("chaos: SQLController.WrapConnector base connector must not be nil")
	}
	return &chaosConnector{
		ctrl: c,
		base: base,
	}
}

// WrapDriver adapts a driver.Driver and DSN into a chaos-wrapped driver.Connector suitable
// for sql.OpenDB without registering any global sql driver name. If base implements
// driver.DriverContext, OpenConnector(dsn) is used; otherwise base.Open(dsn) is called.
func (c *SQLController) WrapDriver(base driver.Driver, dsn string) driver.Connector {
	if c == nil {
		panic("chaos: SQLController.WrapDriver called on nil controller")
	}
	if base == nil {
		panic("chaos: SQLController.WrapDriver base driver must not be nil")
	}
	return &chaosDriverConnector{
		ctrl: c,
		base: base,
		dsn:  dsn,
	}
}

func (c *SQLController) pop(allowAmbiguous bool) (SQLFault, int, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.total++
	if c.head >= len(c.queue) {
		c.recordKindLocked(SQLFaultNone)
		return SQLFault{Kind: SQLFaultNone}, -1, c.epoch
	}

	// Find the first eligible fault without letting an ineligible AmbiguousCommit
	// (e.g. during Query or in-tx Exec) head-of-line block subsequent faults.
	idx := -1
	for i := c.head; i < len(c.queue); i++ {
		if c.queue[i].Kind == SQLFaultAmbiguousCommit && !allowAmbiguous {
			continue
		}
		idx = i
		break
	}
	if idx < 0 {
		c.recordKindLocked(SQLFaultNone)
		return SQLFault{Kind: SQLFaultNone}, -1, c.epoch
	}

	offset := idx - c.head
	f := c.queue[idx]
	if idx == c.head {
		c.queue[c.head] = SQLFault{}
		c.head++
	} else {
		copy(c.queue[idx:], c.queue[idx+1:])
		c.queue[len(c.queue)-1] = SQLFault{}
		c.queue = c.queue[:len(c.queue)-1]
	}
	if c.head >= len(c.queue) {
		c.queue = nil
		c.head = 0
	} else if c.head > 64 && c.head*2 >= len(c.queue) {
		rem := make([]SQLFault, len(c.queue)-c.head)
		copy(rem, c.queue[c.head:])
		c.queue = rem
		c.head = 0
	}

	switch f.Kind {
	case SQLFaultBadConn, SQLFaultSerialization, SQLFaultQueryTimeout:
		c.injected++
		c.recordKindLocked(f.Kind)
	case SQLFaultAmbiguousCommit:
		// Recorded via recordAmbiguous() only if the underlying commit/exec succeeds.
	default:
		c.recordKindLocked(SQLFaultNone)
		return SQLFault{Kind: SQLFaultNone}, offset, c.epoch
	}
	return f, offset, c.epoch
}

func (c *SQLController) unpop(f SQLFault, offset int, epoch uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch != c.epoch {
		return
	}
	if c.total > 0 {
		c.total--
	}
	if f.Kind == SQLFaultNone && c.byKind[SQLFaultNone] > 0 {
		c.byKind[SQLFaultNone]--
	}
	if offset < 0 {
		return
	}
	if offset == 0 && c.head > 0 {
		c.head--
		c.queue[c.head] = f
		return
	}
	ins := min(c.head+offset, len(c.queue))
	next := make([]SQLFault, len(c.queue)+1)
	copy(next, c.queue[:ins])
	next[ins] = f
	copy(next[ins+1:], c.queue[ins:])
	c.queue = next
}

func (c *SQLController) recordAmbiguous() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.injected++
	c.ambiguous++
	c.recordKindLocked(SQLFaultAmbiguousCommit)
}

type chaosConnector struct {
	ctrl *SQLController
	base driver.Connector
}

func (c *chaosConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &chaosConn{inner: conn, ctrl: c.ctrl}, nil
}

func (c *chaosConnector) Driver() driver.Driver {
	return &chaosDriver{base: c.base.Driver(), ctrl: c.ctrl}
}

func (c *chaosConnector) Close() error {
	if closer, ok := c.base.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

type chaosDriverConnector struct {
	ctrl *SQLController
	base driver.Driver
	dsn  string

	mu     sync.Mutex
	inner  driver.Connector
	closed bool
}

func (c *chaosDriverConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dc, ok := c.base.(driver.DriverContext); ok {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, driver.ErrBadConn
		}
		inner := c.inner
		c.mu.Unlock()
		if inner == nil {
			opened, err := dc.OpenConnector(c.dsn)
			if err != nil {
				return nil, err
			}
			c.mu.Lock()
			if c.closed {
				c.mu.Unlock()
				if cl, ok := opened.(io.Closer); ok {
					_ = cl.Close()
				}
				return nil, driver.ErrBadConn
			}
			if c.inner == nil {
				c.inner = opened
				inner = opened
			} else {
				inner = c.inner
				c.mu.Unlock()
				if cl, ok := opened.(io.Closer); ok {
					_ = cl.Close()
				}
				goto connectInner
			}
			c.mu.Unlock()
		}
	connectInner:
		conn, err := inner.Connect(ctx)
		if err != nil {
			return nil, err
		}
		return &chaosConn{inner: conn, ctrl: c.ctrl}, nil
	}

	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return nil, driver.ErrBadConn
	}
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &chaosConn{inner: conn, ctrl: c.ctrl}, nil
}

func (c *chaosDriverConnector) Driver() driver.Driver {
	return &chaosDriver{base: c.base, ctrl: c.ctrl}
}

func (c *chaosDriverConnector) Close() error {
	c.mu.Lock()
	c.closed = true
	inner := c.inner
	c.inner = nil
	c.mu.Unlock()
	if inner != nil {
		if closer, ok := inner.(io.Closer); ok {
			return closer.Close()
		}
	}
	return nil
}

type chaosDriver struct {
	base driver.Driver
	ctrl *SQLController
}

func (d *chaosDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &chaosConn{inner: conn, ctrl: d.ctrl}, nil
}

type chaosConn struct {
	inner driver.Conn
	ctrl  *SQLController
	bad   atomic.Bool
	inTx  atomic.Bool
}

func (c *chaosConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *chaosConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.bad.Load() {
		return nil, driver.ErrBadConn
	}
	var (
		stmt driver.Stmt
		err  error
	)
	if pc, ok := c.inner.(driver.ConnPrepareContext); ok {
		stmt, err = pc.PrepareContext(ctx, query)
	} else {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stmt, err = c.inner.Prepare(query)
	}
	if err != nil {
		if errors.Is(err, driver.ErrBadConn) {
			c.bad.Store(true)
		}
		return nil, err
	}
	return &chaosStmt{inner: stmt, conn: c}, nil
}

func (c *chaosConn) Close() error {
	c.inTx.Store(false)
	return c.inner.Close()
}

func (c *chaosConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *chaosConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.bad.Load() {
		return nil, driver.ErrBadConn
	}
	var (
		tx  driver.Tx
		err error
	)
	if bt, ok := c.inner.(driver.ConnBeginTx); ok {
		tx, err = bt.BeginTx(ctx, opts)
	} else {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if opts.Isolation != driver.IsolationLevel(sql.LevelDefault) {
			return nil, errors.New("chaos: underlying sql driver does not support non-default isolation level")
		}
		if opts.ReadOnly {
			return nil, errors.New("chaos: underlying sql driver does not support read-only transactions")
		}
		tx, err = c.inner.Begin() //nolint:staticcheck // Fallback for drivers implementing only driver.Conn.
	}
	if err != nil {
		if errors.Is(err, driver.ErrBadConn) {
			c.bad.Store(true)
		}
		return nil, err
	}
	c.inTx.Store(true)
	return &chaosTx{inner: tx, conn: c}, nil
}

func (c *chaosConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	// Check inner support BEFORE popping any fault so unsupported drivers
	// fall back cleanly via Prepare+Stmt without consuming a fault.
	ec, ok := c.inner.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if c.bad.Load() {
		return nil, driver.ErrBadConn
	}
	allowAmbiguous := !c.inTx.Load()
	fault, offset, epoch := c.ctrl.pop(allowAmbiguous)
	switch fault.Kind {
	case SQLFaultBadConn:
		c.bad.Store(true)
		return nil, driver.ErrBadConn
	case SQLFaultSerialization:
		return nil, c.ctrl.serErr()
	case SQLFaultQueryTimeout:
		return nil, context.DeadlineExceeded
	}
	res, err := ec.ExecContext(ctx, query, args)
	if err != nil {
		if errors.Is(err, driver.ErrSkip) {
			c.ctrl.unpop(fault, offset, epoch)
			return nil, driver.ErrSkip
		}
		if errors.Is(err, driver.ErrBadConn) {
			c.bad.Store(true)
		}
		return res, err
	}
	if fault.Kind == SQLFaultAmbiguousCommit {
		c.bad.Store(true)
		c.ctrl.recordAmbiguous()
		return nil, ErrSQLAmbiguousCommit
	}
	return res, nil
}

func (c *chaosConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	// Check inner support BEFORE popping any fault so unsupported drivers
	// fall back cleanly via Prepare+Stmt without consuming a fault.
	qc, ok := c.inner.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if c.bad.Load() {
		return nil, driver.ErrBadConn
	}
	fault, offset, epoch := c.ctrl.pop(false)
	switch fault.Kind {
	case SQLFaultBadConn:
		c.bad.Store(true)
		return nil, driver.ErrBadConn
	case SQLFaultSerialization:
		return nil, c.ctrl.serErr()
	case SQLFaultQueryTimeout:
		return nil, context.DeadlineExceeded
	}
	rows, err := qc.QueryContext(ctx, query, args)
	if err != nil {
		if errors.Is(err, driver.ErrSkip) {
			c.ctrl.unpop(fault, offset, epoch)
			return nil, driver.ErrSkip
		}
		if errors.Is(err, driver.ErrBadConn) {
			c.bad.Store(true)
		}
		return rows, err
	}
	return rows, nil
}

func (c *chaosConn) CheckNamedValue(nv *driver.NamedValue) error {
	if nvc, ok := c.inner.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (c *chaosConn) ResetSession(ctx context.Context) error {
	c.inTx.Store(false)
	if c.bad.Load() {
		return driver.ErrBadConn
	}
	if sr, ok := c.inner.(driver.SessionResetter); ok {
		err := sr.ResetSession(ctx)
		if errors.Is(err, driver.ErrBadConn) {
			c.bad.Store(true)
		}
		return err
	}
	return nil
}

func (c *chaosConn) Ping(ctx context.Context) error {
	if c.bad.Load() {
		return driver.ErrBadConn
	}
	if p, ok := c.inner.(driver.Pinger); ok {
		err := p.Ping(ctx)
		if errors.Is(err, driver.ErrBadConn) {
			c.bad.Store(true)
		}
		return err
	}
	return nil
}

func (c *chaosConn) IsValid() bool {
	if c.bad.Load() {
		return false
	}
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

type chaosStmt struct {
	inner driver.Stmt
	conn  *chaosConn
}

func (s *chaosStmt) Close() error {
	return s.inner.Close()
}

func (s *chaosStmt) NumInput() int {
	return s.inner.NumInput()
}

func (s *chaosStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), valuesToNamedValues(args))
}

func (s *chaosStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), valuesToNamedValues(args))
}

func (s *chaosStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.conn.bad.Load() {
		return nil, driver.ErrBadConn
	}
	allowAmbiguous := !s.conn.inTx.Load()
	fault, _, _ := s.conn.ctrl.pop(allowAmbiguous)
	switch fault.Kind {
	case SQLFaultBadConn:
		s.conn.bad.Store(true)
		return nil, driver.ErrBadConn
	case SQLFaultSerialization:
		return nil, s.conn.ctrl.serErr()
	case SQLFaultQueryTimeout:
		return nil, context.DeadlineExceeded
	}

	var (
		res driver.Result
		err error
	)
	if se, ok := s.inner.(driver.StmtExecContext); ok {
		res, err = se.ExecContext(ctx, args)
	} else {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		vals, convErr := namedValuesToValues(args)
		if convErr != nil {
			return nil, convErr
		}
		res, err = s.inner.Exec(vals) //nolint:staticcheck // Fallback for drivers implementing only driver.Stmt.
	}
	if err != nil {
		if errors.Is(err, driver.ErrBadConn) {
			s.conn.bad.Store(true)
		}
		return res, err
	}
	if fault.Kind == SQLFaultAmbiguousCommit {
		s.conn.bad.Store(true)
		s.conn.ctrl.recordAmbiguous()
		return nil, ErrSQLAmbiguousCommit
	}
	return res, nil
}

func (s *chaosStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.conn.bad.Load() {
		return nil, driver.ErrBadConn
	}
	fault, _, _ := s.conn.ctrl.pop(false)
	switch fault.Kind {
	case SQLFaultBadConn:
		s.conn.bad.Store(true)
		return nil, driver.ErrBadConn
	case SQLFaultSerialization:
		return nil, s.conn.ctrl.serErr()
	case SQLFaultQueryTimeout:
		return nil, context.DeadlineExceeded
	}

	var (
		rows driver.Rows
		err  error
	)
	if sq, ok := s.inner.(driver.StmtQueryContext); ok {
		rows, err = sq.QueryContext(ctx, args)
	} else {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		vals, convErr := namedValuesToValues(args)
		if convErr != nil {
			return nil, convErr
		}
		rows, err = s.inner.Query(vals) //nolint:staticcheck // Fallback for drivers implementing only driver.Stmt.
	}
	if err != nil {
		if errors.Is(err, driver.ErrBadConn) {
			s.conn.bad.Store(true)
		}
		return rows, err
	}
	return rows, nil
}

func (s *chaosStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if nvc, ok := s.inner.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	if nvc, ok := s.conn.inner.(driver.NamedValueChecker); ok {
		return nvc.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (s *chaosStmt) ColumnConverter(idx int) driver.ValueConverter {
	if cc, ok := s.inner.(driver.ColumnConverter); ok {
		return cc.ColumnConverter(idx)
	}
	return driver.DefaultParameterConverter
}

type chaosTx struct {
	inner driver.Tx
	conn  *chaosConn
}

func (tx *chaosTx) Commit() error {
	defer tx.conn.inTx.Store(false)
	if tx.conn.bad.Load() {
		_ = tx.inner.Rollback()
		return driver.ErrBadConn
	}
	fault, _, _ := tx.conn.ctrl.pop(true)
	switch fault.Kind {
	case SQLFaultBadConn:
		_ = tx.inner.Rollback()
		tx.conn.bad.Store(true)
		return driver.ErrBadConn
	case SQLFaultSerialization:
		if rbErr := tx.inner.Rollback(); rbErr != nil {
			tx.conn.bad.Store(true)
		}
		return tx.conn.ctrl.serErr()
	case SQLFaultQueryTimeout:
		if rbErr := tx.inner.Rollback(); rbErr != nil {
			tx.conn.bad.Store(true)
		}
		return context.DeadlineExceeded
	case SQLFaultAmbiguousCommit:
		err := tx.inner.Commit()
		if err != nil {
			if errors.Is(err, driver.ErrBadConn) {
				tx.conn.bad.Store(true)
			}
			return err
		}
		tx.conn.bad.Store(true)
		tx.conn.ctrl.recordAmbiguous()
		return driver.ErrBadConn
	default:
		err := tx.inner.Commit()
		if errors.Is(err, driver.ErrBadConn) {
			tx.conn.bad.Store(true)
		}
		return err
	}
}

func (tx *chaosTx) Rollback() error {
	defer tx.conn.inTx.Store(false)
	err := tx.inner.Rollback()
	if errors.Is(err, driver.ErrBadConn) {
		tx.conn.bad.Store(true)
	}
	return err
}

func namedValuesToValues(named []driver.NamedValue) ([]driver.Value, error) {
	vals := make([]driver.Value, len(named))
	for i, nv := range named {
		if nv.Name != "" {
			return nil, errors.New("chaos: underlying sql driver does not support named parameters")
		}
		vals[i] = nv.Value
	}
	return vals, nil
}

func valuesToNamedValues(vals []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(vals))
	for i, v := range vals {
		named[i] = driver.NamedValue{
			Ordinal: i + 1,
			Value:   v,
		}
	}
	return named
}

// SQLFaultAction builds a stateful.ActionSpec that enqueues a generated SQLFault onto
// the SUT's *SQLController. It is safe for both sequential stateful.Run and concurrent
// stateful.RunParallel (SQLController is mutex-guarded and never holds *homun.Source).
func SQLFaultAction[S any, M any](getCtrl func(S) *SQLController, cfg SQLFaultConfig) stateful.ActionSpec[S, M] {
	if getCtrl == nil {
		panic("chaos.SQLFaultAction: getCtrl must not be nil")
	}
	if cfg.ActionWeight < 0 {
		panic(fmt.Sprintf("chaos.SQLFaultAction: ActionWeight must not be negative (%d)", cfg.ActionWeight))
	}
	weight := cfg.ActionWeight
	if weight == 0 {
		weight = 1
	}
	return stateful.StaticRule(
		"chaos:SQLFault",
		weight,
		GenSQLFault(cfg),
		func(sut S, fault SQLFault) string {
			ctrl := getCtrl(sut)
			if ctrl == nil {
				return "no-controller"
			}
			ctrl.Enqueue(fault)
			return fault.String()
		},
		func(_ *M, _ SQLFault, _ string) error { return nil },
		stateful.RuleOpts[M, SQLFault]{
			Format: func(fault SQLFault) string {
				return fmt.Sprintf("chaos:SQLFault(%s)", fault.String())
			},
		},
	)
}

var (
	_ driver.Connector          = (*chaosConnector)(nil)
	_ driver.Connector          = (*chaosDriverConnector)(nil)
	_ driver.Driver             = (*chaosDriver)(nil)
	_ driver.Conn               = (*chaosConn)(nil)
	_ driver.ConnBeginTx        = (*chaosConn)(nil)
	_ driver.ConnPrepareContext = (*chaosConn)(nil)
	_ driver.ExecerContext      = (*chaosConn)(nil)
	_ driver.QueryerContext     = (*chaosConn)(nil)
	_ driver.NamedValueChecker  = (*chaosConn)(nil)
	_ driver.SessionResetter    = (*chaosConn)(nil)
	_ driver.Pinger             = (*chaosConn)(nil)
	_ driver.Validator          = (*chaosConn)(nil)
	_ driver.Stmt               = (*chaosStmt)(nil)
	_ driver.StmtExecContext    = (*chaosStmt)(nil)
	_ driver.StmtQueryContext   = (*chaosStmt)(nil)
	_ driver.NamedValueChecker  = (*chaosStmt)(nil)
	_ driver.ColumnConverter    = (*chaosStmt)(nil)
	_ driver.Tx                 = (*chaosTx)(nil)
)
