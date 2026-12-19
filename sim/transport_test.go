package sim_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sim"
)

func TestTransport_BidirectionalChunkedReorderAndDup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:          []sim.NodeID{"client", "server"},
			MaxSegmentSize: 5, // Force multi-segment chunking & partial reads.
		})
		defer tr.Close()

		ln, err := tr.Listen("server", 8080)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		var srvWG sync.WaitGroup
		srvErrCh := make(chan error, 1)
		srvWG.Go(func() {
			conn, err := ln.AcceptConn()
			if err != nil {
				srvErrCh <- fmt.Errorf("accept: %w", err)
				return
			}
			defer conn.Close()
			got, err := io.ReadAll(conn)
			if err != nil {
				srvErrCh <- fmt.Errorf("server read: %w", err)
				return
			}
			if string(got) != "hello deterministic tcp world!" {
				srvErrCh <- fmt.Errorf("server got %q", got)
				return
			}
			if _, err := conn.Write([]byte("echo:" + string(got))); err != nil {
				srvErrCh <- fmt.Errorf("server write: %w", err)
				return
			}
			if err := conn.CloseWrite(); err != nil {
				srvErrCh <- fmt.Errorf("server CloseWrite: %w", err)
				return
			}
		})

		clientResCh := make(chan string, 1)
		clientErrCh := make(chan error, 1)
		var cliWG sync.WaitGroup
		cliWG.Go(func() {
			c, err := tr.Dial("client", "server", 8080)
			if err != nil {
				clientErrCh <- fmt.Errorf("dial: %w", err)
				return
			}
			defer c.Close()
			if _, err := c.Write([]byte("hello deterministic tcp world!")); err != nil {
				clientErrCh <- fmt.Errorf("write: %w", err)
				return
			}
			if err := c.CloseWrite(); err != nil {
				clientErrCh <- fmt.Errorf("CloseWrite: %w", err)
				return
			}
			resp, err := io.ReadAll(c)
			if err != nil {
				clientErrCh <- fmt.Errorf("client read: %w", err)
				return
			}
			clientResCh <- string(resp)
		})

		netw := tr.Network()
		// Handshake: deliver SYN and SYNACK.
		netw.Settle()
		if cnt, _ := netw.DeliverDue(2); cnt != 2 {
			t.Fatalf("expected 2 handshake segments, delivered %d", cnt)
		}

		// Client has now queued 6 DATA chunks + 1 FIN (total 7 segments).
		pending := netw.Pending()
		if len(pending) < 4 {
			t.Fatalf("expected chunked segments + FIN, got %d pending", len(pending))
		}
		// Duplicate the first data chunk AND deliver the tail (including FIN) completely backwards!
		if _, ok := netw.Duplicate(pending[0].ID); !ok {
			t.Fatalf("Duplicate failed")
		}
		all := netw.Pending()
		for _, a := range slices.Backward(all) {
			if _, ok := netw.Deliver(a.ID); !ok {
				t.Fatalf("Deliver(%d) failed", a.ID)
			}
		}

		// Drain server echo response chunks + FIN.
		for range 16 {
			cnt, more := netw.DeliverDue(4)
			if cnt == 0 && !more {
				break
			}
		}

		cliWG.Wait()
		srvWG.Wait()

		select {
		case err := <-srvErrCh:
			t.Fatal(err)
		default:
		}
		select {
		case err := <-clientErrCh:
			t.Fatal(err)
		default:
		}
		got := <-clientResCh
		if got != "echo:hello deterministic tcp world!" {
			t.Fatalf("unexpected client response: %q", got)
		}
	})
}

func TestTransport_DeadlinesRefusedResetAndCrash(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes: []sim.NodeID{"client", "server"},
		})
		defer tr.Close()
		netw := tr.Network()

		// 1. Dial closed port -> SegRST -> ErrConnRefused.
		refusedCh := make(chan error, 1)
		go func() {
			_, err := tr.Dial("client", "server", 9999)
			refusedCh <- err
		}()
		netw.DeliverDue(4)
		if err := <-refusedCh; !errors.Is(err, sim.ErrConnRefused) {
			t.Fatalf("expected ErrConnRefused, got %v", err)
		}

		// 2. Virtual-time read deadline expiration via Network.Advance.
		ln, err := tr.Listen("server", 80)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		var srvConn *sim.Conn
		srvReady := make(chan struct{})
		go func() {
			c, err := ln.AcceptConn()
			if err == nil {
				srvConn = c
			}
			close(srvReady)
		}()

		cliConnCh := make(chan *sim.Conn, 1)
		go func() {
			c, err := tr.Dial("client", "server", 80)
			if err != nil {
				t.Errorf("Dial: %v", err)
				return
			}
			cliConnCh <- c
		}()
		netw.DeliverDue(4)
		cliConn := <-cliConnCh
		<-srvReady
		if srvConn == nil {
			t.Fatalf("server failed to accept")
		}

		if err := cliConn.SetReadDeadline(time.Now().Add(150 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		readErrCh := make(chan error, 1)
		go func() {
			buf := make([]byte, 16)
			_, err := cliConn.Read(buf)
			readErrCh <- err
		}()
		netw.Advance(100 * time.Millisecond)
		select {
		case err := <-readErrCh:
			t.Fatalf("Read timed out early at 100ms: %v", err)
		default:
		}
		netw.Advance(50 * time.Millisecond)
		err = <-readErrCh
		var netErr net.Error
		if !errors.As(err, &netErr) || !netErr.Timeout() {
			t.Fatalf("expected net.Error Timeout()=true, got %v", err)
		}
		_ = cliConn.SetReadDeadline(time.Time{})

		// 3. Explicit ResetConn sends SegRST and unblocks peer Read with ErrConnReset.
		rstErrCh := make(chan error, 1)
		go func() {
			buf := make([]byte, 16)
			_, err := srvConn.Read(buf)
			rstErrCh <- err
		}()
		netw.Settle()
		if !tr.ResetConn(cliConn.ID()) {
			t.Fatalf("ResetConn returned false")
		}
		netw.DeliverDue(4)
		if err := <-rstErrCh; !errors.Is(err, sim.ErrConnReset) {
			t.Fatalf("expected ErrConnReset, got %v", err)
		}
		_ = cliConn.Close()
		_ = srvConn.Close()

		// 4. Node crash unblocks Accept with ErrNodeCrashed; Restart lets server re-listen.
		acceptErrCh := make(chan error, 1)
		go func() {
			_, err := ln.Accept()
			acceptErrCh <- err
		}()
		netw.Settle()
		netw.Crash("server")
		if err := <-acceptErrCh; !errors.Is(err, sim.ErrNodeCrashed) {
			t.Fatalf("expected ErrNodeCrashed on Accept, got %v", err)
		}
		netw.Restart("server")
		ln2, err := tr.Listen("server", 80)
		if err != nil {
			t.Fatalf("re-Listen after Restart failed: %v", err)
		}
		_ = ln2.Close()
	})
}

func TestTransport_RetransmitRecoversFromDropAndPartition(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:              []sim.NodeID{"client", "server"},
			MaxSegmentSize:     8,
			RetransmitInterval: 50 * time.Millisecond,
			MaxRetransmits:     8,
		})
		defer tr.Close()
		netw := tr.Network()

		ln, err := tr.Listen("server", 7000)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		gotCh := make(chan string, 1)
		var wg sync.WaitGroup
		wg.Go(func() {
			c, err := ln.AcceptConn()
			if err != nil {
				return
			}
			defer c.Close()
			b, _ := io.ReadAll(c)
			gotCh <- string(b)
		})

		wg.Go(func() {
			c, err := tr.Dial("client", "server", 7000)
			if err != nil {
				t.Errorf("Dial: %v", err)
				return
			}
			defer c.Close()
			_, _ = c.Write([]byte("drop-resilient-stream"))
			_ = c.CloseWrite()
		})

		// Drop the very first SYN!
		netw.Settle()
		p := netw.Pending()
		if len(p) != 1 || p[0].Payload.Kind != sim.SegSYN {
			t.Fatalf("expected 1 SYN pending, got %+v", p)
		}
		netw.Drop(p[0].ID)

		// Advance past RetransmitInterval -> SYN is retransmitted and handshake succeeds.
		netw.Advance(50 * time.Millisecond)
		netw.DeliverDue(4)

		// Drop the first DATA chunk, then advance and deliver everything.
		p = netw.Pending()
		dropped := false
		for _, env := range p {
			if env.Payload.Kind == sim.SegData {
				netw.Drop(env.ID)
				dropped = true
				break
			}
		}
		if !dropped {
			t.Fatalf("expected pending SegData to drop")
		}
		netw.DeliverDue(8)
		netw.Advance(50 * time.Millisecond)
		for range 8 {
			cnt, _ := netw.DeliverDue(16)
			if cnt == 0 {
				break
			}
		}
		wg.Wait()
		if got := <-gotCh; got != "drop-resilient-stream" {
			t.Fatalf("expected recovered stream, got %q", got)
		}
	})
}

func TestTransport_RealNetHTTPServerAndClientInsideSyncTest(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			tr := sim.NewTransport(sim.TransportConfig{
				Nodes:          []sim.NodeID{"client", "api"},
				MaxSegmentSize: 64,
			})
			netw := tr.Network()

			ln, err := tr.Listen("api", 80)
			if err != nil {
				ht.Fatalf("Listen: %v", err)
			}
			mux := http.NewServeMux()
			mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("X-Remote", r.RemoteAddr)
				_, _ = w.Write(bytes.ToUpper(body))
			})
			srv := &http.Server{Handler: mux}
			var srvWG sync.WaitGroup
			srvWG.Go(func() {
				_ = srv.Serve(ln)
			})

			httpTr := &http.Transport{
				DialContext:       tr.Dialer("client"),
				DisableKeepAlives: true,
			}
			client := &http.Client{
				Transport: httpTr,
				Timeout:   500 * time.Millisecond,
			}
			defer func() {
				httpTr.CloseIdleConnections()
				_ = srv.Close()
				_ = tr.Close()
				srvWG.Wait()
			}()

			type httpRes struct {
				status int
				body   string
				remote string
				err    error
			}
			resCh := make(chan httpRes, 1)
			go func() {
				resp, err := client.Post("http://api:80/echo", "text/plain", bytes.NewBufferString("hello homun http"))
				if err != nil {
					resCh <- httpRes{err: err}
					return
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				resCh <- httpRes{
					status: resp.StatusCode,
					body:   string(b),
					remote: resp.Header.Get("X-Remote"),
					err:    err,
				}
			}()

			// Pump the deterministic network under artificial link delay.
			netw.SetDelay("client", "api", 10*time.Millisecond)
			netw.SetDelay("api", "client", 15*time.Millisecond)
			for range 12 {
				netw.DeliverDue(16)
				select {
				case r := <-resCh:
					if r.err != nil {
						ht.Fatalf("HTTP request failed: %v", r.err)
					}
					if r.status != http.StatusOK || r.body != "HELLO HOMUN HTTP" {
						ht.Fatalf("unexpected HTTP response: status=%d body=%q", r.status, r.body)
					}
					if r.remote == "" {
						ht.Fatalf("expected non-empty RemoteAddr header")
					}
					return
				default:
					netw.Advance(10 * time.Millisecond)
				}
			}
			ht.Fatalf("HTTP request did not complete; trace:\n%s", netw.FormatTrace())
		})
	}, homun.WithChecks(3), homun.WithNoCache())
}

func TestTransport_CloseWithoutCloseWriteRetransmitsDroppedFIN(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:              []sim.NodeID{"client", "server"},
			RetransmitInterval: 40 * time.Millisecond,
			MaxRetransmits:     6,
		})
		defer tr.Close()
		netw := tr.Network()

		ln, err := tr.Listen("server", 7100)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		gotCh := make(chan string, 1)
		var wg sync.WaitGroup
		wg.Go(func() {
			c, err := ln.AcceptConn()
			if err != nil {
				return
			}
			defer c.Close()
			b, _ := io.ReadAll(c)
			gotCh <- string(b)
		})

		cliConnCh := make(chan *sim.Conn, 1)
		go func() {
			c, err := tr.Dial("client", "server", 7100)
			if err != nil {
				t.Errorf("Dial: %v", err)
				return
			}
			cliConnCh <- c
		}()
		netw.DeliverDue(4)
		cli := <-cliConnCh

		// Write data and let it be ACKed first so c.unacked is empty before Close().
		if _, err := cli.Write([]byte("fin-linger")); err != nil {
			t.Fatalf("Write: %v", err)
		}
		netw.DeliverDue(8)

		// Call Close() directly (no CloseWrite) and drop the emitted SegFIN!
		if err := cli.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		netw.Settle()
		droppedFIN := false
		for _, env := range netw.Pending() {
			if env.Payload.Kind == sim.SegFIN {
				netw.Drop(env.ID)
				droppedFIN = true
			}
		}
		if !droppedFIN {
			t.Fatalf("expected pending SegFIN to drop")
		}

		// Advancing RetransmitInterval retransmits FIN and unblocks server io.ReadAll with EOF.
		netw.Advance(40 * time.Millisecond)
		for range 8 {
			cnt, _ := netw.DeliverDue(8)
			if cnt == 0 {
				break
			}
		}
		wg.Wait()
		if got := <-gotCh; got != "fin-linger" {
			t.Fatalf("expected 'fin-linger', got %q", got)
		}
		if conns := tr.ActiveConns(); len(conns) != 0 {
			t.Fatalf("expected lingering connection removed after FIN ACK, got %+v", conns)
		}
	})
}

func TestTransport_OOOReceiveWindowNeverDropsInOrderHead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:          []sim.NodeID{"client", "server"},
			MaxSegmentSize: 5,
			MaxRecvBuffer:  10,
		})
		defer tr.Close()
		netw := tr.Network()

		ln, err := tr.Listen("server", 7200)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		srvConnCh := make(chan *sim.Conn, 1)
		go func() {
			c, err := ln.AcceptConn()
			if err == nil {
				srvConnCh <- c
			}
		}()
		cliConnCh := make(chan *sim.Conn, 1)
		go func() {
			c, err := tr.Dial("client", "server", 7200)
			if err == nil {
				cliConnCh <- c
			}
		}()
		netw.DeliverDue(4)
		cli := <-cliConnCh
		srv := <-srvConnCh
		defer cli.Close()
		defer srv.Close()

		// Write 10 bytes = seg0 [0..5) and seg1 [5..10), plus seg2 [10..15) past window.
		_, _ = cli.Write([]byte("0123456789ABCDE"))
		netw.Settle()
		p := netw.Pending()
		if len(p) != 3 {
			t.Fatalf("expected 3 DATA segments, got %d", len(p))
		}
		// Deliver seg2 (outside window) and seg1 (OOO) BEFORE seg0 (head).
		netw.Deliver(p[2].ID)
		netw.Deliver(p[1].ID)
		netw.Deliver(p[0].ID)

		buf := make([]byte, 10)
		if _, err := io.ReadFull(srv, buf); err != nil {
			t.Fatalf("ReadFull failed (in-order head was dropped!): %v", err)
		}
		if string(buf) != "0123456789" {
			t.Fatalf("got %q, want %q", string(buf), "0123456789")
		}
	})
}

func TestTransport_SimultaneousCloseAndNoPrematureRetransmitAndPastDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:              []sim.NodeID{"client", "server"},
			RetransmitInterval: 50 * time.Millisecond,
			MaxRetransmits:     4,
		})
		defer tr.Close()
		netw := tr.Network()

		ln, err := tr.Listen("server", 7300)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		srvConnCh := make(chan *sim.Conn, 1)
		go func() {
			c, err := ln.AcceptConn()
			if err == nil {
				srvConnCh <- c
			}
		}()
		cliConnCh := make(chan *sim.Conn, 1)
		go func() {
			c, err := tr.Dial("client", "server", 7300)
			if err == nil {
				cliConnCh <- c
			}
		}()
		netw.DeliverDue(4)
		cli := <-cliConnCh
		srv := <-srvConnCh

		// 1. Per-segment nextRetransAt: Write("a") at t=0 -> ACKed at t=10ms -> Write("b") at t=49ms
		//    must NOT retransmit at t=50ms!
		_, _ = cli.Write([]byte("a"))
		netw.Advance(10 * time.Millisecond)
		netw.DeliverDue(8) // deliver DATA("a") + ACK
		netw.Advance(39 * time.Millisecond)
		_, _ = cli.Write([]byte("b"))
		netw.Settle()
		netw.Advance(1 * time.Millisecond) // t=50ms (only 1ms after "b"!)
		pending := netw.Pending()
		dataCount := 0
		for _, env := range pending {
			if env.Payload.Kind == sim.SegData && string(env.Payload.Data) == "b" {
				dataCount++
			}
		}
		if dataCount != 1 {
			t.Fatalf("expected exactly 1 pending SegData('b') at t=50ms (no premature retransmit), got %d", dataCount)
		}
		netw.DeliverDue(8)

		// 2. Past readDeadline must fail Read with Timeout() even when recvBuf has buffered data!
		if err := srv.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		var one [1]byte
		_, rerr := srv.Read(one[:])
		var ne net.Error
		if !errors.As(rerr, &ne) || !ne.Timeout() {
			t.Fatalf("expected timeout error on buffered Read with past deadline, got %v", rerr)
		}
		_ = srv.SetReadDeadline(time.Time{})

		// 3. Simultaneous Close() must ACK each other's FIN cleanly without retransmit storms.
		_ = cli.Close()
		_ = srv.Close()
		for range 6 {
			cnt, _ := netw.DeliverDue(16)
			if cnt == 0 {
				break
			}
		}
		if conns := tr.ActiveConns(); len(conns) != 0 {
			t.Fatalf("expected both conns cleaned up after simultaneous close, got %+v", conns)
		}
	})
}

func TestTransport_MaxRetransmitsExhaustionDupSYNAfterCloseAndPanicSafety(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:              []sim.NodeID{"client", "server"},
			RetransmitInterval: 20 * time.Millisecond,
			MaxRetransmits:     2,
		})
		defer tr.Close()
		netw := tr.Network()

		// 1. Unknown NodeID panic must not leak tr.mu (defer tr.Close() must not deadlock).
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_, _ = tr.Dial("client", "ghost", 80)
		}()
		if !panicked {
			t.Fatalf("expected Dial to unknown node to panic")
		}
		// Dialer returns error (not panic) for unknown host.
		if _, err := tr.Dialer("client")(context.Background(), "tcp", "ghost:80"); err == nil {
			t.Fatalf("expected Dialer error for unknown host")
		}

		// 2. MaxRetransmits exhaustion fails Dial instead of hanging forever.
		netw.Cut("client", "server")
		dialErrCh := make(chan error, 1)
		go func() {
			_, err := tr.Dial("client", "server", 7400)
			dialErrCh <- err
		}()
		netw.Settle()
		for range 4 {
			netw.Advance(20 * time.Millisecond)
		}
		if err := <-dialErrCh; !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("expected ErrDeadlineExceeded on SYN retransmit exhaustion, got %v", err)
		}
		netw.Heal("client", "server")

		// 3. Duplicate SYN delivered after srvConn.Close() must NOT resurrect a zombie Accept().
		ln, err := tr.Listen("server", 7400)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		cliCh := make(chan *sim.Conn, 1)
		go func() {
			c, err := tr.Dial("client", "server", 7400)
			if err == nil {
				cliCh <- c
			}
		}()
		netw.Settle()
		synID := netw.Pending()[0].ID
		dupSyn, ok := netw.Duplicate(synID)
		if !ok {
			t.Fatalf("Duplicate(SYN) failed")
		}
		netw.Deliver(synID)
		netw.DeliverDue(4) // deliver SYNACK
		cli := <-cliCh
		srv, err := ln.AcceptConn()
		if err != nil {
			t.Fatalf("AcceptConn: %v", err)
		}
		_ = cli.Close()
		_ = srv.Close()
		for range 4 {
			netw.DeliverDue(8)
		}

		// Deliver the delayed duplicate SYN now: server must send RST and NOT enqueue a zombie conn!
		netw.Deliver(dupSyn.ID)
		netw.DeliverDue(4)
		zombieCh := make(chan struct{}, 1)
		go func() {
			if c, err := ln.AcceptConn(); err == nil {
				_ = c.Close()
				zombieCh <- struct{}{}
			}
		}()
		netw.Settle()
		select {
		case <-zombieCh:
			t.Fatalf("duplicate SYN after close resurrected a zombie accepted connection")
		default:
		}
	})
}

func TestTransport_ListenerQueueWrapGrowFIFOAndCloseDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes: []sim.NodeID{"client", "server"},
		})
		defer tr.Close()
		netw := tr.Network()

		ln, err := tr.Listen("server", 7500)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}

		// Queue 18 connections (exceeds minQueueCap=8 and forces wrap + growth).
		const total = 18
		clients := make([]*sim.Conn, total)
		var wg sync.WaitGroup
		for i := range total {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := tr.Dial("client", "server", 7500)
				if err != nil {
					t.Errorf("Dial %d: %v", idx, err)
					return
				}
				clients[idx] = c
				_, _ = fmt.Fprintf(c, "id-%02d", idx)
			}()
			netw.Settle()
			for _, p := range netw.Pending() {
				if p.Payload.Kind == sim.SegSYN {
					netw.Deliver(p.ID)
				}
			}
			for range 4 {
				netw.DeliverDue(8)
			}
		}
		wg.Wait()

		// Accept first 12 and verify exact FIFO ordering (0..11).
		for i := range 12 {
			srv, err := ln.AcceptConn()
			if err != nil {
				t.Fatalf("AcceptConn %d: %v", i, err)
			}
			buf := make([]byte, 5)
			if _, err := io.ReadFull(srv, buf); err != nil {
				t.Fatalf("ReadFull %d: %v", i, err)
			}
			want := fmt.Sprintf("id-%02d", i)
			if string(buf) != want {
				t.Fatalf("accepted %d payload = %q, want %q", i, buf, want)
			}
			_ = srv.Close()
			_ = clients[i].Close()
		}

		// Close listener with 6 unaccepted connections still queued: all must be drained & aborted.
		if err := ln.Close(); err != nil {
			t.Fatalf("Listener.Close: %v", err)
		}
		for range 4 {
			netw.DeliverDue(16)
		}
		for i := 12; i < total; i++ {
			buf := make([]byte, 1)
			if _, err := clients[i].Read(buf); err == nil {
				t.Fatalf("unaccepted client %d should fail after Listener.Close drain", i)
			}
			_ = clients[i].Close()
		}
	})
}

func TestTransport_PostCloseOutOfOrderFINReturnsRST(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:              []sim.NodeID{"client", "server"},
			RetransmitInterval: 50 * time.Millisecond,
			MaxRetransmits:     4,
		})
		defer tr.Close()
		netw := tr.Network()

		ln, err := tr.Listen("server", 7600)
		if err != nil {
			t.Fatalf("Listen: %v", err)
		}
		defer ln.Close()

		srvConnCh := make(chan *sim.Conn, 1)
		go func() {
			c, err := ln.AcceptConn()
			if err == nil {
				srvConnCh <- c
			}
		}()
		cliConnCh := make(chan *sim.Conn, 1)
		go func() {
			c, err := tr.Dial("client", "server", 7600)
			if err == nil {
				cliConnCh <- c
			}
		}()
		netw.DeliverDue(4)
		cli := <-cliConnCh
		srv := <-srvConnCh

		// Client closes first and lingers in FIN_WAIT_1.
		if err := cli.Close(); err != nil {
			t.Fatalf("cli.Close: %v", err)
		}
		// Server sends DATA(seq=0..5) and FIN(seq=5) before receiving client's FIN.
		if _, err := srv.Write([]byte("hello")); err != nil {
			t.Fatalf("srv.Write: %v", err)
		}
		if err := srv.Close(); err != nil {
			t.Fatalf("srv.Close: %v", err)
		}
		netw.Settle()

		// Drop server->client SegData and deliver server->client SegFIN(seq=5).
		var finID uint64
		var finFound bool
		for _, env := range netw.Pending() {
			if env.From == "server" && env.To == "client" {
				switch env.Payload.Kind {
				case sim.SegData:
					netw.Drop(env.ID)
				case sim.SegFIN:
					finID = env.ID
					finFound = true
				}
			}
		}
		if !finFound {
			t.Fatalf("expected pending server->client SegFIN")
		}
		netw.Deliver(finID)
		netw.Settle()

		var sawRST bool
		var sawFinACK bool
		for _, env := range netw.Pending() {
			if env.From == "client" && env.To == "server" {
				if env.Payload.Kind == sim.SegRST {
					sawRST = true
				}
				if env.Payload.Kind == sim.SegACK && env.Payload.AckFIN && env.Payload.AckSeq == 5 {
					sawFinACK = true
				}
			}
		}
		if sawFinACK {
			t.Fatalf("out-of-order post-close FIN(seq=5) must not be ACKed with SegACK(AckSeq=5, AckFIN=true)")
		}
		if !sawRST {
			t.Fatalf("expected SegRST in response to out-of-order post-close FIN(seq=5)")
		}
	})
}
