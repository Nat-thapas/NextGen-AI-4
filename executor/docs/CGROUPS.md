# Control groups: a stopped experiment

This branch (`executor-cgroups`) limits and measures every sandbox with cgroup
v2 instead of rlimits. It works and its tests pass, but it was **stopped on
2026-12-17 and not merged**: per-case cgroups make `medium` batches of simple
stdio code, one of the most common uses, 20–25 % slower, and every way around
that was either ineffective or a worse trade-off than not using control
groups at all. `main` keeps the rlimit-based limits.

This page records what was built, what was measured, and what to try if a
feature ever needs control groups (e.g. a limit on all of a program's
processes together, a real memory limit or a CPUs limit).

- [Why control groups](#why-control-groups)
- [What the branch does](#what-the-branch-does)
- [Measurements](#measurements)
- [Why it was stopped](#why-it-was-stopped)
- [If you revisit it](#if-you-revisit-it)
- [Kernel and isolate details learned](#kernel-and-isolate-details-learned)

## Why control groups

Without control groups, the limits are per process and approximate:

- `memory` is an address-space limit (`RLIMIT_AS`), far above what programs
  actually use (torch reserves ~1 GiB), and doesn't cover the program's other
  processes or the files it writes to a tmpfs box.
- `processes` is `RLIMIT_NPROC`, which counts every process of the sandbox
  user; in `medium`, cases effectively can't start threads or processes.
- CPU time is the main process's; nothing limits how many CPUs a program's
  processes use at once.
- Reported `memory` (peak RSS) includes the pages a program inherits from a
  fork server: ~13 MiB for trivial code, ~360–380 MiB with torch.

Two earlier reasons not to use control groups no longer held: cgroup v2 works
under WSL2 (`isolate-check-environment` passes, and the limits behave), and
isolate's own `--cg` costs 0–3 % per run.

## What the branch does

The README's [Control groups](../README.md#control-groups) section and
[FORK_SERVER.md § Limits and measurements](FORK_SERVER.md#limits-and-measurements)
describe the mechanics; `src/sandbox/cgroup.go` has the details. In short:

- **API changes:** `memory` limits actual memory (all processes, tmpfs files,
  swap off; over it the OOM killer stops the program: `MLE`); reported
  `memory` is the cgroup's peak (inherited pages don't count: a trivial torch
  job reports ~3 MiB); `time` and the CPU limit count all processes; new
  `cpus` limit (fractional, `cpu.max`); new defaults (case memory 512 MiB,
  cpus 1, max 4; set memory 4 GiB, cpus 8, max 16 GiB and 16); `GET /health`
  reports `"cgroup"`.
- **`ISOLATE_CGROUP=on|off`:** `off` is for development only (limits are
  approximated: `RLIMIT_AS` of `memory` + 2 GiB, peak RSS over `memory` is
  `MLE`).
- **Plain isolate runs** (`extra_high`, or no fork server) use `isolate --cg`;
  the executor writes `pids.max` and `cpu.max` to the box's cgroup.
- **Injected programs** (fork servers) have a cgroup of their own,
  `executor-<box id>`, which the job moves into before it runs anything; their
  boxes don't use isolate's cgroups. A `medium` batch also has a cgroup per
  case: the fork server opens each case's `cgroup.procs`, `cpu.stat` and
  `cgroup.kill` and the batch runner gets them as file descriptors (files,
  not directories, which could be used to leave the chroot), and moves each
  case into its cgroup.
- **Reuse:** program cgroups are kept between runs (Linux 6.12+, which can
  reset `memory.peak`); older kernels create and remove them per run.
- **Docker:** the entrypoint (`docker/entrypoint.sh`) delegates the
  container's own cgroups (`cgroup: private`) to isolate, remounting
  `/sys/fs/cgroup` read-write; `docker/apparmor-profile` allows that remount
  (never tested on an AppArmor host).
- **Tests:** `tests/cgroup_test.go`; the suite passes with control groups on
  (Docker container, with and without fork servers) and off.

## Measurements

All on WSL2 (kernel 6.18, 24 CPUs) with `go run ./bench`, comparing
`EXECUTOR_CGROUP=off` and `on` in the same session (`-config`), unless noted.

**First version** (a fresh cgroup per program and per case, created and
removed for every run):

| Scenario | Off | On |
|---|---|---|
| simple-stdio/medium | 340 req/s | 134 req/s (−60 %) |
| simple-stdio/high | 78 req/s | 59 req/s (−24 %) |
| simple-stdio/extra_high | 66 req/s | 60 req/s (−9 %) |
| trivial-64/medium | 0.038 s | 0.095 s |
| trivial-4x256/medium | 0.21 s | 0.66 s |
| trivial-256/high | 0.34 s | 0.45 s |

Creating and removing cgroups costs ~0.1 ms serially but 1–2 ms each with
16 runs at once (the kernel serializes them), and so does the first write to
a new cgroup; writing a limit to an existing cgroup stays at ~0.02 ms and
reading its stats ~0.1 ms. `cpu.max`, the CPU split between the executor and
the sandboxes, and isolate's `--cg` made no measurable difference.

**Final version** (cgroups reused; injected programs' boxes without
isolate's cgroups):

| Scenario | Off | On |
|---|---|---|
| simple-stdio/medium | 315–340 req/s | 253 req/s (−20–25 %) |
| simple-stdio/high | 77 req/s | 72 req/s (−6 %) |
| simple-stdio/extra_high | 65 req/s | 59 req/s (−9 %) |
| trivial-64/medium | 0.037 s | 0.055 s |
| trivial-4x256/medium | 0.21 s | 0.40 s |

The executor's own cgroup work is now ~3 ms per 64-case batch. What's left in
`medium` is in the kernel, while the cases start: `bench/cgroup_migration_sim.py`
runs 16 concurrent batches of 64 short children, with and without moving each
into its own cgroup:

| Machine | No move | Move, no controllers | Move, cpu+memory+pids |
|---|---|---|---|
| WSL2, 24 CPUs | 224–244 ms | 329–346 ms | 349–405 ms |
| Dev server (kernel 7.0) | 711 ms | 922 ms | 1048 ms |
| Dev server, `favordynmods` | 670 ms | 826 ms | 947 ms |

## Why it was stopped

Moving a process into a cgroup (writing to `cgroup.procs`) takes a global
lock that also excludes every fork and exit on the machine while it's held.
A `medium` batch moves each of its cases, so with many batches running at
once the moves and the cases' forks wait on each other: ~100 ms per batch of
64 in the simulation above, before any controller does anything.

- The `favordynmods` cgroup2 mount option, meant for frequent migrations,
  didn't help on the dev server (the difference is within run-to-run noise):
  it makes taking the lock cheaper, not the exclusion. It also can't be set
  from WSL (only from the root cgroup namespace) or from a container.
- Not giving cases their own cgroups (they would share the batch's, with
  per-case memory only checked after the run, and no threads or processes in
  cases) was judged worse than no control groups at all: more complexity for
  less.
- `extra_high` keeps a −9 % cost from isolate creating and removing the box's
  cgroup for every run, which the executor can't change.

## If you revisit it

- **Fork cases straight into their cgroups** with `clone3(CLONE_INTO_CGROUP)`,
  which skips the move (and its lock; the fork still takes the cgroup mutex,
  so measure first). Costs: Python has no `clone3`, so the batch runner would
  need a raw syscall wrapped in `PyOS_BeforeFork`/`PyOS_AfterFork_*`; it
  needs a cgroup directory fd, which must not let the runner leave its
  chroot: open it as a detached mount (`open_tree(OPEN_TREE_CLONE)` of the
  case's cgroup), whose `..` stays at its root; the kernel checks the move
  against the caller's credentials, so the case cgroups' `cgroup.procs` (and
  the batch cgroup's) would have to be writable by the sandbox user.
- **Use control groups only where they're cheap:** e.g. `high` (−6 %) and
  `extra_high` (−9 %), and keep rlimits for `medium`.
- **Only the batch's cgroup in `medium`** (no per-case cgroups): the set's
  limits become real limits, at the cost of per-case accuracy.
- Re-measure on the target hardware first: `bench/cgroup_migration_sim.py`
  (see its docstring) shows the move cost in under a minute, and
  `go run ./bench -compose -config off:EXECUTOR_CGROUP=off -config on:EXECUTOR_CGROUP=on`
  the overall cost.

## Kernel and isolate details learned

- **OOM kills** are counted (`oom_kill`) in the cgroup of the killed process
  and its ancestors' `memory.events`, whichever limit was hit; the limit
  being hit (`oom`) is counted in the cgroup whose limit it is
  (`memory.events.local`). A program in a leaf under the cgroup holding its
  limits has `oom_kill` 0 in the parent's `memory.events.local`.
- **`memory.peak`** can be reset only from Linux 6.12 (a write resets it for
  that open file only, and reads through the same file see the new peak);
  before, the file is read-only.
- **`memory.reclaim`** on a cgroup holding ~60 MiB of clean, unmapped page
  cache hung for minutes (WSL2 kernel 6.18); a cgroup left with memory is
  replaced instead.
- **Page cache** is charged to the cgroup of the first process to read the
  file, so a program's `memory` includes files it is the first to read, and
  that memory stays charged to its cgroup after it exits.
- **Child cgroups' kernel structures** (~80 KiB each on 24 CPUs, mostly
  per-CPU data) are charged to their parent's `memory.current`: a batch
  cgroup with 64 case cgroups is charged ~5–6 MiB with nothing running.
- **isolate** refuses to `--run`, `--init` or `--cleanup` a box in the other
  control group mode than the one it was initialized with ("initialized with
  an incompatible control group mode"); the executor cleans a box up in both
  modes and retries when `--init` fails.
- **Moving processes with a file opened by root:** the kernel checks a write
  to `cgroup.procs` against the credentials the file was opened with (Linux
  5.16+), which is how the batch runner, running as the sandbox user, moves
  its cases.
- **Docker:** a non-privileged container (the image's capabilities, seccomp
  and AppArmor profiles) with a private cgroup namespace can remount
  `/sys/fs/cgroup` read-write and delegate its own cgroups; the only AppArmor
  change needed is allowing that remount.
