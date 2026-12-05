"""Test module for unit sets.

This file runs *inside* the isolate sandbox, copied in as
``submission_test.py``. It reads the tests from ``tests.json`` (a JSON list of
``{"script": ..., "cwd": ..., "marker": ...}``) and defines one pytest test
function per script: ``test_0``, ``test_1``, ...

Each script becomes the body of its test function. The submission is available
as the module ``submission``, imported when the test runs.

If a test has a ``cwd`` (its own directory with its input files, in medium and
low isolation), the test changes into it before importing the submission and
running the script, so relative paths in both resolve against it. It changes
back afterwards, so that pytest's report (built after the test) shows paths
relative to the box as usual. In low isolation the submission is imported
only once, by the first test, so module-level code sees that test's directory.

Scripts are parsed with ``ast`` rather than pasted into a source file with
extra indentation. This means that:

- multi-line string literals in a script are left unchanged;
- a script with a syntax error fails only its own test;
- a submission that fails to import fails each test with the real error,
  instead of breaking test collection for the whole module.

If a test has a ``marker`` (in medium and high isolation, where the executor
judges a test by its process's exit code), the test creates that file once its
script has run without raising. The executor counts the test as passed only if
the file exists, so code that exits the process early with status 0 (e.g.
``os._exit(0)``) doesn't pass the test.

pytest's assertion rewriting is applied to each script, so failed ``assert``
statements show the usual introspection (e.g. ``assert 3 == 4``).
"""

import ast
import json
import linecache
import os
import typing

try:
    from _pytest.assertion.rewrite import rewrite_asserts
except ImportError:  # pragma: no cover - very old/new pytest; fall back to plain asserts
    rewrite_asserts = None

TESTS_PATH = "tests.json"


def _register_source(filename: str, source: str) -> None:
    # Lets tracebacks and pytest show the script's source lines.
    lines = source.splitlines(keepends=True)
    if lines and not lines[-1].endswith("\n"):
        lines[-1] += "\n"
    linecache.cache[filename] = (len(source), None, lines, filename)


def _compile_body(index: int, source: str) -> typing.Callable[[dict], None]:
    """Compile a script into a function that runs it with the given globals."""
    filename = f"test_{index}.py"
    _register_source(filename, source)

    tree = ast.parse(source, filename)

    # Wrap the script's statements in `def __test_body__(): ...`, keeping
    # their original line numbers.
    func = ast.parse("def __test_body__():\n    pass\n").body[0]
    assert isinstance(func, ast.FunctionDef)
    func.body = tree.body or [ast.Pass()]
    module = ast.Module(body=[func], type_ignores=[])
    ast.fix_missing_locations(module)

    if rewrite_asserts is not None:
        rewrite_asserts(module, source.encode("utf-8"), filename)

    code = compile(module, filename, "exec")

    def run(namespace: dict) -> None:
        __tracebackhide__ = True
        exec(code, namespace)  # noqa: S102  # runs the user's test script
        namespace["__test_body__"]()

    return run


def _define_test(
    index: int, source: str, cwd: str | None, marker: str | None
) -> typing.Callable[[], None]:
    try:
        body = _compile_body(index, source)
    except Exception as exc:  # noqa: BLE001  # SyntaxError, ValueError (null bytes), RecursionError, ...
        # Drop the traceback into ast/compile internals; only the error itself
        # (file, line, caret, message) is useful to the reader.
        error = exc.with_traceback(None)

        def test() -> None:
            __tracebackhide__ = True
            raise error

    else:

        def test() -> None:
            __tracebackhide__ = True
            previous_cwd = os.getcwd()
            if cwd is not None:
                os.chdir(cwd)
            try:
                import submission  # ty: ignore[import-not-found]  # exists only inside the sandbox

                body({"__name__": f"test_{index}", "submission": submission})
            finally:
                os.chdir(previous_cwd)
            if marker is not None:
                with open(marker, "w", encoding="utf-8"):
                    pass

    test.__name__ = test.__qualname__ = f"test_{index}"
    return test


def _load() -> None:
    with open(TESTS_PATH, "r", encoding="utf-8") as f:
        tests: list[dict[str, str]] = json.load(f)
    for index, test in enumerate(tests):
        # Resolve now: relative to the box, which is the working directory here.
        cwd = os.path.abspath(test["cwd"]) if test.get("cwd") else None
        marker = os.path.abspath(test["marker"]) if test.get("marker") else None
        globals()[f"test_{index}"] = _define_test(index, test["script"], cwd, marker)


_load()
