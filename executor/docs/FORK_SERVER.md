# Fork servers

Importing the scientific packages is slow: torch takes ~1 s of CPU time,
torch + torchvision ~2 s, scikit-learn ~0.8 s. Starting a new interpreter for
every case means paying that cost on every case that uses them.

A **fork server** (or *zygote*) is a long-running Python process that has
already imported those packages. To run a program, the executor has a process
forked from it and moved into the program's isolate sandbox. The program
starts with the packages already loaded, so its `import torch` is just a
dictionary lookup. Forking costs ~1 ms (base fork server) to ~9 ms
(torch, with [huge pages](#huge-pages)), against 1–2 s for importing.

Fork servers are used by every isolation level except `extra_high`, which
always starts a new interpreter and gives the most accurate measurements.
They can be turned off with `PYTHON_FORK_SERVER=off`. They also turn
themselves off when they can't work on the host (see
[Supervision and fallback](#supervision-and-fallback)). Without them, every
level runs as it did before fork servers existed: `high` then behaves like
`extra_high`.

- [Processes](#processes)
- [Running one program](#running-one-program)
- [Fork server kinds](#fork-server-kinds)
- [What the program sees](#what-the-program-sees)
- [Limits and measurements](#limits-and-measurements)
- [Security](#security)
- [Supervision and fallback](#supervision-and-fallback)
- [Operations](#operations)
- [Performance](#performance)
- [isolate behaviour this relies on](#isolate-behaviour-this-relies-on)

Code: `helpers/python/fork_server.py` (the fork server),
`helpers/anchor/anchor.c` (the anchor), `src/forkserver/` (starting and
supervising the fork servers), `src/sandbox/inject.go` (running a program
through one) and `src/handlers/python/forkserver.go` (choosing a fork server,
and the startup probe).

---

## Processes

```mermaid
flowchart TB
    exec["Go executor (root)"]
    subgraph fs ["Fork server: one per Python version and kind (base, light, scientific, torch)"]
        zygote["zygote<br/>imports the packages, then only<br/>restarts workers and reaps orphans"]
        w1["worker 1"]
        w2["worker 2"]
        wn["worker N<br/>(N = CONCURRENT_EXEC_LIMIT)"]
        zygote -- fork --> w1
        zygote -- fork --> w2
        zygote -- fork --> wn
    end
    subgraph box ["isolate box (namespaces, chroot, sandbox user)"]
        proxy["isolate's init (pid 1)"]
        anchor["anchor<br/>(tiny static binary)"]
        job["job: the program<br/>(sandbox user)"]
        proxy --> anchor
    end
    exec -- "starts (base), supervises" --> zygote
    zygote -- "fork (next kind's zygote)" --> zygote
    exec -- "isolate --run" --> proxy
    w1 -- "fork into the box's pid namespace" --> job
    exec -. "unix socket per job:<br/>job + the box's fds" .-> w1
    anchor -. "the box's fds<br/>(stdin socket)" .-> exec
```

- The **zygotes** form a chain, one per kind (see
  [Fork server kinds](#fork-server-kinds)). The executor starts the base
  one. Each imports its packages, freezes the garbage collector
  (`gc.freeze()`), forks the next kind's zygote, then opens a listening Unix
  socket and forks the workers. The base zygote also prepares what every job
  would otherwise do again (see [Startup work done once](#startup-work-done-once)). The next zygote starts with everything the
  previous one imported, shared copy-on-write, and imports its own packages
  on top. A zygote never runs a job, so it stays in the same state for its
  whole life. It only restarts workers that die and reaps jobs whose worker
  died (it is their *child subreaper*).
- **Workers** share the zygote's memory copy-on-write: 16 workers of the
  torch fork server add ~1 MiB each to its ~420 MiB. Each runs one job at a
  time. Having one worker per box lets forks run in parallel: forking a large
  process takes milliseconds of copying page tables, paid by the process that
  forks. With a single forking process the torch fork server could start only
  ~60 jobs per second (before [huge pages](#huge-pages) halved that cost).
- The **anchor** is what isolate actually runs in the box, in place of the
  program: `helpers/anchor/anchor.c`, a static binary that starts in
  ~0.6 ms. (A Python anchor took ~16 ms, more than a whole trivial
  `python -IBu` run, and made trivial code ~40% slower than without fork
  servers.) It's installed under `/usr/local/libexec`, inside the `/usr` that
  isolate makes visible in the box.
- The **job** is a process forked by a worker. It joins the box and runs the
  program.

## Running one program

`sandbox.Execute` prepares the box as usual (files, mounts), then:

```mermaid
sequenceDiagram
    participant E as Executor
    participant I as isolate
    participant A as Anchor (in the box)
    participant W as Worker
    participant J as Job

    E->>E: socketpair()
    E->>I: isolate --run ... -- anchor<br/>(stdin = one end of the socketpair)
    I->>A: start in the box (namespaces, chroot, sandbox user)
    A->>A: prctl(PR_SET_DUMPABLE, 0)
    A->>E: uid, gid + fds: ipc, uts, net, pid, mnt ns,<br/>root directory, its stdout and stderr
    E->>E: create the program's cgroup, with its limits
    E->>W: connect#59; job JSON + the 8 fds (SCM_RIGHTS)
    W->>W: check the job (uid ≠ 0, namespaces ≠ its own),<br/>open the cgroup's files
    W->>W: setns(pid ns): its children go into the box's pid namespace
    W->>J: fork()
    W->>W: setns(own pid ns): reset
    J->>J: move into the program's cgroup
    J->>J: setns(ipc, uts, net, mnt), chroot(box root)
    J->>J: switch to the sandbox user, no_new_privs,<br/>check capabilities are gone
    J->>J: chdir /box, redirect stdio, set env,<br/>close all other fds, apply rlimits
    J-->>W: "ok" on the status pipe
    J->>J: run the program
    W->>W: enforce CPU and wall limits (polling /proc)
    J-->>W: exits (wait4: status)
    W->>E: isolate-style metadata
    E->>E: read the cgroup's CPU time, peak memory, OOM kills
    E->>A: close the socket
    A->>I: exits
    I->>I: ends the run: kills what's left in the box
    E->>E: remove the cgroup, copy outputs, isolate --cleanup
```

Details:

- **Why an anchor.** isolate builds the sandbox (namespaces, mounts, chroot,
  sandbox user) when it starts a program. A process created elsewhere can't
  be moved into it, but it can *join* it with `setns(2)`, given file
  descriptors for the box's namespaces. The anchor opens its own namespaces
  and root directory and sends them over its stdin, a Unix socket whose
  other end the executor holds. (Opening another process's
  `/proc/<pid>/ns/*` would need `CAP_SYS_PTRACE`, which the container
  doesn't have.)
- **The pid namespace** applies to a process's *children*: `setns` on a pid
  namespace only changes where the caller's future children are created. So
  the worker points its children at the box's pid namespace, forks, and
  resets it. The job is born inside the box's pid namespace, and the worker
  itself never enters the box.
- **One fork per job.** The worker is the job's parent, so it gets the job's
  exit status and resource usage from `wait4` and can kill it on timeout.
- **Ending the run.** The job runs as the box's sandbox user in the box's pid
  namespace. When the executor closes the anchor's socket, the anchor exits.
  isolate then ends the run, and the box's pid namespace with it: the kernel
  kills anything the program left behind (background processes and so on),
  as it does after a normal run.
- **Fallback in the same box.** If the job can't be started (no fork server,
  no anchor message, the worker refused the job...), nothing has run in the
  box yet. `Execute` then runs the normal command (`python -IBu ...`) in the
  same box with another `isolate --run`. A job that fails *after* it may have
  started gets `IE`, like any other sandbox failure.

## Fork server kinds

Forking costs time proportional to the memory a process has mapped, and a
forked program's reported memory includes everything it inherited. So there
are four fork servers per Python version, each with everything the previous
one has plus more:

| Kind | Pre-imports | RSS | Fork + exit of a trivial job |
|---|---|---|---|
| base | only the standard library modules the fork server itself uses | ~15 MiB | ~1 ms |
| light | the above plus pytest, its built-in plugins, pytest-json-report, the stdlib modules they use, and numpy | ~45 MiB | ~2 ms |
| scientific | the above plus pandas, scipy, scikit-learn, opencv, matplotlib and their common submodules | ~210 MiB | ~7 ms (~9 ms without huge pages) |
| torch | the above plus torch, torchvision and their common submodules | ~420 MiB | ~9 ms (~15–18 ms without huge pages) |

They form a chain of processes (see [Processes](#processes)): each zygote is
forked from the previous one after its imports. So they share the memory of
what they have in common, and the four together take ~600 MiB (PSS, with
their workers), against ~545 MiB for the two independent light and heavy
fork servers there were before.

The kinds are chosen for two kinds of load:

- **Many trivial stdio cases** (algorithm problems, many users): they run in
  the base fork server, where a fork costs about half as much as with pytest
  and numpy loaded. That matters when the program itself runs for a few
  milliseconds, especially in `medium`, where the batch runner forks every
  case.
- **Fewer, heavier cases** (data science and machine learning problems):
  numpy is in the light fork server, as it adds only ~6 MiB and ~0.3 ms per
  fork, and unit tests always start from at least the light one, since
  pytest is needed anyway and costs ~0.03 s of CPU time per test. Code using
  the scientific packages or torch forks from larger processes, but saves
  their imports (0.1–2 s) instead.

The base kind imports nothing more than `fork_server.py` itself. The other
lists are `LIGHT_PACKAGES`, `SCIENTIFIC_PACKAGES` and
`TORCH_PACKAGES` in `fork_server.py`, plus pytest's built-in plugins
(`preimport_pytest_plugins`: its `default_plugins`; other installed plugins
aren't loaded, see [docs/API.md § Unit sets](API.md#unit-sets)).
`import pytest` alone doesn't import those plugins: every `pytest.main`
would, which took ~0.1 s of CPU time per unit test. A package that fails to import is skipped and logged at startup.

### Startup work done once

Besides the packages, the zygotes do some work once that every job would
otherwise repeat:

- **The batch runner is compiled and imported once.** The executor passes it
  with `--script /box/runner.py=<PYTHON_BATCH_RUNNER_SCRIPT>`. The base zygote
  compiles it and runs its module body (not its main code), which imports
  the modules it uses. A job whose program is `/box/runner.py` with the same
  content runs the compiled code instead of compiling it again: that took
  ~3.6 ms per `medium` or `low` batch, plus ~1.5 ms of imports in the base
  fork server.
- **The compiler is warmed up.** CPython sets part of the compiler up on the
  first `compile()` in a process. The base zygote imports everything from
  `.pyc` files, so without a warm-up compile every job's first compile
  (its program) touched ~80 more memory pages, ~0.9 ms of copy-on-write
  faults.
- **torch's library finalizers are skipped at exit** (see
  [What the program sees](#what-the-program-sees)).
- **The memory is collapsed into huge pages** (see [Huge pages](#huge-pages)).

### Huge pages

`fork()` copies the page tables of the memory the zygote has written to
(which is nearly all of its memory: ~350 of the torch zygote's ~420 MiB is
anonymous), and the job's exit tears them down again. That's one entry per
4 KiB page, but only one per 2 MiB transparent huge page (THP). So with
`PYTHON_FORK_SERVER_HUGE_PAGES=on` (the default), each zygote asks the kernel
to back its memory with huge pages after its imports, before it forks
anything (`collapse_huge_pages` in `fork_server.py`):

- **How.** `madvise(MADV_COLLAPSE)` (Linux 6.1+) on each 2 MiB range of its
  private writable anonymous memory (the heap and nameless mappings). This
  works whatever the system-wide THP setting is, unless it is `never`, and
  doesn't change it: memory allocated later, in the zygote or in jobs, stays
  in 4 KiB pages, and khugepaged doesn't scan the fork servers. Nothing on
  the host needs to change.
- **What gets collapsed.** ~260 MiB of the torch zygote (with what it
  inherits from the scientific one), ~60 MiB of the scientific one, a few
  MiB of the base and light ones: the rest is in mappings smaller than a huge
  page, or in ranges too sparsely used. The kernel refuses ranges with no
  page written since the last fork, so each zygote leaves the memory it
  inherited as the previous one left it, and doesn't copy it.
- **Effect.** The fork and exit of a trivial torch job take ~9 ms instead of
  ~15–18 ms (the exit's share, counted in the job's `time`, ~4 ms instead of
  ~10 ms), and ~7 ms instead of ~9 ms for a scientific job. Base and light
  jobs don't change. This matters most in `medium`, where the batch runner
  forks every case: 64 torch cases take ~0.20 s instead of ~0.31 s (see
  [Performance](#performance)).
- **Cost.** A job's first write to a huge page splits it into 4 KiB pages,
  in the job only (the zygote and the other jobs keep the huge page), and
  copies only the 4 KiB page written, as without huge pages. The split costs
  a little more than an ordinary copy-on-write fault, which is why code that
  touches much of the inherited memory gains less than a trivial job. The
  collapse takes ~0.2 s of the torch zygote's startup. The fork servers'
  total memory (PSS) didn't change measurably, and a job's reported
  `memory` is ~1–2 MiB higher.
- **When it doesn't work** (an older kernel, THP set to `never`, no free
  2 MiB blocks of physical memory), the ranges just stay in 4 KiB pages and
  everything works as with `off`. The ready message logged at startup
  (`forkserver: started ... hugePages=<bytes>`) shows how much each zygote
  got.
- **Smaller huge pages on the host.** Separately from this, turning on
  multi-size THP (16–64 KiB pages) on the host gave 3–23 % more throughput
  (most sets 5–14 %), with or without fork servers, on the server it was
  tested on.
  It's a host setting, not something the executor does; see
  [docker/README.md § Host tuning](../docker/README.md#host-tuning-multi-size-thp).

The executor picks the lightest kind that has every package the submission
and the test scripts mention: torch when one of them contains `torch` or
`torchvision` as a word, scientific for `pandas`, `scipy`, `sklearn`, `cv2`
or `matplotlib`, light for `numpy` and for every unit test set, base
otherwise (`forkServerKind` in `src/handlers/python/forkserver.go`). If that kind isn't ready, a heavier one
that is ready is used. The check is deliberately loose:

- A false match (e.g. a comment mentioning torch) only costs a more expensive
  fork.
- Code that imports a package in a way the check doesn't see (e.g.
  `__import__("tor" + "ch")`, or code read from stdin) still works. It runs in
  a lighter fork server and imports the package itself, as without fork
  servers.

## What the program sees

The job reproduces what `python -IBu <args>` would set up in the same box:

- `sys.argv`, `__name__ == "__main__"`, `__file__` (`/box/submission.py`),
  `sys.path` (no script directory, because of `-I`), `sys.flags`, the working
  directory `/box`, stdin and stdout/stderr;
- the environment: exactly the request's variables plus what isolate and
  Python add (`LIBC_FATAL_STDERR_`, `LC_CTYPE`);
- the rlimits isolate sets (see below);
- the traceback of an uncaught exception, exit codes (including
  `sys.exit(...)`), `atexit` handlers and waiting for non-daemon threads at
  exit (except for the torch finalizers below).

`TestForkServerFidelity` compares these between `high` and `extra_high`.

What differs from a new interpreter:

- **The pre-imported modules are already in `sys.modules`.** Their import-time
  side effects and warnings happened once, in the fork server. Code that
  checks `sys.modules` can tell.
- **Shared state from the fork server.** All jobs share the fork server's
  hash seed (`hash()` of strings is the same in every job) and memory layout
  (addresses, ASLR offsets). Random generators are reseeded in each job:
  Python's `random` reseeds itself after `fork()`, and the job reseeds
  numpy's global generator (some pre-imports, e.g. pandas, seed it). torch's
  default generator is deterministic in every process anyway.
- **torch's library finalizers don't run at exit.** Importing torch
  registers ~200 `weakref.finalize` objects that unregister its operator
  libraries when the interpreter exits. In the torch fork server they are
  marked not to run at exit: they did nothing useful in a process about to
  exit, and took ~33 ms of CPU time in every job, counted in its `time`. The
  batch runner does the same when it imports torch itself. Finalizers created
  by the program still run.
- **The garbage collector is frozen** for the inherited objects
  (`gc.get_freeze_count() > 0`), so collections don't touch them.
- **The job isn't dumpable** (it switched users from root), so its
  `/proc/self/*` files belong to root. The program can still read its own
  `/proc/self/status`, `/proc/self/fd` and so on. Programs it `exec`s are
  dumpable again.

## Limits and measurements

isolate's own limits apply only to the anchor, and the box doesn't use
isolate's control groups. With control groups on (`ISOLATE_CGROUP=on`, the
default, see the README's [Control groups](../README.md#control-groups)), the
program has a cgroup of its own, `<isolate's cg_root>/executor-<box id>`,
with the program's limits, and the program runs in its leaf, `program`. The
executor passes the leaf's path in the job. The worker opens its
`cgroup.procs` and `cpu.stat`, and the job writes itself into `cgroup.procs`
before anything else, while it's still root: from then on, everything it and
its children do counts in the cgroup.

The cgroups are kept for the box's next program (Linux 6.12+; see the
README), so their counters carry on from earlier runs: the worker reads the
leaf's CPU time before the job starts and counts from there, and the
executor does the same for the CPU time, peak memory (resetting it) and OOM
kills it reports.

| Limit | How |
|---|---|
| CPU time | The worker polls the CPU time of the program's cgroup, all its processes, in `cpu.stat` (every 10 ms, backing off to 100 ms) and kills the job with `SIGKILL` when it's over the limit. Also reported as `TLE` if the job finished over the limit, as isolate does. |
| Wall time | The worker, the same way. Backstop: isolate kills the anchor 2 s after the program's wall limit, which ends the run and kills the job. |
| Memory | The cgroup's `memory.max`, with `memory.swap.max` 0. |
| Processes | The cgroup's `pids.max`. |
| CPUs | The cgroup's `cpu.max`. |
| Open files, output size | `RLIMIT_NOFILE` (1024 if none), `RLIMIT_FSIZE`. |
| Other | `RLIMIT_STACK` unlimited, `RLIMIT_CORE` and `RLIMIT_MEMLOCK` 0, like isolate. |

A `medium` batch runner gets a cgroup for each case too, `case-<i>`, next to
its `program` leaf, inside the cgroup that holds the set's limits.
The worker opens each case cgroup's `cgroup.procs`, `cpu.stat` and
`cgroup.kill`, and the job passes them to the program as file descriptors 3,
4, 5, … (with their count in `NEXTGEN_AI_CASE_CGROUPS`). The runner moves each
case into its cgroup before the case runs anything, watches its CPU time in
its `cpu.stat`, and kills it with everything it started through its
`cgroup.kill`. It reads each case's CPU time before forking it, and counts
from there. The set-level CPU limit applies to the `program` leaf only.

Measurements: the executor reads the program's cgroup (and each case's)
after the job exits, before it removes the cgroup.

- **`time`** is the CPU time of the program's processes. It doesn't include
  importing the pre-imported packages, so it is lower than in `extra_high`
  for code that uses them. It does include copy-on-write page faults and the
  job's exit: tearing down the inherited address space costs ~4 ms of CPU
  time in a torch job (~10 ms without [huge pages](#huge-pages)), ~1 ms in a
  base or light one.
- **`memory`** is the cgroup's peak (`memory.peak`). Pages inherited from the
  fork server stay charged to the fork server: only what the job allocated,
  or copied by writing to an inherited page, counts. A trivial job reports
  ~1–4 MiB whichever fork server it came from. The memory limit counts the
  same, so code using torch has the whole limit for itself.
- **`MLE`** comes from the cgroup's OOM kills (`memory.events`).

Without control groups (`ISOLATE_CGROUP=off`, development only), the job
gets the rlimits isolate would set instead: `RLIMIT_AS` of the memory limit
plus 2 GiB, `RLIMIT_NPROC` of the processes limit **+ 1** (it counts every
process of the sandbox user, and the anchor is one of them), no CPUs limit.
`time` and `memory` then come from the job's `wait4` resource usage: `memory`
is its peak RSS, which includes the inherited pages it touched or that were
resident when it was forked (~13 MiB for a trivial base job, ~360–380 MiB for
a torch one).

`extra_high` still gives the most accurate `time` and `memory` for code that
imports packages: it pays for the imports itself.

## Security

The fork server runs as root with `CAP_SYS_ADMIN` (it needs it for `setns`),
and every job comes from it. A program must not be able to use that to get
out of its sandbox. How that's ensured:

- **No user code ever runs as root or outside a box.** The zygote and the
  workers run only the executor's code. The job switches to the box's
  sandbox user (`setgroups([])`, `setresgid`, `setresuid`) before running
  anything of the user's. Switching away from root clears all capabilities,
  and the job checks that `CapPrm`, `CapEff` and `CapAmb` are empty and fails
  otherwise. It also sets `no_new_privs`.
- **The job is fully inside the box before it runs the program.** It is born
  in the box's pid namespace, joins its ipc, uts, net and mount namespaces,
  and chroots to the box's root directory (as given by the anchor). After
  `chdir("/box")` it has no reference to anything outside. Its own children
  are created in the box's pid namespace too (the worker resets its pid
  namespace only in itself, never in the job).
- **Nothing is inherited.** The job closes every file descriptor except
  stdin, stdout and stderr (the fork server's sockets, the box's namespace
  fds, the status pipe). It replaces the whole environment with the
  request's. It tries to join a new session keyring, so it doesn't keep the
  fork server's (the executor's seccomp profile blocks `keyctl` anyway).
- **No root process inside the box.** The worker stays in its own namespaces
  and only waits for the job. User code can't see it or signal it: it's
  outside the box's pid namespace and runs as a different user.
- **The anchor can't be used by the program.** It runs as the same sandbox
  user as the program, so it makes itself non-dumpable first: the program
  can't `ptrace` it or open its file descriptors through `/proc`. Its
  `RLIMIT_NPROC` is 1, so it couldn't start processes even if it were made
  to. It sends its message before any user code runs, and nothing it says
  afterwards is read. A program that kills the anchor only ends its own run.
- **Jobs are checked.** The worker refuses a job that would run as uid 0 or
  as the fork server's own user, or whose ipc, net, pid or mount namespace,
  or root directory, is the fork server's own. So even a bug elsewhere
  couldn't run a job outside a box.
- **Results never go through the box.** The job's status and measurements
  reach the executor through the worker's `wait4`, a pipe and the cgroup
  files, not through files in the box, so the program can't forge them or
  redirect a write with a symlink.
- **Cgroups.** The job moves into the program's cgroup while still root,
  and closes its `cgroup.procs` before anything of the user's runs. Only a
  `medium` batch runner keeps file descriptors: its cases' `cgroup.procs`,
  `cpu.stat` and `cgroup.kill`, opened by the worker. They are files, not
  directories, so they can't be used to reach anything else (a directory
  descriptor from outside the chroot could be used to leave it). The kernel
  checks a move into a cgroup against the credentials the file was opened
  with (Linux 5.16+), so the runner can move its cases although it runs as
  the sandbox user, and only between the cgroups of its own batch (and
  processes of its own box: it resolves pids in the box's pid namespace).
  Each case closes all of them before running anything. The batch's own
  limits (its cgroup's files) are never opened for it, so nothing in the box
  can raise them. The runner and the cases are non-dumpable (forked from a
  job that switched users), so a case can't take the runner's descriptors
  through `/proc` or `ptrace`.
- **Startup probe.** Every time a fork server starts, the executor runs a
  probe job through it (without falling back) and disables the fork server
  unless the probe reports, from inside the box: not root, no capabilities,
  `no_new_privs` set, working directory `/box`, none of the box root, temp
  directory, file cache or fork server sockets visible, at most 3 processes
  visible (isolate's init, the anchor, itself), children created in the
  same pid namespace, only stdin/stdout/stderr open, and the pre-imported
  packages present. `TestForkServerSandboxed` checks the same and more from a
  request.

The trade-off: all jobs of a fork server share its memory layout (ASLR
offsets, stack canaries) and hash seed, as do Android's zygote processes.
This would only matter to an exploit of a memory-corruption bug in another
job's process, and other jobs run as other users in other namespaces.

## Supervision and fallback

`src/forkserver` starts each Python version's chain of fork servers in the
background at startup (the executor serves requests meanwhile, without them)
and supervises it. Each fork server has its own state:

```mermaid
stateDiagram-v2
    [*] --> starting
    starting --> ready: ready message + probe passed
    starting --> disabled: probe failed
    starting --> restarting: exited or not ready in time
    ready --> restarting: exited, or 3 jobs in a row failed to start
    restarting --> starting: after a backoff (1 s, 2 s, 4 s, ... max 30 s)
    restarting --> disabled: 5 failures in a row
    disabled --> [*]
```

- **Only `ready` fork servers are used.** In any other state, programs start
  a new interpreter, as in `extra_high`.
- **`disabled` lasts until the executor restarts.** A probe failure disables
  at once, since it means the setup is wrong (e.g. a security profile blocks
  `setns`), not that something crashed. The failure count resets after a
  fork server has been running for 10 minutes.
- **Not running as root, or no anchor binary,** disables the fork servers at
  startup without starting them (`setns` needs `CAP_SYS_ADMIN`). This is the case for a
  local setup with setuid isolate: everything works, just without fork
  servers.
- **Restarts are for the whole chain:** when any zygote dies, or any fork
  server fails to start 3 jobs in a row, all of them become `restarting` and
  start again together. The chain takes ~4 s to be ready again (base and light after
  ~0.2 s). The failure count is the chain's too, so 5 failures in a row
  disable them all.
- **A zygote that refuses to serve** (more than one thread after importing,
  which would make forking unsafe) is disabled with the kinds forked from it,
  without affecting the lighter ones.
- **A worker that dies** is restarted by its zygote. Its job, if any, gets
  `IE`, and is killed when its run ends.
- **A zygote dying** kills its workers and the next kind's zygote
  (`PR_SET_PDEATHSIG`), and the previous kind's zygote exits when it sees it
  die. Their jobs get `IE`, and the supervisor restarts the chain.
- `GET /health` shows each fork server's state:
  `{"status": "ok", "fork_servers": {"3.13": {"base": "ready", "light": "ready", "scientific": "ready", "torch": "ready"}}}`.
- Logs: `forkserver: ...` messages (start time, packages that failed to
  import, restarts, why it was disabled) and the fork server's own output.

## Operations

- **Requirements.** The executor must run as root with `CAP_SYS_ADMIN` (as in
  the Docker image, where isolate needs it anyway). The anchor must be built
  (`gcc -static -O2 -o anchor helpers/anchor/anchor.c`) and installed in a
  directory visible inside the sandbox, at `PYTHON_FORK_SERVER_ANCHOR`
  (default `/usr/local/libexec/nextgen-ai-executor/anchor`). The Docker image
  does both. Without it, the fork servers turn themselves off. The seccomp profile must
  allow `setns`, `chroot`, `pidfd_open` and `close_range`, and `madvise` for
  [huge pages](#huge-pages) (the provided `docker/seccomp.json` does).
  With control groups on, the cgroup v2 filesystem must be writable by the
  executor and the fork servers (root), as the Docker image's entrypoint
  arranges.
  Huge pages also need Linux 6.1 or later, with THP not set to `never` in
  `/sys/kernel/mm/transparent_hugepage/enabled`. No AppArmor rule is needed beyond what isolate
  needs.
- **Run an init as PID 1** (`init: true` in compose, or `docker run
  --init`). If a fork server dies while it runs jobs, those jobs are
  re-parented to PID 1. The executor doesn't reap processes it didn't start,
  and a job left as a zombie keeps its box's pid namespace, and isolate,
  from finishing the run until isolate's own timeout.
- **Memory.** One chain of base, light, scientific and torch fork servers (~600 MiB in all) per
  Python version, with workers sharing their memory. Jobs then use what they
  allocate themselves, plus the pages they modify.
- **Startup.** The fork servers become ready one after the other: base and light after
  ~0.2 s, scientific ~1.4 s later, torch ~2.3 s after that.
  `PYTHON_FORK_SERVER_START_TIMEOUT` (default 120 s) bounds how long the
  whole chain may take. Requests are served meanwhile, by the lightest ready
  fork server that has their packages, or without one.
- **Configuration.** `PYTHON_FORK_SERVER` (`on`/`off`),
  `PYTHON_FORK_SERVER_HUGE_PAGES` (`on`/`off`), `PYTHON_FORK_SERVER_SCRIPT`, `PYTHON_FORK_SERVER_ANCHOR`,
  `PYTHON_FORK_SERVER_START_TIMEOUT`. See the
  README's [Configuration](../README.md#configuration).
- **Upgrading packages.** The fork servers import packages once, at startup:
  restart the executor after installing or upgrading packages.

## Performance

Measured with the [benchmark](../README.md#benchmarking)
(`-config off:EXECUTOR_FORK_SERVER=off -config on`; the run is
`bench/results/docs.json`):
the Docker image on a 24-thread machine (Ryzen 9 3900X, WSL2, not tuned for
benchmarking), `CONCURRENT_EXEC_LIMIT=16`, with fork servers off (the
behaviour before they existed) and on (with [huge pages](#huge-pages), the
default). The same run also had fork servers on with huge pages off; that
comparison is at the [end of this section](#huge-pages-on-and-off).

**Throughput.** Each request has one set, sent by a fixed number of clients
that each send their next request as soon as the previous one returns:

- **simple**: a two-sum solution, 10 cases per request, 32 clients;
- **complex**: a small torch training loop (`torch.nn.Linear`, 100 SGD
  steps), 5 cases per request, 8 clients.

| Set | Level | Requests/s, off → on | CPU time per case, off → on | Memory per case, off → on |
|---|---|---|---|---|
| simple stdio | `medium` | 223 → 333 | 0.001 → 0.002 s | 10 → 14 MiB |
| | `high` | 62 → 77 | 0.015 → 0.004 s | 9 → 15 MiB |
| | `extra_high` | 62 → 62 | 0.015 → 0.016 s | 9 → 9 MiB |
| complex stdio | `medium` | 1.6 → 50 | 1.39 → 0.055 s | 254 → 382 MiB |
| | `high` | 0.7 → 41 | 4.07 → 0.057 s | 309 → 382 MiB |
| | `extra_high` | 0.7 → 0.7 | 3.62 → 3.64 s | 309 → 309 MiB |
| simple unit | `low` | 50 → 172 | — | 32 → 35 MiB |
| | `medium` | 21.8 → 28.2 | 0.072 → 0.073 s | 27 → 34 MiB |
| | `high` | 5.7 → 25.8 | 0.26 → 0.047 s | 31 → 35 MiB |
| | `extra_high` | 5.9 → 5.6 | 0.26 → 0.26 s | 31 → 31 MiB |
| complex unit | `low` | 1.9 → 40 | 0.19 → 0.025 s | 316 → 383 MiB |
| | `medium` | 1.2 → 31 | 1.76 → 0.12 s | 262 → 383 MiB |
| | `high` | 0.6 → 25.4 | 4.42 → 0.10 s | 317 → 383 MiB |
| | `extra_high` | 0.6 → 0.5 | 4.46 → 4.41 s | 318 → 317 MiB |

(In unit `low`, `time` is pytest's wall-clock duration of each test, not
CPU time.)

- `extra_high` doesn't change (it never uses fork servers), which shows the
  measurements are comparable.
- **Code that imports nothing heavy gets faster.** Stdio code runs in the
  base fork server (unit tests in the light one): the anchor and a ~1 ms fork
  replace starting an interpreter. In `medium`, simple stdio sets get ~50 %
  more throughput, as the batch runner also starts without an interpreter,
  already compiled (see [Startup work done once](#startup-work-done-once)).
  In unit sets it doesn't pay for importing pytest and its plugins either.
- **Code using torch gets 21–59× more throughput** in `low`, `medium` and
  `high`, mostly from not importing torch in every case (CPU time per case
  drops from 1.4–4.4 s to 0.03–0.12 s). Without fork servers, CPU time per
  case goes *up* with load (up to 4.1 s, against 1.2 s for a case importing torch
  on an idle machine, below): with every box importing torch at once, the
  cores are saturated.
- **Unit tests cost more than stdio cases** even when trivial: `medium` and
  `high` run a whole `pytest.main` per test. With everything pre-imported
  and the unused plugins off, that is still ~0.03 s of CPU time idle,
  ~0.05 s under load (registering plugins, configuration, collecting
  fixtures, and two `gc.collect()` calls by pytest's unraisable-exception
  plugin), against ~0.002–0.004 s for a trivial stdio case.
- Response times aren't comparable between simple and complex rows: the
  simple runs keep 32 × 10 cases in flight for 16 boxes, the complex ones
  8 × 5, so simple requests mostly wait in the queue.

**Response time.** One request at a time on an idle executor (median of 3–10
requests):

| Request | Level | Response time, off → on | CPU time per case, off → on | Memory per case, off → on |
|---|---|---|---|---|
| 1 trivial stdio case | `medium` | 0.036 → 0.013 s | 0.001 → 0.000 s | 10 → 14 MiB |
| | `high` | 0.017 → 0.011 s | 0.010 → 0.002 s | 9 → 15 MiB |
| | `extra_high` | 0.017 → 0.017 s | 0.010 → 0.010 s | 9 → 9 MiB |
| 1 trivial unit test | `low` | 0.16 → 0.043 s | — | 32 → 35 MiB |
| | `medium` | 0.16 → 0.042 s | 0.028 → 0.027 s | 27 → 34 MiB |
| | `high` | 0.15 → 0.037 s | 0.14 → 0.028 s | 31 → 35 MiB |
| | `extra_high` | 0.16 → 0.15 s | 0.14 → 0.14 s | 31 → 31 MiB |
| 1 case importing torch | `extra_high` | 1.18 → 1.18 s | 1.17 → 1.16 s | 222 → 222 MiB |
| 64 cases importing numpy | `medium` | 0.11 → 0.049 s | 0.002 → 0.002 s | 17 → 32 MiB |
| 64 cases importing pandas | `medium` | 0.28 → 0.17 s | 0.004 → 0.008 s | 48 → 153 MiB |
| 64 cases importing sklearn | `medium` | 0.90 → 0.16 s | 0.007 → 0.008 s | 97 → 153 MiB |
| 64 cases importing torch | `medium` | 1.12 → 0.21 s | 0.007 → 0.009 s | 151 → 360 MiB |
| 256 trivial cases | `high` | 0.44 → 0.35 s | 0.016 → 0.004 s | 9 → 15 MiB |
| 4 sets of 256 trivial cases | `medium` | 0.21 → 0.22 s | 0.001 → 0.002 s | 10 → 14 MiB |
| 64 trivial cases | `medium` | 0.059 → 0.037 s | 0.001 → 0.001 s | 10 → 14 MiB |

- **A single trivial request is faster at every level but `extra_high`**,
  and a trivial unit test 3.5–4× faster.
- **Large `medium` batches pay for forking every case.** The batch runner,
  forked from a fork server, forks every case, and forking costs time
  proportional to the memory it inherited: ~0.5 ms from the base fork
  server, ~4 ms from the torch one (~8 ms without huge pages). Batches of
  more than 16 cases are forked in parallel groups of up to 16 (see the
  README's [Isolation levels](../README.md#isolation-levels)), which halved
  the 64-case torch batch (0.61 → 0.32 s) compared with forking every case
  one after the other, and huge pages took it to 0.21 s. It's now 5× faster
  than importing torch once without fork servers. From the scientific fork
  server a 64-case batch takes ~0.17 s, 1.6× faster than importing pandas
  and 5.5× faster than importing scikit-learn without fork servers. numpy
  and trivial batches are also faster than without fork servers. The cases'
  reported CPU time is a little higher than without fork servers (torch:
  0.007 → 0.009 s): each case starts with more inherited memory to copy on
  write and tear down.

Run-to-run noise between identical runs is within ±4 % for most scenarios.
It's larger for complex `medium` sets without fork servers (up to ±35 %:
each request's batch runner imports torch while the others compete for the
CPU), for the 64-case `medium` batches with fork servers (±10 %), and for
the latency scenarios with 3 requests (±10 %).

### Huge pages on and off

From the same run, fork servers on with `PYTHON_FORK_SERVER_HUGE_PAGES=off`
→ `on`, for the scenarios that changed by more than the noise. Everything
else (trivial code, which runs in the base and light fork servers, and
`extra_high`) was within ±4 %, except simple unit `medium` (26.2 → 28.2
requests/s), most likely noise: it runs in the light fork server, which has
almost no huge pages, and the previous run got 28.6 without them. An earlier
quick run alternating off, on, off, on gave the same results.

| Scenario | Level | off → on |
|---|---|---|
| complex stdio, requests/s | `medium` | 39 → 50 (+28 %) |
| | `high` | 33 → 41 (+24 %) |
| complex unit, requests/s | `low` | 37 → 40 (+8 %) |
| | `medium` | 26.0 → 31 (+19 %) |
| | `high` | 22.0 → 25.4 (+15 %) |
| 64 cases importing pandas, response time | `medium` | 0.19 → 0.17 s |
| 64 cases importing sklearn, response time | `medium` | 0.19 → 0.16 s |
| 64 cases importing torch, response time | `medium` | 0.31 → 0.21 s |

CPU time per torch case drops by 0.01 s in `high` (0.068 → 0.057 s in
complex stdio) and 0.007 s in a 64-case `medium` batch (0.016 → 0.009 s):
the exit's teardown of the inherited memory is cheaper. Memory per case is
1–2 MiB higher.

## isolate behaviour this relies on

Fork servers rely on isolate behaviour that isolate doesn't document as an
interface. The startup probe checks the parts that matter for security on
every start, and the fork servers disable themselves if it fails.

- **Joining a box with `setns`** while isolate runs a program in it, and
  isolate's box being made of an ipc, net, pid and mount namespace plus a
  chroot (isolate 2.7 shares the host's UTS namespace; joining it is
  harmless).
- **isolate passes the program's stdin through unchanged** when it isn't
  given `-i`. The anchor's stdin is the socket it sends the box's file
  descriptors over. (isolate deletes sockets, FIFOs and symlinks in the box
  when a run starts, so the socket can't be a file in the box.)
- **The run ends when the anchor exits**, and ending it kills every process
  in the box's pid namespace, including the job, which isn't a child of
  isolate's processes.
- **Running isolate `--run` twice in one box** (for the fallback), which
  isolate supports.
