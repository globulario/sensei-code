package workflow

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// pyImport is one name a Python import statement binds: `import a.b` is
// {Module: "a.b"}, `from ..m import n` is {Level: 2, Module: "m", Name: "n"},
// and `from . import n` is {Level: 1, Name: "n"}.
type pyImport struct {
	Level  int
	Module string
	Name   string
	// From marks a from-import; Name is then the imported name ("*" for a
	// star import).
	From bool
}

// key is the import's identity in an import set. Two statements that bind the
// same thing from the same place have one key.
func (i pyImport) key() string {
	if !i.From {
		return i.Module
	}
	return strings.Repeat(".", i.Level) + i.Module + ":" + i.Name
}

// errPythonUnreadable is every way a source fails to yield a trustworthy
// import set. It FAILS CLOSED: a file whose imports cannot be read grants
// nothing, and a candidate file whose imports cannot be read is refused.
var errPythonUnreadable = errors.New("python source could not be read for its imports")

// pythonImports reads the imports a Python source declares.
//
// It is a scanner, not a parser. It removes comments and every string form
// (single, double and triple quoted, with any prefix), joins logical lines
// across backslash continuations and open brackets, and reads `import` and
// `from ... import` statements wherever a statement can start: at the start of
// a logical line, after `;`, and after the `:` of a compound statement. Imports
// inside functions, conditionals and try blocks count -- recording more
// imports than run is conservative, since every use of this set either asks
// "does F import S" of a file read at the pinned world, where an extra import
// grants nothing it would not grant anyway, or refuses a NOVEL import.
//
// Dynamic imports (importlib.import_module, __import__) are not imports to this
// reader. That is a recorded residual, the same class as Go reflection: an
// import set never claims to be everything a program may load.
//
// Anything it cannot read -- an unterminated string, unbalanced brackets, an
// import statement it cannot follow -- is errPythonUnreadable.
func pythonImports(src []byte) ([]pyImport, error) {
	lines, err := pythonLogicalLines(string(src))
	if err != nil {
		return nil, err
	}
	var out []pyImport
	for n, line := range lines {
		toks := pythonTokens(line)
		for i := 0; i < len(toks); i++ {
			if i > 0 && toks[i-1] != ";" && toks[i-1] != ":" {
				continue
			}
			switch toks[i] {
			case "import":
				imps, next, err := readPlainImport(toks, i+1)
				if err != nil {
					return nil, fmt.Errorf("%w: logical line %d: %v", errPythonUnreadable, n+1, err)
				}
				out = append(out, imps...)
				i = next - 1
			case "from":
				imps, next, err := readFromImport(toks, i+1)
				if err != nil {
					return nil, fmt.Errorf("%w: logical line %d: %v", errPythonUnreadable, n+1, err)
				}
				out = append(out, imps...)
				i = next - 1
			}
		}
	}
	return out, nil
}

// pythonImportSet is the key set of a source's imports.
func pythonImportSet(src []byte) (map[string]bool, error) {
	imps, err := pythonImports(src)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(imps))
	for _, i := range imps {
		set[i.key()] = true
	}
	return set, nil
}

// sortedKeys returns a set's members in order.
func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// pythonLogicalLines strips comments and string contents and returns the
// source's logical lines. A string is replaced by `""`, so no word inside it
// can be read as code.
func pythonLogicalLines(s string) ([]string, error) {
	var lines []string
	var cur strings.Builder
	depth := 0
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			lines = append(lines, t)
		}
		cur.Reset()
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '#':
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case c == '\'' || c == '"':
			triple := i+2 < len(s) && s[i+1] == c && s[i+2] == c
			j := i + 1
			if triple {
				j = i + 3
			}
			closed := false
			for j < len(s) {
				switch {
				case s[j] == '\\':
					j += 2
					continue
				case triple && s[j] == c && j+2 < len(s) && s[j+1] == c && s[j+2] == c:
					j += 3
					closed = true
				case !triple && s[j] == c:
					j++
					closed = true
				case !triple && s[j] == '\n':
					return nil, fmt.Errorf("%w: unterminated string at byte %d", errPythonUnreadable, i)
				default:
					j++
					continue
				}
				break
			}
			if !closed {
				return nil, fmt.Errorf("%w: unterminated string at byte %d", errPythonUnreadable, i)
			}
			cur.WriteString(`""`)
			i = j
		case c == '\\' && i+1 < len(s) && s[i+1] == '\n':
			cur.WriteByte(' ')
			i += 2
		case c == '\\' && i+2 < len(s) && s[i+1] == '\r' && s[i+2] == '\n':
			cur.WriteByte(' ')
			i += 3
		case c == '(' || c == '[' || c == '{':
			depth++
			cur.WriteByte(c)
			i++
		case c == ')' || c == ']' || c == '}':
			depth--
			if depth < 0 {
				return nil, fmt.Errorf("%w: unbalanced %q at byte %d", errPythonUnreadable, c, i)
			}
			cur.WriteByte(c)
			i++
		case c == '\n':
			if depth > 0 {
				cur.WriteByte(' ')
			} else {
				flush()
			}
			i++
		default:
			cur.WriteByte(c)
			i++
		}
	}
	if depth != 0 {
		return nil, fmt.Errorf("%w: unbalanced brackets at end of source", errPythonUnreadable)
	}
	flush()
	return lines, nil
}

// pythonTokens splits a comment- and string-free logical line into
// identifiers, dots, and single punctuation characters. Whitespace separates
// and is dropped.
func pythonTokens(line string) []string {
	var out []string
	for i := 0; i < len(line); {
		c := line[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\f':
			i++
		case isPyIdentByte(c):
			j := i
			for j < len(line) && isPyIdentByte(line[j]) {
				j++
			}
			out = append(out, line[i:j])
			i = j
		default:
			out = append(out, string(c))
			i++
		}
	}
	return out
}

// isPyIdentByte admits ASCII identifier bytes and every non-ASCII byte, so a
// Unicode identifier stays one token.
func isPyIdentByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

func isPyName(t string) bool {
	if t == "" || t[0] >= '0' && t[0] <= '9' {
		return false
	}
	for i := 0; i < len(t); i++ {
		if !isPyIdentByte(t[i]) {
			return false
		}
	}
	return true
}

// readDotted reads `a.b.c` from toks[i:], returning the name and the index
// after it.
func readDotted(toks []string, i int) (string, int, error) {
	if i >= len(toks) || !isPyName(toks[i]) {
		return "", i, errors.New("expected a module name")
	}
	parts := []string{toks[i]}
	i++
	for i+1 < len(toks) && toks[i] == "." && isPyName(toks[i+1]) {
		parts = append(parts, toks[i+1])
		i += 2
	}
	return strings.Join(parts, "."), i, nil
}

// statementEnd reports whether toks[i] ends the statement being read.
func statementEnd(toks []string, i int) bool {
	return i >= len(toks) || toks[i] == ";"
}

// readPlainImport reads `a.b [as c], d ...` after `import`.
func readPlainImport(toks []string, i int) ([]pyImport, int, error) {
	var out []pyImport
	for {
		mod, next, err := readDotted(toks, i)
		if err != nil {
			return nil, i, err
		}
		i = next
		if i < len(toks) && toks[i] == "as" {
			if i+1 >= len(toks) || !isPyName(toks[i+1]) {
				return nil, i, errors.New("expected a name after as")
			}
			i += 2
		}
		out = append(out, pyImport{Module: mod})
		if statementEnd(toks, i) {
			return out, i, nil
		}
		if toks[i] != "," {
			return nil, i, fmt.Errorf("unexpected %q in an import statement", toks[i])
		}
		i++
	}
}

// readFromImport reads `[.]*mod import names` after `from`.
func readFromImport(toks []string, i int) ([]pyImport, int, error) {
	level := 0
	for i < len(toks) && toks[i] == "." {
		level++
		i++
	}
	mod := ""
	if i < len(toks) && toks[i] != "import" {
		m, next, err := readDotted(toks, i)
		if err != nil {
			return nil, i, err
		}
		mod, i = m, next
	}
	if level == 0 && mod == "" {
		return nil, i, errors.New("a from-import names no module")
	}
	if i >= len(toks) || toks[i] != "import" {
		return nil, i, errors.New("expected import in a from-import")
	}
	i++
	paren := i < len(toks) && toks[i] == "("
	if paren {
		i++
	}
	var out []pyImport
	if !paren && i < len(toks) && toks[i] == "*" {
		return []pyImport{{Level: level, Module: mod, Name: "*", From: true}}, i + 1, nil
	}
	for {
		if paren && i < len(toks) && toks[i] == ")" {
			i++
			break
		}
		if i >= len(toks) || !isPyName(toks[i]) {
			return nil, i, errors.New("expected an imported name")
		}
		name := toks[i]
		i++
		if i < len(toks) && toks[i] == "as" {
			if i+1 >= len(toks) || !isPyName(toks[i+1]) {
				return nil, i, errors.New("expected a name after as")
			}
			i += 2
		}
		out = append(out, pyImport{Level: level, Module: mod, Name: name, From: true})
		if paren {
			if i < len(toks) && toks[i] == "," {
				i++
				continue
			}
			if i < len(toks) && toks[i] == ")" {
				i++
				break
			}
			return nil, i, errors.New("unterminated parenthesized import list")
		}
		if statementEnd(toks, i) {
			return out, i, nil
		}
		if toks[i] != "," {
			return nil, i, fmt.Errorf("unexpected %q in a from-import", toks[i])
		}
		i++
	}
	if !statementEnd(toks, i) {
		return nil, i, fmt.Errorf("unexpected %q after a from-import", toks[i])
	}
	return out, i, nil
}
