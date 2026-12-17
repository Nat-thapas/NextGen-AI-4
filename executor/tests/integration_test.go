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
// To test an already running executor instead (e.g. the Docker container),
// set EXECUTOR_TEST_URL, PYTHON_AVAILABLE_VERSIONS to its Python version and,
// if it isn't the default (mount), INPUT_FILE_MODE to its input file mode:
//
//	EXECUTOR_TEST_URL=http://127.0.0.1:6173 PYTHON_AVAILABLE_VERSIONS=3.13 go test ./tests/ -v
//
// If that executor requires an API key, set EXECUTOR_TEST_API_KEY. Tests that
// need their own specially configured server are skipped then. Servers the
// tests start themselves require a generated API key, sent by every request
// (see authTransport).
//
// Note: the tests use the same isolate box IDs (0 … CONCURRENT_EXEC_LIMIT-1)
// as a locally running executor, so don't run both at the same time.
package tests

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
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
	inputFileMode string // INPUT_FILE_MODE of the default server
	testAPIKey    string // API key sent with every request (authTransport)
	defaultServer *server
	lowAvailable  bool
)

type server struct {
	url           string
	cmd           *exec.Cmd
	log           *bytes.Buffer
	done          chan struct{} // closed when the process has exited
	tempPath      string        // TEMP_PATH (servers the tests start)
	fileCachePath string        // FILE_CACHE_PATH (servers the tests start)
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

	pythonVersion = strings.Split(lookup("PYTHON_AVAILABLE_VERSIONS", "3.13"), ",")[0]
	inputFileMode = lookup("INPUT_FILE_MODE", "mount")

	http.DefaultTransport = &authTransport{base: http.DefaultTransport}

	if externalURL := os.Getenv("EXECUTOR_TEST_URL"); externalURL != "" {
		testAPIKey = os.Getenv("EXECUTOR_TEST_API_KEY")
		defaultServer = &server{url: strings.TrimSuffix(externalURL, "/")}
		return checkLowAvailable(m)
	}

	isolatePath := lookup("ISOLATE_PATH", "/usr/local/bin/isolate")
	if err := exec.Command(isolatePath, "--version").Run(); err != nil {
		fmt.Printf("skipping integration tests: isolate at %q is not runnable: %v\n", isolatePath, err)
		return 0
	}

	key := make([]byte, 24)
	_, _ = rand.Read(key)
	testAPIKey = hex.EncodeToString(key)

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

	return checkLowAvailable(m)
}

func checkLowAvailable(m *testing.M) int {
	// Low-isolation unit sets need pytest-json-report visible inside the sandbox.
	res := mustExecute(nil, defaultServer, map[string]any{
		"version":    pythonVersion,
		"submission": "import pytest_jsonreport",
		"stdio_sets": []any{map[string]any{"isolation_level": "high", "cases": []any{map[string]any{}}}},
	})
	lowAvailable = res.StdioSets[0][0].Status == "OK"
	if !lowAvailable {
		fmt.Println("note: pytest-json-report is not importable inside the sandbox; low-isolation unit tests will be skipped")
	}

	return m.Run()
}

// isExternal reports whether the tests run against an external server.
func isExternal() bool { return defaultServer.cmd == nil }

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
	fileCachePath, err := os.MkdirTemp("", "executor-it-files-")
	if err != nil {
		return nil, err
	}

	env := map[string]string{
		"SOCKET_PATH":     "",
		"HOST":            "127.0.0.1",
		"PORT":            fmt.Sprint(port),
		"TEMP_PATH":       tempPath,
		"FILE_CACHE_PATH": fileCachePath,
		"LOG_LEVEL":       "INFO",
		// Override whatever .env says, so every test server is configured
		// the same way.
		"AUTH":                       "on",
		"API_KEYS":                   testAPIKey,
		"API_KEYS_FILE":              "",
		"RESPONSE_COMPRESSION":       "off",
		"FILE_URI_ALLOWED_DIRS":      "",
		"FILE_URI_ALLOWED_PREFIXES":  "",
		"FILE_URI_BLOCK_PRIVATE_IPS": "off",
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

	s := &server{url: fmt.Sprintf("http://127.0.0.1:%d", port), cmd: cmd, log: logBuf, done: make(chan struct{}),
		tempPath: env["TEMP_PATH"], fileCachePath: env["FILE_CACHE_PATH"]}
	go func() { _ = cmd.Wait(); close(s.done) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			conn.Close()
			return s, nil
		}
		select {
		case <-s.done:
			return nil, fmt.Errorf("server exited during startup; log:\n%s", logBuf.String())
		case <-time.After(50 * time.Millisecond):
		}
	}
	s.stop()
	return nil, fmt.Errorf("server did not start; log:\n%s", logBuf.String())
}

func (s *server) stop() {
	if s.cmd == nil {
		return
	}
	select {
	case <-s.done:
		return // already exited
	default:
	}
	_ = s.cmd.Process.Signal(os.Interrupt)
	select {
	case <-s.done:
	case <-time.After(15 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.done
	}
}

// authTransport sends testAPIKey with every request that doesn't set its own
// Authorization header.
type authTransport struct{ base http.RoundTripper }

func (a *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if testAPIKey != "" && req.Header.Get("Authorization") == "" {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
	}
	return a.base.RoundTrip(req)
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
	StdioSets [][]caseResult `json:"stdio_sets"`
	UnitSets  [][]caseResult `json:"unit_sets"`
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

// forkServersReady reports whether all of the server's fork servers are
// ready (see GET /health), i.e. whether programs in every level except
// extra_high are forked from them.
func forkServersReady(t testing.TB, s *server) bool {
	resp, err := http.Get(s.url + "/health")
	if err != nil {
		fatalf(t, "GET /health: %v", err)
	}
	defer resp.Body.Close()
	var health struct {
		ForkServers map[string]map[string]string `json:"fork_servers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		fatalf(t, "decode /health: %v", err)
	}
	kinds := health.ForkServers[pythonVersion]
	return len(kinds) > 0 && kinds["base"] == "ready" && kinds["light"] == "ready" && kinds["scientific"] == "ready" && kinds["torch"] == "ready"
}

func pyBool(b bool) string {
	if b {
		return "True"
	}
	return "False"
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
	// Health checks work without an API key.
	req, _ := http.NewRequest(http.MethodGet, defaultServer.url+"/health", nil)
	req.Header.Set("Authorization", "none")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health = %d", resp.StatusCode)
	}
	var health struct {
		Status        string `json:"status"`
		InputFileMode string `json:"input_file_mode"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	if health.Status != "ok" || health.InputFileMode != inputFileMode {
		t.Errorf("health = %+v, want status ok and input_file_mode %q", health, inputFileMode)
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
		// In medium, case limits are applied under the set limit (see TestMediumCaseLimitDefaults).
		{"medium case memory above set", stdioRequest("x", "medium", nil, withLimit(input(""), map[string]any{"memory": 4 << 30})), http.StatusUnprocessableEntity},
		{"medium case output size above set", unitRequest("x", "medium", nil, withLimit(script("pass"), map[string]any{"output_size": 8 << 20})), http.StatusUnprocessableEntity},
		{"medium case open files not below set", stdioRequest("x", "medium", map[string]any{"open_files": 20}, withLimit(input(""), map[string]any{"open_files": 20})), http.StatusUnprocessableEntity},
		{"medium case processes above set", stdioRequest("x", "medium", map[string]any{"processes": 3}, withLimit(input(""), map[string]any{"processes": 4})), http.StatusUnprocessableEntity},
		{"medium set processes below batch", stdioRequest("x", "medium", map[string]any{"processes": 4}, input(""), input(""), input(""), input("")), http.StatusUnprocessableEntity},
		{"medium set open files 1", stdioRequest("x", "medium", map[string]any{"open_files": 1}, input("")), http.StatusUnprocessableEntity},
		{"high case memory above set default", stdioRequest("x", "high", nil, withLimit(input(""), map[string]any{"memory": 4 << 30})), http.StatusOK},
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

// TestUnknownKeys checks that every object in a request rejects keys it doesn't
// know, with the issue on that object's node of the error tree.
func TestUnknownKeys(t *testing.T) {
	file := func(extra map[string]any) map[string]any {
		f := map[string]any{"path": "a.txt", "sha256": strings.Repeat("0", 64)}
		for k, v := range extra {
			f[k] = v
		}
		return f
	}
	stdioSet := func(set map[string]any) map[string]any {
		return map[string]any{"version": pythonVersion, "submission": "x", "stdio_sets": []any{set}}
	}
	unitSet := func(set map[string]any) map[string]any {
		return map[string]any{"version": pythonVersion, "submission": "x", "unit_sets": []any{set}}
	}

	tests := []struct {
		name string
		body any
		path []any // to the node in the error tree
		key  string
	}{
		{"request", map[string]any{"version": pythonVersion, "submission": "x", "stdioSets": []any{}},
			nil, "stdioSets"},
		{"stdio set", stdioSet(map[string]any{"isolationLevel": "high"}),
			[]any{"properties", "stdio_sets", "items", 0}, "isolationLevel"},
		{"stdio case", stdioSet(map[string]any{"cases": []any{map[string]any{"stdin": "1"}}}),
			[]any{"properties", "stdio_sets", "items", 0, "cases", "items", 0}, "stdin"},
		{"unit set", unitSet(map[string]any{"tests": []any{}}),
			[]any{"properties", "unit_sets", "items", 0}, "tests"},
		{"unit case", unitSet(map[string]any{"cases": []any{map[string]any{"script": "pass", "name": "t"}}}),
			[]any{"properties", "unit_sets", "items", 0, "cases", "items", 0}, "name"},
		{"limit", stdioSet(map[string]any{"limit": map[string]any{"mem": 1}}),
			[]any{"properties", "stdio_sets", "items", 0, "limit"}, "mem"},
		{"time limit", stdioSet(map[string]any{"limit": map[string]any{"time": map[string]any{"user": 1}}}),
			[]any{"properties", "stdio_sets", "items", 0, "limit", "time"}, "user"},
		{"file", stdioSet(map[string]any{"files": []any{file(map[string]any{"name": "a.txt"})}}),
			[]any{"properties", "stdio_sets", "items", 0, "files", "items", 0}, "name"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			status, raw := post(t, defaultServer, "/python/execute", tc.body)
			if status != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422: %s", status, raw)
			}
			var node any
			if err := json.Unmarshal(raw, &node); err != nil {
				t.Fatalf("decode: %v: %s", err, raw)
			}
			for _, step := range tc.path {
				switch s := step.(type) {
				case string:
					m, _ := node.(map[string]any)
					node = m[s]
				case int:
					l, _ := node.([]any)
					if s >= len(l) {
						t.Fatalf("no error node at %v: %s", tc.path, raw)
					}
					node = l[s]
				}
			}
			m, _ := node.(map[string]any)
			errs, _ := m["errors"].([]any)
			if len(errs) != 1 || !strings.Contains(fmt.Sprint(errs[0]), tc.key) {
				t.Errorf("errors at %v = %v, want one naming %q: %s", tc.path, errs, tc.key, raw)
			}
		})
	}

	t.Run("known key set to null", func(t *testing.T) {
		mustExecute(t, defaultServer, map[string]any{"version": pythonVersion, "submission": "x", "colored_diagnostics": nil})
	})
}

func TestStdio(t *testing.T) {
	for _, level := range []string{"medium", "high", "extra_high"} {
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
					c: withLimit(input(""), map[string]any{"time": map[string]any{"cpu": 0.5}}), status: "TLE",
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
					expectStatus(t, res.StdioSets[0][0], tc.status)
					if tc.check != nil {
						tc.check(t, res.StdioSets[0][0])
					}
				})
			}
		})
	}
}

// In medium, case limits the request leaves out are capped at what the set
// limit allows (open files: one less, for the batch runner's selector, which
// the runner adds back), instead of failing setrlimit with IE.
func TestMediumCaseLimitDefaults(t *testing.T) {
	limits := "import resource\nprint(resource.getrlimit(resource.RLIMIT_AS)[0] >> 20, resource.getrlimit(resource.RLIMIT_NOFILE)[0])"
	setLimit := map[string]any{"memory": 1 << 30, "open_files": 10, "processes": 3}
	res := mustExecute(t, defaultServer, stdioRequest(limits, "medium", setLimit, input(""), input("")))
	for i, r := range res.StdioSets[0] {
		expectStatus(t, r, "OK")
		if r.Output != "1024 10\n" {
			t.Errorf("case %d: output = %q, want %q", i, r.Output, "1024 10\n")
		}
	}
}

func TestStdioCaseOrder(t *testing.T) {
	cases := make([]map[string]any, 150) // more than one medium batch (64)
	for i := range cases {
		cases[i] = input(fmt.Sprintf("%d\n", i))
	}
	for _, level := range []string{"medium", "high", "extra_high"} {
		t.Run(level, func(t *testing.T) {
			res := mustExecute(t, defaultServer, stdioRequest("print(int(input()) * 2)", level,
				map[string]any{"time": map[string]any{"cpu": 15}}, cases...))
			for i, r := range res.StdioSets[0] {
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
	caseLimit := map[string]any{"time": map[string]any{"cpu": 10}}
	res := mustExecute(t, defaultServer, stdioRequest("while True:\n    pass", "medium",
		map[string]any{"time": map[string]any{"cpu": 1, "wall": 3}},
		withLimit(input(""), caseLimit), withLimit(input(""), caseLimit)))
	for i, r := range res.StdioSets[0] {
		t.Run(fmt.Sprint(i), func(t *testing.T) { expectStatus(t, r, "TLE") })
	}
}

// Batches of more than 16 cases are forked by helper processes in parallel
// groups, when the set's processes limit leaves room for them. Every case
// keeps its own limits and result, also with the smallest processes limit
// allowed (the runner plus one per case), where there's no room for helpers.
func TestMediumForkGroups(t *testing.T) {
	const n = 40
	submission := "import sys\nn = int(input())\nif n == 30:\n    while True:\n        pass\nif n == 35:\n    sys.exit(3)\nprint(n * 2)"
	cases := make([]map[string]any, n)
	tests := make([]map[string]any, n)
	for i := range cases {
		cases[i] = withLimit(input(fmt.Sprintf("%d\n", i)), map[string]any{"time": map[string]any{"cpu": 1}})
		tests[i] = script(fmt.Sprintf("assert %d %% 2 == 0", i))
	}
	for _, processes := range []int{128, n + 1} {
		t.Run(fmt.Sprintf("processes=%d", processes), func(t *testing.T) {
			setLimit := map[string]any{"processes": processes, "time": map[string]any{"cpu": 15}}
			res := mustExecute(t, defaultServer, stdioRequest(submission, "medium", setLimit, cases...))
			for i, r := range res.StdioSets[0] {
				switch i {
				case 30:
					expectStatus(t, r, "TLE")
				case 35:
					expectStatus(t, r, "RE")
					if r.ExitCode != 3 {
						t.Errorf("case 35: exit_code = %d, want 3", r.ExitCode)
					}
				default:
					if r.Status != "OK" || r.Output != fmt.Sprintf("%d\n", i*2) {
						t.Errorf("stdio case %d: %+v", i, r)
					}
				}
			}
			unit := mustExecute(t, defaultServer, unitRequest("", "medium", setLimit, tests...))
			for i, r := range unit.UnitSets[0] {
				if r.Passed == nil || *r.Passed != (i%2 == 0) {
					t.Errorf("unit case %d: %+v", i, r)
				}
			}
		})
	}
}

func TestUnit(t *testing.T) {
	submission := "def add(a, b):\n    return a + b\n"
	for _, level := range []string{"low", "medium", "high", "extra_high"} {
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
				expectStatus(t, res.UnitSets[0][0], "OK")
				expectPassed(t, res.UnitSets[0][0], true)
				expectStatus(t, res.UnitSets[0][1], "RE")
				expectPassed(t, res.UnitSets[0][1], false)
				if !strings.Contains(res.UnitSets[0][1].Output, "assert 3 == 4") {
					t.Errorf("expected assertion introspection in output:\n%s", res.UnitSets[0][1].Output)
				}
			})

			t.Run("syntax error in one script", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest(submission, level, nil,
					script("assert submission.add(1, 1) == 2"),
					script("assert (("),
					script("assert submission.add(2, 2) == 4"),
				))
				expectStatus(t, res.UnitSets[0][0], "OK")
				expectStatus(t, res.UnitSets[0][1], "RE")
				expectPassed(t, res.UnitSets[0][1], false)
				if !strings.Contains(res.UnitSets[0][1].Output, "SyntaxError") {
					t.Errorf("expected SyntaxError in output:\n%s", res.UnitSets[0][1].Output)
				}
				expectStatus(t, res.UnitSets[0][2], "OK")
			})

			t.Run("multi-line string literal preserved", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest(submission, level, nil,
					script("s = \"\"\"a\nb\"\"\"\nassert s == 'a\\nb', repr(s)"),
				))
				expectStatus(t, res.UnitSets[0][0], "OK")
			})

			t.Run("script can use locals, loops and helpers", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest(submission, level, nil,
					script("def check(x):\n    return submission.add(x, x) == 2 * x\n\nfor i in range(5):\n    assert check(i)"),
				))
				expectStatus(t, res.UnitSets[0][0], "OK")
			})

			t.Run("submission syntax error", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest("def add(a, b)\n    return a + b", level, nil,
					script("assert submission.add(1, 2) == 3"),
					script("assert True"),
				))
				for i, r := range res.UnitSets[0] {
					expectStatus(t, r, "RE")
					expectPassed(t, r, false)
					if i == 0 && !strings.Contains(r.Output, "SyntaxError") {
						t.Errorf("expected SyntaxError in output:\n%s", r.Output)
					}
				}
			})

			// A test that ends the process with status 0 before its script
			// finishes didn't pass.
			t.Run("early exit with status 0", func(t *testing.T) {
				res := mustExecute(t, defaultServer, unitRequest(submission, level, nil,
					script("import os\nos._exit(0)"),
					script("assert submission.add(1, 2) == 3"),
				))
				expectPassed(t, res.UnitSets[0][0], false)
				if level != "low" { // low: the pytest run as a whole fails, so the set is IE
					expectStatus(t, res.UnitSets[0][0], "RE")
					if r := res.UnitSets[0][0]; r.ExitCode != 0 {
						t.Errorf("exit_code = %d, want 0", r.ExitCode)
					}
					expectPassed(t, res.UnitSets[0][1], true)
				}

				res = mustExecute(t, defaultServer, unitRequest("import os\nos._exit(0)", level, nil, script("assert False")))
				expectPassed(t, res.UnitSets[0][0], false)
			})

			t.Run("time limit", func(t *testing.T) {
				fast := script("assert True")
				slow := script("while True:\n    pass")
				var setLimit map[string]any
				if level == "low" {
					setLimit = map[string]any{"time": map[string]any{"cpu": 1}}
				} else {
					slow = withLimit(slow, map[string]any{"time": map[string]any{"cpu": 0.5}})
				}
				res := mustExecute(t, defaultServer, unitRequest(submission, level, setLimit, fast, slow))
				expectStatus(t, res.UnitSets[0][1], "TLE")
				if level != "low" { // low runs everything in one process, so the whole set is TLE
					expectStatus(t, res.UnitSets[0][0], "OK")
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
				map[string]any{"time": map[string]any{"cpu": 15}}, cases...))
			for i, r := range res.UnitSets[0] {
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
	if isExternal() {
		t.Skip("needs its own server")
	}
	s, err := startServer(map[string]string{
		"CONCURRENT_EXEC_LIMIT":    "1",
		"ISOLATE_BOX_WAIT_TIMEOUT": "1s",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()

	sleeper := withLimit(input(""), map[string]any{"time": map[string]any{"cpu": 1, "wall": 4}})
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
		expectStatus(t, res.StdioSets[0][0], "OK")
	})
	wg.Wait()
}

// On SIGINT/SIGTERM the server finishes in-flight requests, and aborts them
// with 503 if they take longer than SHUTDOWN_TIMEOUT.
func TestGracefulShutdown(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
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
				withLimit(input(""), map[string]any{"time": map[string]any{"cpu": 1, "wall": 40}}))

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

			select {
			case <-s.done:
			case <-time.After(10 * time.Second):
				t.Fatalf("server did not exit; log:\n%s", s.log.String())
			}
			if !strings.Contains(s.log.String(), "server stopped") {
				t.Errorf("expected clean shutdown; log:\n%s", s.log.String())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Scientific Python packages

// The scientific tests use the default limits on purpose: they must be
// enough to use these packages without raising them. The exception is torch
// and torchvision, which take 2–3 s of CPU time against the 5 s default; they
// get torchLimit so a slower or busier machine doesn't make them flaky.

// torchLimit is the case limit for programs importing torch or torchvision.
var torchLimit = map[string]any{"time": map[string]any{"cpu": 10}}

var scientificPrograms = []struct {
	name    string
	program string
	want    string // expected output
}{
	{"numpy", `
import numpy as np
a = np.arange(6, dtype=float).reshape(2, 3)
print(a @ a.T)
print(np.linalg.solve([[3, 1], [1, 2]], [9, 8]))
`, "[[ 5. 14.]\n [14. 50.]]\n[2. 3.]\n"},
	{"pandas", `
import pandas as pd
df = pd.DataFrame({"team": ["a", "b", "a", "b"], "score": [1, 2, 3, 4]})
print(df.groupby("team")["score"].sum().to_dict())
`, "{'a': 4, 'b': 6}\n"},
	{"scipy", `
from scipy import optimize, sparse
res = optimize.minimize_scalar(lambda x: (x - 2) ** 2)
print(round(res.x, 4))
print(sparse.identity(3).nnz)
`, "2.0\n3\n"},
	{"scikit-learn", `
from sklearn.datasets import load_iris
from sklearn.linear_model import LogisticRegression
X, y = load_iris(return_X_y=True)
model = LogisticRegression(max_iter=500).fit(X, y)
print(model.score(X, y) > 0.95)
`, "True\n"},
	{"opencv", `
import cv2
import numpy as np
img = np.zeros((32, 32, 3), dtype=np.uint8)
cv2.rectangle(img, (8, 8), (23, 23), (255, 255, 255), -1)
gray = cv2.cvtColor(cv2.GaussianBlur(img, (5, 5), 0), cv2.COLOR_BGR2GRAY)
ok, png = cv2.imencode(".png", gray)
print(gray.shape, ok, png.size > 0)
`, "(32, 32) True True\n"},
	{"matplotlib", `
import io
import matplotlib.pyplot as plt
fig, ax = plt.subplots()
ax.plot([1, 2, 3], [1, 4, 9])
buf = io.BytesIO()
fig.savefig(buf, format="png")
fig.savefig("plot.png")
print(buf.getvalue()[:4] == b"\x89PNG")
`, "True\n"},
	{"torch", `
import torch
torch.manual_seed(0)
x = torch.linspace(-1, 1, 64).unsqueeze(1)
y = 3 * x + 1
model = torch.nn.Linear(1, 1)
opt = torch.optim.SGD(model.parameters(), lr=0.5)
for _ in range(200):
    opt.zero_grad()
    loss = torch.nn.functional.mse_loss(model(x), y)
    loss.backward()
    opt.step()
print(round(model.weight.item(), 2), round(model.bias.item(), 2))
`, "3.0 1.0\n"},
	{"torchvision", `
import torch
import torchvision
from torchvision.transforms import v2
model = torchvision.models.resnet18(weights=None, num_classes=10).eval()
img = v2.Resize((64, 64))(torch.rand(3, 100, 120))
with torch.no_grad():
    out = model(img.unsqueeze(0))
print(tuple(out.shape))
`, "(1, 10)\n"},
}

// requireScientific checks whether the scientific packages can be
// imported inside the sandbox. It skips the test if one is missing, and
// fails it if the import fails for any other reason (e.g. a sandbox setup
// problem), so such problems aren't hidden as skips.
func requireScientific(t *testing.T) {
	t.Helper()
	scientificOnce.Do(func() {
		// Importing everything in one process takes 5-7 s of CPU time,
		// more than the default, so use the maximum.
		res := mustExecute(t, defaultServer, stdioRequest(
			"import numpy, pandas, scipy, sklearn, cv2, matplotlib, torch, torchvision", "high", nil,
			withLimit(input(""), map[string]any{"time": map[string]any{"cpu": 15}})))
		r := res.StdioSets[0][0]
		scientificMissing = r.Status == "RE" && strings.Contains(r.Output, "ModuleNotFoundError")
		if r.Status != "OK" {
			scientificErr = r.Status + ": " + r.Output
		}
	})
	if scientificMissing {
		t.Skipf("scientific packages not installed: %s", scientificErr)
	}
	if scientificErr != "" {
		t.Fatalf("importing the scientific packages failed: %s", scientificErr)
	}
}

var (
	scientificOnce    sync.Once
	scientificErr     string
	scientificMissing bool
)

// scientificCase builds the stdio case for one of scientificPrograms.
func scientificCase(name, program string) map[string]any {
	if strings.HasPrefix(name, "torch") {
		return withLimit(input(program), torchLimit)
	}
	return input(program)
}

func TestScientificStdio(t *testing.T) {
	requireScientific(t)
	for _, level := range []string{"medium", "high", "extra_high"} {
		t.Run(level, func(t *testing.T) {
			t.Parallel()
			// One set per program, all in one request. The submission runs
			// whatever program it is given on stdin.
			sets := make([]any, len(scientificPrograms))
			for i, p := range scientificPrograms {
				sets[i] = map[string]any{
					"isolation_level": level,
					"cases":           []any{scientificCase(p.name, p.program)},
				}
			}
			body := map[string]any{"version": pythonVersion, "submission": "import sys\nexec(sys.stdin.read())", "stdio_sets": sets}
			res := mustExecute(t, defaultServer, body)
			for i, p := range scientificPrograms {
				t.Run(p.name, func(t *testing.T) {
					r := res.StdioSets[i][0]
					expectStatus(t, r, "OK")
					if r.Status == "OK" && r.Output != p.want {
						t.Errorf("output = %q, want %q", r.Output, p.want)
					}
				})
			}
		})
	}
}

func TestScientificUnit(t *testing.T) {
	requireScientific(t)
	submission := `
import numpy as np
import torch

def normalize(v):
    v = np.asarray(v, dtype=float)
    return v / np.linalg.norm(v)

def relu(t):
    return torch.clamp(t, min=0)
`
	for _, level := range []string{"low", "medium", "high", "extra_high"} {
		t.Run(level, func(t *testing.T) {
			if level == "low" && !lowAvailable {
				t.Skip("pytest-json-report not available inside the sandbox")
			}
			t.Parallel()
			// The set limit matters for low (one pytest run for the whole set).
			res := mustExecute(t, defaultServer, unitRequest(submission, level,
				map[string]any{"time": map[string]any{"cpu": 15}},
				script("import numpy as np\nassert np.allclose(submission.normalize([3, 4]), [0.6, 0.8])"),
				withLimit(script("import torch\nassert torch.equal(submission.relu(torch.tensor([-1.0, 2.0])), torch.tensor([0.0, 2.0]))"), torchLimit),
				script("import numpy as np\nassert np.allclose(submission.normalize([1, 0]), [0, 1])"),
			))
			expectStatus(t, res.UnitSets[0][0], "OK")
			expectStatus(t, res.UnitSets[0][1], "OK")
			expectStatus(t, res.UnitSets[0][2], "RE")
			expectPassed(t, res.UnitSets[0][2], false)
		})
	}
}

// A typical set (10 cases) of torchvision programs, all importing it at the
// same time in one medium batch.
func TestScientificTypicalSet(t *testing.T) {
	requireScientific(t)
	cases := make([]map[string]any, 10)
	for i := range cases {
		cases[i] = withLimit(input(fmt.Sprintf("import torch, torchvision\nprint(int(torch.tensor([%d, 1]).sum()))", i)), torchLimit)
	}
	res := mustExecute(t, defaultServer, stdioRequest("import sys\nexec(sys.stdin.read())", "medium", nil, cases...))
	for i, r := range res.StdioSets[0] {
		expectStatus(t, r, "OK")
		if want := fmt.Sprintf("%d\n", i+1); r.Status == "OK" && r.Output != want {
			t.Errorf("case %d: output = %q, want %q", i, r.Output, want)
		}
	}
}

// Importing pandas seeds numpy's global random state (it imports
// numpy.random). The medium batch runner pre-imports pandas before forking,
// so each case must reseed it, or every case gets the same sequence.
func TestPreimportNumpyRandomPerCase(t *testing.T) {
	requireScientific(t)
	const n = 4
	cases := make([]map[string]any, n)
	for i := range cases {
		cases[i] = input("")
	}
	res := mustExecute(t, defaultServer, stdioRequest("import pandas\nimport numpy as np\nprint(np.random.rand())", "medium", nil, cases...))
	seen := map[string]int{}
	for i, r := range res.StdioSets[0] {
		expectStatus(t, r, "OK")
		if j, ok := seen[r.Output]; ok && r.Status == "OK" {
			t.Errorf("cases %d and %d got the same np.random value %q", j, i, r.Output)
		}
		seen[r.Output] = i
	}
}

// preimportSubmission imports every package the medium batch runner
// pre-imports (and the submodules scientificPrograms use), so the runner
// imports them all before forking, then runs the program given on stdin.
const preimportSubmission = `
import cv2
import matplotlib.pyplot
import numpy
import pandas
import torch
import torchvision
from scipy import optimize, sparse
from sklearn.datasets import load_iris
from sklearn.linear_model import LogisticRegression
from torchvision.transforms import v2
import sys
exec(sys.stdin.read())
`

// The medium batch runner pre-imports the packages before forking the cases.
// None of them may leave the forked cases broken (e.g. deadlocked by threads
// started in the runner), so run every scientific program, several times each,
// in one batch.
func TestScientificPreimportStdio(t *testing.T) {
	requireScientific(t)
	const repeat = 3
	var cases []map[string]any
	for range repeat {
		for _, p := range scientificPrograms {
			cases = append(cases, scientificCase(p.name, p.program))
		}
	}
	// The runner imports everything itself: 5-7 s of CPU time.
	setLimit := map[string]any{"time": map[string]any{"cpu": 15}}
	res := mustExecute(t, defaultServer, stdioRequest(preimportSubmission, "medium", setLimit, cases...))
	for i, r := range res.StdioSets[0] {
		p := scientificPrograms[i%len(scientificPrograms)]
		t.Run(fmt.Sprintf("%s/%d", p.name, i/len(scientificPrograms)), func(t *testing.T) {
			expectStatus(t, r, "OK")
			if r.Status == "OK" && r.Output != p.want {
				t.Errorf("output = %q, want %q", r.Output, p.want)
			}
		})
	}
}

// Medium batches and low unit sets pre-import the allowed packages that the
// submission (or, for unit sets, a test script) imports. high isolation
// inherits them from the fork server, if it's ready; extra_high never has them.
func TestScientificPreimport(t *testing.T) {
	requireScientific(t)
	// Checks whether torch was already imported before its import statement.
	const stdioSubmission = `
import sys
preloaded = "torch" in sys.modules
import torch
print(preloaded, int(torch.tensor([1, 2]).sum()))
`
	// The submission imports nothing heavy; only the test script imports pandas.
	const unitScript = `
import sys
preloaded = "pandas" in sys.modules
import pandas as pd
assert int(pd.Series([submission.x, 2]).sum()) == 3
assert preloaded == submission.preloaded
`
	setLimit := map[string]any{"time": map[string]any{"cpu": 15}}
	forkServers := forkServersReady(t, defaultServer)
	preloaded := func(level string) bool {
		return level == "medium" || level == "high" && forkServers
	}
	for _, level := range []string{"medium", "high", "extra_high"} {
		t.Run(level, func(t *testing.T) {
			t.Parallel()
			t.Run("stdio", func(t *testing.T) {
				res := mustExecute(t, defaultServer, stdioRequest(stdioSubmission, level, setLimit, withLimit(input(""), torchLimit)))
				r := res.StdioSets[0][0]
				expectStatus(t, r, "OK")
				want := fmt.Sprintf("%s 3\n", pyBool(preloaded(level)))
				if r.Status == "OK" && r.Output != want {
					t.Errorf("output = %q, want %q", r.Output, want)
				}
			})
			t.Run("unit", func(t *testing.T) {
				submission := fmt.Sprintf("x = 1\npreloaded = %s\n", pyBool(preloaded(level)))
				res := mustExecute(t, defaultServer, unitRequest(submission, level, setLimit, script(unitScript)))
				expectStatus(t, res.UnitSets[0][0], "OK")
				expectPassed(t, res.UnitSets[0][0], true)
			})
		})
	}
	t.Run("low/unit", func(t *testing.T) {
		if !lowAvailable {
			t.Skip("pytest-json-report is not available inside the sandbox")
		}
		t.Parallel()
		res := mustExecute(t, defaultServer, unitRequest("x = 1\npreloaded = True\n", "low", setLimit, script(unitScript)))
		expectStatus(t, res.UnitSets[0][0], "OK")
		expectPassed(t, res.UnitSets[0][0], true)
	})
}

// Allocation failures under the address-space limit are reported as MLE.
func TestScientificMemoryLimit(t *testing.T) {
	requireScientific(t)
	limit := map[string]any{"memory": 1024 * 1024 * 1024}
	programs := map[string]string{
		"numpy": "import numpy as np\nnp.ones(512 * 1024 * 1024)", // 4 GiB
		"torch": "import torch\ntorch.ones(512 * 1024 * 1024)",    // 2 GiB
	}
	for _, level := range []string{"medium", "high", "extra_high"} {
		for name, program := range programs {
			t.Run(level+"/"+name, func(t *testing.T) {
				t.Parallel()
				res := mustExecute(t, defaultServer, stdioRequest(program, level, nil, withLimit(input(""), limit)))
				expectStatus(t, res.StdioSets[0][0], "MLE")
			})
		}
	}
}
