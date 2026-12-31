package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestExploreCLI_FlagValidationAndHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer

	// -h returns nil (clean help exit).
	if err := runExploreInDir([]string{"-h"}, ".", &stdout, &stderr); err != nil {
		t.Fatalf("expected nil on -h, got %v", err)
	}
	if !strings.Contains(stderr.String(), "-round-timeout") {
		t.Fatalf("expected usage to include -round-timeout, got:\n%s", stderr.String())
	}

	// Unknown flag returns exit code 2.
	stdout.Reset()
	stderr.Reset()
	err := runExploreInDir([]string{"-unknown-flag"}, ".", &stdout, &stderr)
	var ec *exitCodeError
	if !errors.As(err, &ec) || ec.code != 2 {
		t.Fatalf("expected exit code 2 on unknown flag, got %v", err)
	}

	// -coverpkg with -inject=sched returns exit code 2 (Go's cover tool bypasses overlays).
	stdout.Reset()
	stderr.Reset()
	err = runExploreInDir([]string{"-inject=sched", "-coverpkg=./..."}, ".", &stdout, &stderr)
	if !errors.As(err, &ec) || ec.code != 2 {
		t.Fatalf("expected exit code 2 for -inject=sched -coverpkg=./..., got %v", err)
	}
	if !strings.Contains(err.Error(), "bypasses -inject") {
		t.Fatalf("unexpected error message: %v", err)
	}
}

func TestTestCLI_RejectsCoverWithInject(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runTestInDir([]string{"-inject=sched", "-cover", "."}, ".", &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "bypasses -inject") {
		t.Fatalf("expected homun test -inject=sched -cover to be rejected, got %v", err)
	}
	if !strings.Contains(err.Error(), "-inject-cover") {
		t.Fatalf("expected error to suggest -inject-cover, got %v", err)
	}
}

func TestTestCLI_InjectCoverDryRun(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runTestInDir([]string{"-inject=os", "-inject-cover", "-dry-run", "."}, ".", &stdout, &stderr)
	if err != nil {
		t.Fatalf("expected -inject=os -inject-cover -dry-run to succeed, got %v\nstderr:\n%s", err, stderr.String())
	}
	if !strings.Contains(stdout.String(), "instrumented") {
		t.Fatalf("expected instrumented summary, got:\n%s", stdout.String())
	}
}
