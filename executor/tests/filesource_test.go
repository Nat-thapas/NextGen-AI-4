package tests

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// readFile is a request that prints the content of input file "f".
func readFile(files ...map[string]any) map[string]any {
	return stdioRequest("print(open('f').read(), end='')", "high", nil, withFiles(input(""), files...))
}

// expectFileFailure checks that a request fails with status want, with a
// "failed" entry for hash whose error contains errContains.
func expectFileFailure(t *testing.T, s *server, req map[string]any, want int, hash, errContains string) {
	t.Helper()
	status, raw := post(t, s, "/python/execute", req)
	if status != want {
		t.Fatalf("status = %d, want %d: %s", status, want, raw)
	}
	var body struct {
		Failed []struct {
			Sha256 string `json:"sha256"`
			Error  string `json:"error"`
		} `json:"failed"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Failed) != 1 || body.Failed[0].Sha256 != hash || !strings.Contains(body.Failed[0].Error, errContains) {
		t.Errorf("failed = %+v, want one entry for %s containing %q", body.Failed, hash, errContains)
	}
}

func TestFileBase64(t *testing.T) {
	content := unique("inline")
	hash := sha(content)
	b64 := base64.StdEncoding.EncodeToString(content)

	res := mustExecute(t, defaultServer, readFile(map[string]any{"path": "f", "sha256": hash, "base64": b64}))
	if got := res.StdioSets[0][0].Output; got != string(content) {
		t.Errorf("output = %q, want %q", got, content)
	}
	// It is cached now, so it can be referenced by hash alone...
	if res := mustExecute(t, defaultServer, readFile(map[string]any{"path": "f", "sha256": hash})); res.StdioSets[0][0].Output != string(content) {
		t.Errorf("by hash: output = %q", res.StdioSets[0][0].Output)
	}
	// ...and a cached file's base64 isn't even decoded.
	if res := mustExecute(t, defaultServer, readFile(map[string]any{"path": "f", "sha256": hash, "base64": "not base64!"})); res.StdioSets[0][0].Output != string(content) {
		t.Errorf("cached with bad base64: output = %q", res.StdioSets[0][0].Output)
	}

	other := unique("other")
	expectFileFailure(t, defaultServer, readFile(map[string]any{"path": "f", "sha256": sha(other), "base64": b64}),
		http.StatusUnprocessableEntity, sha(other), "does not match")
	expectFileFailure(t, defaultServer, readFile(map[string]any{"path": "f", "sha256": sha(other), "base64": "!!!!"}),
		http.StatusUnprocessableEntity, sha(other), "base64")
	if headFile(t, defaultServer, sha(other)).StatusCode != http.StatusNotFound {
		t.Errorf("a file that failed was stored")
	}

	// The same hash in several places with one base64 is enough.
	shared := unique("shared")
	req := stdioRequest("print(open('f').read(), end='')", "high", nil,
		withFiles(input(""), map[string]any{"path": "f", "sha256": sha(shared)}),
		withFiles(input(""), map[string]any{"path": "f", "sha256": sha(shared), "base64": base64.StdEncoding.EncodeToString(shared)}),
	)
	res = mustExecute(t, defaultServer, req)
	for i, r := range res.StdioSets[0] {
		if r.Output != string(shared) {
			t.Errorf("case %d: output = %q", i, r.Output)
		}
	}
}

func TestFileSourceMissing(t *testing.T) {
	// Files without a source that aren't cached give 409 before anything is
	// fetched.
	withSource, noSource := unique("with source"), unique("no source")
	req := stdioRequest("", "high", nil, withFiles(input(""),
		map[string]any{"path": "a", "sha256": sha(withSource), "base64": base64.StdEncoding.EncodeToString(withSource)},
		map[string]any{"path": "b", "sha256": sha(noSource)},
	))
	status, raw := post(t, defaultServer, "/python/execute", req)
	var body struct {
		Missing []string `json:"missing"`
	}
	if status != http.StatusConflict || json.Unmarshal(raw, &body) != nil || len(body.Missing) != 1 || body.Missing[0] != sha(noSource) {
		t.Errorf("status = %d, want 409 with only the file without a source missing: %s", status, raw)
	}
	if headFile(t, defaultServer, sha(withSource)).StatusCode != http.StatusNotFound {
		t.Errorf("the file with a source was stored although the request was rejected")
	}
}

func TestFileEmptyWithoutSource(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server, whose cache doesn't have the empty file")
	}
	s, err := startServer(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()
	// An empty file can't be sent as base64, so it needs no source.
	res := mustExecute(t, s, stdioRequest("print(repr(open('f').read()))", "high", nil,
		withFiles(input(""), map[string]any{"path": "f", "sha256": sha(nil)})))
	if res.StdioSets[0][0].Output != "''\n" {
		t.Errorf("output = %q", res.StdioSets[0][0].Output)
	}
}

func TestFileSourceValidation(t *testing.T) {
	hash := sha([]byte("x"))
	for name, f := range map[string]map[string]any{
		"base64 and uri": {"path": "f", "sha256": hash, "base64": "eA==", "uri": "https://example.com/x"},
		"ftp uri":        {"path": "f", "sha256": hash, "uri": "ftp://example.com/x"},
		"relative uri":   {"path": "f", "sha256": hash, "uri": "x.csv"},
	} {
		t.Run(name, func(t *testing.T) {
			if status, raw := post(t, defaultServer, "/python/execute", readFile(f)); status != http.StatusUnprocessableEntity {
				t.Errorf("status = %d, want 422: %s", status, raw)
			}
		})
	}
}

// fileHTTPServer serves files for the tests: /files/<name> from files,
// /redirect/<n>/<name> redirects n times before serving <name>, anything else
// is 404. hits counts the requests for each file.
type fileHTTPServer struct {
	*httptest.Server
	mu    sync.Mutex
	files map[string][]byte
	hits  map[string]*atomic.Int32
}

func newFileHTTPServer(t *testing.T) *fileHTTPServer {
	f := &fileHTTPServer{files: map[string][]byte{}, hits: map[string]*atomic.Int32{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n int
		var name string
		if _, err := fmt.Sscanf(r.URL.Path, "/redirect/%d/%s", &n, &name); err == nil {
			if n > 0 {
				http.Redirect(w, r, fmt.Sprintf("/redirect/%d/%s", n-1, name), http.StatusFound)
			} else {
				http.Redirect(w, r, "/files/"+name, http.StatusFound)
			}
			return
		}
		name = strings.TrimPrefix(r.URL.Path, "/files/")
		f.mu.Lock()
		content, ok := f.files[name]
		hits := f.hits[name]
		f.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		_, _ = w.Write(content)
	}))
	t.Cleanup(f.Close)
	return f
}

// add serves content as name and returns its hash.
func (f *fileHTTPServer) add(name string, content []byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[name] = content
	f.hits[name] = &atomic.Int32{}
	return sha(content)
}

func TestFileURIHTTP(t *testing.T) {
	if isExternal() {
		t.Skip("the executor must reach a server started by the test")
	}
	srv := newFileHTTPServer(t)
	ref := func(hash, path string) map[string]any {
		return map[string]any{"path": "f", "sha256": hash, "uri": srv.URL + path}
	}

	t.Run("fetched once", func(t *testing.T) {
		content := unique("remote")
		hash := srv.add("remote.txt", content)
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				res := mustExecute(t, defaultServer, readFile(ref(hash, "/files/remote.txt?X-Signature=secret")))
				if res.StdioSets[0][0].Output != string(content) {
					t.Errorf("output = %q", res.StdioSets[0][0].Output)
				}
			})
		}
		wg.Wait()
		if hits := srv.hits["remote.txt"].Load(); hits != 1 {
			t.Errorf("the file was downloaded %d times, want 1", hits)
		}
	})

	t.Run("redirects", func(t *testing.T) {
		content := unique("redirected")
		hash := srv.add("redirected.txt", content)
		if res := mustExecute(t, defaultServer, readFile(ref(hash, "/redirect/3/redirected.txt"))); res.StdioSets[0][0].Output != string(content) {
			t.Errorf("output = %q", res.StdioSets[0][0].Output)
		}
		far := srv.add("far.txt", unique("far"))
		expectFileFailure(t, defaultServer, readFile(ref(far, "/redirect/5/far.txt")), http.StatusBadGateway, far, "redirects")
	})

	t.Run("errors", func(t *testing.T) {
		missing := sha(unique("not served"))
		expectFileFailure(t, defaultServer, readFile(ref(missing, "/files/nope.txt?X-Signature=secret")), http.StatusBadGateway, missing, "404")
		// The query of a pre-signed URL isn't echoed back.
		status, raw := post(t, defaultServer, "/python/execute", readFile(ref(missing, "/files/nope.txt?X-Signature=secret")))
		if status != http.StatusBadGateway || strings.Contains(string(raw), "secret") {
			t.Errorf("status %d, body leaks the query: %s", status, raw)
		}

		wrong := sha(unique("wrong"))
		srv.add("wrong.txt", []byte("something else"))
		expectFileFailure(t, defaultServer, readFile(ref(wrong, "/files/wrong.txt")), http.StatusUnprocessableEntity, wrong, "does not match")

		// A port nothing listens on.
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		addr := l.Addr().String()
		l.Close()
		closed := sha(unique("closed"))
		expectFileFailure(t, defaultServer, readFile(map[string]any{"path": "f", "sha256": closed, "uri": "http://" + addr + "/x"}),
			http.StatusBadGateway, closed, "refused")
	})

	t.Run("allowed prefixes", func(t *testing.T) {
		s, err := startServer(map[string]string{"FILE_URI_ALLOWED_PREFIXES": srv.URL + "/files/ok, " + srv.URL + "/redirect/"})
		if err != nil {
			t.Fatal(err)
		}
		defer s.stop()
		okHash := srv.add("ok/a.txt", unique("ok"))
		mustExecute(t, s, readFile(ref(okHash, "/files/ok/a.txt")))

		for _, path := range []string{"/files/okay.txt", "/files/other.txt"} {
			hash := srv.add(strings.TrimPrefix(path, "/files/"), unique(path))
			expectFileFailure(t, s, readFile(ref(hash, path)), http.StatusUnprocessableEntity, hash, "FILE_URI_ALLOWED_PREFIXES")
		}
		// Redirects are checked too.
		hash := srv.add("elsewhere.txt", unique("elsewhere"))
		expectFileFailure(t, s, readFile(ref(hash, "/redirect/0/elsewhere.txt")), http.StatusUnprocessableEntity, hash, "FILE_URI_ALLOWED_PREFIXES")
	})

	t.Run("private IPs blocked", func(t *testing.T) {
		s, err := startServer(map[string]string{"FILE_URI_BLOCK_PRIVATE_IPS": "on"})
		if err != nil {
			t.Fatal(err)
		}
		defer s.stop()
		hash := srv.add("private.txt", unique("private"))
		expectFileFailure(t, s, readFile(ref(hash, "/files/private.txt")), http.StatusUnprocessableEntity, hash, "non-public")
		// localhost resolves to a loopback address: DNS doesn't get around it.
		uri := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/files/private.txt"
		expectFileFailure(t, s, readFile(map[string]any{"path": "f", "sha256": hash, "uri": uri}), http.StatusUnprocessableEntity, hash, "non-public")
	})
}

func TestFileURIFile(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	// Disabled by default.
	hash := sha(unique("disabled"))
	expectFileFailure(t, defaultServer, readFile(map[string]any{"path": "f", "sha256": hash, "uri": "file:///etc/hostname"}),
		http.StatusUnprocessableEntity, hash, "disabled")

	allowed, outside := t.TempDir(), t.TempDir()
	write := func(dir, name string, content []byte) string {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0644); err != nil {
			t.Fatal(err)
		}
		return sha(content)
	}
	// The sandbox user (and a non-root executor) must be able to read the dirs.
	for _, d := range []string{allowed, outside} {
		_ = os.Chmod(d, 0755)
	}
	s, err := startServer(map[string]string{"FILE_URI_ALLOWED_DIRS": allowed})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()
	ref := func(hash, path string) map[string]any {
		return map[string]any{"path": "f", "sha256": hash, "uri": "file://" + path}
	}

	content := unique("shared storage")
	inside := write(allowed, "data.txt", content)
	if res := mustExecute(t, s, readFile(ref(inside, filepath.Join(allowed, "data.txt")))); res.StdioSets[0][0].Output != string(content) {
		t.Errorf("output = %q", res.StdioSets[0][0].Output)
	}

	secret := write(outside, "secret.txt", unique("secret"))
	expectFileFailure(t, s, readFile(ref(secret, filepath.Join(outside, "secret.txt"))), http.StatusUnprocessableEntity, secret, "FILE_URI_ALLOWED_DIRS")
	expectFileFailure(t, s, readFile(ref(secret, allowed+"/../"+filepath.Base(outside)+"/secret.txt")), http.StatusUnprocessableEntity, secret, "FILE_URI_ALLOWED_DIRS")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(allowed, "link.txt")); err != nil {
		t.Fatal(err)
	}
	expectFileFailure(t, s, readFile(ref(secret, filepath.Join(allowed, "link.txt"))), http.StatusUnprocessableEntity, secret, "FILE_URI_ALLOWED_DIRS")

	if err := os.Mkdir(filepath.Join(allowed, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	dirHash := sha(unique("dir"))
	expectFileFailure(t, s, readFile(ref(dirHash, filepath.Join(allowed, "dir"))), http.StatusUnprocessableEntity, dirHash, "regular file")

	gone := sha(unique("gone"))
	expectFileFailure(t, s, readFile(ref(gone, filepath.Join(allowed, "gone.txt"))), http.StatusBadGateway, gone, "no such file")

	if s, err := startServer(map[string]string{"FILE_URI_ALLOWED_DIRS": "relative/dir"}); err == nil {
		s.stop()
		t.Errorf("a relative FILE_URI_ALLOWED_DIRS entry should stop startup")
	}
}
