// Package files serves the input-file cache (see package filecache):
//
//	PUT  /files/:sha256  upload a file (raw body)
//	HEAD /files/:sha256  check whether a file is cached
package files

import (
	"errors"
	"fmt"
	"net/http"

	"nextgen-ai-executor/executor/src/filecache"
	"nextgen-ai-executor/executor/src/utils/logger"
	"nextgen-ai-executor/executor/src/utils/response"
)

func Register(mux *http.ServeMux) {
	mux.HandleFunc("PUT /files/{sha256}", put)
	mux.HandleFunc("HEAD /files/{sha256}", head)
}

func head(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("sha256")
	if !filecache.ValidHash(hash) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	size, ok := filecache.Has(hash)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("X-File-Size", fmt.Sprint(size))
	w.WriteHeader(http.StatusOK)
}

func put(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("sha256")
	if !filecache.ValidHash(hash) {
		response.Error(w, r, http.StatusBadRequest, "the file name must be the file's SHA-256 hash in lower-case hex")
		return
	}

	maxSize := min(filecache.Config.MaxFileSize, filecache.Config.MaxSize)
	if size, ok := filecache.Has(hash); ok {
		response.JSON(w, r, http.StatusOK, map[string]any{"sha256": hash, "size": size})
		return
	}
	if r.ContentLength > maxSize {
		tooLarge(w, r, maxSize)
		return
	}

	// The body is streamed straight to disk, raw: any Content-Encoding is
	// ignored.
	size, created, err := filecache.Store(hash, r.Body)
	switch {
	case errors.Is(err, filecache.ErrTooLarge):
		tooLarge(w, r, maxSize)
	case errors.Is(err, filecache.ErrHashMismatch):
		response.Error(w, r, http.StatusUnprocessableEntity, "the content's SHA-256 hash does not match the URL")
	case errors.Is(err, filecache.ErrNoSpace):
		logger.Logger.Warn("handlers/files: file cache is full of files in use", "hash", hash)
		response.Error(w, r, http.StatusInsufficientStorage, "the file cache is full of files in use; try again later")
	case err != nil:
		if r.Context().Err() != nil {
			return // the client went away mid-upload
		}
		logger.Logger.Error("handlers/files: failed to store file", "hash", hash, "error", err)
		response.Error(w, r, http.StatusInternalServerError, "internal error")
	default:
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		response.JSON(w, r, status, map[string]any{"sha256": hash, "size": size})
	}
}

func tooLarge(w http.ResponseWriter, r *http.Request, maxSize int64) {
	response.Error(w, r, http.StatusRequestEntityTooLarge, fmt.Sprintf("the file is larger than the maximum of %d bytes", maxSize))
}
