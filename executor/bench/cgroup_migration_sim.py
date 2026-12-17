"""Measures what moving processes into their own cgroups costs under load.

Experiment for the cgroup2 favordynmods mount option (not part of the
executor; remove before merging). It runs 16 concurrent "batches", each forking
64 short children, with the children staying in their parent's cgroup or each
moving into its own (the medium batch runner's per-case cgroups), with
different controllers enabled. Compare the runs with and without favordynmods:

    # on the host (not in a container), as root; check that the mount
    # options then include favordynmods:
    mount -o remount,nsdelegate,favordynmods /sys/fs/cgroup
    grep cgroup2 /proc/mounts
    # with the executor container running (it delegates /sys/fs/cgroup/isolate):
    docker exec -i executor-executor-1 python3 - < bench/cgroup_migration_sim.py
    # back to the default:
    mount -o remount,nsdelegate /sys/fs/cgroup

The gap between "migrate=0" and "migrate=1" (no controllers) is the cost of the
moves themselves.
"""

import os, sys, time, statistics
base = "/sys/fs/cgroup/isolate"
B, N, REPS = 16, 64, 6
def w(path, v):
    fd = os.open(path, os.O_WRONLY); os.write(fd, v); os.close(fd)
def rmtree(d):
    if not os.path.isdir(d): return
    for e in os.listdir(d):
        if os.path.isdir(f"{d}/{e}"): rmtree(f"{d}/{e}")
    os.rmdir(d)
ballast = bytearray(32 << 20)
for i in range(0, len(ballast), 4096): ballast[i] = 1
def variant(ctrl, migrate):
    for b in range(B):
        d = f"{base}/csim-{b}"; rmtree(d); os.mkdir(d)
        if ctrl: w(d + "/cgroup.subtree_control", ctrl.encode())
        os.mkdir(d + "/program")
        for i in range(N): os.mkdir(f"{d}/case-{i}")
    results = []
    r, wfd = os.pipe()
    pids = []
    for b in range(B):
        pid = os.fork()
        if pid == 0:
            d = f"{base}/csim-{b}"
            w(d + "/program/cgroup.procs", b"0")
            procs = [os.open(f"{d}/case-{i}/cgroup.procs", os.O_WRONLY) for i in range(N)]
            ts = []
            for _ in range(REPS):
                t = time.perf_counter(); kids = []
                for i in range(N):
                    k = os.fork()
                    if k == 0:
                        if migrate: os.write(procs[i], b"0")
                        for j in range(0, 2 << 20, 4096): ballast[j] = 2
                        os._exit(0)
                    kids.append(k)
                for k in kids: os.waitpid(k, 0)
                ts.append(time.perf_counter() - t)
            os.write(wfd, f"{statistics.median(ts)}\n".encode()); os._exit(0)
        pids.append(pid)
    for p in pids: os.waitpid(p, 0)
    os.close(wfd)
    vals = [float(x) for x in os.read(r, 65536).split()]
    os.close(r)
    for b in range(B): rmtree(f"{base}/csim-{b}")
    return statistics.median(vals)
for ctrl, migrate in [("", 0), ("", 1), ("+pids", 1), ("+memory", 1), ("+cpu", 1), ("+memory +pids", 1), ("+cpu +memory +pids", 1)]:
    print(f"controllers={ctrl or 'none':20s} migrate={migrate}: {variant(ctrl, migrate)*1e3:7.1f} ms per batch (16 concurrent)", flush=True)
