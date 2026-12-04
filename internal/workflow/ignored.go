package workflow

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/globulario/sensei-code/internal/event"
	"github.com/globulario/sensei-code/internal/gitx"
)

// IGNORED OUTPUTS (RULING-385 B1).
//
// A plan names the files it will produce, and some of them are generated run
// outputs -- runs/mhbase/names/points.npz -- that the repository ignores. The
// candidate capture honours ignore rules, so such a path can never be part of
// a candidate, and asking which evidence class governs it as a CHANGE produced
// a false gap: two face-builder runs stopped on "no evidence class governs
// planned artifact(s): runs/...".
//
// The repair is a classification, never a permission. A planned path that the
// pinned world's own .gitignore files positively ignore, that has no entry in
// the pinned tree, and that is an output-shaped artifact (not source, not a
// test, not a document, not a hidden configuration file) leaves the
// artifact-governance questions. It authorizes nothing: no write, no create,
// no admission. If a candidate nevertheless contains it -- force-added,
// committed -- the candidate is refused, because nothing governed it.

// ignoredOutputEligible is condition D: only an output-shaped artifact can be
// an ignored output. Source and test files are the change itself, documents
// carry their own governance, and a hidden file (.env, .npmrc) is
// configuration, which ignored or not is never treated as generated output.
func ignoredOutputEligible(file string) bool {
	c := path.Clean(strings.TrimSpace(file))
	return classifyArtifact(c) == classUnsupported && !strings.HasPrefix(path.Base(c), ".")
}

// ignoredOutputFacts asks the pinned world about every eligible planned path.
// The facts are returned whole, ignored or not, as the inventory; the second
// result is the ignored subset. An error establishes nothing: every path keeps
// its ordinary governance.
func ignoredOutputFacts(ctx context.Context, repo gitx.Repo, world string, planned []string) ([]gitx.IgnoreFact, []string, error) {
	if strings.TrimSpace(world) == "" || strings.TrimSpace(repo.Root) == "" {
		return nil, nil, nil
	}
	seen := map[string]bool{}
	var ask []string
	for _, f := range planned {
		c := cleanPlannedPath(f)
		if seen[c] || !ignoredOutputEligible(c) {
			continue
		}
		seen[c] = true
		ask = append(ask, c)
	}
	if len(ask) == 0 {
		return nil, nil, nil
	}
	sort.Strings(ask)
	facts, err := repo.IgnoredAt(ctx, world, ask)
	if err != nil {
		return nil, nil, err
	}
	var ignored []string
	for _, f := range facts {
		if f.Ignored {
			ignored = append(ignored, f.Path)
		}
	}
	return facts, ignored, nil
}

// ignoredOutputs classifies the plan's paths at the task's governed base and
// states the inventory in the session, so the audit trail says which planned
// paths left the artifact questions and by which rule.
func (e *Engine) ignoredOutputs(ctx context.Context, taskID string, planned []string) []string {
	world := strings.TrimSpace(e.governedBase(taskID))
	facts, ignored, err := ignoredOutputFacts(ctx, e.Repo, world, planned)
	if err != nil {
		e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
			"ignored-output classification unavailable; every planned path keeps its ordinary governance: "+err.Error(),
			map[string]any{"ignored_outputs_error": err.Error(), "world": world}))
		return nil
	}
	if len(facts) == 0 {
		return nil
	}
	lines := make([]string, 0, len(facts))
	for _, f := range facts {
		if f.Ignored {
			lines = append(lines, fmt.Sprintf("%s: ignored output, never part of the candidate (%s:%d %s)", f.Path, f.Source, f.Line, f.Pattern))
		} else {
			lines = append(lines, f.Path+": governed as planned ("+f.Reason+")")
		}
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.Status,
		fmt.Sprintf("ignored outputs at %s: %d of %d eligible planned path(s); they grant nothing\n  %s",
			short12(world), len(ignored), len(facts), strings.Join(lines, "\n  ")),
		map[string]any{"ignored_outputs": facts, "world": world}))
	return ignored
}

// inspectIgnoredOutputs refuses a candidate that contains a path the operative
// plan's world classified as an ignored output. Planning took it out of every
// artifact question on the premise that no candidate could hold it; a
// candidate that does was never governed.
func inspectIgnoredOutputs(paths, ignored []string) error {
	if len(ignored) == 0 {
		return nil
	}
	is := map[string]bool{}
	for _, f := range ignored {
		is[f] = true
	}
	var found []string
	for _, p := range paths {
		// The path itself, or anything beneath a planned output that is a
		// directory (review round 1, note 9).
		for q := p; q != "." && q != "/"; q = path.Dir(q) {
			if is[q] {
				found = append(found, p)
				break
			}
		}
	}
	if len(found) == 0 {
		return nil
	}
	sort.Strings(found)
	return fmt.Errorf("ignored output refuted: the candidate contains %s, which the pinned world's ignore rules classified as generated output; planning governed it as never part of the candidate, so its presence was governed by nothing", strings.Join(found, ", "))
}
