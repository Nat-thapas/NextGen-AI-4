package tests

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
)

// Control groups (ISOLATE_CGROUP, see src/sandbox/cgroup.go). These tests
// skip when the server runs without them (development only).

func requireCgroups(t *testing.T) {
	t.Helper()
	if !cgroupsOn(t, defaultServer) {
		t.Skip("the server doesn't use control groups (ISOLATE_CGROUP=off, see GET /health)")
	}
}

// cgroupLevels are the stdio isolation levels.
var cgroupLevels = []string{"medium", "high", "extra_high"}

// skipMediumWithoutCases skips a medium test whose cases need their own
// cgroups, which they only get when the batch runner comes from a fork server.
func skipMediumWithoutCases(t *testing.T, level string) {
	t.Helper()
	if level == "medium" && !forkServersReady(t, defaultServer) {
		t.Skip("medium cases get their own cgroups only from a fork server")
	}
}

// The memory limit applies to all of a program's processes together: a
// parent and a child using 300 MiB each exceed 512 MiB.
func TestCgroupMemoryCountsAllProcesses(t *testing.T) {
	requireCgroups(t)
	const program = `import os
def use(mib):
    b = bytearray(mib << 20)
    for i in range(0, len(b), 4096):
        b[i] = 1
    return b
mine = use(300)
pid = os.fork()
if pid == 0:
    theirs = use(300)
    os._exit(0)
_, status = os.waitpid(pid, 0)
print("child status", status)
`
	for _, level := range cgroupLevels {
		t.Run(level, func(t *testing.T) {
			skipMediumWithoutCases(t, level)
			limit := map[string]any{"memory": 512 << 20, "processes": 2}
			res := mustExecute(t, defaultServer, stdioRequest(program, level, nil, withLimit(input(""), limit)))
			r := res.StdioSets[0][0]
			// The OOM killer may pick either process: the child (then the
			// parent prints its status and the run is MLE anyway) or the parent.
			expectStatus(t, r, "MLE")
		})
	}
}

// cpusProgram starts 3 processes that each use 0.5 s of CPU time, and prints
// the wall-clock time they took.
const cpusProgram = `import os, time
start = time.time()
kids = []
for _ in range(3):
    pid = os.fork()
    if pid == 0:
        t = time.process_time()
        while time.process_time() - t < 0.5:
            pass
        os._exit(0)
    kids.append(pid)
for pid in kids:
    os.waitpid(pid, 0)
print(f"{time.time() - start:.3f}")
`

// The CPUs limit caps how much CPU time a program's processes get at once,
// and the reported time counts all of them.
func TestCgroupCPUs(t *testing.T) {
	requireCgroups(t)
	for _, level := range cgroupLevels {
		for _, cpus := range []float64{1, 3} {
			t.Run(fmt.Sprintf("%s/cpus=%g", level, cpus), func(t *testing.T) {
				skipMediumWithoutCases(t, level)
				limit := map[string]any{"cpus": cpus, "processes": 4}
				res := mustExecute(t, defaultServer, stdioRequest(cpusProgram, level, nil, withLimit(input(""), limit)))
				r := res.StdioSets[0][0]
				expectStatus(t, r, "OK")
				wall, err := strconv.ParseFloat(strings.TrimSpace(r.Output), 64)
				if err != nil {
					t.Fatalf("output = %q, want the wall-clock time", r.Output)
				}
				if r.Time < 1.4 {
					t.Errorf("time = %.3f s, want at least 1.4 s (3 processes × 0.5 s)", r.Time)
				}
				if cpus == 1 && wall < 1.3 {
					t.Errorf("wall-clock time = %.3f s with 1 CPU, want at least 1.3 s", wall)
				}
				if cpus == 3 && wall > 1.2 {
					t.Errorf("wall-clock time = %.3f s with 3 CPUs, want the processes to run in parallel", wall)
				}
			})
		}
	}
}

// In medium, each case has its own cgroup (when the batch runner comes from a
// fork server): its own memory and processes limits, and measurements that
// leave out what it shares with the runner.
func TestCgroupMediumCases(t *testing.T) {
	requireCgroups(t)
	requireForkServers(t)
	const program = `import subprocess, sys
case = sys.stdin.readline().strip()
if case == "hog":
    b = bytearray(700 << 20)
    for i in range(0, len(b), 4096):
        b[i] = 1
elif case == "spawn":
    subprocess.run(["/usr/bin/true"], check=True)
print(case)
`
	res := mustExecute(t, defaultServer, stdioRequest(program, "medium", nil,
		input("hog\n"),
		withLimit(input("spawn\n"), map[string]any{"processes": 2}),
		input("trivial\n"),
	))
	cases := res.StdioSets[0]
	expectStatus(t, cases[0], "MLE")
	expectStatus(t, cases[1], "OK")
	expectStatus(t, cases[2], "OK")
	if cases[2].Memory > 16<<20 {
		t.Errorf("trivial case memory = %d MiB, want under 16 MiB (only its own)", cases[2].Memory>>20)
	}
}

// A program forked from a fork server isn't charged for the memory it
// inherits: a trivial torch program reports only what it used itself.
func TestCgroupForkServerMemory(t *testing.T) {
	requireCgroups(t)
	requireForkServers(t)
	res := mustExecute(t, defaultServer, stdioRequest("import torch\nprint(torch.ones(2).sum().item())", "high", nil, input("")))
	r := res.StdioSets[0][0]
	expectStatus(t, r, "OK")
	if r.Memory > 64<<20 {
		t.Errorf("memory = %d MiB, want under 64 MiB (the torch fork server's isn't counted)", r.Memory>>20)
	}
}
