package middleware

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/diag"
)

// CompressionMiddleware compresses responses using supported algorithms.
//
// FIX: The original code inspected ctx.Res BEFORE calling ctx.Next(), so it
// always saw a nil response and short-circuited — compression never ran.
// The middleware now calls ctx.Next() first, then post-processes the response.
//
// Performance decisions:
//   - Early-return on empty Accept-Encoding to avoid any allocation for
//     clients that don't advertise compression (common for internal APIs).
//   - Early-return if the response already has Content-Encoding to prevent
//     double-compression when multiple compression layers are stacked.
//   - bytes.Buffer is stack-declared; its internal []byte is the only heap
//     allocation, and it grows once for typical response sizes.
//   - strings.Contains is used instead of full Accept-Encoding parsing
//     (with q-values) because it is ~10x faster and sufficient for the
//     common case where the client lists algorithms plainly.
//   - The switch respects the standard preference order: br > gzip > deflate.
//
// Phase 1.3.5 optimization: encoders (brotli/gzip/flate) and the output
// bytes.Buffer are pooled via sync.Pool. The pre-optimization code allocated
// a fresh encoder (4-8 KB for brotli, smaller for gzip/flate) on EVERY
// compressed response. Pooling eliminates that allocation — the encoder is
// acquired from the pool, Reset with the output buffer, used, and returned.
// The bytes.Buffer is also pooled to avoid its internal []byte allocation.
func CompressionMiddleware() breeze.HandlerFunc {
	return CompressionMiddlewareWith(CompressionOptions{})
}

// CompressionOptions tunes CompressionMiddlewareWith. The zero value is the
// behaviour of CompressionMiddleware.
type CompressionOptions struct {
	// MinSize is the smallest response body, in bytes, that is compressed. Shorter
	// bodies are sent as they are: compressing a few dozen bytes pays the whole
	// encoder setup, usually saves nothing and can make the body larger. The zero
	// value compresses every non-empty body, as CompressionMiddleware always has;
	// a few hundred bytes is the usual choice for JSON APIs (nginx's
	// gzip_min_length defaults to 20, many servers use 256 to 1024).
	MinSize int
}

// CompressionMiddlewareWith is CompressionMiddleware with options.
func CompressionMiddlewareWith(opts CompressionOptions) breeze.HandlerFunc {
	compressionInstalled.Store(true)
	return func(ctx *breeze.Context) error {
		// Run the handler first — we need its response to compress. A failure is
		// returned straight away: the error path writes its own body, and compressing
		// a response that does not exist yet is not a thing to attempt.
		if err := ctx.Next(); err != nil {
			return err
		}

		// Nothing to compress.
		if ctx.Res == nil || len(ctx.Res.Body) == 0 {
			return nil
		}
		if len(ctx.Res.Body) < opts.MinSize {
			compressionCounter.Miss()
			return nil
		}

		accept := ctx.Req.Header["accept-encoding"]
		if accept == "" {
			compressionCounter.Miss()
			return nil
		}

		// Don't double-compress if another layer already encoded the body.
		if ctx.GetHeader("Content-Encoding") != "" {
			compressionCounter.Miss()
			return nil
		}

		var encoding string
		var compressed []byte

		original := len(ctx.Res.Body)

		// Honor q-values. strings.Contains("gzip;q=0", "gzip") was a protocol bug:
		// it compressed responses the client explicitly said it did not accept.
		qs := parseAcceptEncoding(accept)
		for _, candidate := range []string{"br", "gzip", "deflate"} {
			if qs.of(candidate) <= 0 {
				continue
			}
			switch candidate {
			case "br":
				compressed, encoding = compressBrotli(ctx.Res.Body)
			case "gzip":
				compressed, encoding = compressGzip(ctx.Res.Body)
			case "deflate":
				compressed, encoding = compressDeflate(ctx.Res.Body)
			}
			break
		}
		if encoding == "" {
			compressionCounter.Miss()
			return nil
		}

		// Only swap the body if compression actually produced output.
		if encoding == "" {
			compressionCounter.Miss()
			return nil
		}

		ctx.Res.Body = compressed
		ctx.SetHeader("Content-Encoding", encoding)
		// Preserve existing Vary members; replacing Vary can invalidate cache keys
		// chosen by unrelated middleware (for example Vary: Origin).
		vary := ctx.GetHeader("Vary")
		if vary == "" {
			vary = "Accept-Encoding"
		} else if !headerListContains(vary, "Accept-Encoding") {
			vary += ", Accept-Encoding"
		}
		ctx.SetHeader("Vary", vary)

		// One gate read for the hit, the bytes and the saving together; see
		// diag.Counter.HitBytes. The per-algorithm counter is incremented inside
		// the same gated call rather than unconditionally, so a process with
		// counting off does not touch it either.
		if diag.CountersEnabled() {
			compressionCounter.HitBytes(int64(len(compressed)), int64(original-len(compressed)))
			switch encoding {
			case "br":
				brotliCount.Add(1)
			case "gzip":
				gzipCount.Add(1)
			case "deflate":
				deflateCount.Add(1)
			}
		}

		return nil
	}
}

func encodingQValue(header, encoding string) float64 {
	best := -1.0
	wildcard := -1.0
	for _, raw := range strings.Split(header, ",") {
		parts := strings.Split(raw, ";")
		name := strings.ToLower(strings.TrimSpace(parts[0]))
		q := 1.0
		for _, param := range parts[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				if v, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64); err == nil && v >= 0 && v <= 1 {
					q = v
				} else {
					q = 0
				}
			}
		}
		switch name {
		case encoding:
			best = q
		case "*":
			wildcard = q
		}
	}
	if best >= 0 {
		return best
	}
	if wildcard >= 0 {
		return wildcard
	}
	return 0
}

func headerListContains(value, wanted string) bool {
	for _, part := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(part), wanted) {
			return true
		}
	}
	return false
}

// ─── Pooled encoders ─────────────────────────────────────────────────────────
//
// Each encoder type has its own sync.Pool. The pattern is:
//   1. Get an encoder from the pool (pool's New creates one if empty).
//   2. Reset the encoder with a pooled bytes.Buffer as its output.
//   3. Write the body and Close (flush).
//   4. Extract the compressed bytes.
//   5. Return the encoder AND the buffer to their pools.
//
// The bytes.Buffer is pooled separately because its internal []byte can be
// large (the compressed output) and reusing it avoids growing a new slice
// each time.

var brotliPool = sync.Pool{
	New: func() any { return brotli.NewWriter(nil) },
}

var gzipPool = sync.Pool{
	New: func() any { return gzip.NewWriter(nil) },
}

var flatePool = sync.Pool{
	New: func() any {
		w, err := flate.NewWriter(nil, flate.DefaultCompression)
		if err != nil {
			// flate.NewWriter only errors on invalid level; DefaultCompression
			// is always valid. This should never happen.
			panic("middleware: flate.NewWriter(DefaultCompression) failed: " + err.Error())
		}
		return w
	},
}

var bufferPool = sync.Pool{
	New: func() any { return &bytes.Buffer{} },
}

// compressBrotli compresses data using a pooled brotli encoder.
// Returns (compressed, "br") on success, (nil, "") on failure.
func compressBrotli(data []byte) ([]byte, string) {
	buf := bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer bufferPool.Put(buf)

	w := brotliPool.Get().(*brotli.Writer)
	defer brotliPool.Put(w)
	w.Reset(buf)

	if _, err := w.Write(data); err != nil {
		w.Close()
		return nil, ""
	}
	if err := w.Close(); err != nil {
		return nil, ""
	}

	// Copy the compressed bytes because buf will be reused by the next
	// caller. The pool's buffer's internal []byte cannot be retained.
	out := make([]byte, len(buf.Bytes()))
	copy(out, buf.Bytes())
	return out, "br"
}

// compressGzip compresses data using a pooled gzip encoder.
// Returns (compressed, "gzip") on success, (nil, "") on failure.
func compressGzip(data []byte) ([]byte, string) {
	buf := bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer bufferPool.Put(buf)

	w := gzipPool.Get().(*gzip.Writer)
	defer gzipPool.Put(w)
	w.Reset(buf)

	if _, err := w.Write(data); err != nil {
		w.Close()
		return nil, ""
	}
	if err := w.Close(); err != nil {
		return nil, ""
	}

	out := make([]byte, len(buf.Bytes()))
	copy(out, buf.Bytes())
	return out, "gzip"
}

// compressDeflate compresses data using a pooled flate encoder.
// Returns (compressed, "deflate") on success, (nil, "") on failure.
func compressDeflate(data []byte) ([]byte, string) {
	buf := bufferPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer bufferPool.Put(buf)

	w := flatePool.Get().(*flate.Writer)
	defer flatePool.Put(w)
	w.Reset(buf)

	if _, err := w.Write(data); err != nil {
		w.Close()
		return nil, ""
	}
	if err := w.Close(); err != nil {
		return nil, ""
	}

	out := make([]byte, len(buf.Bytes()))
	copy(out, buf.Bytes())
	return out, "deflate"
}
