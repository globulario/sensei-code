package pyparse

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// approved measures the host's python3 and returns it as an approval. Tests
// that need a real interpreter skip without one that has tomllib.
func approved(t *testing.T) Runtime {
	t.Helper()
	exe, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3 on PATH")
	}
	a, err := Measure(context.Background(), exe)
	if err != nil {
		t.Skipf("python3 cannot run the parser program (needs 3.11+ for tomllib): %v", err)
	}
	return Runtime{Approval: a}
}

func TestSyntaxParsesAndCompilesWithoutRunning(t *testing.T) {
	rt := approved(t)
	marker := filepath.Join(t.TempDir(), "ran")
	for name, tc := range map[string]struct {
		src string
		ok  bool
	}{
		"valid":                 {"import os\nprint(os.sep)\n", true},
		"a side effect is data": {"open(" + `"` + marker + `"` + ", 'w').write('x')\n", true},
		"ast error":             {"def f(:\n", false},
		// Parses to an AST, refused only by compile: the reason the program
		// compiles at all (RULING-386 §16).
		"compile-only error":   {"def f():\n    nonlocal x\n", false},
		"return outside def":   {"return 1\n", false},
		"declared encoding":    {"# -*- coding: latin-1 -*-\nx = '\xe9'\n", true},
		"undecodable as utf-8": {"x = '\xff'\n", false},
		"bom":                  {"\xef\xbb\xbfx = 1\n", true},
		"null byte":            {"x = 1\x00\n", false},
	} {
		res, id, err := rt.Syntax(context.Background(), []byte(tc.src))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ok, diag := res.OK, res.Diagnostic
		if ok != tc.ok {
			t.Errorf("%s: ok=%v (%s), want %v", name, ok, diag, tc.ok)
		}
		if !ok && diag == "" {
			t.Errorf("%s: a refusal must carry its diagnostic", name)
		}
		if id.ProgramSHA256 != ProgramSHA256 || id.SHA256 == "" || id.GrammarTarget == "" {
			t.Errorf("%s: incomplete identity %+v", name, id)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the inspected source was executed")
	}
}

func TestSyntaxReportsTheASTImportSet(t *testing.T) {
	rt := approved(t)
	res, _, err := rt.Syntax(context.Background(), []byte("import a.b as c, d\nfrom ..p import (x,\n y)\nfrom . import z\nfrom q import *\ndef f():\n    import r\n"))
	if err != nil || !res.OK {
		t.Fatalf("%+v %v", res, err)
	}
	if got := strings.Join(res.Imports, " "); got != "..p:x ..p:y .:z a.b d q:* r" {
		t.Fatalf("imports %q", got)
	}
}

func TestEveryIdentityMismatchRefuses(t *testing.T) {
	rt := approved(t)
	src := []byte("x = 1\n")
	for name, mutate := range map[string]func(*Approval){
		"no approval":          func(a *Approval) { *a = Approval{} },
		"incomplete approval":  func(a *Approval) { a.StdlibSHA256 = "" },
		"parser unavailable":   func(a *Approval) { a.Executable = "/nonexistent/python3" },
		"relative executable":  func(a *Approval) { a.Executable = "python3" },
		"digest mismatch":      func(a *Approval) { a.SHA256 = strings.Repeat("0", 64) },
		"wrong version":        func(a *Approval) { a.Version = "3.9.0" },
		"wrong implementation": func(a *Approval) { a.Implementation = "pypy" },
		"stdlib mismatch":      func(a *Approval) { a.StdlibSHA256 = strings.Repeat("0", 64) },
	} {
		a := rt.Approval
		mutate(&a)
		if _, _, err := (Runtime{Approval: a}).Syntax(context.Background(), src); !errors.Is(err, ErrUnapproved) {
			t.Errorf("%s: want ErrUnapproved, got %v", name, err)
		}
	}
	// An approval naming a symlink to the interpreter, not the interpreter.
	link := filepath.Join(t.TempDir(), "python3")
	if err := os.Symlink(rt.Approval.Executable, link); err != nil {
		t.Fatal(err)
	}
	a := rt.Approval
	a.Executable = link
	if _, _, err := (Runtime{Approval: a}).Syntax(context.Background(), src); !errors.Is(err, ErrUnapproved) {
		t.Errorf("symlinked approval: want ErrUnapproved, got %v", err)
	}
	if _, _, err := rt.Syntax(context.Background(), make([]byte, MaxInput+1)); err == nil {
		t.Error("oversize input: want an error")
	}
}

func TestPyprojectRoots(t *testing.T) {
	rt := approved(t)
	for name, tc := range map[string]struct {
		toml  string
		roots []string
		req   string
		bad   bool
	}{
		"face-builder layout": {toml: "[project]\nrequires-python = \">=3.10\"\n[tool.setuptools.packages.find]\nwhere = [\"src\"]\n[tool.pytest.ini_options]\npythonpath = [\"src\", \"tests\"]\n",
			roots: []string{"src", "tests"}, req: ">=3.10"},
		"duplicate identical roots": {toml: "[tool.setuptools.packages.find]\nwhere = [\"src\", \"./src/\"]\n", roots: []string{"src"}},
		"find without where":        {toml: "[tool.setuptools.packages.find]\ninclude = [\"x*\"]\n", roots: []string{"."}},
		"package-dir root":          {toml: "[tool.setuptools.package-dir]\n\"\" = \"lib\"\n", roots: []string{"lib"}},
		"nothing declared":          {toml: "[project]\nname = \"x\"\n", roots: []string{"."}},
		"malformed":                 {toml: "[project\n", bad: true},
		"package-dir per package":   {toml: "[tool.setuptools.package-dir]\nfoo = \"lib/foo\"\n", bad: true},
		"root leaves repository":    {toml: "[tool.pytest.ini_options]\npythonpath = [\"../other\"]\n", bad: true},
		"absolute root":             {toml: "[tool.pytest.ini_options]\npythonpath = [\"/usr/lib\"]\n", bad: true},
		"filesystem root":           {toml: "[tool.pytest.ini_options]\npythonpath = [\"/\"]\n", bad: true},
		"double-slash root":         {toml: "[tool.pytest.ini_options]\npythonpath = [\"//\"]\n", bad: true},
		"drive root":                {toml: "[tool.pytest.ini_options]\npythonpath = [\"C:/src\"]\n", bad: true},
		"empty root":                {toml: "[tool.pytest.ini_options]\npythonpath = [\"\"]\n", bad: true},
		"dot-slash root":            {toml: "[tool.pytest.ini_options]\npythonpath = [\"./\"]\n", roots: []string{"."}},
		"non-string root":           {toml: "[tool.pytest.ini_options]\npythonpath = [1]\n", bad: true},
		"where not a list":          {toml: "[tool.setuptools.packages.find]\nwhere = \"src\"\n", bad: true},
		// Review round 1, finding 4: a layout declared by rules not read here
		// is unsupported, never defaulted to the repository root.
		"poetry packages":          {toml: "[tool.poetry]\npackages = [{include = \"x\", from = \"lib\"}]\n", bad: true},
		"hatch table":              {toml: "[tool.hatch.build.targets.wheel]\npackages = [\"lib/x\"]\n", bad: true},
		"hatchling backend":        {toml: "[build-system]\nbuild-backend = \"hatchling.build\"\n", bad: true},
		"explicit setuptools list": {toml: "[tool.setuptools]\npackages = [\"x\"]\n", bad: true},
		"setuptools py-modules":    {toml: "[tool.setuptools]\npy-modules = [\"x\"]\n", bad: true},
		"setuptools backend":       {toml: "[build-system]\nbuild-backend = \"setuptools.build_meta\"\n[tool.setuptools.packages.find]\nwhere = [\"src\"]\n", roots: []string{"src"}},
	} {
		p, _, err := rt.Pyproject(context.Background(), []byte(tc.toml))
		if tc.bad {
			if err == nil {
				t.Errorf("%s: want an error, got %+v", name, p)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if strings.Join(p.Roots, ",") != strings.Join(tc.roots, ",") || p.RequiresPython != tc.req {
			t.Errorf("%s: got %+v, want roots %v requires %q", name, p, tc.roots, tc.req)
		}
	}
}

func TestSatisfies(t *testing.T) {
	for _, tc := range []struct {
		v, spec string
		ok, bad bool
	}{
		{"3.12.3", ">=3.10", true, false},
		{"3.9.18", ">=3.10", false, false},
		{"3.12.3", ">=3.10,<3.13", true, false},
		{"3.13.0", ">=3.10, <3.13", false, false},
		{"3.12.3", "==3.12.*", true, false},
		{"3.11.9", "==3.12.*", false, false},
		{"3.12.3", "!=3.12.*", false, false},
		{"3.12.3", "", true, false},
		{"3.12.3", "~=3.10", false, true},
		{"3.12.3", ">=3.10rc1", false, true},
		{"3.12.3", ">3.*", false, true},
	} {
		ok, err := Satisfies(tc.v, tc.spec)
		if (err != nil) != tc.bad || ok != tc.ok {
			t.Errorf("Satisfies(%q, %q) = %v, %v", tc.v, tc.spec, ok, err)
		}
	}
}

// RULING-386 §16: where the platform has resource limits, every answer is
// produced under them, and an answer that does not say so is refused.
func TestEveryAnswerRunsUnderResourceLimits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no POSIX resource limits")
	}
	// Not approved(t): a program that cannot run must fail here, not skip.
	exe, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3 on PATH")
	}
	rep, err := invoke(context.Background(), exe, "syntax", []byte("x = 1\n"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rep.Limits, ",") != "RLIMIT_CPU=30,RLIMIT_AS=2147483648" {
		t.Fatalf("limits %v", rep.Limits)
	}
	for _, bad := range [][]string{nil, {"RLIMIT_CPU=30"}, {"RLIMIT_CPU=-1", "RLIMIT_AS=2147483648"},
		{"RLIMIT_CPU=30", "RLIMIT_AS=4294967296"}, {"RLIMIT_CPU=30", "RLIMIT_CPU=30"}, {"RLIMIT_CPU=30", "RLIMIT_NOFILE=8"}} {
		if limitsInForce(bad, requiredLimits("linux")) {
			t.Errorf("%v accepted as in force", bad)
		}
	}
	// Elsewhere on POSIX the CPU ceiling is required; on Windows none is.
	if !limitsInForce([]string{"RLIMIT_CPU=30"}, requiredLimits("darwin")) || limitsInForce(nil, requiredLimits("darwin")) {
		t.Error("darwin requirement")
	}
	if !limitsInForce(nil, requiredLimits("windows")) || limitsInForce([]string{"RLIMIT_AS=4294967296"}, requiredLimits("windows")) {
		t.Error("windows requirement")
	}
}
