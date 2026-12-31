// Package chaos provides Choice-Tape shrinkable fault-injection adapters for custom domain
// interfaces (Controller[F], FaultAction) as well as real net/http (http.RoundTripper) and
// database/sql/driver (driver.Connector / driver.Driver) backends using 100% Go standard library.
//
// Concurrency and Replay Contract:
//
// Controller[F], HTTPController, and SQLController draw faults from a mutex-guarded schedule
// that is either pre-drawn from a Choice-Tape generator (GenHTTPFault / GenSQLFault) or
// dynamically enqueued by stateful actions (FaultAction / HTTPFaultAction / SQLFaultAction).
// None of these adapters ever hold a *homun.Source inside callback/transport/driver methods,
// guaranteeing full -race safety under concurrent HTTP requests, database/sql connection
// pooling, and parallel homun.WithWorkers(n > 1) execution.
//
// Shortlex Shrinking:
//
// Both HTTPFaultKind and SQLFaultKind assign 0 to the no-op fault (HTTPFaultNone / SQLFaultNone),
// and DefaultHTTPFaultConfig / DefaultSQLFaultConfig place the no-op fault at choice index 0 so
// Choice-Tape shortlex shrinking automatically strips unneeded faults down to minimal failing
// schedules with strict v1: replay tokens.
//
// Ambiguous Commits:
//
// HTTPFaultAmbiguousCommit and SQLFaultAmbiguousCommit execute the real upstream HTTP request
// or underlying database operation first, then return an error when the operation succeeded on
// the server: ErrHTTPAmbiguousCommit for HTTP, driver.ErrBadConn for sql tx.Commit, and
// ErrSQLAmbiguousCommit for autocommit ExecContext/Stmt.ExecContext (preventing database/sql's
// silent retry loop). This directly exercises client retry logic and idempotency keys.
package chaos
