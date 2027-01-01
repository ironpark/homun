package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/ironpark/homun/cmd/homun/internal/replaytoken"
)

const (
	maxTraceFileBytes   = 32 << 20
	maxLinearizeWorkers = 4096
)

func validateLinearizeTrace(lin *LinearizeTrace, source string) error {
	if lin.Workers < 0 || lin.Workers > maxLinearizeWorkers {
		return fmt.Errorf("invalid linearize workers %d in %s (must be 0..%d)", lin.Workers, source, maxLinearizeWorkers)
	}
	return nil
}

// TraceEvent mirrors sim.TraceEvent in homun.trace.v1 JSON files.
type TraceEvent struct {
	Location string        `json:"location,omitempty"`
	At       time.Duration `json:"At"`
	Kind     string        `json:"Kind"`
	ID       uint64        `json:"ID"`
	DupOf    uint64        `json:"DupOf"`
	From     string        `json:"From"`
	To       string        `json:"To"`
	LinkSeq  uint64        `json:"LinkSeq"`
	Detail   string        `json:"Detail"`
}

// DSTStats mirrors sim.Stats in homun.trace.v1 JSON files.
type DSTStats struct {
	Sent           int `json:"Sent"`
	Delivered      int `json:"Delivered"`
	Dropped        int `json:"Dropped"`
	DroppedCut     int `json:"DroppedCut"`
	DroppedCrashed int `json:"DroppedCrashed"`
	DroppedFull    int `json:"DroppedFull"`
	Duplicated     int `json:"Duplicated"`
	Cuts           int `json:"Cuts"`
	Heals          int `json:"Heals"`
	Crashes        int `json:"Crashes"`
	Restarts       int `json:"Restarts"`
	Advances       int `json:"Advances"`
	NoOps          int `json:"NoOps"`
}

// DSTTrace represents a sealed sim.Network trace snapshot.
type DSTTrace struct {
	Title         string       `json:"title,omitempty"`
	Failure       string       `json:"failure,omitempty"`
	ReplayToken   string       `json:"replay_token,omitempty"`
	Nodes         []string     `json:"nodes"`
	Stats         DSTStats     `json:"stats"`
	Events        []TraceEvent `json:"events"`
	OmittedEvents int          `json:"omitted_events,omitempty"`
}

// LinearizeOp represents a single concurrent operation interval.
type LinearizeOp struct {
	Location   string         `json:"location,omitempty"`
	Idx        int            `json:"idx"`
	Worker     int            `json:"worker"`
	Call       time.Duration  `json:"call"`
	Return     time.Duration  `json:"return"`
	CallAt     *time.Duration `json:"call_at,omitempty"`
	ReturnAt   *time.Duration `json:"return_at,omitempty"`
	Label      string         `json:"label"`
	Incomplete bool           `json:"incomplete,omitempty"`
}

// BlockedOp records an eligible next completed operation whose model Step failed at BestPrefix.
type BlockedOp struct {
	OpIdx int    `json:"op_idx"`
	Err   string `json:"err"`
}

// LinearizeTrace represents a stateful.RunParallel or stateful.History linearizability diagnostic snapshot.
type LinearizeTrace struct {
	Clock       string        `json:"clock,omitempty"`
	Title       string        `json:"title,omitempty"`
	Verdict     string        `json:"verdict"`
	Reason      string        `json:"reason,omitempty"`
	Failure     string        `json:"failure,omitempty"`
	ReplayToken string        `json:"replay_token,omitempty"`
	Workers     int           `json:"workers"`
	Operations  []LinearizeOp `json:"operations"`
	BestPrefix  []int         `json:"best_prefix"`
	Blocked     []BlockedOp   `json:"blocked"`
}

// DiskStats mirrors sim.DiskStats in homun.trace.v1 bundle JSON files.
type DiskStats struct {
	Reads           int   `json:"Reads"`
	Writes          int   `json:"Writes"`
	Syncs           int   `json:"Syncs"`
	DirSyncs        int   `json:"DirSyncs"`
	BytesWritten    int64 `json:"BytesWritten"`
	PowerLosses     int   `json:"PowerLosses"`
	TornWrites      int   `json:"TornWrites"`
	InjectedErrors  int   `json:"InjectedErrors"`
	Corruptions     int   `json:"Corruptions"`
	DroppedDirtyOps int   `json:"DroppedDirtyOps"`
	NoOps           int   `json:"NoOps"`
}

// DiskEvent mirrors sim.DiskTraceEvent in homun.trace.v1 bundle JSON files.
type DiskEvent struct {
	Location string        `json:"location,omitempty"`
	Seq      uint64        `json:"Seq"`
	Boot     uint64        `json:"Boot"`
	At       time.Duration `json:"At"`
	Kind     string        `json:"Kind"`
	Path     string        `json:"Path"`
	Detail   string        `json:"Detail"`
}

// DiskTrace mirrors sim.DiskTraceSnapshot in homun.trace.v1 bundle JSON files.
type DiskTrace struct {
	Node          string      `json:"node"`
	SectorSize    int         `json:"sector_size"`
	HasClock      bool        `json:"has_clock,omitempty"`
	Stats         DiskStats   `json:"stats"`
	Events        []DiskEvent `json:"events"`
	OmittedEvents int         `json:"omitted_events,omitempty"`
	// Propagated from enclosing bundle envelope when present.
	Title       string `json:"title,omitempty"`
	Failure     string `json:"failure,omitempty"`
	ReplayToken string `json:"replay_token,omitempty"`
}

// SchedWorkerInfo mirrors a goroutine worker snapshot in homun.trace.v1 "sched" sections.
type SchedWorkerInfo struct {
	Path      string `json:"path"`
	Priority  int    `json:"priority"`
	State     string `json:"state"`
	WaitingOn string `json:"waiting_on,omitempty"`
	Location  string `json:"location,omitempty"`
}

// SchedEvent mirrors a scheduling event in homun.trace.v1 "sched" sections.
type SchedEvent struct {
	Step       int    `json:"step"`
	Worker     string `json:"worker"`
	PrevWorker string `json:"prev_worker,omitempty"`
	Kind       string `json:"kind"`
	Preempted  bool   `json:"preempted,omitempty"`
	LockID     string `json:"lock_id,omitempty"`
	Location   string `json:"location,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

// SchedLockOrderWarning mirrors a Goodlock lock-order inversion warning in homun.trace.v1 "sched" sections.
type SchedLockOrderWarning struct {
	LockA   string `json:"lock_a"`
	LockB   string `json:"lock_b"`
	Worker1 string `json:"worker_1"`
	Site1   string `json:"site_1"`
	Worker2 string `json:"worker_2"`
	Site2   string `json:"site_2"`
}

// SchedTrace represents a sealed sched.Run deterministic concurrency schedule trace snapshot.
type SchedTrace struct {
	Title             string                  `json:"title,omitempty"`
	ReplayToken       string                  `json:"replay_token,omitempty"`
	Failure           string                  `json:"failure,omitempty"`
	Steps             int                     `json:"steps"`
	Preemptions       int                     `json:"preemptions"`
	Goroutines        int                     `json:"goroutines"`
	Deadlock          bool                    `json:"deadlock"`
	DeadlockCycle     []string                `json:"deadlock_cycle,omitempty"`
	PCTDepth          int                     `json:"pct_depth"`
	ChangeSteps       []int                   `json:"change_steps,omitempty"`
	Workers           []SchedWorkerInfo       `json:"workers,omitempty"`
	Events            []SchedEvent            `json:"events"`
	OmittedEvents     int                     `json:"omitted_events,omitempty"`
	LockOrderWarnings []SchedLockOrderWarning `json:"lock_order_warnings,omitempty"`
}

// CorpusEntry represents a parsed v1: replay token discovered in a corpus directory.
type CorpusEntry struct {
	ID         int
	Property   string
	Token      string
	PropHash   string
	Count      int
	SchemaHash string
	Path       string
}

// Document bundles all trace data rendered by `homun ui` and `homun svg`.
type Document struct {
	Language       string
	sources        map[string][]string
	sourceRoot     string
	demo           bool
	ExplorePrimary bool
	Source         string
	SourcePath     string
	DST            *DSTTrace
	Linearize      *LinearizeTrace
	Disks          []DiskTrace
	Sched          *SchedTrace
	Corpus         []CorpusEntry
	Explore        *ExploreReport
}

// TopologySnapshot captures the reconstructed network state at a given DST event index.
type TopologySnapshot struct {
	At      time.Duration
	Crashed []string
	Cuts    []string
	Delays  []string
}

// TopologyAt replays topology events up to and including eventIdx.
func TopologyAt(dst *DSTTrace, eventIdx int) TopologySnapshot {
	if dst == nil || len(dst.Events) == 0 {
		return TopologySnapshot{}
	}
	if eventIdx < 0 {
		eventIdx = 0
	}
	if eventIdx >= len(dst.Events) {
		eventIdx = len(dst.Events) - 1
	}
	crashed := make(map[string]bool)
	cuts := make(map[string]bool)
	delays := make(map[string]string)
	for i := 0; i <= eventIdx; i++ {
		ev := dst.Events[i]
		link := ev.From + "->" + ev.To
		switch ev.Kind {
		case "CRASH":
			crashed[ev.From] = true
		case "RESTART":
			delete(crashed, ev.From)
		case "CUT":
			cuts[link] = true
		case "HEAL":
			delete(cuts, link)
		case "DELAY":
			if ev.Detail == "clear" {
				clear(delays)
			} else if ev.Detail == "0s" || ev.Detail == "" {
				delete(delays, link)
			} else {
				delays[link] = ev.Detail
			}
		}
	}
	snap := TopologySnapshot{At: dst.Events[eventIdx].At}
	for n := range crashed {
		snap.Crashed = append(snap.Crashed, n)
	}
	for l := range cuts {
		snap.Cuts = append(snap.Cuts, l)
	}
	for l, d := range delays {
		snap.Delays = append(snap.Delays, l+" ("+d+")")
	}
	slices.Sort(snap.Crashed)
	slices.Sort(snap.Cuts)
	slices.Sort(snap.Delays)
	return snap
}

type rawTraceEnvelope struct {
	SchemaVersion int             `json:"schema_version"`
	Kind          string          `json:"kind"`
	Title         string          `json:"title,omitempty"`
	ReplayToken   string          `json:"replay_token,omitempty"`
	Failure       string          `json:"failure,omitempty"`
	DST           *DSTTrace       `json:"dst,omitempty"`
	Linearize     *LinearizeTrace `json:"linearize,omitempty"`
	Disks         []DiskTrace     `json:"disks,omitempty"`
	Sched         json.RawMessage `json:"sched,omitempty"`
}

// LoadFile loads a homun.trace.v1 JSON file ("dst", "linearize", "sched", or "bundle").
func LoadFile(path string) (*Document, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to follow symlink %s", path)
	}
	if !lfi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxTraceFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) > maxTraceFileBytes {
		return nil, fmt.Errorf("%s exceeds %d byte limit", path, maxTraceFileBytes)
	}
	doc, err := LoadBytes(data, filepath.Base(path))
	if err != nil {
		return nil, err
	}
	doc.SourcePath = path
	return doc, nil
}

// LoadBytes parses a homun.trace.v1 JSON payload ("dst", "linearize", "sched", or "bundle").
func LoadBytes(data []byte, source string) (*Document, error) {
	var env rawTraceEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("parse %s: %w", source, err)
	}
	if env.SchemaVersion != 0 && env.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported schema_version %d in %s (expected 0 or 1)", env.SchemaVersion, source)
	}
	doc := &Document{Source: source}
	switch env.Kind {
	case "dst", "":
		var dst DSTTrace
		if err := json.Unmarshal(data, &dst); err != nil {
			return nil, fmt.Errorf("parse dst trace %s: %w", source, err)
		}
		if dst.Title == "" {
			dst.Title = source
		}
		doc.DST = &dst
	case "linearize":
		var lin LinearizeTrace
		if err := json.Unmarshal(data, &lin); err != nil {
			return nil, fmt.Errorf("parse linearize trace %s: %w", source, err)
		}
		if err := validateLinearizeTrace(&lin, source); err != nil {
			return nil, err
		}
		if lin.Title == "" {
			lin.Title = source
		}
		doc.Linearize = &lin
	case "sched":
		var sched SchedTrace
		if err := json.Unmarshal(data, &sched); err != nil {
			return nil, fmt.Errorf("parse sched trace %s: %w", source, err)
		}
		if sched.Title == "" {
			sched.Title = source
		}
		doc.Sched = &sched
	case "bundle":
		doc.DST = env.DST
		doc.Linearize = env.Linearize
		doc.Disks = env.Disks
		if trimmed := bytes.TrimSpace(env.Sched); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var sched SchedTrace
			if err := json.Unmarshal(trimmed, &sched); err != nil {
				return nil, fmt.Errorf("parse sched trace in bundle %s: %w", source, err)
			}
			doc.Sched = &sched
		}
		fallbackTitle := env.Title
		if fallbackTitle == "" {
			fallbackTitle = source
		}
		if doc.DST != nil {
			if doc.DST.Title == "" {
				doc.DST.Title = fallbackTitle
			}
			if doc.DST.ReplayToken == "" {
				doc.DST.ReplayToken = env.ReplayToken
			}
			if doc.DST.Failure == "" {
				doc.DST.Failure = env.Failure
			}
		}
		if doc.Linearize != nil {
			if err := validateLinearizeTrace(doc.Linearize, source); err != nil {
				return nil, err
			}
			if doc.Linearize.Title == "" {
				doc.Linearize.Title = fallbackTitle
			}
			if doc.Linearize.ReplayToken == "" {
				doc.Linearize.ReplayToken = env.ReplayToken
			}
			if doc.Linearize.Failure == "" {
				doc.Linearize.Failure = env.Failure
			}
		}
		for i := range doc.Disks {
			if doc.Disks[i].Title == "" {
				doc.Disks[i].Title = fallbackTitle
			}
			if doc.Disks[i].ReplayToken == "" {
				doc.Disks[i].ReplayToken = env.ReplayToken
			}
			if doc.Disks[i].Failure == "" {
				doc.Disks[i].Failure = env.Failure
			}
		}
		if doc.Sched != nil {
			if doc.Sched.Title == "" {
				doc.Sched.Title = fallbackTitle
			}
			if doc.Sched.ReplayToken == "" {
				doc.Sched.ReplayToken = env.ReplayToken
			}
			if doc.Sched.Failure == "" {
				doc.Sched.Failure = env.Failure
			}
		}
	default:
		return nil, fmt.Errorf("unsupported trace kind %q in %s", env.Kind, source)
	}
	return doc, nil
}

// LoadCorpusDir scans dir for *.replay files containing valid v1: replay tokens.
func LoadCorpusDir(dir string) []CorpusEntry {
	if dir == "" {
		return nil
	}
	const maxCorpusBytes = 4 << 20
	var entries []CorpusEntry
	nextID := 1
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".replay" {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, maxCorpusBytes+1))
		_ = f.Close()
		if readErr != nil || len(raw) > maxCorpusBytes {
			return nil
		}
		pt := replaytoken.Parse(string(raw), replaytoken.ParseOptions{MaxChoices: 100_000})
		if pt.Status != replaytoken.StatusValid {
			return nil
		}
		prop := filepath.Base(filepath.Dir(path))
		entries = append(entries, CorpusEntry{
			ID:         nextID,
			Property:   prop,
			Token:      pt.Raw,
			PropHash:   pt.PropHashHex,
			Count:      pt.Count,
			SchemaHash: pt.SchemaHashHex,
			Path:       path,
		})
		nextID++
		return nil
	})
	return entries
}

// DemoDocument returns a realistic built-in sample showcasing homun's DST leader-lease
// split-brain counterexample, concurrent linearizability BestPrefix/Blocked failure, and corpus.
func DemoDocument() *Document {
	ms := func(v int) time.Duration { return time.Duration(v) * time.Millisecond }
	return &Document{
		Source: "Built-in Demo",
		demo:   true,
		DST: &DSTTrace{
			Title:       "Mini-Raft Leader-Lease KV — Ack-Time Lease Split-Brain",
			Failure:     "split-brain dual active read leases: n0(term=1, leaseUntil=+500ms), n1(term=2, leaseUntil=+500ms)",
			ReplayToken: "v1:9ee8f7d7:16:2b51e07be041112d:01020000010102010800010001070100",
			Nodes:       []string{"n0", "n1", "n2"},
			Stats: DSTStats{
				Sent:        11,
				Delivered:   8,
				DroppedCut:  2,
				DroppedFull: 0,
				Duplicated:  1,
				Cuts:        4,
				Heals:       2,
				Crashes:     1,
				Restarts:    1,
				Advances:    3,
			},
			Events: []TraceEvent{
				{At: ms(0), Kind: "SEND", ID: 1, From: "n0", To: "n1", LinkSeq: 1, Detail: `AppendEntries{Term:1 Round:1}`},
				{At: ms(0), Kind: "SEND", ID: 2, From: "n0", To: "n2", LinkSeq: 1, Detail: `AppendEntries{Term:1 Round:1}`},
				{At: ms(0), Kind: "DELIVER", ID: 1, From: "n0", To: "n1", LinkSeq: 1, Detail: `AppendEntries{Term:1 Round:1}`},
				{At: ms(0), Kind: "DELAY", From: "n1", To: "n0", Detail: "800ms"},
				{At: ms(0), Kind: "SEND", ID: 3, From: "n1", To: "n0", LinkSeq: 1, Detail: `AppendResp{Term:1 Round:1 Success:true}`},
				{At: ms(0), Kind: "CUT", From: "n0", To: "n1"},
				{At: ms(0), Kind: "CUT", From: "n0", To: "n2"},
				{At: ms(200), Kind: "ADVANCE", Detail: "+200ms"},
				{At: ms(200), Kind: "DROP_CUT", From: "n0", To: "n1", Detail: `AppendEntries{Term:1 Round:2}`},
				{At: ms(200), Kind: "DROP_CUT", From: "n0", To: "n2", Detail: `AppendEntries{Term:1 Round:2}`},
				{At: ms(800), Kind: "ADVANCE", Detail: "+600ms"},
				{At: ms(800), Kind: "SEND", ID: 4, From: "n1", To: "n2", LinkSeq: 1, Detail: `VoteReq{Term:2 LastLog:0}`},
				{At: ms(800), Kind: "DELIVER", ID: 4, From: "n1", To: "n2", LinkSeq: 1, Detail: `VoteReq{Term:2 LastLog:0}`},
				{At: ms(800), Kind: "DELIVER", ID: 5, From: "n2", To: "n1", LinkSeq: 1, Detail: `VoteResp{Term:2 Granted:true}`},
				{At: ms(800), Kind: "DELIVER", ID: 6, From: "n1", To: "n2", LinkSeq: 2, Detail: `AppendEntries{Term:2 Round:1 NoOp}`},
				{At: ms(800), Kind: "DELIVER", ID: 7, From: "n2", To: "n1", LinkSeq: 2, Detail: `AppendResp{Term:2 Round:1 Success:true}`},
				{At: ms(800), Kind: "HEAL", From: "n0", To: "n1"},
				{At: ms(800), Kind: "DELIVER", ID: 3, From: "n1", To: "n0", LinkSeq: 1, Detail: `AppendResp{Term:1 Round:1} -> BUG: n0 extends lease to +1300ms!`},
			},
		},
		Linearize: &LinearizeTrace{
			Title:       "HTTP Session Wallet — Concurrent Double-Spend Non-Linearizable History",
			Verdict:     "non-linearizable",
			Reason:      "no valid linearization extends best prefix [0, 1, 2, 4]; 2 eligible completed operations blocked",
			ReplayToken: "v1:4a19c0f1:14:98ab31cd004e2f11:01000201030100040100",
			Workers:     4,
			BestPrefix:  []int{0, 1, 2, 4},
			Blocked: []BlockedOp{
				{OpIdx: 5, Err: "Withdraw(s1, 80) returned 200 OK (bal=20); model expected ErrInsufficientFunds (bal=60)"},
				{OpIdx: 6, Err: "Balance(s1) returned 20; model expected 60"},
			},
			Operations: []LinearizeOp{
				{Idx: 0, Worker: 0, Call: ms(0), Return: ms(18), Label: `CreateSession("u1") -> s1`},
				{Idx: 1, Worker: 0, Call: ms(22), Return: ms(44), Label: `Deposit(s1, 100) -> bal=100`},
				{Idx: 2, Worker: 1, Call: ms(48), Return: ms(76), Label: `Withdraw(s1, 40) -> bal=60`},
				{Idx: 3, Worker: 2, Call: ms(52), Return: ms(118), Label: `Deposit(s1, 10) -> 504 timeout`, Incomplete: true},
				{Idx: 4, Worker: 3, Call: ms(60), Return: ms(86), Label: `Balance(s1) -> 60`},
				{Idx: 5, Worker: 1, Call: ms(88), Return: ms(116), Label: `Withdraw(s1, 80) -> 200 OK (bal=20)`},
				{Idx: 6, Worker: 0, Call: ms(92), Return: ms(124), Label: `Balance(s1) -> 20`},
				{Idx: 7, Worker: 3, Call: ms(126), Return: ms(146), Label: `Revoke(s1) -> ok`},
			},
		},
		Disks: []DiskTrace{
			{
				Node:        "n0",
				SectorSize:  16,
				HasClock:    true,
				Title:       "Mini-Raft Leader-Lease KV — Node n0 WAL Disk",
				ReplayToken: "v1:9ee8f7d7:16:2b51e07be041112d:01020000010102010800010001070100",
				Stats: DiskStats{
					Reads:           2,
					Writes:          3,
					Syncs:           2,
					DirSyncs:        1,
					BytesWritten:    64,
					PowerLosses:     1,
					DroppedDirtyOps: 1,
				},
				Events: []DiskEvent{
					{Seq: 1, Boot: 1, At: ms(0), Kind: "CREATE", Path: "wal.log", Detail: "ino=2"},
					{Seq: 2, Boot: 1, At: ms(0), Kind: "WRITE", Path: "wal.log", Detail: "off=0 len=24 size=24"},
					{Seq: 3, Boot: 1, At: ms(0), Kind: "SYNC", Path: "wal.log", Detail: "ino=2 size=24"},
					{Seq: 4, Boot: 1, At: ms(0), Kind: "DIRSYNC", Path: ".", Detail: "ino=1"},
					{Seq: 5, Boot: 1, At: ms(200), Kind: "WRITE", Path: "wal.log", Detail: "off=24 len=20 size=44"},
					{Seq: 6, Boot: 2, At: ms(800), Kind: "POWERLOSS", Path: ".", Detail: "drop-all-dirty (kept 0/1)"},
				},
			},
		},
		Sched: &SchedTrace{
			Title:         "Account Transfer — AB-BA Lock-Order Deadlock",
			ReplayToken:   "v1:7c31b208:11:5e12a9804c33df10:0102000300010201000201",
			Failure:       "deadlock detected: lock wait-for cycle 0.0 -> 0.1 -> 0.0 (M2 / M1)",
			Steps:         10,
			Preemptions:   2,
			Goroutines:    3,
			Deadlock:      true,
			DeadlockCycle: []string{"0.0", "0.1", "0.0"},
			PCTDepth:      2,
			ChangeSteps:   []int{4, 8},
			Workers: []SchedWorkerInfo{
				{Path: "0", Priority: 12, State: "blocked_wg", WaitingOn: "WG1", Location: "transfer_test.go:28"},
				{Path: "0.0", Priority: 4, State: "blocked_lock", WaitingOn: "M2", Location: "transfer_test.go:41"},
				{Path: "0.1", Priority: 8, State: "blocked_lock", WaitingOn: "M1", Location: "transfer_test.go:53"},
			},
			Events: []SchedEvent{
				{Step: 1, Worker: "0", Kind: "switch", Location: "transfer_test.go:18", Detail: "initial dispatch"},
				{Step: 1, Worker: "0", Kind: "spawn", Location: "transfer_test.go:20", Detail: "spawned 0.0"},
				{Step: 2, Worker: "0", Kind: "spawn", Location: "transfer_test.go:24", Detail: "spawned 0.1"},
				{Step: 3, Worker: "0", Kind: "block_wg", LockID: "WG1", Location: "transfer_test.go:28", Detail: "waiting for 2 goroutines"},
				{Step: 3, Worker: "0.0", PrevWorker: "0", Kind: "switch", Location: "transfer_test.go:35"},
				{Step: 4, Worker: "0.0", Kind: "lock_pre", LockID: "M1", Location: "transfer_test.go:37"},
				{Step: 4, Worker: "0.0", Kind: "lock", LockID: "M1", Location: "transfer_test.go:37", Detail: "acquired M1"},
				{Step: 5, Worker: "0.1", PrevWorker: "0.0", Kind: "switch", Preempted: true, Location: "transfer_test.go:47", Detail: "PCT priority drop at step 4"},
				{Step: 6, Worker: "0.1", Kind: "lock_pre", LockID: "M2", Location: "transfer_test.go:49"},
				{Step: 6, Worker: "0.1", Kind: "lock", LockID: "M2", Location: "transfer_test.go:49", Detail: "acquired M2"},
				{Step: 7, Worker: "0.1", Kind: "lock_pre", LockID: "M1", Location: "transfer_test.go:53"},
				{Step: 7, Worker: "0.1", Kind: "block_lock", LockID: "M1", Location: "transfer_test.go:53", Detail: "waiting on M1 held by 0.0"},
				{Step: 8, Worker: "0.0", PrevWorker: "0.1", Kind: "switch", Location: "transfer_test.go:41"},
				{Step: 9, Worker: "0.0", Kind: "lock_pre", LockID: "M2", Location: "transfer_test.go:41"},
				{Step: 9, Worker: "0.0", Kind: "block_lock", LockID: "M2", Location: "transfer_test.go:41", Detail: "waiting on M2 held by 0.1"},
				{Step: 10, Worker: "0.0", Kind: "deadlock", LockID: "M2", Location: "transfer_test.go:41", Detail: "lock wait-for cycle: 0.0 -> 0.1 -> 0.0"},
			},
			LockOrderWarnings: []SchedLockOrderWarning{
				{
					LockA:   "M1",
					LockB:   "M2",
					Worker1: "0.0",
					Site1:   "transfer_test.go:37 -> transfer_test.go:41",
					Worker2: "0.1",
					Site2:   "transfer_test.go:49 -> transfer_test.go:53",
				},
			},
		},
		Corpus: []CorpusEntry{
			{
				ID:         1,
				Property:   "e2e_dst_leader_lease_buggy",
				Token:      "v1:9ee8f7d7:16:2b51e07be041112d:01020000010102010800010001070100",
				PropHash:   "9ee8f7d7",
				Count:      16,
				SchemaHash: "2b51e07be041112d",
				Path:       "testdata/homun/e2e_dst_leader_lease_buggy/split_brain.replay",
			},
			{
				ID:         2,
				Property:   "e2e_http_wallet_double_spend",
				Token:      "v1:4a19c0f1:14:98ab31cd004e2f11:01000201030100040100",
				PropHash:   "4a19c0f1",
				Count:      14,
				SchemaHash: "98ab31cd004e2f11",
				Path:       "testdata/homun/e2e_http_wallet_double_spend/double_spend.replay",
			},
			{
				ID:         3,
				Property:   "e2e_wal_unfsynced_checkpoint",
				Token:      "v1:c208aa19:9:77df0911e3ba0012:010001020001",
				PropHash:   "c208aa19",
				Count:      9,
				SchemaHash: "77df0911e3ba0012",
				Path:       "testdata/homun/e2e_wal_unfsynced_checkpoint/crash_loss.replay",
			},
		},
		Explore: DemoExploreReport(),
	}
}
