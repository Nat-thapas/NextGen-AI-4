// Package compression handles the HTTP content codings the executor accepts
// in requests and can send in responses: zstd, br, gzip and deflate.
package compression

import (
	"bytes"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zlib"
	"github.com/klauspost/compress/zstd"
)

// Level is a response compression level (RESPONSE_COMPRESSION).
type Level int

const (
	Off Level = iota
	Default
	BestSpeed
	BestCompression
)

// Levels maps the RESPONSE_COMPRESSION values to levels.
var Levels = map[string]Level{
	"off":              Off,
	"default":          Default,
	"best_speed":       BestSpeed,
	"best_compression": BestCompression,
}

// ErrUnsupported is returned by NewReader for an unknown content coding.
var ErrUnsupported = errors.New("unsupported content coding")

// maxZstdWindow caps the memory a zstd frame can make the decoder allocate.
const maxZstdWindow = 32 << 20

// NewReader returns a reader that decodes r, which is encoded with coding (a
// Content-Encoding value). "" and "identity" return r as is.
func NewReader(coding string, r io.Reader) (io.ReadCloser, error) {
	switch strings.ToLower(strings.TrimSpace(coding)) {
	case "", "identity":
		return io.NopCloser(r), nil
	case "gzip", "x-gzip":
		return gzip.NewReader(r)
	case "deflate": // HTTP's "deflate" is the zlib format
		return zlib.NewReader(r)
	case "br":
		return io.NopCloser(brotli.NewReader(r)), nil
	case "zstd":
		d, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(maxZstdWindow))
		if err != nil {
			return nil, err
		}
		return d.IOReadCloser(), nil
	}
	return nil, ErrUnsupported
}

// preference is the order in which codings are picked for a response.
var preference = []string{"zstd", "br", "gzip", "deflate"}

// Negotiate returns the coding to use for a client that sent acceptEncoding
// (an Accept-Encoding value), or "" to send the response as is. The server's
// preference decides among the codings the client accepts.
func Negotiate(acceptEncoding string) string {
	accepted := map[string]bool{}
	for item := range strings.SplitSeq(acceptEncoding, ",") {
		name, params, _ := strings.Cut(item, ";")
		name = strings.ToLower(strings.TrimSpace(name))
		q := 1.0
		if k, v, ok := strings.Cut(strings.TrimSpace(params), "="); ok && strings.EqualFold(strings.TrimSpace(k), "q") {
			if f, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
				q = f
			}
		}
		if name != "" {
			accepted[name] = q > 0
		}
	}
	for _, c := range preference {
		if ok, listed := accepted[c]; ok || (!listed && accepted["*"]) {
			return c
		}
	}
	return ""
}

// zstdEncoders holds one encoder per level; EncodeAll is safe for concurrent use.
var zstdEncoders sync.Map // Level -> *zstd.Encoder

func zstdEncoder(level Level) *zstd.Encoder {
	if e, ok := zstdEncoders.Load(level); ok {
		return e.(*zstd.Encoder)
	}
	l := map[Level]zstd.EncoderLevel{Default: zstd.SpeedDefault, BestSpeed: zstd.SpeedFastest, BestCompression: zstd.SpeedBestCompression}[level]
	e, _ := zstd.NewWriter(nil, zstd.WithEncoderLevel(l), zstd.WithEncoderConcurrency(1))
	actual, _ := zstdEncoders.LoadOrStore(level, e)
	return actual.(*zstd.Encoder)
}

// Encode compresses data with coding (one that Negotiate returns) at level.
func Encode(coding string, level Level, data []byte) []byte {
	if coding == "zstd" {
		return zstdEncoder(level).EncodeAll(data, make([]byte, 0, len(data)/4))
	}

	var buf bytes.Buffer
	var w io.WriteCloser
	switch coding {
	case "br":
		w = brotli.NewWriterLevel(&buf, map[Level]int{Default: 4, BestSpeed: brotli.BestSpeed, BestCompression: brotli.BestCompression}[level])
	case "gzip":
		w, _ = gzip.NewWriterLevel(&buf, map[Level]int{Default: gzip.DefaultCompression, BestSpeed: gzip.BestSpeed, BestCompression: gzip.BestCompression}[level])
	case "deflate":
		w, _ = zlib.NewWriterLevel(&buf, map[Level]int{Default: zlib.DefaultCompression, BestSpeed: zlib.BestSpeed, BestCompression: zlib.BestCompression}[level])
	default:
		return data
	}
	// Writes to a bytes.Buffer don't fail.
	_, _ = w.Write(data)
	_ = w.Close()
	return buf.Bytes()
}
