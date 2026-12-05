package runreceipt

import (
	"strings"
	"testing"
)

// RULING-390: v15 adds no_governed_change to the plan-admission refusal
// vocabulary and nothing else; every historical version keeps the meaning it
// had, and a receipt is read in the language its own version defines.
func TestNoGovernedChangeIsV15RefusalVocabularyOnly(t *testing.T) {
	const v13, v14, v15 = "sensei-code.governed-run-receipt/v13", "sensei-code.governed-run-receipt/v14", "sensei-code.governed-run-receipt/v15"
	if SchemaVersion != v15 {
		t.Fatalf("SchemaVersion = %q, want %q", SchemaVersion, v15)
	}
	// v15 + the new class: valid, and a fully populated receipt is COMPLETE.
	p := validPlanAdmissionRefusal()
	p.Class = PlanAdmissionNoGovernedChange
	rec := planAdmissionRefusedReceipt(p)
	if state, missing := rec.Completeness(); state != Complete || rec.Outcome != OutcomePlanAdmissionRefused {
		t.Fatalf("v15 COMPLETE / PLAN_ADMISSION_REFUSED with no_governed_change must be representable: %s %v", state, missing)
	}
	// v14 and v13 + the new class: outside that schema's refusal vocabulary,
	// and the refusal check itself says so for a receipt labelled with it.
	for _, old := range []string{v13, v14} {
		if err := SpeaksItsRefusalVocabulary(old, PlanAdmissionNoGovernedChange); err == nil {
			t.Errorf("%s + no_governed_change must be invalid: it was added in v15", old)
		}
		r := rec
		r.Schema = old
		joined := strings.Join(r.checkPlanAdmissionRefusal(), " ")
		if !strings.Contains(joined, `refusal_class "no_governed_change" is not a class that returns to the architect in the vocabulary `+old) {
			t.Errorf("%s receipt naming no_governed_change: refusal check said %q", old, joined)
		}
	}
	// Existing classes keep their interpretation under every schema that
	// defines plan-admission refusal.
	for _, s := range []string{v13, v14, v15} {
		for _, c := range []PlanAdmissionRefusalClass{PlanAdmissionProspective, PlanAdmissionTestEdit, PlanAdmissionProductionScope} {
			if err := SpeaksItsRefusalVocabulary(s, c); err != nil {
				t.Errorf("%s + %s changed meaning: %v", s, c, err)
			}
		}
	}
	// No version before v13 defines a refusal vocabulary at all.
	if err := SpeaksItsRefusalVocabulary("sensei-code.governed-run-receipt/v12", PlanAdmissionProspective); err == nil {
		t.Error("v12 defines no plan-admission refusal, so no class it states can be valid")
	}
	// An unknown class under v15 is refused.
	q := validPlanAdmissionRefusal()
	q.Class = "scope_admission"
	if state, missing := planAdmissionRefusedReceipt(q).Completeness(); state == Complete ||
		!strings.Contains(strings.Join(missing, " "), `refusal_class "scope_admission" is not a class`) {
		t.Errorf("an unknown class under v15 was not refused: %s %v", state, missing)
	}
	// The outcome and candidate vocabularies are v14's, unchanged.
	if len(vocabularies[v15]) != len(vocabularies[v14]) || len(candidateVocabularies[v15]) != len(candidateVocabularies[v14]) {
		t.Fatal("v15 changed a vocabulary other than the refusal vocabulary")
	}
	for i, o := range vocabularies[v14] {
		if vocabularies[v15][i] != o {
			t.Fatalf("v15 outcome %d is %q, v14's is %q", i, vocabularies[v15][i], o)
		}
	}
}
