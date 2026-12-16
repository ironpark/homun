package shop

import (
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type sessionModelEntry struct {
	User string
	TTL  time.Duration
}

type sessionModel struct {
	Records  map[SessionID]sessionModelEntry
	Sessions stateful.Bundle[SessionID]
}

func (m sessionModel) Clone() sessionModel {
	return sessionModel{
		Records:  maps.Clone(m.Records),
		Sessions: m.Sessions.Clone(),
	}
}

type sessionModelSpec struct{}

func (sessionModelSpec) InitSUT() SessionStore { return NewMemSessionStore() }
func (sessionModelSpec) InitModel() sessionModel {
	return sessionModel{Records: make(map[SessionID]sessionModelEntry)}
}
func (sessionModelSpec) BundleSessions(m sessionModel) stateful.Bundle[SessionID] {
	return m.Sessions
}

func (sessionModelSpec) ModelCreate(m *sessionModel, args SessionStoreCreateArgs, gotID SessionID, gotErr error) error {
	if gotErr != nil {
		return fmt.Errorf("unexpected Create error: %w", gotErr)
	}
	if gotID == "" {
		return errors.New("Create returned empty SessionID")
	}
	if _, exists := m.Records[gotID]; exists {
		return fmt.Errorf("Create returned duplicate SessionID %q", gotID)
	}
	m.Records[gotID] = sessionModelEntry{User: args.User, TTL: time.Minute}
	m.Sessions.Add(gotID)
	return nil
}

func (sessionModelSpec) ModelGet(m *sessionModel, args SessionStoreGetArgs, gotUser string, gotOK bool, gotErr error) error {
	if gotErr != nil {
		return fmt.Errorf("unexpected Get error: %w", gotErr)
	}
	want, wantOK := m.Records[args.Id]
	if gotOK != wantOK {
		return fmt.Errorf("Get(%q) ok=%v want=%v", args.Id, gotOK, wantOK)
	}
	if wantOK && gotUser != want.User {
		return fmt.Errorf("Get(%q) user=%q want=%q", args.Id, gotUser, want.User)
	}
	if !wantOK && gotUser != "" {
		return fmt.Errorf("Get(%q) missing session returned user=%q", args.Id, gotUser)
	}
	return nil
}

func (sessionModelSpec) ModelTouch(m *sessionModel, args SessionStoreTouchArgs, gotErr error) error {
	rec, ok := m.Records[args.Id]
	if !ok {
		if !errors.Is(gotErr, ErrSessionNotFound) {
			return fmt.Errorf("Touch(%q) on missing session got err=%v, want ErrSessionNotFound", args.Id, gotErr)
		}
		return nil
	}
	if gotErr != nil {
		return fmt.Errorf("Touch(%q) unexpected error: %w", args.Id, gotErr)
	}
	rec.TTL = args.Ttl
	m.Records[args.Id] = rec
	return nil
}

func (sessionModelSpec) ModelRevoke(m *sessionModel, args SessionStoreRevokeArgs, gotErr error) error {
	if _, ok := m.Records[args.Id]; !ok {
		if !errors.Is(gotErr, ErrSessionNotFound) {
			return fmt.Errorf("Revoke(%q) on missing session got err=%v, want ErrSessionNotFound", args.Id, gotErr)
		}
		return nil
	}
	if gotErr != nil {
		return fmt.Errorf("Revoke(%q) unexpected error: %w", args.Id, gotErr)
	}
	delete(m.Records, args.Id)
	m.Sessions.Remove(args.Id)
	return nil
}

func newConfiguredSessionSuite() *SessionStoreSuiteBuilder[sessionModel] {
	return NewSessionStoreSuite(sessionModelSpec{}).
		MaxSteps(25).
		WeightCreate(3).
		WeightGet(2).
		WeightTouch(2).
		WeightRevoke(1).
		WithCreateArgs(func(sessionModel) homun.Gen[SessionStoreCreateArgs] {
			gens := DefaultSessionStoreCreateArgsGens()
			gens.User = gen.OneOf("alice", "bob", "carol")
			return gens.Gen()
		}).
		WithTouchUnboundArgs(func(_ sessionModel, gens *SessionStoreTouchArgsGens) {
			gens.Ttl = gen.Duration(time.Second, 5*time.Minute)
		})
}

// TestGeneratedSessionStoreArgsGens exercises the unconditionally generated ArgsGens helpers.
func TestGeneratedSessionStoreArgsGens(t *testing.T) {
	touchGens := DefaultSessionStoreTouchArgsGens()
	touchGens.Id = gen.OneOf[SessionID]("sess-a", "sess-b")
	touchGens.Ttl = gen.Duration(time.Second, 10*time.Second)

	homun.Check(t, func(t *homun.T) {
		args := t.Draw("touch", touchGens.Gen())
		if args.Id != "sess-a" && args.Id != "sess-b" {
			t.Fatalf("unexpected id: %q", args.Id)
		}
		if args.Ttl < time.Second || args.Ttl > 10*time.Second {
			t.Fatalf("unexpected ttl: %v", args.Ttl)
		}
	}, homun.WithChecks(30), homun.WithPropID("examples_codegen_session_argsgens"))
}

// TestGeneratedSessionStoreStateful runs sequential model-based testing with -bundle handle binding.
func TestGeneratedSessionStoreStateful(t *testing.T) {
	stateful.Run(t, newConfiguredSessionSuite().Config(), homun.WithChecks(40), homun.WithPropID("examples_codegen_session_seq"))
}

// TestGeneratedSessionStoreParallel runs concurrent linearizability verification with -bundle retry rebinding.
func TestGeneratedSessionStoreParallel(t *testing.T) {
	pCfg := newConfiguredSessionSuite().ParallelConfig(func(m sessionModel) sessionModel {
		return m.Clone()
	})
	pCfg.Workers = 3
	pCfg.MaxPrefixSteps = 3
	pCfg.MaxParallelSteps = 4
	pCfg.ParallelRetries = 4
	pCfg.EqualModel = func(a, b sessionModel) bool {
		return maps.Equal(a.Records, b.Records) && a.Sessions.Equal(b.Sessions)
	}

	stateful.RunParallel(t, pCfg, homun.WithChecks(20), homun.WithPropID("examples_codegen_session_par"))
}
