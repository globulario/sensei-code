package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ignoreWorld commits a repository whose ignore rules exercise every B1
// witness, then dirties the working tree's rules so a reader that consulted
// them would answer differently.
func ignoreWorld(t *testing.T) (Repo, string) {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q")
	mustGit(t, dir, "config", "user.email", "t@t")
	mustGit(t, dir, "config", "user.name", "t")
	write(t, dir, ".gitignore", "runs/\n*.log\n!keep.log\nforced.bin\n")
	write(t, dir, "runs/.gitignore", "!wanted.txt\n")
	write(t, dir, "sub/.gitignore", "gen/\n")
	write(t, dir, "src/main.py", "print(1)\n")
	write(t, dir, "real/data.txt", "x\n")
	mustGit(t, dir, "add", ".")
	write(t, dir, "forced.bin", "tracked although ignored\n")
	mustGit(t, dir, "add", "-f", "forced.bin")
	if err := os.Symlink("real", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", "link")
	mustGit(t, dir, "commit", "-q", "-m", "w")
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	// After W: rules the pinned world does not hold.
	write(t, dir, ".gitignore", "*\n")
	write(t, dir, ".git/info/exclude", "src/\nnew.out\n")
	return Repo{Root: dir}, strings.TrimSpace(string(out))
}

func TestIgnoredAtReadsOnlyThePinnedWorldsRules(t *testing.T) {
	r, w := ignoreWorld(t)
	paths := []string{
		"runs/mh/names/a.npz", // W1: absent, ignored by runs/
		"runs/wanted.txt",     // W5: a negation inside an ignored directory cannot re-include
		"build.log",           // ignored by *.log
		"keep.log",            // W5: negation re-includes
		"forced.bin",          // W2/W7: tracked although a pattern matches
		"src/new.py",          // W3: untracked, unignored at W (ignored only by the dirty rules)
		"new.out",             // W6: only info/exclude, written after W, ignores it
		"sub/gen/x.bin",       // nested .gitignore
		"link/out.bin",        // W9: reached through a tracked symlink
	}
	facts, err := r.IgnoredAt(context.Background(), w, paths)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"runs/mh/names/a.npz": true, "runs/wanted.txt": true, "build.log": true,
		"keep.log": false, "forced.bin": false, "src/new.py": false, "new.out": false,
		"sub/gen/x.bin": true, "link/out.bin": false,
	}
	for _, f := range facts {
		if f.Ignored != want[f.Path] {
			t.Errorf("%s: ignored=%v (%+v), want %v", f.Path, f.Ignored, f, want[f.Path])
		}
		if f.Ignored && (f.Source == "" || f.Pattern == "" || f.Line == 0) {
			t.Errorf("%s: a positive fact must name its rule: %+v", f.Path, f)
		}
		if !f.Ignored && f.Reason == "" {
			t.Errorf("%s: a negative fact must say why: %+v", f.Path, f)
		}
	}
	if len(facts) != len(paths) {
		t.Fatalf("%d facts for %d paths", len(facts), len(paths))
	}
}

// W4: anything that is not a clean answer is an error, never a positive fact.
func TestIgnoredAtFailsClosed(t *testing.T) {
	r, w := ignoreWorld(t)
	for name, tc := range map[string]struct{ rev, path string }{
		"abbreviated revision": {w[:12], "runs/a.npz"},
		"symbolic revision":    {"HEAD", "runs/a.npz"},
		"traversal":            {w, "../outside/runs/a.npz"},
		"absolute path":        {w, "/etc/runs/a.npz"},
		"unclean path":         {w, "runs/../runs/a.npz"},
		"unknown object":       {strings.Repeat("ab", 20), "runs/a.npz"},
	} {
		if facts, err := r.IgnoredAt(context.Background(), tc.rev, []string{tc.path}); err == nil {
			t.Errorf("%s: want an error, got %+v", name, facts)
		}
	}
}
