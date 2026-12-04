# The fixed parser program sensei-code runs under an owner-approved CPython.
#
# Trusted code reading untrusted DATA: the candidate bytes arrive on stdin and
# are never imported, executed or written anywhere. Every module this program
# uses is imported up front, in both modes, so the set of standard-library
# files the interpreter loaded -- reported back and hashed by the caller -- is
# the same whatever was asked.
import ast
import io
import json
import os
import sys
import tokenize
import tomllib

# The source encodings a candidate may declare. Their codecs are loaded now,
# with everything else, so an answer about one of them loads nothing new.
import encodings.ascii  # noqa: F401
import encodings.latin_1  # noqa: F401
import encodings.utf_8  # noqa: F401
import encodings.utf_8_sig  # noqa: F401

try:  # POSIX only; where it exists the limits are mandatory (see main).
    import resource
except ImportError:
    resource = None

# Hard ceilings for one answer, applied before any input is read: CPU seconds
# and address space. The caller also has a wall-clock timeout.
LIMITS = (("RLIMIT_CPU", 30), ("RLIMIT_AS", 2 << 30))

ABSENT = {"absent": True}


def lookup(table, *keys):
    for k in keys:
        if not isinstance(table, dict) or k not in table:
            return ABSENT
        table = table[k]
    return {"value": table}


def syntax(data):
    try:
        encoding, _ = tokenize.detect_encoding(io.BytesIO(data).readline)
        text = data.decode(encoding)
        if text.startswith("\ufeff"):
            text = text[1:]
        tree = ast.parse(text, "<candidate>", "exec")
        compile(tree, "<candidate>", "exec", dont_inherit=True)
    except (SyntaxError, ValueError, UnicodeDecodeError, LookupError, MemoryError, RecursionError) as e:
        return {"ok": False, "error": (type(e).__name__ + ": " + str(e))[:500]}
    # The authoritative import set, in the scanner's key form: "a.b" for
    # `import a.b`, "<dots>mod:name" for a from-import (RULING-386 §18).
    imports = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                imports.add(alias.name)
        elif isinstance(node, ast.ImportFrom):
            for alias in node.names:
                imports.add("." * node.level + (node.module or "") + ":" + alias.name)
    return {"ok": True, "imports": sorted(imports)}


# Tables through which a build backend or tool declares where packages live,
# by rules this resolver does not read. Their presence is reported, and the
# caller refuses the layout (RULING-386 R1: unsupported grants nothing).
LAYOUT_TOOLS = ("poetry", "hatch", "pdm", "flit", "maturin", "scikit-build")


def layout_tables(doc):
    out = []
    tool = doc.get("tool", {})
    if not isinstance(tool, dict):
        return ["tool"]
    out += ["tool." + k for k in LAYOUT_TOOLS if k in tool]
    st = tool.get("setuptools", {})
    if not isinstance(st, dict):
        out.append("tool.setuptools")
    else:
        if "packages" in st and not isinstance(st["packages"], dict):
            out.append("tool.setuptools.packages")
        if "py-modules" in st:
            out.append("tool.setuptools.py-modules")
    return sorted(out)


def pyproject(data):
    try:
        doc = tomllib.loads(data.decode("utf-8"))
    except (tomllib.TOMLDecodeError, UnicodeDecodeError) as e:
        return {"ok": False, "error": (type(e).__name__ + ": " + str(e))[:500]}
    return {
        "ok": True,
        "find": lookup(doc, "tool", "setuptools", "packages", "find"),
        "package_dir": lookup(doc, "tool", "setuptools", "package-dir"),
        "pythonpath": lookup(doc, "tool", "pytest", "ini_options", "pythonpath"),
        "requires_python": lookup(doc, "project", "requires-python"),
        "build_backend": lookup(doc, "build-system", "build-backend"),
        "layout_tables": layout_tables(doc),
    }


def loaded_files():
    return sorted(
        (name, m.__file__)
        for name, m in list(sys.modules.items())
        if isinstance(getattr(m, "__file__", None), str)
    )


def main():
    mode, limit = sys.argv[1], int(sys.argv[2])
    limits = []
    if resource is not None:
        for name, want in LIMITS:
            which = getattr(resource, name)
            _, hard = resource.getrlimit(which)
            value = want if hard == resource.RLIM_INFINITY else min(want, hard)
            try:
                resource.setrlimit(which, (value, value))
            except (ValueError, OSError):
                continue  # not supported here; the caller decides
            # Reported as read back, so the caller sees the limit in force.
            limits.append("%s=%d" % (name, resource.getrlimit(which)[1]))
    # The identity is what was loaded BEFORE any input was read.
    loaded = loaded_files()
    data = sys.stdin.buffer.read(limit + 1)
    if len(data) > limit:
        result = {"ok": False, "error": "input exceeds the bound"}
    elif mode == "syntax":
        result = syntax(data)
    elif mode == "pyproject":
        result = pyproject(data)
    else:
        result = {"ok": False, "error": "unknown mode"}
    # Anything the input caused to be loaded -- a codec for an encoding the
    # source declared -- is outside the measured identity, so that answer is
    # a refusal, never a pass.
    late = [x for x in loaded_files() if x not in loaded]
    if late and result.get("ok"):
        result = {"ok": False, "error": "the source needs modules outside the measured identity: "
                  + ", ".join(n for n, _ in late)[:400]}
    out = {
        "implementation": sys.implementation.name,
        "version": "%d.%d.%d" % sys.version_info[:3],
        "stdlib": os.path.dirname(os.__file__),
        "loaded": loaded,
        "late": late,
        "limits": limits,
        "result": result,
    }
    sys.stdout.write(json.dumps(out))


main()
