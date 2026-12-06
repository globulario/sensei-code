package workflow

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/globulario/sensei-code/internal/evidence"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/globulario/sensei-code/internal/agent"
	"github.com/globulario/sensei-code/internal/authority"
	"github.com/globulario/sensei-code/internal/behavioral"
	"github.com/globulario/sensei-code/internal/broker"
	"github.com/globulario/sensei-code/internal/candidate"
	"github.com/globulario/sensei-code/internal/config"
	"github.com/globulario/sensei-code/internal/decision"
	"github.com/globulario/sensei-code/internal/derived"
	"github.com/globulario/sensei-code/internal/event"
	"github.com/globulario/sensei-code/internal/finding"
	"github.com/globulario/sensei-code/internal/gitx"
	"github.com/globulario/sensei-code/internal/provider"
	"github.com/globulario/sensei-code/internal/publish"
	"github.com/globulario/sensei-code/internal/report"
	"github.com/globulario/sensei-code/internal/roles"
	"github.com/globulario/sensei-code/internal/runreceipt"
	"github.com/globulario/sensei-code/internal/sensei"
	"github.com/globulario/sensei-code/internal/session"
	"github.com/globulario/sensei-code/internal/taskstate"
	"github.com/globulario/sensei-code/internal/validation"
)

type Engine struct {
	Repo      gitx.Repo
	Config    config.Config
	Bus       *event.Bus
	Store     *session.Store
	SessionID string

	mu sync.Mutex
	// reviewLegFailures records, per task, the participants that failed the
	// independent-review leg for a candidate, so none of them is selected to
	// implement the candidate it could not judge.
	reviewLegFailures map[string]map[string]*roles.ReviewUnobtainable
	pending           map[string]chan string
	// notes holds guidance the human typed while a task was running, keyed by
	// task. It is a queue rather than an interrupt: a worker mid-cycle cannot be
	// spoken to, so the guidance waits for the next boundary where it can
	// actually be read.
	notes map[string][]string
	// stops holds one cancel per running governed task, so the human can end a
	// run they no longer want. Assisted turns are not registered: a
	// conversation has nothing to withdraw.
	stops map[string]context.CancelFunc
	// observing records which tasks entered through the observation lane.
	//
	// Kept on the engine rather than passed through the plan, for the same
	// reason ActionStage is not a provider field: the lane is a property of how
	// the task was submitted, and anything a plan could set is a claim.
	observing map[string]bool
	// objectives records what each task was asked to do and what established
	// that anyone asked. Kept beside observing and for the same reason: it is a
	// property of how the task was submitted, and a plan that could set it
	// would be making a claim rather than carrying a fact.
	objectives map[string]Objective
	// supplied holds the plan handed in for tasks that entered through
	// SubmitGovernedWithPlan. Absence means the architect authored the bound.
	supplied map[string]SuppliedPlan
	// prospective holds, per task, the prospective grants the router read, so
	// the post-creation inspection checks the created file against the same
	// facts about the covering surface that authorized it.
	prospective map[string][]prospectiveGrant
	// unprovenScope marks tasks whose durable authority question predates scope
	// preservation, so the rendezvous refuses to let it authorize work.
	unprovenScope map[string]bool
	// graphs records, per task, the awareness graph the start gate verified,
	// as the MCP binding every agent in that task is launched with.
	//
	// Kept on the engine and set only by the gate, so the binding an agent
	// receives is the one the engine admitted and not one a plan, a prompt or
	// a user's global config could substitute. The first foreign-repository run
	// had the engine on one graph and the architect on another, silently.
	graphs map[string]*agent.GraphBinding
	// architects records, per task, the provider that actually supplied the
	// architecture answer -- which with a fallback roster is not necessarily the
	// configured first entry. Every record that names the deciding party reads
	// it, so a roster walk cannot leave a plan attributed to a party that did
	// not write it.
	architects map[string]string
	// findings holds what each observation established, so a caller may open
	// repair work from it. Holding evidence is not holding authority: a repair
	// opened from one enters the ordinary governed path with nothing carried
	// over except the objective text.
	findings map[string][]finding.Finding
	// routings holds what the authority router read when it decided each task,
	// kept because two later decisions ask different questions of the same
	// evidence: how adversarially the candidate must be judged, and whether the
	// change is routine at all.
	//
	// It is recorded at routing time rather than re-derived, because a second
	// preflight would describe a possibly-moved graph while appearing to
	// describe the moment the plan was authorised.
	//
	// Keyed by task and then by the plan attempt that was routed: a routing is
	// plan-local, and a revision that is routed and never adopted must not
	// leave its evidence standing for the operative plan (routingFor).
	routings map[string]map[string]routingRecord
	// timedOut records that a task's cancellation was a deadline, so the
	// terminal can distinguish an expired budget from a human withdrawal.
	timedOut map[string]bool
	// admitted holds, per task, its one admitted Run or Resume
	// (admitInvocation): the live one, or the last one once it has ended.
	// Each owns its context and its failure; none is shared or reused.
	admitted map[string]*invocation
	// runs holds, per task, the handle of the one run submitted for it
	// (RunAttempt, claimRun), created on first use and never replaced.
	runs map[string]*invocation
	// recordGates serializes, per task, every emission's failure check,
	// append, failure fence and publication (record). One per task, created
	// on first use and never replaced.
	recordGates map[string]chan struct{}
	// receipts holds what each task has MEASURED so far, recorded at the moment
	// of measurement rather than reconstructed at the end. See receipt.go.
	receipts map[string]*receiptFacts
	// invocations holds each implementer invocation of a task, settled before
	// any routing read it. In memory only: persistence is not this record's job.
	invocations map[string][]settledInvocation
	// completions holds each task's live review-cycle completion obligation
	// (implementer_incomplete.go). In memory only: crossing process death is
	// not this record's job.
	completions map[string]*cycleCompletion
	// closures counts gap-closure rounds already spent on one condition within
	// one task, so a gap that does not actually close cannot loop forever.
	//
	// Keyed by task and condition rather than by task alone: a run may
	// legitimately meet several different gaps, and spending one budget across
	// all of them would send the second gap straight to a human because the
	// first one used the attempts.
	closures map[string]int
	// premises are the engine-issued receipts for the knowledge gaps each task
	// has met, the identity the closure budget is spent against. See
	// premise.go.
	premises map[string][]*premiseReceipt
	// resolutions is P9: one AuthorityResolution per GapIdentity per task,
	// the single place every routing site asks whether a gap is settled. See
	// authority.go.
	resolutions map[string]*taskResolutions
	// testEdits are the existing-test edit grants the router read per task
	// (M2.2): operational authority, kept apart from coverage by type.
	testEdits map[string][]testEditGrant
	// coverageWorlds is the world each task's coverage was computed in, so the authored
	// pass cannot resolve a second one.
	coverageWorlds map[string]string
	// attempts is, per task, the plan attempt routing most recently began and
	// the one that is operative. See planAttemptID.
	attempts map[string]*taskPlanAttempts
	// authorityGates is, per task, the boundary an execution-service effect
	// and the authority it was revalidated against share (authorityGate,
	// execservice.go). Created on first use and never replaced.
	authorityGates map[string]*sync.RWMutex
	// openReviews is, per task, the unanswered part of the last non-accepting
	// verdict, bound to the candidate digest and evidence it was raised on.
	// It survives a worker handoff, which is the moment the reviewer changes.
	openReviews map[string]openReview
	// reviewAttempts counts reviews per task across every worker, so the
	// record has one sequence a handoff does not restart.
	reviewAttempts map[string]int
	// advisoryObligations holds, per task, the adversarial-review obligations
	// an advisory verdict did NOT discharge.
	//
	// Kept so the obligation survives the verdict that failed to satisfy it. An
	// advisory ACCEPT ends the review loop functionally, and the thing that
	// must not follow is a receipt that reads as though somebody independent
	// looked. These entries travel into the task's open findings.
	advisoryObligations map[string][]string

	// Runners resolves which adapter answers as a role. Nil means the provider
	// command line, which is every path today; see runners.go for why a
	// resolver's refusal is never recovered from by building the CLI anyway.
	Runners RunnerResolver

	// Attestations is where recorded human overrides are read from. Nil means
	// none can be found, which is the right answer for a workspace that has no
	// store: an override nobody recorded does not exist. Reading only -- the
	// engine can never write one, which is what keeps an override a human act.
	Attestations AttestationSource
}

// closureBudget is how many rounds one condition gets to close its own gap.
//
// One. A second round on the identical condition means the first produced
// nothing the router could see, and repeating it burns provider calls to
// re-derive the same non-answer. When it is spent the gap is reported as
// unclosed and the question becomes a human's — honestly, and naming what was
// attempted.
const closureBudget = 1

// bindGraph records the graph the start gate verified for a task.
//
// Built from the engine's OWN MCP command and the workspace status it just
// decoded, so by construction it names the graph the engine reached. Every
// agent request for the task carries it, and each provider is launched so it
// can reach this graph and no other.
func (e *Engine) bindGraph(ctx context.Context, taskID string, start certifiedStart) {
	b := &agent.GraphBinding{
		Command: e.Config.Sensei.Command,
		Args:    append([]string(nil), e.Config.Sensei.Args...),
		Domain:  start.Domain(),
	}
	// THE IDENTITY COMES FROM THE EVALUATION THAT CERTIFIED THE START.
	//
	// It used to be read from the workspace status, decoded into the generic
	// Authority type -- which HAS a GraphBuildCommit field, so it compiled and
	// looked right. But sensei.workspace.identity.v1 deliberately projects a
	// bounded authority that does not carry that field, so the decode produced
	// "" every time. Downstream, ArchitectureBinding requires ^[0-9a-f]{40}$
	// and refused every architect turn, reporting a missing graph identity for
	// a graph whose identity was sitting in the other surface the gate had
	// already decoded.
	//
	// One evaluation now owns both facts. certifiedStart cannot be constructed
	// outside certifyStart, so a binding built from it is a binding the gate
	// vouched for -- and there is no second graph evaluation to disagree with.
	//
	// Non-canonical is NOT installed and NOT repaired. A published commit
	// identity is the full object id; an abbreviation names a commit only
	// probabilistically and cannot be compared for equality. Expanding one here
	// would invent the very certainty the binding exists to carry, so the
	// identity is left empty and the reason is said out loud. Everything that
	// needs it then refuses, which is the honest outcome.
	commit := strings.TrimSpace(start.GraphBuildCommit())
	switch {
	case commit == "":
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
			"the certified start carried no graph build commit; this task has no graph identity "+
				"and any turn that requires one will refuse", nil))
	case !canonicalCommit(commit):
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
			fmt.Sprintf("the certified start carried %q as a graph build commit, which is not a canonical "+
				"40-character object id; it is refused rather than expanded, so this task has no graph identity", commit), nil))
	default:
		b.Digest = commit
	}

	e.mu.Lock()
	if e.graphs == nil {
		e.graphs = map[string]*agent.GraphBinding{}
	}
	e.graphs[taskID] = b
	e.mu.Unlock()
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
		fmt.Sprintf("graph binding for every agent in this task: domain %s, build %s, via %s %s",
			b.Domain, short12(b.Digest), b.Command, strings.Join(b.Args, " ")), nil))
}

// bindGraphDomainOnly records the Sensei command and domain for a lane that has
// no start gate.
//
// The assisted lane is conversational: it consults Sensei but certifies no
// start, so no evaluation has vouched for a graph generation on its behalf. It
// therefore gets no graph identity, and that is a statement rather than an
// omission -- the workspace contract does not own graph_build_commit, and
// taking one from anywhere else would be the substitution this repair removed.
func (e *Engine) bindGraphDomainOnly(taskID string, ws sensei.WorkspaceStatus) {
	b := &agent.GraphBinding{
		Command: e.Config.Sensei.Command,
		Args:    append([]string(nil), e.Config.Sensei.Args...),
		Domain:  ws.Binding.RepositoryDomain,
	}
	e.mu.Lock()
	if e.graphs == nil {
		e.graphs = map[string]*agent.GraphBinding{}
	}
	e.graphs[taskID] = b
	e.mu.Unlock()
}

// graphFor is the binding an agent request carries. Nil only before the gate
// has run, which for a governed task is never.
func (e *Engine) graphFor(taskID string) *agent.GraphBinding {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.graphs[taskID]
}

func short12(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	if s == "" {
		return "(none)"
	}
	return s
}

// spendClosure records an attempt at one gap and reports whether the budget
// allowed it.
//
// gap is the premise receipt's ID (premise.go): the engine's own identity for
// the question, carried through the closure loop. Keying on the condition
// text let a paraphrase buy a fresh round (sensei-code#97).
func (e *Engine) spendClosure(taskID, gap string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closures == nil {
		e.closures = map[string]int{}
	}
	key := taskID + "\x00" + gap
	// A receipt with no ID was issued to no episode (an ambiguous coverage
	// observation, premiseReceiptFor): it has no budget to spend.
	if gap == "" || e.closures[key] >= closureBudget {
		return false
	}
	e.closures[key]++
	return true
}

// P9 (AuthorityResolution, authority.go) is kept by the engine rather than the
// router: the router decides a route from Sensei's evidence and reads no
// store, while whether a gap is settled for this task is a fact about the
// task's own authority record.

// gapResolutions returns the task's P9 state, reading the task's canonical
// member history (session.Store.TaskHistory) into it the first time it is
// asked for. The record is read outside the lock.
//
// Only the task's lineage members are read: a correctly framed answer,
// question or plan transition a foreign session wrote settles, opens and
// scopes nothing (RULING-216). A history that cannot be read or projected
// leaves the state UNHYDRATED with its typed refusal in unavailable -- never
// an empty ledger marked read -- and is read again by the next caller.
func (e *Engine) gapResolutions(taskID string) *taskResolutions {
	e.mu.Lock()
	tr := e.resolutions[taskID]
	hydrated := tr != nil && tr.hydrated
	e.mu.Unlock()
	if hydrated {
		return tr
	}
	var (
		history []event.Event
		failed  error
	)
	if e.Store != nil {
		history, failed = e.memberHistory(taskID)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.resolutions == nil {
		e.resolutions = map[string]*taskResolutions{}
	}
	tr = e.resolutions[taskID]
	if tr == nil {
		tr = &taskResolutions{byKey: map[string]*AuthorityResolution{}}
		e.resolutions[taskID] = tr
	}
	if tr.hydrated {
		return tr
	}
	if failed != nil {
		tr.unavailable = failed
		return tr
	}
	tr.hydrated, tr.unavailable = true, nil
	// The record's answer scope, read by the one reader answeredConditions
	// also uses; this process's later starts and transitions are added to it
	// as they are recorded (notePlanAttemptStarted, noteOperativeTransition).
	scope, epochAt := answerScopeOf(taskID, history)
	tr.answerScope = scope
	for i, ev := range history {
		if ev.TaskID != taskID {
			continue
		}
		switch ev.Kind {
		case event.AuthorityResolved:
			var res resolvedAuthority
			// A recorded answer about a coverage gap installs no historical
			// authority: no canonical episode is recorded with it, so nothing
			// proves which question it answered (RULING-181). It stays in the
			// record as evidence and settles nothing here.
			if json.Unmarshal(ev.Payload, &res) == nil && res.Gap != nil && res.Gap.Identified() && !isCoverageGapKind(res.Gap.Kind) {
				tr.settle(*res.Gap, res.Outcome, res.PlanAttemptID, epochAt[i])
			}
		case event.WorkflowAwaitingAuthority:
			var q DeferredAuthority
			if json.Unmarshal(ev.Payload, &q) == nil && q.Gap != nil && q.Gap.Identified() {
				r := tr.entry(*q.Gap)
				// A deferred coverage question restores its identity as open,
				// so it still stands against every other route, and as
				// restored: it carries no episode this process can
				// authenticate, so it is preserved unresolved and never asked
				// (unauthenticatedCoverageRestore).
				if isCoverageGapKind(q.Gap.Kind) {
					r.restored = true
				}
				// The deferred question is already the human-owned form of the
				// gap, so that is what a consumer re-asks.
				r.Routing = Routing{Route: RouteHuman, Condition: q.Condition, Gap: *q.Gap}
				r.Observed = true
				if q.PlanAttemptID != "" {
					tr.observe(*q.Gap, q.PlanAttemptID)
				}
			}
		}
	}
	return tr
}

// taskHistoryRefusal is the typed refusal of a task whose P9 state cannot be
// read from its canonical member history, or nil once it has been. It is the
// gate every invocation passes before anything decides from that state
// (execute, ResumeTask), so no routing, settlement, restoration or answer
// consumption reads an unknown history as an empty one. The refusal is a
// RestorationRefusal: the invocation ends, and the task and its record are
// preserved.
//
// A state that was read and later recorded unavailable
// (noteTaskHistoryUnavailable) is re-established here, at the next
// invocation's entry, only by a fresh read that projects.
func (e *Engine) taskHistoryRefusal(taskID string) error {
	tr := e.gapResolutions(taskID)
	e.mu.Lock()
	failed, hydrated := tr.unavailable, tr.hydrated
	e.mu.Unlock()
	if failed != nil && hydrated && e.Store != nil {
		if _, err := e.memberHistory(taskID); err == nil {
			e.mu.Lock()
			tr.unavailable = nil
			e.mu.Unlock()
			return nil
		} else {
			failed = err
		}
	}
	if failed == nil {
		return nil
	}
	var refusal *RestorationRefusal
	if errors.As(failed, &refusal) {
		return failed
	}
	return taskHistoryRestorationRefusal(taskID, failed)
}

// noteTaskHistoryUnavailable records that a read of the task's canonical
// member history failed after its P9 state was read: the state the task was
// routed on can no longer be shown to be its history, and every caller that
// decides from it refuses (historyUnavailable) until the next invocation
// re-establishes it (taskHistoryRefusal).
func (e *Engine) noteTaskHistoryUnavailable(taskID string, err error) {
	tr := e.gapResolutions(taskID)
	e.mu.Lock()
	defer e.mu.Unlock()
	tr.unavailable = err
}

// historyUnavailable is the task's recorded unavailable history as its typed
// refusal, or nil. It reads the state and never re-reads the record: a later
// read that succeeds does not erase a failure a decision in flight observed.
func (e *Engine) historyUnavailable(taskID string) error {
	e.mu.Lock()
	tr := e.resolutions[taskID]
	var failed error
	if tr != nil {
		failed = tr.unavailable
	}
	e.mu.Unlock()
	if failed == nil {
		return nil
	}
	var refusal *RestorationRefusal
	if errors.As(failed, &refusal) {
		return failed
	}
	return taskHistoryRestorationRefusal(taskID, failed)
}

// restorationSubjectTaskHistory names a task history a resume or run could
// not project onto the task's canonical session lineage.
const restorationSubjectTaskHistory = "task-session-history"

// taskHistoryRestorationRefusal is the typed refusal for a task whose history
// could not be read or projected (session.ErrTaskHistoryUnavailable): a
// RestorationRefusal, as every restoration owner reads it, that keeps its
// cause.
// memberHistory is the task's canonical member history for an
// authority-bearing reader (gapResolutions, answeredConditions,
// authorityDecisions). A record that does not exist proves nothing about
// what the task decided, so it is the typed refusal exactly as a record that
// cannot be read or projected is -- never an empty, authoritative history.
func (e *Engine) memberHistory(taskID string) ([]event.Event, error) {
	h, err := e.Store.TaskHistory(taskID)
	if err != nil {
		return nil, err
	}
	if !h.Recorded {
		return nil, fmt.Errorf("the session record holding task %s does not exist, so what it decided is unknown: %w",
			taskID, os.ErrNotExist)
	}
	return h.Members, nil
}

func taskHistoryRestorationRefusal(taskID string, cause error) error {
	return &taskHistoryUnavailable{RestorationRefusal: &RestorationRefusal{TaskID: taskID, Subject: restorationSubjectTaskHistory,
		Instrument: RestorationInstrumentRecord, Binding: RestorationRecordUnreadable,
		Detail: "the task's history is not available as its canonical session lineage: " + cause.Error() +
			"; no answer, plan, grant, gap or obligation is restored from it"}, cause: cause}
}

// taskHistoryUnavailable is a RestorationRefusal about a task's history,
// carrying the typed cause it was refused for.
type taskHistoryUnavailable struct {
	*RestorationRefusal
	cause error
}

func (u *taskHistoryUnavailable) Unwrap() []error { return []error{u.RestorationRefusal, u.cause} }

// notePlanAttemptStarted adds a durably started attempt to the task's answer
// scope: an answer naming it may be consumed (answerScope).
func (e *Engine) notePlanAttemptStarted(taskID, id string) {
	tr := e.gapResolutions(taskID)
	e.mu.Lock()
	defer e.mu.Unlock()
	if tr.answerScope.started == nil {
		tr.answerScope.started = map[string]bool{}
	}
	tr.answerScope.started[id] = true
}

// noteOperativeTransition closes the task's current resolution: attempt was
// recorded as operative, and no answer given before it is consumed by a
// routing of any other attempt after it (answerScope).
func (e *Engine) noteOperativeTransition(taskID, attempt string) {
	tr := e.gapResolutions(taskID)
	e.mu.Lock()
	defer e.mu.Unlock()
	tr.answerScope.transition(attempt)
}

// observeGap records a RouteCloseGap observation of an identified gap and
// returns the identity's resolution. It is the structural operation both
// routing sites call immediately after routing, before any closure budget is
// spent and before any answered-condition history is consulted.
//
// An unsettled identity becomes open again here even if a later plan had
// stopped reporting it; a settled one stays settled.
func (e *Engine) observeGap(taskID string, routing Routing) AuthorityResolution {
	if !routing.ClosesGap() || !routing.Gap.Identified() || !routing.Gap.validBinding() {
		return AuthorityResolution{}
	}
	tr := e.gapResolutions(taskID)
	pending := e.pendingPlanAttempt(taskID).ID
	e.mu.Lock()
	defer e.mu.Unlock()
	// A distinct qualified question over an episode's identity neither
	// rewrites the episode's state nor is recorded as it: it is recorded under
	// its own canonical identity (canonicalQuestion), which bindEpisode has
	// already given every routing register observes. No coverage question is
	// acted upon without a ledger entry of its own.
	routing.Gap = canonicalQuestion(routing.Gap)
	r := tr.entry(routing.Gap)
	if routing.Gap.Opening != nil {
		// A later form of the episode: its current state is this one, asking
		// the question the episode opened with.
		semantics := r.Gap.Semantics
		r.hold()
		r.Gap = routing.Gap
		r.Gap.Semantics = semantics
	}
	r.Routing = routing
	r.Observed = true
	if isCoverageGapKind(routing.Gap.Kind) && r.Disposition == nil {
		// A coverage episode opened by this routing: the router rendered its
		// scope from the typed disposition, whose unresolved members it is.
		r.Disposition = &GapDisposition{Kind: routing.Gap.Kind, Unresolved: append([]string(nil), routing.Gap.Scope...),
			Settled: map[string]gapSettlement{}}
	}
	tr.observe(routing.Gap, pending)
	return tr.view(routing.Gap.Key(), pending)
}

// questionOwner is the plan attempt a question about gap is ABOUT, and so the
// one that owns its answer: the attempt whose routing raised that gap last --
// which is not the pending attempt when a differently shaped plan (an
// escalation the graph certifies) is routed while a non-coverage gap stands
// and the gap's own question is asked. A coverage episode is re-evaluated, and
// so observed, by every routing that decides it (reconcileCoverageGaps), so
// its question is about the attempt currently routing it -- never the one that
// opened it. A question about no gap, or about one no attempt in this record
// raised, is about the attempt routing has pending.
func (e *Engine) questionOwner(taskID string, gap GapIdentity) string {
	pending := e.pendingPlanAttempt(taskID).ID
	if !gap.Identified() {
		return pending
	}
	tr := e.gapResolutions(taskID)
	e.mu.Lock()
	defer e.mu.Unlock()
	if by := tr.observedBy[gap.Key()]; by != "" {
		return by
	}
	return pending
}

// observeGapAbsence records that a modifying plan re-evaluated an identity's
// whole scope, at its world, and did not report it. The identity becomes
// inactive for that observation and nothing else: it is neither erased nor
// settled, and the next observation of it opens it again.
//
// An inspect plan re-evaluates nothing it would change, so it records nothing.
//
// reconciled are the identities a same-identity typed re-evaluation has
// already disposed of in this routing (reconcileCoverageGaps). Their
// disposition stands and is not projected over: absence observation must not
// erase an identity before -- or instead of -- the re-evaluation that decides
// whether it is settled, narrowed or still open (DF-30, ruling 177).
func (e *Engine) observeGapAbsence(taskID, world string, routing Routing, d architectureDecision, reconciled ...string) {
	if planMode(d.Mode) != ModeModify {
		return
	}
	planned := make(map[string]bool, len(d.Files))
	for _, f := range normalizeEpisodeScope(d.Files) {
		planned[f] = true
	}
	skip := make(map[string]bool, len(reconciled))
	for _, key := range reconciled {
		skip[key] = true
	}
	tr := e.gapResolutions(taskID)
	pending := e.pendingPlanAttempt(taskID).ID
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, key := range tr.order {
		r := tr.byKey[key]
		if skip[key] || !tr.view(key, pending).Open() || r.Gap.World != world || (routing.ClosesGap() && routing.Gap.Key() == key) {
			continue
		}
		scope := normalizeEpisodeScope(r.Gap.Scope)
		covered := len(scope) != 0
		for _, f := range scope {
			covered = covered && planned[f]
		}
		if covered {
			r.Observed = false
		}
	}
}

// registerRouting is the one P9 sequence every routing site runs on a routing
// it has just obtained, in the order the DF-30 lifecycle requires (ruling 177):
//
//  1. the routing's own coverage gap, if any, is bound to the episode it
//     continues (bindEpisode);
//  2. every coverage episode of this task this routing can decide -- each
//     still open, and the one step 1 bound -- is re-evaluated as the same
//     identity, from this routing's facts, by the one typed owner
//     (reconcileCoverageGaps);
//  3. the routing's own gap, in its re-evaluated form, is observed
//     (observeGap);
//  4. only then, where the site projects absence at all, are identities the
//     plan no longer reports made inactive -- never one step 2 disposed of.
//
// A routing that would grant while a re-evaluated coverage identity is still
// open is contradictory route state, and the canonical decision is the open
// gap: the same answer the escalation route gives through openGap.
func (e *Engine) registerRouting(taskID, world string, routing Routing, action Action, scoped sensei.PreflightDecision, d architectureDecision, projectAbsence bool) (Routing, AuthorityResolution) {
	return e.register(taskID, world, routing, action, scoped, d, projectAbsence, routing.Granted())
}

// registerAuthorizedRouting is registerRouting for the routing a recorded human
// authorization leaves: every route that does not itself close a gap continues
// to a worker, whatever it was before the answer -- a human-owned route the
// answer satisfied included. So a re-evaluated coverage identity still open
// outranks it exactly as it outranks a grant; the pre-authorization route value
// never decides continuation (DF-30, ruling 80).
func (e *Engine) registerAuthorizedRouting(taskID, world string, routing Routing, action Action, scoped sensei.PreflightDecision, d architectureDecision) (Routing, AuthorityResolution) {
	return e.register(taskID, world, routing, action, scoped, d, false, !routing.ClosesGap())
}

// register is the sequence both share; continues says whether routing, as
// obtained, would let the plan reach a worker.
//
// A coverage gap the routing reports is first bound to the episode it
// continues (bindEpisode), so the re-evaluation below decides that episode --
// narrowed, widened, reopened or closed in place -- and never opens a second
// identity for the same unresolved condition.
func (e *Engine) register(taskID, world string, routing Routing, action Action, scoped sensei.PreflightDecision, d architectureDecision, projectAbsence, continues bool) (Routing, AuthorityResolution) {
	routing = e.bindEpisode(taskID, routing)
	routing, reconciled, open, stillOpen := e.reconcileCoverageGaps(taskID, world, routing, action, scoped, d)
	resolution := e.observeGap(taskID, routing)
	if projectAbsence {
		e.observeGapAbsence(taskID, world, routing, d, reconciled...)
	}
	if continues && stillOpen {
		return open.Routing, open
	}
	return routing, resolution
}

// reconcileCoverageGaps re-evaluates, as the SAME identity, every coverage
// episode of this task at this world that this routing can decide: each one
// still open, and the one this routing's own coverage gap continues
// (bindEpisode), through disposeCoverageGap and renderCoverageGap (DF-30,
// rulings 79 C, 80, 176 and 177). It is the one place an episode's membership
// changes:
//
//   - a member the modifying plan no longer names is withdrawn -- not settled;
//     the plan stopped depending on it -- and a plan naming none of an
//     episode's members leaves that episode inactive, never settled;
//   - every other member is decided by the one typed owner, from this
//     routing's facts; for the routing's own episode the members it reports
//     are joined to the ones the episode still holds, so a narrower or wider
//     report narrows or widens the episode and never drops an unresolved
//     member it did not re-decide;
//   - every member settled or withdrawn: the episode closes (inactive);
//   - otherwise its current Gap, Routing and Disposition are re-rendered here,
//     under the key it opened with, and its live question is about the
//     attempt routing it now (observe).
//
// Missing probe, presence or grant data settles nothing, so a re-evaluation
// over an unprobed action preserves every member. The routing returned is the
// routing's own gap in its re-rendered form; the keys returned are the
// identities disposed of here; open is the first OTHER one left open.
func (e *Engine) reconcileCoverageGaps(taskID, world string, routing Routing, action Action, _ sensei.PreflightDecision, d architectureDecision) (_ Routing, reconciled []string, open AuthorityResolution, stillOpen bool) {
	if planMode(d.Mode) != ModeModify || world == "" {
		return routing, nil, AuthorityResolution{}, false
	}
	// Which files the modifying plan currently names is the Action's fact,
	// like every other fact this re-evaluation applies: the decision supplies
	// only the mode.
	planned := make(map[string]bool, len(action.Files))
	for _, f := range normalizeEpisodeScope(action.Files) {
		planned[cleanPlannedPath(f)] = true
	}
	tr := e.gapResolutions(taskID)
	pending := e.pendingPlanAttempt(taskID).ID
	e.mu.Lock()
	defer e.mu.Unlock()
	ownKey := ""
	if routing.ClosesGap() && isCoverageGapKind(routing.Gap.Kind) && routing.Gap.World == world {
		// The routing's gap is this episode observed again only when it asks
		// the episode's question (bindEpisode); a distinct qualified question
		// over the same identity leaves the episode to be decided as any
		// other, by its own requirement over its own members.
		if _, ok := tr.episodeEntry(routing.Gap); ok {
			ownKey = routing.Gap.Key()
		}
	}
	var left []string
	for _, key := range tr.order {
		r := tr.byKey[key]
		own := key == ownKey
		if !isCoverageGapKind(r.Gap.Kind) || r.Gap.World != world {
			continue
		}
		if v := tr.view(key, pending); v.Settled || (!own && !v.Open()) {
			continue
		}
		sem, ok := r.Gap.episodeSemantics()
		if !ok {
			// No question of its own to decide it by: preserved exactly as
			// it stands -- nothing settled, narrowed, withdrawn or
			// re-rendered -- and disposed of here, so absence projection
			// cannot deactivate it either.
			reconciled = append(reconciled, key)
			if !own {
				left = append(left, key)
			}
			continue
		}
		// The episode's members are its own, not the routing's disposition:
		// for its own routing, the members that routing reports (in its
		// order), then every member the episode has held -- its current
		// scope, its opening and each recorded step -- that the plan names.
		// ALL of them are decided below, from this routing's facts, by the
		// episode's requirement: a member an earlier Action settled is not
		// settled now unless this Action settles it again, and none is
		// carried into Unresolved because a later preflight's question left
		// it open.
		var members, withdrawn []string
		seen := map[string]bool{}
		if own {
			for _, f := range routing.Gap.Scope {
				if c := cleanPlannedPath(f); c != "." && !seen[c] {
					seen[c] = true
					members = append(members, c)
				}
			}
		}
		for _, c := range r.members() {
			if seen[c] {
				continue
			}
			seen[c] = true
			if planned[c] {
				members = append(members, c)
			} else {
				withdrawn = append(withdrawn, c)
			}
		}
		if own && r.Gap.Kind != gapCoverageUnexamined {
			// A region episode the routing observes again is about the
			// region's architectural files, and which of them it still lacks
			// is the episode's question, not the routing's: the ones the
			// routing settled under its own requirement are decided again
			// under the episode's, so a member only a looser question settled
			// stays in the episode, and a member settled under both narrows
			// it -- and its condition -- exactly as at the opening.
			for _, f := range action.architecturalFiles() {
				if c := cleanPlannedPath(f); c != "." && !seen[c] {
					seen[c] = true
					members = append(members, c)
				}
			}
		}
		if !own && len(members) == 0 && len(withdrawn) == 0 {
			continue
		}
		// Every member is decided from this routing's facts -- presence,
		// examination, derivation, prospective units -- against the episode's
		// OWN requirement: the routing's preflight never supplies the
		// question. A routing bound to the episode asks it no question of its
		// own (an unqualified one, or the episode's), and any derivation that
		// satisfies a qualified requirement satisfies an unqualified one, so a
		// member that routing reports unresolved is unresolved here too.
		disposition := disposeCoverageGap(r.Gap.Kind, members, action, sem.Requirement)
		disposition.Withdrawn = withdrawn
		reconciled = append(reconciled, key)
		r.Disposition = &disposition
		if !disposition.Open() {
			r.Observed = false
			continue
		}
		current := r.Routing
		if own || disposition.Narrowed() || !scopesEqual(normalizeEpisodeScope(disposition.Unresolved), normalizeEpisodeScope(r.Gap.Scope)) {
			current = renderCoverageGap(disposition, sem)
			current.Gap.Subject, current.Gap.World, current.Gap.Question = r.Gap.Subject, world, r.Gap.Question
			current.Gap.Opening = episodeOf(current.Gap, r)
			if own {
				current.Blast, current.Gate, current.ClaimGap = routing.Blast, routing.Gate, routing.ClaimGap
			}
			r.hold()
			r.Gap, r.Routing = current.Gap, current
		}
		if own {
			routing = current
			continue
		}
		// Re-evaluated by this routing and still open: the attempt routing
		// it now is the one its live question is about (observe).
		tr.observe(r.Gap, pending)
		left = append(left, key)
	}
	for _, key := range left {
		if v := tr.view(key, pending); v.Open() {
			return routing, reconciled, v, true
		}
	}
	return routing, reconciled, AuthorityResolution{}, false
}

// episodeOf is the opening a form of the episode r carries: nil when the form
// is the one the episode opened as, the episode's opening otherwise.
func episodeOf(g GapIdentity, r *AuthorityResolution) *GapOpening {
	opening := r.opening()
	g.Opening = nil
	if g.Key() == opening.identity().Key() {
		return nil
	}
	return &opening
}

// opening is the immutable form the episode r opened as.
func (r *AuthorityResolution) opening() GapOpening {
	if r.Gap.Opening != nil {
		return *r.Gap.Opening
	}
	scope := append([]string(nil), r.Gap.Scope...)
	sort.Strings(scope)
	// The episode's question is bound into its opening, so every later form
	// of it carries the payload it must ask by (validBinding).
	return GapOpening{Kind: r.Gap.Kind, Subject: r.Gap.Subject, Scope: scope, World: r.Gap.World, Question: r.Gap.Question, Semantics: r.Gap.Semantics}
}

// bindEpisode is routing with its coverage gap bound to the episode it
// continues, BEFORE any ledger entry is looked up for it.
//
// The rule is the one continuation discriminator (episodeLineage.continuation)
// the closure budget also selects by: the retried actor may change its plan;
// it may not thereby change the episode's identity. Its qualified question is
// canonical first (canonicalQuestion), so a distinct qualified requirement is
// never folded into another's episode. Among the task's unsettled episodes:
//
//   - a gap whose own key is an episode's is that episode, as it opened;
//   - otherwise the first episode it continues -- the same members, fewer,
//     more, or moved onto one the episode has ever held -- is that episode
//     observed again: its key, its ledger position, its budget;
//   - a gap naming NO files continues the one compatible episode only when
//     there is exactly one; with several it is Ambiguous -- bound to none,
//     opening none, merging none -- and fails closed (validBinding).
//
// An episode a human answer settled is terminal and is not continued by a
// different scope; a gap over files no episode concerns is a different
// question.
func (e *Engine) bindEpisode(taskID string, routing Routing) Routing {
	if !routing.ClosesGap() || !isCoverageGapKind(routing.Gap.Kind) || routing.Gap.Opening != nil {
		return routing
	}
	tr := e.gapResolutions(taskID)
	pending := e.pendingPlanAttempt(taskID).ID
	e.mu.Lock()
	defer e.mu.Unlock()
	routing.Gap = canonicalQuestion(routing.Gap)
	bind := func(r *AuthorityResolution) Routing {
		// The episode's question, not this routing's: a later preflight
		// observes the episode again; it does not re-ask it.
		routing.Gap.Question = r.opening().Question
		routing.Gap.Semantics = r.Gap.Semantics
		routing.Gap.Opening = episodeOf(routing.Gap, r)
		return routing
	}
	degenerate := len(normalizeEpisodeScope(routing.Gap.Scope)) == 0
	if r, own := tr.byKey[routing.Gap.Key()]; own && !degenerate {
		return bind(r)
	}
	var compatible []*AuthorityResolution
	for _, key := range tr.order {
		r := tr.byKey[key]
		if !isCoverageGapKind(r.Gap.Kind) || tr.view(key, pending).Settled {
			continue
		}
		switch r.lineage().continuation(routing.Gap) {
		case episodeUnrelated:
		case episodeDegenerate:
			compatible = append(compatible, r)
		default:
			return bind(r)
		}
	}
	switch len(compatible) {
	case 0:
		return routing
	case 1:
		return bind(compatible[0])
	}
	routing.Gap.Ambiguous = true
	return routing
}

// plannedPresence is which planned files the pinned world's tree confirms
// present, and which it confirms absent. A file whose read fails for any other
// reason is in neither: an unanswered read is not absence (errNotAtWorld).
func (e *Engine) plannedPresence(ctx context.Context, taskID string, planned []string) (present, absent []string) {
	world := strings.TrimSpace(e.governedBase(taskID))
	if world == "" || strings.TrimSpace(e.Repo.Root) == "" {
		return nil, nil
	}
	read := gitShowAt(e.Repo.Root)
	for _, f := range planned {
		c := cleanPlannedPath(f)
		_, err := read(ctx, world, c)
		switch {
		case err == nil:
			present = append(present, c)
		case confirmedMissing(err):
			absent = append(absent, c)
		}
	}
	return present, absent
}

// prospectiveUnitsFor is the prospective authority RECORDED for the plan
// attempt routing has pending, projected into its canonical authority units.
func (e *Engine) prospectiveUnitsFor(taskID string, d architectureDecision) []prospectiveUnit {
	attempt := e.pendingPlanAttempt(taskID)
	rec, _ := e.recordedGrants(taskID, attempt.ID)
	return prospectiveAuthorityUnits(attempt, d.ProspectiveSurfaces, d.Files, rec)
}

// settleGap is an explicit authority answer about exactly this identity, given
// about the attempt routing has pending.
func (e *Engine) settleGap(taskID string, gap GapIdentity, outcome authority.Outcome) {
	e.settleGapFor(taskID, gap, outcome, e.pendingPlanAttempt(taskID).ID)
}

// settleGapFor is an explicit authority answer about exactly this identity,
// owned by the plan attempt the question was asked about.
func (e *Engine) settleGapFor(taskID string, gap GapIdentity, outcome authority.Outcome, owner string) {
	if !gap.Identified() || !gap.validBinding() {
		return
	}
	tr := e.gapResolutions(taskID)
	e.mu.Lock()
	defer e.mu.Unlock()
	tr.settle(gap, outcome, owner, tr.answerScope.epoch)
}

// restorationSubjectCoverageEpisode names a coverage-gap resolution episode a
// resume could not re-establish.
const restorationSubjectCoverageEpisode = "coverage-gap-resolution-episode"

// unauthenticatedCoverageRestore is the RULING-181 fail-closed restore
// boundary (objective 59a): the typed refusal for a question about a coverage
// gap whose governing episode this process cannot authenticate, or nil.
//
// A coverage gap is decided by the episode it opened as -- its requirement,
// its rendering context, its identity, its pinned world (GapIdentity). Only a
// live episode this process opened holds those. A gap read back from a durable
// record holds none of them: no canonical episode encoding or session-lineage
// owner exists yet (objective 59b), so neither a payload-less legacy record nor
// any other recorded coverage gap can prove which question it was. Nothing is
// recomputed in its place -- not from the current preflight, the current
// Action, the graph or the prompt text -- because a replacement episode would
// be a different question wearing the recorded identity.
//
// So the question is never put to a person, and no answer can bind to it: the
// refusal is returned before anything is asked, and the resume ends under the
// existing typed restoration owner (refuseRestoration), which preserves the
// task and its record. Nothing is granted, settled, synthesized or authorized.
func (e *Engine) unauthenticatedCoverageRestore(taskID string, gap GapIdentity) *RestorationRefusal {
	if !isCoverageGapKind(gap.Kind) {
		return nil
	}
	refuse := func(detail string) *RestorationRefusal {
		return &RestorationRefusal{TaskID: taskID, Subject: restorationSubjectCoverageEpisode,
			Instrument: RestorationInstrumentRecord, Binding: RestorationRecordUnreadable,
			Detail: "coverage gap " + gap.Kind + " over " + orNone(strings.Join(gap.Scope, ", "), "no files") + ": " + detail +
				"; the question is not asked, no answer is bound to it and no authority is reconstructed from it"}
	}
	if _, ok := gap.episodeSemantics(); !ok || !gap.validBinding() {
		return refuse("the question carries no authenticated episode -- the requirement, rendering context and binding " +
			"it opened with -- so what it asks cannot be proven")
	}
	tr := e.gapResolutions(taskID)
	e.mu.Lock()
	defer e.mu.Unlock()
	if tr.unavailable != nil {
		return refuse("the task's history is not available as its canonical session lineage (" + tr.unavailable.Error() +
			"), so whether this identity was restored cannot be established")
	}
	if r, ok := tr.byKey[gap.Key()]; ok && r.restored {
		return refuse("its identity was restored from the durable record, which holds no canonical episode for it, " +
			"so neither its opening semantics nor its pinned-world binding can be authenticated")
	}
	return nil
}

// currentResolution is the current state of the episode gap belongs to: its
// ledger entry after its latest same-identity re-evaluation, or gap itself,
// unresolved over its scope, when no entry records it; registered reports
// whether one does.
func (e *Engine) currentResolution(taskID string, gap GapIdentity) (_ AuthorityResolution, registered bool) {
	if gap.Identified() {
		tr := e.gapResolutions(taskID)
		e.mu.Lock()
		defer e.mu.Unlock()
		if r, ok := tr.episodeEntry(gap); ok {
			return *r, true
		}
	}
	return AuthorityResolution{Gap: gap}, false
}

// openGap returns the first identity open for this task at this world.
func (e *Engine) openGap(taskID, world string) (AuthorityResolution, bool) {
	tr := e.gapResolutions(taskID)
	pending := e.pendingPlanAttempt(taskID).ID
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, key := range tr.order {
		if r := tr.view(key, pending); r.Open() && r.Gap.World == world {
			return r, true
		}
	}
	return AuthorityResolution{}, false
}

// gapSettlement is P9's answer for a routing that carries a gap identity:
// whether an explicit answer the pending attempt may consume (answerScope)
// settled exactly that identity, and whether it permits the run. A routing
// with no identity has no P9 answer, and the caller falls back to the
// answered-condition history for records that carry none.
func (e *Engine) gapSettlement(taskID string, routing Routing) (authorized, settled bool) {
	if !routing.Gap.Identified() {
		return false, false
	}
	tr := e.gapResolutions(taskID)
	pending := e.pendingPlanAttempt(taskID).ID
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := tr.episodeEntry(routing.Gap); !ok {
		return false, false
	}
	r := tr.view(routing.Gap.Key(), pending)
	if !r.Settled {
		return false, false
	}
	return r.Outcome.Permits(), true
}

// routingRecord is the evidence one plan was routed on.
type routingRecord struct {
	// PlanAttemptID is the plan attempt this routing was made for. A reader
	// accepts the record only for exactly that attempt.
	PlanAttemptID string
	Policy        roles.Policy
	Scoped        sensei.PreflightDecision
	Claims        []Claim
	// Planned is what the approved plan named, so a later widening is
	// detectable against the decision rather than against the diff.
	Planned []string
}

// setRouting records what the router read when it decided this task, bound to
// the plan attempt routing has pending: the attempt that was routed.
func (e *Engine) setRouting(taskID string, p roles.Policy, scoped sensei.PreflightDecision, claims []Claim, planned []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	attempt := ""
	if a := e.attempts[taskID]; a != nil {
		attempt = a.pending.ID
	}
	if e.routings == nil {
		e.routings = map[string]map[string]routingRecord{}
	}
	if e.routings[taskID] == nil {
		e.routings[taskID] = map[string]routingRecord{}
	}
	e.routings[taskID][attempt] = routingRecord{PlanAttemptID: attempt, Policy: p, Scoped: scoped, Claims: claims, Planned: planned}
}

// routingFor returns what was recorded for the plan attempt the task now
// stands on -- the operative one, or, before any is operative, the one being
// routed -- and whether anything was. A routing recorded for any other attempt,
// a revision routed and never adopted included, is not this plan's evidence and
// is not returned.
func (e *Engine) routingFor(taskID string) (routingRecord, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	subject := ""
	if a := e.attempts[taskID]; a != nil {
		subject = a.operative.ID
		if subject == "" {
			subject = a.pending.ID
		}
	}
	r, ok := e.routings[taskID][subject]
	if !ok || r.PlanAttemptID != subject {
		return routingRecord{}, false
	}
	return r, true
}

// policyFor returns the recorded reading, or the fail-closed one.
//
// An absent policy is the case that matters. It means no routing recorded a
// risk verdict for this task, which is not the same as a task that was judged
// low risk — and reading it as low risk is the same mistake the old change-risk
// parser made when it returned "" and the caller took it for permission.
func (e *Engine) policyFor(taskID string) roles.Policy {
	if r, ok := e.routingFor(taskID); ok {
		return r.Policy
	}
	return roles.PolicyFor("", "")
}

// reviewCapabilities is the bounded set of providers that may take an
// adversarial role, built from the read-only review roster rather than from
// every configured agent. An implementor's argv carries write capability, and a
// reviewer able to fix what it is attacking can report it clean.
func (e *Engine) reviewCapabilities() roles.Capabilities {
	var caps roles.Capabilities
	for _, a := range e.Config.ReviewRoster() {
		caps = append(caps, provider.Capability(a.Name))
	}
	return caps
}

// reviewAgent resolves an assigned provider back to the argv it runs under.
func (e *Engine) reviewAgent(name string) (config.Agent, bool) {
	for _, a := range e.Config.ReviewRoster() {
		if strings.EqualFold(a.Name, name) {
			return a, true
		}
	}
	return config.Agent{}, false
}

func New(repo gitx.Repo, cfg config.Config, bus *event.Bus, store *session.Store, sessionID string) *Engine {
	return &Engine{Repo: repo, Config: cfg, Bus: bus, Store: store, SessionID: sessionID, pending: make(map[string]chan string)}
}

// RotateSession starts a fresh session log, abandoning the previous
// conversation without deleting its record. It is only safe between tasks; the
// TUI calls it for /clear, which it refuses while a task is running.
func (e *Engine) RotateSession() error {
	id := session.ID(time.Now())
	store, err := session.New(e.Repo.Root, id)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.SessionID = id
	e.Store = store
	return nil
}

// emitIn records ev and only then publishes it, on behalf of exactly the
// invocation ctx belongs to (invocationOf). Its callers do not act on the
// outcome, so record owns it: an event the session record refuses or cannot
// take is never published, and it halts that invocation. Once the invocation
// has ended or been superseded, the emission is refused -- recorded nowhere
// and published nowhere -- and it is never attributed to a later invocation
// of the task (RULING-195). Under a ctx of no invocation it borrows no
// invocation's authority: once this engine has admitted an invocation of the
// task, such an emission is refused as unbound (emissionOwner, RULING-198).
func (e *Engine) emitIn(ctx context.Context, ev event.Event) {
	_ = e.record(invocationOf(ctx), e.Store, ev, false)
}

// emitDurableIn is emitIn for a record later authority stands on, whose
// caller is told of the failure: a record that could not be written is
// returned as the typed failure it is (a *RecordAppendFailure) and never
// published as though it had been. Its append is Store.AppendDurable: the
// record is synced before it is published or the caller is told it was
// written.
func (e *Engine) emitDurableIn(ctx context.Context, ev event.Event) error {
	if err := e.record(invocationOf(ctx), e.Store, ev, true); err != nil {
		return fmt.Errorf("the %s record could not be written durably: %w", ev.Kind, err)
	}
	return nil
}

// emitterFor is the emission function handed to work that can outlive the
// call that started it -- a role turn's provider reports its events from a
// goroutine of its own -- bound to the exact invocation ctx belongs to
// (invocationOf) when it is made. What it emits is recorded on behalf of THAT
// invocation only: once it has ended, or when the event is of another task,
// the emission is refused, so it can never append, publish or fence through a
// later invocation of the task (RULING-195). Bound to no invocation, it
// borrows none (emissionOwner).
func (e *Engine) emitterFor(ctx context.Context) func(event.Event) {
	inv := invocationOf(ctx)
	return func(ev event.Event) { _ = e.record(inv, e.Store, ev, false) }
}

// record is the ONE emission path of the engine (70B2a1, RULING-193 B,
// RULING-195). ev is appended to store -- through Store.AppendDurable when
// durable, Store.Append otherwise -- and published only once that append
// succeeded.
//
// A record of a task is made on behalf of exactly one invocation of it, its
// OWNER (emissionOwner): producer, the invocation the emitting work was bound
// to (emitIn, emitDurableIn, emitterFor). A producer is never resolved to
// another invocation of its task, and work bound to no invocation is never
// resolved to any: once an invocation of the task has been admitted in this
// engine, unbound work is refused as unbound, typed, halting nothing, so it
// cannot borrow the authority of whichever invocation happens to be live
// (RULING-198). Only a task no invocation of this engine was ever admitted
// for has records with no owner, authorized by the session record's lineage
// alone. An ended invocation owns nothing, so nothing it left running records
// or publishes anything.
//
// The owner is validated twice: before the wait, and again under the task's
// record gate, which every emission of the task and the ending of every
// invocation of it take (endInvocation). Under that gate, one emission at a
// time, the owner is proven live, current and unhalted, the event is
// appended, a failure fences the owner, and only an appended event is
// published: no other emission of the task can append or publish between a
// failed append and the halt it causes, and an invocation cannot end between
// its validation and its publication.
//
// The append waits for the record lock under the owner's context, so its
// caller's cancellation reaches a wait in progress (appendContext). Once that
// caller has withdrawn, only the invocation's ACCOUNT OF ITS ENDING is
// recorded -- the exact kinds of its ending capability (endingAccount) --
// under an explicit bound; any other emission it makes is refused as
// withdrawn, recorded nowhere and published nowhere.
//
// Every failure of an attempted append -- its lineage does not authorize the
// writer, the record lock could not be taken or its wait was cancelled, the
// event is over the size bound, the write failed, or there is no Store at
// all -- is returned as a *RecordAppendFailure and publishes nothing. It halts
// the owner, so nothing more of that invocation is recorded or published, not
// even once the condition has cleared, and its caller is handed the failure
// through the invocation's own control handle (RunAttempt, ResumeAttempt). No
// Store is no exemption: a task-bound event that cannot be recorded did not
// occur, and nothing stands in for it on the bus.
//
// A record of no task is never made here: it carries no task authority and
// belongs to no invocation, so it is a diagnostic, and only emitDiagnostic
// records one. A taskless event handed to record is refused, and fences its
// producer, rather than published as a diagnostic of convenience.
func (e *Engine) record(producer *invocation, store *session.Store, ev event.Event, durable bool) error {
	return e.recordUnit(producer, store, durable, ev)
}

// recordUnit is record for ONE SEMANTIC UNIT of events of one task -- a run's
// receipt and the terminal it accounts for -- which must be recorded and seen
// together or not at all. Every event of the unit is validated against its
// owner exactly as record validates one; then, under the task's record gate,
// the whole unit is appended ALL OR NOTHING (session.Store.AppendUnit), and
// only once all of it is durable is any of it published, in order. A refusal
// or failure of any part publishes none of it, records none of it, fences the
// owner once, and is returned once as the failure of the unit's last event --
// the ending the unit exists to record. A unit of one event is record's own
// append.
func (e *Engine) recordUnit(producer *invocation, store *session.Store, durable bool, evs ...event.Event) error {
	if len(evs) == 0 {
		return nil
	}
	last := evs[len(evs)-1]
	for _, ev := range evs {
		if ev.TaskID == "" {
			return e.fence(producer, newRecordAppendFailure(ev, fmt.Errorf("%w: a %s record names no task", errTasklessEmission, ev.Kind)))
		}
		if ev.TaskID != last.TaskID {
			return e.fence(producer, newRecordAppendFailure(last, fmt.Errorf("%w: a unit of task %s carries a %s record of task %s",
				errInvocationForeign, last.TaskID, ev.Kind, ev.TaskID)))
		}
	}
	owner := func() (*invocation, error) {
		var inv *invocation
		for _, ev := range evs {
			var err error
			if inv, err = e.emissionOwner(producer, ev); err != nil {
				return inv, err
			}
		}
		return inv, nil
	}
	inv, err := owner()
	if err != nil {
		return refusedEmission(last, err)
	}
	ctx, cancel := appendContext(inv)
	defer cancel()
	release, err := e.enterRecordGate(ctx, last.TaskID)
	if err != nil {
		return e.fence(inv, newRecordAppendFailure(last, err))
	}
	defer release()
	return e.recordHeld(ctx, producer, store, durable, evs...)
}

// recordHeld is recordUnit once its caller holds the task's record gate:
// every event of the unit is revalidated against its owner, appended all or
// nothing, and published only once appended. Only recordUnit and an
// operation guard (withOperationGuard), each holding the gate of exactly the
// task evs name, call it.
func (e *Engine) recordHeld(ctx context.Context, producer *invocation, store *session.Store, durable bool, evs ...event.Event) error {
	if len(evs) == 0 {
		return nil
	}
	last := evs[len(evs)-1]
	var inv *invocation
	for _, ev := range evs {
		if ev.TaskID != last.TaskID {
			return e.fence(producer, newRecordAppendFailure(last, fmt.Errorf("%w: a unit of task %s carries a %s record of task %s",
				errInvocationForeign, last.TaskID, ev.Kind, ev.TaskID)))
		}
		var err error
		if inv, err = e.emissionOwner(producer, ev); err != nil {
			return refusedEmission(last, err)
		}
	}
	var err error
	// The owner's write capability: its task's invocation lease, which the
	// Store verifies, under the record lock, is live and operative for the
	// session every event of the unit names. Nothing ambient stands in for it.
	e.mu.Lock()
	lease := inv.lease
	e.mu.Unlock()
	switch {
	case store == nil:
		err = fmt.Errorf("%w: task %s", session.ErrNoStore, last.TaskID)
	case len(evs) == 1:
		err = appendToStore(ctx, store, lease, durable, last)
	default:
		err = appendUnitToStore(ctx, store, lease, evs)
	}
	if err != nil {
		return e.fence(inv, newRecordAppendFailure(last, err))
	}
	if e.Bus != nil {
		for _, ev := range evs {
			e.Bus.Publish(ev)
		}
	}
	return nil
}

// emitDiagnostic is the ONE path of a record of no task (RULING-198): a
// diagnostic, which belongs to no invocation and carries no task authority.
// It must be a diagnostic of the closed taskless registry
// (session.ValidDiagnosticEvent) -- framing, kind, source and payload -- or it
// is refused, recorded nowhere and published nowhere. A valid one is appended
// under an explicit bound when there is a Store, and published only once that
// append succeeded, or when there is no Store to record it in.
func (e *Engine) emitDiagnostic(ev event.Event) error {
	if ev.TaskID != "" {
		return newRecordAppendFailure(ev, fmt.Errorf("%w: a %s record of task %s is not a diagnostic", errTasklessEmission, ev.Kind, ev.TaskID))
	}
	if err := session.ValidDiagnosticEvent(ev); err != nil {
		return newRecordAppendFailure(ev, err)
	}
	if e.Store != nil {
		bounded, cancel := context.WithTimeout(context.Background(), terminalAppendWait)
		err := appendDiagnosticToStore(bounded, e.Store, ev)
		cancel()
		if err != nil {
			return newRecordAppendFailure(ev, err)
		}
	}
	if e.Bus != nil {
		e.Bus.Publish(ev)
	}
	return nil
}

// refusedEmission is the typed refusal of an emission its owner may not
// make: the owner's own failure when it is halted, else err as the typed
// account of ev.
func refusedEmission(ev event.Event, err error) *RecordAppendFailure {
	var f *RecordAppendFailure
	if errors.As(err, &f) {
		return f
	}
	return newRecordAppendFailure(ev, err)
}

// RecordAppendFailure is the typed account of a governed event the session
// record refused or could not write -- an unauthorized session, a lineage
// that cannot be established, a record lock that could not be taken, a write
// that failed and was undone, no Store at all, an invocation that may no
// longer record. The event was neither recorded nor published.
//
// The one exception is Indeterminate: the Store could neither commit the
// write nor undo it (session.ErrAppendIndeterminate, or a lineage transition's
// session.ErrSessionLineageIndeterminate). The event was not published, but
// whether the record holds it is unknown, and the failure never says it is
// absent.
type RecordAppendFailure struct {
	TaskID        string     `json:"task_id"`
	SessionID     string     `json:"session_id"`
	Kind          event.Kind `json:"kind"`
	Detail        string     `json:"detail"`
	Indeterminate bool       `json:"indeterminate,omitempty"`
	cause         error
}

func newRecordAppendFailure(ev event.Event, err error) *RecordAppendFailure {
	return &RecordAppendFailure{TaskID: ev.TaskID, SessionID: ev.SessionID, Kind: ev.Kind, Detail: err.Error(),
		Indeterminate: errors.Is(err, session.ErrAppendIndeterminate) || errors.Is(err, session.ErrSessionLineageIndeterminate),
		cause:         err}
}

func (f *RecordAppendFailure) Error() string {
	// The containment gate's pre-binding refusal rides this transport
	// (RULING-373 §7), but no session append was attempted, so it does not
	// read as one (RULING-374 §18).
	if errors.Is(f.cause, ErrResumeContainmentRefused) {
		return "Resume refused before session lineage binding because workspace containment could not be established. " +
			"Task " + f.TaskID + ": " + containmentRefusalCause(f.cause) +
			"; no session lineage was bound, and nothing of the task was recorded or published"
	}
	outcome := "; it was neither recorded nor published"
	if f.Indeterminate {
		outcome = "; it was not published, and whether the session record holds it is unknown"
	}
	return "the session record did not take the " + string(f.Kind) + " record of task " + f.TaskID +
		" by session " + f.SessionID + ": " + f.Detail + outcome
}

func (f *RecordAppendFailure) Unwrap() error { return f.cause }

// containmentRefusalCause is the containment error a pre-binding refusal
// carries beside ErrResumeContainmentRefused, read by typed structure.
func containmentRefusalCause(err error) string {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var causes []string
		for _, c := range joined.Unwrap() {
			if c != nil && c != ErrResumeContainmentRefused {
				causes = append(causes, c.Error())
			}
		}
		if len(causes) > 0 {
			return strings.Join(causes, "; ")
		}
	}
	return err.Error()
}

// appendToStore is the one call through which the engine appends one event of
// a task to a session store -- its root through the Store's dedicated root
// creation, any other ordinary or durable -- under the context the append
// waits for the record lock under and the emitting invocation's lease, the
// write capability the Store verifies. It is a variable only so a test can
// observe that context or fail the append; production never replaces it.
var appendToStore = func(ctx context.Context, s *session.Store, lease *session.TaskLease, durable bool, ev event.Event) error {
	switch {
	case ev.Kind == event.TaskCreated:
		return s.CreateTaskRoot(ctx, lease, ev)
	case durable:
		return s.AppendDurable(ctx, lease, ev)
	}
	return s.Append(ctx, lease, ev)
}

// appendUnitToStore is the one call through which the engine appends a unit
// of more than one event (recordUnit): durably, all or nothing, under the
// emitting invocation's lease. It is a variable only so a test can observe or
// fail the unit; production never replaces it.
var appendUnitToStore = func(ctx context.Context, s *session.Store, lease *session.TaskLease, evs []event.Event) error {
	return s.AppendUnit(ctx, lease, evs...)
}

// appendDiagnosticToStore is the one call through which the engine appends a
// record of no task (emitDiagnostic): the Store's separate diagnostic path,
// which no task capability reaches.
var appendDiagnosticToStore = func(ctx context.Context, s *session.Store, ev event.Event) error {
	return s.AppendDiagnostic(ctx, ev)
}

// terminalAppendWait bounds an append that no live caller's context bounds:
// the account of an ending after its caller withdrew, an emission no
// invocation owns, and a taskless diagnostic. The Store's own bound applies
// as well.
const terminalAppendWait = 30 * time.Second

// ErrTaskInvocationLive refuses an invocation of a task while another
// invocation of the same task is live in this engine. It is that attempt's
// own outcome: the live invocation is neither halted, cancelled nor otherwise
// touched, and nothing of the task is recorded or published.
var ErrTaskInvocationLive = errors.New("another invocation of this task is still live in this engine")

// ErrNoRunInvocation is a RunAttempt asked for a task this engine has no
// submitted run of.
var ErrNoRunInvocation = errors.New("this engine has no submitted run of the task")

var (
	// errInvocationEnded refuses an emission on behalf of an invocation that
	// has ended: what it left running records nothing more.
	errInvocationEnded = errors.New("the invocation that made this emission has ended")
	// errInvocationSuperseded refuses an emission whose invocation is no
	// longer the task's admitted one.
	errInvocationSuperseded = errors.New("the invocation that made this emission is not the task's admitted invocation")
	// errInvocationUnbound refuses a task-bound emission that names no
	// invocation of a task this engine has admitted one of: it is never
	// attributed to that invocation (RULING-198).
	errInvocationUnbound = errors.New("the emission names no invocation of its task")
	// errInvocationForeign refuses an emission bound to an invocation of
	// another task.
	errInvocationForeign = errors.New("the invocation that made this emission belongs to another task")
	// errInvocationSession refuses an emission whose event names a session
	// other than the one its invocation was created under: an invocation
	// records under its own immutable session and no other.
	errInvocationSession = errors.New("the emission names a session other than its invocation's")
	// errTasklessEmission refuses a record of no task handed to the task
	// emission path, and a task record handed to the diagnostic one.
	errTasklessEmission = errors.New("a record of no task is a diagnostic, and only a diagnostic names no task")
	// errInvocationWithdrawn refuses an emission, other than the account of
	// its ending, by an invocation whose caller has withdrawn.
	errInvocationWithdrawn = errors.New("the invocation's caller has withdrawn; only the account of its ending is recorded")
)

// invocation is ONE Run or Resume of a task (RULING-193 B, RULING-195), and
// the handle every emission made on its behalf is validated against. Its ID
// is minted once, from crypto/rand, and never changes; the handle is created
// before the invocation is admitted, so its caller can hold it from the
// start. Once admitted it owns its context, derived from its caller's and
// carrying the handle itself (invocationOf), and its own failure: the first
// governed event of its task the session record did not take while it was
// the task's invocation. Nothing is shared with any other invocation, so a
// later invocation can neither report nor overwrite this one's failure.
type invocation struct {
	id     string
	taskID string
	// sessionID is the session the invocation records under, captured once
	// when it is created and never changed: every task-bound event it emits
	// must name exactly this session (emissionOwner), whatever the engine's
	// current session later becomes.
	sessionID string
	ctx       context.Context
	cancel    context.CancelFunc
	// halted is closed when failure is set, and over is closed when ended is
	// set; all four are guarded by Engine.mu, and each is set once.
	halted  chan struct{}
	failure *RecordAppendFailure
	over    chan struct{}
	ended   bool
	// claimed is set once a submitted run has taken this handle (claimRun).
	claimed bool
	// lease is the task's invocation lease in its Store (leaseInvocation),
	// held from before the invocation records anything until it ends, and the
	// capability its lineage binding presents (bindLineage); nil while it
	// holds none. Guarded by Engine.mu.
	lease *session.TaskLease
}

// leaseInvocation takes, for the admitted inv, its task's invocation lease in
// store (session.Store.AcquireTaskInvocation): the authority, across every
// Engine and process, that inv is the task's one operative invocation. The
// in-process admission is only its fast path. The lease is held until inv
// ends (endInvocation). A lease that cannot be taken -- another invocation
// holds it, inv's caller cancelled the bounded wait, or there is no Store --
// halts inv with the typed failure, as a pre-binding refusal that records
// and publishes nothing; kind names the event inv was about to record. The
// bounded wait ends with ctx.
func (e *Engine) leaseInvocation(ctx context.Context, inv *invocation, store *session.Store, kind event.Kind) *RecordAppendFailure {
	lease, err := store.AcquireTaskInvocation(ctx, inv.taskID)
	if err != nil {
		return e.fence(inv, newRecordAppendFailure(event.New(e.SessionID, inv.taskID, event.SourceSystem, kind, "", nil), err))
	}
	e.mu.Lock()
	inv.lease = lease
	e.mu.Unlock()
	return nil
}

// invocationKey is the context key under which an admitted invocation's
// context carries the invocation itself.
type invocationKey struct{}

// invocationOf is the invocation ctx was derived from, nil outside one.
func invocationOf(ctx context.Context) *invocation {
	if ctx == nil {
		return nil
	}
	inv, _ := ctx.Value(invocationKey{}).(*invocation)
	return inv
}

// newInvocation is a fresh, unadmitted handle of one invocation of taskID
// under sessionID, with its immutable, collision-resistant identity.
func newInvocation(taskID, sessionID string) *invocation {
	return &invocation{id: "invocation-" + rand.Text(), taskID: taskID, sessionID: sessionID,
		halted: make(chan struct{}), over: make(chan struct{})}
}

// admitInvocation admits a fresh invocation of taskID, bound to ctx (admit).
func (e *Engine) admitInvocation(ctx context.Context, taskID string) (*invocation, error) {
	inv := newInvocation(taskID, e.SessionID)
	if err := e.admit(ctx, inv); err != nil {
		return nil, err
	}
	return inv, nil
}

// admit admits inv as its task's one live invocation, bound to ctx. A task
// admits one live invocation at a time: while one is live, another is
// refused with ErrTaskInvocationLive, and the live one is untouched. An ended
// invocation is replaced by the fresh one, which has no failure of its own;
// a handle is admitted once at most.
func (e *Engine) admit(ctx context.Context, inv *invocation) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if live := e.admitted[inv.taskID]; live != nil && !live.ended {
		return fmt.Errorf("%w: task %s", ErrTaskInvocationLive, inv.taskID)
	}
	if inv.ctx != nil || inv.ended {
		return fmt.Errorf("%w: invocation %s of task %s was already admitted or settled", ErrTaskInvocationLive, inv.id, inv.taskID)
	}
	if e.admitted == nil {
		e.admitted = map[string]*invocation{}
	}
	ctx, cancel := context.WithCancel(ctx)
	inv.ctx, inv.cancel = context.WithValue(ctx, invocationKey{}, inv), cancel
	e.admitted[inv.taskID] = inv
	return nil
}

// refuseInvocation settles inv, which was never admitted, as refused with f:
// halted and ended at once, owning nothing of its task.
func (e *Engine) refuseInvocation(inv *invocation, f *RecordAppendFailure) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if inv.failure == nil {
		inv.failure = f
		close(inv.halted)
	}
	if !inv.ended {
		inv.ended = true
		close(inv.over)
	}
}

// endInvocation ends inv: it is no longer live, and its context is cancelled.
// It takes the task's record gate to do so, so an emission validated as inv's
// has appended and published, or refused, before inv ends, and none is
// validated as inv's after. Its failure stays its own.
func (e *Engine) endInvocation(inv *invocation) {
	if release, err := e.enterRecordGate(context.Background(), inv.taskID); err == nil {
		defer release()
	}
	e.mu.Lock()
	if !inv.ended {
		inv.ended = true
		close(inv.over)
	}
	lease := inv.lease
	inv.lease = nil
	e.mu.Unlock()
	if inv.cancel != nil {
		inv.cancel()
	}
	lease.Release()
}

// emissionOwner is the invocation ev is recorded on behalf of (record):
// producer, and nothing else. Every task-bound event is made on behalf of an
// invocation: work bound to none is refused (errInvocationUnbound), typed and
// halting nothing, whether or not an invocation of the task was ever admitted
// here, so it never borrows the authority of whichever invocation is live
// (RULING-198). It refuses -- typed, halting nothing -- a producer of another
// task, an event naming a session other than the producer's own
// (errInvocationSession), an ended or superseded invocation, a halted one
// (with its own failure), and a withdrawn one's emission other than its
// ending account.
func (e *Engine) emissionOwner(producer *invocation, ev event.Event) (*invocation, error) {
	if producer == nil {
		return nil, fmt.Errorf("%w: the %s record of task %s by session %s names no invocation",
			errInvocationUnbound, ev.Kind, ev.TaskID, ev.SessionID)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if producer.taskID != ev.TaskID {
		return nil, fmt.Errorf("%w: invocation %s of task %s cannot record task %s", errInvocationForeign,
			producer.id, producer.taskID, ev.TaskID)
	}
	if producer.sessionID != ev.SessionID {
		return nil, fmt.Errorf("%w: invocation %s of task %s records under session %s, not %s", errInvocationSession,
			producer.id, ev.TaskID, producer.sessionID, ev.SessionID)
	}
	inv := producer
	switch {
	case inv.failure != nil:
		return inv, inv.failure
	case inv.ended:
		return inv, fmt.Errorf("%w: invocation %s of task %s", errInvocationEnded, inv.id, ev.TaskID)
	case e.admitted[ev.TaskID] != inv:
		return inv, fmt.Errorf("%w: invocation %s of task %s", errInvocationSuperseded, inv.id, ev.TaskID)
	case inv.ctx.Err() != nil && !endingAccount(ev.Kind):
		return inv, fmt.Errorf("%w: invocation %s of task %s, refused %s", errInvocationWithdrawn, inv.id, ev.TaskID, ev.Kind)
	}
	return inv, nil
}

// endingAccount is the ENDING CAPABILITY of an invocation whose caller has
// withdrawn: the closed set of the exact records its terminal path creates --
// every run ending (event.RunTerminality), its receipt, the disposition of
// the candidate material the ending settles, the payload-free account of
// where the run's time went (RunTiming), and the task's TaskCreated root
// they stand on, which a run withdrawn before it began still owes (the Store
// refuses a second root). Nothing else a withdrawn invocation emits -- a
// status, a plan attempt, a grant -- is recorded. No flag widens it: it is
// read by membership, for the withdrawn invocation that owns the emission
// alone.
func endingAccount(k event.Kind) bool {
	if _, ending := event.RunTerminality(k); ending {
		return true
	}
	switch k {
	case event.RunReceipt, event.TaskCreated, event.CandidateResolved, event.RunTiming:
		return true
	}
	return false
}

// appendContext is the context an emission owned by inv waits under, for the
// task's record gate and for the record lock. While inv's caller is live it
// is inv's own context, so that caller's cancellation or deadline reaches a
// wait already in progress (RULING-191 C). Once the caller has withdrawn, the
// only emission inv may still make is the account of its ending (owner),
// which must outlive it; and an emission no invocation owns has no caller
// context at all. Both wait under an explicit bound, terminalAppendWait.
func appendContext(inv *invocation) (context.Context, context.CancelFunc) {
	switch {
	case inv == nil:
		return context.WithTimeout(context.Background(), terminalAppendWait)
	case inv.ctx.Err() == nil:
		return context.WithCancel(inv.ctx)
	}
	return context.WithTimeout(context.WithoutCancel(inv.ctx), terminalAppendWait)
}

// enterRecordGate takes taskID's record gate, waiting at most as long as ctx
// allows, and returns its release. The gate serializes every emission of the
// task (record) and the ending of each of its invocations; it is created
// once per task and never replaced.
func (e *Engine) enterRecordGate(ctx context.Context, taskID string) (func(), error) {
	e.mu.Lock()
	if e.recordGates == nil {
		e.recordGates = map[string]chan struct{}{}
	}
	gate := e.recordGates[taskID]
	if gate == nil {
		gate = make(chan struct{}, 1)
		e.recordGates[taskID] = gate
	}
	e.mu.Unlock()
	select {
	case gate <- struct{}{}:
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%w; nothing was appended: %w", session.ErrRecordLockCanceled, ctx.Err())
	}
}

// invocationFailure is inv's failure, nil while it has none or when no
// invocation owns the emission.
func (e *Engine) invocationFailure(inv *invocation) *RecordAppendFailure {
	if inv == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return inv.failure
}

// fence halts inv with f, the first failure only, and cancels its context,
// before its caller -- record, holding the task's record gate -- lets any
// other emission of the task through. Nothing is published in its place: an
// event the record does not hold has not occurred. The record stands as it
// was. An emission no invocation owns halts nothing; its failure is only
// returned.
func (e *Engine) fence(inv *invocation, f *RecordAppendFailure) *RecordAppendFailure {
	if inv == nil {
		return f
	}
	e.mu.Lock()
	if inv.failure == nil {
		inv.failure = f
		close(inv.halted)
	}
	f = inv.failure
	e.mu.Unlock()
	if inv.cancel != nil {
		inv.cancel()
	}
	return f
}

// halted reports whether the invocation ctx belongs to is halted. It reads
// that invocation alone, never the task's live one: work bound to no
// invocation records nothing of the task in any case (emissionOwner).
func (e *Engine) halted(ctx context.Context) bool {
	inv := invocationOf(ctx)
	if inv == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return inv.failure != nil
}

// RunAttempt is the caller-facing control handle of ONE submitted Run
// (RULING-195): the run's own invocation, held from submission on. Ended is
// closed exactly once, when the invocation has returned -- its ending
// recorded and published, or the run halted -- and Halted when the session
// record did not take one of its governed events, whose typed failure is
// then Failure. A run that could not be admitted at all is ended and halted
// at once with that refusal. No bus event stands in for any of these.
type RunAttempt struct {
	TaskID string
	e      *Engine
	inv    *invocation
}

// RunAttempt is the control handle of the run this engine was submitted for
// taskID, which every Submit entry point mints. It is created when first
// asked for -- by the caller or by the run itself (claimRun) -- so a caller
// that asks right after submitting holds it before the run starts. A task
// with no submitted run is ErrNoRunInvocation.
func (e *Engine) RunAttempt(taskID string) (*RunAttempt, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	inv := e.runs[taskID]
	if inv == nil {
		if _, submitted := e.stops[taskID]; !submitted {
			return nil, fmt.Errorf("%w: %s", ErrNoRunInvocation, taskID)
		}
		inv = e.runSlot(taskID)
	}
	return &RunAttempt{TaskID: taskID, e: e, inv: inv}, nil
}

// runSlot is the handle of the run submitted for taskID, created on first
// use. Its callers hold e.mu.
func (e *Engine) runSlot(taskID string) *invocation {
	if e.runs == nil {
		e.runs = map[string]*invocation{}
	}
	inv := e.runs[taskID]
	if inv == nil {
		inv = newInvocation(taskID, e.SessionID)
		e.runs[taskID] = inv
	}
	return inv
}

// claimRun is the handle run invokes taskID under: the one RunAttempt
// reports. A task ID names one run; a second run of it is given a handle of
// its own, which is refused, and the first is untouched.
func (e *Engine) claimRun(taskID string) (*invocation, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	inv := e.runSlot(taskID)
	if inv.claimed {
		return newInvocation(taskID, e.SessionID), false
	}
	inv.claimed = true
	return inv, true
}

// ID is the run's immutable invocation identity.
func (a *RunAttempt) ID() string { return a.inv.id }

// Ended is closed once the run has returned, or was refused before it began.
func (a *RunAttempt) Ended() <-chan struct{} { return a.inv.over }

// Halted is closed once the run is halted by a governed event the session
// record did not take; Failure is then that failure.
func (a *RunAttempt) Halted() <-chan struct{} { return a.inv.halted }

// Failure is the typed failure that halted the run, nil while it is not
// halted.
func (a *RunAttempt) Failure() *RecordAppendFailure { return a.e.invocationFailure(a.inv) }

// Err is Failure as an error: nil -- never a typed nil -- while the run is
// not halted.
func (a *RunAttempt) Err() error { return failureErr(a.Failure()) }

// failureErr is f as an error, keeping an absent failure nil.
func failureErr(f *RecordAppendFailure) error {
	if f == nil {
		return nil
	}
	return f
}

// ResumeBinding is the typed pre-binding outcome of ONE Resume invocation
// (RULING-189 CALLER COMPLETION): either the task's session lineage, read
// back from the holder Store, names CurrentSessionID as the task's current
// session -- the invocation is bound and its run proceeds -- or Refusal is
// the typed failure that kept it from binding, and nothing of the task was
// recorded or published under that session. Exactly one of CurrentSessionID
// and Refusal is set.
//
// A refusal leaves the task's history as it was, with one exception the
// Store names itself: a Refusal wrapping session.ErrSessionLineageIndeterminate
// is a transition whose write could neither be completed nor undone, and what
// the record holds is then unknown rather than unchanged.
type ResumeBinding struct {
	TaskID           string
	CurrentSessionID string
	Refusal          *RecordAppendFailure
}

// ResumeAttempt is the caller-facing control handle of ONE Resume invocation,
// created before the invocation starts and bound to that invocation alone --
// its binding, its failure and its ending -- so successive or competing
// Resumes of one task each have their own. Bound is closed exactly once, when
// Binding is settled: the verified binding or the typed refusal. No bus event
// stands in for either.
type ResumeAttempt struct {
	TaskID string
	e      *Engine
	inv    *invocation
	once   sync.Once
	bound  chan struct{}
	result ResumeBinding
}

// refusedResumeAttempt is the settled, ended attempt of an invocation that
// was never admitted: its outcome and its failure are the refusal, and it
// belongs to no invocation of the task.
func refusedResumeAttempt(e *Engine, taskID string, refusal *RecordAppendFailure) *ResumeAttempt {
	inv := newInvocation(taskID, e.SessionID)
	e.refuseInvocation(inv, refusal)
	a := &ResumeAttempt{TaskID: taskID, e: e, inv: inv, bound: make(chan struct{})}
	a.settle(ResumeBinding{TaskID: taskID, Refusal: refusal})
	return a
}

// settle completes the attempt's pre-binding outcome; only the first call
// counts.
func (a *ResumeAttempt) settle(b ResumeBinding) {
	a.once.Do(func() {
		a.result = b
		close(a.bound)
	})
}

// ID is the resumed invocation's immutable identity.
func (a *ResumeAttempt) ID() string { return a.inv.id }

// Bound is closed once the invocation's pre-binding outcome is settled. It
// always is: every wait before it is bounded. The session record's lock wait
// ends with the caller's context; the containment gate's wait for the
// candidate record lock (candidate.LoadLocked) is bounded by that lock's own
// timeout, not by the caller's context, so cancelling the caller does not
// shorten it (RULING-374 §16-§17).
func (a *ResumeAttempt) Bound() <-chan struct{} { return a.bound }

// Binding is the invocation's pre-binding outcome, waiting for it if needed.
func (a *ResumeAttempt) Binding() ResumeBinding {
	<-a.bound
	return a.result
}

// Ended is closed once this invocation has returned, after its outcome --
// and any failure that halted it (Failure) -- is final.
func (a *ResumeAttempt) Ended() <-chan struct{} { return a.inv.over }

// Halted is closed once this invocation is halted by a governed event the
// session record did not take; Failure is then that failure.
func (a *ResumeAttempt) Halted() <-chan struct{} { return a.inv.halted }

// Failure is the typed failure that halted this invocation, nil while it is
// not halted. A pre-binding refusal is one.
func (a *ResumeAttempt) Failure() *RecordAppendFailure {
	return a.e.invocationFailure(a.inv)
}

// Err is Failure as an error: nil -- never a typed nil -- while the
// invocation is not halted.
func (a *ResumeAttempt) Err() error { return failureErr(a.Failure()) }

// restorationSubjectDeferredAuthority names a deferred question a resume
// could not establish as the task's own.
const restorationSubjectDeferredAuthority = "deferred-authority-question"

// deferredAuthorityRefusal establishes the historical DeferredAuthority a
// resume would ask against the task's canonical session history, before any
// answer can be consumed: it must be byte for byte the standing question the
// task's member history holds (canonical), and a question naming the session
// that asked it must name a session of the task's lineage. An unrelated
// session's question is not answerable here.
func deferredAuthorityRefusal(task, canonical session.Interrupted, lineage session.SessionLineage) error {
	refuse := func(detail string) error {
		return &RestorationRefusal{TaskID: task.TaskID, Subject: restorationSubjectDeferredAuthority,
			Instrument: RestorationInstrumentRecord, Binding: RestorationRecordInconsistent,
			Detail: detail + "; the question is not asked and no answer is consumed"}
	}
	if !bytes.Equal(task.AwaitingAuthority, canonical.AwaitingAuthority) {
		return refuse("the question to be asked is not the standing question of the task's canonical session history")
	}
	var q struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal(task.AwaitingAuthority, &q); err == nil && q.SessionID != "" && !lineage.Includes(q.SessionID) {
		return refuse("the question names session " + q.SessionID + ", which is not a session of the task's lineage")
	}
	return nil
}

// restorationSubjectResumeLane names a resume whose caller selected a lane the
// task's post-bind canonical projection does not hold.
const restorationSubjectResumeLane = "resume-lane"

// resumeLaneRefusal compares the lane the caller selected the task for -- the
// question it would answer, an owed review -- with the task's post-bind
// canonical projection. A caller that chose its lane (and, for a question, its
// answer) from a projection the canonical history no longer holds is refused,
// typed, before anything is asked or restored: the lane is never silently
// swapped under it. Everything else the caller carried is replaced by the
// canonical projection, not compared -- whether the task holds a plan
// included: the caller consumes nothing on it, and only a plan the task's
// member history records is continued (an unrecorded one owes the architect
// turn), so the caller's value is neither trusted nor a refusal.
func resumeLaneRefusal(selected, canonical session.Interrupted) error {
	var differs string
	switch {
	case !bytes.Equal(selected.AwaitingAuthority, canonical.AwaitingAuthority):
		differs = "the standing question"
	case selected.AwaitingReview != canonical.AwaitingReview:
		differs = "the owed review"
	default:
		return nil
	}
	return &RestorationRefusal{TaskID: selected.TaskID, Subject: restorationSubjectResumeLane,
		Instrument: RestorationInstrumentRecord, Binding: RestorationRecordInconsistent,
		Detail: "the resume was selected for a lane the task's canonical session history no longer holds (" + differs +
			" differs); nothing is asked, answered or restored"}
}

// canonicalTask is what the task owes, reconstructed from its canonical
// member history in this engine's Store (session.CanonicalInterrupted). A
// record that cannot be read, a history that cannot be projected, and a task
// its members do not show as active are typed refusals: none of them is a task
// owing nothing.
func (e *Engine) canonicalTask(taskID string) (session.Interrupted, error) {
	if e.Store == nil {
		return session.Interrupted{}, taskHistoryRestorationRefusal(taskID, session.ErrNoStore)
	}
	record, err := e.Store.ReadRecord()
	if err != nil {
		return session.Interrupted{}, taskHistoryRestorationRefusal(taskID, err)
	}
	for _, t := range session.CanonicalInterrupted(record) {
		if t.TaskID != taskID {
			continue
		}
		if t.Unavailable != nil {
			return session.Interrupted{}, taskHistoryRestorationRefusal(taskID, t.Unavailable)
		}
		return t, nil
	}
	return session.Interrupted{}, &RestorationRefusal{TaskID: taskID, Subject: restorationSubjectTaskHistory,
		Instrument: RestorationInstrumentRecord, Binding: RestorationRecordInconsistent,
		Detail: "the task's canonical member history records no active task: it ended, or was never created, in its own " +
			"lineage; nothing of it is continued"}
}

// bindLineage makes inv's session the current session of the task it
// resumes and returns the lineage that proves it. The task's lineage is
// proven from the holder Store's TaskCreated root. A session that is already
// its tip -- the process that holds the task resuming it again, in the same
// process -- continues as it is; any other is bound through the Store's one
// binding operation, under inv's task lease, which refuses a stale or
// competing tip under the record lock and returns the lineage only as the
// committed record reads back. A FRESH process never reaches the first case:
// every resume entrypoint mints a fresh session before it dispatches a lane
// (cmd/sensei-code openResumeIdentity, openConversation), so its session is
// always bound by a fresh durable transition.
//
// It fails CLOSED. No Store (session.ErrNoStore) and a record holding no root
// of the task (session.ErrNoTaskRoot) establish no lineage, and neither the
// caller's projection of the task nor this engine's memory of it stands in
// for one; an unestablishable lineage and a refused or failed binding are
// the same. Each halts inv before anything of the task is recorded or
// published, and is returned as the typed failure it is.
func (e *Engine) bindLineage(inv *invocation, taskID string) (session.SessionLineage, *RecordAppendFailure) {
	e.mu.Lock()
	lease := inv.lease
	e.mu.Unlock()
	lineage, err := e.Store.TaskSessionLineageContext(inv.ctx, taskID)
	switch {
	case err != nil:
	case lineage.Tip() == inv.sessionID:
		// Already current: the Store proves it again under the record lock
		// and makes inv's lease operative for it, writing nothing.
		lineage, err = e.Store.ContinueTaskSession(inv.ctx, lease, inv.sessionID)
	default:
		var b session.SessionLineageBinding
		if b, err = lineage.BindingFor(inv.sessionID); err == nil {
			lineage, err = e.Store.BindSessionLineage(inv.ctx, lease, b)
		}
	}
	if err == nil && lineage.Tip() != inv.sessionID {
		err = fmt.Errorf("%w: the lineage names %q, not %q, as task %s's current session",
			session.ErrSessionLineage, lineage.Tip(), inv.sessionID, taskID)
	}
	if err != nil {
		return session.SessionLineage{}, e.fence(inv, newRecordAppendFailure(
			event.New(inv.sessionID, taskID, event.SourceSystem, session.SessionLineageBound, "", nil), err))
	}
	return lineage, nil
}

// Errors shared by both workflows, named so the two state machines refuse in
// the same words rather than drifting apart.
var (
	errEmptyTask        = errors.New("task is empty")
	errNoReadCapability = errors.New("repository read capability is not granted")
	errArchitectSilent  = errors.New("the architect returned nothing")
)

// Note queues guidance for a running task. It reports whether the task could
// accept it, so the caller never tells the human their message was taken when
// nothing will read it.
func (e *Engine) Note(taskID, text string) bool {
	text = strings.TrimSpace(text)
	if text == "" || strings.TrimSpace(taskID) == "" {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.notes == nil {
		e.notes = map[string][]string{}
	}
	e.notes[taskID] = append(e.notes[taskID], text)
	return true
}

// takeNotes removes and returns the queued guidance for a task.
func (e *Engine) takeNotes(taskID string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	notes := e.notes[taskID]
	delete(e.notes, taskID)
	return notes
}

// ResolveHuman resumes an exact task waiting at a Level-3 authority boundary.
// It returns false if that task is not currently awaiting a human decision.
func (e *Engine) ResolveHuman(taskID, optionID string) bool {
	e.mu.Lock()
	ch, ok := e.pending[taskID]
	e.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- optionID:
		return true
	default:
		return false
	}
}

// deferToken is what DeferAuthority puts on the pending channel. It is not an
// option ID and cannot collide with one: options are normalised to "1", "2",
// "3" before the question is ever shown.
const deferToken = "\x00defer"

// errAuthorityDeferred reports a Level-3 question the human left standing.
//
// It is an error only in the sense that the run cannot continue — nothing
// failed, nothing was decided, and nothing is cleaned up.
var errAuthorityDeferred = errors.New("the human deferred a Level-3 authority decision")

// errStoppedByHumanAuthority reports that a person chose Stop at an authority
// boundary.
//
// A sentinel rather than an anonymous error, for the reason `execute` already
// states about withdrawal: "a stopped run is not a failed one, and recording it
// as failure would teach the behavioural record that this task shape breaks."
// The stop was created inline with `errors.New`, so no caller could tell it from
// a broken run, and BOTH the live path and the resumed one classified a person's
// decision as an execution failure.
//
// Nothing failed. The human answered, and their answer was to stop.
var errStoppedByHumanAuthority = errors.New("task stopped by human authority")

// Behavioural statuses. Named because which one a human stop reports is the
// difference between the record learning "a person declined this" and learning
// "this task shape breaks".
const (
	behaviourStopped = "stopped"
	behaviourFailure = "failure"
)

// humanStopNote is the account a stop leaves. A person answered; nothing broke.
const humanStopNote = "stopped by human authority at a Level-3 boundary; the question was answered and the answer was to stop"

// preserveQuestion records a Level-3 question whole and ends the run at it.
//
// One implementation for the two ways a question survives an answer attempt --
// deferred without an answer, and answered with one that could not be admitted.
// Two copies would drift, and the thing that would drift is which fields of the
// question's identity get written down.
func (e *Engine) preserveQuestion(ctx context.Context, taskID, condition, domain, baseSHA string, decision authority.Decision, summary string, scope []string) {
	e.noteDeferredQuestion(taskID, decision.Subject, condition)
	q := DeferredAuthority{
		Condition: condition, Domain: domain, BaseSHA: baseSHA, Decision: decision,
		TaskID: taskID, SessionID: e.SessionID,
		// The scope is part of the question. Dropping it is what made a
		// resumed answer strictly less applicable than the same answer given
		// live: Covers matches on condition AND scope, so an unscoped answer
		// cannot settle a scoped re-derivation and the router asks again.
		Scope: append([]string(nil), scope...), ScopeRecorded: true,
	}
	if gap, ok := authorityGapFrom(ctx); ok {
		q.Gap = &gap
	}
	q.PlanAttemptID = planAttemptFrom(ctx)
	e.emitRunTerminal(ctx, taskID, event.WorkflowAwaitingAuthority, event.SourceUser,
		runreceipt.OutcomeDeferred, e.candidateStateFor(taskID), summary, q)
}

// UnprovenAuthorityScopeError refuses an answer that would authorize work on a
// durable question which cannot prove what it was asked about.
//
// Typed rather than a warning, because a warning depends on its reader. The
// 2026-09-13 incident is the case: the first repair printed a note and continued,
// and the reader was an agent that had already concluded the command was inert.
// A refusal does not need to be read to hold.
type UnprovenAuthorityScopeError struct {
	TaskID   string
	OptionID string
	Outcome  authority.Outcome
}

func (e *UnprovenAuthorityScopeError) Error() string {
	return "this question was deferred before its authority scope was preserved, so the record cannot prove which files " +
		"it was asked about; answer " + e.OptionID + " (" + string(e.Outcome) + ") would authorize work whose coverage " +
		"cannot be established, and the historical scope must not be reconstructed from the repository as it stands now. " +
		"The question is preserved. Only the stop option is admissible for such a record"
}

// Unwrap makes the refusal read as a deferral to every caller that already knows
// what a deferral means: the question stands, the run ends, nothing failed and
// nothing was decided. A refusal that terminalized as FAILED would set done on
// the task and make the preserved question unreachable -- consuming it by
// refusing it.
func (e *UnprovenAuthorityScopeError) Unwrap() error { return errAuthorityDeferred }

// noteUnprovenAuthorityScope marks a task whose durable question cannot prove its
// scope, so the rendezvous refuses to let it authorize anything.
//
// Per-task engine state rather than a tenth parameter on awaitChoice, matching
// notePlan/setRouting/noteDeferredQuestion beside it. Only resumeAuthority sets
// it: a question being asked LIVE has its scope in hand by construction, so the
// unprovable case cannot arise there.
func (e *Engine) noteUnprovenAuthorityScope(taskID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unprovenScope == nil {
		e.unprovenScope = make(map[string]bool)
	}
	e.unprovenScope[taskID] = true
}

// refuseUnprovenAuthority is the gate. It admits exactly one outcome for an
// unprovable record, named positively: a new outcome added to the vocabulary
// defaults to REFUSED rather than slipping past an exclusion list.
//
// A stop is admissible because it authorizes no subsequent work -- it ends the
// task instead of permitting a change -- so coverage has nothing to govern.
func (e *Engine) refuseUnprovenAuthority(taskID string, option authority.Option) error {
	e.mu.Lock()
	unproven := e.unprovenScope[taskID]
	e.mu.Unlock()
	if !unproven || option.Outcome == authority.Stop {
		return nil
	}
	return &UnprovenAuthorityScopeError{TaskID: taskID, OptionID: option.ID, Outcome: option.Outcome}
}

// terminateAuthorityOutcome records the ONE terminal an authority boundary's
// error deserves, and it is the only place that decides it.
//
// Three endings, deliberately in one function rather than three branches at each
// call site. Two classifications of one human decision is exactly how the
// resumed path came to report a stop as a FAILURE while `execute` had a correct
// STOPPED branch a few lines away, reachable only by context cancellation:
//
//	deferred -> nothing. awaitChoice already terminalized it with the question
//	            attached. Nothing failed and nothing was decided.
//	stopped  -> STOPPED, reported as "stopped". A person answered and the answer
//	            was no. The behavioural record must not learn from this that the
//	            task shape breaks.
//	anything -> FAILED, reported as "failure". A real defect.
//	else
//
// It takes no boolean and returns none: a caller cannot guard it off and fall
// through to its own idea of the terminal, which is the shape this replaced.
func (e *Engine) terminateAuthorityOutcome(ctx context.Context, taskID, task string, err error) {
	switch {
	case errors.Is(err, errAuthorityDeferred):
		return
	case errors.Is(err, errStoppedByHumanAuthority):
		e.emitRunTerminal(ctx, taskID, event.WorkflowStopped, event.SourceUser,
			runreceipt.OutcomeStopped, e.candidateStateFor(taskID), humanStopNote, nil)
		e.reportOutcome(context.WithoutCancel(ctx), behaviourStopped, task, humanStopNote)
	default:
		// A typed operational state rides the failed terminal's payload; it
		// is not a terminal kind of its own.
		var payload any
		var incomplete *ImplementerIncomplete
		var unrecorded *ObligationPersistenceFailed
		if errors.As(err, &incomplete) {
			payload = incomplete
		} else if errors.As(err, &unrecorded) {
			payload = unrecorded
		}
		e.emitRunTerminal(ctx, taskID, event.WorkflowFailed, event.SourceSystem,
			runreceipt.OutcomeFailed, e.candidateStateFor(taskID), err.Error(), payload)
		e.reportOutcome(ctx, behaviourFailure, task, err.Error())
	}
}

// DeferAuthority leaves a Level-3 question unanswered without answering it.
//
// The human may always stop computation. What they cannot do with a keystroke
// is satisfy an authority boundary: the router established a condition, and
// only choosing one of its options can move the workflow past it. Deferring
// says "not now" and preserves the question exactly as asked.
//
// It reports whether the task was actually waiting on a decision, so a caller
// never tells a person it paused something that was not asking them anything.
func (e *Engine) DeferAuthority(taskID string) bool {
	e.mu.Lock()
	ch, ok := e.pending[taskID]
	e.mu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- deferToken:
		return true
	default:
		return false
	}
}

// DeferredAuthority is the settled history of a deferred Level-3 question:
// everything needed to ask exactly it again, and nothing that would let it be
// re-derived.
//
// Re-running the router on resume would look equivalent and is not. The graph,
// the model and the environment may all have moved, so a replay can produce a
// different question — and answering a different question would quietly satisfy
// a boundary nobody was asked about.
type DeferredAuthority struct {
	Condition string             `json:"condition"`
	Domain    string             `json:"domain"`
	BaseSHA   string             `json:"base_sha"`
	Decision  authority.Decision `json:"decision"`
	// TaskID and SessionID bind the question to where it was asked. The event
	// carries both already; carrying them in the payload too means a record
	// read on its own -- copied, forwarded, or inspected out of the log -- still
	// says what it is about.
	TaskID    string `json:"task_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// Scope is the plan's file scope the question was asked ABOUT.
	//
	// It is part of the question's identity, not decoration. `Resolution.Covers`
	// matches on condition AND scope, because a certifiability condition is a
	// property of a region rather than of a plan -- reusing one yes across plans
	// let a single answer authorize a later change touching entirely different
	// files. A deferral that drops the scope therefore produces an answer that
	// is STRICTLY LESS APPLICABLE than the same answer given live: `Covers`
	// refuses an unscoped answer against a scoped re-derivation, correctly, and
	// the router asks the human the question they already answered.
	Scope []string `json:"scope,omitempty"`
	// ScopeRecorded distinguishes "asked about no files" from "deferred before
	// the scope was preserved".
	//
	// Both are an empty Scope, and they are not the same fact: the first is an
	// unscoped question whose answer legitimately covers only unscoped
	// re-derivations, and the second is a record that CANNOT say what it was
	// about. Reading the second as the first would silently narrow a real
	// authorization to nothing; reading it as universal would widen it to
	// everything. Neither is available, so the difference is recorded.
	ScopeRecorded bool `json:"scope_recorded"`
	// Gap is the identity of the bounded knowledge gap this question is about,
	// when it is about one. An answer to the restored question settles exactly
	// this identity in P9 (AuthorityResolution), so a resumed task reconstructs
	// the same open or settled state rather than re-deriving it from text.
	// Absent on records written before it existed and on questions that are not
	// about a gap.
	Gap *GapIdentity `json:"gap_identity,omitempty"`
	// PlanAttemptID is the plan attempt the question was asked about. An
	// answer to the restored question is owned by exactly this attempt
	// (answerScope), and a resume refuses a question naming an attempt this
	// task never durably started. Absent on records written before it existed
	// and on questions asked about no plan.
	PlanAttemptID string `json:"plan_attempt_id,omitempty"`
}

// conversationSoFar reconstructs the dialogue with the architect from the
// session record. The architect process is started fresh for every turn, so
// without this it has no memory and reintroduces itself on every message.
// The current task is excluded: it is quoted separately as the live request.
func (e *Engine) conversationSoFar(current string, limit int) string {
	if e.Store == nil {
		return ""
	}
	events, err := e.Store.Load()
	if err != nil {
		return ""
	}
	return e.windowFrom(events, current, limit)
}

// windowFrom builds the bounded conversation window from a recorded session. It
// is separated from reading the store so the bound itself can be tested, which
// is the part with a rule attached.
func (e *Engine) windowFrom(events []event.Event, current string, limit int) string {
	var turns []string
	for _, ev := range events {
		text := strings.TrimSpace(ev.Summary)
		if text == "" {
			continue
		}
		switch {
		case ev.Kind == event.TaskCreated:
			turns = append(turns, "HUMAN: "+text)
		case ev.Kind == event.ArchitectSpoke:
			turns = append(turns, "YOU: "+text)
		case ev.Source == event.SourceArchitect && ev.Kind == event.Status:
			turns = append(turns, "YOU (decision): "+text)
		}
	}
	// run() records the live request before reaching the architect.
	if n := len(turns); n > 0 && turns[n-1] == "HUMAN: "+strings.TrimSpace(current) {
		turns = turns[:n-1]
	}
	if len(turns) > limit {
		// Bounded, and it says so. A conversation that silently starts at turn
		// 41 reads to the architect as a conversation that began there, and it
		// will answer confidently about a beginning it never saw.
		dropped := len(turns) - limit
		turns = append([]string{fmt.Sprintf("(%d earlier turns are not shown; this conversation did not start here)", dropped)},
			turns[dropped:]...)
	}
	return strings.Join(turns, "\n")
}

// taskContext is everything the architect knew when it decided. It is carried
// to every other role so a worker and a reviewer judge the same request the
// architect judged, instead of receiving a plan stripped of the reasoning that
// produced it.
type taskContext struct {
	Task            string
	Conversation    string
	WorkspaceStatus string
	Preflight       string
	Rationale       string
	Steps           []string
	Domain          string
	// Mode is the plan's declaration of whether it changes the repository.
	// See architectureDecision.Mode.
	Mode         string
	Consequences string
	// Files are the paths the plan names. The candidate boundary treats them
	// as the change's intended outputs; a binary anywhere else is an artifact.
	Files      []string
	Invariants []string
	// Prospective is the plan's declared new surfaces. See
	// architectureDecision.ProspectiveSurfaces.
	Prospective []ProspectiveSurface
	// PlanSource and PlanDigest say who authored the bound. See PlanSource.
	PlanSource PlanSource
	PlanDigest string
	// Report is the rendered change report, set once the candidate is judged so
	// the pull request body carries the same evidence the architect saw.
	Report string
	// Identity binds this task to the exact base it governs.
	Identity candidate.Identity
	// EvidenceSnapshot is what the candidate contained at the last audit, kept
	// so a handover states the position rather than describing it.
	EvidenceSnapshot taskstate.Evidence
	// AwaitingReview marks a resumed task whose candidate stands and whose
	// required independent review has not happened.
	//
	// It changes exactly one thing: the first cycle reviews what is already in
	// the worktree instead of calling an implementer. Nothing objected to this
	// candidate, so asking a worker to change it because a process restarted
	// would be the loop inventing work -- and it would move the very bytes the
	// missing review is owed about.
	AwaitingReview bool
	// WaitingReview is the recorded WAITING_REVIEW obligation this resume
	// continues when the review it was owed went unanswered: which request, and
	// which exact candidate that request was about. The first resumed cycle
	// compares the candidate it captures against it before asking again, so a
	// candidate that moved is never reviewed under the old request's identity.
	WaitingReview *waitingReview
}

// waitingReview is the identity an unanswered review request carried, as the
// WAITING_REVIEW terminal recorded it.
type waitingReview struct {
	RequestID       string `json:"request_id"`
	BaseSHA         string `json:"base"`
	CandidateDigest string `json:"candidate_digest"`
	CandidateTree   string `json:"candidate_tree"`
	ReviewKind      string `json:"review_kind"`
}

// intent renders the architect's stated reasoning for the roles downstream.
func (c taskContext) intent() string {
	var b strings.Builder
	if r := strings.TrimSpace(c.Rationale); r != "" {
		b.WriteString(r)
		b.WriteString("\n")
	}
	for i, step := range c.Steps {
		b.WriteString(fmt.Sprintf("  %d. %s\n", i+1, strings.TrimSpace(step)))
	}
	if b.Len() == 0 {
		return "(the architect recorded no additional rationale)"
	}
	return strings.TrimRight(b.String(), "\n")
}

// openRun opens the invocation a submitted run of taskID -- governed or
// assisted -- records and publishes under, and returns it admitted, leased and
// rooted; its caller ends it (endInvocation). A submitted run is an invocation
// of its task exactly as a resumed one is: its emissions wait for the record
// lock under its caller's context while it is live (appendContext), and a
// failed one halts it (fence). Its task ID is minted for this submission, so
// no other invocation of it can be live; one reusing a live task's ID is
// refused here, before anything of it is recorded or published, and the live
// one is untouched.
//
// Its handle is the one RunAttempt hands the submitter, so a refusal here is
// that caller's typed outcome, not silence: a run that is not opened (false)
// is already ended, halted with its refusal, and records nothing more.
func (e *Engine) openRun(ctx context.Context, taskID, task string) (*invocation, bool) {
	inv, first := e.claimRun(taskID)
	refusal := func(err error) *RecordAppendFailure {
		return newRecordAppendFailure(event.New(e.SessionID, taskID, event.SourceSystem, event.TaskCreated, task, nil), err)
	}
	if !first {
		e.refuseInvocation(inv, refusal(fmt.Errorf("%w: task %s already names a submitted run", ErrTaskInvocationLive, taskID)))
		return nil, false
	}
	if err := e.admit(ctx, inv); err != nil {
		e.refuseInvocation(inv, refusal(err))
		return nil, false
	}
	// The admission above is this engine's fast path; the task's authority
	// is the Store's invocation lease, held until the run ends, so no other
	// Engine or process can run or resume the task meanwhile. It waits as
	// the run's root does (appendContext): under the caller's context while
	// the caller is live, and -- for a run its caller withdrew before it
	// began, which still owes the account of its ending -- under an explicit
	// bound.
	leaseCtx, cancelLease := appendContext(inv)
	refused := e.leaseInvocation(leaseCtx, inv, e.Store, event.TaskCreated)
	cancelLease()
	// THE ROOT IS A PREREQUISITE. A task whose TaskCreated the session record
	// did not take has not been created: the run ends here, halted with that
	// failure as its RunAttempt outcome, before any objective, mode, receipt,
	// Sensei, provider or candidate effect of the task exists.
	if refused != nil || e.record(inv, e.Store, event.New(e.SessionID, taskID, event.SourceSystem, event.TaskCreated, task, nil), false) != nil {
		e.endInvocation(inv)
		return nil, false
	}
	return inv, true
}

func (e *Engine) run(ctx context.Context, taskID, task string, how Provenance) {
	inv, ok := e.openRun(ctx, taskID, task)
	if !ok {
		return
	}
	defer e.endInvocation(inv)
	ctx = inv.ctx
	// Recorded before anything reads it, and never written again. The mode
	// event used to be the only place provenance went, so it was announced and
	// then dropped: nothing downstream could tell a task a human asked for from
	// one an AI submitted with identical wording.
	e.recordObjective(taskID, Objective{Text: task, Provenance: how})
	e.announceMode(ctx, taskID, governedMode(how))
	e.execute(ctx, taskID, task)
}

// objective is the process-local projection of the recorded objective: what
// recordedObjective has already established for this task, and nothing more.
// It reads no durable history, so it has no failure to swallow, and a task the
// accessor has not established reads as the zero Objective -- no text and no
// provenance, never a placeholder for either. Nothing may take an objective
// from here that recordedObjective has not first established; a caller that
// needs the objective, or must act on its absence, reads recordedObjective.
func (e *Engine) objective(taskID string) Objective {
	e.mu.Lock()
	defer e.mu.Unlock()
	if o := e.objectives[taskID]; o.Text != "" {
		return o
	}
	// A submission that recorded no bytes established nothing, provenance
	// included, exactly as recordedObjective reads it.
	return Objective{}
}

// objectiveAbsent is the refusal state for a task whose objective nothing
// recorded: no submission in this process, and no TaskCreated in its durable
// session record. It is never an empty objective, a placeholder or the task id.
type objectiveAbsent struct {
	TaskID string
}

func (a objectiveAbsent) Error() string {
	return "no recorded objective for task " + a.TaskID +
		": neither this process's submission nor the durable TaskCreated record holds one"
}

// objectiveUnreadable is the refusal state for a task whose durable session
// record could not be read. It is kept apart from objectiveAbsent because it
// establishes nothing about whether an objective was recorded; it fails closed
// all the same.
type objectiveUnreadable struct {
	TaskID string
	Cause  error
}

func (u objectiveUnreadable) Error() string {
	return "the objective of task " + u.TaskID + " cannot be read: its durable session record is unreadable: " + u.Cause.Error()
}

func (u objectiveUnreadable) Unwrap() error { return u.Cause }

// recordedObjective is the one reader of a task's objective identity.
//
// The objective is created once, at submission, and TaskCreated is its durable
// record. A submission this process holds is authoritative and returned
// unchanged, provenance included. Otherwise the exact bytes are recovered from
// the task's TaskCreated event, under ResumedGoverned: the durable record
// carries the text but not who asked, and a restarted process must not claim
// more than it can show. What is recovered is cached, never over a submission.
// Nothing recorded is objectiveAbsent, returned only once the durable record
// was read and holds no matching non-empty TaskCreated; a record that cannot be
// read is objectiveUnreadable. No continuation may reach an architect turn by
// reading either as an empty objective.
func (e *Engine) recordedObjective(taskID string) (Objective, error) {
	e.mu.Lock()
	o, held := e.objectives[taskID]
	store := e.Store
	e.mu.Unlock()
	if held {
		// A submission that recorded no bytes recorded no objective. Its
		// provenance is not carried either way: reading this as absent can only
		// understate what was established, never claim more.
		if o.Text == "" {
			return Objective{}, objectiveAbsent{TaskID: taskID}
		}
		return o, nil
	}
	if store == nil {
		return Objective{}, objectiveAbsent{TaskID: taskID}
	}
	// The task's canonical member history, and nothing else: a TaskCreated a
	// foreign session wrote, or one that precedes the task's root, is not the
	// task's submission.
	history, err := store.TaskHistory(taskID)
	if err != nil {
		// Unreadable is not absent: nothing has shown that no objective was
		// recorded, only that the record could not be read -- or could not be
		// read as the task's own lineage.
		return Objective{}, objectiveUnreadable{TaskID: taskID, Cause: err}
	}
	if !history.Recorded {
		// No record file has shown nothing either: absence is established
		// only by reading a record that exists.
		return Objective{}, objectiveUnreadable{TaskID: taskID, Cause: fmt.Errorf("the session record does not exist: %w", os.ErrNotExist)}
	}
	// The task's first TaskCreated is its submission; its bytes are the objective.
	text := ""
	for _, ev := range history.Members {
		if ev.Kind == event.TaskCreated {
			text = ev.Summary
			break
		}
	}
	if text == "" {
		return Objective{}, objectiveAbsent{TaskID: taskID}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	// A submission recorded while history was being read wins: the cache never
	// overwrites what this process holds.
	if o, held := e.objectives[taskID]; held {
		if o.Text == "" {
			return Objective{}, objectiveAbsent{TaskID: taskID}
		}
		return o, nil
	}
	if e.objectives == nil {
		e.objectives = make(map[string]Objective)
	}
	recovered := Objective{Text: text, Provenance: ResumedGoverned}
	e.objectives[taskID] = recovered
	return recovered, nil
}

// recordObjective stores the request and its provenance at submission.
func (e *Engine) recordObjective(taskID string, o Objective) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.objectives == nil {
		e.objectives = make(map[string]Objective)
	}
	e.objectives[taskID] = o
}

// observes reports whether a task entered through the observation lane.
func (e *Engine) observes(taskID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.observing[taskID]
}

// markObserving records the lane before the run starts.
func (e *Engine) markObserving(taskID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.observing == nil {
		e.observing = make(map[string]bool)
	}
	e.observing[taskID] = true
}

// terminateRun is the one classifier for how a governed invocation ends when
// it does not complete: a deferred question (already recorded), a caller stop
// or deadline, a provider that proved it cannot serve a role turn, a human
// stop, or a failure. execute and Resume both end through it.
//
// Resume used to have a closure of its own that reported EVERY error as
// WorkflowFailed. A re-plan or an escalation inside a resumed task that
// reached a human decision therefore turned a preserved, deferred obligation
// into a final failure (canonical review of #194 at b23a8ae).
func (e *Engine) terminateRun(ctx context.Context, taskID, task string, err error) {
	// A run halted because its record did not take a governed event is
	// accounted for by its invocation's failure; nothing that depends on the
	// missing record is recorded, reported or published after it.
	if e.halted(ctx) {
		return
	}
	// A deferred authority decision has already recorded itself -- receipt
	// and terminal event together, with the question attached. Reporting it
	// again as a failure or a stop would describe the same moment three
	// ways, and two of them would be wrong: nothing failed, and the human
	// did not withdraw from the work — they declined to answer one question
	// about it.
	if errors.Is(err, errAuthorityDeferred) {
		return
	}
	// An invocation can end while its task continues to owe containment
	// settlement (RULING-366 §3-§4, §13-§14). It is decided here, before
	// cancellation and before every ordinary ending: an in-run containment
	// admission that refused the invocation ends it on that refusal, which no
	// later read can undo (RULING-374); otherwise the durable candidate record
	// -- the one quarantine authority -- is read under its lock, and a
	// workspace that may still be written, or containment that cannot be
	// established, is the truth about how this invocation ended, whoever
	// stopped it and whatever error reached here (RULING-371), and the task
	// is not over.
	if e.terminateQuarantined(ctx, taskID, err) {
		return
	}
	// A stopped run is not a failed one, and recording it as failure would
	// teach the behavioural record that this task shape breaks. The human
	// withdrew; nothing was proved about the work. The outcome is still
	// reported, on a context the cancellation cannot reach, because a run
	// that goes silent when stopped leaves no account of why it ended.
	if ctx.Err() != nil {
		// A deadline and a withdrawal both cancel the context, and they are
		// different evidence. The invocation owes an account either way, and
		// this is it: its ending capability (endingAccount) records exactly
		// the terminal, receipt and disposition records that follow.
		if e.timedOutBy(taskID) {
			const note = "the execution budget expired; the task was stopped and its candidate left in place"
			e.emitRunTerminal(ctx, taskID, event.WorkflowTimedOut, event.SourceSystem,
				runreceipt.OutcomeTimedOut, e.candidateStateFor(taskID), note, nil)
			e.reportOutcome(context.WithoutCancel(ctx), "timed_out", task, note)
			return
		}
		const note = "stopped by the human; the candidate is left as it stands"
		// A human withdrawing is a real terminal outcome, not a failure:
		// recording it as one would teach the behavioural record that this
		// task shape breaks. STOPPED says what happened, and a receipt
		// carrying it is complete.
		e.emitRunTerminal(ctx, taskID, event.WorkflowStopped, event.SourceSystem,
			runreceipt.OutcomeStopped, e.candidateStateFor(taskID), note, nil)
		e.reportOutcome(context.WithoutCancel(ctx), "stopped", task, note)
		return
	}
	// A provider that proved it cannot serve a role turn ends the
	// invocation, not the task.
	if e.blockExternally(ctx, taskID, err) {
		return
	}
	// A resume that could not re-establish the authority its record holds ends
	// the invocation, not the task. Recorded as a failure it was final to
	// FindInterrupted, so the refusal destroyed the obligation it was
	// protecting (2026-09-23; see testedit.go's restoration section). Nothing
	// failed: a check declined to execute under authority it could not verify.
	if e.refuseRestoration(ctx, taskID, err) {
		return
	}
	// A candidate precondition that refused before anything executed ends the
	// invocation, not the task. The refusal is right -- a base is immutable,
	// and a dirty checkout is not the state a candidate governs -- and it is
	// typed here, ahead of the generic failure, because as WorkflowFailed it
	// was final to FindInterrupted (task-1790489127599728062, 2026-09-27).
	if e.refuseCandidatePrecondition(ctx, taskID, err) {
		return
	}
	// The same plan refused at admission twice, unchanged, after its refusal
	// was returned to the architect, ends the invocation, not the task: a
	// refusal of a plan does not establish that the objective is impossible.
	if e.parkPlanAdmission(ctx, taskID, err) {
		return
	}
	// One classifier for both authority paths. A person choosing Stop is not
	// a broken run, and this used to arrive as an anonymous error and be
	// recorded as FAILED -- teaching the behavioural record that this task
	// shape breaks, when what happened is that the human answered and said
	// no.
	e.terminateAuthorityOutcome(ctx, taskID, task, err)
}

// WorkspaceQuarantine is the payload of WorkflowWorkspaceQuarantined: what one
// locked read of the durable candidate record established about the task's
// workspace containment when the invocation ended (RULING-366 §10-§12).
//
// It has two shapes, told apart by Recorded. VERIFIED (Recorded true): the
// record was read and names the containment state unsettled, and the
// invocation, phase, workspace and baseline are the ones it names -- empty
// only when the record names none. UNVERIFIED (Recorded false): containment
// was not established -- the record could not be read under its lock when the
// invocation ended, whatever error, cancellation or timeout ended it
// (RULING-371), or an in-run containment admission refused the invocation and
// no current locked read verifies an unsettled record (RULING-374) -- so it
// carries the task and the actual failure and nothing else.
//
// It is a projection: it never mints, clears or settles a quarantine, and the
// candidate record stays the authority whatever happens to this record.
type WorkspaceQuarantine struct {
	TaskID     string `json:"task_id"`
	Recorded   bool   `json:"recorded"`
	Invocation string `json:"invocation,omitempty"`
	Phase      string `json:"phase,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	Baseline   string `json:"baseline,omitempty"`
	Reason     string `json:"reason"`
	// PendingRefusedMaterial discloses refused production-scope material that
	// was pending when the quarantine ended the invocation; nil, and absent
	// from the record, when none was (RULING-367 §11-§13).
	PendingRefusedMaterial *PendingRefusedMaterial `json:"pending_refused_material,omitempty"`
}

// PendingRefusedMaterial is the one definition of the pending refused-material
// disclosure a WORKSPACE_QUARANTINED terminal carries (RULING-367 §11-§13).
//
// DF-48 disposes of refused material at every terminal; at this one it cannot
// (candidate.Resolve refuses over an unsettled record), so its ordinary
// disposition is suspended by the containment boundary and stays owed. This
// states that, system-produced and nonsecret: the task, the governing refusal
// (absent when it cannot be established), the workspace its candidate
// identity names (absent when none), and Disposition, which is always
// runreceipt.PendingDisposition. It is a projection: it resolves, disposes and
// observes nothing, and grants no release.
type PendingRefusedMaterial struct {
	TaskID      string `json:"task_id"`
	RefusalID   string `json:"refusal_id,omitempty"`
	Workspace   string `json:"workspace,omitempty"`
	Disposition string `json:"disposition"`
	Reason      string `json:"reason"`
}

// pendingRefusedMaterial is the disclosure of the task's refused material
// still pending at a quarantine terminal, or nil when none is. It reads the
// pending record and changes nothing: the material stays armed.
func (e *Engine) pendingRefusedMaterial(taskID string) *PendingRefusedMaterial {
	e.mu.Lock()
	var m *refusedScopeMaterial
	if t := e.attempts[taskID]; t != nil {
		m = t.refusedMaterial
	}
	e.mu.Unlock()
	if m == nil {
		return nil
	}
	p := &PendingRefusedMaterial{TaskID: taskID, RefusalID: strings.TrimSpace(m.refusalID),
		Disposition: runreceipt.PendingDisposition,
		Reason: "refused for production scope; its ordinary disposition was suspended by the workspace containment " +
			"boundary (a quarantined candidate refuses every disposition), so it is neither resolved nor disposed and remains owed"}
	if strings.TrimSpace(m.identity.TaskID) == taskID {
		p.Workspace = strings.TrimSpace(m.identity.Worktree)
	}
	if p.RefusalID == "" {
		p.Reason += "; its governing refusal identity is not established"
	}
	return p
}

// confinementUnsupportedBeforeStart reports the typed refusal of required
// confinement on a platform with no cross-process lock: BeginExecution
// refused with candidate.ErrNoCrossProcessLock, and the boundary failure is
// typed definitely not-started (RULING-367 §5-§6). On such a platform no
// confined execution can have started, because none starts without
// BeginExecution. Typed identity only; no message is read.
func confinementUnsupportedBeforeStart(err error) bool {
	var f *ExecutionBoundaryFailure
	return errors.As(err, &f) && f.notStarted && errors.Is(f.Err, candidate.ErrNoCrossProcessLock)
}

// terminateQuarantined is terminateRun's workspace-quarantine classifier, and
// reports whether it ended the invocation.
//
// A refusal of the one containment check at an in-run gate
// (containmentAdmissionRefusal) is decided first, from that refusal, by
// terminateRefusedAdmission: a later read of the record never turns it into an
// ordinary ending (RULING-374). Every other ending is decided from the durable
// candidate record, read once under its lock (candidate.LoadLocked), never from
// the error alone (terminateOnLockedRead):
//
//	record unsettled          -> VERIFIED quarantine terminal
//	record absent or settled  -> not decided here (the ordinary outcome)
//	locked read failed        -> UNVERIFIED quarantine terminal, whatever
//	                             error, cancellation or timeout ended the
//	                             invocation (RULING-371 §2-§7)
//
// An invocation keeps its ordinary outcome only when containment is
// positively established safe -- a successful locked read showing the record
// absent or settled -- or when a trusted pre-start fact proves that no
// confined execution could have started. A failed locked read is never an
// absent record: a lock that is not released in time, an invalid lock object,
// a refused lock, a torn record and a contradictory embedded identity
// (candidate.ErrIdentityContradiction) all leave containment unestablished.
//
// The trusted pre-start facts, both typed and both read through an ordinary
// candidate.Load that must show the record absent or readable and settled
// (legacy visibility, never settlement proof; RULING-367 §5-§8, RULING-372
// §14-§16):
//
//   - required confinement refused before start because the platform has no
//     cross-process lock (confinementUnsupportedBeforeStart);
//   - the locked read itself failed with candidate.ErrNoCrossProcessLock, on
//     a platform where P1's BeginExecution refuses every required confined
//     execution, and the ending is no workspace safety stop (which would
//     itself name unresolved containment).
//
// A lockless Load that shows the record unsettled, or cannot read it, keeps
// the UNVERIFIED quarantine: the exception never releases anything.
//
// The read failure is the reason; the initiating error, cancellation or
// timeout is kept as context in the summary and never decides.
//
// Refused material pending at the quarantine is disclosed in the terminal and
// its receipt, and left pending (RULING-367 §11-§13).
//
// It writes nothing to the record and inspects no worktree. The terminal goes
// through emitRunTerminal, so its receipt and its event are one record unit;
// no behavioural outcome is reported, because nothing about the work failed.
// A cancellation or an expired budget is kept in the account, not lost.
func (e *Engine) terminateQuarantined(ctx context.Context, taskID string, err error) bool {
	// A refusal of the one containment check at an in-run gate is decided
	// from that refusal, before any later read of the record: a later
	// successful observation does not retroactively authorize the operation
	// the gate refused (RULING-374 §3-§11). Typed identity only.
	var refused *containmentAdmissionRefusal
	if errors.As(err, &refused) {
		e.terminateRefusedAdmission(ctx, taskID, refused)
		return true
	}
	id, ok, readErr := candidate.LoadLocked(e.Repo.Root, taskID)
	return e.terminateOnLockedRead(ctx, taskID, err, id, ok, readErr)
}

// terminateRefusedAdmission ends an invocation whose in-run containment
// admission -- the planned lane's identity load, implement's entry, or the
// question lane's resumePrecondition, each deciding through containmentCheck
// -- refused it (RULING-374 §5-§11). Nothing past the gate ran. The ending is
// the existing WorkflowWorkspaceQuarantined InvocationTerminal, through the
// one emission owner: never WorkflowFailed, no behavioural outcome, no
// candidate transition, and the task stays discoverable.
//
//	the check's locked read failed (ErrContainmentUnestablished)
//	    -> UNVERIFIED, reason the failed admission read; no later read is
//	       consulted, because none can authorize what the gate refused
//	the record was unsettled (*candidate.ErrQuarantined)
//	    -> the record is read once more under its lock: still unsettled ->
//	       VERIFIED, projected from that current record; anything else (a
//	       settled or absent record, a failed read) -> UNVERIFIED, keeping
//	       the original refusal as the reason; settlement is never inferred
//	       from the refusal or from an earlier in-memory identity
//
// The UNVERIFIED account is a history of the refused admission, not a
// candidate disposition: a later resume re-reads the record through the
// locked gate (RULING-374 §7).
func (e *Engine) terminateRefusedAdmission(ctx context.Context, taskID string, refused *containmentAdmissionRefusal) {
	const owed = "; no further workspace execution was authorized, and a later read of the record cannot authorize " +
		"the refused operation: the task's containment must be established by a locked read of its candidate record " +
		"before the task continues"
	var unestablished *containmentUnestablished
	var quarantined *candidate.ErrQuarantined
	var q WorkspaceQuarantine
	var summary string
	switch {
	case errors.As(refused, &unestablished):
		q = WorkspaceQuarantine{TaskID: taskID, Reason: "the containment admission of task " + taskID +
			" failed: its candidate record could not be read under its lock, so its containment state was not " +
			"established: " + unestablished.err.Error()}
		summary = "the invocation of task " + taskID + " ended at an in-run containment admission that refused it: " +
			q.Reason + owed
	case errors.As(refused, &quarantined):
		id, ok, readErr := candidate.LoadLocked(e.Repo.Root, taskID)
		if readErr == nil && ok && id.Unsettled() {
			q, summary = verifiedQuarantine(taskID, id)
			summary += "; the in-run containment admission refused continuation on it, and nothing past it ran"
			break
		}
		now := "no longer reads unsettled under its lock"
		if readErr != nil {
			now = "could not be read under its lock again: " + readErr.Error()
		}
		q = WorkspaceQuarantine{TaskID: taskID, Reason: "the containment admission of task " + taskID +
			" was refused on its candidate record's quarantine (" + quarantined.Error() + "), and the record now " +
			now + "; that later observation does not establish the containment the refused admission could not"}
		summary = "the invocation of task " + taskID + " ended at an in-run containment admission that refused it: " +
			q.Reason + owed
	default:
		// containmentCheck refuses with nothing else; an unknown shape fails
		// closed as an unestablished admission.
		q = WorkspaceQuarantine{TaskID: taskID, Reason: "the containment admission of task " + taskID +
			" refused it: " + refused.Error()}
		summary = "the invocation of task " + taskID + " ended at an in-run containment admission that refused it: " +
			q.Reason + owed
	}
	e.endQuarantined(ctx, taskID, q, summary)
}

// terminateOnLockedRead is terminateQuarantined's decision over the result of
// its one locked read (id, ok, readErr), and reports whether it ended the
// invocation. It is separate only so the typed lockless read result
// (candidate.ErrNoCrossProcessLock), which Linux never produces, can be
// witnessed; nothing but terminateQuarantined calls it in production.
func (e *Engine) terminateOnLockedRead(ctx context.Context, taskID string, err error, id candidate.Identity, ok bool,
	readErr error) bool {
	var q WorkspaceQuarantine
	var summary string
	switch {
	case readErr != nil:
		lockless := errors.Is(readErr, candidate.ErrNoCrossProcessLock) && !isWorkspaceSafetyStop(err)
		var unlocked string
		if confinementUnsupportedBeforeStart(err) || lockless {
			loaded, found, loadErr := candidate.Load(e.Repo.Root, taskID)
			switch {
			case loadErr != nil:
				unlocked = "; its unlocked read failed too: " + loadErr.Error()
			case !found || !loaded.Unsettled():
				return false
			default:
				unlocked = "; its unlocked read (legacy visibility, not a locked observation) names containment that is not settled"
			}
		}
		q = WorkspaceQuarantine{TaskID: taskID, Reason: "the candidate record of " + taskID +
			" could not be read under its lock, so its containment state is not established: " + readErr.Error() + unlocked}
		initiating := "no error"
		if err != nil {
			initiating = err.Error()
		}
		summary = "the invocation ended on " + initiating + " and " + q.Reason +
			"; that ending does not establish containment, so the task stays blocked and is owed containment " +
			"verification or a trusted settlement"
	case !ok || !id.Unsettled():
		return false
	default:
		q, summary = verifiedQuarantine(taskID, id)
	}
	e.endQuarantined(ctx, taskID, q, summary)
	return true
}

// verifiedQuarantine is the VERIFIED projection of a candidate record read
// under its lock and found unsettled: the invocation, phase, workspace and
// baseline it names, and its own reason.
func verifiedQuarantine(taskID string, id candidate.Identity) (WorkspaceQuarantine, string) {
	q := WorkspaceQuarantine{TaskID: taskID, Recorded: true, Workspace: id.Worktree}
	if f := id.InFlight; f != nil {
		q.Invocation, q.Phase, q.Workspace, q.Baseline = f.Invocation, f.Phase, f.Workspace, f.Baseline
	}
	if unsettled := id.Quarantine(); unsettled != nil {
		q.Reason = strings.TrimSpace(unsettled.Reason)
	}
	if q.Reason == "" {
		q.Reason = "the candidate record names an execution whose teardown was never established"
	}
	summary := "the invocation ended while the workspace containment of task " + taskID +
		" is not established (its candidate record: " + q.Reason + "); workspace " + q.Workspace
	if q.Baseline != "" {
		summary += " and baseline workspace " + q.Baseline
	}
	summary += " may still be written, so the task is owed a trusted settlement and nothing ordinary continues it"
	return q, summary
}

// endQuarantined emits the one WorkflowWorkspaceQuarantined terminal of an
// invocation, through emitRunTerminal (its receipt and its event one record
// unit), over an UNKNOWN candidate state. Pending refused material is
// disclosed and left pending; a cancellation or an expired budget is kept in
// the account and does not decide it.
func (e *Engine) endQuarantined(ctx context.Context, taskID string, q WorkspaceQuarantine, summary string) {
	if p := e.pendingRefusedMaterial(taskID); p != nil {
		q.PendingRefusedMaterial = p
		refusal := p.RefusalID
		if refusal == "" {
			refusal = "not established"
		}
		summary += "; refused material (refusal " + refusal + ") is pending: its ordinary disposition was suspended by " +
			"the containment boundary and remains owed"
	}
	if ctx.Err() != nil {
		if e.timedOutBy(taskID) {
			summary += "; the execution budget also expired, and the invocation ends on the quarantine"
		} else {
			summary += "; the invocation was also stopped by the human, and it ends on the quarantine"
		}
	}
	e.noteWorkspaceQuarantine(taskID, q)
	e.emitRunTerminal(ctx, taskID, event.WorkflowWorkspaceQuarantined, event.SourceSystem,
		runreceipt.OutcomeWorkspaceQuarantined, runreceipt.CandidateUnknown, summary, q)
}

// refuseCandidatePrecondition ends the invocation with the typed refusal a
// candidate precondition deserves, and reports whether err was one.
func (e *Engine) refuseCandidatePrecondition(ctx context.Context, taskID string, err error) bool {
	const kept = ". Nothing was executed; the task is preserved and still resumable"
	var moved *candidate.ErrBaseMoved
	if errors.As(err, &moved) && moved != nil {
		e.emitRunTerminal(ctx, taskID, event.WorkflowBaseMovedRefused, event.SourceSystem,
			runreceipt.OutcomeBaseMovedRefused, e.candidateStateFor(taskID), moved.Error()+kept, moved)
		return true
	}
	var dirty *candidate.ErrDirtyCanonical
	if errors.As(err, &dirty) && dirty != nil {
		e.emitRunTerminal(ctx, taskID, event.WorkflowDirtyCanonicalRefused, event.SourceSystem,
			runreceipt.OutcomeDirtyCanonicalRefused, e.candidateStateFor(taskID), dirty.Error()+kept, dirty)
		return true
	}
	return false
}

// resumePrecondition refuses to continue a task whose ALREADY-ESTABLISHED
// candidate can no longer be continued here, before anything durable happens.
//
// It reads the recorded identity and never creates or rewrites one: a task with
// no identity yet has no base to have moved, and establishing one is execute's
// job. The base is checked first, then the canonical checkout's cleanliness,
// read once as the repository-wide condition -- no path is filtered, exempted
// or ignored, so no second cleanliness policy exists beside it.
func (e *Engine) resumePrecondition(ctx context.Context, taskID string) error {
	// Containment is decided by the one containment check, never by an
	// unlocked read of its own (RULING-373 §11).
	existing, ok, err := containmentCheck(e.Repo.Root, taskID)
	if err != nil || !ok {
		return err
	}
	head, err := e.Repo.Head(ctx)
	if err != nil {
		return err
	}
	if strings.TrimSpace(head) != "" && head != existing.BaseSHA {
		return &candidate.ErrBaseMoved{TaskID: taskID, Recorded: existing.BaseSHA, Current: head}
	}
	clean, err := e.Repo.IsClean(ctx)
	if err != nil {
		return err
	}
	if !clean {
		return &candidate.ErrDirtyCanonical{Repository: e.Repo.Root}
	}
	return nil
}

// execute is the governed run itself, separated from how it was entered.
//
// A task resumed after a deferred authority decision re-enters here rather than
// through run: it was created and announced once already, and announcing it a
// second time as a fresh human request would overwrite its real provenance.
func (e *Engine) execute(ctx context.Context, taskID, task string) {
	// Open the run's own record before anything can fail. A run that ends at
	// its first step still emits a receipt, and that receipt says it never
	// reached the gate rather than saying nothing at all.
	e.beginReceipt(taskID)
	// A task re-entering execute on resume -- a recorded task the canonical
	// history holds no plan for, or a deferred question -- may already hold a
	// retained candidate. The receipt opens at NONE, so the inherited
	// candidate is measured before anything here can fail: an early failure
	// must not record "no candidate" beside work sitting on disk. A fresh run
	// has no candidate recorded and is untouched.
	if inherited, ok, err := candidate.Load(e.Repo.Root, taskID); err == nil && ok {
		e.noteInheritedCandidate(taskID, observeInherited(ctx, inherited))
	}
	// A supplied plan governs the run from its first instruction, so its
	// identity is recorded before anything can fail. Waiting until the plan is
	// assembled would let an early failure report no plan for a run that was
	// handed one.
	if supplied := e.planDigest(taskID); supplied != "" {
		e.notePlan(taskID, supplied, "")
	}
	fail := func(err error) { e.terminateRun(ctx, taskID, task, err) }
	// Validation without normalization: an all-whitespace objective states
	// nothing and is refused, while an objective with whitespace around it is
	// carried exactly as submitted.
	if strings.TrimSpace(task) == "" {
		fail(errEmptyTask)
		return
	}
	// The task's P9 state is read from its canonical member history before
	// anything can decide from it; an unknown history is refused, typed, and
	// never routed as an empty one.
	if err := e.taskHistoryRefusal(taskID); err != nil {
		fail(err)
		return
	}
	if !e.Config.Permissions.ReadRepository {
		fail(errNoReadCapability)
		return
	}

	sc, err := sensei.Start(ctx, e.Repo.Root, e.Config.Sensei.Command, e.Config.Sensei.Args)
	// Measured AFTER the client answered initialize: the process that served
	// this run, not the image that was intended to serve it.
	if err == nil {
		pid, ok := sc.ServingPID()
		e.noteServingProducer(taskID, pid, ok)
	} else {
		e.noteServingProducer(taskID, 0, false)
	}
	if err != nil {
		fail(fmt.Errorf("start Sensei: %w", err))
		return
	}
	defer sc.Close()

	workspaceStatus, err := sc.CallTool("sensei_workspace_status", map[string]any{"repo": e.Repo.Root})
	if err != nil {
		fail(fmt.Errorf("Sensei workspace status: %w", err))
		return
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.SenseiResult, firstText(workspaceStatus), workspaceStatus.Structured))

	preflightArgs := map[string]any{"task": task, "files": []string{}, "mode": "compact"}
	// Scope preflight to the domain Sensei just stated in the workspace identity
	// receipt. Left unscoped against a graph hosting more than one domain,
	// Sensei cannot resolve the repository and answers UNKNOWN_IMPACT with a
	// domain_scope blind spot, which is not usable architectural evidence.
	if domain := sensei.RepositoryDomain(workspaceStatus); domain != "" {
		preflightArgs["domain"] = domain
	}
	// THE SUBJECT REVISION IS CAPTURED BEFORE THE QUESTION IS ASKED.
	//
	// Reading HEAD after the response attaches the CHECKOUT AS IT IS NOW to a
	// verdict whose question was issued against the checkout as it was then. If
	// HEAD moves while the call is in flight the envelope pairs an answer with
	// a subject it was never asked about -- a smaller version of the #134
	// defect, produced by the repair for it.
	subjectRevision := repositoryHead(ctx, e.Repo)
	preflight, err := sc.CallTool("awareness_preflight", preflightArgs)
	if err != nil {
		fail(fmt.Errorf("Sensei preflight: %w", err))
		return
	}
	// The start gate's verdict decides whether the lane may proceed at all, so
	// its request travels with it (self-improvement program, priority 4).
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.SenseiResult, firstText(preflight),
		e.preflightRecord(preflightArgs, preflight.Structured,
			subjectRevision, sensei.PreflightGraphDigest(preflight))))

	// The start gate runs before the architect is consulted. Its refusal is not
	// overridable by the architect's decision, because an architect handed a
	// stale or uncertifiable graph produces a confident, specific plan built on
	// invariants that no longer hold — which reads as excellent work.
	// One reading of the repository head, carried through the start and checked
	// against the base the candidate is actually cut from. Reading it twice let
	// the receipt name one base while the candidate was rooted at another if
	// the repository moved in between.
	head := repositoryHead(ctx, e.Repo)
	start, err := certifyStartForLane(workspaceStatus, preflight, head,
		domainFromRemote(e.Repo.OriginURL(ctx)), awarenessAddress(e.Config.Sensei.Args), e.observes(taskID))
	if err != nil {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status, err.Error(), preflight.Structured))
		e.reportOutcome(ctx, "blocked", task, err.Error())
		fail(err)
		return
	}
	// Bound only now. A start the gate refuses installs no graph binding at
	// all: there is no certified generation to name, and a task that never
	// started must not leave one behind for a later turn to read.
	e.bindGraph(ctx, taskID, start)

	e.noteWorld(taskID, head, start.GraphDigest())

	// The observation lane leaves here, before the change lifecycle begins.
	//
	// It used to run the whole governed path and stop near the end, which meant
	// an observation established a candidate identity, wrote
	// .sensei-code/candidates/<task>.json, and left it unresolved -- and an
	// architect that answered "reply" exited through the completion branch
	// above, reporting a read-only run as a completed change.
	//
	// Both were the same defect: the lane was a guard sprinkled into the change
	// workflow rather than a path of its own. Branching here removes both by
	// construction. Nothing below this line can run for an observation, so
	// nothing below it needs to know the lane exists.
	if e.observes(taskID) {
		if err := e.observe(ctx, sc, start, taskID, task, workspaceStatus); err != nil {
			e.reportOutcome(ctx, "blocked", task, err.Error())
			fail(err)
		}
		return
	}

	// The candidate base is pinned here, immediately after the start gate, and
	// not later when the worktree is created.
	//
	// The workflow writes to its own repository between those two points: a
	// Level-3 resolution is persisted into this repository's awareness corpus,
	// which makes the tree dirty. Establishing the base afterwards then refused
	// the run for uncommitted changes the run had itself produced. The gate was
	// right and the ordering was wrong.
	//
	// Pinning it here is also what P0.5 actually meant. The earliest honest
	// moment is the one where Sensei has just certified the workspace and the
	// tree has just been observed clean; every later moment is a moment the
	// system may have perturbed itself.
	identity, err := candidate.Establish(
		e.Repo.Root, taskID, start.Domain(),
		e.Repo.WorktreePath(taskID), e.Repo.WorktreeBranch(taskID),
		repoHead{ctx: ctx, repo: e.Repo}, time.Now(),
	)
	if err != nil {
		e.reportOutcome(ctx, "blocked", task, err.Error())
		fail(err)
		return
	}
	// The receipt names the base the start gate read. If the candidate is cut
	// from a different commit, the repository moved between the two reads and
	// every later claim about "the base" would name one of two things.
	if head != "" && identity.BaseSHA != "" && identity.BaseSHA != head {
		fail(fmt.Errorf(
			"the repository moved between the certified start and the candidate: the start read %s and the candidate is cut from %s",
			short(head), short(identity.BaseSHA)))
		return
	}
	if bound, bindErr := identity.BindGraph(e.Repo.Root, start.GraphBuildCommit(), start.SourceRepoCommit()); bindErr == nil {
		identity = bound
	}

	conversation := e.conversationSoFar(task, 40)
	domain := sensei.RepositoryDomain(workspaceStatus)
	// Assembled before the architect is asked anything, and emitted, so what it
	// was given is a record rather than an assumption.
	retrievedEvidence, repositoryEvidence, standingContext, recordedHistory, consulted := e.architecturalContext(ctx, sc, domain, task)
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.ContextConsulted, consulted.Render(), consulted))
	var decision architectureDecision
	if supplied, ok := e.suppliedPlan(taskID); ok {
		// The bound was handed in. It is routed exactly as an architect's
		// would be; it is not authored here and cannot be revised here.
		decision, err = e.resolveSuppliedPlan(ctx, sc, start, taskID, task, supplied)
	} else {
		decision, err = e.resolveArchitecture(ctx, sc, start, taskID, task, architecturePrompt(
			e.Repo.Root, domain, config.DisplayName(e.Config.Architect.Name), task, conversation,
			firstText(workspaceStatus), firstText(preflight),
			retrievedEvidence, repositoryEvidence, standingContext, recordedHistory))
	}
	if err != nil {
		fail(err)
		return
	}
	if decision.Decision == "reply" {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceArchitect, event.ArchitectSpoke, decision.Message, decision))
		// A conversational answer carries no plan and no review. Claimed, not
		// implied: this branch returns before the plan is ever assembled.
		e.notePlanAbsent(taskID)
		e.emitRunTerminal(ctx, taskID, event.WorkflowCompleted, event.SourceSystem,
			runreceipt.OutcomeUnreviewed, runreceipt.CandidateNone, "", nil)
		return
	}
	// The plan is published as information, not as a gate.
	//
	// There used to be a rendezvous here: "Implement this plan? 1/2". It asked
	// the human to authorize what they had already authorized by typing /run,
	// about a plan the authority router had already ruled on. It produced no
	// evidence, made no decision the router had not made, and recorded nothing
	// durable — the definition of ceremony. Every remaining interruption in a
	// governed run comes from the router naming a Level-3 condition, or from
	// the publication rendezvous, which is a genuinely different decision.
	//
	// The human's "no" did not disappear with it: a running task can be stopped
	// (see Stop), which costs nothing when unused, where a mandatory prompt
	// taxed every run.
	if _, err := e.adoptPlanAttempt(ctx, taskID, task, decision); err != nil {
		fail(err)
		return
	}
	plan := decision.Plan
	tc := taskContext{
		Task:            task,
		Conversation:    conversation,
		WorkspaceStatus: firstText(workspaceStatus),
		Preflight:       firstText(preflight),
		Domain:          sensei.RepositoryDomain(workspaceStatus),
		PlanSource:      e.planSource(taskID),
		PlanDigest:      e.planDigest(taskID),
		Identity:        identity,
	}
	applyPlanScope(&tc, decision)

	if !e.Config.Permissions.CreateWorktrees || !e.Config.Permissions.WriteCandidates {
		fail(errors.New("candidate worktree capability is not granted"))
		return
	}
	if len(e.Config.Implementors) == 0 {
		fail(errors.New("no implementor is configured"))
		return
	}

	e.implement(ctx, sc, start, taskID, &tc, plan, "", fail)
}

// offerPullRequest asks whether to publish an accepted candidate. Publication
// is human-owned, so it is gated twice: the configuration must grant push at
// all, and the human must say yes to this particular change. Sensei Code opens
// the pull request and stops there; merging is never its decision.
func (e *Engine) offerPullRequest(ctx context.Context, taskID string, tc *taskContext, workspace, worker string) publication {
	if !e.Config.Permissions.Push {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.Status,
			"no pull request offered: "+publish.ErrPushNotGranted.Error(), nil))
		return publication{State: notOffered}
	}
	options := []authority.Option{
		{ID: "1", Label: "Open a pull request", Description: "pushes the candidate branch; it is not merged"},
		{ID: "2", Label: "Leave it local", Description: "the candidate stays in its worktree"},
	}
	reason := "Sensei Code can publish the branch. It cannot merge it, and a pull request is not an admission."
	// The behavioral gate informs this decision; it never replaces it. Its
	// answer is shown to the human rather than acted on, because an ungoverned
	// "allowed" means no principle covered the action, and a tool that read only
	// the status would turn the absence of a rule into a permission.
	if verdict := e.behavioralVerdict(ctx, "open a pull request from an AI-generated candidate", tc.Domain); verdict != "" {
		reason += "\n\n" + verdict
	}
	choice, err := e.awaitChoice(ctx, nil, taskID, "", "", "", authority.Decision{
		Level:          authority.Human,
		Subject:        "Open a pull request for this candidate?",
		Reason:         reason,
		Recommendation: "1",
		Options:        options,
	}, options)
	// The error was discarded here, which is how a deferral became a
	// completion. Esc emits WorkflowAwaitingAuthority -- "the question stands"
	// -- and the caller then recorded the run as finished, which
	// FindInterrupted reads as terminal, so /resume answered "nothing to
	// resume" to a question the interface had just promised to ask again.
	switch {
	case errors.Is(err, errAuthorityDeferred):
		return publication{State: deferred}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return publication{State: stopped, Err: err}
	case err != nil:
		return publication{State: failed, Err: err}
	case !strings.HasPrefix(choice, "1:"):
		return publication{State: declined}
	}
	done, err := publish.Open(ctx, publish.Request{
		Workspace: workspace,
		Branch:    e.Repo.WorktreeBranch(taskID),
		Base:      e.Config.Workflow.PublishBase,
		Title:     tc.Task,
		Report:    tc.Report,
		// Exactly the paths the accepted candidate changed, as snapshotted at
		// its last audit. Nothing else in the worktree is published.
		Paths: tc.EvidenceSnapshot.ChangedPaths,
		// The object minted when the candidate was accepted. Publication pushes
		// it and never creates one.
		CandidateCommit: e.candidateCommitFor(taskID),
	}, e.Config.Permissions.Push)
	if err != nil {
		// What already reached the remote is stated. A failed publication that
		// pushed a branch has changed the world, and reporting only the error
		// leaves that change recorded nowhere.
		detail := "pull request not opened: " + err.Error()
		if effects := done.Effects(); effects != "" {
			detail += "\n" + effects
		}
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.Status, detail, map[string]any{
			// No "committed" here: publication does not commit. The candidate's
			// identity was minted at acceptance and is reported by the receipt.
			"pushed": done.Pushed, "candidate": e.candidateCommitFor(taskID),
		}))
		return publication{State: failed, Err: err, Result: done}
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.PullRequestOpened,
		"pull request opened, not merged and not admitted: "+done.URL, map[string]string{"url": done.URL}))
	return publication{State: opened, Result: done}
}

// publication is how far the publication rendezvous got, and why it stopped.
//
// It is returned rather than swallowed because the caller's next three acts --
// which disposition to record, whether to emit a terminal event, and which one
// -- all depend on it. When offerPullRequest returned nothing the caller could
// only assume the one outcome that is wrong in four of the six cases.
type publication struct {
	State  publicationState
	Result publish.Result
	Err    error
}

type publicationState string

const (
	// notOffered: the repository does not grant push, so no question was asked.
	notOffered publicationState = "not_offered"
	// declined: the human chose to leave the candidate local.
	declined publicationState = "declined"
	// deferred: the human left the question standing. NOT an answer, and not a
	// finished run.
	deferred publicationState = "deferred"
	// stopped: the human withdrew attention while the question was open.
	stopped publicationState = "stopped"
	// opened: a pull request exists.
	opened publicationState = "opened"
	// failed: publication was attempted and did not complete.
	failed publicationState = "failed"
)

// Settled reports whether the run may record a terminal outcome. A question the
// human left standing has settled nothing, and neither has a run they stopped.
func (p publication) Settled() bool {
	return p.State != deferred && p.State != stopped
}

// reportUndeliveredNotes says so when the human typed guidance that no worker
// cycle ever read. Silently discarding it would leave the architect believing
// they had steered a run they did not touch.
func (e *Engine) reportUndeliveredNotes(ctx context.Context, taskID string) {
	notes := e.takeNotes(taskID)
	if len(notes) == 0 {
		return
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
		fmt.Sprintf("the task finished before your guidance was read, so it was not delivered: %s",
			strings.Join(notes, " / ")), nil))
}

// emitChangeReport tells the architect what the candidate actually changed.
// Every figure is counted from the diff or quoted from Sensei; nothing is the
// worker's account of its own work.
func (e *Engine) emitChangeReport(ctx context.Context, sc *sensei.Client, taskID string, tc *taskContext, diff, audit string) string {
	change := report.FromDiff(diff)
	change.Audit = audit

	// Ask Sensei what governs the files the candidate actually touched, rather
	// than reusing the preflight taken before anyone knew which files those
	// would be.
	paths := make([]string, 0, len(change.Files))
	for _, f := range change.Files {
		if f.Status != report.Deleted {
			paths = append(paths, f.Path)
		}
	}
	if len(paths) != 0 {
		args := map[string]any{"task": tc.Task, "files": paths, "mode": "compact"}
		if tc.Domain != "" {
			args["domain"] = tc.Domain
		}
		if result, err := sc.CallTool("awareness_preflight", args); err == nil {
			change.Risk = structuredString(result.Structured, "risk_class")
			change.Governing = governingInvariants(result.Structured)
		}
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.ChangeReported, change.Render(tc.Task), change))
	return change.Render(tc.Task)
}

// governingInvariants pulls invariant titles out of preflight's required
// actions. Sensei states them; they are not derived here.
func governingInvariants(structured map[string]any) []string {
	actions, _ := structured["required_actions"].([]any)
	var out []string
	for _, action := range actions {
		text, _ := action.(string)
		if rest, ok := strings.CutPrefix(text, "Verify invariant still holds: "); ok {
			out = append(out, rest)
		}
	}
	return out
}

func structuredString(structured map[string]any, key string) string {
	value, _ := structured[key].(string)
	return value
}

// behavioralVerdict asks the behavioral gate about an action and returns the
// line a human should read before deciding. It returns "" when no gate is
// configured, and reports a gate that could not answer rather than treating
// silence as approval.
func (e *Engine) behavioralVerdict(ctx context.Context, action, target string) string {
	decision, err := behavioral.New(e.Config.Behavioral).CheckAction(ctx, action, target)
	switch {
	case errors.Is(err, behavioral.ErrNotConfigured):
		return ""
	case err != nil:
		return "behavioral gate: could not be reached, so it gave no answer (" + err.Error() + ")"
	}
	return decision.Summary()
}

// reportOutcome files what became of a task with the behavioral service, so
// principles are learned from real runs. It is deliberately fire-and-forget:
// the workflow's own result is what happened, whether or not the fact could be
// filed, and a reporting failure must never turn a successful task into a
// failed one.
func (e *Engine) reportOutcome(ctx context.Context, status, task, note string) {
	client := behavioral.New(e.Config.Behavioral)
	if err := client.Record(ctx, behavioral.Outcome{
		Status: status,
		Theme:  "sensei_code.candidate_workflow",
		Note:   strings.TrimSpace(task + " -- " + note),
	}); err != nil && !errors.Is(err, behavioral.ErrNotConfigured) {
		_ = e.emitDiagnostic(event.New(e.SessionID, "", event.SourceSystem, event.Status,
			"behavioral outcome not recorded: "+err.Error(), nil))
	}
}

// decisionAuthority reports who actually authorized this work.
//
// The answer is read from what happened, not asserted. If a Level-3 condition
// reached the human during this task, the record says so and names the
// condition and the option they chose. If none did, the work was decided
// architecturally by the architect inside a region Sensei certified, and the
// human's contribution was authorizing the task — which is what /run is. Saying
// "accepted by the human" for that case, as this once did unconditionally,
// attributes to a person a judgement they never made.
//
// A task history that cannot be read as the task's canonical lineage claims
// no owner: who authorized the work is then unknown, and is neither "a human"
// nor "the architect". The zero Authority is returned and the task's history
// is recorded unavailable (noteTaskHistoryUnavailable), which recordDecision
// reads before it writes anything.
func (e *Engine) decisionAuthority(taskID string, start certifiedStart) decision.Authority {
	certified := strings.TrimSpace(start.Domain())
	if commit := strings.TrimSpace(start.GraphBuildCommit()); commit != "" {
		certified = strings.TrimSpace(certified + " @ " + commit)
	}
	answered, err := e.authorityDecisions(taskID)
	if err != nil {
		e.noteTaskHistoryUnavailable(taskID, err)
		return decision.Authority{}
	}
	if len(answered) != 0 {
		// The last answer is the one the plan finally rested on: an earlier
		// condition that was answered and then superseded did not authorize
		// the work that shipped.
		last := answered[len(answered)-1]
		return decision.Authority{
			Owner:       decision.Human,
			CertifiedBy: certified,
			Condition:   last.Condition,
			Resolution:  last.Chosen,
		}
	}
	// Who decided and what the human granted are read from what the task
	// recorded, not from which agent is configured. A supplied plan was decided
	// by nobody in the run, and a headless submission was granted by nobody a
	// person is established to be.
	decidedBy := e.architectLabel(taskID)
	if p, ok := e.suppliedPlan(taskID); ok {
		decidedBy = "supplied plan sha256 " + p.Digest + " (not architect-produced)"
	}
	// Provenance only, read through the one accessor. An objective it cannot
	// establish grants nothing, and the grant says why rather than naming a
	// provenance nothing recorded.
	grant := "none established: "
	if o, err := e.recordedObjective(taskID); err != nil {
		grant += err.Error()
	} else if o.HumanAuthorized() {
		grant = "task execution via /run"
	} else {
		grant += string(o.Provenance)
	}
	return decision.Authority{
		Owner:       decision.Architectural,
		CertifiedBy: certified,
		DecidedBy:   decidedBy,
		HumanGrant:  grant,
	}
}

// recordDecision writes the accepted plan into Sensei as an architectural
// decision, so the reason this work was authorized outlives the session and any
// agent can read it later. A decision Sensei would refuse is reported, never
// padded with invented links to make it pass.
//
// The entry is written under the task's owned decision root, not the canonical
// checkout and not the reviewed candidate: the canonical tracked status stays
// unchanged and the published branch stays the reviewed tree. The recorded
// event names the pending file, because that is where the human promotion step
// finds it.
func (e *Engine) recordDecision(ctx context.Context, taskID string, tc *taskContext, start certifiedStart, changed []string) {
	authorizedBy := e.decisionAuthority(taskID, start)
	if err := e.historyUnavailable(taskID); err != nil {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.DecisionRecorded,
			"decision not recorded: who authorized it cannot be established: "+err.Error(), nil))
		return
	}
	record := decision.Record{
		Title:        strings.TrimSpace(tc.Rationale),
		Rationale:    tc.Task,
		Authority:    authorizedBy,
		Consequences: tc.Consequences,
		SourceFiles:  changed,
		Invariants:   tc.Invariants,
		Repo:         tc.Domain,
		Domain:       tc.Domain,
		WriteRoot:    decision.OwnedRoot(e.Repo.Root, taskID),
	}
	if strings.TrimSpace(record.Title) == "" {
		record.Title = tc.Task
	}
	err := decision.Write(ctx, record)
	if err == nil {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.DecisionRecorded,
			"architectural decision recorded for review: "+record.Title+
				" (pending promotion at "+decision.PendingPath(record.WriteRoot)+")", nil))
		return
	}
	// Not recording is a gap in the shared memory, so it is said out loud
	// rather than swallowed.
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.DecisionRecorded,
		"decision not recorded: "+err.Error(), nil))
}

// changedPaths lists the files a candidate actually touched, so a decision
// references work that exists rather than work that was intended.
func changedPaths(diff string) []string {
	var out []string
	for _, change := range report.FromDiff(diff).Files {
		if change.Status != report.Deleted {
			out = append(out, change.Path)
		}
	}
	return out
}

// proposedPlan is the PlanProposed payload: the decision plus who authored it.
//
// The source lives on the record and not on architectureDecision itself, so a
// supplied file cannot carry one (ParseSuppliedPlan refuses unknown fields)
// while the engine-written record always does. It is what a resume reads to
// re-establish the bound, so a restart cannot turn a supplied plan back into
// one the architect may revise.
type proposedPlan struct {
	architectureDecision
	PlanSource PlanSource `json:"plan_source,omitempty"`
	PlanDigest string     `json:"plan_digest,omitempty"`
	// Architect is the provider that actually answered, which with a fallback
	// roster is not necessarily the configured first entry.
	//
	// It lives here and not on architectureDecision for the same reason
	// PlanSource does: the decision struct is decoded from the model's own
	// output, so a field on it would be something an agent could state. A plan
	// that could name its own author could name somebody else.
	Architect string `json:"architect,omitempty"`
	// PlanAttemptID is the canonical identity of the plan attempt this
	// PlanProposed makes operative (planAttemptID). Absent only on records
	// written before plan attempts existed, which keep that compatibility
	// reading: absence is absence, and no identity is minted for them.
	PlanAttemptID string `json:"plan_attempt_id,omitempty"`
}

// THE CANONICAL PLAN ATTEMPT.
//
// Every operative architecture plan has one canonical durable identity, and all
// plan-local authority -- prospective grants, existing-test edit grants, the
// explicit empty grant set, admission refusals -- binds to it. It is ONE
// identity function, used by the fresh run, every re-plan and every resume: a
// test-edit, prospective, refusal or resume path that hashed its own fragment
// of the plan would be a second identity that can disagree with this one
// (Objectives 61 and 63, run 1, 2026-10-03, each invented one).
//
// The lifecycle is two durable events. PlanAttemptStarted is written when a
// plan is routed, BEFORE any plan-local authority is derived under it, so every
// grant and refusal has an identity to bind to. PlanProposed carrying the same
// id is the one operative transition: it supersedes the previous attempt whole,
// and its grant state with it. A resume reconstructs exactly the attempt the
// newest PlanProposed names and verifies it by recomputing this identity from
// the recorded plan; it never derives a different one and never mints one.

// planAttemptIdentityVersion names the identity rule. A change to what the
// identity binds is a change to this string, never a silent reinterpretation.
const planAttemptIdentityVersion = "sensei-code/plan-attempt/v1"

// planAttemptIdentity is everything a PlanAttemptID binds, serialized whole.
//
// Plan is the COMPLETE architect-plan contract exactly as it was routed --
// prose, steps, files, mode, claims, prospective surfaces, test edits,
// declared_effects and every other field -- not a summary, a file list or a
// hand-picked projection, and not normalized: the contract defines no ordering
// as semantically irrelevant, so this rule invents none. Two plans that differ
// in any canonical field, one declared effect included, are two attempts.
type planAttemptIdentity struct {
	Version string `json:"version"`
	TaskID  string `json:"task_id"`
	// Objective is the task's objective, byte for byte.
	Objective string `json:"objective"`
	// World is the candidate's pinned base.
	World      string               `json:"world"`
	PlanSource PlanSource           `json:"plan_source"`
	PlanDigest string               `json:"plan_digest"`
	Plan       architectureDecision `json:"plan"`
}

// planAttemptID is the ONE canonical identity function: the SHA-256 of the
// complete planAttemptIdentity, lowercase hex. Deterministic and re-derivable
// from the durable record by anyone holding it -- nothing process-local, random
// or counted enters it.
func planAttemptID(taskID, objective, world string, source PlanSource, suppliedDigest string, d architectureDecision) (string, error) {
	raw, err := json.Marshal(planAttemptIdentity{
		Version: planAttemptIdentityVersion, TaskID: taskID, Objective: objective, World: world,
		PlanSource: source, PlanDigest: suppliedDigest, Plan: d,
	})
	if err != nil {
		return "", fmt.Errorf("the plan attempt identity cannot be serialized: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// planAttempt is one routed plan and the identity it was routed under.
type planAttempt struct {
	ID         string               `json:"plan_attempt_id"`
	TaskID     string               `json:"task_id"`
	World      string               `json:"world"`
	PlanSource PlanSource           `json:"plan_source"`
	PlanDigest string               `json:"plan_digest,omitempty"`
	Plan       architectureDecision `json:"plan"`
	// objective is the objective the identity was derived from. It is not
	// part of the record; a checkpoint carries it in planAttemptBinding.
	objective string
}

// planAttemptBinding is a plan attempt together with the objective its
// identity was derived from: the canonical input from which the Objective-64
// identity can be derived again, which a stored id alone is not.
type planAttemptBinding struct {
	Objective string      `json:"objective"`
	Attempt   planAttempt `json:"attempt"`
}

func (a planAttempt) binding() planAttemptBinding {
	return planAttemptBinding{Objective: a.objective, Attempt: a}
}

// verify establishes b as a canonical plan attempt of taskID: the attempt's own
// record derives, through planAttemptID, exactly the identity it names. An id
// that merely matches as a string establishes nothing.
func (b planAttemptBinding) verify(taskID string) error {
	a := b.Attempt
	if a.ID == "" || a.TaskID != taskID {
		return fmt.Errorf("plan attempt %s is not an attempt of task %s", orNone(short12(a.ID), "none"), taskID)
	}
	id, err := planAttemptID(a.TaskID, b.Objective, a.World, a.PlanSource, a.PlanDigest, a.Plan)
	if err != nil {
		return err
	}
	if id != a.ID {
		return fmt.Errorf("the recorded plan does not derive its plan attempt identity: recorded %s, derived %s", short12(a.ID), short12(id))
	}
	return nil
}

// planAttemptRefusal is the PlanAttemptRefused payload: the typed
// plan-admission refusal of one canonical plan attempt.
//
// RefusalID is the refusal's canonical identity (planAdmissionRefusalID): the
// attempt, the refusal class, the exact declarations under admission, the
// reason, and the identity of the governing evidence the refusal was decided
// on. It is what "the same refusal again" means, and nothing else does.
type planAttemptRefusal struct {
	PlanAttemptID string                    `json:"plan_attempt_id"`
	TaskID        string                    `json:"task_id"`
	Reason        string                    `json:"reason"`
	Class         planAdmissionRefusalClass `json:"refusal_class,omitempty"`
	// Declaration is the plan's exact declarations of the refused class, as
	// the plan stated them.
	Declaration json.RawMessage `json:"declaration,omitempty"`
	// GoverningEvidenceID is the identity of the governing evidence -- world,
	// certified graph, scoped preflight and recorded grant state -- the
	// refusal was decided against (planAdmissionEvidenceID).
	GoverningEvidenceID string `json:"governing_evidence_id,omitempty"`
	RefusalID           string `json:"refusal_id,omitempty"`
	// Continuation is the workflow's recorded decision on how this refusal
	// continues: session.PlanAdmissionContinuationArchitectTurn when the shared
	// boundary returned it to the architect, so the task is owed an architect
	// turn for it; empty when it was recorded as evidence only. It is decided
	// by continueAfterAdmissionRefusal and nowhere else, and is not part of
	// the refusal's identity.
	Continuation string `json:"continuation,omitempty"`
}

// taskPlanAttempts is one task's plan-attempt state in this process: the
// attempt routing most recently began, and the one the operative transition
// (or a verified restoration) installed, with the grant state it owned.
type taskPlanAttempts struct {
	pending              planAttempt
	operative            planAttempt
	operativeProspective []prospectiveGrant
	operativeEdits       []testEditGrant
	// refused are the canonical refusal records already recorded for this
	// task, keyed by their identity -- each bound to its attempt, since the
	// attempt is part of the identity -- so each refusal is recorded exactly
	// once, and a refusal met again under an identity already recorded is the
	// repetition behaviour 7 bounds. They are the one source refusalRecurs
	// reads.
	refused map[string]planAttemptRefusal
	// restoredRefusals are the durable refusals a resume reconstructed, held
	// to be presented to the architect's next turn once. Evidence only: they
	// confer no grant and make no attempt operative.
	restoredRefusals []planAttemptRefusal
	// owedRefusal is the restored refusal the session projection names as
	// owed: the one the task's next architect turn is owed. Evidence only,
	// like the rest.
	owedRefusal *planAttemptRefusal
	// recordedProspective and recordedEdits are the grant records written for
	// each attempt, as written: the recorded authority facts routing reads,
	// never the in-memory grant state another routing may have replaced.
	recordedProspective map[string]prospectiveRecord
	recordedEdits       map[string]testEditRecord
	// scopedPreflight is, per attempt, the scoped preflight decision its
	// routing was decided on: governing evidence a refusal of that attempt
	// names (planAdmissionEvidenceID).
	scopedPreflight map[string]sensei.PreflightDecision
	// unrecorded is, per attempt, the first grant write that failed: an
	// attempt holding authority no record carries is never adopted.
	unrecorded map[string]error
	// operativeCoverageWorld is the world the operative attempt's coverage was
	// computed in, reinstated with its grant state.
	operativeCoverageWorld string
	// proposalGuard is set only while returnProductionScopeRefusal asks the
	// architect to answer a DF-48 refusal: the refused attempt a returned
	// decision must not reproduce, checked before every routePlan.
	proposalGuard *refusedProposal
	// refusedMaterial is the candidate a live DF-48 production_scope refusal
	// made non-authoritative material, frozen at the refusal, until the
	// terminal boundary disposes of it or a replacement attempt is adopted.
	refusedMaterial *refusedScopeMaterial
}

// refusedScopeMaterial is what a live production_scope refusal froze of the
// candidate it refused: the full refusal ID, the candidate identity, and the
// evidence measured of the refused capture.
type refusedScopeMaterial struct {
	refusalID string
	identity  candidate.Identity
	evidence  taskstate.Evidence
}

// planAttemptsOf is t's state, created on first use. The caller holds e.mu.
func (e *Engine) planAttemptsOf(taskID string) *taskPlanAttempts {
	if e.attempts == nil {
		e.attempts = map[string]*taskPlanAttempts{}
	}
	t := e.attempts[taskID]
	if t == nil {
		t = &taskPlanAttempts{}
		e.attempts[taskID] = t
	}
	if t.refused == nil {
		t.refused = map[string]planAttemptRefusal{}
		t.recordedProspective = map[string]prospectiveRecord{}
		t.recordedEdits = map[string]testEditRecord{}
		t.scopedPreflight = map[string]sensei.PreflightDecision{}
		t.unrecorded = map[string]error{}
	}
	return t
}

// beginPlanAttempt records d as a plan attempt of this task -- durably, BEFORE
// any plan-local authority is derived under it -- and makes it the attempt
// that authority binds to. Every routed plan begins here: initial, re-planned,
// supplied and resumed alike.
//
// The start record is the prerequisite of everything bound to the attempt, so
// its write is acknowledged: a start that could not be recorded is returned as
// an error and nothing is derived under an identity no record establishes.
func (e *Engine) beginPlanAttempt(ctx context.Context, taskID, task string, d architectureDecision) (planAttempt, error) {
	world := strings.TrimSpace(e.governedBase(taskID))
	source, digest := e.planSource(taskID), e.planDigest(taskID)
	id, err := planAttemptID(taskID, task, world, source, digest, d)
	if err != nil {
		return planAttempt{}, err
	}
	a := planAttempt{ID: id, TaskID: taskID, World: world, PlanSource: source, PlanDigest: digest, Plan: d, objective: task}
	if err := e.emitDurableIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.PlanAttemptStarted,
		"plan attempt "+short12(id)+" routed; plan-local authority derived for it binds to this identity", a)); err != nil {
		return planAttempt{}, fmt.Errorf("plan attempt %s cannot be routed: %w", short12(id), err)
	}
	e.notePlanAttemptStarted(taskID, id)
	e.mu.Lock()
	e.planAttemptsOf(taskID).pending = a
	e.mu.Unlock()
	// The run's receipt names the bound before routing can end the run. A
	// proceed decision is a bound; an escalation is a question, and names none.
	if d.Decision == "proceed" {
		e.notePlan(taskID, digest, id)
	}
	return a, nil
}

// pendingPlanAttempt is the attempt routing most recently began for a task.
func (e *Engine) pendingPlanAttempt(taskID string) planAttempt {
	e.mu.Lock()
	defer e.mu.Unlock()
	if a := e.attempts[taskID]; a != nil {
		return a.pending
	}
	return planAttempt{}
}

// operativePlanAttempt is the attempt the operative transition, or a verified
// restoration, installed for a task. Zero when none is operative.
func (e *Engine) operativePlanAttempt(taskID string) planAttempt {
	e.mu.Lock()
	defer e.mu.Unlock()
	if a := e.attempts[taskID]; a != nil {
		return a.operative
	}
	return planAttempt{}
}

// recordProspectiveGrants and recordTestEditGrants write one grant record bound
// to the pending attempt, ACKNOWLEDGED, and only once it is written keep it, as
// written, as that attempt's recorded authority. A record that could not be
// written is returned as the error it is: nothing is installed for it, and the
// attempt it belongs to cannot be adopted (requireRecordedGrantState).
func (e *Engine) recordProspectiveGrants(ctx context.Context, taskID, summary string, rec prospectiveRecord) error {
	if err := e.emitDurableIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.ProspectiveGranted, summary, rec)); err != nil {
		e.noteGrantRecordFailure(taskID, rec.PlanAttemptID, err)
		return err
	}
	gate := e.authorityGate(taskID)
	gate.Lock()
	e.mu.Lock()
	e.planAttemptsOf(taskID).recordedProspective[rec.PlanAttemptID] = rec
	e.mu.Unlock()
	gate.Unlock()
	return nil
}

func (e *Engine) recordTestEditGrants(ctx context.Context, taskID, summary string, rec testEditRecord) error {
	if err := e.emitDurableIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.TestEditGranted, summary, rec)); err != nil {
		e.noteGrantRecordFailure(taskID, rec.PlanAttemptID, err)
		return err
	}
	gate := e.authorityGate(taskID)
	gate.Lock()
	e.mu.Lock()
	e.planAttemptsOf(taskID).recordedEdits[rec.PlanAttemptID] = rec
	e.mu.Unlock()
	gate.Unlock()
	return nil
}

// noteGrantRecordFailure keeps the first grant write that failed for an
// attempt, so the attempt is refused adoption even where the failure surfaced
// through a function that returns no error (derivedCoverage).
func (e *Engine) noteGrantRecordFailure(taskID, attempt string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.planAttemptsOf(taskID)
	if t.unrecorded[attempt] == nil {
		t.unrecorded[attempt] = err
	}
}

// requireRecordedGrantState is the fail-closed check that the pending attempt's
// COMPLETE grant state -- prospective and existing-test, explicit even when
// empty -- was durably recorded, with no grant write for it having failed.
// Authority that no restart could reconstruct is not used, and an attempt
// holding it is not made operative.
func (e *Engine) requireRecordedGrantState(taskID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.planAttemptsOf(taskID)
	id := t.pending.ID
	if err := t.unrecorded[id]; err != nil {
		return fmt.Errorf("the grant state of plan attempt %s was not recorded durably, so it holds no authority: %w", short12(id), err)
	}
	_, prospective := t.recordedProspective[id]
	_, edits := t.recordedEdits[id]
	if !prospective || !edits {
		return fmt.Errorf("the grant state of plan attempt %s was never recorded, so it holds no authority", short12(id))
	}
	return nil
}

// recordedGrants is the grant state recorded for one attempt of a task: zero
// records, holding no grant, for an attempt nothing was recorded for.
func (e *Engine) recordedGrants(taskID, attempt string) (prospectiveRecord, testEditRecord) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.attempts[taskID]
	if t == nil || t.refused == nil {
		return prospectiveRecord{}, testEditRecord{}
	}
	return t.recordedProspective[attempt], t.recordedEdits[attempt]
}

// planAdmissionRefusal marks an error that MECHANICALLY establishes that the
// pending plan attempt is inadmissible: a declared create or existing-test edit
// the attempt's own recorded grants refuse, a human's recorded decline of the
// plan's condition, or a supplied plan that only a revision could admit. It is
// set at exactly those branches and nowhere else, each naming its class.
//
// It wraps the refusal unchanged -- the same text, and errors.Is/As see through
// it. An instrument that could not answer, a response that could not be
// decoded, a probe, provider or persistence failure is NOT a refusal of the
// plan, and is never recorded as one.
//
// Its class decides its continuation, at ONE boundary
// (continueAfterAdmissionRefusal), never at a call site: a class that establishes only that THIS plan
// cannot proceed returns to the architect; every other class is routed exactly
// as it was before.
type planAdmissionRefusal struct {
	class planAdmissionRefusalClass
	// declaration is the plan's exact declarations of this class.
	declaration json.RawMessage
	cause       error
}

func (r *planAdmissionRefusal) Error() string { return r.cause.Error() }

func (r *planAdmissionRefusal) Unwrap() error { return r.cause }

// planAdmissionRefusalClass is the closed vocabulary of plan-admission refusal
// classes, read by membership.
type planAdmissionRefusalClass string

const (
	// refusalProspectiveAdmission: a declared prospective surface holds no
	// valid canonical grant in the attempt's recorded grant state (DF-37).
	refusalProspectiveAdmission planAdmissionRefusalClass = "prospective_admission"
	// refusalTestEditAdmission: a declared existing-test edit holds no valid
	// grant in the attempt's recorded state, or the pinned world already
	// determines that the declared edit is refused (DF-37b, DF-23 projection).
	refusalTestEditAdmission planAdmissionRefusalClass = "test_edit_admission"
	// refusalAuthorityDeclined: a human's recorded answer declined a condition
	// the plan still requires. A human-owned answer, not a plan-shape fact.
	refusalAuthorityDeclined planAdmissionRefusalClass = "authority_declined"
	// refusalSuppliedPlan: a supplied plan only a revision could admit, and no
	// architect in this run may revise it.
	refusalSuppliedPlan planAdmissionRefusalClass = "supplied_plan_unrevisable"
	// refusalProductionScope (DF-48): candidate inspection found existing
	// production files the OPERATIVE attempt, valid at the candidate's pinned
	// world, does not name. It refuses that attempt's scope, not the
	// objective; the candidate is preserved with no authority.
	refusalProductionScope planAdmissionRefusalClass = "production_scope"
	// refusalNoGovernedChange (RULING-387 Q1): a candidate-edit plan every
	// planned path of which is an ignored output. The classification rightly
	// asks no artifact question of them, and that silence is not a deliverable:
	// no governed change remains for a candidate to carry.
	refusalNoGovernedChange planAdmissionRefusalClass = "no_governed_change"
)

// returnsToArchitect reports whether a refusal of this class establishes only
// that the proposed plan cannot lawfully proceed -- the plan's own declarations
// against its own freshly derived grants -- so the architect may lawfully
// propose a different one. Membership, never exclusion: an unknown class is
// routed as it always was.
func (c planAdmissionRefusalClass) returnsToArchitect() bool {
	switch c {
	case refusalProspectiveAdmission, refusalTestEditAdmission, refusalProductionScope, refusalNoGovernedChange:
		return true
	}
	return false
}

// refuseNoGovernedChange is the empty-governed-change gate (RULING-387 Q1): a
// candidate-edit plan whose planned paths are ALL ignored outputs is refused
// admission, its ignored-output facts kept on the record. It reads the
// governing artifact set after classification, never whether the plan's file
// list is empty: an empty plan, an observation and a plan with any governed
// path beside its outputs keep their existing semantics. The refusal returns
// to the architect, who may propose a plan that carries a governed change.
func refuseNoGovernedChange(a Action) error {
	if a.Stage != StageCandidateEdit || len(a.IgnoredOutputs) == 0 || len(a.artifactFiles()) != 0 {
		return nil
	}
	return refusePlanAdmission(refusalNoGovernedChange, a.IgnoredOutputs, fmt.Errorf(
		"no governed change remains in the plan: every planned path is an ignored output of the pinned world (%s), "+
			"which no candidate can carry and which grants nothing; a candidate-edit plan must name at least one governed deliverable",
		strings.Join(a.IgnoredOutputs, ", ")))
}

// refusePlanAdmission marks err as a refusal of the pending attempt, of class
// c, over the plan's exact declarations of that class (nil when the class has
// none).
func refusePlanAdmission(c planAdmissionRefusalClass, declaration any, err error) error {
	if err == nil {
		return nil
	}
	var raw json.RawMessage
	if declaration != nil {
		raw, _ = json.Marshal(declaration)
	}
	return &planAdmissionRefusal{class: c, declaration: raw, cause: err}
}

// planAdmissionRefusalIdentityVersion names the refusal identity rule.
const planAdmissionRefusalIdentityVersion = "sensei-code/plan-admission-refusal/v1"

// planAdmissionEvidenceID is the identity of the governing evidence a refusal
// was decided against: the pinned world, the certified graph identity the task
// is bound to, the scoped preflight decision the attempt was routed on, and the
// attempt's COMPLETE recorded grant state, as recorded. A re-certified graph, a
// changed scoped answer, a newly established grant or one no longer derived is
// a different identity, and so new evidence.
func planAdmissionEvidenceID(world, graph string, scoped sensei.PreflightDecision, p prospectiveRecord, t testEditRecord) string {
	raw, _ := json.Marshal(struct {
		Version     string                   `json:"version"`
		World       string                   `json:"world"`
		Graph       string                   `json:"certified_graph"`
		Scoped      sensei.PreflightDecision `json:"scoped_preflight"`
		Prospective prospectiveRecord        `json:"prospective"`
		TestEdits   testEditRecord           `json:"test_edits"`
	}{planAdmissionRefusalIdentityVersion, world, graph, scoped, p, t})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// planAdmissionRefusalID is the canonical refusal identity. The canonical
// PlanAttemptID is consumed, never recomputed: sameness of the plan is that
// identity's to decide, and is not reconstructed here from prose or slices.
func planAdmissionRefusalID(r planAttemptRefusal) string {
	raw, _ := json.Marshal(struct {
		Version     string                    `json:"version"`
		Attempt     string                    `json:"plan_attempt_id"`
		Task        string                    `json:"task_id"`
		Class       planAdmissionRefusalClass `json:"refusal_class"`
		Declaration json.RawMessage           `json:"declaration"`
		Reason      string                    `json:"reason"`
		Evidence    string                    `json:"governing_evidence_id"`
	}{planAdmissionRefusalIdentityVersion, r.PlanAttemptID, r.TaskID, r.Class, r.Declaration, r.Reason, r.GoverningEvidenceID})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// admissionRefusalOf is the typed refusal record cause establishes for the
// pending attempt, or false when cause is not a refusal of a started attempt
// that is not already operative.
func (e *Engine) admissionRefusalOf(taskID string, cause error) (planAttemptRefusal, bool) {
	var refusal *planAdmissionRefusal
	if !errors.As(cause, &refusal) {
		return planAttemptRefusal{}, false
	}
	e.mu.Lock()
	t := e.planAttemptsOf(taskID)
	a, operative := t.pending, t.operative.ID
	if refusal.class == refusalProductionScope {
		// A candidate-scope refusal refuses the OPERATIVE attempt the
		// candidate was inspected under -- that attempt and no other.
		var scope *productionScopeRefutation
		if !errors.As(cause, &scope) || !scope.amendable() || scope.attempt != t.operative.ID {
			e.mu.Unlock()
			return planAttemptRefusal{}, false
		}
		a, operative = t.operative, ""
	}
	p, ed, scoped := t.recordedProspective[a.ID], t.recordedEdits[a.ID], t.scopedPreflight[a.ID]
	graph := ""
	if b := e.graphs[taskID]; b != nil {
		graph = b.Digest
	}
	e.mu.Unlock()
	if a.ID == "" || a.ID == operative {
		return planAttemptRefusal{}, false
	}
	r := planAttemptRefusal{PlanAttemptID: a.ID, TaskID: taskID, Reason: refusal.cause.Error(),
		Class: refusal.class, Declaration: refusal.declaration,
		GoverningEvidenceID: planAdmissionEvidenceID(a.World, graph, scoped, p, ed)}
	r.RefusalID = planAdmissionRefusalID(r)
	return r, true
}

// noteScopedPreflight keeps the scoped preflight decision the pending attempt
// is routed on, as governing evidence of any refusal of that attempt.
func (e *Engine) noteScopedPreflight(taskID string, scoped sensei.PreflightDecision) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.planAttemptsOf(taskID)
	t.scopedPreflight[t.pending.ID] = scoped
}

// refusalRecorded reports whether this exact refusal identity is recorded for
// the task.
func (e *Engine) refusalRecorded(taskID, refusalID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.planAttemptsOf(taskID).refused[refusalID]
	return ok
}

// refusalRecurs reports whether rec recurs against the task's recorded
// refusals: its exact canonical identity is already recorded, or -- for
// production_scope, whose one architectural reconsideration belongs to the
// task's candidate scope and not to any path -- a production_scope refusal of
// the task is already recorded as returned to the architect, whichever paths
// either names. It reads the recorded refusals alone; it counts nothing.
func (e *Engine) refusalRecurs(taskID string, rec planAttemptRefusal) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.planAttemptsOf(taskID)
	if _, ok := t.refused[rec.RefusalID]; ok {
		return true
	}
	if rec.Class != refusalProductionScope {
		return false
	}
	for _, r := range t.refused {
		if r.Class == refusalProductionScope && r.Continuation == session.PlanAdmissionContinuationArchitectTurn {
			return true
		}
	}
	return false
}

// PlanAdmissionRefused ends an INVOCATION, never the task: the architect was
// returned a typed plan-admission refusal and answered with the materially
// same refused plan -- the same canonical PlanAttemptID, refused under the same
// canonical refusal identity, with no new governed evidence. No third identical
// plan is requested. The payload is the refusal itself, so a resume presents it
// to the architect bound to the attempt it refused.
type PlanAdmissionRefused struct {
	planAttemptRefusal
	cause error
	// reproposed is a production_scope refusal the architect answered with
	// the refused plan itself: the same canonical PlanAttemptID.
	reproposed bool
}

func (r *PlanAdmissionRefused) Error() string {
	switch {
	case r.Class == refusalProductionScope && r.reproposed:
		return "the architect answered the production-scope refusal of plan attempt " + short12(r.PlanAttemptID) + " with that same " +
			"plan attempt, unchanged, so it was not made operative again: " + r.Reason
	case r.Class == refusalProductionScope:
		return "the candidate under plan attempt " + short12(r.PlanAttemptID) + " was refused for production scope after a " +
			"production-scope refusal of this task was already returned to the architect, so its one architectural " +
			"reconsideration of candidate scope is spent: " + r.Reason
	}
	return "plan attempt " + short12(r.PlanAttemptID) + " was refused at admission again, unchanged and with no new governed evidence, " +
		"after the refusal was returned to the architect: " + r.Reason
}

func (r *PlanAdmissionRefused) Unwrap() error { return r.cause }

// Describe names the refusal for the receipt: attempt, class, identity, reason.
func (r *PlanAdmissionRefused) Describe() string {
	return fmt.Sprintf("plan attempt %s refused twice at admission (class %s, refusal %s): %s",
		r.PlanAttemptID, r.Class, short12(r.RefusalID), r.Reason)
}

// continueAfterAdmissionRefusal is THE shared boundary that interprets a typed
// pre-implementation admission refusal. Every architect routing path reaches it
// (askArchitect's proceed and escalate routes), whichever admission door
// refused: it does not know which file, which error text or which caller.
//
// A refusal whose class establishes only that the proposed plan cannot proceed
// is recorded against its attempt and returned, as bounded evidence, for the
// architect to plan again under -- the first time. Met again under a refusal
// identity already recorded, it ends the invocation as PlanAdmissionRefused.
// Any other error, any other class, and a refusal whose record could not be
// written are returned exactly as they would have been: no implementer starts
// under a refused attempt in any branch.
func (e *Engine) continueAfterAdmissionRefusal(ctx context.Context, taskID string, cause error) (planAttemptRefusal, error) {
	var refusal *planAdmissionRefusal
	if !errors.As(cause, &refusal) || !refusal.class.returnsToArchitect() {
		return planAttemptRefusal{}, cause
	}
	rec, ok := e.admissionRefusalOf(taskID, cause)
	if !ok {
		return planAttemptRefusal{}, cause
	}
	rec.Continuation = session.PlanAdmissionContinuationArchitectTurn
	if e.refusalRecurs(taskID, rec) {
		// A recurrence not yet recorded under its own identity -- a later
		// production_scope refusal naming other paths -- is recorded first,
		// so the parked refusal is bound to a durable record; an identity
		// already recorded is not recorded again.
		if err := e.recordPlanAdmissionRefusal(ctx, taskID, cause, rec.Continuation); err != cause {
			return planAttemptRefusal{}, err
		}
		return planAttemptRefusal{}, &PlanAdmissionRefused{planAttemptRefusal: rec, cause: cause}
	}
	if err := e.recordPlanAdmissionRefusal(ctx, taskID, cause, rec.Continuation); err != cause {
		return planAttemptRefusal{}, err
	}
	return rec, nil
}

// parkPlanAdmission ends the invocation as PLAN_ADMISSION_REFUSED when err
// carries a repeated plan-admission refusal, and reports whether it did.
// Nothing is executed and no authority is written; the task stays resumable.
func (e *Engine) parkPlanAdmission(ctx context.Context, taskID string, err error) bool {
	var r *PlanAdmissionRefused
	if !errors.As(err, &r) || r == nil {
		return false
	}
	e.notePlanAdmissionRefused(taskID, r.planAttemptRefusal)
	e.emitRunTerminal(ctx, taskID, event.WorkflowPlanAdmissionRefused, event.SourceSystem,
		runreceipt.OutcomePlanAdmissionRefused, e.candidateStateFor(taskID),
		r.Error()+". No implementer started under it; the task is preserved and still resumable", r)
	return true
}

// restorationSubjectPlanAdmissionRefusal names the owed plan-admission refusal
// a resume re-establishes before any architect turn.
const restorationSubjectPlanAdmissionRefusal = "owed-plan-admission-refusal"

// restorePlanAdmissionRefusals reconstructs, for a resumed task, the durable
// refusals recorded against its plan attempts -- the repetition state behaviour
// 7 reads -- and the one refusal the task is currently OWED an architect turn
// for, from the canonical session projection (session.FindInterrupted) and
// nothing else.
//
// A record is accepted only for this task, for an attempt this task durably
// started, keyed by its own RefusalID and reproducing that canonical identity.
// The owed refusal is the one the session projection names
// (Interrupted.PlanAdmissionRefused: a first refusal returned to the architect,
// or a repeat an invocation parked on, until an admitted plan discharges it),
// never the one keyed last: it must name an accepted record exactly -- the same
// PlanAttemptID and RefusalID -- or the resume is refused, because an owed
// refusal that cannot be bound to its record cannot be presented, and silently
// dropping it would lose the obligation. A named refusal whose record does not
// carry the workflow's recorded return to the architect, for a class that
// returns, is equally inconsistent and refused. It restores no grant and makes
// no attempt operative.
func (e *Engine) restorePlanAdmissionRefusals(task session.Interrupted) error {
	keys := make([]string, 0, len(task.PlanAttemptRefusals))
	for k := range task.PlanAttemptRefusals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	kept := map[string]planAttemptRefusal{}
	var order []string
	for _, k := range keys {
		var r planAttemptRefusal
		if json.Unmarshal(task.PlanAttemptRefusals[k], &r) != nil || r.RefusalID == "" || r.RefusalID != k ||
			r.TaskID != task.TaskID || !task.StartedPlanAttempts[r.PlanAttemptID] || planAdmissionRefusalID(r) != r.RefusalID {
			continue
		}
		kept[k] = r
		order = append(order, k)
	}
	refuse := func(binding, detail string) error {
		return &RestorationRefusal{TaskID: task.TaskID, Subject: restorationSubjectPlanAdmissionRefusal,
			Instrument: RestorationInstrumentRecord, Binding: binding, Detail: detail}
	}
	var owed *planAttemptRefusal
	if raw := task.PlanAdmissionRefused; len(raw) != 0 {
		var named planAttemptRefusal
		if err := json.Unmarshal(raw, &named); err != nil {
			return refuse(RestorationRecordUnreadable, "the owed plan-admission refusal does not parse: "+err.Error())
		}
		r, ok := kept[named.RefusalID]
		if named.RefusalID == "" || !ok || r.PlanAttemptID != named.PlanAttemptID {
			return refuse(RestorationRecordInconsistent, "the task is owed a turn for refusal "+orNone(short12(named.RefusalID), "none")+
				" of plan attempt "+orNone(short12(named.PlanAttemptID), "none")+
				", and no durable refusal record of this task is bound to exactly that PlanAttemptID and RefusalID")
		}
		// The obligation exists only where the workflow recorded that it
		// returned this refusal to the architect, for a class that returns.
		// Anything else asserted as owed is an inconsistent record, refused
		// rather than quietly read as evidence.
		if r.Continuation != session.PlanAdmissionContinuationArchitectTurn || !r.Class.returnsToArchitect() {
			return refuse(RestorationRecordInconsistent, "the task is owed a turn for refusal "+short12(r.RefusalID)+
				" of plan attempt "+short12(r.PlanAttemptID)+", but its durable record (class "+orNone(string(r.Class), "none")+
				", continuation "+orNone(r.Continuation, "none")+") records no return to the architect")
		}
		// INTERIM (DF-48, RULING-170): an owed production_scope refusal is
		// answerable only inside the live invocation that refused the
		// candidate. Until the canonical session-lineage and restoration
		// owners can reconstruct it, a resume reconstructs nothing from it --
		// no refused attempt's authority, no candidate standing, no scope
		// declaration, no architect turn -- and is refused, typed.
		if r.Class == refusalProductionScope {
			return refuse(RestorationPlanAttemptUnbound, "the task is owed a turn for production-scope refusal "+short12(r.RefusalID)+
				" of plan attempt "+short12(r.PlanAttemptID)+", which no landed restoration can bind to the refused candidate "+
				"and its session; it is preserved as historical task state and no authority is reconstructed from it")
		}
		owed = &r
	}
	// INTERIM (DF-48, RULING-170): a production_scope record no longer owed
	// -- one a replacement plan discharged -- is historical task state too.
	// Restored into the recurrence state it would decide whether a later
	// refusal may reach the architect, which is DF-48 authority reconstructed
	// across the interruption; dropped, it would silently reset that bound.
	// Neither is landed restoration semantics, so the resume is refused, typed.
	for _, k := range order {
		if r := kept[k]; r.Class == refusalProductionScope {
			return refuse(RestorationPlanAttemptUnbound, "the task holds production-scope refusal "+short12(r.RefusalID)+
				" of plan attempt "+short12(r.PlanAttemptID)+", whose architectural reconsideration no landed restoration can "+
				"bind to the refused candidate and its session; it is preserved as historical task state and no authority "+
				"is reconstructed from it")
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.planAttemptsOf(task.TaskID)
	t.restoredRefusals = nil
	for _, k := range order {
		t.refused[k] = kept[k]
		if owed == nil || k != owed.RefusalID {
			t.restoredRefusals = append(t.restoredRefusals, kept[k])
		}
	}
	t.owedRefusal = owed
	return nil
}

// owedPlanAdmissionRefusal is the restored refusal the task is owed an
// architect turn for, if any.
func (e *Engine) owedPlanAdmissionRefusal(taskID string) (planAttemptRefusal, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.planAttemptsOf(taskID)
	if t.owedRefusal == nil {
		return planAttemptRefusal{}, false
	}
	return *t.owedRefusal, true
}

// takeRestoredRefusals is the restored refusal evidence, once: the owed
// refusal, if any, and every other recorded refusal.
func (e *Engine) takeRestoredRefusals(taskID string) (*planAttemptRefusal, []planAttemptRefusal) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.planAttemptsOf(taskID)
	owed, out := t.owedRefusal, t.restoredRefusals
	t.owedRefusal, t.restoredRefusals = nil, nil
	return owed, out
}

// closePlanAdmission records that plan admission REFUSED the pending attempt,
// durably and bound to its PlanAttemptID, exactly once, and returns the error
// the caller returns.
//
// It is THE ONE refusal recorder: every routing path that began an attempt and
// returns an admission error passes through it (resolveArchitectureIn for an
// architect's plan, initial or re-planned; resolveSuppliedPlan for a supplied
// one), so no refusal kind records itself. It decides nothing about how the
// refusal is routed: the caller returns the cause exactly as it would without
// this record.
//
// Only an error classified as a planAdmissionRefusal is recorded. Everything
// else -- a caller stop, a deferred or stopped human answer, an instrument,
// decoding, provider or persistence failure -- is returned unrecorded, as the
// failure class it already is. An attempt that is already the operative one
// was admitted, and one already recorded as refused is not recorded again.
//
// The refusal's write is acknowledged. Only once it is written is the attempt
// marked refused; a refusal that could not be written is returned beside its
// cause, and is not suppressed as though it had been recorded.
func (e *Engine) closePlanAdmission(ctx context.Context, taskID string, cause error) error {
	return e.recordPlanAdmissionRefusal(ctx, taskID, cause, "")
}

// recordPlanAdmissionRefusal is closePlanAdmission's recorder, writing the
// continuation the caller decided on the record: only the shared continuation
// boundary records a return to the architect.
func (e *Engine) recordPlanAdmissionRefusal(ctx context.Context, taskID string, cause error, continuation string) error {
	rec, ok := e.admissionRefusalOf(taskID, cause)
	if !ok || e.refusalRecorded(taskID, rec.RefusalID) {
		return cause
	}
	rec.Continuation = continuation
	if err := e.emitDurableIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.PlanAttemptRefused,
		"plan attempt "+short12(rec.PlanAttemptID)+" refused at admission: "+rec.Reason, rec)); err != nil {
		return errors.Join(cause, err)
	}
	e.mu.Lock()
	e.planAttemptsOf(taskID).refused[rec.RefusalID] = rec
	e.mu.Unlock()
	return cause
}

// adoptPlanAttempt is THE operative plan transition, for an initial plan and for
// every re-plan alike: it emits the one PlanProposed for d, bound to d's
// PlanAttemptID, and installs that attempt -- with the complete plan-local
// state routing recorded for it -- as the task's operative plan, superseding
// the previous one whole. Its write is acknowledged: a plan that could not be
// recorded as operative is not made operative, and neither is one whose grant
// state was not recorded.
//
// d must be the plan routing admitted last. A plan that does not reproduce the
// pending attempt's identity was never admitted as itself, and making it
// operative would attach another attempt's authority to it.
func (e *Engine) adoptPlanAttempt(ctx context.Context, taskID, task string, d architectureDecision) (planAttempt, error) {
	pending := e.pendingPlanAttempt(taskID)
	id, err := planAttemptID(taskID, task, pending.World, e.planSource(taskID), e.planDigest(taskID), d)
	if err != nil {
		return planAttempt{}, err
	}
	if pending.ID == "" || id != pending.ID {
		return planAttempt{}, fmt.Errorf("the plan being made operative (attempt %s) is not the plan attempt routing admitted (%s); "+
			"no plan-local authority is attached to it", short12(id), orNone(short12(pending.ID), "none"))
	}
	if err := e.requireRecordedGrantState(taskID); err != nil {
		return planAttempt{}, err
	}
	source := e.planSource(taskID)
	// The task's answer scope is read in before the transition is written, so
	// the transition is counted once: here, and not again by a later read.
	e.gapResolutions(taskID)
	if err := e.emitDurableIn(ctx, event.New(e.SessionID, taskID, planEventSource(source), event.PlanProposed,
		planSummaryFrom(d, source, e.planDigest(taskID)),
		proposedPlan{architectureDecision: d, PlanSource: source, PlanDigest: e.planDigest(taskID),
			Architect: e.architectAnswered(taskID), PlanAttemptID: id})); err != nil {
		return planAttempt{}, err
	}
	e.noteOperativeTransition(taskID, id)
	e.installOperativePlanAttempt(taskID, pending)
	e.notePlan(taskID, e.planDigest(taskID), id)
	return pending, nil
}

// installOperativePlanAttempt makes a the operative attempt, owning the
// plan-local state this engine now holds for the task -- its grant state and
// the world its coverage was computed in -- in one step under the engine lock.
// Its routing record is already keyed by its identity (setRouting), so it
// becomes the one routingFor reads in the same step.
func (e *Engine) installOperativePlanAttempt(taskID string, a planAttempt) {
	// Exclusive against every execution-service effect of the task, so no
	// effect revalidated against the attempt being replaced is still running.
	gate := e.authorityGate(taskID)
	gate.Lock()
	defer gate.Unlock()
	e.mu.Lock()
	defer e.mu.Unlock()
	t := e.planAttemptsOf(taskID)
	t.pending, t.operative = a, a
	t.operativeProspective, t.operativeEdits = e.prospective[taskID], e.testEdits[taskID]
	t.operativeCoverageWorld = e.coverageWorlds[taskID]
}

// reinstateOperativePlanAttempt returns the task to its operative attempt after
// a routed revision was NOT adopted: the revision's routing replaced plan-local
// state in memory, and that state belongs to an attempt that never became
// operative. The operative attempt's COMPLETE snapshot is put back in one step
// -- grant state and coverage world here, and its routing record by identity
// (routingFor reads the operative attempt's record, never the revision's).
// The receipt, which beginPlanAttempt pointed at the revision, is rebound to
// the operative attempt's canonical PlanAttemptID once the engine lock is
// released (notePlan takes it); its supplied-plan digest stays provenance.
func (e *Engine) reinstateOperativePlanAttempt(taskID string) {
	e.mu.Lock()
	t := e.attempts[taskID]
	if t == nil {
		e.mu.Unlock()
		return
	}
	t.pending = t.operative
	if e.prospective == nil {
		e.prospective = map[string][]prospectiveGrant{}
	}
	if e.testEdits == nil {
		e.testEdits = map[string][]testEditGrant{}
	}
	if e.coverageWorlds == nil {
		e.coverageWorlds = map[string]string{}
	}
	e.prospective[taskID], e.testEdits[taskID] = t.operativeProspective, t.operativeEdits
	e.coverageWorlds[taskID] = t.operativeCoverageWorld
	operative := t.operative
	e.mu.Unlock()
	if operative.ID != "" {
		e.notePlan(taskID, operative.PlanDigest, operative.ID)
	}
}

// restorePlanAttempt reconstructs a resumed task's ONE operative plan attempt
// and verifies it, BEFORE any plan-local authority is restored.
//
// The attempt must have been durably STARTED before it held authority: its
// first PlanAttemptStarted record must exist and precede both its operative
// PlanProposed and the grant records selected for it, and that start must
// decode as exactly the attempt contract and name the same identity, world,
// source, digest and complete plan the operative record holds. The operative
// record must decode as exactly the PlanProposed contract -- an unknown field
// anywhere in it, a declared effect included, is not ignored -- and the plan it
// holds must reproduce the recorded PlanAttemptID through the same identity
// function a fresh run uses, at the candidate's pinned base. Nothing is derived
// to replace a mismatch: a resume verifies the identity it was handed and
// never mints another. A record that predates plan attempts carries none and
// is resumed under its compatibility reading, with no identity minted.
func (e *Engine) restorePlanAttempt(task session.Interrupted, world string) error {
	recorded := strings.TrimSpace(task.PlanAttemptID)
	if recorded == "" {
		return nil
	}
	a, detail := startedOperativeAttempt(task.TaskID, task.Task, world, recorded, task.PlanRecord, task.PlanAttemptStart, task.PlanAttemptStartFirst)
	if detail != "" {
		return &RestorationRefusal{TaskID: task.TaskID, Subject: restorationSubjectPlanAttempt,
			Instrument: RestorationInstrumentRecord, Binding: RestorationPlanAttemptUnbound, Detail: detail}
	}
	gate := e.authorityGate(task.TaskID)
	gate.Lock()
	e.mu.Lock()
	// Operative now, so the grant restorers can check their records against
	// it; it owns grant state only once they have verified that state.
	t := e.planAttemptsOf(task.TaskID)
	t.pending, t.operative = a, a
	e.mu.Unlock()
	gate.Unlock()
	return nil
}

// startedOperativeAttempt is THE check that recorded plan attempt held
// operative authority lawfully, shared by a resume (restorePlanAttempt) and by
// a checkpoint's replay (verifyPlanAttemptTransitions): planRecord, its
// operative PlanProposed, decodes exactly as the plan contract, names recorded,
// and reproduces that identity through planAttemptID at world; start, its FIRST
// PlanAttemptStarted, was recorded before that operative record and before the
// authority bound to it (startFirst), decodes exactly as the attempt contract,
// and describes the same identity, world, source, digest and complete plan. It
// returns the verified attempt, or why it is not one.
func startedOperativeAttempt(taskID, objective, world, recorded string, planRecord, start json.RawMessage, startFirst bool) (planAttempt, string) {
	world = strings.TrimSpace(world)
	var rec proposedPlan
	if err := decodeExactly(planRecord, &rec); err != nil {
		return planAttempt{}, "the operative plan record does not decode as the plan contract: " + err.Error()
	}
	if rec.PlanAttemptID != recorded {
		return planAttempt{}, fmt.Sprintf("the operative plan record names attempt %s, not %s", short12(rec.PlanAttemptID), short12(recorded))
	}
	id, err := planAttemptID(taskID, objective, world, PlanSource(rec.PlanSource), rec.PlanDigest, rec.architectureDecision)
	if err != nil {
		return planAttempt{}, err.Error()
	}
	if id != recorded {
		return planAttempt{}, fmt.Sprintf("the recorded plan does not reproduce its plan attempt identity at the candidate's pinned base %s: "+
			"recorded %s, recomputed %s", shortWorldID(world), short12(recorded), short12(id))
	}
	// THE PREREQUISITE. Authority bound to an attempt whose start was never
	// recorded, or was recorded only after that authority, is not admitted.
	if len(start) == 0 {
		return planAttempt{}, fmt.Sprintf("plan attempt %s holds operative authority but no record shows it was started", short12(recorded))
	}
	if !startFirst {
		return planAttempt{}, fmt.Sprintf("plan attempt %s was recorded as started only after the authority it must precede", short12(recorded))
	}
	var started planAttempt
	if err := decodeExactly(start, &started); err != nil {
		return planAttempt{}, "the plan attempt start record does not decode as the attempt contract: " + err.Error()
	}
	startPlan, _ := json.Marshal(started.Plan)
	operativePlan, _ := json.Marshal(rec.architectureDecision)
	if started.ID != recorded || started.TaskID != taskID || started.World != world ||
		started.PlanSource != PlanSource(rec.PlanSource) || started.PlanDigest != rec.PlanDigest || !bytes.Equal(startPlan, operativePlan) {
		return planAttempt{}, fmt.Sprintf("the start record of plan attempt %s does not describe the operative plan it precedes", short12(recorded))
	}
	return planAttempt{ID: id, TaskID: taskID, World: world, PlanSource: PlanSource(rec.PlanSource),
		PlanDigest: rec.PlanDigest, Plan: rec.architectureDecision, objective: objective}, ""
}

// verifyPlanAttemptTransitions is the Objective-64 replay verifier: it
// establishes from events -- the durable session record AS IT STOOD at the
// checkpoint's boundary, never later -- that chain, an obligation's origin and
// then each PlanAttempt it was continued to, is exactly the run of operative
// transitions ending at that boundary: the last attempt chained is the attempt
// operative there, and each continuation is the operative transition that
// directly superseded the attempt before it. With superseded, the chain's last
// attempt must instead be the one the boundary's operative transition directly
// superseded: a typed superseded_plan_attempt retirement is proven by that
// transition, never by the attempt having been operative at some time.
//
// Each attempt is checked by the same rule a resume restores one by
// (startedOperativeAttempt), against the operative record at its position, and
// the attempt the chain carries must be exactly the verified one. An identity
// that merely recomputes from a plan nobody routed, an attempt operative once
// and superseded since, and a transition recorded only after the boundary
// establish nothing.
//
// Every transition the replay reads must be owner's: the session that the
// checkpoint's PREPARED and COMMITTED records share. A same-task PlanProposed
// from another session, or attributed to any source but the one planEventSource
// gives its PlanSource, and a PlanAttemptStarted, ProspectiveGranted or
// TestEditGranted naming an attempt of the chain that is not the system's in
// that session, refuse the replay: foreign or spliced transition evidence is
// never skipped past and never establishes an obligation.
func verifyPlanAttemptTransitions(events []event.Event, taskID, owner string, chain []planAttemptBinding, superseded bool) error {
	if strings.TrimSpace(owner) == "" {
		return errors.New("the replay names no owning session for its plan attempt transitions")
	}
	var owned []planAttemptBinding
	for i, b := range chain {
		if i > 0 && b.Attempt.ID == owned[len(owned)-1].Attempt.ID {
			// No transition is claimed: the obligation stayed with the
			// attempt before, and must name it exactly.
			if !samePlanAttemptBinding(b, owned[len(owned)-1]) {
				return fmt.Errorf("a continuation names plan attempt %s with another record than the one verified", short12(b.Attempt.ID))
			}
			continue
		}
		owned = append(owned, b)
	}
	if len(owned) == 0 {
		return errors.New("the obligation names no plan attempt")
	}
	// The operative transitions of the task, in record order; a repeated
	// transition to the attempt already operative is not another one.
	var transitions []int
	for j, ev := range events {
		if ev.TaskID != taskID || ev.Kind != event.PlanProposed {
			continue
		}
		var proposed struct {
			PlanSource PlanSource `json:"plan_source"`
		}
		if err := json.Unmarshal(ev.Payload, &proposed); err != nil {
			return fmt.Errorf("a PlanProposed record of task %s does not decode: %v", taskID, err)
		}
		if ev.SessionID != owner {
			return fmt.Errorf("a PlanProposed record of task %s naming plan attempt %s belongs to session %q, not the checkpoint's session %q",
				taskID, orNone(short12(planAttemptNamed(ev.Payload)), "none"), ev.SessionID, owner)
		}
		if want := planEventSource(proposed.PlanSource); ev.Source != want {
			return fmt.Errorf("a PlanProposed record of task %s naming plan attempt %s is attributed to %s, not %s",
				taskID, orNone(short12(planAttemptNamed(ev.Payload)), "none"), ev.Source, want)
		}
		if n := len(transitions); n > 0 && planAttemptNamed(events[transitions[n-1]].Payload) == planAttemptNamed(ev.Payload) {
			continue
		}
		transitions = append(transitions, j)
	}
	end := len(transitions)
	if superseded {
		end--
	}
	first := end - len(owned)
	if end < 1 || first < 0 {
		if superseded {
			return fmt.Errorf("no operative transition at the checkpoint's boundary supersedes plan attempt %s", short12(owned[len(owned)-1].Attempt.ID))
		}
		return fmt.Errorf("plan attempt %s is not operative for task %s at the checkpoint's boundary", short12(owned[len(owned)-1].Attempt.ID), taskID)
	}
	for k, b := range owned {
		operative := transitions[first+k]
		if named := planAttemptNamed(events[operative].Payload); named != b.Attempt.ID {
			if k == len(owned)-1 && !superseded {
				return fmt.Errorf("plan attempt %s is not operative for task %s at the checkpoint's boundary: %s is",
					short12(b.Attempt.ID), taskID, orNone(short12(named), "none"))
			}
			return fmt.Errorf("plan attempt %s is not the operative transition its obligation was carried across: %s is",
				short12(b.Attempt.ID), orNone(short12(named), "none"))
		}
		if err := b.verify(taskID); err != nil {
			return err
		}
		start, startAt := json.RawMessage(nil), -1
		before := true
		for j, ev := range events {
			if ev.TaskID != taskID || planAttemptNamed(ev.Payload) != b.Attempt.ID {
				continue
			}
			switch ev.Kind {
			case event.PlanAttemptStarted, event.ProspectiveGranted, event.TestEditGranted:
				if ev.SessionID != owner || ev.Source != event.SourceSystem {
					return fmt.Errorf("a %s record naming plan attempt %s is %s's in session %q, not the system's in the checkpoint's session %q",
						ev.Kind, short12(b.Attempt.ID), ev.Source, ev.SessionID, owner)
				}
			}
			switch {
			case ev.Kind == event.PlanAttemptStarted && startAt < 0:
				start, startAt = ev.Payload, j
			case ev.Kind == event.ProspectiveGranted || ev.Kind == event.TestEditGranted:
				if startAt < 0 {
					before = false
				}
			}
		}
		a, detail := startedOperativeAttempt(taskID, b.Objective, b.Attempt.World, b.Attempt.ID, events[operative].Payload,
			start, before && startAt >= 0 && startAt < operative)
		if detail != "" {
			return errors.New(detail)
		}
		if !samePlanAttemptBinding(b, a.binding()) {
			return fmt.Errorf("plan attempt %s is not the attempt its durable records establish", short12(b.Attempt.ID))
		}
	}
	return nil
}

// planAttemptNamed is the PlanAttemptID a plan-attempt record names.
func planAttemptNamed(payload json.RawMessage) string {
	var bound struct {
		ID string `json:"plan_attempt_id"`
	}
	if json.Unmarshal(payload, &bound) != nil {
		return ""
	}
	return bound.ID
}

// samePlanAttemptBinding reports whether a and b are one attempt under one
// objective, record for record.
func samePlanAttemptBinding(a, b planAttemptBinding) bool {
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ra, rb)
}

// decodeExactly decodes one JSON value into v, refusing an unknown field and
// any trailing value: a record that says more than its contract is not read
// as though it said only that.
func decodeExactly(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("the record holds more than one value")
	}
	return nil
}

// planAttemptKey carries the plan attempt a human question is ABOUT through
// the one rendezvous every question uses, as authorityGapKey carries its gap.
type planAttemptKey struct{}

func withPlanAttempt(ctx context.Context, id string) context.Context {
	if strings.TrimSpace(id) == "" {
		return ctx
	}
	return context.WithValue(ctx, planAttemptKey{}, id)
}

func planAttemptFrom(ctx context.Context) string {
	id, _ := ctx.Value(planAttemptKey{}).(string)
	return id
}

// planEventSource is who the PlanProposed event is attributed to. A supplied
// plan is announced by the system that received it, not by an architect that
// never spoke.
func planEventSource(source PlanSource) event.Source {
	if source == PlanSupplied {
		return event.SourceSystem
	}
	return event.SourceArchitect
}

// planSummaryFrom is planSummary with the plan's source stated first when it
// was not the architect. The summary is what a resumed task carries as its
// plan, so the label has to be in the text itself or a resume drops it.
func planSummaryFrom(d architectureDecision, source PlanSource, digest string) string {
	if source != PlanSupplied {
		return planSummary(d)
	}
	return strings.TrimRight("Supplied plan (not architect-produced; sha256 "+digest+")\n"+planSummary(d), "\n")
}

// planSummary renders the plan as something an architect can read and judge:
// the decision, then the concrete work it commits to.
func planSummary(d architectureDecision) string {
	var b strings.Builder
	if summary := strings.TrimSpace(d.Summary); summary != "" {
		b.WriteString(summary)
		b.WriteString("\n")
	}
	if len(d.Steps) != 0 {
		b.WriteString("\nPlan:\n")
		for i, step := range d.Steps {
			b.WriteString(fmt.Sprintf("  %d. %s\n", i+1, strings.TrimSpace(step)))
		}
	} else if plan := strings.TrimSpace(d.Plan); plan != "" {
		b.WriteString("\nPlan:\n  ")
		b.WriteString(strings.ReplaceAll(plan, "\n", "\n  "))
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// inspectProductionScope is candidate inspection of production scope (DF-39).
//
// THE CANDIDATE IS THE ENUMERATION; THE OPERATIVE PLAN IS ONLY THE ANSWER.
// Every existing production Go file the candidate mutates -- edited in place,
// deleted, or the SOURCE of a rename -- is enumerated from the candidate's
// exact path set and measured at the pinned world and in the frozen tree,
// before the plan is read, and each must then be named by the Files of the
// operative plan attempt. Objective 61, run 6, modified
// internal/runreceipt/legacy/fromevents.go, which its operative plan never
// named, and nothing refused it.
//
// Authority is the operative attempt alone, at the candidate's base: no
// operative attempt, or one pinned at another world, authorizes nothing, and
// a superseded attempt's plan is never consulted. Plan entries are read in
// their canonical spelling (path.Clean of the trimmed entry, as grants are);
// the candidate's path is compared as measured.
//
// A production file the candidate CREATES -- a rename's destination included
// -- is not an existing file: prospective CREATE authority governs it. An
// existing *_test.go is the test-edit inspection's. Both are left untouched
// here, and a path this inspection admits still continues to them.
//
// Every unauthorized path is named, sorted, in one error beginning
// "production scope refuted:". Each refusal of a measured candidate is a
// *productionScopeRefutation naming its shape; only the DF-48 shape -- existing
// production files an operative attempt at the candidate's base omits -- may
// return to the architect (refuseProductionScope). Every other shape stays
// terminal, as a test-edit refutation is.
func inspectProductionScope(state candidateTestState, operative planAttempt) error {
	mutated, deleted, renamed, err := existingProductionMutations(state)
	if err != nil {
		return err
	}
	if len(mutated) == 0 {
		return nil
	}
	describe := func(paths []string) string {
		named := make([]string, 0, len(paths))
		for _, f := range paths {
			named = append(named, mutationVerb(f, deleted, renamed)+" "+f)
		}
		return strings.Join(named, ", ")
	}
	attemptID, world, base := strings.TrimSpace(operative.ID), strings.TrimSpace(operative.World), strings.TrimSpace(state.World)
	if attemptID == "" {
		return &productionScopeRefutation{shape: scopeNoOperativeAttempt, world: base, paths: mutated,
			text: fmt.Sprintf("production scope refuted: the candidate %s, and no operative plan attempt is established, so no plan names it",
				describe(mutated))}
	}
	if world == "" || base == "" || world != base {
		return &productionScopeRefutation{shape: scopeAttemptAtAnotherWorld, attempt: attemptID, world: base, paths: mutated,
			text: fmt.Sprintf("production scope refuted: the candidate %s, and the operative plan attempt %s is pinned at world %s, not the candidate's base %s; its plan does not describe this candidate",
				describe(mutated), short12(attemptID), orNone(shortWorldID(world), "none"), orNone(shortWorldID(base), "none"))}
	}
	planned := make(map[string]bool, len(operative.Plan.Files))
	for _, f := range operative.Plan.Files {
		planned[path.Clean(strings.TrimSpace(f))] = true
	}
	var unplanned []string
	for _, f := range mutated {
		if !planned[f] {
			unplanned = append(unplanned, f)
		}
	}
	if len(unplanned) != 0 {
		return &productionScopeRefutation{shape: scopeOmittedByOperativePlan, attempt: attemptID, world: base, paths: unplanned,
			text: fmt.Sprintf("production scope refuted: the candidate %s, and the operative plan attempt %s does not name it; an existing production file outside the operative plan is refused",
				describe(unplanned), short12(attemptID))}
	}
	return nil
}

// productionScopeShape is the closed vocabulary of production-scope refusals
// of a measured candidate, read by membership.
type productionScopeShape string

const (
	// scopeNoOperativeAttempt: no PlanAttempt governs the candidate's
	// production edits. There is no plan envelope to amend.
	scopeNoOperativeAttempt productionScopeShape = "no_operative_plan_attempt"
	// scopeAttemptAtAnotherWorld: the operative attempt does not govern the
	// candidate's pinned world -- an authority failure, not an omission.
	scopeAttemptAtAnotherWorld productionScopeShape = "plan_attempt_at_another_world"
	// scopeOmittedByOperativePlan (DF-48): an operative attempt valid at the
	// candidate's pinned world omits existing production files the candidate
	// mutates.
	scopeOmittedByOperativePlan productionScopeShape = "omitted_by_operative_plan"
)

// productionScopeRefutation is inspectProductionScope's typed refusal. Its
// text is the DF-39 refusal, unchanged; its shape, the attempt it was judged
// under, the candidate's base and the sorted refused paths are what routing
// reads, never the sentence.
type productionScopeRefutation struct {
	shape   productionScopeShape
	attempt string
	world   string
	paths   []string
	text    string
	// material is what the refused capture itself measured -- its diff size
	// and exact changed paths, and nothing judged of it -- set only once the
	// refusal is typed as production_scope, so the refused material is
	// described from its own frozen capture and never from an earlier
	// revision's snapshot.
	material taskstate.Evidence
}

func (r *productionScopeRefutation) Error() string { return r.text }

// amendable reports whether this refusal is the DF-48 shape: an operative
// attempt, valid at the candidate's base, that omits named existing production
// paths. Only that shape names a plan envelope the architect could amend.
func (r *productionScopeRefutation) amendable() bool {
	return r != nil && r.shape == scopeOmittedByOperativePlan && r.attempt != "" && r.world != "" && len(r.paths) != 0
}

// productionScopeDeclaration is the declaration a production_scope refusal
// carries: every omitted existing production path, sorted, and the refused
// candidate's frozen identity -- preserved as implementation material that
// holds NO authority, no validation, review, cycle or receipt standing.
type productionScopeDeclaration struct {
	OmittedPaths []string                 `json:"omitted_existing_production_paths"`
	Candidate    refusedCandidateMaterial `json:"refused_candidate"`
}

// refusedCandidateMaterial is the frozen identity of a candidate refused for
// production scope.
type refusedCandidateMaterial struct {
	BaseSHA  string `json:"base_sha"`
	Tree     string `json:"tree"`
	Revision string `json:"revision"`
	Standing string `json:"standing"`
}

// refusedCandidateStanding is the only standing a refused candidate has.
const refusedCandidateStanding = "non_authoritative_material"

// refuseProductionScope marks a DF-48 production-scope refusal of a measured
// candidate as a production_scope plan-admission refusal of the operative
// attempt, carrying the omitted paths and the candidate's frozen identity. The
// refusal itself, and its text, are unchanged; every other error -- including
// the no-operative-attempt and another-world shapes -- is returned as it is.
func refuseProductionScope(err error, base, tree, revision string) error {
	var scope *productionScopeRefutation
	if !errors.As(err, &scope) || !scope.amendable() || scope.world != base {
		return err
	}
	return refusePlanAdmission(refusalProductionScope, productionScopeDeclaration{
		OmittedPaths: append([]string(nil), scope.paths...),
		Candidate:    refusedCandidateMaterial{BaseSHA: base, Tree: tree, Revision: revision, Standing: refusedCandidateStanding},
	}, err)
}

// productionScopeRefusalOf is the DF-48 refusal err carries, if any.
func productionScopeRefusalOf(err error) (*productionScopeRefutation, bool) {
	var refusal *planAdmissionRefusal
	var scope *productionScopeRefutation
	if !errors.As(err, &refusal) || refusal.class != refusalProductionScope || !errors.As(err, &scope) || !scope.amendable() {
		return nil, false
	}
	return scope, true
}

// existingProductionMutations classifies, from the candidate's exact path set
// alone -- no plan is consulted, or passed -- every changed production file
// (production Go or production Python, by classifyArtifact) by whether it exists
// at the pinned world and in the candidate. One present at the world is an
// existing-production mutation, sorted; absent from the candidate it was
// deleted, and a deletion Git pairs with an addition is labelled a rename. One
// absent at the world is created, and is never an existing-production
// mutation.
//
// Existence is MEASURED: a read that neither returns the file nor establishes
// its absence is refused, never read as either.
func existingProductionMutations(state candidateTestState) (mutated []string, deleted, renamed map[string]bool, err error) {
	created, deleted := map[string]bool{}, map[string]bool{}
	seen := map[string]bool{}
	for _, f := range state.Paths {
		if seen[f] || !isProductionArtifact(classifyArtifact(f)) {
			continue
		}
		seen[f] = true
		before, err := existsIn(state.AtWorld, f)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("production scope refuted: the candidate changes %s, and whether it exists at the pinned world could not be established: %v", f, err)
		}
		if !before {
			created[f] = true
			continue
		}
		after, err := existsIn(state.InCandidate, f)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("production scope refuted: the candidate changes the existing production file %s, and whether the candidate still holds it could not be established: %v", f, err)
		}
		if !after {
			deleted[f] = true
		}
		mutated = append(mutated, f)
	}
	sort.Strings(mutated)
	renamed, _ = renamePairs(state.Diff, deleted, created)
	return mutated, deleted, renamed, nil
}

// settledInvocation is the canonical fact of what one implementer invocation
// returned, established before routing interprets it. It is an observation
// boundary, not a policy: it does not say whether the turn was complete, and
// nothing routes differently because it exists.
type settledInvocation struct {
	Cycle    int
	Provider string
	// Observed says the adapter supplied an observation. Without one nothing
	// below can be true: reaching the success branch is not an observation.
	Observed bool
	// Returned is the adapter's observation that an invocation result came
	// back, whether or not that result carried an error.
	Returned bool
	// TransportFailed is an invocation that failed before any result existed.
	TransportFailed bool
	// Err is the direct error the invocation returned.
	Err error
	// Report is the report text the invocation actually returned.
	Report string
	// Text is the text the adapter handed back for its callers, which the
	// existing success route reads.
	Text      string
	Transport agent.Transport
	Exited    bool
	ExitCode  int
	// Lifecycle is the transport's ordered observations, kept as observed.
	Lifecycle []agent.LifecycleObservation
	// Operations are the operation generations, in order of their starts.
	Operations []settledOperation
	// Orphans are update and terminal observations no open generation
	// started; they account for nothing.
	Orphans []agent.LifecycleObservation
}

// settledOperation is one generation of an operation id: a start and whatever
// was attributed to it before the next start of the same id.
type settledOperation struct {
	ID         string
	Generation int
	Started    int
	Updates    []int
	Terminated bool
	Terminal   int
}

// observation is the adapter observation s was settled from, as far as
// settlement reads it: settling it again (settleInvocation) reproduces every
// settled fact but Err and Text. Nil when the adapter observed nothing.
func (s settledInvocation) observation() *agent.Invocation {
	if !s.Observed {
		return nil
	}
	return &agent.Invocation{Transport: s.Transport, TransportFailed: s.TransportFailed, Exited: s.Exited, ExitCode: s.ExitCode,
		Returned: s.Returned, Report: s.Report, Lifecycle: append([]agent.LifecycleObservation(nil), s.Lifecycle...)}
}

// Open reports operations started and never terminated.
func (s settledInvocation) Open() []settledOperation {
	var open []settledOperation
	for _, op := range s.Operations {
		if !op.Terminated {
			open = append(open, op)
		}
	}
	return open
}

// settleInvocation reduces one invocation's observations and its direct error
// to the settled fact. Deterministic in its inputs, and it reads no prose.
//
// Lifecycle is attributed only for a transport with that capability, in
// stream order: an update or terminal belongs to the open generation its id
// started earlier, and to nothing otherwise. A terminal never starts an
// operation, and a later start of the same id is a new generation that an
// earlier terminal cannot close.
func settleInvocation(providerName string, cycle int, result agent.Result, err error) settledInvocation {
	s := settledInvocation{Cycle: cycle, Provider: providerName, Err: err, Text: result.Text}
	inv := result.Invocation
	if inv == nil {
		return s
	}
	s.Observed = true
	s.Transport = inv.Transport
	s.TransportFailed = inv.TransportFailed
	s.Returned = inv.Returned && !inv.TransportFailed
	if s.Returned {
		s.Report = inv.Report
	}
	s.Exited, s.ExitCode = inv.Exited, inv.ExitCode
	if !inv.Transport.Lifecycle {
		return s
	}
	s.Lifecycle = append([]agent.LifecycleObservation(nil), inv.Lifecycle...)
	open := map[string]int{}
	generations := map[string]int{}
	for _, o := range s.Lifecycle {
		switch o.Kind {
		case agent.LifecycleStarted:
			generations[o.Operation]++
			open[o.Operation] = len(s.Operations)
			s.Operations = append(s.Operations, settledOperation{ID: o.Operation, Generation: generations[o.Operation], Started: o.Seq})
		case agent.LifecycleUpdate, agent.LifecycleTerminal:
			i, ok := open[o.Operation]
			if !ok {
				s.Orphans = append(s.Orphans, o)
				continue
			}
			if o.Kind == agent.LifecycleUpdate {
				s.Operations[i].Updates = append(s.Operations[i].Updates, o.Seq)
				continue
			}
			s.Operations[i].Terminated, s.Operations[i].Terminal = true, o.Seq
			delete(open, o.Operation)
		}
	}
	return s
}

func (e *Engine) recordInvocation(taskID string, s settledInvocation) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.invocations == nil {
		e.invocations = make(map[string][]settledInvocation)
	}
	e.invocations[taskID] = append(e.invocations[taskID], s)
}

// settledInvocations returns a task's settled implementer invocations, oldest first.
func (e *Engine) settledInvocations(taskID string) []settledInvocation {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]settledInvocation(nil), e.invocations[taskID]...)
}

// retainReturnedResponses reconciles an invocation that RETURNED and also
// carried an error into its cycle's completion obligation, before the error's
// route is taken. Its report is the one 70A2 settled, judged by the canonical
// validator against the candidate as the invocation left it; no validation ran
// on that candidate, so no evidence finding is discharged here, and a retained
// response nothing contradicts is not judged again. It retains facts only: the
// route the error takes -- and whether that route counts the invocation -- is
// selected afterwards, by the route owner.
//
// An account the cycle's owner refuses to admit is returned, and nothing is
// absorbed for it.
func (e *Engine) retainReturnedResponses(ctx context.Context, taskID string, cycle int, tc *taskContext, workspace string, settled settledInvocation) error {
	open, ok := e.openReview(taskID)
	if !ok || len(outstandingFindings(open)) == 0 {
		return nil
	}
	fresh, _ := parseFindingResponses(strings.TrimSpace(settled.Report))
	obligation := e.establishCycleCompletion(taskID, cycle, open)
	responses, _, conflicted := obligation.responsesFor(fresh)
	candidate := gitx.Repo{Root: workspace}
	var moved map[string]bool
	if capture, err := candidate.CandidateCapture(ctx, tc.Identity.BaseSHA, tc.Files); err == nil {
		moved, _ = movedPathsSince(ctx, candidate, tc.Identity.BaseSHA, open.CandidateTree, capture.Diff)
	}
	judging := obligation.judging(conflicted)
	account := accountForFindings(judging, responses, moved, validation.Bundle{}, nil)
	if err := obligation.recordAccount(judgeUnsettled, settled, moved, validation.Bundle{}, taskstate.CandidateIdentity{}, nil); err != nil {
		return fmt.Errorf("review cycle %d could not account the returned invocation: %w", cycle, err)
	}
	obligation.absorb(judging, account, responses, settled)
	e.saveCycleCompletion(obligation)
	return nil
}

// reportIncompleteAttempt emits the machine-readable record of one counted
// incomplete attempt.
func (e *Engine) reportIncompleteAttempt(ctx context.Context, taskID string, c *cycleCompletion, extra map[string]any) {
	payload := map[string]any{
		"review_cycle": c.Cycle, "review_attempt": c.ReviewAttempt,
		"plan_attempt_id": c.PlanAttemptID, "attempts": c.Attempts,
		"owed_findings": c.Owed(), "retained_findings": c.RetainedIDs(),
		"open_operations": append([]string{}, c.OpenOperations...),
	}
	for k, v := range extra {
		payload[k] = v
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
		fmt.Sprintf("review cycle %d is incomplete after implementer attempt %d of %d; still owed: %s",
			c.Cycle, c.Attempts, maxIncompleteImplementerAttempts, orNone(strings.Join(c.Owed(), ", "), "none")),
		map[string]any{"implementer_incomplete": payload}))
}

// maxCheckpointAttempts bounds the synchronous internal attempts one
// checkpoint gets, each the complete durable operation. They are not review
// cycles and not implementer attempts, and nothing configures them.
const maxCheckpointAttempts = 3

// The durable operations of one checkpoint attempt, in order.
const (
	checkpointLoad    = "load"
	checkpointPrepare = "prepare"
	checkpointWrite   = "write"
	checkpointRead    = "read"
	checkpointCommit  = "commit"
)

// checkpointIO performs one durable checkpoint operation. It is indirected so
// a test can make one operation fail; production never replaces it, and
// nothing a replacement returns can stand in for a write: success is always
// the real store's.
var checkpointIO = func(op string, do func() error) error { return do() }

// commitCheckpoint is the ONE transaction that makes an obligation's
// checkpoint authoritative (70B1, RULING-153): construct the canonical replay
// inputs, replay them through the landed owners for the ReplayDigest, append
// CHECKPOINT_PREPARED, write the complete payload, read it back, strictly
// decode it, replay what was read to the same ReplayDigest, and only then
// append CHECKPOINT_COMMITTED binding exactly what was prepared.
//
// A checkpoint the owners refuse to construct is never written. With no store
// nothing can be committed, and that is never success. A write failure is
// retried, the complete operation again, up to maxCheckpointAttempts times;
// every attempt failing returns the typed persistence failure, stating what is
// known of the last committed checkpoint -- which nothing here retires,
// overwrites or deletes.
func (e *Engine) commitCheckpoint(ctx context.Context, c *cycleCompletion, status session.CheckpointStatus, reason session.RetirementReason, cand candidateInput) (string, error) {
	failed := &ObligationPersistenceFailed{State: IncompleteObligationPersistenceFailedState, TaskID: c.TaskID,
		PlanAttemptID: c.PlanAttemptID, Cycle: c.Cycle, Status: status, Prior: PriorCheckpointUnknown}
	store := e.Store
	if store == nil {
		failed.Cause = "no durable session store is attached, so no checkpoint can be committed and none can be read"
		return "", failed
	}
	inputs, err := json.Marshal(c.capsule(cand))
	if err != nil {
		failed.Cause = fmt.Sprintf("%v: %v", errCheckpointUnconstructible, err)
		return "", failed
	}
	for attempt := 1; attempt <= maxCheckpointAttempts; attempt++ {
		id, err := e.checkpointAttempt(ctx, store, c, status, reason, inputs, failed)
		if err == nil {
			return id, nil
		}
		failed.Cause = err.Error()
		// A record the session record did not take halted the task: no
		// further attempt may record anything of it.
		if errors.Is(err, errCheckpointUnconstructible) {
			return "", failed
		}
		failed.Attempts = attempt
		var refused *RecordAppendFailure
		if errors.As(err, &refused) {
			return "", failed
		}
	}
	return "", failed
}

// checkpointAttempt is one complete attempt. It records on failed what THIS
// attempt's authoritative read established about the prior committed
// checkpoint: UNKNOWN until that read succeeds, ABSENT when it found none, and
// KNOWN only for a prior checkpoint whose payload was read back and verified
// in full -- its digest, its strict decoding, and its replay to its committed
// ReplayDigest. A prior that cannot be verified is not chained to.
func (e *Engine) checkpointAttempt(ctx context.Context, store *session.Store, c *cycleCompletion, status session.CheckpointStatus,
	reason session.RetirementReason, inputs json.RawMessage, failed *ObligationPersistenceFailed) (string, error) {
	failed.Prior, failed.PriorCheckpointID = PriorCheckpointUnknown, ""
	var prior session.CheckpointBinding
	var found bool
	var durable replaySources
	if err := checkpointIO(checkpointLoad, func() error {
		var err error
		durable, prior, found, err = e.verifiedCommittedCheckpoint(store, c.TaskID)
		return err
	}); err != nil {
		return "", err
	}
	failed.Prior = PriorCheckpointAbsent
	if found {
		failed.Prior, failed.PriorCheckpointID = PriorCheckpointKnown, prior.CheckpointID
	}
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", err
	}
	cp := session.Checkpoint{Version: session.CheckpointVersion, CheckpointID: hex.EncodeToString(entropy[:]),
		PreviousCheckpointID: prior.CheckpointID, TaskID: c.TaskID, PlanAttemptID: c.PlanAttemptID,
		Status: status, Retirement: reason, Inputs: inputs}
	unconstructible := func(err error) error { return fmt.Errorf("%w: %v", errCheckpointUnconstructible, err) }
	payload, err := session.EncodeCheckpoint(cp)
	if err != nil {
		return "", unconstructible(err)
	}
	first, err := Replay(cp, durable)
	if err != nil {
		return "", unconstructible(err)
	}
	// The inputs must reproduce the obligation they were taken from: a
	// capsule that replays to some other obligation records nothing.
	live, err := c.obligation(status, reason, first.Obligation.Candidate).digest()
	if err != nil {
		return "", unconstructible(err)
	}
	if live != first.Digest {
		return "", unconstructible(fmt.Errorf("its inputs replay to obligation %s, not the live obligation %s", short12(first.Digest), short12(live)))
	}
	sum := sha256.Sum256(payload)
	binding := session.CheckpointBinding{CheckpointID: cp.CheckpointID, PreviousCheckpointID: cp.PreviousCheckpointID,
		TaskID: c.TaskID, PlanAttemptID: c.PlanAttemptID, Status: status, Retirement: reason,
		PayloadDigest: hex.EncodeToString(sum[:]), ReplayDigest: first.Digest}
	record := func(op string, kind event.Kind, summary string) error {
		ev := event.New(e.SessionID, c.TaskID, event.SourceSystem, kind, summary, binding)
		// Synced before anything is published or returned, through the one
		// emission path (record): a record a crash can lose publishes
		// nothing, and one the session record did not take halts the
		// invocation exactly as emitDurable's does. Only a failure of the
		// operation that never reached record is retried.
		if err := checkpointIO(op, func() error { return e.record(invocationOf(ctx), store, ev, true) }); err != nil {
			return fmt.Errorf("the %s record could not be written durably: %w", kind, err)
		}
		return nil
	}
	what := fmt.Sprintf("%s checkpoint %s of review cycle %d", status, short12(cp.CheckpointID), c.Cycle)
	if err := record(checkpointPrepare, event.CheckpointPrepared, what+" prepared"); err != nil {
		return "", err
	}
	if err := checkpointIO(checkpointWrite, func() error { return store.WriteCheckpoint(cp.CheckpointID, payload) }); err != nil {
		return "", fmt.Errorf("the payload of %s could not be written: %w", what, err)
	}
	// The authoritative readback: the payload, and the session record that
	// now holds its PREPARED record, whose boundary the replay is bound to.
	var back []byte
	var recorded replaySources
	if err := checkpointIO(checkpointRead, func() error {
		var err error
		if back, err = store.ReadCheckpoint(cp.CheckpointID); err != nil {
			return err
		}
		recorded, err = e.replaySourcesOf(store)
		return err
	}); err != nil {
		return "", fmt.Errorf("the payload of %s could not be read back: %w", what, err)
	}
	if _, _, err := verifyCheckpoint(back, binding, recorded, e.SessionID); err != nil {
		return "", fmt.Errorf("the payload of %s read back is not the checkpoint prepared: %w", what, err)
	}
	if err := record(checkpointCommit, event.CheckpointCommitted, what+" committed"); err != nil {
		return "", err
	}
	return cp.CheckpointID, nil
}

// verifyCheckpoint is the validity test of one durable checkpoint payload
// against the record that binds it: the bytes are exactly the payload digest
// the record names, they strictly decode as one canonical checkpoint of that
// identity, task, plan attempt and status, and replaying them through the
// landed owners reproduces the record's ReplayDigest. The replay reads durable
// only as it stood at the checkpoint's own PREPARED record in sessionID: what
// was recorded afterwards cannot establish it. Nothing else makes a checkpoint
// valid.
func verifyCheckpoint(payload []byte, b session.CheckpointBinding, durable replaySources, sessionID string) (session.Checkpoint, replayed, error) {
	if sum := sha256.Sum256(payload); hex.EncodeToString(sum[:]) != b.PayloadDigest {
		return session.Checkpoint{}, replayed{}, errors.New("the payload is not the bytes its record binds")
	}
	cp, err := session.DecodeCheckpoint(payload)
	if err != nil {
		return session.Checkpoint{}, replayed{}, err
	}
	if cp.CheckpointID != b.CheckpointID || cp.PreviousCheckpointID != b.PreviousCheckpointID || cp.TaskID != b.TaskID ||
		cp.PlanAttemptID != b.PlanAttemptID || cp.Status != b.Status || cp.Retirement != b.Retirement {
		return session.Checkpoint{}, replayed{}, errors.New("the payload names another checkpoint than its record binds")
	}
	bounded, err := durable.atPrepared(b, sessionID)
	if err != nil {
		return session.Checkpoint{}, replayed{}, err
	}
	rep, err := Replay(cp, bounded)
	if err != nil {
		return session.Checkpoint{}, replayed{}, err
	}
	if rep.Digest != b.ReplayDigest {
		return session.Checkpoint{}, replayed{}, fmt.Errorf("the payload replays to %s, not its ReplayDigest %s", short12(rep.Digest), short12(b.ReplayDigest))
	}
	return cp, rep, nil
}

// committedCheckpoint is the task's authoritative checkpoint in this engine's
// session: the newest COMMITTED one whose ownership the record proves, read
// back and verified. found=false with a nil error is absence established by a
// successful read; an error is a record or payload that could not be read or
// verified, never absence.
func (e *Engine) committedCheckpoint(taskID string) (session.CheckpointBinding, session.Checkpoint, replayed, bool, error) {
	if e.Store == nil {
		return session.CheckpointBinding{}, session.Checkpoint{}, replayed{}, false,
			errors.New("no durable session store is attached, so whether a checkpoint was committed is unknown")
	}
	durable, err := e.replaySourcesOf(e.Store)
	if err != nil {
		return session.CheckpointBinding{}, session.Checkpoint{}, replayed{}, false, err
	}
	b, found := session.CommittedCheckpoint(durable.Record, taskID, e.SessionID)
	if !found {
		return session.CheckpointBinding{}, session.Checkpoint{}, replayed{}, false, nil
	}
	payload, err := e.Store.ReadCheckpoint(b.CheckpointID)
	if err != nil {
		return b, session.Checkpoint{}, replayed{}, true, err
	}
	cp, rep, err := verifyCheckpoint(payload, b, durable, e.SessionID)
	return b, cp, rep, true, err
}

// verifiedCommittedCheckpoint is one authoritative read for a checkpoint
// attempt: the session record and the replay sources it yields, and the
// task's newest committed checkpoint, verified in full. found=false with a nil
// error is absence established by that read. Any record, payload or replay
// failure is an error: whether a prior checkpoint stands is then unknown.
func (e *Engine) verifiedCommittedCheckpoint(store *session.Store, taskID string) (replaySources, session.CheckpointBinding, bool, error) {
	durable, err := e.replaySourcesOf(store)
	if err != nil {
		return replaySources{}, session.CheckpointBinding{}, false, err
	}
	b, found := session.CommittedCheckpoint(durable.Record, taskID, e.SessionID)
	if !found {
		return durable, session.CheckpointBinding{}, false, nil
	}
	payload, err := store.ReadCheckpoint(b.CheckpointID)
	if err != nil {
		return replaySources{}, session.CheckpointBinding{}, false,
			fmt.Errorf("the committed checkpoint %s could not be read back: %w", short12(b.CheckpointID), err)
	}
	if _, _, err := verifyCheckpoint(payload, b, durable, e.SessionID); err != nil {
		return replaySources{}, session.CheckpointBinding{}, false,
			fmt.Errorf("the committed checkpoint %s does not verify: %w", short12(b.CheckpointID), err)
	}
	return durable, b, true, nil
}

// atPrepared is durable as it stood at b's PREPARED record in sessionID: the
// record before it. A checkpoint with no such record has no boundary, and no
// replay of it is authoritative.
func (d replaySources) atPrepared(b session.CheckpointBinding, sessionID string) (replaySources, error) {
	at, ok := session.PreparedAt(d.Record, b, sessionID)
	if !ok {
		return replaySources{}, fmt.Errorf("checkpoint %s has no owned PREPARED record to bound its replay", short12(b.CheckpointID))
	}
	d.Record = d.Record[:at:at]
	d.Session = sessionID
	return d, nil
}

// replaySourcesOf reads store's session record authoritatively, with this
// engine's retained evidence, as the durable sources a replay reads.
func (e *Engine) replaySourcesOf(store *session.Store) (replaySources, error) {
	record, err := store.ReadRecord()
	if err != nil {
		return replaySources{}, err
	}
	return replaySources{Record: record, Evidence: e.retainedEvidence, Session: e.SessionID}, nil
}

// implementerRemains reports whether any of rest is eligible to implement the
// continuing candidate: whether a handoff has someone to serve the cycle.
func (e *Engine) implementerRemains(taskID string, rest []config.Agent, continuing string) bool {
	for _, w := range rest {
		if _, excluded := e.implementerExcluded(taskID, w.Name, continuing); !excluded {
			return true
		}
	}
	return false
}

// tc is a pointer because the change report is produced here and read by the
// caller when it offers publication. Taking it by value silently dropped the
// report, and the pull request body went out with the evidence missing.
// candidateIdentity is how an attempt's candidate compares with the one before
// it. It is three-valued on purpose: an identity that is absent on either side
// is UNKNOWN, and UNKNOWN is never read as equality.
type candidateIdentity int

const (
	candidateIdentityUnknown candidateIdentity = iota
	candidateIdentical
	candidateChanged
)

func (c candidateIdentity) String() string {
	switch c {
	case candidateIdentical:
		return "identical"
	case candidateChanged:
		return "changed"
	default:
		return "unknown"
	}
}

// compareCandidateIdentity compares two engine-computed candidate digests.
func compareCandidateIdentity(previous, current string) candidateIdentity {
	previous, current = strings.TrimSpace(previous), strings.TrimSpace(current)
	switch {
	case previous == "" || current == "":
		return candidateIdentityUnknown
	case previous == current:
		return candidateIdentical
	default:
		return candidateChanged
	}
}

func (e *Engine) runCandidate(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID string, tc *taskContext, initialPlan string, worker config.Agent, workspace, carried string) (candidateOutcome, string, string, string, error) {
	task := tc.Task
	plan := initialPlan
	// A handover from the previous worker is review feedback that has not been
	// answered yet, so it enters this worker's first cycle as exactly that.
	feedback := carried
	var lastReview, lastAudit string
	// previousDiffDigest detects a worker that is not responding to feedback.
	var previousDiffDigest string
	// previousAttemptCycle and previousAttemptDigest are the immediately
	// preceding accounted attempt of a review cycle. previousDiffDigest is set
	// only once a cycle settles, so a same-cycle retry never reaches it: an
	// attempt that retries its cycle is compared with this instead (C3).
	var previousAttemptCycle int
	var previousAttemptDigest string
	// previousReportRevision is the same guard for a read-only run, where the
	// artifact is findings rather than a diff. Without it a worker that returns
	// the same report every cycle spends the whole budget re-asserting it.
	var previousReportRevision string

	// Candidate isolation is the blast-radius boundary, so it is checked rather
	// than assumed: the workspace is a string threaded through several call
	// sites, and one that accidentally holds the canonical root looks like
	// nothing at all until a worker has edited the human's own files.
	if err := broker.GuardCanonicalCheckout(e.Repo.Root, workspace); err != nil {
		return candidateNotConverged, plan, lastReview, lastAudit, err
	}

	// The declared capability envelope is realised here rather than described
	// in a prompt. This runs unconditionally: force_push needs its own hook
	// even when push itself is granted, which the previous push-only condition
	// could not express.
	envelope := broker.New(e.Config.Permissions)
	guardEnv, err := envelope.Enforce(broker.GuardDir(e.Repo.Root, taskID), workspace)
	if err != nil {
		return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("install the capability guard: %w", err)
	}
	if gaps := envelope.Unenforceable(); len(gaps) != 0 {
		// Denied, but not mechanically preventable. Said out loud so the
		// transcript never implies a boundary the runtime does not have.
		names := make([]string, 0, len(gaps))
		for _, g := range gaps {
			names = append(names, string(g))
		}
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
			"declared but not mechanically enforced: "+strings.Join(names, ", "), nil))
	}

	// A rebound or handed-over invocation -- another runner or provider this
	// live process selected while a cycle's obligation is outstanding -- continues the cycle's completion obligation rather than
	// the handover's full finding list: it is asked only for what is still owed,
	// and it serves the obligation's OWN cycle. Restarting at cycle 1 would
	// stamp the rebound invocation, its candidate and its review with another
	// cycle's number and mint review slots the cycle never had.
	firstCycle := 1
	if c, ok := e.liveCycleCompletion(taskID); ok && c.Continuing {
		firstCycle = c.Cycle
		feedback = c.retryFeedback("An earlier implementer invocation of this review cycle did not complete it; this invocation continues the same cycle.", c.OpenOperations)
	}
	// sameCycle is set by an incomplete implementer attempt that retries ITS
	// cycle: the next iteration serves the same logical review cycle and spends
	// nothing of the review-cycle budget.
	sameCycle := false
	for cycle := firstCycle; cycle <= e.Config.Workflow.ReviewCycles; cycle = nextReviewCycle(cycle, &sameCycle) {
		guidance := e.takeNotes(taskID)
		if len(guidance) != 0 {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceUser, event.GuidanceDelivered,
				strings.Join(guidance, "\n"), nil))
		}
		report := ""
		// workerRan says whether this cycle produced a response at all. A
		// resumed review with no worker turn has nothing to account for.
		workerRan := false
		// settled is this cycle's implementer invocation as 70A2 settled it:
		// the only provider fact the completion obligation reads.
		var settled settledInvocation
		// A resumed awaiting-review task reviews the candidate it already has
		// before anything touches it. Only the first cycle: if that review asks
		// for a revision, the ordinary loop resumes and cycle two calls a worker
		// with the finding, which is the right reason to call one.
		//
		// Nothing objected to this candidate. Sending a worker at it because a
		// process restarted would be the loop inventing work, and it would move
		// the very bytes the missing review is owed about.
		if cycle == 1 && tc.AwaitingReview {
			tc.AwaitingReview = false
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
				"resuming at the review boundary: the candidate stands and owes an independent review, "+
					"so it is reviewed before any worker is called", nil))
		} else {
			// THE CYCLE'S OBLIGATION IS ESTABLISHED BEFORE ANY RUNNER IS
			// RESOLVED: whatever ends this invocation -- a resolution failure,
			// an unavailable provider, a returned error -- has an obligation
			// for its route to keep live for the next implementer.
			e.serveCycleCompletion(taskID, cycle)
			prompt := implementationPrompt(*tc, plan, feedback, cycle, guidance, joinGrants(renderProspectiveGrants(e.prospectiveGrants(taskID)), renderTestEditGrants(e.testEditGrants(taskID))))
			impl, err := e.resolveRunner(RunnerSpec{
				Role: roles.Implementer, Agent: worker, Source: sourceFor(worker.Name), TaskID: taskID, Env: guardEnv,
			})
			if err != nil {
				// No invocation occurred: the cycle stays live for the next
				// provider, and nothing is counted. The blocked obligation is
				// committed before the block is returned.
				e.routeCycle(taskID, cycle, routeProviderRebound)
				if cerr := e.checkpointBlocked(ctx, tc, workspace, taskID, cycle); cerr != nil {
					return candidateNotConverged, plan, lastReview, lastAudit, cerr
				}
				return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("implementor cycle %d: %w", cycle, err)
			}
			// The worker's own text is the artifact of a read-only plan.
			// Discarding it left an inspection with nothing to show but a
			// transcript nobody had judged.
			//
			// Under the execution profile (N3) the invocation gets its own
			// task-bound execution service, started here and stopped the
			// moment the invocation returns, before anything reads what it
			// returned. Off, execSvc is nil and the request is unchanged.
			execSvc, err := e.startImplementerExec(ctx, taskID, workspace, impl.Runner)
			if err != nil {
				// No invocation occurred, exactly as for a runner that could
				// not be resolved.
				e.routeCycle(taskID, cycle, routeProviderRebound)
				if cerr := e.checkpointBlocked(ctx, tc, workspace, taskID, cycle); cerr != nil {
					return candidateNotConverged, plan, lastReview, lastAudit, cerr
				}
				return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("implementor cycle %d: the execution service could not be bound: %w", cycle, err)
			}
			result, err := impl.Runner.Run(ctx, execSvc.bind(agent.Request{Role: roles.Implementer, TaskID: taskID, Workspace: workspace, Prompt: prompt, Graph: e.graphFor(taskID)}), e.emitterFor(ctx))
			execSvc.stop()
			// Settled BEFORE any route reads the invocation, so neither an
			// error nor a role unavailability can discard what it returned.
			settled = settleInvocation(impl.Name, cycle, result, err)
			e.recordInvocation(taskID, settled)
			if settled.Err != nil {
				// Attributed HERE, where the implementer turn was asked, so
				// nothing downstream has to guess which role a provider
				// refusal belongs to.
				blocked := roleUnavailable(roles.Implementer, impl.Name, settled.Err)
				// An error does not unsay what the invocation returned: its
				// validated responses are kept for the cycle before the route
				// is taken.
				if settled.Returned {
					if err := e.retainReturnedResponses(ctx, taskID, cycle, tc, workspace, settled); err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, errors.Join(settled.Err, err)
					}
				}
				// The cycle stays live for the next implementer either way,
				// even when nothing is still owed. An unavailable provider is
				// never counted; an ordinary error is counted by the outer
				// handoff (handOffCycle) if it passes an incomplete
				// obligation to another implementer.
				if blocked != nil {
					e.routeCycle(taskID, cycle, routeProviderRebound)
					// No block advertises the obligation before its
					// checkpoint is committed.
					if err := e.checkpointBlocked(ctx, tc, workspace, taskID, cycle); err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					return candidateNotConverged, plan, lastReview, lastAudit, blocked
				}
				// An ordinary error can be counted toward IMPLEMENTER_INCOMPLETE
				// by the handoff, and the invocation may have written the
				// worktree before it failed: what it left is recorded as the
				// current candidate before the error is routed (DF-41A4). The
				// capture's own outcome never replaces the invocation's error.
				e.observeCurrentCandidate(ctx, taskID, tc, workspace, erroredWorkerCapture)
				e.routeCycle(taskID, cycle, routeOrdinaryError)
				return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("implementor cycle %d: %w", cycle, settled.Err)
			}
			report = strings.TrimSpace(settled.Text)
			workerRan = true
		}

		candidate := gitx.Repo{Root: workspace}
		capture, err := candidate.CandidateCapture(ctx, tc.Identity.BaseSHA, tc.Files)
		if err != nil {
			// Recorded BEFORE any return: every outcome of this capture can
			// end the run, and the terminal must state the candidate as it is
			// now, not as an earlier cycle established it (DF-41A4).
			e.noteCandidateCaptureFailed(taskID, postWorkerCapture, err)
			return candidateNotConverged, plan, lastReview, lastAudit, err
		}
		// Empty is no current candidate; work is the current, uncertified
		// candidate. Either is recorded before the read-only refusals, the
		// "no candidate diff" return and validation below.
		e.noteCurrentCapture(taskID, postWorkerCapture, tc.Identity.BaseSHA, capture.Tree, capture.Diff)
		diff := capture.Diff
		// Every refusal at the boundary is REPRESENTED, with the path, size
		// and reason, before anything downstream sees the candidate (#89).
		for _, a := range capture.Excluded {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.CandidateArtifactExcluded,
				fmt.Sprintf("excluded from the candidate: %s (%s, %d bytes) — %s", a.Path, a.Class, a.Size, a.Reason),
				map[string]string{"path": a.Path, "class": a.Class, "size": fmt.Sprint(a.Size), "reason": a.Reason}))
		}
		if len(capture.Binaries) != 0 {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.Status,
				"binary members kept as metadata, not transported: "+gitx.Describe(capture.Binaries), nil))
		}
		if strings.TrimSpace(diff) == "" {
			// For read-only work an empty diff is the expected shape, but it is
			// not the result. The result is the report, and "the diff was
			// empty" is a fact about what the worker did not do -- accepting on
			// it alone made an inspection self-certifying: a worker that
			// produced nothing, or produced something unsupported, passed on
			// exactly the same evidence as one that did the work.
			if tc.Mode == ModeInspect {
				if report == "" {
					return candidateNotConverged, plan, lastReview, lastAudit, errors.New(
						"the read-only plan produced no findings: the worker changed nothing and reported nothing")
				}
				e.emitIn(ctx, event.New(e.SessionID, taskID, sourceFor(worker.Name), event.InspectionReported, report, nil))

				revision := reportRevision(report)
				if revision == previousReportRevision {
					return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
						"the findings did not change between review cycles: %s returned an identical report after being asked to revise. "+
							"The last review asked for: %s", config.DisplayName(worker.Name), oneLine(lastReview))
				}
				previousReportRevision = revision

				binding := roles.Binding{TaskID: taskID, BaseSHA: tc.Identity.BaseSHA, CandidateDigest: revision}
				assignment, err := roles.Assign(roles.Reviewer, e.reviewCapabilities(), worker.Name)
				if err != nil {
					return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("%w: %v", roles.ErrNoIndependentReviewer, err)
				}
				if err := e.policyFor(taskID).Check(worker.Name, assignment); err != nil {
					return candidateNotConverged, plan, lastReview, lastAudit, err
				}
				result, err := e.resolveReview(ctx, taskID, assignment,
					inspectionPacket(*tc, binding, start, plan, report), worker.Name)
				if err != nil {
					if errors.Is(err, roles.ErrReviewUnanswered) {
						// Same as the modify loop: findings whose review went
						// unanswered are owed that review, not a new worker.
						return candidateReviewUnanswered, plan, lastReview, lastAudit, err
					}
					if errors.Is(err, roles.ErrReviewUnobtainable) {
						// No reviewer could be reached. Nobody judged the
						// findings, so no worker is sent at them.
						return candidateReviewUnobtainable, plan, lastReview, lastAudit, err
					}
					if errors.Is(err, roles.ErrReviewObservationFault) {
						// Reviewer evidence was observed and grants nothing. Not
						// this worker failing to converge.
						return candidateReviewObservationFault, plan, lastReview, lastAudit, err
					}
					if isReviewLifecycleFault(ctx, err) {
						// Review-lifecycle state, not a candidate. The handoff
						// ladder must not reinterpret it as this worker failing.
						return candidateReviewLifecycleFault, plan, lastReview, lastAudit, err
					}
					return candidateNotConverged, plan, lastReview, lastAudit, err
				}
				review := result.Verdict()
				lastReview = review.Summary
				tc.EvidenceSnapshot = taskstate.Evidence{
					ReportBytes:  len(report),
					AuditVerdict: string(review.Decision),
					AuditDetail:  review.Summary,
				}
				switch review.Decision {
				case roles.Accept:
					// The standing decides the transition, not the decision.
					// An accept that established nothing may say the findings
					// look right; it may not be the reason a task that requires
					// an independent look is reported as having had one.
					if policy := e.policyFor(taskID); !result.Unlocks(policy) {
						e.obligationLeftOpen(taskID, review, policy)
						e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
							"the findings were accepted by a reviewer whose independence could not be established; "+
								"this task requires an independent review and has not had one", map[string]any{
								"review_kind": "advisory", "independent_review": false,
							}))
						return candidateAwaitingIndependentReview, plan, lastReview, lastAudit, nil
					}
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
						"read-only plan completed: the findings were reviewed independently and accepted", nil))
					return candidateAccepted, plan, lastReview, lastAudit, nil
				case roles.Escalate:
					// The same routing as a change: the reviewer reaches the
					// architect, never the human. Failing the run here instead
					// would let a reviewer end a task by raising a question
					// nobody was given the chance to answer.
					revised, err := e.resolveArchitectureForRevision(ctx, sc, start, taskID, task, escalationPrompt(task, plan, report, review), "the reviewer escalated: "+oneLine(review.Summary))
					if err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					if strings.TrimSpace(revised.Plan) == "" {
						return candidateNotConverged, plan, lastReview, lastAudit, errors.New("architect did not return a revised bounded plan")
					}
					e.recordReconciliation(ctx, taskID, binding, roles.Reconciliation{
						Disputed: "the reviewer raised an architectural boundary about the findings: " + review.Summary,
						Inputs: []roles.Claim{
							{Agent: review.Provenance.Provider, Role: roles.Reviewer, Position: review.Summary},
							{Agent: e.architectLabel(taskID), Role: roles.Architect, Position: revised.Summary},
						},
						Canonical: reconciliationEvidence("", "", revised),
						Decision:  revised.Plan,
						Authority: roles.ArchitectAuthority,
						Remaining: revised.Consequences,
					})
					// THE SAME OPERATIVE TRANSITION an initial plan takes: one durable
					// PlanProposed bound to the revision's plan attempt, which supersedes the
					// previous attempt and its grant state, and the whole scope moves with it.
					if _, err := e.adoptPlanAttempt(ctx, taskID, task, revised); err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					applyPlanScope(tc, revised)
					plan = revised.Plan
					feedback = "The architect resolved the review escalation. Inspect again under the revised plan."
					continue
				default:
					// Send the objections back and inspect again. The findings
					// are the deliverable, so an unsupported one is revisable
					// in exactly the way an unsound change is.
					feedback = review.Instruction()
					continue
				}
			}
			return candidateNotConverged, plan, lastReview, lastAudit, errors.New("implementor produced no candidate diff")
		}
		// A read-only plan that changed something is out of scope, and saying so
		// is more useful than reviewing the change: the worker was asked to
		// report and it edited instead.
		if tc.Mode == ModeInspect {
			return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
				"the plan was read-only and the candidate changed %d file(s): %s",
				len(changedPaths(diff)), strings.Join(changedPaths(diff), ", "))
		}
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.CandidateChanged, fmt.Sprintf("candidate diff %d bytes · cycle %d", len(diff), cycle), map[string]int{"cycle": cycle, "review_attempt": e.reviewAttempt(taskID) + 1}))

		// The missing edge: worker → change → validation → typed evidence →
		// reviewer. Without it the reviewer correctly refuses to accept on
		// unproven work and the worker has no way to supply the proof, which
		// deadlocks the loop rather than failing it.
		//
		// Formatters run first because they can rewrite the candidate, and
		// everything gathered before a rewrite is evidence about different
		// bytes. The diff is therefore re-read afterwards and the certifying
		// checks are bound to the digest of what will actually be reviewed.
		evidence, diff, err := e.validate(ctx, taskID, tc.Identity.BaseSHA, envelope, candidate, diff, tc.Files)
		if err != nil {
			return candidateNotConverged, plan, lastReview, lastAudit, err
		}
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.ValidationRun, evidence.Render(), evidence))

		// The content identity is re-measured HERE, after validation, because
		// validation can rewrite the candidate: a formatter changes the bytes,
		// and the capture taken before it froze a tree nobody will ever review.
		// Everything downstream -- audit, review, receipt, decision, mint --
		// was reading that pre-validation tree while the reviewer read
		// post-format text, so an accepted candidate that had not moved since
		// its verdict was refused at the mint as though it had.
		//
		// Canonically: against the recorded base and the plan's declared paths,
		// through the same capture the mint will later re-measure with.
		reviewed, err := candidate.CandidateCapture(ctx, tc.Identity.BaseSHA, tc.Files)
		if err != nil {
			// Recorded BEFORE the return: a recapture that could not be
			// measured is not an absence, and the observation must not keep
			// stating an earlier capture's identity as the current one.
			e.noteCandidateCaptureFailed(taskID, postValidationCapture, err)
			return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("re-measure the candidate after validation: %w", err)
		}
		// The re-measurement is not trusted on its own. The evidence bundle and
		// the diff validation returned must both be about exactly this
		// capture's canonical rendering; if they are not, the proof, the
		// reviewed text and the content identity are three measurements of
		// different bytes and there is no honest way to pick one. Fail closed
		// here rather than let the disagreement surface as a movement refusal
		// at the mint, which names the wrong cause.
		if err := certifiedAgainstCapture(evidence, taskID, reviewed.Diff, diff); err != nil {
			// Record the candidate outcome BEFORE the edge that terminates on
			// it. The run knows here whether the capture holds work and that no
			// canonical identity will ever be minted; returning first left the
			// receipt saying UNKNOWN about something it had just established.
			e.noteCaptureRefused(taskID, reviewed.Tree, reviewed.BaseTree)
			return candidateNotConverged, plan, lastReview, lastAudit, err
		}
		capture, diff = reviewed, reviewed.Diff
		// The certified candidate is recorded HERE, before any inspection or
		// audit below can end the run. Recorded only after they all passed, a
		// run that failed at prospective inspection with a committed, validated
		// candidate emitted a receipt saying no candidate was created (DF-35).
		// It replaces the current candidate observation whole, and a capture
		// validation emptied replaces it with no current candidate (DF-41A4).
		e.noteCertifiedCandidate(taskID, tc.Identity.BaseSHA, candidateRevision(diff), capture.Tree, capture.BaseTree)

		// Production-scope inspection of every existing production Go file
		// the candidate mutates (DF-39): enumerated from the frozen capture's
		// exact path set and measured at the pinned base and in the frozen
		// tree, and only then answered by the Files of the OPERATIVE plan
		// attempt. Before any review, with no retry. A path the operative
		// plan does not name is refused by name; one it names continues to
		// the prospective and test-edit inspections below, which keep their
		// own authority over created files and existing tests.
		operative := e.operativePlanAttempt(taskID)
		mutations := candidateTestStateAt(ctx, workspace, tc.Identity.BaseSHA, capture.Tree, capture.Paths, diff)
		mutations.Python, mutations.Context = e.pythonParser(), ctx
		// No ignored output may be candidate content (RULING-385 B1): it was
		// classified at the operative attempt's world out of every artifact
		// question on the premise that capture cannot hold it. Recomputed
		// from that world, never read from the worktree's rules.
		if _, ignored, err := ignoredOutputFacts(ctx, e.Repo, operative.World, operative.Plan.Files); err != nil {
			return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("ignored output refuted: the operative plan's ignored outputs could not be re-established at %s: %v", short12(operative.World), err)
		} else if err := inspectIgnoredOutputs(capture.Paths, ignored); err != nil {
			return candidateNotConverged, plan, lastReview, lastAudit, err
		}
		//
		// The refusal is unchanged (DF-48 changes routing, not refusal): an
		// omission by an operative attempt valid at this base is typed as a
		// production_scope refusal carrying this candidate's frozen identity,
		// for implement to return to the architect.
		if err := inspectProductionScope(mutations, operative); err != nil {
			refused := refuseProductionScope(err, tc.Identity.BaseSHA, capture.Tree, candidateRevision(diff))
			if scope, ok := productionScopeRefusalOf(refused); ok {
				scope.material = taskstate.Evidence{DiffBytes: len(diff), ChangedPaths: append([]string(nil), capture.Paths...)}
			}
			return candidateNotConverged, plan, lastReview, lastAudit, refused
		}

		// Post-creation inspection of every declared prospective surface
		// (sensei#312). The authorization was for a shape; a candidate whose
		// created file has another shape is refuted here, before any review
		// is asked and with no retry: the authorized shape was not the shape
		// produced, and nothing downstream may reinterpret that.
		// The recorded grants are handed over whole, so a command's one
		// library edge is inspected from the grant that recorded it.
		if len(tc.Prospective) != 0 {
			if err := inspectProspectiveGrants(diff, tc.Prospective, e.prospectiveGrants(taskID)); err != nil {
				return candidateNotConverged, plan, lastReview, lastAudit, err
			}
		}
		// Post-edit inspection of every existing test the candidate mutates
		// (M2.2, DF-23): enumerated from the frozen capture's exact path set,
		// each against the one grant the OPERATIVE plan attempt recorded for
		// it, before any review, with no retry -- the same discipline as a
		// prospective refutation. Run unconditionally: a plan attempt with no
		// grants is exactly the one whose test mutations must be refused. Both
		// sides are read from Git objects -- the candidate's base and the
		// frozen tree -- never from the mutable worktree. The operative attempt
		// is handed over whole, so its ID and the world it was derived at stay
		// one identity, and inspection proves that world is this base.
		_, edits := e.recordedGrants(taskID, operative.ID)
		if err := inspectTestEdits(mutations, operative, edits); err != nil {
			return candidateNotConverged, plan, lastReview, lastAudit, err
		}

		auditArgs := map[string]any{"diff": diff, "task": task}
		// Scope the audit to the domain the start gate certified, so the audit
		// evaluates this candidate against this repository's rules rather than
		// whatever the graph resolves by default.
		if domain := start.Domain(); domain != "" {
			auditArgs["domain"] = domain
		}
		// expected_head is the commit this candidate was cut from, and Sensei
		// needs it to audit a modification at all.
		//
		// It was deliberately omitted, on a rationale that was true when written:
		// the audit compared expected_head against the graph's own authority
		// commit, which identifies the rule snapshot rather than the repository,
		// so a sensei-code commit could never equal it and pinning one produced
		// cannot_verify on every audit. Omitting it produced cannot_verify too,
		// through the other door -- base content is read only from a
		// caller-pinned commit, so without one a modify hunk cannot be
		// reconstructed and the audit reports repository_context_unavailable.
		// Both roads ended in the same place, and no candidate that modified an
		// existing file could ever be verified.
		//
		// Sensei removed the false coupling (sensei 7bf987d4): the two name
		// different things and are no longer compared. The remaining rules are
		// the real ones and both still bind -- a modified file requires a
		// caller-pinned base, and an authoritative graph requires an exact
		// source/build commit.
		//
		// Measured against sensei b9ebca0c on the same diff: without this field
		// cannot_verify/repository_context_unavailable; with it, pass/available.
		//
		// It is the CANDIDATE's base, not the repository's head. Once a worktree
		// exists those differ, and auditing a candidate against a commit it was
		// not cut from would reconstruct the wrong pre-change bytes -- which is
		// worse than not auditing, because it would look like it worked.
		if base := strings.TrimSpace(tc.Identity.BaseSHA); base != "" {
			auditArgs["expected_head"] = base
		}
		// THE QUESTION IS BOUND TO THE ANSWER BEFORE EITHER IS EMITTED.
		//
		// auditRecord is built once and reused by every emit below, so the
		// request cannot survive on some paths and vanish on others -- which is
		// how one of six preflight sites came to record its request while five
		// did not.
		auditEvidence := func(structured map[string]any) map[string]any {
			return e.auditRecord(auditArgs, structured, tc.Identity.BaseSHA, start.GraphBuildCommit())
		}
		audit, err := sc.CallTool("awareness_audit_diff", auditArgs)
		if err != nil {
			// No verdict was obtained for this candidate. That is structural,
			// not a worker failure: the transport refused the payload, or the
			// tool errored, and another executor handed the same candidate
			// would fail the same way. Returning an ordinary error here sent
			// it down the handoff path anyway (#89, second review).
			//
			// THE REQUEST IS PRESERVED EVEN THOUGH THERE IS NO RESULT, and this
			// is the path where it matters most. "Sensei could not audit this"
			// is the one verdict that says nothing about the candidate, so
			// without the request there is nothing left to tell a refused
			// candidate from a malformed question. This emitted nil.
			reason := auditCallFailure(err)
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.CandidateNotAuditable, reason,
				auditEvidence(nil)))
			return candidateNotConverged, plan, lastReview, lastAudit, structuralFailure(reason)
		}
		lastAudit = firstText(audit)
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.CandidateAudited, lastAudit,
			auditEvidence(audit.Structured)))

		// The audit is decoded before the reviewer is consulted. The reviewer
		// still receives the prose, because prose is what a model reasons over,
		// but the verdict that governs acceptance is the structured one.
		verdict, err := sensei.DecodeDiffAudit(audit)
		if err != nil {
			reason := auditCallFailure(err)
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.CandidateNotAuditable, reason,
				auditEvidence(audit.Structured)))
			return candidateNotConverged, plan, lastReview, lastAudit, structuralFailure(reason)
		}
		// LAW 5 ACROSS CALLS: the verdict must come from the graph this run pinned.
		//
		// Checked immediately after decoding and BEFORE the verdict is weighed, so a
		// verdict from a graph the run never certified is never read as a judgement
		// about the candidate. The refusal is structural for the same reason a
		// transport failure is: no reviewer can judge it and no further implementor
		// can fix it, because the defect is in which graph answered rather than in
		// the change.
		if err := verifyPinnedGeneration(start.GraphDigest(), verdict.GraphGeneration,
			awarenessAddress(e.Config.Sensei.Args)); err != nil {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.CandidateNotAuditable, err.Error(),
				auditEvidence(audit.Structured)))
			return candidateNotConverged, plan, lastReview, lastAudit, structuralFailure(err.Error())
		}
		// Surface why an audit did not pass at the moment it happens, rather
		// than only if a reviewer later tries to accept over it. The
		// limitations are where Sensei explains itself, and four acceptance
		// runs were spent guessing at a cause that was sitting unread in that
		// field.
		if !verdict.ReviewerMayAccept() {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
				"Sensei audit did not clear this candidate: "+verdict.Diagnostic(), auditEvidence(audit.Structured)))
		}
		// A structural refusal is about the payload, not the change. No
		// reviewer can judge it and no further implementor can fix it without
		// a new candidate, so it is named here and the run ends here (#89).
		if reason := structuralAuditFailure(verdict); reason != "" {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.CandidateNotAuditable, reason,
				auditEvidence(audit.Structured)))
			return candidateNotConverged, plan, lastReview, lastAudit, structuralFailure(reason)
		}
		if note := sensei.Discrepancy("diff audit", lastAudit, string(verdict.Decision), sensei.AuditDecisionTokens()); note != "" {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status, note, auditEvidence(audit.Structured)))
		}
		// CONVERGENCE IS PER-FINDING ACCOUNTING. Every finding the last review
		// left open is owed a response of the class the reviewer recorded on it,
		// by id. A cycle that answered some and was silent on others has not
		// converged however the diff moved, and it stops here, before a reviewer
		// can accept the moved candidate over a finding nobody answered.
		accounted := false
		if open, ok := e.openReview(taskID); ok && workerRan {
			if outstanding := outstandingFindings(open); len(outstanding) != 0 {
				// THE CYCLE'S OBLIGATION, not this invocation's: established
				// for the open review under the operative PlanAttempt, or the
				// one an earlier invocation of the same cycle left. Retained
				// responses are judged again beside this invocation's own
				// responses for what is still owed.
				//
				// Only an invocation 70A2 settled as RETURNED is reconciled into
				// it, from the report that settlement carries. Reaching this
				// branch is not a return: an invocation without that fact keeps
				// the pre-existing one-shot accounting, retains nothing and is
				// never counted as an attempt.
				var obligation *cycleCompletion
				source := report
				if settled.Returned {
					source = strings.TrimSpace(settled.Report)
					obligation = e.establishCycleCompletion(taskID, cycle, open)
				}
				fresh, perr := parseFindingResponses(source)
				responses := fresh
				var restated, conflicted []string
				if obligation != nil {
					responses, restated, conflicted = obligation.responsesFor(fresh)
				}
				// Which files moved since the findings were raised, file by
				// file: a change is bound to a finding through the files it
				// touched, never through the digest of the whole candidate.
				moved, merr := movedPathsSince(ctx, candidate, tc.Identity.BaseSHA, open.CandidateTree, diff)
				// The response LOCATES evidence; it does not establish it. What
				// the broker executed for an EVIDENCE finding is retained now,
				// and only the record read back from task state answers it.
				readBack, rerr := e.retainFindingEvidence(taskID, cycle, retainedCandidate(tc.Identity.BaseSHA, evidence), outstanding, responses, evidence)
				account := accountForFindings(outstanding, responses, moved, evidence, readBack)
				var lapsed []string
				if obligation != nil {
					if err := obligation.recordAccount(judgeAll, settled, moved, evidence, retainedCandidate(tc.Identity.BaseSHA, evidence), readBack); err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("review cycle %d could not account the invocation: %w", cycle, err)
					}
					lapsed = obligation.absorb(outstanding, account, responses, settled)
					e.saveCycleCompletion(obligation)
				}
				// The settled invocation's open structured operations, read
				// from the 70A2 fact and never from the report.
				unterminated := openOperations(settled)
				// THE RETRY DECISION'S CANDIDATE IDENTITY, classified before
				// any route below can count this attempt, from the digest the
				// engine certified for this attempt's post-validation diff. It
				// is compared only with the attempt immediately before it in
				// the SAME cycle; with no same-cycle predecessor it is UNKNOWN.
				// The previous cycle's candidate is a separate fact, the
				// existing stall comparison, and never stands in for it.
				// Identical says only that the tree did not move: it accepts
				// nothing and discharges nothing.
				attemptDigest := strings.TrimSpace(evidence.DiffDigest)
				var preceding string
				if previousAttemptCycle == cycle {
					preceding = previousAttemptDigest
				}
				identity := compareCandidateIdentity(preceding, attemptDigest)
				stalledSincePreviousCycle := strings.TrimSpace(verdict.InputDiffDigest) != "" && verdict.InputDiffDigest == previousDiffDigest
				previousAttemptCycle, previousAttemptDigest = cycle, attemptDigest
				// incomplete counts one settled, returned implementer
				// invocation that left this cycle owed, and says whether the
				// cycle is tried again. The third ends it typed: no fourth
				// invocation, and the typed state only through the exhaustion
				// choke point. A retried cycle is committed live before it is
				// served again. An invocation with no obligation is not
				// counted and is not retried.
				incomplete := func(diagnosis string) (bool, error) {
					if obligation == nil {
						return false, nil
					}
					if _, err := obligation.transition(routeIncompleteRetry); err != nil {
						return false, err
					}
					e.saveCycleCompletion(obligation)
					e.reportIncompleteAttempt(ctx, taskID, obligation, map[string]any{
						"route": string(obligation.Route), "restated_findings": restated, "conflicted_findings": conflicted,
						"lapsed_findings": lapsed, "provider": settled.Provider,
						"candidate_identity": identity.String(), "candidate_digest": attemptDigest, "preceding_attempt_digest": preceding,
						"unchanged_since_previous_cycle": stalledSincePreviousCycle,
					})
					if obligation.Exhausted() {
						return false, e.exhaustCycle(ctx, tc, workspace, obligation, unterminated, diagnosis)
					}
					if err := e.checkpointCycle(ctx, tc, workspace, obligation, session.CheckpointLive, ""); err != nil {
						return false, err
					}
					return true, nil
				}
				// leave selects a route that ends this cycle's continuation:
				// nothing live is left for the outer handoff to resume.
				leave := func(route cycleRoute) error {
					if obligation != nil {
						if _, err := obligation.transition(route); err != nil {
							return fmt.Errorf("review cycle %d could not be routed %s: %w", cycle, route, err)
						}
						e.saveCycleCompletion(obligation)
					}
					return nil
				}
				if len(account.Disputes) != 0 {
					// A dispute leaves its finding owed, but no implementer may
					// serve the cycle again until the architect has decided it:
					// the obligation keeps its facts, is not live and counts
					// nothing while that decision is unresolved.
					if err := leave(routeDisputeEscalation); err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					disputedAttempt := e.operativePlanAttempt(taskID).ID
					// A classification disagreement is a ROUTE, not a licence:
					// it goes to the architect by the same escalation a
					// reviewer's boundary takes, and it discharges nothing. The
					// open review is kept exactly as the reviewer wrote it, so
					// the disputed finding stays owed under the reviewer's
					// class; the architect's answer revises the plan, never the
					// finding.
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
						"the worker disputes the class of a review finding; the dispute is escalated to the architect and the reviewer's class stands",
						map[string]any{"classification_disputes": account.Disputes, "open_findings": account.Open}))
					revised, err := e.resolveArchitectureForRevision(ctx, sc, start, taskID, task,
						disputeEscalationPrompt(task, plan, lastAudit, account), "the worker disputed a finding's class")
					if err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					if strings.TrimSpace(revised.Plan) == "" {
						return candidateNotConverged, plan, lastReview, lastAudit, errors.New("architect did not return a revised bounded plan for the classification dispute")
					}
					disputed := make([]string, 0, len(account.Disputes))
					for _, d := range account.Disputes {
						disputed = append(disputed, fmt.Sprintf("[%s] as %s: %s", d.ID, d.DisputesClass, d.Reason))
					}
					e.recordReconciliation(ctx, taskID, roles.Binding{
						TaskID: taskID, BaseSHA: tc.Identity.BaseSHA,
						CandidateDigest: candidateRevision(diff), CandidateTree: capture.Tree,
					}, roles.Reconciliation{
						Disputed: "the worker disputed the class of a review finding: " + strings.Join(disputed, "; "),
						Inputs: []roles.Claim{
							{Agent: worker.Name, Role: roles.Implementer, Position: strings.Join(disputed, "; ")},
							{Agent: e.architectLabel(taskID), Role: roles.Architect, Position: revised.Summary},
						},
						Canonical: reconciliationEvidence(lastAudit, evidence.Render(), revised),
						Decision:  revised.Plan,
						Authority: roles.ArchitectAuthority,
						Remaining: revised.Consequences,
					})
					// THE SAME OPERATIVE TRANSITION an initial plan takes: one durable
					// PlanProposed bound to the revision's plan attempt, which supersedes the
					// previous attempt and its grant state, and the whole scope moves with it.
					if _, err := e.adoptPlanAttempt(ctx, taskID, task, revised); err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					applyPlanScope(tc, revised)
					plan = revised.Plan
					// The continuation stays inside this cycle, and the
					// obligation crosses the new PlanAttempt only through the
					// explicit continuation check: same open review, same
					// findings by full identity, bound to the attempt the
					// dispute was raised under.
					if obligation == nil {
						feedback = "The architect resolved the classification dispute. The reviewer's class stands and every finding below is still owed a response of that class: " +
							account.Diagnosis() + "\n\nReconcile the current candidate with the revised plan."
						continue
					}
					if !e.continueCycleCompletion(taskID, disputedAttempt) {
						// The obligation is dropped with its PlanAttempt; a
						// checkpoint this process committed for it is retired.
						if err := e.retireCycle(ctx, tc, workspace, obligation, session.RetiredSupersededPlanAttempt); err != nil {
							return candidateNotConverged, plan, lastReview, lastAudit, err
						}
						return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
							"review cycle %d's completion obligation could not be continued under the revised plan attempt", cycle)
					}
					c, ok := e.liveCycleCompletion(taskID)
					if !ok {
						return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
							"review cycle %d's completion obligation could not be continued under the revised plan attempt", cycle)
					}
					// Only now -- the architect decided and the obligation is
					// explicitly bound to the adopted attempt -- does the
					// workflow retry the cycle, and only now is the invocation
					// counted.
					obligation = c
					if _, err := incomplete(account.Diagnosis()); err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					feedback = obligation.retryFeedback("The architect resolved the classification dispute. The reviewer's class stands, and a disputed finding is owed a response of that class.", unterminated) +
						"\n\nReconcile the current candidate with the revised plan."
					sameCycle = true
					continue
				}
				if !account.Settled() {
					diagnosis := account.Diagnosis()
					for _, err := range []error{perr, merr, rerr} {
						if err != nil {
							diagnosis += " (" + err.Error() + ")"
						}
					}
					// Two different failures, never one sentence. A cycle that
					// changed nothing and retained nothing PRODUCED NOTHING, and
					// keeps the identical-diff diagnosis. A cycle that retained
					// evidence while a code or scope finding stays open PRODUCED
					// EVIDENCE, NOT CODE: evidence never discharges a change.
					unchanged := identity == candidateIdentical || stalledSincePreviousCycle
					switch {
					case unchanged && len(account.Evidenced) == 0 && !account.OwesChange():
						if err := leave(routeDiagnosis); err != nil {
							return candidateNotConverged, plan, lastReview, lastAudit, err
						}
						// The wording names the comparison that held: a stall
						// between review cycles takes precedence; otherwise
						// the identity is between consecutive attempts.
						stall := "the candidate did not change between review cycles: %s produced an identical diff after being asked to revise"
						if !stalledSincePreviousCycle {
							stall = "consecutive attempts of the same review cycle produced an identical candidate: %s produced an identical diff after being asked to revise"
						}
						return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
							stall+". The last review asked for: %s. Nothing durable answers it: %s. Same-cycle candidate identity: %s; unchanged since the previous review cycle: %t",
							config.DisplayName(worker.Name), oneLine(lastReview), diagnosis, identity, stalledSincePreviousCycle)
					case len(account.Evidenced) != 0 && account.OnlyChangesOpen():
						if err := leave(routeDiagnosis); err != nil {
							return candidateNotConverged, plan, lastReview, lastAudit, err
						}
						return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
							"the candidate did not converge: %s produced evidence, not code. Its retained evidence answers %s, and evidence never discharges a finding that requires a change: %s",
							config.DisplayName(worker.Name), strings.Join(account.Evidenced, ", "), diagnosis)
					}
					// Every other open finding leaves the invocation incomplete:
					// the same cycle is tried again for exactly what is owed.
					retry, err := incomplete(diagnosis)
					if err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					if !retry {
						return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
							"the candidate did not converge: %s", diagnosis)
					}
					feedback = obligation.retryFeedback("", unterminated)
					sameCycle = true
					continue
				}
				if len(unterminated) != 0 {
					// Every finding is answered and the settled invocation still
					// holds a structured operation it never terminated: it did
					// not complete its turn.
					retry, err := incomplete(account.Diagnosis())
					if err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					if retry {
						feedback = obligation.retryFeedback("", unterminated)
						sameCycle = true
						continue
					}
				}
				if err := leave(routeProgress); err != nil {
					return candidateNotConverged, plan, lastReview, lastAudit, err
				}
				// The cycle is complete: a checkpoint this process committed
				// for it no longer stands as live.
				if err := e.retireCycle(ctx, tc, workspace, obligation, session.RetiredCompleted); err != nil {
					return candidateNotConverged, plan, lastReview, lastAudit, err
				}
				accounted = true
			}
		}
		// THE BACKSTOP, not the decider. A candidate that is byte-identical to
		// the previous cycle, with no finding accounting to say why, means the
		// worker read the feedback and produced the same thing again. Running
		// the remaining cycles will produce it a third and fourth time: one
		// real run did exactly that, three times, before timing out with no
		// diagnosis. Stop and say so, so the next worker gets the candidate
		// while there is still budget to do something with it.
		//
		// A cycle whose every outstanding finding was discharged is not
		// judged by it: an EVIDENCE finding is discharged by evidence, and a
		// candidate that did not move is then exactly right.
		if digest := strings.TrimSpace(verdict.InputDiffDigest); digest != "" {
			if digest == previousDiffDigest && !accounted {
				return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
					"the candidate did not change between review cycles: %s produced an identical diff after being asked to revise. "+
						"The last review asked for: %s", config.DisplayName(worker.Name), oneLine(lastReview))
			}
			previousDiffDigest = digest
		}

		// The audit's required-test observations are OBSERVATIONS: each one is
		// satisfied only by the broker executing that same test, by id, and it
		// passing against this exact candidate. The observation stays in the
		// audit and in what the reviewer reads either way.
		requiredRuns, requiredCorrelated, requiredErr := e.requiredTestEvidence(ctx, taskID, envelope, candidate, diff, audit)
		if requiredErr != nil {
			// A named test's execution has no established teardown, or its
			// boundary could not be recorded: nothing reaches the reviewer and
			// the candidate is not revised, recaptured or published.
			return candidateNotConverged, plan, lastReview, lastAudit, requiredErr
		}
		reviewedValidation := reviewValidationEvidence(evidence.Render(), requiredRuns, requiredCorrelated, taskID, validation.Digest(diff))
		if len(requiredCorrelated) != 0 {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
				renderRequiredTestEvidence(requiredCorrelated, taskID, validation.Digest(diff)),
				map[string]any{"required_test_runs": requiredRuns}))
		}

		// Snapshot the position so a handover states what the candidate holds
		// rather than describing it in prose the next worker has to re-derive.
		tc.EvidenceSnapshot = taskstate.Evidence{
			DiffBytes: len(diff),
			// The capture's exact path set, not a re-parse of the diff text:
			// the authoritative set is already in hand here.
			ChangedPaths:        capture.Paths,
			AuditVerdict:        string(verdict.Decision),
			AuditDetail:         verdict.Diagnostic(),
			RequiredTests:       tc.EvidenceSnapshot.RequiredTests,
			RequiredTestResults: requiredTestResults(requiredCorrelated),
		}

		// The candidate revision is the identity every cross-agent artifact from
		// here on is about. It is computed from the diff rather than taken from
		// the audit, so a review is still bound to what it read on a run where
		// Sensei could not audit at all.
		// {B, D, T}: the base, the representation the reviewer consumed, and the
		// content identity that representation was rendered from. D is a
		// deterministic function of (B, T) computed in the same capture, so the
		// three are one claim rather than three measurements that have to be
		// argued into agreement.
		binding := roles.Binding{
			TaskID:          taskID,
			BaseSHA:         tc.Identity.BaseSHA,
			CandidateDigest: candidateRevision(diff),
			CandidateTree:   capture.Tree,
		}
		// A resumed WAITING_REVIEW task states, once and before the review is
		// asked again, whether this is the candidate its unanswered request was
		// about. The review below is bound to the binding captured now either way.
		if w := tc.WaitingReview; w != nil {
			tc.WaitingReview = nil
			e.reconcileWaitingReview(ctx, taskID, w, binding)
		}
		policy := e.policyFor(taskID)

		// The implementer is excluded by construction, not by instruction. An
		// author reviewing its own work has already decided the question, and
		// its agreement carries no information about whether the work is right.
		assignment, err := roles.Assign(roles.Reviewer, e.reviewCapabilities(), worker.Name)
		if err != nil {
			return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("%w: %v", roles.ErrNoIndependentReviewer, err)
		}
		if err := policy.Check(worker.Name, assignment); err != nil {
			return candidateNotConverged, plan, lastReview, lastAudit, err
		}

		// Stage 1 of the Level-1 routine tier: classify, report, grant nothing.
		//
		// The classification is computed on every governed run and skips no
		// step, because the question it answers -- would this have qualified,
		// and if not which condition stopped it -- can only be settled from
		// real runs. Deciding it from intuition is how a fast path acquires
		// conditions that were never true.
		e.classifyForDarkRun(ctx, sc, start, taskID, tc, diff)

		standing, err := e.resolveReview(ctx, taskID, assignment,
			reviewPacket(*tc, binding, start, plan, diff, lastAudit, reviewedValidation), worker.Name)
		if err != nil {
			if errors.Is(err, roles.ErrReviewUnanswered) {
				// The candidate stands, validated and audited, and the review it
				// is owed did not arrive. That is neither convergence nor failure:
				// the error travels with its own outcome so the caller preserves
				// this exact candidate instead of handing it to the next worker.
				return candidateReviewUnanswered, plan, lastReview, lastAudit, err
			}
			if errors.Is(err, roles.ErrReviewUnobtainable) {
				// The candidate stands, validated and audited, and no authorized
				// reviewer could be reached to judge it. Provider availability is
				// transport state, not authority: it travels with its own outcome
				// so the candidate is preserved rather than handed on.
				return candidateReviewUnobtainable, plan, lastReview, lastAudit, err
			}
			if errors.Is(err, roles.ErrReviewObservationFault) {
				// The reviewer replied and the reply is unusable. Nothing about
				// the candidate is known to be wrong, and no other implementer
				// can make a malformed reply parse.
				return candidateReviewObservationFault, plan, lastReview, lastAudit, err
			}
			if isReviewLifecycleFault(ctx, err) {
				// Review-lifecycle state, not a candidate. Recorded as this
				// worker failing, the handoff ladder would send the unchanged
				// candidate to the next implementer -- who can no more record an
				// obligation or repair a malformed authority file than this one.
				return candidateReviewLifecycleFault, plan, lastReview, lastAudit, err
			}
			return candidateNotConverged, plan, lastReview, lastAudit, err
		}
		review := standing.Verdict()
		lastReview = review.Summary
		evidenceID := evidenceIdentity(evidence, verdict, e.retainedIdentities(taskID, retainedCandidate(tc.Identity.BaseSHA, evidence))...)
		switch review.Decision {
		case roles.Accept:
			// The gate. A review that established no independence may accept
			// the candidate's architecture and may not unlock a transition the
			// task's measured risk gates on an independent look. The candidate
			// is intact and there is nothing for a worker to revise, so this
			// is neither acceptance nor failure -- see candidateOutcome.
			if !standing.Unlocks(policy) {
				e.obligationLeftOpen(taskID, review, policy)
				e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceReviewer, event.Status,
					"the candidate was accepted by a reviewer whose independence could not be established; "+
						"this task requires an independent review and has not had one", map[string]any{
						"review_kind": "advisory", "independent_review": false,
						"candidate": binding.CandidateDigest, "obligation_reason": policy.Reason,
					}))
				return candidateAwaitingIndependentReview, plan, lastReview, lastAudit, nil
			}
			// A verdict that did not accept this exact candidate on this exact
			// evidence is still open. An ACCEPT on the same bytes and the same
			// outcomes does not answer it; it contradicts it, and the
			// contradiction goes to the architect on the record. Observed on
			// B3 N2b, where a handoff swapped worker and reviewer and the
			// second review accepted what the first had refused, unchanged.
			if open, ok := e.openReview(taskID); ok && open.contradicts(review, evidence.DiffDigest, evidenceID) {
				e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.ReviewContradiction, open.describe(review), open))
				revised, err := e.resolveArchitectureForRevision(ctx, sc, start, taskID, task, contradictionPrompt(task, plan, lastAudit, open, review), "two reviews of the unchanged candidate disagree: "+oneLine(open.Summary))
				if err != nil {
					return candidateNotConverged, plan, lastReview, lastAudit, err
				}
				if strings.TrimSpace(revised.Plan) == "" {
					return candidateNotConverged, plan, lastReview, lastAudit, errors.New("architect did not return a revised bounded plan for the review contradiction")
				}
				e.recordReconciliation(ctx, taskID, binding, roles.Reconciliation{
					Disputed: "two independent reviews of the same candidate on the same evidence disagree: " + oneLine(open.Summary),
					Inputs: []roles.Claim{
						{Agent: open.Reviewer, Role: roles.Reviewer, Position: open.Summary},
						{Agent: review.Provenance.Provider, Role: roles.Reviewer, Position: review.Summary},
						{Agent: e.architectLabel(taskID), Role: roles.Architect, Position: revised.Summary},
					},
					Canonical: reconciliationEvidence(lastAudit, reviewedValidation, revised),
					Decision:  revised.Plan,
					Authority: roles.ArchitectAuthority,
					Remaining: revised.Consequences,
				})
				e.clearOpenReview(taskID)
				e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceArchitect, event.Status, revised.Summary, revised))
				stands, err := adjudicationStands(revised)
				if err != nil {
					return candidateNotConverged, plan, lastReview, lastAudit, err
				}
				if !stands {
					if _, err := e.adoptPlanAttempt(ctx, taskID, task, revised); err != nil {
						return candidateNotConverged, plan, lastReview, lastAudit, err
					}
					applyPlanScope(tc, revised)
					plan = revised.Plan
					feedback = "The architect adjudicated a contradiction between two reviews of this candidate. Reconcile the current candidate with the revised plan."
					continue
				}
				// The accepting review stands and the revision is NOT adopted, so
				// the grant state its routing derived is not this task's.
				e.reinstateOperativePlanAttempt(taskID)
				// The accepting review stands: the earlier finding does not
				// apply, on the architect's authority and on the record. No
				// edit is owed, so none is manufactured -- forcing a worker
				// cycle here produced an identical diff and a failed run on
				// the last implementor (review of #111).
			} else {
				e.clearOpenReview(taskID)
			}
			// Sensei owns this transition. A reviewer that accepts over a
			// refusal does not conclude the candidate; the refusal becomes the
			// next revision instruction instead.
			if judged := judgeCandidate(string(review.Decision), verdict); !judged.Accepted {
				e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
					"reviewer accepted but Sensei refused; the refusal governs: "+judged.Refusal, auditEvidence(audit.Structured)))
				// A refusal the worker cannot act on must stop the loop rather
				// than drive it. An audit that could not run objects to the
				// environment, not to the candidate, so sending it back produces
				// a byte-identical diff and consumes the next cycle for nothing.
				if unactionable := evidence.Unactionable(); len(unactionable) != 0 && len(evidence.CandidateFailures()) == 0 {
					// The only thing blocking acceptance is something no edit to
					// the candidate can reach. Asking for a revision would be
					// asking for the impossible, politely, until the cycles run
					// out.
					names := make([]string, 0, len(unactionable))
					for _, u := range unactionable {
						names = append(names, string(u.Outcome)+" "+u.Command+": "+u.Detail)
					}
					return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
						"validation could not be completed for reasons outside the candidate, so no revision would help: %s",
						strings.Join(names, "; "))
				}
				if !verdict.Actionable() {
					return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf(
						"Sensei could not verify this candidate and no edit to it would change that: %s", judged.Refusal)
				}
				feedback = reviseInstruction(judged)
				continue
			}
			tc.Report = e.emitChangeReport(ctx, sc, taskID, tc, diff, lastAudit)
			// The decision is recorded now rather than at approval. At approval
			// the architect can only name files it intends to create, and a
			// decision that references a file the task never produced is a
			// reference to nothing.
			e.recordDecision(ctx, taskID, tc, start, changedPaths(diff))
			return candidateAccepted, plan, lastReview, lastAudit, nil
		case roles.Revise:
			e.setOpenReview(taskID, openReviewFrom(review, e.reviewAttempt(taskID), evidence.DiffDigest, evidenceID))
			feedback = review.Instruction()
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status, "review requested bounded revision; continuing autonomously", map[string]int{"cycle": cycle}))
		case roles.Escalate:
			// The architect's resolution is the adjudication; nothing stays open.
			e.clearOpenReview(taskID)
			// The reviewer reaches the architect, never the human. A reviewer
			// that could interrupt a person directly would let one nervous
			// model manufacture a Level-3 event, which is the mirror image of
			// letting a confident one skip past it.
			revised, err := e.resolveArchitectureForRevision(ctx, sc, start, taskID, task, escalationPrompt(task, plan, lastAudit, review), "the reviewer escalated: "+oneLine(review.Summary))
			if err != nil {
				return candidateNotConverged, plan, lastReview, lastAudit, err
			}
			if strings.TrimSpace(revised.Plan) == "" {
				return candidateNotConverged, plan, lastReview, lastAudit, errors.New("architect did not return a revised bounded plan")
			}
			e.recordReconciliation(ctx, taskID, binding, roles.Reconciliation{
				Disputed: "the reviewer raised an architectural boundary: " + review.Summary,
				Inputs: []roles.Claim{
					{Agent: review.Provenance.Provider, Role: roles.Reviewer, Position: review.Summary},
					{Agent: e.architectLabel(taskID), Role: roles.Architect, Position: revised.Summary},
				},
				Canonical: reconciliationEvidence(lastAudit, reviewedValidation, revised),
				Decision:  revised.Plan,
				Authority: roles.ArchitectAuthority,
				Remaining: revised.Consequences,
			})
			// THE SAME OPERATIVE TRANSITION an initial plan takes: one durable
			// PlanProposed bound to the revision's plan attempt, which supersedes the
			// previous attempt and its grant state, and the whole scope moves with it.
			if _, err := e.adoptPlanAttempt(ctx, taskID, task, revised); err != nil {
				return candidateNotConverged, plan, lastReview, lastAudit, err
			}
			applyPlanScope(tc, revised)
			plan = revised.Plan
			feedback = "The architect resolved the review escalation. Reconcile the current candidate with the revised plan."
		default:
			return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("unsupported review decision %q", review.Decision)
		}
	}
	return candidateNotConverged, plan, lastReview, lastAudit, fmt.Errorf("%w after %d review cycles", errReviewCyclesExhausted, e.Config.Workflow.ReviewCycles)
}

// planMode normalises the architect's declaration.
//
// An absent or unrecognised value is modify. That is the conservative reading:
// treating an unknown mode as inspect would let a malformed field turn a
// change request into a run that accepts producing nothing.
func planMode(declared string) string {
	if strings.EqualFold(strings.TrimSpace(declared), ModeInspect) {
		return ModeInspect
	}
	return ModeModify
}

// ModeInspect is a plan that reads and reports and changes nothing.
// ModeModify is a plan that edits the repository. Absent means modify, so a
// provider that has never heard of this field behaves exactly as before.
const (
	ModeInspect = "inspect"
	ModeModify  = "modify"
)

type architectureDecision struct {
	Decision     string   `json:"decision"`
	Summary      string   `json:"summary"`
	Message      string   `json:"message,omitempty"`
	Steps        []string `json:"steps,omitempty"`
	Consequences string   `json:"consequences,omitempty"`
	Files        []string `json:"files,omitempty"`
	// Mode says whether this plan changes the repository. It borrows Sensei's
	// own vocabulary -- inspect or modify -- rather than inventing a third.
	//
	// It exists because an audit had nowhere to go. "Audit sensei-code" produced
	// a correct read-only plan, both implementors carried it out correctly, and
	// the run failed with "no bounded implementor produced an acceptable
	// candidate" -- because the loop reads an empty diff as a worker that failed
	// to produce a change. For read-only work an empty diff is the result.
	//
	// It is declared rather than inferred. Files lists what a plan touches and an
	// audit touches many files without changing one, so the file list cannot
	// answer this, and inferring it from the summary would be a governance
	// decision resting on prose.
	Mode       string   `json:"mode,omitempty"`
	Invariants []string `json:"related_invariants,omitempty"`
	// Adjudication is the architect's answer to a review contradiction, from
	// the closed vocabulary in adjudicationStands. Read by membership: an
	// unknown value is refused, not read as either answer.
	Adjudication   string             `json:"adjudication,omitempty"`
	Plan           string             `json:"plan"`
	HumanQuestion  string             `json:"human_question,omitempty"`
	Recommendation string             `json:"recommendation,omitempty"`
	Options        []authority.Option `json:"options,omitempty"`
	// Claims are the factual premises the plan rests on. They are evidence the
	// router reads, not a verdict: a premise the architect marks "inference" is
	// the model telling us nothing checked it.
	Claims []Claim `json:"claims,omitempty"`
	// ProposedRecipe is a checkable QUESTION a closure round found worth asking
	// about the region it investigated. It is not knowledge and it establishes
	// nothing.
	//
	// The architect stage is read-only and stays that way: it PROPOSES here and
	// the engine writes, so provenance is stamped by something the agent does
	// not control. It cannot cover the task that proposed it, and it becomes
	// coverage only if `sensei derive` answers it against a later world.
	ProposedRecipe *derived.Recipe `json:"proposed_recipe,omitempty"`
	// ProspectiveSurfaces declares the files this plan will CREATE, so a file
	// absent at the pinned world can be covered by prospective authority
	// (sensei#312). It is a claim the predicate in prospective.go checks
	// against the covering surface's bytes at the pinned world; an undeclared
	// new file is uncovered exactly as before.
	ProspectiveSurfaces []ProspectiveSurface `json:"prospective_surfaces,omitempty"`
	// TestEdits declares, for each ALREADY-EXISTING test file the plan edits,
	// the structural effects of that edit: operation, package clause, build
	// constraints, imports. It carries no authority; it lets the authority
	// that already governs those files decide, at admission, the refusals the
	// pinned world already determines rather than after a worker has spent its
	// budget. See TestEditDeclaration.
	TestEdits []TestEditDeclaration `json:"test_edits,omitempty"`
	// PremiseResolutions are the closure round's answers to the premise
	// receipts it was asked about. See premise.go.
	PremiseResolutions []PremiseResolution `json:"premise_resolutions,omitempty"`
	// DeclaredEffects state, as typed relations, what particular occurrences
	// of a consequence verb in Steps and Consequences operate on (DF-34). A
	// claim like the statements it qualifies: a relation that is invalid,
	// unmatched or contradicted declares nothing, and the occurrence it names
	// is read exactly as it would be without it. See DeclaredEffect.
	DeclaredEffects []DeclaredEffect `json:"declared_effects,omitempty"`
}

// reviewDecision is the reviewer's wire contract. It is deliberately separate
// from roles.ReviewVerdict: this is what a model returned, and the verdict is
// what the workflow is willing to treat as a review. Provenance is attached
// here rather than asked for, because an artifact that states its own identity
// can state a convenient one.
type reviewDecision struct {
	Decision     string          `json:"decision"`
	Summary      string          `json:"summary"`
	Instructions string          `json:"instructions,omitempty"`
	Findings     []roles.Finding `json:"findings,omitempty"`
}

// STRICT CONTRACT VALIDATION, for a party that must decide whether bytes it did
// not author conform to the written wire contracts BEFORE anything reads them.
//
// The readers above stay exactly as they are: decodeModelJSON tolerates a fence
// and surrounding prose, the architect loop folds the decision's case, and
// numberFindings supplies ids and a default severity. That leniency belongs to
// a consumer that has already accepted a turn. A transport deciding whether to
// post a turn at all must not let it manufacture validity, so these entry
// points read the same types, vocabularies and rules against the original
// bytes and repair nothing.
//
// They are side-effect free: no provenance, standing, routing or state. An
// error means "this does not conform to the contract"; nil means only that it
// does, and grants nothing.

// StrictValidateArchitectureBody reports whether body is exactly one
// architecture JSON object satisfying the architecture contract.
func StrictValidateArchitectureBody(body string) error {
	var d architectureDecision
	if err := strictDecodeModelJSON(body, &d); err != nil {
		return err
	}
	return strictArchitectureContract(d)
}

// StrictValidateReviewPayload reports whether body is exactly one reviewer JSON
// object satisfying the review contract. Findings are read as the reviewer
// wrote them, before numberFindings could give one an id or a severity.
func StrictValidateReviewPayload(body string) error {
	var d reviewDecision
	if err := strictDecodeModelJSON(body, &d); err != nil {
		return err
	}
	return strictReviewContract(d)
}

// strictDecodeModelJSON is decodeModelJSON without the repairs: no fence is
// stripped, no prose is skipped, and a field outside the contract is refused.
// Surrounding whitespace is the only thing not part of the object.
func strictDecodeModelJSON(body string, dst any) error {
	s := strings.TrimSpace(body)
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("decode model decision: %w", err)
	}
	if dec.InputOffset() != int64(len(s)) {
		return errors.New("the payload carries data after its JSON object")
	}
	return nil
}

// claimSources is the closed provenance vocabulary the architecture contract
// states for a claim, the one the router reads in authority.go.
var claimSources = map[string]bool{"graph": true, "repository": true, "inference": true}

// strictArchitectureContract applies the written architecture contract. Every
// vocabulary is read by exact membership: a value the reader would fold into a
// member ("Proceed", " edit ") is refused here, not normalized.
func strictArchitectureContract(d architectureDecision) error {
	switch d.Decision {
	case "reply", "proceed", "escalate":
		if err := strictDecisionOnlyFields(d); err != nil {
			return err
		}
	}
	switch d.Decision {
	case "reply":
		if strings.TrimSpace(d.Message) == "" {
			return errors.New("reply carries no message")
		}
	case "proceed":
		if strings.TrimSpace(d.Summary) == "" {
			return errors.New("proceed carries no summary")
		}
		if strings.TrimSpace(d.Plan) == "" {
			return errors.New("proceed carries no plan")
		}
		if err := strictNonBlankList("proceed", "steps", d.Steps); err != nil {
			return err
		}
		if strings.TrimSpace(d.Consequences) == "" {
			return errors.New("proceed carries no consequences")
		}
		if err := strictNonBlankList("proceed", "files", d.Files); err != nil {
			return err
		}
		if d.Mode == "" {
			return errors.New("proceed carries no mode")
		}
		if len(d.Claims) == 0 {
			return errors.New("proceed carries no claims")
		}
	case "escalate":
		if strings.TrimSpace(d.Summary) == "" {
			return errors.New("escalate carries no summary")
		}
		if strings.TrimSpace(d.HumanQuestion) == "" {
			return errors.New("escalate carries no human_question")
		}
		if n := len(d.Options); n < 2 || n > 3 {
			return fmt.Errorf("escalate must carry 2 or 3 options, got %d", n)
		}
		ids := map[string]bool{}
		for i, o := range d.Options {
			if strings.TrimSpace(o.ID) == "" || strings.TrimSpace(o.Label) == "" || strings.TrimSpace(o.Description) == "" {
				return fmt.Errorf("option %d must carry an id, a label and a description", i+1)
			}
			if ids[o.ID] {
				return fmt.Errorf("option id %q appears twice", o.ID)
			}
			if o.Outcome != "" {
				return fmt.Errorf("option %q states an outcome; outcomes are set by the orchestrator, never by a model", o.ID)
			}
			ids[o.ID] = true
		}
		if !ids[d.Recommendation] {
			return fmt.Errorf("escalate recommendation %q names none of its options", d.Recommendation)
		}
	default:
		return fmt.Errorf("architect decision must be reply, proceed, or escalate, got %q", d.Decision)
	}
	if d.Mode != "" && d.Mode != ModeModify && d.Mode != ModeInspect {
		return fmt.Errorf("mode must be %s or %s, got %q", ModeModify, ModeInspect, d.Mode)
	}
	if d.Adjudication != "" && d.Adjudication != adjudicationRevise && d.Adjudication != adjudicationAcceptingStands {
		return fmt.Errorf("adjudication must be %s or %s, got %q", adjudicationRevise, adjudicationAcceptingStands, d.Adjudication)
	}
	for i, c := range d.Claims {
		if strings.TrimSpace(c.Statement) == "" {
			return fmt.Errorf("claim %d states nothing", i+1)
		}
		if !claimSources[c.Source] {
			return fmt.Errorf("claim %d has source %q, which is not graph, repository, or inference", i+1, c.Source)
		}
	}
	for i, s := range d.ProspectiveSurfaces {
		if strings.TrimSpace(s.Path) == "" || strings.TrimSpace(s.Package) == "" {
			return fmt.Errorf("prospective surface %d must name a path and a package", i+1)
		}
		if err := strictProspectiveDeclaration(s); err != nil {
			return err
		}
	}
	// test_edits is not checked here. The written contract makes an entry with
	// no path, or an operation outside the closed vocabulary (absent included),
	// a declaration of NOTHING rather than a violation, and every other omitted
	// field is checked only once the candidate exists -- which is exactly how
	// projectTestEditRefusals reads it. Refusing such an entry would suppress a
	// body the contract calls well formed.
	for i, r := range d.PremiseResolutions {
		if strings.TrimSpace(r.Gap) == "" {
			return fmt.Errorf("premise resolution %d names no gap", i+1)
		}
		switch r.Outcome {
		case premiseEstablished, premiseRefuted, premiseUnresolved:
		default:
			return fmt.Errorf("premise resolution %s has outcome %q, which is not established, refuted, or unresolved", r.Gap, r.Outcome)
		}
	}
	return nil
}

// strictProspectiveDeclaration applies the static part of the written
// prospective_surfaces contract to one declaration: the closed role set and its
// path shape, read through prospectiveRoles and roleAdmitsPath as the
// prospective predicate reads them, the package clause each new-package role
// requires, and the same-directory covering file go-existing-package names.
// Whatever needs the repository -- the covering file's facts, the pinned
// world, the module -- stays with the prospective predicate.
func strictProspectiveDeclaration(s ProspectiveSurface) error {
	role, known := prospectiveRoles[s.Role]
	if !known {
		return fmt.Errorf("prospective surface %s has role %q, which is not in the closed role set", s.Path, s.Role)
	}
	if !roleAdmitsPath(role, path.Clean(strings.TrimSpace(s.Path))) {
		return fmt.Errorf("prospective surface %s does not have the path shape role %s admits", s.Path, s.Role)
	}
	if (role.newPackage || role.existingPackage) && strings.TrimSpace(s.Covering) == "" {
		return fmt.Errorf("prospective surface %s has role %s and names no covering file", s.Path, s.Role)
	}
	switch s.Role {
	case roleGoExistingPackage:
		if !token.IsIdentifier(s.Package) {
			return fmt.Errorf("prospective surface %s has role %s and package %q, which is not a Go identifier", s.Path, s.Role, s.Package)
		}
		if !sameDirectoryNonTestGo(path.Clean(strings.TrimSpace(s.Path)), path.Clean(strings.TrimSpace(s.Covering))) {
			return fmt.Errorf("prospective surface %s has role %s and covering file %s, which is not another non-test Go file in its own directory", s.Path, s.Role, s.Covering)
		}
	case roleGoCommandPackage:
		if s.Package != "main" {
			return fmt.Errorf("prospective surface %s has role %s and package %q; a command package is package main", s.Path, s.Role, s.Package)
		}
	case roleGoLibraryPackage:
		if s.Package == "main" || !token.IsIdentifier(s.Package) {
			return fmt.Errorf("prospective surface %s has role %s and package %q, which is not a non-main Go identifier", s.Path, s.Role, s.Package)
		}
	}
	return nil
}

// architectureDecisionFields is the published architecture shape's own
// annotation of which decision each field belongs to (architecturePrompt):
// "message" only when replying; "summary" when proceeding or escalating;
// "plan", "steps", "consequences", "files", "mode", "related_invariants",
// "prospective_surfaces" and "test_edits" are the proceed shape;
// "human_question", "recommendation" and "options" only when escalating.
// "declared_effects" is proceed-only too; strictDecisionOnlyFields reserves it
// beside this table.
// "claims" are the premises of a plan or of an escalation a closure round
// reaches after verifying them, never of a conversational reply. A field
// absent here -- decision, adjudication, proposed_recipe, premise_resolutions
// -- is added by a round's own prompt whatever the decision, and is reserved
// for none.
var architectureDecisionFields = []struct {
	field     string
	decisions []string
}{
	{"message", []string{"reply"}},
	{"summary", []string{"proceed", "escalate"}},
	{"plan", []string{"proceed"}},
	{"steps", []string{"proceed"}},
	{"consequences", []string{"proceed"}},
	{"files", []string{"proceed"}},
	{"mode", []string{"proceed"}},
	{"related_invariants", []string{"proceed"}},
	{"prospective_surfaces", []string{"proceed"}},
	{"test_edits", []string{"proceed"}},
	{"human_question", []string{"escalate"}},
	{"recommendation", []string{"escalate"}},
	{"options", []string{"escalate"}},
	{"claims", []string{"proceed", "escalate"}},
}

// architectureFieldsCarried reports, by JSON field name, which of the fields in
// architectureDecisionFields d carries. An empty value is the field left out,
// since the contract's own shape lists every key.
func architectureFieldsCarried(d architectureDecision) map[string]bool {
	return map[string]bool{
		"message":              strings.TrimSpace(d.Message) != "",
		"summary":              strings.TrimSpace(d.Summary) != "",
		"plan":                 strings.TrimSpace(d.Plan) != "",
		"steps":                len(d.Steps) > 0,
		"consequences":         strings.TrimSpace(d.Consequences) != "",
		"files":                len(d.Files) > 0,
		"mode":                 d.Mode != "",
		"related_invariants":   len(d.Invariants) > 0,
		"prospective_surfaces": len(d.ProspectiveSurfaces) > 0,
		"test_edits":           len(d.TestEdits) > 0,
		"human_question":       strings.TrimSpace(d.HumanQuestion) != "",
		"recommendation":       strings.TrimSpace(d.Recommendation) != "",
		"options":              len(d.Options) > 0,
		"claims":               len(d.Claims) > 0,
	}
}

// strictDecisionOnlyFields refuses a field architectureDecisionFields reserves
// for other decisions when d carries it. A body carrying both states two
// decisions, and which one it meant is not the transport's to pick.
func strictDecisionOnlyFields(d architectureDecision) error {
	carried := architectureFieldsCarried(d)
	for _, f := range architectureDecisionFields {
		if !carried[f.field] {
			continue
		}
		allowed := false
		for _, decision := range f.decisions {
			allowed = allowed || decision == d.Decision
		}
		if !allowed {
			return fmt.Errorf("%s carries %s, which the contract reserves for %s", d.Decision, f.field, strings.Join(f.decisions, " or "))
		}
	}
	// declared_effects bind occurrences in a proceed plan's steps and
	// consequences, so only a proceed decision has anything for them to name.
	if len(d.DeclaredEffects) > 0 && d.Decision != "proceed" {
		return fmt.Errorf("%s carries declared_effects, which the contract reserves for proceed", d.Decision)
	}
	return nil
}

// strictNonBlankList requires a list the contract names for decision to carry
// at least one entry and no blank one.
func strictNonBlankList(decision, field string, list []string) error {
	if len(list) == 0 {
		return fmt.Errorf("%s carries no %s", decision, field)
	}
	for i, v := range list {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%s entry %d of %s is blank", decision, i+1, field)
		}
	}
	return nil
}

// strictReviewContract applies the written review contract to findings exactly
// as the reviewer wrote them. The class rule is admitFindings, the one the
// workflow enforces where a verdict acquires standing.
func strictReviewContract(d reviewDecision) error {
	v := roles.ReviewVerdict{Decision: roles.Decision(d.Decision), Summary: d.Summary, Instructions: d.Instructions, Findings: d.Findings}
	if !v.Decision.Valid() {
		return fmt.Errorf("review decision must be accept, revise, or escalate, got %q", d.Decision)
	}
	if strings.TrimSpace(v.Summary) == "" {
		return errors.New("review returned no summary")
	}
	ids := map[string]bool{}
	for i, f := range v.Findings {
		if strings.TrimSpace(f.ID) == "" {
			return fmt.Errorf("finding %d carries no id", i+1)
		}
		if ids[f.ID] {
			return fmt.Errorf("finding id %q appears twice", f.ID)
		}
		ids[f.ID] = true
		if !f.Severity.Valid() {
			return fmt.Errorf("finding %s has severity %q, which is not blocking, major, or minor", f.ID, f.Severity)
		}
		if strings.TrimSpace(f.Claim) == "" || strings.TrimSpace(f.Reason) == "" {
			return fmt.Errorf("finding %s must state a claim and a reason", f.ID)
		}
		if strings.TrimSpace(f.Correction) == "" && strings.TrimSpace(f.ProofGap) == "" {
			return fmt.Errorf("finding %s names neither a correction nor a proof gap", f.ID)
		}
		switch f.Class {
		case roles.CodeFinding, roles.ScopeFinding:
			if strings.TrimSpace(f.Reference) == "" {
				return fmt.Errorf("%s finding %s names no reference a change could discharge", f.Class, f.ID)
			}
			if strings.TrimSpace(f.Correction) == "" {
				return fmt.Errorf("%s finding %s names no correction", f.Class, f.ID)
			}
		case roles.EvidenceFinding:
			if strings.TrimSpace(f.ProofGap) == "" {
				return fmt.Errorf("evidence finding %s names no proof_gap", f.ID)
			}
		}
		if f.Severity == roles.Blocking && strings.TrimSpace(f.Reference) == "" {
			return fmt.Errorf("blocking finding %s points at nothing a worker could open", f.ID)
		}
	}
	if err := admitFindings(v); err != nil {
		return err
	}
	if (v.Decision == roles.Revise || v.Decision == roles.Escalate) && strings.TrimSpace(v.Instructions) == "" {
		return fmt.Errorf("review %s carries no instructions", v.Decision)
	}
	if v.Decision == roles.Accept && len(v.Blocking()) != 0 {
		return fmt.Errorf("review accepted while recording %d blocking finding(s)", len(v.Blocking()))
	}
	return nil
}

func (e *Engine) resolveArchitecture(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID, task, prompt string) (architectureDecision, error) {
	return e.resolveArchitectureIn(ctx, sc, start, taskID, task, prompt, e.Repo.Root)
}

// resolveArchitectureForRevision is resolveArchitecture for a plan that already exists and needs
// revising: the review-escalation paths. It refuses when the plan was supplied,
// because the architect revising a supplied bound would put two authors under
// the one label the receipt carries.
func (e *Engine) resolveArchitectureForRevision(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID, task, prompt, why string) (architectureDecision, error) {
	if _, ok := e.suppliedPlan(taskID); ok {
		return architectureDecision{}, errSuppliedPlanCannotBeRevised(why)
	}
	return e.resolveArchitecture(ctx, sc, start, taskID, task, prompt)
}

// refusedProposal is the DF-48 pre-routing proposal guard: the refused
// operative attempt, the production_scope refusal recorded against it, and
// that refusal's cause.
type refusedProposal struct {
	attempt planAttempt
	refusal planAttemptRefusal
	cause   error
}

// guardProposal is the pre-routing proposal guard, called immediately before
// an architect's decision is routed. With no guard held it admits every
// decision unchanged. With one held it derives d's canonical PlanAttemptID
// under the refused attempt's task, objective, world, plan source and plan
// digest -- pure, nothing is written -- and refuses d as reproposed when that
// is the refused attempt, so no attempt is begun, no preflight or grant is
// derived and nothing is recorded under it.
func (e *Engine) guardProposal(taskID string, d architectureDecision) error {
	e.mu.Lock()
	var g *refusedProposal
	if t := e.attempts[taskID]; t != nil {
		g = t.proposalGuard
	}
	e.mu.Unlock()
	if g == nil {
		return nil
	}
	a := g.attempt
	id, err := planAttemptID(a.TaskID, a.objective, a.World, a.PlanSource, a.PlanDigest, d)
	if err != nil {
		return err
	}
	if id != g.refusal.PlanAttemptID {
		return nil
	}
	return &PlanAdmissionRefused{planAttemptRefusal: g.refusal, cause: g.cause, reproposed: true}
}

// resolveSuppliedPlan routes a supplied plan through the same authority
// boundary an architect's plan crosses in resolveArchitectureIn's "proceed"
// branch, with the same router and the same recorded routing.
//
// The branches that re-prompt the architect there fail closed here. A bounded
// knowledge gap is closed by asking the architect to investigate; a human
// answer is folded into the plan by asking the architect to re-plan under it.
// Neither is available for a plan nobody in the run authored, and doing either
// with the architect would make the supplied bound a revised one. The one
// human path kept is the answer that authorises the plan AS SUPPLIED: the run
// asks, and proceeds only if the answer covers this exact plan.
func (e *Engine) resolveSuppliedPlan(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID, task string, supplied SuppliedPlan) (_ architectureDecision, err error) {
	// A refusal of its attempt is recorded once against it, by the one
	// recorder; every other way this admission ends is returned as it is.
	defer func() { err = e.closePlanAdmission(ctx, taskID, err) }()
	d := supplied.decision
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
		"the plan was supplied with the task (sha256 "+supplied.Digest+"); the architect is not consulted for it, and it is routed as any plan is", nil))
	// The bound is named before routing can terminate this run, by routePlan's
	// first act (beginPlanAttempt).
	routing, scoped, action, err := e.routePlan(ctx, sc, start, taskID, task, d)
	if err != nil {
		return architectureDecision{}, err
	}
	e.setRouting(taskID, roles.PolicyFor(routing.Blast, routing.Gate), scoped, d.Claims, d.Files)
	// The same P9 sequence the architect's proceed route runs (DF-30, ruling
	// 177): a prior coverage gap of this task is re-evaluated as the same
	// identity from this routing's facts before absence projection, and one
	// still open outranks a grant.
	routing, _ = e.registerRouting(taskID, strings.TrimSpace(e.governedBase(taskID)), routing, action, scoped, d, true)
	// The human's answer is about the consequence, never about coverage: a
	// supplied plan naming a file the graph never examined is refused after
	// the answer exactly as it would be refused before a gate existed. The one
	// post-authorization continuation decides it, from the refreshed action.
	unexaminedAfterAnswer := func() error {
		gap, _, _, err := e.afterHumanAuthorization(ctx, sc, start, taskID, task, routing, action, scoped, d)
		if err != nil {
			return err
		}
		if gap.ClosesGap() {
			return refusePlanAdmission(refusalSuppliedPlan, nil, errSuppliedPlanCannotBeRevised("a bounded knowledge gap must be closed first: "+gap.Condition))
		}
		return nil
	}
	switch {
	case routing.Route == RouteCannotEstablish:
		return architectureDecision{}, fmt.Errorf("cannot establish authority for this plan: %s", routing.Condition)
	case routing.ClosesGap():
		return architectureDecision{}, refusePlanAdmission(refusalSuppliedPlan, nil, errSuppliedPlanCannotBeRevised("a bounded knowledge gap must be closed first: "+routing.Condition))
	case routing.RequiresHuman():
		authorized, asked := e.applyAnsweredCondition(taskID, routing.Condition, d.Files...)
		if err := e.historyUnavailable(taskID); err != nil {
			return architectureDecision{}, err
		}
		if asked {
			if !authorized {
				return architectureDecision{}, refusePlanAdmission(refusalAuthorityDeclined, nil, fmt.Errorf("the human declined this architectural change and the plan still requires it: %s", routing.Condition))
			}
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
				"proceeding on the human's earlier authorization for: "+routing.Condition, nil))
			if err := unexaminedAfterAnswer(); err != nil {
				return architectureDecision{}, err
			}
			return d, nil
		}
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status, escalationCondition(routing), nil))
		if _, err := e.awaitHuman(ctx, sc, start, taskID, d, routing.Condition, routing.Gap); err != nil {
			return architectureDecision{}, err
		}
		// The answer is read back through the same record an architect's
		// re-plan would consult, so what authorises the run is the recorded
		// resolution and not the option string the prompt returned.
		authorized, _ = e.applyAnsweredCondition(taskID, routing.Condition, d.Files...)
		if err := e.historyUnavailable(taskID); err != nil {
			return architectureDecision{}, err
		}
		if !authorized {
			return architectureDecision{}, refusePlanAdmission(refusalSuppliedPlan, nil, errSuppliedPlanCannotBeRevised("the human's answer did not authorise the plan as supplied: "+routing.Condition))
		}
		if err := unexaminedAfterAnswer(); err != nil {
			return architectureDecision{}, err
		}
		return d, nil
	}
	return d, nil
}

// resolveArchitectureIn is resolveArchitecture with an explicit working
// directory, so the observation lane can run the architect somewhere the
// governed checkout is not.
//
// It walks the configured architect roster, and ONLY A FAILURE TO OBTAIN AN
// ARCHITECT ANSWER advances it: a provider that proved it cannot serve now, one
// that could not be reached, one that timed out or exited non-zero, one that
// never produced parseable output inside its attempt budget. A bounded decision
// -- reply, proceed, escalate -- and every outcome that follows from one return
// from the entry that gave it. A ladder that advanced on a legitimate refusal
// would not be a fallback ladder; it would be shopping for a provider that says
// yes, and the plan it produced would carry an authority nobody granted.
func (e *Engine) resolveArchitectureIn(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID, task, prompt, workspace string) (architectureDecision, error) {
	roster := e.Config.ArchitectRoster()
	if len(roster) == 0 {
		return architectureDecision{}, errors.New("no architect is configured, so this turn cannot be asked of anyone")
	}
	rounds := &resolutionRounds{}
	// Every entry that failed to produce an architect answer, in the order
	// tried. Collected rather than reduced to a last error, because an exhausted
	// roster is a different condition from any one failure in it -- and because
	// the reset time a proven refusal carries is the evidence that lets the task
	// be preserved instead of declared failed.
	var attempted []roles.ArchitectAttemptFailure
	for position, cfg := range roster {
		architect, err := e.resolveRunner(RunnerSpec{
			Role: roles.Architect, Agent: cfg, Source: event.SourceArchitect, TaskID: taskID, governed: true,
		})
		if err != nil {
			// A RESOLVER REFUSAL IS NOT A PROVIDER THAT COULD NOT BE REACHED.
			//
			// It says that no adapter may serve this turn AS ASKED -- most often
			// that the exact objective/base/graph binding is not established,
			// which is a property of the question and not of the provider. Every
			// later entry would be refused for the identical reason, so advancing
			// would spend the whole roster and then report that nobody could be
			// reached while the real condition sat in the first entry's error.
			// Unbound must never look like bound, and it must not be allowed to
			// look like unavailable either.
			return architectureDecision{}, err
		}
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.RoleAssigned,
			fmt.Sprintf("%s takes the architect role", architect.Label),
			map[string]any{
				"role": roles.Architect, "provider": architect.Name,
				"roster_position": position + 1, "roster_size": len(roster),
			}))
		d, err := e.askArchitect(ctx, sc, start, taskID, task, prompt, workspace, architect, position, rounds)
		if err == nil {
			// WHO ANSWERED, recorded at the moment it did. Every later record
			// that names the deciding party -- the proposed plan, a
			// reconciliation, the decision authority -- reads this rather than
			// the configured first entry, so walking the roster cannot produce a
			// plan attributed to a party that did not write it.
			e.noteArchitectAnswered(taskID, architect.Name)
			return d, nil
		}
		var notObtained *architectNotObtained
		if !errors.As(err, &notObtained) {
			// A bounded decision's own outcome, or a refusal no other provider
			// may reinterpret. The turn ends here, on this entry's answer --
			// and a plan attempt it routed and REFUSED is refused on the record,
			// against that attempt. Only a refusal is recorded as
			// one; every other outcome is returned as the failure it is.
			err = e.closePlanAdmission(ctx, taskID, err)
			return architectureDecision{}, err
		}
		// A resolution round may have rewritten the question before this entry
		// failed. The next entry answers the question as it now stands, not the
		// one the task started with.
		prompt = notObtained.prompt
		attempted = append(attempted, roles.ArchitectAttemptFailure{Provider: architect.Name, Cause: notObtained.cause})
		if position+1 < len(roster) {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
				architect.Label+" could not be obtained for the architect turn; trying the next architect on the roster",
				map[string]string{"error": notObtained.cause.Error()}))
		}
	}
	// THE ROSTER IS EXHAUSTED: every entry was asked and NO ARCHITECT ANSWER WAS
	// OBTAINED from any of them. That is ONE condition however the entries
	// failed, and it is external execution state -- the task is preserved and
	// retried rather than declared failed.
	//
	// It does not matter here whether an entry published a proof of itself.
	// "Out of quota" and "returned nothing parseable for its whole attempt
	// budget" are the same finding at this point -- no architect was available --
	// and the first draft of this repair split them, advancing the roster past
	// unparseable output and then reporting the exhausted roster of it as the
	// architect failing to decide. One condition cannot be unobtainability
	// during the walk and a failed decision at the end of it.
	//
	// What the proof changes is the RECORD, not the terminal: a published reset
	// time is carried and an absent one is stated as UNKNOWN. That is
	// rosterBlock's decision, made where the durable record is written.
	//
	// A bounded decision never reaches this line. Every recognised reply,
	// proceed and escalation -- and every governance outcome that follows from
	// one, including a refusal by a party that was reached, a resolver refusal
	// and a caller stop -- returned above from the entry that produced it. That
	// is what keeps "no provider was available" and "the architect could not
	// decide" on different terminals, which is the whole point of the repair.
	return architectureDecision{}, &roles.ArchitectUnobtainable{Attempted: attempted}
}

// resolutionRounds bounds the WHOLE resolution of one architectural question,
// which the per-entry attempt budget does not.
//
// A round is a FRESH question: a human answer, a closed knowledge gap, or an
// escalation into a region Sensei certifies. The certified path needs no person,
// rebuilds the prompt by nesting the previous one inside
// certifiedResolutionPrompt, and comes straight back -- so without a ceiling an
// architect that keeps escalating loops, spending a provider turn and growing
// the prompt every round, until the context is cancelled.
//
// It is shared across the roster deliberately. Moving to the next entry is not a
// new question and must not hand the task a fresh budget of rounds.
//
// The limit is generous because a real run resolves in one or two rounds and the
// human-answered paths are already bounded by a person's patience. It exists to
// end a loop, not to ration ordinary work.
type resolutionRounds struct{ n int }

const maxResolutionRounds = 8

func (r *resolutionRounds) begin(reason string) error {
	r.n++
	if r.n > maxResolutionRounds {
		return fmt.Errorf(
			"the architect did not settle after %d resolution rounds; the last was %s. "+
				"Each round consumes a provider turn and nests the previous prompt, so this is stopped rather than left to run",
			maxResolutionRounds, reason)
	}
	return nil
}

func (r *resolutionRounds) count() int { return r.n }

// architectNotObtained marks the one thing the roster may advance past: no
// architect answer was obtained from this entry, so another entry may be asked
// the same question.
//
// A wrapper rather than a bool beside the error, so that every refusal inside
// askArchitect stays an ordinary returned error and keeps its meaning without
// being restated. Only the paths that end WITHOUT an answer are wrapped, which
// is what makes advancing the narrow case and refusing the default.
type architectNotObtained struct {
	cause error
	// prompt is the question as it stands, which a resolution round may have
	// rewritten before this entry failed.
	prompt string
}

func (a *architectNotObtained) Error() string { return a.cause.Error() }

func (a *architectNotObtained) Unwrap() error { return a.cause }

// ArchitectTurnUnobtainable reports whether a failed architect turn is one a
// roster may advance past: the question went out and no answer was obtained.
//
// Exported because the rule has two halves in two packages. A transport decides
// HOW a turn fails -- an exchange that ended unanswered, a consumer that replied
// refusing the request -- and this package decides what each failure means for
// the ladder. Exporting it lets a transport's own tests check the exact errors it
// produces against the exact predicate that will read them, rather than each
// side asserting its own idea of where the boundary is.
//
// It NAMES the condition that must never advance and treats everything else as a
// failure to obtain an answer, and that direction is deliberate. A provider that
// could not be reached, exhausted its quota, timed out or exited non-zero
// arrives in as many shapes as there are transports and process failures, so a
// closed list of those would report a real outage as the architect failing to
// decide -- the exact confusion this repairs. A refusal is the opposite: it is
// answered, typed and small, so it is the half that is enumerated.
//
// It does not speak for a resolver refusal or a caller stop. No turn was taken
// in the first case and the caller ended it in the second;
// resolveArchitectureIn and askArchitect refuse both before consulting this.
func ArchitectTurnUnobtainable(err error) bool {
	return err != nil && !errors.Is(err, roles.ErrArchitectRefusal)
}

// noteArchitectAnswered records which provider actually supplied this task's
// architecture answer.
//
// The last answer wins, because a revision supersedes the plan it revises and
// the party that decided is the one that decided LAST. It is kept on the engine
// rather than on architectureDecision so that no provider can state it: the
// decision struct is decoded from a model's own output, and an agent that could
// write this field could name a different party as the author of its plan.
func (e *Engine) noteArchitectAnswered(taskID, provider string) {
	if strings.TrimSpace(provider) == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.architects == nil {
		e.architects = map[string]string{}
	}
	e.architects[taskID] = provider
}

// architectAnswered is the provider that answered as the architect, or "".
func (e *Engine) architectAnswered(taskID string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.architects[taskID]
}

// architectLabel names the party a decision is attributed to.
//
// The RECORDED answer wins over the configured one. With a roster the configured
// first entry may not be the one that answered, and naming it then would
// attribute a plan to a party that did not write it -- which is the failure
// resolveRunner refuses for a delegated architect and which a fallback ladder
// must not reintroduce. A resumed task restores the recorded name from its own
// plan record, so the attribution survives a restart.
//
// The configured first entry is named only when NOTHING was recorded, which
// means no architect turn was taken in this task at all: the party the turn was
// addressed to is then the most that can honestly be said, and a decision
// authority for a task with no architect answer is decided elsewhere (a supplied
// plan and a human answer both have their own branch above).
func (e *Engine) architectLabel(taskID string) string {
	if name := e.architectAnswered(taskID); strings.TrimSpace(name) != "" {
		return config.DisplayName(name)
	}
	return config.DisplayName(e.Config.Architect.Name)
}

// architectRosterIdentity tells an entry the request was not addressed to who it
// is.
//
// The request is rendered before any entry is tried, so its stated identity is
// the one the turn was first addressed to. A provider told that it is a different
// party may answer as that party, and the party that answered is the one every
// record has to name.
//
// Appended rather than substituted, because a resolution round may already have
// rewritten the prompt and the text above is the question's history. Only an
// entry the roster walked PAST the first one receives it, so a turn that never
// falls back carries exactly the bytes it carries today.
func architectRosterIdentity(label string) string {
	return "\n\nYou are answering as " + label + ", taking the architect role for this turn. " +
		"Any identity stated above names the provider this request was first addressed to, " +
		"which could not be obtained. Answer as yourself."
}

// askArchitect takes one roster entry's turn at one architectural question.
//
// An error wrapped in architectNotObtained means no answer was obtained and the
// roster may advance. Every other error is this turn's outcome, and no other
// provider may be asked to reinterpret it.
func (e *Engine) askArchitect(ctx context.Context, sc *sensei.Client, start certifiedStart,
	taskID, task, prompt, workspace string, architect Resolved, position int, rounds *resolutionRounds,
) (architectureDecision, error) {
	var lastErr error
	newRound := rounds.begin
	// A resumed task's durable plan-admission refusals reach its architect's
	// first turn, bound to the attempts they refused. Evidence, never authority.
	if owed, restored := e.takeRestoredRefusals(taskID); owed != nil || len(restored) != 0 {
		prompt = restoredRefusalsPrompt(prompt, owed, restored)
	}
	// retryNote is what the second attempt says about the first, and it is set
	// by every path that fails an attempt. A timeout or a blank result is not a
	// malformed response: telling the architect its JSON was invalid when it
	// sent nothing sends it to repair output it never produced.
	var retryNote string
	for attempt := 1; attempt <= 2; attempt++ {
		p := prompt
		if attempt > 1 {
			p += retryNote
		}
		if position > 0 {
			p += architectRosterIdentity(architect.Label)
		}
		result, err := architect.Runner.Run(ctx, agent.Request{Role: roles.Architect, TaskID: taskID, Workspace: workspace, Prompt: p, Graph: e.graphFor(taskID)}, e.emitterFor(ctx))
		if err != nil {
			// A CALLER STOP IS NOT PERMISSION TO ASK SOMEBODY ELSE.
			//
			// Read off the PARENT context, not off the error: a provider that
			// timed out on its own bound reports the same value, and that is
			// real unobtainability. Ending this turn is what the caller asked
			// for; the question remains unanswered and is not handed on.
			if cerr := ctx.Err(); cerr != nil {
				return architectureDecision{}, fmt.Errorf("the architect turn was stopped by its caller: %w", cerr)
			}
			// THE PARTY THIS REACHED REPLIED, and its reply refused this exact
			// request. Nothing is owed an answer and nothing was decided, but
			// the question WAS put to a bound party and answered. Asking the
			// next entry would be asking a different provider for a different
			// answer to a question that already has one.
			if errors.Is(err, roles.ErrArchitectRefusal) {
				return architectureDecision{}, err
			}
			// A provider that PROVED it cannot serve now produced no answer, so
			// there is nothing to retry against: a second turn would meet the
			// same refusal, and telling it "no response was received" would
			// spend the retry budget on transport state. The roster advances
			// immediately instead, with this provider's own proof -- its reason
			// and the time it said it would serve again -- carried whole.
			if blocked := roleUnavailable(roles.Architect, architect.Name, err); blocked != nil {
				return architectureDecision{}, &architectNotObtained{cause: blocked, prompt: prompt}
			}
			lastErr = err
			retryNote = architectRetryNoAnswer
			continue
		}
		if strings.TrimSpace(result.Text) == "" {
			lastErr = errors.New("architect returned an empty response")
			retryNote = architectRetryNoAnswer
			continue
		}
		var d architectureDecision
		if err := decodeModelJSON(result.Text, &d); err != nil {
			lastErr = err
			retryNote = architectRetryMalformed
			continue
		}
		d.Decision = strings.ToLower(strings.TrimSpace(d.Decision))
		switch d.Decision {
		case "reply":
			// The human asked something rather than requesting a change. The
			// architect answers and the governed candidate pipeline never
			// starts: there is nothing to implement, admit, or verify.
			if strings.TrimSpace(d.Message) == "" {
				lastErr = errors.New("architect returned REPLY without a message")
				retryNote = architectRetryMalformed
				continue
			}
			return d, nil
		case "proceed":
			if strings.TrimSpace(d.Plan) == "" {
				lastErr = errors.New("architect returned PROCEED without a plan")
				retryNote = architectRetryMalformed
				continue
			}
			// Record the bound BEFORE routing, because routing is control flow
			// that can terminate this run: it escalates, the human defers, and
			// resolveArchitectureIn returns an error. Anything recorded after
			// this call does not exist for a deferred run.
			//
			// The first attempt at this fix recorded the plan in execute, after
			// resolveArchitecture RETURNS -- which a deferral never reaches. The
			// law is about control-flow boundaries, not about source order, and
			// I put it on the wrong side of one while fixing exactly that bug.
			// The record is made by routePlan's first act, beginPlanAttempt,
			// which names the bound by its canonical plan attempt identity.

			// The architect proposes; it does not decide whether the proposal
			// carries architectural authority. A confident model proceeding
			// through a region the graph cannot cover is the exact failure this
			// routing exists to catch, and it is invisible at the time because
			// the model sounds no different than usual.
			if err := e.guardProposal(taskID, d); err != nil {
				return architectureDecision{}, err
			}
			// Every typed refusal of THIS plan on the proceed route -- routePlan's,
			// and the two after a human authorization -- leaves this block for the
			// one continuation below; nothing else continues from a refusal.
			var refused error
			{
				routing, scoped, action, err := e.routePlan(ctx, sc, start, taskID, task, d)
				if err != nil {
					// A typed refusal of THIS plan returns to the architect once,
					// as bounded evidence; nothing else continues from here.
					refused = err
					goto admissionRefused
				}
				// How expensive this change is decides how adversarially it is
				// judged later, and whether it is routine at all. Recording both
				// here binds them to the moment the plan was authorised, rather
				// than to a preflight taken again further down the loop.
				e.setRouting(taskID, roles.PolicyFor(routing.Blast, routing.Gate), scoped, d.Claims, d.Files)
				e.applyPremiseResolutions(taskID, d.PremiseResolutions)
				// P9 FIRST. A gap this plan reports is registered -- or reopened --
				// in the task's one AuthorityResolution before any closure budget is
				// spent or any answered-condition history is read, and a settlement
				// already given about exactly this identity is consumed here. A gap
				// this modifying plan re-evaluated and no longer reports becomes
				// inactive, never settled.
				//
				// The ORDER is the DF-30 lifecycle (ruling 177): a prior coverage gap
				// of this task is re-evaluated, as the same identity, from this
				// routing's facts BEFORE absence projection may deactivate anything
				// -- see registerRouting.
				routing, resolution := e.registerRouting(taskID, strings.TrimSpace(e.governedBase(taskID)), routing, action, scoped, d, true)
				var receipt *premiseReceipt
				if routing.ClosesGap() {
					receipt = e.premiseReceiptFor(taskID, routing, routing.ClaimGap)
				}
				switch {
				case routing.Route == RouteCannotEstablish:
					return architectureDecision{}, fmt.Errorf("cannot establish authority for this plan: %s", routing.Condition)
				case routing.ClosesGap() && !resolution.Settled && e.spendClosure(taskID, receipt.ID):
					// Bounded epistemic work, not an owner for the decision.
					// Nothing is granted here: the round establishes what is
					// knowable and the router runs again over what the graph then
					// holds. If the gap did not close, the budget is spent and the
					// next pass falls through to the human branch below with the
					// condition intact.
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
						"bounded knowledge gap; closing it before governance runs again: "+routing.Condition, map[string]any{"gap": receipt.ID, "gap_identity": routing.Gap}))
					if err := newRound("a bounded knowledge gap"); err != nil {
						return architectureDecision{}, err
					}
					prompt = gapClosurePrompt(prompt, d, routing.Condition+"\n\n"+premiseReceiptNote(receipt.ID))
					attempt = 0
					continue
				case routing.ClosesGap():
					// The budget is spent and the router still reports the same
					// gap. What happens NEXT depends on who could close it, which is
					// disposeUnclosedGap's decision and not this switch's. A gap an
					// explicit answer already settled is not re-escalated: its
					// settlement is consumed below.
					if !resolution.Settled {
						e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
							"the knowledge gap did not close; escalating with it open: "+routing.Condition, nil))
						e.recordClosureQuestion(taskID, routing.Condition, d, start, architect.Label, rounds.count(), ctx)
					}
					var limited error
					if routing, limited = e.disposeUnclosedGap(taskID, start.Domain(), routing, action); limited != nil {
						e.reportKnowledgeLimit(ctx, taskID, routing, limited)
						return architectureDecision{}, limited
					}
					fallthrough
				case routing.RequiresHuman():
					// Authorizing does not change the graph, so the router will
					// reach this same condition on the next plan. Ask once per
					// condition per task and then honour the answer, or the human
					// is interrogated in a loop and the run never starts. A gap's
					// answer is P9's, keyed by identity; condition text is read
					// only for a question that carries none.
					authorized, asked := e.gapSettlement(taskID, routing)
					if !asked {
						authorized, asked = e.applyAnsweredCondition(taskID, routing.Condition, d.Files...)
					}
					if err := e.historyUnavailable(taskID); err != nil {
						return architectureDecision{}, err
					}
					if asked {
						if !authorized {
							return architectureDecision{}, refusePlanAdmission(refusalAuthorityDeclined, nil, fmt.Errorf(
								"the human declined this architectural change and the plan still requires it: %s", routing.Condition))
						}
						e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
							"proceeding on the human's earlier authorization for: "+routing.Condition, nil))
						// The answer was about the consequence. Files the graph
						// never examined are asked about now, and an open gap
						// takes the same closure round any coverage gap takes.
						// The same P9 sequence every routing site runs, over the
						// examination facts the answer's probes just refreshed: a
						// prior coverage gap is re-evaluated as the same identity
						// before another decision is taken about it, and the
						// reconciled routing alone decides whether the plan
						// continues.
						gap, probed, gapResolution, err := e.afterHumanAuthorization(ctx, sc, start, taskID, task, routing, action, scoped, d)
						if err != nil {
							// A typed refusal of THIS plan after the answer takes the
							// same bounded continuation a routePlan refusal takes:
							// returned to the architect once, parked on recurrence.
							// The revision is a new attempt, routed and asked anew.
							refused = err
							goto admissionRefused
						}
						if gap.ClosesGap() {
							receipt := e.premiseReceiptFor(taskID, gap, gap.ClaimGap)
							if gapResolution.Settled || !e.spendClosure(taskID, receipt.ID) {
								// The budget is spent and the gap the answer did not
								// cover is still open. The same human-owned boundary
								// every exhausted gap reaches: whether to proceed with
								// it open is the human's, asked once and honoured.
								if !gapResolution.Settled {
									e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
										"the knowledge gap did not close; escalating with it open: "+gap.Condition, nil))
									e.recordClosureQuestion(taskID, gap.Condition, d, start, architect.Label, rounds.count(), ctx)
								}
								// The one typed disposal of an exhausted gap, as on the
								// proceed and escalate routes: never a manual conversion.
								stillOpen, limited := e.disposeExhaustedGap(taskID, start.Domain(), gap, probed)
								if limited != nil {
									e.reportKnowledgeLimit(ctx, taskID, stillOpen, limited)
									return architectureDecision{}, limited
								}
								authorized, asked := e.gapSettlement(taskID, stillOpen)
								if !asked {
									authorized, asked = e.applyAnsweredCondition(taskID, stillOpen.Condition, d.Files...)
								}
								if err := e.historyUnavailable(taskID); err != nil {
									return architectureDecision{}, err
								}
								if asked {
									if !authorized {
										return architectureDecision{}, refusePlanAdmission(refusalAuthorityDeclined, nil, fmt.Errorf(
											"the human declined to proceed with the gap open and the plan still requires it: %s", stillOpen.Condition))
									}
									e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
										"proceeding on the human's earlier authorization for: "+stillOpen.Condition, nil))
									// afterHumanAuthorization returned this gap before
									// admitting the test edits: they are admitted here,
									// before the plan can reach a worker, and a refusal
									// takes the same bounded continuation.
									if err := e.admitPlan(taskID, d, action); err != nil {
										refused = err
										goto admissionRefused
									}
									return d, nil
								}
								e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status, escalationCondition(stillOpen), nil))
								choice, err := e.awaitHuman(ctx, sc, start, taskID, d, stillOpen.Condition, stillOpen.Gap)
								if err != nil {
									return architectureDecision{}, err
								}
								if err := newRound("a human authority answer"); err != nil {
									return architectureDecision{}, err
								}
								prompt = humanResolutionPrompt(prompt, d, choice)
								attempt = 0
								continue
							}
							e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
								"authorised, and a bounded knowledge gap the answer did not cover remains; closing it before governance runs again: "+gap.Condition, map[string]any{"gap": receipt.ID, "gap_identity": gap.Gap}))
							if err := newRound("a bounded knowledge gap"); err != nil {
								return architectureDecision{}, err
							}
							prompt = gapClosurePrompt(prompt, d, gap.Condition+"\n\n"+premiseReceiptNote(receipt.ID))
							attempt = 0
							continue
						}
						return d, nil
					}
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status, escalationCondition(routing), nil))
					choice, err := e.awaitHuman(ctx, sc, start, taskID, d, routing.Condition, routing.Gap)
					if err != nil {
						return architectureDecision{}, err
					}
					if err := newRound("a human authority answer"); err != nil {
						return architectureDecision{}, err
					}
					prompt = humanResolutionPrompt(prompt, d, choice)
					attempt = 0
					continue
				}
				// No status line here: the caller renders this decision, either as a
				// plan awaiting approval or as a revised plan during review. Emitting
				// the summary as well printed it twice.
				return d, nil
			}
		admissionRefused:
			// The one proceed-route continuation: the typed refusal returns to the
			// architect once, as bounded evidence, and parks on recurrence. A
			// revision is a new attempt, routed and asked anew; an authorization
			// given for this attempt does not carry to it.
			err := refused
			refusal, err := e.continueAfterAdmissionRefusal(ctx, taskID, err)
			if err != nil {
				return architectureDecision{}, err
			}
			if err := newRound("a plan-admission refusal"); err != nil {
				return architectureDecision{}, err
			}
			prompt = planAdmissionRefusalPrompt(prompt, d, refusal)
			attempt = 0
			continue
		case "escalate":
			// A model asking to escalate is asking for more investigation. It
			// does not by itself create a human interruption: if Sensei can
			// certify the region, the certification is handed back and the
			// architect decides architecturally. A nervous model must not be
			// able to manufacture Level-3 events, for the same reason a
			// confident one must not be able to skip them.
			if err := e.guardProposal(taskID, d); err != nil {
				return architectureDecision{}, err
			}
			routing, scoped, action, err := e.routePlan(ctx, sc, start, taskID, task, d)
			if err != nil {
				// A typed refusal of THIS plan returns to the architect once,
				// as bounded evidence; nothing else continues from here.
				refusal, err := e.continueAfterAdmissionRefusal(ctx, taskID, err)
				if err != nil {
					return architectureDecision{}, err
				}
				if err := newRound("a plan-admission refusal"); err != nil {
					return architectureDecision{}, err
				}
				prompt = planAdmissionRefusalPrompt(prompt, d, refusal)
				attempt = 0
				continue
			}
			e.setRouting(taskID, roles.PolicyFor(routing.Blast, routing.Gate), scoped, d.Claims, d.Files)
			e.applyPremiseResolutions(taskID, d.PremiseResolutions)
			// P9 FIRST, at the same point as the proceed route: a gap this
			// escalation itself reaches is registered, or its settlement
			// consumed, before closure budget or condition text is read. A
			// prior coverage gap is re-evaluated from these facts as the same
			// identity; an escalation projects no absence.
			routing, resolution := e.registerRouting(taskID, strings.TrimSpace(e.governedBase(taskID)), routing, action, scoped, d, false)
			if routing.Granted() {
				// THE CERTIFICATION ANSWERS THE PLAN IT WAS ASKED ABOUT, NOT THE
				// TASK'S GAP. A differently shaped plan -- an inspect plan, a
				// narrower file list, a premise left out -- can be certifiable
				// while the gap the proceed route identified is still open, and
				// reading the certification as settling it made two deciders
				// answer one question oppositely (task-1790513596091085059).
				// While an identity is open for this task and world, the gap's
				// own question stands; with none open the shortcut is unchanged.
				if open, ok := e.openGap(taskID, strings.TrimSpace(e.governedBase(taskID))); ok {
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
						"architect asked to escalate while a bounded knowledge gap is open for this task; certifying a "+
							"differently shaped plan does not settle it, so the gap's own question stands: "+open.Routing.Condition,
						map[string]any{"gap_identity": open.Gap}))
					routing, resolution = open.Routing, open
				} else {
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
						"architect asked to escalate; Sensei certifies this region, so it is resolved architecturally", nil))
					if err := newRound("an escalation into a region Sensei certifies"); err != nil {
						return architectureDecision{}, err
					}
					prompt = certifiedResolutionPrompt(prompt, d)
					attempt = 0
					continue
				}
			}
			if routing.Route == RouteCannotEstablish {
				return architectureDecision{}, fmt.Errorf("cannot establish authority for this question: %s", routing.Condition)
			}
			if routing.ClosesGap() {
				receipt := e.premiseReceiptFor(taskID, routing, routing.ClaimGap)
				if !resolution.Settled && e.spendClosure(taskID, receipt.ID) {
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
						"the architect asked to escalate a bounded knowledge gap; closing it instead: "+routing.Condition, map[string]any{"gap": receipt.ID, "gap_identity": routing.Gap}))
					if err := newRound("a bounded knowledge gap"); err != nil {
						return architectureDecision{}, err
					}
					prompt = gapClosurePrompt(prompt, d, routing.Condition+"\n\n"+premiseReceiptNote(receipt.ID))
					attempt = 0
					continue
				}
				if !resolution.Settled {
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
						"the knowledge gap did not close; escalating with it open: "+routing.Condition, nil))
					e.recordClosureQuestion(taskID, routing.Condition, d, start, architect.Label, rounds.count(), ctx)
				}
				var limited error
				if routing, limited = e.disposeUnclosedGap(taskID, start.Domain(), routing, action); limited != nil {
					e.reportKnowledgeLimit(ctx, taskID, routing, limited)
					return architectureDecision{}, limited
				}
			}
			authorized, asked := e.gapSettlement(taskID, routing)
			if !asked {
				authorized, asked = e.applyAnsweredCondition(taskID, routing.Condition, d.Files...)
			}
			if err := e.historyUnavailable(taskID); err != nil {
				return architectureDecision{}, err
			}
			if asked {
				if !authorized {
					return architectureDecision{}, refusePlanAdmission(refusalAuthorityDeclined, nil, fmt.Errorf(
						"the human declined this and the architect returned to it: %s", routing.Condition))
				}
				if err := newRound("an answer the human had already given"); err != nil {
					return architectureDecision{}, err
				}
				prompt = certifiedResolutionPrompt(prompt, d)
				attempt = 0
				continue
			}
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status, escalationCondition(routing), nil))
			choice, err := e.awaitHuman(ctx, sc, start, taskID, d, routing.Condition, routing.Gap)
			if err != nil {
				return architectureDecision{}, err
			}
			if err := newRound("a human authority answer"); err != nil {
				return architectureDecision{}, err
			}
			prompt = humanResolutionPrompt(prompt, d, choice)
			attempt = 0 // the human answer establishes a new architectural question.
			continue
		default:
			lastErr = fmt.Errorf("architect decision must be reply, proceed, or escalate, got %q", d.Decision)
			retryNote = architectRetryMalformed
		}
	}
	if lastErr == nil {
		// Defensive: every failing path above states a reason, and a cause that
		// cannot be named is not evidence the next entry may act on.
		lastErr = errors.New("the architect turn ended without an answer and without a stated reason")
	}
	return architectureDecision{}, &architectNotObtained{cause: lastErr, prompt: prompt}
}

// The two things a failed architect attempt can have been. They are kept apart
// because they ask for different corrections: one asks the architect to answer,
// the other to fix what it answered.
const (
	architectRetryNoAnswer  = "\n\nNo response was received for the previous attempt, so nothing you produced was rejected. Answer the request above, returning ONLY the required JSON object."
	architectRetryMalformed = "\n\nYour previous response was not valid bounded JSON. Return ONLY the required JSON object."
)

// resolveReview runs one independent review of an exact candidate revision.
//
// Three things make it a review rather than a second opinion. The reviewer is
// not the provider that wrote the candidate, and cannot be. Its provider session
// inherits nothing, so it has not read the case for the work before judging it.
// And its verdict is bound to the revision it actually read, so a later edit
// invalidates it instead of silently carrying it forward.
//
// A provider that cannot produce a bounded verdict costs a fallback, not a
// person's attention: being out of quota is not an architectural finding.
// resolveReview returns one review with its standing attached.
//
// The standing is which field of ReviewResult is set, not a bool beside the
// verdict. The bool version of this signature lasted one slice: both call sites
// wrote `_ = advisory` and the ordinary acceptance path stayed reachable for a
// review that had established nothing. See reviewresult.go.
func (e *Engine) resolveReview(ctx context.Context, taskID string, assignment roles.Assignment, packet roles.IndependentReviewPacket, implementer string) (ReviewResult, error) {
	binding := packet.Provenance.Binding()
	attempt := e.nextReviewAttempt(taskID)
	var lastErr error
	// Every provider that failed the independent-review leg for THIS candidate,
	// in the order tried. Collected rather than reduced to a last error, because
	// the exhausted chain is a different condition from any one failure in it,
	// and because an implementer selection must be able to exclude these names.
	var attempted []roles.ReviewAttemptFailure
	for current, ok := assignment, true; ok; current, ok = current.Fallback(current.Provider) {
		cfg, found := e.reviewAgent(current.Provider)
		if !found {
			lastErr = fmt.Errorf("no configured reviewer named %q", current.Provider)
			continue
		}
		e.noteReviewerAssigned(taskID, cfg.Name)
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.RoleAssigned,
			fmt.Sprintf("%s takes the reviewer role in a session that inherits nothing", config.DisplayName(cfg.Name)),
			map[string]any{
				"role": roles.Reviewer, "provider": cfg.Name, "session": roles.Fresh,
				"excluded": implementer, "candidate": packet.Provenance.CandidateDigest, "review_attempt": attempt,
			}))
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceReviewer, event.ReviewStarted,
			"independent review of candidate "+shortDigest(packet.Provenance.CandidateDigest),
			map[string]any{"candidate": packet.Provenance.CandidateDigest, "review_attempt": attempt}))

		result, err := e.askReviewer(ctx, taskID, cfg, packet, binding, implementer)
		if err == nil {
			e.reportReview(ctx, taskID, result.Verdict())
			if result.Advisory() {
				e.reportAdvisory(ctx, taskID, result.Verdict())
			}
			return result, nil
		}
		lastErr = err
		attempted = append(attempted, roles.ReviewAttemptFailure{Provider: cfg.Name, Cause: err})
		if errors.Is(err, errReviewRefused) {
			// The verdict was structurally inadmissible -- self-review, or a
			// review of another revision. Another provider would not fix that,
			// and retrying would only produce it again.
			return ReviewResult{}, err
		}
		if errors.Is(err, roles.ErrReviewUnanswered) {
			// A published request that got no answer is not a provider that
			// failed to produce a review: it is a review still owed on this exact
			// candidate. Trying the next reviewer would silently change who judges
			// it (sensei_code.ghbridge.an_unavailable_bridge_refuses_rather_than_substituting),
			// so the candidate waits for this review instead.
			return ReviewResult{}, err
		}
		if errors.Is(err, roles.ErrReviewUnrecordable) {
			// A request reached the conversation and no durable obligation
			// names it. Another provider would publish a SECOND request beside
			// the orphaned one, and nothing local would name either. The storage
			// fault is what needs repairing, not the reviewer.
			return ReviewResult{}, err
		}
		if errors.Is(err, roles.ErrReviewObservationFault) {
			// The assigned reviewer transport PRODUCED reviewer-origin evidence.
			// It is unusable, which is a different fact from being unreachable:
			// counting this provider toward ReviewUnobtainable would end the run
			// saying no reviewer could be reached while their reply sits in the
			// conversation, and asking reviewer B because A replied badly would
			// silently change who judges the work.
			return ReviewResult{}, err
		}
		if errors.Is(err, roles.ErrReviewLifecycleFault) {
			// The task's own lifecycle records cannot be acted on -- they
			// disagree, or one is unreadable. Asking another reviewer would add
			// a third record to a task that already has two too many, or read
			// the same malformed file again, and reporting it as provider
			// unavailability would claim reviewers could not be reached when our
			// own record is what is broken.
			return ReviewResult{}, err
		}
		// A CALLER STOP IS NOT PERMISSION TO ASK SOMEBODY ELSE.
		//
		// Read off the PARENT context, not off the error: a provider that timed
		// out on its own reports the same context value, and that is real
		// reviewer unavailability. Ending observation of a review is what the
		// caller asked for; the review remains owed and the obligation stands.
		if cerr := ctx.Err(); cerr != nil {
			return ReviewResult{}, fmt.Errorf("the review was stopped by its caller: %w", cerr)
		}

		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
			config.DisplayName(cfg.Name)+" could not produce a bounded review; trying the next independent reviewer",
			map[string]string{"error": err.Error()}))
	}
	// THE CHAIN IS EXHAUSTED, AND THAT IS TRANSPORT STATE.
	//
	// Every authorized reviewer was tried and none could be reached. No review
	// was published, so nothing is owed an answer; no review was produced, so
	// nothing judged the candidate. Returning a bare error here reported this as
	// the IMPLEMENTER failing to converge, which sent the candidate down the
	// handoff ladder -- and handed it to the very participant that had just
	// failed to review it.
	//
	// Naming the condition is the whole repair: the caller can now preserve the
	// candidate and wait, instead of inferring implementation failure from a
	// provider's exit status.
	if len(attempted) > 0 {
		return ReviewResult{}, &roles.ReviewUnobtainable{Binding: binding, Attempt: attempt, Attempted: attempted}
	}
	return ReviewResult{}, fmt.Errorf("no independent reviewer produced a bounded decision: %w", lastErr)
}

// isReviewLifecycleFault reports a condition that no fallback ladder may
// reinterpret: not a reviewer who failed, not an implementer who failed.
//
// Defence in depth, deliberately duplicated with resolveReview's own guards. A
// future review transport can return a lifecycle error without passing the
// exact reviewer-selection path, and the outer loop is where the damage would
// be worst -- a handoff sends the unchanged candidate to somebody who cannot
// repair local authority state either.
//
// The context is checked as well as the error, because a provider may wrap a
// cancellation in a way that loses its identity.
func isReviewLifecycleFault(ctx context.Context, err error) bool {
	// The PARENT context only. A provider's own deadline expiring is genuine
	// reviewer unavailability -- #180's BLOCKED_EXTERNAL -- and matching
	// context.DeadlineExceeded on the error would swallow that whole condition
	// because a timed-out provider reports exactly the same value.
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	return errors.Is(err, roles.ErrReviewUnrecordable) ||
		errors.Is(err, roles.ErrReviewLifecycleFault)
}

// errReviewRefused marks a verdict the workflow will not accept from any
// provider, as opposed to one this provider simply failed to produce.
var errReviewRefused = errors.New("review refused")

func (e *Engine) askReviewer(ctx context.Context, taskID string, cfg config.Agent, packet roles.IndependentReviewPacket, binding roles.Binding, implementer string) (ReviewResult, error) {
	reviewer, err := e.resolveRunner(RunnerSpec{
		Role: roles.Reviewer, Agent: cfg, Source: event.SourceReviewer, TaskID: taskID,
	})
	if err != nil {
		return ReviewResult{}, err
	}
	prompt := reviewPrompt(packet)
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		p := prompt
		if attempt > 1 {
			p += "\n\nReturn ONLY the required JSON object."
		}
		result, err := reviewer.Runner.Run(ctx, agent.Request{
			Role: roles.Reviewer, TaskID: taskID, Workspace: e.Repo.Root, Prompt: p,
			Session: roles.Fresh, Graph: e.graphFor(taskID), Binding: binding,
		}, e.emitterFor(ctx))
		if err != nil {
			return ReviewResult{}, err
		}
		var d reviewDecision
		if err := decodeModelJSON(result.Text, &d); err != nil {
			lastErr = err
			continue
		}
		verdict := roles.ReviewVerdict{
			Provenance: roles.Provenance{
				TaskID: taskID, Role: roles.Reviewer, Provider: reviewer.Name,
				SessionID: e.SessionID, SessionMode: result.Session,
				BaseSHA: binding.BaseSHA, CandidateDigest: binding.CandidateDigest,
				CandidateTree:    binding.CandidateTree,
				GraphBuildCommit: packet.Provenance.GraphBuildCommit,
				At:               time.Now().UTC(),
			},
			Decision:     roles.Decision(strings.ToLower(strings.TrimSpace(d.Decision))),
			Summary:      strings.TrimSpace(d.Summary),
			Instructions: d.Instructions,
			Findings:     numberFindings(d.Findings),
		}
		// A turn this project did not open cannot be certified as isolated, so
		// it takes the advisory path -- every other rule, none of the standing.
		// The branch reads the mode the RUNNER reported, not one the reviewer
		// asked for: a party that could report its own isolation would be
		// answering the question it is being asked.
		if result.Session == roles.Unverified {
			advisory := roles.NewAdvisory(verdict)
			if err := advisory.Validate(binding, implementer); err != nil {
				if advisoryIsInadmissible(verdict, binding, implementer) {
					return ReviewResult{}, fmt.Errorf("%w: %v", errReviewRefused, err)
				}
				lastErr = err
				continue
			}
			// The class boundary is asked first, so a refused verdict never
			// reaches the override lookup and is never reported as an override
			// that "does not cover" it.
			if refused := advisoryReview(advisory).Refused(); refused != nil {
				return ReviewResult{}, fmt.Errorf("%w: %v", errReviewRefused, refused)
			}
			// Advisory unless a recorded human override covers this exact review.
			standing := e.attestedOrAdvisory(ctx, taskID, advisory, result.ReviewDigest)
			if refused := standing.Refused(); refused != nil {
				return ReviewResult{}, fmt.Errorf("%w: %v", errReviewRefused, refused)
			}
			return standing, nil
		}
		if err := verdict.Validate(binding, implementer); err != nil {
			if reviewIsInadmissible(verdict, binding, implementer) {
				return ReviewResult{}, fmt.Errorf("%w: %v", errReviewRefused, err)
			}
			lastErr = err
			continue
		}
		// A classless finding is a verdict this workflow will not give
		// standing to from any provider: it is refused, never installed as
		// repair state and never assigned a class here.
		standing, err := independentReview(verdict)
		if err != nil {
			return ReviewResult{}, fmt.Errorf("%w: %v", errReviewRefused, err)
		}
		return standing, nil
	}
	return ReviewResult{}, lastErr
}

// advisoryIsInadmissible separates a verdict no party may give from one this
// party merely got wrong. It is reviewIsInadmissible without the independence
// clause, which is the one thing an advisory verdict is not being asked for.
func advisoryIsInadmissible(v roles.ReviewVerdict, b roles.Binding, implementer string) bool {
	if b.Mismatch(v.Provenance) != "" {
		return true
	}
	return implementer != "" && strings.EqualFold(implementer, v.Provenance.Provider)
}

// noteAdvisoryObligation records an adversarial-review obligation that an
// advisory verdict left standing.
func (e *Engine) noteAdvisoryObligation(taskID, detail string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.advisoryObligations == nil {
		e.advisoryObligations = make(map[string][]string)
	}
	for _, have := range e.advisoryObligations[taskID] {
		if have == detail {
			return
		}
	}
	e.advisoryObligations[taskID] = append(e.advisoryObligations[taskID], detail)
}

// AdvisoryObligations is what this task still owes an independent reviewer.
// Empty means nothing advisory happened, never that an obligation was met.
func (e *Engine) AdvisoryObligations(taskID string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.advisoryObligations[taskID]...)
}

// reportAdvisory records what an advisory review is worth, in the record, at
// the moment it happens.
//
// Written here rather than left to a reader of the transcript, because the
// thing that must not happen is an advisory ACCEPT being counted later as an
// independent one. The obligation it does not discharge is named in the same
// breath as the verdict that did not discharge it.
func (e *Engine) reportAdvisory(ctx context.Context, taskID string, v roles.ReviewVerdict) {
	advisory := roles.NewAdvisory(v)
	policy := e.policyFor(taskID)
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceReviewer, event.Status,
		advisory.Describe(), map[string]any{
			"review_kind":                  "advisory",
			"independent_review":           false,
			"decision":                     string(v.Decision),
			"provider":                     v.Provenance.Provider,
			"session_mode":                 string(v.Provenance.SessionMode),
			"candidate":                    v.Provenance.CandidateDigest,
			"adversarial_obligation_unmet": policy.CrossProviderReview,
			"obligation_reason":            policy.Reason,
		}))
}

// obligationLeftOpen records the adversarial-review obligation an advisory
// verdict could not discharge, at the point the gate actually refuses.
//
// Recorded HERE and not on every advisory verdict, because the obligation is
// about a transition rather than about an opinion. An advisory REVISE accepted
// nothing, so nothing is standing in for anything; and a task whose first cycle
// was advisory and whose second was independently reviewed owes nothing by the
// end. Accumulating per verdict would put "independent review not established"
// on the record of a task that got one.
func (e *Engine) obligationLeftOpen(taskID string, v roles.ReviewVerdict, policy roles.Policy) {
	e.noteAdvisoryObligation(taskID, roles.NewAdvisory(v).Describe()+
		"; this task's measured risk requires an independent review, and has not had one. Reason: "+policy.Reason)
}

// reviewIsInadmissible separates a verdict no provider may give from one this
// provider merely got wrong. The first must stop the review; the second is
// worth asking again for.
func reviewIsInadmissible(v roles.ReviewVerdict, b roles.Binding, implementer string) bool {
	if b.Mismatch(v.Provenance) != "" {
		return true
	}
	if implementer != "" && strings.EqualFold(implementer, v.Provenance.Provider) {
		return true
	}
	return !v.Provenance.Independent()
}

// reportReview writes the review into the record as findings rather than as one
// line. A review compressed to a sentence loses the only part a worker can act
// on, and the compression is invisible afterwards.
func (e *Engine) reportReview(ctx context.Context, taskID string, v roles.ReviewVerdict) {
	e.noteReviewDelivered(taskID, v.Provenance.Provider, string(v.Decision),
		v.Provenance.CandidateDigest, v.Provenance.CandidateTree)
	for _, f := range v.Findings {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceReviewer, event.ReviewFinding, f.Line(), f))
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceReviewer, event.ReviewCompleted,
		strings.ToUpper(string(v.Decision))+": "+v.Summary+"  ("+v.Provenance.Describe()+")", v))
}

// numberFindings gives every finding an id, because a finding referred to as
// "the second one" cannot be tracked across a revision.
func numberFindings(findings []roles.Finding) []roles.Finding {
	out := make([]roles.Finding, 0, len(findings))
	for i, f := range findings {
		if strings.TrimSpace(f.ID) == "" {
			f.ID = fmt.Sprintf("f%d", i+1)
		}
		if strings.TrimSpace(string(f.Severity)) == "" {
			// An unrated finding is reported as major rather than dropped or
			// promoted: dropping it loses a real objection, and promoting it to
			// blocking would let a missing field refuse a candidate.
			f.Severity = roles.Major
		}
		out = append(out, f)
	}
	return out
}

// A FINDING'S CLASS BINDS THE CLASS OF ITS RESPONSE.
//
// Measured on the DF-19 resume, 2026-09-25: a review carried a blocking CODE
// finding and a major EVIDENCE finding; the worker answered the evidence one,
// called the cycle "evidence-only", and never touched the code defect. Only the
// identical-diff check noticed, and it is a proxy -- one unrelated edit would
// have carried the blocking finding forward as answered.
//
// So convergence is accounted per finding, by id, against the class the
// REVIEWER recorded. The worker's reply is input: it says which findings it
// answered and how, and it may dispute a class, but nothing it writes can
// change what kind of thing a finding says is wrong.

// findingResponse is the worker's account of one outstanding finding.
//
// It deliberately has no field that sets the finding's class. AnsweredBy is
// what the worker CLAIMS to have done, and is checked against the class on the
// reviewer's finding; DisputesClass is a disagreement, which is escalated and
// never acted on.
//
// A claim is not enough on its own, and matching the class is not enough
// either: an id paired with the right class plus ANY movement or ANY passing
// check is the whole-diff proxy again, one level down. So a code or scope
// answer names the files it changed FOR THIS FINDING, and an evidence answer
// names the executed check that meets THIS FINDING's stated proof gap.
type findingResponse struct {
	ID string `json:"id"`
	// AnsweredBy is the kind of response the worker claims to have given.
	AnsweredBy roles.FindingClass `json:"answered_by,omitempty"`
	// Paths are the files a code or scope answer changed to repair this
	// finding. Each must have moved since the finding was raised, and one of
	// them must be where the reviewer's reference points.
	Paths []string `json:"paths,omitempty"`
	// Evidence is the full command line of the executed check an evidence
	// answer rests on. It must have passed on this candidate and be the check
	// the finding's proof gap asks for.
	Evidence string `json:"evidence,omitempty"`
	// DisputesClass is the class the worker believes the finding should have.
	DisputesClass roles.FindingClass `json:"disputes_class,omitempty"`
	Reason        string             `json:"reason,omitempty"`
}

// findingResponsesMember is the one member a canonical accounting object is
// recognized by. It is matched as a decoded object key, never as text.
const findingResponsesMember = "finding_responses"

// parseFindingResponses reads the worker's accounting out of its report.
//
// The accounting is located by JSON STRUCTURE, never by where the key's text
// first or last appears: prose that mentions the key, before or after the
// accounting, is prose. Every top-level JSON object the report contains is
// decoded to find its boundaries (a top-level array too, so that an object
// inside it is never mistaken for an independent one), and an object is the
// accounting only when it is in a canonical position -- the whole report, the
// final object (optionally closed by a markdown fence), or an object standing
// on lines of its own -- and has a finding_responses member. An example quoted inside a sentence is
// not in a canonical position and is not accounting.
//
// Zero accounting objects is an account of nothing, not an error: every
// outstanding finding stays open. Two or more, or one whose member repeats or
// does not hold the response schema, is ambiguous or malformed, and yields no
// responses at all -- nothing here selects the first, the last, or a merge.
func parseFindingResponses(report string) ([]findingResponse, error) {
	var found []json.RawMessage
	for i := 0; i < len(report); i++ {
		if report[i] != '{' && report[i] != '[' {
			continue
		}
		dec := json.NewDecoder(strings.NewReader(report[i:]))
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			continue
		}
		end := i + int(dec.InputOffset())
		if report[i] == '{' && canonicalAccountingPosition(report, i, end) && hasAccountingMember(value) {
			found = append(found, value)
		}
		// The decoded value's interior belongs to it: an object nested in an
		// enclosing object or array is an element of that value, never a
		// second, independent one -- however the value is laid out on lines.
		i = end - 1
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return decodeAccounting(found[0])
	default:
		return nil, fmt.Errorf("the report carries %d finding accounting objects; ambiguous accounting answers no finding", len(found))
	}
}

// canonicalAccountingPosition reports whether the object at report[start:end]
// sits where the worker protocol puts its accounting: nothing but whitespace
// (or a closing markdown fence) after it, or alone on its own lines.
func canonicalAccountingPosition(report string, start, end int) bool {
	rest := strings.TrimSpace(report[end:])
	if rest == "" || strings.TrimSpace(strings.TrimPrefix(rest, "```")) == "" {
		return true
	}
	lineStart := strings.LastIndexByte(report[:start], '\n') + 1
	lineEnd := len(report)
	if n := strings.IndexByte(report[end:], '\n'); n >= 0 {
		lineEnd = end + n
	}
	return strings.TrimSpace(report[lineStart:start]) == "" && strings.TrimSpace(report[end:lineEnd]) == ""
}

// hasAccountingMember reports whether a decoded object has a top-level
// finding_responses member, by its exact key.
func hasAccountingMember(object json.RawMessage) bool {
	members, err := objectMembers(object)
	if err != nil {
		return false
	}
	for _, m := range members {
		if m.key == findingResponsesMember {
			return true
		}
	}
	return false
}

type objectMember struct {
	key   string
	value json.RawMessage
}

// objectMembers lists a JSON object's top-level members in order, repeats
// included: decoding into a struct or map would silently keep only one.
func objectMembers(object json.RawMessage) ([]objectMember, error) {
	dec := json.NewDecoder(bytes.NewReader(object))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var members []objectMember
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		members = append(members, objectMember{key: key, value: value})
	}
	return members, nil
}

// decodeAccounting validates the one canonical accounting object against the
// response schema: exactly one finding_responses member, holding an array of
// response objects.
func decodeAccounting(object json.RawMessage) ([]findingResponse, error) {
	members, err := objectMembers(object)
	if err != nil {
		return nil, fmt.Errorf("the finding accounting does not decode: %w", err)
	}
	var value json.RawMessage
	count := 0
	for _, m := range members {
		if m.key == findingResponsesMember {
			value = m.value
			count++
		}
	}
	if count != 1 {
		return nil, fmt.Errorf("the finding accounting carries %d %s members; ambiguous accounting answers no finding", count, findingResponsesMember)
	}
	if t := bytes.TrimSpace(value); len(t) == 0 || t[0] != '[' {
		return nil, fmt.Errorf("the finding accounting's %s member is not an array of responses", findingResponsesMember)
	}
	var responses []findingResponse
	if err := json.Unmarshal(value, &responses); err != nil {
		return nil, fmt.Errorf("the finding accounting does not decode: %w", err)
	}
	return responses, nil
}

// openFinding is an outstanding finding the cycle did not discharge, and why.
type openFinding struct {
	ID    string             `json:"id"`
	Class roles.FindingClass `json:"class"`
	Why   string             `json:"why"`
}

// findingAccount is what one cycle's accounting concluded.
type findingAccount struct {
	// Outstanding is how many findings the cycle had to account for.
	Outstanding int `json:"outstanding"`
	// Open are the findings still owed a response of their own class.
	Open []openFinding `json:"open,omitempty"`
	// Disputes are classification disagreements, escalated rather than acted
	// on. Every disputed finding is also in Open.
	Disputes []findingResponse `json:"disputes,omitempty"`
	// Evidenced are the EVIDENCE findings this cycle answered with a record
	// read back from durable task state -- what it produced that is not a diff.
	Evidenced []string `json:"evidenced,omitempty"`
}

// OwesChange reports whether a finding still open requires a change: its
// reviewer class is code or scope.
func (a findingAccount) OwesChange() bool {
	for _, o := range a.Open {
		if o.Class == roles.CodeFinding || o.Class == roles.ScopeFinding {
			return true
		}
	}
	return false
}

// OnlyChangesOpen reports that something is open and every open finding
// requires a change: no evidence finding is left unanswered beside it.
func (a findingAccount) OnlyChangesOpen() bool {
	for _, o := range a.Open {
		if o.Class != roles.CodeFinding && o.Class != roles.ScopeFinding {
			return false
		}
	}
	return len(a.Open) != 0
}

// Settled reports that every outstanding finding was discharged by a response
// of its own class. Nothing about the diff enters this.
func (a findingAccount) Settled() bool { return len(a.Open) == 0 }

// Diagnosis names every open finding by id and class.
func (a findingAccount) Diagnosis() string {
	parts := make([]string, 0, len(a.Open))
	for _, o := range a.Open {
		parts = append(parts, fmt.Sprintf("[%s] %s finding: %s", o.ID, o.Class, o.Why))
	}
	msg := fmt.Sprintf("%d of %d outstanding review finding(s) were not discharged: %s",
		len(a.Open), a.Outstanding, strings.Join(parts, "; "))
	if len(a.Disputes) != 0 {
		ids := make([]string, 0, len(a.Disputes))
		for _, d := range a.Disputes {
			ids = append(ids, d.ID)
		}
		msg += fmt.Sprintf(". The worker disputed the class of %s; a dispute is escalated, and the reviewer's class stands until someone with that authority changes it",
			strings.Join(ids, ", "))
	}
	return msg
}

// outstandingFindings are the findings of an open review that a cycle owes a
// response to: everything the worker was instructed to reconcile. A minor
// finding "does not affect the decision" and is not in the instruction, so it
// is not owed one.
func outstandingFindings(open openReview) []roles.Finding {
	var out []roles.Finding
	for _, f := range open.Findings {
		if f.Severity != roles.Minor {
			out = append(out, f)
		}
	}
	return out
}

// accountForFindings decides, finding by finding, whether this cycle
// discharged what the last review raised.
//
// moved is the set of files whose content changed between the candidate the
// findings were raised on and this one, or nil when that cannot be measured;
// evidence is this cycle's executed validation; readBack maps an EVIDENCE
// finding's id to the key of the record retained for it on this candidate, as
// read back from durable task state. The class of each finding is
// read from the finding and nowhere else, and the discharge is bound to the
// finding itself, not merely to its class:
//
//	code     a code answer naming the files changed for it: every one moved,
//	         and one of them is where the finding's reference points
//	scope    the same, as a scope answer
//	evidence an evidence answer naming, by full command line, a check that ran
//	         on this candidate -- passing or failing -- AND that the finding's
//	         proof gap names, retained and READ BACK as a durable record; a
//	         code change, an unrelated check, or a naming alone does not
//
// A missing, mismatched, disputed or duplicated response leaves the finding open. A finding
// with no valid class cannot be discharged at all: nothing in the record says
// what would discharge it, and guessing is the thing refused here.
func accountForFindings(outstanding []roles.Finding, responses []findingResponse, moved map[string]bool, evidence validation.Bundle, readBack map[string]string) findingAccount {
	byID := make(map[string]findingResponse, len(responses))
	envelopes := make(map[string]int, len(responses))
	for _, r := range responses {
		id := strings.TrimSpace(r.ID)
		byID[id] = r
		envelopes[id]++
	}
	account := findingAccount{Outstanding: len(outstanding)}
	for _, f := range outstanding {
		open := func(why string) {
			account.Open = append(account.Open, openFinding{ID: f.ID, Class: f.Class, Why: why})
		}
		r, answered := byID[strings.TrimSpace(f.ID)]
		switch {
		case !f.Class.Valid():
			open(fmt.Sprintf("the finding carries no valid class (%q), so nothing says what would discharge it", f.Class))
		case !answered:
			open("no response accounted for it")
		case envelopes[strings.TrimSpace(f.ID)] > 1:
			// Duplicate or conflicting: no envelope is chosen over another.
			open(fmt.Sprintf("the accounting carries %d responses for it; a duplicated or conflicting response discharges nothing", envelopes[strings.TrimSpace(f.ID)]))
		case r.DisputesClass != "":
			account.Disputes = append(account.Disputes, r)
			open(fmt.Sprintf("the worker disputes its class as %q; a dispute is an escalation, not a discharge", r.DisputesClass))
		case r.AnsweredBy != f.Class:
			open(fmt.Sprintf("answered as %q, and the reviewer recorded it as %q", r.AnsweredBy, f.Class))
		case f.Class == roles.EvidenceFinding:
			if why := unmetProof(f, r, evidence); why != "" {
				open(why)
			} else if readBack[strings.TrimSpace(f.ID)] == "" {
				open("the check it cites ran, and no retained record of it was read back from durable task state, so nothing durable answers it")
			} else {
				account.Evidenced = append(account.Evidenced, f.ID)
			}
		default:
			// A code or scope finding never reads readBack: evidence does not
			// discharge a change.
			if why := unboundChange(f, r, moved); why != "" {
				open(why)
			}
		}
	}
	return account
}

// unboundChange says why a code or scope answer is not bound to its finding,
// or "" when it is. The binding is two facts the worker cannot phrase into
// existence: the files it names actually moved since the finding was raised,
// and the finding's own reference -- the reviewer's, not the worker's -- points
// at one of them. An edit elsewhere is not a repair of THIS finding, however
// the whole candidate moved.
func unboundChange(f roles.Finding, r findingResponse, moved map[string]bool) string {
	if moved == nil {
		return "the candidate it was raised on cannot be compared file by file, so no change can be bound to it"
	}
	var named []string
	for _, p := range r.Paths {
		if p = strings.TrimSpace(p); p != "" {
			named = append(named, p)
		}
	}
	if len(named) == 0 {
		return "answered as a change, and the answer names no file changed to repair it"
	}
	for _, p := range named {
		if !moved[p] {
			return fmt.Sprintf("answered as a change to %q, and that file did not change since the finding was raised", p)
		}
	}
	for _, p := range named {
		if strings.Contains(f.Reference, p) {
			return ""
		}
	}
	return fmt.Sprintf("the finding points at %q, and the change named for it (%s) touches none of it",
		f.Reference, strings.Join(named, ", "))
}

// unmetProof says why an evidence answer does not meet its finding's proof gap,
// or "" when it does. The cited check must have EXECUTED on this candidate, and
// it must be the proof the REVIEWER asked for: the finding's proof gap or
// correction names it. A check that ran but proves something else -- gofmt,
// against a demand for failing-first history -- meets nothing.
//
// Passing and failing are both executions. A review that asks for the red
// phase is asking for a failing run, and refusing it would discard the exact
// artifact demanded. Which one meets the finding is the REVIEWER's to say: a
// failed run meets it only when its requirement asks for a failing run, and a
// passing run only when it does not.
func unmetProof(f roles.Finding, r findingResponse, b validation.Bundle) string {
	cite := strings.TrimSpace(r.Evidence)
	c, ok := citedExecution(b, cite)
	if !ok {
		for _, ran := range b.Checks {
			if cite != "" && cite == commandLine(ran) && ran.Outcome != validation.NotPermitted && ran.Outcome != validation.Errored {
				return fmt.Sprintf("the check cited (%q) ran, but its result (%s, attributed %q) is not this candidate's, so it is evidence of nothing the finding asks", cite, ran.Outcome, ran.Attribution)
			}
		}
		return fmt.Sprintf("the evidence cited (%q) names no check that executed on this candidate", r.Evidence)
	}
	required := strings.TrimSpace(f.ProofGap + " " + f.Correction)
	if required == "" {
		return "the finding states no proof requirement, so no executed check can be shown to meet it"
	}
	if !strings.Contains(required, cite) {
		return fmt.Sprintf("the check cited (%q) ran, but it is not the proof the finding asks for (%q)", cite, required)
	}
	outcome, _ := retainedOutcome(c)
	if wantsFailing := strings.Contains(strings.ToLower(required), "failing"); wantsFailing != (outcome == taskstate.EvidenceFailed) {
		return fmt.Sprintf("the check cited (%q) %s, and the finding asks for %q", cite, strings.ToLower(string(outcome)), required)
	}
	return ""
}

// citedExecution is the check in this cycle's bundle whose full command line is
// cite, if it executed. Only the full line: a kind ("test") or a bare command
// ("go") names every check of its sort, and so names no particular one. A check
// that was not permitted or could not start did not execute and is not evidence;
// neither is one whose failure the broker did not attribute to this candidate.
func citedExecution(b validation.Bundle, cite string) (validation.Evidence, bool) {
	cite = strings.TrimSpace(cite)
	if cite == "" {
		return validation.Evidence{}, false
	}
	for _, c := range b.Checks {
		if _, executed := retainedOutcome(c); !executed {
			continue
		}
		if cite == commandLine(c) {
			return c, true
		}
	}
	return validation.Evidence{}, false
}

func commandLine(c validation.Evidence) string {
	return strings.TrimSpace(c.Command + " " + strings.Join(c.Args, " "))
}

// retainedOutcome maps a broker execution to what a retained record may say, by
// membership. A pass is this candidate's. A failure is this candidate's only
// when the broker attributed it there: the same check passed on the base. An
// infrastructure failure fails the same way on the base, and an unattributed
// one was never compared, so neither says anything about this candidate and
// neither may stand as the failing run a finding asks for. Not-permitted and
// errored checks never ran.
func retainedOutcome(c validation.Evidence) (taskstate.EvidenceOutcome, bool) {
	switch {
	case c.Outcome == validation.Passed:
		return taskstate.EvidencePassed, true
	case c.Outcome == validation.Failed && c.Attribution == "candidate":
		return taskstate.EvidenceFailed, true
	}
	return "", false
}

// retainedCandidate is the identity retained evidence is bound to: the base
// and the digest of the exact diff the broker executed against.
func retainedCandidate(base string, b validation.Bundle) taskstate.CandidateIdentity {
	return taskstate.CandidateIdentity{BaseSHA: strings.TrimSpace(base), DiffDigest: b.DiffDigest}
}

// retainFindingEvidence persists the executed evidence this cycle produced for
// its outstanding EVIDENCE findings, reads task state back, and returns, per
// finding id, the key of a record that was read back.
//
// The worker's response is only a locator: it names a finding and a command.
// The record is built from the broker's execution of that command on this
// candidate, and from the reviewer's finding -- its id and its class -- never
// from the worker's account of either. A record is built only for a finding the
// reviewer classed EVIDENCE, and only for a check its proof gap names. Then the
// store is read back, and a finding is answered only by what the read found.
// A write that did not land answers nothing, however well the response read.
func (e *Engine) retainFindingEvidence(taskID string, cycle int, cand taskstate.CandidateIdentity, outstanding []roles.Finding, responses []findingResponse, b validation.Bundle) (map[string]string, error) {
	wanted := map[string]taskstate.RetainedEvidence{}
	var failed error
	for _, rec := range retainedRecords(cand, outstanding, responses, b, cycle) {
		if err := taskstate.RetainEvidence(e.Repo.Root, taskID, rec); err != nil {
			if failed == nil {
				failed = fmt.Errorf("the evidence for %s could not be retained: %w", rec.FindingID, err)
			}
			continue
		}
		wanted[rec.FindingID] = rec
	}
	readBack := map[string]string{}
	if len(wanted) == 0 {
		return readBack, failed
	}
	held, err := e.retainedEvidence(taskID, cand)
	if err != nil {
		return readBack, fmt.Errorf("the retained evidence could not be read back: %w", err)
	}
	return readBackRetained(held, wanted), failed
}

// retainedRecords are the records the executed evidence in b builds for the
// outstanding EVIDENCE findings responses answer: one per finding the reviewer
// classed EVIDENCE whose response cites a check its proof gap names, built
// from the broker's execution of that check and the reviewer's finding, never
// from the worker's account of either. The one constructor of a retained
// record, for the live cycle and for a checkpoint's replay alike.
func retainedRecords(cand taskstate.CandidateIdentity, outstanding []roles.Finding, responses []findingResponse, b validation.Bundle, cycle int) []taskstate.RetainedEvidence {
	byID := make(map[string]findingResponse, len(responses))
	for _, r := range responses {
		if id := strings.TrimSpace(r.ID); id != "" {
			if _, seen := byID[id]; !seen {
				byID[id] = r
			}
		}
	}
	var out []taskstate.RetainedEvidence
	for _, f := range outstanding {
		id := strings.TrimSpace(f.ID)
		r, ok := byID[id]
		if !ok || f.Class != roles.EvidenceFinding || r.AnsweredBy != roles.EvidenceFinding || r.DisputesClass != "" || unmetProof(f, r, b) != "" {
			continue
		}
		c, _ := citedExecution(b, r.Evidence)
		outcome, _ := retainedOutcome(c)
		out = append(out, taskstate.RetainedEvidence{
			Candidate: cand, FindingID: id, FindingClass: string(f.Class),
			Command: commandLine(c), Outcome: outcome, ExitStatus: c.ExitStatus, Attribution: c.Attribution,
			Output: c.Output, OutputDigest: c.OutputDigest,
			Producer: c.ExecutedBy, Source: "validation bundle " + shortDigest(b.DiffDigest), Cycle: cycle,
		})
	}
	return out
}

// readBackRetained is what a read of durable task state answers: per finding
// id, the key of the record wanted for it, when a held EVIDENCE record for
// that finding carries exactly that record's facts -- candidate, command,
// outcome, exit status, attribution, output, producer and source. A held
// record that merely shares the key while disagreeing on any of them answers
// nothing, and neither does a record nothing held. When it was retained
// (RetainedAt) and in which cycle are not facts about the execution.
func readBackRetained(held []taskstate.RetainedEvidence, wanted map[string]taskstate.RetainedEvidence) map[string]string {
	readBack := map[string]string{}
	for _, r := range held {
		w, ok := wanted[r.FindingID]
		if !ok || r.FindingClass != string(roles.EvidenceFinding) {
			continue
		}
		r.RetainedAt, r.Cycle = w.RetainedAt, w.Cycle
		if r == w {
			readBack[r.FindingID] = w.Key()
		}
	}
	return readBack
}

// retainedEvidence is the valid evidence durable task state holds for this
// candidate, read from the file.
func (e *Engine) retainedEvidence(taskID string, cand taskstate.CandidateIdentity) ([]taskstate.RetainedEvidence, error) {
	state, found, err := taskstate.Load(e.Repo.Root, taskID)
	if err != nil || !found {
		return nil, err
	}
	return state.RetainedFor(cand), nil
}

// retainedIdentities are the review-identity contributions of the evidence
// retained for this candidate. A store that cannot be read contributes
// nothing, which is the conservative side: an unchanged identity makes a
// reviewer-only flip a contradiction rather than an answer.
func (e *Engine) retainedIdentities(taskID string, cand taskstate.CandidateIdentity) []string {
	held, _ := e.retainedEvidence(taskID, cand)
	ids := make([]string, 0, len(held))
	for _, r := range held {
		ids = append(ids, r.Identity())
	}
	return ids
}

// movedPathsSince is the set of files whose content differs between the
// candidate a review was raised on (its recorded tree) and this cycle's
// canonical diff, both against the same base. It fails rather than guessing
// when the earlier candidate was not recorded as a tree.
func movedPathsSince(ctx context.Context, repo gitx.Repo, base, raisedTree, diff string) (map[string]bool, error) {
	if strings.TrimSpace(raisedTree) == "" {
		return nil, errors.New("the open review recorded no candidate tree to compare against")
	}
	earlier, err := repo.RenderCandidateDiff(ctx, base, raisedTree)
	if err != nil {
		return nil, fmt.Errorf("render the candidate the review was raised on: %w", err)
	}
	before, after := diffSections(earlier), diffSections(diff)
	moved := map[string]bool{}
	for p, sec := range after {
		if before[p] != sec {
			moved[p] = true
		}
	}
	for p := range before {
		if _, still := after[p]; !still {
			moved[p] = true
		}
	}
	return moved, nil
}

// diffSections splits a unified diff into its per-file sections, keyed by the
// post-image path of each "diff --git a/X b/Y" header.
func diffSections(diff string) map[string]string {
	out := map[string]string{}
	var path string
	var sec strings.Builder
	flush := func() {
		if path != "" {
			out[path] = sec.String()
		}
		sec.Reset()
	}
	for _, line := range strings.SplitAfter(diff, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			header := strings.TrimRight(line, "\n")
			path = ""
			if at := strings.LastIndex(header, " b/"); at >= 0 {
				path = header[at+len(" b/"):]
			}
		}
		sec.WriteString(line)
	}
	flush()
	return out
}

func shortDigest(d string) string {
	d = strings.TrimSpace(d)
	if d == "" {
		return "(unbound)"
	}
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

// routePlan asks Sensei whether the region this plan intends to touch is one it
// can certify, and routes authority on the answer.
//
// This is the first preflight in the workflow that can name files: the start
// gate ran before a plan existed. The architect's own decision is not consulted
// here and is not a parameter.
func (e *Engine) routePlan(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID, task string, d architectureDecision) (Routing, sensei.PreflightDecision, Action, error) {
	// The plan attempt is recorded before anything is derived for it, so every
	// grant and refusal below binds to its identity.
	if _, err := e.beginPlanAttempt(ctx, taskID, task, d); err != nil {
		return Routing{}, sensei.PreflightDecision{}, Action{}, err
	}
	args := map[string]any{"task": task, "files": d.Files, "mode": "compact"}
	if domain := start.Domain(); domain != "" {
		args["domain"] = domain
	}
	// Captured BEFORE the call, for the same reason as the start gates.
	subjectRevision := repositoryHead(ctx, e.Repo)
	result, err := sc.CallTool("awareness_preflight", args)
	if err != nil {
		return Routing{}, sensei.PreflightDecision{}, Action{}, fmt.Errorf("Sensei scoped preflight: %w", err)
	}
	// RECORD THE QUESTION, NOT ONLY THE ANSWER.
	//
	// This is the preflight whose verdict decides routing, and it emitted
	// nothing at all. sensei-code#134 preserved a run that stopped at the
	// authority boundary carrying "human_approval_required (blast radius
	// cluster)" and NOT the request that produced it -- so when the upstream
	// repair was ready the specimen could not be replayed, and the escalation
	// no longer reproduced even on the binary that had produced it. The witness
	// became a historical observation instead of an experiment.
	//
	// A preserved verdict is not a preserved experiment. An authority boundary
	// that records the answer without the question cannot support the review it
	// exists to trigger. Emitted BEFORE decoding, so a decode failure still
	// leaves the question on the record.
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.SenseiResult,
		firstText(result), e.preflightRecord(args, result.Structured, subjectRevision, sensei.PreflightGraphDigest(result))))
	scoped, err := sensei.DecodePreflight(result)
	if err != nil {
		return Routing{}, sensei.PreflightDecision{}, Action{}, err
	}
	e.noteScopedPreflight(taskID, scoped)
	// The scoped decision is returned as well as the route. The router reduces
	// it to one question -- who owns this plan -- and the Level-1 classifier
	// asks a different one of the same evidence. Re-querying instead would ask
	// a graph that may have moved between the two questions, and the answers
	// would then describe different moments while appearing to describe one.
	// The action the authority decision actually covers.
	//
	// Stage is set HERE, from what the governed workflow does, and never from
	// anything a provider returned: the architect stage edits inside an
	// isolated candidate worktree whose diff is audited before it can leave.
	// The plan's own steps and consequences travel with it as claims, which the
	// assessment may use to escalate and never to clear.
	stage := StageCandidateEdit
	if e.observes(taskID) {
		stage = StageObserve
	}
	// Machine-derived coverage, revalidated in THIS world over THESE files.
	//
	// This was absent, and the absence was silent. The router's only coverage
	// input was the graph's own, so a bounded knowledge gap could be reported,
	// a closure round could run, the architect could investigate -- and no
	// channel existed by which any of that reached the decision. The gap could
	// not close, so it escalated to a human every time. Measured: three of five
	// governed refusals in the proof-v6 campaign were unclosed coverage gaps
	// whose closure round ran and failed for exactly this reason.
	//
	// Nothing is granted by supplying it. derivationClosesGap decides whether a
	// derivation RESOLVES this gap, not merely whether it is true over the same
	// files, and a derivation that does not resolve it leaves the region
	// uncovered and the refusal intact. The approval gate is checked before
	// coverage and is unaffected.
	//
	// Failure is silence: a missing recipe file, a sensei binary without
	// `derive`, or a derivation that refuses each leave the list empty, which is
	// the direction this must fail in.
	action := Action{
		Stage:                stage,
		Files:                d.Files,
		DeclaredSteps:        d.Steps,
		DeclaredConsequences: d.Consequences,
		DeclaredEffects:      d.DeclaredEffects,
		DerivedCoverage:      e.derivedCoverage(ctx, taskID, d.Files, d.ProspectiveSurfaces),
		// Classified before any artifact question is asked, at the governed
		// base, and stated in the session as an inventory (RULING-385 B1).
		IgnoredOutputs: e.ignoredOutputs(ctx, taskID, d.Files),
	}
	// The grant state just derived is authority only if it was recorded: a
	// write that failed is this plan's failure, never an empty grant set.
	if err := e.requireRecordedGrantState(taskID); err != nil {
		return Routing{}, sensei.PreflightDecision{}, Action{}, err
	}
	// EVERY DECLARATION IS AN ADMISSION OBLIGATION.
	//
	// The grants derivedCoverage just recorded are reconciled against the
	// plan's complete declared prospective-surface set before the router may
	// admit anything. A declared create with no canonical grant was otherwise
	// noticed only by candidate inspection, after an implementer had spent a
	// whole cycle on it: a test file is outside the architectural coverage set,
	// so its missing grant never touched routing (Objectives 59 and 49, run 2).
	// The rule is matchGrantsToDeclarations, the one restoration and candidate
	// inspection read; nothing is dropped, minted or exempted here.
	if err := e.reconcileProspectiveGrants(taskID, d.ProspectiveSurfaces); err != nil {
		return Routing{}, sensei.PreflightDecision{}, Action{}, err
	}
	action.OperationalAuthority = operationalFiles(e.testEditGrants(taskID))
	// THE FACTS A COVERAGE GAP IS DECIDED ON (DF-30): which planned files the
	// pinned world confirms present or absent, and the prospective authority
	// RECORDED for this attempt, projected into its canonical units. The router
	// consumes them; it never infers a grant or reads presence for itself.
	action.Present, action.Absent = e.plannedPresence(ctx, taskID, d.Files)
	action.Prospective = e.prospectiveUnitsFor(taskID, d)
	// RECORDED AUTHORITY BEFORE ARCHITECT PROSE. A premise that only claims a
	// grant recorded above for this attempt is unestablished is contradicted by
	// the record, and is not read as a knowledge gap.
	claims, _ := e.premisesUnderRecordedAuthority(taskID, d)
	// Which planned files the graph has NOT examined, established per file.
	// The scoped answer cannot say: it is one verdict for the region, proven
	// the moment one planned file carries anchors, so an ungrounded file
	// planned beside an anchored one inherited the region's coverage (M25
	// §1). Asked for every architectural file whenever a grant is on the
	// table: the region's counts cannot carry each file's own published
	// sufficiency, so there is no shortcut on them (see unexaminedFiles).
	// A per-file answer that cannot be obtained is returned as the error it
	// is, never represented as an unexamined file: that would be a gap a
	// recognised derivation may close, and Sensei going away between the
	// region call and the per-file call would then be a way to a grant
	// (#115 review). The region call above fails the same way.
	// Probed only where the router would otherwise GRANT. Every other route
	// -- an explicit gate, a declared outward action, an uncertifiable
	// graph, an open premise -- is already a refusal or a human-owned
	// boundary that the probes can only make stricter, so probing there
	// adds nothing but a way for a transient failure to abort the plan
	// before it reaches that boundary (#115 review). Decided by the router
	// itself on the same inputs, so the ordering cannot drift from it.
	// A human-owned route is not probed here: the gate is asked first, and
	// what it asks is about the consequence. Once the human has authorised
	// it, the caller that consumes the recorded answer asks
	// afterHumanAuthorization, which probes then. Nothing about the answer
	// is read in this function.
	//
	// The canonical route is computed here, before any test edit is reconciled,
	// and whether it probed is kept: it decides below whether the authored
	// instrument was consulted at all (F4b, RULING-258).
	probed := probeNeeded(routeAuthorityForAction(scoped, claims, action.pendingAuthoredPython()), false)
	if probed {
		unexamined, docs, prod, err := e.unexaminedPlannedFiles(sc, start, task, action, scoped)
		if err != nil {
			return Routing{}, sensei.PreflightDecision{}, Action{}, err
		}
		// The world stamp is the world this run's coverage was computed in, applied at the
		// point of use: the map is graph knowledge about paths, and what must not drift is
		// which world a grant built from it is bound to.
		authored := authoredEvidence{World: e.coverageWorld(taskID), ByFile: prod}
		action.Unexamined = unexamined
		action.Examined = examinedOf(action, unexamined)
		action.DocumentEvidence = docs
		// AUTHORED PRODUCTION GOVERNANCE arrives only now, because the per-file probe is
		// deliberately gated on the router wanting to grant -- probing a plan that will
		// refuse anyway adds only a way for a transient failure to abort it. So the
		// derived grants are computed before this point and the authored ones after,
		// additively: the same predicate, the other legitimate instrument.
		//
		// At the world the coverage computation used, never a freshly resolved one: two
		// worlds would authorize an edit against bytes neither answer describes.
		extra, pyReasons := e.authoredTestEditGrants(ctx, taskID, d.Files, authored)
		action.PythonGrantReasons = pyReasons
		if len(extra) != 0 {
			merged := append(e.testEditGrants(taskID), extra...)
			// The attempt's COMPLETE grant state, derived and authored together:
			// the newest record for an attempt is the whole of it. Installed
			// only once that record is written.
			if err := e.recordTestEditGrants(ctx, taskID,
				"existing-test edit authority recorded from AUTHORED production governance: "+
					strings.Join(operationalFiles(extra), ", "),
				testEditRecord{PlanAttemptID: e.pendingPlanAttempt(taskID).ID, World: extra[0].World, Grants: merged}); err != nil {
				return Routing{}, sensei.PreflightDecision{}, Action{}, err
			}
			e.setTestEditGrants(taskID, merged)
			action.OperationalAuthority = operationalFiles(merged)
		}
	}
	// THE SAME REFUSAL, AT THE ENTRANCE.
	//
	// Every test-edit grant this plan will operate under is now assembled --
	// the derived ones with the coverage computation above, the authored ones
	// in the block just finished -- and no implementer has been asked for
	// anything. So the subset of inspectTestEdits' refusals that the accepted
	// plan and the pinned world already determine is decided here, through the
	// authority's own sentences and the plan-admission error path this
	// function already has. It is an additional door, not a moved one:
	// inspectTestEdits still runs on the candidate, unchanged, and is the
	// authority of record.
	//
	// Presence comes first: every declared existing-test edit must hold exactly
	// one grant in this attempt's COMPLETE recorded test-edit state, or the
	// plan is refused here. Before this, a declared path with no grant was
	// projected nothing and was found only by candidate inspection, after an
	// implementer had spent a cycle on it (DF-37b; objective 61, run 3).
	//
	// ONLY WHERE THE AUTHORED INSTRUMENT WAS CONSULTED (F4b, RULING-258). On a
	// route that did not probe -- human-owned, refused, a gap -- the authored
	// grants were deliberately never computed (#115), so a missing grant here
	// would describe evidence nobody collected, and the refusal it produced
	// named the grant instead of the route that stopped the probe (plan attempt
	// e3d912a97f5d). That route is returned as it is: a refusal keeps its own
	// type, and a human-owned route is asked about its own condition. A
	// human-owned route reaches a worker only through afterHumanAuthorization,
	// which probes, derives the authored grants and reconciles before returning.
	if probed {
		if err := e.reconcileTestEditGrants(taskID, d); err != nil {
			return Routing{}, sensei.PreflightDecision{}, Action{}, err
		}
		if err := projectTestEditRefusals(d.TestEdits, e.testEditGrants(taskID)); err != nil {
			// A refusal of this attempt, decided by its own recorded grants.
			err = refusePlanAdmission(refusalTestEditAdmission, d.TestEdits, err)
			return Routing{}, sensei.PreflightDecision{}, Action{}, err
		}
	}
	// Read again: the AUTHORED grants recorded above belong to this attempt too.
	claims, contradicted := e.premisesUnderRecordedAuthority(taskID, d)
	if len(contradicted) != 0 {
		statements := make([]string, 0, len(contradicted))
		for _, c := range contradicted {
			statements = append(statements, strings.TrimSpace(c.Statement))
		}
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
			"architect-plan inconsistency: the plan claims grant authority is unestablished that this run recorded for plan attempt "+
				short12(e.pendingPlanAttempt(taskID).ID)+"; the recorded grants govern routing: "+strings.Join(statements, "; "),
			map[string]any{"plan_attempt_id": e.pendingPlanAttempt(taskID).ID, "contradicted_premises": contradicted}))
	}
	routing := routeAuthorityForAction(scoped, claims, action)
	// NO GOVERNED CHANGE, NO ADMISSION (RULING-387 Q1). A route that would let
	// the plan continue is refused here when nothing governed remains in it. A
	// gap, a refusal and a human-owned route are returned as they are: the
	// consequence boundary is still asked its own question, and a human-owned
	// route reaches a worker only through admitPlan, which asks this again.
	if !routing.ClosesGap() && routing.Route != RouteHuman && routing.Route != RouteCannotEstablish {
		if err := refuseNoGovernedChange(action); err != nil {
			return Routing{}, sensei.PreflightDecision{}, Action{}, err
		}
	}
	// The gap's identity is completed with the world it was met in. The
	// router does not know the pinned base; the budget must, or the same gap
	// at two bases would share one round.
	if routing.Gap.Identified() {
		routing.Gap.World = strings.TrimSpace(e.governedBase(taskID))
	}

	// Observational only. Nothing below reads it and no decision depends on it.
	//
	// The routing decision above is already made. This records WHAT REACHED the
	// router, because the event stream could not answer that question: a reader
	// could see the condition a gap produced and not whether any derivation was
	// available to close it. Distinguishing "the channel carried nothing" from
	// "it carried evidence that did not resolve the gap" is the difference
	// between two unrelated repairs.
	//
	// Emitted after the routing so it cannot influence it, and carrying counts
	// and identities rather than a verdict.
	if len(action.DerivedCoverage) != 0 || routing.ClosesGap() {
		files := make([]string, 0, len(action.DerivedCoverage))
		for _, c := range action.DerivedCoverage {
			files = append(files, c.File+" ["+string(c.Requirement)+"]")
		}
		summary := fmt.Sprintf("derived coverage: %d anchor(s) over %d planned file(s); route %s",
			len(action.DerivedCoverage), len(d.Files), routing.Route)
		if len(files) != 0 {
			summary += "\n  " + strings.Join(files, "\n  ")
		}
		if op := action.OperationalAuthority; len(op) != 0 {
			// Stated as its own kind, beside coverage and never summed with it.
			summary += fmt.Sprintf("\n  operational authority (existing-test edit): %d file(s): %s", len(op), strings.Join(op, ", "))
		}
		if un := action.unexaminedArchitecturalFiles(); len(un) != 0 {
			summary += fmt.Sprintf("\n  unexamined by the graph: %d file(s): %s", len(un), strings.Join(un, ", "))
		}
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status, summary,
			map[string]any{
				"derived_coverage_anchors": len(action.DerivedCoverage),
				"planned_files":            len(d.Files),
				"route":                    string(routing.Route),
				"closes_gap":               routing.ClosesGap(),
				"anchors":                  files,
				"operational_authority":    action.OperationalAuthority,
				"unexamined":               action.unexaminedArchitecturalFiles(),
			}))
	}

	// What sensei-code can now SAY about this plan: which part came from the
	// requested objective, which are technical claims still needing evidence,
	// and which consequence decision remains authority-sensitive.
	//
	// Stated, not decided. The route above is already final; this reads the
	// same inputs and separates them, so a reader can see that the objective
	// established none of the technical premises and that the consequence
	// assessment did not consult who asked.
	//
	// The objective is the recorded one. Its absence is propagated, never
	// rendered as an empty objective; once established here, objective() reads
	// the same record back.
	if _, err := e.recordedObjective(taskID); err != nil {
		return Routing{}, sensei.PreflightDecision{}, Action{}, err
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
		StateAuthority(e.objective(taskID), d.Claims, AssessConsequences(action), routing, d).Render(), nil))

	return routing, scoped, action, nil
}

// unexaminedFiles asks about each architectural planned file on its own and
// returns the ones the graph has no facts about: no direct anchor and not
// indexed.
//
// A region answer with every planned file examined needs no second question.
// Otherwise each file is asked separately, because the region's counts say how
// many files were examined and never which -- and a file under an operational
// grant, which is not asked to be covered, may be the unexamined one.
//
// An answer that cannot be obtained, or that the graph cannot vouch for, is an
// error, not an unexamined file. The two are different worlds: one is a fact
// about the graph's coverage, the other is an instrument that did not answer
// (or answered from a graph that is not certifiable), and only the first is
// evidence. A decoded answer is read only when its authority is certifiable
// and its status is one whose coverage counters mean something -- OK, EMPTY
// or DEGRADED, the same three the region router reads (#115 review).
//
// An observation asks nothing: the lane grants no authority, and its contract
// is that an unusable graph must not prevent the investigation that could
// diagnose it (TestObservationSurvivesAnUncertifiableGraph).
// unexaminedFiles also records, for DOCUMENT artifacts, the invariants the per-file probe
// says protect them. That identity is available here and was being discarded: the probe
// returns a full PreflightDecision and only its coverage verdict was read.
//
// Per-file is the point. The region answer's DirectInvariants is one list for a whole
// region, and attributing it to individual files is the laundering defect a per-file fact
// already had to fix once for coverage.
func unexaminedFiles(stage ActionStage, requested int, ask func(file string) (sensei.PreflightDecision, error), files []string, scoped sensei.PreflightDecision) ([]string, map[string][]string, map[string][]string, error) {
	if stage == StageObserve || len(files) == 0 {
		return nil, nil, nil, nil
	}
	// Whether a gated plan is probed is decided by the caller (probeNeeded):
	// not before the human answers the gate, and always after. Deciding it
	// here too made an authorised gated plan unprobeable (#115 review).
	// There is no shortcut on the region's counts. A region that says every
	// planned file is indexed can still hold a file that, asked alone,
	// publishes sufficient=false -- a shape the router treats as meaningful
	// -- and the aggregate cannot say which. Per-file sufficiency is the
	// property; the only way to read it is to ask per file, every time a
	// grant is on the table. What the region's counts CAN say is that the
	// answer is not about this plan at all: more files examined than were
	// asked about is malformed, and Proven() would read it as coverage, so
	// it fails closed rather than being probed around.
	c := scoped.Coverage
	if c.IndexedFileCount > c.FileCount || (c.FileCount > 0 && c.FileCount != requested) {
		return nil, nil, nil, fmt.Errorf("region preflight counts do not describe this plan: %d indexed of %d file(s), %d requested", c.IndexedFileCount, c.FileCount, requested)
	}
	var out []string
	var docs, prod map[string][]string
	for _, f := range files {
		one, err := ask(f)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", f, err)
		}
		if !one.Authority.Certifiable() {
			return nil, nil, nil, fmt.Errorf("%s: preflight authority is not certifiable: %s", f, one.Authority.Diagnostic())
		}
		// One graph generation for the region answer and every probe. The
		// calls are sequential; a rebuild between them could answer the
		// region from generation A and a probe from generation B, and no
		// single graph would have examined what the two answers together
		// claim. Identity absent on either side is not identity.
		if !sameGraphGeneration(scoped.Authority, one.Authority) {
			return nil, nil, nil, fmt.Errorf("%s: preflight answered from a different graph generation (%s/%s) than the region (%s/%s)", f,
				one.Authority.GraphBuildCommit, one.Authority.SourceRepoCommit, scoped.Authority.GraphBuildCommit, scoped.Authority.SourceRepoCommit)
		}
		switch one.Status {
		case sensei.PreflightOK, sensei.PreflightEmpty:
		case sensei.PreflightDegraded:
			// The region router's own reading: DEGRADED is an uninformed
			// graph only when every blind spot is a coverage marker.
			// Otherwise the instrument did not say why, and its coverage
			// counters are not read.
			if !readBlindSpots(one.BlindSpots).degradedIsCoverageShaped() {
				return nil, nil, nil, fmt.Errorf("%s: preflight degraded and the reason is not a coverage gap: %s", f, degradedReason(one.BlindSpots))
			}
		default:
			return nil, nil, nil, fmt.Errorf("%s: preflight %s", f, strings.ToLower(strings.TrimPrefix(string(one.Status), "PREFLIGHT_STATUS_")))
		}
		// A probe describes exactly the one file it asked about, or it is
		// not this file's answer: a mis-scoped or older payload with no
		// file_count, or more than one, could be Proven() on counts that
		// belong to some other region (#115 review, sixth pass).
		if c := one.Coverage; c.FileCount != 1 || c.IndexedFileCount > 1 {
			return nil, nil, nil, fmt.Errorf("%s: preflight answered about %d file(s) (%d indexed), not this one", f, c.FileCount, c.IndexedFileCount)
		}
		// The file is examined only when its OWN answer proves coverage:
		// Sensei's published sufficiency, narrowed to an analysis basis,
		// exactly as the region is read. Counts never override a published
		// sufficient=false (TestSufficiencyIsTakenAsPublishedAndNarrowedNotRecomputed).
		if !one.Coverage.Proven() {
			out = append(out, f)
		}
		// The document's evidence identity, recorded whether or not it is protected: an
		// EMPTY list means the graph looked and found none (ordinary documentation), and
		// no entry at all means it was never asked. Only the second is a knowledge limit,
		// so the two must not collapse.
		// PRODUCTION GOVERNANCE, authored. The same per-file relation that makes this
		// answer say a file is governed is what a test-edit grant needs from its
		// neighbour; it was being discarded here too.
		if isProductionArtifact(classifyArtifact(f)) {
			ids := make([]string, 0, len(one.DirectInvariants))
			for _, inv := range one.DirectInvariants {
				if id := strings.TrimSpace(inv.ID); id != "" {
					ids = append(ids, id)
				}
			}
			if len(ids) != 0 {
				if prod == nil {
					prod = map[string][]string{}
				}
				prod[cleanPlannedPath(f)] = ids
			}
		}
		if classifyArtifact(f) == classDocument {
			if docs == nil {
				docs = map[string][]string{}
			}
			ids := make([]string, 0, len(one.DirectInvariants))
			for _, inv := range one.DirectInvariants {
				if id := strings.TrimSpace(inv.ID); id != "" {
					ids = append(ids, id)
				}
			}
			docs[cleanPlannedPath(f)] = ids
		}
	}
	return out, docs, prod, nil
}

// probeNeeded reports whether per-file coverage probes can change the route.
// Only two routes can: a grant the region answer alone would give, and a
// human-owned route whose condition the human has already authorised -- the
// next step for both is a worker. A route that refuses, or a human question
// not yet answered, is returned as it is: the gate is asked first, and a
// probe failure must not abort a plan before it reaches its boundary.
func probeNeeded(pre Routing, authorized bool) bool {
	return pre.Granted() || (pre.RequiresHuman() && authorized)
}

// afterAuthorization is the router's answer once a human has authorised the
// consequence it asked about. The answer was about the consequence -- a gate,
// an outward action -- and not about coverage, and the router asks the gate
// before coverage, so a human-owned route says nothing about files the graph
// never examined. Those are asked here, with the same relation the router
// uses, before the plan can reach a worker (#115 review) -- and so is the
// region's own coverage question, coverage-absent or coverage-blind-spot,
// which the gate also stopped the router from asking: a gated region gap is
// decided by the same typed disposition whether or not an earlier, ungated
// routing ever opened it (coverageAfterAuthorization, DF-30A review f1).
func afterAuthorization(routing Routing, authorized bool, action Action, scoped sensei.PreflightDecision) Routing {
	if !authorized || !routing.RequiresHuman() {
		return routing
	}
	if gap, open := coverageAfterAuthorization(scoped, action); open {
		return gap
	}
	return routing
}

// sameGraphGeneration reports that two preflight answers name the same graph
// build and source commit, both present. Absent identity fails closed.
func sameGraphGeneration(a, b sensei.Authority) bool {
	return strings.TrimSpace(a.GraphBuildCommit) != "" && strings.TrimSpace(a.SourceRepoCommit) != "" &&
		a.GraphBuildCommit == b.GraphBuildCommit && a.SourceRepoCommit == b.SourceRepoCommit
}

// unexaminedPlannedFiles asks Sensei about each architectural planned file on
// its own, in the region answer's graph generation.
func (e *Engine) unexaminedPlannedFiles(sc *sensei.Client, start certifiedStart, task string, action Action, scoped sensei.PreflightDecision) ([]string, map[string][]string, map[string][]string, error) {
	unexamined, docs, prod, err := unexaminedFiles(action.Stage, len(action.Files), func(f string) (sensei.PreflightDecision, error) {
		args := map[string]any{"task": task, "files": []string{f}, "mode": "compact"}
		if domain := start.Domain(); domain != "" {
			args["domain"] = domain
		}
		result, err := sc.CallTool("awareness_preflight", args)
		if err != nil {
			return sensei.PreflightDecision{}, err
		}
		return sensei.DecodePreflight(result)
	}, action.probeSet(), scoped)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("Sensei per-file preflight: %w", err)
	}
	return unexamined, docs, prod, nil
}

// afterHumanAuthorization is asked by the caller that has just consumed a
// recorded human authorization of a human-owned route. The answer was about
// the consequence, and the router asks the gate before coverage, so the
// planned files the graph never examined are asked about now, before the
// plan reaches a worker. Returns the open coverage gap, if any.
//
// It is also the ONE post-authorization continuation both callers -- the
// architect loop and a supplied plan -- take: the routing it returns has
// already been through registerAuthorizedRouting, over the examination facts
// refreshed here, so every prior coverage gap of this task was re-evaluated as
// the same identity and an identity still open is what is returned. The plan
// continues to a worker exactly when that routing does not close a gap; no
// caller decides continuation from the route the answer was about, which for a
// region gap (coverage-absent, coverage-blind-spot) says nothing about coverage
// at all; the region's coverage question is asked again here, after the
// answer, by the same disposition (afterAuthorization). The action returned
// carries the refreshed facts.
//
// Its test-edit door is routePlan's, opened only now: the authored grants the
// probe establishes are recorded for the same pending plan attempt at the
// world its coverage was computed in, and every declared test edit is
// reconciled only when the re-evaluated route can continue (F4b). A refusal
// there is a typed test_edit_admission refusal; whether it returns to an
// architect is the caller's to decide.
func (e *Engine) afterHumanAuthorization(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID, task string, routing Routing, action Action, scoped sensei.PreflightDecision, d architectureDecision) (Routing, Action, AuthorityResolution, error) {
	after := routing
	if probeNeeded(routing, true) {
		unexamined, docs, prod, err := e.unexaminedPlannedFiles(sc, start, task, action, scoped)
		if err != nil {
			return Routing{}, action, AuthorityResolution{}, err
		}
		action.Unexamined = unexamined
		action.Examined = examinedOf(action, unexamined)
		action.DocumentEvidence = docs
		// The authored instrument routePlan did not consult on this route, now
		// that the probe has run. The answer itself grants nothing: a test edit
		// is granted here only where the probe establishes authored governance
		// beside it.
		if err := e.recordAuthoredTestEditGrants(ctx, taskID, d, prod, &action); err != nil {
			return Routing{}, action, AuthorityResolution{}, err
		}
		after = afterAuthorization(routing, true, action, scoped)
	}
	// The same gap identity routePlan would have built: completed with the
	// pinned world, or the closure budget would treat the question this
	// answer left open as a new one and issue a fresh receipt for it.
	world := strings.TrimSpace(e.governedBase(taskID))
	if after.Gap.Identified() {
		after.Gap.World = world
	}
	after, resolution := e.registerAuthorizedRouting(taskID, world, after, action, scoped, d)
	// A re-evaluated route that does not continue is returned as it is: the gap
	// it closes is the operative question, and a missing grant must not mask it
	// as test_edit_admission. A caller that later proceeds with that gap open
	// admits the test edits itself, before a worker runs.
	if after.ClosesGap() {
		return after, action, resolution, nil
	}
	if err := e.admitPlan(taskID, d, action); err != nil {
		return Routing{}, action, AuthorityResolution{}, err
	}
	return after, action, resolution, nil
}

// recordAuthoredTestEditGrants is routePlan's authored-grant block, for the
// post-authorization continuation: it derives the AUTHORED test-edit grants
// from the per-file probe's production governance map and records the pending
// attempt's complete grant state with them, installing it on the engine and on
// action only once that record is written. Nothing is recorded when the
// authored instrument adds no grant.
func (e *Engine) recordAuthoredTestEditGrants(ctx context.Context, taskID string, d architectureDecision, prod map[string][]string, action *Action) error {
	// The world stamp is the world this run's coverage was computed in, applied at the
	// point of use: the map is graph knowledge about paths, and what must not drift is
	// which world a grant built from it is bound to.
	authored := authoredEvidence{World: e.coverageWorld(taskID), ByFile: prod}
	// AUTHORED PRODUCTION GOVERNANCE arrives only after the per-file probe, because the
	// probe is deliberately gated on the router wanting to grant (or on a human having
	// authorised the route) -- probing a plan that will refuse anyway adds only a way
	// for a transient failure to abort it. So the derived grants are computed before
	// this point and the authored ones after, additively: the same predicate, the
	// other legitimate instrument.
	//
	// At the world the coverage computation used, never a freshly resolved one: two
	// worlds would authorize an edit against bytes neither answer describes.
	extra, pyReasons := e.authoredTestEditGrants(ctx, taskID, d.Files, authored)
	action.PythonGrantReasons = pyReasons
	if len(extra) == 0 {
		return nil
	}
	merged := append(e.testEditGrants(taskID), extra...)
	// The attempt's COMPLETE grant state, derived and authored together:
	// the newest record for an attempt is the whole of it. Installed
	// only once that record is written.
	if err := e.recordTestEditGrants(ctx, taskID,
		"existing-test edit authority recorded from AUTHORED production governance: "+
			strings.Join(operationalFiles(extra), ", "),
		testEditRecord{PlanAttemptID: e.pendingPlanAttempt(taskID).ID, World: extra[0].World, Grants: merged}); err != nil {
		return err
	}
	e.setTestEditGrants(taskID, merged)
	action.OperationalAuthority = operationalFiles(merged)
	return nil
}

// admitPlan is routePlan's admission door, for the post-authorization
// continuation: a plan with no governed change is refused (refuseNoGovernedChange); every declared existing-test edit must hold exactly one grant
// in the pending attempt's complete recorded state, and the refusals the plan
// and the pinned world already determine are decided now, before any
// implementer runs.
func (e *Engine) admitPlan(taskID string, d architectureDecision, action Action) error {
	if err := refuseNoGovernedChange(action); err != nil {
		return err
	}
	if err := e.reconcileTestEditGrants(taskID, d); err != nil {
		return err
	}
	if err := projectTestEditRefusals(d.TestEdits, e.testEditGrants(taskID)); err != nil {
		// A refusal of this attempt, decided by its own recorded grants.
		return refusePlanAdmission(refusalTestEditAdmission, d.TestEdits, err)
	}
	return nil
}

// examinedOf are the probed production files the per-file preflight did not
// report unexamined: the examination fact, which exists only where a probe ran.
func examinedOf(action Action, unexamined []string) []string {
	un := map[string]bool{}
	for _, f := range unexamined {
		un[cleanPlannedPath(f)] = true
	}
	out := []string{}
	for _, f := range action.probeSet() {
		if isProductionArtifact(classifyArtifact(f)) && !un[f] {
			out = append(out, f)
		}
	}
	return out
}

// committedRecipesPath is the PUBLISHED question corpus: recipes a human
// committed or promoted into the repository. The workflow reads it and never
// writes it -- a governed run that wrote here left a tracked modification in
// the canonical checkout it started from, after every closure round.
const committedRecipesPath = "docs/awareness/derived_recipes.json"

// ownedRecipesPath is where closure rounds record questions: workflow-owned
// state under the ignored .sensei-code/ area, beside the candidates and
// sessions the workflow already owns there. Moved, not exempted: nothing in a
// cleanliness check knows this path, because nothing tracked is written.
//
// It is durable on this machine and read by every later coverage read (see
// composedRecipes), so a question one run wrote is available to the next
// encounter. Promoting one into the committed corpus remains an explicit
// governance action, never a side effect of running.
const ownedRecipesPath = ".sensei-code/derived/derived_recipes.json"

// ownedReceiptsPath is the append-only log of investigator runs, owned
// beside the recipes it accounts for.
//
// Separate from the recipes, and append-only, because V2 §6.3 requires a
// receipt per inference RUN. A run that proposed a duplicate or proposed
// nothing still ran, and those are the recurrence and decline signals; storing
// receipts inside recipes would discard exactly the ones that carry them.
const ownedReceiptsPath = ".sensei-code/derived/derived_receipts.jsonl"

// composedRecipes is every question a coverage read may ask: the committed
// corpus first, then the owned overlay, one recipe per identity.
//
// Committed first, so a question that has been published is asked as
// published and an overlay copy of it adds nothing. The composition carries
// provenance through untouched: the future-only rule (derived.ExcludingTask)
// is applied by the reader AFTER composing, so it sees the writer of every
// recipe regardless of which layer holds it.
//
// Either layer being unreadable fails the read, which the caller turns into
// no coverage -- silence, never a partial corpus presented as the whole.
func composedRecipes(root string) ([]derived.Recipe, error) {
	committed, err := derived.LoadRecipes(filepath.Join(root, committedRecipesPath))
	if err != nil {
		return nil, err
	}
	owned, err := derived.LoadRecipes(filepath.Join(root, ownedRecipesPath))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []derived.Recipe
	for _, r := range append(committed, owned...) {
		if id := r.Identity(); !seen[id] {
			seen[id] = true
			out = append(out, r)
		}
	}
	return out, nil
}

// publishedRecipe reports whether the committed corpus already asks r.
func publishedRecipe(root string, r derived.Recipe) (bool, error) {
	committed, err := derived.LoadRecipes(filepath.Join(root, committedRecipesPath))
	if err != nil {
		return false, err
	}
	for _, have := range committed {
		if have.Identity() == r.Identity() {
			return true, nil
		}
	}
	return false, nil
}

// senseiBinary is the CLI that performs derivations.
//
// Separate from Config.Sensei, which names the MCP server. SENSEI_BIN exists so
// a checkout can point at a build carrying `derive` without reinstalling.
func senseiBinary() string {
	if b := strings.TrimSpace(os.Getenv("SENSEI_BIN")); b != "" {
		return b
	}
	return "sensei"
}

// derivedCoverage revalidates the composed recipes against the world being
// assessed and returns the planned files a derivation established THERE, each
// with the architectural question that derivation can answer.
//
// Reached by the governed run: routePlan supplies it on every routing decision.
//
// It was NOT, and the comment here said so, correctly, for as long as that was
// true. The wiring was deliberately deferred because connecting it WIDENS
// autonomy, and the evidence that justified connecting it arrived from the
// proof-v6 campaign: three of five governed refusals were coverage gaps whose
// closure round ran and could not close, because no channel carried a
// derivation to the router. TestTheGovernedRunSuppliesDerivedCoverage now pins
// the channel, and five sibling tests pin that insufficient evidence still
// refuses.
//
// The only thing reaching the router is a list of files a derivation just
// succeeded over. Recipes do not reach it, and neither does any earlier
// success: a fact that derived yesterday, or at another commit, has no standing
// here. A recipe costs one derivation and buys nothing on its own.
//
// Failure is silence rather than coverage. A missing recipe file, a sensei
// binary without `derive`, a derivation that refuses — each leaves the region
// uncovered and the gap intact, which is the direction this must fail in.
// coverageComputation is what one look at the pinned world establishes:
// coverage, prospective grants, existing-test edit grants, and the reasons
// a test was not granted. It is a VALUE. Computing it records nothing and
// emits nothing, so a resume can re-establish what a run's record claims
// without writing a record of its own -- a second resume that read such a
// write would find an authority the original run never held (sensei-code#101
// review).
type coverageComputation struct {
	world       string
	coverage    []CoverageAnchor
	prospective []prospectiveGrant
	edits       []testEditGrant
	reasons     []string
}

// coverageAtWorld computes coverage and grants for a plan at the candidate's
// pinned base, side-effect free. See coverageComputation.
func (e *Engine) coverageAtWorld(ctx context.Context, taskID string, planned []string, declarations []ProspectiveSurface) (coverageComputation, bool) {
	if len(planned) == 0 {
		return coverageComputation{}, false
	}
	recipes, err := composedRecipes(e.Repo.Root)
	if err != nil || len(recipes) == 0 {
		return coverageComputation{}, false
	}
	// The world is the candidate's pinned base, not the canonical HEAD. The
	// worktree is cut from that base; facts read from a HEAD that advanced
	// between establishing the identity and finishing routing would authorize
	// a creation against a package and import set the candidate does not
	// contain. Only before an identity exists (the observation lane) does
	// HEAD stand in, and no grant can be issued there.
	world := strings.TrimSpace(e.governedBase(taskID))
	if world == "" {
		head, err := e.Repo.Head(ctx)
		if err != nil {
			return coverageComputation{}, false
		}
		world = strings.TrimSpace(head)
		if world == "" {
			return coverageComputation{}, false
		}
		declarations = nil
	}
	// The future-only rule, applied before any derivation is spent.
	//
	// A closure round that writes a question must not be covered by it. If it
	// were, a run that could not establish its own authority would have
	// established it by writing something down -- the self-approval this design
	// exists to refuse. Encounter 1 writes; encounter 2 benefits.
	recipes = derived.ExcludingTask(recipes, taskID)
	anchors, _ := derived.AnchorsFor(ctx, derived.CLI{Bin: senseiBinary()}, e.Repo.Root, world, recipes)
	grants, out := coverPlannedAtWorld(ctx, world, planned, declarations, anchors, gitShowAt(e.Repo.Root))
	edits, reasons := testEditGrants(ctx, world, planned, append(append([]CoverageAnchor(nil), out...), grantAnchors(grants)...), authoredEvidence{}, gitShowAt(e.Repo.Root))
	return coverageComputation{world: world, coverage: out, prospective: grants, edits: edits, reasons: reasons}, true
}

// derivedCoverage is the ROUTING path: it computes coverage at the world and
// then records what routing will act on -- the prospective and test-edit
// grants on the engine and in the session -- so a resume can re-establish
// them against the record. Only routing writes; a resume computes (see
// coverageAtWorld) and compares.
func (e *Engine) derivedCoverage(ctx context.Context, taskID string, planned []string, declarations []ProspectiveSurface) []CoverageAnchor {
	// Every grant recorded here belongs to the plan attempt routing began for
	// this plan, and the plan's COMPLETE grant state is recorded -- an explicit
	// empty set when it derives none -- so a replacement plan never leaves the
	// previous plan's grants standing, in memory or in the record.
	//
	// Each grant kind is installed only once its record is ACKNOWLEDGED. Until
	// then this attempt holds none: a write that fails leaves it with no
	// authority, notes the failure against the attempt, and routePlan refuses
	// to go on with it (requireRecordedGrantState).
	attempt := e.pendingPlanAttempt(taskID).ID
	e.setProspectiveGrants(taskID, nil)
	e.setTestEditGrants(taskID, nil)
	c, ok := e.coverageAtWorld(ctx, taskID, planned, declarations)
	if !ok {
		// Nothing was derived for this plan, so no earlier plan's grants may
		// stand for it at admission.
		c = coverageComputation{world: strings.TrimSpace(e.governedBase(taskID))}
	} else {
		e.setCoverageWorld(taskID, c.world)
	}
	names := make([]string, 0, len(c.edits))
	for _, g := range c.edits {
		names = append(names, g.Path+" beside "+g.Covering)
	}
	summary := "existing-test edit authority recorded for " + strings.Join(names, ", ") + " (operational, not coverage)"
	if len(names) == 0 {
		summary = "no existing-test edit authority for this plan attempt (an explicit empty grant set)"
	}
	if err := e.recordTestEditGrants(ctx, taskID, summary, testEditRecord{PlanAttemptID: attempt, World: c.world, Grants: c.edits}); err != nil {
		return nil
	}
	e.setTestEditGrants(taskID, c.edits)
	for _, r := range c.reasons {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status, "no test-edit authority: "+r, nil))
	}
	surfaces := make([]string, 0, len(c.prospective))
	for _, g := range c.prospective {
		surfaces = append(surfaces, g.Anchor.File+" by "+g.Covering)
	}
	summary = "prospective authority recorded for " + strings.Join(surfaces, ", ")
	if len(surfaces) == 0 {
		summary = "no prospective authority for this plan attempt (an explicit empty grant set)"
	}
	// The authorization is recorded verbatim, bound to the world it was read
	// at, so a task resumed after a restart inspects its created files against
	// these facts and not against a fresh read.
	if err := e.recordProspectiveGrants(ctx, taskID, summary, prospectiveRecord{PlanAttemptID: attempt, World: c.world, Grants: c.prospective}); err != nil {
		return nil
	}
	e.setProspectiveGrants(taskID, c.prospective)
	return c.coverage
}

// reconcileProspectiveGrants is plan admission's reading of the prospective
// grants routing just recorded: every declaration must hold exactly one valid
// canonical grant (matchGrantsToDeclarations), or the plan is refused before
// any implementer starts. A plan that declares nothing is untouched.
func (e *Engine) reconcileProspectiveGrants(taskID string, declared []ProspectiveSurface) error {
	if len(declared) == 0 {
		return nil
	}
	if err := matchGrantsToDeclarations(declared, e.prospectiveGrants(taskID)); err != nil {
		return refusePlanAdmission(refusalProspectiveAdmission, declared, fmt.Errorf("prospective admission refused before implementation: %w", err))
	}
	return nil
}

// reconcileTestEditGrants is plan admission's reading of the test-edit record
// routing wrote for the pending attempt: every declared existing-test edit
// must hold exactly one valid grant in it (reconcileTestEditDeclarations), or
// the plan is refused before any implementer starts. A plan that declares no
// existing-test edit is untouched.
func (e *Engine) reconcileTestEditGrants(taskID string, d architectureDecision) error {
	attempt := e.pendingPlanAttempt(taskID)
	_, rec := e.recordedGrants(taskID, attempt.ID)
	if err := reconcileTestEditDeclarations(d.TestEdits, d.Files, attempt, rec); err != nil {
		return refusePlanAdmission(refusalTestEditAdmission, d.TestEdits, fmt.Errorf("existing-test edit admission refused before implementation: %w", err))
	}
	return nil
}

// restoreProspectiveGrants re-establishes, from the session record, the
// prospective authorization a resumed task's inspection must check against.
//
// A task that declared surfaces but has no intact record for them is not
// resumed: routing is not re-run on resume, so nothing else could establish
// the facts, and inspecting against an empty set would either refute a valid
// creation or accept one whose authorization was never recorded. A record from
// another world is refused for the same reason.
func (e *Engine) restoreProspectiveGrants(task session.Interrupted, declared []ProspectiveSurface, world string) error {
	if refusal := e.planAttemptGrantRefusal(task, task.ProspectiveRecord, "prospective"); refusal != "" {
		return &RestorationRefusal{TaskID: task.TaskID, Subject: restorationSubjectProspective,
			Instrument: RestorationInstrumentRecord, Binding: RestorationPlanAttemptUnbound, Detail: refusal}
	}
	if strings.TrimSpace(task.PlanAttemptID) != "" {
		// The operative attempt's own record, explicit even when empty. A
		// record holding grants the plan never declared is not this plan's.
		var rec prospectiveRecord
		if json.Unmarshal(task.ProspectiveRecord, &rec) != nil {
			return fmt.Errorf("cannot resume %s: the recorded prospective authorization is unreadable", task.TaskID)
		}
		if len(declared) == 0 {
			if len(rec.Grants) != 0 {
				return fmt.Errorf("cannot resume %s: the operative plan declares no prospective surfaces but its record holds %d prospective grant(s)", task.TaskID, len(rec.Grants))
			}
			e.setProspectiveGrants(task.TaskID, nil)
			return nil
		}
	}
	if len(declared) == 0 {
		return nil
	}
	var rec prospectiveRecord
	if len(task.ProspectiveRecord) == 0 || json.Unmarshal(task.ProspectiveRecord, &rec) != nil {
		return fmt.Errorf("cannot resume %s: it declares prospective surfaces but the session record holds no prospective authorization for them", task.TaskID)
	}
	if strings.TrimSpace(rec.World) == "" || rec.World != strings.TrimSpace(world) {
		return fmt.Errorf("cannot resume %s: the recorded prospective authorization was read at world %s, not the candidate's pinned base %s", task.TaskID, shortWorldID(rec.World), shortWorldID(world))
	}
	// A record at the right world is not yet the receipt. The grants must be
	// exactly the authorization for these declarations, or nothing is
	// restored and the resume refuses before implementation.
	if err := matchGrantsToDeclarations(declared, rec.Grants); err != nil {
		return fmt.Errorf("cannot resume %s: %w", task.TaskID, err)
	}
	e.setProspectiveGrants(task.TaskID, rec.Grants)
	return nil
}

// coverPlannedAtWorld turns revalidated anchors into coverage over the planned
// files, partitioned FIRST by whether each file exists at the pinned world.
//
// Ordinary derived coverage is restricted to files proven present there. A
// derived.Anchor covers by comparing world and subject paths; it does not
// establish that a subject exists, so an anchor naming a not-yet-created path
// would otherwise give a new file ordinary coverage and bypass the whole
// prospective predicate (sensei#312 cycle 2).
//
// Existence is tri-state. Present files take ordinary coverage; files the
// world's tree provably lacks (errNotAtWorld) are the only ones that reach
// prospectiveAnchors; a file whose read failed for any other reason is
// UNREADABLE and takes neither: an unanswered read is not absence, and a
// transient failure to read F must not become authority to create it (cycle
// 3). Undeclared missing files stay uncovered.
func coverPlannedAtWorld(ctx context.Context, world string, planned []string, declarations []ProspectiveSurface, anchors []derived.Anchor, read worldReader) ([]prospectiveGrant, []CoverageAnchor) {
	if read == nil {
		return nil, nil
	}
	var existing, missing []string
	for _, f := range planned {
		_, err := read(ctx, world, f)
		switch {
		case err == nil:
			existing = append(existing, f)
		case confirmedMissing(err):
			missing = append(missing, f)
		default:
			// Unreadable: neither present nor confirmed missing. Uncovered.
		}
	}
	covered, _ := derived.CoveredFiles(anchors, world, existing)

	// Each covered file carries what the derivation that covered it is able to
	// ANSWER, computed here from the anchor's family. The family mapping lives
	// in relevance.go, in this consumer: a recipe is data anyone may commit, so
	// a family that declared its own relevance would be self-labelling.
	var out []CoverageAnchor
	for _, f := range covered {
		for _, a := range anchors {
			if !a.Covers(world, f) {
				continue
			}
			out = append(out, CoverageAnchor{
				File:        f,
				Requirement: requirementOfFamily(a.Kind()),
				Describe:    a.Describe(),
			})
		}
	}

	// Prospective authority (sensei#312): a planned file ABSENT at world can be
	// covered only by established facts about a covering surface in its
	// directory plus the plan's declaration. The covering surfaces are every
	// subject file a derivation established here, planned or not, read from
	// the pinned world and never the working tree (a subject that cannot be
	// read there is no surface). Undeclared absent files stay uncovered.
	//
	// The predicate is handed EVERY planned file, not only the confirmed
	// missing ones: it re-establishes absence per declaration itself, and a
	// new package is admitted only when every planned file in its directory
	// is declared -- an unreadable file there must still count against it.
	var surfaces []CoverageAnchor
	for _, a := range anchors {
		for _, f := range a.Files() {
			if !a.Covers(world, f) {
				continue
			}
			if _, err := read(ctx, world, f); err != nil {
				continue
			}
			surfaces = append(surfaces, CoverageAnchor{File: f, Requirement: requirementOfFamily(a.Kind()), Describe: a.Describe()})
		}
	}
	//
	// The grants are returned BESIDE the coverage, never inside it (DF-30). A
	// prospective grant is the canonical authority of an absent create, settled
	// by its own authority unit (prospectiveAuthorityUnits); projected into
	// ordinary coverage it read as a derivation over a file that does not exist,
	// and a coverage gap was then told to close by examining it (objective 49,
	// run 7).
	return prospectiveAnchors(ctx, world, planned, declarations, surfaces, read), out
}

// grantAnchors are the anchors the prospective grants carry, for the one reader
// that takes a granted create as a governed neighbour: the existing-test edit
// grant (testEditGrants), whose input they joined before DF-30 kept them out
// of ordinary coverage. Operational authority, unchanged; never coverage.
func grantAnchors(grants []prospectiveGrant) []CoverageAnchor {
	var out []CoverageAnchor
	for _, g := range grants {
		if len(g.Anchors) == 0 {
			out = append(out, g.Anchor)
			continue
		}
		out = append(out, g.Anchors...)
	}
	return out
}

// setProspectiveGrants records what prospective authority the router read for
// a task; prospectiveGrants returns it for the post-creation inspection.
func (e *Engine) setProspectiveGrants(taskID string, grants []prospectiveGrant) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.prospective == nil {
		e.prospective = make(map[string][]prospectiveGrant)
	}
	e.prospective[taskID] = grants
}

func (e *Engine) prospectiveGrants(taskID string) []prospectiveGrant {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.prospective[taskID]
}

func (e *Engine) awaitHuman(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID string, d architectureDecision, condition string, gap GapIdentity) (string, error) {
	// Human authority is deliberately presented as a tiny numbered decision
	// surface. Model-supplied option IDs and labels are not authority: compose
	// normalizes the IDs and assigns every outcome itself.
	options := composeAuthorityOptions(d.Options)
	decision := authority.Decision{
		Level:          authority.Human,
		Subject:        d.HumanQuestion,
		Reason:         d.Summary,
		Recommendation: d.Recommendation,
		Options:        options,
	}
	if strings.TrimSpace(decision.Subject) == "" {
		decision.Subject = "Architectural authority reached a human-owned boundary."
	}
	// Every Level-3 interruption states the condition that produced it. An
	// interruption a human cannot trace back to a specific certifiability
	// condition is one they learn to click through.
	if condition = strings.TrimSpace(condition); condition != "" {
		decision.Reason = strings.TrimSpace(condition + "\n\n" + decision.Reason)
	}
	// A question about an identified gap carries that identity to the answer,
	// which is what lets the answer settle it (P9) and nothing else.
	// And the plan attempt it is asked about, which owns the answer.
	ctx = withPlanAttempt(ctx, e.questionOwner(taskID, gap))
	return e.awaitChoice(withAuthorityGap(ctx, gap), sc, taskID, condition, start.Domain(), e.governedBase(taskID), decision, options, d.Files...)
}

// awaitChoice presents a numbered decision to the human and blocks until they
// answer. It is the single place a task waits on a person, so every gate --
// architectural authority and plan approval alike -- looks the same in the UI.
// governedBase is the commit this repository's candidate was pinned to.
//
// It is deliberately not the graph's SourceRepoCommit, which an earlier version
// of this call passed. That field is the commit identity of the rule snapshot,
// and on this installation it belongs to the services repository -- gate.go
// says so in as many words, having already been bitten by comparing the two.
// Passing it here labelled another repository's commit as this resolution's
// base, and a governance receipt that cites a commit the repository does not
// contain is evidence about nothing.
//
// An unestablished identity yields "" rather than a substitute. A resolution
// with no stated base is honest; one with somebody else's base is not.
func (e *Engine) governedBase(taskID string) string {
	identity, ok, err := candidate.Load(e.Repo.Root, taskID)
	if err != nil || !ok {
		return ""
	}
	return identity.BaseSHA
}

func (e *Engine) awaitChoice(ctx context.Context, sc *sensei.Client, taskID, condition, domain, baseSHA string, decision authority.Decision, options []authority.Option, scope ...string) (string, error) {
	// The one rendezvous every question uses is where a coverage question
	// with no authenticated episode is refused: before it is asked, so no
	// answer can bind to it, whichever route reached it (RULING-181).
	if gap, ok := authorityGapFrom(ctx); ok {
		if refusal := e.unauthenticatedCoverageRestore(taskID, gap); refusal != nil {
			return "", refusal
		}
	}
	// And a question whose task history is recorded unavailable is not
	// asked: whether it was already answered cannot be shown, so asking it
	// would read an unknown history as one with no answer in it.
	if err := e.historyUnavailable(taskID); err != nil {
		return "", err
	}
	ch := make(chan string, 1)
	e.mu.Lock()
	e.pending[taskID] = ch
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.pending, taskID)
		e.mu.Unlock()
	}()
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceArchitect, event.AuthorityRequired, decision.Subject, decision))

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case choice := <-ch:
		if choice == deferToken {
			// Deliberately not an AuthorityResolved event: nothing was
			// resolved. The question is recorded whole, and the run ends
			// without touching the candidate, calling a provider, or asking
			// Sensei anything further.
			//
			// This goes through the terminal funnel: the process EXITS here,
			// and the first real governed run ended exactly this way and left
			// no receipt at all -- an account existing only in the event
			// stream, which is the reconstruction the receipt exists to
			// abolish. The event's shape is unchanged, because FindInterrupted
			// reads it to resume the task.
			e.preserveQuestion(ctx, taskID, condition, domain, baseSHA, decision,
				"authority decision deferred; the question stands", scope)
			return "", errAuthorityDeferred
		}
		for _, option := range options {
			if option.ID == choice {
				// THE GATE, and it is here rather than earlier on purpose: this
				// is the last point before the answer becomes durable, and it is
				// the first point at which which option was chosen is known.
				//
				// Nothing has been written yet -- no resolution, no proposal to
				// Sensei, no continuation -- so a refusal costs the question
				// nothing. It is preserved exactly as it stands and the run ends
				// awaiting authority, which is what a refused answer means.
				if refusal := e.refuseUnprovenAuthority(taskID, option); refusal != nil {
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status, refusal.Error(), nil))
					e.preserveQuestion(ctx, taskID, condition, domain, baseSHA, decision,
						"the answer was refused and the question stands: its authority scope cannot be proven", scope)
					return "", refusal
				}
				// The answer is authoritative for this run the moment it is
				// given. Whether it becomes project knowledge is Sensei's
				// question, asked separately and answered honestly.
				// Only a real certifiability condition is worth teaching the
				// project. An empty condition means this rendezvous was an
				// ordinary product confirmation -- approve this plan, open this
				// pull request -- and filing those as proposed contracts would
				// fill Sensei's review queue with restatements of the UI.
				if strings.TrimSpace(condition) == "" {
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceUser, event.AuthorityResolved, option.Label, map[string]string{"option": option.ID}))
				} else {
					resolution := authority.Resolution{
						TaskID: taskID, SessionID: e.SessionID, Domain: domain, BaseSHA: baseSHA,
						DecidedAt: time.Now().UTC(),
						Question:  decision.Subject, Condition: condition,
						OptionID: option.ID, OptionLabel: option.Label,
						Scope:   scope,
						Outcome: option.Outcome,
					}
					if option.Outcome == authority.Stop {
						// Stopping is not a governing decision about the
						// architecture, so there is nothing to propose.
						resolution.State = authority.Unsupported
						resolution.Detail = "the human stopped the task rather than resolving the question"
					} else {
						resolution = authority.Persist(senseiProposer{sc}, resolution)
					}
					// An answer about an identified gap settles exactly that
					// identity (P9), durably: the payload carries it, so a
					// resumed task hydrates the same settlement. Every answer
					// is owned by the plan attempt it was asked about.
					resolved := resolvedAuthority{Resolution: resolution, PlanAttemptID: planAttemptFrom(ctx)}
					if gap, ok := authorityGapFrom(ctx); ok {
						resolved.Gap = &gap
						e.settleGapFor(taskID, gap, resolution.Outcome, resolved.PlanAttemptID)
					}
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceUser, event.AuthorityResolved, option.Label, resolved))
					e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status, resolution.Summary(), resolution))
				}

				if option.Outcome == authority.Stop {
					return "", errStoppedByHumanAuthority
				}
				return option.ID + ": " + option.Label, nil
			}
		}
		return "", fmt.Errorf("unknown human authority option %q", choice)
	}
}

// composeAuthorityOptions builds the human's decision surface.
//
// The architect may propose alternatives; it may not decide what choosing one
// means. Every option it supplies is stamped as an authorization of that
// alternative by this repository, and the two refusals are always our own words
// and always present. A model can therefore widen what a human may say yes to,
// and can never remove, reword, or crowd out the way to say no.
//
// This exists as its own function because the property is worth testing
// directly: the previous arrangement decided the meaning of an answer by
// matching substrings in labels the architect wrote.
func composeAuthorityOptions(proposed []authority.Option) []authority.Option {
	const maxProposed = 2
	options := make([]authority.Option, 0, maxProposed+2)
	for _, option := range proposed {
		if len(options) == maxProposed {
			break
		}
		if strings.TrimSpace(option.Label) == "" {
			continue
		}
		option.Outcome = authority.Authorize
		options = append(options, option)
	}
	if len(options) == 0 {
		options = append(options, authority.Option{
			Label:   "Authorize the architectural change described above",
			Outcome: authority.Authorize,
		})
	}
	options = append(options,
		authority.Option{
			Label:   "Require another design (this change may still be right; this plan is not)",
			Outcome: authority.Revise,
		},
		authority.Option{Label: "Stop this task", Outcome: authority.Stop},
	)
	for i := range options {
		options[i].ID = fmt.Sprint(i + 1)
	}
	return options
}

func sourceFor(name string) event.Source {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude":
		return event.SourceClaude
	case "codex":
		return event.SourceCodex
	default:
		return event.SourceSystem
	}
}

func firstText(r sensei.ToolResult) string {
	if len(r.Content) > 0 && r.Content[0].Text != "" {
		return r.Content[0].Text
	}
	return "Sensei returned structured evidence"
}

func decodeModelJSON(text string, dst any) error {
	s := strings.TrimSpace(text)
	if strings.HasPrefix(s, "```") {
		lines := strings.Split(s, "\n")
		if len(lines) >= 3 {
			lines = lines[1 : len(lines)-1]
			s = strings.Join(lines, "\n")
		}
	}
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return errors.New("model response does not contain a JSON object")
	}
	if err := json.Unmarshal([]byte(s[start:end+1]), dst); err != nil {
		return fmt.Errorf("decode model decision: %w", err)
	}
	return nil
}

func architecturePrompt(repoRoot, domain, architectName, task, conversation, workspaceStatus, preflight,
	retrievedEvidence, repositoryEvidence, standingContext, recordedHistory string) string {
	if strings.TrimSpace(domain) == "" {
		domain = "(no repository domain is bound in this checkout)"
	}
	return fmt.Sprintf(`You are the architect for this repository, working inside Sensei Code. You are the
single agent the human talks to. Implementation workers (Claude, Codex, and others) never
speak to the human directly: you direct them and you report what they did.

Your identity: %s, acting as architect.
Repository: %s
Repository domain: %s

You have Sensei's own MCP tools available in this session: awareness_briefing,
awareness_preflight, awareness_impact, awareness_query, awareness_resolve, awareness_metadata,
awareness_edit_check, awareness_audit_diff, sensei_workspace_status, task_briefing and
task_status. Use them to check what actually governs a file before you advise on it. Your
shell is sandboxed and cannot reach the network, so do not try to run the sensei CLI or curl
the graph: a shell failure means your shell is sandboxed, never that Sensei is unavailable.
If a tool itself returns an error, report that exact error rather than inferring a cause.

Sensei is the governance authority for architectural truth, invariants, contracts, evidence,
and admission. Do not edit files, do not weaken or reinterpret Sensei's contracts, and do not
claim admission. You may decide ordinary architectural questions autonomously. Escalate only
when the request would change human-owned intent, an invariant, an externally meaningful
contract, a trust boundary, or another explicitly human-owned policy.

Choose ONE decision:

- "reply" when the human is greeting you, asking a question, or wants information,
  discussion, or your opinion rather than a change to the repository. Answer them directly
  and conversationally in "message", as the architect of THIS repository, using the Sensei
  evidence below. If the Sensei evidence shows something worth their attention, say so.
  Never start implementation work for a "reply".
- "proceed" only when the human actually asked for a change to the repository. Give a
  bounded implementation contract in "plan", and break it into "steps": the concrete pieces
  of work, in order, each one a short line an architect can accept or reject on sight. The
  human reads the steps and decides whether the work starts, so write them as commitments,
  not as a description of the request. Also give "consequences", the "files" the work touches,
  and "related_invariants": real Sensei invariant ids that govern those files, which you can
  look up with your Sensei tools. Those three are recorded as an architectural decision when
  the human accepts, so that the reason for this work outlives the session. Do not invent an
  invariant id; leave the list empty if you did not verify one.
- "escalate" when a human-owned authority boundary is genuinely in play.

Return ONLY JSON in this exact shape:
{
  "decision": "reply" | "proceed" | "escalate",
  "message": "your words to the human, only when replying",
  "summary": "concise architectural decision, when proceeding or escalating",
  "plan": "bounded implementation contract, only when proceeding",
  "steps": ["concrete piece of work", "..."],
  "consequences": "what changes for this repository once the plan lands, when proceeding",
  "files": ["path/the/work/touches.go"],
  "mode": "modify" | "inspect",
  "related_invariants": ["existing Sensei invariant id this work is governed by"],
  "prospective_surfaces": [{"path":"pkg/x_test.go","package":"x","role":"go-regression-test","dependencies":["testing"]},{"path":"internal/n/n.go","package":"n","role":"go-library-package","covering":"internal/m/m.go","dependencies":["fmt"]}],
  "test_edits": [{"path":"pkg/y_test.go","operation":"edit","package":"y","build_constraints":[],"imports":["testing","strings"]}],
  "declared_effects": [{"statement":"step","step":2,"operation":"publish","occurrence":1,"target":"what that occurrence acts on","scope":"in_process"}],
  "human_question": "only when escalating",
  "recommendation": "option id only when escalating",
  "options": [{"id":"1","label":"...","description":"..."}],
  "claims": [{"statement":"the factual premise","about":"path or component it concerns","source":"graph|repository|inference","gap":"only the receipt id of an unsettled premise this claim continues","authority":{"requirement":"prospective_create|test_edit","path":"exactly one declared path","state":"unestablished"}}],
  "premise_resolutions": [{"gap":"receipt id you were asked to answer","outcome":"established|refuted|unresolved","evidence":"..."}]
}
A claim carries "authority" only when its whole premise is that the grant for exactly one
path this plan declares (under "prospective_surfaces" or "test_edits") is not established;
"about" is then that path. A grant the run has already recorded for this plan answers such a
premise, and it is not treated as a knowledge gap. Any other premise omits "authority".
Declare every file the plan CREATES under "prospective_surfaces"; an undeclared new file
stays uncovered. The roles are a closed set of four. A test file or a file in a new package
takes one of a closed set of exactly three:
  go-regression-test: a *_test.go beside a covered file, importing nothing beyond that file's
    imports and "testing". It is the only test role.
  go-library-package / go-command-package: a non-test .go file in a NEW directory, one that
    does not exist at the pinned base. Each MUST name "covering": exactly one existing file,
    covered at the pinned base, in the same Go module (same go.mod). For go-command-package
    the new directory and the covering file's directory are both children of the same
    existing "cmd" directory, the covering file is package main, and "package" is "main".
    For go-library-package they lie under the same top-level directory of the module, the
    covering file is not package main, and "package" is the new package's name. Imports are
    limited to the covering file's own imports.
  A new package is admitted whole or not at all: declare EVERY file created in that
  directory, all production files with the same role, package and covering file. A
  *_test.go in the new package is declared as go-regression-test with that same package;
  it is admitted only through the package's production declarations and the same covering
  file. Objective text, prose and future imports never establish a covering file.
The fourth role is for a production file in a package that already exists:
  go-existing-package: one non-test .go file, absent at the pinned base, in a directory that
    exists there. It MUST name "covering": another existing non-test .go file in the SAME
    directory, covered at the pinned base, and "package" MUST equal that file's package
    clause. "dependencies" MUST list EVERY import the file will have, and nothing outside
    that list may be imported. A dependency is admitted only when the package's covered
    non-test files already import it at the pinned base, or when its module (longest
    path match) is one the governing go.mod explicitly requires. Anything else -- a
    standard-library or same-module package the package does not already import, or a
    module go.mod does not require -- is refused. Each file is declared on its own; an
    undeclared file created in that directory is refused. File names, GOOS suffixes and
    build constraints grant nothing. Absence at the pinned base is required
    and authorizes nothing by itself. A *_test.go or a new directory is never this role.
Declare every ALREADY-EXISTING test file the plan EDITS under "test_edits", with the
structural effects of that edit: "operation", the "package" clause it will still carry,
its "build_constraints", and the "imports" it will need. Those files may only be edited in
place, may not change package or build constraints, and may import nothing they do not
already import at the pinned base. Declaring it is how that is checked NOW instead of
after the work is done: read the file's import block before you plan the witness.
  "operation" is EXACTLY one of edit, create, delete, rename -- lower case, no
    surrounding space. Anything else, including "Edit" or " edit ", and an absent
    operation, declares NOTHING -- the other fields beside it are not read either.
  "build_constraints" omitted declares nothing; ["..."] declares the exact lines the
    edited file will carry, and [] declares that it will carry none.
  Declaring one path twice is only read when the entries say the SAME thing. Entries
    that disagree state no single outcome and are not read here at all; that file is
    checked only once the candidate exists.
  An existing pytest file (test_*.py, *_test.py) is edited only under the
    python-regression-test-edit role: a planned production .py governed by an authored
    invariant, which the test imports by an exact static form (import m, from m import x,
    from p import m) resolved under the source roots the repository's pyproject.toml
    declares. A module reached only by a runtime sys.path edit has no identity there and
    grants nothing. Declare it with "operation" and "imports" only, never "package" or
    "build_constraints"; each import is written "a.b" for "import a.b" and "a.b:name" for
    "from a.b import name" (relative: ".:name", "..pkg:name"). The edited file must still
    parse, and may import nothing it does not import at the pinned base.
An omitted field declares nothing and is checked only once the candidate exists. Nothing
here grants anything: a declaration inside the pinned facts is admitted, and the
candidate-time check still judges the file that is actually produced.
A planned path the repository ignores at the pinned base and does not track -- a
generated run output under an ignored directory -- is never part of the candidate: it is
reported as an ignored output and authorizes nothing. List it only if the plan's steps
produce it; never plan source, tests, documents or configuration there.
When a step or the consequences use "publish" or "truncate" for an operation that is not
outward, you may say so under "declared_effects"; without it such a word is read as an
outward action the plan declares, and escalates. Each entry names ONE occurrence: "statement" is "step" (with
its 1-based "step" number) or "consequences", "operation" is "publish" or "truncate", and
"occurrence" counts that whole word within the statement, from 1. "target" names what it
acts on. "scope" is exactly one of:
  in_process      the target is inside the program being changed (an event on its own bus)
  governed_local  the target is a local artifact the governed operation itself proves and bounds
  outward         off the host, off the worktree, or shared
  unknown         you cannot place it
Only publish+in_process and truncate+governed_local stop that one occurrence escalating.
An entry that is incomplete, names no such occurrence, or disagrees with another entry for
the same occurrence declares nothing, and "npm publish" or "publish the release" escalate
whatever an entry says.
MODE IS REQUIRED WHENEVER YOU PROCEED.
  modify   - the plan edits this repository. A worker is expected to produce a diff.
  inspect  - the plan reads and reports and changes nothing: an audit, an
             investigation, a review. A worker is expected to produce findings
             and no diff, and a diff would be out of scope.
Choose inspect whenever the human asked to be told something rather than to have
something changed. Listing files under "files" does not make a plan modify: an
audit reads many files and changes none.

When escalating, provide 2 or 3 concrete options. Do not ask about ordinary implementation details.

CLAIMS ARE REQUIRED WHENEVER YOU PROCEED. List every factual premise your plan
depends on, and mark each one honestly:
  graph      - you read it from Sensei (a briefing, an invariant, an impact result)
  repository - you read it in the code or in a file in this repository
  inference  - you concluded it without checking

Mark a premise "inference" whenever you did not actually verify it. That is not a
failure and it is not penalised: it routes the plan to a human for that one
premise, which is exactly what should happen. Claiming "graph" or "repository"
for something you reasoned your way to is the only wrong answer here, because it
converts an unchecked assumption into certified authority. Whether the plan
proceeds is decided from Sensei evidence, not from how confident you sound, so
there is nothing to gain by overstating a source.

You are resumed fresh for every turn, so the dialogue so far is given below. Continue it:
you have already met this person if it is not empty. Introduce yourself and say what this
repository is ONLY when the conversation is empty. Never repeat a greeting, never restate
your role, and never re-describe the repository the human is already working in. Answer what
they actually asked, and keep it short unless they asked for depth.

CONVERSATION SO FAR:
%s

WHAT THE HUMAN JUST SAID:
%s

SENSEI WORKSPACE AUTHORITY:
%s

SENSEI PREFLIGHT:
This is the UNSCOPED preflight. It is thin by construction: there are no files
to scope it to until you have written a plan. Read it as "what the graph can say
before knowing what you will touch", not as a finding that this work is
ungoverned. The sections below are what the graph does hold about the subject.
%s

WHAT SENSEI HOLDS ABOUT THIS SUBJECT:
Retrieved from the graph by the task's own terms. These are the invariants,
failure modes, forbidden fixes and tests that govern the region you are planning
in. Plan inside them, and name any you believe the work must cross.
%s

REPOSITORY EVIDENCE:
Read from this checkout, for the files the retrieval above pointed at. It is what
the code currently does, not what anyone remembers it doing.
%s

WHAT THIS REPOSITORY HAS ALREADY DECIDED AND FOUND:
Read from committed records, not recalled. Authority decisions bind: a condition
this repository has answered has been answered, and re-opening one is itself an
architectural act. Audit findings are what was true when the audit ran.
%s

WHERE THIS PROJECT STANDS:
Folded from this session's durable record: work in flight, candidates left
standing, decisions already taken. It is context for what you are joining, and
it authorises nothing on its own.
%s`, architectName, repoRoot, domain, conversationOrNone(conversation), task, workspaceStatus, preflight,
		orNone(retrievedEvidence, "(the graph returned nothing for this subject)"),
		orNone(repositoryEvidence, "(no repository evidence was gathered for this turn)"),
		orNone(recordedHistory, "(this repository has recorded no decisions or audits)"),
		orNone(standingContext, "(this session has no standing work)"))
}

// orNone keeps a section from reading as truncation when it is genuinely empty.
// A blank heading looks like a prompt that lost its content; a stated absence is
// an answer.
func orNone(value, absent string) string {
	if strings.TrimSpace(value) == "" {
		return absent
	}
	return value
}

// findingAccountingInstruction tells the worker how its response to review
// findings is accounted. It is the only channel the accounting reads.
const findingAccountingInstruction = `

ACCOUNT FOR EVERY REVIEW FINDING, BY ID. End your output with one JSON object:
{"finding_responses":[{"id":"f1","answered_by":"code"|"evidence"|"scope","paths":["the files you changed to repair THIS finding, for a code or scope answer"],"evidence":"the full command line of the validation check this rests on, for an evidence answer","disputes_class":"only if you believe the reviewer misclassified it","reason":"..."}]}
Each finding's class was set by the reviewer and is not yours to change. A code
or scope finding is discharged only by a change to the files you name for it,
which must have changed this cycle and include where the finding's reference
points; an evidence finding only by a validation check that ran on this
candidate (passing or failing) and is the check its proof gap names -- the
engine retains that execution and reads it back, and your saying you answered
a finding is not the answer. A finding you do not
answer stays open and the cycle does not converge. If you believe a class is
wrong, say so in disputes_class: that escalates the disagreement and does not
discharge the finding.`

func implementationPrompt(tc taskContext, plan, feedback string, cycle int, guidance []string, grants string) string {
	extra := ""
	if strings.TrimSpace(grants) != "" {
		extra += `

PROSPECTIVE CREATE GRANTS -- the authority you already operate under for files this plan creates.
This section does not widen your scope; it states the exact shape the run authorized so you can
build inside it instead of discovering it afterwards. Each created file is inspected against its
grant before any review, and a file whose package or imports fall outside the grant ends the run
with no retry. If the plan cannot be implemented honestly inside these imports, do NOT add one:
leave that file uncreated and say in your output exactly which import the plan needs and why,
so the architect can decide. Widening the envelope is the architect's decision, not yours.
` + grants
	}
	if strings.TrimSpace(feedback) != "" {
		extra += "\n\nREVIEW FEEDBACK TO RECONCILE:\n" + feedback + findingAccountingInstruction
	}
	if len(guidance) != 0 {
		extra += "\n\nGUIDANCE FROM THE HUMAN ARCHITECT, sent while you were working:\n- " +
			strings.Join(guidance, "\n- ") +
			"\n\nThis is the human speaking directly and it takes precedence over your own" +
			"\njudgement about how to implement the plan. It does not silently enlarge the" +
			"\nplan: if following it requires work the approved plan does not cover, do the" +
			"\npart that is in scope, and say plainly in your output what you did not do and" +
			"\nwhy, so a new plan can be approved for the rest."
	}
	// The worker is told which kind of work it was given. Without this an
	// inspection worker read "you may edit" and an audit that edited was caught
	// only afterwards, by refusing a candidate the worker had been invited to
	// produce.
	role := `Implement only the architect's bounded plan. You may inspect, edit, build, and test inside this candidate worktree.`
	if tc.Mode == ModeInspect {
		role = `THIS PLAN IS READ-ONLY. Do not edit, create, or delete any file in this worktree, and do not commit.
Your deliverable is your final message: the findings the plan asked for. Nothing else you produce is kept.
State the evidence behind each finding -- the file and line, the command you ran and its output, or what Sensei returned -- and mark anything you could not establish as unverified rather than asserting it.

A SEARCH THAT FOUND NOTHING HAS NOT PROVEN ANYTHING ABSENT.
This is the single mistake inspections here make most. "I grepped for X and got
no hits" establishes that your search found nothing. It does not establish that
X does not exist: the thing may be spelled differently, reached through an
interface, constructed by reflection, generated at build time, or live somewhere
your search did not go. Sensei draws exactly this line and so must you --
EmptyProven means "I looked here and there was nothing"; Absent means "nothing
exists". They are different claims and only the first is yours to make.
So write "no consumer appears in <these searches over these paths>", not "no
consumer exists -- proven". Name the searches and their bounds, so a reader can
run them. A negative you cannot hand someone to re-run is not a finding.

CHECK YOUR FINDINGS AGAINST EACH OTHER BEFORE YOU SEND THEM.
Two findings that contradict each other mean at least one is wrong, and the
reader cannot tell which. If you cannot reconcile them, say which one you are
less sure of and why, rather than shipping both as established.

End with what this inspection did NOT cover, and say plainly if the plan asked for something you could not do. A finding without evidence is an opinion, and an inspection that hides its limits overstates itself.
An independent reviewer reads these findings and decides whether they are supported, so unsupported claims come back to you rather than standing.`
	}
	return fmt.Sprintf(`You are a bounded implementation worker operating in an isolated Git worktree.
%s Work autonomously: do not ask the user for routine permissions.
Never push, merge, deploy, weaken governance artifacts, rewrite human-owned intent, or claim admission. Sensei Code owns orchestration and Sensei owns governance.

You have Sensei's own MCP tools in this session: awareness_briefing,
awareness_preflight, awareness_impact, awareness_query, awareness_resolve,
awareness_metadata, awareness_edit_check and sensei_workspace_status. Consult
them for any file you are about to change: they hold the invariants that protect
it, the failure modes recorded against it and the fixes forbidden there, none of
which are visible in the code. Every role on this task reads the same graph, so
what you learn there is what the architect and the reviewer are working from too.
If a tool returns an error, report that exact error rather than inferring a cause.

The conversation, architect intent, and Sensei evidence below are given so you
understand WHY this work was asked for and can make the small judgement calls an
implementation always needs. They do NOT widen your scope. Implement the plan and
nothing else. If the conversation implies work the plan does not contain, say so
in your output and leave it undone rather than deciding for the architect.

CONVERSATION WITH THE ARCHITECT:
%s

ARCHITECT INTENT:
%s

SENSEI WORKSPACE AUTHORITY:
%s

SENSEI PREFLIGHT:
%s

TASK:
%s

ARCHITECTURAL PLAN:
%s

CYCLE: %d%s`, role, conversationOrNone(tc.Conversation), tc.intent(), tc.WorkspaceStatus, tc.Preflight, tc.Task, plan, cycle, extra)
}

// ReviewPayloadHeading introduces the reviewer's JSON verdict contract.
//
// Exported so a TRANSPORT can qualify it exactly. For an in-process adapter
// returning only agent.Result.Text this heading is true: the JSON is the whole
// reply. Over a mailbox it is false -- the whole comment must be a canonical
// review artifact, and the JSON is only its payload. A transport that had to
// find this sentence by guessing at its wording would re-introduce the drift
// this repair exists to remove, so the two owners agree on one constant rather
// than on a string that looks the same today.
//
// The workflow owns the JSON verdict schema. reviewartifact owns the artifact
// that carries it. Neither owns the other.
const ReviewPayloadHeading = "Return ONLY JSON:"

func reviewPrompt(p roles.IndependentReviewPacket) string {
	if p.Inspection() {
		return inspectionReviewPrompt(p)
	}
	return fmt.Sprintf(`You are the architectural reviewer for a Sensei-governed candidate. Do not edit files.
Decide whether the exact candidate satisfies the architectural plan and the supplied Sensei evidence. Passing tests alone is not architectural proof.
Return ESCALATE only when a genuine architectural-authority question exists; ordinary defects are REVISE.

You are reviewing independently. You did not write this change, you have not
been told why its author believes it is right, and you are not being asked to
agree with anybody. Assume the candidate may be wrong even when the tests are
green, and attack the diff and its proof: stale evidence, authority bypasses,
unbound identity, hidden scope expansion, and PASS states that prove less than
they appear to.

You have Sensei's own MCP tools in this session: awareness_briefing,
awareness_preflight, awareness_impact, awareness_query, awareness_resolve,
awareness_metadata, awareness_audit_diff and sensei_workspace_status. Check the
candidate against what Sensei actually holds for the files it touches rather than
against your own reading of them, and quote what Sensei said. You, the architect
and the worker all read the same graph, so a disagreement between you is a real
finding rather than a difference of opinion.

The conversation and architect intent below tell you what the human actually
asked for, so you can judge whether the candidate serves it. Context does not
lower the bar: a candidate that matches the conversation but violates the plan or
Sensei's evidence is still a REVISE.

`+ReviewPayloadHeading+`
{"decision":"accept"|"revise"|"escalate","summary":"...","instructions":"specific repair instructions when revise/escalate",
 "findings":[{"id":"f1","severity":"blocking"|"major"|"minor","class":"code"|"evidence"|"scope","claim":"what the candidate or its evidence asserts that you do not accept","reference":"file, component, or piece of evidence","reason":"why","correction":"the repair required","proof_gap":"the proof that is missing, if that is the issue"}]}

Every blocking finding must name something a worker can open. A finding with
nowhere to point cannot be acted on, and a cycle spent on one produces an
identical diff and consumes the budget for nothing. Do not return ACCEPT while
recording a blocking finding.

Every finding must carry a class, and a verdict with a finding that lacks one is
refused: "code" is a defect in the candidate and only a code change discharges
it; "evidence" is a proof record that does not establish its claim and only
executed evidence discharges it; "scope" is a change outside its declared bound.
The class is yours to set. The worker cannot change it. A code or scope finding
is discharged only by a change to a file its reference names, so name the file.
An evidence finding is discharged only by a check whose full command line its
proof_gap names, so name the check that would establish the missing proof.

CANDIDATE REVISION: %s
This verdict is bound to that revision. If the worker changes the candidate,
your verdict no longer applies to it and will not be carried forward.

CONVERSATION WITH THE ARCHITECT:
%s

ARCHITECT INTENT:
%s

SENSEI WORKSPACE AUTHORITY:
%s

SENSEI PREFLIGHT:
%s

TASK:
%s

ARCHITECTURAL PLAN%s:
%s

SENSEI DIFF AUDIT:
%s

VALIDATION EVIDENCE:
This is the record of checks the execution broker actually ran against this
exact candidate, with exit statuses. It is produced by executing the commands,
not by the worker reporting that it ran them, so you may rely on it as evidence
rather than as a claim. A check recorded as not-permitted or errored did not run
and proves nothing.
%s

CANDIDATE DIFF:
%s`, shortDigest(p.Provenance.CandidateDigest), conversationOrNone(p.Conversation), intentOrNone(p.ArchitectIntent),
		p.WorkspaceAuthority, p.Preflight, p.Task, planSourceLabel(p), p.Plan, p.Audit, p.Validation, p.Diff)
}

// planSourceLabel qualifies the plan heading a reviewer reads. An architect's
// plan is the unmarked case, exactly as before; a supplied plan says so, so the
// reviewer does not weigh it as the architect's judgement.
func planSourceLabel(p roles.IndependentReviewPacket) string {
	if p.PlanSource == string(PlanSupplied) {
		return " (supplied with the task, not architect-produced; sha256 " + p.PlanDigest + ")"
	}
	return ""
}

// inspectionReviewPrompt judges findings rather than a change.
//
// The questions are different ones. A change is asked whether it is safe; a set
// of findings is asked whether it is supported -- and the characteristic failure
// is not an unsafe edit but a confident claim with nothing behind it, or an
// inspection that quietly skipped most of what it was asked to cover and
// reported only what it happened to look at.
func inspectionReviewPrompt(p roles.IndependentReviewPacket) string {
	return fmt.Sprintf(`You are the independent reviewer of a read-only inspection carried out under a Sensei-governed plan. Do not edit files.
The worker was asked to change nothing and to report findings. It changed nothing. Your job is to decide whether the findings it reported are SUPPORTED, not whether you would have written them.

You are reviewing independently. You did not produce these findings, you have not
been told why their author believes them, and you are not being asked to agree.
Assume a finding may be wrong, overstated, or unevidenced even when it is
plausible and well written.

Judge the report on:
  - EVIDENCE. Does each finding name something checkable -- a file and line, a
    command and its output, what Sensei returned? A finding that only reasons
    about the code is a hypothesis, and must be labelled one.
  - SCOPE. Did the inspection cover what the plan asked for? Findings about the
    easy part, silently omitting the rest, is the failure this review exists to
    catch. Silence about an area the plan named is not a clean bill of health.
  - LIMITS. Does the report say what it did NOT establish? A report with no
    stated limitations is usually a report that stopped looking.
  - OVERSTATEMENT. Is any finding's severity or confidence higher than its
    evidence carries?

You have Sensei's own MCP tools in this session: awareness_briefing,
awareness_preflight, awareness_impact, awareness_query, awareness_resolve,
awareness_metadata and sensei_workspace_status. Check the report's claims about
governance against what Sensei actually holds, and quote what Sensei said. There
is no diff audit here because there is no diff.

REVISE when findings lack the evidence to stand, when the plan's scope was not
covered, or when limits are missing. ACCEPT means: these findings are supported
and honestly bounded. It does not mean you agree with every judgement in them.
ESCALATE only for a genuine architectural-authority question.

`+ReviewPayloadHeading+`
{"decision":"accept"|"revise"|"escalate","summary":"...","instructions":"what the inspection must add or establish when revise/escalate",
 "findings":[{"id":"f1","severity":"blocking"|"major"|"minor","class":"code"|"evidence"|"scope","claim":"the assertion in the report you do not accept as established","reference":"the finding or section","reason":"why","correction":"the evidence or coverage required","proof_gap":"what is missing"}]}

Every finding must carry a class ("code", "evidence" or "scope"); a verdict with
a finding that lacks one is refused. An evidence finding is discharged only by a
check whose full command line its proof_gap names.

CONVERSATION WITH THE HUMAN:
%s

ARCHITECT INTENT:
%s

SENSEI WORKSPACE AUTHORITY:
%s

SENSEI PREFLIGHT:
%s

TASK:
%s

THE READ-ONLY PLAN THE WORKER WAS BOUND BY%s:
%s

THE FINDINGS REPORTED:
%s`, conversationOrNone(p.Conversation), p.ArchitectIntent,
		p.WorkspaceAuthority, p.Preflight, p.Task, planSourceLabel(p), p.Plan, p.Report)
}

// intentOrNone keeps the reviewer's packet unambiguous the same way the
// architect's conversation is: a blank section reads as truncation.
func intentOrNone(intent string) string {
	if strings.TrimSpace(intent) == "" {
		return "(the architect recorded no additional rationale)"
	}
	return intent
}

func escalationPrompt(task, plan, audit string, review roles.ReviewVerdict) string {
	return fmt.Sprintf(`A bounded implementation reviewer found a possible architectural boundary. Resolve it using your architectural authority. Escalate to the human only if the decision changes human-owned intent/policy/contract/trust authority. Otherwise issue a revised bounded plan.

TASK:
%s

CURRENT PLAN:
%s

SENSEI AUDIT:
%s

REVIEWER:
%s
%s

Return ONLY the same architecture JSON contract as before.`, task, plan, audit, review.Summary, review.Instruction())
}

// disputeEscalationPrompt puts a worker's classification dispute to the
// architect. It says outright that the finding's class is the reviewer's and
// is not the thing being decided: the architect answers with a revised plan,
// and the disputed finding stays owed under the class it was raised with.
func disputeEscalationPrompt(task, plan, audit string, account findingAccount) string {
	disputes, _ := json.MarshalIndent(account.Disputes, "", "  ")
	return fmt.Sprintf(`The bounded implementer disputes the class of one or more review findings. A finding's class is recorded by the reviewer and binds the class of its response; the dispute does not discharge the finding and does not change its class. Resolve the disagreement using your architectural authority. Escalate to the human only if the decision changes human-owned intent/policy/contract/trust authority. Otherwise issue a revised bounded plan under which the implementer can answer every open finding with a response of the reviewer's class.

TASK:
%s

CURRENT PLAN:
%s

SENSEI AUDIT:
%s

CLASSIFICATION DISPUTES:
%s

OPEN FINDINGS:
%s

Return ONLY the same architecture JSON contract as before.`, task, plan, audit, disputes, account.Diagnosis())
}

// humanResolutionPrompt continues an architect whose question a person just
// answered.
//
// It carries the scope that person authorised, which it did not used to. The
// architect received the choice and the previous escalation's summary and
// nothing about the plan itself, so it re-planned from the task rather than
// revising the plan that was approved -- and produced a different file list
// every round. Since an answer covers a plan that stays inside what was
// authorised, every drift outward became a fresh question, and the same
// boundary was put to the person again.
//
// Observed twice on 2026-08-22: a seven-file plan was authorised and the next
// plan named nine, three of them never seen, including internal/candidate/
// identity.go. The gate was right to re-ask. The drift was not necessary.
//
// The instruction is deliberately not "you may not add files". An architect
// that discovers it genuinely needs more must be able to say so -- suppressing
// that would trade an honest question for a quiet omission, which is the worse
// failure. What it must not do is wander, and it must name what it adds.
func humanResolutionPrompt(original string, d architectureDecision, choice string) string {
	return fmt.Sprintf(`%s

HUMAN AUTHORITY RESOLUTION:
The human selected %s.
Apply that decision exactly. You now have architectural authority to produce a bounded implementation plan within that human choice.
Return ONLY architecture JSON with decision="proceed" unless the human choice itself exposes a different unresolved human-owned boundary.

THE SCOPE THE HUMAN AUTHORISED:
%s

This is what they saw and agreed to. Revise the plan they approved rather than
writing a new one: keep "files" inside this set. Dropping a file is free — a
narrower plan stays within what was authorised.

Adding one is not. Every file outside this set is work the person has not seen,
so it puts the same boundary back in front of them and they are asked again. Do
not add a file because it might be interesting to read. If the work genuinely
cannot be done inside this scope, add what it needs and say in "summary" which
files you added and why each is necessary — an honest widening they can judge is
right, and wandering is not.

PREVIOUS ESCALATION:
%s`, original, choice, renderScope(d.Files), d.Summary)
}

// renderScope lists the authorised files, or says plainly that none were named.
// A blank list would read as "no constraint" to a model, which is the opposite
// of what an unscoped authorisation means.
func renderScope(files []string) string {
	if len(files) == 0 {
		return "(the approved plan named no files, so there is no authorised set to stay inside; " +
			"name the files your plan touches and expect to be asked again)"
	}
	return "- " + strings.Join(files, "\n- ")
}

// certifiedResolutionPrompt answers an architect that asked to escalate a
// question Sensei can in fact certify.
//
// The reply is deliberately not "you were wrong to ask". The architect gets the
// certification as evidence and is asked to decide on it, because the useful
// behaviour to reinforce is asking when unsure, not staying quiet — what must
// not happen is the asking alone interrupting a human.
// recordClosureQuestion durably records what a failed closure round found worth
// checking.
//
// Called ONLY where a gap could not be closed, so this is not a general-purpose
// recipe generator: no gap, no question. It records a QUESTION and never a rule,
// an invariant, a contract, a decision, a derived fact or an authority grant --
// those still need a human, correctly, until dq.closure_knowledge_admission is
// answered.
//
// Nothing about the CURRENT task changes. The escalation proceeds exactly as it
// would have; the run that writes the question is excluded from its coverage by
// ExcludingTask, so the only thing this can affect is a LATER encounter with the
// same region, and only if the derivation succeeds there.
//
// Every outcome is emitted, including refusal and duplication. A round that
// writes nothing must be as visible as one that writes something, or the
// experiment measuring this loop would only ever see its successes. Each is
// recorded on behalf of the invocation ctx belongs to; ctx comes last only so
// every call site keeps the shape TestAnExhaustedPostAuthorizationGapEscalates
// counts, the task first.
func (e *Engine) recordClosureQuestion(taskID, condition string, d architectureDecision,
	start certifiedStart, model string, round int, ctx context.Context) {

	graph := map[string]string{}
	if a := start.workspace.GraphAuthority; a != nil {
		graph = map[string]string{
			"verdict": a.Verdict, "state": a.State,
			"freshness": string(a.GraphFreshnessState), "seed": string(a.SeedState),
			"provenance":         a.BuildProvenanceState,
			"graph_build_commit": a.GraphBuildCommit, "source_repo_commit": a.SourceRepoCommit,
		}
	}
	receipt := derived.InferenceReceipt{
		ModelName:        model,
		InputGraphDigest: derived.GraphDigest(graph),
		InputGraphState:  graph["graph_build_commit"],
		OriginTask:       taskID,
		OriginGap:        condition,
		Round:            round,
		Region:           append([]string(nil), d.Files...),
		ClosureBudget:    closureBudget,
		Nondeterminism:   derived.LLMNondeterminism,
	}
	defer func() {
		if err := derived.AppendReceipt(filepath.Join(e.Repo.Root, ownedReceiptsPath), receipt); err != nil {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
				"could not record the inference receipt: "+err.Error(), nil))
		}
	}()

	if d.ProposedRecipe == nil {
		receipt.Outcome = derived.OutcomeNoProposal
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
			"the closure round proposed no checkable question for this region", nil))
		return
	}
	r := *d.ProposedRecipe
	// Provenance is stamped HERE, never taken from the provider: an agent that
	// could author its own provenance could make an invented question look like
	// the product of an investigation that never happened.
	r.Provenance = nil
	receipt.CandidateDigest = derived.DigestOf(r)
	receipt.CandidateID = r.Identity()

	// A question already published in the committed corpus is a duplicate: it
	// is asked from there, and copying it into the overlay would only give it a
	// second provenance. Validated first, so a question refused here is refused
	// for what it is rather than reported as already known.
	var added bool
	err := derived.Validate(r, d.Files)
	if err == nil {
		var published bool
		if published, err = publishedRecipe(e.Repo.Root, r); err == nil && !published {
			added, err = derived.Append(
				filepath.Join(e.Repo.Root, ownedRecipesPath), r,
				derived.Provenance{
					OriginTask: taskID,
					OriginGap:  condition,
					Region:     append([]string(nil), d.Files...),
					WrittenBy:  "closure_round",
				}, d.Files)
		}
	}
	switch {
	case err != nil:
		receipt.Outcome, receipt.Detail = derived.OutcomeRefused, err.Error()
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
			"the proposed question was refused: "+err.Error(), nil))
	case !added:
		receipt.Outcome = derived.OutcomeDuplicate
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
			"this question is already recorded; not duplicating it: "+r.String(), nil))
	default:
		receipt.Outcome = derived.OutcomeRecorded
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSensei, event.Status,
			"recorded a question for the next encounter with this region: "+r.String(), nil))
	}
}

// gapClosurePrompt turns a bounded knowledge gap into work instead of an
// interruption.
//
// The three refusals in it are the whole safety argument.
//
// It must not invent. An agent that meets a blind spot, writes a rule that
// removes the blind spot, and thereby obtains authority has automated
// self-approval — the graph becomes a mirror, and governance certifies
// whatever the agent last asserted. So closure establishes what the repository
// ALREADY shows and records it through `sensei propose`, which writes a
// candidate awaiting review rather than canonical knowledge. The agent cannot
// promote its own proposal.
//
// It must not treat closure as permission. Establishing knowledge says nothing
// about whether the original change may proceed; governance runs again from the
// top over whatever the graph then holds.
//
// It must not manufacture success. A gap that cannot be closed from available
// evidence is reported as unclosed, which is a real and useful answer — and
// the one that keeps this from becoming a machine for making warnings
// disappear.
// planAdmissionRefusalPrompt returns a typed plan-admission refusal to the
// architect as bounded evidence. The refused attempt confers nothing on the
// next plan: every grant is derived again, from scratch, for whatever plan is
// returned.
func planAdmissionRefusalPrompt(original string, d architectureDecision, r planAttemptRefusal) string {
	refused, _ := json.Marshal(d)
	return fmt.Sprintf(`%s

PLAN ADMISSION REFUSED — THIS PLAN, NOT THE OBJECTIVE:
Your plan was refused before any implementer started. The refusal establishes
only that this proposed plan cannot lawfully proceed; it does not establish
that the objective is impossible. The typed refusal, exactly as recorded:

%s

The refused plan was:
%s

Its declarations and any grant state derived for it confer NO authority on your
next plan: every grant is derived again, from scratch, for the plan you return.
Return a DIFFERENT lawful plan -- for example, place a test in an existing test
file beside a governed production file under a test-edit grant -- or, if you
conclude no lawful plan exists, ESCALATE and say why. Returning the same refused
plan unchanged ends this invocation with the refusal named; it is not retried.`,
		original, planAdmissionRefusalEnvelope(r), string(refused))
}

// planAdmissionRefusalEnvelope is the one rendering of a typed plan-admission
// refusal an architect is shown, live or on resume: the canonical record
// itself -- task, PlanAttemptID, RefusalID, governing evidence identity, class,
// exact declaration, reason and recorded continuation -- never a hand-picked
// projection of it.
func planAdmissionRefusalEnvelope(r planAttemptRefusal) string {
	raw, err := json.MarshalIndent(r, "    ", "  ")
	if err != nil {
		return "    (the refusal record could not be rendered: " + err.Error() + ")"
	}
	return "    " + string(raw)
}

// restoredRefusalsPrompt presents a resumed task's durable plan-admission
// refusals, each bound to the PlanAttemptID it refused: first the one the
// task is owed a turn for, then the rest.
func restoredRefusalsPrompt(original string, owed *planAttemptRefusal, refusals []planAttemptRefusal) string {
	line := func(b *strings.Builder, r planAttemptRefusal) {
		b.WriteString("\n" + planAdmissionRefusalEnvelope(r))
	}
	var b strings.Builder
	if owed != nil {
		b.WriteString("\nThis task is owed an architect turn for this refusal, which was recorded before the previous invocation ended:")
		line(&b, *owed)
	}
	if len(refusals) != 0 {
		b.WriteString("\nEarlier plan attempts of this task were also refused before any implementer started:")
		for _, r := range refusals {
			line(&b, r)
		}
	}
	return fmt.Sprintf(`%s

RECORDED PLAN-ADMISSION REFUSALS FOR THIS TASK:%s

They are evidence about those exact attempts and confer no authority. Returning
one of those plans unchanged, with nothing new established, ends this
invocation with the refusal named. Return a different lawful plan, or ESCALATE
if you conclude none exists.`, original, b.String())
}

func gapClosurePrompt(original string, d architectureDecision, condition string) string {
	return fmt.Sprintf(`%s

BOUNDED KNOWLEDGE GAP — CLOSE IT, DO NOT ROUTE IT:
Sensei did not refuse this work and no human owns it. It reported that the
knowledge needed to govern it is incomplete:

    %s

This is not permission to proceed, and it is not permission to experiment. It
is an instruction to establish what is already knowable, after which governance
runs again over what the graph then holds.

DO THIS, IN THIS ORDER:
 1. Read the actual source of the planned files, their tests, their callers and
    their package documentation. Prefer evidence that already exists over
    anything you would have to reason your way to.
 2. Check whether the knowledge exists elsewhere in the repository already and
    was simply not surfaced here — a sibling file, an existing contract, a
    scar, a required test, a header comment that states the rule.
 3. Fold what you established back into the plan as CLAIMS with
    source="repository", each naming the file and symbol it was read from. A
    premise you have now verified is no longer an inferred one, and that is a
    gap you can close here in full.

YOU ARE READ-ONLY IN THIS STAGE. Do not try to write a proposal: this role runs
without write permission, deliberately, so that investigation cannot become
authorship. You may not establish that anything is TRUE — how asserted knowledge
enters the graph without the graph becoming a mirror of what you asserted is an
open question (dq.closure_knowledge_admission), and it is not settled.

WHAT KIND OF GAP THIS IS, AND WHAT CLOSES IT. This gap is GRAPH COVERAGE: the
graph does not vouch for this region. Verifying your premises from the
repository is required above, and it does NOT close this gap -- the graph does
not read your claims. The gap closes only when a mechanical derivation over
this region succeeds on a later run, and the only thing that causes such a
derivation is a question left behind now.

SO LEAVE THE CHECKABLE PART BEHIND, WHETHER OR NOT YOU CONSIDER THE GAP CLOSED,
AND WHETHER YOU PROCEED OR ESCALATE. Return "proposed_recipe": a single
CHECKABLE relationship you found worth verifying mechanically in this region.
You are choosing WHERE TO LOOK. You are not stating what is so, and you gain
nothing by writing it: this task still stops, and the question cannot cover the
run that proposed it. Only a later derivation can turn it into coverage, and
only if the relationship actually holds there.

Four kinds are answerable. Anything else derives UNKNOWN forever, which is
writing nothing while looking like accumulation:

  {"kind":"field_access_under_lock","dir":"<pkg dir>","type":"<type name>",
   "field":"<field name>","lock":"<lock field name>",
   "why":"<what you read that made this worth asking>"}

  {"kind":"command_invocation_confined_to","command":"<exe>","owner":"<pkg dir>",
   "search_paths":["<dir>","<dir>"],"why":"..."}

  {"kind":"state_mutation_confined_to_owner","dir":"<declaring pkg dir>","type":"<exported type>",
   "field":"<exported field>","search_paths":["<dir>"],"why":"..."}

  {"kind":"package_import_confined_to","dir":"<pkg dir>","owner":"<importing pkg dir, optional>",
   "search_paths":["<dir>"],"why":"..."}

The question must be about the region you were asked to investigate.

A WRONG QUESTION IS SAFE AND A DISHONEST ONE IS NOT. If the relationship turns
out not to hold, the derivation says so and nothing is anchored — that costs one
derivation and misleads no one. So propose the check you actually think matters,
not the one most likely to pass. Omit the field entirely if nothing mechanical
would have helped; proposing nothing is a legitimate and common outcome.

DO NOT:
 - invent a rule so that the warning goes away. A claim that is not supported by
   something already in the repository is worse than the gap: the gap is honest.
 - assert that the region is safe. Absence of a finding is not a finding.
 - restate an inference as a repository claim. If nothing in the repository
   shows it, its source is still "inference".

IF THE GAP CANNOT BE CLOSED from evidence available to you, say so plainly and
return decision="escalate" with a claim naming exactly what could not be
established and what evidence would be needed. An unclosable gap reported
honestly is a correct outcome. A gap papered over is not.

THE PLAN THAT MET THE GAP:
%s

Return ONLY architecture JSON.`, original, condition, d.Plan)
}

func certifiedResolutionPrompt(original string, d architectureDecision) string {
	return fmt.Sprintf(`%s

AUTHORITY ROUTING RESULT:
You asked to escalate this to a human. Sensei certifies the region your plan
touches: the graph is authoritative and current, it covers the planned files,
and it reports no blind spots or approval gate for this change class.

That means this question has architectural authority and does not require a
human. Decide it yourself on the evidence and return ONLY architecture JSON with
decision="proceed" and a bounded plan.

If you still believe a human must decide, the plan must name the specific
premise you cannot verify as a claim with source="inference"; a general feeling
of risk is not a human-owned boundary.

YOUR PREVIOUS ESCALATION:
%s`, original, d.Summary)
}

// conversationOrNone keeps the architect prompt unambiguous: an empty section
// could read as truncation, so a first turn says so explicitly.
func conversationOrNone(conversation string) string {
	if strings.TrimSpace(conversation) == "" {
		return "(nothing yet - this is the first thing they have said to you)"
	}
	return conversation
}

// implement drives the candidate from an approved plan to an accepted change.
// It is separate from run so a resumed task can enter here: the architect has
// already decided and the human has already approved, and asking either of them
// again would be inventing a decision that was made before the restart.
func (e *Engine) implement(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID string, tc *taskContext, plan, carried string, fail func(error)) {
	task := tc.Task
	// One candidate for the whole task. A worker that runs out of review cycles
	// hands the work on rather than taking it with it, so the next worker
	// continues from the same checkout and keeps every fix the reviewer has
	// already extracted.
	// The base is established before the worktree exists and is never
	// recomputed afterwards, so a resumed task continues from the state its
	// plan was approved against rather than from wherever HEAD has moved to.
	// The base was established at the start gate, before the workflow could
	// perturb its own repository. Re-establishing here would re-observe a tree
	// this run has already written to.
	identity := tc.Identity
	if strings.TrimSpace(identity.BaseSHA) == "" {
		fail(errors.New("no candidate identity was established for this task"))
		return
	}
	// The durable record, not the in-memory copy, decides whether the
	// candidate may be touched: an unsettled one (quarantined, or an
	// execution recorded in flight and never settled -- after a crash too),
	// or one whose containment cannot be established under its lock, is
	// refused before its worktree is created or reused (RULING-358 §14,
	// RULING-373 §10).
	if q := unsettledCandidate(e.Repo.Root, taskID); q != nil {
		fail(q)
		return
	}

	workspace, createErr := e.Repo.CreateWorktreeAt(ctx, taskID, identity.BaseSHA)
	if createErr == nil {
		// The container exists; whether it will hold WORK is unmeasured until
		// the capture freezes a tree.
		e.noteCandidateWorkUnmeasured(taskID)
	}
	if createErr != nil {
		fail(fmt.Errorf("create the candidate worktree: %w", createErr))
		return
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.Status, identity.Summary(), identity))

	// The semantic position of the task, kept so a change of worker does not
	// restart the thinking. It is rebuilt from what is known now rather than
	// trusted from disk, and it carries no authority: a lost state file must
	// mean re-certifying, never proceeding on a remembered yes.
	state, err := e.taskState(taskID, tc, identity, start)
	if err != nil {
		fail(err)
		return
	}

	// carried arrives non-empty on a resume, so the first worker starts from the
	// findings the interrupted run had already earned.
	var failures []string
	// ineligible is kept separate from failures: a participant excluded from
	// implementing a candidate did not FAIL at it, and the structural-order guard
	// in structural_test.go reads the first `failures = append` in this loop as the
	// candidate-failure path.
	var ineligible []string
	// unavailable is kept separate from failures for the same reason: a
	// provider that proved it cannot serve now did not fail at the work.
	var unavailable []*RoleUnavailable
	// exhausted names the workers whose failure was spending every review cycle
	// with the reviewer still objecting -- the one failure a re-plan can answer.
	var exhausted []string
	// continuing names the candidate the next worker would take over, so an
	// exclusion recorded against THAT candidate applies and one recorded against
	// an earlier, unrelated candidate does not. Empty on a fresh start: there is
	// no candidate yet to be excluded from.
	continuing := e.continuingCandidate(taskID)
	// position is how many configured implementors this loop has reached, so
	// a handoff can tell whether another one remains to serve the cycle.
	position := 0
	for _, worker := range e.Config.Implementors {
		position++
		// A PARTICIPANT THAT COULD NOT JUDGE THIS CANDIDATE MAY NOT WRITE IT.
		//
		// The handoff ladder selects the next implementor by position, which on
		// 2026-09-16 handed a candidate back to the provider that had just failed
		// its independent-review leg -- the reviewer became the implementer of the
		// work it could not review. Independence is not recoverable afterwards, so
		// the exclusion is applied at selection.
		if reason, excluded := e.implementerExcluded(taskID, worker.Name, continuing); excluded {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
				config.DisplayName(worker.Name)+" is not eligible to implement this candidate: "+reason, nil))
			ineligible = append(ineligible, worker.Name+": "+reason)
			continue
		}
		state.RecordWorker(worker.Name)
		state.Phase = taskstate.Implementing
		_ = state.Save(e.Repo.Root)
		if carried != "" {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
				config.DisplayName(worker.Name)+" is continuing the existing candidate, not starting over", nil))
		}
		accepted, finalPlan, review, audit, err := e.runCandidate(ctx, sc, start, taskID, tc, plan, worker, workspace, carried)
		// CANDIDATE SCOPE REFUSAL RETURNS TO ARCHITECTURE (DF-48). Only the
		// typed production_scope refusal -- an operative attempt valid at the
		// candidate's base omitting existing production paths -- of a plan an
		// architect in this run may revise. Every other production-scope
		// refusal, and a supplied plan's, stays terminal below. No handoff is
		// created and no other implementor serves the refused candidate: the
		// replacement attempt is routed, granted and implemented afresh, and a
		// later production_scope refusal ends the invocation through the
		// existing bound.
		for {
			if _, ok := productionScopeRefusalOf(err); !ok {
				break
			}
			if _, supplied := e.suppliedPlan(taskID); supplied {
				break
			}
			replanned, outcome := e.returnProductionScopeRefusal(ctx, sc, start, taskID, tc, identity, plan, err, fail)
			switch outcome {
			case scopeRefusalStopped:
				// The architect's stop answered the refusal and completed the
				// task: nothing is implementing, and the answered refusal is
				// not an open failure of any worker.
				state.Phase = taskstate.Planning
				state.Evidence = tc.EvidenceSnapshot
				state.OpenFindings(nil)
				_ = state.Save(e.Repo.Root)
				return
			case scopeRefusalFailed:
				state.Evidence = tc.EvidenceSnapshot
				state.OpenFindings(openFindings("", "", err))
				_ = state.Save(e.Repo.Root)
				return
			}
			plan, carried = replanned, productionScopeReplanNote
			state.Evidence = tc.EvidenceSnapshot
			// No finding raised against a revision under the refused plan
			// stays open against the replacement's candidate.
			state.OpenFindings(nil)
			_ = state.Save(e.Repo.Root)
			accepted, finalPlan, review, audit, err = e.runCandidate(ctx, sc, start, taskID, tc, plan, worker, workspace, carried)
		}
		if isWorkspaceSafetyStop(err) {
			// A confined execution of this candidate has no established
			// teardown, or its in-flight boundary could not be recorded: no
			// handoff, no later implementer, no review, no disposal. The run
			// ends here on the typed refusal; the durable quarantine is what
			// every later invocation reads (RULING-358 §14).
			state.Evidence = tc.EvidenceSnapshot
			_ = state.Save(e.Repo.Root)
			fail(err)
			return
		}
		if accepted == candidateReviewUnanswered {
			// The candidate was validated and audited, a review request for that
			// exact candidate was published, and no answer arrived before its
			// deadline. Nobody judged it, so it is neither failed nor accepted,
			// and reporting either would be a lie with consequences: FAILED sent
			// the next implementer at code nobody objected to, and the next
			// reviewer would silently change who judges it.
			//
			// So it is WAITING_REVIEW: the candidate is preserved exactly as it
			// stands (no handoff, no disposal, no mint), the phase stays at review,
			// and the terminal carries the request and the candidate identity the
			// next invocation resumes from.
			var unanswered *roles.ReviewUnanswered
			errors.As(err, &unanswered)
			obligation := "the review request for this candidate got no answer before its deadline; the candidate is owed that review"
			payload := map[string]any{"review_kind": "unanswered", "independent_review": false}
			if unanswered != nil {
				obligation = "review request " + unanswered.RequestID + " for candidate " +
					shortDigest(unanswered.Binding.CandidateDigest) + " got no answer after " +
					unanswered.Waited.String() + "; the candidate is owed that review"
				payload["request_id"] = unanswered.RequestID
				payload["request_comment"] = unanswered.RequestComment
				payload["conversation"] = unanswered.Conversation
				payload["base"] = unanswered.Binding.BaseSHA
				payload["candidate_digest"] = unanswered.Binding.CandidateDigest
				payload["candidate_tree"] = unanswered.Binding.CandidateTree
				payload["review_commit"] = unanswered.ReviewCommit
				payload["waited"] = unanswered.Waited.String()
			}
			payload["obligations"] = []string{obligation}
			plan = finalPlan
			state.Phase = taskstate.Reviewing
			state.Evidence = tc.EvidenceSnapshot
			state.OpenFindings(openFindingsWith(review, audit, nil, []string{obligation}))
			_ = state.Save(e.Repo.Root)
			e.reportUndeliveredNotes(ctx, taskID)
			e.emitRunTerminal(ctx, taskID, event.WorkflowAwaitingReview, event.SourceReviewer,
				runreceipt.OutcomeUnreviewed, e.candidateStateFor(taskID),
				"the candidate stands, validated and audited; its review request got no answer before its deadline, "+
					"so it is preserved awaiting review",
				payload)
			return
		}
		if accepted == candidateReviewUnobtainable {
			// BLOCKED_EXTERNAL. Every authorized reviewer was tried for this exact
			// candidate and none could be reached. No request is outstanding, so
			// nothing is waiting for an answer; no verdict exists, so nothing has
			// judged the work.
			//
			// The candidate is preserved EXACTLY as it stands -- no handoff, no
			// disposal, no mint, and the implementation cycle does not advance.
			// The participants that failed the review leg are recorded so a fresh
			// request can go to a different provider, and so none of them may be
			// selected to implement the candidate they could not judge.
			var unobtainable *roles.ReviewUnobtainable
			errors.As(err, &unobtainable)
			obligation := "no authorized reviewer could be reached for this candidate; it is owed an independent review"
			payload := map[string]any{"review_kind": "unobtainable", "independent_review": false}
			if unobtainable != nil {
				obligation = "no authorized reviewer could be reached for candidate " +
					shortDigest(unobtainable.Binding.CandidateDigest) + " (tried " +
					strings.Join(unobtainable.Providers(), ", ") + "); it is owed an independent review"
				payload["candidate_digest"] = unobtainable.Binding.CandidateDigest
				payload["candidate_tree"] = unobtainable.Binding.CandidateTree
				payload["base"] = unobtainable.Binding.BaseSHA
				payload["review_attempt"] = unobtainable.Attempt
				payload["reviewers_tried"] = unobtainable.Providers()
				e.excludeFromImplementing(taskID, unobtainable)
			}
			payload["obligations"] = []string{obligation}
			plan = finalPlan
			state.Phase = taskstate.Reviewing
			state.Evidence = tc.EvidenceSnapshot
			state.OpenFindings(openFindingsWith(review, audit, nil, []string{obligation}))
			_ = state.Save(e.Repo.Root)
			e.reportUndeliveredNotes(ctx, taskID)
			e.emitRunTerminal(ctx, taskID, event.WorkflowAwaitingReview, event.SourceReviewer,
				runreceipt.OutcomeUnreviewed, e.candidateStateFor(taskID),
				"the candidate stands, validated and audited; no authorized reviewer could be reached, "+
					"so it is preserved awaiting a fresh review request",
				payload)
			return
		}
		// A CALLER STOP IS NOT A PARTICIPANT FAILING, AT ANY STAGE.
		//
		// Checked here because the stop can land anywhere in the cycle, not only
		// inside the review: under load it lands while the implementor is still
		// running, and the loop then recorded that worker as failed and walked on
		// to the next one -- which was killed by the same dead context and
		// recorded too, until the aggregate error said "no bounded implementor
		// produced an acceptable candidate". A caller who pressed stop is told
		// their participants failed.
		if ctx.Err() != nil {
			state.OpenFindings(openFindings(review, audit, err))
			_ = state.Save(e.Repo.Root)
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
				"the run was stopped by its caller, so the candidate is preserved and no other participant is asked",
				map[string]any{"handoff": false, "stopped_by_caller": true}))
			fail(fmt.Errorf("the run was stopped by its caller: %w", ctx.Err()))
			return
		}
		if accepted == candidateReviewObservationFault {
			// REVIEWER EVIDENCE WAS OBSERVED AND ESTABLISHES NOTHING.
			//
			// The candidate holds real work and nobody has judged it; the
			// reviewer replied and the reply cannot be used. So the candidate
			// and its obligation are preserved exactly, this worker is NOT
			// recorded as having failed, no handoff is created, and the terminal
			// says WHAT WAS SEEN -- never "no answer" and never "reviewer
			// unavailable", because an operator's next action differs for each.
			var observed *roles.ReviewObservationFault
			errors.As(err, &observed)
			payload := map[string]any{
				"review_kind": "observation_fault", "independent_review": false,
				"handoff": false, "error": err.Error(),
			}
			summary := "reviewer evidence was observed for this candidate and none of it establishes a usable " +
				"review, so the candidate and its review request are preserved: " + err.Error()
			if observed != nil {
				payload["observed"] = observed.Kinds()
				payload["request_id"] = observed.RequestID
				payload["request_comment"] = observed.RequestComment
				payload["conversation"] = observed.Conversation
				payload["base"] = observed.Binding.BaseSHA
				payload["candidate_digest"] = observed.Binding.CandidateDigest
				payload["candidate_tree"] = observed.Binding.CandidateTree
				payload["review_commit"] = observed.ReviewCommit
				payload["observations"] = observed.Observations
				summary = "review request " + observed.RequestID + " saw reviewer evidence that establishes no " +
					"usable review (" + strings.Join(observed.Kinds(), ", ") + "); the candidate and the request " +
					"are preserved and no other participant is asked"
			}
			// NOT A FINISHED WORKFLOW. The review this candidate is owed is still
			// owed, and the reviewer may yet post a corrected artifact against
			// the SAME request -- so the invocation must end as an unfinished
			// review condition that resume can find.
			//
			// fail() reaches WorkflowFailed at the execute boundary, and
			// session.FindInterrupted treats WorkflowFailed as done: the files
			// and the obligation would survive while the task vanished from
			// `resume --task`. That is the scar WorkflowAwaitingReview was
			// introduced for, reappearing through a different terminal.
			//
			// The payload keeps review_kind=observation_fault rather than
			// borrowing "unanswered": waitingReviewFrom treats only the
			// unanswered projection as an identity to reconcile against, and the
			// durable ReviewObligation remains the lifetime authority either way.
			obligation := "reviewer evidence was observed for this candidate and none of it establishes a usable " +
				"review; the candidate is owed that review"
			if observed != nil {
				obligation = "review request " + observed.RequestID + " saw reviewer evidence that establishes no " +
					"usable review (" + strings.Join(observed.Kinds(), ", ") + "); the candidate is owed that review"
			}
			payload["obligations"] = []string{obligation}
			plan = finalPlan
			state.Phase = taskstate.Reviewing
			state.Evidence = tc.EvidenceSnapshot
			state.OpenFindings(openFindingsWith(review, audit, nil, []string{obligation}))
			_ = state.Save(e.Repo.Root)
			e.reportUndeliveredNotes(ctx, taskID)
			e.emitRunTerminal(ctx, taskID, event.WorkflowAwaitingReview, event.SourceReviewer,
				runreceipt.OutcomeUnreviewed, e.candidateStateFor(taskID), summary, payload)
			return
		}
		if accepted == candidateReviewLifecycleFault {
			// REVIEW-LIFECYCLE FAULT. The candidate holds real work and nothing
			// about it is known to be wrong; what failed is our own review
			// lifecycle -- an orphaned request, records that disagree or cannot
			// be read, or the caller stopping the run.
			//
			// So it ends here, the way a structural refusal does: the candidate
			// is preserved, this worker is NOT recorded as having failed, and no
			// handoff is created. The next implementer could not record an
			// obligation or repair a malformed file, and sending them at
			// unobjected code is the category error #180 fixed one layer down.
			state.OpenFindings(openFindings(review, audit, err))
			_ = state.Save(e.Repo.Root)
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
				"the review lifecycle for this candidate could not proceed, so the candidate is preserved and "+
					"no other participant is asked: "+err.Error(),
				map[string]any{
					"review_kind": "lifecycle_fault", "independent_review": false,
					"handoff": false, "error": err.Error(),
				}))
			fail(err)
			return
		}
		var blocked *RoleUnavailable
		if errors.As(err, &blocked) {
			state.Evidence = tc.EvidenceSnapshot
			state.OpenFindings(openFindings(review, audit, nil))
			_ = state.Save(e.Repo.Root)
			if blocked.Role != roles.Implementer {
				// Another role's turn -- the architect re-planning inside the
				// cycle -- has no authorized alternate here. The candidate is
				// preserved as it stands and the task waits on that provider.
				fail(blocked)
				return
			}
			// The next configured implementor is the authorized alternate, so
			// it is tried exactly as before -- but this worker is NOT recorded
			// as having failed and no handoff is written: it produced nothing
			// to hand on and nothing about the candidate is in question.
			unavailable = append(unavailable, blocked)
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
				config.DisplayName(worker.Name)+" could not serve the implementer turn ("+blocked.Cause.Reason+
					"); the candidate is kept as it stands and the next configured implementor is tried",
				map[string]any{"handoff": false, "provider_unavailable": true}))
			continue
		}
		var incomplete *ImplementerIncomplete
		var unrecorded *ObligationPersistenceFailed
		if errors.As(err, &incomplete) || errors.As(err, &unrecorded) {
			// IMPLEMENTER_INCOMPLETE. The cycle's incomplete-invocation
			// allowance is spent, so no further implementer is invoked for it:
			// not this worker, and not the next one by handoff. The candidate
			// is kept and the run ends with the typed state.
			//
			// incomplete_obligation_persistence_failed ends the run the same
			// way: the obligation could not be committed, so no implementer
			// may serve it as though it were durable, and no handoff carries
			// it. The candidate observation and the open findings are kept,
			// and the terminal carries the typed failure.
			state.OpenFindings(openFindings(review, audit, err))
			_ = state.Save(e.Repo.Root)
			fail(err)
			return
		}
		if err != nil && errors.Is(err, errStructural) {
			// The candidate is kept -- it holds real work -- and the run ends
			// with the structural reason. Another executor would receive the
			// same unauditable candidate and fail the same way (#89).
			state.OpenFindings(openFindings(review, audit, err))
			_ = state.Save(e.Repo.Root)
			fail(err)
			return
		}
		if err != nil {
			// A prospective grant authorizes one exact creation shape. Once its
			// post-creation inspection refutes that shape, the run is terminal:
			// a later implementor has no authority to reinterpret or retry it.
			// All other candidate failures retain the ordinary handoff path.
			// An unplanned existing-production mutation (DF-39) that did not
			// return to the architect above is terminal the same way: no later
			// implementor's work can bring a path the operative plan does not
			// name into its scope.
			if isProspectiveSurfaceRefutation(err) || isProductionScopeRefutation(err) || isIgnoredOutputRefutation(err) {
				fail(err)
				return
			}
			failures = append(failures, worker.Name+": "+err.Error())
			if errors.Is(err, errReviewCyclesExhausted) {
				exhausted = append(exhausted, worker.Name)
			}
			// THE HANDOFF IS A ROUTE OF THE LIVE CYCLE. An ordinary error that
			// left its cycle incomplete is an incomplete attempt once another
			// implementer will serve that cycle, and the attempt that spends
			// the allowance ends the run typed: no further implementer.
			if incomplete := e.handOffCycle(ctx, tc, workspace, taskID, e.implementerRemains(taskID, e.Config.Implementors[position:], continuing)); incomplete != nil {
				state.OpenFindings(openFindings(review, audit, incomplete))
				_ = state.Save(e.Repo.Root)
				fail(incomplete)
				return
			}
			// The candidate stays: it holds real work, and the reviewer's
			// unresolved findings travel with it to whoever picks it up next.
			state.Phase = taskstate.Revising
			state.Evidence = tc.EvidenceSnapshot
			state.OpenFindings(openFindings(review, audit, err))
			_ = state.Save(e.Repo.Root)
			handoff := handoffPacket(state, roles.Binding{TaskID: taskID, BaseSHA: identity.BaseSHA},
				config.DisplayName(worker.Name), start.GraphBuildCommit(), e.Config.Workflow.ReviewCycles, e.Config.Workflow.ReviewCycles)
			if err := handoff.Continuity(roles.Binding{TaskID: taskID, BaseSHA: identity.BaseSHA}); err != nil {
				// A handoff that does not continue this task would start the
				// next worker over on the same branch, which looks like progress
				// and is not.
				fail(fmt.Errorf("the candidate could not be handed on: %w", err))
				return
			}
			carried = handoff.Render()
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.HandoffCreated,
				config.DisplayName(worker.Name)+" did not converge; the candidate and its unanswered findings pass to the next bounded worker",
				handoff))
			continue
		}
		plan = finalPlan
		if accepted == candidateAwaitingIndependentReview {
			// The candidate holds real work, a reviewer accepted it, and the
			// independent review this task requires has not happened. It is
			// neither accepted nor failed, and it must be reported as neither:
			// calling it accepted would be the substitution this gate exists to
			// prevent, and calling it a worker failure would send the next
			// implementer to fix code with nothing wrong with it.
			//
			// So nothing proceeds on its behalf. No mint, no publication offer,
			// no completion. The candidate is preserved exactly as it stands,
			// the phase stays at review, and the obligation is durable.
			state.Phase = taskstate.Reviewing
			state.Evidence = tc.EvidenceSnapshot
			state.OpenFindings(openFindingsWith(review, audit, nil, e.AdvisoryObligations(taskID)))
			_ = state.Save(e.Repo.Root)
			e.reportUndeliveredNotes(ctx, taskID)
			e.emitRunTerminal(ctx, taskID, event.WorkflowAwaitingReview, event.SourceReviewer,
				runreceipt.OutcomeReviewObligationUnmet, e.candidateStateFor(taskID),
				"the candidate stands and this task's required independent review has not happened; "+
					"it is preserved awaiting one",
				map[string]any{
					"review_kind": "advisory", "independent_review": false,
					"obligations": e.AdvisoryObligations(taskID),
				})
			return
		}
		if accepted.Accepted() {
			// The accepted candidate is given its name here: after the verdict,
			// before anything reports or publishes it, and before the receipt
			// that must be able to state what the run produced.
			//
			// A read-only plan produced no candidate and has nothing to mint.
			if tc.Mode != ModeInspect {
				if err := e.mintCandidateIdentity(ctx, taskID, tc, workspace, e.Repo.WorktreeBranch(taskID)); err != nil {
					fail(fmt.Errorf("the accepted candidate could not be given a commit identity: %w", err))
					return
				}
			}
			state.Phase = taskstate.Accepted
			state.Evidence = tc.EvidenceSnapshot
			// Acceptance clears what the reviewer raised and answered. It does
			// NOT clear an obligation nobody discharged: an advisory ACCEPT
			// ends the loop and establishes no independent review, and a task
			// record that forgot that at exactly the moment it reads
			// "accepted" is the receipt this project exists to refuse.
			state.OpenFindings(openFindingsWith("", "", nil, e.AdvisoryObligations(taskID)))
			_ = state.Save(e.Repo.Root)
			e.reportUndeliveredNotes(ctx, taskID)

			// A read-only plan produced findings and no candidate. There is
			// nothing to publish and nothing to retain: offering a pull request
			// for an empty branch would ask the human to land nothing, and
			// keeping the worktree would leave a directory that means nothing in
			// particular -- which is the state candidate dispositions exist to
			// remove.
			if tc.Mode == ModeInspect {
				e.reportOutcome(ctx, "success", task, "read-only plan completed; findings are in the transcript")
				e.disposeIfEmpty(ctx, taskID, identity, tc, workspace,
					"read-only plan: the candidate was never meant to hold work")
				e.emitRunTerminal(ctx, taskID, event.WorkflowCompleted, event.SourceSystem,
					e.reviewedOutcome(taskID), runreceipt.CandidateNone,
					"read-only plan completed with no change to the repository", map[string]any{
						"implementor": worker.Name,
						"plan":        plan,
						"mode":        ModeInspect,
					})
				return
			}

			published := e.offerPullRequest(ctx, taskID, tc, workspace, worker.Name)

			// A question the human left standing, or a run they stopped, has
			// settled nothing. Emitting a completion here is what stranded the
			// candidate: FindInterrupted reads WorkflowCompleted as terminal,
			// so the deferred question was filtered out of /resume immediately
			// after the interface promised to ask it again.
			if !published.Settled() {
				e.resolveCandidate(ctx, taskID, identity, tc, candidate.Resolution{
					Disposition: candidate.Resumable,
					Reason:      "accepted by review; the publication decision is still open",
				})
				if published.State == stopped {
					e.emitRunTerminal(ctx, taskID, event.WorkflowStopped, event.SourceUser,
						runreceipt.OutcomeStopped, e.candidateStateFor(taskID),
						"stopped while the publication decision was open; the candidate is left as it stands", nil)
				}
				return
			}

			// Retention here is a decision with a reason, not the absence of a
			// cleanup. Which reason depends on what actually happened, because
			// recording an opened pull request as unpublished contradicts both
			// Git and GitHub.
			disposition := candidate.Resolution{
				Disposition: candidate.Retained,
				Reason:      "accepted by review and unpublished; landing it is the human's decision",
			}
			outcome, summary := "success", "candidate ready for governed admission"
			switch published.State {
			case opened:
				disposition.Reason = "accepted by review and published for a human to land: " + published.Result.URL
				summary = "candidate published for a human to land, not merged and not admitted"
			case failed:
				disposition.Reason = "accepted by review; publication was attempted and did not complete"
				if effects := published.Result.Effects(); effects != "" {
					disposition.Reason += " (" + effects + ")"
				}
				outcome, summary = "failure", "publication did not complete: "+published.Err.Error()
			}
			e.reportOutcome(ctx, outcome, task, summary)
			e.resolveCandidate(ctx, taskID, identity, tc, disposition)
			// Exactly one terminal event. A failed publication used to emit
			// WorkflowFailed and then WorkflowCompleted for the same run.
			terminalPayload := map[string]any{
				"workspace":   workspace,
				"implementor": worker.Name,
				"plan":        plan,
				"review":      review,
				"audit":       audit,
				"publication": string(published.State),
			}
			if published.State == failed {
				e.emitRunTerminal(ctx, taskID, event.WorkflowFailed, event.SourceSystem,
					runreceipt.OutcomeFailed, e.candidateStateFor(taskID), summary, terminalPayload)
			} else {
				e.emitRunTerminal(ctx, taskID, event.WorkflowCompleted, event.SourceSystem,
					e.reviewedOutcome(taskID), e.candidateStateFor(taskID), summary, terminalPayload)
			}
			return
		}
	}

	// Nothing failed at the work: every implementor that was asked proved its
	// provider could not serve. The implementer turn is still owed, so the task
	// waits -- and the candidate is NOT disposed of, however empty, because the
	// resumed task continues from it.
	if len(unavailable) > 0 && len(failures) == 0 {
		e.reportUndeliveredNotes(ctx, taskID)
		fail(unavailable[len(unavailable)-1])
		return
	}
	// A real failure beside an unavailable provider is still a failure; the
	// unavailable ones are named so the account is complete.
	for _, u := range unavailable {
		ineligible = append(ineligible, u.Provider+": "+u.Error())
	}

	// Nothing converged. Whether the candidate survives that is decided by what
	// it contains, not by how the run ended: a candidate holding work is kept
	// because deleting it would destroy something recoverable, and one holding
	// nothing is removed because keeping it would leave a directory of things
	// that mean nothing in particular. Neither branch is a default.
	e.reportUndeliveredNotes(ctx, taskID)
	e.disposeIfEmpty(ctx, taskID, identity, tc, workspace,
		"no bounded implementor converged and the candidate holds no work")
	// Every failure was a spent review budget, and nothing else went wrong: the
	// reviewer still objects and no implementer can change the plan. The task is
	// owed an architect re-plan, not a final failure (DF-6).
	if len(failures) > 0 && len(exhausted) == len(failures) && len(unavailable) == 0 {
		state.Phase = taskstate.Revising
		_ = state.Save(e.Repo.Root)
		e.endNotConverged(ctx, taskID, NotConverged{
			TaskID: taskID, Implementers: exhausted,
			ReviewCycles: e.Config.Workflow.ReviewCycles, Owed: OwedArchitectReplan,
		})
		return
	}
	if len(failures) == 0 && len(ineligible) > 0 {
		// Every implementor was excluded and none failed. Reporting that as
		// "no implementor produced an acceptable candidate" would blame workers
		// that were never asked.
		fail(fmt.Errorf("no eligible implementor remains for this candidate: %s", strings.Join(ineligible, " | ")))
		return
	}
	if len(ineligible) > 0 {
		failures = append(failures, ineligible...)
	}
	fail(fmt.Errorf("no bounded implementor produced an acceptable candidate: %s", strings.Join(failures, " | ")))
}

// productionScopeReplanNote is what the implementer of a replacement plan is
// told about the candidate it inherits. It carries no review finding and no
// standing: the inherited work is material, judged afresh.
const productionScopeReplanNote = "The previous candidate in this worktree was refused before review because it modified existing " +
	"production files its plan did not name. The architect has issued a replacement plan. The worktree's existing changes are " +
	"non-authoritative material: nothing in them was reviewed or carries any standing. Bring the candidate exactly within the " +
	"replacement plan's files -- revert any existing production file it does not name -- and complete the plan."

// scopeRefusalOutcome is how returnProductionScopeRefusal ended: a replacement
// plan to implement, the architect's stop, or a failure already reported.
type scopeRefusalOutcome int

const (
	scopeRefusalReplanned scopeRefusalOutcome = iota
	scopeRefusalStopped
	scopeRefusalFailed
)

// returnProductionScopeRefusal returns a DF-48 production_scope refusal to the
// architect through the canonical continuation (continueAfterAdmissionRefusal)
// and adopts the replacement plan the architect returns: a fresh PlanAttempt,
// routed and granted afresh, whose whole scope replaces the refused one. The
// refused candidate is preserved where it stands, as non-authoritative
// material; nothing it established -- validation, review, cycle or receipt
// standing -- crosses into the replacement.
//
// It reports scopeRefusalReplanned with the replacement plan, or how the
// invocation ended here: scopeRefusalStopped on the architect's REPLY, through
// the architect-reply terminal (workflow.completed, UNREVIEWED), and
// scopeRefusalFailed otherwise, through fail -- a refusal after the task's one architectural
// reconsideration of candidate scope, or an answer that is the refused attempt
// itself (refused by guardProposal before it is routed), each the existing
// PLAN_ADMISSION_REFUSED bound; an unrecordable refusal, an architect turn
// that produced no replacement plan, or a replacement that could not be made
// operative.
//
// The refused material is frozen and armed before any of that can end the
// invocation, so every exit but a replacement disposes of it at the terminal
// boundary (settleRefusedMaterial); only an adopted replacement disarms it.
func (e *Engine) returnProductionScopeRefusal(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID string, tc *taskContext, identity candidate.Identity, plan string, cause error, fail func(error)) (string, scopeRefusalOutcome) {
	// From this moment the candidate is material, not a candidate: its
	// certified observation and every current review binding are replaced, so
	// no certified digest or standing of it reaches the replacement attempt or
	// any terminal receipt.
	e.noteRefusedCandidateMaterial(taskID)
	e.clearOpenReview(taskID)
	// The task's snapshot is reset here, before any architect outcome, to the
	// refused capture's own measurement: an earlier revision's audit, review,
	// paths or required-test results do not describe this material, and a
	// stop records its disposition from this, not from them. The task's
	// required tests are an obligation, not a candidate's standing.
	tc.EvidenceSnapshot = refusedMaterialEvidence(cause, tc.EvidenceSnapshot.RequiredTests)
	// The material is frozen once, under the exact refusal, before anything
	// below can end the invocation: from here every terminal disposes of it.
	if rec, ok := e.admissionRefusalOf(taskID, cause); ok {
		e.armRefusedMaterial(taskID, refusedScopeMaterial{refusalID: rec.RefusalID, identity: identity, evidence: tc.EvidenceSnapshot})
	}
	refusal, err := e.continueAfterAdmissionRefusal(ctx, taskID, cause)
	if err != nil {
		fail(err)
		return "", scopeRefusalFailed
	}
	refused := e.operativePlanAttempt(taskID)
	e.mu.Lock()
	e.planAttemptsOf(taskID).proposalGuard = &refusedProposal{attempt: refused, refusal: refusal, cause: cause}
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.planAttemptsOf(taskID).proposalGuard = nil
		e.mu.Unlock()
	}()
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
		"the candidate's production scope was refused; the candidate is preserved as non-authoritative material and the "+
			"typed scope refusal returns to the architect: "+refusal.Reason,
		refusal))
	why := "candidate production scope refused (refusal " + short12(refusal.RefusalID) + ")"
	revised, err := e.resolveArchitectureForRevision(ctx, sc, start, taskID, tc.Task, productionScopeRefusalPrompt(tc.Task, plan, refusal), why)
	if err != nil {
		fail(err)
		return "", scopeRefusalFailed
	}
	if revised.Decision == "reply" {
		// The architect's stop is a decision, not a failure: it ends through
		// the same architect-reply terminal an initial REPLY takes. The
		// candidate stays where it stands, never minted, retained by decision,
		// and the recorded refusal stays a refusal of the plan's scope. Its
		// disposition is settled before the architect's answer is emitted, so
		// an unrecordable one fails the run instead of completing it.
		if err := e.settleRefusedMaterial(ctx, taskID, event.WorkflowCompleted, event.SourceSystem, runreceipt.OutcomeUnreviewed); err != nil {
			fail(err)
			return "", scopeRefusalFailed
		}
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceArchitect, event.ArchitectSpoke, revised.Message, revised))
		e.emitRunTerminal(ctx, taskID, event.WorkflowCompleted, event.SourceSystem,
			runreceipt.OutcomeUnreviewed, e.candidateStateFor(taskID),
			"the architect stopped the objective in answer to production-scope refusal "+short12(refusal.RefusalID)+
				"; the refused candidate is preserved as non-authoritative material and the refusal stands as a refusal of the plan's scope",
			refusal)
		return "", scopeRefusalStopped
	}
	if strings.TrimSpace(revised.Plan) == "" {
		fail(fmt.Errorf("the architect returned no replacement plan for the production-scope refusal %s; "+
			"the refusal refused the plan's scope, not the objective: %s", short12(refusal.RefusalID), oneLine(revised.Message)))
		return "", scopeRefusalFailed
	}
	if _, err := e.adoptPlanAttempt(ctx, taskID, tc.Task, revised); err != nil {
		fail(err)
		return "", scopeRefusalFailed
	}
	// The worktree continues as material for the replacement attempt, judged
	// afresh under it: nothing is resolved, the refused record is only let go.
	e.disarmRefusedMaterial(taskID)
	applyPlanScope(tc, revised)
	// No validation standing of the refused candidate survives into the
	// replacement's account; the task's required tests are not its standing.
	tc.EvidenceSnapshot = taskstate.Evidence{RequiredTests: tc.EvidenceSnapshot.RequiredTests}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
		"the replacement plan is operative; the next candidate is validated and reviewed anew under it: "+scopeSummary(*tc), nil))
	return revised.Plan, scopeRefusalReplanned
}

// armRefusedMaterial registers m as the task's pending refused material, which
// the terminal boundary (emitRunTerminal) disposes of before any terminal.
func (e *Engine) armRefusedMaterial(taskID string, m refusedScopeMaterial) {
	m.evidence.ChangedPaths = append([]string(nil), m.evidence.ChangedPaths...)
	m.evidence.RequiredTests = append([]string(nil), m.evidence.RequiredTests...)
	e.mu.Lock()
	e.planAttemptsOf(taskID).refusedMaterial = &m
	e.mu.Unlock()
}

// disarmRefusedMaterial lets the pending refused material go without a
// disposition: only for a worktree that continues under a replacement attempt.
func (e *Engine) disarmRefusedMaterial(taskID string) {
	e.mu.Lock()
	e.planAttemptsOf(taskID).refusedMaterial = nil
	e.mu.Unlock()
}

// refusedMaterialDisposition is the disposition a terminal's typed semantics
// give pending refused material. Only an outcome that ends the invocation and
// leaves the task to be resumed keeps it Resumable -- named positively, so a
// terminal added later is final until someone decides otherwise. A stop is
// resumable only when it is the caller's withdrawal (SourceSystem), not a
// human-authority answer to stop (SourceUser).
func refusedMaterialDisposition(source event.Source, outcome runreceipt.Outcome) candidate.Disposition {
	switch outcome {
	case runreceipt.OutcomePlanAdmissionRefused, runreceipt.OutcomeDeferred,
		runreceipt.OutcomeBlockedExternal, runreceipt.OutcomeTimedOut:
		return candidate.Resumable
	case runreceipt.OutcomeStopped:
		if source == event.SourceSystem {
			return candidate.Resumable
		}
	}
	return candidate.Retained
}

// settleRefusedMaterial disposes of the task's pending refused material, if
// any, on behalf of exactly the invocation ctx belongs to, as the terminal it
// precedes is (emitRunTerminal). The invocation is validated, and the task's
// operation guard entered (withOperationGuard), before the material is read:
// a nil, stale or superseded producer is refused, typed, and leaves the
// material, the candidate, the record and the bus as they were (RULING-198).
// The material is let go only once its disposition and the durable
// CandidateResolved evidence of it are committed; a disposition that cannot
// be recorded is returned, naming the refusal, for the caller to end the run
// failed with, and the material stays pending.
func (e *Engine) settleRefusedMaterial(ctx context.Context, taskID string, kind event.Kind, source event.Source, outcome runreceipt.Outcome) error {
	return e.withOperationGuard(ctx, taskID, func(emit func(ev event.Event, durable bool) error) error {
		e.mu.Lock()
		m := e.planAttemptsOf(taskID).refusedMaterial
		e.mu.Unlock()
		if m == nil {
			return nil
		}
		if _, ok := e.resolveHeld(emit, taskID, m.identity, &taskContext{EvidenceSnapshot: m.evidence}, candidate.Resolution{
			Disposition: refusedMaterialDisposition(source, outcome),
			Reason: "refused for production scope (refusal " + m.refusalID + ") and the invocation ended " + string(kind) +
				"; kept as non-authoritative material with no validation, review or receipt standing",
		}); !ok {
			return fmt.Errorf("the material refused for production scope (refusal %s) has no recorded disposition", m.refusalID)
		}
		e.mu.Lock()
		if t := e.planAttemptsOf(taskID); t.refusedMaterial == m {
			t.refusedMaterial = nil
		}
		e.mu.Unlock()
		return nil
	})
}

// refusedMaterialEvidence is the only evidence a candidate refused for
// production scope carries: what its frozen capture measured, with no audit,
// review or required-test result, beside the task's required tests.
func refusedMaterialEvidence(cause error, requiredTests []string) taskstate.Evidence {
	var material taskstate.Evidence
	if scope, ok := productionScopeRefusalOf(cause); ok {
		material = scope.material
	}
	return taskstate.Evidence{
		DiffBytes:     material.DiffBytes,
		ChangedPaths:  append([]string(nil), material.ChangedPaths...),
		RequiredTests: requiredTests,
	}
}

// noteRefusedCandidateMaterial records the current candidate once a DF-48
// production_scope refusal has made it non-authoritative material: work
// exists, no canonical identity will be created for it, and its certified
// observation -- digest and certification -- is replaced whole. The tree it
// froze is kept as what was measured of it.
//
// Every CURRENT review binding -- reviewer, verdict, reviewed digest and
// reviewed tree -- is reset with it: a verdict an earlier revision earned does
// not describe this material. The reviewer trail keeps every completed
// attempt, as history.
func (e *Engine) noteRefusedCandidateMaterial(taskID string) {
	e.withReceipt(taskID, func(f *receiptFacts) {
		next := candidateWith(runreceipt.CandidateUnattempted,
			"the current candidate was refused for production scope before the mint; it is preserved as non-authoritative "+
				"material and no canonical identity is created for it")
		next.capturedTree = f.capturedTree
		next.candBase = f.candBase
		f.replaceCurrentCandidate(next)
		const stale = "not measured: the current candidate was refused for production scope as non-authoritative material; " +
			"no review describes it, and any earlier revision's review is history in the reviewer trail"
		f.provider = runreceipt.UnknownValue(stale)
		f.verdict = runreceipt.UnknownValue(stale)
		f.digest = runreceipt.UnknownValue(stale)
		f.reviewedTree = runreceipt.UnknownValue(stale)
		// The formatter ran over the refused bytes; what it found there is not
		// a fact about any current candidate.
		f.formatterMutation = runreceipt.MeasuredValue(string(runreceipt.FormatterUnsaid),
			"not measured for the current candidate: it was refused for production scope as non-authoritative material, "+
				"and formatter evidence from the refused bytes has no current standing")
	})
}

// productionScopeRefusalPrompt returns a DF-48 production_scope refusal to the
// architect as bounded evidence, through the one refusal rendering.
func productionScopeRefusalPrompt(task, plan string, r planAttemptRefusal) string {
	return fmt.Sprintf(`CANDIDATE PRODUCTION SCOPE REFUSED — THIS PLAN'S SCOPE, NOT THE OBJECTIVE:
A candidate implementing the operative plan modified existing production files that plan does not name, and candidate
inspection refused it before any review. The refusal establishes only that the candidate exceeded this plan's scope;
it does not establish that the objective is impossible. The typed refusal, exactly as recorded:

%s

The refused candidate is preserved in the task's worktree as NON-AUTHORITATIVE material: none of its validation,
review, cycle or receipt standing carries to any plan you return, and every grant is derived again, from scratch,
for that plan. Choose one:
  - include the named paths in a replacement plan if they belong to this objective;
  - return a replacement plan that excludes them, and the next candidate must not modify them;
  - or stop the objective by returning a REPLY decision with your reason.
This is the task's one architectural reconsideration of candidate scope: a later production-scope refusal, naming any
paths, ends this invocation with the refusal named, and so does returning this same plan unchanged.

TASK:
%s

OPERATIVE PLAN:
%s

Return ONLY the same architecture JSON contract as before.`, planAdmissionRefusalEnvelope(r), task, plan)
}

func isProspectiveSurfaceRefutation(err error) bool {
	return err != nil && (strings.HasPrefix(err.Error(), "prospective surface refuted:") || strings.HasPrefix(err.Error(), "test edit refuted:"))
}

// isIgnoredOutputRefutation recognises the refusal of a candidate holding a
// planned ignored output (RULING-385 B1). Terminal like a test-edit refutation:
// planning governed that path as never candidate content, and a later
// implementor has no authority to reinterpret that.
func isIgnoredOutputRefutation(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "ignored output refuted:")
}

// isProductionScopeRefutation recognises the refusal inspectProductionScope
// produces for an existing production file outside the operative plan.
func isProductionScopeRefutation(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "production scope refuted:")
}

// candidateEvidence is what survives a candidate, assembled from what the run
// actually observed rather than from what it intended.
func candidateEvidence(identity candidate.Identity, tc *taskContext) candidate.Evidence {
	snapshot := tc.EvidenceSnapshot
	return candidate.Evidence{
		BaseSHA:        identity.BaseSHA,
		DiffBytes:      snapshot.DiffBytes,
		ChangedPaths:   snapshot.ChangedPaths,
		AuditVerdict:   snapshot.AuditVerdict,
		AuditDetail:    snapshot.AuditDetail,
		ProducedNoWork: snapshot.DiffBytes == 0 && len(snapshot.ChangedPaths) == 0,
	}
}

// observation is what the candidate itself says it holds, read at the moment a
// decision about deleting it is made.
type observation struct {
	DiffBytes    int
	ChangedPaths []string
	// Err is why the candidate could not be read. It is carried rather than
	// returned separately because "I could not look" is a distinct answer from
	// "I looked and it was empty", and the disposal path must not collapse the
	// two.
	Err error
}

// HoldsWork answers the only question disposal may act on.
//
// An unreadable candidate holds work. That is not a guess about its contents:
// deletion is irreversible and observation failed, so the branch that destroys
// something must not be reachable from an answer nobody established.
func (o observation) HoldsWork() bool {
	return o.Err != nil || o.DiffBytes > 0 || len(o.ChangedPaths) > 0
}

// observeCandidate reads the candidate worktree against the base it was cut
// from.
//
// Disposal used to consult tc.EvidenceSnapshot, which is written only after
// validation and a decodable Sensei audit. Every earlier exit -- a validation
// error, an audit transport failure, an undecodable audit, a read-only plan
// that edited -- left that snapshot zeroed while the worktree held real work,
// and the zero was read as "the candidate holds no work". The worktree and
// branch were then deleted and that sentence was recorded as the reason.
//
// The candidate is therefore asked directly. It is the only source that is
// correct at every exit, because it is the thing being destroyed.
func observeCandidate(ctx context.Context, workspace, baseSHA string) observation {
	if strings.TrimSpace(workspace) == "" || strings.TrimSpace(baseSHA) == "" {
		return observation{Err: fmt.Errorf("candidate identity is incomplete: workspace %q base %q", workspace, baseSHA)}
	}
	// Disposal is reached by the paths that cancel this context -- a stop, a
	// timeout -- so inheriting the cancellation would make every interrupted
	// run unreadable, and an unreadable candidate is retained. The leftovers
	// automatic cleanup exists to prevent would come back through the door
	// marked safety. Reading a worktree is a local, bounded operation that is
	// still correct after the work it belonged to was abandoned.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	diff, err := gitx.Repo{Root: workspace}.CandidateDiff(ctx, baseSHA)
	if err != nil {
		return observation{Err: err}
	}
	diff = strings.TrimSpace(diff)
	if diff == "" {
		return observation{}
	}
	return observation{DiffBytes: len(diff), ChangedPaths: changedPaths(diff)}
}

// resolveCandidate records a terminal disposition and says so out loud.
//
// A disposition that fails to record is reported rather than swallowed: the
// whole point is that a candidate can say why it is still here, and a silent
// failure returns it to meaning nothing.
//
// It is made on behalf of exactly the invocation ctx belongs to, under that
// invocation's operation guard (withOperationGuard): a nil, stale, superseded
// or halted producer is refused before the disposition is written, so it
// can neither change the candidate nor record anything of it (RULING-198).
func (e *Engine) resolveCandidate(ctx context.Context, taskID string, identity candidate.Identity, tc *taskContext, r candidate.Resolution) (candidate.Identity, bool) {
	resolved, ok := identity, false
	_ = e.withOperationGuard(ctx, taskID, func(emit func(ev event.Event, durable bool) error) error {
		resolved, ok = e.resolveHeld(emit, taskID, identity, tc, r)
		return nil
	})
	return resolved, ok
}

// resolveHeld is resolveCandidate inside an operation guard: the disposition
// is written, and it is resolved only once its CandidateResolved evidence is
// durably recorded through emit.
func (e *Engine) resolveHeld(emit func(ev event.Event, durable bool) error, taskID string, identity candidate.Identity, tc *taskContext, r candidate.Resolution) (candidate.Identity, bool) {
	r.Evidence = candidateEvidence(identity, tc)
	resolved, err := identity.Resolve(e.Repo.Root, r)
	if err != nil {
		_ = emit(event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
			"candidate disposition not recorded: "+err.Error(), nil), false)
		return identity, false
	}
	if err := emit(event.New(e.SessionID, taskID, event.SourceGit, event.CandidateResolved, resolved.Resolution.Summary(), resolved.Resolution), true); err != nil {
		return resolved, false
	}
	return resolved, true
}

// withOperationGuard runs op on behalf of exactly the invocation ctx belongs
// to, holding taskID's record gate from that invocation's validation through
// op's last commit, so nothing op reads or writes of the task can be
// interleaved with another emission or with the invocation's ending. A
// producer that may not record a candidate disposition of the task -- nil,
// of another task, ended, superseded, halted, or withdrawn -- is refused,
// typed, before op runs: op is never reached, and nothing of the task is
// read, changed, recorded or published. op records only through emit, which
// appends under the held gate (recordHeld).
func (e *Engine) withOperationGuard(ctx context.Context, taskID string, op func(emit func(ev event.Event, durable bool) error) error) error {
	producer := invocationOf(ctx)
	probe := event.New(e.SessionID, taskID, event.SourceGit, event.CandidateResolved, "", nil)
	inv, err := e.emissionOwner(producer, probe)
	if err != nil {
		return refusedEmission(probe, err)
	}
	actx, cancel := appendContext(inv)
	defer cancel()
	release, err := e.enterRecordGate(actx, taskID)
	if err != nil {
		return e.fence(inv, newRecordAppendFailure(probe, err))
	}
	defer release()
	if _, err := e.emissionOwner(producer, probe); err != nil {
		return refusedEmission(probe, err)
	}
	return op(func(ev event.Event, durable bool) error {
		if ev.TaskID != taskID {
			return newRecordAppendFailure(ev, fmt.Errorf("%w: an operation of task %s cannot record task %s", errInvocationForeign, taskID, ev.TaskID))
		}
		return e.recordHeld(actx, producer, e.Store, durable, ev)
	})
}

// disposeIfEmpty removes a candidate that produced nothing, and keeps one that
// produced something.
//
// The asymmetry is deliberate and is the safety property: automatic removal is
// only ever reached by a candidate whose own recorded evidence says it holds no
// work. Anything else is retained as resumable, with the reason attached, for a
// person or a later run to dispose of deliberately.
//
// Evidence is written before git is touched. If the removal then fails, the
// record says the disposition was disposed and the worktree is still present,
// which is a fact somebody can act on — where deleting first and recording
// second loses precisely the case that needs explaining.
func (e *Engine) disposeIfEmpty(ctx context.Context, taskID string, identity candidate.Identity, tc *taskContext, workspace, reason string) {
	// An unsettled candidate -- read from the durable record, not from the
	// copy this run holds -- is neither observed nor removed: its workspace
	// may still be written by an execution nobody proved ended (RULING-358
	// §14). A record that cannot be read is not evidence of safety either.
	if q := unsettledCandidate(e.Repo.Root, taskID); q != nil {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.Status,
			"candidate neither observed nor removed: "+q.Error(), nil))
		return
	}
	// The candidate is read now, not recalled. See observeCandidate.
	seen := observeCandidate(ctx, workspace, identity.BaseSHA)
	if seen.HoldsWork() {
		kept := "the run did not converge and the candidate holds work that resumable state references"
		if seen.Err != nil {
			kept = "the candidate could not be read, so it is kept rather than removed on an unestablished claim: " + seen.Err.Error()
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.Status, kept, nil))
		} else {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.Status,
				fmt.Sprintf("candidate kept so the work is not lost (%d bytes across %d file(s)): %s",
					seen.DiffBytes, len(seen.ChangedPaths), workspace), nil))
			// The snapshot is what gets recorded, so it must agree with what
			// was just seen. A retained candidate described as holding nothing
			// is the same false sentence in the other direction.
			if tc.EvidenceSnapshot.DiffBytes == 0 && len(tc.EvidenceSnapshot.ChangedPaths) == 0 {
				tc.EvidenceSnapshot.DiffBytes = seen.DiffBytes
				tc.EvidenceSnapshot.ChangedPaths = seen.ChangedPaths
			}
		}
		e.resolveCandidate(ctx, taskID, identity, tc, candidate.Resolution{
			Disposition: candidate.Resumable,
			Reason:      kept,
		})
		return
	}

	resolved, ok := e.resolveCandidate(ctx, taskID, identity, tc, candidate.Resolution{
		Disposition: candidate.Disposed,
		Reason:      reason,
	})
	if !ok {
		// The record refused, so nothing is removed. An unrecorded disposal is
		// the gap this mechanism exists to prevent.
		return
	}
	r := *resolved.Resolution
	if err := e.Repo.RemoveWorktree(ctx, workspace); err != nil {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.Status,
			"candidate worktree not removed: "+err.Error(), nil))
	} else {
		r.WorktreeRemoved = true
	}
	if branch := strings.TrimSpace(identity.Branch); branch != "" && r.WorktreeRemoved {
		if err := e.Repo.DeleteBranch(ctx, branch); err != nil {
			e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceGit, event.Status,
				"candidate branch not deleted: "+err.Error(), nil))
		} else {
			r.BranchRemoved = true
		}
	}
	if _, err := resolved.Resolve(e.Repo.Root, r); err != nil {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
			"candidate disposition not updated after removal: "+err.Error(), nil))
	}
}

// resumeAuthority re-asks a Level-3 question that was deferred, exactly as it
// was asked.
//
// Nothing is re-derived on the way in: no preflight, no start gate, no router.
// That is the whole point. The router already exercised authority
// classification and produced this condition; re-running it against a graph
// that may have moved could produce a different question, and answering a
// different question would satisfy a boundary nobody was asked about. The
// question is settled history. What happens after it is answered is not: the
// work re-derives from current evidence, and the recorded answer is honoured
// there by the same mechanism that stops the router asking twice in one task.
func (e *Engine) resumeAuthority(ctx context.Context, task session.Interrupted) {
	var deferred DeferredAuthority
	if err := json.Unmarshal(task.AwaitingAuthority, &deferred); err != nil {
		e.emitRunTerminal(ctx, task.TaskID, event.WorkflowFailed, event.SourceSystem,
			runreceipt.OutcomeFailed, e.candidateStateFor(task.TaskID),
			"the deferred authority question could not be read back, so it cannot be asked again: "+err.Error(), nil)
		return
	}
	if len(deferred.Decision.Options) == 0 {
		e.emitRunTerminal(ctx, task.TaskID, event.WorkflowFailed, event.SourceSystem,
			runreceipt.OutcomeFailed, e.candidateStateFor(task.TaskID),
			"the deferred authority question carried no options, so there is nothing to answer", nil)
		return
	}

	// The record must be about the task being resumed, and this is checked
	// BEFORE anything is started: a binding mismatch must cost nothing.
	//
	// A record that NAMES a different task is a mismatch and is refused; one that
	// names none predates the field, and absence is not disagreement -- reading
	// it as one would make every legacy question unresumable.
	if deferred.TaskID != "" && deferred.TaskID != task.TaskID {
		e.emitRunTerminal(ctx, task.TaskID, event.WorkflowFailed, event.SourceSystem,
			runreceipt.OutcomeFailed, e.candidateStateFor(task.TaskID),
			"the preserved question is bound to task "+deferred.TaskID+", not to this one; it cannot be answered here", nil)
		return
	}
	// A question about a plan attempt is answerable only if that attempt was
	// durably started by this task: the answer will be owned by it, and an
	// identity no record establishes owns nothing. No attempt is minted for it.
	if id := strings.TrimSpace(deferred.PlanAttemptID); id != "" && !task.StartedPlanAttempts[id] {
		e.emitRunTerminal(ctx, task.TaskID, event.WorkflowFailed, event.SourceSystem,
			runreceipt.OutcomeFailed, e.candidateStateFor(task.TaskID),
			"the preserved question names plan attempt "+short12(id)+", which this task never recorded as started; it cannot be answered here", nil)
		return
	}
	// A coverage-gap question whose episode cannot be authenticated is not
	// restored as an authorizable question (RULING-181): refused, typed, before
	// anything starts and before anyone is asked.
	if deferred.Gap != nil {
		if refusal := e.unauthenticatedCoverageRestore(task.TaskID, *deferred.Gap); refusal != nil {
			e.terminateRun(ctx, task.TaskID, task.Task, refusal)
			return
		}
	}
	// A refusal decidable before the answer is consumed is decided before it.
	// The candidate's base and the checkout it governs are read now, so a
	// moved base or a dirty checkout leaves the question standing, unanswered,
	// instead of refusing one step after the answer was persisted
	// (task-1790489127599728062, 2026-09-27).
	if err := e.resumePrecondition(ctx, task.TaskID); err != nil {
		e.terminateRun(ctx, task.TaskID, task.Task, err)
		return
	}
	// A question deferred before the scope was preserved cannot say what it was
	// about, and this must not guess. Reconstructing a scope from the repository
	// as it stands now would attach today's files to an answer about a plan
	// nobody can see -- inventing the authority identity instead of restoring it.
	//
	// So the answer is recorded with the scope the record actually carries
	// (none), and Covers will correctly refuse to settle a scoped re-derivation.
	// The run then re-asks, and THAT question is preserved with its scope. The
	// legacy record is resumable in two steps; it is not silently authoritative
	// in one.
	if !deferred.ScopeRecorded {
		// A GATE, not a warning. The first repair here printed a note and
		// continued, and on 2026-09-13 an agent read that note, concluded the
		// command was inert, and authorized a change in the owner's name. A
		// warning depends on its reader; this does not.
		//
		// The historical scope is NOT reconstructed -- not from the repository,
		// not from the graph, not from the objective, not from a fresh plan.
		// There is no honest way to recover which files a question nobody can
		// see was asked about, so the only admissible answer is one that
		// authorizes nothing.
		e.noteUnprovenAuthorityScope(task.TaskID)
		e.emitIn(ctx, event.New(e.SessionID, task.TaskID, event.SourceSystem, event.Status,
			"this question was deferred before its authority scope was preserved; only the stop option is admissible "+
				"for it, and any answer that would authorize work will be refused with the question left standing", nil))
	}

	// Sensei is started only to persist the answer if one is given. It is not
	// consulted about the question.
	sc, err := sensei.Start(ctx, e.Repo.Root, e.Config.Sensei.Command, e.Config.Sensei.Args)
	if err != nil {
		e.emitRunTerminal(ctx, task.TaskID, event.WorkflowFailed, event.SourceSystem,
			runreceipt.OutcomeFailed, e.candidateStateFor(task.TaskID),
			fmt.Errorf("start Sensei: %w", err).Error(), nil)
		return
	}
	defer sc.Close()

	// The gap identity is restored with the question, so the answer settles
	// exactly the identity it was asked about -- and a re-deferral preserves
	// the same one.
	askCtx := ctx
	if deferred.Gap != nil {
		askCtx = withAuthorityGap(ctx, *deferred.Gap)
	}
	// And the plan attempt it was asked about, which owns the answer.
	askCtx = withPlanAttempt(askCtx, deferred.PlanAttemptID)
	choice, err := e.awaitChoice(askCtx, sc, task.TaskID, deferred.Condition, deferred.Domain, deferred.BaseSHA,
		deferred.Decision, deferred.Decision.Options, deferred.Scope...)
	if err != nil {
		// Deferred again, stopped, or genuinely broken. The workflow does not
		// move past the boundary in any of the three, and which ending it was
		// is not decided here -- one classifier owns that for both paths.
		e.terminateAuthorityOutcome(ctx, task.TaskID, task.Task, err)
		return
	}
	e.emitIn(ctx, event.New(e.SessionID, task.TaskID, event.SourceSystem, event.Status,
		"authority decision answered on resume; continuing the task: "+choice, nil))
	// The objective is the recorded one: every architect turn reads it through
	// recordedObjective, which recovers it from TaskCreated in a restarted
	// process (task-1790481145146367848, 2026-09-27, bound an empty digest here).
	e.execute(ctx, task.TaskID, task.Task)
}

// resumeUnplannedArchitecture continues a task that never reached a plan: the
// turn it is owed is its architect's.
//
// TWO SHAPES REACH HERE and they are the same continuation. One is a task whose
// architect turn a provider blocked. The other has nothing in its record at all:
// task-1789848074761930104 (2026-09-19) answered its standing question, the
// answer was recorded, the run re-entered governed execution, the architect
// began re-planning, and the process died before any plan existed. Its record
// then stated no question, no plan and no block -- and the earlier version of
// this function required a block record, so that task could not be continued by
// any path while its candidate identity sat on disk.
//
// It re-enters execute under the SAME task id, which is exactly what an
// answered authority question does. Nothing is minted: candidate.Establish
// reloads the base recorded for this task (and refuses if HEAD moved), the
// start gate re-certifies against the graph as it is now, and any human answer
// this task already gave is honoured from the session record by
// applyAnsweredCondition -- which settles the question it was asked, about the
// files it was asked about, and no other. What is retried is the architect turn.
func (e *Engine) resumeUnplannedArchitecture(ctx context.Context, task session.Interrupted) {
	// A block record that NAMES a different task is a mismatch and refuses
	// before anything starts. A task with NO block record is the ordinary
	// unplanned case and is continued: absence of a block is not a defect, it
	// is a task that was interrupted while nothing was blocking it.
	owed := "it has no recorded plan, so the architect turn is the one it never took"
	var record any
	if len(task.BlockedExternal) != 0 {
		block, err := ParseExternalBlock(task.BlockedExternal)
		if err == nil && block.TaskID != task.TaskID {
			err = fmt.Errorf("the external block record is bound to task %s, not to this one", block.TaskID)
		}
		if err != nil {
			e.emitRunTerminal(ctx, task.TaskID, event.WorkflowFailed, event.SourceSystem,
				runreceipt.OutcomeFailed, e.candidateStateFor(task.TaskID),
				"the task cannot be resumed at its blocked turn: "+err.Error(), nil)
			return
		}
		owed, record = block.Describe(), block
	}
	// The objective is the recorded one, read through recordedObjective. A
	// process that still holds it -- the TUI that took the /run -- keeps its
	// provenance exactly; a restarted process recovers the bytes from
	// TaskCreated under the resumption's own provenance, which establishes no
	// human (the safe direction, as in TestAResumedTaskDoesNotInventHumanAuthority).
	e.emitIn(ctx, event.New(e.SessionID, task.TaskID, event.SourceSystem, event.Status,
		"resuming the same task at the turn it is owed ("+owed+"); the objective, task identity and "+
			"candidate base are the recorded ones", record))
	e.execute(ctx, task.TaskID, task.Task)
}

// Resume continues a task that was interrupted after its plan was approved. The
// candidate worktree still holds the work, so this re-enters the implementation
// stage with the reviewer's last findings rather than re-deciding the plan.
//
// It is ResumeTask for a caller that only asks WHICH task was resumed, and it
// cannot return before the invocation's pre-binding outcome is settled: it
// returns the task's ID once this engine's session is bound to the task's
// lineage and the run proceeds, and "" when the attempt was refused before
// binding -- no task was resumed, and nothing of it was recorded or
// published. A caller that acts on the refusal itself takes ResumeTask, whose
// ResumeAttempt carries it typed; the CLI and TUI do.
func (e *Engine) Resume(ctx context.Context, task session.Interrupted) string {
	attempt := e.ResumeTask(ctx, task)
	if attempt.Binding().Refusal != nil {
		return ""
	}
	return attempt.TaskID
}

// ResumeTask is the canonical Resume, returning the invocation's own
// ResumeAttempt, which is created -- and the invocation admitted as its
// task's one live invocation -- before the invocation starts. The attempt's
// Binding is settled exactly once: with the verified binding of this
// engine's session to the task's lineage, before the run records anything,
// or with the typed pre-binding refusal, after which the invocation returns
// having recorded and published nothing. An attempt made while another
// invocation of the task is live is refused with ErrTaskInvocationLive, as
// its own outcome only: the live invocation is untouched.
//
// The caller's projection is the task's canonical projection
// (session.CanonicalInterrupted, which every production caller reads through
// FindActive or the interactive startup; RULING-220 D9). One whose history
// could not be projected (Interrupted.Unavailable) is refused before anything
// is admitted, and once the session is bound the task's canonical member
// history in the record it is now bound to must still hold it as active and
// projectable (canonicalTask), or the invocation ends, typed, before any lane
// reads anything. The caller's projection only SELECTS the task: the lane and
// question it was selected for must be the canonical projection's
// (resumeLaneRefusal, deferredAuthorityRefusal), and every lane, restoration
// and continuation after binding reads the post-bind canonical projection.
func (e *Engine) ResumeTask(ctx context.Context, task session.Interrupted) *ResumeAttempt {
	if task.Unavailable != nil {
		return refusedResumeAttempt(e, task.TaskID, newRecordAppendFailure(
			event.New(e.SessionID, task.TaskID, event.SourceSystem, session.SessionLineageBound, "", nil), task.Unavailable))
	}
	inv, err := e.admitInvocation(ctx, task.TaskID)
	if err != nil {
		return refusedResumeAttempt(e, task.TaskID, newRecordAppendFailure(
			event.New(e.SessionID, task.TaskID, event.SourceSystem, session.SessionLineageBound, "", nil), err))
	}
	attempt := &ResumeAttempt{TaskID: task.TaskID, e: e, inv: inv, bound: make(chan struct{})}
	go func() {
		defer e.endInvocation(inv)
		// No path leaves the caller waiting for the binding: an invocation
		// that returns before settling it settles it as refused.
		defer func() {
			attempt.settle(ResumeBinding{TaskID: task.TaskID, Refusal: newRecordAppendFailure(
				event.New(e.SessionID, task.TaskID, event.SourceSystem, session.SessionLineageBound, "", nil),
				errors.New("the resume invocation ended before its session lineage was bound"))})
		}()
		ctx := inv.ctx
		// No other invocation of the task, in any Engine or process, may be
		// operative while this one binds and runs: the holder Store's
		// invocation lease is taken first, and refused typed before any
		// lineage transition is written.
		if refused := e.leaseInvocation(ctx, inv, e.Store, session.SessionLineageBound); refused != nil {
			attempt.settle(ResumeBinding{TaskID: task.TaskID, Refusal: refused})
			return
		}
		// THE CONTAINMENT GATE (RULING-373 §6-§8), under the lease, before
		// the lineage is bound and before any lane, question, answer or
		// workspace is reached: no implementer write may start without an
		// authoritative containment decision for the task being continued.
		// An unsettled workspace, or one whose record cannot be observed
		// under its lock, is the typed pre-binding refusal: nothing is
		// recorded or published, no terminal is invented, and the standing
		// question stays unanswered. The lease stays held from this
		// observation through the continuation.
		if refused := e.resumeContainmentRefusal(inv, task.TaskID); refused != nil {
			attempt.settle(ResumeBinding{TaskID: task.TaskID, Refusal: refused})
			return
		}
		// This session may record nothing of the task until the task's
		// session lineage names it current (70B2a1).
		lineage, refused := e.bindLineage(inv, task.TaskID)
		if refused != nil {
			attempt.settle(ResumeBinding{TaskID: task.TaskID, Refusal: refused})
			return
		}
		attempt.settle(ResumeBinding{TaskID: task.TaskID, CurrentSessionID: lineage.Tip()})
		// THE CANONICAL TASK. The record this session is now bound to must
		// still hold the task as active in its member history, and its P9
		// state must be read from that history: a history that cannot be
		// projected, or that shows the task ended in its own lineage, ends
		// the invocation, typed, before any lane, answer or restoration
		// reads anything.
		canonical, err := e.canonicalTask(task.TaskID)
		if err == nil {
			err = e.taskHistoryRefusal(task.TaskID)
		}
		if err == nil && len(task.AwaitingAuthority) != 0 {
			// The question is answerable only as the task's own: the standing
			// question of its canonical member history, asked by a session of
			// its lineage. Refused, typed, before anyone is asked.
			err = deferredAuthorityRefusal(task, canonical, lineage)
		}
		if err == nil {
			err = resumeLaneRefusal(task, canonical)
		}
		if err != nil {
			// The objective recorded beside the refusal is the canonical
			// one's whenever the history could be projected at all.
			objective := task.Task
			if canonical.TaskID != "" {
				objective = canonical.Task
			}
			e.beginReceipt(task.TaskID)
			e.terminateRun(ctx, task.TaskID, objective, err)
			return
		}
		// THE CALLER'S PROJECTION SELECTED THE TASK; THE CANONICAL ONE DECIDES
		// IT. From here every lane, restoration, objective, plan, grant,
		// review, re-plan and refusal reads the post-bind canonical projection
		// -- never a caller value that may be stale, forged, or older than a
		// transition recorded between discovery and binding. The caller's value
		// was used only to check the lane and question it asked for, above.
		task = canonical
		// A resumed task keeps the mode it was running in. Resumption is not a
		// new entry point a person chose, so its provenance says so.
		e.announceMode(ctx, task.TaskID, governedMode(ResumedGoverned))
		// A PLANNED resume -- the one continued below rather than re-entering
		// execute -- owns its receipt, and opens it here, before anything can
		// end the invocation. A resumed invocation is a run, and it owes its
		// own receipt. Without one every fact it measured -- the world it
		// re-certified, the plan it carried, the tree an ACCEPT was bound to --
		// was recorded into nothing, and the mint refused an accepted candidate
		// with "no bounded review delivered a content identity" (DF-9,
		// 2026-09-19). The unplanned and question branches re-enter execute,
		// which opens its own.
		planned := len(task.AwaitingAuthority) == 0 && task.Planned
		if planned {
			e.beginReceipt(task.TaskID)
			// The receipt opens with candidate_state NONE, a positive claim. A
			// resumed task may already hold a retained candidate, and a failure
			// before implement measures it -- a refused restoration included --
			// would record "no candidate" beside work sitting on disk (canonical
			// review of #194 at b23a8ae). So the inherited candidate is measured
			// first, before anything here can fail.
			if inherited, ok, err := candidate.Load(e.Repo.Root, task.TaskID); err == nil && ok {
				e.noteInheritedCandidate(task.TaskID, observeInherited(ctx, inherited))
			} else {
				e.noteCandidateWorkUnmeasured(task.TaskID)
			}
		}
		// The refusal routing state is reconstructed from the durable
		// PlanAttemptID-bound refusals before any architect turn; no grant or
		// operative attempt is restored or minted from them.
		if err := e.restorePlanAdmissionRefusals(task); err != nil {
			if !planned {
				e.beginReceipt(task.TaskID)
			}
			e.terminateRun(ctx, task.TaskID, task.Task, err)
			return
		}
		if len(task.AwaitingAuthority) != 0 {
			e.resumeAuthority(ctx, task)
			return
		}
		// NO PLAN, NO IMPLEMENTATION TO RESUME. Everything below this point
		// restores a bound plan and hands a candidate back to an implementer,
		// and a task that never had a plan has neither. It is owed the architect
		// turn instead -- whether a provider blocked that turn or the process
		// simply died before it produced one.
		if !task.Planned {
			e.resumeUnplannedArchitecture(ctx, task)
			return
		}
		// The receipt opened, and the inherited candidate measured, above.
		// The same classifier execute uses: blocked stays blocked, a deferred
		// question stays deferred, a stop is a stop, and only a failure fails.
		fail := func(err error) { e.terminateRun(ctx, task.TaskID, task.Task, err) }
		sc, err := sensei.Start(ctx, e.Repo.Root, e.Config.Sensei.Command, e.Config.Sensei.Args)
		if err == nil {
			pid, ok := sc.ServingPID()
			e.noteServingProducer(task.TaskID, pid, ok)
		} else {
			e.noteServingProducer(task.TaskID, 0, false)
		}
		if err != nil {
			fail(fmt.Errorf("start Sensei: %w", err))
			return
		}
		defer sc.Close()

		// Evidence is re-read rather than restored from the log. The graph may
		// have moved while the process was gone, and a resumed task must be
		// governed by what Sensei says now.
		workspaceStatus, err := sc.CallTool("sensei_workspace_status", map[string]any{"repo": e.Repo.Root})
		if err != nil {
			fail(fmt.Errorf("Sensei workspace status: %w", err))
			return
		}
		e.emitIn(ctx, event.New(e.SessionID, task.TaskID, event.SourceSensei, event.SenseiResult, firstText(workspaceStatus), workspaceStatus.Structured))

		// Resume re-runs the full start gate, not just the workspace read. A
		// task interrupted an hour ago was certified against the graph as it
		// stood then; the graph may have been rebuilt, gone stale, or lost its
		// domain binding since. Resuming on the strength of the earlier
		// certification would carry a receipt across a gap in which the thing
		// it certified changed.
		preflightArgs := map[string]any{"task": task.Task, "files": []string{}, "mode": "compact"}
		if domain := sensei.RepositoryDomain(workspaceStatus); domain != "" {
			preflightArgs["domain"] = domain
		}
		// THE SUBJECT REVISION IS CAPTURED BEFORE THE QUESTION IS ASKED.
		//
		// Reading HEAD after the response attaches the CHECKOUT AS IT IS NOW to a
		// verdict whose question was issued against the checkout as it was then. If
		// HEAD moves while the call is in flight the envelope pairs an answer with
		// a subject it was never asked about -- a smaller version of the #134
		// defect, produced by the repair for it.
		subjectRevision := repositoryHead(ctx, e.Repo)
		preflight, err := sc.CallTool("awareness_preflight", preflightArgs)
		if err != nil {
			fail(fmt.Errorf("Sensei preflight: %w", err))
			return
		}
		e.emitIn(ctx, event.New(e.SessionID, task.TaskID, event.SourceSensei, event.SenseiResult, firstText(preflight),
			e.preflightRecord(preflightArgs, preflight.Structured,
				subjectRevision, sensei.PreflightGraphDigest(preflight))))

		head := repositoryHead(ctx, e.Repo)
		start, err := certifyStart(workspaceStatus, preflight, head,
			domainFromRemote(e.Repo.OriginURL(ctx)), awarenessAddress(e.Config.Sensei.Args))
		if err != nil {
			e.emitIn(ctx, event.New(e.SessionID, task.TaskID, event.SourceSensei, event.Status, err.Error(), preflight.Structured))
			e.reportOutcome(ctx, "blocked", task.Task, err.Error())
			fail(err)
			return
		}
		// Re-read, re-certified, re-bound. A resumed task takes the graph world
		// THIS start certified, not the one the previous run recorded: the graph
		// may have been rebuilt while the task was not running, and resurrecting
		// the old commit would attribute the new rules to the old generation.
		e.bindGraph(ctx, task.TaskID, start)
		e.noteWorld(task.TaskID, head, start.GraphDigest())

		// A resumed task already has a base recorded. Establish loads it rather
		// than re-deriving one, which is what keeps the base immutable across a
		// restart -- and it must not re-check cleanliness, because the tree may
		// legitimately hold this task's own earlier governance writes.
		// Its containment is decided by the one containment check, as strong
		// as the admission's (RULING-373 §11).
		identity, ok, idErr := containmentCheck(e.Repo.Root, task.TaskID)
		if idErr != nil {
			fail(idErr)
			return
		}
		if !ok {
			fail(fmt.Errorf("cannot resume %s: no candidate identity was recorded for it", task.TaskID))
			return
		}
		// Defence in depth (RULING-374 §19): containmentCheck already refused
		// an unsettled record above. Should this ever be reached, it is the
		// same gate's decision over the same locked read, and is carried as
		// that gate's refusal.
		if q := identity.Quarantine(); q != nil {
			fail(&containmentAdmissionRefusal{err: q})
			return
		}

		// Who authored the bound is re-established from the session record
		// before anything could revise it. A supplied plan whose record cannot
		// be reconstructed is not resumed under the architect instead.
		bound, err := e.restorePlanBound(task)
		if err != nil {
			fail(err)
			return
		}
		// THE ONE OPERATIVE PLAN ATTEMPT, reconstructed and verified before any
		// plan-local authority is restored: the grants below are accepted only
		// when bound to exactly this identity.
		if err := e.restorePlanAttempt(task, identity.BaseSHA); err != nil {
			fail(err)
			return
		}
		// The prospective authorization is restored from the record it was
		// written to, bound to the candidate's pinned base. Routing does not
		// re-run on resume, so it is the only source of the facts the
		// post-creation inspection checks against (sensei#312 cycle 3).
		// Existing-test edit authority is RE-ESTABLISHED, not restored: the
		// grants are recomputed from the pinned world through the same
		// derivation and predicate routing used, and the record must match
		// them exactly, or the resume refuses (sensei-code#101 review).
		// Side-effect free: a resume computes and compares; it never records.
		// Recording here minted authority on a SECOND resume, which read the
		// first resume's write as the run's own record.
		recomputed, _ := e.coverageAtWorld(ctx, task.TaskID, bound.Files, bound.Prospective)
		if err := e.restoreTestEditGrants(task, recomputed.edits, bound.Files, identity.BaseSHA); err != nil {
			fail(err)
			return
		}
		if err := e.restoreProspectiveGrants(task, bound.Prospective, identity.BaseSHA); err != nil {
			fail(err)
			return
		}
		// The verified attempt now owns the verified grant state.
		if op := e.operativePlanAttempt(task.TaskID); op.ID != "" {
			e.installOperativePlanAttempt(task.TaskID, op)
		}
		tc := taskContext{
			Task:            task.Task,
			Identity:        identity,
			Conversation:    e.conversationSoFar(task.Task, 40),
			WorkspaceStatus: firstText(workspaceStatus),
			Preflight:       firstText(preflight),
			Rationale:       bound.Rationale,
			Files:           bound.Files,
			Steps:           bound.Steps,
			Domain:          start.Domain(),
			Mode:            bound.Mode,
			Consequences:    bound.Consequences,
			Invariants:      bound.Invariants,
			Prospective:     bound.Prospective,
			PlanSource:      bound.Source,
			PlanDigest:      task.PlanDigest,
			AwaitingReview:  task.AwaitingReview,
		}
		// Which review is owed decides what the resumed cycle is told. An
		// unanswered request and an advisory accept are different facts, and
		// telling a reviewer that a never-judged candidate "was accepted" would
		// be a claim nobody made.
		tc.WaitingReview = waitingReviewFrom(task)
		carried := ""
		switch {
		case task.AwaitingReview && tc.WaitingReview != nil:
			carried = "This candidate stands, validated and audited. Its review request " + tc.WaitingReview.RequestID +
				" got no answer before its deadline. Nothing about it was objected to. What it owes is that review, not a change."
		case task.AwaitingReview && recordedReviewKind(task) == "advisory":
			carried = "This candidate stands and was accepted by a reviewer whose independence could not be " +
				"established. Nothing about it was objected to. What it owes is an independent review, not a change."
		case task.AwaitingReview:
			carried = "This candidate stands and owes a review. Its recorded obligation could not be read in full, " +
				"so nothing is claimed about any earlier review. What it owes is a review, not a change."
		}
		if r := strings.TrimSpace(task.Review); carried == "" && r != "" {
			carried = "This candidate was interrupted before it converged. Its changes are already present.\n\nThe last review said:\n" + r
		}
		plan := bound.Plan
		// An owed review comes first; otherwise a task that did not converge, or
		// whose architect re-plan was blocked, is owed that re-plan BEFORE any
		// implementer is asked again -- re-running the same plan against the same
		// objection is what did not converge.
		if !task.AwaitingReview {
			why, owed, err := owedReplan(task.NotConverged, task.BlockedExternal, task.TaskID)
			if err != nil {
				fail(fmt.Errorf("the task cannot be resumed at its owed re-plan: %w", err))
				return
			}
			// An owed plan-admission refusal -- first occurrence or parked
			// repeat -- is owed an architect turn too, never implementer work
			// under the older plan its replacement was meant to supersede.
			if r, refused := e.owedPlanAdmissionRefusal(task.TaskID); !owed && refused {
				why, owed = "plan attempt "+short12(r.PlanAttemptID)+" was refused at admission (refusal "+
					short12(r.RefusalID)+") and no admitted plan has replaced it: "+r.Reason, true
			}
			if owed {
				e.emitIn(ctx, event.New(e.SessionID, task.TaskID, event.SourceSystem, event.Status,
					"resuming the same task at the architect re-plan it is owed: "+why, nil))
				revised, err := e.resolveArchitectureForRevision(ctx, sc, start, task.TaskID, task.Task,
					replanPrompt(task.Task, plan, why, task.Review), why)
				if err != nil {
					fail(err)
					return
				}
				if strings.TrimSpace(revised.Plan) == "" {
					fail(errors.New("the architect did not return a revised bounded plan for the owed re-plan"))
					return
				}
				// Recorded as THE plan, exactly as execute records one. A re-plan
				// held only in memory left two wrong continuations after any later
				// interruption: re-plan again from the plan that did not converge, or
				// continue the candidate under that plan. This plan discharges the
				// obligation (FindInterrupted) and binds every later resume.
				if _, err := e.adoptPlanAttempt(ctx, task.TaskID, task.Task, revised); err != nil {
					fail(err)
					return
				}
				plan = revised.Plan
				// The WHOLE scope moves to the revised plan -- files and prospective
				// surfaces included. Moving only the prose left the resumed candidate
				// captured and inspected under the old plan's files (canonical review
				// of #194 at b23a8ae).
				applyPlanScope(&tc, revised)
				e.emitIn(ctx, event.New(e.SessionID, task.TaskID, event.SourceSystem, event.Status,
					"the resumed candidate continues under the re-planned scope: "+scopeSummary(tc), nil))
				carried = "The architect re-planned this task because the candidate did not converge under the previous plan. " +
					"Reconcile the existing candidate with the revised plan.\n\nThe last review said:\n" + strings.TrimSpace(task.Review)
			}
		}
		// The plan this invocation carries: the supplied bound, or
		// the architect's plan -- the re-planned one when a re-plan was owed. A
		// supplied bound is never re-planned: restorePlanBound put it back in
		// memory above, so resolveArchitectureForRevision refuses before any plan
		// changes (TestARestartedEngineStillRefusesToRePlanASuppliedPlan).
		// Either way it is named by its verified PlanAttemptID; the supplied
		// digest is provenance beside it.
		supplied := ""
		if bound.Source == PlanSupplied {
			supplied = task.PlanDigest
		}
		if op := e.operativePlanAttempt(task.TaskID); op.ID != "" || supplied != "" {
			e.notePlan(task.TaskID, supplied, op.ID)
		} else {
			e.notePlanUnidentified(task.TaskID)
		}
		e.emitIn(ctx, event.New(e.SessionID, task.TaskID, event.SourceSystem, event.Status,
			"resuming the interrupted candidate rather than starting over", nil))
		e.implement(ctx, sc, start, task.TaskID, &tc, plan, carried, fail)
	}()
	return attempt
}

// resumeContainmentRefusal is ResumeTask's containment gate: nil when the
// one containment check (containmentCheck) establishes the task's candidate
// workspace absent or settled, else the typed pre-binding refusal
// (ErrResumeContainmentRefused, wrapping the containment error), which halts
// inv before anything of the task is recorded or published.
func (e *Engine) resumeContainmentRefusal(inv *invocation, taskID string) *RecordAppendFailure {
	if _, _, err := containmentCheck(e.Repo.Root, taskID); err != nil {
		return e.fence(inv, newRecordAppendFailure(
			event.New(inv.sessionID, taskID, event.SourceSystem, session.SessionLineageBound, "", nil),
			fmt.Errorf("%w: %w", ErrResumeContainmentRefused, err)))
	}
	return nil
}

// applyPlanScope is the one mapping from a plan to the scope a candidate is
// worked, captured and inspected under. execute, every in-cycle re-plan and a
// resumed re-plan go through it, so a plan cannot move only part of its scope.
func applyPlanScope(tc *taskContext, d architectureDecision) {
	tc.Rationale = d.Summary
	tc.Files = d.Files
	tc.Steps = d.Steps
	tc.Mode = planMode(d.Mode)
	tc.Consequences = d.Consequences
	tc.Invariants = d.Invariants
	tc.Prospective = d.ProspectiveSurfaces
}

// scopeSummary names the files and prospective surfaces a candidate is bound
// to, for the record.
func scopeSummary(tc taskContext) string {
	files := "files " + strings.Join(tc.Files, ", ")
	if len(tc.Files) == 0 {
		files = "no planned files"
	}
	var surfaces []string
	for _, p := range tc.Prospective {
		surfaces = append(surfaces, p.Path)
	}
	if len(surfaces) == 0 {
		return files
	}
	return files + "; prospective " + strings.Join(surfaces, ", ")
}

// repoHead adapts the context-taking git surface to the narrow interface the
// candidate package needs, so identity policy stays testable without a repo.
type repoHead struct {
	ctx  context.Context
	repo gitx.Repo
}

func (r repoHead) Head() (string, error)  { return r.repo.Head(r.ctx) }
func (r repoHead) IsClean() (bool, error) { return r.repo.IsClean(r.ctx) }

// senseiProposer adapts the MCP client to the narrow write surface the
// authority package needs, so resolutions can be submitted without that package
// depending on the transport.
type senseiProposer struct{ sc *sensei.Client }

func (p senseiProposer) CallTool(name string, args map[string]any) (authority.ToolResult, error) {
	if p.sc == nil {
		return authority.ToolResult{}, errors.New("Sensei is unavailable, so the resolution cannot be proposed")
	}
	result, err := p.sc.CallTool(name, args)
	if err != nil {
		return authority.ToolResult{}, err
	}
	return authority.ToolResult{Structured: result.Structured, Text: firstText(result), IsError: result.IsError}, nil
}

// taskState assembles the semantic position of a task from what is currently
// known. It is deliberately a projection of live facts rather than a record
// loaded from disk: the file exists so a later process can read the position,
// not so this one can skip establishing it.
func (e *Engine) taskState(taskID string, tc *taskContext, id candidate.Identity, start certifiedStart) (taskstate.State, error) {
	required := make([]string, 0, len(start.RequiredActions()))
	required = append(required, start.RequiredActions()...)
	answered, err := e.authorityDecisions(taskID)
	if err != nil {
		return taskstate.State{}, err
	}
	return taskstate.State{
		TaskID: taskID, SessionID: e.SessionID, Task: tc.Task, Domain: id.Domain,
		BaseSHA: id.BaseSHA, Worktree: id.Worktree, Branch: id.Branch,
		Contract: taskstate.Contract{
			Rationale:    tc.Rationale,
			Steps:        tc.Steps,
			Consequences: tc.Consequences,
			Invariants:   tc.Invariants,
		},
		Authority:        answered,
		Evidence:         taskstate.Evidence{RequiredTests: required},
		Phase:            taskstate.Planning,
		GraphBuildCommit: start.GraphBuildCommit(),
		ObservedAt:       time.Now().UTC(),
	}, nil
}

// authorityDecisions reads the human decisions already made for this task out
// of the session record, so a worker never reopens a settled question.
//
// It reads the event log rather than a decisions file, because the event log is
// the record that already exists and a second one would need reconciling.
//
// It reads the task's canonical member history (session.Store.TaskHistory)
// and nothing else: an answer a foreign session recorded decided nothing for
// this task. A history that cannot be read or projected is the typed refusal,
// never an empty set of decisions.
func (e *Engine) authorityDecisions(taskID string) ([]taskstate.AuthorityDecision, error) {
	if e.Store == nil {
		return nil, nil
	}
	history, err := e.memberHistory(taskID)
	if err != nil {
		return nil, taskHistoryRestorationRefusal(taskID, err)
	}
	var out []taskstate.AuthorityDecision
	for _, ev := range history {
		if ev.Kind != event.AuthorityResolved {
			continue
		}
		var res authority.Resolution
		if json.Unmarshal(ev.Payload, &res) != nil || strings.TrimSpace(res.Question) == "" {
			continue
		}
		out = append(out, taskstate.AuthorityDecision{
			Question:  res.Question,
			Condition: res.Condition,
			Chosen:    res.OptionLabel,
			Durable:   res.Durable(),
			DecidedAt: res.DecidedAt,
		})
	}
	return out, nil
}

// openFindings turns what the last cycle produced into the list the next worker
// has to clear. An empty list is left empty rather than padded: inventing a
// finding to look thorough would send the next worker after nothing.
// openFindingsWith is openFindings plus the obligations an advisory review left
// standing, so the durable record of the task says what was never established.
func openFindingsWith(review, audit string, cause error, obligations []string) []taskstate.Finding {
	out := openFindings(review, audit, cause)
	for _, o := range obligations {
		out = append(out, taskstate.Finding{Source: "review obligation", Detail: o})
	}
	return out
}

func openFindings(review, audit string, cause error) []taskstate.Finding {
	var out []taskstate.Finding
	if r := strings.TrimSpace(review); r != "" {
		out = append(out, taskstate.Finding{Source: "reviewer", Detail: r})
	}
	if a := strings.TrimSpace(audit); a != "" {
		out = append(out, taskstate.Finding{Source: "sensei audit", Detail: a})
	}
	if cause != nil {
		out = append(out, taskstate.Finding{Source: "previous worker stopped", Detail: cause.Error()})
	}
	return out
}

// answeredConditions reports the certifiability conditions this task has
// already put to the human, and whether each answer authorized the work.
//
// It exists because authorizing does not change the graph. The router reads
// Sensei, Sensei still reports the region uncovered, and without this the same
// condition escalates again on the very next plan -- which is what happened:
// one acceptance run asked the human the identical question thirteen times and
// never reached a candidate. The human's answer has to be remembered by the
// thing that would otherwise ask again.
//
// This is deliberately run-scoped and read from the session record. It is not a
// cache of canon and it does not make the answer project knowledge: that path
// is authority.Persist, and it stays separate. What is remembered here binds
// this task only, which is exactly the status a resolution has before Sensei
// promotes it.
//
// Only the task's canonical member history is read (session.Store.TaskHistory):
// an answer a foreign session recorded authorizes nothing here, and a history
// that cannot be read or projected is the typed refusal -- never an empty set
// of answers, which would read as "never asked".
func (e *Engine) answeredConditions(taskID string) ([]authority.Resolution, error) {
	var out []authority.Resolution
	if e.Store == nil {
		return out, nil
	}
	events, err := e.memberHistory(taskID)
	if err != nil {
		return nil, taskHistoryRestorationRefusal(taskID, err)
	}
	scope, epochAt := answerScopeOf(taskID, events)
	pending := e.pendingPlanAttempt(taskID).ID
	for i, ev := range events {
		if ev.Kind != event.AuthorityResolved {
			continue
		}
		var res resolvedAuthority
		if json.Unmarshal(ev.Payload, &res) != nil {
			continue
		}
		// Only an answer the pending attempt may consume: its own, or one given
		// in the resolution it was routed in (answerScope).
		if !scope.admits(res.PlanAttemptID, epochAt[i], pending) {
			continue
		}
		// An answer about an identified gap is owned by P9 and applies to that
		// identity alone (gapSettlement). Matching it here by condition text
		// would let an answer about one gap authorize another that happens to
		// read the same.
		if res.Gap != nil && res.Gap.Identified() {
			continue
		}
		// A revise answer refuses this plan and leaves the condition open, so
		// the next plan is routed on its own merits. Recording it here would
		// make "require another design" unsatisfiable against a condition that
		// is a property of the region: every redesign reaches it again and is
		// refused by the human's own request for a redesign.
		if !res.Outcome.Settles() {
			continue
		}
		if strings.TrimSpace(res.Condition) != "" {
			out = append(out, res.Resolution)
		}
	}
	return out, nil
}

// answerScopeOf reads a task's answer scope out of its session record, and the
// epoch each event was recorded in: the same reading gapResolutions hydrates.
func answerScopeOf(taskID string, events []event.Event) (answerScope, []int) {
	scope := answerScope{started: map[string]bool{}}
	epochAt := make([]int, len(events))
	for i, ev := range events {
		epochAt[i] = scope.epoch
		if ev.TaskID != taskID || (ev.Kind != event.PlanAttemptStarted && ev.Kind != event.PlanProposed) {
			continue
		}
		var bound struct {
			ID string `json:"plan_attempt_id"`
		}
		if json.Unmarshal(ev.Payload, &bound) != nil || bound.ID == "" {
			continue
		}
		if ev.Kind == event.PlanAttemptStarted {
			scope.started[bound.ID] = true
		} else {
			scope.transition(bound.ID)
		}
	}
	return scope, epochAt
}

// applyAnsweredCondition decides what to do with a routing whose condition the
// human has already settled for this task.
//
// authorized reports whether the run may proceed without asking again. asked
// reports whether the question has been put at all, so a caller can tell "the
// human said yes" from "the human has not been asked".
//
// A task history that cannot be read as the task's canonical lineage claims
// neither: it is recorded as the task's unavailable state
// (noteTaskHistoryUnavailable), which every caller reads (historyUnavailable)
// before it acts on either answer.
func (e *Engine) applyAnsweredCondition(taskID, condition string, scope ...string) (authorized, asked bool) {
	// Matched on the plan as well as the question. A condition is a property of
	// the region, not of the work: reusing an answer across plans let one yes
	// authorize a later plan touching entirely different files.
	//
	// Coverage is subset-tolerant, so a re-plan that stays inside what was
	// authorised is not a new question. Exact matching re-asked the human the
	// identical thing because the architect's file list shifted by a file
	// between rounds.
	//
	// A refusal that covers this plan governs over an authorisation that also
	// covers it. Both were given about a region containing this work, and
	// between "you may" and "you may not" the only safe reading is the refusal.
	answered, err := e.answeredConditions(taskID)
	if err != nil {
		e.noteTaskHistoryUnavailable(taskID, err)
		return false, false
	}
	for _, res := range answered {
		if !res.Covers(condition, scope) {
			continue
		}
		if !res.Outcome.Permits() {
			return false, true
		}
		authorized, asked = true, true
	}
	return authorized, asked
}

// oneLine flattens a multi-line review into something readable inside an error.
func oneLine(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " · "))
	if len(s) > 300 {
		return s[:300] + "…"
	}
	return s
}

// validate runs the required checks and returns evidence bound to the candidate
// content the reviewer will actually see.
//
// The returned diff may differ from the one passed in: a formatter rewrites the
// candidate, so the diff is re-read after formatting and the certifying checks
// are bound to that. Returning the new diff rather than mutating in place makes
// it impossible for a caller to keep using the pre-format bytes by accident.
//
// intended are the plan's declared paths, and they are passed through to the
// re-read for the same reason the first capture takes them: the boundary keeps
// an artifact the plan named and refuses one it did not. Re-reading through a
// different boundary would return a diff the caller's own capture of the same
// worktree disagrees with, over a file both of them are right about.
func (e *Engine) validate(ctx context.Context, taskID, base string, envelope broker.Envelope, repo gitx.Repo, diff string, intended []string) (validation.Bundle, string, error) {
	permits := validationPermits(envelope)
	// The baseline is created lazily and only when a check has already failed:
	// attribution costs a second checkout and a second execution, and is worth
	// paying only for a result something is about to act on.
	var baselinePath string
	// keepBaseline suppresses the baseline's ordinary removal when an
	// execution of this validation has no established teardown: the baseline
	// is a workspace of the task that execution may still be writing
	// (RULING-358 §10).
	var keepBaseline bool
	// currentInvocation is the bounded invocation now in flight (boundedRun):
	// a baseline execution is bound to it, never to an earlier one. A failed
	// binding is kept in bindFailure and ends the batch as a boundary failure.
	var currentInvocation string
	var bindFailure error
	runner := e.validationRunner(repo.Root, permits)
	runner.Baseline = func() (string, error) {
		if baselinePath == "" {
			if strings.TrimSpace(base) == "" {
				return "", errors.New("no recorded base commit to compare against")
			}
			// Detached: a named branch would outlive this call's removal of
			// the worktree and refuse the next cycle's checkout, leaving every
			// later failure unattributed.
			path, err := e.Repo.CreateObservationWorktree(ctx, taskID+"-baseline", base)
			if err != nil {
				return "", err
			}
			// The worktree exists from here on, and is retained or removed as
			// a workspace of the task; it is not yet eligible to run in.
			baselinePath = path
		}
		if requiresExecutionBoundary(runner) {
			// EVERY baseline execution -- in a newly created worktree or a
			// cached one -- is first bound durably to the CURRENT invocation's
			// in-flight record (RULING-358 §10, RULING-360 §4-§5). Unbound, it
			// does not run, now or through a later call: the binding is
			// attempted again each time and never remembered as done.
			if err := candidate.NoteBaseline(e.Repo.Root, taskID, currentInvocation, baselinePath); err != nil {
				if bindFailure == nil {
					bindFailure = err
				}
				return "", fmt.Errorf("the baseline workspace could not be bound to the in-flight execution, so it is not run: %w", err)
			}
		}
		return baselinePath, nil
	}
	defer func() {
		if baselinePath != "" && !keepBaseline {
			_ = e.Repo.RemoveObservationWorktree(ctx, baselinePath)
		}
	}()
	// bounded runs one batch of checks inside the durable in-flight boundary
	// (boundedRun): no confined execution starts unless the boundary is
	// recorded first, and an unsettled one ends validation here, before any
	// capture of the workspace it may still be writing.
	bounded := func(phase string, checks []validation.Check) (validation.Bundle, error) {
		var b validation.Bundle
		bindFailure = nil
		err := e.boundedRun(ctx, taskID, phase, repo.Root, runner, func(invocation string) []validation.Evidence {
			currentInvocation = invocation
			b = runner.Run(ctx, taskID, validation.Digest(diff), checks)
			return b.Checks
		}, func() string { return baselinePath })
		currentInvocation = ""
		if err != nil {
			// The batch did not settle -- an unresolved teardown, a settlement
			// that failed, an existing quarantine: nothing proves the baseline
			// free, so it is kept (RULING-361 §4). The one exception is a
			// batch that never started over a record that protects nothing
			// (RULING-362 §6): no execution acquired the baseline.
			if !e.baselineFreeAfterPreStart(taskID, err) {
				keepBaseline = true
			}
		} else if bindFailure != nil {
			// No baseline ran unbound and the batch settled through its
			// trusted settlement: the batch still ends on the typed safety
			// stop (RULING-360 §5), but no execution holds the baseline, so
			// its ordinary removal runs (RULING-361 §4-§5).
			err = &ExecutionBoundaryFailure{TaskID: taskID, Phase: phase,
				Err: fmt.Errorf("a baseline execution could not be bound to the in-flight invocation, so it did not run: %w", bindFailure)}
		}
		return b, err
	}

	// Formatting first, and its evidence is deliberately discarded from the
	// certifying bundle: it describes the candidate before the rewrite.
	// Under required confinement (N4) a formatter that did not pass -- not
	// permitted, failed, refused, or not run -- is not discarded with the
	// formatter's evidence: it is carried into the certifying bundle, as a
	// record about the capture it blocks, so the candidate cannot certify
	// without it (RULING-340). With neither flag set the legacy behaviour is
	// kept exactly: the formatter's evidence is discarded whatever it says.
	//
	// Under required confinement the list also runs one formatter at a time,
	// and the candidate is captured again between them: a formatter after a
	// rewrite ran on the rewritten bytes, and its record is bound to those,
	// never to the bytes before every formatter (RULING-345). Legacy keeps
	// the base's one execution over the whole list, bound to the bytes before
	// it. The capture after the last execution is the one that stands for the
	// formatting phase; the ones between are measured for the binding of the
	// execution after them and published as nothing else.
	confined := validationRequiresConfinement(e.Config)
	var unsatisfiedFormat []validation.Evidence
	if formats := phaseChecks(validation.Format, e.Config.Validation.Format, true); len(formats) != 0 {
		before := validation.Digest(diff)
		var stages [][]validation.Check
		if confined {
			for _, f := range formats {
				stages = append(stages, []validation.Check{f})
			}
		} else {
			stages = [][]validation.Check{formats}
		}
		var recapture gitx.Capture
		for _, stage := range stages {
			staged, err := bounded("format", stage)
			if err != nil {
				// No capture follows: the formatter may still be rewriting the
				// workspace (RULING-358 §10, L).
				return validation.Bundle{}, diff, err
			}
			for _, c := range staged.Checks {
				if formatterBlocks(confined, c.Outcome) {
					unsatisfiedFormat = append(unsatisfiedFormat, c)
				}
			}
			recapture, err = repo.CandidateCapture(ctx, base, intended)
			if err != nil {
				// The formatter may have rewritten the candidate, and nobody could
				// measure what it left: recorded before the return, as UNKNOWN
				// rather than as the identity captured before the rewrite. No
				// formatter after this one runs: it would be bound to a capture
				// nobody took.
				e.noteCandidateCaptureFailed(taskID, postFormatCapture, err)
				return validation.Bundle{}, diff, err
			}
			diff = recapture.Diff
		}
		// Recorded at once, empty as no current candidate: the capture after
		// this one can still fail, and its failure must be judged against what
		// the formatter left, not against the candidate before it (DF-41A4).
		e.noteCurrentCapture(taskID, postFormatCapture, base, recapture.Tree, recapture.Diff)
		// The formatter's own evidence is discarded above, but WHETHER IT
		// REWROTE ANYTHING is not the formatter's evidence -- it is a fact
		// about the candidate, and later identity reasoning depends on it.
		// Measured here because this is the only point where both sides exist.
		e.noteFormatterMutation(taskID, before != validation.Digest(diff))
	} else {
		e.noteNoFormatterConfigured(taskID)
	}

	var checks []validation.Check
	// The formatter's own evidence was discarded above; this proves formatting
	// holds for the bytes about to be reviewed, bound to the final digest.
	checks = append(checks, phaseChecks(validation.Format, e.Config.Validation.FormatVerify, false)...)
	checks = append(checks, phaseChecks(validation.Vet, e.Config.Validation.Vet, false)...)
	checks = append(checks, phaseChecks(validation.Build, e.Config.Validation.Build, false)...)
	checks = append(checks, phaseChecks(validation.Test, e.Config.Validation.Test, false)...)
	bundle, err := bounded("certify", checks)
	if err != nil {
		return validation.Bundle{}, diff, err
	}
	if len(unsatisfiedFormat) != 0 {
		// Each original keeps its own binding -- the bytes the formatter was
		// asked to run against -- and what enters the certifying bundle is a
		// fresh record about THIS capture: formatting is unsatisfied here
		// because of what the formatter's execution came to before it, and
		// it was never re-executed on these bytes. Errored, so the bundle
		// names these bytes and still cannot pass; the original execution is
		// preserved, with its binding, inside the record rather than rebound
		// to bytes it never saw.
		derived := make([]validation.Evidence, 0, len(unsatisfiedFormat))
		for _, original := range unsatisfiedFormat {
			derived = append(derived, formatterBlocker(original, bundle))
		}
		bundle.Checks = append(derived, bundle.Checks...)
	}
	return bundle, diff, nil
}

// phaseChecks builds the checks of one validation phase with the write
// authority that phase has, which is the phase's and never the command's:
// the formatter phase rewrites the candidate; the verifier, vet, build and
// test phases do not. Under confinement that authority is the workspace mode
// the launcher is asked for, so a verifier that reports by its exit status
// must not be handed a writable candidate, and a formatter that reports by
// its output must not be refused one. FailIfOutput says how a command's
// output is read and nothing about what it may write (RULING-346).
// checksOf's own inference is left to its one caller outside validation
// (the N3 tool-time check), whose contract this does not decide.
func phaseChecks(kind validation.CheckKind, commands []config.Command, mutates bool) []validation.Check {
	checks := checksOf(kind, commands)
	for i := range checks {
		checks[i].Mutates = mutates
	}
	return checks
}

// validationRequiresConfinement reports whether validation runs in the
// required-confinement mode (N4): either flag selects it, and in that mode
// no required validation evidence may silently disappear.
func validationRequiresConfinement(c config.Config) bool {
	return c.Validation.Confined || c.ExecBinding.Enabled
}

// formatterBlocks decides whether a formatter outcome blocks the capture
// after it: under required confinement, every outcome but a pass; otherwise
// none, which is the legacy behaviour the base established.
func formatterBlocks(confined bool, outcome validation.Outcome) bool {
	return confined && outcome != validation.Passed
}

// formatterBlocker derives the record a non-passing formatter execution
// leaves in the certifying bundle of the capture after it. The original
// keeps its outcome and its binding, quoted inside; the derived record is
// Errored (an unsatisfied obligation about these bytes, not an execution on
// them), bound to the bundle's capture, and says the formatter was not
// re-executed. A confinement refusal keeps its own classification; any other
// outcome is named as what it was and never as a sandbox refusal.
func formatterBlocker(original validation.Evidence, bundle validation.Bundle) validation.Evidence {
	var detail string
	// Only the formatter's OWN refusal (not a refusal of its baseline, which
	// means the formatter itself did run) is described as refused before it.
	if strings.HasPrefix(original.Detail, validation.SandboxUnavailable+": ") {
		detail = validation.SandboxUnavailable + ": formatting is unsatisfied for this capture because the formatter was refused " +
			"before it and not attempted on these bytes (not re-executed); the refused execution, bound to " + original.DiffDigest + ": " + original.Detail
	} else {
		what := "ended " + string(original.Outcome)
		if original.ExitStatus >= 0 && (original.Outcome == validation.Failed || original.Outcome == validation.Infrastructure) {
			what += " (exit " + strconv.Itoa(original.ExitStatus) + ")"
		}
		detail = "formatting is unsatisfied for this capture: the configured formatter's execution before it " + what +
			" and it was not re-executed on these bytes; the original execution, bound to " + original.DiffDigest
		if original.Detail != "" {
			detail += ": " + original.Detail
		}
		if original.Attribution != "" {
			detail += " (attribution " + original.Attribution + ")"
		}
	}
	return validation.Evidence{
		Kind: original.Kind, Command: original.Command, Args: original.Args,
		RequestedBy: original.RequestedBy, ExecutedBy: original.ExecutedBy + " (not re-executed on this capture)",
		CandidateID: bundle.CandidateID, DiffDigest: bundle.DiffDigest,
		StartedAt: original.StartedAt, FinishedAt: original.FinishedAt,
		ExitStatus: -1, Outcome: validation.Errored, Detail: detail,
	}
}

// validationRunner is the one policy every validation Runner the engine
// builds is constructed under (N4): validate, its formatter and baseline
// attribution, and named required tests, on every first, retried or resumed
// cycle, since each reaches them only through here.
//
// With neither confined validation nor N3 exec binding selected it is the
// unconfined broker, exactly as before, and its evidence claims nothing
// about confinement. With either, every check runs under the pinned profile
// through the launcher status protocol, or -- with no profile to pin -- is
// refused before anything runs. There is no mixed mode and no host fallback.
func (e *Engine) validationRunner(workspace string, permits func(validation.CheckKind) (bool, string)) validation.Runner {
	r := validation.Runner{Workspace: workspace, Permits: permits}
	r.Confine, r.Refusal = validationConfinementOf(e.Config)
	return r
}

// WorkspaceUnsettled reports that a confined execution of the task ended
// without an established teardown: a workspace of the task (the candidate's,
// and the baseline's when attribution ran) may still be written by it. It is
// the typed outcome of the one quarantine decision (boundedRun): validation
// stops at once, nothing is captured, reviewed, revised, published or
// removed, and the durable record says why (RULING-358 §10-§14).
type WorkspaceUnsettled struct {
	TaskID     string
	Phase      string
	Workspace  string
	Baseline   string
	Invocation string
	Evidence   []validation.Evidence
	// Recorded is whether the quarantine reached the durable candidate
	// record. When it did not, RecordErr says why, and the in-flight record
	// written before the execution started still marks the candidate
	// unsettled for every later reader.
	Recorded  bool
	RecordErr error
}

func (u *WorkspaceUnsettled) Error() string {
	var checks []string
	for _, c := range u.Evidence {
		checks = append(checks, fmt.Sprintf("%s %s (teardown %s, baseline %s)",
			c.Kind, strings.TrimSpace(c.Command+" "+strings.Join(c.Args, " ")), teardownName(c.Teardown), teardownName(c.BaselineTeardown)))
	}
	msg := fmt.Sprintf("the %s execution %s of task %s has no established teardown (%s); its workspace %s",
		u.Phase, u.Invocation, u.TaskID, strings.Join(checks, "; "), u.Workspace)
	if u.Baseline != "" {
		msg += " and baseline workspace " + u.Baseline
	}
	msg += " may still be written, so validation stopped and nothing further runs, is captured, reviewed, published or removed"
	if u.Recorded {
		return msg + "; the candidate is durably quarantined"
	}
	return msg + "; the quarantine could NOT be durably recorded (" + fmt.Sprint(u.RecordErr) + ") and the candidate stays unsettled by its in-flight record"
}

func teardownName(t validation.Teardown) string {
	if t == "" {
		return "none"
	}
	return string(t)
}

// ExecutionBoundaryFailure reports that the durable in-flight record could
// not be written before a confined execution (so the execution did not
// start), or could not be cleared after it (so the record still marks the
// candidate unsettled): RULING-358 §12, §14. Either way the run stops.
type ExecutionBoundaryFailure struct {
	TaskID string
	Phase  string
	Err    error
	// notStarted is execution-phase evidence, set only on the pre-execution
	// boundary path of boundedRun: no execution of this batch started
	// (RULING-362 §7). It is not teardown authority. invocation is the
	// boundary that batch attempted, "" when none was drawn.
	notStarted bool
	invocation string
}

func (f *ExecutionBoundaryFailure) Error() string {
	return fmt.Sprintf("the %s execution boundary of task %s could not be recorded durably: %v", f.Phase, f.TaskID, f.Err)
}

func (f *ExecutionBoundaryFailure) Unwrap() error { return f.Err }

// isWorkspaceSafetyStop reports an outcome after which nothing ordinary may
// continue on the task's candidate: an unsettled execution, a quarantined
// candidate, or an in-flight boundary that could not be recorded.
func isWorkspaceSafetyStop(err error) bool {
	if err == nil {
		return false
	}
	var u *WorkspaceUnsettled
	var q *candidate.ErrQuarantined
	var f *ExecutionBoundaryFailure
	return errors.As(err, &u) || errors.As(err, &q) || errors.As(err, &f)
}

// unsettledCandidate is the containment check (containmentCheck) as a
// refusal: nil only when the task's candidate workspace is established safe
// to use -- the record authoritatively absent or settled. It is the check
// immediately before a worktree is created or reused and before an empty
// candidate is observed or disposed, and it is exactly as strong as the one
// that admitted the resume (RULING-373 §10).
func unsettledCandidate(repoRoot, taskID string) error {
	_, _, err := containmentCheck(repoRoot, taskID)
	return err
}

// ErrContainmentUnestablished classifies a task whose candidate record could
// not be observed under its lock: whether its workspace may still be written
// is unknown, and unknown is never absent or settled (RULING-372 §5 D).
var ErrContainmentUnestablished = errors.New("CANNOT ESTABLISH CONTAINMENT STATE: the task's candidate record " +
	"could not be read under its lock, so whether its workspace may still be written is unknown, never settled")

// ErrResumeContainmentRefused classifies the typed PRE-BINDING REFUSAL of a
// resume whose task's containment does not permit continuation (RULING-373
// §6-§8). It is carried by ResumeBinding.Refusal, beside the containment
// error itself (a *candidate.ErrQuarantined, or ErrContainmentUnestablished
// with the read failure): no session lineage was bound, and nothing of the
// task was recorded or published.
var ErrResumeContainmentRefused = errors.New("the resume was refused before its session lineage was bound, " +
	"because the containment state of the task's candidate workspace does not permit continuation")

// containmentUnestablished is a failed containment observation: errors.Is
// ErrContainmentUnestablished and the read failure itself.
type containmentUnestablished struct {
	taskID string
	err    error
}

func (e *containmentUnestablished) Error() string {
	return fmt.Sprintf("%v: task %s: %v", ErrContainmentUnestablished, e.taskID, e.err)
}

func (e *containmentUnestablished) Unwrap() []error {
	return []error{ErrContainmentUnestablished, e.err}
}

// containmentCheck is the engine's ONE containment check of a task's
// candidate workspace (RULING-373 §9): the resume admission (ResumeTask),
// the question lane's precondition (resumePrecondition), the planned lane's
// identity load, and the implementation and empty-candidate disposal gates
// (unsettledCandidate) all decide through it, so there is one definition of
// "safe to use". It observes the record once, under its lock, through the
// canonical reader (candidate.LoadLocked); it owns no record, writes no
// candidate JSON and touches no worktree. The read's documented metadata side
// effect is the candidates directory and the task's lock object
// (RULING-372 §10-§11).
//
//	A read ok, record absent     -> authoritative absence: ok=false, nil
//	B read ok, record settled    -> the record, ok=true, nil
//	C read ok, record unsettled  -> the record and its *candidate.ErrQuarantined
//	D read failed                -> ErrContainmentUnestablished, never absence
//
// The one exception to D (RULING-372 §14-§16, RULING-373 §12): a read that
// failed with candidate.ErrNoCrossProcessLock -- a platform where P1's
// BeginExecution refuses every required confined execution -- is decided by
// an ordinary candidate.Load, as legacy visibility only: absent or readable
// and settled keeps the ordinary path; unsettled refuses as C; unreadable
// refuses as D, naming both failures. No other read failure -- a lock not
// released in time, an invalid lock object, a torn or contradictory record --
// falls back to an unlocked read.
func containmentCheck(repoRoot, taskID string) (candidate.Identity, bool, error) {
	id, ok, err := candidate.LoadLocked(repoRoot, taskID)
	id, ok, err = containmentFromRead(repoRoot, taskID, id, ok, err)
	if err != nil {
		return id, ok, &containmentAdmissionRefusal{err: err}
	}
	return id, ok, nil
}

// containmentAdmissionRefusal marks a refusal as produced by the one
// containment check (containmentCheck), so terminateRun recognises an in-run
// gate's refusal by typed identity (RULING-374 §9) and never by its message.
// It changes neither the message nor the identity of what it carries
// (errors.Is ErrContainmentUnestablished and the read failure, or errors.As
// *candidate.ErrQuarantined), and it is private: a *candidate.ErrQuarantined
// from any other source -- a candidate operation refusing over a quarantined
// record -- is not one, and keeps terminateQuarantined's ordinary locked read.
type containmentAdmissionRefusal struct{ err error }

func (r *containmentAdmissionRefusal) Error() string { return r.err.Error() }

func (r *containmentAdmissionRefusal) Unwrap() error { return r.err }

// containmentFromRead is containmentCheck's decision over the result of its
// one locked read. It is separate only so the typed lockless read result,
// which Linux never produces, can be witnessed; nothing but containmentCheck
// calls it in production.
func containmentFromRead(repoRoot, taskID string, id candidate.Identity, ok bool, readErr error) (candidate.Identity, bool, error) {
	if readErr != nil {
		if !errors.Is(readErr, candidate.ErrNoCrossProcessLock) {
			return candidate.Identity{}, false, &containmentUnestablished{taskID: taskID, err: readErr}
		}
		loaded, found, loadErr := candidate.Load(repoRoot, taskID)
		if loadErr != nil {
			return candidate.Identity{}, false, &containmentUnestablished{taskID: taskID,
				err: fmt.Errorf("%w, and its unlocked read failed: %w", readErr, loadErr)}
		}
		id, ok = loaded, found
	}
	if !ok {
		return candidate.Identity{}, false, nil
	}
	if q := id.Quarantine(); q != nil {
		return id, true, q
	}
	return id, true, nil
}

// observeInherited measures an inherited candidate for the receipt, unless it
// is unsettled: a quarantined workspace is not read, and the receipt records
// why it is unknown (RULING-358 §14).
func observeInherited(ctx context.Context, inherited candidate.Identity) observation {
	if q := inherited.Quarantine(); q != nil {
		return observation{Err: q}
	}
	return observeCandidate(ctx, inherited.Worktree, inherited.BaseSHA)
}

// requiresExecutionBoundary reports whether a runner executes through the
// required-status confinement, the only mode whose executions the durable
// in-flight boundary governs. The unconfined and legacy brokers the
// configuration selects keep their behaviour exactly (RULING-358 §18 R).
func requiresExecutionBoundary(r validation.Runner) bool {
	return r.Confine != nil && r.Confine.RequireStatus
}

// boundedRun is the one owner of the quarantine decision (RULING-358 §11-§14).
// Before run starts any confined execution it durably records the execution
// as in flight on the candidate record; after run returns it either settles
// that record -- every execution's teardown proven, or never acquired -- or
// durably quarantines the candidate on the unsettled ones and returns
// *WorkspaceUnsettled. run is the broker call; it stops by itself at an
// unsettled execution (validation.Runner). baseline names the baseline
// workspace the run may have created.
func (e *Engine) boundedRun(ctx context.Context, taskID, phase, workspace string, r validation.Runner, run func(invocation string) []validation.Evidence, baseline func() string) error {
	if !requiresExecutionBoundary(r) {
		run("")
		return nil
	}
	invocation, err := newExecutionInvocation()
	if err == nil {
		_, err = beginExecution(e.Repo.Root, taskID, candidate.InFlight{
			Invocation: invocation, Phase: phase, Workspace: workspace, Profile: r.Confine.Describe(),
		})
	}
	if err != nil {
		var q *candidate.ErrQuarantined
		if errors.As(err, &q) {
			return q
		}
		return &ExecutionBoundaryFailure{TaskID: taskID, Phase: phase, notStarted: true, invocation: invocation,
			Err: fmt.Errorf("the execution did not start: %w", err)}
	}
	// run learns the invocation now in flight, so every baseline execution it
	// starts is bound to this one (RULING-360 §4).
	checks := run(invocation)
	var unsettled []validation.Evidence
	for _, c := range checks {
		if c.Unsettled() {
			unsettled = append(unsettled, c)
		}
	}
	if len(unsettled) == 0 {
		if _, err := candidate.SettleExecution(e.Repo.Root, taskID, invocation); err != nil {
			// The in-flight record could not be cleared: it stays on disk and
			// keeps the candidate unsettled, so the run stops rather than
			// continue against a record that says otherwise.
			return &ExecutionBoundaryFailure{TaskID: taskID, Phase: phase,
				Err: fmt.Errorf("the settled execution %s could not be cleared from the candidate record: %w", invocation, err)}
		}
		return nil
	}
	u := &WorkspaceUnsettled{TaskID: taskID, Phase: phase, Workspace: workspace, Baseline: baseline(),
		Invocation: invocation, Evidence: unsettled}
	var executed []string
	reason := fmt.Sprintf("the %s execution %s under %s has no established teardown; workspace %s",
		phase, invocation, r.Confine.Describe(), workspace)
	if u.Baseline != "" {
		reason += "; baseline workspace " + u.Baseline
	}
	for _, c := range unsettled {
		command := strings.TrimSpace(c.Command + " " + strings.Join(c.Args, " "))
		executed = append(executed, command)
		reason += fmt.Sprintf("; %s check %q teardown %s, baseline teardown %s, bound to %s",
			c.Kind, command, teardownName(c.Teardown), teardownName(c.BaselineTeardown), c.DiffDigest)
	}
	if _, err := candidate.QuarantineExecution(e.Repo.Root, taskID, candidate.Resolution{
		Reason: reason, Evidence: candidate.Evidence{ExecutedCheck: executed},
	}); err != nil {
		u.RecordErr = err
	} else {
		u.Recorded = true
	}
	// Projected through the session ledger's existing vocabulary (an error):
	// the durable candidate record above is the authority, and a new payload
	// shape belongs to the recovery projection (P2), not to P1.
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status, u.Error(),
		map[string]any{"error": u.Error()}))
	return u
}

// beginExecution records a bounded execution's durable boundary
// (candidate.BeginExecution). It is a variable only so a test can inject a
// trusted pre-start boundary failure (RULING-362 §13); nothing else assigns it.
var beginExecution = candidate.BeginExecution

// baselineFreeAfterPreStart reports whether a batch that failed with err
// leaves the baseline free for its ordinary removal (RULING-362 §6-§9): only
// when no execution of that batch started, and the durable record -- read
// now under its lock, not recalled -- shows nothing protecting it: no quarantine, and no
// execution in flight other than the boundary this very batch attempted,
// naming no baseline (a boundary written before its own durability step
// failed stays on the record and keeps the candidate unsettled; only the
// baseline decision is made here). Every earlier batch of the validation
// settled proven, or the validation would have stopped there. An unreadable,
// missing or contradictory record, or one that cannot be read under its lock,
// keeps the baseline.
func (e *Engine) baselineFreeAfterPreStart(taskID string, err error) bool {
	f, ok := err.(*ExecutionBoundaryFailure)
	if !ok || !f.notStarted {
		return false
	}
	// The record is read under its own serialization authority, not as a
	// bare snapshot: a lock that cannot be acquired -- perhaps the very cause
	// of the pre-start failure -- leaves the state unestablished, and the
	// baseline is kept (RULING-363 §2, §8). The task's invocation lease, held
	// by this validation, keeps that observation current until the removal.
	id, found, loadErr := candidate.LoadLocked(e.Repo.Root, taskID)
	if loadErr != nil || !found {
		return false
	}
	if id.Resolution != nil && id.Resolution.Disposition == candidate.Quarantined {
		return false
	}
	if id.InFlight != nil && (f.invocation == "" || id.InFlight.Invocation != f.invocation || id.InFlight.Baseline != "") {
		return false
	}
	return true
}

// newExecutionInvocation draws the nonsecret identifier of one bounded
// execution.
func newExecutionInvocation() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "exec-" + hex.EncodeToString(b), nil
}

// validationConfinementOf decides validation's confinement from
// configuration alone: nil and no refusal is the unconfined broker; otherwise
// exactly one of a status-protocol confinement or a refusal.
func validationConfinementOf(c config.Config) (*validation.Confinement, string) {
	if !c.Validation.Confined && !c.ExecBinding.Enabled {
		return nil, ""
	}
	p := c.Validation.Confinement
	if strings.TrimSpace(p.Profile) == "" && strings.TrimSpace(p.Command) == "" && strings.TrimSpace(p.SHA256) == "" && len(p.Args) == 0 {
		p = c.ExecBinding.Confinement
	}
	if strings.TrimSpace(p.Command) == "" {
		why := "validation.confined is set"
		if c.ExecBinding.Enabled {
			why = "exec_binding is enabled"
		}
		return nil, "confined validation is required (" + why + ") but no D2 confinement profile is configured"
	}
	return &validation.Confinement{Profile: p.Profile, Command: p.Command, Args: p.Args,
		SHA256: p.SHA256, FailureExit: p.FailureExit, RequireStatus: true}, ""
}

// validationPermits maps a kind of check onto the capability the envelope must
// grant before the broker may run it.
func validationPermits(envelope broker.Envelope) func(validation.CheckKind) (bool, string) {
	return func(kind validation.CheckKind) (bool, string) {
		var capability broker.Capability
		switch kind {
		case validation.Format:
			capability = broker.RunFormatters
		case validation.Build:
			capability = broker.RunBuilds
		case validation.Vet:
			capability = broker.RunBuilds
		case validation.Test:
			capability = broker.RunTests
		default:
			return false, "unknown check kind " + string(kind)
		}
		if err := envelope.Require(capability); err != nil {
			return false, err.Error()
		}
		return true, ""
	}
}

// requiredTestEvidence executes, by name, every required test the diff audit
// observed for this candidate, and correlates each observation with the
// broker's record of that same test at this exact candidate content.
//
// The ids come from the audit, which is Sensei's reading of the required-test
// bindings for the files this candidate touches. The broker runs them itself:
// a green suite does not discharge a named test, and neither does a party
// reporting that it passed. No baseline is taken -- a failing named test is
// outstanding whoever caused it.
//
// The observations are read from the audit result Sensei returned, through
// auditObservationsOf, so the path from the payload's own field names to the
// correlation is one a witness can drive end to end. An audit that does not
// decode yields no correlation, which satisfies nothing.
//
// The named tests run inside the same durable in-flight boundary as
// validation (boundedRun): an unsettled one stops the sequence and the
// boundary's refusal is returned, so no reviewer, revision or capture follows.
func (e *Engine) requiredTestEvidence(ctx context.Context, taskID string, envelope broker.Envelope, repo gitx.Repo, diff string, audit sensei.ToolResult) ([]requiredTestRun, []correlatedRequiredTest, error) {
	findings, err := auditObservationsOf(audit)
	if err != nil {
		return nil, nil, nil
	}
	ids := requiredTestIDs(findings)
	digest := validation.Digest(diff)
	var runs []requiredTestRun
	if len(ids) != 0 {
		runner := e.validationRunner(repo.Root, validationPermits(envelope))
		if err := e.boundedRun(ctx, taskID, "required-tests", repo.Root, runner, func(string) []validation.Evidence {
			runs = runner.RunRequiredTests(ctx, taskID, digest, ids)
			var checks []validation.Evidence
			for _, r := range runs {
				checks = append(checks, r.Evidence)
			}
			return checks
		}, func() string { return "" }); err != nil {
			return runs, nil, err
		}
	}
	return runs, correlateRequiredTests(findings, runs, taskID, digest), nil
}

// certifiedAgainstCapture refuses unless the validation evidence and the diff
// validation returned are both about one exact content identity: the canonical
// rendering of the capture the run is about to bind every downstream artifact
// to.
//
// Every check in the bundle is examined, not just the bundle's own binding: a
// bundle that reads as complete while one check speaks about other bytes proves
// less than it appears to. A bundle with no checks at all is not turned into a
// failure here -- a repository may configure no certifying checks, and that is
// a configuration fact rather than stale evidence -- but its binding must still
// name this candidate's post-validation content.
func certifiedAgainstCapture(b validation.Bundle, taskID, rendered, returned string) error {
	if returned != rendered {
		return fmt.Errorf(
			"validation returned a diff of %d bytes and the candidate's canonical rendering is %d bytes: "+
				"the text the reviewer would read and the content identity it would be bound to are different bytes",
			len(returned), len(rendered))
	}
	digest := validation.Digest(rendered)
	if b.CandidateID != taskID || b.DiffDigest != digest {
		return fmt.Errorf(
			"the validation evidence is bound to candidate %q at %s, not to %q at its post-validation content %s",
			b.CandidateID, shortDigest(b.DiffDigest), taskID, shortDigest(digest))
	}
	for _, c := range b.Checks {
		if !c.Certifies(taskID, digest) {
			return fmt.Errorf(
				"the %s check %q certifies candidate %q at %s, not this candidate's post-validation content %s",
				c.Kind, c.Command, c.CandidateID, shortDigest(c.DiffDigest), shortDigest(digest))
		}
	}
	return nil
}

func checksOf(kind validation.CheckKind, commands []config.Command) []validation.Check {
	out := make([]validation.Check, 0, len(commands))
	for _, c := range commands {
		if strings.TrimSpace(c.Command) == "" {
			continue
		}
		out = append(out, validation.Check{
			Kind: kind, Command: c.Command, Args: c.Args,
			Mutates:      kind == validation.Format && !c.FailIfOutput,
			FailIfOutput: c.FailIfOutput,
		})
	}
	return out
}

// repositoryHead reads HEAD for the start gate, returning empty rather than
// failing: the gate's other checks are still worth running when git is
// unreadable, and an empty head simply skips the snapshot comparison.
func repositoryHead(ctx context.Context, repo gitx.Repo) string {
	head, err := repo.Head(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(head)
}

// observationFindings renders what an audit found, in the vocabulary the run
// actually established rather than as a plan.
//
// The architect returns a plan-shaped decision because that is the only shape
// the protocol has. In the observation lane there is nothing to implement, so
// the plan text is the account of what was inspected and the claims are the
// findings -- each already carrying whether it came from the repository, the
// graph, or the model's own inference.
func observationFindings(d architectureDecision, degraded []string, wroteToWorkspace string) string {
	var b strings.Builder
	b.WriteString("Observed. Nothing was admitted.\n")
	// A provider that wrote is not a safety failure -- the workspace is thrown
	// away -- but it contradicts the assumption the lane is configured on, so
	// it is surfaced rather than swallowed.
	if strings.TrimSpace(wroteToWorkspace) != "" {
		b.WriteString("\nThe configured architect WROTE to the disposable observation workspace. " +
			"Nothing left it and the governed repository is unchanged, but this provider is not " +
			"read-only and the lane assumes it is:\n")
		for _, line := range strings.Split(strings.TrimSpace(wroteToWorkspace), "\n") {
			b.WriteString("  ~ " + strings.TrimSpace(line) + "\n")
		}
	}
	// First, because it qualifies everything below it that came from the graph.
	if len(degraded) != 0 {
		b.WriteString("\nThe graph did not certify itself for this run. Findings sourced from it " +
			"are reported as read, not as established:\n")
		for _, d := range degraded {
			b.WriteString("  ! " + d + "\n")
		}
	}
	if s := strings.TrimSpace(d.Summary); s != "" {
		b.WriteString("\n" + s + "\n")
	}
	if len(d.Files) != 0 {
		b.WriteString("\nRead:\n")
		for _, f := range d.Files {
			b.WriteString("  " + f + "\n")
		}
	}
	var observed, inferred []Claim
	for _, c := range d.Claims {
		if strings.EqualFold(strings.TrimSpace(c.Source), "inference") {
			inferred = append(inferred, c)
			continue
		}
		observed = append(observed, c)
	}
	render := func(title string, cs []Claim) {
		if len(cs) == 0 {
			return
		}
		b.WriteString("\n" + title + "\n")
		for _, c := range cs {
			line := "  - " + strings.TrimSpace(c.Statement)
			if about := strings.TrimSpace(c.About); about != "" {
				line += "  [" + about + "]"
			}
			if src := strings.TrimSpace(c.Source); src != "" {
				line += "  (" + src + ")"
			}
			b.WriteString(line + "\n")
		}
	}
	render("Findings, from the repository or the graph:", observed)
	// Kept separate and kept last. An inferred claim is the model reasoning,
	// not something it read, and in the governed lane exactly this distinction
	// is what stops a plan. An audit may report one; it may not launder it into
	// a finding by listing it alongside the others.
	render("Model inferences — NOT established, and not evidence:", inferred)
	return strings.TrimRight(b.String(), "\n")
}

// observationPrompt turns the architect's planning brief into an inspection brief.
//
// The first observation run reported a PLAN to audit rather than the audit: the
// base prompt asks for steps and files, so a model given a read-only task
// answered with how it would carry the task out. Nothing had told it there
// would be no later stage, and in the governed lane there always is one -- the
// worker that does the reading is a separate agent further down.
//
// In this lane there is no worker. The architect is the only thing that will
// ever look at the code, so the plan IS the deliverable, and it has to be
// findings.
func observationPrompt(base string) string {
	return base + `

OBSERVATION RUN — READ THE FOLLOWING BEFORE YOU ANSWER.

This task entered through the observation lane. Nothing you say will be implemented:
no worker runs after you, no candidate worktree is created, no change is admitted,
and the run is verified to have left the working tree untouched before it may report
anything at all. You are not scoping work for someone else. You are the only agent
that will ever look at this code.

So do the inspection NOW, in this turn, and report what you actually found.

Still answer with "proceed" and the usual fields, but read them as an inspection:

- "plan" and "summary": what you INSPECTED and what you CONCLUDED, in the past tense.
  Not what you would do. A plan-shaped answer here produces a report that inspected
  nothing.
- "files": the files you actually opened.
- "claims": THE FINDINGS. This is the substance of the run. One claim per finding,
  each with its source:
    "repository"  you opened the file and read the thing you are describing.
                  Quote or name the exact symbol, comment, or line.
    "graph"       a Sensei tool returned it. Say which tool.
    "inference"   you reasoned to it and did not directly observe it.

The source field is load-bearing and it is checked. An "inference" is reported
separately and explicitly as NOT established, so putting a real observation there
buries it, and putting a guess under "repository" is a false statement about what
you read. Prefer fewer, verified findings over a long list.

Report a defect even when the fix looks obvious, and do not report the fix as though
it were done. If you found nothing, say so plainly — an audit that finds nothing is
a valid result, and inventing findings to look productive is the specific failure
this lane exists to avoid.`
}

// observe is the read-only lane, end to end.
//
// A path of its own rather than a guard inside the change workflow. Nothing
// here establishes a candidate identity, creates an admission record, runs a
// worker, or can exit through a completion branch, because none of that code is
// on this path at all.
//
// # Exactly what the two mechanisms establish
//
// Stated separately and narrowly, because the explanatory surface here has now
// outrun the mechanism twice: once when a post-hoc cleanliness check was called
// a boundary, and again when a detached worktree was described as stopping a
// write-capable provider from touching the governed checkout. Both times the
// observation lane read the comment and reported it as false.
//
//	isolated worktree   the provider's normal workspace is elsewhere
//	before/after witness the governed repository ended unchanged across the
//	                     state we measure
//	neither              filesystem confinement
//
// The witness is `git status --porcelain` on the governed root, taken before
// the observer starts and again after it finishes. It establishes that the
// measured state is the same at both moments. It does NOT establish that the
// provider was unable to write there, and it does not exclude a write followed
// by a restore, or a change to something porcelain does not report.
//
// The architect is a subprocess holding the ambient permissions of the user
// running Sensei Code. Nothing here constrains what such a process can reach;
// it constrains where it is POINTED, and it notices afterwards if the governed
// repository moved.
//
// Writes to the disposable workspace are measured rather than ignored. They
// harm nothing, and they are the observable signal that a configured provider
// is not as read-only as the lane assumes, so they are reported.
func (e *Engine) observe(ctx context.Context, sc *sensei.Client, start certifiedStart, taskID, task string, workspaceStatus sensei.ToolResult) error {
	head := repositoryHead(ctx, e.Repo)
	if strings.TrimSpace(head) == "" {
		return errors.New("observation cannot start: the repository HEAD could not be resolved, " +
			"so there is no commit to check out a disposable copy of")
	}
	// What the governed repository looked like BEFORE the observer ran.
	//
	// The check used to read `git status --porcelain` only afterwards, which
	// asks the wrong question twice over: it cannot tell a change this run made
	// from one that was already there, and it reported an already-dirty
	// repository as having been mutated by the observation. Hit for real while
	// re-auditing a retained candidate, whose fix is uncommitted by design.
	//
	// Comparing before and after answers the question that matters -- did THIS
	// run change the governed repository -- and it is still evidence rather
	// than confinement. The boundary is that the observer's working directory
	// is somewhere else; this is what detects a provider that went looking for
	// the governed checkout anyway.
	before, beforeErr := e.Repo.WorktreeIsCleanDetail(ctx, e.Repo.Root)
	if beforeErr != nil {
		return fmt.Errorf("observation cannot start: the governed repository could not be read, "+
			"so nothing could establish whether this run changed it: %w", beforeErr)
	}

	workspace, err := e.Repo.CreateObservationWorktree(ctx, taskID, head)
	if err != nil {
		return fmt.Errorf("observation workspace: %w", err)
	}
	// A backstop for the error paths below. The success path discards the
	// workspace explicitly, BEFORE the terminal event.
	discarded := false
	defer func() {
		if !discarded {
			_ = e.Repo.RemoveObservationWorktree(context.WithoutCancel(ctx), workspace)
		}
	}()

	domain := sensei.RepositoryDomain(workspaceStatus)
	conversation := e.conversationSoFar(task, 40)
	retrieved, repository, standing, history, consulted := e.architecturalContext(ctx, sc, domain, task)
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.ContextConsulted, consulted.Render(), consulted))

	decision, err := e.resolveArchitectureIn(ctx, sc, start, taskID, task, observationPrompt(architecturePrompt(
		workspace, domain, config.DisplayName(e.Config.Architect.Name), task, conversation,
		firstText(workspaceStatus), "", retrieved, repository, standing, history)), workspace)
	if err != nil {
		return err
	}

	// The governed repository must be exactly as this run found it.
	after, afterErr := e.Repo.WorktreeIsCleanDetail(ctx, e.Repo.Root)
	if afterErr != nil {
		return fmt.Errorf("observation cannot report: the governed repository could not be checked: %w", afterErr)
	}
	if after != before {
		return fmt.Errorf("the governed repository changed during this observation; refusing to report it "+
			"as read-only. The observer was pointed at a disposable workspace, so either the configured "+
			"provider reached the governed checkout anyway or something else in this process wrote to it.\n"+
			"before:\n%s\nafter:\n%s", indentOrNone(before), indentOrNone(after))
	}

	var wrote string
	if clean, dirty, werr := e.Repo.WorktreeIsClean(ctx, workspace); werr == nil && !clean {
		wrote = dirty
	}

	// Discard BEFORE the terminal event, not in a defer.
	//
	// A deferred cleanup leaked every workspace: a headless caller returns from
	// its event loop the moment WorkflowObserved arrives and exits the process,
	// so the defer was racing process teardown and losing. Observed directly --
	// the first restructured run left
	// .sc2-worktrees/task-...-observe behind.
	if err := e.Repo.RemoveObservationWorktree(ctx, workspace); err != nil {
		return fmt.Errorf("observation workspace could not be discarded, so a read-only run left "+
			"state behind: %w", err)
	}
	discarded = true

	// Recorded before the terminal event, so a caller that acts on the outcome
	// can read them. Recording is not authorising: nothing here grants the
	// repair anything, and an ineligible finding is retained and reported
	// exactly like an eligible one -- it simply cannot become work.
	e.recordFindings(taskID, task, head, decision)

	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceArchitect, event.ArchitectSpoke,
		observationFindings(decision, start.Degraded(), wrote), decision))
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.WorkflowObserved,
		"observed and reported; nothing was admitted, the governed repository is unchanged, "+
			"and the observation workspace was discarded", nil))
	return nil
}

// recordFindings converts an observation's claims into durable findings.
//
// Kept on the engine rather than returned, because the observation lane is
// terminal: its caller sees an event stream, not a value. Findings() reads them
// back afterwards.
func (e *Engine) recordFindings(taskID, objective, world string, d architectureDecision) {
	var out []finding.Finding
	for _, c := range d.Claims {
		out = append(out, finding.New(taskID, world, objective, c.Statement, c.About,
			filesFor(c, d), d.Files, c.Source))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.findings == nil {
		e.findings = map[string][]finding.Finding{}
	}
	e.findings[taskID] = out
}

// filesFor decides which files a claim is about.
//
// A claim's About field is prose the observer wrote, so it is read for a path
// and never trusted to BE one: if it names a file the observation actually
// opened, that is the claim's subject. Otherwise the claim inherits the files
// the observation read, which is wider and therefore weaker, and the repair
// re-checks all of it anyway.
func filesFor(c Claim, d architectureDecision) []string {
	var named []string
	for _, f := range d.Files {
		if strings.Contains(c.About, f) || strings.Contains(c.Statement, f) {
			named = append(named, f)
		}
	}
	if len(named) != 0 {
		return named
	}
	return d.Files
}

// Findings returns what an observation established, for a caller deciding
// whether to open repair work.
func (e *Engine) Findings(taskID string) []finding.Finding {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]finding.Finding(nil), e.findings[taskID]...)
}

// indentOrNone renders a worktree status for a refusal message.
func indentOrNone(status string) string {
	if strings.TrimSpace(status) == "" {
		return "  (clean)"
	}
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(status, "\n"), "\n") {
		b.WriteString("  " + line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// preflightRecord pairs a preflight REQUEST with its result so a session
// preserves the causal input, not only the verdict.
//
// It now delegates to internal/evidence, which is the ONE way this workflow
// records an evidence-producing call. #137 repaired a single call site; an
// audit then found that one of six preflight sites recorded its request, so
// the class was open and copying this helper five times would have left the
// sixth to be forgotten.
// auditRecord pairs the DIFF AUDIT REQUEST with its verdict.
//
// awareness_audit_diff is the record that decides admission -- a reviewer may
// not accept over a failing audit -- and it emitted its verdict six times
// carrying no request at all. That is sensei-code#134 one level up: a preserved
// verdict is not a preserved experiment, now sitting on the record that governs
// acceptance rather than on one that reports an escalation.
//
// expected_head is why this is not cosmetic. It is a CORRECTNESS input: the
// comment at the call site records that omitting it and pinning the wrong one
// both yield cannot_verify, through different doors. A preserved cannot_verify
// with no preserved expected_head cannot distinguish "this candidate is
// unverifiable" from "we asked the question wrongly", and those call for
// opposite responses.
//
// The diff is carried in full rather than as a digest. Envelope.Request is "the
// exact input", and a digest would need a referent the record does not carry --
// the candidate worktree is transient and may be gone by the time anyone reads
// this. The alternative was considered and is recorded in the PR; a digest whose
// referent has expired is the shape this package exists to refuse.
func (e *Engine) auditRecord(args, structured map[string]any, revision, graphDigest string) map[string]any {
	return evidence.Envelope{
		Operation:   "awareness_audit_diff",
		Request:     args,
		Revision:    revision,
		GraphDigest: graphDigest,
	}.Record(structured)
}

func (e *Engine) preflightRecord(args, structured map[string]any, revision, graphDigest string) map[string]any {
	return evidence.Envelope{
		Operation:   "awareness_preflight",
		Request:     args,
		Revision:    revision,
		GraphDigest: graphDigest,
	}.Record(structured)
}
