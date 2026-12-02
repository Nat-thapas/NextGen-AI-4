// Package tests contains black-box integration tests for the executor.
//
// The tests build the service binary, start it on a random TCP port and send
// real HTTP requests, so they need a working isolate installation and the
// Python interpreter configured in the repository's .env file (or in the
// environment). If isolate is not runnable the whole suite is skipped.
//
// Run with:
//
//	go test ./tests/ -v
//
// Note: the tests use the same isolate box IDs (0 … CONCURRENT_EXEC_LIMIT-1)
// as a locally running executor, so don't run both at the same time.
package tests

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/joho/godotenv"
)

var (
	repoRoot      string
	binaryPath    string
	pythonVersion string
	defaultServer *server
	lowAvailable  bool
)

type server struct {
	url string
	cmd *exec.Cmd
	log *bytes.Buffer
}

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	_, thisFile, _, _ := runtime.Caller(0)
	repoRoot = filepath.Dir(filepath.Dir(thisFile))

	dotenv, _ := godotenv.Read(filepath.Join(repoRoot, ".env"))
	lookup := func(key, df string) string {
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
		if v, ok := dotenv[key]; ok {
			return v
		}
		return df
	}

	isolatePath := lookup("ISOLATE_PATH", "/usr/local/bin/isolate")
	if err := exec.Command(isolatePath, "--version").Run(); err != nil {
		fmt.Printf("skipping integration tests: isolate at %q is not runnable: %v\n", isolatePath, err)
		return 0
	}
	pythonVersion = strings.Split(lookup("PYTHON_AVAILABLE_VERSIONS", "3.12"), ",")[0]

	tmp, err := os.MkdirTemp("", "executor-it-")
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer os.RemoveAll(tmp)

	binaryPath = filepath.Join(tmp, "executor")
	build := exec.Command("go", "build", "-o", binaryPath, "./src")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Printf("failed to build executor: %v\n%s", err, out)
		return 1
	}

	defaultServer, err = startServer(map[string]string{})
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer defaultServer.stop()

	// Low-isolation unit sets need pytest-json-report visible inside the sandbox.
	res := mustExecute(nil, defaultServer, map[string]any{
		"version":    pythonVersion,
		"submission": "import pytest_jsonreport",
		"stdio_sets": []any{map[string]any{"isolation_level": "high", "cases": []any{map[string]any{}}}},
	})
	lowAvailable = res.Outputs[0][0].Status == "OK"
	if !lowAvailable {
		fmt.Println("note: pytest-json-report is not importable inside the sandbox; low-isolation unit tests will be skipped")
	}

	return m.Run()
}

func startServer(overrides map[string]string) (*server, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	tempPath, err := os.MkdirTemp("", "executor-it-temp-")
	if err != nil {
		return nil, err
	}

	env := map[string]string{
		"SOCKET_PATH": "",
		"HOST":        "127.0.0.1",
		"PORT":        fmt.Sprint(port),
		"TEMP_PATH":   tempPath,
		"LOG_LEVEL":   "INFO",
	}
	for k, v := range overrides {
		env[k] = v
	}

	cmd := exec.Command(binaryPath)
	cmd.Dir = repoRoot // the service loads .env and helper scripts relative to its working directory
	cmd.Env = os.Environ()
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	logBuf := &bytes.Buffer{}
	cmd.Stdout = logBuf
	cmd.Stderr = logBuf
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	s := &server{url: fmt.Sprintf("http://127.0.0.1:%d", port), cmd: cmd, log: logBuf}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			conn.Close()
			return s, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.stop()
	return nil, fmt.Errorf("server did not start; log:\n%s", logBuf.String())
}

func (s *server) stop() {
	if s.cmd.ProcessState != nil {
		return // already exited
	}
	_ = s.cmd.Process.Signal(os.Interrupt)
	done := make(chan struct{})
	go func() { _ = s.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		_ = s.cmd.Process.Kill()
		<-done
	}
}

// ---------------------------------------------------------------------------
// Request / response helpers

type caseResult struct {
	Output     string  `json:"output"`
	Passed     *bool   `json:"passed"`
	Status     string  `json:"status"`
	ExitCode   int     `json:"exit_code"`
	ExitSignal int     `json:"exit_signal"`
	Time       float64 `json:"time"`
	Memory     int     `json:"memory"`
}

type response struct {
	Outputs [][]caseResult `json:"outputs"`
	Tests   [][]caseResult `json:"tests"`
}

func post(t testing.TB, s *server, path string, body any) (int, []byte) {
	var reader io.Reader
	switch b := body.(type) {
	case string:
		reader = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			fatalf(t, "marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	resp, err := http.Post(s.url+path, "application/json", reader)
	if err != nil {
		fatalf(t, "POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func mustExecute(t testing.TB, s *server, body any) response {
	status, raw := post(t, s, "/python/execute", body)
	if status != http.StatusOK {
		fatalf(t, "expected 200, got %d: %s", status, raw)
	}
	res := response{}
	if err := json.Unmarshal(raw, &res); err != nil {
		fatalf(t, "decode response: %v: %s", err, raw)
	}
	return res
}

func fatalf(t testing.TB, format string, args ...any) {
	if t == nil {
		panic(fmt.Sprintf(format, args...))
	}
	t.Helper()
	t.Fatalf(format, args...)
}

func stdioRequest(submission, level string, setLimit map[string]any, cases ...map[string]any) map[string]any {
	set := map[string]any{"isolation_level": level, "cases": cases}
	if setLimit != nil {
		set["limit"] = setLimit
	}
	return map[string]any{"version": pythonVersion, "submission": submission, "stdio_sets": []any{set}}
}

func unitRequest(submission, level string, setLimit map[string]any, cases ...map[string]any) map[string]any {
	set := map[string]any{"isolation_level": level, "cases": cases}
	if setLimit != nil {
		set["limit"] = setLimit
	}
	return map[string]any{"version": pythonVersion, "submission": submission, "unit_sets": []any{set}}
}

func input(s string) map[string]any { return map[string]any{"input": s} }

func script(s string) map[string]any { return map[string]any{"script": s} }

func withLimit(c map[string]any, limit map[string]any) map[string]any {
	c["limit"] = limit
	return c
}

func expectStatus(t *testing.T, got caseResult, want string) {
	t.Helper()
	if got.Status != want {
		t.Errorf("status = %q, want %q (exit_code=%d exit_signal=%d time=%.3f memory=%d)\noutput:\n%s",
			got.Status, want, got.ExitCode, got.ExitSignal, got.Time, got.Memory, got.Output)
	}
}

func expectPassed(t *testing.T, got caseResult, want bool) {
	t.Helper()
	if got.Passed == nil || *got.Passed != want {
		t.Errorf("passed = %v, want %v (status=%s)\noutput:\n%s", got.Passed, want, got.Status, got.Output)
	}
}

// ---------------------------------------------------------------------------
// Tests

func TestHealth(t *testing.T) {
	resp, err := http.Get(defaultServer.url + "/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health = %d", resp.StatusCode)
	}
}

func TestValidation(t *testing.T) {
	manySets := make([]any, 17)
	for i := range manySets {
		manySets[i] = map[string]any{"cases": []any{}}
	}
	manyCases := make([]any, 1025)
	for i := range manyCases {
		manyCases[i] = map[string]any{}
	}

	tests := []struct {
		name string
		body any
		want int
	}{
		{"malformed JSON", `{`, http.StatusBadRequest},
		{"not an object", `[]`, http.StatusBadRequest},
		{"unsupported version", map[string]any{"version": "1.0", "submission": "x"}, http.StatusUnprocessableEntity},
		{"missing submission", map[string]any{"version": pythonVersion}, http.StatusUnprocessableEntity},
		{"invalid isolation level", stdioRequest("x", "low", nil, input("")), http.StatusUnprocessableEntity},
		{"limit above maximum", stdioRequest("x", "high", nil, withLimit(input(""), map[string]any{"processes": 5})), http.StatusUnprocessableEntity},
		{"empty unit script", unitRequest("x", "high", nil, script("  \n")), http.StatusUnprocessableEntity},
		{"too many sets", map[string]any{"version": pythonVersion, "submission": "x", "stdio_sets": manySets[:9], "unit_sets": manySets[9:]}, http.StatusUnprocessableEntity},
		{"16 sets is fine", map[string]any{"version": pythonVersion, "submission": "x", "stdio_sets": manySets[:8], "unit_sets": manySets[9:]}, http.StatusOK},
		{"too many cases", map[string]any{"version": pythonVersion, "submission": "x", "stdio_sets": []any{map[string]any{"cases": manyCases}}}, http.StatusUnprocessableEntity},
		{"empty request", map[string]any{"version": pythonVersion, "submission": "x"}, http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := post(t, defaultServer, "/python/execute", tc.body)
			if status != tc.want {
				t.Errorf("status = %d, want %d: %s", status, tc.want, raw)
			}
		})
	}
}

func TestStdio(t *testing.T) {
	for _, level := range []string{"medium", "high"} {
		t.Run(level, func(t *testing.T) {
			t.Parallel()
			tests := []struct {
				name       string
				submission string
				c          map[string]any
				status     string
				check      func(t *testing.T, r caseResult)
			}{
				{
					name: "ok", submission: "a, b = map(int, input().split())\nprint(a + b)",
					c: input("40 2\n"), status: "OK",
					check: func(t *testing.T, r caseResult) {
						if r.Output != "42\n" || r.ExitCode != 0 || r.Memory <= 0 {
							t.Errorf("unexpected result: %+v", r)
						}
					},
				},
				{
					name: "runtime error", submission: "def f():\n    raise ValueError('boom')\nf()",
					c: input(""), status: "RE",
					check: func(t *testing.T, r caseResult) {
						if !strings.Contains(r.Output, "ValueError: boom") || r.ExitCode != 1 {
							t.Errorf("unexpected result: %+v", r)
						}
						if strings.Contains(r.Output, "runner.py") {
							t.Errorf("traceback leaks runner frames:\n%s", r.Output)
						}
					},
				},
				{
					name: "syntax error", submission: "print(",
					c: input(""), status: "RE",
					check: func(t *testing.T, r caseResult) {
						if !strings.Contains(r.Output, "SyntaxError") {
							t.Errorf("unexpected output:\n%s", r.Output)
						}
					},
				},
				{
					name: "exit code", submission: "import sys\nsys.exit(3)",
					c: input(""), status: "RE",
					check: func(t *testing.T, r caseResult) {
						if r.ExitCode != 3 {
							t.Errorf("exit_code = %d, want 3", r.ExitCode)
						}
					},
				},
				{
					name: "time limit", submission: "while True:\n    pass",
					c: withLimit(input(""), map[string]any{"time": map[string]any{"real": 0.5}}), status: "TLE",
				},
				{
					name: "memory limit", submission: "a = []\nwhile True:\n    a.append(bytearray(1024 * 1024))",
					c: withLimit(input(""), map[string]any{"memory": 64 * 1024 * 1024}), status: "MLE",
				},
				{
					name: "output limit", submission: "for _ in range(1_000_000):\n    print('x' * 100)",
					c: withLimit(input(""), map[string]any{"output_size": 1024 * 1024}), status: "OLE",
				},
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					res := mustExecute(t, defaultServer, stdioRequest(tc.submission, level, nil, tc.c))
					expectStatus(t, res.Outputs[0][0], tc.status)
					if tc.check != nil {
						tc.check(t, res.Outputs[0][0])
					}
				})
			}
		})
	}
}

func TestStdioCaseOrder(t *testing.T) {
	cases := make([]map[string]any, 150) // more than one medium batch (64)
	for i := range cases {
		cases[i] = input(fmt.Sprintf("%d\n", i))
	}
	for _, level := range []string{"medium", "high"} {
		t.Run(level, func(t *testing.T) {
			res := mustExecute(t, defaultServer, stdioRequest("print(int(input()) * 2)", level,
				map[string]any{"time": map[string]any{"real": 15}}, cases...))
			for i, r := range res.Outputs[0] {
				if r.Status != "OK" || r.Output != fmt.Sprintf("%d\n", i*2) {
					t.Fatalf("case %d: %+v", i, r)
				}
			}
		})
	}
}

// When the whole medium batch is killed for exceeding the set-level limit,
// unfinished cases should report the limit that was hit, not IE.
func TestStdioMediumBatchLimit(t *testing.T) {
	caseLimit := map[string]any{"time": map[string]any{"real": 10}}
	res := mustExecute(t, defaultServer, stdioRequest("while True:\n    pass", "medium",
		map[string]any{"time": map[string]any{"real": 1, "wall": 3}},
		withLimit(input(""), caseLimit), withLimit(input(""), caseLimit)))
	for i, r := range res.Outputs[0] {
		t.Run(fmt.Sprint(i), func(t *testing.T) { expectStatus(t, r, "TLE") })
	}
}

func TestUnit(t *testing.T) {
	submission := "def add(a, b):\n    return a + b\n"
	for _, level := range []string{"low", "medium", "high"} {
		t.Run(level, func(t *testing.T) {
			if level == "low" && !lowAvailable {
				t.Skip("pytest-json-report not available inside the sandbox")
			}
			t.Parallel()

			t.Run("pass and fail", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest(submission, level, nil,
					script("assert submission.add(1, 2) == 3"),
					script("assert submission.add(1, 2) == 4"),
				))
				expectStatus(t, res.Tests[0][0], "OK")
				expectPassed(t, res.Tests[0][0], true)
				expectStatus(t, res.Tests[0][1], "RE")
				expectPassed(t, res.Tests[0][1], false)
				if !strings.Contains(res.Tests[0][1].Output, "assert 3 == 4") {
					t.Errorf("expected assertion introspection in output:\n%s", res.Tests[0][1].Output)
				}
			})

			t.Run("syntax error in one script", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest(submission, level, nil,
					script("assert submission.add(1, 1) == 2"),
					script("assert (("),
					script("assert submission.add(2, 2) == 4"),
				))
				expectStatus(t, res.Tests[0][0], "OK")
				expectStatus(t, res.Tests[0][1], "RE")
				expectPassed(t, res.Tests[0][1], false)
				if !strings.Contains(res.Tests[0][1].Output, "SyntaxError") {
					t.Errorf("expected SyntaxError in output:\n%s", res.Tests[0][1].Output)
				}
				expectStatus(t, res.Tests[0][2], "OK")
			})

			t.Run("multi-line string literal preserved", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest(submission, level, nil,
					script("s = \"\"\"a\nb\"\"\"\nassert s == 'a\\nb', repr(s)"),
				))
				expectStatus(t, res.Tests[0][0], "OK")
			})

			t.Run("script can use locals, loops and helpers", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest(submission, level, nil,
					script("def check(x):\n    return submission.add(x, x) == 2 * x\n\nfor i in range(5):\n    assert check(i)"),
				))
				expectStatus(t, res.Tests[0][0], "OK")
			})

			t.Run("submission syntax error", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest("def add(a, b)\n    return a + b", level, nil,
					script("assert submission.add(1, 2) == 3"),
					script("assert True"),
				))
				for i, r := range res.Tests[0] {
					expectStatus(t, r, "RE")
					expectPassed(t, r, false)
					if i == 0 && !strings.Contains(r.Output, "SyntaxError") {
						t.Errorf("expected SyntaxError in output:\n%s", r.Output)
					}
				}
			})

			t.Run("time limit", func(t *testing.T) {
				fast := script("assert True")
				slow := script("while True:\n    pass")
				var setLimit map[string]any
				if level == "low" {
					setLimit = map[string]any{"time": map[string]any{"real": 1}}
				} else {
					slow = withLimit(slow, map[string]any{"time": map[string]any{"real": 0.5}})
				}
				res := mustExecute(t, defaultServer, unitRequest(submission, level, setLimit, fast, slow))
				expectStatus(t, res.Tests[0][1], "TLE")
				if level != "low" { // low runs everything in one process, so the whole set is TLE
					expectStatus(t, res.Tests[0][0], "OK")
				}
			})
		})
	}
}

func TestUnitCaseOrder(t *testing.T) {
	cases := make([]map[string]any, 100)
	for i := range cases {
		// Even cases pass, odd cases fail.
		cases[i] = script(fmt.Sprintf("assert %d %% 2 == 0", i))
	}
	for _, level := range []string{"low", "medium"} {
		t.Run(level, func(t *testing.T) {
			if level == "low" && !lowAvailable {
				t.Skip("pytest-json-report not available inside the sandbox")
			}
			res := mustExecute(t, defaultServer, unitRequest("", level,
				map[string]any{"time": map[string]any{"real": 15}}, cases...))
			for i, r := range res.Tests[0] {
				if r.Passed == nil || *r.Passed != (i%2 == 0) {
					t.Fatalf("case %d: %+v", i, r)
				}
			}
		})
	}
}

// With a single box and a short wait timeout, a request that can't get a box
// in time is rejected with 503.
func TestBoxWaitTimeout(t *testing.T) {
	s, err := startServer(map[string]string{
		"CONCURRENT_EXEC_LIMIT":    "1",
		"ISOLATE_BOX_WAIT_TIMEOUT": "1s",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()

	sleeper := withLimit(input(""), map[string]any{"time": map[string]any{"real": 1, "wall": 4}})
	body := stdioRequest("import time\ntime.sleep(3)", "high", nil, sleeper, sleeper)

	start := time.Now()
	status, raw := post(t, s, "/python/execute", body)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503: %s", status, raw)
	}
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Errorf("503 took %v; running sandboxes should be cancelled", elapsed)
	}

	// The box must be usable again afterwards.
	var wg sync.WaitGroup
	wg.Go(func() {
		res := mustExecute(t, s, stdioRequest("print('ok')", "high", nil, input("")))
		expectStatus(t, res.Outputs[0][0], "OK")
	})
	wg.Wait()
}

// On SIGINT/SIGTERM the server finishes in-flight requests, and aborts them
// with 503 if they take longer than SHUTDOWN_TIMEOUT.
func TestGracefulShutdown(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timeout  string
		sleep    float64
		want     int
		maxAfter time.Duration // max time from signal to response
	}{
		{name: "finishes in-flight request", timeout: "10s", sleep: 2, want: http.StatusOK, maxAfter: 8 * time.Second},
		{name: "aborts after timeout", timeout: "1s", sleep: 30, want: http.StatusServiceUnavailable, maxAfter: 8 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := startServer(map[string]string{"SHUTDOWN_TIMEOUT": tc.timeout})
			if err != nil {
				t.Fatal(err)
			}
			defer s.stop()

			body := stdioRequest(fmt.Sprintf("import time\ntime.sleep(%g)\nprint('done')", tc.sleep), "high", nil,
				withLimit(input(""), map[string]any{"time": map[string]any{"real": 1, "wall": 40}}))

			type reply struct {
				status int
				raw    []byte
				at     time.Time
			}
			replies := make(chan reply, 1)
			go func() {
				status, raw := post(t, s, "/python/execute", body)
				replies <- reply{status, raw, time.Now()}
			}()

			time.Sleep(700 * time.Millisecond) // let the request start running
			signalled := time.Now()
			if err := s.cmd.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}

			select {
			case r := <-replies:
				if r.status != tc.want {
					t.Errorf("status = %d, want %d: %s", r.status, tc.want, r.raw)
				}
				if after := r.at.Sub(signalled); after > tc.maxAfter {
					t.Errorf("response came %v after the signal", after)
				}
			case <-time.After(tc.maxAfter + 5*time.Second):
				t.Fatal("no response")
			}

			exited := make(chan error, 1)
			go func() { exited <- s.cmd.Wait() }()
			select {
			case <-exited:
			case <-time.After(10 * time.Second):
				t.Fatalf("server did not exit; log:\n%s", s.log.String())
			}
			if !strings.Contains(s.log.String(), "server stopped") {
				t.Errorf("expected clean shutdown; log:\n%s", s.log.String())
			}
		})
	}
}
