package filesource

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nextgen-ai-executor/executor/src/utils/env"
)

// maxRedirects is the number of HTTP redirects followed when fetching a file.
const maxRedirects = 5

// prefix is an entry of FILE_URI_ALLOWED_PREFIXES.
type prefix struct {
	scheme string
	host   string // lower-case, with the port if any
	path   string // escaped path; "" matches every path
}

type ConfigType struct {
	// AllowedDirs are the directories file:// URIs may point into (resolved,
	// without symlinks). Empty disables file:// URIs.
	AllowedDirs []string
	// AllowedPrefixes are the URL prefixes http(s):// URIs must start with.
	// Empty allows every http(s) URL.
	AllowedPrefixes []prefix
	// BlockPrivateIPs rejects http(s) connections to loopback, private,
	// link-local and other non-public addresses.
	BlockPrivateIPs bool
	// Timeout bounds fetching a single file from a URI.
	Timeout time.Duration
}

var Config ConfigType

// Init reads the configuration. It must be called once before Fetch.
func Init() error {
	Config = ConfigType{
		BlockPrivateIPs: env.GetMappedEnvWithDefault("FILE_URI_BLOCK_PRIVATE_IPS", false, map[string]bool{"on": true, "off": false}),
		Timeout:         env.GetDurationEnvWithDefault("FILE_FETCH_TIMEOUT", 60*time.Second),
	}

	for _, dir := range splitList(os.Getenv("FILE_URI_ALLOWED_DIRS")) {
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("FILE_URI_ALLOWED_DIRS: %q is not an absolute path", dir)
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return fmt.Errorf("FILE_URI_ALLOWED_DIRS: %w", err)
		}
		if info, err := os.Stat(resolved); err != nil || !info.IsDir() {
			return fmt.Errorf("FILE_URI_ALLOWED_DIRS: %q is not a directory", dir)
		}
		Config.AllowedDirs = append(Config.AllowedDirs, resolved)
	}

	for _, raw := range splitList(os.Getenv("FILE_URI_ALLOWED_PREFIXES")) {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("FILE_URI_ALLOWED_PREFIXES: %q must be an http:// or https:// URL with a host, optionally a path, and nothing else", raw)
		}
		Config.AllowedPrefixes = append(Config.AllowedPrefixes, prefix{
			scheme: u.Scheme,
			host:   strings.ToLower(u.Host),
			path:   u.EscapedPath(),
		})
	}
	return nil
}

func splitList(s string) []string {
	var items []string
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}
