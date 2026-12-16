package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundleFlagParsingAndCLI(t *testing.T) {
	// Unit-test bundleFlagValues directly for repeatable & ';'-separated inputs.
	var bf bundleFlagValues
	if err := bf.Set("Accounts:Transfer.from,Transfer.to"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := bf.Set("Users:Assign.user;Rooms:Assign.room"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{
		"Accounts:Transfer.from,Transfer.to",
		"Users:Assign.user",
		"Rooms:Assign.room",
	}
	if len(bf) != len(want) {
		t.Fatalf("got %d entries %v, want %d %v", len(bf), bf, len(want), want)
	}
	for i := range want {
		if bf[i] != want[i] {
			t.Fatalf("entry %d = %q, want %q", i, bf[i], want[i])
		}
	}

	// Reject empty entries.
	for _, bad := range []string{"", "   ", "A:M.p;", ";A:M.p", "A:M.p;;B:N.q"} {
		var tmp bundleFlagValues
		if err := tmp.Set(bad); err == nil {
			t.Errorf("expected error for %q, got nil", bad)
		}
	}

	// End-to-end CLI invocation with repeated -bundle and ';'-separated -bundle + -check.
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gomod := fmt.Sprintf("module example.com/clitest\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => %s\n", filepath.ToSlash(root))
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatal(err)
	}
	src := `package clitest

type Service interface {
	Create(user string) (string, error)
	Get(id string) error
	Tag(id string, tag string) error
}
`
	if err := os.WriteFile(filepath.Join(dir, "service.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Repeatable -bundle flags.
	if err := run([]string{
		"gen",
		"-dir=" + dir,
		"-stateful=Service",
		"-bundle=IDs:Get.id,Tag.id",
		"-bundle=Tags:Tag.tag",
		"-out=service_homun_test.go",
	}); err != nil {
		t.Fatalf("homun gen with repeatable -bundle failed: %v", err)
	}
	genBytes, err := os.ReadFile(filepath.Join(dir, "service_homun_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	genCode := string(genBytes)
	for _, s := range []string{
		"BundleIDs(m M) stateful.Bundle[string]",
		"BundleTags(m M) stateful.Bundle[string]",
	} {
		if !strings.Contains(genCode, s) {
			t.Fatalf("generated code missing %q", s)
		}
	}

	// 2. Semicolon-separated -bundle in -check mode must match identically!
	if err := run([]string{
		"gen",
		"-dir=" + dir,
		"-stateful=Service",
		"-bundle=IDs:Get.id,Tag.id;Tags:Tag.tag",
		"-out=service_homun_test.go",
		"-check",
	}); err != nil {
		t.Fatalf("homun gen -check with ';'-separated -bundle failed: %v", err)
	}

	// 3. -bundle without -stateful must fail.
	if err := run([]string{
		"gen",
		"-dir=" + dir,
		"-bundle=IDs:Get.id",
	}); err == nil {
		t.Fatal("expected error for -bundle without -stateful")
	}
}
