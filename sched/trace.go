package sched

import (
	"encoding/json"
	"slices"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/tape"
)

type traceJSONDoc struct {
	SchemaVersion     int                         `json:"schema_version"`
	Kind              string                      `json:"kind"`
	Title             string                      `json:"title,omitempty"`
	ReplayToken       string                      `json:"replay_token,omitempty"`
	Failure           string                      `json:"failure,omitempty"`
	Steps             int                         `json:"steps"`
	Preemptions       int                         `json:"preemptions"`
	Goroutines        int                         `json:"goroutines"`
	Deadlock          bool                        `json:"deadlock"`
	DeadlockCycle     []string                    `json:"deadlock_cycle,omitempty"`
	PCTDepth          int                         `json:"pct_depth"`
	ChangeSteps       []int                       `json:"change_steps,omitempty"`
	Workers           []traceWorkerJSON           `json:"workers"`
	Events            []traceEventJSON            `json:"events"`
	OmittedEvents     int                         `json:"omitted_events"`
	LockOrderWarnings []traceLockOrderWarningJSON `json:"lock_order_warnings,omitempty"`
}

type traceWorkerJSON struct {
	Path      string `json:"path"`
	Priority  int    `json:"priority"`
	State     string `json:"state"`
	WaitingOn string `json:"waiting_on,omitempty"`
	Location  string `json:"location,omitempty"`
}

type traceEventJSON struct {
	Step       int    `json:"step"`
	Worker     string `json:"worker"`
	PrevWorker string `json:"prev_worker,omitempty"`
	Kind       string `json:"kind"`
	Preempted  bool   `json:"preempted,omitempty"`
	LockID     string `json:"lock_id,omitempty"`
	Location   string `json:"location,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

type traceLockOrderWarningJSON struct {
	LockA   string `json:"lock_a"`
	LockB   string `json:"lock_b"`
	Worker1 string `json:"worker_1"`
	Site1   string `json:"site_1"`
	Worker2 string `json:"worker_2"`
	Site2   string `json:"site_2"`
}

func (rep Report) clone() Report {
	out := rep
	out.DeadlockCycle = slices.Clone(rep.DeadlockCycle)
	out.Schedule.Changes = slices.Clone(rep.Schedule.Changes)
	out.Workers = slices.Clone(rep.Workers)
	out.Trace = slices.Clone(rep.Trace)
	out.LockOrderWarnings = slices.Clone(rep.LockOrderWarnings)
	return out
}

// MarshalTraceJSON serializes rep as a homun.trace.v1 JSON document with kind="sched".
// All slices are cloned before encoding so post-call mutations to rep never affect output.
func (rep Report) MarshalTraceJSON(title, replayToken, failure string) ([]byte, error) {
	frozen := rep.clone()

	var changeSteps []int
	if len(frozen.Schedule.Changes) > 0 {
		changeSteps = make([]int, len(frozen.Schedule.Changes))
		for i, cp := range frozen.Schedule.Changes {
			changeSteps[i] = cp.Step
		}
		slices.Sort(changeSteps)
	}

	workers := make([]traceWorkerJSON, len(frozen.Workers))
	for i, w := range frozen.Workers {
		workers[i] = traceWorkerJSON{
			Path:      w.Path,
			Priority:  w.Priority,
			State:     w.State,
			WaitingOn: w.WaitingOn,
			Location:  w.Location,
		}
	}

	events := make([]traceEventJSON, len(frozen.Trace))
	for i, ev := range frozen.Trace {
		events[i] = traceEventJSON{
			Step:       ev.Step,
			Worker:     ev.Worker,
			PrevWorker: ev.PrevWorker,
			Kind:       ev.Kind,
			Preempted:  ev.Preempted,
			LockID:     ev.LockID,
			Location:   ev.Location,
			Detail:     ev.Detail,
		}
	}

	var warnings []traceLockOrderWarningJSON
	if len(frozen.LockOrderWarnings) > 0 {
		warnings = make([]traceLockOrderWarningJSON, len(frozen.LockOrderWarnings))
		for i, w := range frozen.LockOrderWarnings {
			warnings[i] = traceLockOrderWarningJSON{
				LockA:   w.LockA,
				LockB:   w.LockB,
				Worker1: w.Worker1,
				Site1:   w.Site1,
				Worker2: w.Worker2,
				Site2:   w.Site2,
			}
		}
	}

	doc := traceJSONDoc{
		SchemaVersion:     1,
		Kind:              "sched",
		Title:             title,
		ReplayToken:       replayToken,
		Failure:           failure,
		Steps:             frozen.Steps,
		Preemptions:       frozen.Preemptions,
		Goroutines:        frozen.Goroutines,
		Deadlock:          frozen.Deadlock,
		DeadlockCycle:     frozen.DeadlockCycle,
		PCTDepth:          frozen.PCTDepth,
		ChangeSteps:       changeSteps,
		Workers:           workers,
		Events:            events,
		OmittedEvents:     frozen.OmittedEvents,
		LockOrderWarnings: warnings,
	}
	return json.MarshalIndent(doc, "", "  ")
}

// AttachTrace registers a frozen snapshot of rep as the lazy "sched" JSON trace section
// (HOMUN_TRACE_JSON) on t. Calling AttachTrace explicitly overrides any previously attached
// "sched" section on t.
func (rep Report) AttachTrace(t *homun.T, title string) {
	if t == nil {
		return
	}
	frozen := rep.clone()
	renderJSON := func(propTitle, replayToken, failure string) ([]byte, error) {
		effective := title
		if effective == "" {
			effective = propTitle
		}
		return frozen.MarshalTraceJSON(effective, replayToken, failure)
	}
	if tape.AttachTraceSection != nil {
		tape.AttachTraceSection(t, "sched", renderJSON)
	} else {
		t.AttachTraceJSON(renderJSON)
	}
}
