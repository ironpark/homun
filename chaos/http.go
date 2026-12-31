package chaos

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

const (
	defaultHTTPMaxTruncateBytes = 64
	maxHTTPBodyDrainBytes       = 64 * 1024
)

var (
	// ErrHTTPConnReset is returned by the HTTP chaos RoundTripper when HTTPFaultConnReset fires.
	ErrHTTPConnReset = errors.New("chaos: http connection reset")

	// ErrHTTPAmbiguousCommit is returned by the HTTP chaos RoundTripper when
	// HTTPFaultAmbiguousCommit fires after the upstream server succeeded.
	ErrHTTPAmbiguousCommit = errors.New("chaos: http response lost after upstream execution (ambiguous commit)")
)

var (
	defaultHTTPStatusCodes = []int{
		http.StatusServiceUnavailable,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusGatewayTimeout,
		http.StatusTooManyRequests,
	}
	defaultHTTPRetryAfterValues = []string{"", "1", "5"}
)

// HTTPFaultKind classifies an HTTP fault injected by HTTPController.
//
// Zero is HTTPFaultNone so Choice-Tape shortlex shrinking naturally eliminates
// unneeded faults toward minimal failing schedules.
type HTTPFaultKind uint8

const (
	HTTPFaultNone HTTPFaultKind = iota
	HTTPFaultStatus
	HTTPFaultConnReset
	HTTPFaultTimeout
	HTTPFaultTruncatedBody
	HTTPFaultAmbiguousCommit
)

// String returns a concise, human-readable label for k.
func (k HTTPFaultKind) String() string {
	switch k {
	case HTTPFaultNone:
		return "none"
	case HTTPFaultStatus:
		return "status"
	case HTTPFaultConnReset:
		return "conn_reset"
	case HTTPFaultTimeout:
		return "timeout"
	case HTTPFaultTruncatedBody:
		return "truncated_body"
	case HTTPFaultAmbiguousCommit:
		return "ambiguous_commit"
	default:
		return fmt.Sprintf("HTTPFaultKind(%d)", uint8(k))
	}
}

// HTTPFault describes a single fault to inject on an intercepted HTTP RoundTrip.
type HTTPFault struct {
	Kind          HTTPFaultKind
	StatusCode    int    // Used by HTTPFaultStatus (defaults to 503 when <= 0).
	TruncateBytes int    // Used by HTTPFaultTruncatedBody (clamped to >= 0).
	RetryAfter    string // Optional Retry-After header for HTTPFaultStatus.
}

// String returns a concise description of f suitable for failure reports and stateful traces.
func (f HTTPFault) String() string {
	switch f.Kind {
	case HTTPFaultNone:
		return "none"
	case HTTPFaultStatus:
		code := f.StatusCode
		if code <= 0 {
			code = http.StatusServiceUnavailable
		}
		if f.RetryAfter != "" {
			return fmt.Sprintf("status(%d, retry-after=%s)", code, f.RetryAfter)
		}
		return fmt.Sprintf("status(%d)", code)
	case HTTPFaultConnReset:
		return "conn_reset"
	case HTTPFaultTimeout:
		return "timeout"
	case HTTPFaultTruncatedBody:
		n := max(f.TruncateBytes, 0)
		return fmt.Sprintf("truncated_body(%dB)", n)
	case HTTPFaultAmbiguousCommit:
		return "ambiguous_commit"
	default:
		return f.Kind.String()
	}
}

// HTTPFaultConfig configures GenHTTPFault and HTTPFaultAction.
//
// Start from DefaultHTTPFaultConfig() and override individual fields.
// Set any weight to 0 to disable that fault kind; negative weights panic.
type HTTPFaultConfig struct {
	NoneWeight            int
	StatusWeight          int
	ConnResetWeight       int
	TimeoutWeight         int
	TruncatedBodyWeight   int
	AmbiguousCommitWeight int

	// StatusCodes lists candidate HTTP status codes for HTTPFaultStatus.
	// Empty defaults to [503, 500, 502, 504, 429].
	StatusCodes []int

	// RetryAfterValues lists candidate Retry-After header values for 429/503 responses.
	// Place "" at index 0 for minimal shrinking. Empty defaults to ["", "1", "5"].
	RetryAfterValues []string

	// MaxTruncateBytes caps TruncateBytes for HTTPFaultTruncatedBody (0 defaults to 64).
	MaxTruncateBytes int

	// ActionWeight configures the stateful action weight in HTTPFaultAction (0 defaults to 1).
	ActionWeight int
}

// DefaultHTTPFaultConfig returns a balanced, shrink-friendly HTTPFaultConfig with
// HTTPFaultNone at choice index 0 and coverage across synthetic status codes, resets,
// timeouts, truncated bodies, and ambiguous commits.
func DefaultHTTPFaultConfig() HTTPFaultConfig {
	return HTTPFaultConfig{
		NoneWeight:            6,
		StatusWeight:          2,
		ConnResetWeight:       1,
		TimeoutWeight:         1,
		TruncatedBodyWeight:   1,
		AmbiguousCommitWeight: 2,
		StatusCodes:           slices.Clone(defaultHTTPStatusCodes),
		RetryAfterValues:      slices.Clone(defaultHTTPRetryAfterValues),
		MaxTruncateBytes:      defaultHTTPMaxTruncateBytes,
		ActionWeight:          2,
	}
}

// GenHTTPFault returns a Choice-Tape generator for HTTPFault configured by cfg.
//
// With DefaultHTTPFaultConfig() (or any config with NoneWeight > 0, or all weights == 0),
// an all-zero tape decodes to HTTPFault{Kind: HTTPFaultNone} with zero extra draws.
func GenHTTPFault(cfg HTTPFaultConfig) homun.Gen[HTTPFault] {
	for _, w := range []struct {
		name string
		val  int
	}{
		{"NoneWeight", cfg.NoneWeight},
		{"StatusWeight", cfg.StatusWeight},
		{"ConnResetWeight", cfg.ConnResetWeight},
		{"TimeoutWeight", cfg.TimeoutWeight},
		{"TruncatedBodyWeight", cfg.TruncatedBodyWeight},
		{"AmbiguousCommitWeight", cfg.AmbiguousCommitWeight},
	} {
		if w.val < 0 {
			panic(fmt.Sprintf("chaos.GenHTTPFault: %s must not be negative (%d)", w.name, w.val))
		}
	}
	if cfg.MaxTruncateBytes < 0 {
		panic(fmt.Sprintf("chaos.GenHTTPFault: MaxTruncateBytes must not be negative (%d)", cfg.MaxTruncateBytes))
	}

	statusCodes := slices.Clone(cfg.StatusCodes)
	if len(statusCodes) == 0 {
		statusCodes = slices.Clone(defaultHTTPStatusCodes)
	}
	for i, code := range statusCodes {
		if code < 100 || code > 599 {
			panic(fmt.Sprintf("chaos.GenHTTPFault: StatusCodes[%d] (%d) must be in [100, 599]", i, code))
		}
	}

	retryAfters := slices.Clone(cfg.RetryAfterValues)
	if len(retryAfters) == 0 {
		retryAfters = slices.Clone(defaultHTTPRetryAfterValues)
	}

	maxTrunc := cfg.MaxTruncateBytes
	if maxTrunc == 0 {
		maxTrunc = defaultHTTPMaxTruncateBytes
	}

	var (
		kinds   []HTTPFaultKind
		weights []int
	)
	add := func(k HTTPFaultKind, w int) {
		if w > 0 {
			kinds = append(kinds, k)
			weights = append(weights, w)
		}
	}
	add(HTTPFaultNone, cfg.NoneWeight)
	add(HTTPFaultStatus, cfg.StatusWeight)
	add(HTTPFaultConnReset, cfg.ConnResetWeight)
	add(HTTPFaultTimeout, cfg.TimeoutWeight)
	add(HTTPFaultTruncatedBody, cfg.TruncatedBodyWeight)
	add(HTTPFaultAmbiguousCommit, cfg.AmbiguousCommitWeight)

	if len(kinds) == 0 {
		return gen.Const(HTTPFault{Kind: HTTPFaultNone})
	}

	truncGen := gen.IntRange(0, maxTrunc)
	statusMax := uint64(len(statusCodes) - 1)
	retryMax := uint64(len(retryAfters) - 1)

	return homun.Custom(func(s *homun.Source) HTTPFault {
		idx := s.DrawWeighted(weights)
		kind := kinds[idx]
		switch kind {
		case HTTPFaultNone:
			return HTTPFault{Kind: HTTPFaultNone}
		case HTTPFaultStatus:
			code := statusCodes[s.DrawUint64(statusMax)]
			retryAfter := ""
			if code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable {
				retryAfter = retryAfters[s.DrawUint64(retryMax)]
			}
			return HTTPFault{
				Kind:       HTTPFaultStatus,
				StatusCode: code,
				RetryAfter: retryAfter,
			}
		case HTTPFaultTruncatedBody:
			return HTTPFault{
				Kind:          HTTPFaultTruncatedBody,
				TruncateBytes: s.Draw(truncGen),
			}
		default:
			return HTTPFault{Kind: kind}
		}
	})
}

// HTTPStats snapshots fault-injection counters observed by an HTTPController.
type HTTPStats struct {
	Total     int
	Injected  int
	Ambiguous int
	ByKind    map[HTTPFaultKind]int
}

// HTTPController manages a mutex-guarded FIFO fault schedule for wrapped http.RoundTripper
// transports. It never holds a *homun.Source and is safe for concurrent use across
// goroutines and homun.WithWorkers(n > 1).
type HTTPController struct {
	mu        sync.Mutex
	queue     []HTTPFault
	head      int
	total     int
	injected  int
	ambiguous int
	byKind    map[HTTPFaultKind]int
}

// NewHTTPController creates a new HTTPController pre-populated with schedule.
func NewHTTPController(schedule ...HTTPFault) *HTTPController {
	c := &HTTPController{
		byKind: make(map[HTTPFaultKind]int),
	}
	if len(schedule) > 0 {
		c.queue = slices.Clone(schedule)
	}
	return c
}

// SetSchedule replaces the pending fault queue with a defensive copy of faults.
func (c *HTTPController) SetSchedule(faults ...HTTPFault) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.head = 0
	if len(faults) == 0 {
		c.queue = nil
		return
	}
	c.queue = slices.Clone(faults)
}

// Enqueue appends fault to the end of the pending fault queue.
func (c *HTTPController) Enqueue(fault HTTPFault) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = append(c.queue, fault)
}

// Clear removes all pending faults from the queue without resetting Stats.
func (c *HTTPController) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queue = nil
	c.head = 0
}

// Stats returns a thread-safe snapshot of fault-injection statistics.
func (c *HTTPController) Stats() HTTPStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	byKind := make(map[HTTPFaultKind]int, len(c.byKind))
	maps.Copy(byKind, c.byKind)
	return HTTPStats{
		Total:     c.total,
		Injected:  c.injected,
		Ambiguous: c.ambiguous,
		ByKind:    byKind,
	}
}

// Wrap returns an http.RoundTripper that injects faults scheduled on c around base.
// If base is nil, http.DefaultTransport is used.
func (c *HTTPController) Wrap(base http.RoundTripper) http.RoundTripper {
	if c == nil {
		panic("chaos: HTTPController.Wrap called on nil controller")
	}
	if base == nil {
		base = http.DefaultTransport
	}
	return &chaosRoundTripper{
		ctrl: c,
		base: base,
	}
}

func (c *HTTPController) recordKindLocked(k HTTPFaultKind) {
	if c.byKind == nil {
		c.byKind = make(map[HTTPFaultKind]int)
	}
	c.byKind[k]++
}

func (c *HTTPController) pop() HTTPFault {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.total++
	if c.head >= len(c.queue) {
		c.recordKindLocked(HTTPFaultNone)
		return HTTPFault{Kind: HTTPFaultNone}
	}
	f := c.queue[c.head]
	c.queue[c.head] = HTTPFault{}
	c.head++
	if c.head >= len(c.queue) {
		c.queue = nil
		c.head = 0
	} else if c.head > 64 && c.head*2 >= len(c.queue) {
		rem := make([]HTTPFault, len(c.queue)-c.head)
		copy(rem, c.queue[c.head:])
		c.queue = rem
		c.head = 0
	}

	switch f.Kind {
	case HTTPFaultStatus, HTTPFaultConnReset, HTTPFaultTimeout:
		c.injected++
		c.recordKindLocked(f.Kind)
	case HTTPFaultTruncatedBody, HTTPFaultAmbiguousCommit:
		// Recorded after upstream base.RoundTrip succeeds.
	default:
		c.recordKindLocked(HTTPFaultNone)
		return HTTPFault{Kind: HTTPFaultNone}
	}
	return f
}

func (c *HTTPController) recordTruncated() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.injected++
	c.recordKindLocked(HTTPFaultTruncatedBody)
}

func (c *HTTPController) recordAmbiguous() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.injected++
	c.ambiguous++
	c.recordKindLocked(HTTPFaultAmbiguousCommit)
}

type chaosRoundTripper struct {
	ctrl *HTTPController
	base http.RoundTripper
}

func (rt *chaosRoundTripper) CloseIdleConnections() {
	if c, ok := rt.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

func closeReqBody(req *http.Request) {
	if req != nil && req.Body != nil {
		_ = req.Body.Close()
	}
}

func (rt *chaosRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	fault := rt.ctrl.pop()
	switch fault.Kind {
	case HTTPFaultNone:
		return rt.base.RoundTrip(req)

	case HTTPFaultStatus:
		closeReqBody(req)
		code := fault.StatusCode
		if code <= 0 {
			code = http.StatusServiceUnavailable
		}
		hdr := make(http.Header)
		if fault.RetryAfter != "" {
			hdr.Set("Retry-After", fault.RetryAfter)
		}
		statusText := http.StatusText(code)
		status := fmt.Sprintf("%d %s", code, statusText)
		if statusText == "" {
			status = fmt.Sprintf("%d", code)
		}
		noBody := (req != nil && req.Method == http.MethodHead) ||
			(code >= 100 && code < 200) ||
			code == http.StatusNoContent ||
			code == http.StatusNotModified
		if noBody {
			return &http.Response{
				Status:        status,
				StatusCode:    code,
				Proto:         "HTTP/1.1",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header:        hdr,
				Body:          http.NoBody,
				ContentLength: 0,
				Request:       req,
			}, nil
		}
		hdr.Set("Content-Type", "text/plain; charset=utf-8")
		bodyText := status + "\n"
		return &http.Response{
			Status:        status,
			StatusCode:    code,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        hdr,
			Body:          io.NopCloser(strings.NewReader(bodyText)),
			ContentLength: int64(len(bodyText)),
			Request:       req,
		}, nil

	case HTTPFaultConnReset:
		closeReqBody(req)
		return nil, ErrHTTPConnReset

	case HTTPFaultTimeout:
		closeReqBody(req)
		return nil, context.DeadlineExceeded

	case HTTPFaultTruncatedBody:
		resp, err := rt.base.RoundTrip(req)
		if err != nil {
			return resp, err
		}
		rt.ctrl.recordTruncated()
		if resp == nil {
			return nil, io.ErrUnexpectedEOF
		}
		body := resp.Body
		if body == nil {
			body = http.NoBody
		}
		resp.Body = &truncatedReadCloser{
			rc:        body,
			remaining: max(fault.TruncateBytes, 0),
		}
		return resp, nil

	case HTTPFaultAmbiguousCommit:
		resp, err := rt.base.RoundTrip(req)
		if err != nil {
			return resp, err
		}
		if resp != nil && resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHTTPBodyDrainBytes))
			_ = resp.Body.Close()
		}
		rt.ctrl.recordAmbiguous()
		return nil, ErrHTTPAmbiguousCommit

	default:
		return rt.base.RoundTrip(req)
	}
}

type truncatedReadCloser struct {
	mu        sync.Mutex
	rc        io.ReadCloser
	remaining int
	reading   bool
	closed    bool
	closeOnce sync.Once
	closeErr  error
}

func (t *truncatedReadCloser) Read(p []byte) (int, error) {
	t.mu.Lock()
	if t.remaining <= 0 {
		t.mu.Unlock()
		return 0, io.ErrUnexpectedEOF
	}
	if len(p) == 0 {
		t.mu.Unlock()
		return 0, nil
	}
	buf := p
	if len(buf) > t.remaining {
		buf = p[:t.remaining]
	}
	t.reading = true
	t.mu.Unlock()

	n, err := t.rc.Read(buf)

	t.mu.Lock()
	t.remaining -= n
	t.reading = false
	t.mu.Unlock()

	if errors.Is(err, io.EOF) {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func (t *truncatedReadCloser) Close() error {
	t.closeOnce.Do(func() {
		t.mu.Lock()
		t.closed = true
		shouldDrain := !t.reading && t.remaining == 0
		t.mu.Unlock()
		if shouldDrain {
			_, _ = io.Copy(io.Discard, io.LimitReader(t.rc, maxHTTPBodyDrainBytes))
		}
		t.closeErr = t.rc.Close()
	})
	return t.closeErr
}

// HTTPFaultAction builds a stateful.ActionSpec that enqueues a generated HTTPFault onto
// the SUT's *HTTPController. It is safe for both sequential stateful.Run and concurrent
// stateful.RunParallel (HTTPController is mutex-guarded and never holds *homun.Source).
func HTTPFaultAction[S any, M any](getCtrl func(S) *HTTPController, cfg HTTPFaultConfig) stateful.ActionSpec[S, M] {
	if getCtrl == nil {
		panic("chaos.HTTPFaultAction: getCtrl must not be nil")
	}
	if cfg.ActionWeight < 0 {
		panic(fmt.Sprintf("chaos.HTTPFaultAction: ActionWeight must not be negative (%d)", cfg.ActionWeight))
	}
	weight := cfg.ActionWeight
	if weight == 0 {
		weight = 1
	}
	return stateful.StaticRule(
		"chaos:HTTPFault",
		weight,
		GenHTTPFault(cfg),
		func(sut S, fault HTTPFault) string {
			ctrl := getCtrl(sut)
			if ctrl == nil {
				return "no-controller"
			}
			ctrl.Enqueue(fault)
			return fault.String()
		},
		func(_ *M, _ HTTPFault, _ string) error { return nil },
		stateful.RuleOpts[M, HTTPFault]{
			Format: func(fault HTTPFault) string {
				return fmt.Sprintf("chaos:HTTPFault(%s)", fault.String())
			},
		},
	)
}
