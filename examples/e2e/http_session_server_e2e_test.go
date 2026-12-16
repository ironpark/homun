package e2e_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

// ============================================================================
// End-to-End Example 2: HTTP Session & Wallet Gateway
//
// Combines ALL flagship homun capabilities on one realistic HTTP service:
//   - stateful.Bundle[SessionID] + stateful.BundleRule (dynamic session handles
//     with automatic retry handle re-binding in RunParallel)
//   - UseSyncTest: true (Go 1.27 testing/synctest virtual time driving 15-minute
//     sliding TTLs and a background time.NewTicker reaper goroutine in microseconds)
//   - stateful.IndeterminateResult (ObserveIndeterminate on 504 gateway timeouts
//     where a charge may or may not have committed before the client timed out)
//   - t.Target in AfterStep driving active funded sessions before parallel races
// ============================================================================

const sessionTTL = 15 * time.Minute

type SessionID string

type sessionRecord struct {
	Balance   int
	ExpiresAt time.Time
}

type SessionGateway struct {
	mu                    sync.Mutex
	bugUnlockedChargeRead bool
	virtualClock          bool
	clockGate             chan struct{} // buffered(1) channel semaphore: durably blocks in synctest

	nextSeq  int
	sessions map[SessionID]*sessionRecord
	mux      *http.ServeMux

	stopCtx    context.Context
	stopCancel context.CancelFunc
	reaperDone chan struct{}
}

func newSessionGateway(virtualClock, buggyCharge bool) *SessionGateway {
	ctx, cancel := context.WithCancel(context.Background())
	g := &SessionGateway{
		bugUnlockedChargeRead: buggyCharge,
		virtualClock:          virtualClock,
		clockGate:             make(chan struct{}, 1),
		sessions:              make(map[SessionID]*sessionRecord),
		stopCtx:               ctx,
		stopCancel:            cancel,
		reaperDone:            make(chan struct{}),
	}
	g.clockGate <- struct{}{}
	g.mux = http.NewServeMux()
	g.mux.HandleFunc("POST /sessions", g.handleLogin)
	g.mux.HandleFunc("POST /sessions/{id}/refresh", g.handleRefresh)
	g.mux.HandleFunc("POST /sessions/{id}/charge", g.handleCharge)
	g.mux.HandleFunc("GET /sessions/{id}", g.handleGet)
	g.mux.HandleFunc("DELETE /sessions/{id}", g.handleRevoke)

	// Background TTL expiry reaper (runs on virtual time inside synctest bubbles).
	go g.runReaper()
	return g
}

func (g *SessionGateway) Close() {
	g.stopCancel()
	<-g.reaperDone
}

func (g *SessionGateway) runReaper() {
	defer close(g.reaperDone)
	if !g.virtualClock {
		<-g.stopCtx.Done()
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-g.stopCtx.Done():
			return
		case now := <-ticker.C:
			g.mu.Lock()
			for id, rec := range g.sessions {
				if !now.Before(rec.ExpiresAt) {
					delete(g.sessions, id)
				}
			}
			g.mu.Unlock()
		}
	}
}

func (g *SessionGateway) AdvanceClock(d time.Duration) {
	if !g.virtualClock || d <= 0 {
		return
	}
	<-g.clockGate
	defer func() { g.clockGate <- struct{}{} }()
	time.Sleep(d)
}

func (g *SessionGateway) isExpiredLocked(rec *sessionRecord, now time.Time) bool {
	return g.virtualClock && !now.Before(rec.ExpiresAt)
}

func (g *SessionGateway) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Deposit int `json:"deposit"`
	}
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	g.mu.Lock()
	g.nextSeq++
	id := SessionID(fmt.Sprintf("sess-%d", g.nextSeq))
	g.sessions[id] = &sessionRecord{
		Balance:   req.Deposit,
		ExpiresAt: time.Now().Add(sessionTTL),
	}
	g.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.MarshalWrite(w, struct {
		ID SessionID `json:"id"`
	}{ID: id})
}

func (g *SessionGateway) handleRefresh(w http.ResponseWriter, r *http.Request) {
	id := SessionID(r.PathValue("id"))
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	rec, ok := g.sessions[id]
	if !ok || g.isExpiredLocked(rec, now) {
		delete(g.sessions, id)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rec.ExpiresAt = now.Add(sessionTTL)
	w.WriteHeader(http.StatusNoContent)
}

func (g *SessionGateway) handleCharge(w http.ResponseWriter, r *http.Request) {
	id := SessionID(r.PathValue("id"))
	var req struct {
		Amount int `json:"amount"`
	}
	if err := json.UnmarshalRead(r.Body, &req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if g.bugUnlockedChargeRead {
		// BUG: reads balance under lock, releases lock across simulated fraud check
		// (yielding cooperatively via runtime.Gosched()), then writes stale balance.
		g.mu.Lock()
		now := time.Now()
		rec, ok := g.sessions[id]
		if !ok || g.isExpiredLocked(rec, now) {
			delete(g.sessions, id)
			g.mu.Unlock()
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		curBal := rec.Balance
		g.mu.Unlock()

		if curBal < req.Amount {
			http.Error(w, "insufficient funds", http.StatusPaymentRequired)
			return
		}
		for range 8 {
			runtime.Gosched()
		}

		g.mu.Lock()
		if rec2, stillOK := g.sessions[id]; stillOK {
			rec2.Balance = curBal - req.Amount
			curBal = rec2.Balance
		}
		g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, struct {
			Balance int `json:"balance"`
		}{Balance: curBal})
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	rec, ok := g.sessions[id]
	if !ok || g.isExpiredLocked(rec, now) {
		delete(g.sessions, id)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if rec.Balance < req.Amount {
		http.Error(w, "insufficient funds", http.StatusPaymentRequired)
		return
	}
	rec.Balance -= req.Amount
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, struct {
		Balance int `json:"balance"`
	}{Balance: rec.Balance})
}

func (g *SessionGateway) handleGet(w http.ResponseWriter, r *http.Request) {
	id := SessionID(r.PathValue("id"))
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	rec, ok := g.sessions[id]
	if !ok || g.isExpiredLocked(rec, now) {
		delete(g.sessions, id)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, struct {
		Balance int `json:"balance"`
	}{Balance: rec.Balance})
}

func (g *SessionGateway) handleRevoke(w http.ResponseWriter, r *http.Request) {
	id := SessionID(r.PathValue("id"))
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	rec, ok := g.sessions[id]
	if !ok || g.isExpiredLocked(rec, now) {
		delete(g.sessions, id)
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	delete(g.sessions, id)
	w.WriteHeader(http.StatusNoContent)
}

func (g *SessionGateway) SnapshotLiveBalances() map[SessionID]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	snap := make(map[SessionID]int, len(g.sessions))
	for id, rec := range g.sessions {
		if !g.isExpiredLocked(rec, now) {
			snap[id] = rec.Balance
		}
	}
	return snap
}

// In-process HTTP client helpers (zero OS sockets -> 100% synctest bubble compatible).
func (g *SessionGateway) doJSON(method, path string, reqBody any, respBody any) int {
	var body bytes.Buffer
	if reqBody != nil {
		_ = json.MarshalWrite(&body, reqBody)
	}
	req := httptest.NewRequest(method, path, &body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	g.mux.ServeHTTP(rec, req)
	if respBody != nil && rec.Code >= 200 && rec.Code < 300 && rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), respBody)
	}
	return rec.Code
}

type gatewayChargeRes struct {
	Status   int
	Balance  int
	TimedOut bool
}

// Implementing stateful.IndeterminateResult lets BundleRule automatically emit
// ObserveIndeterminate when a client gateway timeout (504) occurs.
func (r gatewayChargeRes) IsIndeterminate() bool { return r.TimedOut }

type modelSession struct {
	Balance   int
	ExpiresAt time.Duration // offset from bubble start
}

type gatewayModel struct {
	Sessions     stateful.Bundle[SessionID]
	Live         map[SessionID]modelSession
	NowOffset    time.Duration
	VirtualClock bool
	TotalCharged int
}

func newGatewayModel(virtualClock bool) gatewayModel {
	return gatewayModel{
		Live:         make(map[SessionID]modelSession),
		VirtualClock: virtualClock,
	}
}

func cloneGatewayModel(m gatewayModel) gatewayModel {
	return gatewayModel{
		Sessions:     m.Sessions.Clone(),
		Live:         maps.Clone(m.Live),
		NowOffset:    m.NowOffset,
		VirtualClock: m.VirtualClock,
		TotalCharged: m.TotalCharged,
	}
}

func equalGatewayModel(a, b gatewayModel) bool {
	return a.VirtualClock == b.VirtualClock &&
		a.NowOffset == b.NowOffset &&
		a.TotalCharged == b.TotalCharged &&
		a.Sessions.Equal(b.Sessions) &&
		maps.Equal(a.Live, b.Live)
}

func hashGatewayModel(m gatewayModel) uint64 {
	h := fnv.New64a()
	var buf [16]byte
	binary.LittleEndian.PutUint64(buf[0:8], uint64(m.NowOffset))
	binary.LittleEndian.PutUint64(buf[8:16], uint64(m.TotalCharged))
	_, _ = h.Write(buf[:])
	for _, id := range slices.Sorted(maps.Keys(m.Live)) {
		s := m.Live[id]
		_, _ = fmt.Fprintf(h, "%s:%d:%d;", id, s.Balance, s.ExpiresAt)
	}
	return h.Sum64()
}

func (m *gatewayModel) liveSession(id SessionID) (modelSession, bool) {
	s, ok := m.Live[id]
	if !ok {
		return modelSession{}, false
	}
	if m.VirtualClock && m.NowOffset >= s.ExpiresAt {
		delete(m.Live, id)
		return modelSession{}, false
	}
	return s, true
}

func (m *gatewayModel) sweepExpired() {
	if !m.VirtualClock {
		return
	}
	for id, s := range m.Live {
		if m.NowOffset >= s.ExpiresAt {
			delete(m.Live, id)
		}
	}
}

func buildSessionGatewayParallelConfig(virtualClock, buggyCharge bool) stateful.ParallelConfig[*SessionGateway, gatewayModel] {
	type chargeArgs struct {
		Amount          int
		SimulateTimeout bool
		DropBeforeApply bool
	}
	chargeArgsGen := homun.Custom(func(s *homun.Source) chargeArgs {
		return chargeArgs{
			Amount:          s.Draw(gen.IntRange(1, 15)),
			SimulateTimeout: s.Draw(gen.Weighted(gen.Weight(4, gen.Const(false)), gen.Weight(1, gen.Const(true)))),
			DropBeforeApply: s.Draw(gen.Bool()),
		}
	})

	type getRes struct {
		Status  int
		Balance int
	}

	actions := []stateful.ActionSpec[*SessionGateway, gatewayModel]{
		stateful.StaticRule("Login", 4, gen.IntRange(10, 40),
			func(g *SessionGateway, deposit int) SessionID {
				var resp struct {
					ID SessionID `json:"id"`
				}
				code := g.doJSON(http.MethodPost, "/sessions", struct {
					Deposit int `json:"deposit"`
				}{Deposit: deposit}, &resp)
				if code != http.StatusCreated {
					return ""
				}
				return resp.ID
			},
			func(m *gatewayModel, deposit int, id SessionID) error {
				if id == "" {
					return errors.New("Login failed to allocate session ID")
				}
				m.Sessions.Add(id)
				m.Live[id] = modelSession{
					Balance:   deposit,
					ExpiresAt: m.NowOffset + sessionTTL,
				}
				return nil
			},
		),
		stateful.BundleRule("Refresh", 2,
			func(m gatewayModel) stateful.Bundle[SessionID] { return m.Sessions },
			nil,
			func(g *SessionGateway, id SessionID, _ struct{}) int {
				return g.doJSON(http.MethodPost, "/sessions/"+string(id)+"/refresh", nil, nil)
			},
			func(m *gatewayModel, id SessionID, _ struct{}, status int) error {
				s, ok := m.liveSession(id)
				if !ok {
					if status != http.StatusUnauthorized {
						return fmt.Errorf("refresh expired/revoked %s: status=%d want 401", id, status)
					}
					return nil
				}
				if status != http.StatusNoContent {
					return fmt.Errorf("refresh live %s: status=%d want 204", id, status)
				}
				s.ExpiresAt = m.NowOffset + sessionTTL
				m.Live[id] = s
				return nil
			},
		),
		stateful.BundleRule("Charge", 5,
			func(m gatewayModel) stateful.Bundle[SessionID] { return m.Sessions },
			func(_ SessionID, _ gatewayModel) homun.Gen[chargeArgs] { return chargeArgsGen },
			func(g *SessionGateway, id SessionID, a chargeArgs) gatewayChargeRes {
				if a.SimulateTimeout {
					// Simulated 504 gateway timeout: request may have been dropped before reaching
					// the server OR committed right before the client timed out.
					if !a.DropBeforeApply {
						var resp struct {
							Balance int `json:"balance"`
						}
						_ = g.doJSON(http.MethodPost, "/sessions/"+string(id)+"/charge", struct {
							Amount int `json:"amount"`
						}{Amount: a.Amount}, &resp)
					}
					return gatewayChargeRes{Status: http.StatusGatewayTimeout, TimedOut: true}
				}
				var resp struct {
					Balance int `json:"balance"`
				}
				code := g.doJSON(http.MethodPost, "/sessions/"+string(id)+"/charge", struct {
					Amount int `json:"amount"`
				}{Amount: a.Amount}, &resp)
				return gatewayChargeRes{Status: code, Balance: resp.Balance}
			},
			func(m *gatewayModel, id SessionID, a chargeArgs, got gatewayChargeRes) error {
				s, ok := m.liveSession(id)
				if got.TimedOut {
					// Indeterminate branch: if the timed-out request took effect, apply it if valid.
					if ok && s.Balance >= a.Amount {
						s.Balance -= a.Amount
						m.Live[id] = s
						m.TotalCharged += a.Amount
					}
					return nil
				}
				if !ok {
					if got.Status != http.StatusUnauthorized {
						return fmt.Errorf("charge dead %s: status=%d want 401", id, got.Status)
					}
					return nil
				}
				if s.Balance < a.Amount {
					if got.Status != http.StatusPaymentRequired {
						return fmt.Errorf("charge %s overdrawn (%d < %d): status=%d want 402", id, s.Balance, a.Amount, got.Status)
					}
					return nil
				}
				if got.Status != http.StatusOK {
					return fmt.Errorf("charge %s: status=%d want 200", id, got.Status)
				}
				s.Balance -= a.Amount
				m.Live[id] = s
				m.TotalCharged += a.Amount
				if got.Balance != s.Balance {
					return fmt.Errorf("charge %s balance=%d want %d", id, got.Balance, s.Balance)
				}
				return nil
			},
		),
		stateful.BundleRule("GetSession", 2,
			func(m gatewayModel) stateful.Bundle[SessionID] { return m.Sessions },
			nil,
			func(g *SessionGateway, id SessionID, _ struct{}) getRes {
				var resp struct {
					Balance int `json:"balance"`
				}
				code := g.doJSON(http.MethodGet, "/sessions/"+string(id), nil, &resp)
				return getRes{Status: code, Balance: resp.Balance}
			},
			func(m *gatewayModel, id SessionID, _ struct{}, got getRes) error {
				s, ok := m.liveSession(id)
				if !ok {
					if got.Status != http.StatusUnauthorized {
						return fmt.Errorf("get dead %s: status=%d want 401", id, got.Status)
					}
					return nil
				}
				if got.Status != http.StatusOK || got.Balance != s.Balance {
					return fmt.Errorf("get %s=(%d,%d) want (200,%d)", id, got.Status, got.Balance, s.Balance)
				}
				return nil
			},
		),
		stateful.BundleRule("Revoke", 2,
			func(m gatewayModel) stateful.Bundle[SessionID] { return m.Sessions },
			nil,
			func(g *SessionGateway, id SessionID, _ struct{}) int {
				return g.doJSON(http.MethodDelete, "/sessions/"+string(id), nil, nil)
			},
			func(m *gatewayModel, id SessionID, _ struct{}, status int) error {
				_, ok := m.liveSession(id)
				if !ok {
					if status != http.StatusNotFound {
						return fmt.Errorf("revoke dead %s: status=%d want 404", id, status)
					}
					return nil
				}
				if status != http.StatusNoContent {
					return fmt.Errorf("revoke live %s: status=%d want 204", id, status)
				}
				delete(m.Live, id)
				m.Sessions.Remove(id)
				return nil
			},
		),
	}

	if virtualClock {
		actions = append(actions, stateful.StaticRule("AdvanceClock", 2, gen.OneOf(5*time.Minute, 10*time.Minute, 16*time.Minute),
			func(g *SessionGateway, d time.Duration) struct{} {
				g.AdvanceClock(d)
				return struct{}{}
			},
			func(m *gatewayModel, d time.Duration, _ struct{}) error {
				m.NowOffset += d
				m.sweepExpired()
				return nil
			},
		))
	}

	return stateful.ParallelConfig[*SessionGateway, gatewayModel]{
		Config: stateful.Config[*SessionGateway, gatewayModel]{
			NewSUT:   func() *SessionGateway { return newSessionGateway(virtualClock, buggyCharge) },
			CloseSUT: func(g *SessionGateway) { g.Close() },
			NewModel: func() gatewayModel { return newGatewayModel(virtualClock) },
			Actions:  actions,
			// Drive prefix exploration toward multiple active funded sessions and charge volume.
			AfterStep: func(t *homun.T, _ *SessionGateway, m gatewayModel) {
				t.Target(float64(m.Sessions.Len()*10 + m.TotalCharged))
			},
		},
		Workers:          3,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 3,
		ParallelRetries:  4,
		CloneModel:       cloneGatewayModel,
		EqualModel:       equalGatewayModel,
		HashModel:        hashGatewayModel,
		UseSyncTest:      virtualClock,
		FinalSnapshot: func(g *SessionGateway) func(gatewayModel) error {
			snap := g.SnapshotLiveBalances()
			return func(finalM gatewayModel) error {
				m := cloneGatewayModel(finalM)
				m.sweepExpired()
				want := make(map[SessionID]int, len(m.Live))
				for id, s := range m.Live {
					want[id] = s.Balance
				}
				if !maps.Equal(snap, want) {
					return fmt.Errorf("quiescent live balances=%v != model=%v", snap, want)
				}
				return nil
			}
		},
	}
}

func TestE2EHTTPSessionGateway_LinearizableWithSyncTest(t *testing.T) {
	start := time.Now()
	cfg := buildSessionGatewayParallelConfig(true, false)
	stateful.RunParallel(t, cfg, homun.WithChecks(35), homun.WithSeed(19))
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("synctest virtual-time HTTP gateway took too long: %v", elapsed)
	}
}

func TestE2EHTTPSessionGateway_CatchesConcurrentDoubleSpend(t *testing.T) {
	cfg := buildSessionGatewayParallelConfig(false, true)
	cfg.MaxPrefixSteps = 4
	cfg.MaxParallelSteps = 4
	cfg.ParallelRetries = 12
	res := homun.Run("e2e_http_double_spend", stateful.ParallelProperty(cfg),
		homun.WithChecks(100), homun.WithSeed(7), homun.WithMaxShrinks(250))
	if res.Passed {
		t.Fatal("expected homun to catch concurrent double-spend race on SessionGateway")
	}
	if res.Replay == "" {
		t.Fatal("expected non-empty replay token for shrunk concurrency failure")
	}
}
