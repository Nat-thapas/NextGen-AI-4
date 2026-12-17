package tests

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Tests that a client going away cancels its request at any stage and leaves
// nothing behind: no processes, no box directories, no temporary files.

// sleepLimit lets a program sleep well past the time a test waits for it.
var sleepLimit = map[string]any{"time": map[string]any{"cpu": 1, "wall": 40}}

const sleepCode = "import time\ntime.sleep(30)"

// abandon sends a request and gives up on it after wait, as a client that
// disconnects would.
func abandon(t *testing.T, s *server, method, path string, body io.Reader, wait time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := http.DefaultClient.Do(req); err == nil {
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("the request should have been abandoned, got status %d: %s", resp.StatusCode, raw)
	}
}

func jsonBody(v any) io.Reader {
	raw, _ := json.Marshal(v)
	return bytes.NewReader(raw)
}

// residue lists what server s has running or lying around: its descendant
// processes, processes of the sandbox users, box directories, and files in
// TEMP_PATH and the file cache's temporary directory.
func residue(t *testing.T, s *server) []string {
	t.Helper()
	var out []string

	procs := map[int][2]int{} // pid -> {ppid, uid}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		status, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status"))
		if err != nil {
			continue // exited meanwhile
		}
		var ppid, uid int
		for line := range strings.SplitSeq(string(status), "\n") {
			if v, ok := strings.CutPrefix(line, "PPid:"); ok {
				ppid, _ = strconv.Atoi(strings.TrimSpace(v))
			} else if v, ok := strings.CutPrefix(line, "Uid:"); ok {
				uid, _ = strconv.Atoi(strings.Fields(v)[0])
			}
		}
		procs[pid] = [2]int{ppid, uid}
	}
	cmdline := func(pid int) string {
		raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		return strings.TrimSpace(strings.ReplaceAll(string(raw), "\x00", " "))
	}
	isDescendant := func(pid int) bool {
		for range 64 {
			p, ok := procs[pid]
			if !ok || p[0] <= 1 {
				return false
			}
			if p[0] == s.cmd.Process.Pid {
				return true
			}
			pid = p[0]
		}
		return false
	}
	first, count := sandboxUIDs()
	for pid, p := range procs {
		switch {
		case isDescendant(pid):
			out = append(out, fmt.Sprintf("process %d: %s", pid, cmdline(pid)))
		case count > 0 && p[1] >= first && p[1] < first+count:
			out = append(out, fmt.Sprintf("sandbox process %d (uid %d): %s", pid, p[1], cmdline(pid)))
		}
	}

	if root := isolateBoxRoot(); root != "" {
		boxes, _ := os.ReadDir(root)
		for _, b := range boxes {
			out = append(out, "box "+filepath.Join(root, b.Name()))
		}
	}

	for _, dir := range []string{s.tempPath, filepath.Join(s.fileCachePath, ".tmp")} {
		_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err == nil && path != dir {
				out = append(out, "file "+path)
			}
			return nil
		})
	}
	slices.Sort(out)
	return out
}

// sandboxUIDs returns the range of uids isolate runs programs as: the
// subordinate uids of isolate's subid_user, or count 0 if unknown.
func sandboxUIDs() (first, count int) {
	user := isolateConfig("subid_user")
	if user == "" {
		user = "isolate"
	}
	raw, _ := os.ReadFile("/etc/subuid")
	for line := range strings.SplitSeq(string(raw), "\n") {
		if f := strings.Split(line, ":"); len(f) == 3 && f[0] == user {
			first, _ = strconv.Atoi(f[1])
			count, _ = strconv.Atoi(f[2])
			return first, count
		}
	}
	return 0, 0
}

func isolateBoxRoot() string { return isolateConfig("box_root") }

// isolateConfig returns a value from isolate's configuration file.
func isolateConfig(key string) string {
	f, err := os.Open("/etc/isolate")
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		k, v, ok := strings.Cut(scanner.Text(), "=")
		if ok && strings.TrimSpace(k) == key {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// expectClean waits until server s has nothing left beyond baseline (see
// residue) and has logged no errors since logFrom.
func expectClean(t *testing.T, s *server, baseline []string, logFrom int) {
	t.Helper()
	start := time.Now()
	var extra []string
	for time.Since(start) < 15*time.Second {
		extra = nil
		for _, r := range residue(t, s) {
			if !slices.Contains(baseline, r) {
				extra = append(extra, r)
			}
		}
		if len(extra) == 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if len(extra) > 0 {
		t.Errorf("left behind after %v:\n  %s", time.Since(start).Round(time.Millisecond), strings.Join(extra, "\n  "))
	} else {
		t.Logf("clean after %v", time.Since(start).Round(time.Millisecond))
	}
	if log := s.log.String()[logFrom:]; strings.Contains(log, "level=ERROR") || strings.Contains(log, "level=WARN") {
		t.Errorf("errors logged:\n%s", log)
	}
}

// expectBoxFree checks that the server's only box is free: a quick request
// runs at once.
func expectBoxFree(t *testing.T, s *server) {
	t.Helper()
	start := time.Now()
	res := mustExecute(t, s, stdioRequest("print('ok')", "high", nil, input("")))
	expectStatus(t, res.StdioSets[0][0], "OK")
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("the next request took %v; the abandoned one should have freed the box", elapsed)
	}
}

func TestClientDisconnect(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	if isolateBoxRoot() == "" {
		t.Skip("can't read isolate's box_root from /etc/isolate")
	}
	s, err := startServer(map[string]string{"CONCURRENT_EXEC_LIMIT": "1", "LOG_LEVEL": "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()
	// Let the startup check finish so it isn't part of the baseline.
	expectBoxFree(t, s)
	baseline := residue(t, s)

	run := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			logFrom := s.log.Len()
			f(t)
			expectClean(t, s, baseline, logFrom)
			expectBoxFree(t, s)
		})
	}

	// While the program runs, at every isolation level.
	for _, level := range []string{"medium", "high", "extra_high"} {
		run("stdio "+level, func(t *testing.T) {
			body := stdioRequest(sleepCode, level, sleepLimit, withLimit(input(""), sleepLimit), withLimit(input(""), sleepLimit))
			abandon(t, s, "POST", "/python/execute", jsonBody(body), 2*time.Second)
		})
	}
	for _, level := range []string{"low", "medium", "high", "extra_high"} {
		run("unit "+level, func(t *testing.T) {
			body := unitRequest("x = 1", level, sleepLimit, withLimit(script(sleepCode), sleepLimit), withLimit(script(sleepCode), sleepLimit))
			abandon(t, s, "POST", "/python/execute", jsonBody(body), 2*time.Second)
		})
	}

	// Right after sending, before the sandbox has started.
	run("immediately", func(t *testing.T) {
		body := stdioRequest(sleepCode, "high", nil, withLimit(input(""), sleepLimit))
		abandon(t, s, "POST", "/python/execute", jsonBody(body), 50*time.Millisecond)
	})

	// While waiting for a box: the request holding it must be unaffected.
	run("waiting for a box", func(t *testing.T) {
		held := make(chan response, 1)
		go func() {
			held <- mustExecute(t, s, stdioRequest("import time\ntime.sleep(3)\nprint('done')", "high", nil, withLimit(input(""), sleepLimit)))
		}()
		time.Sleep(500 * time.Millisecond)
		abandon(t, s, "POST", "/python/execute", jsonBody(stdioRequest("print(1)", "high", nil, input(""))), time.Second)
		if res := <-held; res.StdioSets[0][0].Output != "done\n" {
			t.Errorf("the request holding the box: %+v", res.StdioSets[0][0])
		}
	})

	// While an input file is being fetched: the fetch must be stopped.
	run("fetching an input file", func(t *testing.T) {
		fetchStopped := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				close(fetchStopped)
			case <-time.After(30 * time.Second):
			}
		}))
		defer slow.Close()
		f := map[string]any{"path": "data.txt", "sha256": sha(unique("never sent")), "uri": slow.URL + "/data.txt"}
		body := stdioRequest("print(1)", "high", nil, withFiles(input(""), f))
		abandon(t, s, "POST", "/python/execute", jsonBody(body), time.Second)
		select {
		case <-fetchStopped:
		case <-time.After(5 * time.Second):
			t.Error("the input file fetch went on after the client went away")
		}
	})

	// During an upload.
	run("uploading a file", func(t *testing.T) {
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write(bytes.Repeat([]byte("x"), 1<<20))
			time.Sleep(3 * time.Second)
			pw.CloseWithError(io.ErrUnexpectedEOF)
		}()
		abandon(t, s, "PUT", "/files/"+sha(unique("upload")), pr, time.Second)
	})
}
