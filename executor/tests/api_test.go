package tests

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// request sends a request with the given headers. A nil body sends none; a
// []byte or string body is sent as is, anything else as JSON.
func request(t testing.TB, method, url string, headers map[string]string, body any) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(b)
	case string:
		reader = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	// No transparent gzip, so the tests see the response as sent.
	client := &http.Client{Transport: &authTransport{base: &http.Transport{DisableCompression: true}}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func TestAuth(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	keyFile := filepath.Join(t.TempDir(), "keys")
	fileKey := strings.Repeat("f", 40)
	if err := os.WriteFile(keyFile, []byte("# rotated in 2026\n\n"+fileKey+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := startServer(map[string]string{"API_KEYS_FILE": keyFile})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()

	execute := stdioRequest("print(1)", "high", nil, input(""))
	tests := []struct {
		name   string
		auth   string
		method string
		path   string
		body   any
		want   int
	}{
		{"no key", "none", "POST", "/python/execute", execute, http.StatusUnauthorized},
		{"wrong key", "Bearer " + strings.Repeat("x", 48), "POST", "/python/execute", execute, http.StatusUnauthorized},
		{"basic scheme", "Basic " + testAPIKey, "POST", "/python/execute", execute, http.StatusUnauthorized},
		{"key from API_KEYS", "Bearer " + testAPIKey, "POST", "/python/execute", execute, http.StatusOK},
		{"key from API_KEYS_FILE", "Bearer " + fileKey, "POST", "/python/execute", execute, http.StatusOK},
		{"lower-case scheme", "bearer " + testAPIKey, "POST", "/python/execute", execute, http.StatusOK},
		{"upload without key", "none", "PUT", "/files/" + sha([]byte("x")), "x", http.StatusUnauthorized},
		{"languages without key", "none", "GET", "/languages", nil, http.StatusUnauthorized},
		{"unknown path without key", "none", "GET", "/nope", nil, http.StatusUnauthorized},
		{"health without key", "none", "GET", "/health", nil, http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := request(t, tc.method, s.url+tc.path, map[string]string{"Authorization": tc.auth}, tc.body)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d: %s", resp.StatusCode, tc.want, raw)
			}
			if tc.want == http.StatusUnauthorized && !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("WWW-Authenticate = %q", resp.Header.Get("WWW-Authenticate"))
			}
		})
	}
	if hash := sha([]byte("x")); headFile(t, s, hash).StatusCode != http.StatusNotFound {
		t.Errorf("an unauthenticated upload was stored")
	}
}

func TestAuthConfig(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	for name, env := range map[string]map[string]string{
		"on without keys": {"API_KEYS": ""},
		"short key":       {"API_KEYS": "short"},
		"invalid AUTH":    {"AUTH": "maybe"},
	} {
		t.Run(name, func(t *testing.T) {
			if s, err := startServer(env); err == nil {
				s.stop()
				t.Errorf("the server should refuse to start")
			}
		})
	}

	// AUTH=off ignores the keys.
	s, err := startServer(map[string]string{"AUTH": "off"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()
	if resp, raw := request(t, "GET", s.url+"/languages", map[string]string{"Authorization": "none"}, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("AUTH=off: status = %d: %s", resp.StatusCode, raw)
	}
}

func TestLanguages(t *testing.T) {
	resp, raw := request(t, "GET", defaultServer.url+"/languages", nil, nil)
	var all struct {
		Languages []struct {
			Name     string   `json:"name"`
			Versions []string `json:"versions"`
		} `json:"languages"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &all) != nil || len(all.Languages) != 1 ||
		all.Languages[0].Name != "python" || !strings.Contains(strings.Join(all.Languages[0].Versions, ","), pythonVersion) {
		t.Errorf("GET /languages = %d: %s", resp.StatusCode, raw)
	}

	resp, raw = request(t, "GET", defaultServer.url+"/languages/python", nil, nil)
	var one struct {
		Name     string   `json:"name"`
		Versions []string `json:"versions"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &one) != nil || one.Name != "python" || len(one.Versions) == 0 {
		t.Errorf("GET /languages/python = %d: %s", resp.StatusCode, raw)
	}

	if resp, raw := request(t, "GET", defaultServer.url+"/languages/cobol", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /languages/cobol = %d, want 404: %s", resp.StatusCode, raw)
	}
}

// bigOutput is a request whose response is large enough to be compressed.
func bigOutput() map[string]any {
	return stdioRequest("print('x' * 20000)", "high", nil, input(""))
}

func TestResponseCompression(t *testing.T) {
	if isExternal() {
		t.Skip("needs its own server")
	}
	// Off by default.
	resp, _ := request(t, "POST", defaultServer.url+"/python/execute", map[string]string{"Accept-Encoding": "gzip, br, zstd"}, bigOutput())
	if enc := resp.Header.Get("Content-Encoding"); resp.StatusCode != http.StatusOK || enc != "" {
		t.Errorf("RESPONSE_COMPRESSION=off: status %d, Content-Encoding %q", resp.StatusCode, enc)
	}

	s, err := startServer(map[string]string{"RESPONSE_COMPRESSION": "best_speed"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop()
	for _, enc := range []string{"gzip", "br", "zstd"} {
		resp, raw := request(t, "POST", s.url+"/python/execute", map[string]string{"Accept-Encoding": enc}, bigOutput())
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != enc || len(raw) > 5000 {
			t.Errorf("%s: status %d, Content-Encoding %q, %d bytes", enc, resp.StatusCode, resp.Header.Get("Content-Encoding"), len(raw))
		}
	}
	resp, raw := request(t, "POST", s.url+"/python/execute", map[string]string{"Accept-Encoding": "gzip"}, bigOutput())
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	var res response
	if err := json.Unmarshal(plain, &res); err != nil || len(res.StdioSets[0][0].Output) != 20001 {
		t.Errorf("decompressed response: %v: %.200s", err, plain)
	}

	if s, err := startServer(map[string]string{"RESPONSE_COMPRESSION": "fast"}); err == nil {
		s.stop()
		t.Errorf("an invalid RESPONSE_COMPRESSION should stop startup")
	}
}

func TestRequestDecompression(t *testing.T) {
	raw, _ := json.Marshal(stdioRequest("print(input())", "high", nil, input("compressed\n")))
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(raw)
	_ = zw.Close()

	resp, body := request(t, "POST", defaultServer.url+"/python/execute", map[string]string{"Content-Encoding": "gzip"}, buf.Bytes())
	var res response
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &res) != nil || res.StdioSets[0][0].Output != "compressed\n" {
		t.Errorf("gzip request: status %d: %s", resp.StatusCode, body)
	}

	if resp, body := request(t, "POST", defaultServer.url+"/python/execute", map[string]string{"Content-Encoding": "snappy"}, raw); resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Errorf("unknown encoding: status %d, want 415: %s", resp.StatusCode, body)
	}
}

func TestDefaultBodyLimit(t *testing.T) {
	if isExternal() {
		t.Skip("depends on the server's MAX_REQUEST_BODY_SIZE")
	}
	// 6 MiB is over the old 4 MiB default and under the new 16 MiB one.
	submission := "print(1)\n# " + strings.Repeat("x", 6<<20)
	res := mustExecute(t, defaultServer, stdioRequest(submission, "high", nil, input("")))
	if res.StdioSets[0][0].Status != "OK" {
		t.Errorf("6 MiB request: %+v", res.StdioSets[0][0].Status)
	}

	huge := stdioRequest("# "+strings.Repeat("x", 17<<20), "high", nil, input(""))
	if status, raw := post(t, defaultServer, "/python/execute", huge); status != http.StatusRequestEntityTooLarge {
		t.Errorf("17 MiB request: status = %d, want 413: %.200s", status, raw)
	}
}
