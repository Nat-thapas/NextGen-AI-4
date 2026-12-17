package python

import (
	"errors"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"nextgen-ai-executor/executor/src/filecache"
	"nextgen-ai-executor/executor/src/filesource"
	"nextgen-ai-executor/executor/src/sandbox"
	"nextgen-ai-executor/executor/src/utils/logger"
	"nextgen-ai-executor/executor/src/utils/response"
)

// Input files (see ExecFile) come from the file cache (added from the
// request's base64 data or URIs first if needed, see acquireFiles) and are put
// into each case's working directory:
//
//   - high isolation: the box itself (/box), next to submission.py;
//   - medium and low isolation: cases/<i> inside the box, one directory per
//     case of the batch or set. Every case gets its own directory, even
//     without input files, and runs (or, for unit tests, its test runs) with
//     it as the working directory.
//
// How depends on Config.InputFileMode:
//
//   - mount (default): each file is bind-mounted read-only from the cache, one
//     mount per file and case (sandbox.ExecOptions.ReadOnlyFiles). Nothing is
//     copied, and the program can't change, replace or delete the files. This
//     binds files with isolate's directory rules, which isolate documents for
//     directories only; CheckInputFileMounts verifies it works at startup.
//   - copy: each distinct file is copied into the box once and hard-linked for
//     the other cases of the box, with mode 0444. Copies use box space, and
//     with isolate in setuid mode (executor not root), box files belong to the
//     sandbox user, so a program can chmod a copy and change it, for every
//     case of its medium batch.
//
// The working directories are writable in both modes.

// copiedFilePerm is the mode of copied input files. Copies within a box are
// hard links, so they must not be writable.
const copiedFilePerm = 0444

// caseDir is the working directory of case i of a medium batch or low set,
// relative to the box.
func caseDir(i int) string { return "cases/" + strconv.Itoa(i) }

// mergeFiles returns a set's files plus a case's files. A case's file replaces
// the set's file with the same path.
func mergeFiles(setFiles []ExecFile, caseFiles []ExecFile) []ExecFile {
	if len(caseFiles) == 0 {
		return setFiles
	}
	if len(setFiles) == 0 {
		return caseFiles
	}
	merged := make([]ExecFile, 0, len(setFiles)+len(caseFiles))
	overridden := make(map[string]bool, len(caseFiles))
	for _, f := range caseFiles {
		overridden[f.Path] = true
	}
	for _, f := range setFiles {
		if !overridden[f.Path] {
			merged = append(merged, f)
		}
	}
	return append(merged, caseFiles...)
}

// fileSources returns every input file in the request by hash, with where to
// get it if it isn't cached (empty if the request doesn't say). When a hash
// is listed several times, inline data is preferred over a URI.
func (d *ExecData) fileSources() map[string]filesource.Source {
	sources := map[string]filesource.Source{}
	add := func(files []ExecFile) {
		for _, f := range files {
			src := sources[f.Sha256]
			switch {
			case f.Base64 != "":
				src = filesource.Source{Base64: f.Base64}
			case f.URI != "" && src.Base64 == "" && src.URI == "":
				src = filesource.Source{URI: f.URI}
			}
			sources[f.Sha256] = src
		}
	}
	for _, set := range d.StdioSets {
		add(set.Files)
		for _, c := range set.Cases {
			add(c.Files)
		}
	}
	for _, set := range d.UnitSets {
		add(set.Files)
		for _, c := range set.Cases {
			add(c.Files)
		}
	}
	return sources
}

// emptyFileHash is the SHA-256 of an empty file. An empty file can't be given
// as base64 (an empty base64 means none), so it is added without a source.
const emptyFileHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// fileFetchConcurrency is the number of files of one request fetched at once.
const fileFetchConcurrency = 8

// fileFailure is an entry of the "failed" list of an error response.
type fileFailure struct {
	Sha256 string `json:"sha256"`
	Error  string `json:"error"`
}

// acquireFiles pins every input file of the request in the cache, fetching
// the ones that aren't cached from their sources first. On success, call
// release once the request is done. Otherwise it writes the error response
// (unless the client went away) and returns ok false.
func acquireFiles(w http.ResponseWriter, r *http.Request, sources map[string]filesource.Source) (release func(), ok bool) {
	ctx := r.Context()
	releaseCached, missing := filecache.Acquire(slices.Collect(maps.Keys(sources)))

	var noSource []string
	for _, h := range missing {
		if sources[h] == (filesource.Source{}) && h != emptyFileHash {
			noSource = append(noSource, h)
		}
	}
	if len(noSource) > 0 {
		releaseCached()
		response.Error(w, r, http.StatusConflict,
			"some input files are not in the file cache and have no base64 or uri; upload them with PUT /files/<sha256> and retry",
			map[string]any{"missing": noSource})
		return nil, false
	}
	if len(missing) == 0 {
		return releaseCached, true
	}

	releases := make([]func(), len(missing))
	errs := make([]error, len(missing))
	var wg sync.WaitGroup
	sem := make(chan struct{}, fileFetchConcurrency)
	for i, h := range missing {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			if h == emptyFileHash && sources[h] == (filesource.Source{}) {
				_, _, releases[i], errs[i] = filecache.StoreAcquire(h, strings.NewReader(""))
				return
			}
			releases[i], errs[i] = filesource.Fetch(ctx, h, sources[h])
		})
	}
	wg.Wait()

	releaseAll := func() {
		releaseCached()
		for _, r := range releases {
			if r != nil {
				r()
			}
		}
	}

	var failed []fileFailure
	kinds := map[filesource.Kind]bool{}
	for i, err := range errs {
		if err == nil {
			continue
		}
		kind := filesource.KindInternal
		var fetchErr *filesource.Error
		if errors.As(err, &fetchErr) {
			kind = fetchErr.Kind
		}
		kinds[kind] = true
		if kind == filesource.KindInternal {
			logger.Logger.Error("handlers/python: failed to add an input file to the cache", "hash", missing[i], "error", err)
			err = errors.New("internal error")
		}
		failed = append(failed, fileFailure{Sha256: missing[i], Error: err.Error()})
	}
	if len(failed) == 0 {
		return releaseAll, true
	}
	releaseAll()
	if ctx.Err() != nil {
		return nil, false // the client went away, or the server is shutting down
	}

	// The most actionable status wins: fix the request first, retrying won't help.
	var status int
	var message string
	switch {
	case kinds[filesource.KindInternal]:
		status, message = http.StatusInternalServerError, "internal error"
	case kinds[filesource.KindInvalid]:
		status, message = http.StatusUnprocessableEntity, "some input files could not be added to the file cache"
	case kinds[filesource.KindNoSpace]:
		status, message = http.StatusInsufficientStorage, "the file cache is full of files in use; try again later"
	default:
		status, message = http.StatusBadGateway, "some input files could not be fetched from their uri"
	}
	response.Error(w, r, status, message, map[string]any{"failed": failed})
	return nil, false
}

// boxFiles collects the input files and working directories of one sandbox.
type boxFiles struct {
	dirs  []string
	files map[string]string // path in the box -> cached file
}

func newBoxFiles() *boxFiles {
	return &boxFiles{files: map[string]string{}}
}

// add puts files into dir (relative to the box; "" is the box itself). A
// non-empty dir is created even if there are no files.
func (b *boxFiles) add(dir string, files []ExecFile) {
	if dir != "" {
		b.dirs = append(b.dirs, dir)
	}
	for _, f := range files {
		b.files[path.Join(dir, f.Path)] = filecache.Path(f.Sha256)
	}
}

// apply adds the collected directories and files to options, as mounts or
// copies depending on Config.InputFileMode. InputFilePaths must be set.
func (b *boxFiles) apply(options *sandbox.ExecOptions) {
	options.Dirs = append(options.Dirs, b.dirs...)
	if len(b.files) == 0 {
		return
	}

	if Config.InputFileMode == InputFileModeCopy {
		// Copy each cached file once (sorted, so the copy is always made at
		// the same path), then hard-link it for its other uses.
		copied := map[string]string{} // cached file -> its copy in the box
		options.InputFileLinks = map[string]string{}
		for _, name := range slices.Sorted(maps.Keys(b.files)) {
			source := b.files[name]
			if first, ok := copied[source]; ok {
				options.InputFileLinks[name] = first
				continue
			}
			copied[source] = name
			options.InputFilePaths[name] = sandbox.ExecFilePath{Path: source, Perm: copiedFilePerm}
		}
		return
	}

	options.ReadOnlyFiles = maps.Clone(b.files)
}
