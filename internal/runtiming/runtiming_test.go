package runtiming

import (
	"strings"
	"testing"
	"time"

	"github.com/globulario/sensei-code/internal/event"
	"github.com/globulario/sensei-code/internal/validation"
)

var t0 = time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)

func at(min int, task string, kind event.Kind, payload any) event.Event {
	e := event.New("s", task, event.SourceSystem, kind, "", payload)
	e.Time = t0.Add(time.Duration(min) * time.Minute)
	return e
}

func from(src event.Source, e event.Event) event.Event {
	e.Source = src
	return e
}

func check(kind, cmd string, from, to int, by string) map[string]any {
	return map[string]any{"kind": kind, "command": "sh", "args": []string{"-c", cmd}, "requested_by": by,
		"started_at": t0.Add(time.Duration(from) * time.Minute), "finished_at": t0.Add(time.Duration(to) * time.Minute)}
}

// A run shaped like the face-builder FB-GOAL-01 follow-up: one slow check
// dominates, and the report says so.
func TestTheReportAttributesTimeToRolesAndChecks(t *testing.T) {
	evs := []event.Event{
		at(0, "T", event.TaskCreated, nil),
		from(event.SourceArchitect, at(0, "T", event.AgentStarted, nil)),
		at(2, "T", event.AgentFinished, nil),
		from(event.SourceClaude, at(2, "T", event.AgentStarted, nil)), // a provider source: the implementer
		at(20, "T", event.AgentFinished, nil),
		at(90, "T", event.ValidationRun, map[string]any{"checks": []any{
			check("test", "pytest tests/unit", 20, 24, "sensei-code workflow"),
			check("test", "selfcheck", 24, 90, "sensei-code workflow"),
		}}),
		from(event.SourceReviewer, at(90, "T", event.AgentStarted, nil)),
		at(96, "T", event.AgentFinished, nil),
		at(97, "OTHER", event.AgentStarted, nil), // another task's events are not counted
		at(99, "OTHER", event.AgentFinished, nil),
	}
	r := Of(evs, "T")
	want := map[string]time.Duration{PhaseArchitect: 2 * time.Minute, PhaseImplementer: 18 * time.Minute,
		PhaseReviewer: 6 * time.Minute, PhaseValidation: 70 * time.Minute}
	for p, d := range want {
		if r.Phases[p] != d {
			t.Errorf("%s = %s, want %s", p, r.Phases[p], d)
		}
	}
	if r.Total() != 96*time.Minute {
		t.Errorf("total = %s, want 96m (the other task's events are excluded)", r.Total())
	}
	if len(r.Checks) != 2 || !strings.Contains(r.Checks[0].Command, "selfcheck") {
		t.Fatalf("checks = %+v, want the selfcheck first", r.Checks)
	}
	s := r.String()
	for _, part := range []string{"validation", "1h10m0s", " 73%", "slowest validation checks", "selfcheck"} {
		if !strings.Contains(s, part) {
			t.Errorf("report lacks %q:\n%s", part, s)
		}
	}
}

// A check the implementer ran through its own tools happened inside the
// implementer's time, so validation does not count it again.
func TestImplementerToolChecksAreNotCountedTwice(t *testing.T) {
	evs := []event.Event{
		from(event.SourceClaude, at(0, "T", event.AgentStarted, nil)),
		at(10, "T", event.ValidationRun, map[string]any{"checks": []any{
			check("test", "pytest", 2, 8, validation.ToolTimeRequester),
		}}),
		at(10, "T", event.AgentFinished, nil),
	}
	r := Of(evs, "T")
	if r.Phases[PhaseValidation] != 0 || len(r.Checks) != 0 {
		t.Fatalf("validation = %s, checks %+v; want none", r.Phases[PhaseValidation], r.Checks)
	}
	if r.Phases[PhaseImplementer] != 10*time.Minute {
		t.Fatalf("implementer = %s, want 10m", r.Phases[PhaseImplementer])
	}
}

// The remote runner names the role on its start event; that name wins.
func TestAStartThatNamesItsRoleTakesIt(t *testing.T) {
	evs := []event.Event{
		at(0, "T", event.AgentStarted, map[string]any{"role": "reviewer", "turn_id": "x"}),
		at(4, "T", event.AgentFinished, nil),
	}
	if r := Of(evs, "T"); r.Phases[PhaseReviewer] != 4*time.Minute {
		t.Fatalf("reviewer = %s, want 4m: %+v", r.Phases[PhaseReviewer], r.Phases)
	}
}

// A retried or continued architect turn stays the architect's: the role comes
// from each start's own source, not from the one assignment before the first.
func TestEveryArchitectTurnIsTheArchitects(t *testing.T) {
	evs := []event.Event{
		at(0, "T", event.RoleAssigned, map[string]any{"role": "architect"}),
		from(event.SourceArchitect, at(0, "T", event.AgentStarted, nil)),
		at(3, "T", event.AgentFinished, nil),
		from(event.SourceArchitect, at(3, "T", event.AgentStarted, nil)), // a continuation turn
		at(8, "T", event.AgentFinished, nil),
	}
	r := Of(evs, "T")
	if r.Phases[PhaseArchitect] != 8*time.Minute || r.Phases[PhaseImplementer] != 0 {
		t.Fatalf("phases = %+v, want 8m architect, no implementer", r.Phases)
	}
}

// A resumed task keeps its ID; its report covers the current invocation only,
// not the earlier one or the idle time before the resume.
func TestAResumedTaskReportsOnlyItsCurrentInvocation(t *testing.T) {
	evs := []event.Event{
		at(0, "T", event.TaskCreated, nil),
		from(event.SourceClaude, at(0, "T", event.AgentStarted, nil)),
		at(60, "T", event.AgentFinished, nil),
		at(600, "T", event.SessionLineageBound, nil), // resumed the next morning
		from(event.SourceReviewer, at(600, "T", event.AgentStarted, nil)),
		at(605, "T", event.AgentFinished, nil),
	}
	r := Of(evs, "T")
	if r.Total() != 5*time.Minute || r.Phases[PhaseImplementer] != 0 || r.Phases[PhaseReviewer] != 5*time.Minute {
		t.Fatalf("total %s, phases %+v; want 5m of review only", r.Total(), r.Phases)
	}
}

// A turn that fails without a finish event is still counted, up to the next
// start or the end of the record.
func TestATurnWithoutAFinishIsStillCounted(t *testing.T) {
	evs := []event.Event{
		from(event.SourceArchitect, at(0, "T", event.AgentStarted, nil)),  // timed out, no finish
		from(event.SourceArchitect, at(30, "T", event.AgentStarted, nil)), // the retry, also no finish
		at(45, "T", event.WorkflowFailed, nil),
	}
	if r := Of(evs, "T"); r.Phases[PhaseArchitect] != 45*time.Minute {
		t.Fatalf("architect = %s, want 45m", r.Phases[PhaseArchitect])
	}
}

// Malformed or missing timing never panics and never counts.
func TestUnreadableTimingCountsNothing(t *testing.T) {
	evs := []event.Event{
		at(0, "T", event.AgentFinished, nil), // a finish with no start
		at(1, "T", event.ValidationRun, map[string]any{"checks": "not a list"}),
		at(2, "T", event.ValidationRun, map[string]any{"checks": []any{check("test", "x", 5, 3, "w")}}),
	}
	r := Of(evs, "T")
	for p, d := range r.Phases {
		if d != 0 {
			t.Errorf("%s = %s, want 0", p, d)
		}
	}
	if Of(nil, "T").Total() != 0 || Of(nil, "T").String() == "" {
		t.Errorf("an empty record must report zero, as text")
	}
}
