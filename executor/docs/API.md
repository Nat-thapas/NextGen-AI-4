# API Reference

| Endpoint | Description |
|---|---|
| `POST /python/execute` | Run a submission against stdio and/or unit test sets. |
| `PUT /files/:sha256` | Upload an input file to the file cache. |
| `HEAD /files/:sha256` | Check whether an input file is cached. |
| `GET /languages` | List the available languages and their versions (see [Languages](#languages)). |
| `GET /languages/:name` | One language and its versions. |
| `GET /health` | Liveness check, never needs an API key. Returns `200 {"status": "ok", "input_file_mode": "mount", "fork_servers": {...}}`. `input_file_mode` is the executor's `INPUT_FILE_MODE` (`mount` or `copy`, see [Input files](#input-files)). `fork_servers` has the state of each [fork server](FORK_SERVER.md#supervision-and-fallback) by Python version and kind, e.g. `{"3.13": {"base": "ready", "light": "ready", "scientific": "ready", "torch": "ready"}}` (empty with `PYTHON_FORK_SERVER=off`). |

`POST /python/execute` reads the raw body as JSON regardless of `Content-Type`.

**Authentication.** When the executor has API keys configured (see the
README's [Authentication](../README.md#authentication)), every endpoint except
`GET /health` needs `Authorization: Bearer <key>`. Otherwise it answers
`401` with `WWW-Authenticate: Bearer` and
`{"errors": ["a valid API key is required: ..."], "properties": {}}`.

**Compression.** Request bodies may be compressed with `Content-Encoding:
gzip`, `br`, `deflate` or `zstd` (other encodings get `415`). The body size
limit applies to the decompressed body too. (`PUT /files` is the exception:
see [below](#put-filessha256).) When the executor has `RESPONSE_COMPRESSION`
on, responses are compressed for clients that send `Accept-Encoding`.

- [Request](#request)
  - [Stdio sets](#stdio-sets)
  - [Unit sets](#unit-sets)
  - [Input files](#input-files)
  - [Limits](#limits)
- [Response](#response)
  - [Statuses](#statuses)
  - [Per-level behaviour](#per-level-behaviour)
- [Errors](#errors)
- [File cache](#file-cache)
- [Languages](#languages)
- [Examples](#examples)

---

## Request

> ⚠️ **All keys are `snake_case`.** Unknown keys, including camelCase spellings
> such as `stdioSets` or `isolationLevel`, are **silently ignored**. Their
> defaults apply instead.

```jsonc
{
  "version": "3.13",                 // required; one of PYTHON_AVAILABLE_VERSIONS
  "submission": "print(input())",    // required; the Python source code
  "colored_diagnostics": false,      // optional; ANSI colours in tracebacks / pytest output
  "stdio_sets": [ /* StdioSet */ ],  // optional
  "unit_sets":  [ /* UnitSet  */ ]   // optional
}
```

| Field | Type | Default | Notes |
|---|---|---|---|
| `version` | string | — (**required**) | Must be listed in `PYTHON_AVAILABLE_VERSIONS`. It selects the interpreter through `PYTHON_PATH`. |
| `submission` | string | — (**required**) | Source code of the submission. |
| `colored_diagnostics` | bool | `false` | When true, sets `PYTHON_COLORS`, `PY_COLORS`, `FORCE_COLOR` and `PY_FORCE_COLOR`. When false, sets `NO_COLOR=1`. |
| `stdio_sets` | `StdioSet[]` | `[]` | Groups of stdin/stdout cases. |
| `unit_sets` | `UnitSet[]` | `[]` | Groups of pytest snippets. |

A request can have at most **16 sets** (`stdio_sets` and `unit_sets` combined),
and each set at most **1024 cases**.

### Stdio sets

The submission runs as a script (`__name__ == "__main__"`) with the case's
`input` on stdin. **stdout and stderr are merged** into `output`.

```jsonc
{
  "isolation_level": "medium",   // "medium" (default) | "high" | "extra_high"
  "limit": { /* Limit */ },      // batch limit: medium only
  "files": [ /* File */ ],       // optional; given to every case
  "cases": [
    { "input": "1 2\n", "files": [ /* File */ ], "limit": { /* Limit */ } }
  ]
}
```

| Field | Type | Default | Notes |
|---|---|---|---|
| `isolation_level` | string | `"medium"` | `medium`, `high` or `extra_high` (see the README's [Isolation levels](../README.md#isolation-levels)). `low` is **not** valid for stdio sets. |
| `limit` | Limit | [batch defaults](#limits) | Applies to the whole sandbox running each batch of up to 64 cases. Used only by `medium`. |
| `files` | `File[]` | `[]` | [Input files](#input-files) for every case of the set. |
| `cases[].input` | string | `""` | Sent to stdin. |
| `cases[].files` | `File[]` | `[]` | [Input files](#input-files) for this case. |
| `cases[].limit` | Limit | [case defaults](#limits) | Applies to each case. In `medium`, it must fit within the set's `limit` (see [Limits](#medium-case-limits)). |

### Unit sets

Each case's `script` becomes the **body of a pytest test function**
(`test_0`, `test_1`, …). Inside it, the submission is available as the module
**`submission`**. It is imported when the test runs, so code under
`if __name__ == "__main__":` does **not** run. Conceptually:

```python
def test_0():
    import submission
    <script of case 0>
```

A case passes if its function returns without raising, so use `assert`:

```jsonc
{
  "isolation_level": "low",      // "low" (default) | "medium" | "high" | "extra_high"
  "limit": { /* Limit */ },      // set/batch limit: low & medium only
  "files": [ /* File */ ],       // optional; given to every case
  "cases": [
    { "script": "assert submission.add(1, 2) == 3", "files": [ /* File */ ], "limit": { /* Limit */ } }
  ]
}
```

| Field | Type | Default | Notes |
|---|---|---|---|
| `isolation_level` | string | `"low"` | `low`, `medium`, `high` or `extra_high`. |
| `limit` | Limit | [batch defaults](#limits) | `low`: limit for the single pytest run. `medium`: limit for each batch of up to 64 cases. Ignored by `high` and `extra_high`. |
| `files` | `File[]` | `[]` | [Input files](#input-files) for every case of the set. |
| `cases[].script` | string | — (**required**, not blank) | Body of the test function. Multi-line scripts are fine. |
| `cases[].files` | `File[]` | `[]` | [Input files](#input-files) for this case. |
| `cases[].limit` | Limit | [case defaults](#limits) | Used by `medium`, `high` and `extra_high`. **Ignored by `low`.** In `medium`, it must fit within the set's `limit` (see [Limits](#medium-case-limits)). |

Things to know when writing scripts:

- Scripts are compiled as written. Their code is parsed and wrapped in a
  function (not re-indented as text), so multi-line string literals are left
  unchanged.
- pytest's assertion rewriting applies, so a failed `assert a == b` shows both
  values in `output`.
- A syntax error in a script fails **only that test** (`RE`, with the
  `SyntaxError` in `output`).
- If the submission itself fails to import (syntax error, exception at module
  level), **every test fails** with `RE`, and each test's `output` shows the
  real error.
- Scripts are separate functions: variables don't carry over between tests.
- Test functions take no arguments, so they can't use pytest fixtures
  (`tmp_path`, `capsys`, `monkeypatch`, …). pytest runs without plugin
  auto-loading (installed plugins aren't loaded; `low` loads
  pytest-json-report itself) and without the built-in plugins only fixtures or
  unused features need (`-p no:...` for cacheprovider, pastebin, junitxml,
  doctest, setuponly, setupplan, stepwise, unittest, debugging, monkeypatch,
  tmpdir, recwarn and subtests; `pytestOptions` in
  `src/handlers/python/unit.go`). Each plugin costs time in every pytest run.
  Helpers that don't need their plugin still work, e.g. `pytest.raises`,
  `pytest.warns`, `pytest.approx` and `pytest.MonkeyPatch()`.
  With `low`, tests do share one interpreter, so module-level state in
  `submission` persists from one test to the next.
- Scripts run in a sandbox with no network and only the standard library plus
  whatever is installed system-wide.

### Input files

```jsonc
{ "path": "data.csv", "sha256": "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08" }
// or, to add the file to the cache if it isn't there yet:
{ "path": "data.csv", "sha256": "9f86...", "base64": "aWQsbGFiZWwK..." }
{ "path": "data.csv", "sha256": "9f86...", "uri": "file:///mnt/shared/data.csv" }
{ "path": "data.csv", "sha256": "9f86...", "uri": "https://storage.example.com/data.csv?X-Signature=..." }
```

| Field | Type | Notes |
|---|---|---|
| `path` | string | **Required.** File name in the case's working directory. A plain name: no `/`, `\`, `:` or `=`, not `.` or `..`, at most 255 bytes, not starting with `__`, and not one of `submission.py`, `submission_test.py`, `conftest.py`, `tests.json`, `runner.py`, `config.json`, `report.json`, `.config`, or one of pytest's config files (`pytest.ini`, `.pytest.ini`, `pytest.toml`, `.pytest.toml`, `pyproject.toml`, `tox.ini`, `setup.cfg`), which pytest would read in `high` and `extra_high` unit sets. |
| `sha256` | string | **Required.** SHA-256 of the content, 64 lower-case hex digits. |
| `base64` | string | Optional. The content, in standard base64 (with padding; line breaks are ignored). Used only if the file isn't cached. |
| `uri` | string | Optional; not together with `base64`. Where to get the content if the file isn't cached: `file:///<absolute path>` (shared storage on the same system; only inside the executor's `FILE_URI_ALLOWED_DIRS`, so disabled by default) or `http://` / `https://` (a public or pre-signed URL: no credentials or extra headers are sent; up to 5 redirects; may be limited by `FILE_URI_ALLOWED_PREFIXES` and `FILE_URI_BLOCK_PRIVATE_IPS`). |

- A set's `files` go to every case of the set. When a case's `files` has the
  same `path` as the set's, the case's file replaces it for that case.
- `path`s must be unique within one `files` list, and a list has at most
  **64** files.
- A file that is in the [file cache](#file-cache) is used as it is: its
  `base64` or `uri` is ignored (not decoded or fetched).
- If a file that isn't cached has neither `base64` nor `uri`, the request fails
  with [`409`](#errors) and nothing runs (nothing is fetched either). Upload the
  files listed in `missing` and retry. The empty file is the exception: it is
  added without a source, since an empty `base64` means no data.
- Otherwise the missing files are fetched or decoded (up to 8 at a time), checked
  against their `sha256` and added to the cache before anything runs. A hash
  listed several times needs a source only once; `base64` is preferred over
  `uri`. Concurrent requests fetching the same file from the same URI download
  it once. If any file fails, the request fails (`422`, `502` or `507`, with
  a `failed` list, see [Errors](#errors)) and nothing runs. The files that
  succeeded stay cached.
- Files are placed in the case's **working directory**, so open them with
  relative paths (`open("data.csv")`):

  | Level | Working directory |
  |---|---|
  | `high`, `extra_high` | `/box` (next to `submission.py`) |
  | `medium` (stdio and unit), `low` (unit) | `/box/cases/<i>`, one per case of the batch/set, even when the case has no files |

  In `medium` stdio sets, the batch runner changes into it before running the
  case. In unit sets, each test changes into it before importing the
  submission and running its script, and changes back afterwards. In `low`,
  the submission is imported only once (by the first test), so module-level
  code that reads files sees the first test's files.
- Writing to an input file fails (mode `0444`). The working directory is
  writable, so new files can be created next to them. The rest depends on the
  executor's `INPUT_FILE_MODE` (see the README's
  [Input file modes](../README.md#input-file-modes)):
  - `mount` (default): files are **read-only bind mounts** of the cached files
    (`noexec`). Opening one for writing raises `PermissionError`, except with
    `"w"` (which truncates): that raises `OSError` with `EROFS`
    (`Read-only file system`). Catch `OSError` to handle both. `chmod`, `utime`, deleting, renaming or replacing them, and
    unmounting or remounting them, fail with other `OSError`s (`EROFS`,
    `EBUSY`, `EPERM`, ...). They don't use sandbox space. Each mount adds
    roughly 0.05 ms to sandbox setup (one mount per file per case).
  - `copy`: files are copied into the sandbox, once per sandbox, and
    hard-linked for the other cases in it. Depending on the setup, a program
    may be able to `chmod`, change or delete its copy. In `medium`, that
    affects the other cases of its batch.

### Limits

Every `limit` object has the same shape. Every field is optional, and missing
fields get the default for that context.

```jsonc
{
  "time": {
    "cpu": 5,           // CPU-time limit (user + system), seconds (float, > 0)
    "wall": 0           // wall-clock limit, seconds (float, >= 0; 0 = auto)
  },
  "memory": 536870912,  // memory limit of all processes together, bytes (> 0)
  "processes": 1,       // max processes/threads (> 0)
  "cpus": 1,            // CPUs' worth of time the processes get at once (float, > 0)
  "open_files": 16,     // max open file descriptors (> 0)
  "output_size": 1048576 // max size of any written file, incl. stdout, bytes (> 0)
}
```

- `time.wall` = `0` means **auto**: `max(4 × cpu, cpu + 4)` seconds.
- The limits are enforced with control groups (see the README's
  [Control groups](../README.md#control-groups); a server with
  `ISOLATE_CGROUP=off`, for development only, only approximates `memory`,
  `processes` and `cpus`). They apply to **all the program's processes
  together**: its threads, subprocesses and whatever they start.
- `memory` limits actual memory use (not address space), including files the
  program writes to the sandbox when the box root is a tmpfs, as in the
  Docker image, and the page cache of files it is the first to read (e.g. a
  large input file nothing else has read yet). Swap is off. A program over its limit is killed by the OOM
  killer and gets `MLE`. Memory the program inherits from a
  [fork server](#fork-servers) or the `medium` batch runner and doesn't modify
  doesn't count.
- `processes` counts threads too. Math libraries are already limited to one
  thread (see the README's *Sandbox environment*), and the default of 1
  allows no other thread or process. Raise it for programs that need threads
  (e.g. `threading`, `multiprocessing`, torch `DataLoader` workers).
- `cpus` is how many CPUs' worth of time the program's processes get at once:
  with `1`, 3 busy processes share one CPU; `0.5` gives half of one. It
  doesn't change `time.cpu`, which counts the CPU time of all of them.
- Values above the maximum are rejected with `422`.
- <a id="medium-case-limits"></a>In `medium`, the set's `limit` applies to the
  whole sandbox (the batch runner and all its cases together), and each
  case's `memory`, `processes`, `cpus`, `open_files` and `output_size` are
  applied inside it, so they can't exceed the set's:
  - A case value above the set's value is rejected with `422`. For
    `open_files`, the case value must be at least 1 below the set's, because
    the batch runner keeps one file descriptor open in every case.
  - A case field that is left out gets the case default, capped at the set's
    value (minus 1 for `open_files`). So lowering a set limit lowers the
    cases' defaults too.
  - The set's `processes` must be at least the number of cases in a batch
    plus 1 (`min(cases, 64) + 1`), for the batch runner and one process per
    case. The default of 128 always is. A batch of more than 16 cases is
    forked faster by up to 3 helper processes running in parallel, which the
    runner only starts if the limit leaves room for them (the default always
    does); with a tighter limit, it forks every case itself.
  - The set's `open_files` must also leave room for the batch runner, which
    keeps one file descriptor open per case of the batch, plus the ones
    Python itself uses. This isn't checked: if it's too low, the cases get
    `IE`. With 64 cases, 40 was too low and 80 was enough. The default of 512
    is always enough.

**Defaults and maxima.** MiB = 1,048,576 bytes.

| Context | | `time.cpu` | `time.wall` | `memory` | `processes` | `cpus` | `open_files` | `output_size` |
|---|---|---|---|---|---|---|---|---|
| Stdio **case** | default | 5 s | auto (20 s) | 512 MiB | 1 | 1 | 16 | 1 MiB |
| | max | 15 s | 60 s | 8 GiB | 4 | 4 | 64 | 16 MiB |
| Unit **case** | default | 5 s | auto (20 s) | 512 MiB | 1 | 1 | 32 | 1 MiB |
| | max | 15 s | 60 s | 8 GiB | 4 | 4 | 64 | 16 MiB |
| Stdio / unit **set (batch)** | default | 10 s | auto (40 s) | 4 GiB | 128 | 8 | 512 | 4 MiB |
| | max | 15 s | 60 s | 16 GiB | 256 | 16 | 1024 | 16 MiB |

These values are compiled in (`src/handlers/python/config.go`).

**The defaults are sized for typical code using the scientific packages**
(sets of up to ~10 cases), so most of it runs without raising any limit.
Importing them takes noticeable CPU time (CPU time of one `extra_high` case
that imports the library, including ~0.01 s to start Python, on an idle
24-thread machine; more when many cases run in parallel):

| Library | numpy | scipy | pandas | opencv | scikit-learn | torch | torchvision |
|---|---|---|---|---|---|---|---|
| CPU time | 0.06 s | 0.08 s | 0.24 s | 0.09 s | 0.9 s | 1.2 s | 2.2 s |

In `extra_high`, every case pays this cost: 10 cases importing torchvision
take up to ~3.5 s of CPU time each (24-core machine, defaults). In `low`,
`medium` and `high`, programs normally start from a
[fork server](#fork-servers) that has already imported them, so they don't
pay it (and in `medium`, without fork servers, the batch runner imports them
once for the whole batch, see [pre-importing](#medium-preimport) below). Code that
does real work on top of importing torch/torchvision may need a higher
`time.cpu`. A case stuck in an infinite loop runs for 5 s of CPU time (up to
20 s of wall time) before it gets `TLE`.

<a id="fork-servers"></a>**Fork servers.** In `low`, `medium` and `high`,
the program (in `medium`, the batch runner; in `low`, pytest) is normally
forked from a fork server: a Python process that has already imported the
packages the code mentions. Stdio code that mentions none gets one with only
the standard library; unit tests and code that mentions numpy get pytest and
numpy; code that mentions pandas, scipy, sklearn, cv2 or matplotlib gets those
too, and code that mentions torch or torchvision gets everything (with the
common submodules). See
[FORK_SERVER.md](FORK_SERVER.md#fork-server-kinds). What this changes in the
response:

- `time` doesn't include importing the pre-imported packages, and in `medium`
  and `low` the batch runner's pre-imports are already done, so they don't
  count towards the set-level `time.cpu` either. It does include the CPU time
  for tearing down the inherited memory when the program exits: ~1 ms, up to
  ~10 ms for code that mentions torch.
- `memory` (reported, and limited) doesn't include the fork server's memory
  that the program inherited, only what it allocated or modified itself: a
  trivial program reports ~1–4 MiB whatever it mentions, where a new
  interpreter that imports torch reports ~150 MiB.
- Import-time side effects and warnings of the pre-imported packages happen
  once, in the fork server, and don't appear in `output`.

Use `extra_high` when `time` and `memory` must be accurate: it always starts a
new interpreter. When no fork server is ready (they're starting, disabled or
turned off, see `GET /health`), the other levels start a new interpreter too,
and `high` measures like `extra_high`.

> In `medium`, a batch runs up to 64 cases **in parallel inside one sandbox**.
> - <a id="medium-preimport"></a>**Pre-importing.** Before forking the cases,
>   the batch runner imports the packages among numpy, pandas, scipy, sklearn,
>   cv2, matplotlib, torch and torchvision that the submission (or, for unit
>   sets, a test script) imports. The cases inherit them, so their own
>   `import` is just a lookup. Only `import` statements written in the code are
>   found (not `importlib`, `__import__` or code passed through stdin), and a
>   failed pre-import is ignored (the case then imports the package itself and
>   reports any error). This favours speed over isolation:
>   - the import time counts towards the set-level `time.cpu` (once per batch;
>     all eight packages take 5–7 s) instead of each case's `time.cpu`, so
>     `time` is lower than in `high` for the same code;
>   - pages shared with the runner don't count towards a case's `memory`, so
>     it can also be lower than in `high` (unless the runner itself came from
>     a fork server that had already imported them);
>   - import-time side effects and warnings happen once, in the runner, and
>     don't appear in the cases' output.
>
>   64 cases that import a package and add two numbers, without fork servers
>   (24-thread machine; "without" imports it with `__import__`, which the
>   batch runner doesn't see):
>
>   | Package | Batch wall time, without → with pre-import | Case CPU time, without → with |
>   |---|---|---|
>   | numpy | 0.28 s → 0.12 s | 0.072 s → 0.001 s |
>   | pandas | 1.14 s → 0.31 s | 0.37 s → 0.003 s |
>   | scikit-learn | 3.91 s → 0.93 s | 1.37 s → 0.005 s |
>   | torch | 5.19 s → 1.17 s | 1.86 s → 0.005 s |
>
>   With fork servers, the batch runner starts with them already imported,
>   and what remains is forking each case from a larger process: ~0.06 s for
>   numpy, ~0.19 s for pandas and scikit-learn, ~0.3 s for torch (see
>   [FORK_SERVER.md § Performance](FORK_SERVER.md#performance)).
>
>   For unit sets, the runner also always pre-imports pytest, its built-in
>   plugins and the modules they use, which every case's
>   `pytest.main` would otherwise import: ~0.1 s less CPU time per case.
>
> - The set-level `time.cpu` only counts the batch runner itself (including
>   its pre-imports), not the cases. The set-level **wall** limit is what
>   bounds the whole batch, so it must exceed the runner's pre-imports plus
>   the slowest case's run time, with all cases competing for the CPU (and
>   for the set's `cpus`). When no fork server is ready, the runner's own CPU
>   time can't be told apart from its cases', so only the wall limit applies.
> - The set's `memory`, `processes` and `cpus` limits apply to the **whole
>   batch**: the runner and all of its cases. Pre-imported packages are shared
>   copy-on-write, but code that isn't pre-imported is not: importing torch
>   uses ~230 MiB and torchvision ~350 MiB per case, so 10 cases importing
>   torchvision themselves need ~3.5 GiB, close to the default 4 GiB, and a
>   full batch of 64 would need ~22 GiB. Raise the set's `memory` (up to
>   16 GiB) or use `high` for memory-heavy code. The default `cpus` of 8 means
>   the cases of a batch share 8 CPUs' worth of time.
> - Each case's own limits apply to its own cgroup when the batch runner was
>   forked from a [fork server](#fork-servers) (the normal case). When none is
>   ready, the cases share the batch's cgroup: a case's `memory` is then only
>   checked after it ran (peak RSS over the limit is `MLE`), its `time` and
>   `memory` are its own process's, and it can't start threads or processes
>   (its `processes` limit is enforced per user, and the batch's processes
>   already exceed it).
> - If the batch as a whole hits its set-level limit, the cases that hadn't
>   finished get that status (`TLE`, `MLE` or `OLE`). Cases that already
>   finished keep their own results.

---

## Response

`200 OK` whenever the request is valid and could be run, even when every case
failed.

```jsonc
{
  "stdio_sets": [   // one array per request stdio_sets entry, same order
    [ { "output": "3\n", "status": "OK", "exit_code": 0, "exit_signal": 0, "time": 0.012, "memory": 9437184 } ]
  ],
  "unit_sets": [    // one array per request unit_sets entry, same order
    [ { "output": "", "passed": true, "status": "OK", "exit_code": 0, "exit_signal": 0, "time": 0.0004, "memory": 0 } ]
  ]
}
```

`stdio_sets[i][j]` is the result of `stdio_sets[i].cases[j]`, and `unit_sets[i][j]`
is the result of `unit_sets[i].cases[j]`. Both arrays are always present and
are `[]` when there are no sets.

| Field | Type | Description |
|---|---|---|
| `output` | string | Stdio: merged stdout and stderr. Unit: see [per-level behaviour](#per-level-behaviour). Invalid UTF-8 is replaced with `U+FFFD`. |
| `passed` | bool | *(unit sets only)* Whether the test passed. |
| `status` | string | See [Statuses](#statuses). |
| `exit_code` | int | Process exit code. |
| `exit_signal` | int | Terminating signal number, or `0`. |
| `time` | float | CPU time in seconds, of all the program's processes. |
| `memory` | int | Peak memory in bytes, of all the program's processes (see [Limits](#limits)). |

### Statuses

Statuses are checked in this order, and the first match wins:

| Status | Meaning | Rule |
|---|---|---|
| `IE` | Internal error | The sandbox failed (isolate error, the batch runner crashed, the pytest report couldn't be read and so on). Not the submission's fault. Check the logs. |
| `TLE` | Time limit exceeded | The process was killed for timing out, or used more CPU or wall time than its limit. |
| `MLE` | Memory limit exceeded | The OOM killer killed a process of the program for its memory limit (or, in `medium`, the set's), **or** a non-zero exit whose output ends with an allocation failure (`MemoryError`, numpy's `_ArrayMemoryError`, torch's `can't allocate memory`, `std::bad_alloc`, …), **or** peak memory > `memory`. Without control groups (development only), also a non-zero exit with peak RSS > `min(80 % of limit, limit − 2 MiB)`. |
| `OLE` | Output limit exceeded | A non-zero exit, and output length ≥ `output_size`. |
| `RE` | Runtime error | Non-zero exit code or killed by a signal. For unit tests this includes **failed assertions**, and in `medium`, `high` and `extra_high`, a test whose process exited with code 0 before its script finished (e.g. the code called `os._exit(0)`); `exit_code` is then `0`. |
| `OK` | Ran to completion | Exit code 0. For stdio this does **not** mean the output is correct. |

`TLE` and an OOM kill's `MLE` are exact. `OLE`, and `MLE` from an allocation
failure, are detected heuristically (the program fails when a write or an
allocation fails). Treat those as best-effort labels.

### Per-level behaviour

| | `output` | `time` / `memory` | `passed` |
|---|---|---|---|
| Stdio `medium` / `high` / `extra_high` | stdout + stderr | measured for each case (see [fork servers](#fork-servers) for `medium` and `high`) | — |
| Unit `medium` / `high` / `extra_high` | full pytest terminal output for that test | measured for each case (see [fork servers](#fork-servers) for `medium` and `high`) | `status == "OK"`: exit code 0, and the test's script ran to the end |
| Unit `low` | Failure report only (pytest `longrepr` for setup/call/teardown). Empty when the test passed. | `time` = pytest's duration for the test (wall-clock); `memory` = peak memory of the whole pytest run, the same for every test in the set | pytest outcome is `passed` |

More unit `low` details:

- A test that fails gets `status: "RE"` with a synthesised `exit_code: 1`.
- If the pytest run as a whole hits a set-level limit or an internal error,
  **every** case gets that status (`TLE`/`MLE`/`OLE`/`IE`). For a limit
  status, `memory` is still the run's peak memory; all other fields are zeroed.
- Before running pytest, the set's sandbox pre-imports the same packages as a
  [medium batch](#medium-preimport) (the ones the submission or a test script
  imports). So the first test that imports, say, torch isn't charged for
  importing it in its `time`. The import time still counts towards the
  set-level limit. The submission itself is still imported by the first test,
  so its module-level code counts towards that test's `time`.

---

## Errors

| Status | When | Body |
|---|---|---|
| `400 Bad Request` | The body is not a JSON object (malformed, empty, an array and so on). | `{"errors": ["JSON parse error: <detail>"], "properties": {}}` |
| `401 Unauthorized` | API keys are configured and the request has no valid `Authorization: Bearer <key>`. | `{"errors": ["a valid API key is required: ..."], "properties": {}}` |
| `422 Unprocessable Entity` | A field fails validation. | A nested error tree (see below). |
| `409 Conflict` | Some [input files](#input-files) are not in the file cache and have no `base64` or `uri`. Nothing was run. Upload them (`PUT /files/<sha256>`) and retry. | `{"errors": ["some input files are not in the file cache and have no base64 or uri; ..."], "properties": {}, "missing": ["<sha256>", ...]}`. `missing` is sorted and has no duplicates. |
| `413 Request Entity Too Large` | The body, or the decompressed body, is larger than `MAX_REQUEST_BODY_SIZE` (default 16 MiB). | `{"errors": ["the request body is larger than the maximum of 16777216 bytes"], "properties": {}}` |
| `415 Unsupported Media Type` | Unknown `Content-Encoding`. | error body |
| `422 Unprocessable Entity` (input files) | An input file's `base64` or `uri` is unusable: invalid base64, a `uri` that isn't allowed (`file://` disabled or outside the allowed directories, not a regular file, URL not matching the allowed prefixes, non-public address blocked), content that doesn't match `sha256`, or a file larger than `FILE_MAX_SIZE`. Nothing was run. | `{"errors": ["some input files could not be added to the file cache"], "properties": {}, "failed": [{"sha256": "...", "error": "..."}]}` (also for `502` and `507`). |
| `502 Bad Gateway` | An input file's `uri` couldn't be read: connection failure, an answer other than `200`, more than 5 redirects, a timeout (`FILE_FETCH_TIMEOUT`, default 60 s), or a `file://` path that doesn't exist or can't be read. If some files gave `422` errors too, the status is `422`. Nothing was run. | as above, with `failed`. A URL's query isn't repeated in `error`. |
| `507 Insufficient Storage` | An input file doesn't fit in the file cache even after evicting every file not in use. Retry later. | as above, with `failed` |
| `503 Service Unavailable` | Some part of the request waited longer than `ISOLATE_BOX_WAIT_TIMEOUT` (default 60 s) for a free sandbox, or the server is shutting down. Nothing is returned for the request's other cases; retry later. | `{"errors": ["no sandbox became available within 1m0s; try again later"], "properties": {}}` |
| `500 Internal Server Error` | Unexpected failure in the service itself. | `{"errors": ["internal error"], "properties": {}}` |
| `404` / `405` | Wrong path or method. | Fiber's default error body. |

The `422` body mirrors the shape of the request. Objects get `properties`,
arrays get `items` (index-aligned), and every node has an `errors` list.
Example, from the actual validator output:

```json
{
  "errors": [],
  "properties": {
    "version":    { "errors": ["unsupported version"] },
    "submission": { "errors": ["submission is required"] },
    "stdio_sets": {
      "errors": [],
      "items": [
        {
          "errors": [],
          "isolation_level": { "errors": ["invalid isolation level"] },
          "cases": {
            "errors": [],
            "items": [
              { "errors": [], "limit": { "errors": [], "memory": { "errors": ["stdio case memory limit must be positive"] } } }
            ]
          }
        }
      ]
    }
  }
}
```

Validation happens before the file-cache check, so a request with both
invalid fields and missing files gets `422`. Authentication comes first of
all (`401`).

---

## File cache

Input files are stored on the executor under their SHA-256 hash. The cache
survives restarts and is limited to `FILE_CACHE_MAX_SIZE`: when an upload
doesn't fit, the least recently used files are deleted, except files that a
running request uses. A file counts as used when it is uploaded and whenever
a request references it.

Clients don't need to track what is cached. Send `/python/execute` with the
hashes, and on `409` upload the `missing` files and retry:

```bash
sha=$(sha256sum data.csv | cut -d' ' -f1)
curl -s -X PUT --data-binary @data.csv http://localhost:6173/files/$sha
```

(Use `--data-binary`; `-d` strips newlines.) A file evicted between the upload
and the retry gives another `409`, so retry a limited number of times.

Instead of uploading, a request can carry the files it needs (`base64`) or say
where to get them (`uri`), see [Input files](#input-files). They are then
added to the cache the same way, so later requests can refer to them by hash
alone.

### `PUT /files/:sha256`

The body is the raw file content. Any `Content-Type` is fine, and
`Content-Encoding` is ignored: the bytes are stored as received. The body is
streamed to disk and hashed. It is stored only if its SHA-256 equals
`:sha256`.

| Status | When | Body |
|---|---|---|
| `201 Created` | The file was stored. | `{"sha256": "...", "size": 1234}` |
| `200 OK` | The file was already cached (the body is not read). | `{"sha256": "...", "size": 1234}` |
| `400 Bad Request` | `:sha256` is not 64 lower-case hex digits. | error body |
| `413 Request Entity Too Large` | The file is larger than `FILE_MAX_SIZE` (default 1 GiB) or `FILE_CACHE_MAX_SIZE`. | error body |
| `422 Unprocessable Entity` | The content's SHA-256 doesn't match `:sha256`. Nothing is stored. | error body |
| `507 Insufficient Storage` | The file doesn't fit even after evicting every file not in use. Retry later. | error body |

Error bodies have the usual shape: `{"errors": ["..."], "properties": {}}`.

### `HEAD /files/:sha256`

`200` if the file is cached (with its size in the `X-File-Size` header), `404`
if not, `400` if `:sha256` is malformed. It doesn't count as using the file.
You don't need it for the normal flow (the `409` response already says what is
missing), but it is handy for pre-uploading.

---

## Languages

`GET /languages` lists the languages the executor runs and the `version`s a
request may ask for (`PYTHON_AVAILABLE_VERSIONS` for Python):

```json
{ "languages": [ { "name": "python", "versions": ["3.13"] } ] }
```

`GET /languages/python` returns one entry, `{"name": "python", "versions": ["3.13"]}`,
and an unknown name gives `404`.

---

## Examples

### Stdio, one case per sandbox, custom limits

```json
{
  "version": "3.13",
  "submission": "import sys\nn = int(sys.stdin.readline())\nprint(sum(range(n + 1)))",
  "stdio_sets": [
    {
      "isolation_level": "high",
      "cases": [
        { "input": "10\n" },
        { "input": "100000000\n", "limit": { "time": { "cpu": 2 }, "memory": 67108864 } }
      ]
    }
  ]
}
```

### Unit tests

```json
{
  "version": "3.13",
  "submission": "def add(a, b):\n    return a + b\n",
  "unit_sets": [
    {
      "cases": [
        { "script": "assert submission.add(1, 2) == 3" },
        { "script": "result = submission.add(-1, 1)\nassert result == 0, f'got {result}'" }
      ]
    }
  ]
}
```

Possible response (values are examples):

```json
{
  "stdio_sets": [],
  "unit_sets": [[
    { "output": "", "passed": true, "status": "OK", "exit_code": 0, "exit_signal": 0, "time": 0.0003, "memory": 0 },
    { "output": "", "passed": true, "status": "OK", "exit_code": 0, "exit_signal": 0, "time": 0.0002, "memory": 0 }
  ]]
}
```

### Per-case input files

Each case gets its own `data.txt`, and every case also gets `labels.csv`. The
second case replaces `labels.csv` with its own version.

```json
{
  "version": "3.13",
  "submission": "import csv\nrows = list(csv.reader(open('labels.csv')))\nprint(open('data.txt').read().strip(), len(rows))",
  "stdio_sets": [
    {
      "files": [{ "path": "labels.csv", "sha256": "<sha256 of labels.csv>" }],
      "cases": [
        { "files": [{ "path": "data.txt", "sha256": "<sha256 of case 1 data.txt>" }] },
        { "files": [
            { "path": "data.txt",   "sha256": "<sha256 of case 2 data.txt>" },
            { "path": "labels.csv", "sha256": "<sha256 of another labels.csv>" }
        ] }
      ]
    }
  ]
}
```

If some of these files aren't cached yet, the response is:

```json
{
  "errors": ["some input files are not in the file cache; upload them with PUT /files/<sha256> and retry"],
  "properties": {},
  "missing": ["<sha256 of case 2 data.txt>"]
}
```
