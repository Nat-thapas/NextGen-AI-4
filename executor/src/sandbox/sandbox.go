package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"nextgen-ai-executor/executor/src/utils/file"
	"nextgen-ai-executor/executor/src/utils/logger"
)

type ExecLimitTime struct {
	CPU  time.Duration
	Wall time.Duration
}

// ExecLimit is a program's limits. Negative values (0 for CPUs) mean none.
//
// With control groups on (Config.Cgroup), Memory limits the memory of all the
// program's processes together (and files it writes to a tmpfs box root),
// Processes the number of its processes and threads together (pids.max), and
// CPUs how many CPUs' worth of time it gets (cpu.max). Without, Memory is
// only approximated (see AddressSpaceLimit), Processes is RLIMIT_NPROC (which
// counts all processes of the sandbox user) and CPUs isn't enforced.
type ExecLimit struct {
	Time       ExecLimitTime
	Memory     int
	Processes  int
	CPUs       float64
	OpenFiles  int
	OutputSize int
}

// addressSpaceMargin is how much address space AddressSpaceLimit allows on
// top of the memory limit.
const addressSpaceMargin = 2 << 30

// AddressSpaceLimit returns the address-space limit (RLIMIT_AS, -1 = none)
// that goes with a memory limit. With control groups there is none: the
// cgroup limits memory itself. Without (development only), a program's
// address space is limited to memory + 2 GiB, which stops runaway
// allocations: libraries reserve far more address space than they use
// (torchvision ~1 GiB). Exceeding memory itself is only detected afterwards,
// from the peak RSS.
func AddressSpaceLimit(memory int) int {
	if Config.Cgroup || memory < 0 {
		return -1
	}
	return memory + addressSpaceMargin
}

type ExecFilePath struct {
	Path string
	Perm os.FileMode
}

type ExecFileContent struct {
	Content []byte
	Perm    os.FileMode
}

type ExecOptions struct {
	StdioMode string // none, pipe, file
	Stdin     []byte
	Env       map[string]string
	// Dirs are directories to create in the box (relative paths) before any
	// file is copied in. They are world-writable, so the sandboxed program
	// can create files in them.
	Dirs              []string
	InputFilePaths    map[string]ExecFilePath    // Copy from value to key
	InputFileContents map[string]ExecFileContent // Write from value to key
	// ReadOnlyFiles are files bind-mounted read-only (and noexec) into the
	// box: from value (a path outside) to key (relative to the box). Nothing
	// is copied, and the program can't change them in any way. Neither path
	// may contain ':' or '=' (isolate's --dir syntax); the key's directory
	// must be created with Dirs or exist otherwise.
	ReadOnlyFiles map[string]string
	// InputFileLinks are hard links to create after the input files: from
	// value (an input file) to key, both relative to the box. Only link files
	// the program can't write to, or a change through one name shows in all.
	InputFileLinks  map[string]string
	OutputFilePaths map[string]ExecFilePath // Copy from key to value
	Limit           ExecLimit
	// Injector, if set, runs the program by forking a pre-started process
	// into the box instead of having isolate start command (see inject.go
	// and docs/FORK_SERVER.md). InjectArgv is the program for it: the
	// interpreter's arguments, which command must run the same way. If the
	// injector fails before the program starts, command is run normally.
	// Not supported with StdioMode "pipe".
	Injector   Injector
	InjectArgv []string
	// InjectOnly makes Execute fail instead of running command normally when
	// the injector fails (for checking the injector itself).
	InjectOnly bool
	// CaseLimits, for a batch runner, are its cases' limits. When the program
	// is injected with control groups on, each case gets a cgroup with its
	// limits (see cgroup.go), the program gets the file descriptors to use
	// them, and ExecResult.Cases has their measurements.
	CaseLimits []ExecLimit
	// MainCPUOnly applies the CPU time limit to the program's main process
	// (a batch runner, without its cases). With control groups, isolate
	// counts every process in the box, so a program isolate runs then has no
	// CPU time limit (only its wall-clock limit), and no CPU time in its
	// metadata.
	MainCPUOnly bool
}

type ExecResult struct {
	ExitCode      int
	Output        []byte
	IsolateOutput []byte
	Metadata      ExecResultMeta
	// Cases are the measurements of each of ExecOptions.CaseLimits' cgroups,
	// or nil if the cases didn't get cgroups.
	Cases []CgroupStats
}

// ErrNoBoxAvailable is returned by Execute when no sandbox box became free
// within Config.Timeout.BoxWait.
var ErrNoBoxAvailable = errors.New("no sandbox box became available in time")

// boxes is the pool of free isolate box IDs. It is filled by Init.
var boxes chan int

// Init prepares the box pool and the temp directory. It must be called once
// before Execute. Note that it deletes and recreates Config.Path.Temp.
func Init() error {
	if err := initCgroup(); err != nil {
		return err
	}

	boxes = make(chan int, Config.Concurrency.Limit)
	for i := 0; i < Config.Concurrency.Limit; i++ {
		boxes <- i
	}

	if err := os.RemoveAll(Config.Path.Temp); err != nil {
		return fmt.Errorf("failed to clean up temp directory at %s: %w", Config.Path.Temp, err)
	}
	if err := os.MkdirAll(Config.Path.Temp, 0750); err != nil {
		return fmt.Errorf("failed to create temp directory at %s: %w", Config.Path.Temp, err)
	}
	if err := os.MkdirAll(Config.Path.Metadata, 0750); err != nil {
		return fmt.Errorf("failed to create metadata directory at %s: %w", Config.Path.Metadata, err)
	}
	return nil
}

// acquireBox takes a free box ID from the pool, waiting at most
// Config.Timeout.BoxWait or until ctx is cancelled.
func acquireBox(ctx context.Context) (int, error) {
	timer := time.NewTimer(Config.Timeout.BoxWait)
	defer timer.Stop()

	select {
	case id := <-boxes:
		return id, nil
	case <-timer.C:
		return 0, ErrNoBoxAvailable
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// Execute runs command inside a free isolate box.
//
// It returns ErrNoBoxAvailable if no box became free in time, and ctx.Err()
// if ctx was cancelled while waiting or running. Any other error means the
// sandbox itself failed (an internal error, not a problem with the program).
func Execute(ctx context.Context, command []string, options ExecOptions) (ExecResult, error) {
	id, err := acquireBox(ctx)
	if err != nil {
		return ExecResult{}, err
	}
	defer func() { boxes <- id }()

	inject := options.Injector != nil && options.StdioMode != "pipe"
	res, err, again := executeInBox(ctx, id, command, options, inject)
	if again {
		// The fork server failed before anything ran, in a box set up for
		// injection (without isolate's control groups): run the command in a
		// box set up again for isolate.
		res, err, _ = executeInBox(ctx, id, command, options, false)
	}
	return res, err
}

// executeInBox is Execute in box id, by injection if inject is set. again
// is true if the command must be run again without injection.
//
// isolate's control groups (--cg) are used only to run the command with
// isolate: an injected program has a cgroup of its own (see cgroup.go), and
// isolate creating and removing the box's cgroup for every run would only
// slow it down. A box must keep the same mode from --init to --cleanup.
func executeInBox(ctx context.Context, id int, command []string, options ExecOptions, inject bool) (res ExecResult, err error, again bool) {
	logger.Logger.Debug("sandbox: starting execution", "boxId", id)

	cg := Config.Cgroup && !inject
	var cgFlag []string
	if cg {
		cgFlag = []string{"--cg"}
	}
	boxId := strconv.Itoa(id)
	boxRoot := filepath.Join(Config.Path.BoxesRoot, boxId, "box")
	metadataPath := filepath.Join(Config.Path.Metadata, boxId)

	initCmdCtx, initCmdCancel := context.WithTimeout(ctx, Config.Timeout.Isolate.Init)
	defer initCmdCancel()

	isolateBox := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(initCmdCtx, Config.Path.Isolate, append(slices.Clone(cgFlag), append(args, "-b", boxId)...)...)
		cmd.Stdin = nil
		cmd.WaitDelay = Config.Timeout.WaitDelay
		return cmd.CombinedOutput()
	}
	if output, err := isolateBox("--init"); err != nil {
		// A box left behind (e.g. by a crash) can only be cleaned up in the
		// control group mode it was set up in, which may be the other one.
		logger.Logger.Warn("sandbox: failed to initialize sandbox, cleaning it up and retrying", "boxId", boxId, "error", err, "output", output)
		for _, args := range [][]string{{"--cleanup", "-b", boxId}, {"--cg", "--cleanup", "-b", boxId}} {
			cmd := exec.CommandContext(initCmdCtx, Config.Path.Isolate, args...)
			cmd.WaitDelay = Config.Timeout.WaitDelay
			_ = cmd.Run()
		}
		if output, err := isolateBox("--init"); err != nil {
			logger.Logger.Error("sandbox: failed to initialize sandbox", "boxId", boxId, "error", err, "output", output)
			return ExecResult{}, fmt.Errorf("failed to initialize sandbox. error: %w. output: %s", err, output), false
		}
	}

	logger.Logger.Debug("sandbox: initialization completed, setting up sandbox", "boxId", boxId)

	// afterCleanup runs once the box has been cleaned up (see box.afterCleanup).
	var afterCleanup []func()
	defer func() {
		for _, f := range afterCleanup {
			f()
		}
	}()
	defer func() {
		// Clean up even if ctx was cancelled; otherwise the box would be left dirty.
		cleanupCmdCtx, cleanupCmdCancel := context.WithTimeout(context.WithoutCancel(ctx), Config.Timeout.Isolate.Cleanup)
		defer cleanupCmdCancel()

		cleanupCmd := exec.CommandContext(cleanupCmdCtx, Config.Path.Isolate, append(slices.Clone(cgFlag), "--cleanup", "-b", boxId)...)
		cleanupCmd.Stdin = nil
		cleanupCmd.WaitDelay = Config.Timeout.WaitDelay
		if output, err := cleanupCmd.CombinedOutput(); err != nil {
			logger.Logger.Warn("sandbox: failed to cleanup sandbox", "boxId", boxId, "error", err, "output", output)
		} else {
			logger.Logger.Debug("sandbox: cleanup completed", "boxId", boxId)
		}
	}()

	isolateArgs := make([]string, 0, 32)
	isolateArgs = append(isolateArgs, cgFlag...)
	isolateArgs = append(isolateArgs, "--run", "-b", boxId, "-M", metadataPath)

	for _, dir := range options.Dirs {
		dirPath := filepath.Join(boxRoot, dir)
		// Chmod as well, because MkdirAll's mode is reduced by the umask.
		if err := os.MkdirAll(dirPath, 0777); err != nil {
			logger.Logger.Error("sandbox: failed to create directory", "boxId", boxId, "error", err, "path", dirPath)
			return ExecResult{}, fmt.Errorf("failed to create directory %s: %w", dirPath, err), false
		}
		if err := os.Chmod(dirPath, 0777); err != nil {
			logger.Logger.Error("sandbox: failed to chmod directory", "boxId", boxId, "error", err, "path", dirPath)
			return ExecResult{}, fmt.Errorf("failed to chmod directory %s: %w", dirPath, err), false
		}
	}

	setupEG := errgroup.Group{}

	// stdinFile is the program's stdin, relative to the box ("" = none).
	stdinFile := ""
	if options.StdioMode == "file" && len(options.Stdin) > 0 {
		stdinFile = Config.Path.Stdin
		setupEG.Go(func() error {
			destinationPath := filepath.Join(boxRoot, Config.Path.Stdin)
			if err := os.WriteFile(destinationPath, options.Stdin, 0644); err != nil {
				logger.Logger.Error("sandbox: failed to create stdin file", "boxId", boxId, "error", err, "destinationPath", destinationPath)
				return fmt.Errorf("failed to create stdin file. error: %w", err)
			}
			logger.Logger.Debug("sandbox: created stdin file", "boxId", boxId, "destinationPath", destinationPath)
			return nil
		})
	}

	for name, source := range options.InputFilePaths {
		setupEG.Go(func() error {
			destinationPath := filepath.Join(boxRoot, name)
			if err := file.CopyFile(destinationPath, source.Path, source.Perm); err != nil {
				logger.Logger.Error("sandbox: failed to copy input file", "boxId", boxId, "error", err, "sourcePath", source.Path, "destinationPath", destinationPath)
				return fmt.Errorf("failed to copy input file. error: %w", err)
			}
			logger.Logger.Debug("sandbox: copied input file", "boxId", boxId, "sourcePath", source.Path, "destinationPath", destinationPath)
			return nil
		})
	}

	for name, content := range options.InputFileContents {
		setupEG.Go(func() error {
			destinationPath := filepath.Join(boxRoot, name)
			if err := os.WriteFile(destinationPath, content.Content, content.Perm); err != nil {
				logger.Logger.Error("sandbox: failed to write input file", "boxId", boxId, "error", err, "destinationPath", destinationPath)
				return fmt.Errorf("failed to write input file. error: %w", err)
			}
			logger.Logger.Debug("sandbox: wrote input file", "boxId", boxId, "destinationPath", destinationPath)
			return nil
		})
	}

	if err := setupEG.Wait(); err != nil {
		logger.Logger.Error("sandbox: failed to setup sandbox", "boxId", boxId, "error", err)
		return ExecResult{}, fmt.Errorf("failed to setup sandbox: %w", err), false
	}

	for name, target := range options.InputFileLinks {
		linkPath := filepath.Join(boxRoot, name)
		targetPath := filepath.Join(boxRoot, target)
		if err := os.Link(targetPath, linkPath); err != nil {
			logger.Logger.Error("sandbox: failed to link input file", "boxId", boxId, "error", err, "targetPath", targetPath, "linkPath", linkPath)
			return ExecResult{}, fmt.Errorf("failed to setup sandbox: failed to link input file: %w", err), false
		}
	}

	if len(options.ReadOnlyFiles) > 0 {
		readOnlyArgs, err := prepareReadOnlyFiles(boxRoot, options.ReadOnlyFiles)
		if err != nil {
			logger.Logger.Error("sandbox: failed to prepare read-only files", "boxId", boxId, "error", err)
			return ExecResult{}, fmt.Errorf("failed to setup sandbox: %w", err), false
		}
		isolateArgs = append(isolateArgs, readOnlyArgs...)
	}

	for _, rule := range Config.Path.ExtraDirs {
		isolateArgs = append(isolateArgs, "--dir="+rule)
	}

	logger.Logger.Debug("sandbox: setup completed", "boxId", boxId)

	execWallTimeout := options.Limit.Time.Wall
	if execWallTimeout == 0 {
		if options.Limit.Time.CPU >= 0 {
			execWallTimeout = max(options.Limit.Time.CPU*4, options.Limit.Time.CPU+4*time.Second)
		} else {
			execWallTimeout = Config.Timeout.WallDefault
		}
	}

	b := box{id: boxId, root: boxRoot, metadataPath: metadataPath, args: isolateArgs, wall: execWallTimeout, cg: cg, afterCleanup: &afterCleanup}

	if inject {
		res, started, err := b.runInjected(ctx, stdinFile, options)
		if started || ctx.Err() != nil || options.InjectOnly {
			return res, err, false
		}
		// Nothing has run in the box yet, so run the command normally.
		logger.Logger.Warn("sandbox: fork server failed, running the command normally", "boxId", boxId, "error", err)
		if cg != Config.Cgroup {
			return ExecResult{}, nil, true
		}
	}

	res, err = b.run(ctx, command, stdinFile, options)
	return res, err, false
}

// box is a sandbox that has been set up for one Execute call.
type box struct {
	id           string
	root         string
	metadataPath string
	args         []string      // isolate's --run arguments so far: the box, metadata file and directory rules
	wall         time.Duration // the program's wall-clock limit
	cg           bool          // whether the box uses isolate's control groups (--cg)
	// afterCleanup are functions to run once the box has been cleaned up,
	// which deletes the files the program wrote (charged to its cgroup).
	afterCleanup *[]func()
}

// run runs command in the box with isolate.
func (b box) run(ctx context.Context, command []string, stdinFile string, options ExecOptions) (ExecResult, error) {
	isolateArgs := slices.Clone(b.args)

	if stdinFile != "" {
		isolateArgs = append(isolateArgs, "-i", stdinFile)
	}

	if options.StdioMode == "file" {
		isolateArgs = append(isolateArgs, "-o", Config.Path.Stdout)
		isolateArgs = append(isolateArgs, "--stderr-to-stdout")
	}

	if options.StdioMode == "pipe" {
		isolateArgs = append(isolateArgs, "-s")
	}

	cpuLimit := options.Limit.Time.CPU >= 0 && !(b.cg && options.MainCPUOnly)
	if cpuLimit {
		isolateArgs = append(isolateArgs, "-t", strconv.FormatFloat(options.Limit.Time.CPU.Seconds(), 'f', 3, 64))
	}

	isolateArgs = append(isolateArgs, "-w", strconv.FormatFloat(b.wall.Seconds(), 'f', 3, 64))

	if b.cg {
		// The box's cgroup limits processes and CPUs; isolate sets its memory.
		if err := setCgroupLimits(boxCgroupPath(b.id), options.Limit, false); err != nil {
			logger.Logger.Error("sandbox: failed to set cgroup limits", "boxId", b.id, "error", err)
			return ExecResult{}, fmt.Errorf("failed to set cgroup limits: %w", err)
		}
		if options.Limit.Memory >= 0 {
			isolateArgs = append(isolateArgs, "--cg-mem="+strconv.Itoa((options.Limit.Memory+1023)/1024))
		}
		isolateArgs = append(isolateArgs, "-p")
	} else {
		if as := AddressSpaceLimit(options.Limit.Memory); as >= 0 {
			isolateArgs = append(isolateArgs, "-m", strconv.Itoa((as+1023)/1024))
		}
		if options.Limit.Processes >= 0 {
			isolateArgs = append(isolateArgs, "-p"+strconv.Itoa(options.Limit.Processes))
		} else {
			isolateArgs = append(isolateArgs, "-p")
		}
	}

	if options.Limit.OpenFiles >= 0 {
		isolateArgs = append(isolateArgs, "-n", strconv.Itoa(options.Limit.OpenFiles))
	}

	if options.Limit.OutputSize >= 0 {
		isolateArgs = append(isolateArgs, "-f", strconv.Itoa((options.Limit.OutputSize+1023)/1024))
	}

	for key, value := range options.Env {
		isolateArgs = append(isolateArgs, "-E", key+"="+value)
	}

	isolateArgs = append(isolateArgs, "--")
	isolateArgs = append(isolateArgs, command...)

	logger.Logger.Debug("sandbox: executing command", "boxId", b.id, "command", Config.Path.Isolate+" "+strings.Join(isolateArgs, " "))

	execCmdCtx, execCmdCancel := context.WithTimeout(ctx, b.wall+Config.Timeout.Isolate.Exec)
	defer execCmdCancel()

	execCmd := b.isolateCommand(execCmdCtx, isolateArgs)
	if options.StdioMode == "pipe" {
		execCmd.Stdin = bytes.NewReader(options.Stdin)
	}
	execOutput, execErr := execCmd.CombinedOutput()

	if ctxErr := ctx.Err(); ctxErr != nil {
		return ExecResult{}, ctxErr
	}

	exitCode := 0
	if execErr != nil {
		exitCode = 1
		if exitErr, ok := execErr.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
	}

	logger.Logger.Debug("sandbox: executed command", "boxId", b.id, "output", execOutput, "exitCode", exitCode)

	var metadata ExecResultMeta
	stdout, err := b.teardown(options, func() error {
		var err error
		metadata, err = ParseMetadata(b.metadataPath)
		if err != nil {
			logger.Logger.Error("sandbox: failed to parse metadata", "boxId", b.id, "error", err, "metadataPath", b.metadataPath)
			return fmt.Errorf("failed to parse metadata: %w", err)
		}
		if b.cg && options.MainCPUOnly {
			// isolate measured the whole box, not the main process.
			metadata.Time.CPU = 0
		}
		logger.Logger.Debug("sandbox: parsed metadata", "boxId", b.id, "metadataPath", b.metadataPath)
		return nil
	})
	if err != nil {
		return ExecResult{}, err
	}
	if options.StdioMode == "pipe" {
		stdout = execOutput
	}

	return ExecResult{
		ExitCode:      exitCode,
		Output:        stdout,
		IsolateOutput: execOutput,
		Metadata:      metadata,
	}, nil
}

// isolateCommand returns an isolate command with args. Its stdin is
// /dev/null unless the caller sets it.
func (b box) isolateCommand(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, Config.Path.Isolate, args...)
	// On cancellation, ask isolate to stop (it kills the box's processes on
	// SIGTERM). If it doesn't exit within WaitDelay it is killed outright.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = Config.Timeout.WaitDelay
	return cmd
}

// teardown collects the results of a finished run: it reads the stdout file
// (StdioMode "file") and copies the output files out of the box, while
// running readMeta, then deletes isolate's metadata file.
func (b box) teardown(options ExecOptions, readMeta func() error) ([]byte, error) {
	defer func() {
		if err := os.Remove(b.metadataPath); err != nil {
			logger.Logger.Warn("sandbox: failed to delete metadata", "boxId", b.id, "error", err, "metadataPath", b.metadataPath)
		}
	}()

	teardownEG := errgroup.Group{}

	var stdout []byte

	if options.StdioMode == "file" {
		teardownEG.Go(func() error {
			var err error
			sourcePath := filepath.Join(b.root, Config.Path.Stdout)
			stdout, err = os.ReadFile(sourcePath)
			if err != nil {
				stdout = []byte{}
				logger.Logger.Warn("sandbox: failed to read stdout file", "boxId", b.id, "error", err, "sourcePath", sourcePath)
			} else {
				logger.Logger.Debug("sandbox: read stdout file", "boxId", b.id, "sourcePath", sourcePath)
			}
			return nil
		})
	}

	for name, destination := range options.OutputFilePaths {
		teardownEG.Go(func() error {
			sourcePath := filepath.Join(b.root, name)
			if err := file.CopyFile(destination.Path, sourcePath, destination.Perm); errors.Is(err, os.ErrNotExist) {
				// Expected when the program was stopped (e.g. by a limit) before writing it.
				logger.Logger.Debug("sandbox: output file was not created", "boxId", b.id, "sourcePath", sourcePath)
			} else if err != nil {
				logger.Logger.Warn("sandbox: failed to copy output file", "boxId", b.id, "error", err, "sourcePath", sourcePath, "destinationPath", destination.Path)
			} else {
				logger.Logger.Debug("sandbox: copied output file", "boxId", b.id, "sourcePath", sourcePath, "destinationPath", destination.Path)
			}
			return nil
		})
	}

	teardownEG.Go(readMeta)

	if err := teardownEG.Wait(); err != nil {
		logger.Logger.Error("sandbox: failed to teardown sandbox", "boxId", b.id, "error", err)
		return nil, fmt.Errorf("failed to teardown sandbox: %w", err)
	}

	logger.Logger.Debug("sandbox: teardown completed", "boxId", b.id)
	return stdout, nil
}

// prepareReadOnlyFiles creates the mount points for ReadOnlyFiles and returns
// the isolate arguments that bind the files onto them.
//
// isolate binds a file onto an existing file, so each mount point is an empty
// placeholder. isolate mounts paths inside /box with the caller's permissions
// after giving the box to the sandbox user, so a non-root caller (setuid
// isolate) needs to be able to enter the box: make it 0711 (enter, but not
// list). Directory rules come after isolate's default /box rule, so they are
// mounted on top of the box.
//
// Never use isolate's "maybe" option here: it also silently skips a rule
// whose mount failed for lack of permission, leaving the empty placeholder.
func prepareReadOnlyFiles(boxRoot string, files map[string]string) ([]string, error) {
	if err := os.Chmod(boxRoot, 0711); err != nil {
		return nil, fmt.Errorf("failed to chmod box: %w", err)
	}
	args := make([]string, 0, len(files))
	for name, source := range files {
		if strings.ContainsAny(name+source, ":=") {
			return nil, fmt.Errorf("read-only file paths must not contain ':' or '=': %q, %q", name, source)
		}
		placeholder, err := os.OpenFile(filepath.Join(boxRoot, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0444)
		if err != nil {
			return nil, fmt.Errorf("failed to create mount point for %s: %w", name, err)
		}
		placeholder.Close()
		args = append(args, "--dir="+path.Join("/box", name)+"="+source+":noexec")
	}
	return args, nil
}
