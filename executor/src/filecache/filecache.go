// Package filecache is a content-addressed store for input files.
//
// Clients upload a file once (Store) and then refer to it by its SHA-256 hash.
// Requests pin the files they use (Acquire, or StoreAcquire for files they
// bring along) so that they can't be evicted while being used by sandboxes. When the cache is full, the least recently used
// unpinned files are deleted to make room.
//
// The cache index is kept in memory and rebuilt from the directory at startup,
// using each file's modification time as its last use (Acquire updates it).
//
// Cached files are bind-mounted read-only into sandboxes, so they are
// world-readable (0444): the sandbox user must be able to read them.
package filecache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"nextgen-ai-executor/executor/src/utils/logger"
)

var (
	// ErrTooLarge is returned by Store when the file is larger than
	// Config.MaxFileSize (or Config.MaxSize).
	ErrTooLarge = errors.New("file is too large")
	// ErrHashMismatch is returned by Store when the content doesn't match the hash.
	ErrHashMismatch = errors.New("content does not match the hash")
	// ErrNoSpace is returned by Store when the file doesn't fit even after
	// evicting every file that isn't in use.
	ErrNoSpace = errors.New("not enough space in the file cache")
)

var hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// filePerm is the mode of cached files: read-only and readable by the sandbox
// user, through the read-only bind mounts.
const filePerm = 0444

// ValidHash reports whether s is a lower-case hex SHA-256 hash.
func ValidHash(s string) bool { return hashPattern.MatchString(s) }

type entry struct {
	size     int64
	lastUsed time.Time
	pins     int
}

var (
	mu      sync.Mutex
	entries = map[string]*entry{}
	total   int64
)

// TempDir is a scratch directory inside the cache directory (on the same
// filesystem), cleared at startup. Uploads in progress are written here.
func TempDir() string { return filepath.Join(Config.Path, ".tmp") }

// Path returns the path of a cached file. The file only exists while the
// hash is cached; hold a lease from Acquire while using it.
func Path(hash string) string { return filepath.Join(Config.Path, hash) }

// Init creates the cache directory and loads the files already in it. It must
// be called once before the other functions.
func Init() error {
	// Files are bind-mounted with isolate's --dir=<in>=<out>:<options>.
	if strings.ContainsAny(Config.Path, ":=") {
		return fmt.Errorf("file cache path %q must not contain ':' or '='", Config.Path)
	}
	if err := os.MkdirAll(Config.Path, 0750); err != nil {
		return fmt.Errorf("failed to create file cache directory at %s: %w", Config.Path, err)
	}
	// Leftovers of uploads interrupted by a restart.
	if err := os.RemoveAll(TempDir()); err != nil {
		return fmt.Errorf("failed to clean up file cache temp directory at %s: %w", TempDir(), err)
	}
	if err := os.Mkdir(TempDir(), 0750); err != nil {
		return fmt.Errorf("failed to create file cache temp directory at %s: %w", TempDir(), err)
	}

	dirEntries, err := os.ReadDir(Config.Path)
	if err != nil {
		return fmt.Errorf("failed to read file cache directory at %s: %w", Config.Path, err)
	}

	mu.Lock()
	defer mu.Unlock()
	entries = map[string]*entry{}
	total = 0
	for _, de := range dirEntries {
		if de.Name() == ".tmp" {
			continue
		}
		info, err := de.Info()
		if err != nil || !de.Type().IsRegular() || !ValidHash(de.Name()) {
			logger.Logger.Warn("filecache: ignoring unexpected entry in cache directory", "name", de.Name())
			continue
		}
		// Caches written by older versions used 0640.
		if info.Mode().Perm() != filePerm {
			if err := os.Chmod(Path(de.Name()), filePerm); err != nil {
				return fmt.Errorf("failed to chmod cached file %s: %w", de.Name(), err)
			}
		}
		entries[de.Name()] = &entry{size: info.Size(), lastUsed: info.ModTime()}
		total += info.Size()
	}

	// The size limit may have been lowered since the files were stored.
	evictLocked(0)
	logger.Logger.Info("filecache: loaded", "path", Config.Path, "files", len(entries), "size", total, "maxSize", Config.MaxSize)
	return nil
}

// Has reports whether a file is cached.
func Has(hash string) (size int64, ok bool) {
	mu.Lock()
	defer mu.Unlock()
	e, ok := entries[hash]
	if !ok {
		return 0, false
	}
	return e.size, true
}

// Acquire pins the given files that are cached so they can't be evicted, and
// marks them as used. The hashes that are not cached are returned in missing
// (sorted, without duplicates). Call release once the pinned files are no
// longer needed; it is never nil.
func Acquire(hashes []string) (release func(), missing []string) {
	unique := slices.Clone(hashes)
	slices.Sort(unique)
	unique = slices.Compact(unique)

	now := time.Now()
	var pinned []string
	mu.Lock()
	for _, h := range unique {
		e, ok := entries[h]
		if !ok {
			missing = append(missing, h)
			continue
		}
		e.pins++
		e.lastUsed = now
		pinned = append(pinned, h)
	}
	mu.Unlock()

	// Persist the last use for restarts. Best-effort.
	for _, h := range pinned {
		if err := os.Chtimes(Path(h), time.Time{}, now); err != nil {
			logger.Logger.Warn("filecache: failed to update modification time", "hash", h, "error", err)
		}
	}

	return releaser(pinned), missing
}

// releaser returns a function that unpins the given files once.
func releaser(hashes []string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			defer mu.Unlock()
			for _, h := range hashes {
				if e, ok := entries[h]; ok {
					e.pins--
				}
			}
		})
	}
}

// Store reads a file from r, checks that its SHA-256 is hash, and adds it to
// the cache. created is false if the file was already cached; r is then not
// read at all.
func Store(hash string, r io.Reader) (size int64, created bool, err error) {
	size, created, _, err = store(hash, r, false)
	return size, created, err
}

// StoreAcquire is Store, but also pins the file (as Acquire does) in the same
// step, so it can't be evicted before it is used. On success, call release
// once the file is no longer needed.
func StoreAcquire(hash string, r io.Reader) (size int64, created bool, release func(), err error) {
	return store(hash, r, true)
}

func store(hash string, r io.Reader, pin bool) (size int64, created bool, release func(), err error) {
	if size, ok := touch(hash, pin); ok {
		return size, false, pinRelease(hash, pin), nil
	}

	maxSize := min(Config.MaxFileSize, Config.MaxSize)

	tmp, err := os.CreateTemp(TempDir(), "upload-*")
	if err != nil {
		return 0, false, nil, fmt.Errorf("failed to create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	keep := false
	defer func() {
		if !keep {
			if err := os.Remove(tmpPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				logger.Logger.Warn("filecache: failed to delete temp file", "path", tmpPath, "error", err)
			}
		}
	}()

	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(r, maxSize+1))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return 0, false, nil, fmt.Errorf("failed to receive file: %w", err)
	}
	if n > maxSize {
		return 0, false, nil, ErrTooLarge
	}
	if hex.EncodeToString(hasher.Sum(nil)) != hash {
		return 0, false, nil, ErrHashMismatch
	}
	if err := os.Chmod(tmpPath, filePerm); err != nil {
		return 0, false, nil, fmt.Errorf("failed to chmod temp file: %w", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if e, ok := entries[hash]; ok {
		// Another upload of the same file finished first.
		e.lastUsed = time.Now()
		if pin {
			e.pins++
		}
		return e.size, false, pinRelease(hash, pin), nil
	}
	if !evictLocked(n) {
		return 0, false, nil, ErrNoSpace
	}
	if err := os.Rename(tmpPath, Path(hash)); err != nil {
		return 0, false, nil, fmt.Errorf("failed to move file into the cache: %w", err)
	}
	keep = true
	e := &entry{size: n, lastUsed: time.Now()}
	if pin {
		e.pins = 1
	}
	entries[hash] = e
	total += n
	logger.Logger.Debug("filecache: stored file", "hash", hash, "size", n, "total", total)
	return n, true, pinRelease(hash, pin), nil
}

// touch marks a cached file as used, pins it if pin is set, and returns its
// size.
func touch(hash string, pin bool) (int64, bool) {
	mu.Lock()
	defer mu.Unlock()
	e, ok := entries[hash]
	if !ok {
		return 0, false
	}
	e.lastUsed = time.Now()
	if pin {
		e.pins++
	}
	return e.size, true
}

// pinRelease returns the release function for a file pinned by store, or nil
// if pin is false.
func pinRelease(hash string, pin bool) func() {
	if !pin {
		return nil
	}
	return releaser([]string{hash})
}

// evictLocked deletes the least recently used unpinned files until another
// `needed` bytes fit within Config.MaxSize. It reports whether they fit. The
// caller must hold mu.
func evictLocked(needed int64) bool {
	if total+needed <= Config.MaxSize {
		return true
	}

	type candidate struct {
		hash string
		e    *entry
	}
	var candidates []candidate
	for h, e := range entries {
		if e.pins == 0 {
			candidates = append(candidates, candidate{h, e})
		}
	}
	slices.SortFunc(candidates, func(a, b candidate) int { return a.e.lastUsed.Compare(b.e.lastUsed) })

	// Only evict if that actually makes enough room.
	var freeable int64
	for _, c := range candidates {
		freeable += c.e.size
	}
	if total-freeable+needed > Config.MaxSize {
		return false
	}

	for _, c := range candidates {
		if total+needed <= Config.MaxSize {
			break
		}
		if err := os.Remove(Path(c.hash)); err != nil && !errors.Is(err, os.ErrNotExist) {
			logger.Logger.Warn("filecache: failed to delete evicted file", "hash", c.hash, "error", err)
			continue
		}
		delete(entries, c.hash)
		total -= c.e.size
		logger.Logger.Info("filecache: evicted file", "hash", c.hash, "size", c.e.size, "lastUsed", c.e.lastUsed)
	}
	return total+needed <= Config.MaxSize
}
