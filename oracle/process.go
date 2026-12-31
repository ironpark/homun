// Package oracle provides a stdlib-only external subprocess oracle manager for
// differential testing with github.com/ironpark/homun.
//
// Process[Req, Resp] runs a persistent line-delimited JSON (JSONL) child process
// (such as a Python, Rust, or C++ reference specification), manages per-call timeouts,
// captures bounded stderr tails for crash diagnostics, automatically restarts crashed
// workers across shrinking iterations, and integrates directly with
// homun.CheckDiffWithFixture and homun.WithWorkers(n).
package oracle

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
)

const (
	defaultCallTimeout    = 10 * time.Second
	defaultMaxLineBytes   = 16 * 1024 * 1024 // 16 MiB
	defaultMaxStderrBytes = 16 * 1024        // 16 KiB
	gracefulExitWait      = 250 * time.Millisecond
	readerJoinTimeout     = 2 * time.Second
)

var (
	// ErrTimeout is returned when a Call or startup ReadyLine wait exceeds its deadline.
	ErrTimeout = errors.New("oracle: call timed out")
	// ErrCrash is returned when the subprocess exits unexpectedly or breaks its stdin/stdout pipe.
	ErrCrash = errors.New("oracle: subprocess exited unexpectedly")
	// ErrDecode is returned when a response line exceeds MaxLineBytes or is invalid JSON.
	ErrDecode = errors.New("oracle: malformed JSON response")
	// ErrEncode is returned when marshaling a request to JSON fails.
	ErrEncode = errors.New("oracle: failed to marshal request")
	// ErrClosed is returned when Call is invoked after Close, or after a fault when NoAutoRestart is true.
	ErrClosed = errors.New("oracle: process closed")
)

type oracleInfraError struct {
	err error
}

func (e *oracleInfraError) Error() string      { return e.err.Error() }
func (e *oracleInfraError) Unwrap() error      { return e.err }
func (e *oracleInfraError) IsInfraError() bool { return true }

func wrapInfraError(id string, err error) error {
	return &oracleInfraError{err: homun.WithFailureID(id, err)}
}

// ProcessConfig configures a persistent JSONL external oracle subprocess.
type ProcessConfig struct {
	// Command is the executable path or name to launch (required).
	Command string
	// Args are optional arguments passed to Command.
	Args []string
	// Dir is the optional working directory for the subprocess.
	Dir string
	// Env specifies optional extra KEY=VALUE entries appended to os.Environ().
	Env []string
	// CallTimeout caps wall-clock duration per Call (default 10s when <= 0).
	CallTimeout time.Duration
	// StartupTimeout caps waiting for ReadyLine after spawn (default CallTimeout when <= 0).
	StartupTimeout time.Duration
	// ReadyLine, if non-empty, causes Start and automatic restarts to read stdout lines
	// until a line equals ReadyLine (trimmed of \r\n) before serving Calls.
	ReadyLine string
	// MaxLineBytes caps a single JSONL response line (default 16 MiB when <= 0).
	MaxLineBytes int
	// MaxStderrBytes caps retained trailing stderr bytes for crash diagnostics (default 16 KiB when <= 0).
	MaxStderrBytes int
	// NoAutoRestart disables automatic lazy restart after a crash or timeout.
	// By default (false), a crashed or timed-out subprocess is reaped immediately and
	// respawned lazily on the next Call so shrinking and subsequent checks proceed cleanly.
	// When true, subsequent Calls after a fault return ErrClosed (FailureID "oracle:closed")
	// rather than repeating oracle:crash/oracle:timeout so SameFailure shrinking cannot falsely
	// accept non-crashing tapes.
	NoAutoRestart bool
}

func (c ProcessConfig) normalized() (ProcessConfig, error) {
	if strings.TrimSpace(c.Command) == "" {
		return c, errors.New("oracle: ProcessConfig.Command must not be empty")
	}
	if c.CallTimeout <= 0 {
		c.CallTimeout = defaultCallTimeout
	}
	if c.StartupTimeout <= 0 {
		c.StartupTimeout = c.CallTimeout
	}
	if c.MaxLineBytes <= 0 {
		c.MaxLineBytes = defaultMaxLineBytes
	}
	if c.MaxStderrBytes <= 0 {
		c.MaxStderrBytes = defaultMaxStderrBytes
	}
	return c, nil
}

type stderrTail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newStderrTail(maxBytes int) *stderrTail {
	return &stderrTail{max: maxBytes}
}

func (t *stderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.max <= 0 {
		return len(p), nil
	}
	if len(p) >= t.max {
		t.buf = append(t.buf[:0], p[len(p)-t.max:]...)
		return len(p), nil
	}
	excess := len(t.buf) + len(p) - t.max
	if excess > 0 {
		copy(t.buf, t.buf[excess:])
		t.buf = t.buf[:len(t.buf)-excess]
	}
	t.buf = append(t.buf, p...)
	return len(p), nil
}

func (t *stderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

type childProc struct {
	cmd        *exec.Cmd
	tree       procTree
	stdinW     *os.File
	stdoutR    *os.File
	stdoutBuf  *bufio.Reader
	stderrR    *os.File
	stderr     *stderrTail
	stderrDone chan struct{}
	sigMu      sync.Mutex
	reaped     bool
	waitOnce   sync.Once
	waitErr    error
	waitDone   chan struct{}
}

func (c *childProc) killTree() {
	c.sigMu.Lock()
	if !c.reaped {
		c.tree.kill(c.cmd)
	}
	c.sigMu.Unlock()
}

func (c *childProc) waitAsync() {
	c.waitOnce.Do(func() {
		go func() {
			err := c.cmd.Wait()
			c.sigMu.Lock()
			c.reaped = true
			c.sigMu.Unlock()
			c.waitErr = err
			close(c.waitDone)
		}()
	})
}

func (c *childProc) stderrSuffix() string {
	s := c.stderr.String()
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + 16)
	b.WriteString("\n  stderr:\n    ")
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\n' {
			b.WriteString("\n    ")
			continue
		}
		if (ch < 0x20 && ch != '\t') || ch == 0x7f {
			fmt.Fprintf(&b, `\x%02x`, ch)
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

// Process manages a persistent line-delimited JSON subprocess oracle.
// Methods are safe for concurrent use, and for maximum throughput Process is designed
// to be owned one-per-worker via homun.CheckWithFixture / homun.CheckDiffWithFixture.
type Process[Req any, Resp any] struct {
	cfg ProcessConfig

	closeOnce sync.Once
	closeCh   chan struct{}
	closed    atomic.Bool

	callMu   sync.Mutex
	proc     *childProc
	faulted  bool
	restarts atomic.Int64
}

// Start launches a new persistent oracle subprocess according to cfg.
func Start[Req any, Resp any](cfg ProcessConfig) (*Process[Req, Resp], error) {
	ncfg, err := cfg.normalized()
	if err != nil {
		return nil, err
	}
	p := &Process[Req, Resp]{
		cfg:     ncfg,
		closeCh: make(chan struct{}),
	}
	if err := p.spawnLocked(context.Background()); err != nil {
		return nil, err
	}
	return p, nil
}

// Fixture returns a setup callback for homun.CheckWithFixture and homun.CheckDiffWithFixture
// that starts an isolated Process[Req, Resp] per worker and closes it on teardown.
// Startup errors panic (caught cleanly by CheckWithFixture's worker lifecycle handling).
func Fixture[Req any, Resp any](cfg ProcessConfig) func(tb testing.TB) (*Process[Req, Resp], func()) {
	ncfg, err := cfg.normalized()
	if err != nil {
		panic(err.Error())
	}
	return func(_ testing.TB) (*Process[Req, Resp], func()) {
		p, err := Start[Req, Resp](ncfg)
		if err != nil {
			panic(fmt.Sprintf("oracle.Fixture: %v", err))
		}
		return p, func() { _ = p.Close() }
	}
}

// RunFixture returns a setup callback for homun.RunWithFixture and homun.RunDiffWithFixture
// that starts an isolated Process[Req, Resp] per worker and closes it on teardown.
func RunFixture[Req any, Resp any](cfg ProcessConfig) func() (*Process[Req, Resp], func()) {
	ncfg, err := cfg.normalized()
	if err != nil {
		panic(err.Error())
	}
	return func() (*Process[Req, Resp], func()) {
		p, err := Start[Req, Resp](ncfg)
		if err != nil {
			panic(fmt.Sprintf("oracle.RunFixture: %v", err))
		}
		return p, func() { _ = p.Close() }
	}
}

// Restarts returns the number of automatic lazy restarts performed after crashes or timeouts.
func (p *Process[Req, Resp]) Restarts() int {
	return int(p.restarts.Load())
}

// Close shuts down the subprocess cleanly, unblocking any in-flight CallContext and
// reclaiming child/process-group resources without leaking goroutines.
func (p *Process[Req, Resp]) Close() error {
	p.closed.Store(true)
	p.closeOnce.Do(func() { close(p.closeCh) })

	p.callMu.Lock()
	defer p.callMu.Unlock()
	if p.proc != nil {
		p.teardownProcLocked(p.proc, true)
		p.proc = nil
	}
	return nil
}

// Call sends req as a single JSON line and reads one JSON response line, bounded by
// ProcessConfig.CallTimeout.
func (p *Process[Req, Resp]) Call(req Req) (Resp, error) {
	return p.CallContext(context.Background(), req)
}

// CallContext sends req as a single JSON line and reads one JSON response line, bounded by
// both ctx and ProcessConfig.CallTimeout (whichever expires first).
func (p *Process[Req, Resp]) CallContext(ctx context.Context, req Req) (Resp, error) {
	var zero Resp
	if ctx == nil {
		ctx = context.Background()
	}

	// Marshal before acquiring callMu or touching the child process so encoding errors
	// (e.g., NaN/Inf floats) never kill a healthy subprocess.
	payload, err := json.Marshal(req)
	if err != nil {
		return zero, wrapInfraError("oracle:encode", fmt.Errorf("%w: %v", ErrEncode, err))
	}
	payload = append(payload, '\n')

	p.callMu.Lock()
	defer p.callMu.Unlock()

	if p.closed.Load() {
		return zero, wrapInfraError("oracle:closed", ErrClosed)
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return zero, wrapInfraError("oracle:canceled", err)
		}
		return zero, wrapInfraError("oracle:timeout", fmt.Errorf("%w: %w", ErrTimeout, err))
	}
	if p.proc == nil {
		if p.faulted && p.cfg.NoAutoRestart {
			return zero, wrapInfraError("oracle:closed", fmt.Errorf("%w: auto-restart disabled after prior fault", ErrClosed))
		}
		if err := p.spawnLocked(ctx); err != nil {
			if !errors.Is(ctx.Err(), context.Canceled) {
				p.faulted = true
			}
			return zero, err
		}
		if p.faulted {
			p.restarts.Add(1)
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, p.cfg.CallTimeout)
	defer cancel()

	proc := p.proc
	classifyCtxErr := func(suffix string) error {
		if errors.Is(ctx.Err(), context.Canceled) {
			p.teardownProcLocked(proc, false)
			p.proc = nil
			return wrapInfraError("oracle:canceled", fmt.Errorf("%w%s%s", context.Canceled, suffix, proc.stderrSuffix()))
		}
		p.teardownProcLocked(proc, false)
		p.proc = nil
		p.faulted = true
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return wrapInfraError("oracle:timeout", fmt.Errorf("%w: %w%s%s", ErrTimeout, context.DeadlineExceeded, suffix, proc.stderrSuffix()))
		}
		return wrapInfraError("oracle:timeout", fmt.Errorf("%w: %w after %s%s%s", ErrTimeout, context.DeadlineExceeded, p.cfg.CallTimeout, suffix, proc.stderrSuffix()))
	}

	abortProc := func() { proc.killTree() }
	if err := writeAllWithContext(callCtx, p.closeCh, proc.stdinW, payload, abortProc); err != nil {
		if p.closed.Load() {
			p.teardownProcLocked(proc, false)
			p.proc = nil
			return zero, wrapInfraError("oracle:closed", ErrClosed)
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return zero, classifyCtxErr(" (writing request)")
		}
		p.teardownProcLocked(proc, false)
		p.proc = nil
		p.faulted = true
		return zero, wrapInfraError("oracle:crash", fmt.Errorf("%w: write stdin: %v%s", ErrCrash, err, proc.stderrSuffix()))
	}

	line, readErr := readLineWithContext(callCtx, p.closeCh, proc.stdoutR, proc.stdoutBuf, p.cfg.MaxLineBytes, abortProc)
	if readErr != nil {
		if p.closed.Load() {
			p.teardownProcLocked(proc, false)
			p.proc = nil
			return zero, wrapInfraError("oracle:closed", ErrClosed)
		}
		if errors.Is(readErr, errLineTooLong) {
			p.teardownProcLocked(proc, false)
			p.proc = nil
			p.faulted = true
			return zero, wrapInfraError("oracle:decode", fmt.Errorf("%w: response exceeded MaxLineBytes (%d)", ErrDecode, p.cfg.MaxLineBytes))
		}
		if errors.Is(readErr, context.DeadlineExceeded) || errors.Is(readErr, context.Canceled) {
			return zero, classifyCtxErr("")
		}
		p.teardownProcLocked(proc, false)
		p.proc = nil
		p.faulted = true
		cause := readErr.Error()
		if proc.waitErr != nil {
			cause = fmt.Sprintf("%v (exit: %v)", readErr, proc.waitErr)
		}
		return zero, wrapInfraError("oracle:crash", fmt.Errorf("%w: %s%s", ErrCrash, cause, proc.stderrSuffix()))
	}

	var resp Resp
	if err := json.Unmarshal(line, &resp); err != nil {
		// Reset subprocess on malformed JSON to prevent stream desynchronization on future calls.
		p.teardownProcLocked(proc, false)
		p.proc = nil
		p.faulted = true
		return zero, wrapInfraError("oracle:decode", fmt.Errorf("%w: %v", ErrDecode, err))
	}
	return resp, nil
}

func (p *Process[Req, Resp]) spawnLocked(ctx context.Context) error {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return wrapInfraError("oracle:crash", fmt.Errorf("%w: create stdin pipe: %v", ErrCrash, err))
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return wrapInfraError("oracle:crash", fmt.Errorf("%w: create stdout pipe: %v", ErrCrash, err))
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return wrapInfraError("oracle:crash", fmt.Errorf("%w: create stderr pipe: %v", ErrCrash, err))
	}

	cmd := exec.Command(p.cfg.Command, p.cfg.Args...)
	cmd.Dir = p.cfg.Dir
	if len(p.cfg.Env) > 0 {
		cmd.Env = append(os.Environ(), p.cfg.Env...)
	}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	configureProcessGroup(cmd)

	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return wrapInfraError("oracle:crash", fmt.Errorf("%w: start %q: %v", ErrCrash, p.cfg.Command, err))
	}

	// Close child ends immediately in parent so EOF propagates cleanly on child exit
	// and cmd.Wait() never touches parent-owned FDs (race-free under -race).
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()

	tail := newStderrTail(p.cfg.MaxStderrBytes)
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(tail, stderrR)
	}()

	proc := &childProc{
		cmd:        cmd,
		tree:       attachProcessTree(cmd),
		stdinW:     stdinW,
		stdoutR:    stdoutR,
		stdoutBuf:  bufio.NewReaderSize(stdoutR, 64*1024),
		stderrR:    stderrR,
		stderr:     tail,
		stderrDone: stderrDone,
		waitDone:   make(chan struct{}),
	}

	if p.cfg.ReadyLine != "" {
		if ctx == nil {
			ctx = context.Background()
		}
		startCtx, cancel := context.WithTimeout(ctx, p.cfg.StartupTimeout)
		defer cancel()
		abortStart := func() { proc.killTree() }
		for {
			line, rErr := readLineWithContext(startCtx, p.closeCh, proc.stdoutR, proc.stdoutBuf, p.cfg.MaxLineBytes, abortStart)
			if rErr != nil {
				p.teardownProcLocked(proc, false)
				if p.closed.Load() || errors.Is(rErr, ErrClosed) {
					return wrapInfraError("oracle:closed", ErrClosed)
				}
				if errors.Is(rErr, errLineTooLong) {
					return wrapInfraError("oracle:decode", fmt.Errorf("%w: startup line exceeded MaxLineBytes (%d)", ErrDecode, p.cfg.MaxLineBytes))
				}
				if errors.Is(ctx.Err(), context.Canceled) {
					return wrapInfraError("oracle:canceled", fmt.Errorf("%w waiting for ReadyLine %q%s", context.Canceled, p.cfg.ReadyLine, proc.stderrSuffix()))
				}
				if errors.Is(rErr, context.DeadlineExceeded) || errors.Is(rErr, context.Canceled) {
					return wrapInfraError("oracle:timeout", fmt.Errorf("%w: %w waiting for ReadyLine %q after %s%s", ErrTimeout, context.DeadlineExceeded, p.cfg.ReadyLine, p.cfg.StartupTimeout, proc.stderrSuffix()))
				}
				return wrapInfraError("oracle:crash", fmt.Errorf("%w waiting for ReadyLine %q: %v%s", ErrCrash, p.cfg.ReadyLine, rErr, proc.stderrSuffix()))
			}
			if string(bytes.TrimRight(line, "\r\n")) == p.cfg.ReadyLine {
				break
			}
		}
	}

	p.proc = proc
	return nil
}

// teardownProcLocked stops proc cleanly: any process-group SIGKILL runs strictly BEFORE
// waitAsync() invokes cmd.Wait() so a recycled PGID is never signaled post-reap.
func (p *Process[Req, Resp]) teardownProcLocked(proc *childProc, graceful bool) {
	if proc == nil {
		return
	}
	_ = proc.stdinW.Close()

	if graceful {
		// Wait for pipe EOF (child exit) before reaping; only kill the group while leader is unreaped.
		select {
		case <-proc.stderrDone:
		case <-time.After(gracefulExitWait):
			proc.killTree()
		}
	} else {
		proc.killTree()
	}
	proc.waitAsync()

	// Unblock stderr reader even if an unkillable detached descendant inherited stderr.
	select {
	case <-proc.stderrDone:
	case <-time.After(gracefulExitWait):
		_ = proc.stderrR.SetReadDeadline(time.Now())
		select {
		case <-proc.stderrDone:
		case <-time.After(readerJoinTimeout):
		}
	}

	// Ensure child is reaped before closing parent read FDs. After waitAsync has started,
	// only os.Process.Kill() (never raw syscall.Kill(-pgid, ...)) is safe against PGID reuse.
	select {
	case <-proc.waitDone:
	case <-time.After(readerJoinTimeout):
		if proc.cmd.Process != nil {
			_ = proc.cmd.Process.Kill()
		}
		<-proc.waitDone
	}

	proc.tree.close()
	_ = proc.stdoutR.Close()
	_ = proc.stderrR.Close()
}

var errLineTooLong = errors.New("oracle: line exceeds MaxLineBytes")

func writeAllWithContext(ctx context.Context, closeCh <-chan struct{}, f *os.File, data []byte, onAbort func()) error {
	done := make(chan error, 1)
	go func() {
		_, err := f.Write(data)
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = f.SetWriteDeadline(time.Now())
		if onAbort != nil {
			onAbort()
		}
		select {
		case <-done:
		case <-time.After(readerJoinTimeout):
		}
		return ctx.Err()
	case <-closeCh:
		_ = f.SetWriteDeadline(time.Now())
		if onAbort != nil {
			onAbort()
		}
		select {
		case <-done:
		case <-time.After(readerJoinTimeout):
		}
		return ErrClosed
	}
}

func readLineWithContext(ctx context.Context, closeCh <-chan struct{}, f *os.File, br *bufio.Reader, maxBytes int, onAbort func()) ([]byte, error) {
	type readRes struct {
		line []byte
		err  error
	}
	done := make(chan readRes, 1)
	go func() {
		line, err := readLineLimit(br, maxBytes)
		done <- readRes{line: line, err: err}
	}()

	select {
	case r := <-done:
		return r.line, r.err
	case <-ctx.Done():
		_ = f.SetReadDeadline(time.Now())
		if onAbort != nil {
			onAbort()
		}
		select {
		case <-done:
		case <-time.After(readerJoinTimeout):
		}
		return nil, ctx.Err()
	case <-closeCh:
		_ = f.SetReadDeadline(time.Now())
		if onAbort != nil {
			onAbort()
		}
		select {
		case <-done:
		case <-time.After(readerJoinTimeout):
		}
		return nil, ErrClosed
	}
}

func readLineLimit(br *bufio.Reader, maxBytes int) ([]byte, error) {
	var out []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(out)+len(frag) > maxBytes {
			return nil, errLineTooLong
		}
		out = append(out, frag...)
		if err == nil {
			return out, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) && len(out) > 0 {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, err
	}
}
