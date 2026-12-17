"""Fork server ("zygote"): runs programs in isolate sandboxes without starting Python.

This script runs **outside** the sandbox, as root, started by the executor
(src/forkserver). It imports a set of packages once, then serves jobs by
forking a process that joins an isolate sandbox and runs the job's program
there. The job inherits the imported packages, so it doesn't pay for importing
them again (torch: ~1 s of CPU time). See docs/FORK_SERVER.md for the whole
mechanism and its security properties.

Processes:

- The **zygotes**, one per kind, form a chain (see ``PACKAGES``): this
  script's main process is the base one. Each imports its kind's packages
  (the base one also compiles the ``--script`` programs and warms up the
  compiler, see ``preload_scripts``), freezes the garbage collector, forks
  the next kind's zygote (which imports more on top), then opens its
  listening socket and forks its workers. It then only restarts workers that
  die, and reaps the jobs they leave behind.
  It never runs a job, so it stays in the same state for its whole life.
- Each **worker** accepts one connection at a time from the executor. A
  connection carries one job (JSON) plus the file descriptors of a sandbox
  (sent by the anchor, a tiny process isolate runs in the box). The worker
  points its pid namespace for children at the sandbox's, forks the **job**,
  and resets it. It then enforces the job's time limits and sends back
  isolate-style metadata.
- The **job** moves itself into the job's cgroup (with control groups on),
  joins the sandbox's other namespaces, chroots into it, switches to the
  sandbox user, applies the job's limits and runs the program
  (``python -IBu <argv>`` without starting a new interpreter).

Only the standard library is imported at module level: everything else is
imported by ``preimport`` and must not start threads (forking a process with
threads can deadlock the children). The zygote refuses to serve if it has more
than one thread after importing.
"""

import argparse
import atexit
import builtins
import ctypes
import errno
import fcntl
import gc
import importlib
import importlib.machinery
import json
import os
import resource
import runpy
import select
import signal
import socket
import sys
import threading
import time
import traceback
import types
import typing
import weakref

# Packages to import, by fork server kind. The kinds form a chain, lightest
# first: each kind's zygote is forked from the previous one's after its
# imports, imports its own packages on top, and so holds everything the
# previous kinds hold. Forking costs time proportional to the zygote's memory
# (~1.1 ms for base, ~9 ms for torch), so the executor routes code to the
# lightest kind that has every package it mentions; keep the top-level names in
# sync with the patterns in src/handlers/python/forkserver.go.
# The pytest entries of LIGHT_PACKAGES are mirrored in PYTEST_PREIMPORT_MODULES in
# batch_runner.py, for medium unit batches started without a fork server.
LIGHT_PACKAGES = [
    "pytest",
    "_pytest.assertion.rewrite",
    "_pytest._argcomplete",
    "pytest_jsonreport.plugin",
    "ast",
    "json",
    "linecache",
    "selectors",
    # Imported by pytest's plugins and importlib.metadata during every
    # pytest.main (with the plugins, see preimport_pytest_plugins: ~0.1 s
    # of CPU time per test).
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
    # Adds only ~6 MiB and ~0.3 ms per fork.
    "numpy",
]
SCIENTIFIC_PACKAGES = [
    "pandas",
    "scipy",
    "scipy.integrate",
    "scipy.interpolate",
    "scipy.linalg",
    "scipy.optimize",
    "scipy.signal",
    "scipy.sparse",
    "scipy.special",
    "scipy.stats",
    "sklearn",
    "sklearn.cluster",
    "sklearn.datasets",
    "sklearn.decomposition",
    "sklearn.ensemble",
    "sklearn.linear_model",
    "sklearn.metrics",
    "sklearn.model_selection",
    "sklearn.neighbors",
    "sklearn.pipeline",
    "sklearn.preprocessing",
    "sklearn.svm",
    "sklearn.tree",
    "cv2",
    "matplotlib",
    "matplotlib.pyplot",
]
TORCH_PACKAGES = [
    "torch",
    "torch.nn",
    "torch.nn.functional",
    "torch.optim",
    "torch.utils.data",
    "torchvision",
    "torchvision.datasets",
    "torchvision.models",
    "torchvision.transforms",
    "torchvision.transforms.v2",
]
# Each kind's own packages (on top of the previous kinds'), in chain order.
PACKAGES = {
    # Only what this script imports itself (~1.1 ms per fork): for stdio code
    # that mentions none of the packages, e.g. typical algorithm problems.
    "base": [],
    "light": LIGHT_PACKAGES,
    "scientific": SCIENTIFIC_PACKAGES,
    "torch": TORCH_PACKAGES,
}

# The file descriptors sent with each job, in this order. The anchor opens the
# namespaces and the root directory of its sandbox, and passes its own stdout
# and stderr (isolate's output pipe) for jobs whose output isn't a file.
FD_NAMES = ("ipc", "uts", "net", "pid", "mnt", "root", "stdout", "stderr")
FD = {name: i for i, name in enumerate(FD_NAMES)}
# Namespaces isolate always creates for a sandbox (it shares the UTS namespace).
# A job's namespaces must differ from the worker's for these, so that a job is
# never run outside a sandbox.
REQUIRED_NAMESPACES = ("ipc", "net", "pid", "mnt")

MAX_JOB_SIZE = 1 << 20  # bytes of JSON
POLL_INTERVAL = 0.01  # seconds, first time-limit check; then doubles up to the max
MAX_POLL_INTERVAL = 0.1
CLOCK_TICKS = os.sysconf("SC_CLK_TCK")

# The job exits with this status if it fails to set itself up, before running
# any user code. It also reports why on its status pipe, which is what the
# worker actually checks; the status alone could come from the program.
SETUP_ERROR_STATUS = 125
# A zygote that refuses to serve exits with this status, after reporting why.
REFUSED_STATUS = 3

PR_SET_PDEATHSIG = 1
PR_SET_DUMPABLE = 4
PR_SET_CHILD_SUBREAPER = 36
PR_SET_NO_NEW_PRIVS = 38
KEYCTL_JOIN_SESSION_KEYRING = 1
MADV_COLLAPSE = 25
SYS_KEYCTL = 250  # x86_64

libc = ctypes.CDLL(None, use_errno=True)
# Look the functions up here: ctypes creates a function object on first
# attribute access, which jobs would otherwise each do again.
libc.prctl  # noqa: B018
libc.syscall  # noqa: B018


class Limit(typing.TypedDict):
    cpu: float  # seconds, < 0 = none
    wall: float  # seconds
    memory: int  # bytes, < 0 = none (address space: with control groups, the cgroup limits memory)
    processes: int  # < 0 = none (RLIMIT_NPROC: with control groups, the cgroup limits processes)
    open_files: int  # < 0 = isolate's default (1024)
    output_size: int  # bytes, < 0 = none


class JobCgroup(typing.TypedDict):
    """The job's cgroup, created by the executor (see src/sandbox/cgroup.go)."""

    procs: str  # cgroup.procs the job moves itself into before it runs anything
    cpu_stat: str  # cpu.stat of the same cgroup: the CPU time limit and the reported time
    # Cgroup directories of a batch runner's cases. The program gets their
    # CASE_CGROUP_FILES as file descriptors 3, 4, 5, ... (in this order, case
    # after case), and their number in CASE_CGROUPS_ENV.
    cases: list[str]


class Job(typing.TypedDict):
    # python arguments after -IBu: [script, ...], ["-m", module, ...] or ["-c", code, ...]
    argv: list[str]
    env: dict[str, str]
    cwd: str
    stdin: str  # file in the sandbox, "" = /dev/null
    stdout: str  # file in the sandbox for stdout and stderr, "" = the anchor's stdout and stderr
    uid: int
    gid: int
    limit: Limit
    cgroup: typing.NotRequired[JobCgroup]  # with control groups on


# The files of each case cgroup the program gets (see JobCgroup), and how
# they're opened. Mirrored in batch_runner.py.
CASE_CGROUP_FILES = (
    ("cgroup.procs", os.O_WRONLY),
    ("cpu.stat", os.O_RDONLY),
    ("cgroup.kill", os.O_WRONLY),
)
CASE_CGROUPS_ENV = "NEXTGEN_AI_CASE_CGROUPS"


class CgroupFds(typing.NamedTuple):
    """The job's cgroup files, opened by the worker (as root)."""

    procs: int
    cpu_stat: int
    cpu_base: float  # the cgroup's CPU time before the job (cgroups are reused)
    cases: list[int]  # CASE_CGROUP_FILES of each case, case after case


def open_cgroup(cgroup: JobCgroup) -> CgroupFds:
    opened: list[int] = []
    try:
        opened.append(os.open(cgroup["procs"], os.O_WRONLY | os.O_CLOEXEC))
        opened.append(os.open(cgroup["cpu_stat"], os.O_RDONLY | os.O_CLOEXEC))
        for directory in cgroup["cases"]:
            for name, flags in CASE_CGROUP_FILES:
                opened.append(os.open(os.path.join(directory, name), flags | os.O_CLOEXEC))
        cpu_base = cgroup_cpu_time(opened[1])
    except BaseException:
        for fd in opened:
            os.close(fd)
        raise
    return CgroupFds(opened[0], opened[1], cpu_base, opened[2:])


def cgroup_cpu_time(fd: int) -> float:
    """CPU time of all the processes of a cgroup, from its cpu.stat, in seconds."""
    for line in os.pread(fd, 4096, 0).splitlines():
        key, _, value = line.partition(b" ")
        if key == b"usage_usec":
            return int(value) / 1e6
    raise ValueError("cpu.stat has no usage_usec")


def log(message: str) -> None:
    print(f"fork_server[{os.getpid()}]: {message}", file=sys.stderr, flush=True)


# ---------------------------------------------------------------------------
# Zygote


def preimport(names: list[str]) -> list[str]:
    """Import the packages, best-effort. Returns the ones that failed."""
    failed = []
    for name in names:
        try:
            importlib.import_module(name)
        except BaseException as exc:  # noqa: BLE001  # missing packages are fine: jobs import them again and report it
            failed.append(f"{name}: {type(exc).__name__}: {exc}")
    return failed


def preimport_pytest_plugins() -> list[str]:
    """Import pytest's built-in plugins, which pytest imports in every
    pytest.main, not when pytest is imported. (Installed plugins aren't
    loaded: unit tests run with plugin auto-loading off. low sets load
    pytest-json-report, which is in LIGHT_PACKAGES.) Returns the ones that
    failed."""
    try:
        from _pytest.config import default_plugins

        names = [f"_pytest.{name}" for name in default_plugins]
    except BaseException as exc:  # noqa: BLE001  # pytest missing or changed: jobs import what they need
        return [f"pytest plugins: {type(exc).__name__}: {exc}"]
    return preimport(names)


def skip_exit_finalizers() -> None:
    """Don't run torch's library finalizers at exit.

    Importing torch registers ~200 ``weakref.finalize`` objects that unregister
    its operator libraries when the interpreter exits (``torch.library``'s
    ``_del_library``). Running them took ~33 ms of CPU time at the end of every
    job, even a trivial one, which counted towards the job's reported time.
    A job exits right after them, so they do nothing useful. Finalizers created
    by the job itself still run.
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


# Programs (helper scripts the executor puts in the box) that jobs run often:
# path in the box -> (source, code). See preload_scripts.
SCRIPTS: dict[str, tuple[bytes, types.CodeType]] = {}


def preload_scripts(scripts: list[tuple[str, str]]) -> list[str]:
    """Compile each script (path in the box, path here), and run its module
    body once under another name than ``__main__``, which imports what it
    imports. A job whose program is the same file (same path and content)
    runs the compiled code instead of compiling it again: compiling the batch
    runner took ~3.6 ms per batch. The scripts must do nothing at import time
    but define things (e.g. guard their main code with
    ``if __name__ == "__main__"``). Returns the ones that failed."""
    failed = []
    for index, (box_path, path) in enumerate(scripts):
        try:
            with open(path, "rb") as f:
                source = f.read()
            code = compile(source, box_path, "exec")
            module = types.ModuleType(f"_fork_server_script_{index}")
            module.__file__ = box_path
            exec(code, module.__dict__)  # noqa: S102  # our own helper script
            SCRIPTS[box_path] = (source, code)
        except BaseException as exc:  # noqa: BLE001  # jobs then compile it themselves
            failed.append(f"script {path}: {type(exc).__name__}: {exc}")
    return failed


def warm_up_compiler() -> None:
    """Compile something once, so that jobs don't each set up the compiler.

    CPython sets up some of its compiler's state on the first compile in a
    process. A zygote that only imported modules from .pyc files never
    compiled anything, and the first compile in each of its jobs touched ~80
    more memory pages (~0.9 ms, mostly copy-on-write faults) than in a zygote
    that had.
    """
    compile(
        "def f(a, *b, **c):\n    return [x for x in a if x] or {**c}\nclass C: pass\n",
        "<warm-up>",
        "exec",
    )


def collapse_huge_pages() -> int:
    """Back the zygote's anonymous memory with transparent huge pages, where
    the kernel can, and return how much of it is now in huge pages (bytes).

    ``fork()`` copies the page tables of the zygote's memory, and the job's
    exit tears them down again: one entry per 4 KiB page, but one per 2 MiB
    huge page. In the torch zygote this took the fork and exit of a trivial
    job from ~15 ms to ~9 ms. A job's first write to a huge page splits it
    back into 4 KiB pages in the job only, and copies just the 4 KiB page
    written; the zygote keeps its huge pages.

    ``MADV_COLLAPSE`` (Linux 6.1+) collapses the given range now, whatever
    the system-wide THP setting (except ``never``), and leaves memory
    allocated later (in jobs too) in 4 KiB pages. The kernel refuses ranges
    with no page written since the last fork, so a zygote forked from another
    leaves the memory it inherited as the previous zygote left it, and only
    collapses ranges it wrote to. Ranges it can't collapse (too little of
    them populated, no free 2 MiB block, ...) just stay in 4 KiB pages.
    """
    try:
        with open("/sys/kernel/mm/transparent_hugepage/hpage_pmd_size", "rb") as f:
            huge = int(f.read())
    except (OSError, ValueError):
        return 0  # no THP support
    madvise = libc.madvise
    madvise.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int]
    with open("/proc/self/maps", "r", encoding="ascii") as f:
        maps = f.read().splitlines()
    for line in maps:
        fields = line.split()
        # Private writable anonymous memory: the heap and nameless mappings.
        if fields[1] != "rw-p" or (len(fields) > 5 and fields[5] != "[heap]"):
            continue
        start, end = (int(address, 16) for address in fields[0].split("-"))
        start = -(-start // huge) * huge
        end = end // huge * huge
        for address in range(start, end, huge):
            # One range at a time, so that a range that fails can be retried
            # (EAGAIN: a page was busy) and doesn't stop the rest (ENOMEM).
            for _ in range(2):
                if madvise(address, huge, MADV_COLLAPSE) == 0 or ctypes.get_errno() != errno.EAGAIN:
                    break
    with open("/proc/self/smaps_rollup", "r", encoding="ascii") as f:
        return next(
            (int(line.split()[1]) * 1024 for line in f if line.startswith("AnonHugePages:")), 0
        )


def thread_count() -> int:
    return len(os.listdir("/proc/self/task"))


def main() -> None:
    parser = argparse.ArgumentParser()
    parser.add_argument(
        "--tier",
        action="append",
        required=True,
        metavar="KIND:SOCKET",
        help="a kind of zygote to start and its socket, in chain order (lightest first)",
    )
    parser.add_argument("--workers", type=int, required=True)
    parser.add_argument(
        "--huge-pages",
        action="store_true",
        help="collapse each zygote's memory into transparent huge pages (see collapse_huge_pages)",
    )
    parser.add_argument(
        "--script",
        action="append",
        default=[],
        metavar="BOX_PATH=PATH",
        help="a program jobs run often, to compile once (see preload_scripts)",
    )
    args = parser.parse_args()
    tiers = [tuple(tier.split(":", 1)) for tier in args.tier]
    kinds = [kind for kind, _ in tiers]
    if kinds != list(PACKAGES)[: len(kinds)]:
        parser.error(f"the tiers must be a prefix of {list(PACKAGES)}, in order, got {kinds}")

    # Die with the executor (the executor also stops the zygotes on shutdown).
    libc.prctl(PR_SET_PDEATHSIG, signal.SIGKILL, 0, 0, 0)
    scripts = [tuple(script.split("=", 1)) for script in args.script]
    zygote(tiers, 0, args.workers, scripts, args.huge_pages)


def report(message: dict[str, typing.Any]) -> None:
    """Prints a line for the executor (one per zygote: ready or refusing)."""
    print(json.dumps(message), flush=True)


def zygote(
    tiers: list[tuple[str, str]],
    index: int,
    workers_count: int,
    scripts: list[tuple[str, str]],
    huge_pages: bool,
) -> typing.NoReturn:
    """Runs the zygote of tiers[index]: imports its packages (the first one
    also preloads the scripts), forks the next tier's zygote, then serves jobs
    on its socket."""
    kind, socket_path = tiers[index]
    # Adopt the jobs of workers that die, so they're reaped (below). A job
    # left as a zombie would keep its sandbox's pid namespace alive, and
    # isolate from finishing the run, until isolate's own timeout. (Not
    # inherited by the next tier's zygote: each sets it.)
    libc.prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0)

    start = time.monotonic()
    failed = preimport(PACKAGES[kind])
    if kind == "light":
        failed += preimport_pytest_plugins()
    if index == 0:
        # The next tiers inherit both.
        failed += preload_scripts(scripts)
        warm_up_compiler()
    skip_exit_finalizers()
    # Buffered output would be written again by every forked process.
    sys.stdout.flush()
    sys.stderr.flush()

    threads = thread_count()
    if threads != 1:
        reason = f"{threads} threads after importing (forking would be unsafe)"
        log(f"{kind}: refusing to serve: {reason}")
        report({"kind": kind, "ready": False, "error": reason})
        # The previous tier keeps serving; the next ones never start.
        os._exit(REFUSED_STATUS)

    # Move everything allocated so far out of the garbage collector's reach,
    # so that collections in jobs don't walk (and copy) the inherited objects.
    gc.collect()
    gc.freeze()
    # Before any fork: afterwards the pages are write-protected and can't be
    # collapsed (which also keeps a tier from copying what it inherited).
    huge_page_bytes = collapse_huge_pages() if huge_pages else 0

    # Fork the next tier now, before this one has a socket or workers to
    # leak into it. It shares this zygote's memory, so it only adds what it
    # imports itself.
    next_tier = 0
    if index + 1 < len(tiers):
        parent = os.getpid()
        next_tier = os.fork()
        if next_tier == 0:
            try:
                libc.prctl(PR_SET_PDEATHSIG, signal.SIGKILL, 0, 0, 0)
                if os.getppid() != parent:  # the parent died before prctl
                    os._exit(1)
                zygote(tiers, index + 1, workers_count, scripts, huge_pages)
            except BaseException:  # noqa: BLE001  # never return into the parent's code
                traceback.print_exc()
                os._exit(1)

    if os.path.exists(socket_path):
        os.unlink(socket_path)
    listener = socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET)
    listener.bind(socket_path)
    os.chmod(socket_path, 0o600)
    listener.listen(128)

    own_pid_ns = os.open("/proc/self/ns/pid", os.O_RDONLY | os.O_CLOEXEC)

    workers: set[int] = set()

    def spawn() -> None:
        pid = os.fork()
        if pid == 0:
            worker(listener, own_pid_ns, os.getppid())
        workers.add(pid)

    for _ in range(workers_count):
        spawn()

    with open("/proc/self/status", "r", encoding="ascii") as f:
        vm_size = next((int(line.split()[1]) * 1024 for line in f if line.startswith("VmSize:")), 0)
    report(
        {
            "kind": kind,
            "ready": True,
            "seconds": round(time.monotonic() - start, 3),
            "vm_size": vm_size,
            "huge_pages": huge_page_bytes,
            "failed_imports": failed,
        }
    )

    # Restart workers that die. A worker only exits on an unexpected error
    # (or when killed); a short pause keeps a crashing worker from spinning.
    # If the next tier's zygote dies, exit too (unless it refused to serve):
    # the executor then restarts the whole chain. Other children are jobs
    # whose worker died: just reap them.
    while True:
        pid, status = os.wait()
        if pid in workers:
            workers.discard(pid)
            log(f"{kind}: worker {pid} exited (status {status}), restarting it")
            time.sleep(0.1)
            spawn()
        elif pid == next_tier and next_tier:
            if os.waitstatus_to_exitcode(status) == REFUSED_STATUS:
                next_tier = 0
                continue
            log(f"{kind}: the next tier's zygote {pid} exited (status {status}), exiting")
            os._exit(1)


# ---------------------------------------------------------------------------
# Worker


def worker(listener: socket.socket, own_pid_ns: int, zygote_pid: int) -> typing.NoReturn:
    try:
        libc.prctl(PR_SET_PDEATHSIG, signal.SIGKILL, 0, 0, 0)
        if os.getppid() != zygote_pid:  # the zygote died before prctl
            os._exit(1)
        while True:
            conn, _ = listener.accept()
            with conn:
                try:
                    response = serve(conn, listener, own_pid_ns)
                except Exception as exc:  # noqa: BLE001  # report it to the executor, then serve the next job
                    log(f"job failed before it started: {traceback.format_exc()}")
                    response = {"started": False, "error": f"{type(exc).__name__}: {exc}"}
                try:
                    conn.send(json.dumps(response).encode())
                except OSError:
                    pass  # the executor gave up on the job
    except BaseException:  # noqa: BLE001
        log(f"worker crashed: {traceback.format_exc()}")
    os._exit(1)


def same_object(fd: int, path: str) -> bool:
    a, b = os.fstat(fd), os.stat(path)
    return (a.st_dev, a.st_ino) == (b.st_dev, b.st_ino)


def serve(conn: socket.socket, listener: socket.socket, own_pid_ns: int) -> dict:
    """Run one job. Returns the response for the executor."""
    message, fds, _, _ = socket.recv_fds(conn, MAX_JOB_SIZE, len(FD_NAMES))
    try:
        if len(fds) != len(FD_NAMES):
            raise ValueError(f"expected {len(FD_NAMES)} file descriptors, got {len(fds)}")
        job: Job = json.loads(message)
        if job["uid"] <= 0 or job["gid"] <= 0 or job["uid"] == os.getuid():
            raise ValueError(f"refusing to run a job as uid {job['uid']}, gid {job['gid']}")
        for name in REQUIRED_NAMESPACES:
            if same_object(fds[FD[name]], f"/proc/self/ns/{name}"):
                raise ValueError(f"the job's {name} namespace is the fork server's own")
        if same_object(fds[FD["root"]], "/"):
            raise ValueError("the job's root directory is the fork server's own")

        cgroup = open_cgroup(job["cgroup"]) if job.get("cgroup") else None
        if cgroup is not None:
            fds.extend((cgroup.procs, cgroup.cpu_stat, *cgroup.cases))  # closed below
        status_r, status_w = os.pipe2(os.O_CLOEXEC)
        fds.extend((status_r, status_w))  # closed below on errors before the fork
        # Children of this process are created in the sandbox's pid namespace
        # until the reset below. (This process itself stays where it is.)
        os.setns(fds[FD["pid"]], os.CLONE_NEWPID)
        try:
            pid = os.fork()
        except BaseException:
            os.setns(own_pid_ns, os.CLONE_NEWPID)
            raise
        if pid == 0:
            # Never reset the pid namespace here: the job's own children must
            # be created in the sandbox's.
            run_job(job, fds, status_w, cgroup)
        os.setns(own_pid_ns, os.CLONE_NEWPID)
        fds.remove(status_r)  # kept: the job's setup report
        if cgroup is not None:
            fds.remove(cgroup.cpu_stat)  # kept: the job's CPU time
    finally:
        for fd in fds:
            os.close(fd)

    cpu_stat = cgroup.cpu_stat if cgroup is not None else -1
    try:
        with os.fdopen(status_r, "rb") as status_pipe:
            return {
                "started": True,
                "metadata": supervise(
                    pid, job["limit"], status_pipe, conn, cpu_stat, cgroup.cpu_base if cgroup is not None else 0.0
                ),
            }
    finally:
        if cpu_stat >= 0:
            os.close(cpu_stat)


def proc_cpu_time(pid: int) -> float:
    """CPU time (user + system) of a running or zombie process, in seconds."""
    with open(f"/proc/{pid}/stat", "r", encoding="utf-8") as f:
        raw = f.read()
    fields = raw[raw.rindex(")") + 2 :].split()  # see batch_runner.get_proc_time
    return (int(fields[11]) + int(fields[12])) / CLOCK_TICKS


def supervise(
    pid: int, limit: Limit, status_pipe: typing.BinaryIO, conn: socket.socket, cpu_stat: int, cpu_base: float
) -> str:
    """Wait for the job, enforcing its time limits. Returns isolate-style metadata.

    The CPU time is the job's cgroup's (all its processes, minus cpu_base,
    its CPU time before the job) if cpu_stat is a cpu.stat file descriptor,
    the job process's own if it's -1.
    """
    start = time.monotonic()
    pidfd = os.pidfd_open(pid)
    poller = select.poll()
    poller.register(pidfd, select.POLLIN)
    poller.register(conn, select.POLLIN)  # readable = closed: the executor gave up
    interval = POLL_INTERVAL
    killed = ""  # why it was killed by a limit
    try:
        while True:
            events = dict(poller.poll(interval * 1000))
            if pidfd in events:
                break
            if conn.fileno() in events:
                os.kill(pid, signal.SIGKILL)
                break
            interval = min(interval * 2, MAX_POLL_INTERVAL)
            try:
                cpu = cgroup_cpu_time(cpu_stat) - cpu_base if cpu_stat >= 0 else proc_cpu_time(pid)
            except (OSError, ValueError, IndexError):
                cpu = 0.0  # couldn't read it; the wall-time check still applies
            if limit["cpu"] >= 0 and cpu > limit["cpu"]:
                killed = "Time limit exceeded"
            elif time.monotonic() - start > limit["wall"]:
                killed = "Time limit exceeded (wall clock)"
            if killed:
                os.kill(pid, signal.SIGKILL)
                break
    finally:
        _, status, usage = os.wait4(pid, 0)
        os.close(pidfd)
    wall = time.monotonic() - start
    setup = status_pipe.read()

    cpu = usage.ru_utime + usage.ru_stime
    if cpu_stat >= 0:
        try:
            cpu = cgroup_cpu_time(cpu_stat) - cpu_base
        except (OSError, ValueError):
            pass  # the executor reads the cgroup's own measurements anyway
    lines = [
        f"time:{cpu:.3f}",
        f"time-wall:{wall:.3f}",
        f"max-rss:{usage.ru_maxrss}",
        f"csw-voluntary:{usage.ru_nvcsw}",
        f"csw-forced:{usage.ru_nivcsw}",
    ]
    if setup != b"ok":
        log(f"job setup failed: {setup.decode(errors='replace') or 'no report'}")
        lines += ["status:XX", "message:Failed to set up the job"]
        return "\n".join(lines) + "\n"

    signum = os.WTERMSIG(status) if os.WIFSIGNALED(status) else 0
    code = os.WEXITSTATUS(status) if os.WIFEXITED(status) else 0
    lines.append(f"exitsig:{signum}" if signum else f"exitcode:{code}")
    if not killed and limit["cpu"] >= 0 and cpu > limit["cpu"]:
        killed = "Time limit exceeded"  # as isolate: over the limit, even if it then finished
    if killed:
        lines += ["killed:1", "status:TO", f"message:{killed}"]
    elif signum:
        lines += ["status:SG", f"message:Caught fatal signal {signum}"]
    elif code:
        lines += ["status:RE", f"message:Exited with error status {code}"]
    return "\n".join(lines) + "\n"


# ---------------------------------------------------------------------------
# Job (runs in the forked process)


def set_rlimit(which: int, value: int) -> None:
    resource.setrlimit(which, (value, value))


def apply_limits(limit: Limit) -> None:
    """The rlimits isolate would set for the same limits (isolate without --cg).

    Run as the sandbox user, after closing the inherited file descriptors
    (some may be above the open files limit). Lowering limits needs no
    privileges; the stack limit, the only one raised, is set before.
    """
    unlimited = resource.RLIM_INFINITY
    set_rlimit(resource.RLIMIT_CORE, 0)
    set_rlimit(resource.RLIMIT_MEMLOCK, 0)
    set_rlimit(resource.RLIMIT_AS, limit["memory"] if limit["memory"] >= 0 else unlimited)
    set_rlimit(
        resource.RLIMIT_FSIZE, limit["output_size"] if limit["output_size"] >= 0 else unlimited
    )
    set_rlimit(resource.RLIMIT_NOFILE, limit["open_files"] if limit["open_files"] >= 0 else 1024)
    # RLIMIT_NPROC counts every process of the sandbox user, and the anchor
    # is one of them, so allow one more.
    set_rlimit(
        resource.RLIMIT_NPROC, limit["processes"] + 1 if limit["processes"] >= 0 else unlimited
    )


def join_new_session_keyring() -> None:
    """Don't keep the fork server's session keyring (the executor's seccomp
    profile blocks keyctl anyway, so this usually fails with EPERM)."""
    libc.syscall(SYS_KEYCTL, KEYCTL_JOIN_SESSION_KEYRING, None)


def drop_privileges(uid: int, gid: int) -> None:
    os.setgroups([])
    os.setresgid(gid, gid, gid)
    os.setresuid(uid, uid, uid)
    if os.getresuid() != (uid, uid, uid) or os.getresgid() != (gid, gid, gid) or os.getgroups():
        raise RuntimeError("failed to switch to the sandbox user")
    if libc.prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "prctl(PR_SET_NO_NEW_PRIVS)")
    # Switching from root clears the capabilities; check anyway. (Read as
    # bytes: decoding it as text made each job import encodings.ascii, ~1 ms.)
    with open("/proc/self/status", "rb") as f:
        for line in f:
            key, _, value = line.partition(b":")
            if key in (b"CapPrm", b"CapEff", b"CapAmb") and int(value, 16) != 0:
                raise RuntimeError(f"{key.decode()} is not empty after switching users")


def redirect_stdio(job: Job, fds: list[int]) -> None:
    stdin = os.open(job["stdin"] or "/dev/null", os.O_RDONLY)
    os.dup2(stdin, 0)
    os.close(stdin)
    if job["stdout"]:
        stdout = os.open(job["stdout"], os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o644)
        os.dup2(stdout, 1)
        os.dup2(stdout, 2)
        os.close(stdout)
    else:
        os.dup2(fds[FD["stdout"]], 1)
        os.dup2(fds[FD["stderr"]], 2)


def keep_fds(keep: list[int]) -> None:
    """Close every file descriptor but stdin, stdout, stderr and keep, which
    are moved to 3, 4, 5, ... in their order."""
    kept = set(keep)
    for fd in [int(fd) for fd in os.listdir("/proc/self/fd")]:
        if fd > 2 and fd not in kept:
            try:
                os.close(fd)
            except OSError:
                pass  # listdir's own, already closed
    if not keep:
        return
    # Out of the way of the targets first, then into place.
    above = max(max(keep), 2 + len(keep)) + 1
    moved = [fcntl.fcntl(fd, fcntl.F_DUPFD, above) for fd in keep]
    for fd in keep:
        os.close(fd)
    for i, fd in enumerate(moved):
        os.dup2(fd, 3 + i)
        os.close(fd)


def run_job(job: Job, fds: list[int], status_w: int, cgroup: CgroupFds | None) -> typing.NoReturn:
    try:
        if cgroup is not None:
            # First: from here on, the job's CPU time, memory and processes
            # count in its cgroup and are limited by it.
            os.write(cgroup.procs, b"0")
        for name in ("ipc", "uts", "net", "mnt"):  # pid: already in it (forked into it)
            os.setns(fds[FD[name]], 0)
        os.fchdir(fds[FD["root"]])
        os.chroot(".")
        set_rlimit(resource.RLIMIT_STACK, resource.RLIM_INFINITY)  # raising a hard limit needs root
        join_new_session_keyring()
        drop_privileges(job["uid"], job["gid"])
        os.chdir(job["cwd"])  # as the sandbox user, like everything below
        redirect_stdio(job, fds)

        env = dict(job["env"])
        env.setdefault("LIBC_FATAL_STDERR_", "1")  # isolate sets it
        if "LC_CTYPE" in os.environ:  # Python's locale coercion, as in a new interpreter
            env.setdefault("LC_CTYPE", os.environ["LC_CTYPE"])
        if cgroup is not None and cgroup.cases:
            env[CASE_CGROUPS_ENV] = str(len(cgroup.cases) // len(CASE_CGROUP_FILES))
        os.environ.clear()
        os.environ.update(env)

        # Some pre-imported packages load numpy.random, which seeds numpy's
        # global random state; every job would get the same sequence.
        # (Python's random module reseeds itself after fork.)
        np_random = sys.modules.get("numpy.random")
        if np_random is not None:
            np_random.seed()

        os.write(status_w, b"ok")
        # Close everything else: the job's sandbox fds, the status pipe, the
        # worker's sockets, its own cgroup.procs. Only stdin, stdout and
        # stderr remain, and the cases' cgroup files, if any, as 3, 4, ...
        # (/proc is the sandbox's, which shows this process: it's in the
        # sandbox's pid namespace.)
        keep_fds(cgroup.cases if cgroup is not None else [])
        apply_limits(job["limit"])
    except BaseException as exc:  # noqa: BLE001  # nothing of the user's has run yet
        try:
            os.write(status_w, f"{type(exc).__name__}: {exc}".encode())
        except BaseException:  # noqa: BLE001, S110
            pass
        os._exit(SETUP_ERROR_STATUS)

    finish(run_program(job["argv"]))


def exit_code(exc: SystemExit) -> int:
    """The exit status Python gives an uncaught SystemExit."""
    if exc.code is None:
        return 0
    if isinstance(exc.code, int):
        return exc.code & 0xFF
    print(exc.code, file=sys.stderr)
    return 1


def run_program(argv: list[str]) -> int:
    """Run argv like `python -IBu <argv>` would. Returns the exit status."""
    try:
        if argv[0] == "-m":
            sys.argv = ["-m", *argv[2:]]  # runpy replaces argv[0] with the module's path
            runpy.run_module(argv[1], run_name="__main__", alter_sys=True)
            return 0

        if argv[0] == "-c":
            sys.argv = ["-c", *argv[2:]]
            filename, source = "<string>", argv[1].encode()
        else:
            sys.argv = list(argv)
            filename = os.path.abspath(argv[0])
            with open(filename, "rb") as f:
                source = f.read()

        module = types.ModuleType("__main__")
        module.__builtins__ = builtins  # ty: ignore[missing-attribute]
        if filename != "<string>":
            module.__file__ = filename
            module.__cached__ = None  # ty: ignore[missing-attribute]
            module.__loader__ = importlib.machinery.SourceFileLoader("__main__", filename)
        sys.modules["__main__"] = module
        preloaded = SCRIPTS.get(filename)
        if preloaded is not None and preloaded[0] == source:
            code = preloaded[1]
        else:
            code = compile(source, filename, "exec")
        exec(code, module.__dict__)  # noqa: S102  # running the program is the point
    except SystemExit as exc:
        return exit_code(exc)
    except BaseException as exc:  # noqa: BLE001  # report it like the interpreter would
        # Without this function's frame. (Python 3.13+'s excepthook prints
        # exc.__traceback__, so set it on the exception too.)
        tb = exc.__traceback__.tb_next if exc.__traceback__ else None
        sys.excepthook(type(exc), exc.with_traceback(tb), tb)
        return 1
    return 0


def finish(code: int) -> typing.NoReturn:
    """Exit like the interpreter: wait for threads, run atexit handlers, flush."""
    try:
        threading._shutdown()  # ty: ignore[missing-attribute]  # what the interpreter calls at exit
    except BaseException:  # noqa: BLE001, S110
        pass
    try:
        atexit._run_exitfuncs()
    except BaseException:  # noqa: BLE001, S110
        pass
    for stream in (sys.stdout, sys.stderr):
        try:
            stream.flush()
        except BaseException:  # noqa: BLE001, S110
            pass
    os._exit(code)


if __name__ == "__main__":
    main()
