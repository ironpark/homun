package basic_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/chaos"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
)

// TestExample_ErgonomicsGenSafetyAndRandReader showcases Wave 1-3 ergonomic generators,
// deterministic cryptographic randomness via t.RandReader(), scoped failure isolation,
// weighted branching via t.Choose, and non-vacuous coverage checks under WithStrictCoverage.
func TestExample_ErgonomicsGenSafetyAndRandReader(t *testing.T) {
	type keyPair struct {
		pub  ed25519.PublicKey
		priv ed25519.PrivateKey
	}

	homun.Check(t, func(t *homun.T) {
		// Deterministic ChaCha8 io.Reader seeded from 4 Choice-Tape uint64 draws.
		rng := t.RandReader()
		keys := make([]keyPair, 3)
		for i := range keys {
			pub, priv, err := ed25519.GenerateKey(rng)
			if err != nil {
				t.Fatalf("ed25519.GenerateKey: %v", err)
			}
			keys[i] = keyPair{pub: pub, priv: priv}
		}

		// Rejection-free generators with all-zero-tape termination.
		idxPair := t.Draw("keyPair", gen.DistinctIndexPair(len(keys)))
		signerIdx, otherIdx := idxPair[0], idxPair[1]
		if signerIdx == otherIdx {
			t.Fatalf("DistinctIndexPair returned identical indices: %v", idxPair)
		}

		// Protocol versions [1..5] excluding retired v3, without rejection sampling.
		version := t.Draw("version", gen.Excluding(1, 5, 3))
		if version == 3 {
			t.Fatalf("Excluding generated excluded version 3")
		}

		// Step-aligned TTLs in [5s, 60s] on 5s boundaries.
		ttl := t.Draw("ttl", gen.DurationStep(5*time.Second, 60*time.Second, 5*time.Second))
		if ttl < 5*time.Second || ttl > 60*time.Second || ttl%(5*time.Second) != 0 {
			t.Fatalf("DurationStep produced unaligned ttl: %v", ttl)
		}

		// Weighted boolean + unconditional CoverBool (safe under WithStrictCoverage).
		strictMode := t.Draw("strictMode", gen.BoolP(0.4))
		t.CoverBool("strict_mode", 15, 25, strictMode)

		body := t.Draw("body", gen.Bytes(1, 24))
		payload := fmt.Appendf(nil, "v%d|ttl=%s|strict=%t|", version, ttl, strictMode)
		payload = append(payload, body...)
		sig := ed25519.Sign(keys[signerIdx].priv, payload)

		scenario := t.Choose("scenario",
			homun.WeightedCase("valid", 3, func(t *homun.T) {
				t.Scope("verify:valid", func(t *homun.T) {
					if !ed25519.Verify(keys[signerIdx].pub, payload, sig) {
						t.Fatalf("valid Ed25519 signature failed verification")
					}
				})
			}),
			homun.Case("tampered_payload", func(t *homun.T) {
				t.Scope("verify:tampered_payload", func(t *homun.T) {
					bad := t.Draw("badPayload", gen.TamperBytes(payload))
					if bytes.Equal(bad, payload) {
						t.Fatalf("TamperBytes returned unmodified payload")
					}
					if ed25519.Verify(keys[signerIdx].pub, bad, sig) {
						t.Fatalf("tampered payload unexpectedly verified")
					}
				})
			}),
			homun.Case("tampered_sig", func(t *homun.T) {
				t.Scope("verify:tampered_sig", func(t *homun.T) {
					badSig := t.Draw("badSig", gen.TamperBytes(sig))
					if bytes.Equal(badSig, sig) {
						t.Fatalf("TamperBytes returned unmodified signature")
					}
					if ed25519.Verify(keys[signerIdx].pub, payload, badSig) {
						t.Fatalf("tampered signature unexpectedly verified")
					}
				})
			}),
			homun.Case("wrong_key", func(t *homun.T) {
				t.Scope("verify:wrong_key", func(t *homun.T) {
					if ed25519.Verify(keys[otherIdx].pub, payload, sig) {
						t.Fatalf("signature verified under unrelated key %d (signed by %d)", otherIdx, signerIdx)
					}
				})
			}),
		)

		// Unconditional CoverOneOf records both hits and misses for every variant so
		// WithStrictCoverage verifies zero vacuous coverage labels.
		t.CoverOneOf("scenario", 5, scenario, "valid", "tampered_payload", "tampered_sig", "wrong_key")
	}, homun.WithChecks(120), homun.WithStrictCoverage())
}

// TestExample_CheckWithFixtureAndExhaust demonstrates per-worker isolated reusable fixtures
// under parallel execution (zero shared-state locks) and complete finite-domain verification
// via homun.Exhaust.
func TestExample_CheckWithFixtureAndExhaust(t *testing.T) {
	t.Run("CheckWithFixture", func(t *testing.T) {
		// Each worker goroutine receives its own private codecFixture with no locks.
		type codecFixture struct {
			buf     bytes.Buffer
			decoded map[string]int
			uses    int
		}

		var cleaned atomic.Int64
		setup := func(testing.TB) (*codecFixture, func()) {
			fx := &codecFixture{
				decoded: make(map[string]int, 16),
			}
			return fx, func() {
				cleaned.Add(1)
			}
		}

		homun.CheckWithFixture(t, setup, func(t *homun.T, fx *codecFixture) {
			fx.buf.Reset()
			clear(fx.decoded)
			fx.uses++

			input := t.Draw("entries", gen.MapOf(gen.StringFrom("abcdef", 1, 6), gen.IntRange(-100, 100), 0, 8))
			for k, v := range input {
				fmt.Fprintf(&fx.buf, "%s=%d\n", k, v)
			}

			scanner := bufio.NewScanner(&fx.buf)
			for scanner.Scan() {
				k, rawVal, ok := strings.Cut(scanner.Text(), "=")
				if !ok {
					t.Fatalf("malformed line: %q", scanner.Text())
				}
				var v int
				if _, err := fmt.Sscanf(rawVal, "%d", &v); err != nil {
					t.Fatalf("parse value %q: %v", rawVal, err)
				}
				fx.decoded[k] = v
			}
			if err := scanner.Err(); err != nil {
				t.Fatalf("scanner error: %v", err)
			}
			if !maps.Equal(fx.decoded, input) {
				t.Fatalf("roundtrip mismatch: got %v, want %v", fx.decoded, input)
			}
		}, homun.WithWorkers(4), homun.WithChecks(100))

		if cleaned.Load() == 0 {
			t.Fatalf("expected at least one fixture cleanup invocation")
		}
	})

	t.Run("ExhaustRBAC", func(t *testing.T) {
		type rbacCase struct {
			role   string
			action string
			owner  bool
		}

		allow := func(role, action string, owner bool) bool {
			if role == "admin" || action == "read" {
				return true
			}
			if role == "editor" {
				return action == "write" || (action == "delete" && owner)
			}
			return false
		}

		seen := make(map[rbacCase]int, 3*3*2)

		// Exhaust deterministically checks all 3 * 3 * 2 = 18 combinations exactly once.
		homun.Exhaust(t, func(t *homun.T) {
			role := t.Draw("role", gen.OneOf("viewer", "editor", "admin"))
			action := t.Draw("action", gen.OneOf("read", "write", "delete"))
			owner := t.Draw("owner", gen.Bool())

			seen[rbacCase{role: role, action: action, owner: owner}]++

			got := allow(role, action, owner)
			if role == "admin" && !got {
				t.Fatalf("admin denied %s (owner=%t)", action, owner)
			}
			if action == "read" && !got {
				t.Fatalf("%s denied read (owner=%t)", role, owner)
			}
			if role == "viewer" && action != "read" && got {
				t.Fatalf("viewer unexpectedly allowed %s (owner=%t)", action, owner)
			}
			if action == "delete" && role != "admin" && got != (role == "editor" && owner) {
				t.Fatalf("unexpected delete policy for role=%s owner=%t: %t", role, owner, got)
			}
			// Monotonicity: ownership never reduces permissions.
			if allow(role, action, false) && !allow(role, action, true) {
				t.Fatalf("ownership reduced permissions for role=%s action=%s", role, action)
			}
		})

		const wantTotal = 3 * 3 * 2
		if len(seen) != wantTotal {
			t.Fatalf("evaluated %d unique combinations, want %d", len(seen), wantTotal)
		}
		for c, count := range seen {
			if count != 1 {
				t.Fatalf("combination %+v evaluated %d times, want 1", c, count)
			}
		}
	})
}

type vaultFault uint8

const (
	vaultOK          vaultFault = iota // Zero value = no fault (optimal Choice-Tape shrink target).
	vaultUnavailable                   // Transient backend outage.
	vaultThrottled                     // Rate-limited response.
)

var (
	errVaultUnavailable = errors.New("vault unavailable")
	errVaultThrottled   = errors.New("vault throttled")
)

type secretVault interface {
	Fetch(ctx context.Context, key string) (string, error)
}

type chaosVault struct {
	ctrl *chaos.Controller[vaultFault]
	data map[string]string
}

func (v *chaosVault) Fetch(_ context.Context, key string) (string, error) {
	switch v.ctrl.NextFor("Fetch") {
	case vaultUnavailable:
		return "", errVaultUnavailable
	case vaultThrottled:
		return "", errVaultThrottled
	default:
		return v.data[key], nil
	}
}

// TestExample_SyncTestPipeHTTPAndGenericChaos demonstrates deterministic virtual-time testing
// via homun.SyncTest + homun.Settle + homun.AdvanceUntil, in-process SSE-style streaming with
// sim.NewPipeHTTP (including http.Flusher and resp.Body.Close() cancellation), and domain
// fault injection with chaos.Controller[vaultFault].
func TestExample_SyncTestPipeHTTPAndGenericChaos(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		faultSchedule := t.Draw("faults", gen.SliceOf(gen.OneOf(vaultOK, vaultUnavailable, vaultThrottled), 0, 3))
		interval := t.Draw("interval", gen.DurationStep(100*time.Millisecond, 500*time.Millisecond, 100*time.Millisecond))
		extraSuccesses := t.Draw("extraSuccesses", gen.IntRange(1, 2))

		homun.SyncTest(t, func(t *homun.T) {
			ctrl := chaos.NewController(faultSchedule...)
			var vault secretVault = &chaosVault{
				ctrl: ctrl,
				data: map[string]string{"api-key": "k_live_42"},
			}

			handlerDone := make(chan struct{})
			sseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(handlerDone)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				flusher, ok := w.(http.Flusher)
				if !ok {
					return
				}
				flusher.Flush()

				for {
					timer := time.NewTimer(interval)
					select {
					case <-r.Context().Done():
						timer.Stop()
						return
					case <-timer.C:
					}

					val, err := vault.Fetch(r.Context(), "api-key")
					var frame string
					if err != nil {
						frame = fmt.Sprintf("event: retry\ndata: %s\n\n", err.Error())
					} else {
						frame = fmt.Sprintf("event: secret\ndata: %s\n\n", val)
					}
					if _, err := w.Write([]byte(frame)); err != nil {
						return
					}
					flusher.Flush()
				}
			})

			pipe := sim.NewPipeHTTP(sseHandler)
			t.Cleanup(func() { _ = pipe.Close() })

			start := time.Now()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://vault.sim/events", nil)
			if err != nil {
				t.Fatalf("NewRequestWithContext: %v", err)
			}
			resp, err := pipe.Client().Do(req)
			if err != nil {
				t.Fatalf("PipeHTTP Do: %v", err)
			}
			if resp.StatusCode != http.StatusOK {
				_ = resp.Body.Close()
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}

			// Wait until the streaming handler is durably blocked on its interval timer.
			homun.Settle()

			reader := bufio.NewReader(resp.Body)
			totalEvents := len(faultSchedule) + extraSuccesses
			retryCount := 0
			secretCount := 0

			for i := range totalEvents {
				targetTime := start.Add(time.Duration(i+1) * interval)
				homun.AdvanceUntil(targetTime)

				eventLine, err := reader.ReadString('\n')
				if err != nil {
					_ = resp.Body.Close()
					t.Fatalf("event %d header read failed: %v", i, err)
				}
				dataLine, err := reader.ReadString('\n')
				if err != nil {
					_ = resp.Body.Close()
					t.Fatalf("event %d data read failed: %v", i, err)
				}
				if blank, err := reader.ReadString('\n'); err != nil || blank != "\n" {
					_ = resp.Body.Close()
					t.Fatalf("event %d frame separator = %q, err = %v", i, blank, err)
				}

				switch strings.TrimSpace(eventLine) {
				case "event: retry":
					retryCount++
				case "event: secret":
					if strings.TrimSpace(dataLine) != "data: k_live_42" {
						_ = resp.Body.Close()
						t.Fatalf("unexpected secret payload: %q", dataLine)
					}
					secretCount++
				default:
					_ = resp.Body.Close()
					t.Fatalf("unexpected SSE event header: %q", eventLine)
				}
			}

			// Closing resp.Body cancels the handler's request context immediately.
			if err := resp.Body.Close(); err != nil {
				t.Fatalf("resp.Body.Close: %v", err)
			}
			homun.Settle()

			select {
			case <-handlerDone:
			default:
				t.Fatalf("SSE handler did not exit after resp.Body.Close()")
			}

			stats := ctrl.Stats()
			if stats.Total != totalEvents || stats.Pending != 0 {
				t.Fatalf("unexpected chaos stats: %+v (want total=%d, pending=0)", stats, totalEvents)
			}
			if stats.Injected != retryCount {
				t.Fatalf("injected faults (%d) != retry SSE events (%d)", stats.Injected, retryCount)
			}
			if secretCount != totalEvents-retryCount {
				t.Fatalf("secret events (%d) != ok calls (%d)", secretCount, totalEvents-retryCount)
			}
		})
	}, homun.WithChecks(40))
}
