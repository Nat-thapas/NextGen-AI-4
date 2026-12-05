package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"
)

// client talks to one executor.
type client struct {
	base   string // "http://host:port", or "http://unix" for a Unix socket
	apiKey string
	http   *http.Client
}

func newClient(url, socket, apiKey string) *client {
	tr := &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 256, IdleConnTimeout: time.Minute}
	if socket != "" {
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}
		url = "http://unix"
	}
	return &client{base: url, apiKey: apiKey, http: &http.Client{Transport: tr, Timeout: 5 * time.Minute}}
}

func (c *client) do(method, path string, body []byte) (int, []byte, error) {
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

type health struct {
	Status        string                       `json:"status"`
	InputFileMode string                       `json:"input_file_mode"`
	ForkServers   map[string]map[string]string `json:"fork_servers"`
}

func (c *client) health() (*health, error) {
	code, raw, err := c.do("GET", "/health", nil)
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("GET /health: %d %s", code, raw)
	}
	var h health
	return &h, json.Unmarshal(raw, &h)
}

// forkServerState sums up /health's fork servers: "off" (none), "on" (all
// ready), "starting" (some still starting or restarting) or "partial" (some
// disabled).
func (h *health) forkServerState() string {
	if len(h.ForkServers) == 0 {
		return "off"
	}
	state := "on"
	for _, kinds := range h.ForkServers {
		for _, s := range kinds {
			switch s {
			case "ready":
			case "starting", "restarting":
				return "starting"
			default:
				state = "partial"
			}
		}
	}
	return state
}

// healthRTT returns the median round trip of n GET /health requests, in
// seconds.
func (c *client) healthRTT(n int) float64 {
	var rtts []float64
	for range n {
		t0 := time.Now()
		if _, err := c.health(); err == nil {
			rtts = append(rtts, time.Since(t0).Seconds())
		}
	}
	slices.Sort(rtts)
	return quantile(rtts, 0.5)
}

// defaultVersion returns the first Python version GET /languages lists.
func (c *client) defaultVersion() (string, error) {
	code, raw, err := c.do("GET", "/languages/python", nil)
	if err != nil {
		return "", err
	}
	if code != 200 {
		return "", fmt.Errorf("GET /languages/python: %d %s", code, raw)
	}
	var lang struct {
		Versions []string `json:"versions"`
	}
	if err := json.Unmarshal(raw, &lang); err != nil {
		return "", err
	}
	if len(lang.Versions) == 0 {
		return "", fmt.Errorf("GET /languages/python lists no versions")
	}
	return lang.Versions[0], nil
}

type caseResult struct {
	Output string  `json:"output"`
	Status string  `json:"status"`
	Time   float64 `json:"time"`
	Memory int64   `json:"memory"`
}

// sample is one completed request.
type sample struct {
	latency float64 // seconds
	cpu     []float64
	mem     []float64
	bad     int    // cases that weren't OK or printed the wrong output
	badDesc string // the first one
}

// send sends the scenario's request once and checks the response. A non-nil
// error means the request failed as a whole.
func (c *client) send(s *Scenario, body []byte) (*sample, error) {
	t0 := time.Now()
	code, raw, err := c.do("POST", "/python/execute", body)
	lat := time.Since(t0).Seconds()
	if err != nil {
		return nil, err
	}
	if code != 200 {
		return nil, fmt.Errorf("HTTP %d: %s", code, truncate(string(raw), 300))
	}
	var r struct {
		StdioSets [][]caseResult `json:"stdio_sets"`
		UnitSets  [][]caseResult `json:"unit_sets"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("decoding the response: %w", err)
	}
	sets := append(r.StdioSets, r.UnitSets...)
	if len(sets) != len(s.expected) {
		return nil, fmt.Errorf("got %d sets, want %d", len(sets), len(s.expected))
	}
	smp := &sample{latency: lat}
	for i, set := range sets {
		if len(set) != len(s.expected[i]) {
			return nil, fmt.Errorf("set %d: got %d cases, want %d", i, len(set), len(s.expected[i]))
		}
		for j, cr := range set {
			smp.cpu = append(smp.cpu, cr.Time)
			smp.mem = append(smp.mem, float64(cr.Memory))
			want := s.expected[i][j]
			if cr.Status != "OK" || (want != nil && cr.Output != *want) {
				smp.bad++
				if smp.badDesc == "" {
					smp.badDesc = fmt.Sprintf("set %d case %d: status %s, output %q", i, j, cr.Status,
						truncate(cr.Output, 300))
				}
			}
		}
	}
	return smp, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// Result is a scenario's measurements.
type Result struct {
	Name     string `json:"name"`
	Suite    string `json:"suite"`
	Workload string `json:"workload"`
	Level    string `json:"level"`
	Desc     string `json:"desc"`
	Cases    int    `json:"cases_per_request"`
	Clients  int    `json:"clients"`

	Requests      int     `json:"requests"`        // measured requests
	Seconds       float64 `json:"seconds"`         // measurement window (throughput)
	ReqPerSec     float64 `json:"req_per_sec"`     // throughput only
	CasesPerSec   float64 `json:"cases_per_sec"`   // throughput only
	LatencyMin    float64 `json:"latency_min"`     // seconds
	LatencyP50    float64 `json:"latency_p50"`     // seconds
	LatencyP90    float64 `json:"latency_p90"`     // seconds
	LatencyMax    float64 `json:"latency_max"`     // seconds
	CaseCPUMean   float64 `json:"case_cpu_mean"`   // seconds
	CaseCPUP50    float64 `json:"case_cpu_p50"`    // seconds
	CaseMemMean   float64 `json:"case_mem_mean"`   // bytes
	BadCases      int     `json:"bad_cases"`       // not OK, or wrong output
	FailedReqs    int     `json:"failed_requests"` // transport errors, non-200, malformed responses
	FirstProblem  string  `json:"first_problem,omitempty"`
	SkippedReason string  `json:"skipped,omitempty"`
}

func newResult(s *Scenario) *Result {
	return &Result{
		Name: s.Name, Suite: s.Suite, Workload: s.Workload, Level: s.Level, Desc: s.Desc,
		Cases: s.cases(), Clients: max(s.Clients, 1),
	}
}

func (r *Result) summarize(samples []*sample) {
	r.Requests = len(samples)
	var lat, cpu []float64
	var mem float64
	for _, smp := range samples {
		lat = append(lat, smp.latency)
		cpu = append(cpu, smp.cpu...)
		for _, m := range smp.mem {
			mem += m
		}
		r.BadCases += smp.bad
		if r.FirstProblem == "" && smp.badDesc != "" {
			r.FirstProblem = smp.badDesc
		}
	}
	slices.Sort(lat)
	slices.Sort(cpu)
	r.LatencyMin, r.LatencyP50, r.LatencyP90, r.LatencyMax =
		quantile(lat, 0), quantile(lat, 0.5), quantile(lat, 0.9), quantile(lat, 1)
	if len(cpu) > 0 {
		var sum float64
		for _, x := range cpu {
			sum += x
		}
		r.CaseCPUMean = sum / float64(len(cpu))
		r.CaseCPUP50 = quantile(cpu, 0.5)
		r.CaseMemMean = mem / float64(len(cpu))
	}
}

func (r *Result) problem(err error) {
	r.FailedReqs++
	if r.FirstProblem == "" {
		r.FirstProblem = err.Error()
	}
}

// quantile of sorted xs (nearest rank).
func quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	i := int(q*float64(len(xs)-1) + 0.5)
	return xs[min(i, len(xs)-1)]
}

// runThroughput keeps s.Clients requests in flight (closed loop).
//
// The warmup lasts s.Warmup and until every client has completed a request,
// so the clients are out of step with each other and the executor is in a
// steady state. The measurement window then lasts s.Duration, extended until
// at least 2 × s.Clients requests completed in it (at most 5 × s.Duration),
// so slow scenarios still get enough samples. Only requests that complete
// inside the window count. Requests still running at its end are waited for,
// so they don't overlap the next scenario, but not counted.
func (c *client) runThroughput(s *Scenario, scale float64) *Result {
	res := newResult(s)
	body, _ := json.Marshal(s.body)
	warmup := time.Duration(float64(s.Warmup) * scale)
	window := time.Duration(float64(s.Duration) * scale)
	minRequests := 2 * s.Clients
	start := time.Now()

	var mu sync.Mutex
	var samples []*sample
	warmedUp := 0          // clients that completed a request
	var from, to time.Time // the window, once the warmup is over
	stopped := false
	var wg sync.WaitGroup
	for range s.Clients {
		wg.Go(func() {
			first := true
			for {
				smp, err := c.send(s, body)
				now := time.Now()
				mu.Lock()
				if err != nil {
					res.problem(err)
				}
				if from.IsZero() {
					if first {
						warmedUp++
					}
					if warmedUp == s.Clients && now.Sub(start) >= warmup {
						from, to = now, now.Add(window)
					}
				} else if err == nil && !stopped {
					samples = append(samples, smp)
				}
				first = false
				if !from.IsZero() && !stopped && now.After(to) &&
					(len(samples) >= minRequests || now.Sub(from) >= 5*window) {
					stopped, to = true, now
					if len(samples) > 0 && samples[len(samples)-1] == smp {
						samples = samples[:len(samples)-1] // completed after the end
					}
				}
				done := stopped
				mu.Unlock()
				if done {
					return
				}
				if err != nil {
					time.Sleep(100 * time.Millisecond) // don't spin on a dead server
				}
			}
		})
	}
	wg.Wait()
	res.summarize(samples)
	res.Seconds = to.Sub(from).Seconds()
	if res.Seconds > 0 {
		res.ReqPerSec = float64(res.Requests) / res.Seconds
	}
	res.CasesPerSec = res.ReqPerSec * float64(res.Cases)
	return res
}

// runLatency sends one warmup request, then s.Reps requests one at a time.
func (c *client) runLatency(s *Scenario, scale float64) *Result {
	res := newResult(s)
	body, _ := json.Marshal(s.body)
	if _, err := c.send(s, body); err != nil {
		res.problem(fmt.Errorf("warmup: %w", err))
	}
	reps := max(1, int(float64(s.Reps)*scale+0.5))
	var samples []*sample
	for range reps {
		smp, err := c.send(s, body)
		if err != nil {
			res.problem(err)
			continue
		}
		samples = append(samples, smp)
	}
	res.summarize(samples)
	return res
}

func warnf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "bench: "+format+"\n", args...)
}
