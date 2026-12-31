// Package net is a stdlib-shaped shim used by `homun test -inject=net` overlays to route
// Listen, Dial, DialTimeout, Dialer, and ListenConfig operations to a bound *sim.NodeTransport
// (via sim.WithNode or sim.BindTransport), with transparent fallback to Go's real stdlib net
// package when unbound.
package net

import (
	"context"
	"errors"
	stdnet "net"
	"net/netip"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/sim"
)

func currentNet() *sim.NodeTransport {
	hooks := injectrt.GetNetHooks()
	if hooks == nil || hooks.CurrentNet == nil {
		return nil
	}
	v := hooks.CurrentNet()
	if v == nil {
		return nil
	}
	return v.(*sim.NodeTransport)
}

func currentClock() *sim.NodeClock {
	hooks := injectrt.GetClockHooks()
	if hooks == nil || hooks.CurrentClock == nil {
		return nil
	}
	v := hooks.CurrentClock()
	if v == nil {
		return nil
	}
	return v.(*sim.NodeClock)
}

// Listen announces on the local network address, routing to the bound *sim.NodeTransport
// when active or falling back to stdlib net.Listen when unbound.
func Listen(network, address string) (stdnet.Listener, error) {
	var lc ListenConfig
	return lc.Listen(context.Background(), network, address)
}

// Dial connects to the address on the named network, routing to the bound *sim.NodeTransport
// when active or falling back to stdlib net.Dial when unbound.
func Dial(network, address string) (stdnet.Conn, error) {
	var d Dialer
	return d.Dial(network, address)
}

// DialTimeout acts like Dial but takes a timeout.
func DialTimeout(network, address string, timeout time.Duration) (stdnet.Conn, error) {
	d := Dialer{Timeout: timeout}
	return d.Dial(network, address)
}

// Dialer is a drop-in replacement for net.Dialer used by `homun test -inject=net` overlays.
type Dialer struct {
	Timeout         time.Duration
	Deadline        time.Time
	LocalAddr       stdnet.Addr
	DualStack       bool
	FallbackDelay   time.Duration
	KeepAlive       time.Duration
	KeepAliveConfig stdnet.KeepAliveConfig
	Resolver        *stdnet.Resolver
	Cancel          <-chan struct{}
	Control         func(network, address string, c syscall.RawConn) error
	ControlContext  func(ctx context.Context, network, address string, c syscall.RawConn) error

	mptcp int8 // 0=default, 1=enabled, -1=disabled
}

func (d *Dialer) toStd() *stdnet.Dialer {
	if d == nil {
		return &stdnet.Dialer{}
	}
	sd := &stdnet.Dialer{
		Timeout:         d.Timeout,
		Deadline:        d.Deadline,
		LocalAddr:       d.LocalAddr,
		DualStack:       d.DualStack,
		FallbackDelay:   d.FallbackDelay,
		KeepAlive:       d.KeepAlive,
		KeepAliveConfig: d.KeepAliveConfig,
		Resolver:        d.Resolver,
		Cancel:          d.Cancel,
		Control:         d.Control,
		ControlContext:  d.ControlContext,
	}
	if d.mptcp > 0 {
		sd.SetMultipathTCP(true)
	} else if d.mptcp < 0 {
		sd.SetMultipathTCP(false)
	}
	return sd
}

// Dial connects to the address on the named network.
func (d *Dialer) Dial(network, address string) (stdnet.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

// DialContext connects to the address on the named network using the provided context.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (stdnet.Conn, error) {
	nt := currentNet()
	if nt == nil {
		return d.toStd().DialContext(ctx, network, address)
	}
	if ctx == nil {
		panic("nil context")
	}
	if d != nil && (d.Control != nil || d.ControlContext != nil) {
		return nil, &stdnet.OpError{
			Op:  "dial",
			Net: network,
			Err: errors.New("sim: net.Dialer Control/ControlContext callbacks are unsupported under sim.Transport"),
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, &stdnet.OpError{Op: "dial", Net: network, Err: err}
	}

	var (
		dur      time.Duration
		hasDur   bool
		cancelCh <-chan struct{}
		simClock *sim.NodeClock
	)
	if d != nil {
		cancelCh = d.Cancel
		if d.Timeout < 0 {
			return nil, &stdnet.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
		}
		if d.Timeout > 0 {
			dur = d.Timeout
			hasDur = true
		}
		if !d.Deadline.IsZero() {
			simClock = currentClock()
			now := time.Now()
			if simClock != nil {
				now = simClock.Now()
			}
			rem := d.Deadline.Sub(now)
			if rem <= 0 {
				return nil, &stdnet.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
			}
			if !hasDur || rem < dur {
				dur = rem
				hasDur = true
			}
		}
		if hasDur && simClock == nil {
			simClock = currentClock()
		}
		if cancelCh != nil {
			select {
			case <-cancelCh:
				return nil, &stdnet.OpError{Op: "dial", Net: network, Err: context.Canceled}
			default:
			}
		}
	}

	dialCtx := ctx
	var timedOut atomic.Bool

	if hasDur && simClock == nil {
		var cancelTO context.CancelFunc
		dialCtx, cancelTO = context.WithTimeout(dialCtx, dur)
		defer cancelTO()
	}

	if cancelCh != nil || (hasDur && simClock != nil) {
		parentCtx := dialCtx
		subCtx, cancelSub := context.WithCancel(parentCtx)
		done := make(chan struct{})
		watcherDone := make(chan struct{})

		var simTmr *sim.Timer
		var tmrCh <-chan time.Time
		if hasDur && simClock != nil {
			simTmr = simClock.NewTimer(dur)
			tmrCh = simTmr.C()
		}

		go func() {
			defer close(watcherDone)
			select {
			case <-done:
			case <-cancelCh:
				cancelSub()
			case <-tmrCh:
				timedOut.Store(true)
				cancelSub()
			}
		}()

		defer func() {
			close(done)
			if simTmr != nil {
				simTmr.Stop()
			}
			<-watcherDone
			cancelSub()
		}()
		dialCtx = subCtx
	}

	conn, err := nt.DialContext(dialCtx, network, address)
	if err != nil && timedOut.Load() && errors.Is(err, context.Canceled) && ctx.Err() == nil {
		canceledByCancelCh := false
		if cancelCh != nil {
			select {
			case <-cancelCh:
				canceledByCancelCh = true
			default:
			}
		}
		if !canceledByCancelCh {
			if opErr, ok := errors.AsType[*stdnet.OpError](err); ok {
				cp := *opErr
				cp.Err = context.DeadlineExceeded
				return nil, &cp
			}
			return nil, &stdnet.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
		}
	}
	return conn, err
}

// DialTCP delegates to stdlib net.Dialer.DialTCP when unbound, or returns an explicit error
// under sim.Transport to prevent silent host-network bypasses.
func (d *Dialer) DialTCP(ctx context.Context, network string, laddr, raddr netip.AddrPort) (*stdnet.TCPConn, error) {
	if currentNet() != nil {
		return nil, &stdnet.OpError{
			Op:  "dial",
			Net: network,
			Err: errors.New("sim: net.Dialer.DialTCP is unsupported under sim.Transport (use Dialer.DialContext)"),
		}
	}
	return d.toStd().DialTCP(ctx, network, laddr, raddr)
}

// DialUDP delegates to stdlib net.Dialer.DialUDP when unbound, or returns an explicit error
// under sim.Transport to prevent silent host-network bypasses.
func (d *Dialer) DialUDP(ctx context.Context, network string, laddr, raddr netip.AddrPort) (*stdnet.UDPConn, error) {
	if currentNet() != nil {
		return nil, &stdnet.OpError{
			Op:  "dial",
			Net: network,
			Err: errors.New("sim: net.Dialer.DialUDP is unsupported under sim.Transport"),
		}
	}
	return d.toStd().DialUDP(ctx, network, laddr, raddr)
}

// DialIP delegates to stdlib net.Dialer.DialIP when unbound, or returns an explicit error
// under sim.Transport to prevent silent host-network bypasses.
func (d *Dialer) DialIP(ctx context.Context, network string, laddr, raddr netip.Addr) (*stdnet.IPConn, error) {
	if currentNet() != nil {
		return nil, &stdnet.OpError{
			Op:  "dial",
			Net: network,
			Err: errors.New("sim: net.Dialer.DialIP is unsupported under sim.Transport"),
		}
	}
	return d.toStd().DialIP(ctx, network, laddr, raddr)
}

// DialUnix delegates to stdlib net.Dialer.DialUnix when unbound, or returns an explicit error
// under sim.Transport to prevent silent host-network bypasses.
func (d *Dialer) DialUnix(ctx context.Context, network string, laddr, raddr *stdnet.UnixAddr) (*stdnet.UnixConn, error) {
	if currentNet() != nil {
		return nil, &stdnet.OpError{
			Op:  "dial",
			Net: network,
			Err: errors.New("sim: net.Dialer.DialUnix is unsupported under sim.Transport"),
		}
	}
	return d.toStd().DialUnix(ctx, network, laddr, raddr)
}

// MultipathTCP reports whether MPTCP is enabled on d.
func (d *Dialer) MultipathTCP() bool {
	if d != nil {
		if d.mptcp > 0 {
			return true
		}
		if d.mptcp < 0 {
			return false
		}
	}
	return (&stdnet.Dialer{}).MultipathTCP()
}

// SetMultipathTCP configures MPTCP preference on d.
func (d *Dialer) SetMultipathTCP(use bool) {
	if use {
		d.mptcp = 1
	} else {
		d.mptcp = -1
	}
}

// ListenConfig is a drop-in replacement for net.ListenConfig used by `homun test -inject=net` overlays.
type ListenConfig struct {
	Control         func(network, address string, c syscall.RawConn) error
	KeepAlive       time.Duration
	KeepAliveConfig stdnet.KeepAliveConfig

	mptcp int8 // 0=default, 1=enabled, -1=disabled
}

func (lc *ListenConfig) toStd() *stdnet.ListenConfig {
	if lc == nil {
		return &stdnet.ListenConfig{}
	}
	slc := &stdnet.ListenConfig{
		Control:         lc.Control,
		KeepAlive:       lc.KeepAlive,
		KeepAliveConfig: lc.KeepAliveConfig,
	}
	if lc.mptcp > 0 {
		slc.SetMultipathTCP(true)
	} else if lc.mptcp < 0 {
		slc.SetMultipathTCP(false)
	}
	return slc
}

// Listen announces on the local network address.
func (lc *ListenConfig) Listen(ctx context.Context, network, address string) (stdnet.Listener, error) {
	nt := currentNet()
	if nt == nil {
		return lc.toStd().Listen(ctx, network, address)
	}
	if ctx == nil {
		panic("nil context")
	}
	if err := ctx.Err(); err != nil {
		return nil, &stdnet.OpError{Op: "listen", Net: network, Err: err}
	}
	if lc != nil && lc.Control != nil {
		return nil, &stdnet.OpError{
			Op:  "listen",
			Net: network,
			Err: errors.New("sim: net.ListenConfig Control callback is unsupported under sim.Transport"),
		}
	}
	return nt.Listen(network, address)
}

// ListenPacket delegates to stdlib net.ListenConfig.ListenPacket when unbound, or returns an
// explicit error under sim.Transport to prevent silent host-network bypasses.
func (lc *ListenConfig) ListenPacket(ctx context.Context, network, address string) (stdnet.PacketConn, error) {
	if currentNet() != nil {
		return nil, &stdnet.OpError{
			Op:  "listen",
			Net: network,
			Err: errors.New("sim: net.ListenConfig.ListenPacket is unsupported under sim.Transport (use ListenConfig.Listen)"),
		}
	}
	return lc.toStd().ListenPacket(ctx, network, address)
}

// MultipathTCP reports whether MPTCP is enabled on lc.
func (lc *ListenConfig) MultipathTCP() bool {
	if lc != nil {
		if lc.mptcp > 0 {
			return true
		}
		if lc.mptcp < 0 {
			return false
		}
	}
	return (&stdnet.ListenConfig{}).MultipathTCP()
}

// SetMultipathTCP configures MPTCP preference on lc.
func (lc *ListenConfig) SetMultipathTCP(use bool) {
	if use {
		lc.mptcp = 1
	} else {
		lc.mptcp = -1
	}
}
