package overlay_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/overlay"
)

func TestOverlayClosedWorldBypassesRejected(t *testing.T) {
	cases := []struct {
		name    string
		opts    func(dir string) overlay.Options
		src     string
		wantErr string
	}{
		{
			name: "crypto/tls.LoadX509KeyPair under inject=os",
			opts: func(dir string) overlay.Options {
				return overlay.Options{Dir: dir, Packages: []string{"."}, InjectOS: true, OutDir: filepath.Join(t.TempDir(), "out")}
			},
			src: `package p
import "crypto/tls"
func F() { _, _ = tls.LoadX509KeyPair("a", "b") }
`,
			wantErr: "crypto/tls.LoadX509KeyPair",
		},
		{
			name: "os/exec.Command under inject=os",
			opts: func(dir string) overlay.Options {
				return overlay.Options{Dir: dir, Packages: []string{"."}, InjectOS: true, OutDir: filepath.Join(t.TempDir(), "out")}
			},
			src: `package p
import "os/exec"
func F() { _ = exec.Command("true") }
`,
			wantErr: "os/exec.Command",
		},
		{
			name: "crypto/tls.Dialer.DialContext under inject=net",
			opts: func(dir string) overlay.Options {
				return overlay.Options{Dir: dir, Packages: []string{"."}, InjectNet: true, OutDir: filepath.Join(t.TempDir(), "out")}
			},
			src: `package p
import (
	"context"
	"crypto/tls"
)
func F(ctx context.Context) { var d tls.Dialer; _, _ = d.DialContext(ctx, "tcp", "example.com:443") }
`,
			wantErr: "crypto/tls.Dialer",
		},
		{
			name: "crypto/rand.Read under inject=rand",
			opts: func(dir string) overlay.Options {
				return overlay.Options{Dir: dir, Packages: []string{"."}, InjectRand: true, OutDir: filepath.Join(t.TempDir(), "out")}
			},
			src: `package p
import "crypto/rand"
func F(b []byte) { _, _ = rand.Read(b) }
`,
			wantErr: "crypto/rand.Read",
		},
		{
			name: "dot import crypto/rand under inject=rand",
			opts: func(dir string) overlay.Options {
				return overlay.Options{Dir: dir, Packages: []string{"."}, InjectRand: true, OutDir: filepath.Join(t.TempDir(), "out")}
			},
			src: `package p
import . "crypto/rand"
func F(b []byte) { _, _ = Read(b) }
`,
			wantErr: `dot import of "crypto/rand"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeGoMod(t, modDir, "example.com/bypasscheck")
			mustWrite(t, filepath.Join(modDir, "p.go"), tc.src)
			_, err := overlay.Build(tc.opts(modDir))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestOverlaySelectAbortAndChanRangeLowering(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/selrange")

	prodSrc := `package selrange

func WaitTwo(a, b <-chan int) int {
	select {
	case v := <-a:
		return v
	case v := <-b:
		return v
	}
}

func DrainChan(ch <-chan int) int {
	sum := 0
	for v := range ch {
		sum += v
	}
	return sum
}

func DrainChanGotoFallback(ch <-chan int) int {
	sum := 0
loop:
	for v := range ch {
		if v < 0 {
			goto loop
		}
		sum += v
	}
	return sum
}
`
	testSrc := `package selrange_test

import (
	"context"
	"testing"

	"example.com/selrange"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestBlockingSelectAndChanRangeAbortCleanly(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		rep := sched.Run(ht, sched.Config{PCTDepth: 1, MaxSteps: 200}, func(ctx context.Context) {
			a := make(chan int)
			b := make(chan int)
			stream := make(chan int)
			sched.Go(func() {
				_ = selrange.WaitTwo(a, b)
			})
			sched.Go(func() {
				_ = selrange.DrainChan(stream)
			})
			close(stream)
			sched.Send(a, 42)
		})
		if rep.Deadlock {
			ht.Fatalf("unexpected deadlock: %+v", rep)
		}
	}, homun.WithChecks(8), homun.WithSeed(1), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "selrange.go"), prodSrc)
	mustWrite(t, filepath.Join(modDir, "selrange_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		OutDir:      filepath.Join(t.TempDir(), "out"),
	})
	if err != nil {
		t.Fatalf("overlay.Build: %v", err)
	}
	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, ".")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test failed: %v\n%s", err, string(out))
	}
}
