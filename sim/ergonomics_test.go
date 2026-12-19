package sim_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
)

func TestNetwork_DeliverAllCascadesAndMaxStepsCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delivered []string
		var netw *sim.Network[string]
		netw = sim.New(sim.Config[string]{
			Nodes: []sim.NodeID{"a", "b", "c"},
			Deliver: func(env sim.Envelope[string]) {
				delivered = append(delivered, fmt.Sprintf("%s->%s:%s", env.From, env.To, env.Payload))
				switch env.Payload {
				case "hop1":
					netw.Send("b", "c", "hop2")
				case "hop2":
					netw.Send("c", "a", "hop3")
				}
			},
		})

		// Empty network delivers 0.
		if got := netw.DeliverAll(0); got != 0 {
			t.Fatalf("DeliverAll(0) on empty = %d, want 0", got)
		}

		netw.Send("a", "b", "hop1")
		if got := netw.DeliverAll(0); got != 3 {
			t.Fatalf("DeliverAll(0) cascading hops = %d, want 3", got)
		}
		if len(delivered) != 3 || delivered[2] != "c->a:hop3" {
			t.Fatalf("unexpected delivery log: %v", delivered)
		}
	})

	// Infinite ping-pong is strictly capped by maxSteps.
	synctest.Test(t, func(t *testing.T) {
		var netw *sim.Network[int]
		netw = sim.New(sim.Config[int]{
			Nodes: []sim.NodeID{"a", "b"},
			Deliver: func(env sim.Envelope[int]) {
				netw.Send(env.To, env.From, env.Payload+1)
			},
		})
		netw.Send("a", "b", 1)
		if got := netw.DeliverAll(7); got != 7 {
			t.Fatalf("DeliverAll(7) = %d, want 7", got)
		}
		if len(netw.Pending()) != 1 {
			t.Fatalf("expected 1 remaining ping-pong envelope, got %d", len(netw.Pending()))
		}
	})
}

func TestNetwork_PumpDelaysIdleStepUntilAndFiltered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log []string
		var gotTarget atomic.Bool
		var netw *sim.Network[string]
		netw = sim.New(sim.Config[string]{
			Nodes: []sim.NodeID{"a", "b", "c"},
			Deliver: func(env sim.Envelope[string]) {
				log = append(log, env.Payload)
				if env.Payload == "m1" {
					netw.Send("b", "c", "m2")
				}
				if env.Payload == "m2" {
					gotTarget.Store(true)
					netw.Send("c", "a", "extra")
				}
			},
		})

		// Empty network + until == nil must not spin Advances.
		if got := netw.Pump(10, 10*time.Millisecond, nil); got != 0 {
			t.Fatalf("Pump on empty = %d, want 0", got)
		}
		if adv := netw.Stats().Advances; adv != 0 {
			t.Fatalf("expected 0 advances on idle empty network with nil until, got %d", adv)
		}

		netw.SetDelay("a", "b", 25*time.Millisecond)
		netw.SetDelay("b", "c", 15*time.Millisecond)
		netw.Send("a", "b", "m1")

		// idleStep <= 0 cannot advance past delay -> delivers 0.
		if got := netw.Pump(10, 0, nil); got != 0 {
			t.Fatalf("Pump with idleStep=0 delivered %d before delay elapsed", got)
		}

		// Pump with idleStep=10ms stops immediately when until() flips true (before delivering "extra").
		got := netw.Pump(50, 10*time.Millisecond, gotTarget.Load)
		if got != 2 {
			t.Fatalf("Pump delivered %d, want 2 (log=%v)", got, log)
		}
		if !gotTarget.Load() {
			t.Fatalf("expected until predicate to be satisfied")
		}
		if pending := netw.Pending(); len(pending) != 1 || pending[0].Payload != "extra" {
			t.Fatalf("expected 'extra' to remain undelivered after until() became true, got %+v", pending)
		}

		// Deliver remaining with nil until.
		if rem := netw.Pump(10, 10*time.Millisecond, nil); rem != 1 {
			t.Fatalf("expected 1 remaining delivery, got %d", rem)
		}

		// Timer-driven wakeup with no initially pending messages and non-nil until.
		var timerSent atomic.Bool
		var timerDelivered atomic.Bool
		go func() {
			time.Sleep(30 * time.Millisecond)
			timerSent.Store(true)
			netw.Send("a", "c", "from-timer")
		}()
		netw.Pump(20, 10*time.Millisecond, func() bool {
			if timerSent.Load() && len(netw.Pending()) == 0 {
				timerDelivered.Store(true)
				return true
			}
			return false
		})
		if !timerDelivered.Load() {
			t.Fatalf("expected timer-driven send to be woken and delivered by Pump")
		}
	})

	// PumpFiltered delivers only matching envelopes and leaves blocked ones pending.
	synctest.Test(t, func(t *testing.T) {
		var delivered []string
		netw := sim.New(sim.Config[string]{
			Nodes: []sim.NodeID{"a", "b", "c"},
			Deliver: func(env sim.Envelope[string]) {
				delivered = append(delivered, env.Payload)
			},
		})
		netw.SetDelay("a", "c", 20*time.Millisecond)
		netw.Send("a", "b", "drop-me")
		netw.Send("a", "c", "keep-me")

		got := netw.PumpFiltered(
			20,
			10*time.Millisecond,
			func(env sim.Envelope[string]) bool { return env.To == "c" },
			func() bool { return len(delivered) == 1 },
		)
		if got != 1 || len(delivered) != 1 || delivered[0] != "keep-me" {
			t.Fatalf("PumpFiltered got=%d delivered=%v, want [keep-me]", got, delivered)
		}
		pending := netw.Pending()
		if len(pending) != 1 || pending[0].Payload != "drop-me" {
			t.Fatalf("expected filtered envelope 'drop-me' to remain pending, got %+v", pending)
		}
		// allow == nil delivers everything remaining.
		if rem := netw.PumpFiltered(10, 0, nil, nil); rem != 1 {
			t.Fatalf("PumpFiltered(allow=nil) delivered %d, want 1", rem)
		}
	})
}

func TestNetwork_PumpDeterminismPBTAndReplay(t *testing.T) {
	prop := func(ht *homun.T) {
		delayMs := ht.Draw("delay_ms", gen.IntRange(0, 40))
		count := ht.Draw("count", gen.IntRange(1, 6))

		runOnce := func() []int {
			var seq []int
			homun.SyncTest(ht, func(ht *homun.T) {
				netw := sim.New(sim.Config[int]{
					Nodes: []sim.NodeID{"a", "b", "c"},
					Deliver: func(env sim.Envelope[int]) {
						seq = append(seq, env.Payload)
					},
				})
				netw.SetDelay("a", "b", time.Duration(delayMs)*time.Millisecond)
				netw.SetDelay("a", "c", time.Duration(delayMs/2)*time.Millisecond)
				for i := range count {
					netw.Send("a", "b", i*2)
					netw.Send("a", "c", i*2+1)
				}
				netw.PumpFiltered(200, 10*time.Millisecond, func(env sim.Envelope[int]) bool {
					return env.To == "c"
				}, func() bool {
					return len(seq) == count
				})
				netw.Pump(200, 10*time.Millisecond, nil)
			})
			return seq
		}

		first := runOnce()
		second := runOnce()
		if len(first) != count*2 || fmt.Sprint(first) != fmt.Sprint(second) {
			ht.Fatalf("non-deterministic Pump order: %v vs %v", first, second)
		}
	}
	homun.Check(t, prop, homun.WithChecks(20), homun.WithNoCache())
}

func TestPipeHTTP_StreamingFlushContextCancelPanicAndTrailers(t *testing.T) {
	assertPanics(t, "NewPipeHTTP(nil)", func() { sim.NewPipeHTTP(nil) })
	assertPanics(t, "nil PipeHTTP.Client", func() { (*sim.PipeHTTP)(nil).Client() })

	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			var streamCanceled atomic.Bool
			var streamDone atomic.Bool

			mux := http.NewServeMux()
			mux.HandleFunc("/empty", func(w http.ResponseWriter, r *http.Request) {
				// No WriteHeader / Write -> defaults to 200 OK.
			})
			mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("Trailer", "X-Digest")
				w.Header().Set("X-Method", r.Method)
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(bytes.ToUpper(body))
				w.Header().Set("X-Digest", "ok")
				w.Header().Set(http.TrailerPrefix+"X-Extra", "yes")
			})
			mux.HandleFunc("/sse", func(w http.ResponseWriter, r *http.Request) {
				defer streamDone.Store(true)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, ok := w.(http.Flusher)
				if !ok {
					ht.Errorf("PipeHTTP ResponseWriter does not implement http.Flusher")
					return
				}
				flusher.Flush()
				for i := 1; ; i++ {
					select {
					case <-r.Context().Done():
						streamCanceled.Store(true)
						return
					case <-time.After(10 * time.Millisecond):
						if _, err := fmt.Fprintf(w, "data: event-%d\n", i); err != nil {
							streamCanceled.Store(true)
							return
						}
						flusher.Flush()
					}
				}
			})
			mux.HandleFunc("/panic-before", func(w http.ResponseWriter, r *http.Request) {
				panic("boom-before")
			})
			mux.HandleFunc("/panic-after", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				_, _ = w.Write([]byte("partial"))
				panic("boom-after")
			})
			mux.HandleFunc("/hang", func(w http.ResponseWriter, r *http.Request) {
				<-r.Context().Done()
			})

			pipe := sim.NewPipeHTTP(mux)
			defer pipe.Close()
			client := pipe.Client()

			// 1. Default 200 OK on empty handler.
			resp, err := client.Get("http://sim/empty")
			if err != nil {
				ht.Fatalf("GET /empty: %v", err)
			}
			b, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK || len(b) != 0 {
				ht.Fatalf("GET /empty = (%d, %q, %v)", resp.StatusCode, b, err)
			}

			// 2. POST body + custom status + headers + trailers.
			resp, err = client.Post("http://sim/echo", "text/plain", strings.NewReader("hello pipe"))
			if err != nil {
				ht.Fatalf("POST /echo: %v", err)
			}
			b, err = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusCreated || string(b) != "HELLO PIPE" {
				ht.Fatalf("POST /echo = (%d, %q, %v)", resp.StatusCode, b, err)
			}
			if resp.Header.Get("X-Method") != http.MethodPost {
				ht.Fatalf("X-Method = %q", resp.Header.Get("X-Method"))
			}
			if resp.Trailer.Get("X-Digest") != "ok" || resp.Trailer.Get("X-Extra") != "yes" {
				ht.Fatalf("unexpected trailers: %v", resp.Trailer)
			}

			// 3. Streaming SSE: RoundTrip unblocks immediately on Flush(), reads 2 chunks across
			// virtual time, and closing resp.Body cancels handler's r.Context() promptly.
			resp, err = client.Get("http://sim/sse")
			if err != nil {
				ht.Fatalf("GET /sse: %v", err)
			}
			sc := bufio.NewScanner(resp.Body)
			if !sc.Scan() || sc.Text() != "data: event-1" {
				ht.Fatalf("first SSE line = %q err=%v", sc.Text(), sc.Err())
			}
			if !sc.Scan() || sc.Text() != "data: event-2" {
				ht.Fatalf("second SSE line = %q err=%v", sc.Text(), sc.Err())
			}
			_ = resp.Body.Close()
			pipe.Wait()
			if !streamCanceled.Load() || !streamDone.Load() {
				ht.Fatalf("expected streaming handler to observe cancel and exit: canceled=%v done=%v",
					streamCanceled.Load(), streamDone.Load())
			}

			// 4. Panic before WriteHeader propagates error without deadlock.
			if _, err := client.Get("http://sim/panic-before"); err == nil || !strings.Contains(err.Error(), "boom-before") {
				ht.Fatalf("expected panic-before error, got %v", err)
			}

			// 5. Panic after WriteHeader surfaces error on Body.Read without deadlock.
			resp, err = client.Get("http://sim/panic-after")
			if err != nil {
				ht.Fatalf("GET /panic-after headers: %v", err)
			}
			_, readErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if readErr == nil || !strings.Contains(readErr.Error(), "boom-after") {
				ht.Fatalf("expected panic-after body read error, got %v", readErr)
			}

			// 6. Request context timeout before headers unblocks RoundTrip and cancels handler.
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://sim/hang", nil)
			if err != nil {
				ht.Fatal(err)
			}
			if _, err := client.Do(req); !errors.Is(err, context.DeadlineExceeded) {
				ht.Fatalf("expected DeadlineExceeded on /hang, got %v", err)
			}
			pipe.Wait()

			// 7. PipeHTTP.Close cancels active streaming handler and rejects subsequent requests.
			streamCanceled.Store(false)
			streamDone.Store(false)
			resp, err = client.Get("http://sim/sse")
			if err != nil {
				ht.Fatalf("GET /sse (2): %v", err)
			}
			if err := pipe.Close(); err != nil {
				ht.Fatalf("PipeHTTP.Close: %v", err)
			}
			if !streamCanceled.Load() || !streamDone.Load() {
				ht.Fatalf("PipeHTTP.Close did not cancel and join streaming handler")
			}
			_ = resp.Body.Close()
			freshReq, err := http.NewRequest(http.MethodGet, "http://sim/empty", nil)
			if err != nil {
				ht.Fatal(err)
			}
			if _, err := pipe.RoundTrip(freshReq); !errors.Is(err, net.ErrClosed) {
				ht.Fatalf("RoundTrip after Close err=%v, want net.ErrClosed", err)
			}
			if _, err := pipe.RoundTrip(nil); err == nil {
				ht.Fatalf("RoundTrip(nil) succeeded, want error")
			}
		})
	}, homun.WithChecks(3), homun.WithNoCache())
}

func TestTransport_ServeHTTPAndHTTPClientBubbleSafe(t *testing.T) {
	assertPanics(t, "nil Transport.ServeHTTP", func() {
		_, _ = (*sim.Transport)(nil).ServeHTTP("api", 80, http.NewServeMux())
	})
	assertPanics(t, "nil Transport.HTTPClient", func() {
		_ = (*sim.Transport)(nil).HTTPClient("client", time.Second)
	})

	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			tr := sim.NewTransport(sim.TransportConfig{
				Nodes:          []sim.NodeID{"client", "api"},
				MaxSegmentSize: 64,
			})
			defer tr.Close()

			assertPanics(t, "ServeHTTP nil handler", func() {
				_, _ = tr.ServeHTTP("api", 80, nil)
			})
			if _, err := tr.ServeHTTP("api", -1, http.NewServeMux()); err == nil {
				ht.Fatalf("expected error for negative port")
			}
			if _, err := tr.ServeHTTP("api", 70000, http.NewServeMux()); err == nil {
				ht.Fatalf("expected error for port > 65535")
			}

			var reqCount atomic.Int32
			var blockedStarted atomic.Bool
			var blockedExited atomic.Bool
			var addrMu sync.Mutex
			var remoteAddrs []string

			mux := http.NewServeMux()
			mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
				addrMu.Lock()
				remoteAddrs = append(remoteAddrs, r.RemoteAddr)
				addrMu.Unlock()
				n := reqCount.Add(1)
				_, _ = fmt.Fprintf(w, "pong-%d", n)
			})
			mux.HandleFunc("/block", func(w http.ResponseWriter, r *http.Request) {
				blockedStarted.Store(true)
				defer blockedExited.Store(true)
				<-r.Context().Done()
			})

			fix, err := tr.ServeHTTP("api", 0, mux)
			if err != nil {
				ht.Fatalf("ServeHTTP: %v", err)
			}
			defer fix.Close()
			if !strings.HasPrefix(fix.Addr, "api:") {
				ht.Fatalf("unexpected fixture Addr %q", fix.Addr)
			}

			client := tr.HTTPClient("client", time.Second)
			defer client.CloseIdleConnections()

			netw := tr.Network()
			netw.SetDelay("client", "api", 10*time.Millisecond)
			netw.SetDelay("api", "client", 10*time.Millisecond)

			// Run two sequential requests over keep-alive connection using Network.Pump!
			for i := 1; i <= 2; i++ {
				var done atomic.Bool
				var gotBody string
				var gotErr error
				var wg sync.WaitGroup
				wg.Go(func() {
					defer done.Store(true)
					resp, err := client.Get("http://" + fix.Addr + "/ping")
					if err != nil {
						gotErr = err
						return
					}
					defer resp.Body.Close()
					b, err := io.ReadAll(resp.Body)
					gotBody, gotErr = string(b), err
				})
				netw.Pump(200, 10*time.Millisecond, done.Load)
				wg.Wait()
				if gotErr != nil || gotBody != fmt.Sprintf("pong-%d", i) {
					ht.Fatalf("request %d = (%q, %v), want pong-%d", i, gotBody, gotErr, i)
				}
			}

			// Verify genuine HTTP/1.1 keep-alive connection reuse: identical r.RemoteAddr
			// across both requests and exactly 2 active conn ends (client + server) before
			// CloseIdleConnections().
			addrMu.Lock()
			addrs := append([]string(nil), remoteAddrs...)
			addrMu.Unlock()
			if len(addrs) != 2 || addrs[0] == "" || addrs[0] != addrs[1] {
				ht.Fatalf("expected identical RemoteAddr across keep-alive requests, got %v", addrs)
			}
			if active := tr.ActiveConns(); len(active) != 2 {
				ht.Fatalf("expected len(tr.ActiveConns()) == 2 for single reused keep-alive conn, got %d", len(active))
			}

			// Start an in-flight blocking handler, pump until handler is running, then call
			// fix.Close() to verify bubble-safe context cancellation and handler joining!
			var blockClientWG sync.WaitGroup
			blockClientWG.Go(func() {
				resp, err := client.Get("http://" + fix.Addr + "/block")
				if err == nil {
					_ = resp.Body.Close()
				}
			})
			netw.Pump(200, 10*time.Millisecond, blockedStarted.Load)
			if !blockedStarted.Load() {
				ht.Fatalf("blocking handler never started")
			}

			// fix.Close() must cancel handler r.Context(), close server/listener, reset conns,
			// and join Serve + handler goroutines!
			if err := fix.Close(); err != nil {
				ht.Fatalf("fix.Close: %v", err)
			}
			if !blockedExited.Load() {
				ht.Fatalf("fix.Close returned before in-flight handler exited")
			}
			// Idempotent close & nil close.
			if err := fix.Close(); err != nil {
				ht.Fatalf("second fix.Close: %v", err)
			}
			if err := (*sim.HTTPServerFixture)(nil).Close(); err != nil {
				ht.Fatalf("nil fix.Close: %v", err)
			}

			// Deliver RST to client so blockClientWG exits cleanly.
			netw.Pump(200, 10*time.Millisecond, nil)
			client.CloseIdleConnections()
			blockClientWG.Wait()
		})
	}, homun.WithChecks(3), homun.WithNoCache())

	// Crash-before-fix.Close() must not hang or leak bubble goroutines.
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{Nodes: []sim.NodeID{"client", "api"}})
		defer tr.Close()
		fix, err := tr.ServeHTTP("api", 80, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		if err != nil {
			t.Fatal(err)
		}
		tr.Network().Crash("api")
		if err := fix.Close(); err != nil {
			t.Fatalf("fix.Close after Crash: %v", err)
		}
	})
}

func TestPipeHTTP_ConcurrentStreamingAndCloseUnderRace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			f := w.(http.Flusher)
			f.Flush()
			for i := range 20 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(5 * time.Millisecond):
					if _, err := fmt.Fprintf(w, "chunk-%d\n", i); err != nil {
						return
					}
					f.Flush()
				}
			}
		})
		pipe := sim.NewPipeHTTP(mux)
		client := pipe.Client()

		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				resp, err := client.Get("http://sim/stream")
				if err != nil {
					return
				}
				sc := bufio.NewScanner(resp.Body)
				for range 3 {
					if !sc.Scan() {
						break
					}
				}
				_ = resp.Body.Close()
			})
		}
		// Start one long-lived reader that gets interrupted by pipe.Close().
		started := make(chan struct{})
		wg.Go(func() {
			resp, err := client.Get("http://sim/stream")
			if err != nil {
				close(started)
				return
			}
			close(started)
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		})
		<-started
		time.Sleep(12 * time.Millisecond)
		if err := pipe.Close(); err != nil {
			t.Fatalf("pipe.Close: %v", err)
		}
		wg.Wait()
	})
}

func TestHTTPServerFixture_ScopedCloseAndPostClose503(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:              []sim.NodeID{"client", "api"},
			RetransmitInterval: 20 * time.Millisecond,
		})
		defer tr.Close()

		fixA, err := tr.ServeHTTP("api", 80, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("from-A"))
		}))
		if err != nil {
			t.Fatalf("ServeHTTP A: %v", err)
		}
		defer fixA.Close()

		var bCalls atomic.Int32
		fixB, err := tr.ServeHTTP("api", 81, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := bCalls.Add(1)
			_, _ = fmt.Fprintf(w, "from-B-%d", n)
		}))
		if err != nil {
			t.Fatalf("ServeHTTP B: %v", err)
		}
		defer fixB.Close()

		clientA := tr.HTTPClient("client", time.Second)
		defer clientA.CloseIdleConnections()
		clientB := tr.HTTPClient("client", time.Second)
		defer clientB.CloseIdleConnections()

		netw := tr.Network()
		doGet := func(c *http.Client, url string) (string, error) {
			var done atomic.Bool
			var body string
			var reqErr error
			var wg sync.WaitGroup
			wg.Go(func() {
				defer done.Store(true)
				resp, err := c.Get(url)
				if err != nil {
					reqErr = err
					return
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				body, reqErr = string(b), err
			})
			netw.Pump(200, 10*time.Millisecond, done.Load)
			wg.Wait()
			return body, reqErr
		}

		// Warm keep-alive connections to both servers on the same node "api".
		if got, err := doGet(clientA, "http://"+fixA.Addr+"/"); err != nil || got != "from-A" {
			t.Fatalf("GET A = (%q, %v)", got, err)
		}
		if got, err := doGet(clientB, "http://"+fixB.Addr+"/"); err != nil || got != "from-B-1" {
			t.Fatalf("GET B #1 = (%q, %v)", got, err)
		}

		// Close fixA only; fixB's live keep-alive connection on the same node must stay intact.
		if err := fixA.Close(); err != nil {
			t.Fatalf("fixA.Close: %v", err)
		}
		clientA.CloseIdleConnections()
		netw.Pump(200, 10*time.Millisecond, nil)

		if got, err := doGet(clientB, "http://"+fixB.Addr+"/"); err != nil || got != "from-B-2" {
			t.Fatalf("GET B #2 after fixA.Close = (%q, %v), want from-B-2", got, err)
		}

		// Post-close handler invocation must return 503 Service Unavailable (not silent 200 OK).
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		fixA.Server.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("post-close handler status = %d, want 503", rec.Code)
		}
	})
}

func TestPipeHTTP_GoexitHeadAndCloseBlockedRoundTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blockedEntered := make(chan struct{})
		var headWriteN int
		var headWriteErr error

		mux := http.NewServeMux()
		mux.HandleFunc("/goexit-before", func(w http.ResponseWriter, r *http.Request) {
			runtime.Goexit()
		})
		mux.HandleFunc("/goexit-after", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			runtime.Goexit()
		})
		mux.HandleFunc("/head", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "11")
			headWriteN, headWriteErr = w.Write([]byte("hello world"))
		})
		mux.HandleFunc("/block-headers", func(w http.ResponseWriter, r *http.Request) {
			close(blockedEntered)
			<-r.Context().Done()
		})

		pipe := sim.NewPipeHTTP(mux)
		defer pipe.Close()
		client := pipe.Client()

		// 1. runtime.Goexit before headers is reported distinctly from panic.
		if _, err := client.Get("http://sim/goexit-before"); err == nil || !strings.Contains(err.Error(), "runtime.Goexit") {
			t.Fatalf("GET /goexit-before err = %v, want runtime.Goexit error", err)
		}

		// 2. runtime.Goexit after headers surfaces on Body.Read.
		resp, err := client.Get("http://sim/goexit-after")
		if err != nil {
			t.Fatalf("GET /goexit-after headers err = %v", err)
		}
		_, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr == nil || !strings.Contains(readErr.Error(), "runtime.Goexit") {
			t.Fatalf("GET /goexit-after body err = %v, want runtime.Goexit error", readErr)
		}

		// 3. HEAD suppresses body bytes while committing headers and returning (len(p), nil).
		resp, err = client.Head("http://sim/head")
		if err != nil {
			t.Fatalf("HEAD /head err = %v", err)
		}
		b, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || len(b) != 0 {
			t.Fatalf("HEAD body = (%q, %v), want empty", b, err)
		}
		if headWriteN != 11 || headWriteErr != nil {
			t.Fatalf("HEAD handler Write = (%d, %v), want (11, nil)", headWriteN, headWriteErr)
		}
		if resp.Header.Get("Content-Type") == "" || resp.ContentLength != 11 {
			t.Fatalf("HEAD headers Content-Type=%q ContentLength=%d", resp.Header.Get("Content-Type"), resp.ContentLength)
		}

		// 4. PipeHTTP.Close cancels RoundTrip blocked waiting for headers with net.ErrClosed.
		var rtErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			req, err := http.NewRequest(http.MethodGet, "http://sim/block-headers", nil)
			if err != nil {
				rtErr = err
				return
			}
			_, rtErr = pipe.RoundTrip(req)
		})
		<-blockedEntered
		if err := pipe.Close(); err != nil {
			t.Fatalf("pipe.Close: %v", err)
		}
		wg.Wait()
		if !errors.Is(rtErr, net.ErrClosed) {
			t.Fatalf("blocked RoundTrip on Close err = %v, want net.ErrClosed", rtErr)
		}
	})
}

func TestNetwork_PumpNoSpinOnBlockedAndNoTrailingAdvance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var delivered []string
		var netw *sim.Network[string]
		netw = sim.New(sim.Config[string]{
			Nodes: []sim.NodeID{"a", "b", "c"},
			Deliver: func(env sim.Envelope[string]) {
				delivered = append(delivered, env.Payload)
			},
		})

		// 1. Cut link with already-due pending message and until == nil must not spin Advances.
		netw.Cut("a", "b")
		netw.Send("a", "b", "stuck")
		if got := netw.Pump(50, 10*time.Millisecond, nil); got != 0 {
			t.Fatalf("Pump on cut link delivered %d, want 0", got)
		}
		if adv := netw.Stats().Advances; adv != 0 {
			t.Fatalf("Pump on cut link spun %d advances, want 0", adv)
		}

		// 2. PumpFiltered with until == nil and only filtered-out due envelopes must not spin Advances.
		netw.Heal("a", "b")
		if got := netw.PumpFiltered(50, 10*time.Millisecond, func(sim.Envelope[string]) bool { return false }, nil); got != 0 {
			t.Fatalf("PumpFiltered(allow=false) delivered %d, want 0", got)
		}
		if adv := netw.Stats().Advances; adv != 0 {
			t.Fatalf("PumpFiltered on filtered-out due envelope spun %d advances, want 0", adv)
		}

		// 3. PumpFiltered when Deliver returns false must continue without advancing time.
		netw.Send("a", "c", "second")
		droppedOnce := false
		advBefore := netw.Stats().Advances
		got := netw.PumpFiltered(10, 10*time.Millisecond, func(env sim.Envelope[string]) bool {
			if env.Payload == "stuck" && !droppedOnce {
				droppedOnce = true
				netw.Drop(env.ID)
				return true
			}
			return env.Payload == "second"
		}, nil)
		if got != 1 || len(delivered) != 1 || delivered[0] != "second" {
			t.Fatalf("PumpFiltered after failed Deliver = (%d, %v), want (1, [second])", got, delivered)
		}
		if netw.Stats().Advances != advBefore {
			t.Fatalf("PumpFiltered advanced time (%d -> %d) when Deliver returned false", advBefore, netw.Stats().Advances)
		}

		// 4. Final step must never perform a wasted trailing Advance.
		advBefore = netw.Stats().Advances
		netw.Pump(3, 10*time.Millisecond, func() bool { return false })
		if gotAdv := netw.Stats().Advances - advBefore; gotAdv != 2 {
			t.Fatalf("Pump(maxSteps=3) advances = %d, want 2 (no trailing advance)", gotAdv)
		}
		advBefore = netw.Stats().Advances
		netw.PumpFiltered(3, 10*time.Millisecond, func(sim.Envelope[string]) bool { return true }, func() bool { return false })
		if gotAdv := netw.Stats().Advances - advBefore; gotAdv != 2 {
			t.Fatalf("PumpFiltered(maxSteps=3) advances = %d, want 2 (no trailing advance)", gotAdv)
		}
	})
}

type trackingCloseBody struct {
	r      io.Reader
	closed atomic.Bool
}

func (b *trackingCloseBody) Read(p []byte) (int, error) { return b.r.Read(p) }
func (b *trackingCloseBody) Close() error {
	b.closed.Store(true)
	return nil
}

func TestPipeHTTP_AbortHandlerPreCanceledWriteBlockedRaceWriteHeaderEdgeAndNil(t *testing.T) {
	// 1. Nil receiver methods.
	(*sim.PipeHTTP)(nil).Wait()
	if err := (*sim.PipeHTTP)(nil).Close(); err != nil {
		t.Fatalf("nil PipeHTTP.Close = %v, want nil", err)
	}
	nilReq, err := http.NewRequest(http.MethodGet, "http://sim/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (*sim.PipeHTTP)(nil).RoundTrip(nilReq); err == nil {
		t.Fatalf("nil PipeHTTP.RoundTrip succeeded, want error")
	}

	synctest.Test(t, func(t *testing.T) {
		var writeBlockedStarted chan struct{}
		var writeErrCh chan error
		var handlerCtxDone atomic.Bool

		mux := http.NewServeMux()
		mux.HandleFunc("/abort-before", func(w http.ResponseWriter, r *http.Request) {
			panic(http.ErrAbortHandler)
		})
		mux.HandleFunc("/abort-after", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte("partial"))
			panic(http.ErrAbortHandler)
		})
		mux.HandleFunc("/blocked-write", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			go func() {
				<-r.Context().Done()
				handlerCtxDone.Store(true)
			}()
			close(writeBlockedStarted)
			_, err := w.Write([]byte("payload-blocked-in-pipe"))
			writeErrCh <- err
		})
		mux.HandleFunc("/bad-code-99", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(99)
		})
		mux.HandleFunc("/bad-code-1000", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(1000)
		})
		mux.HandleFunc("/informational-and-dup", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Before", "initial")
			w.WriteHeader(http.StatusContinue)   // 100 ignored
			w.WriteHeader(http.StatusEarlyHints) // 103 ignored
			w.WriteHeader(http.StatusCreated)    // 201 commits
			w.WriteHeader(http.StatusTeapot)     // second WriteHeader no-op
			// Post-WriteHeader mutations must not alter snapshot headers.
			w.Header().Set("X-Before", "mutated")
			w.Header().Set("X-After", "added-late")
		})
		mux.HandleFunc("/multi-trailer", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Trailer", "X-A, X-B")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
			w.Header().Set("X-A", "val-a")
			w.Header().Set("X-B", "val-b")
		})
		mux.HandleFunc("/bad-cl", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", r.URL.Query().Get("v"))
			w.WriteHeader(http.StatusOK)
		})

		pipe := sim.NewPipeHTTP(mux)
		client := pipe.Client()

		// 2. panic(http.ErrAbortHandler) before & after headers.
		if _, err := client.Get("http://sim/abort-before"); !errors.Is(err, http.ErrAbortHandler) {
			t.Fatalf("GET /abort-before err = %v, want http.ErrAbortHandler", err)
		}
		resp, err := client.Get("http://sim/abort-after")
		if err != nil {
			t.Fatalf("GET /abort-after headers err = %v", err)
		}
		_, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !errors.Is(readErr, http.ErrAbortHandler) {
			t.Fatalf("GET /abort-after body err = %v, want http.ErrAbortHandler", readErr)
		}

		// 3. Pre-canceled ctx closes req.Body and returns context.Canceled.
		canceledCtx, cancelFn := context.WithCancel(context.Background())
		cancelFn()
		preCancelBody := &trackingCloseBody{r: strings.NewReader("ignored")}
		req, err := http.NewRequestWithContext(canceledCtx, http.MethodPost, "http://sim/multi-trailer", preCancelBody)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pipe.RoundTrip(req); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled RoundTrip err = %v, want context.Canceled", err)
		}
		if !preCancelBody.closed.Load() {
			t.Fatalf("pre-canceled RoundTrip did not close req.Body")
		}

		// 4. Mid-body client ctx cancel + resp.Body.Close unblocks blocked w.Write with io.ErrClosedPipe.
		writeBlockedStarted = make(chan struct{})
		writeErrCh = make(chan error, 1)
		handlerCtxDone.Store(false)
		midCtx, midCancel := context.WithCancel(context.Background())
		midReq, err := http.NewRequestWithContext(midCtx, http.MethodGet, "http://sim/blocked-write", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err = client.Do(midReq)
		if err != nil {
			t.Fatalf("GET /blocked-write err = %v", err)
		}
		<-writeBlockedStarted
		midCancel()
		synctest.Wait()
		if !handlerCtxDone.Load() {
			t.Fatalf("mid-body client ctx cancel did not propagate to handler r.Context()")
		}
		_ = resp.Body.Close()
		if wErr := <-writeErrCh; !errors.Is(wErr, io.ErrClosedPipe) {
			t.Fatalf("blocked w.Write err after resp.Body.Close = %v, want io.ErrClosedPipe", wErr)
		}
		pipe.Wait()

		// 5. WriteHeader edge cases: 99/1000 panic, 100/103 ignored, 2nd WriteHeader no-op,
		// post-WriteHeader header mutation ignored, multi-key Trailer, invalid Content-Length.
		if _, err := client.Get("http://sim/bad-code-99"); err == nil || !strings.Contains(err.Error(), "invalid WriteHeader code 99") {
			t.Fatalf("WriteHeader(99) err = %v", err)
		}
		if _, err := client.Get("http://sim/bad-code-1000"); err == nil || !strings.Contains(err.Error(), "invalid WriteHeader code 1000") {
			t.Fatalf("WriteHeader(1000) err = %v", err)
		}

		resp, err = client.Get("http://sim/informational-and-dup")
		if err != nil {
			t.Fatalf("GET /informational-and-dup err = %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("status = %d, want 201", resp.StatusCode)
		}
		if resp.Header.Get("X-Before") != "initial" || resp.Header.Get("X-After") != "" {
			t.Fatalf("post-WriteHeader mutation leaked into resp.Header: %v", resp.Header)
		}

		resp, err = client.Get("http://sim/multi-trailer")
		if err != nil {
			t.Fatalf("GET /multi-trailer err = %v", err)
		}
		bodyBytes, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || string(bodyBytes) != "ok" {
			t.Fatalf("GET /multi-trailer body = (%q, %v)", bodyBytes, err)
		}
		if resp.Trailer.Get("X-A") != "val-a" || resp.Trailer.Get("X-B") != "val-b" {
			t.Fatalf("multi-key trailers = %v, want X-A=val-a X-B=val-b", resp.Trailer)
		}

		for _, badCL := range []string{"not-a-number", "-5"} {
			resp, err = client.Get("http://sim/bad-cl?v=" + badCL)
			if err != nil {
				t.Fatalf("GET /bad-cl?v=%s err = %v", badCL, err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.ContentLength != -1 {
				t.Fatalf("invalid Content-Length %q -> resp.ContentLength=%d, want -1", badCL, resp.ContentLength)
			}
		}

		// 6. Closed PipeHTTP closes req.Body and returns net.ErrClosed.
		if err := pipe.Close(); err != nil {
			t.Fatalf("pipe.Close: %v", err)
		}
		closedBody := &trackingCloseBody{r: strings.NewReader("ignored")}
		req2, err := http.NewRequest(http.MethodPost, "http://sim/multi-trailer", closedBody)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pipe.RoundTrip(req2); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("closed RoundTrip err = %v, want net.ErrClosed", err)
		}
		if !closedBody.closed.Load() {
			t.Fatalf("closed PipeHTTP.RoundTrip did not close req.Body")
		}
	})

	// 7. Concurrent PipeHTTP.Close() racing with RoundTrip under -race.
	pipe := sim.NewPipeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 12 {
		wg.Go(func() {
			<-start
			req, _ := http.NewRequest(http.MethodGet, "http://sim/race", nil)
			resp, err := pipe.RoundTrip(req)
			if err == nil {
				_, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
			}
		})
	}
	wg.Go(func() {
		<-start
		_ = pipe.Close()
	})
	close(start)
	wg.Wait()
}

func TestServeHTTP_ConcurrentFaultedClientsTimeoutPortInUseUnknownNodeAndHijack(t *testing.T) {
	// 1. PBT: 4 concurrent HTTPClients over faulted Transport (small MaxSegmentSize: 32,
	// delays, dropped packets, out-of-order delivery).
	homun.Check(t, func(ht *homun.T) {
		dropPattern := ht.Draw("drops", gen.SliceOf(gen.IntRange(0, 7), 1, 6))
		reorderPattern := ht.Draw("reorders", gen.SliceOf(gen.IntRange(0, 5), 1, 6))

		homun.SyncTest(ht, func(ht *homun.T) {
			clients := []sim.NodeID{"c1", "c2", "c3", "c4"}
			tr := sim.NewTransport(sim.TransportConfig{
				Nodes:              append([]sim.NodeID{"api"}, clients...),
				MaxSegmentSize:     32,
				RetransmitInterval: 15 * time.Millisecond,
			})
			defer tr.Close()

			mux := http.NewServeMux()
			mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write(body)
			})
			fix, err := tr.ServeHTTP("api", 80, mux)
			if err != nil {
				ht.Fatalf("ServeHTTP: %v", err)
			}
			defer fix.Close()

			netw := tr.Network()
			for i, cid := range clients {
				d := time.Duration(3+i*2) * time.Millisecond
				netw.SetDelay(cid, "api", d)
				netw.SetDelay("api", cid, d)
			}

			httpClients := make([]*http.Client, len(clients))
			for i, cid := range clients {
				httpClients[i] = tr.HTTPClient(cid, 5*time.Second)
				defer httpClients[i].CloseIdleConnections()
			}

			var doneCount atomic.Int32
			results := make([]string, len(clients))
			errs := make([]error, len(clients))
			wants := make([]string, len(clients))

			var wg sync.WaitGroup
			for i, cid := range clients {
				payload := fmt.Sprintf("client-%s-payload-%s", cid, strings.Repeat("x", 48))
				wants[i] = payload
				c := httpClients[i]
				wg.Go(func() {
					defer doneCount.Add(1)
					resp, err := c.Post("http://"+fix.Addr+"/echo", "text/plain", strings.NewReader(payload))
					if err != nil {
						errs[i] = err
						return
					}
					defer resp.Body.Close()
					b, err := io.ReadAll(resp.Body)
					results[i], errs[i] = string(b), err
				})
			}

			// Drive network with deterministic drops & out-of-order deliveries, then pump to completion.
			netw.Settle()
			for step := 0; step < 80 && int(doneCount.Load()) < len(clients); step++ {
				netw.Settle()
				deliv := netw.Deliverable()
				if len(deliv) == 0 {
					netw.Advance(5 * time.Millisecond)
					continue
				}
				if step < len(dropPattern) && dropPattern[step] == 0 {
					netw.Drop(deliv[0].ID)
					continue
				}
				idx := 0
				if step < len(reorderPattern) {
					idx = reorderPattern[step] % len(deliv)
				}
				netw.Deliver(deliv[idx].ID)
			}
			netw.Pump(1000, 5*time.Millisecond, func() bool {
				return int(doneCount.Load()) == len(clients)
			})
			wg.Wait()

			for i, cid := range clients {
				if errs[i] != nil || results[i] != wants[i] {
					ht.Fatalf("client %s: got (%q, %v), want %q", cid, results[i], errs[i], wants[i])
				}
			}
		})
	}, homun.WithChecks(8), homun.WithNoCache())

	// 2. HTTPClient timeout under link partition + clean bubble exit, port-in-use, unknown NodeID.
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:              []sim.NodeID{"client", "api"},
			RetransmitInterval: 10 * time.Millisecond,
		})
		defer tr.Close()

		assertPanics(t, "ServeHTTP unknown node", func() {
			_, _ = tr.ServeHTTP("ghost", 80, http.NewServeMux())
		})
		assertPanics(t, "HTTPClient unknown node", func() {
			_ = tr.HTTPClient("ghost", time.Second)
		})

		fix, err := tr.ServeHTTP("api", 8080, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("ok"))
		}))
		if err != nil {
			t.Fatalf("ServeHTTP(8080): %v", err)
		}
		defer fix.Close()

		// Port-in-use error on duplicate ServeHTTP.
		if _, err := tr.ServeHTTP("api", 8080, http.NewServeMux()); !errors.Is(err, sim.ErrPortInUse) {
			t.Fatalf("duplicate ServeHTTP(8080) err = %v, want sim.ErrPortInUse", err)
		}

		// Partition link and verify HTTPClient times out cleanly and exits bubble without leaks.
		netw := tr.Network()
		netw.Cut("client", "api")
		client := tr.HTTPClient("client", 50*time.Millisecond)
		defer client.CloseIdleConnections()

		var done atomic.Bool
		var reqErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			defer done.Store(true)
			resp, err := client.Get("http://" + fix.Addr + "/")
			if err == nil {
				_ = resp.Body.Close()
			}
			reqErr = err
		})
		netw.Pump(100, 10*time.Millisecond, done.Load)
		wg.Wait()
		if reqErr == nil {
			t.Fatalf("expected timeout error under partition, got nil")
		}
		var netErr net.Error
		if !errors.Is(reqErr, context.DeadlineExceeded) && (!errors.As(reqErr, &netErr) || !netErr.Timeout()) {
			t.Fatalf("expected timeout error under partition, got %v", reqErr)
		}
	})

	// 3. StateHijacked ConnState teardown without hanging fix.Close().
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{
			Nodes:              []sim.NodeID{"client", "api"},
			RetransmitInterval: 10 * time.Millisecond,
		})
		defer tr.Close()

		hijackedDone := make(chan struct{})
		hijackedStarted := make(chan struct{})
		fix, err := tr.ServeHTTP("api", 80, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			if !ok {
				http.Error(w, "no hijack", http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\nhijk")
			_ = rw.Flush()
			close(hijackedStarted)
			// Keep hijacked conn open reading until fix.Close() aborts it.
			go func() {
				defer close(hijackedDone)
				defer conn.Close()
				var buf [16]byte
				_, _ = conn.Read(buf[:])
			}()
		}))
		if err != nil {
			t.Fatalf("ServeHTTP hijack: %v", err)
		}

		client := tr.HTTPClient("client", time.Second)
		defer client.CloseIdleConnections()

		var reqDone atomic.Bool
		var gotBody string
		var reqErr error
		var wg sync.WaitGroup
		wg.Go(func() {
			defer reqDone.Store(true)
			resp, err := client.Get("http://" + fix.Addr + "/hijack")
			if err != nil {
				reqErr = err
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			gotBody, reqErr = string(b), err
		})
		tr.Network().Pump(200, 10*time.Millisecond, reqDone.Load)
		wg.Wait()
		if reqErr != nil || gotBody != "hijk" {
			t.Fatalf("hijacked GET = (%q, %v), want hijk", gotBody, reqErr)
		}
		<-hijackedStarted

		// fix.Close() must NOT hang on connWG (StateHijacked decremented it) and must abort
		// the hijacked sim.Conn so the background reader goroutine exits cleanly.
		if err := fix.Close(); err != nil {
			t.Fatalf("fix.Close after hijack: %v", err)
		}
		<-hijackedDone
		client.CloseIdleConnections()
		tr.Network().Pump(100, 10*time.Millisecond, nil)
	})
}

func TestNetwork_DeliverAllPumpDefaultsFilteredCopiesCutHealAndDeliveryEdgeCases(t *testing.T) {
	// 1. Default maxSteps == 1000 cap when maxSteps <= 0 for DeliverAll, Pump, PumpFiltered.
	synctest.Test(t, func(t *testing.T) {
		var netw *sim.Network[int]
		netw = sim.New(sim.Config[int]{
			Nodes: []sim.NodeID{"a", "b"},
			Deliver: func(env sim.Envelope[int]) {
				netw.Send(env.To, env.From, env.Payload+1)
			},
		})
		netw.Send("a", "b", 1)
		if got := netw.DeliverAll(0); got != 1000 {
			t.Fatalf("DeliverAll(0) = %d, want default cap 1000", got)
		}
		if got := netw.DeliverAll(-5); got != 1000 {
			t.Fatalf("DeliverAll(-5) = %d, want default cap 1000", got)
		}
		if got := netw.Pump(0, 0, nil); got != 1000 {
			t.Fatalf("Pump(0) = %d, want default cap 1000", got)
		}
		if got := netw.PumpFiltered(-1, 0, func(sim.Envelope[int]) bool { return true }, nil); got != 1000 {
			t.Fatalf("PumpFiltered(-1) = %d, want default cap 1000", got)
		}
	})

	// 2. PumpFiltered rejecting Copy == 0 and delivering Copy == 1.
	synctest.Test(t, func(t *testing.T) {
		var got []sim.Envelope[string]
		netw := sim.New(sim.Config[string]{
			Nodes: []sim.NodeID{"a", "b"},
			Deliver: func(env sim.Envelope[string]) {
				got = append(got, env)
			},
		})
		netw.Send("a", "b", "dup-payload")
		netw.Settle()
		orig := netw.Pending()[0]
		dup, ok := netw.Duplicate(orig.ID)
		if !ok || dup.Copy != 1 || dup.DupOf != orig.ID {
			t.Fatalf("Duplicate = (%+v, %v), want Copy=1 DupOf=%d", dup, ok, orig.ID)
		}
		n := netw.PumpFiltered(10, 0, func(env sim.Envelope[string]) bool {
			return env.Copy == 1
		}, nil)
		if n != 1 || len(got) != 1 || got[0].Copy != 1 || got[0].DupOf != orig.ID {
			t.Fatalf("PumpFiltered(Copy==1) delivered %d (%+v), want 1 copy", n, got)
		}
		rem := netw.Pending()
		if len(rem) != 1 || rem[0].ID != orig.ID || rem[0].Copy != 0 {
			t.Fatalf("expected Copy==0 original to remain pending, got %+v", rem)
		}
	})

	// 3. Pump with delayed message on cut-then-healed link.
	synctest.Test(t, func(t *testing.T) {
		var got []string
		netw := sim.New(sim.Config[string]{
			Nodes: []sim.NodeID{"a", "b"},
			Deliver: func(env sim.Envelope[string]) {
				got = append(got, env.Payload)
			},
		})
		netw.SetDelay("a", "b", 30*time.Millisecond)
		if !netw.Send("a", "b", "delayed-cut") {
			t.Fatalf("Send before Cut returned false")
		}
		netw.Settle()
		netw.Cut("a", "b")

		// Pump advances virtual time past the 30ms delay, but link is cut -> 0 delivered.
		if n := netw.Pump(20, 10*time.Millisecond, nil); n != 0 || len(got) != 0 {
			t.Fatalf("Pump on cut delayed link delivered %d (%v), want 0", n, got)
		}
		// Now heal link -> already-due envelope delivers immediately with no extra advances.
		netw.Heal("a", "b")
		advBefore := netw.Stats().Advances
		if n := netw.Pump(10, 10*time.Millisecond, nil); n != 1 || len(got) != 1 || got[0] != "delayed-cut" {
			t.Fatalf("Pump after Heal delivered %d (%v), want [delayed-cut]", n, got)
		}
		if netw.Stats().Advances != advBefore {
			t.Fatalf("expected immediate delivery after Heal without extra advances")
		}
	})

	// 4. Deliver/Drop/Duplicate edge cases including maxPending (DroppedFull + EventDropFull).
	synctest.Test(t, func(t *testing.T) {
		netw := sim.New(sim.Config[string]{
			Nodes:      []sim.NodeID{"a", "b", "c"},
			MaxPending: 2,
			Deliver:    func(sim.Envelope[string]) {},
		})

		// Unknown IDs return false.
		if _, ok := netw.Deliver(999); ok {
			t.Fatalf("Deliver(unknown) = true, want false")
		}
		if _, ok := netw.Drop(999); ok {
			t.Fatalf("Drop(unknown) = true, want false")
		}
		if _, ok := netw.Duplicate(999); ok {
			t.Fatalf("Duplicate(unknown) = true, want false")
		}

		// Deliver returns false on delayed, cut, or crashed destination.
		netw.SetDelay("a", "b", 25*time.Millisecond)
		netw.Send("a", "b", "m0")
		netw.Settle()
		m0 := netw.Pending()[0]
		if _, ok := netw.Deliver(m0.ID); ok {
			t.Fatalf("Deliver on delayed envelope succeeded before ReadyAt")
		}
		netw.Advance(25 * time.Millisecond)
		netw.Cut("a", "b")
		if _, ok := netw.Deliver(m0.ID); ok {
			t.Fatalf("Deliver on cut link succeeded")
		}
		netw.Heal("a", "b")
		netw.Crash("b")
		if _, ok := netw.Deliver(m0.ID); ok {
			t.Fatalf("Deliver on crashed recipient succeeded")
		}
		netw.Restart("b")
		netw.SetDelay("a", "b", 0)

		// Fill MaxPending=2, then Send overflows and Duplicate overflows with DroppedFull + EventDropFull.
		netw.Send("a", "b", "m1")
		netw.Send("a", "c", "m2")
		netw.Send("a", "c", "m3-overflow")
		netw.Settle()
		if st := netw.Stats(); st.DroppedFull != 1 {
			t.Fatalf("after overflow Send: DroppedFull = %d, want 1", st.DroppedFull)
		}
		pending := netw.Pending()
		if len(pending) != 2 {
			t.Fatalf("len(Pending) = %d, want 2", len(pending))
		}
		m1, m2 := pending[0], pending[1]
		if _, ok := netw.Duplicate(m1.ID); ok {
			t.Fatalf("Duplicate at MaxPending succeeded, want false")
		}
		if st := netw.Stats(); st.DroppedFull != 2 {
			t.Fatalf("after overflow Duplicate: DroppedFull = %d, want 2", st.DroppedFull)
		}
		dropFullEvents := 0
		for _, ev := range netw.Trace() {
			if ev.Kind == sim.EventDropFull {
				dropFullEvents++
			}
		}
		if dropFullEvents != 2 {
			t.Fatalf("EventDropFull trace count = %d, want 2", dropFullEvents)
		}

		// Drop second envelope to make room, then Duplicate succeeds and tracks DupOf/Copy.
		if dropped, ok := netw.Drop(m2.ID); !ok || dropped.Payload != "m2" {
			t.Fatalf("Drop(m2) = (%+v, %v)", dropped, ok)
		}
		dup1, ok := netw.Duplicate(m1.ID)
		if !ok || dup1.DupOf != m1.ID || dup1.Copy != 1 {
			t.Fatalf("Duplicate(m1) = (%+v, %v), want DupOf=%d Copy=1", dup1, ok, m1.ID)
		}
		// Drop m1 so room opens for duplicating dup1 (DupOf must still point to root m1.ID, Copy==2).
		if _, ok := netw.Drop(m1.ID); !ok {
			t.Fatalf("Drop(m1) failed")
		}
		dup2, ok := netw.Duplicate(dup1.ID)
		if !ok || dup2.DupOf != m1.ID || dup2.Copy != 2 {
			t.Fatalf("Duplicate(dup1) = (%+v, %v), want DupOf=%d Copy=2", dup2, ok, m1.ID)
		}
		if st := netw.Stats(); st.Duplicated != 2 {
			t.Fatalf("Stats.Duplicated = %d, want 2", st.Duplicated)
		}
	})
}
