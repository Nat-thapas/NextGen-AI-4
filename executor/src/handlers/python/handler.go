package python

import (
	"context"
	"sync"

	"github.com/gofiber/fiber/v3"
)

// Handler serves the Python execution endpoints.
type Handler struct {
	// baseCtx is cancelled when the server is shutting down and in-flight
	// executions should be aborted.
	baseCtx  context.Context
	inflight sync.WaitGroup
}

func NewHandler(baseCtx context.Context) *Handler {
	return &Handler{baseCtx: baseCtx}
}

func (h *Handler) Register(app *fiber.App) {
	python := app.Group("/python")
	python.Post("/execute", h.execute)
}

// Wait blocks until every in-flight execution has finished and cleaned up
// its sandboxes.
func (h *Handler) Wait() {
	h.inflight.Wait()
}
