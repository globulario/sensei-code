package gitx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// IgnoreFact is what the pinned world's own ignore rules say about one path.
//
// Ignored is true only on a POSITIVE fact: the path has no entry in the tree
// of the pinned revision, no ancestor of it is anything but a directory there,
// and the pattern that decides it is a non-negated pattern in a .gitignore file
// that the pinned tree itself holds. Every other outcome is Ignored == false,
// with Reason saying which condition did not hold. A false fact is not a claim
// that the path is wanted; it is the absence of a proof that it is not.
type IgnoreFact struct {
	Path    string `json:"path"`
	Ignored bool   `json:"ignored"`
	// Source, Line and Pattern name the deciding rule when one was reported:
	// the .gitignore path in the pinned tree, its line, and the pattern text.
	Source  string `json:"source,omitempty"`
	Line    int    `json:"line,omitempty"`
	Pattern string `json:"pattern,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// IgnoredAt decides, for each path, whether the ignore rules recorded in the
// tree of rev positively ignore it.
//
// THE RULES ARE THE PINNED WORLD'S AND NOTHING ELSE'S. The .gitignore blobs of
// rev are written into a fresh, private repository created for this one
// question (no template, so no info/exclude), and git's own matcher is asked
// there. The canonical working tree, the repository's info/exclude and the
// owner's configuration are never read as rules: a candidate that edits a
// .gitignore, or an owner whose global excludes differ, cannot change what rev
// says.
//
// The owner's excludes file still reaches the matcher, because every process
// this package runs carries the trusted profile's excludes snapshot. It cannot
// decide a positive answer: per-directory .gitignore patterns take precedence
// over both core.excludesFile and info/exclude, check-ignore -v reports the
// DECIDING pattern and its source, and a path is ignored here only when that
// source is a .gitignore taken from rev. A path only the owner's excludes match
// is reported as not ignored, which is the fail-closed direction.
//
// An error means nothing was established for any path; callers treat every
// path as not ignored.
func (r Repo) IgnoredAt(ctx context.Context, rev string, paths []string) ([]IgnoreFact, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	for _, p := range paths {
		if strings.ContainsAny(p, "\x00") {
			return nil, fmt.Errorf("%q is not an exact repository path", p)
		}
		if err := r.checkObjectRead(ctx, rev, p); err != nil {
			return nil, err
		}
	}
	listing, err := r.readObject(ctx, "ls-tree", "-r", "-t", "-z", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	kinds, ignoreFiles, err := treeKinds(listing)
	if err != nil {
		return nil, err
	}
	facts := make([]IgnoreFact, len(paths))
	var ask []string
	askAt := map[string]int{}
	for i, p := range paths {
		facts[i] = IgnoreFact{Path: p}
		if k, ok := kinds[p]; ok {
			facts[i].Reason = "tracked at the pinned world (" + k + ")"
			continue
		}
		if a, k, ok := nonDirectoryAncestor(kinds, p); ok {
			facts[i].Reason = fmt.Sprintf("ancestor %s is a %s at the pinned world, not a directory", a, k)
			continue
		}
		// check-ignore reads its paths as pathspecs, and a leading ':' is
		// pathspec magic (`:(top)`, `:/`, `:(glob)`) it would interpret
		// rather than match: such a path is never asked, so never ignored.
		if strings.HasPrefix(p, ":") {
			facts[i].Reason = "a leading ':' is pathspec magic to git check-ignore; the path is not asked"
			continue
		}
		if _, dup := askAt[p]; !dup {
			askAt[p] = len(ask)
			ask = append(ask, p)
		}
	}
	if len(ask) == 0 {
		return facts, nil
	}
	decided, err := r.checkIgnoreAt(ctx, rev, ignoreFiles, ask)
	if err != nil {
		return nil, err
	}
	for i := range facts {
		if facts[i].Reason != "" {
			continue
		}
		d, ok := decided[facts[i].Path]
		switch {
		case !ok || d.Pattern == "":
			facts[i].Reason = "no ignore rule of the pinned world matches it"
		case !ignoreFiles[d.Source]:
			facts[i].Source, facts[i].Line, facts[i].Pattern = d.Source, d.Line, d.Pattern
			facts[i].Reason = "decided by a rule outside the pinned tree's .gitignore files"
		case strings.HasPrefix(d.Pattern, "!"):
			facts[i].Source, facts[i].Line, facts[i].Pattern = d.Source, d.Line, d.Pattern
			facts[i].Reason = "a negation pattern of the pinned world re-includes it"
		default:
			facts[i].Source, facts[i].Line, facts[i].Pattern = d.Source, d.Line, d.Pattern
			facts[i].Ignored = true
		}
	}
	return facts, nil
}

// treeKinds reads an `ls-tree -r -t -z` listing into path -> kind (tree, blob,
// symlink, gitlink) and the set of regular .gitignore blobs. A symlinked
// .gitignore is not a rule file: git does not follow one in the working tree.
func treeKinds(listing []byte) (map[string]string, map[string]bool, error) {
	kinds := map[string]string{}
	ignores := map[string]bool{}
	for _, rec := range splitZ(string(listing)) {
		meta, p, ok := strings.Cut(rec, "\t")
		f := strings.Fields(meta)
		if !ok || len(f) != 3 || p == "" {
			return nil, nil, fmt.Errorf("unreadable tree record %q", rec)
		}
		kind := f[1]
		switch {
		case f[0] == "120000":
			kind = "symlink"
		case f[0] == "160000":
			kind = "gitlink"
		}
		kinds[p] = kind
		if kind == "blob" && path.Base(p) == ".gitignore" {
			ignores[p] = true
		}
	}
	return kinds, ignores, nil
}

// nonDirectoryAncestor reports the first proper ancestor of p that the tree
// holds as something other than a directory. Such a path would be reached
// through a symlink or a submodule, or could not exist at all.
func nonDirectoryAncestor(kinds map[string]string, p string) (string, string, bool) {
	for d := path.Dir(p); d != "." && d != "/"; d = path.Dir(d) {
		if k, ok := kinds[d]; ok && k != "tree" {
			return d, k, true
		}
	}
	return "", "", false
}

// decision is one check-ignore -v record.
type decision struct {
	Source  string
	Line    int
	Pattern string
}

// checkIgnoreAt materializes the .gitignore blobs of rev in a private
// repository and asks check-ignore about paths there.
func (r Repo) checkIgnoreAt(ctx context.Context, rev string, ignoreFiles map[string]bool, paths []string) (map[string]decision, error) {
	dir, err := os.MkdirTemp("", "sensei-code-ignore-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	// The private repository is laid out by hand rather than by `git init`, so
	// that every git process this package starts is still one gitCommand
	// builds (TestEveryGitInvocationUsesTheTrustedProfile). It has the four
	// things git needs to recognize a repository and nothing else: no
	// info/exclude, no hooks, no attributes, a configuration with no keys
	// beyond the format.
	gitDir := filepath.Join(dir, ".git")
	for _, d := range []string{gitDir, filepath.Join(gitDir, "objects"), filepath.Join(gitDir, "refs")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			return nil, err
		}
	}
	for name, body := range map[string]string{
		"HEAD":   "ref: refs/heads/main\n",
		"config": "[core]\n\trepositoryformatversion = 0\n\tbare = false\n",
	} {
		if err := os.WriteFile(filepath.Join(gitDir, name), []byte(body), 0o600); err != nil {
			return nil, err
		}
	}
	names := make([]string, 0, len(ignoreFiles))
	for f := range ignoreFiles {
		names = append(names, f)
	}
	sort.Strings(names)
	for _, f := range names {
		body, err := r.ShowAt(ctx, rev, f)
		if err != nil {
			return nil, err
		}
		dst := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dst, body, 0o600); err != nil {
			return nil, err
		}
	}
	cmd, err := Repo{Root: dir}.gitCommand(ctx, dir, nil, true, "check-ignore", "--no-index", "-v", "-n", "-z", "--stdin")
	if err != nil {
		return nil, err
	}
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\x00") + "\x00")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		// Exit 1 is "no path is ignored", an answer; anything else is not.
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 1 {
			return nil, fmt.Errorf("git check-ignore: %w: %s", err, strings.TrimSpace(stderr.String()))
		}
	}
	fields := strings.Split(stdout.String(), "\x00")
	if n := len(fields); n > 0 && fields[n-1] == "" {
		fields = fields[:n-1]
	}
	if len(fields)%4 != 0 || len(fields)/4 != len(paths) {
		return nil, fmt.Errorf("git check-ignore: %d fields for %d paths", len(fields), len(paths))
	}
	out := make(map[string]decision, len(paths))
	for i := 0; i < len(fields); i += 4 {
		src, line, pat, at := fields[i], fields[i+1], fields[i+2], fields[i+3]
		if at != paths[i/4] {
			return nil, fmt.Errorf("git check-ignore answered for %q where %q was asked", at, paths[i/4])
		}
		d := decision{Source: src, Pattern: pat}
		if line != "" {
			n, err := strconv.Atoi(line)
			if err != nil {
				return nil, fmt.Errorf("git check-ignore: unreadable line number %q", line)
			}
			d.Line = n
		}
		out[at] = d
	}
	return out, nil
}
