package sim

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// PipeHTTP is an in-process streaming http.RoundTripper backed by io.Pipe with zero OS sockets.
// It is safe to use inside homun.SyncTest / testing/synctest bubbles, supports http.Flusher
// streaming (SSE, ConnectRPC, gRPC-style streams), propagates response-body closure and
// Close() to handler request contexts, and tracks every in-flight handler goroutine for
// deterministic bubble-safe teardown.
type PipeHTTP struct {
	handler http.Handler

	mu     sync.Mutex
	closed atomic.Bool
	nextID uint64
	active map[uint64]*pipeActiveReq

	wg sync.WaitGroup
}

type pipeActiveReq struct {
	cancel context.CancelFunc
	pr     *io.PipeReader
}

var _ http.RoundTripper = (*PipeHTTP)(nil)

// NewPipeHTTP creates a new in-process streaming PipeHTTP round-tripper serving handler.
// Panics if handler is nil.
func NewPipeHTTP(handler http.Handler) *PipeHTTP {
	if handler == nil {
		panic("sim.NewPipeHTTP: handler must not be nil")
	}
	return &PipeHTTP{
		handler: handler,
		active:  make(map[uint64]*pipeActiveReq),
	}
}

// Client returns an *http.Client configured to use p as its Transport.
func (p *PipeHTTP) Client() *http.Client {
	if p == nil {
		panic("sim.PipeHTTP.Client: nil PipeHTTP")
	}
	return &http.Client{Transport: p}
}

// Wait blocks until all active in-flight handler goroutines have exited.
func (p *PipeHTTP) Wait() {
	if p == nil {
		return
	}
	p.wg.Wait()
}

// Close cancels all in-flight request contexts, closes active response pipes, rejects future
// RoundTrip calls, and waits for all handler goroutines to exit. Safe to call multiple times.
func (p *PipeHTTP) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	p.closed.Store(true)
	active := make([]*pipeActiveReq, 0, len(p.active))
	for _, req := range p.active {
		active = append(active, req)
	}
	clear(p.active)
	p.mu.Unlock()

	for _, req := range active {
		req.cancel()
		_ = req.pr.CloseWithError(net.ErrClosed)
	}
	p.wg.Wait()
	return nil
}

// RoundTrip executes req against p's http.Handler over an in-process io.Pipe.
// It unblocks as soon as the handler writes a status code, writes its first body byte,
// calls Flush on http.Flusher, or returns.
func (p *PipeHTTP) RoundTrip(req *http.Request) (*http.Response, error) {
	if p == nil {
		return nil, errors.New("sim.PipeHTTP.RoundTrip: nil PipeHTTP")
	}
	if req == nil {
		return nil, errors.New("sim.PipeHTTP.RoundTrip: nil request")
	}
	closeReqBody := func() {
		if req.Body != nil {
			_ = req.Body.Close()
		}
	}

	p.mu.Lock()
	if p.closed.Load() {
		p.mu.Unlock()
		closeReqBody()
		return nil, net.ErrClosed
	}

	reqCtx, cancel := context.WithCancel(req.Context())
	if err := reqCtx.Err(); err != nil {
		p.mu.Unlock()
		cancel()
		closeReqBody()
		return nil, err
	}

	pr, pw := io.Pipe()
	p.nextID++
	reqID := p.nextID
	p.active[reqID] = &pipeActiveReq{
		cancel: cancel,
		pr:     pr,
	}

	clonedReq := req.Clone(reqCtx)
	if clonedReq.Body == nil {
		clonedReq.Body = http.NoBody
	}
	if clonedReq.Proto == "" {
		clonedReq.Proto = "HTTP/1.1"
		clonedReq.ProtoMajor = 1
		clonedReq.ProtoMinor = 1
	}
	if clonedReq.Host == "" && clonedReq.URL != nil {
		clonedReq.Host = clonedReq.URL.Host
	}
	if clonedReq.RequestURI == "" && clonedReq.URL != nil {
		clonedReq.RequestURI = clonedReq.URL.RequestURI()
	}
	if clonedReq.RemoteAddr == "" {
		clonedReq.RemoteAddr = "sim-pipe:0"
	}

	rw := &pipeResponseWriter{
		header:       make(http.Header),
		respTrailer:  make(http.Header),
		suppressBody: clonedReq.Method == http.MethodHead,
		pw:           pw,
		headerReady:  make(chan struct{}),
	}

	p.wg.Go(func() {
		var panicVal any
		exitedNormally := false
		defer func() {
			if clonedReq.Body != nil {
				_ = clonedReq.Body.Close()
			}
			if !exitedNormally {
				var err error
				switch {
				case panicVal == http.ErrAbortHandler:
					err = http.ErrAbortHandler
				case panicVal != nil:
					err = fmt.Errorf("sim.PipeHTTP: handler panic: %v", panicVal)
				default:
					err = errors.New("sim.PipeHTTP: handler exited via runtime.Goexit")
				}
				rw.failBeforeHeaders(err)
				_ = pw.CloseWithError(err)
			} else if !rw.wroteHeader {
				if p.closed.Load() {
					rw.failBeforeHeaders(net.ErrClosed)
					_ = pw.CloseWithError(net.ErrClosed)
				} else if err := reqCtx.Err(); err != nil {
					rw.failBeforeHeaders(err)
					_ = pw.CloseWithError(err)
				} else {
					rw.commit(http.StatusOK)
					rw.populateTrailers()
					_ = pw.Close()
				}
			} else {
				rw.populateTrailers()
				_ = pw.Close()
			}
			p.mu.Lock()
			delete(p.active, reqID)
			p.mu.Unlock()
			cancel()
		}()
		func() {
			defer func() {
				if r := recover(); r != nil {
					panicVal = r
				}
			}()
			p.handler.ServeHTTP(rw, clonedReq)
			exitedNormally = true
		}()
	})
	p.mu.Unlock()

	buildResponse := func() (*http.Response, error) {
		if rw.handlerErr != nil {
			cancel()
			_ = pr.CloseWithError(rw.handlerErr)
			return nil, rw.handlerErr
		}
		cl := int64(-1)
		if clStr := rw.snapHeader.Get("Content-Length"); clStr != "" {
			if n, err := strconv.ParseInt(clStr, 10, 64); err == nil && n >= 0 {
				cl = n
			}
		}
		return &http.Response{
			Status:        fmt.Sprintf("%d %s", rw.statusCode, http.StatusText(rw.statusCode)),
			StatusCode:    rw.statusCode,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        rw.snapHeader,
			Body:          &pipeResponseBody{pr: pr, cancel: cancel},
			ContentLength: cl,
			Request:       req,
			Trailer:       rw.respTrailer,
		}, nil
	}

	select {
	case <-rw.headerReady:
		return buildResponse()
	case <-reqCtx.Done():
		// The handler goroutine's defer closes rw.headerReady and then calls cancel(),
		// so both channels can be ready simultaneously when a fast handler returns or
		// panics before RoundTrip enters select. Prefer the committed header/error
		// unless the caller's own context was canceled or PipeHTTP was closed.
		select {
		case <-rw.headerReady:
			if req.Context().Err() == nil && !p.closed.Load() {
				return buildResponse()
			}
		default:
		}
		err := reqCtx.Err()
		if p.closed.Load() {
			err = net.ErrClosed
		}
		cancel()
		_ = pr.CloseWithError(err)
		return nil, err
	}
}

type pipeResponseWriter struct {
	header       http.Header
	snapHeader   http.Header
	respTrailer  http.Header
	trailerKeys  []string
	statusCode   int
	wroteHeader  bool
	suppressBody bool
	handlerErr   error

	pw          *io.PipeWriter
	headerReady chan struct{}
	commitOnce  sync.Once
}

var _ http.Flusher = (*pipeResponseWriter)(nil)

func (w *pipeResponseWriter) Header() http.Header {
	return w.header
}

func (w *pipeResponseWriter) WriteHeader(statusCode int) {
	if statusCode < 100 || statusCode > 999 {
		panic(fmt.Sprintf("sim.PipeHTTP: invalid WriteHeader code %d", statusCode))
	}
	if statusCode >= 100 && statusCode <= 199 && statusCode != http.StatusSwitchingProtocols {
		return
	}
	w.commit(statusCode)
}

func (w *pipeResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		if w.header.Get("Content-Type") == "" && len(b) > 0 {
			w.header.Set("Content-Type", http.DetectContentType(b))
		}
		w.commit(http.StatusOK)
	}
	if w.suppressBody {
		return len(b), nil
	}
	return w.pw.Write(b)
}

func (w *pipeResponseWriter) Flush() {
	if !w.wroteHeader {
		w.commit(http.StatusOK)
	}
}

func (w *pipeResponseWriter) commit(statusCode int) {
	w.commitOnce.Do(func() {
		w.wroteHeader = true
		w.statusCode = statusCode
		w.snapHeader = w.header.Clone()
		for _, tv := range w.snapHeader.Values("Trailer") {
			for key := range strings.SplitSeq(tv, ",") {
				key = http.CanonicalHeaderKey(strings.TrimSpace(key))
				if key != "" {
					w.trailerKeys = append(w.trailerKeys, key)
					w.respTrailer[key] = nil
				}
			}
		}
		close(w.headerReady)
	})
}

func (w *pipeResponseWriter) failBeforeHeaders(err error) {
	w.commitOnce.Do(func() {
		w.handlerErr = err
		close(w.headerReady)
	})
}

func (w *pipeResponseWriter) populateTrailers() {
	for _, key := range w.trailerKeys {
		if vals, ok := w.header[key]; ok {
			w.respTrailer[key] = append([]string(nil), vals...)
		}
	}
	for k, vals := range w.header {
		if trimmed, ok := strings.CutPrefix(k, http.TrailerPrefix); ok && trimmed != "" {
			w.respTrailer[http.CanonicalHeaderKey(trimmed)] = append([]string(nil), vals...)
		}
	}
}

type pipeResponseBody struct {
	pr       *io.PipeReader
	cancel   context.CancelFunc
	closeErr error
	once     sync.Once
}

func (b *pipeResponseBody) Read(p []byte) (int, error) {
	return b.pr.Read(p)
}

func (b *pipeResponseBody) Close() error {
	b.once.Do(func() {
		b.cancel()
		b.closeErr = b.pr.Close()
	})
	return b.closeErr
}

// HTTPServerFixture manages an *http.Server bound to a simulated Transport Listener with
// deterministic, bubble-safe shutdown that joins the Serve goroutine, per-connection serve
// goroutines, and all active HTTP handler goroutines.
type HTTPServerFixture struct {
	Server   *http.Server
	Listener *Listener
	Addr     string

	baseCancel context.CancelFunc

	closeOnce sync.Once
	closeErr  error

	handlerMu sync.Mutex
	closed    bool
	handlerWG sync.WaitGroup

	connMu       sync.Mutex
	closing      bool
	conns        map[net.Conn]bool
	simConns     map[*Conn]struct{}
	resetTargets map[*Conn]struct{}
	connWG       sync.WaitGroup

	serveWG sync.WaitGroup
}

func sortSimConns(conns []*Conn) {
	slices.SortFunc(conns, func(a, b *Conn) int {
		if c := cmp.Compare(a.connID, b.connID); c != 0 {
			return c
		}
		if a.fromClient == b.fromClient {
			return 0
		}
		if a.fromClient {
			return -1
		}
		return 1
	})
}

func (f *HTTPServerFixture) abortOwnedConns(clearAll bool) {
	f.connMu.Lock()
	toReset := make([]*Conn, 0, len(f.resetTargets))
	for sc := range f.resetTargets {
		toReset = append(toReset, sc)
	}
	clear(f.resetTargets)

	toAbort := make([]*Conn, 0, len(f.simConns))
	for sc := range f.simConns {
		toAbort = append(toAbort, sc)
	}
	if clearAll {
		clear(f.simConns)
	}
	f.connMu.Unlock()

	sortSimConns(toReset)
	for _, sc := range toReset {
		sc.injectReset(true)
	}
	sortSimConns(toAbort)
	for _, sc := range toAbort {
		sc.forceAbort(net.ErrClosed)
	}
}

// Close idempotently tears down the HTTP server fixture: cancels the server base context,
// closes Server and Listener, resets and aborts only connections accepted by this fixture
// (leaving other servers or outbound client connections on the same node untouched), and waits
// for the Serve loop, per-connection serve loops, and all tracked in-flight HTTP handlers to exit.
func (f *HTTPServerFixture) Close() error {
	if f == nil {
		return nil
	}
	f.closeOnce.Do(func() {
		f.handlerMu.Lock()
		f.closed = true
		f.handlerMu.Unlock()

		f.connMu.Lock()
		f.closing = true
		for c := range f.conns {
			if sc, ok := c.(*Conn); ok {
				f.resetTargets[sc] = struct{}{}
			}
		}
		f.connMu.Unlock()

		if f.baseCancel != nil {
			f.baseCancel()
		}
		if f.Server != nil {
			f.closeErr = f.Server.Close()
		}
		if f.Listener != nil {
			_ = f.Listener.Close()
		}
		f.abortOwnedConns(false)
		f.serveWG.Wait()
		f.connWG.Wait()
		f.handlerWG.Wait()
		f.abortOwnedConns(true)
	})
	return f.closeErr
}

// ServeHTTP starts an *http.Server listening on (node, port) over tr and returns an
// HTTPServerFixture whose Close() performs bubble-safe teardown (canceling request contexts,
// closing Server/Listener, resetting this fixture's connections, and joining Serve and all
// in-flight handlers).
// If port == 0, an ephemeral port is allocated deterministically.
// Panics if tr is nil, handler is nil, or node is unknown.
func (tr *Transport) ServeHTTP(node NodeID, port int, handler http.Handler) (*HTTPServerFixture, error) {
	if tr == nil {
		panic("sim.Transport.ServeHTTP: nil Transport")
	}
	if handler == nil {
		panic("sim.Transport.ServeHTTP: handler must not be nil")
	}
	_ = tr.mustNode("ServeHTTP", node)
	if port < 0 || port > 65535 {
		return nil, &net.OpError{
			Op:  "listen",
			Net: "sim-tcp",
			Err: fmt.Errorf("sim: invalid port %d", port),
		}
	}

	ln, err := tr.Listen(node, uint16(port))
	if err != nil {
		return nil, err
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	fix := &HTTPServerFixture{
		Listener:     ln,
		Addr:         ln.Addr().String(),
		baseCancel:   baseCancel,
		conns:        make(map[net.Conn]bool),
		simConns:     make(map[*Conn]struct{}),
		resetTargets: make(map[*Conn]struct{}),
	}

	wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fix.handlerMu.Lock()
		if fix.closed {
			fix.handlerMu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fix.handlerWG.Add(1)
		fix.handlerMu.Unlock()
		defer fix.handlerWG.Done()
		handler.ServeHTTP(w, r)
	})

	srv := &http.Server{
		Handler: wrapped,
		BaseContext: func(net.Listener) context.Context {
			return baseCtx
		},
		ConnState: func(c net.Conn, state http.ConnState) {
			fix.connMu.Lock()
			switch state {
			case http.StateNew:
				if !fix.conns[c] {
					fix.conns[c] = true
					fix.connWG.Add(1)
				}
				if sc, ok := c.(*Conn); ok {
					fix.simConns[sc] = struct{}{}
					if fix.closing {
						fix.resetTargets[sc] = struct{}{}
					}
				}
			case http.StateClosed, http.StateHijacked:
				if fix.conns[c] {
					delete(fix.conns, c)
					fix.connWG.Done()
				}
			}
			fix.connMu.Unlock()
		},
	}
	fix.Server = srv

	fix.serveWG.Go(func() {
		_ = srv.Serve(ln)
	})
	return fix, nil
}

// HTTPClient builds an *http.Client dialed from node `from` over tr with keep-alives enabled.
// Call client.CloseIdleConnections() (or tr.Close()) before exiting a synctest bubble so
// pooled keep-alive transport goroutines exit cleanly.
// Panics if tr is nil or from is unknown.
func (tr *Transport) HTTPClient(from NodeID, timeout time.Duration) *http.Client {
	if tr == nil {
		panic("sim.Transport.HTTPClient: nil Transport")
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:       tr.Dialer(from),
			DisableKeepAlives: false,
		},
	}
}
