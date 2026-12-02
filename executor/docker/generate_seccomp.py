#!/usr/bin/env python3
"""Generate docker/seccomp.json from Docker's default seccomp profile.

Docker's default profile (moby/profiles/seccomp/default.json) only allows the
namespace and mount syscalls isolate needs when the container has
CAP_SYS_ADMIN, and expresses that with Docker-specific "includes"/"excludes"
conditions. Other runtimes (containerd/Kubernetes "Localhost" profiles,
Podman, ...) don't evaluate those conditions the same way.

This script resolves every condition for one architecture and for the exact
capability set the executor runs with, adds the syscalls isolate needs
unconditionally, and writes a plain profile without any conditions.

Usage:
    python3 docker/generate_seccomp.py [path-or-URL-of-default.json]
"""

import json
import sys
import urllib.request
from pathlib import Path

DEFAULT_PROFILE_URL = "https://raw.githubusercontent.com/moby/profiles/main/seccomp/default.json"

# Must match cap_add in docker-compose.yml (and docker/README.md).
CAPABILITIES = {
    "CAP_SYS_ADMIN",  # namespaces, mounts
    "CAP_NET_ADMIN",  # bring up loopback in the sandbox's network namespace
    "CAP_CHOWN",
    "CAP_DAC_OVERRIDE",
    "CAP_FOWNER",
    "CAP_SETUID",
    "CAP_SETGID",
    "CAP_SYS_CHROOT",
    "CAP_KILL",  # kill leftover sandbox processes on cleanup
}

# Docker architecture names (as used in the profile's "arches" conditions).
ARCH = "amd64"
SECCOMP_ARCHES = ["SCMP_ARCH_X86_64", "SCMP_ARCH_X86", "SCMP_ARCH_X32"]

# Syscalls isolate needs to build its sandbox, allowed without conditions.
ISOLATE_SYSCALLS = [
    "clone",  # with CLONE_NEW* flags
    "clone3",
    "unshare",
    "mount",
    "umount2",
    "pivot_root",
    "chroot",
]


def applies(rule: dict) -> bool:
    includes = rule.get("includes", {})
    excludes = rule.get("excludes", {})
    if "caps" in includes and not set(includes["caps"]) <= CAPABILITIES:
        return False
    if "arches" in includes and ARCH not in includes["arches"]:
        return False
    if "caps" in excludes and set(excludes["caps"]) & CAPABILITIES:
        return False
    if "arches" in excludes and ARCH in excludes["arches"]:
        return False
    if "minKernel" in includes:
        return False  # be conservative: these rules depend on the host kernel
    return True


def main() -> None:
    source = sys.argv[1] if len(sys.argv) > 1 else DEFAULT_PROFILE_URL
    if source.startswith(("http://", "https://")):
        with urllib.request.urlopen(source) as response:
            profile = json.load(response)
    else:
        profile = json.loads(Path(source).read_text())

    syscalls = []
    for rule in profile["syscalls"]:
        if not applies(rule):
            continue
        rule = {k: v for k, v in rule.items() if k not in ("includes", "excludes", "comment")}
        # isolate's syscalls get one unconditional rule below; drop narrower
        # rules for them (e.g. clone restricted to non-namespace flags).
        if rule.get("args") and set(rule["names"]) & set(ISOLATE_SYSCALLS):
            continue
        if rule["action"] != "SCMP_ACT_ALLOW" and set(rule["names"]) & set(ISOLATE_SYSCALLS):
            continue
        syscalls.append(rule)

    syscalls.append({"names": ISOLATE_SYSCALLS, "action": "SCMP_ACT_ALLOW"})

    resolved = {
        "defaultAction": profile["defaultAction"],
        "defaultErrnoRet": profile.get("defaultErrnoRet", 1),
        "architectures": SECCOMP_ARCHES,
        "syscalls": syscalls,
    }

    out = Path(__file__).with_name("seccomp.json")
    out.write_text(json.dumps(resolved, indent=2) + "\n")
    print(f"wrote {out} ({sum(len(r['names']) for r in syscalls)} syscall names in {len(syscalls)} rules)")


if __name__ == "__main__":
    main()
