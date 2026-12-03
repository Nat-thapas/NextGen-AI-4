package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

type ExecLimit struct {
	Time       ExecLimitTime
	Memory     int
	Processes  int
	OpenFiles  int
	OutputSize int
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
	// InputFileLinks are hard links to create after the input files: from
	// value (an input file) to key, both relative to the box. Only link files
	// the program can't write to, or a change through one name shows in all.
	InputFileLinks  map[string]string
	OutputFilePaths map[string]ExecFilePath // Copy from key to value
	Limit           ExecLimit
}

type ExecResult struct {
	ExitCode      int
	Output        []byte
	IsolateOutput []byte
	Metadata      ExecResultMeta
}

// ErrNoBoxAvailable is returned by Execute when no sandbox box became free
// within Config.Timeout.BoxWait.
var ErrNoBoxAvailable = errors.New("no sandbox box became available in time")

// boxes is the pool of free isolate box IDs. It is filled by Init.
var boxes chan int

// Init prepares the box pool and the temp directory. It must be called once
// before Execute. Note that it deletes and recreates Config.Path.Temp.
func Init() error {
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

	logger.Logger.Debug("sandbox: starting execution", "boxId", id)

	boxId := strconv.Itoa(id)
	boxRoot := filepath.Join(Config.Path.BoxesRoot, boxId, "box")
	metadataPath := filepath.Join(Config.Path.Metadata, boxId)

	initCmdCtx, initCmdCancel := context.WithTimeout(ctx, Config.Timeout.Isolate.Init)
	defer initCmdCancel()

	initCmd := exec.CommandContext(initCmdCtx, Config.Path.Isolate, "--init", "-b", boxId)
	initCmd.Stdin = nil
	initCmd.WaitDelay = Config.Timeout.WaitDelay
	if output, err := initCmd.CombinedOutput(); err != nil {
		logger.Logger.Error("sandbox: failed to initialize sandbox", "boxId", boxId, "error", err, "output", output)
		return ExecResult{}, fmt.Errorf("failed to initialize sandbox. error: %w. output: %s", err, output)
	}

	logger.Logger.Debug("sandbox: initialization completed, setting up sandbox", "boxId", boxId)

	defer func() {
		// Clean up even if ctx was cancelled; otherwise the box would be left dirty.
		cleanupCmdCtx, cleanupCmdCancel := context.WithTimeout(context.WithoutCancel(ctx), Config.Timeout.Isolate.Cleanup)
		defer cleanupCmdCancel()

		cleanupCmd := exec.CommandContext(cleanupCmdCtx, Config.Path.Isolate, "--cleanup", "-b", boxId)
		cleanupCmd.Stdin = nil
		cleanupCmd.WaitDelay = Config.Timeout.WaitDelay
		if output, err := cleanupCmd.CombinedOutput(); err != nil {
			logger.Logger.Warn("sandbox: failed to cleanup sandbox", "boxId", boxId, "error", err, "output", output)
		} else {
			logger.Logger.Debug("sandbox: cleanup completed", "boxId", boxId)
		}
	}()

	isolateArgs := make([]string, 0, 32)
	isolateArgs = append(isolateArgs, "--run", "-b", boxId, "-M", metadataPath)

	for _, dir := range options.Dirs {
		dirPath := filepath.Join(boxRoot, dir)
		// Chmod as well, because MkdirAll's mode is reduced by the umask.
		if err := os.MkdirAll(dirPath, 0777); err != nil {
			logger.Logger.Error("sandbox: failed to create directory", "boxId", boxId, "error", err, "path", dirPath)
			return ExecResult{}, fmt.Errorf("failed to create directory %s: %w", dirPath, err)
		}
		if err := os.Chmod(dirPath, 0777); err != nil {
			logger.Logger.Error("sandbox: failed to chmod directory", "boxId", boxId, "error", err, "path", dirPath)
			return ExecResult{}, fmt.Errorf("failed to chmod directory %s: %w", dirPath, err)
		}
	}

	setupEG := errgroup.Group{}

	if options.StdioMode == "file" && len(options.Stdin) > 0 {
		setupEG.Go(func() error {
			destinationPath := filepath.Join(boxRoot, Config.Path.Stdin)
			if err := os.WriteFile(destinationPath, options.Stdin, 0644); err != nil {
				logger.Logger.Error("sandbox: failed to create stdin file", "boxId", boxId, "error", err, "destinationPath", destinationPath)
				return fmt.Errorf("failed to create stdin file. error: %w", err)
			}
			logger.Logger.Debug("sandbox: created stdin file", "boxId", boxId, "destinationPath", destinationPath)
			return nil
		})
		isolateArgs = append(isolateArgs, "-i", Config.Path.Stdin)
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
		return ExecResult{}, fmt.Errorf("failed to setup sandbox: %w", err)
	}

	for name, target := range options.InputFileLinks {
		linkPath := filepath.Join(boxRoot, name)
		targetPath := filepath.Join(boxRoot, target)
		if err := os.Link(targetPath, linkPath); err != nil {
			logger.Logger.Error("sandbox: failed to link input file", "boxId", boxId, "error", err, "targetPath", targetPath, "linkPath", linkPath)
			return ExecResult{}, fmt.Errorf("failed to setup sandbox: failed to link input file: %w", err)
		}
	}

	logger.Logger.Debug("sandbox: setup completed", "boxId", boxId)

	if options.StdioMode == "file" {
		isolateArgs = append(isolateArgs, "-o", Config.Path.Stdout)
		isolateArgs = append(isolateArgs, "--stderr-to-stdout")
	}

	if options.StdioMode == "pipe" {
		isolateArgs = append(isolateArgs, "-s")
	}

	if options.Limit.Time.CPU >= 0 {
		isolateArgs = append(isolateArgs, "-t", strconv.FormatFloat(options.Limit.Time.CPU.Seconds(), 'f', 3, 64))
	}

	execWallTimeout := options.Limit.Time.Wall
	if execWallTimeout == 0 {
		if options.Limit.Time.CPU >= 0 {
			execWallTimeout = max(options.Limit.Time.CPU*4, options.Limit.Time.CPU+4*time.Second)
		} else {
			execWallTimeout = Config.Timeout.WallDefault
		}
	}
	isolateArgs = append(isolateArgs, "-w", strconv.FormatFloat(execWallTimeout.Seconds(), 'f', 3, 64))

	if options.Limit.Memory >= 0 {
		isolateArgs = append(isolateArgs, "-m", strconv.Itoa((options.Limit.Memory+1023)/1024))
	}

	if options.Limit.Processes >= 0 {
		isolateArgs = append(isolateArgs, "-p"+strconv.Itoa(options.Limit.Processes))
	} else {
		isolateArgs = append(isolateArgs, "-p")
	}

	if options.Limit.OpenFiles >= 0 {
		isolateArgs = append(isolateArgs, "-n", strconv.Itoa(options.Limit.OpenFiles))
	}

	if options.Limit.OutputSize >= 0 {
		isolateArgs = append(isolateArgs, "-f", strconv.Itoa((options.Limit.OutputSize+1023)/1024))
	}

	for _, rule := range Config.Path.ExtraDirs {
		isolateArgs = append(isolateArgs, "--dir="+rule)
	}

	if len(options.Env) > 0 {
		for key, value := range options.Env {
			isolateArgs = append(isolateArgs, "-E", key+"="+value)
		}
	}

	isolateArgs = append(isolateArgs, "--")
	isolateArgs = append(isolateArgs, command...)

	logger.Logger.Debug("sandbox: executing command", "boxId", boxId, "command", Config.Path.Isolate+" "+strings.Join(isolateArgs, " "))

	execCmdCtx, execCmdCancel := context.WithTimeout(ctx, execWallTimeout+Config.Timeout.Isolate.Exec)
	defer execCmdCancel()

	execCmd := exec.CommandContext(execCmdCtx, Config.Path.Isolate, isolateArgs...)
	if options.StdioMode == "pipe" {
		execCmd.Stdin = bytes.NewReader(options.Stdin)
	} else {
		execCmd.Stdin = nil
	}
	// On cancellation, ask isolate to stop (it kills the box's processes on
	// SIGTERM). If it doesn't exit within WaitDelay it is killed outright.
	execCmd.Cancel = func() error { return execCmd.Process.Signal(syscall.SIGTERM) }
	execCmd.WaitDelay = Config.Timeout.WaitDelay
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

	logger.Logger.Debug("sandbox: executed command", "boxId", boxId, "output", execOutput, "exitCode", exitCode)

	teardownEG := errgroup.Group{}

	var stdout []byte

	if options.StdioMode == "pipe" {
		stdout = execOutput
	}

	if options.StdioMode == "file" {
		teardownEG.Go(func() error {
			var err error
			sourcePath := filepath.Join(boxRoot, Config.Path.Stdout)
			stdout, err = os.ReadFile(filepath.Join(boxRoot, Config.Path.Stdout))
			if err != nil {
				stdout = []byte{}
				logger.Logger.Warn("sandbox: failed to read stdout file", "boxId", boxId, "error", err, "sourcePath", sourcePath)
			} else {
				logger.Logger.Debug("sandbox: read stdout file", "boxId", boxId, "sourcePath", sourcePath)
			}
			return nil
		})
	}

	for name, destination := range options.OutputFilePaths {
		teardownEG.Go(func() error {
			sourcePath := filepath.Join(boxRoot, name)
			if err := file.CopyFile(destination.Path, sourcePath, destination.Perm); errors.Is(err, os.ErrNotExist) {
				// Expected when the program was stopped (e.g. by a limit) before writing it.
				logger.Logger.Debug("sandbox: output file was not created", "boxId", boxId, "sourcePath", sourcePath)
			} else if err != nil {
				logger.Logger.Warn("sandbox: failed to copy output file", "boxId", boxId, "error", err, "sourcePath", sourcePath, "destinationPath", destination.Path)
			} else {
				logger.Logger.Debug("sandbox: copied output file", "boxId", boxId, "sourcePath", sourcePath, "destinationPath", destination.Path)
			}
			return nil
		})
	}

	var metadata ExecResultMeta

	teardownEG.Go(func() error {
		defer func() {
			err := os.Remove(metadataPath)
			if err != nil {
				logger.Logger.Warn("sandbox: failed to delete metadata", "boxId", boxId, "error", err, "metadataPath", metadataPath)
			}
		}()

		var err error
		metadata, err = ParseMetadata(metadataPath)
		if err != nil {
			logger.Logger.Error("sandbox: failed to parse metadata", "boxId", boxId, "error", err, "metadataPath", metadataPath)
			return fmt.Errorf("failed to parse metadata: %w", err)
		}
		logger.Logger.Debug("sandbox: parsed metadata", "boxId", boxId, "metadataPath", metadataPath)
		return nil
	})

	if err := teardownEG.Wait(); err != nil {
		logger.Logger.Error("sandbox: failed to teardown sandbox", "boxId", boxId, "error", err)
		return ExecResult{}, fmt.Errorf("failed to teardown sandbox: %w", err)
	}

	logger.Logger.Debug("sandbox: teardown completed", "boxId", boxId)

	return ExecResult{
		ExitCode:      exitCode,
		Output:        stdout,
		IsolateOutput: execOutput,
		Metadata:      metadata,
	}, nil
}
