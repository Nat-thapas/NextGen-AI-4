// Package files serves the input-file cache (see package filecache):
//
//	PUT  /files/:sha256  upload a file (raw body)
//	HEAD /files/:sha256  check whether a file is cached
package files

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gofiber/fiber/v3"

	"nextgen-ai-executor/executor/src/filecache"
	"nextgen-ai-executor/executor/src/utils/logger"
	"nextgen-ai-executor/executor/src/utils/response"
)

func Register(app *fiber.App) {
	files := app.Group("/files")
	files.Put("/:sha256", put)
	files.Head("/:sha256", head)
}

func head(c fiber.Ctx) error {
	// Copied: Fiber reuses the memory behind Params after the handler returns.
	hash := strings.Clone(c.Params("sha256"))
	if !filecache.ValidHash(hash) {
		return c.SendStatus(fiber.StatusBadRequest)
	}
	size, ok := filecache.Has(hash)
	if !ok {
		return c.SendStatus(fiber.StatusNotFound)
	}
	c.Set("X-File-Size", fmt.Sprint(size))
	return c.SendStatus(fiber.StatusOK)
}

func put(c fiber.Ctx) error {
	hash := strings.Clone(c.Params("sha256")) // kept as a cache key; see head
	if !filecache.ValidHash(hash) {
		return response.Error(c, fiber.StatusBadRequest, "the file name must be the file's SHA-256 hash in lower-case hex")
	}

	maxSize := min(filecache.Config.MaxFileSize, filecache.Config.MaxSize)
	if size, ok := filecache.Has(hash); ok {
		return c.Status(fiber.StatusOK).JSON(fiber.Map{"sha256": hash, "size": size})
	}
	if length := c.Request().Header.ContentLength(); length > 0 && int64(length) > maxSize {
		return tooLarge(c, maxSize)
	}

	// The body is streamed straight to disk (StreamRequestBody); small bodies
	// may already be buffered. Read it raw, ignoring any Content-Encoding.
	var body io.Reader = c.Request().BodyStream()
	if body == nil {
		body = bytes.NewReader(c.Request().Body())
	}

	size, created, err := filecache.Store(hash, body)
	switch {
	case errors.Is(err, filecache.ErrTooLarge):
		return tooLarge(c, maxSize)
	case errors.Is(err, filecache.ErrHashMismatch):
		return response.Error(c, fiber.StatusUnprocessableEntity, "the content's SHA-256 hash does not match the URL")
	case errors.Is(err, filecache.ErrNoSpace):
		logger.Logger.Warn("handlers/files: file cache is full of files in use", "hash", hash)
		return response.Error(c, fiber.StatusInsufficientStorage, "the file cache is full of files in use; try again later")
	case err != nil:
		logger.Logger.Error("handlers/files: failed to store file", "hash", hash, "error", err)
		return response.Error(c, fiber.StatusInternalServerError, "internal error")
	}

	status := fiber.StatusOK
	if created {
		status = fiber.StatusCreated
	}
	return c.Status(status).JSON(fiber.Map{"sha256": hash, "size": size})
}

func tooLarge(c fiber.Ctx, maxSize int64) error {
	return response.Error(c, fiber.StatusRequestEntityTooLarge, fmt.Sprintf("the file is larger than the maximum of %d bytes", maxSize))
}
