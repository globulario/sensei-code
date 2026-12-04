package workflow

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/globulario/sensei-code/internal/gitx"
)

// REAL-REPOSITORY REPLAY (RULING-385 §29, RULING-386 §2): the original
// face-builder plans and pinned worlds, read through trusted git object reads
// only. Skipped unless SENSEI_CODE_REPLAY_FACE_BUILDER names a checkout of it;
// the evidence of a run is kept with the campaign, not in this repository.
//
// Authored evidence is supplied as the live graph answered per-file preflight
// on 2026-12-04: src/facebuilder/carrier/tissue.py and src/facebuilder/camera.py
// governed (5 and 4 direct anchors), src/facebuilder/mask/fit.py examined with
// no governing rule (0 anchors).

func replayRepo(t *testing.T) gitx.Repo {
	t.Helper()
	root := os.Getenv("SENSEI_CODE_REPLAY_FACE_BUILDER")
	if root == "" {
		t.Skip("SENSEI_CODE_REPLAY_FACE_BUILDER is not set")
	}
	return gitx.Repo{Root: root}
}

// The S3 plans as their plan.attempt.started events recorded them.
var replayS3 = []struct {
	task, world string
	files       []string
}{
	{"task-1794171405044013722", "4a0c73d45a59cd97c6ad6d4f6de3c52a138acf05", []string{
		"tools/labs/mhfit/common.py", "tools/labs/mhfit/names.py", "tools/labs/mhfit/render.py", "tools/labs/mhfit/bias.py",
		"tools/labs/mhfit/pass0.py", "tools/labs/mhfit/selfcheck.py",
		"runs/mhbase/names/base_names.npz", "runs/mhbase/names/rules.json", "runs/mhbase/names/report.json",
		"runs/mhbase/names/exact_names_contact_sheet.png", "runs/mhbase/names/detected_vs_exact_contact_sheet.png"}},
	{"task-1794447776870144605", "95e30bb8a36dc4fdb97a033ff92db625df6ece7d", []string{
		"tools/labs/mhfit/calib.py", "tools/labs/mhfit/fit.py", "tools/labs/mhfit/pass12.py", "tools/labs/mhfit/selfcheck.py",
		"runs/mhbase/fit_task17b/final/code_at_launch.sha256", "runs/mhbase/fit_task17b/final/selfcheck.log",
		"runs/mhbase/fit_task17b/final/pass12_self.log"}},
}

func TestReplayS3IgnoredOutputs(t *testing.T) {
	repo := replayRepo(t)
	for _, s := range replayS3 {
		facts, ignored, err := ignoredOutputFacts(context.Background(), repo, s.world, s.files)
		if err != nil {
			t.Fatalf("%s: %v", s.task, err)
		}
		for _, f := range facts {
			t.Logf("%s @%s: %+v", s.task, s.world[:12], f)
		}
		before := Action{Files: s.files, Unexamined: s.files}
		after := before
		after.IgnoredOutputs = ignored
		t.Logf("%s: unsupported before %v", s.task, before.unsupportedArtifacts())
		t.Logf("%s: unsupported after  %v", s.task, after.unsupportedArtifacts())
		for _, f := range after.unsupportedArtifacts() {
			if strings.HasPrefix(f, "runs/") {
				t.Errorf("%s: the ignored output %s still raises the unsupported-artifact gap", s.task, f)
			}
		}
		if len(before.unsupportedArtifacts()) == 0 {
			t.Errorf("%s: the original refusal does not reproduce", s.task)
		}
		r, open := unexaminedCoverageGap(after, blindSpotReading{})
		t.Logf("%s: remaining route after B1: open=%v kind=%s scope=%v", s.task, open, r.Gap.Kind, r.Gap.Scope)
		// Unauthorized variants still refuse: source under runs/ is not output,
		// and a tracked path is not ignored.
		_, bad, err := ignoredOutputFacts(context.Background(), repo, s.world, []string{"runs/mhbase/names/gen.py", "pyproject.toml"})
		if err != nil || len(bad) != 0 {
			t.Errorf("%s: unauthorized variants classified %v (%v)", s.task, bad, err)
		}
	}
}

func TestReplayB2ExistingPytestEdits(t *testing.T) {
	repo := replayRepo(t)
	p := approvedTestParser(t)
	const s1World = "4a0c73d45a59cd97c6ad6d4f6de3c52a138acf05" // S1's attempt world
	const head = "66f8f97364e75ea913701e2da4fd18cf069db723"    // face-builder main, 2026-12-04
	for _, c := range []struct {
		name     string
		world    string
		plan     []string
		governed map[string][]string
		want     bool
	}{
		// RULING-386 §2 specimen: fit.py is examined but ungoverned at W, so
		// the existing test gets no grant -- the fail-closed answer.
		{"test_mask/fit (S ungoverned)", s1World, []string{"src/facebuilder/mask/fit.py", "tests/unit/test_mask.py"}, nil, false},
		{"test_tissue/tissue", s1World, []string{"src/facebuilder/carrier/tissue.py", "tests/unit/test_tissue.py"},
			map[string][]string{"src/facebuilder/carrier/tissue.py": {"preflight:5-anchors"}}, true},
		{"test_camera/camera", s1World, []string{"src/facebuilder/camera.py", "tests/unit/test_camera.py"},
			map[string][]string{"src/facebuilder/camera.py": {"preflight:4-anchors"}}, true},
		// RULING-386 §7: code reached only through a runtime sys.path edit has
		// no module identity, so its test gets no grant even when governed.
		// At face-builder's current main, where both files exist.
		{"tests/labs runtime root", head, []string{"tools/labs/bridge/profile_metrics.py", "tests/labs/test_profile_trim.py"},
			map[string][]string{"tools/labs/bridge/profile_metrics.py": {"hypothetical"}}, false},
	} {
		world := c.world
		pw := pythonWorld{World: world, Read: gitShowAt(repo.Root), Kind: gitEntryKindAt(repo.Root), Names: gitNamesAt(repo.Root), Parser: p}
		grants, reasons := pythonTestEditGrants(context.Background(), pw, c.plan, authoredEvidence{World: world, ByFile: c.governed})
		for _, g := range grants {
			t.Logf("%s: GRANT %s covering %s module=%s root=%s form=%q", c.name, g.Path, g.Covering, g.Python.Module.Name, g.Python.Module.Root, g.Python.ImportForm)
		}
		for _, r := range reasons {
			t.Logf("%s: reason: %s", c.name, r)
		}
		if (len(grants) == 1) != c.want {
			t.Errorf("%s: granted %d, want %v", c.name, len(grants), c.want)
		}
		if len(grants) != 1 {
			continue
		}
		// Candidate time: an in-place body edit is admitted, a novel import refused.
		a := teAttemptAt(t, "replay "+c.name, world)
		rec := testEditRecord{PlanAttemptID: a.ID, World: world, Grants: grants}
		f := grants[0].Path
		base, err := gitShowAt(repo.Root)(context.Background(), world, f)
		if err != nil {
			t.Fatal(err)
		}
		for label, after := range map[string]string{
			"body edit":    string(base) + "\n\ndef test_replay_added():\n    assert True\n",
			"novel import": "import subprocess\n" + string(base),
		} {
			st := candidateTestState{Paths: []string{f}, World: world,
				AtWorld:     func(string) ([]byte, error) { return base, nil },
				InCandidate: func(string) ([]byte, error) { return []byte(after), nil }, Python: p}
			err := inspectTestEdits(st, a, rec)
			t.Logf("%s: candidate %s: %v", c.name, label, err)
			if (err == nil) != (label == "body edit") {
				t.Errorf("%s: candidate %s: %v", c.name, label, err)
			}
		}
	}
}
