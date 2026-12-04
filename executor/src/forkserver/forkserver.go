// Package forkserver runs the Python fork servers ("zygotes"): processes with
// packages pre-imported that run programs in isolate boxes by forking into
// them, so programs don't pay for starting Python and importing the packages.
// See docs/FORK_SERVER.md and helpers/python/fork_server.py.
//
// There is one fork server per Python version and Kind. Each is supervised:
// it is restarted when it crashes or stops starting jobs, checked with a probe
// after every start, and disabled for good (until the executor restarts) when
// the probe fails or it fails too often. Get returns nil for a fork server
// that isn't ready, and callers then run programs the normal way.
package forkserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"

	"nextgen-ai-executor/executor/src/sandbox"
	"nextgen-ai-executor/executor/src/utils/logger"
)

// Kind is the set of packages a fork server pre-imports (see fork_server.py).
type Kind string

const (
	// Light pre-imports pytest only: cheap to fork, for code that doesn't
	// use the heavy packages.
	Light Kind = "light"
	// Heavy also pre-imports the scientific packages (numpy, torch, ...).
	Heavy Kind = "heavy"
)

var kinds = []Kind{Light, Heavy}

// State is the state of a fork server.
type State string

const (
	StateStarting   State = "starting"   // importing its packages, or being probed
	StateReady      State = "ready"      // serving jobs
	StateRestarting State = "restarting" // stopped, waiting to start again
	StateDisabled   State = "disabled"   // not used until the executor restarts
)

// Options configure Start.
type Options struct {
	Versions []string
	// Python returns the interpreter for a version.
	Python func(version string) string
	// Env is the fork server's environment. Jobs get their own.
	Env map[string]string
	// Dir is a private directory for the fork servers' sockets.
	Dir string
	// Workers is the number of jobs each fork server can run at once.
	Workers int
	// Probe checks a fork server that has started, by running a job with it.
	// A failure disables the fork server.
	Probe func(ctx context.Context, s *Server) error
}

// Server is one fork server.
type Server struct {
	Version string
	Kind    Kind
	python  string
	socket  string
	opts    Options

	mu         sync.Mutex
	state      State
	reason     string        // why it's disabled
	restart    chan struct{} // signals the supervisor to restart it
	notStarted int           // jobs in a row that failed to start
}

var (
	serversMu sync.Mutex
	servers   = map[string]*Server{}
)

func key(version string, kind Kind) string { return version + "/" + string(kind) }

// Start starts and supervises a fork server for every version and kind. It
// returns at once; the fork servers become ready in the background. ctx
// stops them.
func Start(ctx context.Context, opts Options) error {
	if !Config.Enabled {
		logger.Logger.Info("forkserver: disabled (PYTHON_FORK_SERVER=off)")
		return nil
	}
	if err := os.MkdirAll(opts.Dir, 0700); err != nil {
		return fmt.Errorf("failed to create fork server directory: %w", err)
	}
	script, err := filepath.Abs(Config.Script)
	if err != nil {
		return fmt.Errorf("failed to resolve fork server script path: %w", err)
	}
	opts.Env = maps.Clone(opts.Env)
	// The probe would catch a missing anchor too, but only after the
	// imports; give a clearer reason.
	var setupProblem string
	if info, err := os.Stat(Config.Anchor); err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		setupProblem = fmt.Sprintf("the anchor %s is missing or not executable (build helpers/anchor/anchor.c, see docs/FORK_SERVER.md)", Config.Anchor)
	} else if os.Geteuid() != 0 {
		// Joining a box's namespaces needs CAP_SYS_ADMIN; don't spend the
		// CPU time on imports that can't be used.
		setupProblem = "the fork server needs root (it joins the sandboxes' namespaces)"
	}

	serversMu.Lock()
	defer serversMu.Unlock()
	for _, version := range opts.Versions {
		for _, kind := range kinds {
			s := &Server{
				Version: version,
				Kind:    kind,
				python:  opts.Python(version),
				socket:  filepath.Join(opts.Dir, version+"-"+string(kind)+".sock"),
				opts:    opts,
				state:   StateStarting,
				restart: make(chan struct{}, 1),
			}
			servers[key(version, kind)] = s
			if setupProblem != "" {
				s.disable(setupProblem)
				continue
			}
			go s.supervise(ctx, script)
		}
	}
	return nil
}

// Get returns the fork server for version and kind if it's ready, else nil.
func Get(version string, kind Kind) sandbox.Injector {
	serversMu.Lock()
	s := servers[key(version, kind)]
	serversMu.Unlock()
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateReady {
		return nil
	}
	return s
}

// States returns the state of every fork server, by version and kind.
func States() map[string]map[Kind]State {
	serversMu.Lock()
	defer serversMu.Unlock()
	states := map[string]map[Kind]State{}
	for _, s := range servers {
		s.mu.Lock()
		if states[s.Version] == nil {
			states[s.Version] = map[Kind]State{}
		}
		states[s.Version][s.Kind] = s.state
		s.mu.Unlock()
	}
	return states
}

func (s *Server) setState(state State) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != StateDisabled {
		s.state = state
	}
}

func (s *Server) disable(reason string) {
	s.mu.Lock()
	s.state = StateDisabled
	s.reason = reason
	s.mu.Unlock()
	logger.Logger.Warn("forkserver: disabled; programs will start a new interpreter instead",
		"version", s.Version, "kind", s.Kind, "reason", reason)
}

// requestRestart asks the supervisor to restart the fork server.
func (s *Server) requestRestart(reason string) {
	s.mu.Lock()
	if s.state == StateReady {
		s.state = StateRestarting
	}
	s.mu.Unlock()
	logger.Logger.Warn("forkserver: restarting", "version", s.Version, "kind", s.Kind, "reason", reason)
	select {
	case s.restart <- struct{}{}:
	default:
	}
}

// errProbe marks a probe failure, which disables the fork server.
var errProbe = errors.New("probe failed")

func (s *Server) supervise(ctx context.Context, script string) {
	failures := 0
	for {
		s.setState(StateStarting)
		started := time.Now()
		err := s.runOnce(ctx, script)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errProbe) {
			s.disable(err.Error())
			return
		}
		if time.Since(started) > stableAfter {
			failures = 0
		}
		failures++
		if failures >= maxFailures {
			s.disable(fmt.Sprintf("failed %d times in a row, last: %v", failures, err))
			return
		}
		s.setState(StateRestarting)
		backoff := min(time.Second<<(failures-1), maxBackoff)
		logger.Logger.Warn("forkserver: stopped, restarting", "version", s.Version, "kind", s.Kind, "error", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
	}
}

// readyMessage is the line a fork server prints when it's ready.
type readyMessage struct {
	Ready         bool     `json:"ready"`
	Seconds       float64  `json:"seconds"`
	VMSize        int64    `json:"vm_size"`
	FailedImports []string `json:"failed_imports"`
}

// runOnce starts the fork server, probes it and serves until it exits, is
// asked to restart, or ctx is done. It returns why it stopped.
func (s *Server) runOnce(ctx context.Context, script string) error {
	args := []string{"-IBu", script, "--kind", string(s.Kind), "--socket", s.socket, "--workers", fmt.Sprint(s.opts.Workers)}
	cmd := exec.Command(s.python, args...)
	cmd.Dir = s.opts.Dir
	for k, v := range s.opts.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// Die with the executor. Pdeathsig fires when the thread that started
	// the process exits, so start it from a locked thread that stays alive
	// as long as the process (see start below).
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	exited := make(chan error, 1)
	startErr := make(chan error, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the thread exits with the goroutine
		if err := cmd.Start(); err != nil {
			startErr <- err
			return
		}
		startErr <- nil
		exited <- cmd.Wait()
	}()
	if err := <-startErr; err != nil {
		return fmt.Errorf("failed to start: %w", err)
	}
	kill := func() {
		// The workers and their jobs are in the zygote's process group.
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	defer func() {
		kill()
		<-exited
	}()

	go logLines(stderr, s, "")

	ready := make(chan readyMessage, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		first := true
		for scanner.Scan() {
			if first {
				first = false
				var msg readyMessage
				if json.Unmarshal(scanner.Bytes(), &msg) == nil && msg.Ready {
					ready <- msg
					continue
				}
			}
			logger.Logger.Info("forkserver: output", "version", s.Version, "kind", s.Kind, "line", scanner.Text())
		}
		io.Copy(io.Discard, stdout)
	}()

	timer := time.NewTimer(Config.StartTimeout)
	defer timer.Stop()
	select {
	case msg := <-ready:
		logger.Logger.Info("forkserver: started", "version", s.Version, "kind", s.Kind,
			"seconds", msg.Seconds, "vmSize", msg.VMSize, "workers", s.opts.Workers)
		for _, failure := range msg.FailedImports {
			logger.Logger.Info("forkserver: package not pre-imported", "version", s.Version, "kind", s.Kind, "error", failure)
		}
	case err := <-exited:
		exited <- err
		return fmt.Errorf("exited before it was ready: %v", err)
	case <-timer.C:
		return fmt.Errorf("not ready after %s", Config.StartTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}

	if s.opts.Probe != nil {
		if err := s.opts.Probe(ctx, s); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: %v", errProbe, err)
		}
	}

	s.mu.Lock()
	s.notStarted = 0
	if s.state != StateDisabled {
		s.state = StateReady
	}
	s.mu.Unlock()
	logger.Logger.Info("forkserver: ready", "version", s.Version, "kind", s.Kind)

	select {
	case err := <-exited:
		exited <- err
		return fmt.Errorf("exited: %v", err)
	case <-s.restart:
		return errors.New("restart requested")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func logLines(r io.Reader, s *Server, _ string) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		logger.Logger.Warn("forkserver: log", "version", s.Version, "kind", s.Kind, "line", scanner.Text())
	}
	io.Copy(io.Discard, r)
}

// jobMessage is a job for a worker (see Job in fork_server.py).
type jobMessage struct {
	Argv   []string          `json:"argv"`
	Env    map[string]string `json:"env"`
	Cwd    string            `json:"cwd"`
	Stdin  string            `json:"stdin"`
	Stdout string            `json:"stdout"`
	UID    int               `json:"uid"`
	GID    int               `json:"gid"`
	Limit  jobLimit          `json:"limit"`
}

type jobLimit struct {
	CPU        float64 `json:"cpu"`
	Wall       float64 `json:"wall"`
	Memory     int     `json:"memory"`
	Processes  int     `json:"processes"`
	OpenFiles  int     `json:"open_files"`
	OutputSize int     `json:"output_size"`
}

type jobResponse struct {
	Started  bool   `json:"started"`
	Metadata string `json:"metadata"`
	Error    string `json:"error"`
}

// AnchorPath returns the anchor binary (see sandbox.Injector).
func (s *Server) AnchorPath() string { return Config.Anchor }

// Inject runs a job with the fork server (see sandbox.Injector).
func (s *Server) Inject(ctx context.Context, job sandbox.InjectJob, fds []int) (sandbox.InjectResult, error) {
	cpu := -1.0
	if job.Limit.Time.CPU >= 0 {
		cpu = job.Limit.Time.CPU.Seconds()
	}
	env := job.Env
	if env == nil {
		env = map[string]string{}
	}
	payload, err := json.Marshal(jobMessage{
		Argv:   slices.Clone(job.Argv),
		Env:    env,
		Cwd:    job.Cwd,
		Stdin:  job.Stdin,
		Stdout: job.Stdout,
		UID:    job.UID,
		GID:    job.GID,
		Limit: jobLimit{
			CPU:        cpu,
			Wall:       job.Limit.Time.Wall.Seconds(),
			Memory:     job.Limit.Memory,
			Processes:  job.Limit.Processes,
			OpenFiles:  job.Limit.OpenFiles,
			OutputSize: job.Limit.OutputSize,
		},
	})
	if err != nil {
		return sandbox.InjectResult{}, err
	}

	conn, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: s.socket, Net: "unixpacket"})
	if err != nil {
		s.jobNotStarted(err)
		return sandbox.InjectResult{}, fmt.Errorf("failed to connect to the fork server: %w", err)
	}
	defer conn.Close()
	if _, _, err := conn.WriteMsgUnix(payload, syscall.UnixRights(fds...), nil); err != nil {
		s.jobNotStarted(err)
		return sandbox.InjectResult{}, fmt.Errorf("failed to send the job to the fork server: %w", err)
	}

	// Closing the connection makes the worker kill the job.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetReadDeadline(time.Now().Add(job.Limit.Time.Wall + responseMargin))

	buf := make([]byte, 64*1024)
	n, err := conn.Read(buf)
	if err != nil {
		// The worker may have forked the job before failing.
		return sandbox.InjectResult{Started: true}, fmt.Errorf("no response from the fork server: %w", err)
	}
	var resp jobResponse
	if err := json.Unmarshal(buf[:n], &resp); err != nil {
		return sandbox.InjectResult{Started: true}, fmt.Errorf("malformed response from the fork server: %w", err)
	}
	if !resp.Started {
		err := errors.New(resp.Error)
		s.jobNotStarted(err)
		return sandbox.InjectResult{}, fmt.Errorf("the fork server didn't start the job: %w", err)
	}
	s.mu.Lock()
	s.notStarted = 0
	s.mu.Unlock()
	return sandbox.InjectResult{Started: true, Metadata: sandbox.ParseMetadataText(resp.Metadata)}, nil
}

// jobNotStarted counts a job the fork server failed to start, and restarts
// it after maxNotStarted in a row.
func (s *Server) jobNotStarted(err error) {
	s.mu.Lock()
	s.notStarted++
	restart := s.notStarted >= maxNotStarted && s.state == StateReady
	s.mu.Unlock()
	if restart {
		s.requestRestart(fmt.Sprintf("%d jobs in a row failed to start, last: %v", maxNotStarted, err))
	}
}
