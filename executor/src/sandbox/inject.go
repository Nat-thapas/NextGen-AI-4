package sandbox

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"nextgen-ai-executor/executor/src/utils/logger"
)

// Running a program by injection (see docs/FORK_SERVER.md).
//
// Instead of the program, isolate runs a tiny "anchor" in the box. The anchor
// sends the box's namespaces, its root directory and its own stdout and stderr
// as file descriptors over its stdin, a Unix socket whose other end the
// executor holds. The executor hands them to an Injector (the fork server),
// which forks a process into the box to run the program. When the program is
// done, the executor closes the socket; the anchor exits, so isolate ends the
// run and kills whatever the program left behind.

// InjectCwd is the working directory of injected programs, inside the box.
const InjectCwd = "/box"

// InjectFDNames are the file descriptors the anchor sends, in this order.
var InjectFDNames = []string{"ipc", "uts", "net", "pid", "mnt", "root", "stdout", "stderr"}

// The anchor is helpers/anchor/anchor.c, a static binary: it sends its user
// and group IDs with the file descriptors, then waits for the executor to
// close the socket. The Injector says where it is; it must be in a directory
// visible inside the box (e.g. under /usr).

// The anchor's own limits. It doesn't fork, so 1 process (RLIMIT_NPROC counts
// every process of the box's user, so it couldn't fork even if made to).
const (
	anchorMemory    = 64 * 1024 * 1024
	anchorOpenFiles = 16
	// anchorWallMargin is how much longer than the program the anchor may
	// run before isolate kills it: a backstop, as the injector enforces the
	// program's own wall-clock limit.
	anchorWallMargin = 2 * time.Second
)

// InjectJob is a program for an Injector to run in a box.
type InjectJob struct {
	Argv []string // the interpreter's arguments: [script, ...], ["-m", module, ...] or ["-c", code, ...]
	Env  map[string]string
	Cwd  string // absolute, inside the box
	// Stdin is the program's stdin, a file relative to Cwd ("" = /dev/null).
	Stdin string
	// Stdout is a file relative to Cwd for the program's stdout and stderr
	// ("" = the anchor's stdout and stderr, i.e. isolate's output).
	Stdout string
	// Limit is the program's limits. Time.Wall is always set. Memory is the
	// address-space limit (see AddressSpaceLimit) and Processes the
	// RLIMIT_NPROC limit, or -1: with control groups, its cgroup limits them.
	Limit ExecLimit
	UID   int // the box's user and group
	GID   int
	// Cgroup is the program's cgroup, with control groups on; nil otherwise.
	Cgroup *InjectCgroup
}

// InjectCgroup is the cgroup an injected program runs in (see cgroup.go).
type InjectCgroup struct {
	// Procs is the cgroup.procs file the job moves itself into before it runs
	// anything, and CPUStat the same cgroup's cpu.stat, which the CPU time
	// limit and the reported time apply to.
	Procs   string
	CPUStat string
	// Cases are the cgroup directories of a batch runner's cases. The program
	// gets their cgroup.procs, cpu.stat and cgroup.kill files, opened by the
	// injector, as file descriptors 3, 4 and 5 for the first case, 6, 7 and
	// 8 for the second and so on, and NEXTGEN_AI_CASE_CGROUPS=<number of
	// cases> in its environment.
	Cases []string
}

// InjectResult is the outcome of an injected program.
type InjectResult struct {
	// Started reports whether the program may have started. If it's false,
	// nothing ran in the box and the caller can run the program another way.
	Started  bool
	Metadata ExecResultMeta
}

// Injector runs programs in boxes by forking them into the box.
type Injector interface {
	// AnchorPath is the anchor binary, as seen inside the box.
	AnchorPath() string
	// Inject runs job in the box described by fds (InjectFDNames). It must
	// not keep or close fds. It returns when the program has exited.
	Inject(ctx context.Context, job InjectJob, fds []int) (InjectResult, error)
}

// runInjected runs options.InjectArgv in the box with options.Injector.
// started is false if nothing ran in the box (then err says why).
func (b box) runInjected(ctx context.Context, stdinFile string, options ExecOptions) (res ExecResult, started bool, err error) {
	pair, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return ExecResult{}, false, fmt.Errorf("failed to create the anchor socket: %w", err)
	}
	anchorEnd := os.NewFile(uintptr(pair[1]), "anchor")
	ourFile := os.NewFile(uintptr(pair[0]), "anchor-control")
	conn, err := net.FileConn(ourFile) // dups the descriptor
	ourFile.Close()
	if err != nil {
		anchorEnd.Close()
		return ExecResult{}, false, fmt.Errorf("failed to use the anchor socket: %w", err)
	}
	unixConn := conn.(*net.UnixConn)
	defer unixConn.Close()

	anchorMemoryArg := "-m" + strconv.Itoa(anchorMemory/1024)
	if b.cg {
		anchorMemoryArg = "--cg-mem=" + strconv.Itoa(anchorMemory/1024)
	}
	isolateArgs := append(slices.Clone(b.args),
		"-w", strconv.FormatFloat((b.wall+anchorWallMargin).Seconds(), 'f', 3, 64),
		anchorMemoryArg,
		"-p1",
		"-n", strconv.Itoa(anchorOpenFiles),
		"-f", "1024",
		"--", options.Injector.AnchorPath(),
	)
	logger.Logger.Debug("sandbox: starting anchor", "boxId", b.id, "command", Config.Path.Isolate+" "+strings.Join(isolateArgs, " "))

	execCmdCtx, execCmdCancel := context.WithTimeout(ctx, b.wall+anchorWallMargin+Config.Timeout.Isolate.Exec)
	defer execCmdCancel()
	var isolateOutput strings.Builder
	execCmd := b.isolateCommand(execCmdCtx, isolateArgs)
	execCmd.Stdin = anchorEnd
	execCmd.Stdout = &isolateOutput
	execCmd.Stderr = &isolateOutput
	err = execCmd.Start()
	anchorEnd.Close()
	if err != nil {
		return ExecResult{}, false, fmt.Errorf("failed to start isolate: %w", err)
	}
	// From here on, isolate must be waited for. Closing the socket makes the
	// anchor exit (if isolate hasn't been stopped already).
	waitIsolate := func() {
		unixConn.Close()
		if err := execCmd.Wait(); err != nil {
			logger.Logger.Debug("sandbox: isolate (anchor) exited with error", "boxId", b.id, "error", err, "output", isolateOutput.String())
		}
	}

	uid, gid, fds, err := receiveAnchor(ctx, unixConn)
	if err != nil {
		waitIsolate()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ExecResult{}, false, ctxErr
		}
		return ExecResult{}, false, fmt.Errorf("failed to receive the anchor's file descriptors: %w (isolate output: %q)", err, isolateOutput.String())
	}

	job := InjectJob{
		Argv:  options.InjectArgv,
		Env:   options.Env,
		Cwd:   InjectCwd,
		Stdin: stdinFile,
		Limit: options.Limit,
		UID:   uid,
		GID:   gid,
	}
	job.Limit.Time.Wall = b.wall
	job.Limit.Memory = AddressSpaceLimit(options.Limit.Memory)
	if options.StdioMode == "file" {
		job.Stdout = Config.Path.Stdout
	}

	var cgroup *programCgroup
	if Config.Cgroup {
		cgroup, err = acquireProgramCgroup(b.id, options.Limit, options.CaseLimits)
		if err != nil {
			for _, fd := range fds {
				syscall.Close(fd)
			}
			waitIsolate()
			return ExecResult{}, false, fmt.Errorf("failed to create the program's cgroup: %w", err)
		}
		// Once the box has been cleaned up: the files the program wrote to it
		// are charged to its cgroup until then.
		*b.afterCleanup = append(*b.afterCleanup, func() { cgroup.release(b.id) })
		job.Limit.Processes = -1
		if job.Limit.OpenFiles >= 0 {
			// The cases' cgroup files aren't the program's to count.
			job.Limit.OpenFiles += 3 * cgroup.used
		}
		job.Cgroup = &InjectCgroup{
			Procs:   filepath.Join(cgroup.leaf.dir, "cgroup.procs"),
			CPUStat: filepath.Join(cgroup.leaf.dir, "cpu.stat"),
			Cases:   cgroup.caseDirs(),
		}
	}

	result, injectErr := options.Injector.Inject(ctx, job, fds)
	for _, fd := range fds {
		syscall.Close(fd)
	}
	// Read before the run ends: ending it kills what the program left behind,
	// which doesn't change the measurements, but don't count on it.
	var programStats CgroupStats
	var caseStats []CgroupStats
	var statsErr error
	if cgroup != nil && result.Started {
		programStats, caseStats, statsErr = cgroup.stats()
	}
	waitIsolate()

	if ctxErr := ctx.Err(); ctxErr != nil {
		return ExecResult{}, true, ctxErr
	}
	if injectErr != nil && !result.Started {
		return ExecResult{}, false, injectErr
	}
	if injectErr != nil {
		logger.Logger.Error("sandbox: injected program failed", "boxId", b.id, "error", injectErr, "isolateOutput", isolateOutput.String())
		return ExecResult{}, true, fmt.Errorf("injected program failed: %w", injectErr)
	}

	if statsErr != nil {
		logger.Logger.Error("sandbox: failed to read the program's cgroup", "boxId", b.id, "error", statsErr)
		return ExecResult{}, true, fmt.Errorf("failed to read the program's cgroup: %w", statsErr)
	}
	if cgroup != nil {
		result.Metadata.Time.CPU = programStats.CPU
		result.Metadata.Memory = programStats.Memory
		result.Metadata.OOMKilled = programStats.OOMKilled
	}

	stdout, err := b.teardown(options, func() error { return nil })
	if err != nil {
		return ExecResult{}, true, err
	}
	exitCode := 0
	if result.Metadata.Status != "" {
		exitCode = 1
	}
	return ExecResult{
		ExitCode:      exitCode,
		Output:        stdout,
		IsolateOutput: []byte(isolateOutput.String()),
		Metadata:      result.Metadata,
		Cases:         caseStats,
	}, true, nil
}

// receiveAnchor reads the anchor's message: its user and group IDs and its
// file descriptors (InjectFDNames).
func receiveAnchor(ctx context.Context, conn *net.UnixConn) (uid int, gid int, fds []int, err error) {
	stop := context.AfterFunc(ctx, func() { conn.SetReadDeadline(time.Unix(1, 0)) })
	defer stop()
	if err := conn.SetReadDeadline(time.Now().Add(Config.Timeout.Isolate.Init)); err != nil {
		return 0, 0, nil, err
	}
	defer conn.SetReadDeadline(time.Time{})

	buf := make([]byte, 64)
	oob := make([]byte, syscall.CmsgSpace(4*len(InjectFDNames)))
	n, oobn, flags, _, err := conn.ReadMsgUnix(buf, oob)
	if err != nil {
		return 0, 0, nil, err
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return 0, 0, nil, err
	}
	for _, msg := range msgs {
		rights, err := syscall.ParseUnixRights(&msg)
		if err == nil {
			fds = append(fds, rights...)
		}
	}
	closeAll := func() {
		for _, fd := range fds {
			syscall.Close(fd)
		}
	}
	if flags&syscall.MSG_CTRUNC != 0 || len(fds) != len(InjectFDNames) {
		closeAll()
		return 0, 0, nil, fmt.Errorf("expected %d file descriptors, got %d", len(InjectFDNames), len(fds))
	}
	if _, err := fmt.Sscanf(string(buf[:n]), "%d %d", &uid, &gid); err != nil {
		closeAll()
		return 0, 0, nil, fmt.Errorf("malformed anchor message %q: %w", buf[:n], err)
	}
	return uid, gid, fds, nil
}

// ParseMetadataText parses isolate-style metadata (see ParseMetadata).
func ParseMetadataText(content string) ExecResultMeta {
	return parseMetadata(content)
}
