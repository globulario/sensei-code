package workflow

import (
	"errors"
	"reflect"
	"testing"
)

func TestPythonImportsAreReadFromStatementsOnly(t *testing.T) {
	src := `"""Module docstring.

import os            # a word in a docstring is not an import
from evil import x
"""
import numpy as np, json
from facebuilder.io import (
    load_views,   # trailing comment
    save_mesh as save,
)
from . import sibling
from ..pkg.sub import thing
from facebuilder import camera
import a.b.c
x = "import requests"; import re
s = r'\' import nope'
t = f"""{x}
from also_nope import y
"""
try: import ujson as json2
except ImportError: pass
def f():
    from collections import OrderedDict
    raise ValueError("bad") from None
def g():
    yield from range(3)
value = (1 +
         2)  # import notthis
from typing import *
long = \
    3
`
	got, err := pythonImportSet([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"..pkg.sub:thing", ".:sibling",
		"a.b.c", "collections:OrderedDict",
		"facebuilder.io:load_views", "facebuilder.io:save_mesh", "facebuilder:camera",
		"json", "numpy", "re", "typing:*", "ujson",
	}
	if g := sortedKeys(got); !reflect.DeepEqual(g, want) {
		t.Fatalf("import set\n got %v\nwant %v", g, want)
	}
}

func TestUnreadablePythonFailsClosed(t *testing.T) {
	for name, src := range map[string]string{
		"unterminated string":        "x = 'abc\nimport os\n",
		"unterminated triple string": "x = \"\"\"abc\nimport os\n",
		"unbalanced bracket":         "from a import (b,\n c\n",
		"extra closing bracket":      "x = 1)\n",
		"import without module":      "import\n",
		"from without import":        "from a b\n",
		"from with no module":        "from import x\n",
		"bad name list":              "from a import b c\n",
	} {
		if _, err := pythonImports([]byte(src)); !errors.Is(err, errPythonUnreadable) {
			t.Errorf("%s: want errPythonUnreadable, got %v", name, err)
		}
	}
}
