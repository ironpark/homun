package goregistry

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestParseStackHeaderRoundtripAndFuzzPBT(t *testing.T) {
	t.Run("valid_roundtrip", func(t *testing.T) {
		stateGen := gen.OneOf(
			"running",
			"runnable",
			"locked to thread",
			"chan receive",
			"select",
			"semacquire",
			"IO wait",
			"5 minutes",
		)
		bodyLineGen := gen.OneOf(
			"main.main()",
			"\t/tmp/main.go:42 +0x1a",
			"goroutine 999 [running, synctest bubble 888]:",
			"synctest bubble 777",
			"runtime.gopark(0x0, 0x0, 0x0, 0x0, 0x0)",
			"",
		)

		homun.Check(t, func(t *homun.T) {
			gid := t.Draw("gid", gen.Uint64())
			hasBubble := t.Draw("hasBubble", gen.Bool())
			var wantBid uint64
			if hasBubble {
				wantBid = t.Draw("bid", gen.Uint64())
			}
			states := t.Draw("states", gen.SliceOf(stateGen, 1, 4))
			bodyLines := t.Draw("bodyLines", gen.SliceOf(bodyLineGen, 0, 5))
			trailingNL := t.Draw("trailingNL", gen.Bool())

			var b strings.Builder
			fmt.Fprintf(&b, "goroutine %d [%s", gid, strings.Join(states, ", "))
			if hasBubble {
				fmt.Fprintf(&b, ", synctest bubble %d", wantBid)
			}
			b.WriteString("]:")
			if len(bodyLines) > 0 {
				b.WriteByte('\n')
				b.WriteString(strings.Join(bodyLines, "\n"))
			} else if trailingNL {
				b.WriteByte('\n')
			}

			got := parseStackHeader([]byte(b.String()))
			if got.GID != gid || got.BubbleID != wantBid {
				t.Fatalf("parseStackHeader(%q) = %+v, want {GID:%d BubbleID:%d}", b.String(), got, gid, wantBid)
			}
		}, homun.WithChecks(150), homun.WithNoCache())
	})

	t.Run("adversarial_no_panic", func(t *testing.T) {
		longDigits := gen.StringOf(gen.RuneFrom([]rune("0123456789")), 18, 40)
		sampleFull := "goroutine 18446744073709551615 [running, locked to thread, synctest bubble 99999999999999999999]:\nmain.main()\n"

		adversarialGen := gen.OneOfGen(
			gen.Bytes(0, 256),
			gen.IntRange(0, len(sampleFull)).Map(func(n int) []byte {
				return []byte(sampleFull[:n])
			}),
			gen.OneOf(
				[]byte(""),
				[]byte("goroutine "),
				[]byte("goroutine abc [running]:\n"),
				[]byte("goroutine -1 [running, synctest bubble -2]:\n"),
				[]byte("goroutine  [synctest bubble ]:\n"),
				[]byte("goroutine 1 [synctest bubble "),
				[]byte("goroutine 1 [synctest bubble abc]:\n"),
				[]byte("goroutine 1\nsynctest bubble 42\n"),
				[]byte("\ngoroutine 1 [synctest bubble 2]:\n"),
			),
			homun.Custom(func(s *homun.Source) []byte {
				d1 := s.Draw(longDigits)
				d2 := s.Draw(longDigits)
				tail := s.Draw(gen.Bytes(0, 32))
				var buf bytes.Buffer
				fmt.Fprintf(&buf, "goroutine %s [running, synctest bubble %s", d1, d2)
				buf.Write(tail)
				return buf.Bytes()
			}),
		)

		homun.Check(t, func(t *homun.T) {
			raw := t.Draw("raw", adversarialGen)
			info := parseStackHeader(raw)

			firstLine := raw
			if nl := bytes.IndexByte(firstLine, '\n'); nl >= 0 {
				firstLine = firstLine[:nl]
			}
			if !bytes.HasPrefix(firstLine, goroutinePrefix) && info != (Info{}) {
				t.Fatalf("non-goroutine header %q produced non-zero Info %+v", raw, info)
			}
		}, homun.WithChecks(150), homun.WithNoCache())
	})
}

func TestRegistryBindLookupUnbindConcurrencyPBT(t *testing.T) {
	if Active() || schedActiveCount.Load() != 0 {
		t.Fatalf("expected clean initial registry, got Active=%v count=%d", Active(), schedActiveCount.Load())
	}

	// Pin sequential workers because goregistry tracks package-global activeCount.
	homun.Check(t, func(t *homun.T) {
		nWorkers := t.Draw("nWorkers", gen.IntRange(1, 16))
		extraUnbinds := t.Draw("extraUnbinds", gen.SliceOf(gen.IntRange(0, 2), nWorkers, nWorkers))
		holdFlags := t.Draw("holdFlags", gen.SliceOf(gen.Bool(), nWorkers, nWorkers))

		holdCount := 0
		for _, h := range holdFlags {
			if h {
				holdCount++
			}
		}

		var (
			wg        sync.WaitGroup
			holdReady sync.WaitGroup
			release   = make(chan struct{})
			errs      = make([]string, nWorkers)
		)
		holdReady.Add(holdCount)

		if holdCount > 0 {
			go func() {
				holdReady.Wait()
				close(release)
			}()
		} else {
			close(release)
		}

		wg.Add(nWorkers)
		for i := range nWorkers {
			go func(idx int) {
				defer wg.Done()

				if v, _, ok := Lookup(); ok || v != nil {
					errs[idx] = fmt.Sprintf("worker %d: unexpectedly bound before Bind: v=%v ok=%v", idx, v, ok)
					if holdFlags[idx] {
						holdReady.Done()
					}
					return
				}

				token := fmt.Sprintf("worker-%d", idx)
				info, unbind := Bind(token)
				defer unbind()

				if info.GID == 0 {
					errs[idx] = fmt.Sprintf("worker %d: Bind returned GID=0", idx)
				} else if !Active() {
					errs[idx] = fmt.Sprintf("worker %d: Active() == false while bound", idx)
				} else if v, gotInfo, ok := Lookup(); !ok || v != token || gotInfo != info {
					errs[idx] = fmt.Sprintf("worker %d: Lookup()=(%v, %+v, %v), want (%q, %+v, true)", idx, v, gotInfo, ok, token, info)
				}

				if holdFlags[idx] {
					holdReady.Done()
					<-release
					if errs[idx] == "" {
						if v, gotInfo, ok := Lookup(); !ok || v != token || gotInfo != info {
							errs[idx] = fmt.Sprintf("worker %d: post-barrier Lookup()=(%v, %+v, %v)", idx, v, gotInfo, ok)
						}
					}
				}

				unbind()
				for range extraUnbinds[idx] {
					unbind()
				}

				if errs[idx] == "" {
					if v, _, ok := Lookup(); ok || v != nil {
						errs[idx] = fmt.Sprintf("worker %d: Lookup() after unbind = (%v, %v), want (nil, false)", idx, v, ok)
					}
				}
			}(i)
		}

		wg.Wait()
		for _, msg := range errs {
			if msg != "" {
				t.Fatalf("%s", msg)
			}
		}

		if Active() || schedActiveCount.Load() != 0 {
			t.Fatalf("leaked binding after all goroutines unbound: Active=%v count=%d", Active(), schedActiveCount.Load())
		}
	}, homun.WithChecks(80), homun.WithWorkers(1), homun.WithNoCache())
}

func TestNodePushPopConcurrencyPBT(t *testing.T) {
	if NodeActive() || nodeActiveCount.Load() != 0 {
		t.Fatalf("expected clean initial node registry, got NodeActive=%v count=%d", NodeActive(), nodeActiveCount.Load())
	}

	homun.Check(t, func(t *homun.T) {
		nWorkers := t.Draw("nWorkers", gen.IntRange(1, 12))
		depths := t.Draw("depths", gen.SliceOf(gen.IntRange(1, 4), nWorkers, nWorkers))
		sweepMask := t.Draw("sweepMask", gen.SliceOf(gen.Bool(), nWorkers, nWorkers))

		var (
			wg   sync.WaitGroup
			errs = make([]string, nWorkers)
		)
		wg.Add(nWorkers)
		for i := range nWorkers {
			go func(idx int) {
				defer wg.Done()
				if v, ok := LookupNode(); ok || v != nil {
					errs[idx] = fmt.Sprintf("worker %d: unexpectedly bound before PushNode: %v", idx, v)
					return
				}
				d := depths[idx]
				pops := make([]func(), 0, d)
				var gid uint64
				for level := range d {
					tok := fmt.Sprintf("node-%d-lvl-%d", idx, level)
					var pop func()
					gid, pop = PushNode(tok)
					pops = append(pops, pop)
					if !NodeActive() {
						errs[idx] = fmt.Sprintf("worker %d lvl %d: NodeActive()==false", idx, level)
						break
					}
					if got, ok := LookupNode(); !ok || got != tok {
						errs[idx] = fmt.Sprintf("worker %d lvl %d: LookupNode()=(%v, %v), want (%q, true)", idx, level, got, ok, tok)
						break
					}
				}
				if sweepMask[idx] {
					// Simulate abort teardown sweeping the goroutine before pops unwind.
					DeleteNodeByGID(gid)
					DeleteNodeByGID(gid) // idempotent
					if got, ok := LookupNode(); ok || got != nil {
						errs[idx] = fmt.Sprintf("worker %d: LookupNode() after DeleteNodeByGID = (%v, %v)", idx, got, ok)
					}
					for _, pop := range slices.Backward(pops) {
						pop()
						pop()
					}
					if got, ok := LookupNode(); ok || got != nil {
						errs[idx] = fmt.Sprintf("worker %d: LookupNode() resurrected after pop: (%v, %v)", idx, got, ok)
					}
					return
				}
				for k, pop := range slices.Backward(pops) {
					pop()
					pop() // idempotent
					if errs[idx] != "" {
						continue
					}
					if k > 0 {
						want := fmt.Sprintf("node-%d-lvl-%d", idx, k-1)
						if got, ok := LookupNode(); !ok || got != want {
							errs[idx] = fmt.Sprintf("worker %d after pop %d: LookupNode()=(%v, %v), want (%q, true)", idx, k, got, ok, want)
						}
					} else {
						if got, ok := LookupNode(); ok || got != nil {
							errs[idx] = fmt.Sprintf("worker %d after root pop: LookupNode()=(%v, %v)", idx, got, ok)
						}
					}
				}
			}(i)
		}
		wg.Wait()
		for _, msg := range errs {
			if msg != "" {
				t.Fatalf("%s", msg)
			}
		}
		if NodeActive() || nodeActiveCount.Load() != 0 {
			t.Fatalf("leaked node binding: NodeActive=%v count=%d", NodeActive(), nodeActiveCount.Load())
		}
	}, homun.WithChecks(80), homun.WithWorkers(1), homun.WithNoCache())
}
