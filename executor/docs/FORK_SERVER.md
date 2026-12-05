# Fork servers

Importing the scientific packages is slow: torch takes ~1 s of CPU time,
torch + torchvision ~2 s, scikit-learn ~0.8 s. Starting a new interpreter for
every case means paying that cost on every case that uses them.

A **fork server** (or *zygote*) is a long-running Python process that has
already imported those packages. To run a program, the executor has a process
forked from it and moved into the program's isolate sandbox. The program
starts with the packages already loaded, so its `import torch` is just a
dictionary lookup. Forking costs ~1.5 ms (light fork server) to ~15 ms
(heavy), against 1–2 s for importing.

Fork servers are used by every isolation level except `extra_high`, which
always starts a new interpreter and gives the most accurate measurements.
They can be turned off with `PYTHON_FORK_SERVER=off`. They also turn
themselves off when they can't work on the host (see
[Supervision and fallback](#supervision-and-fallback)). Without them, every
level runs as it did before fork servers existed: `high` then behaves like
`extra_high`.

- [Processes](#processes)
- [Running one program](#running-one-program)
- [Light and heavy fork servers](#light-and-heavy-fork-servers)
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
    subgraph fs ["Fork server: one per Python version and kind (light, heavy)"]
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
    exec -- "starts, supervises" --> zygote
    exec -- "isolate --run" --> proxy
    w1 -- "fork into the box's pid namespace" --> job
    exec -. "unix socket per job:<br/>job + the box's fds" .-> w1
    anchor -. "the box's fds<br/>(stdin socket)" .-> exec
```

- The **zygote** is started by the executor, imports its packages, freezes
  the garbage collector (`gc.freeze()`), opens a listening Unix socket and
  forks the workers. It never runs a job, so it stays in the same state for
  its whole life. It only restarts workers that die and reaps jobs whose
  worker died (it is their *child subreaper*).
- **Workers** share the zygote's memory copy-on-write: 16 workers of the
  heavy fork server add ~1 MiB each to its ~480 MiB. Each runs one job at a
  time. Having one worker per box lets forks run in parallel: forking a large
  process takes ~15 ms of copying page tables, paid by the process that forks.
  With a single forking process the heavy fork server could start only
  ~60 jobs per second.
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
    E->>W: connect#59; job JSON + the 8 fds (SCM_RIGHTS)
    W->>W: check the job (uid ≠ 0, namespaces ≠ its own)
    W->>W: setns(pid ns): its children go into the box's pid namespace
    W->>J: fork()
    W->>W: setns(own pid ns): reset
    J->>J: setns(ipc, uts, net, mnt), chroot(box root)
    J->>J: switch to the sandbox user, no_new_privs,<br/>check capabilities are gone
    J->>J: chdir /box, redirect stdio, set env,<br/>close all other fds, apply rlimits
    J-->>W: "ok" on the status pipe
    J->>J: run the program
    W->>W: enforce CPU and wall limits (polling /proc)
    J-->>W: exits (wait4: status, CPU time, peak RSS)
    W->>E: isolate-style metadata
    E->>A: close the socket
    A->>I: exits
    I->>I: ends the run: kills what's left in the box
    E->>E: copy outputs, isolate --cleanup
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

## Light and heavy fork servers

Forking costs time proportional to the memory a process has mapped, and a
forked program's reported memory includes everything it inherited. So there
are two fork servers per Python version:

| Kind | Pre-imports | RSS | Fork + exit of a trivial job |
|---|---|---|---|
| light | pytest, its built-in and installed plugins, and the stdlib modules they use | ~30 MiB | ~1.5 ms |
| heavy | the above plus numpy, pandas, scipy, scikit-learn, opencv, matplotlib, torch, torchvision and their common submodules | ~480 MiB | ~15 ms |

The full lists are `LIGHT_PACKAGES` and `HEAVY_PACKAGES` in
`fork_server.py`, plus pytest's plugins (`preimport_pytest_plugins`: its
`default_plugins` and the `pytest11` entry points, so new plugins are picked
up). `import pytest` alone doesn't import those plugins: every `pytest.main`
would, which took ~0.1 s of CPU time per unit test. A package that fails to
import is skipped and logged at startup.

The executor picks the heavy fork server when the submission or a test script
contains one of the heavy packages' names as a word (`heavyImport` in
`src/handlers/python/forkserver.go`). The check is deliberately loose:

- A false match (e.g. a comment mentioning numpy) only costs a more expensive
  fork.
- Code that imports a heavy package in a way the check doesn't see (e.g.
  `__import__("tor" + "ch")`, or code read from stdin) still works. It runs in
  the light fork server and imports the package itself, as without fork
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
  exit.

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
- **The garbage collector is frozen** for the inherited objects
  (`gc.get_freeze_count() > 0`), so collections don't touch them.
- **The job isn't dumpable** (it switched users from root), so its
  `/proc/self/*` files belong to root. The program can still read its own
  `/proc/self/status`, `/proc/self/fd` and so on. Programs it `exec`s are
  dumpable again.

## Limits and measurements

isolate's own limits apply only to the anchor, so the worker and the job
enforce the program's limits themselves, the way isolate does without
cgroups:

| Limit | How |
|---|---|
| CPU time | The worker polls the job's CPU time in `/proc` (every 10 ms, backing off to 100 ms) and kills it with `SIGKILL` when it's over the limit. Also reported as `TLE` if the job finished over the limit, as isolate does. |
| Wall time | The worker, the same way. Backstop: isolate kills the anchor 2 s after the program's wall limit, which ends the run and kills the job. |
| Memory | `RLIMIT_AS`, like isolate. |
| Processes | `RLIMIT_NPROC` = the limit **+ 1**: it counts every process of the sandbox user, and the anchor is one of them. The program can start the same number of processes as under isolate (`TestForkServerProcessLimit`). |
| Open files, output size | `RLIMIT_NOFILE` (1024 if none), `RLIMIT_FSIZE`. |
| Other | `RLIMIT_STACK` unlimited, `RLIMIT_CORE` and `RLIMIT_MEMLOCK` 0, like isolate. |

Measurements come from the job's `wait4` resource usage:

- **`time`** doesn't include importing the pre-imported packages, so it is
  lower than in `extra_high` for code that uses them. It does include
  copy-on-write page faults and the job's exit: tearing down the inherited
  address space costs ~10 ms of CPU time in a heavy job, ~1 ms in a light one.
- **`memory`** (peak RSS) includes the inherited pages the job touched or
  that were resident when it was forked: ~27–29 MiB for a trivial light job,
  ~360–380 MiB for a heavy one. It says little about what the program itself
  used.
- **The memory limit** is an address-space limit, and the inherited address
  space counts: the heavy fork server has ~1.2 GiB mapped, which leaves
  ~0.8 GiB of the default 2 GiB limit for the program. Code that needs more
  must raise its limit.

Use `extra_high` when `time` and `memory` must be accurate.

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
  reach the executor through the worker's `wait4` and a pipe, not through
  files in the box, so the program can't forge them or redirect a write with
  a symlink.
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

`src/forkserver` starts the fork servers in the background at startup (the
executor serves requests meanwhile, without them) and supervises each one:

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
- **A worker that dies** is restarted by the zygote. Its job, if any, gets
  `IE`, and is killed when its run ends.
- **The zygote dying** kills its workers (`PR_SET_PDEATHSIG`). Their jobs get
  `IE`, and the supervisor restarts the fork server.
- `GET /health` shows each fork server's state:
  `{"status": "ok", "fork_servers": {"3.13": {"light": "ready", "heavy": "ready"}}}`.
- Logs: `forkserver: ...` messages (start time, packages that failed to
  import, restarts, why it was disabled) and the fork server's own output.

## Operations

- **Requirements.** The executor must run as root with `CAP_SYS_ADMIN` (as in
  the Docker image, where isolate needs it anyway). The anchor must be built
  (`gcc -static -O2 -o anchor helpers/anchor/anchor.c`) and installed in a
  directory visible inside the sandbox, at `PYTHON_FORK_SERVER_ANCHOR`
  (default `/usr/local/libexec/nextgen-executor/anchor`). The Docker image
  does both. Without it, the fork servers turn themselves off. The seccomp profile must
  allow `setns`, `chroot`, `pidfd_open` and `close_range` (the provided
  `docker/seccomp.json` does). No AppArmor rule is needed beyond what isolate
  needs.
- **Run an init as PID 1** (`init: true` in compose, or `docker run
  --init`). If a fork server dies while it runs jobs, those jobs are
  re-parented to PID 1. The executor doesn't reap processes it didn't start,
  and a job left as a zombie keeps its box's pid namespace, and isolate,
  from finishing the run until isolate's own timeout.
- **Memory.** One light (~30 MiB) and one heavy (~480 MiB) fork server per
  Python version, with workers sharing their memory. Jobs then use what they
  allocate themselves, plus the pages they modify.
- **Startup.** The heavy fork server takes ~5 s of CPU time to import its
  packages (`PYTHON_FORK_SERVER_START_TIMEOUT`, default 120 s, bounds it).
  Requests are served meanwhile, without it.
- **Configuration.** `PYTHON_FORK_SERVER` (`on`/`off`),
  `PYTHON_FORK_SERVER_SCRIPT`, `PYTHON_FORK_SERVER_ANCHOR`,
  `PYTHON_FORK_SERVER_START_TIMEOUT`. See the
  README's [Configuration](../README.md#configuration).
- **Upgrading packages.** The fork servers import packages once, at startup:
  restart the executor after installing or upgrading packages.

## Performance

Measured with the [benchmark](../README.md#benchmarking)
(`-config off:EXECUTOR_FORK_SERVER=off -config on`; the run is
`bench/results/docs.json`):
the Docker image on a 24-thread machine (Ryzen 9 3900X, WSL2),
`CONCURRENT_EXEC_LIMIT=16`, with fork servers off (the behaviour before they
existed) and on.

**Throughput.** Each request has one set, sent by a fixed number of clients
that each send their next request as soon as the previous one returns:

- **simple**: a two-sum solution, 10 cases per request, 32 clients;
- **complex**: a small torch training loop (`torch.nn.Linear`, 100 SGD
  steps), 5 cases per request, 8 clients.

| Set | Level | Requests/s, off → on | CPU time per case, off → on | Memory per case, off → on |
|---|---|---|---|---|
| simple stdio | `medium` | 225 → 236 | 0.002 → 0.003 s | 9 → 27 MiB |
| | `high` | 61 → 67 | 0.016 → 0.007 s | 9 → 27 MiB |
| | `extra_high` | 61 → 61 | 0.016 → 0.016 s | 9 → 9 MiB |
| complex stdio | `medium` | 2.2 → 29.1 | 1.41 → 0.063 s | 254 → 380 MiB |
| | `high` | 0.7 → 20.3 | 3.61 → 0.13 s | 308 → 381 MiB |
| | `extra_high` | 0.8 → 0.8 | 3.59 → 3.58 s | 308 → 308 MiB |
| simple unit | `low` | 45 → 139 | — | 34 → 29 MiB |
| | `medium` | 18.9 → 22.9 | 0.095 → 0.096 s | 27 → 29 MiB |
| | `high` | 5.0 → 20.1 | 0.31 → 0.066 s | 33 → 29 MiB |
| | `extra_high` | 5.0 → 5.0 | 0.31 → 0.31 s | 33 → 33 MiB |
| complex unit | `low` | 2.4 → 26.8 | 0.19 → 0.026 s | 318 → 382 MiB |
| | `medium` | 1.8 → 18.8 | 1.75 → 0.15 s | 262 → 382 MiB |
| | `high` | 0.7 → 13.9 | 4.51 → 0.20 s | 317 → 382 MiB |
| | `extra_high` | 0.7 → 0.7 | 4.47 → 4.46 s | 318 → 318 MiB |

(In unit `low`, `time` is pytest's wall-clock duration of each test, not
CPU time.)

- `extra_high` doesn't change (it never uses fork servers), which shows the
  measurements are comparable.
- **Code that imports nothing heavy gets a bit faster.** It runs in the light
  fork server: the anchor and a ~1.5 ms fork replace starting an interpreter.
  In unit sets it doesn't pay for importing pytest and its plugins either.
- **Code using torch gets 10–30× more throughput** in `low`, `medium` and
  `high`, mostly from not importing torch in every case (CPU time per case
  drops from 1.4–4.5 s to 0.03–0.20 s). Without fork servers, CPU time per
  case goes *up* with load (3.6 s, against 1.2 s for a case importing torch
  on an idle machine, below): with every box importing torch at once, the
  cores are saturated.
- **Unit tests cost more than stdio cases** even when trivial: `medium` and
  `high` run a whole `pytest.main` per test. With everything pre-imported,
  that is still ~0.04 s of CPU time idle, ~0.07 s under load (registering
  plugins, configuration, collecting fixtures, and two `gc.collect()` calls
  by pytest's unraisable-exception plugin), against ~0.004–0.007 s for a
  trivial stdio case.
- Response times aren't comparable between simple and complex rows: the
  simple runs keep 32 × 10 cases in flight for 16 boxes, the complex ones
  8 × 5, so simple requests mostly wait in the queue.

**Response time.** One request at a time on an idle executor (median of 5–20
requests):

| Request | Level | Response time, off → on | CPU time per case, off → on | Memory per case, off → on |
|---|---|---|---|---|
| 1 trivial stdio case | `medium` | 0.033 → 0.020 s | 0.001 → 0.002 s | 9 → 27 MiB |
| | `high` | 0.017 → 0.013 s | 0.010 → 0.004 s | 9 → 27 MiB |
| | `extra_high` | 0.017 → 0.017 s | 0.010 → 0.010 s | 9 → 9 MiB |
| 1 trivial unit test | `low` | 0.19 → 0.056 s | — | 34 → 29 MiB |
| | `medium` | 0.17 → 0.061 s | 0.039 → 0.039 s | 27 → 29 MiB |
| | `high` | 0.18 → 0.049 s | 0.17 → 0.039 s | 33 → 29 MiB |
| | `extra_high` | 0.18 → 0.18 s | 0.18 → 0.17 s | 33 → 33 MiB |
| 1 case importing torch | `extra_high` | 1.17 → 1.17 s | 1.17 → 1.16 s | 222 → 222 MiB |
| 64 cases importing numpy | `medium` | 0.12 → 0.65 s | 0.001 → 0.013 s | 17 → 359 MiB |
| 64 cases importing pandas | `medium` | 0.31 → 0.64 s | 0.003 → 0.012 s | 48 → 359 MiB |
| 64 cases importing sklearn | `medium` | 0.93 → 0.64 s | 0.005 → 0.012 s | 97 → 359 MiB |
| 64 cases importing torch | `medium` | 1.17 → 0.66 s | 0.005 → 0.012 s | 151 → 359 MiB |
| 256 trivial cases | `high` | 0.44 → 0.40 s | 0.015 → 0.007 s | 9 → 27 MiB |
| 4 sets of 256 trivial cases | `medium` | 0.19 → 0.29 s | 0.001 → 0.003 s | 9 → 27 MiB |
| 64 trivial cases | `medium` | 0.070 → 0.077 s | 0.001 → 0.002 s | 9 → 27 MiB |

- **A single trivial request is faster at every level but `extra_high`**,
  and a trivial unit test 3–4× faster.
- **Large `medium` batches get slower.** The batch runner, forked from a fork
  server, forks every case itself, one after the other, and forking costs
  time proportional to its mapped memory. From the heavy fork server
  (~10 ms per fork), a 64-case batch takes ~0.65 s whatever it imports:
  faster than importing sklearn or torch once (0.9–1.2 s), but 5× slower for
  numpy, whose import is cheaper than the forks. From the light one, 1024
  trivial cases take 0.29 s instead of 0.19 s.

Run-to-run noise between identical runs is within ±4 % for most scenarios.
It's larger for complex `medium` sets without fork servers (up to ±35 %:
each request's batch runner imports torch while the others compete for the
CPU) and for the 64-case `medium` batches with fork servers (±10 %).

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
