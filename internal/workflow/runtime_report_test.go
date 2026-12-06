package workflow

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/globulario/sensei-code/internal/agent"
	"github.com/globulario/sensei-code/internal/event"
)

// startedRunner reports its turns the way the production runner does
// (agent.Client.Run): agent.started, the turn, agent.finished.
type startedRunner struct {
	inner     agent.Runner
	sessionID string
}

func (r startedRunner) Run(ctx context.Context, req agent.Request, emit func(event.Event)) (agent.Result, error) {
	emit(event.New(r.sessionID, req.TaskID, event.SourceArchitect, event.AgentStarted, "Claude started", nil))
	time.Sleep(20 * time.Millisecond)
	res, err := r.inner.Run(ctx, req, emit)
	emit(event.New(r.sessionID, req.TaskID, event.SourceArchitect, event.AgentFinished, "Claude finished", nil))
	return res, err
}

// A run in which a role worked ends with a time report just before its receipt,
// so a slow phase is visible after one run. The report is a run.timing record
// with no payload, declared as such in the store; it decides nothing.
func TestARunThatWorkedReportsWhereItsTimeWent(t *testing.T) {
	const task = "task-run-time-report"
	ignoredOnly := `{"decision":"proceed","summary":"write outputs","plan":"plan A: write run outputs only","files":["runs/mh/points.npz"],"mode":"modify"}`
	e, architect, _ := newGapLoopEngine(t, nil, sessionStore(t), ignoredOnly, ignoredOnly)
	e.Runners = &fixedResolver{runner: startedRunner{inner: architect, sessionID: e.SessionID}, name: "claude"}
	commitFixtureFile(t, e.Repo.Root, ".gitignore", "runs/\n")
	world := grantWorld(t, e)
	e.Config.Sensei.Args = []string{"-c", regionScript(objectiveRunScript, "main.go", "main_test.go")}
	run := drivePlanAdmission(t, e, architect, world, task, func(ctx context.Context) {
		e.run(ctx, task, attemptObjective, RequestedByHuman)
	})
	receipt := indexOfKind(run.events, event.RunReceipt)
	if receipt < 1 || !hasKind(kindsOf(run.events), event.AgentStarted) {
		t.Fatalf("the run did not reach a receipt after a role worked:\n%s", gapLoopTrace(run.events))
	}
	report := run.events[receipt-1]
	if report.Kind != event.RunTiming || !strings.HasPrefix(report.Summary, "time for this run:") ||
		!strings.Contains(report.Summary, "architect") || len(report.Payload) != 0 {
		t.Fatalf("the event before the receipt is not the payload-free time report: %s %q %s",
			report.Kind, report.Summary, report.Payload)
	}
	reports := 0
	for _, ev := range run.events {
		if ev.Kind == event.RunTiming && strings.HasPrefix(ev.Summary, "time for this run:") {
			reports++
		}
	}
	if reports != 1 {
		t.Fatalf("%d time reports, want exactly one, at the terminal", reports)
	}
}

// A run the human stopped, or whose deadline expired, still accounts for its
// time: run.timing is part of the ending account of a withdrawn invocation.
// Nothing else is widened: an ordinary status line after the withdrawal is
// still not recorded.
func TestAStoppedRunStillReportsItsTime(t *testing.T) {
	e := withFixtureStore(t, &Engine{SessionID: "s1"})
	caller, stop := context.WithCancel(context.Background())
	ctx := invocationUnder(t, e, caller, "task-1")
	e.emitIn(ctx, event.New(e.SessionID, "task-1", event.SourceSystem, event.TaskCreated, "t", nil))
	e.emitIn(ctx, event.New(e.SessionID, "task-1", event.SourceArchitect, event.AgentStarted, "ChatGPT started", nil))
	time.Sleep(20 * time.Millisecond)
	e.emitIn(ctx, event.New(e.SessionID, "task-1", event.SourceArchitect, event.AgentFinished, "ChatGPT finished", nil))
	stop() // the human stops the run

	e.emitIn(ctx, event.New(e.SessionID, "task-1", event.SourceSystem, event.Status, "after the stop", nil))
	e.reportRunTime(ctx, "task-1")

	evs, err := e.Store.ReadRecord()
	if err != nil {
		t.Fatal(err)
	}
	var timing, status, worked bool
	for _, ev := range evs {
		switch {
		case ev.Kind == event.AgentFinished:
			worked = true
		case ev.Kind == event.RunTiming && strings.Contains(ev.Summary, "architect"):
			timing = true
		case ev.Kind == event.Status && ev.Summary == "after the stop":
			status = true
		}
	}
	if !worked {
		t.Fatalf("premise: the architect's turn was not recorded: %+v", evs)
	}
	if !timing {
		t.Fatalf("a stopped run lost its time report: %+v", evs)
	}
	if status {
		t.Fatalf("the ending account was widened: a status after the stop was recorded")
	}
}
