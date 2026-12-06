// Package runtiming reports where a governed run's wall-clock time went.
//
// It reads a task's recorded events and nothing else, so the same report can be
// printed at the end of a run and rebuilt later from a session record. It
// decides nothing: a run is never stopped, admitted or refused because of what
// this package measures. It exists so a slow phase is visible after one run.
package runtiming

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/globulario/sensei-code/internal/event"
	"github.com/globulario/sensei-code/internal/roles"
	"github.com/globulario/sensei-code/internal/validation"
)

// Phase names. An agent start that names its role in its payload (the remote
// runner's does) takes that role; otherwise its source decides: the architect
// and reviewer sources are those roles, and any provider source (claude, codex)
// is the implementer.
const (
	PhaseArchitect   = string(roles.Architect)
	PhaseImplementer = string(roles.Implementer)
	PhaseReviewer    = string(roles.Reviewer)
	PhaseValidation  = "validation"
)

// Check is the time one validation command took, summed over every run of it.
type Check struct {
	Kind    string
	Command string
	Runs    int
	Total   time.Duration
}

// Report is where one task's time went.
type Report struct {
	Start, End time.Time
	Phases     map[string]time.Duration
	Checks     []Check // slowest first
}

// Total is the wall-clock span from the task's first to its last event.
func (r Report) Total() time.Duration {
	if r.End.Before(r.Start) {
		return 0
	}
	return r.End.Sub(r.Start)
}

type validationCheck struct {
	Kind        string    `json:"kind"`
	Args        []string  `json:"args"`
	Command     string    `json:"command"`
	RequestedBy string    `json:"requested_by"`
	StartedAt   time.Time `json:"started_at"`
	FinishedAt  time.Time `json:"finished_at"`
}

type validationRun struct {
	Checks []validationCheck `json:"checks"`
}

type namedRole struct {
	Role string `json:"role"`
}

func roleOf(e event.Event) string {
	var p namedRole
	if json.Unmarshal(e.Payload, &p) == nil && p.Role != "" {
		return p.Role
	}
	switch e.Source {
	case event.SourceArchitect:
		return PhaseArchitect
	case event.SourceReviewer:
		return PhaseReviewer
	}
	return PhaseImplementer
}

// Of builds the report of taskID's current invocation from evs, in record
// order. A resumed task keeps its ID, so the report starts at the task's last
// invocation boundary (its creation, or the last session-lineage binding a
// resume records) and never counts an earlier invocation or the idle time
// before the resume.
//
// A turn that ends without a finish event (a provider timeout, a nonzero exit,
// a transport error) is still counted: up to the next agent start, or up to the
// task's last event when none follows.
func Of(evs []event.Event, taskID string) Report {
	r := Report{Phases: map[string]time.Duration{}}
	from := 0
	for i, e := range evs {
		if e.TaskID == taskID && (e.Kind == event.TaskCreated || e.Kind == event.SessionLineageBound) {
			from = i
		}
	}
	checks := map[string]*Check{}
	var agentStart time.Time
	agentRole := ""
	closeTurn := func(at time.Time) {
		if !agentStart.IsZero() && at.After(agentStart) {
			r.Phases[agentRole] += at.Sub(agentStart)
		}
		agentStart = time.Time{}
	}
	for _, e := range evs[from:] {
		if e.TaskID != taskID {
			continue
		}
		if r.Start.IsZero() || e.Time.Before(r.Start) {
			r.Start = e.Time
		}
		if e.Time.After(r.End) {
			r.End = e.Time
		}
		switch e.Kind {
		case event.AgentStarted:
			closeTurn(e.Time) // a previous turn that never reported its finish
			agentStart, agentRole = e.Time, roleOf(e)
		case event.AgentFinished:
			closeTurn(e.Time)
		case event.ValidationRun:
			var p validationRun
			if json.Unmarshal(e.Payload, &p) != nil {
				continue
			}
			for _, c := range p.Checks {
				// A check the implementer ran through its own tools happened inside
				// the implementer's time; counting it again would double it.
				if c.RequestedBy == validation.ToolTimeRequester || c.StartedAt.IsZero() || c.FinishedAt.Before(c.StartedAt) {
					continue
				}
				d := c.FinishedAt.Sub(c.StartedAt)
				r.Phases[PhaseValidation] += d
				cmd := strings.TrimSpace(c.Command + " " + strings.Join(c.Args, " "))
				key := c.Kind + "\x00" + cmd
				if checks[key] == nil {
					checks[key] = &Check{Kind: c.Kind, Command: cmd}
				}
				checks[key].Runs++
				checks[key].Total += d
			}
		}
	}
	closeTurn(r.End)
	for _, c := range checks {
		r.Checks = append(r.Checks, *c)
	}
	sort.SliceStable(r.Checks, func(i, j int) bool { return r.Checks[i].Total > r.Checks[j].Total })
	return r
}

// String renders the report for a status line: total, each phase with its share,
// the time no phase accounts for, and the slowest checks.
func (r Report) String() string {
	total := r.Total()
	var b strings.Builder
	fmt.Fprintf(&b, "time for this run: %s", round(total))
	var accounted time.Duration
	for _, p := range []string{PhaseArchitect, PhaseImplementer, PhaseReviewer, PhaseValidation} {
		d := r.Phases[p]
		accounted += d
		fmt.Fprintf(&b, "\n  %-12s %9s  %s", p, round(d), share(d, total))
	}
	other := total - accounted
	if other < 0 {
		other = 0
	}
	fmt.Fprintf(&b, "\n  %-12s %9s  %s", "other", round(other), share(other, total))
	for i, c := range r.Checks {
		if i == 3 {
			break
		}
		if i == 0 {
			b.WriteString("\nslowest validation checks:")
		}
		fmt.Fprintf(&b, "\n  %9s  %s, %d run(s): %s", round(c.Total), c.Kind, c.Runs, clip(c.Command, 120))
	}
	return b.String()
}

func round(d time.Duration) string {
	if d >= time.Minute {
		return d.Round(time.Minute).String()
	}
	return d.Round(time.Second).String()
}

func share(d, total time.Duration) string {
	if total <= 0 {
		return ""
	}
	return fmt.Sprintf("%3.0f%%", 100*float64(d)/float64(total))
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
