// Command bench is the executor's standard benchmark.
//
// It sends fixed workloads to an executor over HTTP and reports throughput,
// latency, and the CPU time and memory the executor reports per case. Use it
// to measure an optimization (save a baseline with -out, change the code,
// run again with -compare) and to produce the numbers in the docs.
//
// Run it from the executor directory (see the README's "Benchmarking"):
//
//	go run ./bench -compose -out before.json          # rebuild the image, (re)start the container, run
//	go run ./bench -url https://executor.example.com  # an executor that's already running, local or remote
//	go run ./bench -report before.json -markdown      # re-print saved results as Markdown tables
//
// With -compose, -config runs the scenarios once per configuration of the
// container, e.g. -config off:EXECUTOR_FORK_SERVER=off -config on.
//
// Two suites:
//
//   - throughput: closed-loop load (a fixed number of clients, each sending
//     its next request as soon as the previous one returns), simple and
//     complex stdio and unit sets at every isolation level.
//   - latency: one request at a time on an idle executor: the fixed cost of a
//     trivial request at each level, importing packages, medium batches
//     importing a package, large requests, and input file mounts.
//
// Every response is checked (status OK, and the expected output for stdio
// cases), so an optimization that breaks something shows up as bad cases
// rather than as a speed-up.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
)

// Results is what -out writes and -compare and -report read.
type Results struct {
	Meta Meta  `json:"meta"`
	Runs []Run `json:"runs"`
}

// Target kinds.
const (
	targetCompose = "compose" // the docker compose service, managed by the benchmark
	targetLocal   = "local"   // an executor on this machine (loopback or Unix socket)
	targetRemote  = "remote"  // anywhere else: nothing is known about its machine or code
)

type Meta struct {
	Time       time.Time `json:"time"`
	Target     string    `json:"target"` // URL or "unix:<socket>"
	TargetKind string    `json:"target_kind"`
	Note       string    `json:"note,omitempty"` // -note
	// With -compose: the EXECUTOR_* variables from the environment, which the
	// compose file reads (except API keys), for every run.
	ComposeEnv []string `json:"compose_env,omitempty"`
	Version    string   `json:"python_version"`
	Scale      float64  `json:"scale"`
	Filter     string   `json:"filter,omitempty"`
	Suites     []string `json:"suites"`
	// The executor's machine (this one), unless the target is remote.
	Server *Machine `json:"server,omitempty"`
	// The commit of this working tree, and whether what the executor is built
	// from has uncommitted changes. Unless the target is remote: it's the
	// executor's code with -compose, and usually for a local executor.
	GitCommit string `json:"git_commit,omitempty"`
	GitDirty  bool   `json:"git_dirty,omitempty"`
	// The machine the benchmark ran on.
	Client    Machine `json:"client"`
	GoVersion string  `json:"go_version"`
}

type Machine struct {
	CPU    string `json:"cpu"`
	CPUs   int    `json:"cpus"`
	Kernel string `json:"kernel"`
}

// Run is one pass over the scenarios, against one executor configuration.
type Run struct {
	Label string   `json:"label"`
	Env   []string `json:"env,omitempty"` // compose variables set for the run (-compose)
	// From the container (-compose).
	ExecLimit string `json:"concurrent_exec_limit,omitempty"`
	// What GET /health reported before the run.
	ForkServers      string                       `json:"fork_servers"` // off, on, partial or starting
	ForkServerHealth map[string]map[string]string `json:"fork_servers_health,omitempty"`
	InputFileMode    string                       `json:"input_file_mode,omitempty"`
	// Median round trip of GET /health: the network's (and HTTP's) share of
	// every response time.
	HealthRTT float64   `json:"health_rtt,omitempty"`
	Results   []*Result `json:"results"`
}

// config is one -config: a label and the compose variables to set.
type config struct {
	label string
	env   []string
}

type configFlags []config

func (c *configFlags) String() string { return "" }

func (c *configFlags) Set(v string) error {
	label, vars, _ := strings.Cut(v, ":")
	if label == "" {
		return fmt.Errorf("want label[:VAR=value,...], got %q", v)
	}
	cfg := config{label: label}
	if vars != "" {
		for kv := range strings.SplitSeq(vars, ",") {
			if k, _, ok := strings.Cut(kv, "="); !ok || k == "" {
				return fmt.Errorf("want VAR=value, got %q", kv)
			}
			cfg.env = append(cfg.env, kv)
		}
	}
	*c = append(*c, cfg)
	return nil
}

func main() {
	target := flag.String("url", "http://127.0.0.1:6173", "executor base URL")
	socket := flag.String("socket", "", "Unix socket of the executor (overrides -url)")
	apiKey := flag.String("api-key", os.Getenv("EXECUTOR_API_KEY"), "API key (default $EXECUTOR_API_KEY)")
	version := flag.String("version", "", "Python version (default: the first one GET /languages lists)")
	suites := flag.String("suite", "throughput,latency", "comma-separated suites to run")
	filter := flag.String("run", "", "only run scenarios whose name matches this regexp, e.g. 'simple|single'")
	scale := flag.Float64("scale", 1, "multiply durations and repetitions (e.g. 0.3 for a quick check)")
	label := flag.String("label", "default", "name of the run (without -config)")
	note := flag.String("note", "", "free text saved with the results, e.g. what the remote server is")
	compose := flag.Bool("compose", false, "build the docker compose image and (re)create the container before running")
	var configs configFlags
	flag.Var(&configs, "config", "with -compose: label[:VAR=value,...]; run once per -config, recreating the "+
		"container with these compose variables (repeatable)")
	noBuild := flag.Bool("no-build", false, "with -compose: don't rebuild the image first")
	out := flag.String("out", "", "write the results as JSON to this file")
	compare := flag.String("compare", "", "compare with results saved by -out")
	markdown := flag.Bool("markdown", false, "also print the results as Markdown tables")
	report := flag.String("report", "", "don't run anything: print results saved by -out (with -compare, -markdown)")
	list := flag.Bool("list", false, "list the scenarios and exit")
	flag.Parse()

	if *report != "" {
		res, err := load(*report)
		if err != nil {
			fatalf("%v", err)
		}
		output(res, *compare, *markdown)
		return
	}

	var re *regexp.Regexp
	if *filter != "" {
		var err error
		if re, err = regexp.Compile(*filter); err != nil {
			fatalf("-run: %v", err)
		}
	}
	wantSuites := strings.Split(*suites, ",")
	for _, s := range wantSuites {
		if s != suiteThroughput && s != suiteLatency {
			fatalf("-suite: unknown suite %q", s)
		}
	}
	selected := func(v string) []*Scenario {
		var sel []*Scenario
		for _, s := range scenarios(v) {
			if slices.Contains(wantSuites, s.Suite) && (re == nil || re.MatchString(s.Name)) {
				sel = append(sel, s)
			}
		}
		return sel
	}

	if *list {
		for _, s := range selected("3.x") {
			fmt.Printf("%-40s %d cases  %s\n", s.Name, s.cases(), s.Desc)
		}
		return
	}

	if len(configs) > 0 && !*compose {
		fatalf("-config needs -compose: only the compose service can be reconfigured")
	}
	if len(configs) == 0 {
		configs = configFlags{{label: *label}}
	}
	labels := map[string]bool{}
	for _, cfg := range configs {
		if labels[cfg.label] {
			fatalf("-config: duplicate label %q", cfg.label)
		}
		labels[cfg.label] = true
	}

	kind := targetKind(*target, *socket, *compose)
	if *compose && kind != targetCompose {
		fatalf("-compose: -url must point at this machine (the compose file publishes 127.0.0.1:6173)")
	}
	if *compose && !*noBuild {
		step("building the image")
		if err := docker(nil, "compose", "build", "-q"); err != nil {
			fatalf("docker compose build: %v", err)
		}
	}

	c := newClient(*target, *socket, *apiKey)
	results := &Results{Meta: meta(*target, *socket, kind, *note, *scale, *filter, wantSuites)}
	for _, cfg := range configs {
		run := Run{Label: cfg.label, Env: cfg.env}
		if *compose {
			startCompose(c, cfg)
			run.ExecLimit = containerEnv("CONCURRENT_EXEC_LIMIT", "16")
		}
		if _, err := c.health(); err != nil {
			fatalf("executor not reachable: %v", err)
		}
		waitForkServers(c, 3*time.Minute)
		h, err := c.health()
		if err != nil {
			fatalf("executor not reachable: %v", err)
		}
		run.ForkServers, run.ForkServerHealth, run.InputFileMode = h.forkServerState(), h.ForkServers, h.InputFileMode
		if run.ForkServers == "partial" {
			warnf("some fork servers aren't running: %v", h.ForkServers)
		}
		run.HealthRTT = c.healthRTT(20)
		v := *version
		if v == "" {
			if v, err = c.defaultVersion(); err != nil {
				fatalf("%v", err)
			}
		}
		results.Meta.Version = v
		step(fmt.Sprintf("run %s (Python %s, fork servers %s, /health round trip %.2f ms)", run.Label, v,
			run.ForkServers, run.HealthRTT*1000))
		for _, s := range selected(v) {
			fmt.Fprintf(os.Stderr, "  %-40s ", s.Name)
			var r *Result
			if s.Suite == suiteThroughput {
				r = c.runThroughput(s, *scale)
			} else {
				r = c.runLatency(s, *scale)
			}
			fmt.Fprintln(os.Stderr, oneLine(r))
			if r.BadCases > 0 || r.FailedReqs > 0 {
				warnf("%s: %d bad cases, %d failed requests; first: %s", s.Name, r.BadCases, r.FailedReqs,
					r.FirstProblem)
			}
			run.Results = append(run.Results, r)
		}
		results.Runs = append(results.Runs, run)
	}

	if *out != "" {
		raw, _ := json.MarshalIndent(results, "", "  ")
		if err := os.WriteFile(*out, append(raw, '\n'), 0o644); err != nil {
			fatalf("%v", err)
		}
		step("results written to " + *out)
	}
	output(results, *compare, *markdown)
}

func output(res *Results, compare string, markdown bool) {
	printTables(res)
	if markdown {
		printMarkdown(res)
	}
	if compare != "" {
		base, err := load(compare)
		if err != nil {
			fatalf("%v", err)
		}
		printComparison(base, res)
	}
}

func load(path string) (*Results, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var res Results
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &res, nil
}

// targetKind classifies the executor: compose, local (this machine) or
// remote.
func targetKind(target, socket string, compose bool) string {
	local := socket != ""
	if !local {
		u, err := url.Parse(target)
		if err != nil || u.Host == "" {
			fatalf("-url: want http(s)://host[:port], got %q", target)
		}
		host := u.Hostname()
		ip := net.ParseIP(host)
		local = host == "localhost" || (ip != nil && ip.IsLoopback())
	}
	switch {
	case compose && local:
		return targetCompose
	case local:
		return targetLocal
	default:
		return targetRemote
	}
}

// startCompose (re)creates the compose service with cfg's variables and waits
// until it answers.
func startCompose(c *client, cfg config) {
	msg := "starting the container for run " + cfg.label
	if len(cfg.env) > 0 {
		msg += " (" + strings.Join(cfg.env, " ") + ")"
	}
	step(msg)
	if err := docker(cfg.env, "compose", "up", "-d", "--force-recreate"); err != nil {
		fatalf("docker compose up: %v", err)
	}
	deadline := time.Now().Add(time.Minute)
	for {
		if _, err := c.health(); err == nil {
			break
		}
		if time.Now().After(deadline) {
			fatalf("the container didn't answer /health within a minute (see docker compose logs)")
		}
		time.Sleep(500 * time.Millisecond)
	}
	waitForkServers(c, 3*time.Minute)
	time.Sleep(2 * time.Second) // let startup work settle
}

// waitForkServers waits while any fork server is starting or restarting.
func waitForkServers(c *client, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		h, err := c.health()
		if err == nil && h.forkServerState() != "starting" {
			return
		}
		if time.Now().After(deadline) {
			warnf("fork servers still not ready after %v; running anyway", timeout)
			return
		}
		time.Sleep(time.Second)
	}
}

func docker(env []string, args ...string) error {
	cmd := exec.Command("docker", args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	return cmd.Run()
}

func containerEnv(name, def string) string {
	out, err := exec.Command("docker", "compose", "exec", "-T", "executor", "printenv", name).Output()
	if v := strings.TrimSpace(string(out)); err == nil && v != "" {
		return v
	}
	return def
}

func meta(target, socket, kind, note string, scale float64, filter string, suites []string) Meta {
	m := Meta{
		Time: time.Now().UTC().Truncate(time.Second), Target: target, TargetKind: kind, Note: note,
		Scale: scale, Filter: filter, Suites: suites, Client: thisMachine(), GoVersion: runtime.Version(),
	}
	if socket != "" {
		m.Target = "unix:" + socket
	}
	if kind == targetCompose {
		for _, kv := range os.Environ() {
			if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "EXECUTOR_") && !strings.Contains(k, "KEY") {
				m.ComposeEnv = append(m.ComposeEnv, kv)
			}
		}
		slices.Sort(m.ComposeEnv)
	}
	if kind == targetRemote {
		return m
	}
	server := m.Client
	m.Server = &server
	if out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output(); err == nil {
		m.GitCommit = strings.TrimSpace(string(out))
	}
	if out, err := exec.Command("git", "status", "--porcelain", "--", "src", "helpers", "docker",
		"Dockerfile", "docker-compose.yml", "go.mod", "go.sum", ":(exclude)*.md").Output(); err == nil {
		m.GitDirty = len(strings.TrimSpace(string(out))) > 0
	}
	return m
}

func thisMachine() Machine {
	m := Machine{CPUs: runtime.NumCPU()}
	if raw, err := os.ReadFile("/proc/cpuinfo"); err == nil {
		for line := range strings.SplitSeq(string(raw), "\n") {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(k) == "model name" {
				m.CPU = strings.TrimSpace(v)
				break
			}
		}
	}
	if raw, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		m.Kernel = strings.TrimSpace(string(raw))
	}
	return m
}

func step(msg string) { fmt.Fprintf(os.Stderr, "== %s\n", msg) }

func fatalf(format string, args ...any) {
	warnf(format, args...)
	os.Exit(1)
}
