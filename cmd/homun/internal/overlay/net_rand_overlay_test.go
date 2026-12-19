package overlay_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/overlay"
)

func TestOverlayRandInjectionAndDeterministicReplay(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/randpoc")

	// Production file 1: uses BOTH math/rand and math/rand/v2 in the same file,
	// exercising top-level rewrites (including generic randv2.N, randv1.Read, randv1.Seed,
	// re-entrant Shuffle) alongside explicit *rand.Rand passthroughs.
	prodBoth := `package dice

import (
	randv1 "math/rand"
	randv2 "math/rand/v2"
)

type Sample struct {
	V2IntN     int
	V2GenericN int32
	V2Float    float64
	V2Perm     []int
	V2Shuffled []int
	V1Intn     int
	V1Bytes    [13]byte
	V1Shuffled []int
	PassV2     uint64
	PassV1     int64
}

func Roll() Sample {
	// Legacy Seed must become a no-op under bound *sim.Rand.
	randv1.Seed(99999)

	v2Items := []int{0, 1, 2, 3, 4}
	randv2.Shuffle(len(v2Items), func(i, j int) {
		_ = randv2.IntN(10) // re-entrant call inside swap
		v2Items[i], v2Items[j] = v2Items[j], v2Items[i]
	})

	v1Items := []int{10, 20, 30, 40}
	randv1.Shuffle(len(v1Items), func(i, j int) {
		_ = randv1.Intn(10) // re-entrant call inside swap
		v1Items[i], v1Items[j] = v1Items[j], v1Items[i]
	})

	var buf [13]byte
	_, _ = randv1.Read(buf[:])

	// Explicit passthrough PRNGs remain untouched and never draw from bound sim.Rand.
	localV2 := randv2.New(randv2.NewPCG(11, 22))
	localV1 := randv1.New(randv1.NewSource(33))

	return Sample{
		V2IntN:     randv2.IntN(1000),
		V2GenericN: randv2.N(int32(500)),
		V2Float:    randv2.Float64(),
		V2Perm:     randv2.Perm(4),
		V2Shuffled: v2Items,
		V1Intn:     randv1.Intn(1000),
		V1Bytes:    buf,
		V1Shuffled: v1Items,
		PassV2:     localV2.Uint64(),
		PassV1:     localV1.Int63(),
	}
}
`
	mustWrite(t, filepath.Join(modDir, "dice.go"), prodBoth)

	// Production file 2: math/rand/v2 becomes 100% unused after rewriting -> blanked cleanly.
	prodBlank := `package dice

import "math/rand/v2"

func NextUint64() uint64 {
	return rand.Uint64()
}
`
	mustWrite(t, filepath.Join(modDir, "next.go"), prodBlank)

	testSrc := `package dice_test

import (
	"reflect"
	"testing"

	"example.com/randpoc"
	"github.com/ironpark/homun/sim"
)

func TestRandDeterministicReplayAndSeedZero(t *testing.T) {
	for _, seed := range []uint64{0, 42, 123456789} {
		var s1, s2 dice.Sample
		var u1, u2 uint64

		sim.WithNode(&sim.NodeEnv{ID: "n1", Rand: sim.NewRand(seed)}, func() {
			s1 = dice.Roll()
			u1 = dice.NextUint64()
		})
		sim.WithNode(&sim.NodeEnv{ID: "n1", Rand: sim.NewRand(seed)}, func() {
			s2 = dice.Roll()
			u2 = dice.NextUint64()
		})

		if !reflect.DeepEqual(s1, s2) || u1 != u2 {
			t.Fatalf("seed %d nondeterministic:\n  run1=%+v u=%d\n  run2=%+v u=%d", seed, s1, u1, s2, u2)
		}
	}

	// Distinct seeds diverge on injected draws while keeping explicit passthroughs identical.
	var a, b dice.Sample
	sim.WithNode(&sim.NodeEnv{ID: "a", Rand: sim.NewRand(0)}, func() { a = dice.Roll() })
	sim.WithNode(&sim.NodeEnv{ID: "b", Rand: sim.NewRand(1)}, func() { b = dice.Roll() })
	if a.PassV2 != b.PassV2 || a.PassV1 != b.PassV1 {
		t.Fatalf("explicit passthrough PRNGs diverged: %+v vs %+v", a, b)
	}
	if a.V1Bytes == b.V1Bytes && a.V2IntN == b.V2IntN {
		t.Fatalf("expected seed 0 and seed 1 to produce different samples")
	}

	// Unbound fallback works without panicking.
	_ = dice.Roll()
	_ = dice.NextUint64()
}
`
	mustWrite(t, filepath.Join(modDir, "dice_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:        modDir,
		Packages:   []string{"."},
		BuildFlags: []string{"-race"},
		InjectRand: true,
		OutDir:     filepath.Join(t.TempDir(), "overlay"),
	})
	if err != nil {
		t.Fatalf("overlay.Build(-inject=rand): %v", err)
	}
	if len(res.Replaced) != 2 {
		t.Fatalf("expected 2 replaced files, got %d: %v", len(res.Replaced), res.Replaced)
	}
	assertOverlayPreservesLinesAndNoSimImport(t, res, false)

	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./...")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test -overlay failed: %v\n%s", err, string(out))
	}
}

func TestOverlayNetInjectionAndBypassRejection(t *testing.T) {
	t.Run("rewrites_net_and_preserves_passthroughs", func(t *testing.T) {
		modDir := t.TempDir()
		writeGoMod(t, modDir, "example.com/netpoc")

		prodSrc := `package netapp

import (
	"context"
	"io"
	"net"
	"time"
)

type EmbeddedDialer struct {
	*net.Dialer
}

func ServeEcho(ctx context.Context, addr string) (net.Listener, error) {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()
	return ln, nil
}

func RoundTripDialer(ctx context.Context, host, port, msg string) (string, error) {
	ed := &EmbeddedDialer{Dialer: &net.Dialer{Timeout: 5 * time.Second}}
	c, err := ed.Dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return "", err
	}
	defer c.Close()
	if _, err := c.Write([]byte(msg)); err != nil {
		return "", err
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

func RoundTripTimeout(addr, msg string) (string, error) {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return "", err
	}
	defer c.Close()
	if _, err := c.Write([]byte(msg)); err != nil {
		return "", err
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(c, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}
`
		mustWrite(t, filepath.Join(modDir, "netapp.go"), prodSrc)

		testSrc := `package netapp_test

import (
	"context"
	"net"
	"testing"
	"testing/synctest"

	"example.com/netpoc"
	"github.com/ironpark/homun/sim"
)

func TestNetOverlayEcho(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{Nodes: []sim.NodeID{"srv", "cli"}})
		defer tr.Close()

		srvEnv := &sim.NodeEnv{ID: "srv", Transport: tr.Node("srv")}
		cliEnv := &sim.NodeEnv{ID: "cli", Transport: tr.Node("cli")}

		var ln net.Listener
		var err error
		sim.WithNode(srvEnv, func() {
			ln, err = netapp.ServeEcho(context.Background(), ":7000")
		})
		if err != nil {
			t.Fatalf("ServeEcho: %v", err)
		}
		defer ln.Close()

		type res struct {
			s   string
			err error
		}
		ch1 := make(chan res, 1)
		ch2 := make(chan res, 1)

		sim.WithNode(cliEnv, func() {
			sim.Go(func() {
				got, err := netapp.RoundTripDialer(context.Background(), "srv", "7000", "hello")
				ch1 <- res{got, err}
			})
			sim.Go(func() {
				got, err := netapp.RoundTripTimeout("srv:7000", "world")
				ch2 <- res{got, err}
			})
		})

		for range 32 {
			tr.Network().DeliverDue(64)
			synctest.Wait()
			if len(ch1) > 0 && len(ch2) > 0 {
				break
			}
		}

		r1, r2 := <-ch1, <-ch2
		if r1.err != nil || r1.s != "hello" {
			t.Fatalf("RoundTripDialer = (%q, %v), want hello", r1.s, r1.err)
		}
		if r2.err != nil || r2.s != "world" {
			t.Fatalf("RoundTripTimeout = (%q, %v), want world", r2.s, r2.err)
		}
	})
}
`
		mustWrite(t, filepath.Join(modDir, "netapp_test.go"), testSrc)

		res, err := overlay.Build(overlay.Options{
			Dir:        modDir,
			Packages:   []string{"."},
			BuildFlags: []string{"-race"},
			InjectNet:  true,
			OutDir:     filepath.Join(t.TempDir(), "overlay"),
		})
		if err != nil {
			t.Fatalf("overlay.Build(-inject=net): %v", err)
		}
		if len(res.Replaced) != 1 {
			t.Fatalf("expected 1 replaced file, got %v", res.Replaced)
		}
		assertOverlayPreservesLinesAndNoSimImport(t, res, true)

		cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./...")
		cmd.Dir = modDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go test -overlay failed: %v\n%s", err, string(out))
		}
	})

	rejectCases := []struct {
		name       string
		prodSrc    string
		injectNet  bool
		injectRand bool
		wantErrSub string
	}{
		{
			name: "unsupported net.LookupHost",
			prodSrc: `package bad
import "net"
func F() ([]string, error) { return net.LookupHost("example.com") }
`,
			injectNet:  true,
			wantErrSub: "net.LookupHost is unsupported under -inject=net",
		},
		{
			name: "unsupported net.DialTCP",
			prodSrc: `package bad
import "net"
func F() (net.Conn, error) { return net.DialTCP("tcp", nil, nil) }
`,
			injectNet:  true,
			wantErrSub: "net.DialTCP is unsupported under -inject=net",
		},
		{
			name: "unsupported net.TCPConn",
			prodSrc: `package bad
import "net"
func F(c *net.TCPConn) { _ = c }
`,
			injectNet:  true,
			wantErrSub: "net.TCPConn is unsupported under -inject=net",
		},
		{
			name: "unsupported net.ListenUDP",
			prodSrc: `package bad
import "net"
func F() (net.PacketConn, error) { return net.ListenUDP("udp", nil) }
`,
			injectNet:  true,
			wantErrSub: "net.ListenUDP is unsupported under -inject=net",
		},
		{
			name: "unsupported net.Interfaces",
			prodSrc: `package bad
import "net"
func F() ([]net.Interface, error) { return net.Interfaces() }
`,
			injectNet:  true,
			wantErrSub: "net.Interfaces is unsupported under -inject=net",
		},
		{
			name: "crypto/tls.Dial bypass rejected",
			prodSrc: `package bad
import "crypto/tls"
func F() (*tls.Conn, error) { return tls.Dial("tcp", "example.com:443", nil) }
`,
			injectNet:  true,
			wantErrSub: "crypto/tls.Dial bypasses sim.Transport and is unsupported under -inject=net",
		},
		{
			name: "crypto/tls.Listen bypass rejected",
			prodSrc: `package bad
import (
	"crypto/tls"
	"net"
)
func F() (net.Listener, error) { return tls.Listen("tcp", ":443", nil) }
`,
			injectNet:  true,
			wantErrSub: "crypto/tls.Listen bypasses sim.Transport and is unsupported under -inject=net",
		},
		{
			name: "http.Server.ListenAndServe method call rejected",
			prodSrc: `package bad
import "net/http"
func F(srv *http.Server) error { return srv.ListenAndServe() }
`,
			injectNet:  true,
			wantErrSub: "bad.go:3: (*net/http.Server).ListenAndServe bypasses sim.Transport and is unsupported under -inject=net (use net.Listen + srv.Serve instead)",
		},
		{
			name: "http.Server.ListenAndServeTLS method call rejected",
			prodSrc: `package bad
import "net/http"
func F(srv *http.Server) error { return srv.ListenAndServeTLS("cert.pem", "key.pem") }
`,
			injectNet:  true,
			wantErrSub: "bad.go:3: (*net/http.Server).ListenAndServeTLS bypasses sim.Transport and is unsupported under -inject=net (use net.Listen + srv.Serve instead)",
		},
		{
			name: "http.Server.ListenAndServe method expression rejected",
			prodSrc: `package bad
import "net/http"
var F = (*http.Server).ListenAndServe
`,
			injectNet:  true,
			wantErrSub: "bad.go:3: (*net/http.Server).ListenAndServe bypasses sim.Transport and is unsupported under -inject=net (use net.Listen + srv.Serve instead)",
		},
		{
			name: "http.Server.ListenAndServeTLS method expression rejected",
			prodSrc: `package bad
import "net/http"
var F = (*http.Server).ListenAndServeTLS
`,
			injectNet:  true,
			wantErrSub: "bad.go:3: (*net/http.Server).ListenAndServeTLS bypasses sim.Transport and is unsupported under -inject=net (use net.Listen + srv.Serve instead)",
		},
		{
			name: "embedded http.Server.ListenAndServe rejected",
			prodSrc: `package bad
import "net/http"
type Wrapped struct{ *http.Server }
func F(w *Wrapped) error { return w.ListenAndServe() }
`,
			injectNet:  true,
			wantErrSub: "bad.go:4: (*net/http.Server).ListenAndServe bypasses sim.Transport and is unsupported under -inject=net (use net.Listen + srv.Serve instead)",
		},
		{
			name: "aliased http.Server.ListenAndServe rejected",
			prodSrc: `package bad
import "net/http"
type SrvAlias = http.Server
func F(s *SrvAlias) error { return s.ListenAndServe() }
`,
			injectNet:  true,
			wantErrSub: "bad.go:4: (*net/http.Server).ListenAndServe bypasses sim.Transport and is unsupported under -inject=net (use net.Listen + srv.Serve instead)",
		},
		{
			name: "addressable value http.Server.ListenAndServe rejected",
			prodSrc: `package bad
import "net/http"
func F() error { var srv http.Server; return srv.ListenAndServe() }
`,
			injectNet:  true,
			wantErrSub: "bad.go:3: (*net/http.Server).ListenAndServe bypasses sim.Transport and is unsupported under -inject=net (use net.Listen + srv.Serve instead)",
		},
		{
			name: "package-level http.ListenAndServe still rejected via netBypassPackages",
			prodSrc: `package bad
import "net/http"
func F() error { return http.ListenAndServe(":8080", nil) }
`,
			injectNet:  true,
			wantErrSub: "bad.go:3: net/http.ListenAndServe bypasses sim.Transport and is unsupported under -inject=net",
		},
		{
			name: "dot import net rejected",
			prodSrc: `package bad
import . "net"
func F() (Listener, error) { return Listen("tcp", ":0") }
`,
			injectNet:  true,
			wantErrSub: `dot import of "net" is unsupported`,
		},
		{
			name: "dot import crypto/tls rejected",
			prodSrc: `package bad
import . "crypto/tls"
func F() (*Conn, error) { return Dial("tcp", "x:443", nil) }
`,
			injectNet:  true,
			wantErrSub: `dot import of "crypto/tls" is unsupported`,
		},
		{
			name: "dot import math/rand/v2 rejected",
			prodSrc: `package bad
import . "math/rand/v2"
func F() int { return IntN(10) }
`,
			injectRand: true,
			wantErrSub: `dot import of "math/rand/v2" is unsupported`,
		},
		{
			name: "dot import math/rand rejected",
			prodSrc: `package bad
import . "math/rand"
func F() int { return Intn(10) }
`,
			injectRand: true,
			wantErrSub: `dot import of "math/rand" is unsupported`,
		},
		{
			name: "dot import context rejected under NodeEnv mode",
			prodSrc: `package bad
import . "context"
func F(ctx Context) func() bool { return AfterFunc(ctx, func() {}) }
`,
			injectNet:  true,
			wantErrSub: `dot import of "context" is unsupported`,
		},
		{
			name: "type assertion on *net.Dialer rejected",
			prodSrc: `package bad
import "net"
func Probe(v any) bool { _, ok := v.(*net.Dialer); return ok }
`,
			injectNet:  true,
			wantErrSub: "type assertion/switch on net.Dialer is unsupported under -inject=net",
		},
		{
			name: "type switch on *net.ListenConfig rejected",
			prodSrc: `package bad
import "net"
func Probe(v any) bool {
	switch v.(type) {
	case *net.ListenConfig:
		return true
	}
	return false
}
`,
			injectNet:  true,
			wantErrSub: "type assertion/switch on net.ListenConfig is unsupported under -inject=net",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeGoMod(t, modDir, "example.com/badnetrand")
			mustWrite(t, filepath.Join(modDir, "bad.go"), tc.prodSrc)

			_, err := overlay.Build(overlay.Options{
				Dir:        modDir,
				Packages:   []string{"."},
				InjectNet:  tc.injectNet,
				InjectRand: tc.injectRand,
				OutDir:     filepath.Join(t.TempDir(), "out"),
			})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErrSub)
			}
		})
	}

	t.Run("allows_http_serve_client_methods_and_custom_server", func(t *testing.T) {
		modDir := t.TempDir()
		writeGoMod(t, modDir, "example.com/httpok")

		mustWrite(t, filepath.Join(modDir, "ok.go"), `package httpok

import (
	"io"
	"net"
	"net/http"
)

type CustomServer struct{}

func (*CustomServer) ListenAndServe() error { return nil }

func ServeWithListener(srv *http.Server, addr string) (net.Listener, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return ln, nil
}

func Fetch(c *http.Client, url string) (string, error) {
	if c == nil {
		c = http.DefaultClient
	}
	resp, err := c.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func RunCustom(cs *CustomServer) error { return cs.ListenAndServe() }
`)

		mustWrite(t, filepath.Join(modDir, "ok_test.go"), `package httpok_test

import (
	"fmt"
	"net"
	"net/http"
	"testing"
	"testing/synctest"

	"example.com/httpok"
	"github.com/ironpark/homun/sim"
)

func TestHTTPServeAndSimClientUnderInjectNet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := sim.NewTransport(sim.TransportConfig{Nodes: []sim.NodeID{"srv", "cli"}})
		defer tr.Close()

		srvEnv := &sim.NodeEnv{ID: "srv", Transport: tr.Node("srv")}
		cliEnv := &sim.NodeEnv{ID: "cli", Transport: tr.Node("cli")}

		mux := http.NewServeMux()
		mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
			_, _ = fmt.Fprint(w, "pong")
		})
		srv := &http.Server{Handler: sim.WrapHTTPHandler(srvEnv, mux)}

		var ln net.Listener
		var err error
		sim.WithNode(srvEnv, func() {
			ln, err = httpok.ServeWithListener(srv, ":8080")
		})
		if err != nil {
			t.Fatalf("ServeWithListener: %v", err)
		}
		defer srv.Close()
		defer ln.Close()

		cli := sim.NewHTTPClient(cliEnv)
		defer cli.CloseIdleConnections()

		type res struct {
			body string
			err  error
		}
		ch := make(chan res, 1)
		sim.WithNode(cliEnv, func() {
			sim.Go(func() {
				body, err := httpok.Fetch(cli, "http://srv:8080/ping")
				ch <- res{body, err}
			})
		})

		for range 32 {
			tr.Network().DeliverDue(64)
			synctest.Wait()
			if len(ch) > 0 {
				break
			}
		}

		got := <-ch
		if got.err != nil || got.body != "pong" {
			t.Fatalf("Fetch = (%q, %v), want pong", got.body, got.err)
		}
		if err := httpok.RunCustom(&httpok.CustomServer{}); err != nil {
			t.Fatalf("RunCustom: %v", err)
		}
	})
}
`)

		res, err := overlay.Build(overlay.Options{
			Dir:        modDir,
			Packages:   []string{"."},
			BuildFlags: []string{"-race"},
			InjectNet:  true,
			OutDir:     filepath.Join(t.TempDir(), "overlay"),
		})
		if err != nil {
			t.Fatalf("overlay.Build(-inject=net): %v", err)
		}
		if len(res.Replaced) != 1 {
			t.Fatalf("expected 1 replaced file, got %v", res.Replaced)
		}
		assertOverlayPreservesLinesAndNoSimImport(t, res, true)

		cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./...")
		cmd.Dir = modDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go test -overlay failed: %v\n%s", err, string(out))
		}
	})
}

func TestOverlayNodeEnvInheritanceWithoutSched(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/nodeenvinherit")

	// Production file 1: spawns goroutines via plain `go`, `go` with hoisted args,
	// `wg.Go(...)`, embedded `sync.WaitGroup.Go(...)`, and `context.AfterFunc`.
	prodSpawn := `package inherit

import (
	"context"
	"os"
	"sync"
)

type WorkerGroup struct {
	sync.WaitGroup
}

func RunAll(ctx context.Context, tag string) error {
	var wg sync.WaitGroup
	var ew WorkerGroup
	errs := make(chan error, 5)

	// 1. Plain go func literal (fast path 1).
	go func() {
		errs <- os.WriteFile("go_lit.txt", []byte(tag), 0o644)
	}()

	// 2. go func literal with argument (fast path 2 hoisting).
	go func(name string) {
		errs <- os.WriteFile(name, []byte(tag), 0o644)
	}("go_arg.txt")

	// 3. Method-value go statement (general hoisting).
	w := &writer{tag: tag}
	go w.writeTo("go_method.txt", errs)

	// 4. wg.Go with closure AND embedded sync.WaitGroup.Go.
	wg.Go(func() {
		errs <- os.WriteFile("wg_go.txt", []byte(tag), 0o644)
	})
	ew.Go(func() {
		errs <- os.WriteFile("ew_go.txt", []byte(tag), 0o644)
	})

	wg.Wait()
	ew.Wait()

	for range 5 {
		if err := <-errs; err != nil {
			return err
		}
	}
	return nil
}

type writer struct{ tag string }

func (w *writer) writeTo(name string, errs chan<- error) {
	errs <- os.WriteFile(name, []byte(w.tag), 0o644)
}
`
	mustWrite(t, filepath.Join(modDir, "spawn.go"), prodSpawn)

	// Production file 2: ONLY uses context.AfterFunc from "context" (verifies unused import blanking!).
	prodAfter := `package inherit

import (
	"context"
	"os"
)

func OnCancelWrite(ctx context.Context, name, val string, done chan<- error) func() bool {
	return context.AfterFunc(ctx, func() {
		done <- os.WriteFile(name, []byte(val), 0o644)
	})
}
`
	mustWrite(t, filepath.Join(modDir, "after.go"), prodAfter)

	// Production file 3: NO go / wg.Go / context.AfterFunc -> must NOT import github.com/ironpark/homun/sim!
	prodSyncOnly := `package inherit

import "os"

func ReadDirect(name string) (string, error) {
	b, err := os.ReadFile(name)
	return string(b), err
}
`
	mustWrite(t, filepath.Join(modDir, "direct.go"), prodSyncOnly)

	testSrc := `package inherit_test

import (
	"context"
	"testing"

	"example.com/nodeenvinherit"
	"github.com/ironpark/homun/sim"
)

func TestNodeEnvInheritedAcrossAllSpawnForms(t *testing.T) {
	d1 := sim.NewDisk(sim.DiskConfig{})
	d2 := sim.NewDisk(sim.DiskConfig{})

	env1 := &sim.NodeEnv{ID: "n1", Disk: d1}
	env2 := &sim.NodeEnv{ID: "n2", Disk: d2}

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	af1 := make(chan error, 1)
	af2 := make(chan error, 1)

	sim.WithNode(env1, func() {
		if err := inherit.RunAll(ctx1, "from-n1"); err != nil {
			t.Fatalf("n1 RunAll: %v", err)
		}
		inherit.OnCancelWrite(ctx1, "after.txt", "after-n1", af1)
	})
	sim.WithNode(env2, func() {
		if err := inherit.RunAll(ctx2, "from-n2"); err != nil {
			t.Fatalf("n2 RunAll: %v", err)
		}
		inherit.OnCancelWrite(ctx2, "after.txt", "after-n2", af2)
	})

	// Cancel outside WithNode: callbacks must STILL execute with their captured NodeEnv!
	cancel1()
	cancel2()
	if err := <-af1; err != nil {
		t.Fatalf("af1: %v", err)
	}
	if err := <-af2; err != nil {
		t.Fatalf("af2: %v", err)
	}

	files := []string{"go_lit.txt", "go_arg.txt", "go_method.txt", "wg_go.txt", "ew_go.txt", "after.txt"}
	for _, f := range files {
		sim.WithNode(env1, func() {
			got, err := inherit.ReadDirect(f)
			want := "from-n1"
			if f == "after.txt" {
				want = "after-n1"
			}
			if err != nil || got != want {
				t.Fatalf("n1 %s = (%q, %v), want %q", f, got, err, want)
			}
		})
		sim.WithNode(env2, func() {
			got, err := inherit.ReadDirect(f)
			want := "from-n2"
			if f == "after.txt" {
				want = "after-n2"
			}
			if err != nil || got != want {
				t.Fatalf("n2 %s = (%q, %v), want %q", f, got, err, want)
			}
		})
	}
}
`
	mustWrite(t, filepath.Join(modDir, "inherit_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:        modDir,
		Packages:   []string{"."},
		BuildFlags: []string{"-race"},
		InjectOS:   true,
		OutDir:     filepath.Join(t.TempDir(), "overlay"),
	})
	if err != nil {
		t.Fatalf("overlay.Build: %v", err)
	}
	if len(res.Replaced) != 3 {
		t.Fatalf("expected 3 replaced files, got %d: %v", len(res.Replaced), res.Replaced)
	}
	// Verify direct.go does NOT import github.com/ironpark/homun/sim, while spawn.go & after.go DO.
	for orig, repl := range res.Replaced {
		origB, err := os.ReadFile(orig)
		if err != nil {
			t.Fatalf("read orig: %v", err)
		}
		replB, err := os.ReadFile(repl)
		if err != nil {
			t.Fatalf("read repl: %v", err)
		}
		if bytes.Count(origB, []byte("\n")) != bytes.Count(replB, []byte("\n")) {
			t.Fatalf("line count drifted in %s", orig)
		}
		hasSim := strings.Contains(string(replB), `"github.com/ironpark/homun/sim"`)
		switch filepath.Base(orig) {
		case "direct.go":
			if hasSim {
				t.Fatalf("direct.go should not import sim when it has no go/wg.Go/context.AfterFunc:\n%s", string(replB))
			}
		case "spawn.go", "after.go":
			if !hasSim {
				t.Fatalf("%s expected sim import for NodeEnv propagation:\n%s", filepath.Base(orig), string(replB))
			}
		}
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./...")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test -overlay failed: %v\n%s", err, string(out))
	}
}

func TestOverlayMultiNodeAntithesisE2E(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/clusterdst")

	// Unmodified production cluster node package: imports ONLY Go stdlib (ZERO homun/sim imports!).
	// Uses os, time, math/rand/v2, net.Listen, net.Dial, net/http, go, wg.Go, and context.AfterFunc.
	nodeProd := `package cluster

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

type Node struct {
	Name       string
	HTTPClient *http.Client

	httpLn net.Listener
	tcpLn  net.Listener
	srv    *http.Server
	wg     sync.WaitGroup
}

func NewNode(name string, client *http.Client) *Node {
	if client == nil {
		client = http.DefaultClient
	}
	return &Node{Name: name, HTTPClient: client}
}

// Start boots the node's local disk state, TCP listener, HTTP handler, background wg.Go worker,
// and context.AfterFunc audit hook using 100% unmodified Go stdlib APIs.
func (n *Node) Start(ctx context.Context, wrapHTTP func(http.Handler) http.Handler) error {
	// Write per-node state to the EXACT same relative path "node.state" (must stay isolated!).
	token := rand.N(int64(100000))
	stamp := time.Now().Unix()
	initial := fmt.Sprintf("%s|%d|%d", n.Name, stamp, token)
	if err := os.WriteFile("node.state", []byte(initial), 0o644); err != nil {
		return err
	}

	// Register context.AfterFunc to write an audit marker onto this node's own Disk upon cancel.
	context.AfterFunc(ctx, func() {
		_ = os.WriteFile("shutdown.audit", []byte("closed:"+n.Name), 0o644)
	})

	// Background wg.Go worker writes a heartbeat file using this node's Clock + Disk + Rand.
	n.wg.Go(func() {
		hb := fmt.Sprintf("%s:%d:%d", n.Name, time.Now().Unix(), rand.IntN(1000))
		_ = os.WriteFile("heartbeat.txt", []byte(hb), 0o644)
	})

	// Raw TCP listener (:9090) serving node.state via plain go goroutines.
	tcpLn, err := net.Listen("tcp", ":9090")
	if err != nil {
		return err
	}
	n.tcpLn = tcpLn
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				b, err := os.ReadFile("node.state")
				if err != nil {
					_, _ = conn.Write([]byte("ERR:" + err.Error()))
					return
				}
				_, _ = conn.Write(b)
			}(c)
		}
	}()

	// HTTP listener (:8080) serving /status via net/http.
	httpLn, err := net.Listen("tcp", ":8080")
	if err != nil {
		_ = tcpLn.Close()
		return err
	}
	n.httpLn = httpLn

	mux := http.NewServeMux()
	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		state, err := os.ReadFile("node.state")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, "%s|%d|%d", string(state), time.Now().Unix(), rand.IntN(1000))
	})
	var h http.Handler = mux
	if wrapHTTP != nil {
		h = wrapHTTP(h)
	}
	n.srv = &http.Server{Handler: h}
	go func() {
		_ = n.srv.Serve(httpLn)
	}()

	return nil
}

func (n *Node) QueryPeerTCP(peerAddr string) (string, error) {
	c, err := net.Dial("tcp", peerAddr)
	if err != nil {
		return "", err
	}
	defer c.Close()
	b, err := io.ReadAll(c)
	return string(b), err
}

func (n *Node) QueryPeerHTTP(peerURL string) (string, error) {
	resp, err := n.HTTPClient.Get(peerURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func (n *Node) Close() {
	if n.srv != nil {
		_ = n.srv.Close()
	}
	if n.httpLn != nil {
		_ = n.httpLn.Close()
	}
	if n.tcpLn != nil {
		_ = n.tcpLn.Close()
	}
	n.wg.Wait()
}
`
	mustWrite(t, filepath.Join(modDir, "node.go"), nodeProd)

	testSrc := `package cluster_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"example.com/clusterdst"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
)

func runClusterScenario(t *homun.T, injectBug bool, outSig *string) {
	seedA := t.Draw("seedA", gen.Uint64())
	seedB := t.Draw("seedB", gen.Uint64())
	skewBSec := t.Draw("skewBSec", gen.IntRange(10, 300))
	wantHighSkew := skewBSec >= 150

	homun.SyncTest(t, func(t *homun.T) {
		nodes := []sim.NodeID{"nodeA", "nodeB"}
		tr := sim.NewTransport(sim.TransportConfig{Nodes: nodes})
		defer tr.Close()

		base := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		clk := sim.NewClock(sim.ClockConfig{
			Nodes:    nodes,
			BaseTime: base,
			InitialOffsets: map[sim.NodeID]time.Duration{
				"nodeB": time.Duration(skewBSec) * time.Second,
			},
		})
		defer clk.Close()

		diskA := sim.NewDisk(sim.DiskConfig{})
		diskB := sim.NewDisk(sim.DiskConfig{})

		envA := &sim.NodeEnv{
			ID:        "nodeA",
			Disk:      diskA,
			Clock:     clk.Node("nodeA"),
			Transport: tr.Node("nodeA"),
			Rand:      sim.NewRand(seedA),
		}
		envB := &sim.NodeEnv{
			ID:        "nodeB",
			Disk:      diskB,
			Clock:     clk.Node("nodeB"),
			Transport: tr.Node("nodeB"),
			Rand:      sim.NewRand(seedB),
		}

		ctxA, cancelA := context.WithCancel(context.Background())
		ctxB, cancelB := context.WithCancel(context.Background())

		httpCliA := sim.NewHTTPClient(envA)
		defer httpCliA.CloseIdleConnections()
		httpCliB := sim.NewHTTPClient(envB)
		defer httpCliB.CloseIdleConnections()

		nodeA := cluster.NewNode("nodeA", httpCliA)
		nodeB := cluster.NewNode("nodeB", httpCliB)

		var errA, errB error
		sim.WithNode(envA, func() {
			errA = nodeA.Start(ctxA, func(h http.Handler) http.Handler { return sim.WrapHTTPHandler(envA, h) })
		})
		if errA != nil {
			t.Fatalf("nodeA.Start: %v", errA)
		}
		defer nodeA.Close()

		sim.WithNode(envB, func() {
			errB = nodeB.Start(ctxB, func(h http.Handler) http.Handler { return sim.WrapHTTPHandler(envB, h) })
		})
		if errB != nil {
			t.Fatalf("nodeB.Start: %v", errB)
		}
		defer nodeB.Close()

		// Let initial wg.Go heartbeats settle before peer RPCs so Rand draw order is 100% deterministic.
		synctest.Wait()

		type reply struct {
			body string
			err  error
		}
		tcpFromB := make(chan reply, 1)
		httpFromA := make(chan reply, 1)

		// nodeB dials nodeA over raw TCP (:9090); nodeA calls nodeB over HTTP (:8080/status).
		sim.WithNode(envB, func() {
			sim.Go(func() {
				b, err := nodeB.QueryPeerTCP("nodeA:9090")
				tcpFromB <- reply{b, err}
			})
		})
		sim.WithNode(envA, func() {
			sim.Go(func() {
				b, err := nodeA.QueryPeerHTTP("http://nodeB:8080/status")
				httpFromA <- reply{b, err}
			})
		})

		for range 64 {
			tr.Network().DeliverDue(64)
			synctest.Wait()
			if len(tcpFromB) > 0 && len(httpFromA) > 0 {
				break
			}
		}

		rTCP := <-tcpFromB
		rHTTP := <-httpFromA
		if rTCP.err != nil {
			t.Fatalf("TCP query nodeB->nodeA failed: %v", rTCP.err)
		}
		if rHTTP.err != nil {
			t.Fatalf("HTTP query nodeA->nodeB failed: %v", rHTTP.err)
		}

		// Cancel both node contexts outside WithNode and settle so context.AfterFunc audit hooks run.
		cancelA()
		cancelB()
		synctest.Wait()

		// Verify strict per-node isolation of Disk, Clock, Rand, and Transport!
		wantTokA := sim.NewRand(seedA).Int64N(100000)
		wantStateA := fmt.Sprintf("nodeA|%d|%d", base.Unix(), wantTokA)
		wantTokB := sim.NewRand(seedB).Int64N(100000)
		wantStateB := fmt.Sprintf("nodeB|%d|%d", base.Add(time.Duration(skewBSec)*time.Second).Unix(), wantTokB)

		t.Always("tcp_reads_nodeA_isolated_state", rTCP.body == wantStateA, "got=%q want=%q", rTCP.body, wantStateA)
		t.Always("http_reads_nodeB_isolated_state", strings.HasPrefix(rHTTP.body, wantStateB+"|"), "got=%q wantPrefix=%q", rHTTP.body, wantStateB)

		auditA, err := diskA.ReadFile("shutdown.audit")
		t.Always("nodeA_afterfunc_disk_isolated", err == nil && string(auditA) == "closed:nodeA", "got=%q err=%v", auditA, err)
		auditB, err := diskB.ReadFile("shutdown.audit")
		t.Always("nodeB_afterfunc_disk_isolated", err == nil && string(auditB) == "closed:nodeB", "got=%q err=%v", auditB, err)

		hbA, err := diskA.ReadFile("heartbeat.txt")
		t.Always("nodeA_wg_go_heartbeat", err == nil && strings.HasPrefix(string(hbA), "nodeA:"), "got=%q err=%v", hbA, err)
		hbB, err := diskB.ReadFile("heartbeat.txt")
		t.Always("nodeB_wg_go_heartbeat", err == nil && strings.HasPrefix(string(hbB), "nodeB:"), "got=%q err=%v", hbB, err)

		t.Sometimes("high_clock_skew_explored", wantHighSkew)
		t.Sometimes("low_clock_skew_explored", !wantHighSkew)

		signature := rTCP.body + "||" + rHTTP.body + "||" + string(hbA) + "||" + string(hbB)
		if outSig != nil {
			*outSig = signature
		}

		if injectBug && wantHighSkew {
			t.Always("no_high_skew_bug", false, "triggered bug sig=%s", signature)
		}
	})
}

func TestMultiNodeAntithesisParallelWorkers(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		runClusterScenario(t, false, nil)
	}, homun.WithChecks(32), homun.WithWorkers(4), homun.WithSeed(2026), homun.WithNoCache())
}

func TestMultiNodeAntithesisBuggy(t *testing.T) {
	injectBug := os.Getenv("INJECT_CLUSTER_BUG") == "1"
	homun.Check(t, func(t *homun.T) {
		runClusterScenario(t, injectBug, nil)
	}, homun.WithChecks(64), homun.WithWorkers(1), homun.WithSeed(77), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "cluster_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:        modDir,
		Packages:   []string{"."},
		BuildFlags: []string{"-race"},
		InjectOS:   true,
		InjectTime: true,
		InjectNet:  true,
		InjectRand: true,
		OutDir:     filepath.Join(t.TempDir(), "overlay"),
	})
	if err != nil {
		t.Fatalf("overlay.Build(-inject=os,time,net,rand): %v", err)
	}
	if len(res.Replaced) != 1 {
		t.Fatalf("expected 1 replaced file (node.go), got %d: %v", len(res.Replaced), res.Replaced)
	}
	assertOverlayPreservesLinesAndNoSimImport(t, res, true)

	// 1. Passing multi-node parallel-worker exploration (WithWorkers(4) + SyncTest + Always/Sometimes).
	cmdPass := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "-run", "^TestMultiNodeAntithesisParallelWorkers$", "./...")
	cmdPass.Dir = modDir
	if out, err := cmdPass.CombinedOutput(); err != nil {
		t.Fatalf("go test -overlay multi-node parallel E2E failed: %v\n%s", err, string(out))
	}

	// 2. Discover a shrunk failure with a v1: replay token.
	cmdFail := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "-run", "^TestMultiNodeAntithesisBuggy$", "./...")
	cmdFail.Dir = modDir
	cmdFail.Env = append(os.Environ(), "INJECT_CLUSTER_BUG=1")
	failOut, err := cmdFail.CombinedOutput()
	if err == nil {
		t.Fatalf("expected TestMultiNodeAntithesisBuggy to fail under INJECT_CLUSTER_BUG=1:\n%s", string(failOut))
	}
	replayToken := extractLineToken(string(failOut), "HOMUN_REPLAY=")
	if !strings.HasPrefix(replayToken, "v1:") {
		t.Fatalf("expected HOMUN_REPLAY=v1:... in failure output:\n%s", string(failOut))
	}
	origSig := extractLineToken(string(failOut), "triggered bug sig=")
	if origSig == "" {
		t.Fatalf("expected triggered bug sig= in failure output:\n%s", string(failOut))
	}

	// 3. Strict v1: replay twice must reproduce the exact same failure signature.
	for i := range 2 {
		cmdRep := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "-run", "^TestMultiNodeAntithesisBuggy$", "./...")
		cmdRep.Dir = modDir
		cmdRep.Env = append(os.Environ(), "INJECT_CLUSTER_BUG=1", "HOMUN_REPLAY="+replayToken)
		repOut, err := cmdRep.CombinedOutput()
		if err == nil {
			t.Fatalf("replay #%d unexpectedly passed:\n%s", i+1, string(repOut))
		}
		repSig := extractLineToken(string(repOut), "triggered bug sig=")
		if repSig != origSig {
			t.Fatalf("replay #%d signature mismatch:\n  got =%q\n  want=%q\nfull output:\n%s", i+1, repSig, origSig, string(repOut))
		}
	}

	// 4. Fix verification: replaying the exact v1: token with bug fixed passes strictly.
	cmdFix := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "-run", "^TestMultiNodeAntithesisBuggy$", "./...")
	cmdFix.Dir = modDir
	cmdFix.Env = append(os.Environ(), "HOMUN_REPLAY="+replayToken)
	if fixOut, err := cmdFix.CombinedOutput(); err != nil {
		t.Fatalf("v1: fix-verification replay failed: %v\n%s", err, string(fixOut))
	}
}

func extractLineToken(output, prefix string) string {
	_, after, ok := strings.Cut(output, prefix)
	if !ok {
		return ""
	}
	rest := after
	if end := strings.IndexAny(rest, " \t\r\n"); end >= 0 {
		return rest[:end]
	}
	return rest
}

func assertOverlayPreservesLinesAndNoSimImport(t *testing.T, res *overlay.Result, expectSim bool) {
	t.Helper()
	for orig, repl := range res.Replaced {
		if strings.HasSuffix(orig, "_test.go") {
			t.Fatalf("overlay without -inject=sched must never rewrite test file %s", orig)
		}
		origBytes, err := os.ReadFile(orig)
		if err != nil {
			t.Fatalf("read orig %s: %v", orig, err)
		}
		replBytes, err := os.ReadFile(repl)
		if err != nil {
			t.Fatalf("read repl %s: %v", repl, err)
		}
		if bytes.Count(origBytes, []byte("\n")) != bytes.Count(replBytes, []byte("\n")) {
			t.Fatalf("line count drifted for %s: orig=%d repl=%d\n%s",
				orig,
				bytes.Count(origBytes, []byte("\n")),
				bytes.Count(replBytes, []byte("\n")),
				string(replBytes),
			)
		}
		hasSim := strings.Contains(string(replBytes), `"github.com/ironpark/homun/sim"`)
		if hasSim != expectSim {
			t.Fatalf("%s: sim import presence = %v, want %v\n%s", filepath.Base(orig), hasSim, expectSim, string(replBytes))
		}
	}
}

func TestOverlayInjectNetBypassesMethodValuesAndDotImports(t *testing.T) {
	cases := []struct {
		name       string
		src        string
		wantErrSub string
	}{
		{
			name: "http_Server_ListenAndServe_method_value",
			src: `package p
import "net/http"
func F(srv *http.Server) any { fn := srv.ListenAndServe; return fn }
`,
			wantErrSub: "ListenAndServe",
		},
		{
			name: "http_Server_ListenAndServeTLS_method_value",
			src: `package p
import "net/http"
func F(srv *http.Server) any { fn := srv.ListenAndServeTLS; return fn }
`,
			wantErrSub: "ListenAndServeTLS",
		},
		{
			name: "http_Get",
			src: `package p
import "net/http"
func F(u string) (*http.Response, error) { return http.Get(u) }
`,
			wantErrSub: "net/http.Get",
		},
		{
			name: "http_Head",
			src: `package p
import "net/http"
func F(u string) (*http.Response, error) { return http.Head(u) }
`,
			wantErrSub: "net/http.Head",
		},
		{
			name: "http_Post",
			src: `package p
import "net/http"
func F(u string) (*http.Response, error) { return http.Post(u, "text/plain", nil) }
`,
			wantErrSub: "net/http.Post",
		},
		{
			name: "http_PostForm",
			src: `package p
import (
	"net/http"
	"net/url"
)
func F(u string) (*http.Response, error) { return http.PostForm(u, url.Values{}) }
`,
			wantErrSub: "net/http.PostForm",
		},
		{
			name: "http_ListenAndServeTLS",
			src: `package p
import "net/http"
func F() error { return http.ListenAndServeTLS(":443", "c", "k", nil) }
`,
			wantErrSub: "net/http.ListenAndServeTLS",
		},
		{
			name: "tls_Dial",
			src: `package p
import "crypto/tls"
func F() (*tls.Conn, error) { return tls.Dial("tcp", "127.0.0.1:443", nil) }
`,
			wantErrSub: "crypto/tls.Dial",
		},
		{
			name: "tls_DialWithDialer",
			src: `package p
import (
	"crypto/tls"
	"net"
)
func F() (*tls.Conn, error) { return tls.DialWithDialer(&net.Dialer{}, "tcp", "127.0.0.1:443", nil) }
`,
			wantErrSub: "crypto/tls.DialWithDialer",
		},
		{
			name: "tls_Dialer",
			src: `package p
import "crypto/tls"
func F() *tls.Dialer { return &tls.Dialer{} }
`,
			wantErrSub: "crypto/tls.Dialer",
		},
		{
			name: "tls_Listen",
			src: `package p
import (
	"crypto/tls"
	"net"
)
func F() (net.Listener, error) { return tls.Listen("tcp", ":443", nil) }
`,
			wantErrSub: "crypto/tls.Listen",
		},
		{
			name: "smtp_Dial",
			src: `package p
import "net/smtp"
func F() (*smtp.Client, error) { return smtp.Dial("127.0.0.1:25") }
`,
			wantErrSub: "net/smtp.Dial",
		},
		{
			name: "smtp_SendMail",
			src: `package p
import "net/smtp"
func F() error { return smtp.SendMail("127.0.0.1:25", nil, "a", []string{"b"}, nil) }
`,
			wantErrSub: "net/smtp.SendMail",
		},
		{
			name: "rpc_Dial",
			src: `package p
import "net/rpc"
func F() (*rpc.Client, error) { return rpc.Dial("tcp", "127.0.0.1:1234") }
`,
			wantErrSub: "net/rpc.Dial",
		},
		{
			name: "rpc_DialHTTP",
			src: `package p
import "net/rpc"
func F() (*rpc.Client, error) { return rpc.DialHTTP("tcp", "127.0.0.1:1234") }
`,
			wantErrSub: "net/rpc.DialHTTP",
		},
		{
			name: "rpc_DialHTTPPath",
			src: `package p
import "net/rpc"
func F() (*rpc.Client, error) { return rpc.DialHTTPPath("tcp", "127.0.0.1:1234", "/rpc") }
`,
			wantErrSub: "net/rpc.DialHTTPPath",
		},
		{
			name: "dot_import_net_http",
			src: `package p
import . "net/http"
func F() (*Response, error) { return Get("http://example.com") }
`,
			wantErrSub: "net/http",
		},
		{
			name: "dot_import_crypto_tls",
			src: `package p
import . "crypto/tls"
func F() (*Conn, error) { return Dial("tcp", "127.0.0.1:443", nil) }
`,
			wantErrSub: "crypto/tls",
		},
		{
			name: "dot_import_net_smtp",
			src: `package p
import . "net/smtp"
func F() (*Client, error) { return Dial("127.0.0.1:25") }
`,
			wantErrSub: "net/smtp",
		},
		{
			name: "dot_import_net_rpc",
			src: `package p
import . "net/rpc"
func F() (*Client, error) { return Dial("tcp", "127.0.0.1:1234") }
`,
			wantErrSub: "net/rpc",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeGoMod(t, modDir, "example.com/netbypass")
			mustWrite(t, filepath.Join(modDir, "p.go"), tc.src)

			_, err := overlay.Build(overlay.Options{
				Dir:       modDir,
				Packages:  []string{"."},
				InjectNet: true,
				OutDir:    filepath.Join(t.TempDir(), "out"),
			})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
			}
			if !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErrSub)
			}
		})
	}
}
