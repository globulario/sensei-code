package workflow

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/globulario/sensei-code/internal/gitx"
)

// IGNORED OUTPUTS (RULING-385 B1, witnesses W1-W10).

func igGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func igWrite(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// igRepo is a repository at world W with face-builder's ignore shape.
func igRepo(t *testing.T) (gitx.Repo, string) {
	t.Helper()
	dir := t.TempDir()
	igGit(t, dir, "init", "-q")
	igGit(t, dir, "config", "user.email", "t@t")
	igGit(t, dir, "config", "user.name", "t")
	igWrite(t, dir, ".gitignore", "runs/\n*.log\n!keep.log\n.env\nforced.bin\n")
	igWrite(t, dir, "src/app.py", "x = 1\n")
	igGit(t, dir, "add", ".")
	igWrite(t, dir, "forced.bin", "tracked although ignored\n")
	igGit(t, dir, "add", "-f", "forced.bin")
	igGit(t, dir, "commit", "-q", "-m", "w")
	w := igGit(t, dir, "rev-parse", "HEAD")
	// Rules written after W: a candidate-modified .gitignore (W6).
	igWrite(t, dir, ".gitignore", "*\n")
	return gitx.Repo{Root: dir}, w
}

func TestIgnoredOutputClassificationWitnesses(t *testing.T) {
	repo, w := igRepo(t)
	planned := []string{
		"runs/mh/names/points.npz", "runs/mh/names/points.json", "runs/mh/overlay.png", // W1, W10 shapes
		"runs/mh/pass0.log", "runs/mh/pass0.sha256",
		"forced.bin",          // W2: tracked although ignored
		"VALIDATION_SCOPE",    // W3: untracked, not ignored
		"keep.log",            // W5: negation
		"new.out",             // W6: ignored only by rules written after W
		"runs/mh/gen.py",      // condition D: source is never output
		"runs/mh/test_gen.py", // nor a test
		"runs/mh/NOTES.md",    // nor a document
		".env",                // nor hidden configuration
		"runs/mh/../../x.bin", // W9: a spelling that leaves its directory is cleaned first
	}
	facts, ignored, err := ignoredOutputFacts(context.Background(), repo, w, planned)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"runs/mh/names/points.json", "runs/mh/names/points.npz", "runs/mh/overlay.png", "runs/mh/pass0.log", "runs/mh/pass0.sha256"}
	if strings.Join(ignored, ",") != strings.Join(want, ",") {
		t.Fatalf("ignored %v\nwant    %v", ignored, want)
	}
	asked := map[string]bool{}
	for _, f := range facts {
		asked[f.Path] = true
	}
	for _, never := range []string{"runs/mh/gen.py", "runs/mh/test_gen.py", "runs/mh/NOTES.md", ".env"} {
		if asked[never] {
			t.Errorf("%s is not output-shaped and must never be asked", never)
		}
	}
	// W4: a failure is no exemption.
	if _, ignored, err := ignoredOutputFacts(context.Background(), repo, strings.Repeat("0", len(w)), planned); err == nil || len(ignored) != 0 {
		t.Fatalf("an unknown world classified %v (err %v)", ignored, err)
	}
	if _, ignored, err := ignoredOutputFacts(context.Background(), gitx.Repo{Root: t.TempDir()}, w, planned); err == nil || len(ignored) != 0 {
		t.Fatalf("a non-repository classified %v (err %v)", ignored, err)
	}
}

// The classification removes ignored outputs from every artifact question and
// from nothing else.
func TestIgnoredOutputsLeaveTheArtifactQuestionsOnly(t *testing.T) {
	out := []string{"runs/mh/points.npz", "runs/mh/pass0.log", ".github/workflows/gen.yml"}
	a := Action{Files: append([]string{"VALIDATION_SCOPE"}, out...), Unexamined: append([]string{"VALIDATION_SCOPE"}, out...)}
	if got := a.unsupportedArtifacts(); len(got) != 4 {
		t.Fatalf("setup: unsupported %v", got)
	}
	a.IgnoredOutputs = out
	if got := a.unsupportedArtifacts(); strings.Join(got, ",") != "VALIDATION_SCOPE" {
		t.Fatalf("unsupported %v", got)
	}
	for name, got := range map[string][]string{
		"architecturalFiles": a.architecturalFiles(), "probeSet": a.probeSet(),
		"ungrantedTestArtifacts": a.ungrantedTestArtifacts(), "pythonTestArtifacts": a.pythonTestArtifacts(),
	} {
		for _, f := range got {
			for _, o := range out {
				if f == o {
					t.Errorf("%s still asks about %s", name, f)
				}
			}
		}
	}
	// A plan of ignored outputs alone opens no artifact gap.
	only := Action{Files: out[:2], Unexamined: out[:2], IgnoredOutputs: out[:2]}
	if r, open := unexaminedCoverageGap(only, blindSpotReading{}); open {
		t.Fatalf("ignored outputs opened %+v", r)
	}
	// Outward-action assessment still reads the whole plan.
	if eff := AssessConsequences(a).Effects; !strings.Contains(strings.Join(eff, "\n"), ".github/workflows/gen.yml") {
		t.Fatalf("an ignored path escaped the outward-surface check: %v", eff)
	}
	// W8: the classification grants nothing.
	if len(a.OperationalAuthority) != 0 || len(a.Prospective) != 0 {
		t.Fatal("classification produced authority")
	}
}

// W7: a candidate holding an ignored output -- force-added, staged or
// committed -- is refused, because planning governed it as never part of the
// candidate.
func TestACandidateHoldingAnIgnoredOutputIsRefused(t *testing.T) {
	ignored := []string{"runs/mh/points.npz"}
	if err := inspectIgnoredOutputs([]string{"src/app.py"}, ignored); err != nil {
		t.Fatalf("an ordinary candidate was refused: %v", err)
	}
	err := inspectIgnoredOutputs([]string{"src/app.py", "runs/mh/points.npz"}, ignored)
	if err == nil || !strings.HasPrefix(err.Error(), "ignored output refuted:") || !strings.Contains(err.Error(), "runs/mh/points.npz") {
		t.Fatalf("a force-added ignored output was admitted: %v", err)
	}
	// A file beneath a planned output directory is that output's content.
	if err := inspectIgnoredOutputs([]string{"runs/mh/sub/x.npz"}, []string{"runs/mh"}); err == nil {
		t.Fatal("a file beneath a planned ignored directory was admitted")
	}
	if err := inspectIgnoredOutputs([]string{"runs/mhx/y.npz"}, []string{"runs/mh"}); err != nil {
		t.Fatalf("a sibling sharing a name prefix was refused: %v", err)
	}
	// Terminal: no later implementor may retry past it.
	if !isIgnoredOutputRefutation(err) {
		t.Fatal("the refusal is not classified terminal")
	}
	// End to end through capture, both ways a candidate could hold one.
	//
	// Staged with the output named as intended: capture itself refuses to
	// stage an ignored path, so no candidate forms at all.
	repo, w := igRepo(t)
	igGit(t, repo.Root, "checkout", "-q", "--", ".gitignore")
	igWrite(t, repo.Root, "runs/mh/points.npz", "\x00\x01binary")
	igGit(t, repo.Root, "add", "-f", "runs/mh/points.npz")
	if capture, err := repo.CandidateCapture(context.Background(), w, []string{"runs/mh/points.npz"}); err == nil {
		t.Fatalf("capture staged an ignored intended output: %v", capture.Paths)
	}
	// Committed in the candidate: capture still refuses, because it stages
	// every changed path and Git will not stage an ignored one. Capture is
	// the first door; inspectIgnoredOutputs, above, is the second, for any
	// capture that ever admits one.
	igGit(t, repo.Root, "commit", "-q", "-m", "force-added output")
	if capture, err := repo.CandidateCapture(context.Background(), w, nil); err == nil {
		t.Fatalf("capture held a committed ignored output: %v", capture.Paths)
	}
}
