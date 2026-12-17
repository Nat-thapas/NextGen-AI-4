#!/bin/sh
# Container entrypoint: gives isolate its control groups, then runs the
# command (the executor). See docker/README.md § Control groups.
#
# The container must have its own cgroup namespace (compose: `cgroup: private`,
# Docker's default with cgroup v2), so /sys/fs/cgroup is this container's
# subtree only. Docker mounts it read-only; with CAP_SYS_ADMIN it can be
# remounted read-write, which still only gives access to that subtree, under
# the limits Docker sets on the container.
#
# cgroup v2 doesn't let a cgroup whose children use controllers hold processes
# itself, so this container's processes (the init and this script, then the
# executor) move to a leaf, /init, and isolate's sandboxes get /isolate
# (cg_root in /etc/isolate, set in the Dockerfile).
set -eu

if [ "${ISOLATE_CGROUP:-on}" = on ]; then
	cg=/sys/fs/cgroup
	controllers="+cpu +memory +pids"
	if [ "$(cat /proc/self/cgroup)" != "0::/" ]; then
		echo "entrypoint: the container needs its own cgroup namespace (compose: cgroup: private) and cgroup v2; /proc/self/cgroup is: $(cat /proc/self/cgroup)" >&2
		exit 1
	fi
	if grep -q "^[^ ]* $cg cgroup2 ro[,]" /proc/mounts; then
		mount -o remount,rw "$cg"
	fi
	mkdir -p "$cg/init" "$cg/isolate"
	for pid in $(cat "$cg/cgroup.procs"); do
		# Processes that exited meanwhile can't be moved.
		echo "$pid" >"$cg/init/cgroup.procs" 2>/dev/null || true
	done
	echo "$controllers" >"$cg/cgroup.subtree_control"
	echo "$controllers" >"$cg/isolate/cgroup.subtree_control"
fi

exec "$@"
