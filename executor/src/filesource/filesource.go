// Package filesource adds input files to the file cache from the sources a
// request can give with a file: inline base64 data, or a file:// or
// http(s):// URI.
//
// file:// URIs may only point into FILE_URI_ALLOWED_DIRS (none by default,
// which disables them): the executor usually runs as root, and the files end
// up readable by submissions. http(s):// URIs may be restricted to
// FILE_URI_ALLOWED_PREFIXES, and connections to non-public addresses can be
// blocked (FILE_URI_BLOCK_PRIVATE_IPS). The URLs are meant to be public or
// pre-signed: no credentials or extra headers are sent.
package filesource

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/singleflight"

	"nextgen-ai-executor/executor/src/filecache"
)

// Kind classifies a fetch error.
type Kind int

const (
	// KindInvalid: the request is at fault (invalid base64 or URI, a URI that
	// isn't allowed, content that doesn't match the hash or is too large).
	KindInvalid Kind = iota
	// KindUpstream: the source failed (unreachable, non-200 answer, timeout,
	// unreadable file).
	KindUpstream
	// KindNoSpace: the file cache is full of files in use.
	KindNoSpace
	// KindInternal: the executor itself failed.
	KindInternal
)

// Error is returned by Fetch.
type Error struct {
	Kind Kind
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

func newError(kind Kind, format string, args ...any) *Error {
	return &Error{Kind: kind, Err: fmt.Errorf(format, args...)}
}

// Source is where to get a file that isn't cached. Exactly one field is set.
type Source struct {
	Base64 string
	URI    string
}

// Fetch adds the file with the given hash to the cache from src, unless it is
// already cached, and pins it (see filecache.StoreAcquire). On success, call
// release once the file is no longer needed. Errors are *Error.
func Fetch(ctx context.Context, hash string, src Source) (release func(), err error) {
	if src.Base64 != "" {
		r := &trackingReader{r: base64.NewDecoder(base64.StdEncoding, strings.NewReader(src.Base64))}
		_, _, release, err := filecache.StoreAcquire(hash, r)
		if err != nil {
			return nil, classify(err, r, KindInvalid, "invalid base64 data")
		}
		return release, nil
	}
	return fetchURI(ctx, hash, src.URI)
}

// downloads deduplicates concurrent fetches of the same file from the same URI
// (e.g. many requests for a new test set arriving at once).
var downloads singleflight.Group

func fetchURI(ctx context.Context, hash, uri string) (func(), error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, newError(KindInvalid, "invalid URI: %v", err)
	}
	if u.Scheme != "file" && u.Scheme != "http" && u.Scheme != "https" {
		return nil, newError(KindInvalid, "unsupported URI scheme %q (use file, http or https)", u.Scheme)
	}

	// The shared download only stores the file; each caller pins it
	// afterwards. A file evicted in between is fetched again.
	for range 3 {
		_, err, _ := downloads.Do(hash+"\x00"+uri, func() (any, error) {
			if _, ok := filecache.Has(hash); ok {
				return nil, nil
			}
			if u.Scheme == "file" {
				return nil, storeFile(hash, u)
			}
			return nil, storeHTTP(ctx, hash, u)
		})
		if err != nil {
			return nil, err
		}
		if release, missing := filecache.Acquire([]string{hash}); len(missing) == 0 {
			return release, nil
		} else {
			release()
		}
	}
	return nil, newError(KindNoSpace, "the file was evicted from the cache before it could be used; try again later")
}

// ---------------------------------------------------------------------------
// file://

func storeFile(hash string, u *url.URL) error {
	if u.Host != "" && u.Host != "localhost" {
		return newError(KindInvalid, "file:// URIs must not name a host other than localhost")
	}
	if len(Config.AllowedDirs) == 0 {
		return newError(KindInvalid, "file:// URIs are disabled on this executor (FILE_URI_ALLOWED_DIRS is empty)")
	}
	if !filepath.IsAbs(u.Path) {
		return newError(KindInvalid, "file:// URIs must have an absolute path")
	}

	// Resolve symlinks and .. first, so that the allowed directories can't be
	// escaped through them...
	resolved, err := filepath.EvalSymlinks(filepath.Clean(u.Path))
	if err != nil {
		return newError(KindUpstream, "failed to open %s: %v", u.Path, unwrapPathError(err))
	}
	dir, rel, ok := allowedDir(resolved)
	if !ok {
		return newError(KindInvalid, "%s is not inside a directory allowed by FILE_URI_ALLOWED_DIRS", u.Path)
	}

	// ...then open it through os.Root, which also refuses to leave dir, in
	// case a symlink changed in the meantime. O_NONBLOCK keeps a FIFO from
	// blocking the open; it is rejected below.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return newError(KindUpstream, "failed to open %s: %v", u.Path, unwrapPathError(err))
	}
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	root.Close()
	if err != nil {
		return newError(KindUpstream, "failed to open %s: %v", u.Path, unwrapPathError(err))
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return newError(KindUpstream, "failed to stat %s: %v", u.Path, unwrapPathError(err))
	}
	if !info.Mode().IsRegular() {
		return newError(KindInvalid, "%s is not a regular file", u.Path)
	}
	if maxSize := maxFileSize(); info.Size() > maxSize {
		return tooLarge(maxSize)
	}

	r := &trackingReader{r: f}
	if _, _, err := filecache.Store(hash, r); err != nil {
		return classify(err, r, KindUpstream, "failed to read "+u.Path)
	}
	return nil
}

// allowedDir returns the allowed directory containing the resolved path, and
// the path relative to it.
func allowedDir(resolved string) (dir, rel string, ok bool) {
	for _, dir := range Config.AllowedDirs {
		rel, err := filepath.Rel(dir, resolved)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, "../") {
			return dir, rel, true
		}
	}
	return "", "", false
}

func unwrapPathError(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}

// ---------------------------------------------------------------------------
// http(s)://

// errBlockedAddress is returned when dialing a non-public address while
// Config.BlockPrivateIPs is on.
var errBlockedAddress = errors.New("connections to non-public addresses are blocked (FILE_URI_BLOCK_PRIVATE_IPS)")

var httpClient = &http.Client{
	Transport: newTransport(),
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		return checkHTTPURL(req.URL)
	},
}

func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{
		Timeout: 30 * time.Second,
		// Control runs for every address actually dialed (after DNS
		// resolution, so DNS can't be used to get around the check). With a
		// proxy configured (HTTP_PROXY and so on), that's the proxy.
		Control: func(_, address string, _ syscall.RawConn) error {
			if !Config.BlockPrivateIPs {
				return nil
			}
			addrPort, err := netip.ParseAddrPort(address)
			if err != nil || !isPublic(addrPort.Addr()) {
				return errBlockedAddress
			}
			return nil
		},
	}
	t.DialContext = dialer.DialContext
	return t
}

// nonPublic are ranges that netip.Addr's methods don't already exclude.
var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),      // "this network"
	netip.MustParsePrefix("100.64.0.0/10"),  // carrier-grade NAT
	netip.MustParsePrefix("192.0.0.0/24"),   // IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"),  // benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),    // reserved, broadcast
	netip.MustParsePrefix("64:ff9b::/96"),   // NAT64, may embed a private IPv4 address
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use NAT64
	netip.MustParsePrefix("2002::/16"),      // 6to4, may embed a private IPv4 address
	netip.MustParsePrefix("2001::/32"),      // Teredo
	netip.MustParsePrefix("2001:db8::/32"),  // documentation
}

// isPublic reports whether ip is a public unicast address: not loopback,
// private, link-local (which includes cloud metadata at 169.254.169.254),
// multicast, unspecified or otherwise reserved.
func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range nonPublic {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// checkHTTPURL checks an http(s) URL (also each redirect) against
// Config.AllowedPrefixes.
func checkHTTPURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return newError(KindInvalid, "unsupported URI scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return newError(KindInvalid, "the URI has no host")
	}
	if len(Config.AllowedPrefixes) == 0 {
		return nil
	}
	host, path := strings.ToLower(u.Host), u.EscapedPath()
	for _, p := range Config.AllowedPrefixes {
		if u.Scheme != p.scheme || host != p.host || !strings.HasPrefix(path, p.path) {
			continue
		}
		// A prefix path that doesn't end with "/" only matches whole segments:
		// /bucket matches /bucket and /bucket/x, not /bucket-other.
		if p.path == "" || strings.HasSuffix(p.path, "/") || len(path) == len(p.path) || path[len(p.path)] == '/' {
			return nil
		}
	}
	return newError(KindInvalid, "%s://%s%s is not allowed by FILE_URI_ALLOWED_PREFIXES", u.Scheme, u.Host, path)
}

func storeHTTP(ctx context.Context, hash string, u *url.URL) error {
	if err := checkHTTPURL(u); err != nil {
		return err
	}
	// Redacted: pre-signed URLs carry credentials in the query.
	where := u.Redacted()
	if u.RawQuery != "" {
		where = strings.SplitN(where, "?", 2)[0] + "?..."
	}

	ctx, cancel := context.WithTimeout(ctx, Config.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return newError(KindInvalid, "invalid URI: %v", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		var fetchErr *Error
		switch {
		case errors.As(err, &fetchErr): // from CheckRedirect
			return fetchErr
		case errors.Is(err, errBlockedAddress):
			return newError(KindInvalid, "failed to fetch %s: %v", where, errBlockedAddress)
		case errors.Is(err, context.DeadlineExceeded):
			return newError(KindUpstream, "failed to fetch %s: timed out after %s", where, Config.Timeout)
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return newError(KindUpstream, "failed to fetch %s: %v", where, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return newError(KindUpstream, "failed to fetch %s: the server answered %s", where, resp.Status)
	}
	if maxSize := maxFileSize(); resp.ContentLength > maxSize {
		return tooLarge(maxSize)
	}

	r := &trackingReader{r: resp.Body}
	if _, _, err := filecache.Store(hash, r); err != nil {
		if r.err != nil && errors.Is(r.err, context.DeadlineExceeded) {
			return newError(KindUpstream, "failed to fetch %s: timed out after %s", where, Config.Timeout)
		}
		return classify(err, r, KindUpstream, "failed to fetch "+where)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Helpers

func maxFileSize() int64 { return min(filecache.Config.MaxFileSize, filecache.Config.MaxSize) }

func tooLarge(maxSize int64) *Error {
	return newError(KindInvalid, "the file is larger than the maximum of %d bytes", maxSize)
}

// trackingReader records the first read error of the source, to tell source
// errors apart from the cache's own errors.
type trackingReader struct {
	r   io.Reader
	err error
}

func (t *trackingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF && t.err == nil {
		t.err = err
	}
	return n, err
}

// classify turns a filecache.Store error into an *Error. Errors of the source
// reader r get sourceKind and the message prefix what.
func classify(err error, r *trackingReader, sourceKind Kind, what string) *Error {
	switch {
	case errors.Is(err, filecache.ErrTooLarge):
		return tooLarge(maxFileSize())
	case errors.Is(err, filecache.ErrHashMismatch):
		return newError(KindInvalid, "the content's SHA-256 hash does not match sha256")
	case errors.Is(err, filecache.ErrNoSpace):
		return newError(KindNoSpace, "the file cache is full of files in use; try again later")
	case r.err != nil:
		return newError(sourceKind, "%s: %v", what, r.err)
	default:
		return &Error{Kind: KindInternal, Err: err}
	}
}
