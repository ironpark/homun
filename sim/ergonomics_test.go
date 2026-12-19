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

			mux := http.NewServeMux()
			mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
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
