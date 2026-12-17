# NextGen AI — Code Executor

A small HTTP service that runs **user-submitted Python code** inside the
[isolate](https://github.com/ioi/isolate) sandbox and returns judge-style
results (output, status, CPU time, memory). It is built with
[Go Fiber v3](https://github.com/gofiber/fiber) and is meant to sit behind
the NextGen AI backend, usually reached over a Unix socket.

It supports two kinds of tests:

- **Stdio tests**: run the submission as a script with a given stdin and
  capture stdout and stderr. The backend compares the output itself; this
  service does **not** check correctness.
- **Unit tests**: run small pytest snippets against the submission, which is
  imported as a module. Pass/fail is reported for each test.

Test sets and cases can come with **input files** (datasets, images, ...). The
files are kept in the executor's file cache and referenced by their SHA-256
hash, so they aren't sent again with every submission. They get into the cache
by an upload, inline in a request (base64) or from a `file://` or `http(s)://`
URI (see [Input files](#input-files)).

The API can require an **API key** (see [Authentication](#authentication)),
and `GET /languages` lists the available languages and versions.

Sandboxes are limited and measured with **control groups** (cgroup v2): a
program's memory, processes and CPUs are limited for all of its processes
together, and its `time` and `memory` count all of them (see
[Control groups](#control-groups)). **This is an experimental branch that
won't be merged as is**; see [docs/CGROUPS.md](docs/CGROUPS.md).

Each test set picks an **isolation level**, which trades speed for isolation
(see [Isolation levels](#isolation-levels)). Except in the strictest level,
programs are forked from pre-started Python processes that have already
imported the heavy packages, so they don't pay for importing torch and the
like (see [docs/FORK_SERVER.md](docs/FORK_SERVER.md)).

> The full request and response format is in **[docs/API.md](docs/API.md)**.

---

## Contents

- [Quick start](#quick-start)
- [Requirements](#requirements)
- [Configuration](#configuration)
- [Authentication](#authentication)
- [Isolation levels](#isolation-levels)
- [Control groups](#control-groups)
- [Input files](#input-files)
- [Project layout](#project-layout)
- [Testing](#testing)
- [Benchmarking](#benchmarking)
- [Operational notes](#operational-notes)

---

## Quick start

```bash
cp .env.example .env        # then edit it: see Configuration below
go run ./src                # or: go build -o executor ./src && ./executor
```

Run the service **from the repository root**. The `.env` file and the
default helper-script paths (`./helpers/python/...`) are resolved against the
current working directory.

Example request (TCP mode, i.e. `SOCKET_PATH` empty):

```bash
curl -s http://localhost:6173/python/execute \
  -H 'Content-Type: application/json' \
  -H "Authorization: Bearer $EXECUTOR_API_KEY" \
  -d '{
        "version": "3.13",
        "submission": "a, b = map(int, input().split())\nprint(a + b)",
        "stdio_sets": [{ "cases": [{ "input": "1 2\n" }, { "input": "40 2\n" }] }]
      }'
```

```json
{
  "stdio_sets": [[
    { "output": "3\n",  "status": "OK", "exit_code": 0, "exit_signal": 0, "time": 0.012, "memory": 9437184 },
    { "output": "42\n", "status": "OK", "exit_code": 0, "exit_signal": 0, "time": 0.011, "memory": 9437184 }
  ]],
  "unit_sets": []
}
```

The `time` and `memory` values above are only examples. The `Authorization`
header is only needed when [authentication](#authentication) is on.

Over a Unix socket:

```bash
curl -s --unix-socket /var/run/sockets/executor.sock http://localhost/python/execute \
  -H 'Content-Type: application/json' -d @request.json
```

---

## Requirements

The service is Linux-only, because isolate is Linux-only.

| Component | Notes |
|---|---|
| Go **1.26+** | Required by Fiber v3.7 (`go.mod` says `go 1.26.0`). |
| **isolate** | Must be runnable by the service user, which usually means root or membership in the `isolate` group when it is installed setuid. `ISOLATE_PATH` and `ISOLATE_BOXES_ROOT` **must match your install** (see below). |
| **Control groups** | cgroup v2, Linux 5.19+ (6.12+ recommended: the program cgroups are then reused, see [Control groups](#control-groups)). The executor must run as root, and isolate's cgroup root (`cg_root` in its config, `isolate --cg --print-cg-root`) must have the `cpu`, `memory` and `pids` controllers enabled for its children (`cgroup.subtree_control`). The Docker image sets this up itself (see [docker/README.md](docker/README.md#control-groups)). Otherwise the executor refuses to start, unless `ISOLATE_CGROUP=off` (development only). |
| Python interpreter(s) | One for each version listed in `PYTHON_AVAILABLE_VERSIONS`, found by substituting the version into `PYTHON_PATH` (e.g. `/usr/bin/python3.13`). |
| Extra Python packages | Optional; anything submissions should be able to import (the Docker image includes numpy, pandas, scipy, scikit-learn, opencv-python, matplotlib, torch and torchvision). Same visibility rules as the next row. |
| `pytest` and `pytest-json-report` | Required for unit tests (`pytest-json-report` only for `low` isolation). Other installed pytest plugins aren't used: unit tests run with plugin auto-loading off (see [docs/API.md § Unit sets](docs/API.md#unit-sets)). They must be installed **for each interpreter** and in a location visible inside the sandbox: system site-packages under `/usr` or `/usr/local`. A virtualenv or `pip install --user` in a home directory is **not** visible inside an isolate box. If your distro doesn't package the plugin, `sudo pip install --break-system-packages --no-deps pytest-json-report` puts it in `/usr/local/lib/python3.X/dist-packages`. |

### Matching your isolate install

The defaults in this repo assume isolate was built from source
(`/usr/local/bin/isolate`, box root `/var/local/lib/isolate`). Distro packages
use different paths. For example, the Debian/Ubuntu package installs
`/usr/bin/isolate` with `box_root = /var/lib/isolate` in `/etc/isolate`.

Check `box_root` in your isolate config file and set:

```dotenv
ISOLATE_PATH=/usr/bin/isolate
ISOLATE_BOXES_ROOT=/var/lib/isolate/
```

If `ISOLATE_BOXES_ROOT` is wrong, every execution fails with status `IE`. The
service writes input files directly into `<ISOLATE_BOXES_ROOT>/<box-id>/box/`,
so it also needs read/write access there. (It also makes each box `0711` when
it mounts [input files](#input-files): with a non-root executor, isolate mounts
them with the executor's permissions after giving the box to the sandbox
user.) You can run
`isolate-check-environment` (shipped with isolate) to check the host setup.

### Docker

The `Dockerfile` builds an image with everything above, plus numpy, pandas,
scipy, scikit-learn, opencv-python, matplotlib and CPU-only torch/torchvision
for submissions. `docker-compose.yml` is a local testing setup:

```bash
docker compose up --build
```

isolate needs some extra container privileges. The compose file grants exactly
those (a minimal capability set, a custom seccomp profile and an AppArmor
profile) instead of `privileged: true`. It also mounts the box root, `/tmp`
and `/run` as size-capped tmpfs for speed, and runs an init as PID 1
(`init: true`) for the [fork servers](docs/FORK_SERVER.md#operations).
**See [docker/README.md](docker/README.md)** before deploying.

---

## Configuration

Configuration comes from environment variables. If a `.env` file exists in the
working directory it is loaded at startup; real environment variables take
precedence. All values are read **once at startup**.

| Variable | Default | Description |
|---|---|---|
| `SOCKET_PATH` | *(empty)* | If set, listen on this Unix socket and ignore `HOST`/`PORT`. The socket is created with mode `0777`. |
| `HOST` | *(empty → all interfaces)* | TCP bind host, used only when `SOCKET_PATH` is empty. |
| `PORT` | `6173` | TCP port. |
| `MAX_REQUEST_BODY_SIZE` | `16M` | Maximum body size of `POST /python/execute`; larger bodies get `413`. A compressed body (`Content-Encoding`) is limited both before and after decompression. Inline base64 files count, so they can total about 12 MiB by default. File uploads aren't affected (see `FILE_MAX_SIZE`). |
| `AUTH` | *(on if any key is set)* | `on` or `off`: require an API key on every endpoint except `GET /health` (see [Authentication](#authentication)). `on` without keys, or any other value, aborts startup. `off` ignores the keys. |
| `API_KEYS` | *(empty)* | Comma-separated API keys, each at least 32 characters. |
| `API_KEYS_FILE` | *(empty)* | File with more API keys, one per line (blank lines and lines starting with `#` are ignored), e.g. a Docker or Kubernetes secret. Read once at startup. |
| `RESPONSE_COMPRESSION` | `off` | Compress responses for clients that accept it (`Accept-Encoding`: br, zstd, gzip or deflate): `off`, or one of Fiber's presets: `default`, `best_speed` or `best_compression`. Any other value aborts startup. Compressed requests are always accepted. |
| `SHUTDOWN_TIMEOUT` | `30s` | On SIGINT/SIGTERM, how long to wait for in-flight requests before aborting them (they get `503`). Give your container runtime a longer stop grace period than this (e.g. compose `stop_grace_period`). |
| `LOG_LEVEL` | `WARN` | `DEBUG`, `INFO`, `WARN`/`WARNING` or `ERROR`. Any other value aborts startup. Logs go to stdout in slog text format. |
| `CONCURRENT_EXEC_LIMIT` | `16` | Number of isolate boxes, i.e. the maximum number of sandboxes running at once. Box IDs `0 … N-1` are used. |
| `ISOLATE_PATH` | `/usr/local/bin/isolate` | Path to the isolate binary. |
| `ISOLATE_BOXES_ROOT` | `/var/local/lib/isolate/` | Must equal isolate's `box_root`. |
| `ISOLATE_EXTRA_DIRS` | *(empty)* | Extra comma-separated isolate directory rules, each passed as `--dir=<rule>`. For example, `/etc` exposes the host's `/etc` read-only, which apt-installed numpy/matplotlib need for Debian's `/etc/alternatives` and `/etc/matplotlibrc`. pip-installed packages don't need it. |
| `ISOLATE_CGROUP` | `on` | `on` or `off`: limit and measure sandboxes with [control groups](#control-groups). `off` is **for development only and not supported in production**: limits are only approximated. Any other value aborts startup. |
| `TEMP_PATH` | `/tmp/nextgen-ai-executor` | Scratch directory for metadata and reports. ⚠️ **Deleted and recreated at startup.** Never point it at a shared directory. |
| `EXEC_WAIT_DELAY` | `5s` | Grace period for isolate's I/O to close after it is killed (`exec.Cmd.WaitDelay`). |
| `ISOLATE_INIT_TIMEOUT` | `5s` | Timeout for `isolate --init`. |
| `ISOLATE_EXEC_TIMEOUT` | `5s` | Extra time allowed on top of the sandbox wall-clock limit before isolate itself is killed. |
| `ISOLATE_CLEANUP_TIMEOUT` | `5s` | Timeout for `isolate --cleanup`. |
| `ISOLATE_BOX_WAIT_TIMEOUT` | `60s` | How long a set, batch or case may wait for a free box. If any part of a request waits longer, the whole request is aborted with `503`. |
| `FILE_CACHE_PATH` | `/var/cache/nextgen-ai-executor/files` | Directory of the [input file cache](#input-files). Unlike `TEMP_PATH`, it is kept across restarts (only its `.tmp` subdirectory, holding interrupted uploads, is cleared). Must not be shared with another executor. |
| `FILE_CACHE_MAX_SIZE` | `8G` | Total size of the cached files. When an upload doesn't fit, the least recently used files that no running request uses are deleted. |
| `FILE_MAX_SIZE` | `1G` | Maximum size of one uploaded file. |
| `FILE_URI_ALLOWED_DIRS` | *(empty)* | Comma-separated absolute directories that `file://` URIs of input files may point into (after resolving symlinks). Empty disables `file://` URIs. Each must exist at startup. |
| `FILE_URI_ALLOWED_PREFIXES` | *(empty → any)* | Comma-separated URL prefixes (`scheme://host[:port][/path]`) that `http(s)://` URIs of input files, and every redirect, must start with. A path not ending in `/` matches whole path segments only (`/bucket` matches `/bucket/x`, not `/bucket-old/x`). Empty allows every URL. |
| `FILE_URI_BLOCK_PRIVATE_IPS` | `off` | `on` or `off`: refuse to connect to non-public addresses (loopback, private, link-local, which includes cloud metadata services, CGNAT, ...) when fetching `http(s)://` URIs. It checks the address actually connected to, after DNS resolution: with `HTTP_PROXY`/`HTTPS_PROXY` set, that's the proxy. |
| `FILE_FETCH_TIMEOUT` | `60s` | How long fetching one input file from a URI may take, including following redirects and reading the body. |
| `INPUT_FILE_MODE` | `mount` | How [input files](#input-files) get into the sandbox: `mount` (read-only bind mounts, checked at startup) or `copy` (read-only copies in the box). Any other value aborts startup. |
| `PYTHON_PATH` | `/usr/bin/python{version}` | Interpreter path template. `{version}` is replaced by the request's `version`. |
| `PYTHON_AVAILABLE_VERSIONS` | `3.13` | Comma-separated list of accepted `version` values (no spaces). |
| `PYTHON_BATCH_RUNNER_SCRIPT` | `./helpers/python/batch_runner.py` | Runner for medium-isolation sets (stdio and unit); also pre-imports packages for low-isolation unit sets. The [fork servers](docs/FORK_SERVER.md#startup-work-done-once) compile it once at startup. |
| `PYTHON_UNIT_TEST_MODULE_SCRIPT` | `./helpers/python/unit_test_module.py` | Test module that turns unit-test scripts into pytest tests. |
| `PYTHON_UNIT_COLOR_CONFTEST_SCRIPT` | `./helpers/python/unit_color_conftest.py` | `conftest.py` that colours failure reports in low-isolation unit sets when `colored_diagnostics` is on. |
| `PYTHON_FORK_SERVER` | `on` | `on` or `off`: whether to start [fork servers](docs/FORK_SERVER.md) (base, light, scientific and torch, per Python version). They need the executor to run as root; otherwise they turn themselves off and programs start a new interpreter. Any other value aborts startup. |
| `PYTHON_FORK_SERVER_HUGE_PAGES` | `on` | `on` or `off`: whether the fork servers back their memory with transparent huge pages, which makes forking from the larger ones (torch, scientific) cheaper. Needs Linux 6.1+ with THP not set to `never`; otherwise it does nothing. See [docs/FORK_SERVER.md § Huge pages](docs/FORK_SERVER.md#huge-pages). Any other value aborts startup. |
| `PYTHON_FORK_SERVER_SCRIPT` | `./helpers/python/fork_server.py` | The fork server. |
| `PYTHON_FORK_SERVER_ANCHOR` | `/usr/local/libexec/nextgen-ai-executor/anchor` | The fork servers' anchor, built from `helpers/anchor/anchor.c` (`gcc -static -O2 -o anchor helpers/anchor/anchor.c`; the Docker image does this). It runs inside the sandbox, so it must be in a directory visible there, such as under `/usr`. If it's missing, the fork servers turn themselves off. |
| `PYTHON_FORK_SERVER_START_TIMEOUT` | `120s` | How long a fork server may take to import its packages and become ready before it's restarted. |
| `PYTHON_MATPLOTLIB_CACHE_DIR` | *(empty)* | Directory with a pre-built matplotlib font cache, copied into every sandbox. Without it, matplotlib rebuilds its cache on every run: that is slow, and it starts a thread, which fails under the default 1-process limit. Build it with `MPLCONFIGDIR=<dir> python3 -c "import matplotlib.pyplot"`, and rebuild it when matplotlib is upgraded. The Docker image does this at build time. |

Durations use Go syntax (`500ms`, `5s`, `1m`). Sizes are a number of bytes,
optionally with a binary unit: `K`, `M`, `G` or `T` (`KiB`, `MB` and so on are
accepted too; all are powers of 1024), e.g. `512M`. Malformed numbers,
durations or sizes abort startup.

### Sandbox environment

Every program runs with these environment variables (`sandboxEnv` in
`src/handlers/python/config.go`):

- `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS`,
  `NUMEXPR_NUM_THREADS`, `VECLIB_MAXIMUM_THREADS`, `BLIS_NUM_THREADS` and
  `OPENCV_FOR_THREADS_NUM` are set to `1`. Math libraries otherwise start one
  thread per CPU. Threads count towards the process limit, and idle worker
  threads spin and burn CPU time: importing numpy took 1.4 s of CPU time instead
  of 0.07 s.
- `HOME=/box`, `MPLBACKEND=Agg`, `MPLCONFIGDIR=/box/.config/matplotlib`.

Per-request resource limits (time, memory, processes and so on) have built-in
defaults and maxima defined in `src/handlers/python/config.go`. They are not
environment variables. See [docs/API.md § Limits](docs/API.md#limits).

---

## Authentication

Authentication is optional. It is meant for deployments where the executor is
reached over a public network (still only by your own backend), for example
when it runs on another server. With `API_KEYS` or `API_KEYS_FILE` set (or
`AUTH=on`), every request needs one of the keys:

```
Authorization: Bearer <key>
```

- Every endpoint except `GET /health` needs it, so container health checks and
  load balancers keep working. Without a valid key the answer is `401` with
  `WWW-Authenticate: Bearer`, and the body isn't read, so unauthenticated uploads
  aren't received.
- Keys are at least 32 characters, e.g. `openssl rand -hex 32`. Configure
  several to rotate them without downtime: add the new one, move the clients
  over, remove the old one. Keys are only read at startup.
- The executor doesn't do TLS. Over a public network, put it behind a reverse
  proxy that terminates TLS, or keys travel in clear text.
- Auth applies on the Unix socket too.

---

## Isolation levels

| Level | Stdio sets | Unit sets | How it runs |
|---|:-:|:-:|---|
| `low` | — | ✅ (default) | **One** sandbox runs `pytest` over all the set's tests together. Fastest, but tests share one interpreter and only set-level limits apply: a timeout, memory blow-up or crash affects the whole set. (A syntax error in one test script only fails that test.) The heavy packages the code uses are imported before the tests start, as in `medium`, so the first test that uses one isn't charged for importing it. |
| `medium` | ✅ (default) | ✅ | Cases are split into batches of up to **64**. Each batch runs in **one** sandbox. Inside it, `helpers/python/batch_runner.py` imports the heavy packages the code uses (numpy, torch, …) once, then forks one process per case (batches of more than 16 cases in parallel groups of up to 16, each forked by its own helper process, when the set's `processes` limit leaves room). Each case runs in its own cgroup, inside the batch's, with its own limits (see [Control groups](#control-groups)), and a CPU/wall-time watchdog. Cases in a batch share the sandbox filesystem and user, and the pre-imported packages. See [docs/API.md § Limits](docs/API.md#medium-preimport) for how this changes reported times. |
| `high` | ✅ | ✅ | **One sandbox per case**, with the program forked from a fork server: it starts with the heavy packages already imported. Cases are fully isolated from each other, but `time` doesn't include importing those packages and `memory` includes the fork server's memory. |
| `extra_high` | ✅ | ✅ | **One sandbox and a new interpreter per case.** Slowest, but the most accurate measurements: use it when `time` or `memory` matters. |

`low`, `medium` and `high` run in a process forked from a fork server when
one is ready (see [docs/FORK_SERVER.md](docs/FORK_SERVER.md)). Otherwise (for
example `PYTHON_FORK_SERVER=off`, or the executor not running as root) they
start a new interpreter, and `high` behaves like `extra_high`.

All sets and batches in a request run concurrently. They queue for the shared
pool of `CONCURRENT_EXEC_LIMIT` boxes.

In `medium` and `low`, every case has its own working directory inside the
shared sandbox (`/box/cases/<i>`), holding its input files. In `high` and
`extra_high`, the working directory is `/box` itself.

---

## Control groups

> **Experimental, not merged.** This branch (`executor-cgroups`) is an
> experiment that was stopped: per-case cgroups made `medium` batches of
> simple stdio code, one of the most common uses, 20–25 % slower, and
> nothing on our side could avoid it. See
> [docs/CGROUPS.md](docs/CGROUPS.md) for what was built, the measurements and
> what to try if a feature ever needs control groups.

With `ISOLATE_CGROUP=on` (the default, and the only mode supported in
production), every sandbox is limited and measured with cgroup v2:

| | With control groups | `ISOLATE_CGROUP=off` (development only) |
|---|---|---|
| `memory` limit | Actual memory of all the program's processes together, including files it writes to a tmpfs box root (as in the Docker image). Swap is off. Over the limit, the OOM killer stops it: `MLE`. | Not enforced as such: an address-space limit of `memory` + 2 GiB stops runaway allocations, and a peak RSS over `memory` is reported as `MLE` afterwards. |
| `processes` limit | All the program's processes and threads together (`pids.max`). | `RLIMIT_NPROC`, which counts every process of the sandbox user. |
| `cpus` limit | How many CPUs' worth of time the program's processes get at once (`cpu.max`). | Not enforced. |
| `time.cpu` limit and `time` | All the program's processes. | The main process (and the children it waited for). |
| `memory` reported | The cgroup's peak: what the program allocated or modified itself, and the page cache of files it was the first to read. Pages inherited from a fork server or the batch runner don't count. | Peak RSS of the main process, including inherited pages. |

How each level uses them:

- **`extra_high`, and every level when no fork server is ready:** isolate
  runs the program in the box's cgroup (`isolate --cg`, which creates and
  removes it for every run), and the executor writes the processes and CPUs
  limits to it.
- **`high` and `low` with a fork server:** the box doesn't use isolate's
  cgroups (only the anchor runs under isolate). The program has a cgroup of
  its own, `executor-<box id>`, and the job forked by the fork server moves
  into it before it runs anything (see
  [docs/FORK_SERVER.md](docs/FORK_SERVER.md#limits-and-measurements)).
- **`medium` with a fork server:** the batch gets such a cgroup with the
  set's limits, and each case a cgroup inside it with its own. The case
  limits and measurements are the case's own, as in `high`. Without a fork
  server, the cases share the batch's cgroup: the set limits apply, but a
  case's `memory` limit is only checked afterwards against its peak RSS, and
  its `processes` limit is `RLIMIT_NPROC` (so cases can't start processes or
  threads), as without control groups.

The program cgroups are kept from one run to the next, because the kernel
creates and removes cgroups one at a time: ~1–2 ms each with 16 runs at once.
Each run's measurements start from zero (CPU time and OOM kills as
differences, the memory peak reset through its file). Resetting the peak
needs **Linux 6.12+**; on older kernels the executor logs a warning at
startup and creates and removes the cgroups for every run, which is slower
under load. A cgroup whose programs left more than 4 MiB of memory charged to
it (page cache of files they were the first to read) is replaced, so that
memory doesn't count against the next program's limit.

The executor checks at startup that it runs as root and that isolate's cgroup
root has the controllers it needs, and refuses to start otherwise. On a
development machine where it runs without root, set `ISOLATE_CGROUP=off`.
`GET /health` reports the mode (`cgroup`).

---

## Input files

Sets and cases can list input files, which are placed in each case's working
directory. Programs open them with **relative paths** (`open("data.csv")`).
Absolute paths differ between isolation levels.

Files are stored in a content-addressed cache on the executor and referenced by
SHA-256, so each file crosses the network only once. The backend sends
`POST /python/execute` with `files` on a set (for every case) and/or on cases.
A cached file is used as it is; a file that isn't cached is added from the
source the request gives:

| File entry | If the file isn't cached |
|---|---|
| `{"path": "data.csv", "sha256": "..."}` | The executor answers `409` with the `missing` hashes and runs nothing. The backend uploads each one with `PUT /files/<sha256>` (raw bytes) and retries. |
| `{"path": "data.csv", "sha256": "...", "base64": "..."}` | The data is decoded, checked against the hash and stored. |
| `{"path": "data.csv", "sha256": "...", "uri": "file:///shared/data.csv"}` | The file is copied from shared storage on the same system. Only allowed inside `FILE_URI_ALLOWED_DIRS` (none by default). |
| `{"path": "data.csv", "sha256": "...", "uri": "https://storage.example.com/data.csv?X-Sig=..."}` | The file is downloaded (public or pre-signed URLs: no credentials are sent), following up to 5 redirects. It can be restricted with `FILE_URI_ALLOWED_PREFIXES` and `FILE_URI_BLOCK_PRIVATE_IPS`. |

The backend can store each file's hash when the file is created, and doesn't
have to track what the executor has cached. Files that were evicted, or lost
when the executor was redeployed without its cache volume, are simply sent or
fetched again. Concurrent requests that need the same file from the same URI
download it once. See [docs/API.md § Input files](docs/API.md#input-files).

### Input file modes

`INPUT_FILE_MODE` selects how the files get into the sandbox. In both modes
the working directory is writable, so programs can create files next to the
input files.

**`mount` (default).** Each input file is bind-mounted **read-only** from the
cache into the sandbox, one mount per file and case.

- Nothing is copied into the box root, so input files don't use box (tmpfs)
  space, and all sandboxes share one copy in the page cache.
- Setting up the mounts costs about 0.05 ms per file per case: a 64-case
  `medium` batch with 32 files per case takes about 0.11 s longer (0.15 s
  instead of 0.040 s, see [Benchmarking](#benchmarking)).
- A program can't modify, replace, rename or delete an input file, or make it
  writable. Writing fails (`PermissionError`, or `OSError` with `EROFS` when
  opening with `"w"`, which truncates), and `chmod`, `unlink`,
  `rename`, remounting and so on fail too. All mounts point at the cached
  file itself, so this is what keeps one submission from changing the files
  every other submission sees.
- It binds single files with isolate's directory rules (`--dir`), which
  isolate documents for directories only. It works with isolate 2.7, but a
  future version could drop it. So at startup the executor bind-mounts a
  probe file into a sandbox and refuses to start, with a message suggesting
  `copy`, if that fails. The check takes about 20 ms.

**`copy`.** The behaviour before `mount` existed. Each distinct file is copied
into the sandbox once and hard-linked for the other cases in it, with mode
`0444`.

- Copies use box space (RAM, with the Docker tmpfs setup): in `high`, every
  running case holds its own copy.
- Writing to a file fails with `PermissionError`. But when isolate runs
  setuid with a non-root executor, box files belong to the sandbox user, so a
  program can `chmod` its copy and change it, or delete it. In a `medium`
  batch, the change shows for the other cases of the batch, since the copies
  are hard links. The cached file itself is never affected. With the Docker
  setup (root), the copies can't be changed.
- Use it if `mount` doesn't work on your system.

Other things to keep in mind:

- **File names** can't contain `:` or `=` (isolate's `--dir` syntax), and
  neither can `FILE_CACHE_PATH`. This applies in both modes, so requests
  don't depend on the mode.
- **Unit tests.** Each test changes into its directory before importing the
  submission and running its script, and changes back afterwards. In `low`,
  the submission is imported only once, by the first test, so module-level
  code that reads files sees the first test's files.

---

## Project layout

```
.
├── src/
│   ├── main.go                  # Entry point: Fiber app, middleware, listener, /health, graceful shutdown
│   ├── auth/
│   │   └── auth.go              # Optional API key authentication (AUTH, API_KEYS*)
│   ├── forkserver/
│   │   ├── forkserver.go        # Starts and supervises the fork servers, sends them jobs
│   │   └── config.go            # PYTHON_FORK_SERVER* settings
│   ├── filecache/
│   │   ├── filecache.go         # Content-addressed input file cache: store, pin, LRU eviction
│   │   └── config.go            # Cache path and size limits
│   ├── filesource/
│   │   ├── filesource.go        # Adding input files to the cache from base64 data, file:// and http(s):// URIs
│   │   └── config.go            # FILE_URI_* and FILE_FETCH_TIMEOUT settings
│   ├── handlers/files/
│   │   └── handler.go           # PUT/HEAD /files/:sha256
│   ├── handlers/languages/
│   │   └── handler.go           # GET /languages, GET /languages/:name
│   ├── handlers/python/
│   │   ├── handler.go           # Handler type, route registration (POST /python/execute)
│   │   ├── execute.go           # Request parsing and scheduling, error responses
│   │   ├── stdio.go             # Stdio sets (medium / high)
│   │   ├── unit.go              # Unit sets (low / medium / high)
│   │   ├── batch.go             # Shared medium-isolation batch execution
│   │   ├── files.go             # Getting input files into the cache, placing them in the sandbox (per-case directories, mounts or copies)
│   │   ├── check.go             # Startup check that input files can be bind-mounted (INPUT_FILE_MODE=mount)
│   │   ├── forkserver.go        # Choosing a fork server for the code, the fork servers' startup probe
│   │   ├── status.go            # Status classification (OK/RE/TLE/MLE/OLE/IE), limit helpers
│   │   ├── schema.go            # Request/response types + zog validation schemas
│   │   ├── limits.go            # Case limit defaults and checks against the set limit (medium)
│   │   └── config.go            # Interpreter paths, versions, request caps, limit defaults & maxima
│   ├── sandbox/
│   │   ├── sandbox.go           # isolate wrapper: box pool, init/run/cleanup, file I/O
│   │   ├── inject.go            # Running a program by forking it into a box (the anchor, Injector)
│   │   ├── cgroup.go            # Control groups: box and program cgroups, limits, measurements
│   │   ├── metadata.go          # Parser for isolate's --meta file format
│   │   └── config.go            # isolate paths, timeouts, concurrency, ISOLATE_CGROUP
│   └── utils/
│       ├── env/                 # .env loading + typed env getters
│       ├── file/                # File copy helper
│       ├── logger/              # slog logger
│       └── response/            # Error response helper
├── helpers/anchor/
│   └── anchor.c                 # Fork servers' anchor: hands a sandbox's namespaces to the executor (runs inside the sandbox)
├── helpers/python/
│   ├── batch_runner.py          # Medium-isolation runner, low-isolation pre-import (runs inside the sandbox)
│   ├── fork_server.py           # Fork server: pre-imports packages, forks programs into boxes (runs outside, as root)
│   ├── unit_test_module.py      # Builds pytest tests from unit-test scripts (runs inside the sandbox)
│   └── unit_color_conftest.py   # Colours low-isolation failure reports
├── bench/                       # Standard benchmark (go run ./bench), see Benchmarking
│   ├── cgroup_migration_sim.py  # What moving processes into cgroups costs under load (docs/CGROUPS.md)
│   └── results/docs.json        # The run behind the numbers in the docs
├── tests/
│   ├── integration_test.go      # Black-box tests against real isolate
│   ├── files_test.go            # Input file and file cache tests
│   ├── filesource_test.go       # Input files from base64 data and URIs
│   ├── api_test.go              # Authentication, compression, languages, body limit
│   ├── forkserver_test.go       # Fork server tests (high vs extra_high, sandboxing)
│   └── cgroup_test.go           # Control group limits and measurements
├── docs/
│   ├── API.md                   # Request/response reference
│   ├── FORK_SERVER.md           # How fork servers work, and their security
│   └── CGROUPS.md               # The control groups experiment: what was built, measured, why it stopped
├── docker/
│   ├── README.md                # Container security settings explained
│   ├── requirements.txt         # Python packages installed in the image
│   ├── seccomp.json             # seccomp profile (generated)
│   ├── generate_seccomp.py      # Generates seccomp.json from Docker's default profile
│   ├── apparmor-profile         # AppArmor profile (load on the host)
│   └── entrypoint.sh            # Sets up the container's control groups for isolate
├── Dockerfile
├── docker-compose.yml           # Local testing setup
└── .env.example
```

---

## Testing

```bash
go test ./tests/ -v
```

The integration tests build the binary, start it on a random port with a
temporary `TEMP_PATH` and `FILE_CACHE_PATH`, and send real requests. They read `ISOLATE_PATH` and
`PYTHON_AVAILABLE_VERSIONS` from the environment or the repo's `.env`, and skip
everything if isolate isn't runnable. They skip the low-isolation unit tests if
`pytest-json-report` isn't importable inside the sandbox. They use box IDs
`0 … CONCURRENT_EXEC_LIMIT-1`, so don't run them while a local executor is
running against the same box root.

The scientific-package tests skip if those packages aren't installed (visible
inside the sandbox). If importing them fails for any other reason, they fail.
The fork server tests that need fork servers skip unless the server reports
them ready in `GET /health`: a local non-root server doesn't start them, so
run the tests against the Docker container (below) to test them. The same
goes for the control group tests (`cgroup_test.go`), which skip when the
server reports `"cgroup": false`: a local non-root server needs
`ISOLATE_CGROUP=off` (in the environment or `.env`) to start at all. Run the
suite both ways: locally (it covers the tests that need their own server) and
against the container.

To test a running executor instead, such as the Docker container, point the
tests at it:

```bash
EXECUTOR_TEST_URL=http://127.0.0.1:6173 PYTHON_AVAILABLE_VERSIONS=3.13 go test ./tests/ -v
```

If that executor uses `INPUT_FILE_MODE=copy`, set it for the tests too. The
input file tests check different guarantees in each mode. Without
`EXECUTOR_TEST_URL`, the tests use the default server's mode (from the
environment or `.env`), and also start a server in the other mode to test it.

If that executor requires an API key, set `EXECUTOR_TEST_API_KEY` too. Servers
the tests start themselves require a generated key.

The tests that need their own server (box-wait timeout, graceful shutdown,
body and cache size limits, cache persistence, the other input file mode and
the startup check, authentication, compression, file URIs) are skipped in that
mode.

---

## Benchmarking

`bench/` is the standard benchmark. Use it to measure a change instead of
writing a new one, and to refresh the numbers in the docs. It sends fixed
workloads to an executor, checks every response (status `OK`, and the
expected output of stdio cases, so a change that breaks something shows up as
`bad` cases rather than as a speed-up), and reports throughput, response
times, and the CPU time and memory reported per case.

```bash
# Build the image from the working tree, (re)create the compose container,
# run everything and save the results:
go run ./bench -compose -out /tmp/before.json
# ... change something, then compare:
go run ./bench -compose -out /tmp/after.json -compare /tmp/before.json

# An executor that's already running, on this machine or remote:
go run ./bench -url https://executor.example.com -api-key "$KEY" -note "staging, 8 vCPU"

# Several configurations of the container in one run, side by side:
go run ./bench -compose -config off:EXECUTOR_FORK_SERVER=off -config on -markdown

go run ./bench -list                      # list the scenarios
go run ./bench -run 'simple|single'       # only matching scenarios
go run ./bench -scale 0.3                 # shorter runs, for a quick check
go run ./bench -scale 2                   # longer runs, for small differences
go run ./bench -report /tmp/after.json -markdown   # re-print saved results, as Markdown tables
```

Where it runs:

- **`-compose`**: the `docker compose` service from this directory. It runs
  `docker compose build` (skip with `-no-build`) and
  `docker compose up --force-recreate`, then waits for the fork servers. Each
  `-config label:VAR=value,...` is a separate run with those compose
  variables set (e.g. `EXECUTOR_FORK_SERVER`, `EXECUTOR_INPUT_FILE_MODE`);
  the other `EXECUTOR_*` variables come from the environment as usual and are
  recorded with the results. On a host without the AppArmor profile (e.g.
  WSL2), set `EXECUTOR_APPARMOR_PROFILE=unconfined`.
- **Otherwise** the executor at `-url` (default `http://127.0.0.1:6173`) or
  `-socket`, as it is, after waiting for its fork servers to finish starting.
  `-api-key` (default `$EXECUTOR_API_KEY`) is sent if set. For an executor on
  this machine, the results record this machine's CPU and this working
  tree's commit. For a **remote** one (any host that isn't loopback), they
  can't: nothing is known about its machine, code or `CONCURRENT_EXEC_LIMIT`,
  so describe it with `-note`. Response times include the network: each run
  records the median round trip of `GET /health` to tell how much.

Run it from the repository root, and don't run anything else on the
executor's machine meanwhile. A full run takes about 4 minutes per
configuration, a third of it in the `extra_high` complex throughput
scenarios, whose requests take ~11 s each.

Two suites (`-suite`):

| Suite | How | Scenarios |
|---|---|---|
| `throughput` | Closed loop: a fixed number of clients, each sending its next request as soon as the previous one returns. It warms up (1–3 s, and until every client has had a response), then counts the requests that complete in a 5–10 s window (longer if fewer than 1 per client completed). | Each level, for four sets: **simple** (a two-sum, 10 cases per request, 32 clients) and **complex** (a small torch training loop, 5 cases, 8 clients), as stdio and as unit tests. |
| `latency` | One request at a time on an idle executor, after a warmup request: 3–10 requests, the median is reported. | One trivial case or test at each level (the fixed cost of a request); one `extra_high` case importing each scientific package (its import time); a 64-case `medium` batch importing numpy, pandas, sklearn or torch; 256 trivial `high` cases; 4 × 256 trivial `medium` cases; 64 `high` cases writing 5 MiB; 64 trivial `medium` cases without and with 32 input files each (the cost of the mounts). |

To compare two versions:

- Compare runs against the **same executor setup**, with the same `-scale`.
  `-compare` warns when the target, its machine (when known), the Python
  version, the scale, a run's configuration or the `/health` round trip
  differ. Runs are matched by label (`-label` or `-config`), or a single run
  with a single run.
- Identical runs differ by up to ±4 % for most scenarios. The latency
  scenarios with 3 requests (the imports and the large batches) differ by up
  to ±10 %, as do the 64-case `medium` batches at any length (see
  [docs/FORK_SERVER.md § Performance](docs/FORK_SERVER.md#performance)).
  Halving the default length (from the earlier 8 minutes) didn't make the
  throughput scenarios noisier. Treat smaller differences as no change, and
  rerun the scenarios that matter with `-run` (and `-scale 2` or more) to
  confirm a change. For a small difference, alternate the two versions
  (A, B, A, B) rather than comparing with an old baseline: these scenarios
  drift by more than their noise between runs hours apart.
- `cpu/case` and `mem/case` are the executor's own `time` and `memory`,
  averaged over the cases. In unit `low`, `time` is pytest's wall-clock
  duration of each test, and `memory` is the peak of the whole run.

`bench/results/docs.json` is the run behind the numbers in the docs, made
with `go run ./bench -compose -config off:EXECUTOR_FORK_SERVER=off
-config on -out bench/results/docs.json` (plus a `-note`) (the default configuration is `on`;
the `off` run is for the comparison in docs/FORK_SERVER.md).
`go run ./bench -report bench/results/docs.json -markdown` prints it as
Markdown tables. When you refresh the docs' numbers, replace it with the new
run. `bench/results/mthp-off.json` and `mthp-on.json` are the runs behind
the multi-size THP comparison in
[docker/README.md](docker/README.md#host-tuning-multi-size-thp), on a
different (remote) server; they're only comparable with each other. Changing a scenario makes old results incomparable with new ones, so
refresh the docs then too.

---

## Operational notes

- **Health check.** `GET /health` returns `200` with `{"status": "ok"}`, the
  input file mode in use (`input_file_mode`) and the state of each fork server
  (`fork_servers`, see
  [docs/FORK_SERVER.md](docs/FORK_SERVER.md#supervision-and-fallback)). It
  never needs an API key.
- **Control groups.** Production needs `ISOLATE_CGROUP=on` (the default):
  without it, limits are only approximated (see
  [Control groups](#control-groups)). The executor runs as root and isolate's
  cgroup root must delegate `cpu`, `memory` and `pids`; the Docker image's
  entrypoint does this inside the container's own cgroup namespace.
- **Fork servers.** A chain of four per Python version (base, light,
  scientific, torch), ~600 MiB in all. They take ~4 s to start, in the background.
  Restart the executor after upgrading Python packages. In a container, run an
  init as PID 1 (`init: true`, as in `docker-compose.yml`): it reaps the jobs
  of a fork server that dies.
- **Host tuning.** If you can change the host kernel's settings, turn on
  multi-size transparent huge pages: 3–23 % more throughput (most sets
  5–14 %) on the AMD Zen 3 server it was tested on, probably less on Intel. See
  [docker/README.md § Host tuning](docker/README.md#host-tuning-multi-size-thp).
- **Access control.** Without [authentication](#authentication), anyone who
  can reach the socket or port can run code in the sandbox. Then use the Unix
  socket or a private network, and control access to the socket's directory,
  since the socket file itself is world-writable. Over a public network, turn
  authentication on and terminate TLS in a reverse proxy.
- **Fetching input files.** `http(s)://` URIs make the executor connect where
  the request says. Callers are trusted, but a caller that sends an arbitrary
  URI can make the executor reach whatever it can (SSRF): loopback (including
  the executor's own port), link-local cloud metadata, and other internal
  services. `FILE_URI_BLOCK_PRIVATE_IPS` (off by default) refuses non-public
  addresses, checked after DNS resolution and on every redirect; turn it on,
  and/or set `FILE_URI_ALLOWED_PREFIXES`, on a host that can reach internal
  services. Content is content-addressed, so a fetched body only enters a
  sandbox if its SHA-256 matches the one the request gave. `file://` URIs are off unless
  `FILE_URI_ALLOWED_DIRS` is set: the executor usually runs as root, and the
  files become readable by submissions. In Docker, mount the shared storage
  into the container (read-only is enough). Error messages don't repeat a URL's
  query, which holds a pre-signed URL's signature.
- **Request size.** At most 16 sets (stdio and unit combined), 1024 cases
  per set and 64 input files per set or case. The body of `/python/execute`
  is limited by `MAX_REQUEST_BODY_SIZE` (default 16 MiB); uploads by
  `FILE_MAX_SIZE`. Uploads are streamed to disk, not held in memory.
- **File cache.** It lives in `FILE_CACHE_PATH`, keeps at most
  `FILE_CACHE_MAX_SIZE` bytes, and survives restarts. Files used by a running
  request are never evicted. If the cache is full of such files, uploads get
  `507`. Since every client can add files, the size cap is also what bounds
  its disk use.
- **Queueing.** Work waits up to `ISOLATE_BOX_WAIT_TIMEOUT` for a free box.
  After that the request is aborted with `503`, and its running sandboxes are
  stopped. Fiber can't detect client disconnects, so a client that gives up
  does **not** cancel its work.
- **Shutdown.** SIGINT/SIGTERM stops accepting connections and waits up to
  `SHUTDOWN_TIMEOUT` for in-flight requests. Requests still running after that
  are aborted with `503`, and their boxes are cleaned up before exit.
- **One instance per box root.** Box IDs are fixed (`0 … N-1`). Don't run two
  executors, or another isolate user, against the same `box_root` unless they
  use separate isolate configurations.
- **Startup cleanup.** `TEMP_PATH` is wiped on every start.
- **Errors inside the sandbox** never cause an HTTP error (except the `503`s above). They show up per case
  as status `IE` (internal error), and details go to the logs. Set
  `LOG_LEVEL=DEBUG` to see the exact isolate command lines.
