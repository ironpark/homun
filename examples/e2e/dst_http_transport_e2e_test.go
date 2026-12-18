package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

// ledgerDisk is a minimal stdlib-shaped storage interface so the HTTP service has zero sim imports.
type ledgerDisk interface {
	OpenFile(name string, flag int, perm os.FileMode) (*sim.File, error)
	Rename(oldpath, newpath string) error
	SyncDir(dir string) error
}

// httpLedgerService is a production-style net/http wallet service backed by a durable snapshot file.
// When buggyNoIdempotency is true, the service omits Idempotency-Key deduplication, exposing a
// classic HTTP retry double-debit bug when a response is dropped/delayed past the client timeout.
type httpLedgerService struct {
	mu                 sync.Mutex
	disk               ledgerDisk
	balance            int
	appliedKeys        map[string]int // idempotencyKey -> resulting balance
	buggyNoIdempotency bool
}

type ledgerSnapshot struct {
	Balance     int            `json:"balance"`
	AppliedKeys map[string]int `json:"applied_keys"`
}

func openHTTPLedgerService(disk ledgerDisk, initBalance int, buggyNoIdempotency bool) (*httpLedgerService, error) {
	svc := &httpLedgerService{
		disk:               disk,
		balance:            initBalance,
		appliedKeys:        make(map[string]int),
		buggyNoIdempotency: buggyNoIdempotency,
	}
	f, err := disk.OpenFile("ledger.json", os.O_RDONLY, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return svc, nil
		}
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return svc, nil
	}
	var snap ledgerSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, err
	}
	svc.balance = snap.Balance
	if snap.AppliedKeys != nil {
		svc.appliedKeys = snap.AppliedKeys
	}
	return svc, nil
}

func (s *httpLedgerService) persistLocked() error {
	raw, err := json.Marshal(ledgerSnapshot{
		Balance:     s.balance,
		AppliedKeys: s.appliedKeys,
	})
	if err != nil {
		return err
	}
	f, err := s.disk.OpenFile("ledger.tmp", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := s.disk.Rename("ledger.tmp", "ledger.json"); err != nil {
		return err
	}
	return s.disk.SyncDir(".")
}

func (s *httpLedgerService) Handler(handlerWG *sync.WaitGroup) http.Handler {
	mux := http.NewServeMux()
	wrap := func(fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			handlerWG.Add(1)
			defer handlerWG.Done()
			fn(w, r)
		}
	}
	mux.HandleFunc("/debit", wrap(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		key := r.Header.Get("Idempotency-Key")
		amtStr := r.URL.Query().Get("amount")
		amt, err := strconv.Atoi(amtStr)
		if err != nil || amt <= 0 {
			http.Error(w, "invalid amount", http.StatusBadRequest)
			return
		}

		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.buggyNoIdempotency && key != "" {
			if bal, ok := s.appliedKeys[key]; ok {
				_, _ = fmt.Fprintf(w, "%d", bal)
				return
			}
		}
		if s.balance < amt {
			http.Error(w, "insufficient funds", http.StatusConflict)
			return
		}
		s.balance -= amt
		if key != "" {
			s.appliedKeys[key] = s.balance
		}
		if err := s.persistLocked(); err != nil {
			http.Error(w, "storage error", http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, "%d", s.balance)
	}))
	mux.HandleFunc("/balance", wrap(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		bal := s.balance
		s.mu.Unlock()
		_, _ = fmt.Fprintf(w, "%d", bal)
	}))
	return mux
}

type ledgerModel struct {
	balance int
	applied map[string]int
}

func cloneLedgerModel(m ledgerModel) ledgerModel {
	cp := make(map[string]int, len(m.applied))
	for k, v := range m.applied {
		cp[k] = v
	}
	return ledgerModel{balance: m.balance, applied: cp}
}

func equalLedgerModel(a, b ledgerModel) bool {
	if a.balance != b.balance || len(a.applied) != len(b.applied) {
		return false
	}
	for k, v := range a.applied {
		if b.applied[k] != v {
			return false
		}
	}
	return true
}

type httpDebitResult struct {
	status  int
	balance int
	err     error
}

type httpTransportHarness struct {
	tr                 *sim.Transport
	disk               *sim.Disk
	history            *stateful.History[ledgerModel]
	buggyNoIdempotency bool

	srvMu     sync.Mutex
	srv       *http.Server
	ln        *sim.Listener
	srvWG     sync.WaitGroup
	handlerWG sync.WaitGroup
	httpTr    *http.Transport
	client    *http.Client
	reqWG     sync.WaitGroup
	reqMu     sync.Mutex
	inFlight  map[string]chan httpDebitResult
	opIDs     map[string]stateful.OpID
	amounts   map[string]int
	lastKey   string
	nextSeq   int
	reqOrd    int
	retries   int
	timeouts  int
	commits   int
}

func newHTTPTransportHarness(buggyNoIdempotency bool) *httpTransportHarness {
	h := &httpTransportHarness{
		disk:               sim.NewDisk(sim.DiskConfig{SectorSize: 32}),
		buggyNoIdempotency: buggyNoIdempotency,
		inFlight:           make(map[string]chan httpDebitResult),
		opIDs:              make(map[string]stateful.OpID),
		amounts:            make(map[string]int),
	}
	h.tr = sim.NewTransport(sim.TransportConfig{
		Nodes:          []sim.NodeID{"client", "api"},
		MaxSegmentSize: 64,
		OnCrash: func(id sim.NodeID) {
			if id == "api" {
				h.stopServer()
				h.disk.PowerLoss(sim.CrashPlan{})
			}
		},
		OnRestart: func(id sim.NodeID) {
			if id == "api" {
				h.startServer()
			}
		},
	})
	h.history = stateful.NewHistory(stateful.HistoryConfig[ledgerModel]{
		InitModel:  ledgerModel{balance: 100, applied: make(map[string]int)},
		CloneModel: cloneLedgerModel,
		EqualModel: equalLedgerModel,
		Now:        h.tr.Network().Elapsed,
	})
	h.httpTr = &http.Transport{
		DialContext:       h.tr.Dialer("client"),
		DisableKeepAlives: true,
	}
	h.client = &http.Client{
		Transport: h.httpTr,
	}
	h.startServer()
	return h
}

func (h *httpTransportHarness) startServer() {
	svc, err := openHTTPLedgerService(h.disk, 100, h.buggyNoIdempotency)
	if err != nil {
		panic(err)
	}
	ln, err := h.tr.Listen("api", 80)
	if err != nil {
		panic(err)
	}
	srv := &http.Server{Handler: svc.Handler(&h.handlerWG)}
	h.srvMu.Lock()
	h.ln = ln
	h.srv = srv
	h.srvWG.Add(1)
	h.srvMu.Unlock()
	go func() {
		defer h.srvWG.Done()
		_ = srv.Serve(ln)
	}()
}

func (h *httpTransportHarness) stopServer() {
	h.srvMu.Lock()
	srv := h.srv
	ln := h.ln
	h.srv = nil
	h.ln = nil
	h.srvMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	if ln != nil {
		_ = ln.Close()
	}
	h.srvWG.Wait()
	h.handlerWG.Wait()
}

func (h *httpTransportHarness) Close() {
	h.httpTr.CloseIdleConnections()
	_ = h.tr.Close()
	h.stopServer()
	h.reqWG.Wait()
}

func (h *httpTransportHarness) startDebit(key string, amount int, isRetry bool) string {
	h.reqMu.Lock()
	if _, busy := h.inFlight[key]; busy {
		h.reqMu.Unlock()
		return "busy"
	}
	ch := make(chan httpDebitResult, 1)
	h.inFlight[key] = ch
	h.amounts[key] = amount
	h.lastKey = key
	h.reqOrd++
	// Stagger per-request timeouts slightly so concurrent requests launched at the same
	// virtual timestamp never tie on timer wakeup inside synctest.
	reqTimeout := 60*time.Millisecond + time.Duration(h.reqOrd%17)*time.Millisecond
	if isRetry {
		h.retries++
	}
	opID := h.history.Call(0, fmt.Sprintf("POST /debit?amount=%d key=%s", amount, key), func(m *ledgerModel) error {
		if _, ok := m.applied[key]; ok {
			return nil
		}
		if m.balance < amount {
			return nil
		}
		m.balance -= amount
		m.applied[key] = m.balance
		return nil
	})
	h.opIDs[key] = opID
	h.reqMu.Unlock()

	h.reqWG.Add(1)
	go func() {
		defer h.reqWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), reqTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://api:80/debit?amount=%d", amount), bytes.NewReader(nil))
		if err != nil {
			ch <- httpDebitResult{err: err}
			return
		}
		req.Header.Set("Idempotency-Key", key)
		resp, err := h.client.Do(req)
		if err != nil {
			ch <- httpDebitResult{err: err}
			return
		}
		defer resp.Body.Close()
		raw, rerr := io.ReadAll(resp.Body)
		if rerr != nil {
			ch <- httpDebitResult{status: resp.StatusCode, err: rerr}
			return
		}
		bal, _ := strconv.Atoi(string(bytes.TrimSpace(raw)))
		ch <- httpDebitResult{status: resp.StatusCode, balance: bal}
	}()
	h.tr.Network().Settle()
	return fmt.Sprintf("started %s amt=%d", key, amount)
}

func (h *httpTransportHarness) pollReplies() string {
	h.tr.Network().Settle()
	h.reqMu.Lock()
	defer h.reqMu.Unlock()
	doneCount := 0
	// Drain deterministically in sorted key order.
	keys := make([]string, 0, len(h.inFlight))
	for k := range h.inFlight {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	for _, key := range keys {
		ch := h.inFlight[key]
		select {
		case res := <-ch:
			doneCount++
			opID := h.opIDs[key]
			amt := h.amounts[key]
			delete(h.inFlight, key)
			delete(h.opIDs, key)
			delete(h.amounts, key)
			if res.err != nil {
				h.timeouts++
				// Ambiguous HTTP timeout/reset: leave the operation indeterminate in History.
				h.history.Return(opID, stateful.ObserveIndeterminate(fmt.Sprintf("err(%s)", key), func(m *ledgerModel) error {
					if _, ok := m.applied[key]; ok {
						return nil
					}
					if m.balance < amt {
						return nil
					}
					m.balance -= amt
					m.applied[key] = m.balance
					return nil
				}))
				continue
			}
			if res.status == http.StatusOK {
				h.commits++
				gotBal := res.balance
				h.history.Return(opID, stateful.Observe(fmt.Sprintf("200 bal=%d (%s)", gotBal, key), func(m *ledgerModel) error {
					if prev, ok := m.applied[key]; ok {
						if prev != gotBal {
							return fmt.Errorf("idempotent key %s returned balance %d, expected %d", key, gotBal, prev)
						}
						return nil
					}
					if m.balance < amt {
						return fmt.Errorf("committed debit %s with insufficient balance %d", key, m.balance)
					}
					m.balance -= amt
					m.applied[key] = m.balance
					if m.balance != gotBal {
						return fmt.Errorf("debit %s returned balance %d, model expects %d", key, gotBal, m.balance)
					}
					return nil
				}))
			} else {
				h.history.Return(opID, stateful.Observe[ledgerModel](fmt.Sprintf("status=%d (%s)", res.status, key), nil))
			}
		default:
		}
	}
	return fmt.Sprintf("drained %d", doneCount)
}

func buildHTTPTransportConfig(buggyNoIdempotency bool) stateful.Config[*httpTransportHarness, struct{}] {
	faultCfg := sim.FaultConfig{
		Nodes:            []sim.NodeID{"client", "api"},
		DeliverDueWeight: 6,
		DeliverBatch:     8,
		AdvanceWeight:    4,
		TickStep:         25 * time.Millisecond,
		MaxTicks:         4,
		DropLinkWeight:   2,
		CutLinkWeight:    2,
		HealLinkWeight:   3,
		HealAllWeight:    1,
		SetDelayWeight:   2,
		DelayStep:        20 * time.Millisecond,
		MaxDelayTicks:    3,
	}
	actions := []stateful.ActionSpec[*httpTransportHarness, struct{}]{
		stateful.StaticRule("http:NewDebit", 4, gen.Const(struct{}{}),
			func(h *httpTransportHarness, _ struct{}) string {
				h.nextSeq++
				key := fmt.Sprintf("k%d", h.nextSeq)
				return h.startDebit(key, 10, false)
			},
			func(_ *struct{}, _ struct{}, _ string) error { return nil },
		),
		stateful.StaticRule("http:RetryLastDebit", 4, gen.Const(struct{}{}),
			func(h *httpTransportHarness, _ struct{}) string {
				h.reqMu.Lock()
				key := h.lastKey
				h.reqMu.Unlock()
				if key == "" {
					return "no-key"
				}
				return h.startDebit(key, 10, true)
			},
			func(_ *struct{}, _ struct{}, _ string) error { return nil },
		),
		stateful.StaticRule("http:PollReplies", 5, gen.Const(struct{}{}),
			func(h *httpTransportHarness, _ struct{}) string {
				return h.pollReplies()
			},
			func(_ *struct{}, _ struct{}, _ string) error { return nil },
		),
	}
	actions = append(actions, sim.Actions[*httpTransportHarness, struct{}, sim.Segment](
		func(h *httpTransportHarness) *sim.Network[sim.Segment] { return h.tr.Network() },
		faultCfg,
	)...)

	return stateful.Config[*httpTransportHarness, struct{}]{
		MaxSteps:    36,
		UseSyncTest: true,
		NewSUT:      func() *httpTransportHarness { return newHTTPTransportHarness(buggyNoIdempotency) },
		CloseSUT:    func(h *httpTransportHarness) { h.Close() },
		NewModel:    func() struct{} { return struct{}{} },
		Actions:     actions,
		AfterStep: func(t *homun.T, h *httpTransportHarness, _ struct{}) {
			h.tr.Network().AttachTrace(t, "http-transport-dst")
			h.disk.AttachTrace(t, "api")
		},
		Final: func(t *homun.T, h *httpTransportHarness, _ struct{}) {
			// Heal, drain remaining traffic, and check full HTTP linearizability.
			netw := h.tr.Network()
			netw.HealAll()
			netw.ClearDelays()
			for range 6 {
				netw.DeliverDue(32)
				h.pollReplies()
				netw.Advance(30 * time.Millisecond)
			}
			h.pollReplies()
			t.Cover("http_committed", 20, h.commits > 0)
			t.Cover("http_retried", 15, h.retries > 0)
			h.history.Check(t, nil)
		},
	}
}

func TestE2EHTTPTransport_IdempotentServicePasses(t *testing.T) {
	stateful.Run(t, buildHTTPTransportConfig(false),
		homun.WithSeed(20261218),
		homun.WithChecks(30),
		homun.WithNoCache(),
	)
}

func TestE2EHTTPTransport_CatchesNonIdempotentDoubleDebitAndReplays(t *testing.T) {
	if tok := os.Getenv("HOMUN_E2E_HTTP_TRANSPORT_REPLAY"); tok != "" {
		homun.Replay(t, tok, stateful.Property(buildHTTPTransportConfig(true)),
			homun.WithPropID("e2e_http_transport_buggy"),
		)
		return
	}
	if os.Getenv("HOMUN_E2E_HTTP_TRANSPORT_BUGGY") == "1" {
		stateful.Run(t, buildHTTPTransportConfig(true),
			homun.WithPropID("e2e_http_transport_buggy"),
			homun.WithSeed(20261218),
			homun.WithChecks(80),
			homun.WithMaxShrinks(250),
			homun.WithNoCache(),
		)
		return
	}

	dir := t.TempDir()
	tracePath := filepath.Join(dir, "bundle.json")
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2EHTTPTransport_CatchesNonIdempotentDoubleDebitAndReplays$")
	cmd.Env = sanitizedDSTSubprocessEnv(
		"HOMUN_E2E_HTTP_TRANSPORT_BUGGY=1",
		"HOMUN_TRACE_JSON="+tracePath,
		"CI=true",
	)
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	if err == nil {
		t.Fatalf("expected non-idempotent HTTP service to fail linearizability under retry/timeout, but passed:\n%s", out)
	}

	rawJSON, rerr := os.ReadFile(tracePath)
	if rerr != nil {
		t.Fatalf("expected bundle trace at %s: %v\noutput:\n%s", tracePath, rerr, out)
	}
	var bundle struct {
		SchemaVersion int    `json:"schema_version"`
		Kind          string `json:"kind"`
		ReplayToken   string `json:"replay_token"`
		DST           *struct {
			Nodes  []string          `json:"nodes"`
			Events []json.RawMessage `json:"events"`
		} `json:"dst"`
		Linearize *struct {
			Clock   string `json:"clock"`
			Verdict string `json:"verdict"`
		} `json:"linearize"`
		Disks []struct {
			Node string `json:"node"`
		} `json:"disks"`
	}
	if uerr := json.Unmarshal(rawJSON, &bundle); uerr != nil {
		t.Fatalf("unmarshal bundle.json: %v\n%s", uerr, string(rawJSON))
	}
	if bundle.SchemaVersion != 1 || bundle.Kind != "bundle" || !strings.HasPrefix(bundle.ReplayToken, "v1:") {
		t.Fatalf("unexpected bundle header: %+v", bundle)
	}
	if bundle.DST == nil || len(bundle.DST.Events) == 0 {
		t.Fatalf("expected DST TCP events in bundle, got %+v", bundle.DST)
	}
	if bundle.Linearize == nil || bundle.Linearize.Clock != "virtual" || bundle.Linearize.Verdict != "non-linearizable" {
		t.Fatalf("expected virtual-clock non-linearizable section, got %+v", bundle.Linearize)
	}
	if len(bundle.Disks) != 1 || bundle.Disks[0].Node != "api" {
		t.Fatalf("expected api disk trace in bundle, got %+v", bundle.Disks)
	}

	tokRe := regexp.MustCompile(`v1:[0-9a-f]+:[0-9]+:[0-9a-f]+:[0-9a-f]*`)
	tok := tokRe.FindString(out)
	if tok == "" {
		t.Fatalf("expected v1: replay token in output:\n%s", out)
	}

	// Verify 3x strict Replay stability reproduces the exact failure on the buggy service...
	for run := 1; run <= 3; run++ {
		repCmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2EHTTPTransport_CatchesNonIdempotentDoubleDebitAndReplays$")
		repCmd.Env = sanitizedDSTSubprocessEnv("HOMUN_E2E_HTTP_TRANSPORT_REPLAY="+tok, "CI=true")
		if repOut, repErr := repCmd.CombinedOutput(); repErr == nil {
			t.Fatalf("strict Replay run #%d did not reproduce buggy double-debit failure:\n%s", run, string(repOut))
		}
	}

	// ...and PASSES on the fixed idempotent HTTP service!
	homun.Replay(t, tok, stateful.Property(buildHTTPTransportConfig(false)),
		homun.WithPropID("e2e_http_transport_buggy"),
	)
}
