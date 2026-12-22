package oracle_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/oracle"
)

type helperReq struct {
	Op      string `json:"op"`
	X       int    `json:"x"`
	Payload string `json:"payload,omitempty"`
}

type helperResp struct {
	Result int    `json:"result"`
	Echo   string `json:"echo,omitempty"`
	Err    string `json:"err,omitempty"`
}

// TestHelperProcess serves as the portable JSONL child subprocess for oracle tests.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("HOMUN_ORACLE_HELPER") != "1" {
		return
	}
	if ready := os.Getenv("HOMUN_ORACLE_READY"); ready != "" {
		if os.Getenv("HOMUN_ORACLE_READY_HANG") == "1" {
			time.Sleep(30 * time.Second)
			os.Exit(0)
		}
		fmt.Fprintln(os.Stdout, "booting...")
		fmt.Fprintln(os.Stdout, ready)
	}

	br := bufio.NewReaderSize(os.Stdin, 2*1024*1024)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			os.Exit(0)
		}
		var req helperReq
		if uErr := json.Unmarshal(line, &req); uErr != nil {
			fmt.Fprintln(os.Stderr, "bad json:", uErr)
			os.Exit(2)
		}
		switch req.Op {
		case "double":
			if req.X < 0 {
				_ = json.NewEncoder(os.Stdout).Encode(helperResp{Err: "negative"})
				continue
			}
			_ = json.NewEncoder(os.Stdout).Encode(helperResp{Result: req.X * 2, Echo: req.Payload})
		case "crash":
			fmt.Fprintln(os.Stderr, "fatal traceback: simulated oracle crash")
			os.Exit(42)
		case "hang":
			fmt.Fprintln(os.Stderr, "hanging forever...")
			time.Sleep(30 * time.Second)
		case "bad_json":
			fmt.Fprintln(os.Stdout, "{not valid json")
		case "huge_line":
			fmt.Fprintln(os.Stdout, strings.Repeat("A", 128*1024))
		case "crash_on_ge_10":
			if req.X >= 10 {
				fmt.Fprintln(os.Stderr, "panic: x >= 10")
				os.Exit(7)
			}
			_ = json.NewEncoder(os.Stdout).Encode(helperResp{Result: req.X})
		default:
			_ = json.NewEncoder(os.Stdout).Encode(helperResp{Result: req.X})
		}
	}
}

func helperConfig(extraEnv ...string) oracle.ProcessConfig {
	return oracle.ProcessConfig{
		Command:     os.Args[0],
		Args:        []string{"-test.run=^TestHelperProcess$"},
		Env:         append([]string{"HOMUN_ORACLE_HELPER=1"}, extraEnv...),
		CallTimeout: 2 * time.Second,
	}
}

func TestProcess_BasicReadyLineAndLargePayload(t *testing.T) {
	cfg := helperConfig("HOMUN_ORACLE_READY=ORACLE_READY_V1")
	cfg.ReadyLine = "ORACLE_READY_V1"
	cfg.StartupTimeout = 3 * time.Second

	p, err := oracle.Start[helperReq, helperResp](cfg)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = p.Close() }()

	resp, err := p.Call(helperReq{Op: "double", X: 21})
	if err != nil {
		t.Fatalf("Call failed: %v", err)
	}
	if resp.Result != 42 {
		t.Fatalf("got %d, want 42", resp.Result)
	}

	// Verify >1 MiB payload roundtrip works cleanly without bufio.Scanner token limit errors.
	big := strings.Repeat("x", 1200*1024)
	resp, err = p.Call(helperReq{Op: "double", X: 5, Payload: big})
	if err != nil {
		t.Fatalf("large Call failed: %v", err)
	}
	if resp.Result != 10 || len(resp.Echo) != len(big) {
		t.Fatalf("large payload mismatch: result=%d len=%d", resp.Result, len(resp.Echo))
	}
}

func TestProcess_CrashAutoRestartAndStderrCapture(t *testing.T) {
	p, err := oracle.Start[helperReq, helperResp](helperConfig())
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, err = p.Call(helperReq{Op: "crash"})
	if !errors.Is(err, oracle.ErrCrash) {
		t.Fatalf("expected ErrCrash, got %v", err)
	}
	if id, ok := homun.FailureIDOf(err); !ok || id != "oracle:crash" {
		t.Fatalf("expected FailureID oracle:crash, got (%q, %v)", id, ok)
	}
	if !strings.Contains(err.Error(), "simulated oracle crash") {
		t.Fatalf("expected stderr tail in crash error, got: %v", err)
	}

	// Next Call lazily restarts the subprocess and succeeds.
	resp, err := p.Call(helperReq{Op: "double", X: 7})
	if err != nil {
		t.Fatalf("post-crash Call failed: %v", err)
	}
	if resp.Result != 14 {
		t.Fatalf("got %d, want 14", resp.Result)
	}
	if p.Restarts() != 1 {
		t.Fatalf("expected Restarts()==1, got %d", p.Restarts())
	}
}

func TestProcess_TimeoutDecodeEncodeAndCloseUnblocks(t *testing.T) {
	cfg := helperConfig()
	cfg.CallTimeout = 200 * time.Millisecond
	cfg.MaxLineBytes = 4096

	p, err := oracle.Start[helperReq, helperResp](cfg)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = p.Close() }()

	// 1. Timeout kills child and restarts lazily on next call.
	_, err = p.Call(helperReq{Op: "hang"})
	if !errors.Is(err, oracle.ErrTimeout) {
		t.Fatalf("expected ErrTimeout, got %v", err)
	}
	if id, ok := homun.FailureIDOf(err); !ok || id != "oracle:timeout" {
		t.Fatalf("expected FailureID oracle:timeout, got (%q, %v)", id, ok)
	}

	// 2. Malformed JSON returns ErrDecode without crashing the healthy worker.
	_, err = p.Call(helperReq{Op: "bad_json"})
	if !errors.Is(err, oracle.ErrDecode) {
		t.Fatalf("expected ErrDecode, got %v", err)
	}
	if id, ok := homun.FailureIDOf(err); !ok || id != "oracle:decode" {
		t.Fatalf("expected FailureID oracle:decode, got (%q, %v)", id, ok)
	}

	// 3. Exceeding MaxLineBytes returns ErrDecode and recycles the process cleanly.
	_, err = p.Call(helperReq{Op: "huge_line"})
	if !errors.Is(err, oracle.ErrDecode) {
		t.Fatalf("expected ErrDecode for oversized line, got %v", err)
	}
	resp, err := p.Call(helperReq{Op: "double", X: 9})
	if err != nil || resp.Result != 18 {
		t.Fatalf("expected healthy call after oversized line recycle, got (%+v, %v)", resp, err)
	}

	// 4. Marshal error (NaN float) returns ErrEncode without killing healthy subprocess.
	pFloat, err := oracle.Start[map[string]float64, helperResp](helperConfig())
	if err != nil {
		t.Fatalf("Start float process failed: %v", err)
	}
	defer func() { _ = pFloat.Close() }()
	_, err = pFloat.Call(map[string]float64{"v": math.NaN()})
	if !errors.Is(err, oracle.ErrEncode) {
		t.Fatalf("expected ErrEncode, got %v", err)
	}
	if id, ok := homun.FailureIDOf(err); !ok || id != "oracle:encode" {
		t.Fatalf("expected FailureID oracle:encode, got (%q, %v)", id, ok)
	}
	if pFloat.Restarts() != 0 {
		t.Fatalf("encode error should not restart healthy process, got %d restarts", pFloat.Restarts())
	}

	// 5. Concurrent Close() immediately unblocks an in-flight hanging CallContext.
	cfgLong := helperConfig()
	cfgLong.CallTimeout = 10 * time.Second
	pClose, err := oracle.Start[helperReq, helperResp](cfgLong)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, cErr := pClose.CallContext(context.Background(), helperReq{Op: "hang"})
		done <- cErr
	}()
	time.Sleep(50 * time.Millisecond)
	startClose := time.Now()
	_ = pClose.Close()
	cErr := <-done
	if time.Since(startClose) > 3*time.Second {
		t.Fatalf("Close took too long to unblock CallContext: %v", time.Since(startClose))
	}
	if !errors.Is(cErr, oracle.ErrClosed) {
		t.Fatalf("expected ErrClosed on concurrent Close, got %v", cErr)
	}
}

func TestProcess_NoAutoRestartReturnsClosedAfterFault(t *testing.T) {
	cfg := helperConfig()
	cfg.NoAutoRestart = true
	p, err := oracle.Start[helperReq, helperResp](cfg)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, err = p.Call(helperReq{Op: "crash"})
	if !errors.Is(err, oracle.ErrCrash) {
		t.Fatalf("expected ErrCrash, got %v", err)
	}
	_, err = p.Call(helperReq{Op: "double", X: 1})
	if !errors.Is(err, oracle.ErrClosed) {
		t.Fatalf("expected ErrClosed after fault with NoAutoRestart, got %v", err)
	}
	if id, ok := homun.FailureIDOf(err); !ok || id != "oracle:closed" {
		t.Fatalf("expected FailureID oracle:closed, got (%q, %v)", id, ok)
	}
}

func TestProcess_CheckDiffWithFixtureParallelAndShrinkCrash(t *testing.T) {
	// 1. Passing parallel CheckDiffWithFixture across 3 subprocess workers.
	homun.CheckDiffWithFixture(
		t,
		oracle.Fixture[helperReq, helperResp](helperConfig()),
		homun.DiffFixtureSpec[*oracle.Process[helperReq, helperResp], int, helperResp]{
			Gen: gen.IntRange(-10, 50),
			Reference: func(p *oracle.Process[helperReq, helperResp], x int) (helperResp, error) {
				return p.Call(helperReq{Op: "double", X: x})
			},
			Candidate: func(_ *oracle.Process[helperReq, helperResp], x int) (helperResp, error) {
				if x < 0 {
					return helperResp{Err: "negative"}, nil
				}
				return helperResp{Result: x * 2}, nil
			},
			Equal: func(a, b helperResp) bool { return a == b },
		},
		homun.WithChecks(30),
		homun.WithWorkers(3),
		homun.WithSeed(42),
		homun.WithNoCache(),
	)

	// 2. Oracle crash is NOT masked as diff:both_err even when Candidate returns a domain error,
	//    and auto-restart allows shrinking to isolate the exact crashing threshold (x == 10).
	res := homun.RunDiffWithFixture(
		"oracle_crash_shrink",
		oracle.RunFixture[helperReq, helperResp](helperConfig()),
		homun.DiffFixtureSpec[*oracle.Process[helperReq, helperResp], int, helperResp]{
			Gen: gen.IntRange(0, 100),
			Reference: func(p *oracle.Process[helperReq, helperResp], x int) (helperResp, error) {
				return p.Call(helperReq{Op: "crash_on_ge_10", X: x})
			},
			Candidate: func(_ *oracle.Process[helperReq, helperResp], x int) (helperResp, error) {
				return helperResp{}, errors.New("candidate domain error")
			},
			Equal: func(a, b helperResp) bool { return a == b },
		},
		homun.WithChecks(40),
		homun.WithWorkers(2),
		homun.WithSeed(7),
	)
	if res.Passed {
		t.Fatal("expected oracle crash failure")
	}
	if res.FailureSig != "id=oracle:crash" {
		t.Fatalf("expected FailureSig id=oracle:crash (must not be masked as both_err), got %q\n%s", res.FailureSig, res.FailureReport)
	}
	if !strings.Contains(res.FailureReport, "in = 10") {
		t.Fatalf("expected shrunk crashing input in = 10, got:\n%s", res.FailureReport)
	}
}
