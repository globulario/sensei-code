package workflow

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/globulario/sensei-code/internal/gitx"
	"github.com/globulario/sensei-code/internal/pyparse"
)

// pythonParser is the owner-approved interpreter (pyparse.Runtime), behind an
// interface so the predicates can be tested without one.
type pythonParser interface {
	Syntax(ctx context.Context, src []byte) (pyparse.SyntaxResult, pyparse.Identity, error)
	Pyproject(ctx context.Context, src []byte) (pyparse.Project, pyparse.Identity, error)
}

// entryKind reports what the tree of world holds at exactly file: "blob",
// "tree", "symlink", "gitlink", or "" when it positively holds nothing.
type entryKind func(ctx context.Context, world, file string) (string, error)

// gitEntryKindAt reads entry kinds through trusted git (gitx.EntryKindAt).
func gitEntryKindAt(root string) entryKind {
	repo := gitx.Repo{Root: root}
	return func(ctx context.Context, world, file string) (string, error) {
		return repo.EntryKindAt(ctx, world, file)
	}
}

// pythonWorld is everything the Python predicates read, all of it at ONE
// pinned world. Nothing here reads the working tree or runs project code.
type pythonWorld struct {
	World  string
	Read   worldReader
	Kind   entryKind
	Names  entryNames
	Parser pythonParser
}

// entryNames lists the bare names a directory of world holds ("." is the
// root): every kind of entry. A directory that is not one is an error.
type entryNames func(ctx context.Context, world, dir string) ([]string, error)

// gitNamesAt lists directory entries through trusted git (gitx.NamesAt).
func gitNamesAt(root string) entryNames {
	repo := gitx.Repo{Root: root}
	return func(ctx context.Context, world, dir string) ([]string, error) {
		return repo.NamesAt(ctx, world, dir)
	}
}

// pythonLayout is the source-root contract a pinned world declares
// (RULING-386 R1).
type pythonLayout struct {
	Roots          []string `json:"roots"`
	Defaulted      bool     `json:"defaulted,omitempty"`
	RequiresPython string   `json:"requires_python,omitempty"`
	// Config is the file the roots were read from, or empty when none exists
	// and the repository root is the defined default.
	Config string `json:"config,omitempty"`
}

// pythonLayoutFiles declare roots or import paths this resolver does not
// read. A world holding one has a layout it cannot establish, and that grants
// nothing (RULING-386 R1: unsupported configuration).
var pythonLayoutFiles = []string{"setup.py", "setup.cfg", "pytest.ini", "tox.ini"}

// layout establishes the world's source roots from its pinned pyproject.toml.
func (pw pythonWorld) layout(ctx context.Context) (pythonLayout, error) {
	if pw.Read == nil || pw.Kind == nil || pw.Names == nil || pw.Parser == nil || strings.TrimSpace(pw.World) == "" {
		return pythonLayout{}, errors.New("the Python world is not established")
	}
	for _, f := range pythonLayoutFiles {
		k, err := pw.Kind(ctx, pw.World, f)
		if err != nil {
			return pythonLayout{}, fmt.Errorf("whether %s exists at the pinned world could not be established: %v", f, err)
		}
		if k != "" {
			return pythonLayout{}, fmt.Errorf("the pinned world holds %s, which can declare a Python layout this resolver does not read", f)
		}
	}
	k, err := pw.Kind(ctx, pw.World, "pyproject.toml")
	if err != nil {
		return pythonLayout{}, fmt.Errorf("whether pyproject.toml exists at the pinned world could not be established: %v", err)
	}
	if k == "" {
		// No configuration declares any layout: the repository root is the
		// default only for a pyproject.toml that declares none (R1).
		return pythonLayout{}, errors.New("the pinned world holds no pyproject.toml, so no Python layout is declared")
	}
	if k != "blob" {
		return pythonLayout{}, fmt.Errorf("pyproject.toml is a %s at the pinned world, not a file", k)
	}
	src, err := pw.Read(ctx, pw.World, "pyproject.toml")
	if err != nil {
		return pythonLayout{}, fmt.Errorf("pyproject.toml could not be read at the pinned world: %v", err)
	}
	proj, id, err := pw.Parser.Pyproject(ctx, src)
	if err != nil {
		return pythonLayout{}, err
	}
	if proj.RequiresPython != "" {
		ok, err := pyparse.Satisfies(id.Version, proj.RequiresPython)
		if err != nil {
			return pythonLayout{}, fmt.Errorf("pyproject.toml requires-python %q: %v", proj.RequiresPython, err)
		}
		if !ok {
			return pythonLayout{}, fmt.Errorf("the approved interpreter %s does not satisfy the pinned world's requires-python %q", id.GrammarTarget, proj.RequiresPython)
		}
	}
	for _, r := range proj.Roots {
		if r == "." {
			continue
		}
		if err := pw.requireDirectory(ctx, r); err != nil {
			return pythonLayout{}, fmt.Errorf("source root %s: %v", r, err)
		}
	}
	return pythonLayout{Roots: proj.Roots, Defaulted: proj.Defaulted, RequiresPython: proj.RequiresPython, Config: "pyproject.toml"}, nil
}

// requireDirectory establishes that dir and every ancestor of it are plain
// directories at the pinned world: no symlink, submodule or file on the way.
func (pw pythonWorld) requireDirectory(ctx context.Context, dir string) error {
	var chain []string
	for d := dir; d != "." && d != "/"; d = path.Dir(d) {
		chain = append([]string{d}, chain...)
	}
	for _, d := range chain {
		k, err := pw.Kind(ctx, pw.World, d)
		if err != nil {
			return fmt.Errorf("%s could not be read at the pinned world: %v", d, err)
		}
		if k != "tree" {
			return fmt.Errorf("%s is %s at the pinned world, not a directory", d, orNone(k, "absent"))
		}
	}
	return nil
}

// pyModule is a production file's one module identity at the pinned world.
type pyModule struct {
	Name string `json:"name"`
	Root string `json:"root"`
	File string `json:"file"`
}

var (
	errPythonModuleUnresolved = errors.New("UNRESOLVED: no module identity at the pinned world")
	errPythonModuleAmbiguous  = errors.New("AMBIGUOUS: more than one module identity at the pinned world")
)

// moduleOf resolves file to its unique module identity under the layout
// (RULING-386 R2): inside a root, every segment an identifier, every package
// directory on the way a regular package (a directory holding an
// __init__.py file) at the pinned world. Zero identities is UNRESOLVED, more
// than one is AMBIGUOUS; neither binds anything.
func (pw pythonWorld) moduleOf(ctx context.Context, l pythonLayout, file string) (pyModule, error) {
	if file != path.Clean(file) || !strings.HasSuffix(file, ".py") || strings.HasPrefix(file, "/") || strings.HasPrefix(file, "../") {
		return pyModule{}, fmt.Errorf("%w: %s is not a canonical Python file path", errPythonModuleUnresolved, file)
	}
	k, err := pw.Kind(ctx, pw.World, file)
	if err != nil {
		return pyModule{}, fmt.Errorf("%s could not be read at the pinned world: %v", file, err)
	}
	if k != "blob" {
		return pyModule{}, fmt.Errorf("%w: %s is %s at the pinned world, not a file", errPythonModuleUnresolved, file, orNone(k, "absent"))
	}
	var found []pyModule
	var why []string
	for _, root := range l.Roots {
		rel := file
		if root != "." {
			r, ok := strings.CutPrefix(file, root+"/")
			if !ok {
				continue
			}
			rel = r
		}
		segs := strings.Split(strings.TrimSuffix(rel, ".py"), "/")
		pkgDirs := len(segs) - 1
		if segs[len(segs)-1] == "__init__" {
			segs = segs[:len(segs)-1]
			if len(segs) == 0 {
				why = append(why, root+": the root's own __init__.py names no module")
				continue
			}
		}
		bad := ""
		for _, s := range segs {
			if !isPyIdentifier(s) {
				bad = s
				break
			}
		}
		if bad != "" {
			why = append(why, fmt.Sprintf("%s: %q is not a Python identifier", root, bad))
			continue
		}
		ok := true
		for i := 0; i < pkgDirs && ok; i++ {
			dir := path.Join(root, path.Join(strings.Split(rel, "/")[:i+1]...))
			if err := pw.requireDirectory(ctx, dir); err != nil {
				why = append(why, root+": "+err.Error())
				ok = false
				break
			}
			ik, err := pw.Kind(ctx, pw.World, dir+"/__init__.py")
			switch {
			case err != nil:
				return pyModule{}, fmt.Errorf("%s/__init__.py could not be read at the pinned world: %v", dir, err)
			case ik != "blob":
				why = append(why, fmt.Sprintf("%s: %s is not a regular package at the pinned world (no __init__.py file); namespace packages are not resolved", root, dir))
				ok = false
			}
		}
		if ok {
			found = append(found, pyModule{Name: strings.Join(segs, "."), Root: root, File: file})
		}
	}
	switch len(found) {
	case 0:
		return pyModule{}, fmt.Errorf("%w: %s under roots %v (%s)", errPythonModuleUnresolved, file, l.Roots, strings.Join(why, "; "))
	case 1:
		// One identity for the FILE is not yet one file for the NAME: the
		// import system takes the top-level package from the first root on
		// sys.path holding anything of that name, so another root holding
		// one competes, whatever its kind (R2: no competing identity).
		m := found[0]
		// Nor is it yet the file the name loads: beside <name>.py, a
		// package directory <name>/ or an extension module <name>.<tag>.so
		// is found first, so any other <name> or <name>.* entry in the same
		// directory competes (review round 2). A package's __init__.py wins
		// over a sibling module, so it has no such competitor.
		if base := path.Base(m.File); base != "__init__.py" {
			stem := strings.TrimSuffix(base, ".py")
			names, err := pw.Names(ctx, pw.World, path.Dir(m.File))
			if err != nil {
				return pyModule{}, fmt.Errorf("%s could not be listed at the pinned world: %v", path.Dir(m.File), err)
			}
			for _, n := range names {
				if n != base && (n == stem || strings.HasPrefix(n, stem+".")) {
					return pyModule{}, fmt.Errorf("%w: %s is %s, and %s beside it competes for the name", errPythonModuleAmbiguous, file, m.Name, path.Join(path.Dir(m.File), n))
				}
			}
		}
		top, _, _ := strings.Cut(m.Name, ".")
		for _, root := range l.Roots {
			if root == m.Root {
				continue
			}
			names, err := pw.Names(ctx, pw.World, root)
			if err != nil {
				return pyModule{}, fmt.Errorf("source root %s could not be listed at the pinned world: %v", root, err)
			}
			for _, n := range names {
				if n == top || strings.HasPrefix(n, top+".") {
					return pyModule{}, fmt.Errorf("%w: %s is %s under root %s, and root %s also holds %s, which competes for the name", errPythonModuleAmbiguous, file, m.Name, m.Root, root, path.Join(root, n))
				}
			}
		}
		return m, nil
	}
	names := make([]string, 0, len(found))
	for _, m := range found {
		names = append(names, m.Name+" (root "+m.Root+")")
	}
	return pyModule{}, fmt.Errorf("%w: %s is %s", errPythonModuleAmbiguous, file, strings.Join(names, " and "))
}

// pythonKeywords cannot name a module.
var pythonKeywords = map[string]bool{
	"False": true, "None": true, "True": true, "and": true, "as": true, "assert": true, "async": true,
	"await": true, "break": true, "class": true, "continue": true, "def": true, "del": true, "elif": true,
	"else": true, "except": true, "finally": true, "for": true, "from": true, "global": true, "if": true,
	"import": true, "in": true, "is": true, "lambda": true, "nonlocal": true, "not": true, "or": true,
	"pass": true, "raise": true, "return": true, "try": true, "while": true, "with": true, "yield": true,
}

// isPyIdentifier admits ASCII identifiers that are not keywords. A non-ASCII
// module name is not resolved: its normalization is not checked here.
func isPyIdentifier(s string) bool {
	if s == "" || pythonKeywords[s] || s[0] >= '0' && s[0] <= '9' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// bindsModule reports whether F's imports positively import module m
// (RULING-386 R3), and the form that does. Relative imports are resolved
// from F's own package position, which must itself resolve; an import that
// cannot be resolved binds nothing.
func (pw pythonWorld) bindsModule(ctx context.Context, l pythonLayout, f string, imps []pyImport, m pyModule) (string, bool, error) {
	var fPackage string
	var fResolved, fTried bool
	for _, imp := range sortedImports(imps) {
		mod := imp.Module
		if imp.Level > 0 {
			if !fTried {
				fTried = true
				if fm, err := pw.moduleOf(ctx, l, f); err == nil && fm.Root == m.Root {
					fResolved = true
					fPackage = fm.Name
					if path.Base(f) != "__init__.py" {
						fPackage = parentModule(fm.Name)
					}
				}
			}
			if !fResolved {
				continue
			}
			base := fPackage
			for i := 1; i < imp.Level && base != ""; i++ {
				base = parentModule(base)
			}
			if base == "" {
				continue
			}
			if mod != "" {
				mod = base + "." + mod
			} else {
				mod = base
			}
		}
		switch {
		case !imp.From && mod == m.Name:
			return "import " + imp.Module, true, nil
		case imp.From && mod == m.Name:
			return "from " + strings.Repeat(".", imp.Level) + imp.Module + " import " + imp.Name, true, nil
		case imp.From && imp.Name != "*" && mod+"."+imp.Name == m.Name:
			// `from P import n` is the submodule n only if P binds no n of
			// its own -- by assignment, def, import, `import *`, a module
			// __getattr__ or anything dynamic. That is decidable without
			// trusting any analysis only when P's __init__.py is empty:
			// whitespace alone (R3: a W-confirmed submodule, not a possible
			// attribute).
			empty, err := pw.packageInitEmpty(ctx, m)
			if err != nil {
				return "", false, err
			}
			if empty {
				return "from " + strings.Repeat(".", imp.Level) + imp.Module + " import " + imp.Name, true, nil
			}
		}
	}
	return "", false, nil
}

// packageInitEmpty reports whether the __init__.py of m's parent package is
// empty at the pinned world: no byte but ASCII whitespace. Comments are not
// admitted -- a coding declaration can change how the rest decodes.
func (pw pythonWorld) packageInitEmpty(ctx context.Context, m pyModule) (bool, error) {
	dir := path.Dir(m.File)
	if path.Base(m.File) == "__init__.py" {
		dir = path.Dir(dir)
	}
	src, err := pw.Read(ctx, pw.World, path.Join(dir, "__init__.py"))
	if err != nil {
		return false, fmt.Errorf("%s/__init__.py could not be read at the pinned world: %v", dir, err)
	}
	return strings.Trim(string(src), " \t\n\r\f") == "", nil
}

func parentModule(m string) string {
	if i := strings.LastIndex(m, "."); i >= 0 {
		return m[:i]
	}
	return ""
}

// sortedImports orders imports by key so a binding's recorded form does not
// depend on source order.
func sortedImports(imps []pyImport) []pyImport {
	out := append([]pyImport(nil), imps...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].key() < out[j].key() })
	return out
}

// pythonImportFacts reads a source's import set and requires the scanner and
// the approved parser to agree on it (RULING-386 §18). ok == false with a nil
// error is a definite refusal (the source does not parse, or the two readers
// disagree); an error is no answer.
func pythonImportFacts(ctx context.Context, parser pythonParser, src []byte) (imps []pyImport, set map[string]bool, id pyparse.Identity, refusal string, err error) {
	res, id, err := parser.Syntax(ctx, src)
	if err != nil {
		return nil, nil, pyparse.Identity{}, "", err
	}
	if !res.OK {
		return nil, nil, id, "it does not parse under " + id.GrammarTarget + ": " + res.Diagnostic, nil
	}
	imps, err = pythonImports(src)
	if err != nil {
		return nil, nil, id, "its imports could not be read: " + err.Error(), nil
	}
	set = map[string]bool{}
	for _, i := range imps {
		set[i.key()] = true
	}
	scanned := sortedKeys(set)
	parsed := append([]string(nil), res.Imports...)
	sort.Strings(parsed)
	if strings.Join(scanned, "\n") != strings.Join(parsed, "\n") {
		return nil, nil, id, fmt.Sprintf("the import scanner (%v) and the parser (%v) disagree about its imports", scanned, parsed), nil
	}
	return imps, set, id, "", nil
}
