package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenSpecCLI(t *testing.T) {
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
	specSrc := `package clitest

import "github.com/ironpark/homun/spec"

func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
	ids.Bind(s.Tag, "id")
	tags := spec.Bundle("Tags")
	tags.Bind(s.Tag, "tag")
}
`
	if err := os.WriteFile(filepath.Join(dir, "service_test.go"), []byte(specSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Generate via CLI.
	if err := run([]string{"gen", "-dir=" + dir}); err != nil {
		t.Fatalf("homun gen failed: %v", err)
	}
	genBytes, err := os.ReadFile(filepath.Join(dir, "gen_homun_test.go"))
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

	// 2. -check mode passes with zero drift.
	if err := run([]string{"gen", "-dir=" + dir, "-check"}); err != nil {
		t.Fatalf("homun gen -check failed: %v", err)
	}

	// 3. Removed legacy flags fail cleanly.
	if err := run([]string{"gen", "-dir=" + dir, "-type=Service"}); err == nil {
		t.Fatal("expected unknown flag error for removed -type flag")
	}
}
