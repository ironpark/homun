package tracesite_test

import (
	"strings"
	"testing"

	"github.com/ironpark/homun/internal/tracesite"
)

func TestRecorderDisabled(t *testing.T) {
	var r tracesite.Recorder
	if loc := r.Location(); loc != "" {
		t.Fatalf("expected empty location for disabled recorder, got %q", loc)
	}
}

func TestRecorderNewAndLocation(t *testing.T) {
	t.Setenv("HOMUN_TRACE_JSON", "0")
	if loc := tracesite.New().Location(); loc != "" {
		t.Fatalf("expected empty location when HOMUN_TRACE_JSON=0, got %q", loc)
	}

	t.Setenv("HOMUN_TRACE_JSON", "1")
	loc := tracesite.New().Location()
	if !strings.HasPrefix(loc, "tracesite/site_test.go:") {
		t.Fatalf("expected tracesite/site_test.go:<line>, got %q", loc)
	}
}
