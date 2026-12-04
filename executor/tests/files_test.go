package tests

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// File cache helpers

func sha(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// unique returns content that no earlier test run has uploaded, so that an
// external server's cache doesn't change the expected status codes.
func unique(s string) []byte {
	return fmt.Appendf(nil, "%s\x00%d", s, time.Now().UnixNano())
}

func putFile(t testing.TB, s *server, hash string, content []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, s.url+"/files/"+hash, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT /files/%s: %v", hash, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func headFile(t testing.TB, s *server, hash string) *http.Response {
	t.Helper()
	resp, err := http.Head(s.url + "/files/" + hash)
	if err != nil {
		t.Fatalf("HEAD /files/%s: %v", hash, err)
	}
	resp.Body.Close()
	return resp
}

// upload puts content into the server's file cache and returns its hash.
func upload(t testing.TB, s *server, content []byte) string {
	t.Helper()
	hash := sha(content)
	if status, raw := putFile(t, s, hash, content); status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("upload: status %d: %s", status, raw)
	}
	return hash
}

// file uploads content to the default server and returns a file reference
// for a request.
func file(t testing.TB, path string, content string) map[string]any {
	t.Helper()
	return fileOn(t, defaultServer, path, content)
}

// fileOn is file for server s.
func fileOn(t testing.TB, s *server, path string, content string) map[string]any {
	t.Helper()
	return map[string]any{"path": path, "sha256": upload(t, s, []byte(content))}
}

func withFiles(m map[string]any, files ...map[string]any) map[string]any {
	m["files"] = files
	return m
}

// ---------------------------------------------------------------------------
// Tests

func TestFileUpload(t *testing.T) {
	content := unique("hello")
	hash := sha(content)

	if resp := headFile(t, defaultServer, hash); resp.StatusCode != http.StatusNotFound {
		t.Errorf("HEAD before upload = %d, want 404", resp.StatusCode)
	}

	status, raw := putFile(t, defaultServer, hash, content)
	if status != http.StatusCreated {
		t.Fatalf("first upload = %d, want 201: %s", status, raw)
	}
	var body struct {
		Sha256 string `json:"sha256"`
		Size   int    `json:"size"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Sha256 != hash || body.Size != len(content) {
		t.Errorf("unexpected upload response: %s", raw)
	}

	if status, raw := putFile(t, defaultServer, hash, content); status != http.StatusOK {
		t.Errorf("second upload = %d, want 200: %s", status, raw)
	}

	resp := headFile(t, defaultServer, hash)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-File-Size") != fmt.Sprint(len(content)) {
		t.Errorf("HEAD after upload = %d (X-File-Size %q), want 200 (%d)", resp.StatusCode, resp.Header.Get("X-File-Size"), len(content))
	}

	other := unique("other")
	if status, raw := putFile(t, defaultServer, sha(other), content); status != http.StatusUnprocessableEntity {
		t.Errorf("upload with wrong hash = %d, want 422: %s", status, raw)
	}
	if resp := headFile(t, defaultServer, sha(other)); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a rejected upload was stored: HEAD = %d", resp.StatusCode)
	}

	for _, bad := range []string{"abc", strings.ToUpper(hash), hash + "0"} {
		if status, raw := putFile(t, defaultServer, bad, content); status != http.StatusBadRequest {
			t.Errorf("upload to %q = %d, want 400: %s", bad, status, raw)
		}
	}

	empty := upload(t, defaultServer, []byte{})
	if resp := headFile(t, defaultServer, empty); resp.StatusCode != http.StatusOK {
		t.Errorf("empty file: HEAD = %d, want 200", resp.StatusCode)
	}
}

func TestFileMissing(t *testing.T) {
	known := file(t, "known.txt", "known")
	missingA, missingB := sha(unique("a")), sha(unique("b"))

	req := stdioRequest("print(open('a.txt').read())", "high", nil,
		withFiles(input(""), known, map[string]any{"path": "a.txt", "sha256": missingA}),
		withFiles(input(""), map[string]any{"path": "a.txt", "sha256": missingA}, map[string]any{"path": "b.txt", "sha256": missingB}),
	)
	status, raw := post(t, defaultServer, "/python/execute", req)
	if status != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", status, raw)
	}
	var body struct {
		Missing []string `json:"missing"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	want := []string{missingA, missingB}
	slices.Sort(want)
	if !slices.Equal(body.Missing, want) {
		t.Errorf("missing = %v, want %v", body.Missing, want)
	}
}

func TestFileValidation(t *testing.T) {
	hash := sha([]byte("x"))
	ref := func(path string) map[string]any { return map[string]any{"path": path, "sha256": hash} }
	tests := []struct {
		name  string
		files []map[string]any
	}{
		{"parent directory", []map[string]any{ref("..")}},
		{"subdirectory", []map[string]any{ref("data/a.csv")}},
		{"escaping path", []map[string]any{ref("../a.csv")}},
		{"absolute path", []map[string]any{ref("/etc/passwd")}},
		{"reserved name", []map[string]any{ref("submission.py")}},
		{"pytest config file", []map[string]any{ref("pytest.ini")}},
		{"pyproject.toml", []map[string]any{ref("pyproject.toml")}},
		{"double underscore", []map[string]any{ref("__stdin__")}},
		{"colon", []map[string]any{ref("a:b.txt")}},
		{"equals sign", []map[string]any{ref("a=b.txt")}},
		{"empty path", []map[string]any{ref("")}},
		{"duplicate path", []map[string]any{ref("a.txt"), ref("a.txt")}},
		{"bad hash", []map[string]any{{"path": "a.txt", "sha256": "xyz"}}},
		{"upper-case hash", []map[string]any{{"path": "a.txt", "sha256": strings.ToUpper(hash)}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, where := range []string{"set", "case"} {
				set := map[string]any{"cases": []any{map[string]any{}}}
				if where == "set" {
					set["files"] = tc.files
				} else {
					set["cases"] = []any{map[string]any{"files": tc.files}}
				}
				req := map[string]any{"version": pythonVersion, "submission": "x", "stdio_sets": []any{set}}
				if status, raw := post(t, defaultServer, "/python/execute", req); status != http.StatusUnprocessableEntity {
					t.Errorf("%s files: status = %d, want 422: %s", where, status, raw)
				}
			}
		})
	}
}

func TestFilesStdio(t *testing.T) { testFilesStdio(t, defaultServer) }

func testFilesStdio(t *testing.T, s *server) {
	shared := fileOn(t, s, "shared.txt", "S")
	binary := make([]byte, 256*1024)
	for i := range binary {
		binary[i] = byte(i * 7)
	}
	binaryRef := map[string]any{"path": "blob.bin", "sha256": upload(t, s, binary)}

	submission := "import hashlib, os\n" +
		"data = open('data.txt').read() if os.path.exists('data.txt') else '-'\n" +
		"blob = hashlib.sha256(open('blob.bin', 'rb').read()).hexdigest() if os.path.exists('blob.bin') else '-'\n" +
		"print(open('shared.txt').read(), data, blob, sep='|')\n"

	for _, level := range []string{"medium", "high", "extra_high"} {
		t.Run(level, func(t *testing.T) {
			t.Parallel()
			set := map[string]any{
				"isolation_level": level,
				"files":           []any{shared},
				"cases": []any{
					withFiles(input(""), fileOn(t, s, "data.txt", "A")),
					withFiles(input(""), fileOn(t, s, "data.txt", "B"), fileOn(t, s, "shared.txt", "override")),
					input(""),
					withFiles(input(""), binaryRef),
				},
			}
			res := mustExecute(t, s, map[string]any{"version": pythonVersion, "submission": submission, "stdio_sets": []any{set}})
			want := []string{"S|A|-\n", "override|B|-\n", "S|-|-\n", "S|-|" + sha(binary) + "\n"}
			for i, r := range res.StdioSets[0] {
				expectStatus(t, r, "OK")
				if r.Output != want[i] {
					t.Errorf("case %d: output = %q, want %q", i, r.Output, want[i])
				}
			}
		})
	}
}

func TestFilesUnit(t *testing.T) { testFilesUnit(t, defaultServer) }

func testFilesUnit(t *testing.T, s *server) {
	submission := "import os\n" +
		"INITIAL = open('data.txt').read() if os.path.exists('data.txt') else None\n" +
		"def read(name):\n    return open(name).read()\n"

	for _, level := range []string{"low", "medium", "high", "extra_high"} {
		t.Run(level, func(t *testing.T) {
			if level == "low" && !lowAvailable {
				t.Skip("pytest-json-report not available inside the sandbox")
			}
			t.Parallel()

			check := func(want string) string {
				code := fmt.Sprintf("assert submission.read('data.txt') == %q\nassert open('shared.txt').read() == 'S'", want)
				// In low isolation the submission is imported once, by the first test.
				if level != "low" {
					code += fmt.Sprintf("\nassert submission.INITIAL == %q", want)
				}
				return code
			}
			set := map[string]any{
				"isolation_level": level,
				"files":           []any{fileOn(t, s, "shared.txt", "S")},
				"cases": []any{
					withFiles(script(check("A")), fileOn(t, s, "data.txt", "A")),
					withFiles(script(check("B")), fileOn(t, s, "data.txt", "B")),
					withFiles(script("assert submission.read('data.txt') == 'wrong'"), fileOn(t, s, "data.txt", "C")),
				},
			}
			res := mustExecute(t, s, map[string]any{"version": pythonVersion, "submission": submission, "unit_sets": []any{set}})
			r := res.UnitSets[0]
			expectPassed(t, r[0], true)
			expectPassed(t, r[1], true)
			expectPassed(t, r[2], false)
			// Changing directory must not change how pytest reports paths.
			if strings.Contains(r[2].Output, "/box/") {
				t.Errorf("failure report shows absolute paths:\n%s", r[2].Output)
			}
		})
	}
}

// In mount mode, input files are read-only bind mounts of the cached files:
// no way to change, replace or remove them from inside the sandbox. In copy
// mode they are read-only copies; only writing to them directly is blocked
// everywhere (with setuid isolate, a program can chmod or delete its copy).
// Either way the cached file never changes, and the working directory is
// writable.
func TestFilesReadOnly(t *testing.T) { testFilesReadOnly(t, defaultServer, inputFileMode) }

// readOnlyCopySubmission checks what copy mode guarantees in every setup.
const readOnlyCopySubmission = `import os
def attempt(f):
    try:
        f()
        return "CHANGED"
    except OSError:
        return "blocked"
print(attempt(lambda: open("shared.txt", "a").write("changed")), attempt(lambda: os.truncate("shared.txt", 0)))
open("out.txt", "w").write("mine")
print(open("out.txt").read(), open("shared.txt").read())
print("mounted" if os.stat("shared.txt").st_dev != os.stat(".").st_dev else "copied")
`

func testFilesReadOnly(t *testing.T, s *server, mode string) {
	submission := `import ctypes, os
libc = ctypes.CDLL(None, use_errno=True)
def check(call):
    if call() != 0:
        raise OSError(ctypes.get_errno(), "failed")
def attempt(f):
    try:
        f()
        return "CHANGED"
    except OSError:
        return "blocked"
target = os.path.abspath("shared.txt").encode()
MS_REMOUNT, MS_BIND, MNT_DETACH = 32, 4096, 2
print(*[attempt(f) for f in [
    lambda: open("shared.txt", "a").write("changed"),
    lambda: os.truncate("shared.txt", 0),
    lambda: os.chmod("shared.txt", 0o666),
    lambda: os.utime("shared.txt"),
    lambda: os.unlink("shared.txt"),
    lambda: os.rename("shared.txt", "moved.txt"),
    lambda: (open("new.txt", "w").close(), os.replace("new.txt", "shared.txt")),
    lambda: os.link("shared.txt", "linked.txt"),
    lambda: check(lambda: libc.mount(None, target, None, MS_REMOUNT | MS_BIND, None)),
    lambda: check(lambda: libc.umount2(target, MNT_DETACH)),
]])
open("out.txt", "w").write("mine")
print(open("out.txt").read(), open("shared.txt").read())
# A mount, not a copy in the box: a different device from the working directory.
print("mounted" if os.stat("shared.txt").st_dev != os.stat(".").st_dev else "copied")
`
	want := strings.Repeat("blocked ", 9) + "blocked\nmine S\nmounted\n"
	if mode == "copy" {
		submission, want = readOnlyCopySubmission, "blocked blocked\nmine S\ncopied\n"
	}
	shared := fileOn(t, s, "shared.txt", "S")
	for _, level := range []string{"medium", "high", "extra_high"} {
		t.Run(level, func(t *testing.T) {
			set := map[string]any{
				"isolation_level": level,
				"files":           []any{shared},
				"cases":           []any{input(""), input("")},
			}
			res := mustExecute(t, s, map[string]any{"version": pythonVersion, "submission": submission, "stdio_sets": []any{set}})
			for i, r := range res.StdioSets[0] {
				expectStatus(t, r, "OK")
				if r.Output != want {
					t.Errorf("case %d: output = %q, want %q", i, r.Output, want)
				}
			}
		})
	}

	// In mount mode every mount is the cached file itself, so any change would show here.
	res := mustExecute(t, s, stdioRequest("print(open('shared.txt').read())", "high", nil, withFiles(input(""), shared)))
	if r := res.StdioSets[0][0]; r.Output != "S\n" {
		t.Errorf("cached file changed: %+v", r)
	}
}

// TestInputFileModeOther runs the input file tests in the mode the default
// server doesn't use.
func TestInputFileModeOther(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	other := "copy"
	if inputFileMode == "copy" {
		other = "mount"
	}
	s, err := startServer(map[string]string{"INPUT_FILE_MODE": other})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()
	t.Run(other+"/stdio", func(t *testing.T) { testFilesStdio(t, s) })
	t.Run(other+"/unit", func(t *testing.T) { testFilesUnit(t, s) })
	t.Run(other+"/read-only", func(t *testing.T) { testFilesReadOnly(t, s, other) })
}

// In mount mode the executor checks at startup that it can bind-mount files,
// and refuses to start otherwise.
func TestInputFileModeStartupCheck(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	// A broken isolate stands in for one that can't bind-mount files.
	_, err := startServer(map[string]string{"INPUT_FILE_MODE": "mount", "ISOLATE_PATH": "/bin/false"})
	if err == nil || !strings.Contains(err.Error(), "set INPUT_FILE_MODE=copy") {
		t.Errorf("mount mode with a broken isolate: want a startup failure suggesting copy mode, got: %v", err)
	}

	// Copy mode doesn't check.
	s, err := startServer(map[string]string{"INPUT_FILE_MODE": "copy", "ISOLATE_PATH": "/bin/false"})
	if err != nil {
		t.Errorf("copy mode should start without the check: %v", err)
	} else {
		s.stop()
	}

	if _, err := startServer(map[string]string{"INPUT_FILE_MODE": "bogus"}); err == nil {
		t.Errorf("an invalid INPUT_FILE_MODE should stop startup")
	}
}

func TestFileCacheEviction(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	s, err := startServer(map[string]string{"FILE_CACHE_MAX_SIZE": "2K", "FILE_MAX_SIZE": "1K"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()

	content := func(c byte) []byte { return bytes.Repeat([]byte{c}, 800) }
	a, b := upload(t, s, content('a')), upload(t, s, content('b')) // 1600 bytes

	if status, raw := putFile(t, s, sha(make([]byte, 1025)), make([]byte, 1025)); status != http.StatusRequestEntityTooLarge {
		t.Errorf("file over FILE_MAX_SIZE: status = %d, want 413: %s", status, raw)
	}

	// Use a, so b is the least recently used.
	mustExecute(t, s, stdioRequest("print(len(open('a').read()))", "high", nil,
		withFiles(input(""), map[string]any{"path": "a", "sha256": a})))

	c := upload(t, s, content('c'))
	if headFile(t, s, b).StatusCode != http.StatusNotFound {
		t.Errorf("b should have been evicted")
	}
	if headFile(t, s, a).StatusCode != http.StatusOK || headFile(t, s, c).StatusCode != http.StatusOK {
		t.Errorf("a and c should still be cached")
	}

	// Files in use by a running request are never evicted: while two requests
	// use a and c, there is no room for b.
	var wg sync.WaitGroup
	for _, h := range []string{a, c} {
		wg.Go(func() {
			mustExecute(t, s, stdioRequest("import time\ntime.sleep(2)", "high", nil,
				withFiles(input(""), map[string]any{"path": "f", "sha256": h})))
		})
	}
	time.Sleep(700 * time.Millisecond)
	if status, raw := putFile(t, s, b, content('b')); status != http.StatusInsufficientStorage {
		t.Errorf("upload while the cache is full of files in use: status = %d, want 507: %s", status, raw)
	}
	wg.Wait()
	if status, raw := putFile(t, s, b, content('b')); status != http.StatusCreated {
		t.Errorf("upload after the requests finished: status = %d, want 201: %s", status, raw)
	}
}

func TestFileCachePersists(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	cacheDir := t.TempDir()
	s, err := startServer(map[string]string{"FILE_CACHE_PATH": cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	hash := upload(t, s, []byte("persistent"))
	s.stop()

	s, err = startServer(map[string]string{"FILE_CACHE_PATH": cacheDir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()
	if resp := headFile(t, s, hash); resp.StatusCode != http.StatusOK {
		t.Errorf("file not cached after restart: HEAD = %d", resp.StatusCode)
	}
}

func TestRequestBodyLimit(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	s, err := startServer(map[string]string{"MAX_REQUEST_BODY_SIZE": "1K", "FILE_MAX_SIZE": "4K"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()

	big := stdioRequest("# "+strings.Repeat("x", 2048), "high", nil, input(""))
	if status, raw := post(t, s, "/python/execute", big); status != http.StatusRequestEntityTooLarge {
		t.Errorf("execute over MAX_REQUEST_BODY_SIZE: status = %d, want 413: %s", status, raw)
	}
	small := stdioRequest("print(1)", "high", nil, input(""))
	if res := mustExecute(t, s, small); res.StdioSets[0][0].Output != "1\n" {
		t.Errorf("small request: %+v", res.StdioSets[0][0])
	}
	// Uploads are limited by FILE_MAX_SIZE, not MAX_REQUEST_BODY_SIZE.
	upload(t, s, bytes.Repeat([]byte("y"), 3000))
}
