package python

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"nextgen-ai-executor/executor/src/filecache"
	"nextgen-ai-executor/executor/src/sandbox"
)

// checkScript reads the mounted file and tries to change it.
const checkScript = `import os
content = open("check.txt").read()
try:
    open("check.txt", "a").write("changed")
    print(content, "writable")
except OSError:
    print(content, "read-only")
`

// CheckInputFileMounts verifies that input files can be bind-mounted
// read-only into a sandbox (INPUT_FILE_MODE=mount), so that a setup where
// they can't (e.g. an isolate version that only binds directories, or a
// security profile that blocks the mount) fails at startup instead of every
// case with input files failing with IE. It does nothing in copy mode.
//
// The probe file is put in the file cache's directory, so it is mounted from
// the same filesystem as real input files.
func CheckInputFileMounts(ctx context.Context) error {
	if Config.InputFileMode != InputFileModeMount {
		return nil
	}

	fail := func(format string, args ...any) error {
		return fmt.Errorf("INPUT_FILE_MODE=mount: "+format+
			"; if isolate can't bind-mount files on this system, set INPUT_FILE_MODE=copy", args...)
	}

	dir, err := os.MkdirTemp(filecache.TempDir(), "mount-check-")
	if err != nil {
		return fail("failed to create probe directory: %v", err)
	}
	defer os.RemoveAll(dir)
	probe := filepath.Join(dir, "check.txt")
	if err := os.WriteFile(probe, []byte("ok"), 0444); err != nil {
		return fail("failed to create probe file: %v", err)
	}
	// os.WriteFile's mode is reduced by the umask.
	if err := os.Chmod(probe, 0444); err != nil {
		return fail("failed to chmod probe file: %v", err)
	}

	pythonPath := strings.ReplaceAll(Config.Path.Python, "{version}", Config.Versions[0])
	res, err := sandbox.Execute(ctx, []string{pythonPath, "-IBu", "-c", checkScript}, sandbox.ExecOptions{
		StdioMode:      "file",
		Env:            sandboxEnv,
		InputFilePaths: map[string]sandbox.ExecFilePath{},
		ReadOnlyFiles:  map[string]string{"check.txt": probe},
		Limit:          toSandboxLimit(withAutoWall(Config.Limit.Stdio.Default.Isolated)),
	})
	if err != nil {
		return fail("the probe sandbox failed: %v", err)
	}
	if output := strings.TrimSpace(string(res.Output)); output != "ok read-only" {
		return fail("the probe file was not mounted read-only (isolate status %q, message %q, output %q, isolate output %q)",
			res.Metadata.Status, res.Metadata.Message, output, strings.TrimSpace(string(res.IsolateOutput)))
	}
	return nil
}
