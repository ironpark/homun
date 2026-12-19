package sim

import (
	"context"
	"net/http"
	"time"

	"github.com/ironpark/homun/internal/goregistry"
)

// NodeEnv bundles the per-node deterministic simulation handles bound to a goroutine via
// WithNode and inherited across child goroutines via Go, BindFunc, AfterFunc, or sched.Go /
// sched.WaitGroup.Go / sched.AfterFunc / sched.Tracked.
//
// Any field may be nil to fall back to the next resolution layer (process-wide Bind*
// bindings or Go's host standard library).
type NodeEnv struct {
	ID        NodeID
	Disk      *Disk
	Clock     *NodeClock
	Transport *NodeTransport
	Rand      *Rand
}

// WithNode binds env to the calling goroutine for the dynamic extent of fn, supporting
// nested WithNode scopes via LIFO restore. Restores the previous binding (or unbinds) on
// normal return, panic, or runtime.Goexit().
//
// Panics if env or fn is nil.
func WithNode(env *NodeEnv, fn func()) {
	if env == nil {
		panic("sim.WithNode: env must not be nil")
	}
	if fn == nil {
		panic("sim.WithNode: fn must not be nil")
	}
	_, pop := goregistry.PushNode(env)
	defer pop()
	fn()
}

// CurrentNode returns the *NodeEnv bound to the calling goroutine, or nil if unbound.
// Fast-paths to nil via a single atomic load (~1ns) when no goroutine has a NodeEnv bound.
func CurrentNode() *NodeEnv {
	if !goregistry.NodeActive() {
		return nil
	}
	v, ok := goregistry.LookupNode()
	if !ok || v == nil {
		return nil
	}
	return v.(*NodeEnv)
}

// BindFunc captures CurrentNode() at call time and returns a wrapper that executes fn
// inside WithNode(env, fn). If no NodeEnv is bound on the calling goroutine (or fn is nil),
// BindFunc returns fn unchanged.
func BindFunc(fn func()) func() {
	if fn == nil {
		return nil
	}
	env := CurrentNode()
	if env == nil {
		return fn
	}
	return func() {
		WithNode(env, fn)
	}
}

// Go spawns fn in a new goroutine that inherits the calling goroutine's current NodeEnv
// (if any). Panics if fn is nil.
func Go(fn func()) {
	if fn == nil {
		panic("sim.Go: fn must not be nil")
	}
	go BindFunc(fn)()
}

// AfterFunc registers fn with context.AfterFunc while preserving the calling goroutine's
// current NodeEnv when fn executes. Passing fn == nil preserves stdlib context.AfterFunc
// semantics.
func AfterFunc(ctx context.Context, fn func()) (stop func() bool) {
	if fn == nil {
		return context.AfterFunc(ctx, nil)
	}
	return context.AfterFunc(ctx, BindFunc(fn))
}

// TimeAfterFunc wraps stdlib time.AfterFunc while preserving the calling goroutine's current
// NodeEnv when fn executes. Passing fn == nil preserves Go 1.27 stdlib semantics.
func TimeAfterFunc(d time.Duration, fn func()) *time.Timer {
	if fn == nil {
		return time.AfterFunc(d, nil)
	}
	return time.AfterFunc(d, BindFunc(fn))
}

// WrapHTTPHandler wraps h so every incoming ServeHTTP call executes inside WithNode(env, ...).
//
// Go's stdlib net/http.Server spawns per-connection goroutines inside the standard library,
// which are outside user-code overlay instrumentation; WrapHTTPHandler re-establishes env on
// each request goroutine so injected os/time/rand/net calls inside HTTP handlers resolve to env.
//
// Panics if env or h is nil.
func WrapHTTPHandler(env *NodeEnv, h http.Handler) http.Handler {
	if env == nil {
		panic("sim.WrapHTTPHandler: env must not be nil")
	}
	if h == nil {
		panic("sim.WrapHTTPHandler: handler must not be nil")
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		WithNode(env, func() {
			h.ServeHTTP(w, r)
		})
	})
}

// NewHTTPTransport constructs a dedicated *http.Transport wired to env.Transport so HTTP
// requests from env's node route over sim.Transport without sharing idle connection pools
// across cluster nodes.
//
// Panics if env or env.Transport is nil.
func NewHTTPTransport(env *NodeEnv) *http.Transport {
	if env == nil {
		panic("sim.NewHTTPTransport: env must not be nil")
	}
	if env.Transport == nil || env.Transport.tr == nil {
		panic("sim.NewHTTPTransport: env.Transport must not be nil")
	}
	return &http.Transport{
		DialContext: env.Transport.DialContext,
	}
}

// NewHTTPClient constructs an *http.Client backed by NewHTTPTransport(env).
// Panics if env or env.Transport is nil.
func NewHTTPClient(env *NodeEnv) *http.Client {
	return &http.Client{
		Transport: NewHTTPTransport(env),
	}
}
