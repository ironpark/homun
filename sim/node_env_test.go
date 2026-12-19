package sim_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	injectrandv1 "github.com/ironpark/homun/inject/math/rand"
	injectrandv2 "github.com/ironpark/homun/inject/math/rand/v2"
	injectnet "github.com/ironpark/homun/inject/net"
	injectos "github.com/ironpark/homun/inject/os"
	injecttime "github.com/ironpark/homun/inject/time"
	"github.com/ironpark/homun/internal/goregistry"
	"github.com/ironpark/homun/sched"
	"github.com/ironpark/homun/sim"
)

func TestMultiNodeWithNodeIsolationParallelWorkers(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		seed1 := t.Draw("seed1", gen.Uint64())
		seed2 := t.Draw("seed2", gen.Uint64())
		skew2 := time.Duration(t.Draw("skew2Sec", gen.IntRange(10, 600))) * time.Second

		homun.SyncTest(t, func(t *homun.T) {
			nodes := []sim.NodeID{"n1", "n2"}
			tr := sim.NewTransport(sim.TransportConfig{Nodes: nodes})
			defer tr.Close()

			base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			clk := sim.NewClock(sim.ClockConfig{
				Nodes:    nodes,
				BaseTime: base,
				InitialOffsets: map[sim.NodeID]time.Duration{
					"n2": skew2,
				},
			})
			defer clk.Close()

			d1 := sim.NewDisk(sim.DiskConfig{})
			d2 := sim.NewDisk(sim.DiskConfig{})

			env1 := &sim.NodeEnv{
				ID:        "n1",
				Disk:      d1,
				Clock:     clk.Node("n1"),
				Transport: tr.Node("n1"),
				Rand:      sim.NewRand(seed1),
			}
			env2 := &sim.NodeEnv{
				ID:        "n2",
				Disk:      d2,
				Clock:     clk.Node("n2"),
				Transport: tr.Node("n2"),
				Rand:      sim.NewRand(seed2),
			}

			// Compute expected deterministic draws from fresh clones.
			wantR1 := sim.NewRand(seed1).Uint64()
			wantR2 := sim.NewRand(seed2).Uint64()

			// Node 1 listens via inject/net and writes to a relative & absolute disk path.
			var ln net.Listener
			var listenErr error
			sim.WithNode(env1, func() {
				if err := injectos.WriteFile("state.txt", []byte("node1-rel"), 0o644); err != nil {
					t.Fatalf("n1 WriteFile rel: %v", err)
				}
				if err := injectos.MkdirAll("/etc", 0o755); err != nil {
					t.Fatalf("n1 MkdirAll: %v", err)
				}
				if err := injectos.WriteFile("/etc/node.id", []byte("n1"), 0o644); err != nil {
					t.Fatalf("n1 WriteFile abs: %v", err)
				}
				if got := injecttime.Now(); !got.Equal(base) {
					t.Fatalf("n1 Now() = %v, want %v", got, base)
				}
				if got := injectrandv2.Uint64(); got != wantR1 {
					t.Fatalf("n1 randv2.Uint64() = %d, want %d", got, wantR1)
				}
				ln, listenErr = injectnet.Listen("tcp", ":8080")
			})
			if listenErr != nil {
				t.Fatalf("n1 Listen: %v", listenErr)
			}
			defer ln.Close()

			// Server accept goroutine inherits env1 via sim.Go.
			srvDone := make(chan error, 1)
			sim.WithNode(env1, func() {
				sim.Go(func() {
					if cur := sim.CurrentNode(); cur != env1 {
						srvDone <- fmt.Errorf("server goroutine CurrentNode = %v, want env1", cur)
						return
					}
					c, err := ln.Accept()
					if err != nil {
						srvDone <- err
						return
					}
					defer c.Close()
					data, err := injectos.ReadFile("/etc/node.id")
					if err != nil {
						srvDone <- err
						return
					}
					_, err = c.Write(data)
					srvDone <- err
				})
			})

			// Node 2 writes to the SAME paths (isolated Disk), observes skewed clock & its own Rand,
			// and dials n1:8080 via inject/net inside sim.Go.
			cliDone := make(chan error, 1)
			sim.WithNode(env2, func() {
				if err := injectos.WriteFile("state.txt", []byte("node2-rel"), 0o644); err != nil {
					t.Fatalf("n2 WriteFile rel: %v", err)
				}
				if err := injectos.MkdirAll("/etc", 0o755); err != nil {
					t.Fatalf("n2 MkdirAll: %v", err)
				}
				if err := injectos.WriteFile("/etc/node.id", []byte("n2"), 0o644); err != nil {
					t.Fatalf("n2 WriteFile abs: %v", err)
				}
				if got := injecttime.Now(); !got.Equal(base.Add(skew2)) {
					t.Fatalf("n2 Now() = %v, want %v", got, base.Add(skew2))
				}
				if got := injectrandv1.Uint64(); got != wantR2 {
					t.Fatalf("n2 randv1.Uint64() = %d, want %d", got, wantR2)
				}

				sim.Go(func() {
					c, err := injectnet.Dial("tcp", "n1:8080")
					if err != nil {
						cliDone <- err
						return
					}
					defer c.Close()
					reply, err := io.ReadAll(c)
					if err != nil {
						cliDone <- err
						return
					}
					if string(reply) != "n1" {
						cliDone <- fmt.Errorf("reply = %q, want %q", reply, "n1")
						return
					}
					cliDone <- nil
				})
			})

			// Step transport until both client and server complete.
			for range 16 {
				tr.Network().DeliverDue(64)
				synctest.Wait()
				if len(srvDone) > 0 && len(cliDone) > 0 {
					break
				}
			}
			if err := <-srvDone; err != nil {
				t.Fatalf("server error: %v", err)
			}
			if err := <-cliDone; err != nil {
				t.Fatalf("client error: %v", err)
			}

			// Verify complete disk isolation between n1 and n2.
			b1, err := d1.ReadFile("state.txt")
			if err != nil || string(b1) != "node1-rel" {
				t.Fatalf("d1 state.txt = (%q, %v), want node1-rel", b1, err)
			}
			b2, err := d2.ReadFile("state.txt")
			if err != nil || string(b2) != "node2-rel" {
				t.Fatalf("d2 state.txt = (%q, %v), want node2-rel", b2, err)
			}
		})
	}, homun.WithChecks(24), homun.WithWorkers(4), homun.WithNoCache())
}

func TestWithNodeNestingPanicGoexitAndHelpers(t *testing.T) {
	if sim.CurrentNode() != nil {
		t.Fatalf("expected nil CurrentNode initially")
	}

	// Nil guards.
	assertPanics(t, "WithNode nil env", func() { sim.WithNode(nil, func() {}) })
	assertPanics(t, "WithNode nil fn", func() { sim.WithNode(&sim.NodeEnv{ID: "n1"}, nil) })
	assertPanics(t, "Go nil fn", func() { sim.Go(nil) })
	assertPanics(t, "WrapHTTPHandler nil env", func() { sim.WrapHTTPHandler(nil, http.NotFoundHandler()) })
	assertPanics(t, "WrapHTTPHandler nil handler", func() { sim.WrapHTTPHandler(&sim.NodeEnv{ID: "n1"}, nil) })
	assertPanics(t, "NewHTTPTransport nil env", func() { sim.NewHTTPTransport(nil) })
	assertPanics(t, "NewHTTPTransport nil transport", func() { sim.NewHTTPTransport(&sim.NodeEnv{ID: "n1"}) })
	assertPanics(t, "NewHTTPClient nil env", func() { sim.NewHTTPClient(nil) })

	if sim.BindFunc(nil) != nil {
		t.Fatalf("BindFunc(nil) should return nil")
	}

	env1 := &sim.NodeEnv{ID: "n1"}
	env2 := &sim.NodeEnv{ID: "n2"}

	// Nested LIFO + panic unwind restoration.
	sim.WithNode(env1, func() {
		if sim.CurrentNode() != env1 {
			t.Fatalf("outer CurrentNode != env1")
		}
		func() {
			defer func() {
				if r := recover(); r != "boom" {
					t.Fatalf("expected panic boom, got %v", r)
				}
			}()
			sim.WithNode(env2, func() {
				if sim.CurrentNode() != env2 {
					t.Fatalf("inner CurrentNode != env2")
				}
				panic("boom")
			})
		}()
		if sim.CurrentNode() != env1 {
			t.Fatalf("CurrentNode after inner panic = %v, want env1", sim.CurrentNode())
		}
	})
	if sim.CurrentNode() != nil {
		t.Fatalf("CurrentNode after outer exit = %v, want nil", sim.CurrentNode())
	}

	// runtime.Goexit() cleans up binding properly.
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		sim.WithNode(env1, func() {
			runtime.Goexit()
		})
	}()
	<-exited
	if goregistry.NodeActive() {
		t.Fatalf("expected NodeActive() == false after Goexit")
	}

	// BindFunc captures current env even when invoked later on an unbound goroutine.
	var captured func()
	var seen atomic.Pointer[sim.NodeEnv]
	sim.WithNode(env1, func() {
		captured = sim.BindFunc(func() {
			seen.Store(sim.CurrentNode())
		})
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		captured()
	}()
	<-done
	if seen.Load() != env1 {
		t.Fatalf("BindFunc saw %v, want env1", seen.Load())
	}

	// sim.AfterFunc preserves env across context cancellation.
	ctx, cancel := context.WithCancel(context.Background())
	afDone := make(chan *sim.NodeEnv, 1)
	sim.WithNode(env2, func() {
		sim.AfterFunc(ctx, func() {
			afDone <- sim.CurrentNode()
		})
	})
	cancel()
	if got := <-afDone; got != env2 {
		t.Fatalf("AfterFunc saw %v, want env2", got)
	}
}

func TestWrapHTTPHandlerAndNewHTTPClientMultiNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodes := []sim.NodeID{"client", "api"}
		tr := sim.NewTransport(sim.TransportConfig{Nodes: nodes})
		defer tr.Close()

		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    nodes,
			BaseTime: base,
			InitialOffsets: map[sim.NodeID]time.Duration{
				"api": 42 * time.Second,
			},
		})
		defer clk.Close()

		apiDisk := sim.NewDisk(sim.DiskConfig{})
		if err := apiDisk.WriteFile("greeting.txt", []byte("hello-from-api"), 0o644); err != nil {
			t.Fatalf("seed api disk: %v", err)
		}

		apiEnv := &sim.NodeEnv{
			ID:        "api",
			Disk:      apiDisk,
			Clock:     clk.Node("api"),
			Transport: tr.Node("api"),
			Rand:      sim.NewRand(7),
		}
		clientEnv := &sim.NodeEnv{
			ID:        "client",
			Clock:     clk.Node("client"),
			Transport: tr.Node("client"),
			Rand:      sim.NewRand(9),
		}

		ln, err := apiEnv.Transport.Listen("tcp", ":80")
		if err != nil {
			t.Fatalf("api listen: %v", err)
		}
		defer ln.Close()

		mux := http.NewServeMux()
		mux.HandleFunc("/info", func(w http.ResponseWriter, r *http.Request) {
			data, err := injectos.ReadFile("greeting.txt")
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			now := injecttime.Now()
			tok := injectrandv2.IntN(1000)
			fmt.Fprintf(w, "%s|%s|%d|%d", sim.CurrentNode().ID, string(data), now.Unix(), tok)
		})

		srv := &http.Server{Handler: sim.WrapHTTPHandler(apiEnv, mux)}
		defer srv.Close()
		go func() { _ = srv.Serve(ln) }()

		httpClient := sim.NewHTTPClient(clientEnv)
		defer httpClient.CloseIdleConnections()

		type respResult struct {
			body string
			err  error
		}
		resCh := make(chan respResult, 1)
		go func() {
			resp, err := httpClient.Get("http://api:80/info")
			if err != nil {
				resCh <- respResult{err: err}
				return
			}
			defer resp.Body.Close()
			b, err := io.ReadAll(resp.Body)
			resCh <- respResult{body: string(b), err: err}
		}()

		for range 32 {
			tr.Network().DeliverDue(64)
			synctest.Wait()
			if len(resCh) > 0 {
				break
			}
		}

		res := <-resCh
		if res.err != nil {
			t.Fatalf("HTTP GET failed: %v", res.err)
		}
		wantTok := sim.NewRand(7).IntN(1000)
		wantBody := fmt.Sprintf("api|hello-from-api|%d|%d", base.Add(42*time.Second).Unix(), wantTok)
		if res.body != wantBody {
			t.Fatalf("HTTP body = %q, want %q", res.body, wantBody)
		}
	})
}

func TestSimRandSeedZeroDeterminismAndShuffleReentrancy(t *testing.T) {
	r0a := sim.NewRand(0)
	r0b := sim.NewRand(0)
	r1 := sim.NewRand(1)

	for i := range 16 {
		a := r0a.Uint64()
		b := r0b.Uint64()
		if a != b {
			t.Fatalf("step %d: NewRand(0) mismatch: %d vs %d", i, a, b)
		}
	}
	if sim.NewRand(0).Uint64() == r1.Uint64() {
		t.Fatalf("expected NewRand(0) and NewRand(1) to diverge")
	}

	// Deterministic Read across arbitrary slice lengths (including non-multiple of 8).
	bufA := make([]byte, 37)
	bufB := make([]byte, 37)
	nA, errA := sim.NewRand(0).Read(bufA)
	nB, errB := sim.NewRand(0).Read(bufB)
	if errA != nil || errB != nil || nA != 37 || nB != 37 || !bytes.Equal(bufA, bufB) {
		t.Fatalf("Read mismatch: (%d,%v) vs (%d,%v)", nA, errA, nB, errB)
	}

	// Re-entrant Shuffle: calling r.IntN / r.Read inside swap MUST NOT deadlock.
	r := sim.NewRand(0)
	items := []int{0, 1, 2, 3, 4, 5, 6, 7}
	r.Shuffle(len(items), func(i, j int) {
		_ = r.IntN(100)
		var tmp [5]byte
		_, _ = r.Read(tmp[:])
		items[i], items[j] = items[j], items[i]
	})

	// Concurrent -race test.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			var b [19]byte
			for range 64 {
				_ = r.Uint64()
				_ = r.IntN(100)
				_ = r.Int64N(1000)
				_ = r.Float64()
				_ = r.Perm(5)
				_, _ = r.Read(b[:])
				s := []int{1, 2, 3, 4}
				r.Shuffle(len(s), func(i, j int) {
					_ = r.IntN(7)
					s[i], s[j] = s[j], s[i]
				})
			}
		})
	}
	wg.Wait()
}

func TestNodeTransportAddressAndErrorContracts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{Nodes: []sim.NodeID{"n1", "n2"}})
		defer tr.Close()

		assertPanics(t, "unknown node", func() { tr.Node("ghost") })

		n1 := tr.Node("n1")
		n2 := tr.Node("n2")
		if n1.ID() != "n1" || n1.Transport() != tr {
			t.Fatalf("NodeTransport accessors mismatch")
		}

		// Unsupported networks return *net.OpError wrapping net.UnknownNetworkError.
		for _, badNet := range []string{"udp", "unix", "ip4", ""} {
			_, err := n1.Listen(badNet, ":8080")
			var opErr *net.OpError
			if !errors.As(err, &opErr) || opErr.Op != "listen" {
				t.Fatalf("Listen(%q): want *net.OpError(listen), got %T %v", badNet, err, err)
			}
			var unk net.UnknownNetworkError
			if !errors.As(err, &unk) {
				t.Fatalf("Listen(%q): want UnknownNetworkError, got %v", badNet, err)
			}

			_, err = n1.DialContext(context.Background(), badNet, "n2:8080")
			if !errors.As(err, &opErr) || opErr.Op != "dial" || !errors.As(err, &unk) {
				t.Fatalf("DialContext(%q): want *net.OpError(dial, UnknownNetworkError), got %v", badNet, err)
			}
		}

		// Empty address -> ":0" allocates ephemeral port.
		lnEmpty, err := n1.Listen("tcp", "")
		if err != nil {
			t.Fatalf("Listen empty addr: %v", err)
		}
		if lnEmpty.Addr().(sim.Addr).Port == 0 {
			t.Fatalf("expected non-zero ephemeral port")
		}
		_ = lnEmpty.Close()

		// Cross-node Listen must be rejected with *net.OpError.
		if _, err := n1.Listen("tcp", "n2:8080"); err == nil {
			t.Fatalf("expected cross-node Listen to fail")
		} else {
			var opErr *net.OpError
			if !errors.As(err, &opErr) || opErr.Op != "listen" {
				t.Fatalf("cross-node Listen err = %T %v, want *net.OpError", err, err)
			}
		}

		// Unknown target host on DialContext returns *net.OpError (NEVER panics!).
		if _, err := n1.DialContext(context.Background(), "tcp", "ghost:8080"); err == nil {
			t.Fatalf("expected unknown host DialContext to fail")
		} else {
			var opErr *net.OpError
			if !errors.As(err, &opErr) || opErr.Op != "dial" {
				t.Fatalf("unknown host err = %T %v, want *net.OpError", err, err)
			}
		}

		// Invalid ports return *net.OpError.
		for _, badAddr := range []string{"n2:0", "n2:70000", "n2:abc", "missing-port"} {
			if _, err := n1.DialContext(context.Background(), "tcp", badAddr); err == nil {
				t.Fatalf("DialContext(%q): expected error", badAddr)
			}
		}
		for _, badAddr := range []string{":70000", ":-1", ":abc", "missing-port"} {
			if _, err := n1.Listen("tcp", badAddr); err == nil {
				t.Fatalf("Listen(%q): expected error", badAddr)
			}
		}

		// Loopback hosts (including IPv6 "::1") listen and dial local node cleanly.
		lnV6, err := n1.Listen("tcp6", "[::1]:9090")
		if err != nil {
			t.Fatalf("Listen [::1]:9090: %v", err)
		}
		defer lnV6.Close()

		accepted := make(chan error, 1)
		go func() {
			c, err := lnV6.Accept()
			if err != nil {
				accepted <- err
				return
			}
			_ = c.Close()
			accepted <- nil
		}()

		dialed := make(chan error, 1)
		go func() {
			c, err := n1.DialContext(context.Background(), "tcp6", "[::1]:9090")
			if err != nil {
				dialed <- err
				return
			}
			_ = c.Close()
			dialed <- nil
		}()

		for range 16 {
			tr.Network().DeliverDue(64)
			synctest.Wait()
			if len(accepted) > 0 && len(dialed) > 0 {
				break
			}
		}
		if err := <-accepted; err != nil {
			t.Fatalf("accept [::1]:9090: %v", err)
		}
		if err := <-dialed; err != nil {
			t.Fatalf("dial [::1]:9090: %v", err)
		}

		// Own node name is also allowed for Listen.
		lnSelf, err := n2.Listen("tcp4", "n2:9091")
		if err != nil {
			t.Fatalf("Listen n2:9091: %v", err)
		}
		_ = lnSelf.Close()
	})
}

func TestResolutionPrecedenceAndGlobalBindings(t *testing.T) {
	// Nil & double-bind guards for BindRand & BindTransport.
	assertPanics(t, "BindRand nil", func() { sim.BindRand(nil) })
	assertPanics(t, "BindTransport nil", func() { sim.BindTransport(nil) })
	assertPanics(t, "BindTransport zero", func() { sim.BindTransport(&sim.NodeTransport{}) })

	// Disk precedence: MountDisk > CurrentNode().Disk > BoundDisk() > strictDiskMode.
	mountDisk := sim.NewDisk(sim.DiskConfig{})
	nodeDisk := sim.NewDisk(sim.DiskConfig{})
	boundDisk := sim.NewDisk(sim.DiskConfig{})

	mountRoot := filepath.Join(t.TempDir(), "mnt-override")
	unmount := sim.MountDisk(mountRoot, mountDisk)
	defer unmount()
	unbindDisk := sim.BindDisk(boundDisk)
	defer unbindDisk()

	env := &sim.NodeEnv{
		ID:   "n1",
		Disk: nodeDisk,
		Rand: sim.NewRand(100),
	}
	unbindRand := sim.BindRand(sim.NewRand(200))
	defer unbindRand()
	assertPanics(t, "BindRand double", func() { sim.BindRand(sim.NewRand(300)) })

	// Outside WithNode: BoundDisk and BoundRand win.
	if err := injectos.WriteFile("fallback.txt", []byte("bound"), 0o644); err != nil {
		t.Fatalf("bound write: %v", err)
	}
	if got := injectrandv2.Uint64(); got != sim.NewRand(200).Uint64() {
		t.Fatalf("unbound WithNode should use BoundRand")
	}

	// Inside WithNode: MountDisk still beats NodeEnv.Disk; unmounted paths hit NodeEnv.Disk (beating BoundDisk).
	sim.WithNode(env, func() {
		if err := injectos.WriteFile(filepath.Join(mountRoot, "mounted.txt"), []byte("mount"), 0o644); err != nil {
			t.Fatalf("mount write: %v", err)
		}
		if err := injectos.WriteFile("node.txt", []byte("node"), 0o644); err != nil {
			t.Fatalf("node write: %v", err)
		}
		if err := injectos.Rename("node.txt", "node_renamed.txt"); err != nil {
			t.Fatalf("node rename: %v", err)
		}
		if got := injectrandv2.Uint64(); got != sim.NewRand(100).Uint64() {
			t.Fatalf("WithNode should beat BoundRand")
		}
	})

	if b, err := mountDisk.ReadFile("mounted.txt"); err != nil || string(b) != "mount" {
		t.Fatalf("mountDisk = (%q, %v), want mount", b, err)
	}
	if b, err := nodeDisk.ReadFile("node_renamed.txt"); err != nil || string(b) != "node" {
		t.Fatalf("nodeDisk = (%q, %v), want node", b, err)
	}
	if b, err := boundDisk.ReadFile("fallback.txt"); err != nil || string(b) != "bound" {
		t.Fatalf("boundDisk = (%q, %v), want bound", b, err)
	}

	// Unbind is idempotent.
	unbindRand()
	unbindRand()
	if sim.BoundRand() != nil {
		t.Fatalf("expected nil BoundRand after unbind")
	}
}

func TestSchedNodeEnvPropagationAndAbortCleanup(t *testing.T) {
	env1 := &sim.NodeEnv{ID: "n1", Rand: sim.NewRand(11)}
	env2 := &sim.NodeEnv{ID: "n2", Rand: sim.NewRand(22)}

	// 1. Propagation outside sched.Run (!active fallback paths).
	var outGo, outWG, outAfter, outTracked atomic.Pointer[sim.NodeEnv]
	sim.WithNode(env1, func() {
		done := make(chan struct{})
		sched.Go(func() {
			defer close(done)
			outGo.Store(sim.CurrentNode())
		})
		<-done

		var wg sched.WaitGroup
		wg.Go(func() {
			outWG.Store(sim.CurrentNode())
		})
		wg.Wait()

		ctx, cancel := context.WithCancel(context.Background())
		afDone := make(chan struct{})
		sched.AfterFunc(ctx, func() {
			defer close(afDone)
			outAfter.Store(sim.CurrentNode())
		})
		cancel()
		<-afDone

		trFn := sched.Tracked(func() {
			outTracked.Store(sim.CurrentNode())
		})
		// Invoke tracked fn from an unbound goroutine; must still see env1.
		td := make(chan struct{})
		go func() {
			defer close(td)
			trFn()
		}()
		<-td
	})
	if outGo.Load() != env1 || outWG.Load() != env1 || outAfter.Load() != env1 || outTracked.Load() != env1 {
		t.Fatalf("inactive sched propagation mismatch: go=%v wg=%v after=%v tracked=%v",
			outGo.Load(), outWG.Load(), outAfter.Load(), outTracked.Load())
	}

	// 2. Propagation inside sched.Run across root, sched.Go, WaitGroup.Go, AfterFunc, Tracked.
	homun.Check(t, func(t *homun.T) {
		sim.WithNode(env1, func() {
			sched.Run(t, sched.Config{MaxSteps: 500}, func(ctx context.Context) {
				if sim.CurrentNode() != env1 {
					t.Fatalf("root worker saw %v, want env1", sim.CurrentNode())
				}

				var wg sched.WaitGroup
				wg.Go(func() {
					if sim.CurrentNode() != env1 {
						t.Fatalf("wg.Go worker saw %v, want env1", sim.CurrentNode())
					}
					// Nested WithNode inside worker propagates env2 to grandchild.
					sim.WithNode(env2, func() {
						done := make(chan struct{})
						sched.Go(func() {
							defer close(done)
							if sim.CurrentNode() != env2 {
								t.Fatalf("grandchild worker saw %v, want env2", sim.CurrentNode())
							}
						})
						sched.Recv(done)
					})
				})
				wg.Wait()

				afCh := make(chan *sim.NodeEnv, 1)
				sim.WithNode(env2, func() {
					sched.AfterFunc(ctx, func() {
						afCh <- sim.CurrentNode()
					})
				})

				// Tracked callback invoked from an external goroutine inside bubble.
				trCh := make(chan *sim.NodeEnv, 1)
				var trackedFn func()
				sim.WithNode(env2, func() {
					trackedFn = sched.Tracked(func() {
						trCh <- sim.CurrentNode()
					})
				})
				go trackedFn()
				if got := sched.Recv(trCh); got != env2 {
					t.Fatalf("Tracked inside sched.Run saw %v, want env2", got)
				}

				// AfterFunc fires when root exits and runCtx is canceled; verify synchronously via local ctx too.
				subCtx, subCancel := context.WithCancel(ctx)
				subCh := make(chan *sim.NodeEnv, 1)
				sim.WithNode(env2, func() {
					sched.AfterFunc(subCtx, func() {
						subCh <- sim.CurrentNode()
					})
				})
				subCancel()
				if got := sched.Recv(subCh); got != env2 {
					t.Fatalf("AfterFunc inside sched.Run saw %v, want env2", got)
				}
				_ = afCh
			})
		})
	}, homun.WithChecks(5), homun.WithWorkers(1), homun.WithNoCache())

	if goregistry.NodeActive() || goregistry.Active() {
		t.Fatalf("expected clean registry after sched.Run: Active=%v NodeActive=%v", goregistry.Active(), goregistry.NodeActive())
	}

	// 3. abortAndDrain cleanup: deadlock with workers holding NodeEnv (both inherited and inner WithNode)
	// MUST NOT leak goregistry.NodeActive()!
	res := homun.Run("abortAndDrain_node_cleanup", func(t *homun.T) {
		sim.WithNode(env1, func() {
			sched.Run(t, sched.Config{MaxSteps: 200}, func(ctx context.Context) {
				var mu sched.Mutex
				mu.Lock()
				sched.Go(func() {
					// Worker inherits env1 and pushes inner env2, then blocks forever on locked mutex.
					sim.WithNode(env2, func() {
						mu.Lock()
						mu.Unlock()
					})
				})
				// Block root on a raw unabortable channel inside a nested WithNode to exercise
				// abortAndDrain's leaked-GID sweep!
				never := make(chan struct{})
				sim.WithNode(env2, func() {
					<-never
				})
			})
		})
	}, homun.WithChecks(1), homun.WithMaxShrinks(0), homun.WithNoCache())
	if res.Passed {
		t.Fatalf("expected deadlock failure in abortAndDrain test")
	}
	if goregistry.NodeActive() || goregistry.Active() {
		t.Fatalf("goregistry leaked after abortAndDrain: Active=%v NodeActive=%v",
			goregistry.Active(), goregistry.NodeActive())
	}
}

func assertPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s: expected panic, got none", label)
		}
	}()
	fn()
}
