package python

import (
	"context"
	"net/http"
	"sync"
)

// Handler serves the Python execution endpoints.
type Handler struct {
	// baseCtx is cancelled when the server is shutting down and in-flight
	// executions should be aborted. Request contexts derive from it (see
	// http.Server.BaseContext), so this only tells a shutdown apart from a
	// client that went away.
	baseCtx context.Context
	// maxBodySize limits the body of /python/execute, as sent and decoded.
	maxBodySize int64
	inflight    sync.WaitGroup
}

func NewHandler(baseCtx context.Context, maxBodySize int64) *Handler {
	return &Handler{baseCtx: baseCtx, maxBodySize: maxBodySize}
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /python/execute", h.execute)
}

// Wait blocks until every in-flight execution has finished and cleaned up
// its sandboxes.
func (h *Handler) Wait() {
	h.inflight.Wait()
}
