package tests

import (
	"fmt"
	"strings"
	"testing"
)

// Fork servers (docs/FORK_SERVER.md). Tests that need them skip when the
// server's fork servers aren't ready (e.g. a server not running as root).
// The others compare high, which uses them when they're ready, with
// extra_high, which never does.

func requireForkServers(t *testing.T) {
	t.Helper()
	if !forkServersReady(t, defaultServer) {
		t.Skip("the server's fork servers aren't ready (they need root; see GET /health)")
	}
}

// A program forked into the sandbox must see the same environment as one
// started by isolate: arguments, environment variables, paths, limits,
// stdin, and the traceback of an uncaught exception.
func TestForkServerFidelity(t *testing.T) {
	const program = `import os, resource, sys
print(sys.argv, __name__, __file__, os.getcwd(), sys.path)
print(sorted(os.environ.items()))
print(sys.flags.isolated, sys.flags.dont_write_bytecode, sys.flags.ignore_environment)
for name in ("RLIMIT_STACK", "RLIMIT_CORE", "RLIMIT_MEMLOCK", "RLIMIT_NOFILE", "RLIMIT_AS", "RLIMIT_FSIZE"):
    print(name, resource.getrlimit(getattr(resource, name)))
print(repr(input()), repr(sys.stdin.read()))
print(os.getuid() == os.geteuid() != 0, os.getgid() == os.getegid() != 0, os.getgroups())
import numpy  # routes it to the heavy fork server
def f():
    raise ValueError("boom")
f()
`
	limit := map[string]any{"memory": 3 << 30, "open_files": 20, "output_size": 2 << 20}
	outputs := map[string]caseResult{}
	for _, level := range []string{"high", "extra_high"} {
		res := mustExecute(t, defaultServer, stdioRequest(program, level, nil, withLimit(input("line 1\nrest\n"), limit)))
		r := res.StdioSets[0][0]
		expectStatus(t, r, "RE")
		outputs[level] = r
	}
	if outputs["high"].Output != outputs["extra_high"].Output || outputs["high"].ExitCode != outputs["extra_high"].ExitCode {
		t.Errorf("high and extra_high differ:\nhigh (exit code %d):\n%s\nextra_high (exit code %d):\n%s",
			outputs["high"].ExitCode, outputs["high"].Output, outputs["extra_high"].ExitCode, outputs["extra_high"].Output)
	}
}

// The process limit counts the program's own processes the same way in high
// (where the sandbox also holds the anchor) and extra_high.
func TestForkServerProcessLimit(t *testing.T) {
	const program = `import subprocess
try:
    subprocess.run(["/usr/bin/true"], check=True)
    print("spawned")
except OSError as e:
    print("refused")
`
	for _, level := range []string{"high", "extra_high"} {
		for processes, want := range map[int]string{1: "refused\n", 2: "spawned\n"} {
			t.Run(fmt.Sprintf("%s/%d", level, processes), func(t *testing.T) {
				res := mustExecute(t, defaultServer, stdioRequest(program, level, nil,
					withLimit(input(""), map[string]any{"processes": processes})))
				r := res.StdioSets[0][0]
				expectStatus(t, r, "OK")
				if r.Output != want {
					t.Errorf("output = %q, want %q", r.Output, want)
				}
			})
		}
	}
}

// The program, forked from a root process, must be as confined as one
// started by isolate.
func TestForkServerSandboxed(t *testing.T) {
	requireForkServers(t)
	const program = `import os, subprocess, sys
problems = []
def check(ok, what):
    if not ok:
        problems.append(what)
check(0 not in os.getresuid() + os.getresgid(), "root")
status = dict(l.split(":", 1) for l in open("/proc/self/status").read().splitlines() if ":" in l)
for key in ("CapPrm", "CapEff", "CapAmb"):
    check(int(status[key], 16) == 0, key)
check(status["NoNewPrivs"].strip() == "1", "no_new_privs")
for path in ("/var/lib/isolate", "/var/cache/nextgen-ai-executor", "/tmp/nextgen-ai-executor", "/opt/executor"):
    check(not os.path.exists(path), "sees " + path)
pids = sorted(int(p) for p in os.listdir("/proc") if p.isdigit())
check(len(pids) <= 3, "sees processes %s" % pids)
for pid in pids:
    if pid != os.getpid():
        try:
            os.listdir("/proc/%d/fd" % pid)
            problems.append("can read the file descriptors of process %d" % pid)
        except PermissionError:
            pass
try:
    os.kill(1, 9)
    problems.append("killed pid 1")
except PermissionError:
    pass
child = subprocess.run([sys.executable, "-c", "import os; print(os.readlink('/proc/self/ns/pid'))"], capture_output=True, text=True)
check(child.stdout.strip() == os.readlink("/proc/self/ns/pid"), "child in another pid namespace: " + child.stdout + child.stderr)
check(sorted(int(fd) for fd in os.listdir("/proc/self/fd")) == [0, 1, 2, 3], "open files")
check("torch" in sys.modules or "numpy" not in sys.modules, "not forked from the heavy fork server")
print("ok" if not problems else problems)
import numpy
`
	res := mustExecute(t, defaultServer, stdioRequest(program, "high", nil,
		withLimit(input(""), map[string]any{"processes": 2})))
	r := res.StdioSets[0][0]
	expectStatus(t, r, "OK")
	if r.Output != "ok\n" {
		t.Errorf("output = %q, want ok", r.Output)
	}
}

// Code that imports torch doesn't pay for importing it in high.
func TestForkServerPreimportedTime(t *testing.T) {
	requireForkServers(t)
	requireScientific(t)
	program := "import torch\nprint(int(torch.tensor([1, 2]).sum()))"
	times := map[string]float64{}
	for _, level := range []string{"high", "extra_high"} {
		res := mustExecute(t, defaultServer, stdioRequest(program, level, nil, withLimit(input(""), torchLimit)))
		r := res.StdioSets[0][0]
		expectStatus(t, r, "OK")
		times[level] = r.Time
	}
	if times["high"] > 0.3 || times["high"] > times["extra_high"]/3 {
		t.Errorf("high took %.3f s of CPU time, extra_high %.3f s: torch doesn't look pre-imported", times["high"], times["extra_high"])
	}
}

// Code that imports nothing heavy runs in the light fork server, so it isn't
// charged for the heavy one's memory.
func TestForkServerLightRouting(t *testing.T) {
	requireForkServers(t)
	// Spelled so that the routing doesn't see the package name.
	res := mustExecute(t, defaultServer, stdioRequest("import sys\nprint('num' + 'py' in sys.modules, 'pytest' in sys.modules)", "high", nil, input("")))
	r := res.StdioSets[0][0]
	expectStatus(t, r, "OK")
	if r.Output != "False True\n" {
		t.Errorf("output = %q, want light fork server (no numpy, pytest pre-imported)", r.Output)
	}
	if r.Memory > 100<<20 {
		t.Errorf("memory = %d MiB, want under 100 MiB", r.Memory>>20)
	}
}

// Every high case gets its own numpy random state, although the heavy fork
// server's imports seed it.
func TestForkServerNumpyRandom(t *testing.T) {
	requireScientific(t)
	cases := []map[string]any{input(""), input(""), input("")}
	res := mustExecute(t, defaultServer, stdioRequest("import pandas\nimport numpy as np\nprint(np.random.rand())", "high", nil, cases...))
	seen := map[string]bool{}
	for i, r := range res.StdioSets[0] {
		expectStatus(t, r, "OK")
		if seen[r.Output] {
			t.Errorf("case %d repeats np.random value %q", i, strings.TrimSpace(r.Output))
		}
		seen[r.Output] = true
	}
}
