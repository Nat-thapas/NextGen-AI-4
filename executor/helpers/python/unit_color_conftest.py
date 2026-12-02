import io
import typing

import pytest

try:
    from _pytest._io.terminalwriter import TerminalWriter
except ImportError:
    try:
        from py.io import TerminalWriter  # ty: ignore[import-not-found]  # legacy pytest fallback
    except ImportError:
        TerminalWriter = None


@pytest.hookimpl(hookwrapper=True)
def pytest_json_runtest_stage(
    report: pytest.TestReport,
) -> typing.Generator[typing.Any, typing.Any, typing.Any]:
    outcome = yield

    stage_metadata = outcome.get_result()

    toterminal = getattr(report.longrepr, "toterminal", None)
    if stage_metadata and callable(toterminal) and TerminalWriter:
        try:
            s = io.StringIO()
            w = TerminalWriter(file=s)
            w.hasmarkup = True  # Force enable ANSI color codes

            toterminal(w)

            colorized_output = s.getvalue()
            if colorized_output:
                stage_metadata["longrepr"] = colorized_output

        except Exception:  # noqa: BLE001, S110  # colouring is best-effort; keep the plain report
            pass
