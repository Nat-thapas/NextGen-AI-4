# Running the executor in Docker

The image (`Dockerfile` in the repository root) contains:

- the executor binary and its Python helper scripts (`/opt/executor`);
- [isolate](https://github.com/ioi/isolate) from its official Debian repository,
  pinned to a tested version (`ISOLATE_VERSION` build argument, see
  [Upgrading isolate](#upgrading-isolate));
- Debian trixie's Python 3.13, with the packages from
  [`requirements.txt`](requirements.txt) installed system-wide with pip:
  numpy, pandas, scipy, scikit-learn, opencv-python, matplotlib, and CPU-only
  torch and torchvision (plus pytest and pytest-json-report for unit tests);
- a pre-built matplotlib font cache (`/opt/executor/matplotlib-cache`).

The image is built and tested for **amd64 only**. isolate's Debian repository
also publishes arm64 packages, so an arm64 build should be possible, but
it is untested (the repository's `Release` file only lists amd64, and
`docker/seccomp.json` is generated for amd64; regenerate it with `ARCH` and
`SECCOMP_ARCHES` changed in `generate_seccomp.py`). The image is about 2.7 GB,
mostly torch.

`docker-compose.yml` in the repository root is a **local testing setup**:

```bash
docker compose up --build
curl http://127.0.0.1:6173/health

# run the integration tests against it (from the repository root)
EXECUTOR_TEST_URL=http://127.0.0.1:6173 PYTHON_AVAILABLE_VERSIONS=3.13 go test ./tests/ -v
```

For production, copy the security settings, `cgroup: private` (see
[Control groups](#control-groups)), the [tmpfs mounts](#tmpfs-mounts),
the [file cache volume](#file-cache-volume) and `init: true` (see
[Other settings](#other-settings)) below into your own compose file. If you
can tune the host's kernel, also turn on [multi-size THP](#host-tuning-multi-size-thp).

---

## Security settings

isolate creates its sandboxes with Linux namespaces, mounts and `chroot`, which
a default Docker container is not allowed to do. Instead of `privileged: true`,
the container gets exactly what isolate needs.

### Capabilities

```yaml
cap_drop: [ALL]
cap_add: [SYS_ADMIN, NET_ADMIN, CHOWN, DAC_OVERRIDE, FOWNER, SETUID, SETGID, SYS_CHROOT, KILL]
```

These were found by dropping capabilities one at a time (isolate 2.7):

| Capability | Used by isolate for | Without it |
|---|---|---|
| `SYS_ADMIN` | Creating namespaces, mounting the sandbox filesystem | `clone failed` / mounts fail |
| `NET_ADMIN` | Bringing up loopback in the sandbox's network namespace | `SIOCSIFFLAGS on 'lo' failed` |
| `CHOWN` | Giving box files to the sandbox user | `Cannot chown` |
| `DAC_OVERRIDE` | Accessing box directories owned by the sandbox user | `Permission denied` |
| `FOWNER` | `chmod` on sandbox directories | `Cannot chmod` |
| `SETUID`, `SETGID` | Switching to the sandbox user | `setresuid` fails; without `SETGID` isolate **hangs** |
| `SYS_CHROOT` | Entering the sandbox root | `Chroot failed` |
| `KILL` | Killing leftover sandbox processes (timeouts, cleanup) | Cleanup **hangs** after a time limit |

`FSETID`, `SETPCAP`, `MKNOD`, `SYS_RESOURCE` and Docker's other default
capabilities are not needed.

### seccomp: `docker/seccomp.json`

```yaml
security_opt:
  - seccomp=./docker/seccomp.json
```

Docker's default seccomp profile only allows `clone` with namespace flags,
`unshare`, `mount` and similar syscalls when the container has `CAP_SYS_ADMIN`.
It expresses that with Docker-specific `includes`/`excludes` conditions, which
other runtimes (containerd/Kubernetes `Localhost` profiles, Podman, ...) don't
evaluate the same way.

`seccomp.json` is generated from Docker's default profile by
[`generate_seccomp.py`](generate_seccomp.py). The script resolves every
condition for amd64 and the capability set above, and adds isolate's syscalls
unconditionally. The result is a plain profile that behaves the same on every
runtime. To regenerate it (e.g. after Docker updates its default profile, or
if you change the capabilities):

```bash
python3 docker/generate_seccomp.py            # downloads moby's default.json
python3 docker/generate_seccomp.py path/to/default.json
```

### AppArmor: `docker/apparmor-profile`

```yaml
security_opt:
  - apparmor=nextgen-ai-executor
```

On hosts with AppArmor (Ubuntu, Debian, SUSE), Docker applies its
`docker-default` profile, which denies **all** mounts, so isolate fails even
with `SYS_ADMIN`. `apparmor-profile` is `docker-default` with that one rule
replaced by the specific mounts isolate performs, all under
`/var/lib/isolate`, plus the one remount of `/sys/fs/cgroup` that the
entrypoint does (see [Control groups](#control-groups)). That includes the read-only bind mounts of
[input files](../README.md#input-files) from the file cache
(`/var/cache/nextgen-ai-executor/files`): if you change `FILE_CACHE_PATH`,
update that rule's source path too.

The profile must be loaded on the **host** before the container starts:

```bash
sudo apparmor_parser -r -W docker/apparmor-profile
# to load it at boot:
sudo cp docker/apparmor-profile /etc/apparmor.d/nextgen-ai-executor
```

- Hosts without AppArmor (e.g. WSL2, Fedora/RHEL with SELinux) ignore the
  setting.
- If the profile isn't loaded on an AppArmor host, the container fails to start
  (`profile not found`).
- As a fallback, `EXECUTOR_APPARMOR_PROFILE=unconfined docker compose up` runs
  without AppArmor confinement. The seccomp profile and capability limits still
  apply.

The profile has been tested on a host with AppArmor enforcing, including the
read-only bind mounts of input files (the full integration suite passes). If
isolate fails with a mount error after an isolate or Docker upgrade, check
`sudo dmesg | grep -i apparmor` (or `journalctl -k`) for `DENIED` lines with
`operation="mount"`. They name the exact flags and paths to add.

### Control groups

The executor limits and measures sandboxes with cgroup v2 (see the main
README's [Control groups](../README.md#control-groups)). In the container,
the image's entrypoint (`docker/entrypoint.sh`) sets them up before starting
the executor:

1. It checks that the container has its **own cgroup namespace**
   (`/proc/self/cgroup` is `0::/`), and refuses to start otherwise. With
   `cgroup: private` in the compose file (Docker's default on cgroup v2 hosts,
   explicit here), `/sys/fs/cgroup` is the container's own cgroup, under the
   limits Docker sets on the container: nothing in it can affect the host or
   other containers.
2. Docker mounts it **read-only**. The entrypoint remounts it read-write
   (with `CAP_SYS_ADMIN`, which isolate needs anyway). This is the only
   change to the container's settings: no new capability, no seccomp change
   (`mount` is already allowed for isolate), and one AppArmor rule
   (`remount /sys/fs/cgroup/`; Docker's profile doesn't otherwise restrict
   writes to `/sys/fs/cgroup`, it relies on the read-only mount).
3. A cgroup whose children use controllers can't hold processes itself, so
   it moves the container's processes (the init and itself, then the
   executor) to a leaf, `/init`. It enables the `cpu`, `memory` and `pids`
   controllers for the children of the root and of `/isolate`, isolate's
   cgroup root (`cg_root` in `/etc/isolate`, which the Dockerfile sets).

isolate's boxes then get `/isolate/box-<id>` (only for programs isolate runs
itself), and programs run by the fork servers `/isolate/executor-<id>`, kept
from one run to the next. To run without control groups (development
only), set `EXECUTOR_CGROUP=off` (`ISOLATE_CGROUP=off` in the container): the
entrypoint then changes nothing.

Requirements: a cgroup v2 host (all current distributions), Linux 5.19+
(memory peak measurement; 6.1+ recommended), with the `cpu`, `memory` and
`pids` controllers available to containers (Docker gives them by default).
Swap accounting (`memory.swap.max`) is used if the kernel has it, to keep
sandboxes out of swap.

If the container has a memory limit (`mem_limit`), it caps all sandboxes
together, on top of their own limits.

### Other settings

- `no-new-privileges:true`: nothing in the container can gain privileges
  through setuid binaries. The executor runs as root in the container, so
  isolate doesn't need setuid.
- `stop_grace_period` longer than `SHUTDOWN_TIMEOUT`, so in-flight requests can
  finish (or be aborted and cleaned up) before Docker kills the container.
- `init: true`: Docker's minimal init runs as PID 1 and reaps orphaned
  processes. If a [fork server](../docs/FORK_SERVER.md) dies while it runs
  jobs, the jobs are re-parented to PID 1. Without an init, PID 1 is the
  executor, which doesn't reap processes it didn't start, and each such job
  stays a zombie that keeps isolate from finishing its run until isolate's
  timeout.
- The fork servers need nothing beyond the settings above: `CAP_SYS_ADMIN`
  (for `setns`) and `CAP_SYS_CHROOT` are already there for isolate, the
  seccomp profile allows `setns`, `chroot`, `pidfd_open` and `close_range`,
  and AppArmor doesn't mediate `setns`.

---

## tmpfs mounts

Every execution creates, writes and deletes files in isolate's box root, the
executor's `TEMP_PATH` and isolate's lock directory. The compose file keeps
these in RAM instead of the container's overlay filesystem:

```yaml
tmpfs:
  - /var/lib/isolate:mode=755,exec,size=${EXECUTOR_BOX_TMPFS_SIZE:-4G}
  - /tmp:mode=1777,size=${EXECUTOR_TMP_TMPFS_SIZE:-2G}
  - /run:mode=755,size=16M
```

| Mount | Holds | Notes |
|---|---|---|
| `/var/lib/isolate` | isolate's box root: the submission, helper scripts, everything a submission writes to `/box` or `/tmp` inside the sandbox, and the per-case output files of a `medium` batch. [Input files](../README.md#input-files) are bind-mounted from the file cache volume and take no space here, except with `INPUT_FILE_MODE=copy`. | `mode=755` is **required**: isolate refuses a box root that non-root users can write to, and Docker's tmpfs default is `1777`. `exec` overrides Docker's default `noexec`, because the sandbox's `/box` and `/tmp` are bind mounts from here. |
| `/tmp` | `TEMP_PATH` (`/tmp/nextgen-ai-executor`): isolate metadata files, `low` unit test JSON reports, `medium` batch case outputs copied out of the box | Deleted after each request. Everything here is a fixed output file copied out of a box, so its size is bounded by the limits (see below). |
| `/run` | isolate's lock files (`/run/isolate/locks`) | They also disappear on container restart, so a crash can't leave stale locks behind. |

On a local WSL2 test machine (24 threads, isolate 2.7, fork servers on),
tmpfs makes requests about 10–25 % faster (median response time of the
[benchmark](../README.md#benchmarking)'s `latency` scenarios, with the
`tmpfs` section removed for the overlay column):

| Request | Overlay filesystem | tmpfs |
|---|---:|---:|
| 256 trivial cases, `high` isolation | 0.50 s | 0.40 s |
| 4 × 256 trivial cases, `medium` isolation | 0.42 s | 0.32 s |
| 64 cases that each write 5 MiB to `/tmp`, `high` | 0.17 s | 0.15 s |

Most of the time goes to starting isolate and Python, which tmpfs doesn't
change. The gain should be larger on hosts with slower disks or a slower
overlay filesystem.

**Memory.** tmpfs contents count towards the container's memory (and the
host's, if the container has no memory limit). They also count towards the
`memory` limit of the program that wrote them: with
[control groups](#control-groups), a submission can't write more to the box
than its memory limit allows, and `output_size` limits each file. The
executor's own files (the submission, input file copies, outputs copied out)
count towards the container only. Without control groups (development only),
only `output_size` applies, so a submission could fill the box root with many
files up to the tmpfs `size`. Keep the `size` caps either way:

- The box root needs room for all `CONCURRENT_EXEC_LIMIT` boxes at once. The
  default of 4 GiB is generous for typical submissions. Input files don't
  count: they are bind-mounted from the file cache volume. With
  `INPUT_FILE_MODE=copy` they do: every sandbox holds a copy of its files, so
  with large files and `high` isolation, e.g. 16 boxes × 200 MiB of files =
  3.2 GiB.
- A `medium` batch writes one output file per case (up to 64 cases), each up
  to the case's `output_size`: 64 MiB per batch with the default 1 MiB, 1 GiB
  with the maximum 16 MiB. They are held in the box until the batch ends, then
  copied to `/tmp`, so they briefly take space in both.
- `/tmp` holds only those copies and small files, so its default (2 GiB) is
  half the box root's. Sandboxed programs can't write to it directly. If you
  scale the caps, keep the box root the larger of the two. Change them with
  `EXECUTOR_BOX_TMPFS_SIZE` and `EXECUTOR_TMP_TMPFS_SIZE` (e.g.
  `EXECUTOR_BOX_TMPFS_SIZE=512M`).
- tmpfs only uses memory for files that exist. The box is deleted after each
  run, so the space is freed straight away.
- If the box root fills up, the run that filled it and any runs writing at the
  same time fail (usually `RE` or `IE`, often with empty output, because
  stdout can't be written either). Later runs work normally. The disk-backed
  default behaves the same way, only with a larger limit.
- If you set a container memory limit (`mem_limit`), allow for the tmpfs
  usage on top of what the sandboxed processes use.

---

## File cache volume

Uploaded [input files](../README.md#input-files) are kept in `FILE_CACHE_PATH`
(default `/var/cache/nextgen-ai-executor/files`). The compose file mounts a
named volume there, so the cache survives container restarts and image
rebuilds:

```yaml
services:
  executor:
    environment:
      FILE_CACHE_MAX_SIZE: ${EXECUTOR_FILE_CACHE_MAX_SIZE:-8G}
    volumes:
      - executor-files:/var/cache/nextgen-ai-executor

volumes:
  executor-files:
```

- The volume is **disk**, not tmpfs. Sandboxes read input files straight
  from it through read-only bind mounts, and the kernel's page cache keeps
  frequently used files in memory, shared by all sandboxes. (With
  `INPUT_FILE_MODE=copy` they are copied from it into each sandbox instead.)
- `FILE_CACHE_MAX_SIZE` (default 8 GiB) caps its size. The least recently
  used files are deleted when an upload doesn't fit. Make sure the volume's
  filesystem has that much free space, plus room for uploads in progress
  (they are written to `.tmp` in the volume before being checked).
- Without the volume, the cache lives in the container's writable layer and is
  lost when the container is recreated. That's harmless (the backend
  re-uploads files on `409`), only slower.
- Don't share one volume between several executor containers. Each one tracks
  the cache's size and evicts files on its own.
- To empty the cache: `docker compose down` then `docker volume rm <project>_executor-files`
  (the name is listed by `docker volume ls`).

---

## Host tuning: multi-size THP

If you can change the host kernel's settings, turn on **multi-size
transparent huge pages** (mTHP) for anonymous memory, and for shmem/tmpfs.
On the server it was tested on, it raised throughput in 13 of the 14
benchmark sets, by 3–23 % (most by 5–14 %), and cut the time to import heavy
packages by 9–23 % (see the table below). It's a host setting: nothing in the image or the
compose file changes, and the executor works the same without it. This is
separate from the fork servers' own [huge pages](../docs/FORK_SERVER.md#huge-pages),
which are 2 MiB pages and don't need any host change.

The settings tested, as kernel boot parameters. Only the parts marked as
changed differ between the two:

| Setting | Off (baseline) | On |
|---|---|---|
| `transparent_hugepage` | `madvise` | `madvise` |
| `thp_anon` | `16K-64K:never;128K-1M:never;2M:inherit` | `16K-64K:always;128K-1M:never;2M:inherit` (changed) |
| `transparent_hugepage_shmem` | `advise` | `advise` |
| `thp_shmem` | `16K-64K:never;128K-1M:never;2M:inherit` | `16K-64K:within_size;128K-1M:never;2M:inherit` (changed) |
| `transparent_hugepage_tmpfs` | `never` | `within_size` (changed) |
| defrag (`/sys/kernel/mm/transparent_hugepage/defrag`) | `defer+madvise` | `defer+madvise` |

As a single command line (the `;` is escaped for GRUB):

```text
transparent_hugepage=madvise thp_anon=16K-64K:always\;128K-1M:never\;2M:inherit transparent_hugepage_shmem=advise thp_shmem=16K-64K:within_size\;128K-1M:never\;2M:inherit transparent_hugepage_tmpfs=within_size
```

Notes:

- **What changes.** Small (16–64 KiB) huge pages for anonymous memory are
  `always` on. Larger sizes up to 1 MiB stay off, and 2 MiB keeps following the
  top-level `transparent_hugepage` setting (`madvise`, which the fork servers
  use). shmem and tmpfs (which includes the box root and `/tmp` [tmpfs
  mounts](#tmpfs-mounts)) use the same small sizes when a file is big enough
  to fill them (`within_size`).
- **Where the gain comes from** hasn't been isolated. Most of it is probably
  anonymous memory (fork, allocation or TLB misses: unknown), since most of
  the benchmark's cases write far less than 4 KiB to tmpfs. The 5 MiB write
  scenario may also gain from tmpfs; that's untested. The settings were
  tested together only, so apply them together.
- **CPU.** It was tested on AMD Zen 3. Zen CPUs coalesce adjacent page table
  entries in the TLB, which is probably a large part of the gain. As far as
  we know, Intel x86 CPUs don't, so expect less there. Benchmark on your
  own hardware if it matters.
- **How to apply them** (boot parameters, or the matching files under
  `/sys/kernel/mm/transparent_hugepage/` at runtime) and which kernel
  supports which settings is up to the deployment. The values above are what
  needs to change.

**Measured** with the [benchmark](../README.md#benchmarking)
(`go run ./bench -url ... -note ...`; the runs are
`bench/results/mthp-off.json` and `bench/results/mthp-on.json`). The server
was a 6-vCPU, 24 GB KVM VPS (AMD EPYC 7763, Zen 3, probably without boost),
on Ubuntu 26.04 with Linux 7.0. It ran the stock `docker-compose.yml` with
`CONCURRENT_EXEC_LIMIT=6`, and the benchmark ran from another machine over
the internet (~40 ms round trip, included in the response times). There
was one run of each setting, off then on, ~10 minutes apart. The
server's run-to-run noise wasn't measured, but it's believed to be lower
than the ±4 % of the machine behind the rest of the docs. These numbers are
only for comparing off with on: they aren't comparable with the docs'
other numbers, which come from a different machine.

| Scenario | Level | off → on |
|---|---|---|
| simple stdio, requests/s | `medium` | 94.7 → 116 (+23 %) |
| | `high` | 27.3 → 28.7 (+5 %) |
| | `extra_high` | 19.0 → 21.2 (+12 %) |
| complex stdio, requests/s | `medium` | 13.9 → 15.3 (+10 %) |
| | `high` | 11.6 → 13.1 (+13 %) |
| | `extra_high` | 0.27 → 0.30 (+10 %) |
| simple unit, requests/s | `low` | 53.4 → 56.3 (+5 %) |
| | `medium` | 8.0 → 7.6 (−5 %) |
| | `high` | 7.5 → 8.2 (+9 %) |
| | `extra_high` | 2.08 → 2.37 (+14 %) |
| complex unit, requests/s | `low` | 19.7 → 20.2 (+3 %) |
| | `medium` | 8.3 → 8.8 (+5 %) |
| | `high` | 7.8 → 8.3 (+6 %) |
| | `extra_high` | 0.23 → 0.25 (+10 %) |
| 1 trivial unit test, response time | `extra_high` | 0.29 → 0.26 s |
| 1 case importing pandas / sklearn / torch, response time | `extra_high` | 0.47 / 1.61 / 2.01 → 0.39 / 1.38 / 1.73 s (−14 to −17 %) |
| 64 cases importing pandas, response time | `medium` | 0.32 → 0.28 s |
| 64 cases importing torch, response time | `medium` | 0.43 → 0.34 s (−21 %) |
| 64 cases writing 5 MiB, response time | `high` | 0.40 → 0.30 s (−25 %) |

- **Throughput went up in all sets but one**, at every isolation level, with
  or without fork servers (`extra_high` doesn't use them). CPU time per case
  went down in nearly all of them. The exception, simple unit `medium`
  (−5 %), is a single run and most likely noise.
- **Code that touches a lot of memory gains most**: importing heavy packages
  (9–23 % less time for one case importing it), large `medium` batches from the bigger fork servers,
  and writing files.
- The other response time scenarios changed by a few milliseconds either
  way: trivial requests, numpy and input files, and the 64-case sklearn
  batch (0.28 → 0.30 s, within the ±10 % noise of these batches). That's
  small next to the network round trip.

---

## Configuration

The image sets these defaults (see the main README for all variables):

| Variable | Value |
|---|---|
| `HOST` / `PORT` | `0.0.0.0` / `6173` |
| `ISOLATE_PATH` | `/usr/bin/isolate` |
| `ISOLATE_BOXES_ROOT` | `/var/lib/isolate` |
| `PYTHON_AVAILABLE_VERSIONS` | `3.13` |
| `PYTHON_MATPLOTLIB_CACHE_DIR` | `/opt/executor/matplotlib-cache` |
| `FILE_CACHE_PATH` | `/var/cache/nextgen-ai-executor/files` (built-in default) |

To serve over a Unix socket instead of TCP, mount a shared directory and set
`SOCKET_PATH`:

```yaml
environment:
  SOCKET_PATH: /var/run/sockets/executor.sock
volumes:
  - executor-sockets:/var/run/sockets
```

## Adding Python packages

Add them to `requirements.txt` and rebuild. Packages must be installed
system-wide (which `pip install --break-system-packages` does) to be visible
inside the sandbox. If you change the matplotlib version, the font cache is
rebuilt automatically during the build.

Libraries that start thread pools should be limited to one thread, because
threads count towards the sandbox's process limit (default 1). The executor
already sets `OMP_NUM_THREADS`, `OPENBLAS_NUM_THREADS`, `MKL_NUM_THREADS`,
`OPENCV_FOR_THREADS_NUM` and similar for every sandbox (see `sandboxEnv` in
`src/handlers/python/config.go`).

## Upgrading isolate

The isolate version is pinned with the `ISOLATE_VERSION` build argument in
the `Dockerfile` (the repository keeps old versions available). The capability
set, `seccomp.json` and `apparmor-profile` were derived from isolate 2.7. When
upgrading:

1. Check isolate's changelog for new namespaces, mounts or syscalls.
2. Build with the new version (`docker compose build --build-arg ISOLATE_VERSION=<version>`
   or edit the `Dockerfile`) and run the integration tests against the
   container, as shown above.
3. If sandbox creation fails, the error names the failing step, as in the
   capabilities table. Test on an AppArmor host too.
