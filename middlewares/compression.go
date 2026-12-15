package middleware

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"io"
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
	// value compresses every non-empty body that compression makes smaller (a body
	// that would come out the same size or larger is always sent as it is); a few
	// hundred bytes is the usual choice for JSON APIs (nginx's gzip_min_length
	// defaults to 20, many servers use 256 to 1024).
	MinSize int

	// Skip, when set, is called with the finished response and may return true to
	// leave it uncompressed: a path whose bodies are already compressed in a way
	// the content type does not show, a streaming endpoint, a response a proxy in
	// front compresses itself. It is called only for responses that would otherwise
	// be compressed.
	Skip func(ctx *breeze.Context) bool

	// BrotliLevel, GzipLevel and DeflateLevel trade speed for size. Zero is the
	// library default, which is 6 for all three. Brotli accepts 1–11 and gzip/deflate
	// 1–9; a value outside the range uses the default.
	//
	// On a 120 KB JSON body (measured here, one core) brotli at level 4 takes about
	// half the time of level 6 for output about 9% larger, and level 2 a third of the
	// time for about 9% larger; gzip at level 1 takes about half the time of level 6
	// for output about a third larger. A service that is CPU-bound on compressing
	// responses built per request should look here first. Small bodies are dominated
	// by the encoder's fixed setup cost, and the level hardly matters.
	BrotliLevel, GzipLevel, DeflateLevel int
}

// CompressionMiddlewareWith is CompressionMiddleware with options.
//
// A response is compressed when all of the following hold, and otherwise sent
// untouched:
//
//   - it has a body at least MinSize bytes long;
//   - the client's Accept-Encoding allows br, gzip or deflate (q=0 refuses one);
//   - it is not already encoded, partial (206 or Content-Range), body-less
//     (1xx, 204, 205, 304) or marked Cache-Control: no-transform;
//   - its Content-Type is not one that is already compressed — images other than
//     SVG, audio, video, archives, PDF and fonts, where the encoder spends its time
//     and the result is the same size or larger;
//   - Skip, if set, does not veto it;
//   - the compressed body is actually smaller.
//
// The encoding is the one the client rates highest; among equals br is preferred to
// gzip and gzip to deflate.
func CompressionMiddlewareWith(opts CompressionOptions) breeze.HandlerFunc {
	compressionInstalled.Store(true)
	enc := newEncoders(opts)
	return func(ctx *breeze.Context) error {
		// Run the handler first — we need its response to compress. A failure is
		// returned straight away: the error path writes its own body, and compressing
		// a response that does not exist yet is not a thing to attempt.
		if err := ctx.Next(); err != nil {
			return err
		}

		// Nothing to compress.
		res := ctx.Res
		if res == nil || len(res.Body) == 0 {
			return nil
		}
		if len(res.Body) < opts.MinSize {
			compressionCounter.Miss()
			return nil
		}

		accept := ctx.Req.Header["accept-encoding"]
		if accept == "" {
			compressionCounter.Miss()
			return nil
		}

		if notCompressible(ctx, res, &opts) {
			compressionCounter.Miss()
			return nil
		}

		// Honor q-values. strings.Contains("gzip;q=0", "gzip") was a protocol bug:
		// it compressed responses the client explicitly said it did not accept.
		encoding := chooseEncoding(parseAcceptEncoding(accept))
		if encoding == "" {
			compressionCounter.Miss()
			return nil
		}

		original := len(res.Body)
		compressed := enc.compress(encoding, res.Body)
		// An encoder that failed, or one that made the body no smaller, is not worth
		// sending: the client would pay the decode and the wire would carry the same
		// bytes or more, plus a Content-Encoding header.
		if len(compressed) == 0 || len(compressed) >= original {
			compressionCounter.Miss()
			return nil
		}

		res.Body = compressed
		ctx.SetHeader("Content-Encoding", encoding)
		// Preserve existing Vary members; replacing Vary can invalidate cache keys
		// chosen by unrelated middleware (for example Vary: Origin).
		addVary(ctx, "Accept-Encoding")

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

// chooseEncoding picks the encoding the client rates highest. Ties go to the server's
// preference, br then gzip then deflate, because the comparison is strict and
// evaluated in that order. "" means the client accepts none of the three.
func chooseEncoding(q acceptQ) string {
	best, bestQ := "", 0.0
	if q.br > bestQ {
		best, bestQ = "br", q.br
	}
	if q.gzip > bestQ {
		best, bestQ = "gzip", q.gzip
	}
	if q.deflate > bestQ {
		best = "deflate"
	}
	return best
}

// notCompressible reports whether a finished response should be sent as it is.
func notCompressible(ctx *breeze.Context, res *breeze.HTTPResponse, opts *CompressionOptions) bool {
	switch s := res.Status; {
	case s >= 100 && s < 200, s == 204, s == 205, s == 304:
		return true // no body to compress
	case s == 206:
		return true // a part of a representation: compressing it would corrupt the range
	}
	// Don't double-compress if another layer already encoded the body.
	if ctx.GetHeader("Content-Encoding") != "" || ctx.GetHeader("Content-Range") != "" {
		return true
	}
	if cc := ctx.GetHeader("Cache-Control"); cc != "" && headerHasToken(cc, "no-transform") {
		return true
	}
	if incompressibleType(ctx.GetHeader("Content-Type")) {
		return true
	}
	return opts.Skip != nil && opts.Skip(ctx)
}

// incompressibleType reports whether a Content-Type names a format that is already
// compressed. Anything it does not recognise — including no Content-Type at all — is
// compressed, as it always was; a wrong "compress" costs some CPU, a wrong "skip"
// costs bandwidth for every client forever.
func incompressibleType(contentType string) bool {
	ct := contentType
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = ct[:i]
	}
	ct = strings.TrimSpace(ct)
	if ct == "" {
		return false
	}
	// The overwhelming majority of responses: stop at the first byte.
	switch ct[0] {
	case 't', 'T': // text/…
		return false
	}
	if strings.HasPrefix(ct, "application/json") {
		return false
	}

	if hasPrefixFold(ct, "image/") {
		switch {
		case strings.EqualFold(ct, "image/svg+xml"), strings.EqualFold(ct, "image/bmp"),
			strings.EqualFold(ct, "image/x-icon"), strings.EqualFold(ct, "image/vnd.microsoft.icon"),
			strings.EqualFold(ct, "image/tiff"), strings.EqualFold(ct, "image/x-ms-bmp"):
			return false // uncompressed or text formats
		}
		return true
	}
	if hasPrefixFold(ct, "video/") || hasPrefixFold(ct, "audio/") {
		return true
	}
	for _, t := range alreadyCompressedTypes {
		if strings.EqualFold(ct, t) {
			return true
		}
	}
	return false
}

var alreadyCompressedTypes = [...]string{
	"application/zip", "application/gzip", "application/x-gzip", "application/x-bzip2",
	"application/x-xz", "application/zstd", "application/x-7z-compressed",
	"application/x-rar-compressed", "application/vnd.rar", "application/x-tar-gz",
	"application/pdf", "application/java-archive",
	"font/woff", "font/woff2", "application/font-woff", "application/font-woff2",
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// headerHasToken reports whether the comma-separated header value lists token (for a
// Cache-Control directive, the name before any "=value"), ignoring case. It does not
// allocate.
func headerHasToken(list, token string) bool {
	for len(list) > 0 {
		var item string
		if i := strings.IndexByte(list, ','); i >= 0 {
			item, list = list[:i], list[i+1:]
		} else {
			item, list = list, ""
		}
		if i := strings.IndexByte(item, '='); i >= 0 {
			item = item[:i]
		}
		if strings.EqualFold(strings.TrimSpace(item), token) {
			return true
		}
	}
	return false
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

// encoder is the part of brotli.Writer, gzip.Writer and zlib.Writer the pool code uses.
type encoder interface {
	io.WriteCloser
	Reset(io.Writer)
}

const (
	defaultBrotliLevel = 6 // brotli.DefaultCompression
	defaultGzipLevel   = gzip.DefaultCompression
	defaultFlateLevel  = zlib.DefaultCompression
)

var brotliPool = sync.Pool{
	New: func() any { return brotli.NewWriterLevel(nil, defaultBrotliLevel) },
}

var gzipPool = sync.Pool{
	New: func() any { return gzip.NewWriter(nil) },
}

// flatePool holds zlib writers. HTTP's "deflate" content coding is the zlib format
// (RFC 1950), a two-byte header and a checksum around the raw DEFLATE stream; this
// pool used to hold raw flate writers, which strict clients (Java's Inflater, .NET's
// ZLibStream, older browsers) cannot decode. Clients that accepted raw DEFLATE
// accept the zlib form too, so nothing that worked stops working.
var flatePool = sync.Pool{
	New: func() any { return zlib.NewWriter(nil) },
}

var bufferPool = sync.Pool{
	New: func() any { return &bytes.Buffer{} },
}

// maxPooledBuffer is the largest output buffer kept in the pool. A response of a few
// megabytes would otherwise leave a buffer that size behind for every encoder to carry
// for the life of the process.
const maxPooledBuffer = 1 << 20

// encoders are the pools one middleware instance compresses with. An instance that
// keeps the default levels shares the package pools; one that sets a level gets pools
// of its own, since an encoder's level is fixed when it is built.
type encoders struct {
	brotli, gzip, deflate *sync.Pool
}

var defaultEncoders = &encoders{brotli: &brotliPool, gzip: &gzipPool, deflate: &flatePool}

func newEncoders(o CompressionOptions) *encoders {
	e := *defaultEncoders
	if l := o.BrotliLevel; l >= 1 && l <= 11 && l != defaultBrotliLevel {
		e.brotli = &sync.Pool{New: func() any { return brotli.NewWriterLevel(nil, l) }}
	}
	if l := o.GzipLevel; l >= 1 && l <= 9 && l != 6 {
		e.gzip = &sync.Pool{New: func() any {
			w, err := gzip.NewWriterLevel(nil, l)
			if err != nil {
				return gzip.NewWriter(nil) // unreachable: the level was range-checked
			}
			return w
		}}
	}
	if l := o.DeflateLevel; l >= 1 && l <= 9 && l != 6 {
		e.deflate = &sync.Pool{New: func() any {
			w, err := zlib.NewWriterLevel(nil, l)
			if err != nil {
				return zlib.NewWriter(nil) // unreachable: the level was range-checked
			}
			return w
		}}
	}
	return &e
}

// compress encodes data as the named coding, or returns nil if the encoder failed.
func (e *encoders) compress(encoding string, data []byte) []byte {
	switch encoding {
	case "br":
		return encodeWith(e.brotli, data)
	case "gzip":
		return encodeWith(e.gzip, data)
	case "deflate":
		return encodeWith(e.deflate, data)
	}
	return nil
}

// encodeWith compresses data with an encoder from pool, through a pooled buffer.
func encodeWith(pool *sync.Pool, data []byte) []byte {
	buf := bufferPool.Get().(*bytes.Buffer)
	buf.Reset()

	w := pool.Get().(encoder)
	w.Reset(buf)
	_, werr := w.Write(data)
	cerr := w.Close()
	pool.Put(w)

	var out []byte
	if werr == nil && cerr == nil {
		// Copy the compressed bytes because buf will be reused by the next caller.
		// The pool's buffer's internal []byte cannot be retained.
		out = make([]byte, buf.Len())
		copy(out, buf.Bytes())
	}
	if buf.Cap() <= maxPooledBuffer {
		bufferPool.Put(buf)
	}
	return out
}

// compressBrotli, compressGzip and compressDeflate are the default-level encoders as
// plain functions, for callers (and tests) that want one coding without a middleware.
// They return (compressed, coding), or (nil, "") if the encoder failed.
func compressBrotli(data []byte) ([]byte, string) { return withCoding(defaultEncoders, "br", data) }
func compressGzip(data []byte) ([]byte, string)   { return withCoding(defaultEncoders, "gzip", data) }
func compressDeflate(data []byte) ([]byte, string) {
	return withCoding(defaultEncoders, "deflate", data)
}

func withCoding(e *encoders, coding string, data []byte) ([]byte, string) {
	if out := e.compress(coding, data); out != nil {
		return out, coding
	}
	return nil, ""
}
