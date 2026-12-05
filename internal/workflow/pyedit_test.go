package workflow

import (
	"context"
	"os/exec"
	"sort"
	"strings"
	"testing"

	"github.com/globulario/sensei-code/internal/pyparse"
)

// PYTHON EXISTING-TEST EDIT GRANT (RULING-385 B2, RULING-386 R1-R3, §21).
//
// The world is an in-memory tree; the parser is the host's python3, measured
// and approved for the test (a skip without one: the predicate never grants
// without a parser, which TestNoApprovedParserGrantsNothing proves without
// one).

// memWorld is a pinned tree: files by path, directories implied by them.
type memWorld map[string]string

func (w memWorld) read(_ context.Context, _, f string) ([]byte, error) {
	if b, ok := w[f]; ok {
		return []byte(b), nil
	}
	return nil, errNotAtWorld
}

func (w memWorld) kind(_ context.Context, _, f string) (string, error) {
	if _, ok := w[f]; ok {
		if strings.HasPrefix(w[f], "SYMLINK:") {
			return "symlink", nil
		}
		return "blob", nil
	}
	for p := range w {
		if strings.HasPrefix(p, f+"/") {
			return "tree", nil
		}
	}
	return "", nil
}

// names lists dir's direct children; a directory the tree does not hold is
// an error, as gitx.NamesAt makes it.
func (w memWorld) names(_ context.Context, _, dir string) ([]string, error) {
	prefix := dir + "/"
	if dir == "." {
		prefix = ""
	}
	seen := map[string]bool{}
	for p := range w {
		if rest, ok := strings.CutPrefix(p, prefix); ok && rest != "" {
			first, _, _ := strings.Cut(rest, "/")
			seen[first] = true
		}
	}
	if len(seen) == 0 {
		return nil, errNotAtWorld
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

func (w memWorld) python(p pythonParser) pythonWorld {
	return pythonWorld{World: teWorld, Read: w.read, Kind: w.kind, Names: w.names, Parser: p}
}

// approvedTestParser approves the host's python3 as measured.
func approvedTestParser(t *testing.T) pyparse.Runtime {
	t.Helper()
	exe, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3 on PATH")
	}
	a, err := pyparse.Measure(context.Background(), exe)
	if err != nil {
		t.Skipf("python3 cannot run the parser program: %v", err)
	}
	return pyparse.Runtime{Approval: a}
}

// fbWorld is the face-builder shape the RULING-386 B2 specimen lives in:
// src layout declared in pyproject.toml, regular packages, a test importing
// the planned module.
func fbWorld() memWorld {
	return memWorld{
		"pyproject.toml": "[project]\nrequires-python = \">=3.10\"\n[tool.setuptools.packages.find]\nwhere = [\"src\"]\n" +
			"[tool.pytest.ini_options]\npythonpath = [\"src\", \"tests\"]\n",
		"src/facebuilder/__init__.py":      "",
		"src/facebuilder/mask/__init__.py": "",
		"src/facebuilder/mask/fit.py":      "def align():\n    return 1\n",
		"src/facebuilder/mask/scaffold.py": "def base_name():\n    return 'x'\n",
		"tests/unit/test_mask.py": "import numpy as np\nimport pytest\n\nfrom facebuilder.mask import scaffold as sc\n" +
			"from facebuilder.mask.fit import align\n\n\ndef test_align():\n    assert align() == 1\n",
	}
}

var fbPlan = []string{"src/facebuilder/mask/fit.py", "tests/unit/test_mask.py"}

func fbAuthored() authoredEvidence {
	return authoredEvidence{World: teWorld, ByFile: map[string][]string{"src/facebuilder/mask/fit.py": {"inv.mask.fit"}}}
}

func TestAPytestEditImportingAGovernedSrcLayoutModuleIsGranted(t *testing.T) {
	p := approvedTestParser(t)
	grants, reasons := pythonTestEditGrants(context.Background(), fbWorld().python(p), fbPlan, fbAuthored())
	if len(grants) != 1 {
		t.Fatalf("want one grant, got %+v (reasons %v)", grants, reasons)
	}
	g := grants[0]
	if g.Path != "tests/unit/test_mask.py" || g.Covering != "src/facebuilder/mask/fit.py" || g.CoveringEvidence != evidenceAuthored ||
		strings.Join(g.CoveringIdentity, ",") != "inv.mask.fit" || g.World != teWorld || g.BaseHash == "" {
		t.Fatalf("grant %+v", g)
	}
	if g.Python == nil || g.Python.Role != rolePythonRegressionTestEdit || g.Python.Module.Name != "facebuilder.mask.fit" ||
		g.Python.Module.Root != "src" || g.Python.ImportForm != "from facebuilder.mask.fit import align" ||
		strings.Join(g.Python.Layout.Roots, ",") != "src,tests" || g.Python.Parser.ProgramSHA256 != pyparse.ProgramSHA256 {
		t.Fatalf("provenance %+v", g.Python)
	}
	if g.Facts.Package != "" || g.Facts.Constraints != nil {
		t.Fatalf("a Python grant carries Go facts: %+v", g.Facts)
	}
	want := []string{"facebuilder.mask.fit:align", "facebuilder.mask:scaffold", "numpy", "pytest"}
	if got := sortedKeys(g.Facts.Imports); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("base import set %v", got)
	}
}

// Every negative control grants nothing and says why.
func TestPythonTestEditGrantNegativeControls(t *testing.T) {
	p := approvedTestParser(t)
	for name, tc := range map[string]struct {
		edit     func(memWorld)
		plan     []string
		authored authoredEvidence
		why      string
	}{
		"unknown module": {edit: func(w memWorld) {
			w["tests/unit/test_mask.py"] = "from facebuilder.mask.scaffold import base_name\n"
		}, why: "imports no governed planned production module"},
		"tracked import mismatch": {edit: func(w memWorld) {
			w["tests/unit/test_mask.py"] = "from facebuilder.mask.fitx import align\nimport facebuilder.mask\n"
		}, why: "imports no governed planned production module"},
		"ambiguous root": {edit: func(w memWorld) {
			w["pyproject.toml"] = "[tool.pytest.ini_options]\npythonpath = [\".\", \"src\"]\n"
			w["src/__init__.py"] = ""
		}, why: "AMBIGUOUS"},
		"malformed pyproject": {edit: func(w memWorld) {
			w["pyproject.toml"] = "[tool.setuptools.packages.find\n"
		}, why: "pyproject.toml is malformed"},
		"unsupported layout file": {edit: func(w memWorld) {
			w["setup.cfg"] = "[options]\npackage_dir = =lib\n"
		}, why: "setup.cfg"},
		"absent imported source": {edit: func(w memWorld) {
			delete(w, "src/facebuilder/mask/fit.py")
		}, why: "UNRESOLVED"},
		"namespace package": {edit: func(w memWorld) {
			delete(w, "src/facebuilder/mask/__init__.py")
		}, why: "namespace packages are not resolved"},
		"symlinked module": {edit: func(w memWorld) {
			w["src/facebuilder/mask/fit.py"] = "SYMLINK:../elsewhere.py"
		}, why: "not a file"},
		"requires-python not satisfied": {edit: func(w memWorld) {
			w["pyproject.toml"] = "[project]\nrequires-python = \"<3.0\"\n[tool.setuptools.packages.find]\nwhere = [\"src\"]\n"
		}, why: "does not satisfy"},
		// Review round 1, finding 1: `from P import n` with P binding n by a
		// form no token search sees. Real CPython imports impl.fit here.
		"from-package star import": {edit: func(w memWorld) {
			w["src/facebuilder/mask/__init__.py"] = "from .impl import *\n"
			w["src/facebuilder/mask/impl.py"] = "def fit():\n    return 2\n"
			w["tests/unit/test_mask.py"] = "from facebuilder.mask import fit\n"
		}, why: "imports no governed planned production module"},
		"from-package module __getattr__": {edit: func(w memWorld) {
			w["src/facebuilder/mask/__init__.py"] = "def __getattr__(n):\n    return 3\n"
			w["tests/unit/test_mask.py"] = "from facebuilder.mask import fit\n"
		}, why: "imports no governed planned production module"},
		"from-package comment only": {edit: func(w memWorld) {
			w["src/facebuilder/mask/__init__.py"] = "# -*- coding: utf-7 -*-\n# +AAo-fit = 1\n"
			w["tests/unit/test_mask.py"] = "from facebuilder.mask import fit\n"
		}, why: "imports no governed planned production module"},
		// Review round 1, finding 2: another root holds a competing top-level
		// package of the same name.
		"competing root for the name": {edit: func(w memWorld) {
			w["tests/facebuilder/__init__.py"] = ""
			w["tests/facebuilder/mask/__init__.py"] = ""
			w["tests/facebuilder/mask/fit.py"] = "def align():\n    return 9\n"
		}, why: "competes for the name"},
		"competing module file in another root": {edit: func(w memWorld) {
			w["tests/facebuilder.py"] = "align = None\n"
		}, why: "competes for the name"},
		// Review round 2: in the same directory, a package or an extension
		// module of the same name is what `import ...fit` loads.
		"package beside the module": {edit: func(w memWorld) {
			w["src/facebuilder/mask/fit/__init__.py"] = ""
		}, why: "competes for the name"},
		"extension module beside the module": {edit: func(w memWorld) {
			w["src/facebuilder/mask/fit.cpython-312-x86_64-linux-gnu.so"] = "\x7fELF"
		}, why: "competes for the name"},
		// Review round 1, finding 4.
		"no pyproject.toml": {edit: func(w memWorld) {
			delete(w, "pyproject.toml")
		}, why: "no pyproject.toml"},
		"layout declared by poetry": {edit: func(w memWorld) {
			w["pyproject.toml"] = "[tool.poetry]\npackages = [{include = \"facebuilder\", from = \"src\"}]\n"
		}, why: "tool.poetry"},
		"test does not parse at the world": {edit: func(w memWorld) {
			w["tests/unit/test_mask.py"] = "from facebuilder.mask.fit import align\ndef f(:\n"
		}, why: "does not parse"},
		"a create is not an edit": {edit: func(w memWorld) {
			delete(w, "tests/unit/test_mask.py")
		}, why: "absent at the pinned world"},
		"from-package form shadowed by the package": {edit: func(w memWorld) {
			w["tests/unit/test_mask.py"] = "from facebuilder.mask import fit\n"
			w["src/facebuilder/mask/__init__.py"] = "fit = None\n"
		}, why: "imports no governed planned production module"},
		"runtime sys.path root is not a root": {edit: func(w memWorld) {
			w["tools/labs/mhfit/rules.py"] = "X = 1\n"
			w["tests/labs/test_rules.py"] = "import sys\nsys.path.insert(0, 'tools/labs/mhfit')\nimport rules\n"
		}, plan: []string{"tools/labs/mhfit/rules.py", "tests/labs/test_rules.py"},
			authored: authoredEvidence{World: teWorld, ByFile: map[string][]string{"tools/labs/mhfit/rules.py": {"inv.rules"}}},
			why:      "UNRESOLVED"},
		"governance only by an examined neighbour": {authored: authoredEvidence{World: teWorld},
			why: "no planned production Python file is governed"},
		"authored evidence from another world": {authored: authoredEvidence{World: "other", ByFile: fbAuthored().ByFile},
			why: "no planned production Python file is governed"},
	} {
		w := fbWorld()
		if tc.edit != nil {
			tc.edit(w)
		}
		plan, authored := fbPlan, fbAuthored()
		if tc.plan != nil {
			plan = tc.plan
		}
		if tc.authored.World != "" || tc.authored.ByFile != nil {
			authored = tc.authored
		}
		grants, reasons := pythonTestEditGrants(context.Background(), w.python(p), plan, authored)
		if len(grants) != 0 {
			t.Errorf("%s: granted %+v", name, grants)
			continue
		}
		if !strings.Contains(strings.Join(reasons, "\n"), tc.why) {
			t.Errorf("%s: reasons %q do not say %q", name, reasons, tc.why)
		}
	}
}

// The from-package form binds the submodule when the package does not bind
// the name itself, and relative imports resolve from the test's own package.
func TestPythonImportFormsBindExactly(t *testing.T) {
	p := approvedTestParser(t)
	for name, test := range map[string]string{
		"import module":       "import facebuilder.mask.fit\n",
		"from package import": "from facebuilder.mask import fit\n",
		"from module import":  "from facebuilder.mask.fit import *\n",
	} {
		w := fbWorld()
		w["tests/unit/test_mask.py"] = test
		grants, reasons := pythonTestEditGrants(context.Background(), w.python(p), fbPlan, fbAuthored())
		if len(grants) != 1 {
			t.Errorf("%s: not granted: %v", name, reasons)
		}
	}
	// A test inside the package's root, relatively importing its sibling.
	w := fbWorld()
	w["src/facebuilder/mask/test_fit.py"] = "from .fit import align\n"
	grants, reasons := pythonTestEditGrants(context.Background(), w.python(p),
		[]string{"src/facebuilder/mask/fit.py", "src/facebuilder/mask/test_fit.py"}, fbAuthored())
	if len(grants) != 1 || grants[0].Python.ImportForm != "from .fit import align" {
		t.Fatalf("relative import not bound: %+v %v", grants, reasons)
	}
}

// A stub parser that answers OK with a chosen import set.
type stubParser struct {
	imports []string
	err     error
}

func (s stubParser) Syntax(context.Context, []byte) (pyparse.SyntaxResult, pyparse.Identity, error) {
	return pyparse.SyntaxResult{OK: true, Imports: s.imports}, pyparse.Identity{}, s.err
}

func (s stubParser) Pyproject(context.Context, []byte) (pyparse.Project, pyparse.Identity, error) {
	return pyparse.Project{Roots: []string{"src"}}, pyparse.Identity{Approval: pyparse.Approval{Version: "3.12.0"}}, s.err
}

// RULING-386 §18: a scanner/parser disagreement refuses; it is never resolved
// in either reader's favour.
func TestScannerParserDisagreementRefuses(t *testing.T) {
	grants, reasons := pythonTestEditGrants(context.Background(), fbWorld().python(stubParser{imports: []string{"facebuilder.mask.fit:align"}}), fbPlan, fbAuthored())
	if len(grants) != 0 || !strings.Contains(strings.Join(reasons, "\n"), "disagree") {
		t.Fatalf("disagreement admitted: %+v %v", grants, reasons)
	}
}

// RULING-386 §14: without an approved interpreter nothing is granted, and the
// reason names the missing approval. Needs no python3.
func TestNoApprovedParserGrantsNothing(t *testing.T) {
	grants, reasons := pythonTestEditGrants(context.Background(), fbWorld().python(pyparse.Runtime{}), fbPlan, fbAuthored())
	if len(grants) != 0 || !strings.Contains(strings.Join(reasons, "\n"), "no approved Python parser identity") {
		t.Fatalf("granted without an approved parser: %+v %v", grants, reasons)
	}
}

// Candidate-time enforcement of a Python grant (RULING-385 §13).
func TestPythonTestEditInspection(t *testing.T) {
	p := approvedTestParser(t)
	grants, reasons := pythonTestEditGrants(context.Background(), fbWorld().python(p), fbPlan, fbAuthored())
	if len(grants) != 1 {
		t.Fatalf("setup: %v", reasons)
	}
	a := teAttemptAt(t, "python B2", teWorld)
	rec := testEditRecord{PlanAttemptID: a.ID, World: a.World, Grants: grants}
	f := "tests/unit/test_mask.py"
	base := fbWorld()[f]
	state := func(after string, parser pythonParser, paths ...string) candidateTestState {
		if paths == nil {
			paths = []string{f}
		}
		cand := memWorld{f: after}
		if after == "" {
			cand = memWorld{}
		}
		return candidateTestState{Paths: paths, World: teWorld,
			AtWorld:     memWorld{f: base}.readAt,
			InCandidate: cand.readAt, Python: parser}
	}
	for name, tc := range map[string]struct {
		st   candidateTestState
		want string // "" admits
	}{
		"a body edit within the base imports": {st: state(base+"\n\ndef test_more():\n    assert np is not None\n", p)},
		"an import removed":                   {st: state(strings.Replace(base, "import pytest\n", "", 1), p)},
		"a novel import":                      {st: state("import os\n"+base, p), want: `imports "os"`},
		"a novel name from a base module":     {st: state(base+"from facebuilder.mask.fit import align as a2, MaskFit\n", p), want: `"facebuilder.mask.fit:MaskFit"`},
		"invalid after the edit":              {st: state(base+"def broken(:\n", p), want: "does not parse"},
		"compile-only error after the edit":   {st: state(base+"def g():\n    nonlocal q\n", p), want: "does not parse"},
		"no parser at inspection":             {st: state(base, nil), want: "no approved Python parser"},
		"unapproved parser at inspection":     {st: state(base, pyparse.Runtime{}), want: "no approved Python parser identity"},
		"deleted":                             {st: state("", p), want: "test edit refuted"},
	} {
		err := inspectTestEdits(tc.st, a, rec)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: refused: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: want a refusal containing %q, got %v", name, tc.want, err)
		}
	}
	// An ungranted pytest mutation is refused at candidate time whatever the
	// planning said: absence of a grant is refusal.
	if err := inspectTestEdits(state(base, p), a, testEditRecord{PlanAttemptID: a.ID, World: a.World}); err == nil || !strings.Contains(err.Error(), "holds no test-edit grant") {
		t.Fatalf("ungranted pytest mutation admitted: %v", err)
	}
	// A Go grant on a pytest path (forged) does not authorize it.
	forged := grants[0]
	forged.Python = nil
	if err := inspectTestEdits(state(base, p), a, testEditRecord{PlanAttemptID: a.ID, World: a.World, Grants: []testEditGrant{forged}}); err == nil || !strings.Contains(err.Error(), "another language's role") {
		t.Fatalf("a non-Python grant authorized a pytest edit: %v", err)
	}
}

func (w memWorld) readAt(f string) ([]byte, error) { return w.read(context.Background(), "", f) }

// The import keys the grant records are exactly what the parser's AST yields
// for the specimen: the scanner and parser agree on real face-builder shapes.
func TestFaceBuilderSpecimenImportKeys(t *testing.T) {
	p := approvedTestParser(t)
	res, _, err := p.Syntax(context.Background(), []byte(fbWorld()["tests/unit/test_mask.py"]))
	if err != nil || !res.OK {
		t.Fatal(res, err)
	}
	scanned, err := pythonImportSet([]byte(fbWorld()["tests/unit/test_mask.py"]))
	if err != nil {
		t.Fatal(err)
	}
	parsed := append([]string(nil), res.Imports...)
	sort.Strings(parsed)
	if strings.Join(parsed, ",") != strings.Join(sortedKeys(scanned), ",") {
		t.Fatalf("parser %v scanner %v", parsed, sortedKeys(scanned))
	}
}

// The positive side of finding 1's fix: an EMPTY package __init__.py, the
// face-builder shape (carrier/__init__.py is the empty blob), still binds the
// submodule by `from P import n`.
func TestFromAnEmptyPackageImportsTheSubmodule(t *testing.T) {
	p := approvedTestParser(t)
	w := fbWorld()
	w["src/facebuilder/mask/__init__.py"] = "\n  \n"
	w["tests/unit/test_mask.py"] = "from facebuilder.mask import fit\n\n\ndef test_fit():\n    assert fit.align() == 1\n"
	grants, reasons := pythonTestEditGrants(context.Background(), w.python(p), fbPlan, fbAuthored())
	if len(grants) != 1 || grants[0].Python.ImportForm != "from facebuilder.mask import fit" {
		t.Fatalf("grants %+v reasons %v", grants, reasons)
	}
}

// Codex P1 on #312: a Python grant must pass the PLAN-ADMISSION path, not only
// grant generation and candidate inspection. reconcileTestEditDeclarations and
// restoration both validate recorded grants through matchTestEditGrants, which
// once demanded a Go package of every grant.
func TestAPythonGrantPassesPlanAdmission(t *testing.T) {
	p := approvedTestParser(t)
	grants, reasons := pythonTestEditGrants(context.Background(), fbWorld().python(p), fbPlan, fbAuthored())
	if len(grants) != 1 {
		t.Fatalf("setup: %v %v", grants, reasons)
	}
	a := teAttemptAt(t, "python admission", teWorld)
	rec := testEditRecord{PlanAttemptID: a.ID, World: teWorld, Grants: grants}
	declared := []TestEditDeclaration{{Path: "tests/unit/test_mask.py", Operation: testEditOperationEdit,
		Imports: []string{"facebuilder.mask.fit:align", "pytest"}}}
	if err := reconcileTestEditDeclarations(declared, fbPlan, a, rec); err != nil {
		t.Fatalf("a valid Python grant was refused at plan admission: %v", err)
	}
	if err := projectTestEditRefusals(declared, grants); err != nil {
		t.Fatalf("a declaration inside the grant was refused early: %v", err)
	}
	// The early door still refuses what the late check would.
	novel := []TestEditDeclaration{{Path: "tests/unit/test_mask.py", Operation: testEditOperationEdit, Imports: []string{"subprocess"}}}
	if err := projectTestEditRefusals(novel, grants); err == nil {
		t.Fatal("a declared novel import was admitted")
	}
	// A Go field stated against a Python grant is about nothing the grant holds;
	// the late door never reads it, so the early door refuses nothing for it.
	goFields := []TestEditDeclaration{{Path: "tests/unit/test_mask.py", Operation: testEditOperationEdit,
		Package: "mask", BuildConstraints: &[]string{"linux"}, Imports: []string{"pytest"}}}
	if err := projectTestEditRefusals(goFields, grants); err != nil {
		t.Fatalf("the early door refused a Python declaration the late door admits: %v", err)
	}
	// The worker is told the Python envelope, not the Go one.
	if r := renderTestEditGrants(grants); !strings.Contains(r, rolePythonRegressionTestEdit) || strings.Contains(r, "package:") {
		t.Fatalf("worker rendering:\n%s", r)
	}
	// A grant of the wrong language for its file is malformed, both ways.
	for name, mutate := range map[string]func(*testEditGrant){
		"python file without python provenance": func(g *testEditGrant) { g.Python = nil },
		"python file with a go package":         func(g *testEditGrant) { g.Facts.Package = "mask" },
		"python provenance with another role":   func(g *testEditGrant) { c := *g.Python; c.Role = roleGoRegressionTestEdit; g.Python = &c },
		"python provenance without a module":    func(g *testEditGrant) { c := *g.Python; c.Module.Name = ""; g.Python = &c },
		// RULING-387 §9 audit: the provenance is the whole receipt, and a Python
		// grant carries no Go field at all.
		"python provenance without a root":         func(g *testEditGrant) { c := *g.Python; c.Module.Root = ""; g.Python = &c },
		"python provenance without an import form": func(g *testEditGrant) { c := *g.Python; c.ImportForm = ""; g.Python = &c },
		"python provenance without layout roots":   func(g *testEditGrant) { c := *g.Python; c.Layout.Roots = nil; g.Python = &c },
		"python provenance without a parser":       func(g *testEditGrant) { c := *g.Python; c.Parser = pyparse.Identity{}; g.Python = &c },
		"python grant with go build constraints":   func(g *testEditGrant) { g.Facts.Constraints = []string{"linux"} },
		"go file with python provenance": func(g *testEditGrant) {
			g.Path = "pkg/a_test.go"
			g.Facts.Package = "pkg"
		},
	} {
		g := grants[0]
		mutate(&g)
		plan := append([]string{g.Path}, fbPlan...)
		if err := matchTestEditGrants(plan, []testEditGrant{g}, teWorld); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
