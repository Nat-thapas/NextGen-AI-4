"""Batch runner for medium-isolation sets, also used to pre-import for low ones.

This script runs *inside* the isolate sandbox (copied in as ``runner.py``). It
reads ``config.json``, forks one child process per case, applies per-case
limits, watches the cases' CPU and wall-clock time, and writes an
isolate-style metadata file for every case. The Go side then reads each case's
output file and metadata file.

Per-case limits: when the runner was forked from a fork server with control
groups on, every case has its own cgroup with its limits (memory, processes,
CPUs), created by the executor. The runner gets three file descriptors per
case (``CASE_CGROUP_FILES``, opened by the fork server: it can't open cgroup
files itself), and each case moves itself into its cgroup before it runs
anything. The executor then reads each case's measurements from its cgroup.
Otherwise the limits are applied with ``setrlimit`` (the memory limit as an
address-space limit, ``address_space`` in the config, if any), and the
measurements are the case process's own.

Forking costs time proportional to the memory the runner has mapped (~0.5 ms
without heavy packages, ~8 ms with torch, ~4 ms when the runner was forked from
a fork server with huge pages), so large batches are split into
groups (see ``fork_groups``): the runner forks a helper process for each group
but the first, and every helper forks, watches and reports its own group's
cases, in parallel with the others.

Modes (``config["mode"]``):

- ``stdio``: each child runs the submission as ``__main__`` with the case's
  input file on stdin and the case's directory (``cwd``, holding its input
  files) as the working directory. stdout and stderr go to the case's output
  file.
- ``unit``: each child runs ``pytest`` with ``config["pytest_args"]`` on one
  test function (``submission_test.py::<name>``). Output goes to the case's output file. The
  test itself changes into its working directory (see unit_test_module.py).

Low isolation (``runner.py pytest <args>``): no config.json and no forking.
The runner pre-imports like unit mode below, then runs ``pytest <args>`` over
the whole set in its own process, so that the first test that imports a heavy
package isn't charged for importing it.

Before forking, the parent imports the heavy packages (see ``PREIMPORT_PACKAGES``)
that the submission (and, in unit mode, the test scripts) import, so that the
children inherit them instead of each importing them again. This trades some
isolation for speed: import-time side effects and warnings happen once in the
parent, and the import time no longer counts towards each case's CPU time.
"""

import ast
import gc
import importlib
import json
import os
import resource
import selectors
import signal
import sys
import time
import traceback
import typing
import weakref

STATUS_POLL_TIMEOUT = 0.1  # seconds
TIMEOUT_CHECK_INTERVAL = 0.1  # seconds

# A child that fails to set itself up (e.g. can't redirect stdio) kills itself
# with this signal, so the parent can report an internal error. A signal is
# used instead of an exit code so that any exit code the program itself uses
# (e.g. sys.exit(2), or pytest's collection-error code) is reported faithfully.
SETUP_ERROR_SIGNAL = signal.SIGUSR2

CLOCK_TICKS = os.sysconf("SC_CLK_TCK")

# Batches with more cases than this are forked by several processes in
# parallel (see fork_groups).
FORK_GROUP_SIZE = 16

# Top-level packages that the parent pre-imports when the code imports them.
# Only packages that are slow to import and don't start threads at import time
# belong here: the parent forks after importing them, and forking a process
# with threads can deadlock the children.
PREIMPORT_PACKAGES = frozenset(
    {"numpy", "pandas", "scipy", "sklearn", "cv2", "matplotlib", "torch", "torchvision"}
)

# Modules that every pytest.main imports, not `import pytest`, pre-imported in unit
# mode together with pytest's plugins (see preimport_pytest). Otherwise every
# child imports them again: ~0.1 s of CPU time per test. Mirrors LIGHT_PACKAGES
# in fork_server.py.
PYTEST_PREIMPORT_MODULES = [
    "pytest",
    "_pytest.assertion.rewrite",
    "_pytest._argcomplete",
    # Imported by pytest's plugins and importlib.metadata.
    "base64",
    "csv",
    "difflib",
    "email.message",
    "email.parser",
    "faulthandler",
    "importlib.metadata",
    "ipaddress",
    "pdb",
    "unittest",
    "urllib.parse",
    "xml.etree.ElementTree",
]

# Unit-mode tests (a JSON list of {"script": ..., "cwd": ...}), see unit_test_module.py.
UNIT_TESTS_PATH = "tests.json"

# The cases' cgroup files, as file descriptors 3, 4, 5, ... case after case,
# with the number of cases in CASE_CGROUPS_ENV (see JobCgroup in fork_server.py).
CASE_CGROUP_FILES = ("cgroup.procs", "cpu.stat", "cgroup.kill")
CASE_CGROUPS_ENV = "NEXTGEN_AI_CASE_CGROUPS"
FIRST_CGROUP_FD = 3


class TimeLimit(typing.TypedDict):
    cpu: float
    wall: float


class Limit(typing.TypedDict):
    processes: int
    time: TimeLimit
    memory: int
    output_size: int
    open_files: int


class Case(typing.TypedDict, total=False):
    input: str  # stdio mode only
    cwd: str  # stdio mode only: working directory, relative to the box
    name: str  # unit mode only
    output: str
    metadata: str
    limit: Limit
    address_space: int  # RLIMIT_AS without a cgroup, bytes; < 0 = none


class Config(typing.TypedDict):
    mode: typing.Literal["stdio", "unit"]
    submission: str
    pytest_args: list[str]  # unit mode only: pytest's options, before the test
    cases: list[Case]
    max_processes: int  # the set's processes limit


class CaseCgroup(typing.NamedTuple):
    """A case's cgroup files (CASE_CGROUP_FILES)."""

    procs: int
    cpu_stat: int
    kill: int


def case_cgroups(count: int) -> list[CaseCgroup] | None:
    """The cases' cgroups, if the runner got them (and removes their
    environment variable, which the cases mustn't see)."""
    value = os.environ.pop(CASE_CGROUPS_ENV, None)
    if value is None:
        return None
    if int(value) != count:
        raise RuntimeError(f"got cgroups for {value} cases, expected {count}")
    n = len(CASE_CGROUP_FILES)
    return [CaseCgroup(*range(FIRST_CGROUP_FD + n * i, FIRST_CGROUP_FD + n * (i + 1))) for i in range(count)]


def cgroup_cpu_time(fd: int) -> float:
    """CPU time of all the processes of a cgroup, from its cpu.stat, in seconds."""
    for line in os.pread(fd, 4096, 0).splitlines():
        key, _, value = line.partition(b" ")
        if key == b"usage_usec":
            return int(value) / 1e6
    raise ValueError("cpu.stat has no usage_usec")


class Execution:
    def __init__(self, idx: int, pid: int, start_time: float, cpu_base: float) -> None:
        self.idx = idx
        self.pid = pid
        self.fd = -1
        self.start_time = start_time
        self.cpu_base = cpu_base  # its cgroup's CPU time before it started


def get_proc_time(pid: int) -> float:
    """CPU time (user + system) of a running or zombie process, in seconds."""
    with open(f"/proc/{pid}/stat", "r", encoding="utf-8") as f:
        raw = f.read()

    # The process name (field 2) is in parentheses and may contain spaces or
    # parentheses itself, so split on the *last* closing parenthesis.
    # The remaining fields start at field 3 (state); utime and stime are
    # fields 14 and 15.
    fields = raw[raw.rindex(")") + 2 :].split()
    utime = int(fields[11])
    stime = int(fields[12])
    return (utime + stime) / CLOCK_TICKS


def write_metadata(
    case: Case,
    execution: Execution,
    killed: bool,
    exit_status: int,
    resource_usage: resource.struct_rusage,
) -> None:
    exit_signal = os.WTERMSIG(exit_status) if os.WIFSIGNALED(exit_status) else 0
    exit_code = os.WEXITSTATUS(exit_status) if os.WIFEXITED(exit_status) else 0

    with open(case["metadata"], "w", encoding="utf-8") as f:
        if exit_signal == SETUP_ERROR_SIGNAL and not killed:
            f.write("status:XX\n")
            f.write("message:Failed to set up the case process\n")
            return

        f.write(f"time:{resource_usage.ru_utime + resource_usage.ru_stime:.3f}\n")
        f.write(f"time-wall:{time.monotonic() - execution.start_time:.3f}\n")
        f.write(f"max-rss:{resource_usage.ru_maxrss}\n")
        f.write(f"csw-voluntary:{resource_usage.ru_nvcsw}\n")
        f.write(f"csw-forced:{resource_usage.ru_nivcsw}\n")
        if killed:
            if exit_signal != 0:
                f.write(f"exitsig:{exit_signal}\n")
            else:
                f.write(f"exitcode:{exit_code}\n")
            f.write("killed:1\n")
            f.write("status:TO\n")
            f.write("message:Timed out\n")
        elif exit_signal != 0:
            f.write(f"exitsig:{exit_signal}\n")
            f.write("status:SG\n")
            f.write(f"message:Caught fatal signal {exit_signal}\n")
        else:
            f.write(f"exitcode:{exit_code}\n")
            if exit_code != 0:
                f.write("status:RE\n")
                f.write(f"message:Exited with status code {exit_code}\n")


def reseed_after_fork() -> None:
    """Give the child its own numpy global random state. Runs in the child process.

    numpy seeds its global RandomState from OS entropy when numpy.random is
    first imported. Some pre-imported packages (pandas, sklearn, torchvision)
    import it, so without this every child of a batch would inherit the same
    state and get the same np.random sequence. Python's random module reseeds
    itself after fork, and torch's default generator is deterministic anyway.
    """
    np_random = sys.modules.get("numpy.random")
    if np_random is not None:
        np_random.seed()  # no argument: fresh OS entropy


def setup_child(case: Case, redirect_stdin: bool, cgroup: CaseCgroup | None, cgroups_end: int) -> None:
    """Apply the case's limits and redirect stdio. Runs in the child process.

    With a cgroup, the case moves into it first, then closes every case's
    cgroup files (FIRST_CGROUP_FD up to cgroups_end).
    """
    limit = case["limit"]
    if cgroup is not None:
        os.write(cgroup.procs, b"0")
        os.closerange(FIRST_CGROUP_FD, cgroups_end)
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    resource.setrlimit(resource.RLIMIT_MEMLOCK, (0, 0))
    if cgroup is None:
        # RLIMIT_NPROC counts every process of the sandbox user: the cases
        # effectively can't start threads or processes.
        resource.setrlimit(resource.RLIMIT_NPROC, (limit["processes"], limit["processes"]))
    address_space = case.get("address_space", -1)
    if cgroup is None and address_space >= 0:
        resource.setrlimit(resource.RLIMIT_AS, (address_space, address_space))
    resource.setrlimit(resource.RLIMIT_FSIZE, (limit["output_size"], limit["output_size"]))
    resource.setrlimit(resource.RLIMIT_NOFILE, (limit["open_files"], limit["open_files"]))

    if redirect_stdin:
        os.close(0)
        if os.open(case["input"], os.O_RDONLY) != 0:
            raise OSError("failed to redirect stdin")
    os.close(1)
    if os.open(case["output"], os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o666) != 1:
        raise OSError("failed to redirect stdout")
    os.dup2(1, 2)

    # After opening the input and output files, whose paths are relative to the box.
    if case.get("cwd"):
        os.chdir(case["cwd"])


def run_stdio_child(submission: typing.Any) -> typing.NoReturn:
    """Run the submission like `python submission.py` would. Runs in the child."""
    namespace = {"__name__": "__main__", "__file__": "submission.py"}
    try:
        if isinstance(submission, BaseException):
            raise submission  # it failed to compile
        exec(submission, namespace)  # noqa: S102  # running the submission is the point
    except SystemExit:
        raise  # let the interpreter handle the exit code, as for a normal script
    except BaseException as exc:  # noqa: BLE001  # report any error like the interpreter would
        # Print the traceback like the interpreter would, without this
        # runner's own frame (exec is called from here).
        # (Python 3.13+'s excepthook ignores its tb argument and prints
        # exc.__traceback__, so set it on the exception too.)
        tb = exc.__traceback__.tb_next if exc.__traceback__ else None
        sys.excepthook(type(exc), exc.with_traceback(tb), tb)
        flush_stdio()
        os._exit(1)
    flush_stdio()
    os._exit(0)


def run_unit_child(case: Case, pytest_args: list[str]) -> typing.NoReturn:
    import pytest  # already imported by the parent; this is just a lookup

    code = pytest.main([*pytest_args, f"submission_test.py::{case['name']}"])
    flush_stdio()
    os._exit(int(code))


def find_imports(source: str) -> dict[str, list[str]]:
    """Find absolute imports of allowed packages: module -> names imported from it."""
    try:
        tree = ast.parse(source)
    except Exception:  # noqa: BLE001  # SyntaxError, ValueError (null bytes), RecursionError, ...
        return {}

    imports: dict[str, list[str]] = {}
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for alias in node.names:
                imports.setdefault(alias.name, [])
        elif isinstance(node, ast.ImportFrom) and node.level == 0 and node.module:
            names = imports.setdefault(node.module, [])
            names.extend(alias.name for alias in node.names if alias.name != "*")
    return {
        module: names
        for module, names in imports.items()
        if module.partition(".")[0] in PREIMPORT_PACKAGES
    }


def preimport(sources: list[str]) -> None:
    """Import the allowed packages the sources import, so children inherit them. Best-effort."""
    for source in sources:
        for module, names in find_imports(source).items():
            try:
                importlib.import_module(module)
            except BaseException:  # noqa: BLE001, S112  # the child imports it again and reports it
                continue
            # `from package import name` may name a submodule (`from scipy import optimize`).
            for name in names:
                try:
                    importlib.import_module(f"{module}.{name}")
                except BaseException:  # noqa: BLE001, S110  # usually not a submodule
                    pass
    # Children inherit unflushed output buffers; don't let them write the output again.
    flush_stdio()


def preimport_pytest() -> None:
    """Import pytest, its built-in plugins and the modules they use, so
    children inherit them. Best-effort. (Installed plugins aren't loaded:
    unit tests run with plugin auto-loading off.)

    pytest imports the plugins in every pytest.main, not when pytest is
    imported. When this runner was forked from a fork server, they are already
    imported and this is only lookups.
    """
    names = list(PYTEST_PREIMPORT_MODULES)
    try:
        from _pytest.config import default_plugins

        names += [f"_pytest.{name}" for name in default_plugins]
    except BaseException:  # noqa: BLE001, S110  # pytest missing or changed: children import what they need
        pass
    for name in names:
        try:
            importlib.import_module(name)
        except BaseException:  # noqa: BLE001, S112  # the child imports it again and reports it
            continue
    flush_stdio()


def skip_exit_finalizers() -> None:
    """Don't run torch's library finalizers when the runner exits.

    Importing torch registers ~200 ``weakref.finalize`` objects that unregister
    its operator libraries at exit (``torch.library``'s ``_del_library``),
    ~33 ms of CPU time that does nothing useful in a process about to exit.
    Mirrors ``skip_exit_finalizers`` in fork_server.py, for runners that
    imported torch themselves. (Cases exit with ``os._exit``, which doesn't
    run them anyway.)
    """
    library = sys.modules.get("torch.library")
    func = getattr(library, "_del_library", None)
    if func is None:
        return
    # No public way to list them.
    for finalizer in list(weakref.finalize._registry):  # ty: ignore[missing-attribute]
        info = finalizer.peek()
        if info is not None and info[1] is func:
            finalizer.atexit = False


def unit_sources(submission_path: str) -> list[str]:
    """The submission and the test scripts of a unit set, to scan for imports."""
    sources: list[str] = []
    try:
        with open(submission_path, "r", encoding="utf-8") as f:
            sources.append(f.read())
        with open(UNIT_TESTS_PATH, "r", encoding="utf-8") as f:
            sources.extend(test["script"] for test in json.load(f))
    except Exception:  # noqa: BLE001, S110  # pre-importing is only an optimization
        pass
    return sources


def run_pytest(args: list[str]) -> typing.NoReturn:
    """Low isolation: pre-import, then run pytest with args in this process."""
    import pytest

    preimport(unit_sources("submission.py"))
    skip_exit_finalizers()
    sys.exit(pytest.main(args))


def flush_stdio() -> None:
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.flush()
        except Exception:  # noqa: BLE001, S110  # best-effort; the process is about to exit
            pass


def main() -> None:
    with open("config.json", "rb") as f:
        config: Config = json.load(f)

    mode = config["mode"]
    cases = config["cases"]

    submission: typing.Any = None
    if mode == "stdio":
        with open(config["submission"], "r", encoding="utf-8") as f:
            source = f.read()
        try:
            submission = compile(source, "submission.py", "exec")
        except BaseException as exc:  # noqa: BLE001  # SyntaxError, ValueError (null bytes), ...
            submission = exc
        else:
            preimport([source])
    else:
        preimport_pytest()
        preimport(unit_sources(config["submission"]))

    skip_exit_finalizers()

    # Move everything allocated so far (mostly the pre-imported packages) out of
    # the garbage collector's reach. Otherwise a collection in a child walks
    # all of these inherited objects and writes to them, which copies their
    # memory pages: up to a few hundred ms of CPU time per case with torch.
    gc.freeze()

    pytest_args = config.get("pytest_args", [])
    cgroups = case_cgroups(len(cases))
    groups = fork_groups(len(cases), config.get("max_processes", -1))
    mine = [groups[0]]  # the groups this process forks itself
    helpers = []
    for group in groups[1:]:
        try:
            pid = os.fork()
        except OSError:  # e.g. the processes limit after all: fork them here
            mine.append(group)
            continue
        if pid == 0:  # Helper process: runs its group, then exits
            helper = os.getpid()
            try:
                run_cases(mode, cases, group, submission, pytest_args, cgroups)
            except BaseException:  # its unfinished cases get no metadata (IE)
                if os.getpid() != helper:
                    # A case process (e.g. its SystemExit): the interpreter
                    # handles it, as for the runner's own cases.
                    raise
                traceback.print_exc()
                flush_stdio()
                os._exit(1)
            flush_stdio()
            os._exit(0)
        helpers.append(pid)
    run_cases(mode, cases, [i for group in mine for i in group], submission, pytest_args, cgroups)
    for pid in helpers:
        os.waitpid(pid, 0)


def fork_groups(count: int, max_processes: int) -> list[range]:
    """Split the cases into the groups that are forked in parallel.

    Up to FORK_GROUP_SIZE cases per group, in as many groups as needed. Each
    group but the first gets a helper process, which counts towards the
    set's processes limit. The request only has to allow the runner plus one
    process per case, so there are only as many groups as the limit leaves
    room for: with a tight limit, the runner forks every case itself.
    """
    wanted = -(-count // FORK_GROUP_SIZE)
    groups = max(1, min(wanted, 1 + spare_processes(count, max_processes)))
    size, extra = divmod(count, groups)
    result = []
    start = 0
    for g in range(groups):
        end = start + size + (1 if g < extra else 0)
        result.append(range(start, end))
        start = end
    return result


def spare_processes(count: int, max_processes: int) -> int:
    """How many more processes the runner can start besides count cases.

    With RLIMIT_NPROC (control groups off), it counts every process of the
    sandbox user: this runner and, when it was forked from a fork server,
    the anchor. Count both. (/proc can't tell: isolate's hides other
    processes that look like root's, which the non-dumpable runner and anchor
    do.) With control groups, the set's processes limit is the cgroup's
    pids.max (max_processes), which counts this runner and its processes.
    """
    soft, _ = resource.getrlimit(resource.RLIMIT_NPROC)
    if soft != resource.RLIM_INFINITY:
        return soft - 2 - count
    if max_processes >= 0:
        return max_processes - 1 - count
    return count


def run_cases(
    mode: str,
    cases: list[Case],
    indices: typing.Sequence[int],
    submission: typing.Any,
    pytest_args: list[str],
    cgroups: list[CaseCgroup] | None,
) -> None:
    """Fork the given cases, watch their limits and write their metadata."""
    cgroups_end = FIRST_CGROUP_FD + len(CASE_CGROUP_FILES) * len(cases)
    # Note: the selector's file descriptor is inherited by every child, which
    # is why the Go side adds 1 to each case's open-file limit.
    selector = selectors.DefaultSelector()
    executions: dict[int, Execution] = {}

    for idx in indices:
        case = cases[idx]
        # The case's cgroup is reused from earlier runs: its CPU time counts
        # from here.
        cpu_base = cgroup_cpu_time(cgroups[idx].cpu_stat) if cgroups is not None else 0.0
        pid = os.fork()

        if pid == 0:  # Child process
            try:
                reseed_after_fork()
                setup_child(
                    case,
                    redirect_stdin=(mode == "stdio"),
                    cgroup=cgroups[idx] if cgroups is not None else None,
                    cgroups_end=cgroups_end,
                )
            except BaseException:  # noqa: BLE001  # any setup failure is an internal error
                os.kill(os.getpid(), SETUP_ERROR_SIGNAL)
                os._exit(1)  # not reached

            if mode == "stdio":
                run_stdio_child(submission)
            else:
                run_unit_child(case, pytest_args)

        executions[idx] = Execution(idx, pid, time.monotonic(), cpu_base)

    for execution in executions.values():
        execution.fd = os.pidfd_open(execution.pid, 0)
        selector.register(execution.fd, selectors.EVENT_READ, execution)

    last_timeout_check = 0.0

    while executions:
        for key, _ in selector.select(timeout=STATUS_POLL_TIMEOUT):
            execution: Execution = key.data
            _, exit_status, resource_usage = os.wait4(execution.pid, 0)
            write_metadata(cases[execution.idx], execution, False, exit_status, resource_usage)
            selector.unregister(execution.fd)
            os.close(execution.fd)
            del executions[execution.idx]

        current_time = time.monotonic()
        if current_time - last_timeout_check <= TIMEOUT_CHECK_INTERVAL:
            continue
        last_timeout_check = current_time

        for execution in list(executions.values()):
            limit = cases[execution.idx]["limit"]["time"]
            cgroup = cgroups[execution.idx] if cgroups is not None else None
            try:
                if cgroup is not None:
                    cpu_time = cgroup_cpu_time(cgroup.cpu_stat) - execution.cpu_base  # the case and its processes
                else:
                    cpu_time = get_proc_time(execution.pid)
            except (OSError, ValueError, IndexError):
                cpu_time = 0.0  # couldn't read it; the wall-time check still applies

            if cpu_time > limit["cpu"] or current_time - execution.start_time > limit["wall"]:
                selector.unregister(execution.fd)
                os.close(execution.fd)
                if cgroup is not None:
                    try:
                        os.write(cgroup.kill, b"1")  # with every process it started
                    except OSError:
                        pass  # the kill below still stops the case itself
                os.kill(execution.pid, signal.SIGKILL)
                _, exit_status, resource_usage = os.wait4(execution.pid, 0)
                write_metadata(cases[execution.idx], execution, True, exit_status, resource_usage)
                del executions[execution.idx]


if __name__ == "__main__":
    if sys.argv[1:2] == ["pytest"]:
        run_pytest(sys.argv[2:])
    else:
        main()
