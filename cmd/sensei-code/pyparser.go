package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/globulario/sensei-code/internal/config"
	"github.com/globulario/sensei-code/internal/pyparse"
)

// runPythonParser is the owner's view of the Python parser approval
// (RULING-386 §14). measure REPORTS an interpreter's identity and approves
// nothing: approval is the owner writing it into python_parser in
// .sensei-code/config.json. status verifies the configured approval against
// the interpreter on disk.
func runPythonParser(ctx context.Context, cfg config.Config, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: sensei-code python-parser measure <absolute-python-executable> | status")
	}
	switch args[0] {
	case "measure":
		if len(args) != 2 {
			return errors.New("usage: sensei-code python-parser measure <absolute-python-executable>")
		}
		a, err := pyparse.Measure(ctx, args[1])
		if err != nil {
			return err
		}
		b, err := json.MarshalIndent(a, "", "  ")
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%s\n\nThis is a MEASUREMENT, not an approval. To approve this interpreter, put it under\n\"python_parser\" in .sensei-code/config.json yourself.\n", b)
		return nil
	case "status":
		if len(args) != 1 {
			return errors.New("usage: sensei-code python-parser status")
		}
		res, id, err := pyparse.Runtime{Approval: cfg.PythonParser}.Syntax(ctx, []byte("pass\n"))
		if err != nil {
			return err
		}
		if !res.OK {
			return fmt.Errorf("the approved interpreter refused a trivial source: %s", res.Diagnostic)
		}
		fmt.Fprintf(out, "approved Python parser verified: %s at %s (program %s)\n", id.GrammarTarget, id.Executable, id.ProgramSHA256[:12])
		return nil
	}
	return fmt.Errorf("unknown python-parser command %q", args[0])
}
