// Package runreceipt is the governed run's own account of itself.
//
// A governed run already knows who governed it, what it was based on, what
// candidate it produced, who reviewed it and how it ended. Until now an
// external witness had to reconstruct all of that from a general-purpose event
// stream after the fact. That reconstruction was 673 lines of laboratory
// apparatus, and it destroyed an expensive run when a 62-line ad-hoc parser met
// one event whose nested field was a string where the parser's author had
// assumed an object -- a shape that already existed in the previous run's
// preserved log, unexamined.
//
// So the receipt exists to move those facts from reconstruction to emission.
//
// # Two axes, never one
//
// Completeness and Outcome are orthogonal and must stay that way. An
// instrument that folds them together loses exactly the observation it was
// built to make: a run that completed faithfully and reports that no reviewer
// produced a bounded verdict is COMPLETE/UNREVIEWED -- a valid record carrying
// real evidence -- and calling it void would discard a measurement because its
// semantic result was unwelcome. VOID is therefore not an Outcome. It is what a
// reader concludes about an INCOMPLETE receipt, and it is never a value this
// package can emit.
//
// # Re-derivable before attested
//
// Most of what a receipt states can be recomputed later from Git and from file
// digests: commits, trees, first parents, diff digests, binary digests. Those
// fields are RE_DERIVABLE, and a verifier should recompute rather than trust
// them -- a signature over a fact Git already proves is decoration. Only a
// small residue cannot be reconstructed after the run: which process actually
// answered awareness, which executable the reviewer actually was, what the
// verdict said, in what order things happened. Those are OBSERVED, and they are
// the whole trusted surface. Keeping that surface small is the design goal.
//
// # The receipt may report evidence. It may not grant authority to itself.
//
// Nothing here decides admission. A receipt states what happened and whether
// its own record is complete; who may act on that is a question outside this
// package, and TestAReceiptCannotAdmitAnything holds the line.
package runreceipt

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// SchemaVersion identifies the shape of an emitted receipt. A reader that does
// not recognise the version reports UNSUPPORTED rather than guessing: a
// receipt parsed under the wrong schema is a fabricated specimen.
// v6 adds the formatter-mutation fact, because an attribution procedure that
// depends on evidence the system deliberately discards can only answer UNKNOWN.
// v5 added TIMED_OUT, because an expired execution budget is different evidence
// from a human withdrawing. v4 added the DEFERRED outcome and the question it
// stands on. v3 added the reviewed
// tree, the canonical diff-digest relation, and redefines CandidateState to
// mean MEASURED WORK rather than "a worktree exists". Each changes what a
// COMPLETE receipt means, so the version moves with them: a reader on the wrong
// version misreads the record, which is the fabricated specimen this comment
// warns about.
//
// v14 adds WORKSPACE_QUARANTINED and the workspace_quarantine observation it
// requires, and under exactly that outcome an UNKNOWN candidate explained by a
// verified observation is a complete statement (RULING-366 §7-§10). The
// observation may disclose refused material left pending there
// (pending_refused_material, RULING-367 §13).
//
// v15 adds no_governed_change to the plan-admission refusal vocabulary
// (RULING-387 Q1, RULING-390): a candidate edit whose every planned path is a
// git-ignored output. The outcome and candidate vocabularies are v14's,
// unchanged; a v13 or v14 receipt naming that class speaks a language its own
// version does not define.
const SchemaVersion = "sensei-code.governed-run-receipt/v15"

// Completeness is the instrument axis: does this record contain what a record
// of a governed run must contain?
type Completeness string

const (
	Complete   Completeness = "COMPLETE"
	Incomplete Completeness = "INCOMPLETE"
)

// Outcome is the run axis: what happened. VOID is deliberately absent -- it
// belongs to the other axis, and a reader derives it from INCOMPLETE.
type Outcome string

const (
	// OutcomeAccepted: an independent reviewer returned a bounded acceptance.
	OutcomeAccepted Outcome = "ACCEPTED"
	// OutcomeRefused: a bounded verdict that was not an acceptance.
	OutcomeRefused Outcome = "REFUSED"
	// OutcomeFailed: the run ended without reaching a verdict at all.
	OutcomeFailed Outcome = "FAILED"
	// OutcomeUnreviewed: the run reached its end and no provider produced a
	// bounded verdict. A measured absence, never "clean by exhaustion".
	OutcomeUnreviewed Outcome = "UNREVIEWED"
	// OutcomeDeferred: the run reached a human-owned authority boundary and the
	// human declined to answer. Nothing failed and nobody withdrew -- one
	// question was left standing, and the run ended without touching the
	// candidate or calling another provider.
	//
	// The first real governed run ended this way and emitted NOTHING, because
	// this terminal was classified non-terminal on the grounds that the run is
	// resumable. That is true inside the process model and false outside it:
	// the process exited, and the only account of it was the event stream --
	// the reconstruction this record exists to abolish.
	OutcomeDeferred Outcome = "DEFERRED"
	// OutcomeTimedOut: the invocation's execution budget expired.
	//
	// Deliberately NOT mapped to STOPPED. A human withdrawing and a deadline
	// expiring are different evidence, and collapsing them would teach every
	// downstream reader the wrong causal fact about why work ended. The task
	// may still be resumable; the INVOCATION is over either way.
	OutcomeTimedOut Outcome = "TIMED_OUT"
	// OutcomeStopped: a human ended the run. This is a real terminal outcome,
	// not instrument incompleteness and not workflow failure -- recording it as
	// FAILED would teach the behavioural record that this task shape breaks,
	// and recording it as UNKNOWN would leave a known outcome unnamed.
	// COMPLETE / STOPPED is a fully meaningful record.
	OutcomeStopped Outcome = "STOPPED"
	// OutcomeReviewObligationUnmet: a bounded verdict accepted the candidate,
	// and it could not discharge the independent review this task requires.
	//
	// It exists because the existing vocabulary cannot say this without lying.
	// ACCEPTED is what the gate refused. REFUSED means "a bounded verdict that
	// was not an acceptance", and this one was. UNREVIEWED means no verdict was
	// produced, and the validator below already refuses UNREVIEWED beside a
	// known verdict -- correctly, because the condition would contradict the
	// evidence. FAILED would teach the behavioural record that this task shape
	// breaks, when nothing about the candidate is wrong.
	//
	// So the fact gets its own name: the candidate stands, the review that
	// accepted it established no independence, and the obligation is open. It
	// is a terminal outcome and it is not a success.
	OutcomeReviewObligationUnmet Outcome = "REVIEW_OBLIGATION_UNMET"
	// OutcomeBlockedExternal: a role's provider PROVED it could not serve the
	// turn this run needed, and no authorized alternate could.
	//
	// It exists because every existing word is false here. FAILED said the
	// first dogfood run (2026-09-18) broke when its architect ran out of quota,
	// and FindInterrupted reads FAILED as final, so the same objective could
	// only continue as a new task. UNREVIEWED speaks about a verdict and no role
	// output was produced at all. STOPPED and TIMED_OUT name who ended it, and
	// neither did. So the fact gets its own name: the task stands, the role turn
	// it is owed is unanswered, and the reason is outside this system.
	OutcomeBlockedExternal Outcome = "BLOCKED_EXTERNAL"
	// OutcomeNotConverged: every configured implementer spent its review cycles
	// and the independent reviewer still requires revision. The task stands and
	// is owed an architect re-plan.
	//
	// FAILED said this about task-1789775984590842441 (2026-09-19), and it was
	// final to resume while the candidate record called the same work
	// resumable. REFUSED names a verdict and this is the end of a budget.
	// UNREVIEWED is false: every cycle was reviewed.
	OutcomeNotConverged Outcome = "NOT_CONVERGED"
	// OutcomeRestorationRefused: a resumed invocation could not re-establish
	// the authority its own record holds, and refused to execute under
	// authority it could not verify.
	//
	// It exists because every existing word is false here. FAILED is what
	// destroyed task-1789960053774525922 (2026-09-21): a restoration refusal
	// recorded as failure is final to FindInterrupted, so the refusal removed
	// the obligation it was protecting. STOPPED and TIMED_OUT name who ended
	// it, and neither did. BLOCKED_EXTERNAL names a provider, and no provider
	// is involved. NOT_CONVERGED names a spent review budget, and no review
	// happened. So the fact gets its own name: the task stands, its recorded
	// authority could not be verified by the instrument available to this
	// resume, and nothing was executed under it.
	OutcomeRestorationRefused Outcome = "RESTORATION_REFUSED"
	// OutcomeBaseMovedRefused: an invocation refused to continue a task whose
	// recorded candidate base is no longer the repository's HEAD, and executed
	// nothing. FAILED said this about task-1790489127599728062 (2026-09-27),
	// and the task left the resumable set although nothing had run.
	OutcomeBaseMovedRefused Outcome = "BASE_MOVED_REFUSED"
	// OutcomeDirtyCanonicalRefused: an invocation refused to continue because
	// the canonical checkout is not clean, and executed nothing. The task
	// stands and is resumable once the checkout is clean.
	OutcomeDirtyCanonicalRefused Outcome = "DIRTY_CANONICAL_REFUSED"
	// OutcomePlanAdmissionRefused: the architect's plan was refused at
	// admission, the refusal was returned to the architect, and the architect
	// answered with the same refused plan under the same evidence. No
	// implementer started. FAILED would end a task whose objective nothing
	// showed impossible; the task stands and is resumable.
	OutcomePlanAdmissionRefused Outcome = "PLAN_ADMISSION_REFUSED"
	// OutcomeWorkspaceQuarantined: the invocation ended while the durable
	// candidate record says the task's workspace containment is not
	// established -- a confined execution in flight or quarantined, whose
	// workspace may still be written. The task stands, owing a trusted
	// settlement, and is not executable while it owes one.
	//
	// Every existing word is false here. FAILED says the work failed and ends
	// the task. STOPPED and TIMED_OUT name who ended the invocation and imply a
	// candidate left as it stands. The precondition refusals say nothing was
	// executed, and something was. It is never ACCEPTED, so it is outside every
	// mint path, and the candidate it ends over is UNKNOWN: its contents may
	// still change.
	OutcomeWorkspaceQuarantined Outcome = "WORKSPACE_QUARANTINED"
	// OutcomeUnknown: the record does not say. This is an admission of
	// ignorance the reader can act on, not a default that hides one.
	OutcomeUnknown Outcome = "UNKNOWN"
)

// Valid reports whether o is a value this schema defines. Membership is read
// by enumeration, never by exclusion: an unrecognised string -- "VOID" above
// all -- is not a new outcome, it is an invalid one.
func (o Outcome) Valid() bool {
	switch o {
	case OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut, OutcomeReviewObligationUnmet,
		OutcomeBlockedExternal, OutcomeNotConverged, OutcomeRestorationRefused,
		OutcomeBaseMovedRefused, OutcomeDirtyCanonicalRefused, OutcomePlanAdmissionRefused,
		OutcomeWorkspaceQuarantined, OutcomeUnknown:
		return true
	}
	return false
}

// vocabularies pins which outcomes each schema version DEFINES.
//
// The version is evidentiary, not decorative. DEFERRED once shipped under the
// v3 label -- a receipt speaking a language its own version does not define --
// and a reader given that artifact would have had to guess whether "v3" meant
// v3 or "v3 plus whatever was added later". Pinning the vocabulary per version
// makes that unguessable:
//
//	v3 + DEFERRED   invalid
//	v4 + DEFERRED   valid
var vocabularies = map[string][]Outcome{
	"sensei-code.governed-run-receipt/v3": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed,
		OutcomeUnreviewed, OutcomeStopped, OutcomeUnknown,
	},
	"sensei-code.governed-run-receipt/v4": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed,
		OutcomeUnreviewed, OutcomeStopped, OutcomeDeferred, OutcomeUnknown,
	},
	"sensei-code.governed-run-receipt/v5": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut, OutcomeUnknown,
	},
	// v6 changes the receipt's SHAPE rather than its outcome vocabulary.
	"sensei-code.governed-run-receipt/v6": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut, OutcomeUnknown,
	},
	// v7 adds CandidateUnattempted to the CANDIDATE vocabulary; the outcome
	// vocabulary is unchanged. It is listed anyway, because an unlisted version
	// is unreadable rather than permissive.
	"sensei-code.governed-run-receipt/v7": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut, OutcomeUnknown,
	},
	// v8 adds REVIEW_OBLIGATION_UNMET: a candidate accepted by a review that
	// could not discharge the independent look the task requires. A v7 receipt
	// carrying it would be speaking a language its own version does not define.
	"sensei-code.governed-run-receipt/v8": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut,
		OutcomeReviewObligationUnmet, OutcomeUnknown,
	},
	// v9 adds BLOCKED_EXTERNAL, and the external_block field it requires: a
	// role turn a provider proved it could not serve. A v8 receipt carrying it
	// would be speaking a language its own version does not define.
	"sensei-code.governed-run-receipt/v9": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut,
		OutcomeReviewObligationUnmet, OutcomeBlockedExternal, OutcomeUnknown,
	},
	// v10 adds NOT_CONVERGED, and the not_converged field it requires.
	"sensei-code.governed-run-receipt/v10": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut,
		OutcomeReviewObligationUnmet, OutcomeBlockedExternal, OutcomeNotConverged, OutcomeUnknown,
	},
	// v11 adds RESTORATION_REFUSED, and the restoration_refusal field it
	// requires: a resume that could not verify the authority its record holds.
	"sensei-code.governed-run-receipt/v11": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut,
		OutcomeReviewObligationUnmet, OutcomeBlockedExternal, OutcomeNotConverged,
		OutcomeRestorationRefused, OutcomeUnknown,
	},
	// v12 adds BASE_MOVED_REFUSED and DIRTY_CANONICAL_REFUSED: candidate
	// preconditions a resume refused before executing anything.
	"sensei-code.governed-run-receipt/v12": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut,
		OutcomeReviewObligationUnmet, OutcomeBlockedExternal, OutcomeNotConverged,
		OutcomeRestorationRefused, OutcomeBaseMovedRefused, OutcomeDirtyCanonicalRefused, OutcomeUnknown,
	},
	// v13 adds PLAN_ADMISSION_REFUSED: a repeated plan-admission refusal that
	// ended the invocation.
	"sensei-code.governed-run-receipt/v13": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut,
		OutcomeReviewObligationUnmet, OutcomeBlockedExternal, OutcomeNotConverged,
		OutcomeRestorationRefused, OutcomeBaseMovedRefused, OutcomeDirtyCanonicalRefused,
		OutcomePlanAdmissionRefused, OutcomeUnknown,
	},
	// v14 adds WORKSPACE_QUARANTINED, and the workspace_quarantine field it
	// requires: an invocation that ended while its workspace containment was
	// not established.
	"sensei-code.governed-run-receipt/v14": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut,
		OutcomeReviewObligationUnmet, OutcomeBlockedExternal, OutcomeNotConverged,
		OutcomeRestorationRefused, OutcomeBaseMovedRefused, OutcomeDirtyCanonicalRefused,
		OutcomePlanAdmissionRefused, OutcomeWorkspaceQuarantined, OutcomeUnknown,
	},
	// v15 changes the plan-admission REFUSAL vocabulary only; the outcome
	// vocabulary is v14's, unchanged.
	"sensei-code.governed-run-receipt/v15": {
		OutcomeAccepted, OutcomeRefused, OutcomeFailed, OutcomeUnreviewed,
		OutcomeStopped, OutcomeDeferred, OutcomeTimedOut,
		OutcomeReviewObligationUnmet, OutcomeBlockedExternal, OutcomeNotConverged,
		OutcomeRestorationRefused, OutcomeBaseMovedRefused, OutcomeDirtyCanonicalRefused,
		OutcomePlanAdmissionRefused, OutcomeWorkspaceQuarantined, OutcomeUnknown,
	},
}

// candidateVocabularies pins the CANDIDATE vocabulary per version, for the same
// reason outcomes are pinned: UNATTEMPTED under a v6 label would be a receipt
// speaking a language its own version does not define.
//
//	v6 + UNATTEMPTED   invalid
//	v7 + UNATTEMPTED   valid
var candidateVocabularies = map[string][]CandidateState{
	"sensei-code.governed-run-receipt/v3": {CandidateNone, CandidatePresent, CandidateUnknown},
	"sensei-code.governed-run-receipt/v4": {CandidateNone, CandidatePresent, CandidateUnknown},
	"sensei-code.governed-run-receipt/v5": {CandidateNone, CandidatePresent, CandidateUnknown},
	"sensei-code.governed-run-receipt/v6": {CandidateNone, CandidatePresent, CandidateUnknown},
	"sensei-code.governed-run-receipt/v7": {
		CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown,
	},
	// v8 changes the OUTCOME vocabulary; the candidate vocabulary is unchanged.
	// Listed anyway, because an unlisted version is unreadable rather than
	// permissive.
	"sensei-code.governed-run-receipt/v8": {
		CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown,
	},
	// v9 changes the OUTCOME vocabulary; the candidate vocabulary is unchanged.
	"sensei-code.governed-run-receipt/v9": {
		CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown,
	},
	// v10 changes the OUTCOME vocabulary; the candidate vocabulary is unchanged.
	"sensei-code.governed-run-receipt/v10": {
		CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown,
	},
	// v11 changes the OUTCOME vocabulary; the candidate vocabulary is unchanged.
	"sensei-code.governed-run-receipt/v11": {
		CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown,
	},
	// v12 changes the OUTCOME vocabulary; the candidate vocabulary is unchanged.
	"sensei-code.governed-run-receipt/v12": {
		CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown,
	},
	// v13 changes the OUTCOME vocabulary; the candidate vocabulary is unchanged.
	"sensei-code.governed-run-receipt/v13": {
		CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown,
	},
	// v14 changes the OUTCOME vocabulary; the candidate vocabulary is unchanged.
	"sensei-code.governed-run-receipt/v14": {
		CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown,
	},
	// v15 changes the REFUSAL vocabulary; the candidate vocabulary is unchanged.
	"sensei-code.governed-run-receipt/v15": {
		CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown,
	},
}

// SpeaksItsCandidateVocabulary reports whether a candidate state belongs to the
// vocabulary the stated schema version defines.
func SpeaksItsCandidateVocabulary(schema string, c CandidateState) error {
	allowed, known := candidateVocabularies[schema]
	if !known {
		return fmt.Errorf("schema %q is not a version this reader defines, so nothing it says can be checked against a vocabulary", schema)
	}
	for _, a := range allowed {
		if a == c {
			return nil
		}
	}
	return fmt.Errorf("candidate_state %q is not in the vocabulary %s defines", c, schema)
}

// SpeaksItsVersion reports whether an outcome belongs to the vocabulary the
// stated schema version defines. An unknown version is reported as such rather
// than assumed permissive: a reader that has never heard of a schema cannot
// vouch for what it may say.
func SpeaksItsVersion(schema string, o Outcome) error {
	allowed, known := vocabularies[schema]
	if !known {
		return fmt.Errorf("schema %q is not a version this reader defines, so nothing it says can be checked against a vocabulary", schema)
	}
	for _, a := range allowed {
		if a == o {
			return nil
		}
	}
	return fmt.Errorf("outcome %q is not in the vocabulary %s defines", o, schema)
}

// SufficientForComplete reports whether o can appear in a COMPLETE receipt.
// UNKNOWN is representable -- a reader must be able to say the record does not
// state what happened -- but a record that cannot say what happened is not a
// complete record of a governed run.
func (o Outcome) SufficientForComplete() bool { return o.Valid() && o != OutcomeUnknown }

// CandidateState is the machine-readable condition under which candidate
// evidence is required.
//
// C5's third amendment: a conditional artifact needs a condition IN CODE, and
// the condition must be cross-checked rather than trusted. "Required iff a
// candidate exists" is not the same as "required iff the candidate was
// committed", and a receipt that names a candidate while its describing
// evidence is absent is the same fail-open one level up.
type CandidateState string

const (
	// CandidateNone: the run produced no candidate. A read-only run is the
	// ordinary case, and it is a fact, not an absence of one.
	CandidateNone CandidateState = "NONE"
	// CandidatePresent: a candidate exists, so the evidence describing it --
	// commit, tree, first parent, diff digest -- is required.
	CandidatePresent CandidateState = "PRESENT"
	// CandidateUnattempted: work existed in the container, and the run refused
	// before any canonical candidate identity was created.
	//
	// A1's P1 witness produced exactly this world and had no word for it. A
	// capture-certification refusal happens AFTER the worker has edited and
	// validation has run, but BEFORE the mint, so:
	//
	//   NONE     is false -- work exists, and claiming otherwise denies it;
	//   PRESENT  is false -- it obliges commit, tree, first parent and digest,
	//            and asserting a candidate identity that was never minted is a
	//            worse error than admitting ignorance;
	//   UNKNOWN  was what the run actually emitted, and it is a lie of a third
	//            kind: the execution knew precisely what had happened.
	//
	// So this is a POSITIVE claim, sufficient for COMPLETE, that names the
	// outcome instead of the absence: no canonical candidate was created, and
	// the reason is that the run refused before creating one.
	CandidateUnattempted CandidateState = "UNATTEMPTED"
	// CandidateUnknown: the record does not say. Never sufficient for COMPLETE.
	CandidateUnknown CandidateState = "UNKNOWN"
)

// Valid reads membership by enumeration, for the same reason Outcome does.
func (c CandidateState) Valid() bool {
	switch c {
	case CandidateNone, CandidatePresent, CandidateUnattempted, CandidateUnknown:
		return true
	}
	return false
}

// ReviewDecision is the closed vocabulary a bounded review may return.
//
// It mirrors internal/roles.Decision deliberately rather than importing it: a
// serialization schema that borrows a live internal type changes meaning
// whenever that type does, silently. The two are held equal by
// TestTheReceiptVocabularyMatchesTheReviewerContract, so drift is caught
// mechanically instead of avoided by coupling.
type ReviewDecision string

const (
	DecisionAccept   ReviewDecision = "accept"
	DecisionRevise   ReviewDecision = "revise"
	DecisionEscalate ReviewDecision = "escalate"
)

// Valid reads membership by enumeration. A verdict outside the vocabulary is
// not a new kind of review; it is an invalid record of one.
func (d ReviewDecision) Valid() bool {
	switch d {
	case DecisionAccept, DecisionRevise, DecisionEscalate:
		return true
	}
	return false
}

// DeliveryState is whether one reviewer attempt actually produced a verdict.
//
// It was a raw bool, which escaped the law every other fact obeys: `true`
// needed no source, and `false` could not distinguish "measured: this provider
// did not deliver" from "nobody set this field". It is load-bearing -- a
// bounded outcome is only believable if some attempt delivered -- so it is
// measured like everything else.
type DeliveryState string

const (
	Delivered      DeliveryState = "DELIVERED"
	NotDelivered   DeliveryState = "NOT_DELIVERED"
	DeliveryUnsaid DeliveryState = "UNKNOWN"
)

// Valid reads membership by enumeration.
func (d DeliveryState) Valid() bool {
	switch d {
	case Delivered, NotDelivered, DeliveryUnsaid:
		return true
	}
	return false
}

// DeliveryValue records a measured delivery state with its source.
func DeliveryValue(state DeliveryState, source string) Value {
	return MeasuredValue(string(state), source)
}

// PlanState is the condition under which a plan's identity is required.
//
// The third independent instance of one law: requiredness is conditional
// evidence. A conversational answer genuinely has no plan, and demanding a
// digest for an artifact that does not exist is not rigour, it is the wrong
// predicate.
type PlanState string

const (
	// PlanPresent: the run carried a bound, so that bound must have an identity
	// a later reader can check a candidate against.
	PlanPresent PlanState = "PRESENT"
	// PlanNone: the run carried no plan at all. A positive claim, so the digest
	// must be an explicitly recorded absence.
	PlanNone PlanState = "NONE"
	// PlanUnknown: the record does not say. Never sufficient for COMPLETE.
	PlanUnknown PlanState = "UNKNOWN"
)

// Valid reads membership by enumeration.
func (p PlanState) Valid() bool {
	switch p {
	case PlanPresent, PlanNone, PlanUnknown:
		return true
	}
	return false
}

// FormatterMutation says whether validation's formatter actually changed
// candidate bytes.
//
// It is INSTRUMENTATION, not a repair. The formatter's own evidence is
// deliberately discarded by the validation design ("it describes the candidate
// before the rewrite"), which left no way to measure whether a rewrite
// happened -- so an attribution procedure that depended on it could return only
// UNKNOWN. If formatter mutation is load-bearing for later identity reasoning,
// its OCCURRENCE cannot be among the things discarded.
type FormatterMutation string

const (
	// FormatterMutated: the formatter ran and changed candidate bytes.
	FormatterMutated FormatterMutation = "MUTATED"
	// FormatterUnchanged: it ran and changed nothing, or none is configured.
	FormatterUnchanged FormatterMutation = "UNCHANGED"
	// FormatterUnsaid: validation never reached the formatter.
	FormatterUnsaid FormatterMutation = "UNKNOWN"
)

// Valid reads membership by enumeration.
func (f FormatterMutation) Valid() bool {
	switch f {
	case FormatterMutated, FormatterUnchanged, FormatterUnsaid:
		return true
	}
	return false
}

// DigestRelation says whether the review's representation and the minted
// object's representation agree.
//
// Once C^{tree} == T and C^1 == B, rendering B->C and rendering B->T through
// the SAME renderer are renderings of the same two objects. A difference is
// therefore not "two mechanisms disagreed" -- it means one of the identities we
// call equal is not. DIFFER is a contradiction, not an alternative outcome.
type DigestRelation string

const (
	// RelationMatch: the canonical rendering of the minted object equals the
	// digest the review was given.
	RelationMatch DigestRelation = "MATCH"
	// RelationDiffer: they disagree. The record is internally contradictory.
	RelationDiffer DigestRelation = "DIFFER"
	// RelationUnknown: not measured.
	RelationUnknown DigestRelation = "UNKNOWN"
)

// Valid reads membership by enumeration.
func (d DigestRelation) Valid() bool {
	switch d {
	case RelationMatch, RelationDiffer, RelationUnknown:
		return true
	}
	return false
}

// Knownness is how a single fact stands in the record. Every read of untrusted
// input lands on exactly one of these, so no input shape can crash extraction.
type Knownness string

const (
	// Known: measured, and the value is present.
	Known Knownness = "KNOWN"
	// Unknown: the run did not report it. Absence, stated.
	Unknown Knownness = "UNKNOWN"
	// Malformed: reported, but not in the shape this schema models. The C5
	// defect is exactly this case: payload.provenance arrived as a string
	// where an object was expected, and an assumption crashed instead of a
	// classification being recorded.
	Malformed Knownness = "MALFORMED"
	// Unsupported: a shape from a schema version this reader does not model.
	Unsupported Knownness = "UNSUPPORTED"
)

// Valid reads membership by enumeration. Knownness is an exported string type,
// so Knownness("CERTAIN") is constructible; a state outside the four defined
// ones is invalid, not a fifth kind of knowledge.
func (k Knownness) Valid() bool {
	switch k {
	case Known, Unknown, Malformed, Unsupported:
		return true
	}
	return false
}

// Derivation says whether a verifier can recompute a field or must trust it.
type Derivation string

const (
	// Rederivable: recomputable later from Git or from a file on disk. A
	// verifier that trusts one of these instead of recomputing it is choosing
	// a weaker check than the one available.
	Rederivable Derivation = "RE_DERIVABLE"
	// Observed: only the run could see it. This is the trusted surface.
	Observed Derivation = "OBSERVED"
)

// Value is one recorded fact together with how it stands. Text is meaningful
// only when Known; Detail says why otherwise, so an absence is never mistaken
// for an empty measurement.
//
// Source states HOW the fact was measured, and a Known value without one is
// invalid. This does not make lying impossible -- a caller can write any
// source it likes -- and for re-derivable fields Source is not proof anyway,
// because Verify recomputes those. What it removes is CASUAL promotion: a
// string cannot drift into the record as knowledge without someone writing
// down where it came from.
type Value struct {
	Text   string    `json:"text,omitempty"`
	State  Knownness `json:"state"`
	Source string    `json:"source,omitempty"`
	Detail string    `json:"detail,omitempty"`
}

// MeasuredValue records a fact together with how it was measured. Both are
// required: an empty value is not a measurement, and an unsourced one is an
// assertion wearing a measurement's clothes.
//
// Examples of a source:
//
//	git rev-parse HEAD
//	sha256:/proc/2375957/exe
//	event:agent.role.assigned.payload.provider
func MeasuredValue(text, source string) Value {
	if strings.TrimSpace(text) == "" {
		// An empty string is not a measurement. Saying so here keeps the
		// "label present, value empty" defect from having a hiding place.
		return Value{State: Unknown, Source: source, Detail: "reported empty"}
	}
	if strings.TrimSpace(source) == "" {
		return Value{Text: text, State: Malformed,
			Detail: "claimed as measured with no stated source; that is an assertion, not a measurement"}
	}
	return Value{Text: text, State: Known, Source: source}
}

// UnknownValue records that the run did not report a fact, and why.
func UnknownValue(detail string) Value { return Value{State: Unknown, Detail: detail} }

// MalformedValue records that a fact was reported in a shape this schema does
// not model, and what that shape was.
func MalformedValue(detail string) Value { return Value{State: Malformed, Detail: detail} }

// Attempt is one reviewer attempt. The trail is kept whole because a run in
// which one provider fails and another delivers must record both: recording
// only the provider that answered would say a different provider reviewed than
// the one that did.
type Attempt struct {
	Provider Value `json:"provider"`
	// Delivery carries a DeliveryState, measured like any other fact. UNKNOWN
	// never satisfies a bounded-review requirement.
	Delivery Value `json:"delivery"`
	Verdict  Value `json:"verdict"`
	Digest   Value `json:"reviewed_digest"`
	// Tree is the content this attempt's verdict was bound to. Without it the
	// receipt could name a reviewed tree while the delivered attempt proves only
	// a digest -- the same law, one more axis.
	Tree       Value  `json:"reviewed_tree"`
	Diagnostic string `json:"diagnostic,omitempty"`
}

// DeliveredVerdict reports whether this attempt is MEASURED to have delivered.
// Anything else -- not delivered, unsaid, unmeasured, or a state outside the
// vocabulary -- is not a delivery.
func (a Attempt) DeliveredVerdict() bool {
	return a.Delivery.State == Known && DeliveryState(a.Delivery.Text) == Delivered
}

// Receipt is one governed run's account of itself.
type Receipt struct {
	Schema string `json:"schema"`

	// Re-derivable identities. A verifier recomputes these.
	GovernorCommit       Value `json:"governor_commit"`
	GovernorBinarySHA256 Value `json:"governor_binary_sha256"`
	BaseCommit           Value `json:"base_commit"`
	PlanDigest           Value `json:"plan_digest"`
	GraphDigest          Value `json:"graph_digest"`
	CandidateCommit      Value `json:"candidate_commit"`
	CandidateTree        Value `json:"candidate_tree"`
	CandidateFirstParent Value `json:"candidate_first_parent"`
	CandidateDigest      Value `json:"candidate_digest"`

	// CandidateCommitDiffDigest is the canonical rendering of the MINTED object,
	// digested. It exists to be compared with CandidateDigest.
	CandidateCommitDiffDigest Value `json:"candidate_commit_diff_digest"`
	// CandidateDigestRelation is that comparison. DIFFER is a contradiction.
	CandidateDigestRelation DigestRelation `json:"candidate_digest_relation"`

	// Observed identities. Nothing can reconstruct these afterwards.
	ServingProducer    Value `json:"serving_producer"`
	ReviewerProvider   Value `json:"reviewer_provider"`
	ReviewerExecutable Value `json:"reviewer_executable"`
	ReviewVerdict      Value `json:"review_verdict"`
	ReviewedDigest     Value `json:"reviewed_digest"`
	// FormatterMutationState carries a FormatterMutation, measured like any
	// other fact. Required whenever a candidate exists -- UNKNOWN is an
	// acceptable VALUE, but the field may not go unstated.
	FormatterMutationState Value `json:"formatter_mutation"`

	// ExecutionBudget is the deadline a TIMED_OUT invocation exhausted.
	//
	// Required when the outcome is TIMED_OUT: a record saying the budget
	// expired without saying WHAT the budget was cannot be acted on.
	ExecutionBudget Value `json:"execution_budget"`

	// DeferredQuestion is the authority question a DEFERRED run left standing.
	//
	// Required when the outcome is DEFERRED: a record saying "a question was
	// deferred" without saying WHICH is the same shape as a candidate that
	// cannot name its own commit.
	DeferredQuestion Value `json:"deferred_question"`

	// ExternalBlock is the role turn a BLOCKED_EXTERNAL run is owed and the
	// provider condition that blocked it: role, provider, the provider's own
	// code, and the retry time only when the provider supplied one.
	//
	// Required when the outcome is BLOCKED_EXTERNAL, for the reason
	// DeferredQuestion is: "something outside blocked this" without saying WHAT
	// cannot be resumed against or waited on.
	ExternalBlock Value `json:"external_block"`

	// NotConverged is which implementers spent which review budget and what
	// the task is owed. Required when the outcome is NOT_CONVERGED.
	NotConverged Value `json:"not_converged"`

	// RestorationRefusal is the authority instrument whose binding a resume
	// could not read or verify, and what it could not verify about it.
	//
	// Required when the outcome is RESTORATION_REFUSED, for the reason
	// ExternalBlock is: "the recorded authority could not be re-established"
	// without saying WHICH instrument failed cannot be distinguished from the
	// diagnosis it is not, and telling those apart is the whole repair.
	RestorationRefusal Value `json:"restoration_refusal"`

	// PlanAdmissionRefusal is the exact canonical plan-admission refusal a
	// PLAN_ADMISSION_REFUSED invocation parked on.
	//
	// Required when the outcome is PLAN_ADMISSION_REFUSED and contradictory
	// beside any other outcome. The outcome alone says a refusal ended the
	// invocation without saying WHICH, and the terminal event that names it is
	// emitted after this record, so it cannot make this record self-contained.
	// A pointer, because a record that never stated the fact (nil) differs from
	// one that stated it was not measured.
	PlanAdmissionRefusal *PlanAdmissionRefusal `json:"plan_admission_refusal,omitempty"`

	// WorkspaceQuarantine is the observation of the durable candidate record a
	// WORKSPACE_QUARANTINED invocation ended on: the task, whether the record
	// was read and names its containment state, the invocation, phase,
	// workspace and baseline it names, and why.
	//
	// Required when the outcome is WORKSPACE_QUARANTINED and contradictory
	// beside any other outcome. It is the one fact that makes candidate_state
	// UNKNOWN a complete statement at that terminal, so an observation that is
	// absent, unverified or inconsistent explains nothing. A pointer, for the
	// reason PlanAdmissionRefusal is one.
	WorkspaceQuarantine *WorkspaceQuarantine `json:"workspace_quarantine,omitempty"`

	// ReviewedTree is the content the verdict's envelope named. A receipt that
	// states a candidate tree and a reviewed digest, while proving nothing about
	// whether the verdict was bound to THAT tree, sends a later adjudicator back
	// into the event stream -- the work this record exists to remove.
	ReviewedTree Value `json:"reviewed_tree"`

	// PlanState is the condition that makes the plan's identity required, and
	// it is cross-checked against PlanDigest the way CandidateState is.
	PlanState PlanState `json:"plan_state"`

	// CandidateState is the condition that makes candidate evidence required.
	// It is cross-checked against the candidate fields themselves: a receipt
	// naming a candidate while claiming none is inconsistent, not complete.
	CandidateState CandidateState `json:"candidate_state"`

	// Attempts is the ordered reviewer trail, fallbacks included.
	Attempts []Attempt `json:"attempts,omitempty"`

	// Terminal records whether the run reached a terminal event. A record that
	// stops mid-stream is incomplete however many fields it happens to carry.
	Terminal Value `json:"terminal"`

	// Outcome is the run axis. Never VOID.
	Outcome Outcome `json:"outcome"`

	// Diagnostics carries what the reader could not model: unparseable lines,
	// unrecognised kinds, shapes from another schema. It is evidence about the
	// instrument and must never be silently empty when something was skipped.
	Diagnostics []string `json:"diagnostics,omitempty"`
}

// Field is one receipt fact with its name and derivation, so a verifier can
// iterate the re-derivable set without knowing the struct.
type Field struct {
	Name       string
	Value      Value
	Derivation Derivation
	Required   bool
}

// Fields lists every classified fact, with Required computed FOR THIS RECEIPT.
//
// Requiredness is conditional evidence, not a static boolean attached to a
// field. Candidate evidence is required exactly when a candidate exists;
// reviewer evidence is required exactly when the run claims a bounded verdict.
// A fixed Required flag would let ACCEPTED coexist with no reviewer and
// PRESENT coexist with no candidate tree -- both COMPLETE, both false.
func (r Receipt) Fields() []Field {
	planned := r.PlanState == PlanPresent
	candidate := r.CandidateState == CandidatePresent
	// Work reached validation whenever a candidate exists OR the run refused
	// after producing one. The formatter fact is knowable in both worlds, so
	// UNATTEMPTED does not excuse leaving it unstated -- only the MINT evidence
	// is excused, because it was never created.
	worked := candidate || r.CandidateState == CandidateUnattempted
	// ACCEPTED and REFUSED both assert that a reviewer returned a bounded
	// verdict. Neither may be said without the evidence that says who, what
	// and about which candidate revision.
	reviewed := r.Outcome == OutcomeAccepted || r.Outcome == OutcomeRefused
	deferred := r.Outcome == OutcomeDeferred
	timedOut := r.Outcome == OutcomeTimedOut
	blocked := r.Outcome == OutcomeBlockedExternal
	notConverged := r.Outcome == OutcomeNotConverged
	restorationRefused := r.Outcome == OutcomeRestorationRefused
	planAdmissionRefused := r.Outcome == OutcomePlanAdmissionRefused
	workspaceQuarantined := r.Outcome == OutcomeWorkspaceQuarantined
	return []Field{
		{"governor_commit", r.GovernorCommit, Rederivable, true},
		{"governor_binary_sha256", r.GovernorBinarySHA256, Rederivable, true},
		{"base_commit", r.BaseCommit, Rederivable, true},
		{"plan_digest", r.PlanDigest, Rederivable, planned},
		{"graph_digest", r.GraphDigest, Rederivable, true},
		{"candidate_commit", r.CandidateCommit, Rederivable, candidate},
		{"candidate_tree", r.CandidateTree, Rederivable, candidate},
		{"candidate_first_parent", r.CandidateFirstParent, Rederivable, candidate},
		{"candidate_digest", r.CandidateDigest, Rederivable, candidate},
		{"serving_producer", r.ServingProducer, Observed, true},
		{"reviewer_provider", r.ReviewerProvider, Observed, reviewed},
		{"reviewer_executable", r.ReviewerExecutable, Observed, false},
		{"review_verdict", r.ReviewVerdict, Observed, reviewed},
		{"reviewed_digest", r.ReviewedDigest, Observed, reviewed},
		{"reviewed_tree", r.ReviewedTree, Observed, reviewed},
		{"candidate_commit_diff_digest", r.CandidateCommitDiffDigest, Rederivable, candidate},
		{"deferred_question", r.DeferredQuestion, Observed, deferred},
		{"execution_budget", r.ExecutionBudget, Observed, timedOut},
		{"external_block", r.ExternalBlock, Observed, blocked},
		{"not_converged", r.NotConverged, Observed, notConverged},
		{"restoration_refusal", r.RestorationRefusal, Observed, restorationRefused},
		{"plan_admission_refusal", r.PlanAdmissionRefusal.value(), Observed, planAdmissionRefused},
		{"workspace_quarantine", r.WorkspaceQuarantine.value(), Observed, workspaceQuarantined},
		{"formatter_mutation", r.FormatterMutationState, Observed, worked},
		{"terminal", r.Terminal, Observed, true},
	}
}

// Rederivable returns the fields a verifier must recompute rather than trust.
func (r Receipt) Rederivable() []Field {
	var out []Field
	for _, f := range r.Fields() {
		if f.Derivation == Rederivable {
			out = append(out, f)
		}
	}
	return out
}

// Completeness reports whether the record contains what a governed run's record
// must contain, and names every reason it does not. A missing required field is
// never silently defaulted: it is returned as a reason, and the caller reads
// INCOMPLETE as VOID.
func (r Receipt) Completeness() (Completeness, []string) {
	var missing []string
	if r.Schema != SchemaVersion {
		missing = append(missing, fmt.Sprintf("schema %q is not %q", r.Schema, SchemaVersion))
	}
	// The record must speak the language its own version defines, whatever
	// version that is. This catches an artifact carrying semantics added after
	// the label it wears.
	if err := SpeaksItsVersion(r.Schema, r.Outcome); err != nil {
		missing = append(missing, err.Error())
	}

	// Every value is validated, wherever it lives. An earlier draft walked
	// Fields() only, so a sourceless claim inside a reviewer Attempt passed
	// unnoticed while the docs said such a claim was invalid everywhere.
	for _, f := range r.Fields() {
		missing = append(missing, validateValue(f.Name, f.Value)...)
		if !f.Required {
			continue
		}
		if f.Value.State != Known {
			detail := f.Value.Detail
			if detail == "" {
				detail = string(f.Value.State)
			}
			missing = append(missing, fmt.Sprintf("%s: %s", f.Name, detail))
		}
	}
	for i, a := range r.Attempts {
		p := fmt.Sprintf("attempts[%d]", i)
		missing = append(missing, validateValue(p+".provider", a.Provider)...)
		missing = append(missing, validateValue(p+".delivery", a.Delivery)...)
		missing = append(missing, validateValue(p+".verdict", a.Verdict)...)
		missing = append(missing, validateValue(p+".reviewed_digest", a.Digest)...)
		if a.Delivery.State == Known && !DeliveryState(a.Delivery.Text).Valid() {
			missing = append(missing, fmt.Sprintf("%s.delivery %q is not a value this schema defines", p, a.Delivery.Text))
		}
		missing = append(missing, validateValue(p+".reviewed_tree", a.Tree)...)
		if a.Verdict.State == Known && !ReviewDecision(a.Verdict.Text).Valid() {
			missing = append(missing, fmt.Sprintf("%s.verdict %q is outside the closed review vocabulary", p, a.Verdict.Text))
		}
	}

	// The plan axis, and its cross-check.
	switch {
	case !r.PlanState.Valid():
		missing = append(missing, fmt.Sprintf("plan_state %q is not a value this schema defines", r.PlanState))
	case r.PlanState == PlanUnknown:
		missing = append(missing, "plan_state UNKNOWN: a record that cannot say whether a plan governed the run is not complete")
	case r.PlanState == PlanNone && r.PlanDigest.State != Unknown:
		missing = append(missing, fmt.Sprintf(
			"plan_digest is %s while plan_state is NONE: claiming no plan requires the absence to be recorded", r.PlanDigest.State))
	}

	// The candidate axis, and its cross-check. A receipt that names a candidate
	// while claiming none is inconsistent: the condition must agree with the
	// evidence, not merely accompany it.
	switch {
	case !r.CandidateState.Valid():
		missing = append(missing, fmt.Sprintf("candidate_state %q is not a value this schema defines", r.CandidateState))
	case SpeaksItsCandidateVocabulary(r.Schema, r.CandidateState) != nil:
		missing = append(missing, SpeaksItsCandidateVocabulary(r.Schema, r.CandidateState).Error())
	case r.CandidateState == CandidateUnknown && !r.quarantineExplainsUnknownCandidate():
		missing = append(missing, "candidate_state UNKNOWN: a record that cannot say whether a candidate exists is not complete")
	case r.CandidateState == CandidateUnattempted:
		// The claim is that no canonical identity was ever created, so any
		// mint evidence present would contradict it.
		for _, f := range []struct {
			name string
			v    Value
		}{
			{"candidate_commit", r.CandidateCommit},
			{"candidate_tree", r.CandidateTree},
			{"candidate_first_parent", r.CandidateFirstParent},
			{"candidate_commit_diff_digest", r.CandidateCommitDiffDigest},
		} {
			if f.v.State == Known {
				missing = append(missing, fmt.Sprintf(
					"%s is stated while candidate_state is UNATTEMPTED: the record claims no canonical candidate was created and then names one", f.name))
			}
		}
	case r.CandidateState == CandidateNone:
		// NONE is a POSITIVE claim that no candidate exists, so every piece of
		// candidate evidence must be an explicitly recorded absence. MALFORMED
		// or UNSUPPORTED means the instrument could not read the thing it is
		// claiming does not exist, and it may not make that claim.
		for _, f := range r.Fields() {
			if !strings.HasPrefix(f.Name, "candidate_") {
				continue
			}
			switch f.Value.State {
			case Unknown:
				// The absence is recorded, which is what NONE asserts.
			case Known:
				missing = append(missing, fmt.Sprintf(
					"%s is measured while candidate_state is NONE: the condition contradicts the evidence", f.Name))
			default:
				missing = append(missing, fmt.Sprintf(
					"%s is %s while candidate_state is NONE: claiming no candidate requires the absence to be recorded, not unreadable",
					f.Name, f.Value.State))
			}
		}
	}

	// The run axis, and its cross-check.
	switch {
	case r.Outcome == "":
		missing = append(missing, "outcome: absent")
	case !r.Outcome.Valid():
		missing = append(missing, fmt.Sprintf("outcome %q is not a value this schema defines", r.Outcome))
	case !r.Outcome.SufficientForComplete():
		missing = append(missing, "outcome UNKNOWN: a record that cannot say what happened is not complete")
	case r.Outcome == OutcomeAccepted || r.Outcome == OutcomeRefused:
		missing = append(missing, r.checkBoundedReview()...)
	case r.Outcome == OutcomeDeferred && r.ReviewVerdict.State == Known:
		missing = append(missing, "outcome DEFERRED while a bounded verdict is recorded: a run that stopped at an authority boundary did not also get judged")
	case r.Outcome == OutcomeUnreviewed && r.ReviewVerdict.State == Known:
		missing = append(missing, "outcome UNREVIEWED while a bounded verdict is recorded: the condition contradicts the evidence")
	}

	missing = append(missing, r.checkPlanAdmissionRefusal()...)
	missing = append(missing, r.checkWorkspaceQuarantine()...)

	if r.FormatterMutationState.State == Known &&
		!FormatterMutation(r.FormatterMutationState.Text).Valid() {
		missing = append(missing, fmt.Sprintf(
			"formatter_mutation %q is not a value this schema defines", r.FormatterMutationState.Text))
	}

	// The canonical rendering relation. Once C^{tree} == T and C^1 == B, a
	// DIFFER is an internal contradiction rather than a tolerable outcome, and
	// UNKNOWN means nobody looked.
	if r.CandidateState == CandidatePresent {
		switch {
		case !r.CandidateDigestRelation.Valid():
			missing = append(missing, fmt.Sprintf("candidate_digest_relation %q is not a value this schema defines", r.CandidateDigestRelation))
		case r.CandidateDigestRelation == RelationUnknown:
			missing = append(missing, "candidate_digest_relation UNKNOWN: the minted object's rendering was never compared with the reviewed one")
		case r.CandidateDigestRelation == RelationDiffer:
			missing = append(missing,
				"candidate_digest_relation DIFFER: the minted object renders differently from what the review was given, so two identities this record calls equal are not")
		}
	}

	// The reviewed tree and the candidate tree are the same content or the
	// record is claiming an identity it did not establish.
	if r.ReviewedTree.State == Known && r.CandidateTree.State == Known &&
		r.ReviewedTree.Text != r.CandidateTree.Text {
		missing = append(missing, fmt.Sprintf(
			"candidate_tree %s is not the reviewed_tree %s: the object minted is not the content the verdict was bound to",
			shortSHA(r.CandidateTree.Text), shortSHA(r.ReviewedTree.Text)))
	}

	if len(missing) > 0 {
		sort.Strings(missing)
		return Incomplete, missing
	}
	return Complete, nil
}

// PlanAdmissionRefusalClass is the closed vocabulary of plan-admission refusal
// classes that park an invocation.
//
// It mirrors the workflow's returning classes deliberately rather than
// importing them, for the reason ReviewDecision mirrors roles.Decision: only a
// refusal the workflow returns to the architect can be repeated and park an
// invocation, so only those classes may name a parked refusal here.
type PlanAdmissionRefusalClass string

const (
	PlanAdmissionProspective PlanAdmissionRefusalClass = "prospective_admission"
	PlanAdmissionTestEdit    PlanAdmissionRefusalClass = "test_edit_admission"
	// PlanAdmissionProductionScope (DF-48): a certified candidate modified
	// existing production files its operative plan attempt, valid at the
	// candidate's pinned world, does not name. It refuses that plan's scope,
	// never the objective.
	PlanAdmissionProductionScope PlanAdmissionRefusalClass = "production_scope"
	// PlanAdmissionNoGovernedChange (RULING-387 Q1): every planned path of a
	// candidate edit is a git-ignored output, so no governed change remains.
	PlanAdmissionNoGovernedChange PlanAdmissionRefusalClass = "no_governed_change"
)

// refusalVocabularies pins the plan-admission REFUSAL vocabulary per version,
// for the reason outcomes are pinned: no_governed_change under a v14 label
// would be a receipt speaking a language its own version does not define.
// Versions before v13 define no plan-admission refusal at all.
//
//	v14 + no_governed_change   invalid
//	v15 + no_governed_change   valid
var refusalVocabularies = map[string][]PlanAdmissionRefusalClass{
	"sensei-code.governed-run-receipt/v13": {PlanAdmissionProspective, PlanAdmissionTestEdit, PlanAdmissionProductionScope},
	"sensei-code.governed-run-receipt/v14": {PlanAdmissionProspective, PlanAdmissionTestEdit, PlanAdmissionProductionScope},
	"sensei-code.governed-run-receipt/v15": {
		PlanAdmissionProspective, PlanAdmissionTestEdit, PlanAdmissionProductionScope, PlanAdmissionNoGovernedChange,
	},
}

// SpeaksItsRefusalVocabulary reports whether a plan-admission refusal class
// belongs to the vocabulary the stated schema version defines. It is the one
// rule: the receipt's own check and the legacy adapter both ask it.
func SpeaksItsRefusalVocabulary(schema string, c PlanAdmissionRefusalClass) error {
	allowed, known := refusalVocabularies[schema]
	if !known {
		return fmt.Errorf("schema %q defines no plan-admission refusal vocabulary, so no refusal class it states can be checked", schema)
	}
	for _, a := range allowed {
		if a == c {
			return nil
		}
	}
	return fmt.Errorf("refusal_class %q is not a class that returns to the architect in the vocabulary %s defines", c, schema)
}

// Valid reads membership in the CURRENT version's refusal vocabulary.
func (c PlanAdmissionRefusalClass) Valid() bool {
	return SpeaksItsRefusalVocabulary(SchemaVersion, c) == nil
}

// PlanAdmissionRefusal is the observed canonical plan-admission refusal, copied
// losslessly from the workflow's refusal record: the attempt it refused, the
// refusal's own identity, its class, the exact declarations under admission,
// the reason and the identity of the governing evidence it was decided on.
//
// Its State and Source obey the law every Value obeys. A Known fact must carry
// every identity component in its canonical shape: a refusal named without the
// attempt it refused, or by an identity that is not a canonical one, cannot be
// resumed against and is not a record of which refusal parked the invocation.
type PlanAdmissionRefusal struct {
	State  Knownness `json:"state"`
	Source string    `json:"source,omitempty"`
	Detail string    `json:"detail,omitempty"`

	PlanAttemptID string                    `json:"plan_attempt_id,omitempty"`
	RefusalID     string                    `json:"refusal_id,omitempty"`
	Class         PlanAdmissionRefusalClass `json:"refusal_class,omitempty"`
	// Declaration is the plan's exact declarations of the refused class, the
	// JSON text the refusal record carries, byte for byte.
	Declaration         string `json:"declaration,omitempty"`
	Reason              string `json:"reason,omitempty"`
	GoverningEvidenceID string `json:"governing_evidence_id,omitempty"`
}

// value projects the fact onto the axis every field shares, so requiredness
// and the State/Source law are read the same way as for every other fact. A
// record that never stated it is an absence, stated.
func (p *PlanAdmissionRefusal) value() Value {
	if p == nil {
		return UnknownValue("absent: the record does not state a plan-admission refusal")
	}
	v := Value{State: p.State, Source: p.Source, Detail: p.Detail}
	if p.State == Known {
		v.Text = fmt.Sprintf("plan attempt %s refused at admission (class %s, refusal %s)", p.PlanAttemptID, p.Class, p.RefusalID)
	}
	return v
}

// canonicalIdentity reports whether s has the shape of a canonical identity:
// a SHA-256, lowercase hex.
func canonicalIdentity(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// checkPlanAdmissionRefusal holds the refusal fact to its outcome and to its
// canonical shape. Requiredness and an unknown state are read by Fields; this
// reads what Fields cannot: a fact stated beside an outcome that contradicts
// it, and a Known fact whose identity is partial, malformed or non-canonical.
func (r Receipt) checkPlanAdmissionRefusal() []string {
	p := r.PlanAdmissionRefusal
	if p == nil || p.State != Known {
		return nil
	}
	var bad []string
	if r.Outcome != OutcomePlanAdmissionRefused {
		bad = append(bad, fmt.Sprintf(
			"plan_admission_refusal is measured while the outcome is %s: the record names a refusal that did not end this invocation", r.Outcome))
	}
	for _, id := range []struct{ name, v string }{
		{"plan_attempt_id", p.PlanAttemptID},
		{"refusal_id", p.RefusalID},
		{"governing_evidence_id", p.GoverningEvidenceID},
	} {
		if !canonicalIdentity(id.v) {
			bad = append(bad, fmt.Sprintf("plan_admission_refusal.%s %q is not a canonical identity (lowercase hex SHA-256)", id.name, id.v))
		}
	}
	if err := SpeaksItsRefusalVocabulary(r.Schema, p.Class); err != nil {
		bad = append(bad, "plan_admission_refusal."+err.Error())
	}
	if strings.TrimSpace(p.Declaration) == "" || !json.Valid([]byte(p.Declaration)) {
		bad = append(bad, fmt.Sprintf("plan_admission_refusal.declaration %q is not the refused declarations as recorded JSON", p.Declaration))
	}
	if strings.TrimSpace(p.Reason) == "" {
		bad = append(bad, "plan_admission_refusal.reason: absent")
	}
	return bad
}

// WorkspaceQuarantine is the observation of the durable candidate record a
// WORKSPACE_QUARANTINED invocation ended on (RULING-366 §10-§11). The record
// is the one quarantine authority; this is what one locked read of it showed.
//
// Its State and Source obey the law every Value obeys, and they are the
// verification: KNOWN only when the record was read and names an unsettled
// containment state, and then Recorded is true and every fact the record
// names is stated with its source. When the record could not be read the
// observation is UNKNOWN, Recorded is false, Detail and Reason carry the
// actual read failure, and no fact is stated: an unverified observation never
// carries a measurement it did not make.
type WorkspaceQuarantine struct {
	State  Knownness `json:"state"`
	Source string    `json:"source,omitempty"`
	Detail string    `json:"detail,omitempty"`

	TaskID string `json:"task_id,omitempty"`
	// Recorded is whether the durable record was read and names the task's
	// containment state as unsettled.
	Recorded   bool   `json:"recorded"`
	Invocation Value  `json:"invocation"`
	Phase      Value  `json:"phase"`
	Workspace  Value  `json:"workspace"`
	Baseline   Value  `json:"baseline"`
	Reason     string `json:"reason,omitempty"`
	// PendingRefusedMaterial discloses refused production-scope material whose
	// ordinary disposition the containment boundary suspended at this terminal;
	// nil when none was pending (RULING-367 §11-§13).
	PendingRefusedMaterial *PendingRefusedMaterial `json:"pending_refused_material,omitempty"`
}

// PendingDisposition is the one disposition a pending refused-material
// disclosure states: owed, not resolved.
const PendingDisposition = "PENDING"

// PendingRefusedMaterial is the receipt form of the disclosure of refused
// material pending at a WORKSPACE_QUARANTINED terminal: the task it is bound
// to (the observation's own), its governing refusal and the workspace its
// candidate identity names, each with its source or UNKNOWN, Disposition
// PendingDisposition, and why it is owed. A projection only: it states an
// obligation and grants no release.
type PendingRefusedMaterial struct {
	TaskID      string `json:"task_id"`
	RefusalID   Value  `json:"refusal_id"`
	Workspace   Value  `json:"workspace"`
	Disposition string `json:"disposition"`
	Reason      string `json:"reason"`
}

// value projects the observation onto the axis every field shares. A record
// that never stated it is an absence, stated.
func (q *WorkspaceQuarantine) value() Value {
	if q == nil {
		return UnknownValue("absent: the record states no workspace quarantine")
	}
	v := Value{State: q.State, Source: q.Source, Detail: q.Detail}
	if q.State == Known {
		v.Text = fmt.Sprintf("task %s's workspace %s is quarantined (invocation %s): %s",
			q.TaskID, q.Workspace.Text, q.Invocation.Text, q.Reason)
		if p := q.PendingRefusedMaterial; p != nil {
			v.Text += fmt.Sprintf("; refused material (refusal %s) is %s its disposition", p.RefusalID.Text, p.Disposition)
		}
	}
	return v
}

// checkPendingRefusedMaterial holds a pending disclosure to its closed shape:
// bound to the observation's task, PENDING and nothing else, a stated reason,
// valid members, and a governing refusal that is established. An unknown
// refusal is disclosed honestly and is not a complete statement.
func (q *WorkspaceQuarantine) checkPendingRefusedMaterial() []string {
	p := q.PendingRefusedMaterial
	if p == nil {
		return nil
	}
	const at = "workspace_quarantine.pending_refused_material"
	bad := validateValue(at+".refusal_id", p.RefusalID)
	bad = append(bad, validateValue(at+".workspace", p.Workspace)...)
	if strings.TrimSpace(p.TaskID) == "" || p.TaskID != q.TaskID {
		bad = append(bad, fmt.Sprintf("%s.task_id %q is not the quarantined task %q", at, p.TaskID, q.TaskID))
	}
	if p.Disposition != PendingDisposition {
		bad = append(bad, fmt.Sprintf("%s.disposition %q: the disclosure states pending material, never a disposition", at, p.Disposition))
	}
	if strings.TrimSpace(p.Reason) == "" {
		bad = append(bad, at+".reason: absent")
	}
	if p.RefusalID.State != Known {
		bad = append(bad, at+".refusal_id: the governing refusal of the pending material is not established")
	}
	return bad
}

// checkWorkspaceQuarantine holds the quarantine outcome and its observation
// to each other and the observation to its own discriminated shape.
// Requiredness and an unknown state are read by Fields; this reads what Fields
// cannot: a candidate stated over a workspace that may still be written, an
// observation beside an outcome it does not explain, and an observation whose
// members contradict its verification.
func (r Receipt) checkWorkspaceQuarantine() []string {
	var bad []string
	quarantined := r.Outcome == OutcomeWorkspaceQuarantined
	if quarantined {
		if r.CandidateState != CandidateUnknown {
			bad = append(bad, fmt.Sprintf(
				"candidate_state %s while the outcome is WORKSPACE_QUARANTINED: the quarantined workspace may still be written, so no candidate state is measurable", r.CandidateState))
		}
		for _, f := range []struct {
			name string
			v    Value
		}{
			{"candidate_commit", r.CandidateCommit},
			{"candidate_tree", r.CandidateTree},
			{"candidate_first_parent", r.CandidateFirstParent},
			{"candidate_digest", r.CandidateDigest},
			{"candidate_commit_diff_digest", r.CandidateCommitDiffDigest},
		} {
			if f.v.State == Known {
				bad = append(bad, fmt.Sprintf(
					"%s is stated while the outcome is WORKSPACE_QUARANTINED: nothing is measured of a workspace that may still be written", f.name))
			}
		}
	}
	q := r.WorkspaceQuarantine
	if q == nil {
		return bad
	}
	if !quarantined {
		bad = append(bad, fmt.Sprintf(
			"workspace_quarantine is stated while the outcome is %s: the record names a quarantine that did not end this invocation", r.Outcome))
	}
	members := []struct {
		name string
		v    Value
	}{
		{"invocation", q.Invocation}, {"phase", q.Phase}, {"workspace", q.Workspace}, {"baseline", q.Baseline},
	}
	for _, m := range members {
		bad = append(bad, validateValue("workspace_quarantine."+m.name, m.v)...)
	}
	bad = append(bad, q.checkPendingRefusedMaterial()...)
	if q.State != Known {
		if q.Recorded {
			bad = append(bad, fmt.Sprintf(
				"workspace_quarantine.recorded is true while the observation is %s: a record that was not read names no recorded state", q.State))
		}
		for _, m := range members {
			if m.v.State == Known {
				bad = append(bad, fmt.Sprintf(
					"workspace_quarantine.%s is measured while the observation is unverified: the failed read established nothing", m.name))
			}
		}
		return bad
	}
	if !q.Recorded {
		bad = append(bad, "workspace_quarantine is measured while recorded is false: an unverified observation is not a measurement")
	}
	if strings.TrimSpace(q.TaskID) == "" {
		bad = append(bad, "workspace_quarantine.task_id: absent")
	}
	if strings.TrimSpace(q.Reason) == "" {
		bad = append(bad, "workspace_quarantine.reason: absent")
	}
	if q.Workspace.State != Known {
		bad = append(bad, "workspace_quarantine.workspace: the quarantined workspace the record names is not stated")
	}
	return bad
}

// quarantineExplainsUnknownCandidate reports whether candidate_state UNKNOWN is
// the complete, truthful statement of this receipt: only under a version that
// speaks WORKSPACE_QUARANTINED, only with that outcome, and only when a
// verified, source-backed and consistent observation of the candidate record
// says why nothing about the candidate can be measured (RULING-366 §9). It is
// never generally sufficient.
func (r Receipt) quarantineExplainsUnknownCandidate() bool {
	q := r.WorkspaceQuarantine
	return SpeaksItsVersion(r.Schema, OutcomeWorkspaceQuarantined) == nil &&
		r.Outcome == OutcomeWorkspaceQuarantined &&
		q != nil && q.State == Known && strings.TrimSpace(q.Source) != "" &&
		len(r.checkWorkspaceQuarantine()) == 0
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// checkBoundedReview holds the review binding.
//
// An ACCEPTED or REFUSED receipt asserts that a named reviewer returned a
// particular decision about a particular candidate revision. It is not enough
// that SOME attempt delivered and that the top-level fields are populated: one
// measured fact must not support a different claim. The delivering attempt has
// to be THE one the receipt is talking about.
func (r Receipt) checkBoundedReview() []string {
	var missing []string
	decision := ReviewDecision(r.ReviewVerdict.Text)
	if r.ReviewVerdict.State == Known {
		if !decision.Valid() {
			missing = append(missing, fmt.Sprintf("review_verdict %q is outside the closed review vocabulary (accept, revise, escalate)", r.ReviewVerdict.Text))
		} else {
			switch {
			case r.Outcome == OutcomeAccepted && decision != DecisionAccept:
				missing = append(missing, fmt.Sprintf("outcome ACCEPTED while the review decision is %q", decision))
			case r.Outcome == OutcomeRefused && decision == DecisionAccept:
				missing = append(missing, "outcome REFUSED while the review decision is \"accept\"")
			}
		}
	}
	bound := false
	for _, a := range r.Attempts {
		if !a.DeliveredVerdict() {
			continue
		}
		if a.Provider.Text == r.ReviewerProvider.Text &&
			a.Verdict.Text == r.ReviewVerdict.Text &&
			a.Digest.Text == r.ReviewedDigest.Text &&
			a.Tree.Text == r.ReviewedTree.Text {
			bound = true
		}
	}
	if !bound {
		missing = append(missing, fmt.Sprintf(
			"outcome %s claims a bounded verdict, but no DELIVERED attempt carries the same provider, decision, reviewed digest and reviewed tree as the receipt",
			r.Outcome))
	}
	return missing
}

// validateValue holds the two rules every recorded fact obeys, wherever it
// appears: its state must be one this schema defines, and a claim of knowledge
// must say how it was measured.
func validateValue(name string, v Value) []string {
	var bad []string
	if !v.State.Valid() {
		bad = append(bad, fmt.Sprintf("%s: state %q is not a value this schema defines", name, v.State))
		return bad
	}
	if v.State == Known && strings.TrimSpace(v.Source) == "" {
		bad = append(bad, name+": claimed as measured with no stated source")
	}
	return bad
}

// MismatchKind is why a re-derivable fact failed verification. All of these
// fail; they are kept distinct because they are epistemically different, and a
// consumer should switch on the state rather than parse English prose.
type MismatchKind string

const (
	// MismatchDisagreement: recomputed, and it disagrees.
	MismatchDisagreement MismatchKind = "DISAGREEMENT"
	// MismatchUnrecomputable: the verifier could not measure it. Silence from
	// a verifier is not agreement.
	MismatchUnrecomputable MismatchKind = "UNRECOMPUTABLE"
	// MismatchRecordedUnknown: a required fact the record never measured.
	MismatchRecordedUnknown MismatchKind = "RECORDED_UNKNOWN"
	// MismatchRecordedMalformed: reported in a shape the schema does not model.
	MismatchRecordedMalformed MismatchKind = "RECORDED_MALFORMED"
	// MismatchRecordedUnsupported: reported under a schema version this reader
	// does not model. Collapsing it into RECORDED_UNKNOWN would reintroduce the
	// prose-parsing the typed kinds exist to remove.
	MismatchRecordedUnsupported MismatchKind = "RECORDED_UNSUPPORTED"
)

// Mismatch is a re-derivable fact that did not survive verification.
type Mismatch struct {
	Kind       MismatchKind
	Field      string
	Recorded   string
	Recomputed string
	Detail     string
}

// Verify recomputes every re-derivable field through recompute and reports the
// disagreements. recompute returns the measured value and whether it could
// measure at all; a field it cannot measure is reported rather than passed,
// because silence from a verifier is not agreement.
func (r Receipt) Verify(recompute func(field string) (string, bool)) []Mismatch {
	var out []Mismatch
	for _, f := range r.Rederivable() {
		if f.Value.State != Known {
			if f.Required {
				kind := MismatchRecordedUnknown
				switch f.Value.State {
				case Malformed:
					kind = MismatchRecordedMalformed
				case Unsupported:
					kind = MismatchRecordedUnsupported
				}
				out = append(out, Mismatch{Kind: kind, Field: f.Name, Detail: f.Value.Detail})
			}
			continue
		}
		got, ok := recompute(f.Name)
		if !ok {
			out = append(out, Mismatch{Kind: MismatchUnrecomputable, Field: f.Name, Recorded: f.Value.Text,
				Detail: "the verifier could not measure this field; silence is not agreement"})
			continue
		}
		if got != f.Value.Text {
			out = append(out, Mismatch{Kind: MismatchDisagreement, Field: f.Name, Recorded: f.Value.Text, Recomputed: got})
		}
	}
	return out
}
