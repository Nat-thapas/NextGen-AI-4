// Package forkserver runs the Python fork servers ("zygotes"): processes with
// packages pre-imported that run programs in isolate boxes by forking into
// them, so programs don't pay for starting Python and importing the packages.
// See docs/FORK_SERVER.md and helpers/python/fork_server.py.
//
// There is one fork server per Python version and Kind. The kinds of a
// version form a chain of processes started together: each kind's zygote is
// forked from the previous one's and imports more packages on top, so they
// share the memory of what they have in common. The chain is supervised: it
// is restarted when a zygote crashes or a fork server stops starting jobs.
// Each fork server is checked with a probe after every start, and disabled
// for good (until the executor restarts) when the probe fails, it refuses to
// serve, or the chain fails too often. Get returns the lightest ready fork
// server that has the packages asked for, or nil, and callers then run
// programs the normal way.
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

// Kind is the set of packages a fork server pre-imports (PACKAGES in
// fork_server.py). Each kind has every package of the kinds before it.
type Kind string

const (
	// Base pre-imports nothing beyond the fork server's own standard library
	// modules: cheapest to fork (~1.1 ms), for stdio code that mentions none
	// of the packages.
	Base Kind = "base"
	// Light adds pytest, its plugins and numpy (~2 ms).
	Light Kind = "light"
	// Scientific adds pandas, scipy, scikit-learn, opencv and matplotlib
	// (~7 ms).
	Scientific Kind = "scientific"
	// Torch adds torch and torchvision (~9 ms, ~15 ms without huge pages).
	Torch Kind = "torch"
)

// kinds is the chain, lightest first.
var kinds = []Kind{Base, Light, Scientific, Torch}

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
	// Scripts are programs jobs run often, by path inside the box (as jobs
	// name them) to path here. The fork servers compile them once, and run
	// the compiled code for jobs whose program is the same file.
	Scripts map[string]string
	// Probe checks a fork server that has started, by running a job with it.
	// A failure disables the fork server.
	Probe func(ctx context.Context, s *Server) error
}

// Server is one fork server.
type Server struct {
	Version string
	Kind    Kind
	socket  string
	chain   *chain

	mu         sync.Mutex
	state      State
	reason     string // why it's disabled
	notStarted int    // jobs in a row that failed to start
}

// chain is the process that runs a version's fork servers (see the package
// doc).
type chain struct {
	version string
	python  string
	opts    Options
	servers []*Server     // in kinds order
	restart chan struct{} // signals the supervisor to restart the chain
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
		c := &chain{version: version, python: opts.Python(version), opts: opts, restart: make(chan struct{}, 1)}
		for _, kind := range kinds {
			s := &Server{
				Version: version,
				Kind:    kind,
				socket:  filepath.Join(opts.Dir, version+"-"+string(kind)+".sock"),
				chain:   c,
				state:   StateStarting,
			}
			servers[key(version, kind)] = s
			c.servers = append(c.servers, s)
			if setupProblem != "" {
				s.disable(setupProblem)
			}
		}
		if setupProblem == "" {
			go c.supervise(ctx, script)
		}
	}
	return nil
}

// Get returns the lightest ready fork server of version that has every
// package of kind (kind's own, or a heavier one), or nil.
func Get(version string, kind Kind) sandbox.Injector {
	serversMu.Lock()
	defer serversMu.Unlock()
	for _, k := range kinds[slices.Index(kinds, kind):] {
		s := servers[key(version, k)]
		if s == nil {
			continue
		}
		s.mu.Lock()
		ready := s.state == StateReady
		s.mu.Unlock()
		if ready {
			return s
		}
	}
	return nil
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

func (s *Server) isDisabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == StateDisabled
}

// requestRestart asks the supervisor to restart the fork server's chain.
func (s *Server) requestRestart(reason string) {
	for _, other := range s.chain.servers {
		other.mu.Lock()
		if other.state == StateReady {
			other.state = StateRestarting
		}
		other.mu.Unlock()
	}
	logger.Logger.Warn("forkserver: restarting the chain", "version", s.Version, "kind", s.Kind, "reason", reason)
	select {
	case s.chain.restart <- struct{}{}:
	default:
	}
}

func (c *chain) setState(state State) {
	for _, s := range c.servers {
		s.setState(state)
	}
}

// allDisabled reports whether no fork server of the chain is left to run.
func (c *chain) allDisabled() bool {
	for _, s := range c.servers {
		if !s.isDisabled() {
			return false
		}
	}
	return true
}

func (c *chain) supervise(ctx context.Context, script string) {
	failures := 0
	for {
		c.setState(StateStarting)
		started := time.Now()
		err := c.runOnce(ctx, script)
		if ctx.Err() != nil {
			return
		}
		if c.allDisabled() {
			return
		}
		if time.Since(started) > stableAfter {
			failures = 0
		}
		failures++
		if failures >= maxFailures {
			for _, s := range c.servers {
				s.disable(fmt.Sprintf("the chain failed %d times in a row, last: %v", failures, err))
			}
			return
		}
		c.setState(StateRestarting)
		backoff := min(time.Second<<(failures-1), maxBackoff)
		logger.Logger.Warn("forkserver: stopped, restarting", "version", c.version, "error", err, "in", backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return
		}
	}
}

// statusMessage is the line each zygote prints when it's ready, or when it
// refuses to serve.
type statusMessage struct {
	Kind          Kind     `json:"kind"`
	Ready         bool     `json:"ready"`
	Error         string   `json:"error"`
	Seconds       float64  `json:"seconds"`
	VMSize        int64    `json:"vm_size"`
	HugePages     int64    `json:"huge_pages"`
	FailedImports []string `json:"failed_imports"`
}

type probeResult struct {
	server *Server
	err    error
}

// runOnce starts the chain, probes each fork server as it gets ready and
// serves until a zygote exits, a restart is requested, or ctx is done. It
// returns why it stopped.
func (c *chain) runOnce(ctx context.Context, script string) error {
	args := []string{"-IBu", script, "--workers", fmt.Sprint(c.opts.Workers)}
	if Config.HugePages {
		args = append(args, "--huge-pages")
	}
	for _, s := range c.servers {
		args = append(args, "--tier", string(s.Kind)+":"+s.socket)
	}
	for _, boxPath := range slices.Sorted(maps.Keys(c.opts.Scripts)) {
		args = append(args, "--script", boxPath+"="+c.opts.Scripts[boxPath])
	}
	cmd := exec.Command(c.python, args...)
	cmd.Dir = c.opts.Dir
	for k, v := range c.opts.Env {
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
	probeCtx, cancelProbes := context.WithCancel(ctx)
	defer func() {
		cancelProbes()
		// The zygotes, their workers and jobs are in the first zygote's
		// process group.
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-exited
	}()

	go c.logLines(stderr)

	statuses := make(chan statusMessage, len(c.servers))
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			var msg statusMessage
			if json.Unmarshal(scanner.Bytes(), &msg) == nil && msg.Kind != "" {
				statuses <- msg
				continue
			}
			logger.Logger.Info("forkserver: output", "version", c.version, "line", scanner.Text())
		}
		io.Copy(io.Discard, stdout)
	}()

	byKind := map[Kind]*Server{}
	for _, s := range c.servers {
		byKind[s.Kind] = s
	}
	pending := map[Kind]bool{} // not yet ready (or refused) and probed
	for _, s := range c.servers {
		if !s.isDisabled() {
			pending[s.Kind] = true
		}
	}
	probes := make(chan probeResult, len(c.servers))
	timer := time.NewTimer(Config.StartTimeout)
	defer timer.Stop()
	for {
		select {
		case msg := <-statuses:
			s := byKind[msg.Kind]
			if s == nil {
				logger.Logger.Warn("forkserver: status of an unknown kind", "version", c.version, "kind", msg.Kind)
				continue
			}
			if !msg.Ready {
				// The kinds after it are forked from it, so they won't start.
				for _, other := range c.servers[slices.Index(c.servers, s):] {
					delete(pending, other.Kind)
					if !other.isDisabled() {
						other.disable(fmt.Sprintf("the %s fork server refused to serve: %s", s.Kind, msg.Error))
					}
				}
				if c.allDisabled() {
					return errors.New("every fork server is disabled")
				}
				continue
			}
			logger.Logger.Info("forkserver: started", "version", c.version, "kind", s.Kind,
				"seconds", msg.Seconds, "vmSize", msg.VMSize, "hugePages", msg.HugePages, "workers", c.opts.Workers)
			for _, failure := range msg.FailedImports {
				logger.Logger.Info("forkserver: package not pre-imported", "version", c.version, "kind", s.Kind, "error", failure)
			}
			if s.isDisabled() {
				continue // kept running only for the kinds forked from it
			}
			go func() {
				var err error
				if c.opts.Probe != nil {
					err = c.opts.Probe(probeCtx, s)
				}
				probes <- probeResult{s, err}
			}()
		case r := <-probes:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			delete(pending, r.server.Kind)
			if r.err != nil {
				r.server.disable(fmt.Sprintf("%v: %v", errProbe, r.err))
				if c.allDisabled() {
					return errors.New("every fork server is disabled")
				}
				continue
			}
			r.server.mu.Lock()
			r.server.notStarted = 0
			if r.server.state != StateDisabled {
				r.server.state = StateReady
			}
			r.server.mu.Unlock()
			logger.Logger.Info("forkserver: ready", "version", c.version, "kind", r.server.Kind)
		case err := <-exited:
			exited <- err
			return fmt.Errorf("exited: %v", err)
		case <-timer.C:
			if len(pending) > 0 {
				return fmt.Errorf("not ready after %s: %v", Config.StartTimeout, slices.Sorted(maps.Keys(pending)))
			}
		case <-c.restart:
			return errors.New("restart requested")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// errProbe marks a probe failure, which disables the fork server.
var errProbe = errors.New("probe failed")

func (c *chain) logLines(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		logger.Logger.Warn("forkserver: log", "version", c.version, "line", scanner.Text())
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
	Cgroup *jobCgroup        `json:"cgroup,omitempty"`
}

// jobCgroup is sandbox.InjectCgroup (see JobCgroup in fork_server.py).
type jobCgroup struct {
	Procs   string   `json:"procs"`
	CPUStat string   `json:"cpu_stat"`
	Cases   []string `json:"cases"`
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
	message := jobMessage{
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
	}
	if job.Cgroup != nil {
		message.Cgroup = &jobCgroup{Procs: job.Cgroup.Procs, CPUStat: job.Cgroup.CPUStat, Cases: append([]string{}, job.Cgroup.Cases...)}
	}
	payload, err := json.Marshal(message)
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
