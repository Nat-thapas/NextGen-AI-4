package python

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"nextgen-ai-executor/executor/src/filecache"
	"nextgen-ai-executor/executor/src/forkserver"
	"nextgen-ai-executor/executor/src/sandbox"
)

// Fork servers (see docs/FORK_SERVER.md): in every isolation level except
// extra_high, programs are forked from a process with packages pre-imported
// instead of starting a new interpreter, when a fork server is ready.

// Patterns that match code that may import a package only the scientific or
// torch fork servers pre-import (keep in sync with SCIENTIFIC_PACKAGES and
// TORCH_PACKAGES in helpers/python/fork_server.py), or numpy, which only the
// base one lacks. They're deliberately loose: a false match only costs a more expensive
// fork, and code that imports a package in a way they don't match (e.g.
// __import__("tor" + "ch")) still works, it just imports the package itself.
var (
	numpyImport      = regexp.MustCompile(`\bnumpy\b`)
	torchImport      = regexp.MustCompile(`\b(?:torch|torchvision)\b`)
	scientificImport = regexp.MustCompile(`\b(?:pandas|scipy|sklearn|cv2|matplotlib)\b`)
)

// forkServerKind returns the lightest fork server kind that pre-imports every
// package code made of sources may import: at least light for unit tests
// (pytest), else base.
func forkServerKind(unit bool, sources ...string) forkserver.Kind {
	kind := forkserver.Base
	if unit {
		kind = forkserver.Light
	}
	for _, source := range sources {
		if torchImport.MatchString(source) {
			return forkserver.Torch
		}
		if scientificImport.MatchString(source) {
			kind = forkserver.Scientific
		} else if kind == forkserver.Base && numpyImport.MatchString(source) {
			kind = forkserver.Light
		}
	}
	return kind
}

// pythonCommand returns the command that runs `python -IBu argv...`, and sets
// options up to run argv with a fork server instead, if one is ready for the
// code made of sources (unit: unit tests, run with pytest).
func (e *execution) pythonCommand(options *sandbox.ExecOptions, argv []string, unit bool, sources ...string) []string {
	if injector := forkserver.Get(e.data.Version, forkServerKind(unit, sources...)); injector != nil {
		options.Injector = injector
		options.InjectArgv = argv
	}
	return append([]string{e.pythonPath, "-IBu"}, argv...)
}

// probeScript runs in a sandbox through a fork server that has just started
// and checks that the job really is sandboxed. It gets paths it must not see
// as arguments. It prints "ok", or the problems found.
const probeScript = `import os, sys
problems = []
def check(ok, what):
    if not ok:
        problems.append(what)
check(0 not in os.getresuid() and 0 not in os.getresgid(), "runs as root")
status = dict(line.split(":", 1) for line in open("/proc/self/status").read().splitlines() if ":" in line)
for key in ("CapPrm", "CapEff", "CapAmb"):
    check(int(status[key], 16) == 0, key + " is not empty")
check(status["NoNewPrivs"].strip() == "1", "no_new_privs is not set")
check(os.getcwd() == "/box", "the working directory is " + os.getcwd())
for path in sys.argv[2:]:
    check(not os.path.exists(path), "can see " + path)
pids = [p for p in os.listdir("/proc") if p.isdigit()]
check(len(pids) <= 3, "sees %d processes" % len(pids))
check(os.readlink("/proc/self/ns/pid") == os.readlink("/proc/self/ns/pid_for_children"), "children are created outside the sandbox's pid namespace")
check(sorted(int(fd) for fd in os.listdir("/proc/self/fd")) == [0, 1, 2, 3], "unexpected open files")
check(sys.argv[1] in sys.modules, "the pre-imported packages are missing")
print("ok" if not problems else "; ".join(problems))
`

// probeForkServer runs probeScript with s, without falling back to a new
// interpreter.
func probeForkServer(forkServerDir string) func(ctx context.Context, s *forkserver.Server) error {
	return func(ctx context.Context, s *forkserver.Server) error {
		hidden := []string{sandbox.Config.Path.BoxesRoot, sandbox.Config.Path.Temp, filecache.Config.Path, forkServerDir}
		for i, path := range hidden {
			if abs, err := filepath.Abs(path); err == nil {
				hidden[i] = abs
			}
		}
		// A module the fork server imports and a new interpreter doesn't.
		marker := map[forkserver.Kind]string{forkserver.Base: "ctypes", forkserver.Light: "pytest",
			forkserver.Scientific: "pandas", forkserver.Torch: "torch"}[s.Kind]
		argv := append([]string{"-c", probeScript, marker}, hidden...)
		python := strings.ReplaceAll(Config.Path.Python, "{version}", s.Version)
		res, err := sandbox.Execute(ctx, append([]string{python, "-IBu"}, argv...), sandbox.ExecOptions{
			StdioMode:      "file",
			Env:            sandboxEnv,
			InputFilePaths: map[string]sandbox.ExecFilePath{},
			Limit:          toSandboxLimit(withAutoWall(Config.Limit.Stdio.Default.Isolated)),
			Injector:       s,
			InjectArgv:     argv,
			InjectOnly:     true,
		})
		if err != nil {
			return fmt.Errorf("the probe job failed: %w", err)
		}
		if output := strings.TrimSpace(string(res.Output)); output != "ok" {
			return fmt.Errorf("the probe job found problems (status %q, message %q): %s",
				res.Metadata.Status, res.Metadata.Message, output)
		}
		return nil
	}
}

// StartForkServers starts the fork servers (base, light, scientific, torch) for every
// Python version, unless PYTHON_FORK_SERVER=off. They become ready in the background;
// until then (or if they fail) programs start a new interpreter.
func StartForkServers(ctx context.Context) error {
	dir := filepath.Join(sandbox.Config.Path.Temp, "forkserver")
	env := maps.Clone(sandboxEnv)
	// Packages may look at these while importing. The jobs get the sandbox's
	// values. matplotlib reads its font cache from MPLCONFIGDIR when imported.
	env["HOME"] = dir
	env["MPLCONFIGDIR"] = filepath.Join(dir, "matplotlib")
	if Config.Path.MatplotlibCache != "" {
		if abs, err := filepath.Abs(Config.Path.MatplotlibCache); err == nil {
			env["MPLCONFIGDIR"] = abs
		}
	}
	scripts := map[string]string{}
	if runner, err := filepath.Abs(Config.Path.BatchRunner); err == nil {
		scripts[path.Join(sandbox.InjectCwd, batchRunnerName)] = runner
	}
	return forkserver.Start(ctx, forkserver.Options{
		Versions: Config.Versions,
		Python:   func(version string) string { return strings.ReplaceAll(Config.Path.Python, "{version}", version) },
		Env:      env,
		Dir:      dir,
		Workers:  sandbox.Config.Concurrency.Limit,
		Scripts:  scripts,
		Probe:    probeForkServer(dir),
	})
}
