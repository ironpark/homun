// Package chaos provides Choice-Tape shrinkable fault-injection adapters for real
// net/http (http.RoundTripper) and database/sql/driver (driver.Connector / driver.Driver)
// backends using 100% Go standard library packages.
//
// Concurrency and Replay Contract:
//
// Both HTTPController and SQLController draw faults from a mutex-guarded schedule that is
// either pre-drawn from a Choice-Tape generator (GenHTTPFault / GenSQLFault) or dynamically
// enqueued by stateful actions (HTTPFaultAction / SQLFaultAction). Neither adapter ever holds
// a *homun.Source inside http.RoundTripper or database/sql/driver.Conn, guaranteeing full
// -race safety under concurrent HTTP requests, database/sql connection pooling, and parallel
// homun.WithWorkers(n > 1) execution.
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
// or underlying database transaction commit first, then return a transport/connection error
// (ErrHTTPAmbiguousCommit / driver.ErrBadConn) when the operation succeeded on the server.
// This directly exercises client retry logic and idempotency keys.
package chaos
