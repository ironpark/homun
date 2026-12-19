package sim_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

func TestNetworkElapsedAndDiskClockSnapshot(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			var deliverElapsed time.Duration
			var net *sim.Network[string]
			net = sim.New(sim.Config[string]{
				Nodes: []sim.NodeID{"n0", "n1"},
				Deliver: func(env sim.Envelope[string]) {
					// Lock-free Elapsed() must be safe inside Config.Deliver callbacks.
					deliverElapsed = net.Elapsed()
				},
			})
			d := sim.NewDisk(sim.DiskConfig{
				SectorSize: 16,
				Clock:      net.Elapsed,
			})
			if err := d.WriteFile("wal.log", []byte("t0"), 0o644); err != nil {
				ht.Fatalf("WriteFile t0: %v", err)
			}
			net.Advance(50 * time.Millisecond)
			net.Send("n0", "n1", "ping")
			net.Settle()
			net.DeliverDue(10)
			if deliverElapsed != 50*time.Millisecond {
				ht.Fatalf("deliverElapsed = %s, want 50ms", deliverElapsed)
			}
			if err := d.WriteFile("wal.log", []byte("t50"), 0o644); err != nil {
				ht.Fatalf("WriteFile t50: %v", err)
			}
			snap := d.TraceSnapshot("n0")
			if !snap.HasClock || snap.Node != "n0" || len(snap.Events) < 2 {
				ht.Fatalf("unexpected DiskTraceSnapshot: %+v", snap)
			}
			if snap.Events[0].At != 0 || snap.Events[len(snap.Events)-1].At != 50*time.Millisecond {
				ht.Fatalf("unexpected disk event timestamps: first=%s last=%s", snap.Events[0].At, snap.Events[len(snap.Events)-1].At)
			}
			// FormatTrace must print +0s when Clock is configured!
			if txt := d.FormatTrace(); !strings.Contains(txt, "+0s") || !strings.Contains(txt, "+50ms") {
				ht.Fatalf("expected virtual timestamps in FormatTrace:\n%s", txt)
			}
			// Isolated crash clones intentionally clear Clock so post-bubble inspection never touches bubble time.
			cloned, _ := d.CloneAfterPowerLoss(sim.CrashPlan{})
			if cloned.TraceSnapshot("n0").HasClock {
				ht.Fatal("expected isolated CloneAfterPowerLoss to clear Clock")
			}
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())
}

func TestBundleTraceSectionsAndLateNetAttachNeverClobbers(t *testing.T) {
	if os.Getenv("HOMUN_SIM_BUNDLE_SUBPROC") == "1" {
		homun.Check(t, func(ht *homun.T) {
			homun.SyncTest(ht, func(ht *homun.T) {
				net := sim.New(sim.Config[string]{
					Nodes:   []sim.NodeID{"n0", "n1"},
					Deliver: func(sim.Envelope[string]) {},
				})
				d0 := sim.NewDisk(sim.DiskConfig{SectorSize: 16, Clock: net.Elapsed})
				d1 := sim.NewDisk(sim.DiskConfig{SectorSize: 16, Clock: net.Elapsed})
				_ = d0.WriteFile("wal.log", []byte("a"), 0o644)
				net.Advance(25 * time.Millisecond)
				net.Send("n0", "n1", "replicate")
				net.Settle()
				net.DeliverDue(10)
				_ = d1.WriteFile("wal.log", []byte("b"), 0o644)

				type kv struct{ v int }
				h := stateful.NewHistory(stateful.HistoryConfig[kv]{
					InitModel:  kv{},
					CloneModel: func(m kv) kv { return m },
					Now:        net.Elapsed,
				})
				h.Record(0, stateful.Observe("Put(1)", func(m *kv) error { m.v = 1; return nil }))
				h.Record(1, stateful.Observe("Get()->0", func(m *kv) error {
					if m.v != 0 {
						return os.ErrInvalid
					}
					return nil
				}))

				// Register disks and history first, then call net.AttachTrace AFTER h.AttachTrace
				// (and also verify h.Check failure preserves all sections and linearize HTML priority).
				d1.AttachTrace(ht, "n1")
				d0.AttachTrace(ht, "n0")
				h.AttachTrace(ht, "Bundle Test")
				net.AttachTrace(ht, "Bundle Test")
				h.Check(ht, nil)
			})
		}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache(), homun.WithPropID("sim_bundle_subproc"))
		return
	}

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "bundle.json")
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestBundleTraceSectionsAndLateNetAttachNeverClobbers$")
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOMUN_") || strings.HasPrefix(kv, "CI=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		"HOMUN_SIM_BUNDLE_SUBPROC=1",
		"HOMUN_TRACE_JSON="+jsonPath,
		"HOMUN_HTML_TIMELINE="+dir,
		"CI=true",
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected subprocess failure, got pass:\n%s", string(out))
	}

	raw, rerr := os.ReadFile(jsonPath)
	if rerr != nil {
		t.Fatalf("read bundle.json: %v\noutput:\n%s", rerr, string(out))
	}
	var bundle struct {
		SchemaVersion int             `json:"schema_version"`
		Kind          string          `json:"kind"`
		ReplayToken   string          `json:"replay_token"`
		Failure       string          `json:"failure"`
		DST           json.RawMessage `json:"dst"`
		Linearize     json.RawMessage `json:"linearize"`
		Disks         []struct {
			Node     string `json:"node"`
			HasClock bool   `json:"has_clock"`
		} `json:"disks"`
	}
	if err := json.Unmarshal(raw, &bundle); err != nil {
		t.Fatalf("unmarshal bundle.json: %v\n%s", err, string(raw))
	}
	if bundle.SchemaVersion != 1 || bundle.Kind != "bundle" || !strings.HasPrefix(bundle.ReplayToken, "v1:") {
		t.Fatalf("unexpected bundle header: %+v", bundle)
	}
	if len(bundle.DST) == 0 || len(bundle.Linearize) == 0 {
		t.Fatalf("expected both dst and linearize sections in bundle:\n%s", string(raw))
	}
	if len(bundle.Disks) != 2 || bundle.Disks[0].Node != "n0" || bundle.Disks[1].Node != "n1" || !bundle.Disks[0].HasClock {
		t.Fatalf("expected sorted disks [n0, n1] with clock, got %+v", bundle.Disks)
	}
	if !strings.Contains(string(bundle.Linearize), `"clock": "virtual"`) {
		t.Fatalf("expected virtual clock metadata in linearize section:\n%s", string(bundle.Linearize))
	}
	// Verify linearize HTML timeline (priority 20) won over dst HTML (priority 10).
	htmlFiles, _ := filepath.Glob(filepath.Join(dir, "*.html"))
	if len(htmlFiles) != 1 {
		t.Fatalf("expected 1 HTML timeline file, got %v", htmlFiles)
	}
	htmlRaw, _ := os.ReadFile(htmlFiles[0])
	if !strings.Contains(string(htmlRaw), "Non-Linearizable") {
		t.Fatalf("expected linearize HTML timeline to take priority over dst HTML")
	}
}

func TestTraceLocations(t *testing.T) {
	for _, setting := range []string{"0", "false", "1"} {
		t.Run(setting, func(t *testing.T) {
			t.Setenv("HOMUN_TRACE_JSON", setting)
			check := func(t *testing.T, got string, line int) {
				t.Helper()
				want := ""
				if setting == "1" {
					want = fmt.Sprintf("sim/bundle_trace_test.go:%d", line)
				}
				if got != want {
					t.Fatalf("location %q, want %q", got, want)
				}
			}
			synctest.Test(t, func(t *testing.T) {
				net := sim.New(sim.Config[string]{Nodes: []sim.NodeID{"a", "b"}, Deliver: func(sim.Envelope[string]) {}})
				_, _, line, _ := runtime.Caller(0)
				net.Send("a", "b", "ok")
				net.Settle()
				net.Cut("a", "b")
				net.Send("a", "b", "drop")
				net.Settle()
				events := net.Trace()
				if len(events) != 3 {
					t.Fatalf("events: %v", events)
				}
				check(t, events[0].Location, line+1)
				check(t, events[1].Location, line+3)
				check(t, events[2].Location, line+4)
			})
			d := sim.NewDisk(sim.DiskConfig{})
			_, _, line, _ := runtime.Caller(0)
			err := d.WriteFile("wal", []byte("ok"), 0644)
			if err != nil {
				t.Fatal(err)
			}
			check(t, d.TraceSnapshot("n").Events[0].Location, line+1)
			h := stateful.NewHistory(stateful.HistoryConfig[int]{CloneModel: func(m int) int { return m }})
			_, _, line, _ = runtime.Caller(0)
			id := h.Call(0, "read", nil)
			h.Return(id, stateful.Observe[int]("ok", nil))
			h.Record(0, stateful.Observe[int]("read", nil))
			data, err := h.MarshalTraceJSON("history", "", "")
			if err != nil {
				t.Fatal(err)
			}
			var trace struct{ Operations []struct{ Location string } }
			if err := json.Unmarshal(data, &trace); err != nil {
				t.Fatal(err)
			}
			check(t, trace.Operations[0].Location, line+1)
			check(t, trace.Operations[1].Location, line+3)
		})
	}
}
