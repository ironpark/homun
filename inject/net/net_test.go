package net_test

import (
	"context"
	"errors"
	"io"
	stdnet "net"
	"net/netip"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	injectnet "github.com/ironpark/homun/inject/net"
	"github.com/ironpark/homun/sim"
)

func TestUnboundPassthrough(t *testing.T) {
	if sim.BoundTransport() != nil || sim.CurrentNode() != nil {
		t.Fatalf("expected unbound initial state")
	}

	var lc injectnet.ListenConfig
	lc.SetMultipathTCP(false)
	if lc.MultipathTCP() {
		t.Fatalf("expected ListenConfig.MultipathTCP() == false")
	}
	lc.SetMultipathTCP(true)
	if !lc.MultipathTCP() {
		t.Fatalf("expected ListenConfig.MultipathTCP() == true")
	}

	ln, err := injectnet.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unbound Listen: %v", err)
	}
	defer ln.Close()

	srvErr := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			srvErr <- err
			return
		}
		defer c.Close()
		_, err = c.Write([]byte("pong"))
		srvErr <- err
	}()

	var d injectnet.Dialer
	d.Timeout = 2 * time.Second
	d.SetMultipathTCP(false)
	if d.MultipathTCP() {
		t.Fatalf("expected Dialer.MultipathTCP() == false")
	}
	d.SetMultipathTCP(true)
	if !d.MultipathTCP() {
		t.Fatalf("expected Dialer.MultipathTCP() == true")
	}

	conn, err := injectnet.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("unbound DialTimeout: %v", err)
	}
	defer conn.Close()

	b, err := io.ReadAll(conn)
	if err != nil || string(b) != "pong" {
		t.Fatalf("unbound read = (%q, %v), want pong", b, err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("unbound server err: %v", err)
	}
}

func TestBoundDialerControlTimeoutDeadlineCancelAndUnsupported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodes := []sim.NodeID{"client", "server"}
		tr := sim.NewTransport(sim.TransportConfig{Nodes: nodes})
		defer tr.Close()

		// Skew client's NodeClock +2 hours ahead of true bubble time to verify Dialer.Deadline
		// computes remaining duration against NodeClock.Now(), NOT raw time.Now()!
		base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    nodes,
			BaseTime: base,
			InitialOffsets: map[sim.NodeID]time.Duration{
				"client": 2 * time.Hour,
			},
		})
		defer clk.Close()

		clientEnv := &sim.NodeEnv{
			ID:        "client",
			Clock:     clk.Node("client"),
			Transport: tr.Node("client"),
		}
		serverEnv := &sim.NodeEnv{
			ID:        "server",
			Clock:     clk.Node("server"),
			Transport: tr.Node("server"),
		}

		// 1. Control / ControlContext must return explicit error (never silently ignored).
		sim.WithNode(clientEnv, func() {
			d1 := &injectnet.Dialer{
				Control: func(network, address string, c syscall.RawConn) error { return nil },
			}
			if _, err := d1.Dial("tcp", "server:80"); err == nil {
				t.Fatalf("expected error for Dialer.Control under sim.Transport")
			}

			d2 := &injectnet.Dialer{
				ControlContext: func(ctx context.Context, network, address string, c syscall.RawConn) error { return nil },
			}
			if _, err := d2.Dial("tcp", "server:80"); err == nil {
				t.Fatalf("expected error for Dialer.ControlContext under sim.Transport")
			}

			lc := &injectnet.ListenConfig{
				Control: func(network, address string, c syscall.RawConn) error { return nil },
			}
			if _, err := lc.Listen(context.Background(), "tcp", ":80"); err == nil {
				t.Fatalf("expected error for ListenConfig.Control under sim.Transport")
			}

			// 2. Typed socket / packet methods must fail loudly under sim.Transport.
			var dPlain injectnet.Dialer
			if _, err := dPlain.DialTCP(context.Background(), "tcp", netip.AddrPort{}, netip.MustParseAddrPort("127.0.0.1:80")); err == nil {
				t.Fatalf("expected DialTCP error under sim.Transport")
			}
			if _, err := dPlain.DialUDP(context.Background(), "udp", netip.AddrPort{}, netip.MustParseAddrPort("127.0.0.1:80")); err == nil {
				t.Fatalf("expected DialUDP error under sim.Transport")
			}
			if _, err := dPlain.DialIP(context.Background(), "ip4", netip.Addr{}, netip.MustParseAddr("127.0.0.1")); err == nil {
				t.Fatalf("expected DialIP error under sim.Transport")
			}
			if _, err := dPlain.DialUnix(context.Background(), "unix", nil, &stdnet.UnixAddr{Name: "/tmp/x", Net: "unix"}); err == nil {
				t.Fatalf("expected DialUnix error under sim.Transport")
			}
			var lcPlain injectnet.ListenConfig
			if _, err := lcPlain.ListenPacket(context.Background(), "udp", ":0"); err == nil {
				t.Fatalf("expected ListenPacket error under sim.Transport")
			}

			// 3. Dialer.Timeout < 0 returns immediate *net.OpError wrapping context.DeadlineExceeded.
			dNeg := &injectnet.Dialer{Timeout: -time.Millisecond}
			_, err := dNeg.Dial("tcp", "server:80")
			var opErr *stdnet.OpError
			if !errors.As(err, &opErr) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Timeout<0 err = %v, want *net.OpError(DeadlineExceeded)", err)
			}

			// 4. Dialer.Deadline already in past relative to skewed NodeClock.Now() fails immediately.
			dPast := &injectnet.Dialer{Deadline: clientEnv.Clock.Now().Add(-time.Second)}
			_, err = dPast.Dial("tcp", "server:80")
			if !errors.As(err, &opErr) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("past Deadline err = %v, want *net.OpError(DeadlineExceeded)", err)
			}
		})

		// 5. Dialer.Deadline in future relative to skewed NodeClock.Now() expires after exactly 50ms!
		// Cut client->server so SYN is dropped and dial blocks until deadline fires.
		tr.Network().Cut("client", "server")

		deadlineErrCh := make(chan error, 1)
		sim.WithNode(clientEnv, func() {
			sim.Go(func() {
				d := &injectnet.Dialer{
					Deadline: clientEnv.Clock.Now().Add(50 * time.Millisecond),
				}
				_, err := d.Dial("tcp", "server:80")
				deadlineErrCh <- err
			})
		})
		synctest.Wait()
		select {
		case err := <-deadlineErrCh:
			t.Fatalf("dial returned prematurely before 50ms deadline: %v", err)
		default:
		}
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		err := <-deadlineErrCh
		var opErr *stdnet.OpError
		if !errors.As(err, &opErr) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("skewed Deadline err = %v, want *net.OpError(DeadlineExceeded)", err)
		}

		// 6. Dialer.Cancel aborts blocked dial cleanly with zero goroutine leaks.
		cancelCh := make(chan struct{})
		cancelErrCh := make(chan error, 1)
		sim.WithNode(clientEnv, func() {
			sim.Go(func() {
				d := &injectnet.Dialer{Cancel: cancelCh}
				_, err := d.Dial("tcp", "server:80")
				cancelErrCh <- err
			})
		})
		synctest.Wait()
		close(cancelCh)
		synctest.Wait()
		err = <-cancelErrCh
		if !errors.As(err, &opErr) || !errors.Is(err, context.Canceled) {
			t.Fatalf("Cancel err = %v, want *net.OpError(Canceled)", err)
		}

		// 7. Heal cut and verify successful Listen + DialTimeout + concurrent dials under -race.
		tr.Network().Heal("client", "server")

		var ln stdnet.Listener
		sim.WithNode(serverEnv, func() {
			var lerr error
			ln, lerr = injectnet.Listen("tcp", ":8080")
			if lerr != nil {
				t.Fatalf("server Listen: %v", lerr)
			}
		})
		defer ln.Close()

		const nConns = 4
		var srvWG sync.WaitGroup
		srvWG.Go(func() {
			for range nConns {
				c, err := ln.Accept()
				if err != nil {
					t.Errorf("Accept: %v", err)
					return
				}
				go func(conn stdnet.Conn) {
					defer conn.Close()
					_, _ = conn.Write([]byte("ok"))
				}(c)
			}
		})

		cliErrs := make(chan error, nConns)
		sim.WithNode(clientEnv, func() {
			for range nConns {
				sim.Go(func() {
					c, err := injectnet.DialTimeout("tcp", "server:8080", time.Second)
					if err != nil {
						cliErrs <- err
						return
					}
					defer c.Close()
					b, err := io.ReadAll(c)
					if err != nil {
						cliErrs <- err
						return
					}
					if string(b) != "ok" {
						cliErrs <- errors.New("unexpected payload: " + string(b))
						return
					}
					cliErrs <- nil
				})
			}
		})

		for range 32 {
			tr.Network().DeliverDue(64)
			synctest.Wait()
			if len(cliErrs) == nConns {
				break
			}
		}
		for range nConns {
			if err := <-cliErrs; err != nil {
				t.Fatalf("client dial failed: %v", err)
			}
		}
		srvWG.Wait()
	})
}

func TestBindTransportFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{Nodes: []sim.NodeID{"n1"}})
		defer tr.Close()

		unbind := sim.BindTransport(tr.Node("n1"))
		defer unbind()

		ln, err := injectnet.Listen("tcp", ":7070")
		if err != nil {
			t.Fatalf("BindTransport Listen: %v", err)
		}
		defer ln.Close()

		if addr := ln.Addr().String(); addr != "n1:7070" {
			t.Fatalf("ln.Addr() = %q, want n1:7070", addr)
		}
	})
}

func TestDialContextDeadlinePreservedWithCancelAndSimClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodes := []sim.NodeID{"client", "server"}
		tr := sim.NewTransport(sim.TransportConfig{Nodes: nodes})
		defer tr.Close()

		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    nodes,
			BaseTime: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC),
		})
		defer clk.Close()

		clientEnv := &sim.NodeEnv{
			ID:        "client",
			Clock:     clk.Node("client"),
			Transport: tr.Node("client"),
		}

		// Cut client->server so SYN is dropped and dial blocks until context deadline expires.
		tr.Network().Cut("client", "server")

		errCh := make(chan error, 1)
		sim.WithNode(clientEnv, func() {
			sim.Go(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
				defer cancel()
				d := &injectnet.Dialer{
					Timeout: time.Second,
					Cancel:  make(chan struct{}),
				}
				_, err := d.DialContext(ctx, "tcp", "server:80")
				errCh <- err
			})
		})
		synctest.Wait()
		time.Sleep(20 * time.Millisecond)
		synctest.Wait()

		err := <-errCh
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("DialContext err = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatalf("DialContext err = %v, must not report context.Canceled", err)
		}
	})
}

func TestDialContextEdgeCasesPrecedenceDriftedClockNilReceiversAndUnboundSockets(t *testing.T) {
	// 1. Unbound DialTCP / DialUDP / ListenPacket & nil *Dialer / *ListenConfig.
	var nilD *injectnet.Dialer
	var nilLC *injectnet.ListenConfig
	_ = nilD.MultipathTCP()
	_ = nilLC.MultipathTCP()

	ln, err := nilLC.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("nil ListenConfig.Listen unbound: %v", err)
	}
	defer ln.Close()
	tcpAddr := ln.Addr().(*stdnet.TCPAddr).AddrPort()
	var acceptWG sync.WaitGroup
	acceptWG.Go(func() {
		if c, aerr := ln.Accept(); aerr == nil {
			_ = c.Close()
		}
	})
	tc, err := nilD.DialTCP(context.Background(), "tcp", netip.AddrPort{}, tcpAddr)
	if err != nil {
		t.Fatalf("unbound DialTCP: %v", err)
	}
	_ = tc.Close()
	acceptWG.Wait()

	pc, err := nilLC.ListenPacket(context.Background(), "udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unbound ListenPacket: %v", err)
	}
	defer pc.Close()
	udpAddr := pc.LocalAddr().(*stdnet.UDPAddr).AddrPort()
	uc, err := nilD.DialUDP(context.Background(), "udp", netip.AddrPort{}, udpAddr)
	if err != nil {
		t.Fatalf("unbound DialUDP: %v", err)
	}
	_ = uc.Close()

	// 2. Bound transport: DialContext(nil) panic, pre-canceled ctx, pre-closed Dialer.Cancel,
	//    nil *Dialer / *ListenConfig, Timeout vs Deadline precedence both ways, and
	//    BindTransport-only (simClock==nil) vs drifted NodeClock (2.0x).
	synctest.Test(t, func(t *testing.T) {
		nodes := []sim.NodeID{"client", "server"}
		tr := sim.NewTransport(sim.TransportConfig{Nodes: nodes})
		defer tr.Close()
		tr.Network().Cut("client", "server")

		// BindTransport only (simClock == nil):
		unbind := sim.BindTransport(tr.Node("client"))

		// DialContext(nil) panics with "nil context".
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected DialContext(nil) to panic")
				}
			}()
			_, _ = (&injectnet.Dialer{}).DialContext(nil, "tcp", "server:80")
		}()

		// Pre-canceled ctx on DialContext & ListenConfig.Listen.
		preCanceled, cancelFn := context.WithCancel(context.Background())
		cancelFn()
		var opErr *stdnet.OpError
		if _, err := (&injectnet.Dialer{}).DialContext(preCanceled, "tcp", "server:80"); !errors.As(err, &opErr) || !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled DialContext err = %v, want *net.OpError(Canceled)", err)
		}
		if _, err := (&injectnet.ListenConfig{}).Listen(preCanceled, "tcp", ":0"); !errors.As(err, &opErr) || !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled Listen err = %v, want *net.OpError(Canceled)", err)
		}

		// Pre-closed Dialer.Cancel returns immediately with Canceled.
		closedCancel := make(chan struct{})
		close(closedCancel)
		if _, err := (&injectnet.Dialer{Cancel: closedCancel}).Dial("tcp", "server:80"); !errors.As(err, &opErr) || !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-closed Dialer.Cancel err = %v, want *net.OpError(Canceled)", err)
		}

		// Nil *ListenConfig and nil *Dialer work on bound transport.
		simLn, err := nilLC.Listen(context.Background(), "tcp", ":0")
		if err != nil {
			t.Fatalf("nil ListenConfig.Listen bound: %v", err)
		}
		_ = simLn.Close()
		if _, err := nilD.DialContext(preCanceled, "tcp", "server:80"); !errors.Is(err, context.Canceled) {
			t.Fatalf("nil Dialer.DialContext bound err = %v, want Canceled", err)
		}

		// Timeout with BindTransport only (simClock == nil): expires at exact 100ms true time.
		noClockErrCh := make(chan error, 1)
		go func() {
			_, derr := (&injectnet.Dialer{Timeout: 100 * time.Millisecond}).Dial("tcp", "server:80")
			noClockErrCh <- derr
		}()
		synctest.Wait()
		time.Sleep(99 * time.Millisecond)
		synctest.Wait()
		select {
		case err := <-noClockErrCh:
			t.Fatalf("simClock==nil Timeout fired early at 99ms: %v", err)
		default:
		}
		time.Sleep(1 * time.Millisecond)
		synctest.Wait()
		if err := <-noClockErrCh; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("simClock==nil Timeout err = %v, want DeadlineExceeded", err)
		}
		unbind()

		// Drifted NodeClock (2.0x): Timeout 100ms expires at 50ms true time!
		// Also test Timeout vs Deadline precedence both ways!
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:        nodes,
			BaseTime:     time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
			InitialRates: map[sim.NodeID]float64{"client": 2.0},
		})
		defer clk.Close()
		clientEnv := &sim.NodeEnv{
			ID:        "client",
			Clock:     clk.Node("client"),
			Transport: tr.Node("client"),
		}

		// Case A: Drifted 2.0x clock, Timeout (60ms) < Deadline (200ms) -> fires at 30ms true time!
		caseAErr := make(chan error, 1)
		sim.WithNode(clientEnv, func() {
			sim.Go(func() {
				d := &injectnet.Dialer{
					Timeout:  60 * time.Millisecond,
					Deadline: clientEnv.Clock.Now().Add(200 * time.Millisecond),
				}
				_, derr := d.Dial("tcp", "server:80")
				caseAErr <- derr
			})
		})
		synctest.Wait()
		time.Sleep(29 * time.Millisecond)
		synctest.Wait()
		select {
		case err := <-caseAErr:
			t.Fatalf("Timeout<Deadline fired early at 29ms true time: %v", err)
		default:
		}
		time.Sleep(1 * time.Millisecond)
		synctest.Wait()
		if err := <-caseAErr; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Timeout<Deadline err = %v, want DeadlineExceeded", err)
		}

		// Case B: Drifted 2.0x clock, Deadline (40ms) < Timeout (200ms) -> fires at 20ms true time!
		caseBErr := make(chan error, 1)
		sim.WithNode(clientEnv, func() {
			sim.Go(func() {
				d := &injectnet.Dialer{
					Timeout:  200 * time.Millisecond,
					Deadline: clientEnv.Clock.Now().Add(40 * time.Millisecond),
				}
				_, derr := d.Dial("tcp", "server:80")
				caseBErr <- derr
			})
		})
		synctest.Wait()
		time.Sleep(19 * time.Millisecond)
		synctest.Wait()
		select {
		case err := <-caseBErr:
			t.Fatalf("Deadline<Timeout fired early at 19ms true time: %v", err)
		default:
		}
		time.Sleep(1 * time.Millisecond)
		synctest.Wait()
		if err := <-caseBErr; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Deadline<Timeout err = %v, want DeadlineExceeded", err)
		}
	})
}

func TestListenConfigNilContextPanicsAndDialerCancelPrecedence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{Nodes: []sim.NodeID{"srv", "cli"}})
		defer tr.Close()
		defer sim.BindTransport(tr.Node("srv"))()

		var lc injectnet.ListenConfig
		var panicked bool
		func() {
			defer func() {
				if r := recover(); r == "nil context" {
					panicked = true
				}
			}()
			_, _ = lc.Listen(nil, "tcp", "srv:80")
		}()
		if !panicked {
			t.Fatal("expected ListenConfig.Listen(nil, ...) to panic with \"nil context\" when bound")
		}
	})

	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{Nodes: []sim.NodeID{"srv", "cli"}})
		defer tr.Close()
		defer sim.BindTransport(tr.Node("cli"))()

		ctx, cancel := context.WithCancel(context.Background())
		d := &injectnet.Dialer{Timeout: 50 * time.Millisecond}
		errCh := make(chan error, 1)
		go func() {
			_, err := d.DialContext(ctx, "tcp", "srv:80")
			errCh <- err
		}()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if err := <-errCh; !errors.Is(err, context.Canceled) {
			t.Fatalf("parent cancel err = %v, want context.Canceled (not DeadlineExceeded)", err)
		}
	})
}
