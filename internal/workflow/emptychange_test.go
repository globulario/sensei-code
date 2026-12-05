package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/globulario/sensei-code/internal/event"
	"github.com/globulario/sensei-code/internal/runreceipt"
)

// EMPTY GOVERNED CHANGE (RULING-387 Q1, witnesses E1-E6).

func TestTheEmptyGovernedChangeGateReadsTheGoverningSet(t *testing.T) {
	out := []string{"runs/mh/points.npz", "runs/mh/pass0.log"}
	edit := func(files ...string) Action {
		return Action{Stage: StageCandidateEdit, Files: files, IgnoredOutputs: out}
	}
	// E1: ignored outputs only -> no candidate-edit admission, returned to the
	// architect, the ignored-output facts named.
	err := refuseNoGovernedChange(edit(out...))
	var r *planAdmissionRefusal
	if !errors.As(err, &r) || r.class != refusalNoGovernedChange || !r.class.returnsToArchitect() ||
		!strings.Contains(err.Error(), "no governed change remains") || !strings.Contains(err.Error(), out[0]) {
		t.Fatalf("E1: an ignored-only plan was not refused as no governed change: %v", err)
	}
	if !strings.Contains(string(r.declaration), out[1]) {
		t.Fatalf("E1: the refusal does not carry the ignored outputs: %s", r.declaration)
	}
	// E2: a governed source mutation beside the outputs keeps ordinary admission.
	if err := refuseNoGovernedChange(edit(append([]string{"main.go"}, out...)...)); err != nil {
		t.Fatalf("E2: a plan with a governed change was refused: %v", err)
	}
	// E3: a non-ignored unsupported artifact is not an ignored output: the gate
	// does not fire and the existing artifact gap stays open.
	a := Action{Stage: StageCandidateEdit, Files: []string{"VALIDATION_SCOPE"}, Unexamined: []string{"VALIDATION_SCOPE"}}
	if err := refuseNoGovernedChange(a); err != nil {
		t.Fatalf("E3: the gate fired on a non-ignored artifact: %v", err)
	}
	if _, open := unexaminedCoverageGap(a, blindSpotReading{}); !open {
		t.Fatal("E3: the unsupported-artifact gap closed")
	}
	// E4: a read-only task keeps its semantics.
	obs := edit(out...)
	obs.Stage = StageObserve
	if err := refuseNoGovernedChange(obs); err != nil {
		t.Fatalf("E4: an observation was refused: %v", err)
	}
	// The gate reads the governing set, never whether Files is empty: an empty
	// plan keeps whatever it had before.
	if err := refuseNoGovernedChange(Action{Stage: StageCandidateEdit}); err != nil {
		t.Fatalf("an empty plan changed semantics: %v", err)
	}
	// E5: a declared outward operation is still assessed over the whole plan.
	outward := edit(out...)
	outward.DeclaredSteps = []string{"git push origin main"}
	if AssessConsequences(outward).Bounded() {
		t.Fatal("E5: an outward action beside ignored outputs escaped consequence authority")
	}
}

// E1 and E6 end to end: an ignored-only plan is refused before any agent starts,
// claims no candidate or delivery, and its architect proposes a governed plan
// that proceeds under the same task.
func TestAnIgnoredOnlyPlanReturnsToTheArchitectWithNoCandidate(t *testing.T) {
	const task = "task-empty-governed-change"
	ignoredOnly := `{"decision":"proceed","summary":"write outputs","plan":"plan A: write run outputs only","files":["runs/mh/points.npz","runs/mh/pass0.log"],"mode":"modify"}`
	e, architect, _ := newGapLoopEngine(t, nil, sessionStore(t), ignoredOnly, replanA)
	commitFixtureFile(t, e.Repo.Root, ".gitignore", "runs/\n")
	world := grantWorld(t, e)
	e.Config.Sensei.Args = []string{"-c", regionScript(objectiveRunScript, "main.go", "main_test.go")}
	run := drivePlanAdmission(t, e, architect, world, task, func(ctx context.Context) {
		e.run(ctx, task, attemptObjective, RequestedByHuman)
	})
	refusals := refusalsIn(t, run.events)
	if len(refusals) == 0 || refusals[0].Class != refusalNoGovernedChange ||
		!strings.Contains(string(refusals[0].Declaration), "runs/mh/points.npz") {
		t.Fatalf("E1: the ignored-only plan was not refused as no governed change: %+v\n%s", refusals, gapLoopTrace(run.events))
	}
	// The B1 inventory is on the record: before its shape was declared the session
	// refused it, and the run ended with no terminal record at all.
	inventory := false
	for _, ev := range run.events {
		if ev.Kind == event.Status && strings.HasPrefix(ev.Summary, "ignored outputs at ") && strings.Contains(string(ev.Payload), `"ignored_outputs"`) {
			inventory = true
		}
	}
	if !inventory {
		t.Fatalf("the ignored-output inventory was not recorded:\n%s", gapLoopTrace(run.events))
	}
	refusedAt := indexOfKind(run.events, event.PlanAttemptRefused)
	if implementerStartedBefore(run.events, refusedAt) {
		t.Fatalf("E6: an agent started on a plan with no governed change:\n%s", gapLoopTrace(run.events))
	}
	for _, ev := range run.events[:refusedAt] {
		if ev.Kind == event.PlanProposed {
			t.Fatalf("E6: the ignored-only plan became operative:\n%s", gapLoopTrace(run.events))
		}
	}
	if len(architect.prompts) < 2 || !strings.Contains(architect.prompts[1], planAdmissionRefusedMarker) {
		t.Fatalf("the architect was not returned the refusal: %d prompts", len(architect.prompts))
	}
	if proposed := indexOfKind(run.events, event.PlanProposed); proposed < refusedAt {
		t.Fatalf("E2: the governed replacement plan did not become operative:\n%s", gapLoopTrace(run.events))
	}
	// The run ENDS, and not on the gate: the governed replacement was admitted,
	// so whatever ends it lies past plan admission.
	last := run.events[len(run.events)-1]
	if _, ends := event.RunTerminality(last.Kind); !ends || last.Kind == event.WorkflowPlanAdmissionRefused || hasKind(kindsOf(run.events), event.WorkflowPlanAdmissionRefused) {
		t.Fatalf("the run did not end past plan admission (last %s):\n%s", last.Kind, gapLoopTrace(run.events))
	}
}

// The same ignored-only plan proposed twice under the same world parks the
// invocation PLAN_ADMISSION_REFUSED on that refusal, and the v15 run receipt
// records the refusal fact as KNOWN in a valid returning class (review of the
// split head, B1; RULING-390). It asserts the refusal fact, not every
// dimension of the receipt's completeness: this rig's binary carries no VCS
// stamp and its start no graph digest.
func TestARepeatedIgnoredOnlyPlanParksWithAValidReceipt(t *testing.T) {
	const task = "task-empty-governed-change-park"
	ignoredOnly := `{"decision":"proceed","summary":"write outputs","plan":"plan A: write run outputs only","files":["runs/mh/points.npz","runs/mh/pass0.log"],"mode":"modify"}`
	e, architect, _ := newGapLoopEngine(t, nil, sessionStore(t), ignoredOnly, ignoredOnly)
	commitFixtureFile(t, e.Repo.Root, ".gitignore", "runs/\n")
	world := grantWorld(t, e)
	e.Config.Sensei.Args = []string{"-c", regionScript(objectiveRunScript, "main.go", "main_test.go")}
	run := drivePlanAdmission(t, e, architect, world, task, func(ctx context.Context) {
		e.run(ctx, task, attemptObjective, RequestedByHuman)
	})
	terminal := indexOfKind(run.events, event.WorkflowPlanAdmissionRefused)
	if terminal < 0 || hasKind(kindsOf(run.events), event.PlanProposed) || implementerStartedBefore(run.events, len(run.events)) {
		t.Fatalf("the repeated ignored-only plan did not park before any work:\n%s", gapLoopTrace(run.events))
	}
	var parked PlanAdmissionRefused
	if err := json.Unmarshal(run.events[terminal].Payload, &parked); err != nil || parked.Class != refusalNoGovernedChange {
		t.Fatalf("the terminal does not name the no-governed-change refusal: %+v (%v)", parked, err)
	}
	var receipt struct {
		Receipt struct {
			Schema  string `json:"schema"`
			Outcome string `json:"outcome"`
			Refusal *struct {
				State string `json:"state"`
				Class string `json:"refusal_class"`
			} `json:"plan_admission_refusal"`
		} `json:"receipt"`
		Missing []string `json:"missing"`
	}
	receipts := 0
	for _, ev := range run.events[:terminal] {
		if ev.Kind == event.RunReceipt {
			receipts++
			_ = json.Unmarshal(ev.Payload, &receipt)
		}
	}
	// The class is v15 vocabulary (RULING-390), so the receipt naming it says v15.
	if receipt.Receipt.Schema != "sensei-code.governed-run-receipt/v15" {
		t.Fatalf("the receipt naming no_governed_change is labelled %q, not v15", receipt.Receipt.Schema)
	}
	if receipts != 1 || receipt.Receipt.Outcome != "PLAN_ADMISSION_REFUSED" || receipt.Receipt.Refusal == nil ||
		receipt.Receipt.Refusal.State != "KNOWN" || receipt.Receipt.Refusal.Class != string(refusalNoGovernedChange) {
		t.Fatalf("the receipt does not record the parked refusal: %d receipts %+v", receipts, receipt.Receipt)
	}
	if strings.Contains(strings.Join(receipt.Missing, " "), "plan_admission_refusal") {
		t.Fatalf("the receipt calls the parked refusal incomplete: %v", receipt.Missing)
	}
	// The receipt's vocabulary mirrors the workflow's returning class.
	if !runreceipt.PlanAdmissionRefusalClass(refusalNoGovernedChange).Valid() || !refusalNoGovernedChange.returnsToArchitect() {
		t.Fatal("the receipt and the workflow disagree on no_governed_change")
	}
}

// E3, the failure case: when the ignored-output classification cannot be read,
// nothing is classified ignored, so the gate cannot fire and every planned path
// keeps its ordinary governance.
func TestAFailedIgnoredOutputClassificationNeverFiresTheGate(t *testing.T) {
	repo, _ := igRepo(t)
	out := []string{"runs/mh/points.npz", "runs/mh/pass0.log"}
	facts, ignored, err := ignoredOutputFacts(context.Background(), repo, strings.Repeat("d", 40), out)
	if err == nil || facts != nil || ignored != nil {
		t.Fatalf("an unreadable world classified something: %v %v %v", facts, ignored, err)
	}
	if err := refuseNoGovernedChange(Action{Stage: StageCandidateEdit, Files: out, IgnoredOutputs: ignored}); err != nil {
		t.Fatalf("the gate fired with no classification: %v", err)
	}
}
