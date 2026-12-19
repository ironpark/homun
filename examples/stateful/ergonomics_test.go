package kvexample_test

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

var errSessionLimit = errors.New("session limit reached")

// sessionStore is a small concurrency-safe session/token store used to showcase
// Wave 1-3 stateful ergonomics across both sequential and parallel linearizability tests.
type sessionStore struct {
	mu          sync.Mutex
	prefix      string
	maxSessions int
	nextID      int
	activeCount int
	sessions    map[string][]string
}

func newSessionStore(prefix string, maxSessions int) *sessionStore {
	return &sessionStore{
		prefix:      prefix,
		maxSessions: maxSessions,
		nextID:      1,
		sessions:    make(map[string][]string),
	}
}

// issueArgs implements stateful.Cloner[issueArgs] so stateful rules automatically clone
// slice-bearing arguments before invoking the SUT (no manual CloneArgs hook required).
type issueArgs struct {
	Scopes []string
}

func (a issueArgs) Clone() issueArgs {
	return issueArgs{Scopes: slices.Clone(a.Scopes)}
}

func normalizeScopes(scopes []string) []string {
	out := slices.Clone(scopes)
	slices.Sort(out)
	return slices.Compact(out)
}

func (s *sessionStore) Issue(args issueArgs) (string, error) {
	// Normalize and scrub caller's input slice in place to demonstrate that Cloner[T]
	// protects the reference model's argument snapshot from SUT-side mutations.
	normalized := normalizeScopes(args.Scopes)
	clear(args.Scopes)

	s.mu.Lock()
	defer s.mu.Unlock()

	if len(s.sessions) >= s.maxSessions {
		return "", errSessionLimit
	}
	token := fmt.Sprintf("%s-%d", s.prefix, s.nextID)
	s.nextID++
	s.sessions[token] = normalized
	s.activeCount++
	return token, nil
}

type sessionLookupResult struct {
	Scopes []string
	Found  bool
}

func (s *sessionStore) Lookup(token string) sessionLookupResult {
	s.mu.Lock()
	defer s.mu.Unlock()

	scopes, ok := s.sessions[token]
	if !ok {
		return sessionLookupResult{}
	}
	return sessionLookupResult{
		Scopes: slices.Clone(scopes),
		Found:  true,
	}
}

func (s *sessionStore) Revoke(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.sessions[token]; !ok {
		return false
	}
	delete(s.sessions, token)
	s.activeCount--
	return true
}

func (s *sessionStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

func (s *sessionStore) SetMaxSessions(limit int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxSessions = limit
}

func (s *sessionStore) Snapshot() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	snap := make(map[string][]string, len(s.sessions))
	for tok, scopes := range s.sessions {
		snap[tok] = slices.Clone(scopes)
	}
	return snap
}

// Close drains all active sessions and returns a tagged teardown error if any handle leaks.
func (s *sessionStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for tok := range s.sessions {
		delete(s.sessions, tok)
		s.activeCount--
	}
	if s.activeCount != 0 || len(s.sessions) != 0 {
		return homun.WithFailureID(
			"session:leaked_handles",
			fmt.Errorf("leaked session handles on close: activeCount=%d mapLen=%d", s.activeCount, len(s.sessions)),
		)
	}
	return nil
}

type sessionModel struct {
	prefix      string
	maxSessions int
	nextID      int
	sessions    map[string][]string
	tokens      stateful.Bundle[string]
}

func cloneSessionModel(m sessionModel) sessionModel {
	sessions := make(map[string][]string, len(m.sessions))
	for tok, scopes := range m.sessions {
		sessions[tok] = slices.Clone(scopes)
	}
	return sessionModel{
		prefix:      m.prefix,
		maxSessions: m.maxSessions,
		nextID:      m.nextID,
		sessions:    sessions,
		tokens:      m.tokens.Clone(),
	}
}

func equalSessionModel(a, b sessionModel) bool {
	return a.prefix == b.prefix &&
		a.maxSessions == b.maxSessions &&
		a.nextID == b.nextID &&
		a.tokens.Equal(b.tokens) &&
		maps.EqualFunc(a.sessions, b.sessions, slices.Equal)
}

func hashSessionModel(m sessionModel) uint64 {
	h := stateful.NewModelHasher()
	h.WriteString(m.prefix)
	h.WriteInt(m.maxSessions)
	h.WriteInt(m.nextID)
	stateful.HashMap(h, m.sessions,
		func(h *stateful.ModelHasher, k string) { h.WriteString(k) },
		func(h *stateful.ModelHasher, scopes []string) {
			stateful.HashSlice(h, scopes, func(h *stateful.ModelHasher, s string) {
				h.WriteString(s)
			})
		},
	)
	m.tokens.Hash(h, func(h *stateful.ModelHasher, tok string) {
		h.WriteString(tok)
	})
	return h.Sum64()
}

func newSessionStoreConfig() stateful.Config[*sessionStore, sessionModel] {
	issueGen := gen.SliceOf(gen.OneOf("read", "write", "admin"), 0, 3).Map(func(scopes []string) issueArgs {
		return issueArgs{Scopes: scopes}
	})
	missingTokenGen := gen.OneOf("missing-0", "missing-1")

	return stateful.Config[*sessionStore, sessionModel]{
		MaxSteps: 25,
		// Init draws randomized per-iteration config without closure globals,
		// remaining safe under homun.WithWorkers(4) and RunParallel retries.
		Init: func(t *homun.T) (*sessionStore, sessionModel) {
			prefix := t.Draw("prefix", gen.OneOf("sess", "tok", "auth"))
			maxSessions := t.Draw("maxSessions", gen.IntRange(2, 5))
			return newSessionStore(prefix, maxSessions), sessionModel{
				prefix:      prefix,
				maxSessions: maxSessions,
				nextID:      1,
				sessions:    make(map[string][]string),
			}
		},
		CloseSUTErr: func(s *sessionStore) error {
			return s.Close()
		},
		CheckInvariant: func(s *sessionStore, m sessionModel) error {
			if got := s.Count(); got != len(m.sessions) {
				return fmt.Errorf("count mismatch: sut=%d model=%d", got, len(m.sessions))
			}
			if m.tokens.Len() != len(m.sessions) {
				return fmt.Errorf("bundle len (%d) != model sessions (%d)", m.tokens.Len(), len(m.sessions))
			}
			// Verify ModelHasher + Bundle.Hash determinism across cloned models.
			if h1, h2 := hashSessionModel(m), hashSessionModel(cloneSessionModel(m)); h1 != h2 {
				return fmt.Errorf("model hash mismatch after clone: %x != %x", h1, h2)
			}
			return nil
		},
		Actions: []stateful.ActionSpec[*sessionStore, sessionModel]{
			// StaticRuleErr + Cloner[issueArgs] auto-cloning + WithPre precondition.
			stateful.StaticRuleErr(
				"Issue",
				4,
				issueGen,
				func(s *sessionStore, args issueArgs) (string, error) {
					return s.Issue(args)
				},
				func(m *sessionModel, args issueArgs, token string, err error) error {
					if len(m.sessions) >= m.maxSessions {
						if !errors.Is(err, errSessionLimit) || token != "" {
							return fmt.Errorf("at capacity (%d): got (%q, %v), want errSessionLimit", m.maxSessions, token, err)
						}
						return nil
					}
					if err != nil {
						return fmt.Errorf("unexpected Issue error: %v", err)
					}
					wantTok := fmt.Sprintf("%s-%d", m.prefix, m.nextID)
					if token != wantTok || !strings.HasPrefix(token, m.prefix+"-") {
						return fmt.Errorf("Issue token = %q, want %q", token, wantTok)
					}
					m.nextID++
					m.sessions[token] = normalizeScopes(args.Scopes)
					m.tokens.Add(token)
					return nil
				},
				stateful.WithPre(func(_ sessionModel, args issueArgs) bool {
					return len(args.Scopes) > 0
				}),
			),

			// MixedBundleRule tests both live bundle handles (70%) and synthetic missing handles (30%).
			stateful.MixedBundleRule(
				"Lookup",
				3,
				func(m sessionModel) stateful.Bundle[string] { return m.tokens },
				0.7,
				missingTokenGen,
				nil,
				func(s *sessionStore, token string, _ struct{}) sessionLookupResult {
					return s.Lookup(token)
				},
				func(m *sessionModel, token string, _ struct{}, got sessionLookupResult) error {
					wantScopes, wantFound := m.sessions[token]
					if got.Found != wantFound || !slices.Equal(got.Scopes, wantScopes) {
						return fmt.Errorf("Lookup(%q) = (%v, %t), want (%v, %t)",
							token, got.Scopes, got.Found, wantScopes, wantFound)
					}
					return nil
				},
			),

			// MixedBundleRule for Revoke covers deleting existing sessions and revoking missing tokens.
			stateful.MixedBundleRule(
				"Revoke",
				3,
				func(m sessionModel) stateful.Bundle[string] { return m.tokens },
				0.7,
				missingTokenGen,
				nil,
				func(s *sessionStore, token string, _ struct{}) bool {
					return s.Revoke(token)
				},
				func(m *sessionModel, token string, _ struct{}, revoked bool) error {
					_, existed := m.sessions[token]
					if revoked != existed {
						return fmt.Errorf("Revoke(%q) = %t, want %t", token, revoked, existed)
					}
					if existed {
						delete(m.sessions, token)
						m.tokens.Remove(token)
					}
					return nil
				},
			),

			// NoArgRule consumes zero argument choices on the Choice-Tape.
			stateful.NoArgRule(
				"Count",
				2,
				func(s *sessionStore) int { return s.Count() },
				func(m *sessionModel, got int) error {
					if got != len(m.sessions) {
						return fmt.Errorf("Count() = %d, want %d", got, len(m.sessions))
					}
					return nil
				},
			),

			// VoidRule wraps void-returning state mutations cleanly.
			stateful.VoidRule(
				"SetMaxSessions",
				1,
				gen.IntRange(2, 5),
				func(s *sessionStore, limit int) { s.SetMaxSessions(limit) },
				func(m *sessionModel, limit int) error {
					m.maxSessions = limit
					return nil
				},
			),
		},
	}
}

// TestExample_ErgonomicsStatefulSessionStore demonstrates the same stateful specification
// driving both parallel-worker sequential exploration (stateful.Run with WithWorkers(4)) and
// concurrent linearizability verification (stateful.RunParallel with ModelHasher + Bundle.Hash).
func TestExample_ErgonomicsStatefulSessionStore(t *testing.T) {
	cfg := newSessionStoreConfig()

	t.Run("Sequential", func(t *testing.T) {
		stateful.Run(t, cfg, homun.WithChecks(60), homun.WithWorkers(4))
	})

	t.Run("Parallel", func(t *testing.T) {
		stateful.RunParallel(t, stateful.ParallelConfig[*sessionStore, sessionModel]{
			Config:           cfg,
			Workers:          3,
			MaxPrefixSteps:   4,
			MaxParallelSteps: 4,
			ParallelRetries:  4,
			CloneModel:       cloneSessionModel,
			EqualModel:       equalSessionModel,
			HashModel:        hashSessionModel,
			FinalSnapshot: func(s *sessionStore) func(m sessionModel) error {
				snap := s.Snapshot()
				return func(m sessionModel) error {
					if !maps.EqualFunc(snap, m.sessions, slices.Equal) {
						return fmt.Errorf("final sessions mismatch: sut=%v model=%v", snap, m.sessions)
					}
					if m.tokens.Len() != len(m.sessions) {
						return fmt.Errorf("final bundle len (%d) != sessions (%d)", m.tokens.Len(), len(m.sessions))
					}
					return nil
				}
			},
		}, homun.WithChecks(30))
	})
}
