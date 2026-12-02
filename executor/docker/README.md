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

For production, copy the security settings below into your own compose file.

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
  - apparmor=nextgen-executor
```

On hosts with AppArmor (Ubuntu, Debian, SUSE), Docker applies its
`docker-default` profile, which denies **all** mounts, so isolate fails even
with `SYS_ADMIN`. `apparmor-profile` is `docker-default` with that one rule
replaced by the specific mounts isolate performs, all under
`/var/lib/isolate`.

The profile must be loaded on the **host** before the container starts:

```bash
sudo apparmor_parser -r -W docker/apparmor-profile
# to load it at boot:
sudo cp docker/apparmor-profile /etc/apparmor.d/nextgen-executor
```

- Hosts without AppArmor (e.g. WSL2, Fedora/RHEL with SELinux) ignore the
  setting.
- If the profile isn't loaded on an AppArmor host, the container fails to start
  (`profile not found`).
- As a fallback, `EXECUTOR_APPARMOR_PROFILE=unconfined docker compose up` runs
  without AppArmor confinement. The seccomp profile and capability limits still
  apply.

> The AppArmor profile parses with AppArmor 5.0, but it has **not yet been
> tested** on a host with AppArmor enforcing. If isolate fails with a mount
> error there, check `sudo dmesg | grep -i apparmor` (or `journalctl -k`) for
> `DENIED` lines with `operation="mount"`. They name the exact flags and paths
> to add.

### Other settings

- `no-new-privileges:true`: nothing in the container can gain privileges
  through setuid binaries. The executor runs as root in the container, so
  isolate doesn't need setuid.
- `stop_grace_period` longer than `SHUTDOWN_TIMEOUT`, so in-flight requests can
  finish (or be aborted and cleaned up) before Docker kills the container.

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
