package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	"github.com/globulario/sensei-code/internal/config"
	"github.com/globulario/sensei-code/internal/pyparse"
)

func TestPythonParserMeasureReportsAndStatusVerifies(t *testing.T) {
	exe, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	var out bytes.Buffer
	if err := runPythonParser(context.Background(), config.Config{}, []string{"measure", exe}, &out); err != nil {
		t.Skipf("python3 cannot run the parser program: %v", err)
	}
	if !strings.Contains(out.String(), "not an approval") {
		t.Fatalf("measure output does not say it approves nothing: %s", out.String())
	}
	var a pyparse.Approval
	if err := json.NewDecoder(strings.NewReader(out.String())).Decode(&a); err != nil || a.SHA256 == "" {
		t.Fatalf("measure output is not an identity: %v %+v", err, a)
	}
	// Status refuses without an approval, verifies with one.
	if err := runPythonParser(context.Background(), config.Config{}, []string{"status"}, &out); err == nil {
		t.Fatal("status verified an empty approval")
	}
	out.Reset()
	if err := runPythonParser(context.Background(), config.Config{PythonParser: a}, []string{"status"}, &out); err != nil || !strings.Contains(out.String(), "verified") {
		t.Fatalf("status of the measured approval: %v %s", err, out.String())
	}
}
