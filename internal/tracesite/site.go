// Package tracesite captures source locations for optional JSON trace diagnostics.
package tracesite

import (
	"os"
	"path"
	"runtime"
	"strconv"
	"strings"
)

// Recorder is configured once when a trace producer is constructed.
type Recorder bool

func New() Recorder {
	env := strings.TrimSpace(os.Getenv("HOMUN_TRACE_JSON"))
	return Recorder(env != "" && env != "0" && !strings.EqualFold(env, "false"))
}

// Location skips framework helpers and keeps only the parent and base name,
// matching sched's location format without including the checkout path.
func (r Recorder) Location() string {
	if !r {
		return ""
	}
	var pcs [24]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		const root = "github.com/ironpark/homun/"
		internal := strings.HasPrefix(f.Function, root+"sim.") || strings.HasPrefix(f.Function, root+"stateful.") || strings.HasPrefix(f.Function, root+"internal/injectrt.")
		if (!internal || strings.HasSuffix(f.File, "_test.go")) && strings.HasSuffix(f.File, ".go") && f.Line > 0 {
			return path.Join(path.Base(path.Dir(f.File)), path.Base(f.File)) + ":" + strconv.Itoa(f.Line)
		}
		if !more {
			return ""
		}
	}
}
