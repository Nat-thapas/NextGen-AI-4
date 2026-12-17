// Package response writes the executor's JSON responses, compressed when the
// client accepts it and RESPONSE_COMPRESSION is on.
package response

import (
	"encoding/json"
	"net/http"
	"strconv"

	"nextgen-ai-executor/executor/src/utils/compression"
	"nextgen-ai-executor/executor/src/utils/logger"
)

// Compression is the response compression level. It is set once at startup.
var Compression = compression.Off

// minCompressSize is the size below which bodies are sent uncompressed:
// compressing them saves next to nothing.
const minCompressSize = 512

// JSON writes v as a JSON response with the given status.
func JSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		logger.Logger.Error("response: failed to encode JSON response", "error", err)
		status, body = http.StatusInternalServerError, []byte(`{"errors":["internal error"],"properties":{}}`)
	}

	h := w.Header()
	h.Set("Content-Type", "application/json")
	if Compression != compression.Off {
		h.Add("Vary", "Accept-Encoding")
		if len(body) >= minCompressSize {
			if coding := compression.Negotiate(r.Header.Get("Accept-Encoding")); coding != "" {
				body = compression.Encode(coding, Compression, body)
				h.Set("Content-Encoding", coding)
			}
		}
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// Error writes an error body with the same shape as validation errors:
// {"errors": [message], "properties": {}}. extra fields are added to the body.
func Error(w http.ResponseWriter, r *http.Request, status int, message string, extra ...map[string]any) {
	body := map[string]any{
		"errors":     []string{message},
		"properties": map[string]any{},
	}
	for _, m := range extra {
		for k, v := range m {
			body[k] = v
		}
	}
	JSON(w, r, status, body)
}
