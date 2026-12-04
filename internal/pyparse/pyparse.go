// Package pyparse runs ONE owner-approved CPython interpreter as a parser, and
// nothing else (RULING-386 §13-17).
//
// It answers two questions about bytes it is handed: does this Python source
// parse and compile under the approved interpreter, and what does this
// pyproject.toml declare about source roots and the supported Python version.
// The interpreter runs a fixed, embedded program, isolated (-I -S -E), with an
// empty environment, outside any repository, with the bytes on stdin. The
// source is data: it is never imported or executed.
//
// TRUST IS AN APPROVED CONTENT IDENTITY, NOT A NAME. Before every answer the
// executable is re-hashed and compared with the identity the owner approved,
// and the interpreter's implementation, exact version and the digest of every
// standard-library file it loaded are compared after. A measured identity is
// never its own approval: Measure exists so an owner can see what to approve,
// and nothing here writes an approval.
//
// This is not a sandbox. The approved interpreter and its standard library run
// with this process's privileges, and a compiled standard-library cache
// (__pycache__) is not part of the measured identity. Every failure -- no
// approval, a mismatch, a timeout, oversize input or output, malformed output
// -- is an error, and every caller treats an error as REFUSE.
package pyparse

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed program.py
var program string

// ProgramSHA256 identifies the fixed parser program.
var ProgramSHA256 = func() string {
	s := sha256.Sum256([]byte(program))
	return hex.EncodeToString(s[:])
}()

// Bounds on one invocation.
const (
	MaxInput  = 4 << 20
	maxOutput = 1 << 20
	timeout   = 30 * time.Second
)

// Approval is the owner's approval of one interpreter, as written in the
// repository's sensei-code configuration. Every field is required.
type Approval struct {
	Executable     string `json:"executable,omitempty"`
	SHA256         string `json:"sha256,omitempty"`
	Implementation string `json:"implementation,omitempty"`
	Version        string `json:"version,omitempty"`
	StdlibSHA256   string `json:"stdlib_sha256,omitempty"`
}

// IsZero reports whether no approval was written.
func (a Approval) IsZero() bool { return a == Approval{} }

// Identity is what one invocation verified: the approval it matched and the
// program it ran. It is recorded with every answer it produced.
type Identity struct {
	Approval
	ProgramSHA256 string `json:"program_sha256"`
	GrammarTarget string `json:"grammar_target"`
}

// ErrUnapproved is every refusal to run: no approval, or one that does not
// match the interpreter on disk.
var ErrUnapproved = errors.New("no approved Python parser identity holds")

// Runtime is the approved interpreter.
type Runtime struct{ Approval Approval }

type report struct {
	Implementation string          `json:"implementation"`
	Version        string          `json:"version"`
	Stdlib         string          `json:"stdlib"`
	Loaded         [][2]string     `json:"loaded"`
	Late           [][2]string     `json:"late"`
	Limits         []string        `json:"limits"`
	Result         json.RawMessage `json:"result"`
}

// Measure runs the program under exe with no approval and reports the
// identity it observed, for an owner to inspect and approve. It grants
// nothing.
func Measure(ctx context.Context, exe string) (Approval, error) {
	real, sum, err := hashExecutable(exe)
	if err != nil {
		return Approval{}, err
	}
	rep, err := invoke(ctx, real, "syntax", []byte("pass\n"))
	if err != nil {
		return Approval{}, err
	}
	std, err := stdlibDigest(rep)
	if err != nil {
		return Approval{}, err
	}
	return Approval{Executable: real, SHA256: sum, Implementation: rep.Implementation, Version: rep.Version, StdlibSHA256: std}, nil
}

// run verifies the approval around one invocation.
func (rt Runtime) run(ctx context.Context, mode string, input []byte) (json.RawMessage, Identity, error) {
	a := rt.Approval
	if a.Executable == "" || a.SHA256 == "" || a.Implementation == "" || a.Version == "" || a.StdlibSHA256 == "" {
		return nil, Identity{}, fmt.Errorf("%w: the configuration approves no complete interpreter identity (python_parser: executable, sha256, implementation, version, stdlib_sha256)", ErrUnapproved)
	}
	if !filepath.IsAbs(a.Executable) {
		return nil, Identity{}, fmt.Errorf("%w: the approved executable %q is not an absolute path", ErrUnapproved, a.Executable)
	}
	if len(input) > MaxInput {
		return nil, Identity{}, fmt.Errorf("python parser: %d bytes exceeds the %d-byte bound", len(input), MaxInput)
	}
	real, sum, err := hashExecutable(a.Executable)
	if err != nil {
		return nil, Identity{}, fmt.Errorf("%w: %v", ErrUnapproved, err)
	}
	if real != a.Executable {
		return nil, Identity{}, fmt.Errorf("%w: the approved executable %s resolves to %s; approve the resolved path", ErrUnapproved, a.Executable, real)
	}
	if sum != a.SHA256 {
		return nil, Identity{}, fmt.Errorf("%w: %s has sha256 %s, the approval names %s", ErrUnapproved, real, sum, a.SHA256)
	}
	rep, err := invoke(ctx, real, mode, input)
	if err != nil {
		return nil, Identity{}, err
	}
	if rep.Implementation != a.Implementation || rep.Version != a.Version {
		return nil, Identity{}, fmt.Errorf("%w: the interpreter reports %s %s, the approval names %s %s", ErrUnapproved, rep.Implementation, rep.Version, a.Implementation, a.Version)
	}
	std, err := stdlibDigest(rep)
	if err != nil {
		return nil, Identity{}, err
	}
	if std != a.StdlibSHA256 {
		return nil, Identity{}, fmt.Errorf("%w: the standard library the interpreter loaded has digest %s, the approval names %s", ErrUnapproved, std, a.StdlibSHA256)
	}
	return rep.Result, Identity{Approval: a, ProgramSHA256: ProgramSHA256, GrammarTarget: a.Implementation + " " + a.Version}, nil
}

// SyntaxResult is the approved interpreter's answer about one source.
type SyntaxResult struct {
	// OK is true when the source decoded, parsed and compiled (exec mode,
	// never run). False is a definite refusal; Diagnostic says why.
	OK         bool
	Diagnostic string
	// Imports is the import set read from the parsed AST, in the workflow
	// scanner's key form. Only meaningful when OK.
	Imports []string
}

// Syntax asks the approved interpreter whether src parses and compiles, and
// for its import set. An error is no answer.
func (rt Runtime) Syntax(ctx context.Context, src []byte) (SyntaxResult, Identity, error) {
	raw, id, err := rt.run(ctx, "syntax", src)
	if err != nil {
		return SyntaxResult{}, Identity{}, err
	}
	var r struct {
		OK      *bool     `json:"ok"`
		Error   string    `json:"error"`
		Imports *[]string `json:"imports"`
	}
	if err := strictDecode(raw, &r); err != nil || r.OK == nil {
		return SyntaxResult{}, Identity{}, fmt.Errorf("python parser: malformed syntax result: %v", err)
	}
	if !*r.OK {
		return SyntaxResult{OK: false, Diagnostic: r.Error}, id, nil
	}
	if r.Imports == nil {
		return SyntaxResult{}, Identity{}, errors.New("python parser: a passing syntax result carries no import set")
	}
	return SyntaxResult{OK: true, Imports: *r.Imports}, id, nil
}

// Project is what a pyproject.toml declares that the resolver reads.
type Project struct {
	// Roots are the declared source roots, canonical repository-relative
	// directories ("." is the repository root), deduplicated and sorted. When
	// the file declares none, Roots is ["."] and Defaulted is true.
	Roots     []string `json:"roots"`
	Defaulted bool     `json:"defaulted,omitempty"`
	// RequiresPython is project.requires-python verbatim, or empty.
	RequiresPython string `json:"requires_python,omitempty"`
}

// Pyproject reads the source-root and version declarations of a
// pyproject.toml (RULING-386 R1). A malformed or unsupported declaration is
// an error: it grants nothing.
func (rt Runtime) Pyproject(ctx context.Context, src []byte) (Project, Identity, error) {
	raw, id, err := rt.run(ctx, "pyproject", src)
	if err != nil {
		return Project{}, Identity{}, err
	}
	var r struct {
		OK             *bool          `json:"ok"`
		Error          string         `json:"error"`
		Find           map[string]any `json:"find"`
		PackageDir     map[string]any `json:"package_dir"`
		Pythonpath     map[string]any `json:"pythonpath"`
		RequiresPython map[string]any `json:"requires_python"`
		BuildBackend   map[string]any `json:"build_backend"`
		LayoutTables   []string       `json:"layout_tables"`
	}
	if err := strictDecode(raw, &r); err != nil || r.OK == nil {
		return Project{}, Identity{}, fmt.Errorf("python parser: malformed pyproject result: %v", err)
	}
	if !*r.OK {
		return Project{}, Identity{}, fmt.Errorf("pyproject.toml is malformed: %s", r.Error)
	}
	// A layout declared by rules this resolver does not read is unsupported,
	// never defaulted to the repository root (RULING-386 R1).
	if len(r.LayoutTables) > 0 {
		return Project{}, Identity{}, fmt.Errorf("pyproject.toml declares its layout through %s, which this resolver does not read", strings.Join(r.LayoutTables, ", "))
	}
	if v, ok := present(r.BuildBackend); ok {
		b, isString := v.(string)
		if !isString || (b != "setuptools.build_meta" && b != "setuptools.build_meta:__legacy__") {
			return Project{}, Identity{}, fmt.Errorf("pyproject.toml build-system.build-backend %v is not setuptools, whose package discovery this resolver does not read", v)
		}
	}
	var roots []string
	if v, ok := present(r.Find); ok {
		table, isTable := v.(map[string]any)
		if !isTable {
			return Project{}, Identity{}, errors.New("pyproject.toml: tool.setuptools.packages.find is not a table")
		}
		where, declared := table["where"]
		if !declared {
			roots = append(roots, ".")
		} else {
			list, err := stringList(where)
			if err != nil {
				return Project{}, Identity{}, fmt.Errorf("pyproject.toml: tool.setuptools.packages.find.where: %v", err)
			}
			roots = append(roots, list...)
		}
	}
	if v, ok := present(r.PackageDir); ok {
		table, isTable := v.(map[string]any)
		if !isTable {
			return Project{}, Identity{}, errors.New("pyproject.toml: tool.setuptools.package-dir is not a table")
		}
		for k, d := range table {
			if k != "" {
				return Project{}, Identity{}, fmt.Errorf("pyproject.toml: tool.setuptools.package-dir maps package %q, a layout this resolver does not support", k)
			}
			s, isString := d.(string)
			if !isString {
				return Project{}, Identity{}, errors.New(`pyproject.toml: tool.setuptools.package-dir "" is not a string`)
			}
			roots = append(roots, s)
		}
	}
	if v, ok := present(r.Pythonpath); ok {
		list, err := stringList(v)
		if err != nil {
			return Project{}, Identity{}, fmt.Errorf("pyproject.toml: tool.pytest.ini_options.pythonpath: %v", err)
		}
		roots = append(roots, list...)
	}
	p := Project{}
	if v, ok := present(r.RequiresPython); ok {
		s, isString := v.(string)
		if !isString {
			return Project{}, Identity{}, errors.New("pyproject.toml: project.requires-python is not a string")
		}
		p.RequiresPython = s
	}
	seen := map[string]bool{}
	for _, root := range roots {
		c, err := canonicalRoot(root)
		if err != nil {
			return Project{}, Identity{}, err
		}
		if !seen[c] {
			seen[c] = true
			p.Roots = append(p.Roots, c)
		}
	}
	if len(p.Roots) == 0 {
		p.Roots, p.Defaulted = []string{"."}, true
	}
	sort.Strings(p.Roots)
	return p, id, nil
}

// present reads the program's {"absent": true} / {"value": v} encoding.
func present(m map[string]any) (any, bool) {
	if m == nil {
		return nil, false
	}
	if a, ok := m["absent"].(bool); ok && a {
		return nil, false
	}
	v, ok := m["value"]
	return v, ok
}

func stringList(v any) ([]string, error) {
	list, ok := v.([]any)
	if !ok {
		return nil, errors.New("not a list")
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, ok := e.(string)
		if !ok {
			return nil, errors.New("holds a non-string entry")
		}
		out = append(out, s)
	}
	return out, nil
}

// canonicalRoot admits a repository-relative directory spelled plainly: no
// absolute path, no "..", no backslash, nothing a clean would rewrite but a
// trailing slash or a leading "./".
func canonicalRoot(s string) (string, error) {
	// Judged as written before any normalization: "/" must not become "."
	// by losing its slash (Codex P2), nor "C:/x" pass as relative.
	if s == "" || strings.HasPrefix(s, "/") || strings.Contains(s, ":") {
		return "", fmt.Errorf("pyproject.toml: source root %q is not a plain repository-relative directory", s)
	}
	t := strings.TrimSuffix(strings.TrimPrefix(s, "./"), "/")
	if t == "" {
		t = "."
	}
	if strings.HasPrefix(t, "/") || strings.Contains(t, `\`) || strings.ContainsAny(t, "\x00\n") || filepath.ToSlash(filepath.Clean(t)) != t {
		return "", fmt.Errorf("pyproject.toml: source root %q is not a plain repository-relative directory", s)
	}
	for _, seg := range strings.Split(t, "/") {
		if seg == ".." {
			return "", fmt.Errorf("pyproject.toml: source root %q leaves the repository", s)
		}
	}
	return t, nil
}

// Satisfies reports whether version ("3.12.3") meets a PEP 440 specifier set
// restricted to the forms this checker reads exactly: comma-separated clauses
// of >=, >, <=, <, ==, != with a release of at most three numeric parts, and
// "==X.Y.*" / "!=X.Y.*". Anything else is an error: an unreadable constraint
// is not a satisfied one.
func Satisfies(version, spec string) (bool, error) {
	v, err := release(version)
	if err != nil {
		return false, err
	}
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return true, nil
	}
	for _, clause := range strings.Split(spec, ",") {
		c := strings.TrimSpace(clause)
		op := ""
		for _, o := range []string{">=", "<=", "==", "!=", ">", "<"} {
			if strings.HasPrefix(c, o) {
				op = o
				break
			}
		}
		if op == "" || strings.HasPrefix(c, "===") || strings.HasPrefix(c, "~=") {
			return false, fmt.Errorf("requires-python clause %q is not a form this checker reads", c)
		}
		target := strings.TrimSpace(strings.TrimPrefix(c, op))
		if wild, ok := strings.CutSuffix(target, ".*"); ok {
			if op != "==" && op != "!=" {
				return false, fmt.Errorf("requires-python clause %q uses a wildcard with %s", c, op)
			}
			w, err := release(wild)
			if err != nil {
				return false, err
			}
			match := prefixEqual(v, w)
			if (op == "==") != match {
				return false, nil
			}
			continue
		}
		t, err := release(target)
		if err != nil {
			return false, fmt.Errorf("requires-python clause %q: %v", c, err)
		}
		cmp := compare(v, t)
		ok := map[string]bool{">=": cmp >= 0, "<=": cmp <= 0, "==": cmp == 0, "!=": cmp != 0, ">": cmp > 0, "<": cmp < 0}[op]
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func release(s string) ([]int, error) {
	parts := strings.Split(strings.TrimSpace(s), ".")
	if len(parts) == 0 || len(parts) > 3 {
		return nil, fmt.Errorf("version %q is not a release of one to three numbers", s)
	}
	out := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p != strconv.Itoa(n) {
			return nil, fmt.Errorf("version %q is not a release of one to three numbers", s)
		}
		out[i] = n
	}
	return out[:len(parts)], nil
}

func compare(a, b []int) int {
	for i := 0; i < 3; i++ {
		x, y := 0, 0
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func prefixEqual(v, prefix []int) bool {
	for i, p := range prefix {
		if i >= len(v) || v[i] != p {
			return false
		}
	}
	return true
}

// hashExecutable resolves exe and hashes the regular file it names.
func hashExecutable(exe string) (string, string, error) {
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		return "", "", fmt.Errorf("the Python executable %s cannot be resolved: %v", exe, err)
	}
	f, err := os.Open(real)
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", "", fmt.Errorf("the Python executable %s is not a regular file", real)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", "", err
	}
	return real, hex.EncodeToString(h.Sum(nil)), nil
}

// invoke runs the fixed program once, bounded.
func invoke(ctx context.Context, exe, mode string, input []byte) (report, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-I", "-S", "-E", "-B", "-c", program, mode, strconv.Itoa(MaxInput))
	cmd.Dir = os.TempDir()
	cmd.Env = []string{"LC_ALL=C.UTF-8"}
	cmd.Stdin = bytes.NewReader(input)
	out := &boundedBuffer{max: maxOutput}
	var stderr boundedBuffer
	stderr.max = 64 << 10
	cmd.Stdout, cmd.Stderr = out, &stderr
	if err := cmd.Run(); err != nil {
		return report{}, fmt.Errorf("python parser %s failed: %v: %s", exe, err, strings.TrimSpace(stderr.String()))
	}
	if out.overflow {
		return report{}, fmt.Errorf("python parser %s: output exceeds the %d-byte bound", exe, maxOutput)
	}
	var rep report
	if err := strictDecode(out.Bytes(), &rep); err != nil {
		return report{}, fmt.Errorf("python parser %s: malformed output: %v", exe, err)
	}
	if rep.Implementation == "" || rep.Version == "" || rep.Stdlib == "" || len(rep.Result) == 0 {
		return report{}, fmt.Errorf("python parser %s: incomplete output", exe)
	}
	// Resource ceilings where the platform has them (RULING-386 §16): the
	// program applies them before reading input and says so, or no answer.
	if !limitsInForce(rep.Limits, requiredLimits(runtime.GOOS)) {
		return report{}, fmt.Errorf("python parser %s: resource limits were not applied (%v)", exe, rep.Limits)
	}
	return rep, nil
}

// stdlibDigest hashes every file the interpreter reported loading. Each must
// lie inside its standard-library directory: a module loaded from anywhere
// else means the isolation did not hold.
func stdlibDigest(rep report) (string, error) {
	std, err := filepath.EvalSymlinks(rep.Stdlib)
	if err != nil {
		return "", fmt.Errorf("python parser: the standard-library directory %s cannot be resolved: %v", rep.Stdlib, err)
	}
	h := sha256.New()
	for _, m := range rep.Loaded {
		name, file := m[0], m[1]
		real, err := filepath.EvalSymlinks(file)
		if err != nil {
			return "", fmt.Errorf("python parser: loaded module %s (%s) cannot be resolved: %v", name, file, err)
		}
		rel, err := filepath.Rel(std, real)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("python parser: module %s was loaded from %s, outside the standard library %s", name, real, std)
		}
		b, err := os.ReadFile(real)
		if err != nil {
			return "", err
		}
		s := sha256.Sum256(b)
		fmt.Fprintf(h, "%s\x00%s\x00%x\n", name, filepath.ToSlash(rel), s)
	}
	// Modules the input caused to load are not part of the identity -- the
	// program already refused that answer -- but where they came from still
	// says whether the isolation held.
	for _, m := range rep.Late {
		real, err := filepath.EvalSymlinks(m[1])
		if err != nil {
			return "", fmt.Errorf("python parser: late module %s (%s) cannot be resolved: %v", m[0], m[1], err)
		}
		if rel, err := filepath.Rel(std, real); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("python parser: module %s was loaded from %s, outside the standard library %s", m[0], real, std)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func strictDecode(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return errors.New("trailing data")
	}
	return nil
}

type boundedBuffer struct {
	bytes.Buffer
	max      int
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		b.overflow = true
		room := b.max - b.Len()
		if room > 0 {
			b.Buffer.Write(p[:room])
		}
		return len(p), nil
	}
	return b.Buffer.Write(p)
}

// requiredLimits are the ceilings an answer must show in force on goos: both
// on Linux; CPU time on other POSIX systems, where an address-space limit is
// not reliably settable (macOS); none on Windows, which has no rlimits.
func requiredLimits(goos string) map[string]int64 {
	switch goos {
	case "windows":
		return map[string]int64{}
	case "linux":
		return map[string]int64{"RLIMIT_CPU": 30, "RLIMIT_AS": 2 << 30}
	}
	return map[string]int64{"RLIMIT_CPU": 30}
}

// limitsInForce reports whether every required ceiling was read back finite
// and no higher than asked, and nothing unknown or repeated was reported. An
// optional ceiling that was applied must be in bounds too.
func limitsInForce(limits []string, required map[string]int64) bool {
	known := map[string]int64{"RLIMIT_CPU": 30, "RLIMIT_AS": 2 << 30}
	seen := map[string]bool{}
	for _, l := range limits {
		name, v, ok := strings.Cut(l, "=")
		n, err := strconv.ParseInt(v, 10, 64)
		ceiling, isKnown := known[name]
		if !ok || err != nil || !isKnown || seen[name] || n <= 0 || n > ceiling {
			return false
		}
		seen[name] = true
	}
	for name := range required {
		if !seen[name] {
			return false
		}
	}
	return true
}
