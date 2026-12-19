package stateful

import (
	"fmt"
	"runtime/debug"
	"strings"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/linearize"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/valfmt"
)

func safeErrString(err error) (out string) {
	if err == nil {
		return "<nil>"
	}
	defer func() {
		if r := recover(); r != nil {
			out = fmt.Sprintf("<panic in %T.Error(): %s>", err, valfmt.Format(r))
		}
	}()
	return err.Error()
}

func logSecondaryTeardown[M any](t *homun.T, res *parallelAttempt[M]) {
	if res.closePanic != nil {
		t.Logf("stateful parallel CloseSUT panic during teardown: %v", res.closePanic)
	}
	if res.closeGoexit {
		t.Logf("stateful parallel CloseSUT exited via runtime.Goexit during teardown")
	}
	if res.closeBlocked {
		t.Logf("stateful parallel CloseSUT blocked past grace timeout during teardown")
	}
	if res.closeErr != nil {
		t.Logf("stateful parallel CloseSUTErr failed during teardown: %s", safeErrString(res.closeErr))
	}
	if res.cleanupPanic != nil {
		t.Logf("stateful parallel t.Cleanup panic during teardown: %v", res.cleanupPanic)
	}
	if len(res.cleanupErrs) > 1 {
		t.Logf("stateful parallel additional t.Cleanup panics during teardown: %v", res.cleanupErrs[1:])
	}
}

func reportCloseFailure[M any](t *homun.T, res *parallelAttempt[M], withTimeline bool, attachTimeline func(*parallelAttempt[M])) {
	if res.closePanic == nil && !res.closeGoexit && !res.closeBlocked && res.closeErr == nil && res.cleanupPanic == nil {
		return
	}
	if withTimeline && attachTimeline != nil {
		attachTimeline(res)
	}
	timelineSuffix := ""
	if withTimeline {
		timelineSuffix = "\ntimeline:\n" + linearize.FormatTimeline(res.ops)
	}
	if res.closePanic != nil {
		t.FailureID("stateful:parallel:close_panic")
		t.Fatalf("stateful parallel CloseSUT panic: %v\nprefix:\n%s%s",
			res.closePanic, formatPrefixLogs(res.prefixLogs), timelineSuffix)
	}
	if res.closeGoexit {
		t.FailureID("stateful:parallel:close_goexit")
		t.Fatalf("stateful parallel CloseSUT exited via runtime.Goexit\nprefix:\n%s%s",
			formatPrefixLogs(res.prefixLogs), timelineSuffix)
	}
	if res.closeBlocked {
		t.FailureID("stateful:parallel:deadlock")
		t.Fatalf("stateful parallel CloseSUT blocked past timeout (likely waiting on leaked lock; goroutine leaked)\nprefix:\n%s%s",
			formatPrefixLogs(res.prefixLogs), timelineSuffix)
	}
	if res.closeErr != nil {
		if id, ok := homun.FailureIDOf(res.closeErr); ok {
			t.FailureID(id)
		} else {
			t.FailureID("stateful:parallel:close_sut")
		}
		t.Fatalf("stateful parallel CloseSUTErr failed: %s\nprefix:\n%s%s",
			safeErrString(res.closeErr), formatPrefixLogs(res.prefixLogs), timelineSuffix)
	}
	if res.cleanupPanic != nil {
		t.FailureID("stateful:parallel:cleanup_panic")
		if res.cleanupPanicStack != "" {
			t.Fatalf("stateful parallel t.Cleanup panic: %v\n%s\nprefix:\n%s%s",
				res.cleanupPanic, res.cleanupPanicStack, formatPrefixLogs(res.prefixLogs), timelineSuffix)
		}
		t.Fatalf("stateful parallel t.Cleanup panic: %v\nprefix:\n%s%s",
			res.cleanupPanic, formatPrefixLogs(res.prefixLogs), timelineSuffix)
	}
}

func isBubbleDeadlock(r any) bool {
	if r == nil {
		return false
	}
	typeName := fmt.Sprintf("%T", r)
	if strings.Contains(typeName, "synctestDeadlockError") {
		return true
	}
	msg := fmt.Sprint(r)
	return strings.Contains(msg, "all goroutines in bubble") && strings.Contains(msg, "deadlock")
}

func guardRecover(fn func()) (panicVal any, trimmedStack string, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
			trimmedStack = trimStack(string(debug.Stack()))
		}
	}()
	fn()
	return nil, "", false
}

func trimStack(raw string) string {
	stack := tape.TrimPanicStack(raw)
	lines := strings.Split(stack, "\n")
	if len(lines) > 8 {
		lines = lines[:8]
	}
	return strings.Join(lines, "\n")
}

func formatPrefixLogs(logs []string) string {
	if len(logs) == 0 {
		return "  (none)"
	}
	return strings.Join(logs, "\n")
}
