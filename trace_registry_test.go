package homun

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

func compactJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		t.Fatalf("json.Compact failed for %q: %v", string(raw), err)
	}
	return buf.String()
}

func TestTraceRegistrySingleFlatSections(t *testing.T) {
	for _, key := range []string{"dst", "linearize", "sched"} {
		t.Run("single_"+key+"_returns_flat_json", func(t *testing.T) {
			var reg traceRegistry
			want := `{"schema_version":1,"kind":"` + key + `","title":"T","replay":"R","fail":"F"}`
			reg.register(key, func(title, replayToken, failure string) ([]byte, error) {
				if title != "T" || replayToken != "R" || failure != "F" {
					t.Errorf("unexpected args: (%q, %q, %q)", title, replayToken, failure)
				}
				return []byte(want), nil
			})

			snap := reg.snapshot()
			if snap == nil {
				t.Fatal("snapshot returned nil")
			}
			raw, err := snap("T", "R", "F")
			if err != nil {
				t.Fatalf("render error: %v", err)
			}
			if string(raw) != want {
				t.Fatalf("single %s rendered %s, want flat %s", key, string(raw), want)
			}
		})
	}
}

func TestTraceRegistrySingleDiskBundle(t *testing.T) {
	var reg traceRegistry
	reg.register("disk:node-1", func(title, replayToken, failure string) ([]byte, error) {
		return []byte(`{"node":"node-1","ops":3}`), nil
	})

	raw, err := reg.snapshot()("my-title", "v1:tok", "boom")
	if err != nil {
		t.Fatalf("render error: %v", err)
	}
	var env traceBundleEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, string(raw))
	}
	if env.SchemaVersion != 1 || env.Kind != "bundle" || env.Title != "my-title" || env.ReplayToken != "v1:tok" || env.Failure != "boom" {
		t.Fatalf("unexpected envelope header: %+v", env)
	}
	if len(env.DST) != 0 || len(env.Linearize) != 0 || len(env.Sched) != 0 {
		t.Fatalf("unexpected non-disk sections populated: %+v", env)
	}
	if len(env.Disks) != 1 || compactJSON(t, env.Disks[0]) != `{"node":"node-1","ops":3}` {
		t.Fatalf("unexpected disks: %s", string(env.Disks[0]))
	}
}

func TestTraceRegistryMultiSectionSortedDisksAndEmptyDiskSkipped(t *testing.T) {
	var reg traceRegistry
	reg.register("dst", func(string, string, string) ([]byte, error) {
		return []byte(`{"kind":"dst"}`), nil
	})
	reg.register("linearize", func(string, string, string) ([]byte, error) {
		return []byte(`{"kind":"linearize"}`), nil
	})
	reg.register("sched", func(string, string, string) ([]byte, error) {
		return []byte(`{"kind":"sched"}`), nil
	})
	reg.register("disk:node-c", func(string, string, string) ([]byte, error) {
		return []byte(`{"node":"c"}`), nil
	})
	reg.register("disk:node-empty", func(string, string, string) ([]byte, error) {
		return nil, nil
	})
	reg.register("disk:node-a", func(string, string, string) ([]byte, error) {
		return []byte(`{"node":"a"}`), nil
	})
	reg.register("disk:node-b", func(string, string, string) ([]byte, error) {
		return []byte(`{"node":"b"}`), nil
	})

	snap := reg.snapshot()
	// Mutating registry after snapshot must not affect already-captured snapshot.
	reg.register("disk:node-z", func(string, string, string) ([]byte, error) {
		return []byte(`{"node":"z"}`), nil
	})

	raw, err := snap("multi", "v1:m", "fail")
	if err != nil {
		t.Fatalf("render error: %v", err)
	}
	var env traceBundleEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, string(raw))
	}
	if env.Kind != "bundle" || env.SchemaVersion != 1 {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if compactJSON(t, env.DST) != `{"kind":"dst"}` || compactJSON(t, env.Linearize) != `{"kind":"linearize"}` || compactJSON(t, env.Sched) != `{"kind":"sched"}` {
		t.Fatalf("unexpected sections: dst=%s lin=%s sched=%s", env.DST, env.Linearize, env.Sched)
	}
	gotDisks := make([]string, len(env.Disks))
	for i, d := range env.Disks {
		gotDisks[i] = compactJSON(t, d)
	}
	wantDisks := []string{`{"node":"a"}`, `{"node":"b"}`, `{"node":"c"}`}
	if !slices.Equal(gotDisks, wantDisks) {
		t.Fatalf("disks = %v, want sorted non-empty %v", gotDisks, wantDisks)
	}
}

func TestTraceRegistryErrorPropagation(t *testing.T) {
	wantErr := errors.New("renderer failed")
	for _, failingKey := range []string{"dst", "linearize", "sched", "disk:n1"} {
		t.Run("error_in_"+failingKey, func(t *testing.T) {
			var reg traceRegistry
			// Always add another section so bundle composition path is exercised for all keys.
			reg.register("disk:other", func(string, string, string) ([]byte, error) {
				return []byte(`{"ok":true}`), nil
			})
			reg.register(failingKey, func(string, string, string) ([]byte, error) {
				return nil, wantErr
			})

			_, err := reg.snapshot()("t", "r", "f")
			if !errors.Is(err, wantErr) {
				t.Fatalf("err = %v, want %v", err, wantErr)
			}
		})
	}
}

func TestTraceRegistryRegisterDeleteEmptyAndOverridePrecedence(t *testing.T) {
	var reg traceRegistry
	if reg.snapshot() != nil {
		t.Fatal("empty registry snapshot should be nil")
	}

	// Empty key is ignored.
	reg.register("", func(string, string, string) ([]byte, error) { return []byte(`{}`), nil })
	if reg.snapshot() != nil {
		t.Fatal("empty key must not register a section")
	}

	// Register and delete via nil.
	reg.register("dst", func(string, string, string) ([]byte, error) { return []byte(`{"from":"dst"}`), nil })
	if reg.snapshot() == nil {
		t.Fatal("expected non-nil snapshot after registering dst")
	}
	reg.register("dst", nil)
	if reg.snapshot() != nil {
		t.Fatal("expected nil snapshot after deleting sole section via nil")
	}

	// setOverride takes precedence over registered sections, and clearing override restores sections.
	reg.register("dst", func(string, string, string) ([]byte, error) { return []byte(`{"from":"section"}`), nil })
	reg.setOverride(func(string, string, string) ([]byte, error) { return []byte(`{"from":"override"}`), nil })

	raw, err := reg.snapshot()("t", "r", "f")
	if err != nil || string(raw) != `{"from":"override"}` {
		t.Fatalf("with override: got (%q, %v), want override", string(raw), err)
	}

	reg.setOverride(nil)
	raw2, err2 := reg.snapshot()("t", "r", "f")
	if err2 != nil || string(raw2) != `{"from":"section"}` {
		t.Fatalf("after clearing override: got (%q, %v), want section", string(raw2), err2)
	}
}
