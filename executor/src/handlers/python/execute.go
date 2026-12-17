package python

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Oudwins/zog"
	"github.com/Oudwins/zog/parsers/zjson"
	"golang.org/x/sync/errgroup"

	"nextgen-ai-executor/executor/src/sandbox"
	"nextgen-ai-executor/executor/src/utils/compression"
	"nextgen-ai-executor/executor/src/utils/logger"
	"nextgen-ai-executor/executor/src/utils/response"
)

// execution holds the state of a single /python/execute request.
//
// Every set, batch or case runs as its own goroutine and writes its results
// straight into its own slots of result, so no locking is needed.
type execution struct {
	data       ExecData
	pythonPath string
	env        map[string]string
	unitEnv    map[string]string // env plus unitEnvVars, for unit sets
	result     ExecResult
}

// matplotlibCacheFiles lists the pre-built matplotlib cache files to copy
// into every sandbox (see ConfigPath.MatplotlibCache). It is read once.
var matplotlibCacheFiles = sync.OnceValue(func() map[string]sandbox.ExecFilePath {
	files := map[string]sandbox.ExecFilePath{}
	if Config.Path.MatplotlibCache == "" {
		return files
	}
	entries, err := os.ReadDir(Config.Path.MatplotlibCache)
	if err != nil {
		logger.Logger.Warn("handlers/python: failed to read matplotlib cache directory", "error", err, "path", Config.Path.MatplotlibCache)
		return files
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() {
			files[path.Join(matplotlibConfigDir, entry.Name())] = sandbox.ExecFilePath{
				Path: filepath.Join(Config.Path.MatplotlibCache, entry.Name()),
				Perm: 0644,
			}
		}
	}
	return files
})

// inputPaths returns the files to copy into every sandbox, plus extra.
func inputPaths(extra map[string]sandbox.ExecFilePath) map[string]sandbox.ExecFilePath {
	paths := maps.Clone(matplotlibCacheFiles())
	maps.Copy(paths, extra)
	return paths
}

// errBodyTooLarge is returned by readBody when the body, as sent or decoded,
// is larger than the limit.
var errBodyTooLarge = errors.New("request body too large")

// readBody reads the request body, decoding its Content-Encoding. Both the
// body as sent and the decoded body are limited to limit bytes.
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.ContentLength > limit {
		return nil, errBodyTooLarge
	}
	raw := http.MaxBytesReader(w, r.Body, limit)
	body, err := decodeBody(r.Header.Get("Content-Encoding"), raw, limit)
	if err == nil {
		// Read the body as sent to its end, past the end of the encoded
		// data: only then does the server notice a client disconnecting.
		_, err = io.Copy(io.Discard, raw)
	}
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		err = errBodyTooLarge
	}
	return body, err
}

func decodeBody(coding string, r io.Reader, limit int64) ([]byte, error) {
	decoded, err := compression.NewReader(coding, r)
	if err != nil {
		return nil, err
	}
	defer decoded.Close()
	body, err := io.ReadAll(io.LimitReader(decoded, limit+1))
	if err == nil && int64(len(body)) > limit {
		err = errBodyTooLarge
	}
	return body, err
}

func (h *Handler) execute(w http.ResponseWriter, r *http.Request) {
	h.inflight.Add(1)
	defer h.inflight.Done()

	body, err := readBody(w, r, h.maxBodySize)
	switch {
	case errors.Is(err, errBodyTooLarge):
		response.Error(w, r, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("the request body is larger than the maximum of %d bytes", h.maxBodySize))
		return
	case errors.Is(err, compression.ErrUnsupported):
		response.Error(w, r, http.StatusUnsupportedMediaType, "unsupported Content-Encoding; use gzip, br, deflate or zstd")
		return
	case err != nil:
		response.Error(w, r, http.StatusBadRequest, fmt.Sprintf("failed to read the request body: %v", err))
		return
	}

	input, issue := zjson.Decode(bytes.NewReader(body))
	if issue != nil {
		response.Error(w, r, http.StatusBadRequest, fmt.Sprintf("JSON parse error: %s", issue.Err.Error()))
		return
	}
	data := ExecData{}
	if errs := ExecDataSchema.Parse(input, &data); errs != nil {
		defer zog.Issues.Collect(errs)
		response.JSON(w, r, http.StatusUnprocessableEntity, zog.Issues.Treeify(errs))
		return
	}
	if errs := data.finishLimits(); len(errs) > 0 {
		response.JSON(w, r, http.StatusUnprocessableEntity, zog.Issues.Treeify(errs))
		return
	}

	// The request's context is cancelled when the client goes away or when a
	// shutdown times out (it derives from h.baseCtx). Either stops the work.
	reqCtx := r.Context()

	// Pin the input files so they stay in the cache until the request is done,
	// adding the missing ones from their base64 data or URI first.
	if sources := data.fileSources(); len(sources) > 0 {
		release, ok := acquireFiles(w, r, sources)
		if !ok {
			return
		}
		defer release()
	}

	e := newExecution(data)

	// The first fatal error (no box available, shutdown or the client going
	// away) cancels ctx, which stops every other sandbox of this request.
	g, ctx := errgroup.WithContext(reqCtx)
	e.schedule(ctx, g)

	if err := g.Wait(); err != nil {
		switch {
		case errors.Is(err, sandbox.ErrNoBoxAvailable):
			logger.Logger.Warn("handlers/python: no sandbox box available, rejecting request", "timeout", sandbox.Config.Timeout.BoxWait)
			response.Error(w, r, http.StatusServiceUnavailable,
				fmt.Sprintf("no sandbox became available within %s; try again later", sandbox.Config.Timeout.BoxWait))
		case h.baseCtx.Err() != nil:
			response.Error(w, r, http.StatusServiceUnavailable, "the executor is shutting down")
		case reqCtx.Err() != nil:
			logger.Logger.Info("handlers/python: the client went away; its execution was stopped")
		default:
			logger.Logger.Error("handlers/python: execution failed", "error", err)
			response.Error(w, r, http.StatusInternalServerError, "internal error")
		}
		return
	}

	response.JSON(w, r, http.StatusOK, e.result)
}

func newExecution(data ExecData) *execution {
	e := &execution{
		data:       data,
		pythonPath: strings.ReplaceAll(Config.Path.Python, "{version}", data.Version),
		result: ExecResult{
			StdioSets: make([][]ExecResultOutput, len(data.StdioSets)),
			UnitSets:  make([][]ExecResultTest, len(data.UnitSets)),
		},
	}
	for i, set := range data.StdioSets {
		e.result.StdioSets[i] = make([]ExecResultOutput, len(set.Cases))
	}
	for i, set := range data.UnitSets {
		e.result.UnitSets[i] = make([]ExecResultTest, len(set.Cases))
	}

	e.env = maps.Clone(sandboxEnv)
	if data.ColoredDiagnostics {
		maps.Copy(e.env, map[string]string{"PYTHON_COLORS": "1", "PY_COLORS": "1", "FORCE_COLOR": "1", "PY_FORCE_COLOR": "1"})
	} else {
		maps.Copy(e.env, map[string]string{"PYTHON_COLORS": "0", "PY_COLORS": "0", "NO_COLOR": "1"})
	}
	e.unitEnv = maps.Clone(e.env)
	maps.Copy(e.unitEnv, unitEnvVars)
	return e
}

// schedule starts a goroutine for every unit of work in the request.
func (e *execution) schedule(ctx context.Context, g *errgroup.Group) {
	for setIdx, set := range e.data.StdioSets {
		set.Limit = withAutoWall(set.Limit)
		switch set.IsolationLevel {
		case "medium":
			for start, end := range batches(len(set.Cases)) {
				g.Go(func() error { return e.runStdioBatch(ctx, setIdx, set, start, end) })
			}
		case "high", "extra_high":
			forkServer := set.IsolationLevel == "high"
			for caseIdx := range set.Cases {
				g.Go(func() error { return e.runStdioCase(ctx, setIdx, caseIdx, set, set.Cases[caseIdx], forkServer) })
			}
		}
	}

	for setIdx, set := range e.data.UnitSets {
		set.Limit = withAutoWall(set.Limit)
		switch set.IsolationLevel {
		case "low":
			if len(set.Cases) > 0 {
				g.Go(func() error { return e.runUnitSet(ctx, setIdx, set) })
			}
		case "medium":
			for start, end := range batches(len(set.Cases)) {
				g.Go(func() error { return e.runUnitBatch(ctx, setIdx, set, start, end) })
			}
		case "high", "extra_high":
			forkServer := set.IsolationLevel == "high"
			for caseIdx := range set.Cases {
				g.Go(func() error { return e.runUnitCase(ctx, setIdx, caseIdx, set, set.Cases[caseIdx], forkServer) })
			}
		}
	}
}

// batches yields [start, end) ranges of at most Config.BatchSize cases.
func batches(n int) func(yield func(int, int) bool) {
	return func(yield func(int, int) bool) {
		for start := 0; start < n; start += Config.BatchSize {
			if !yield(start, min(start+Config.BatchSize, n)) {
				return
			}
		}
	}
}

// isFatal reports whether a sandbox error should abort the whole request
// rather than be reported as an internal error for the affected cases.
func isFatal(ctx context.Context, err error) bool {
	return errors.Is(err, sandbox.ErrNoBoxAvailable) || ctx.Err() != nil
}
