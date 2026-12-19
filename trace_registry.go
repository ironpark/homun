package homun

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
)

// TraceRenderer lazily serializes a homun.trace.v1 JSON document or section on final failure.
type TraceRenderer func(title, replayToken, failure string) ([]byte, error)

// traceRegistry manages keyed lazy JSON trace sections ("dst", "linearize", "sched", "disk:<node>")
// and composes them into a flat homun.trace.v1 document (single dst/linearize/sched section) or a
// kind="bundle" envelope (multiple sections or any disk section).
type traceRegistry struct {
	override TraceRenderer
	sections map[string]TraceRenderer
}

func (r *traceRegistry) setOverride(fn TraceRenderer) {
	r.override = fn
}

func (r *traceRegistry) register(key string, fn TraceRenderer) {
	if key == "" {
		return
	}
	if fn == nil {
		delete(r.sections, key)
		return
	}
	if r.sections == nil {
		r.sections = make(map[string]TraceRenderer)
	}
	r.sections[key] = fn
}

func (r *traceRegistry) snapshot() TraceRenderer {
	if r.override != nil {
		return r.override
	}
	if len(r.sections) == 0 {
		return nil
	}
	copied := make(map[string]TraceRenderer, len(r.sections))
	maps.Copy(copied, r.sections)
	return composeTraceSections(copied)
}

type traceBundleEnvelope struct {
	SchemaVersion int               `json:"schema_version"`
	Kind          string            `json:"kind"`
	Title         string            `json:"title,omitempty"`
	ReplayToken   string            `json:"replay_token,omitempty"`
	Failure       string            `json:"failure,omitempty"`
	DST           json.RawMessage   `json:"dst,omitempty"`
	Linearize     json.RawMessage   `json:"linearize,omitempty"`
	Sched         json.RawMessage   `json:"sched,omitempty"`
	Disks         []json.RawMessage `json:"disks,omitempty"`
}

func composeTraceSections(sections map[string]TraceRenderer) TraceRenderer {
	return func(title, replayToken, failure string) ([]byte, error) {
		if len(sections) == 1 {
			if fn, ok := sections["dst"]; ok {
				return fn(title, replayToken, failure)
			}
			if fn, ok := sections["linearize"]; ok {
				return fn(title, replayToken, failure)
			}
			if fn, ok := sections["sched"]; ok {
				return fn(title, replayToken, failure)
			}
		}
		env := traceBundleEnvelope{
			SchemaVersion: 1,
			Kind:          "bundle",
			Title:         title,
			ReplayToken:   replayToken,
			Failure:       failure,
		}
		if fn, ok := sections["dst"]; ok {
			raw, err := fn(title, replayToken, failure)
			if err != nil {
				return nil, err
			}
			env.DST = json.RawMessage(raw)
		}
		if fn, ok := sections["linearize"]; ok {
			raw, err := fn(title, replayToken, failure)
			if err != nil {
				return nil, err
			}
			env.Linearize = json.RawMessage(raw)
		}
		if fn, ok := sections["sched"]; ok {
			raw, err := fn(title, replayToken, failure)
			if err != nil {
				return nil, err
			}
			env.Sched = json.RawMessage(raw)
		}
		var diskKeys []string
		for k := range sections {
			if strings.HasPrefix(k, "disk:") {
				diskKeys = append(diskKeys, k)
			}
		}
		slices.Sort(diskKeys)
		for _, k := range diskKeys {
			raw, err := sections[k](title, replayToken, failure)
			if err != nil {
				return nil, err
			}
			if len(raw) == 0 {
				continue
			}
			env.Disks = append(env.Disks, json.RawMessage(raw))
		}
		return json.MarshalIndent(env, "", "  ")
	}
}
