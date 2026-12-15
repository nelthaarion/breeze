package middleware

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"io"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/nelthaarion/breeze/v2"
)

// compressible is a body that every encoder shrinks a lot.
var compressible = []byte(strings.Repeat(`{"id":1234,"name":"example","tags":["a","b","c"]}`, 40))

// compressRequest runs one GET with the given Accept-Encoding through the middleware and
// a handler that writes body with the given status and extra headers.
func compressRequest(t *testing.T, mw breeze.HandlerFunc, accept string, status int, body []byte, headers map[string]string, hdr map[string]string) *breeze.Context {
	t.Helper()
	req := map[string]string{}
	if accept != "" {
		req["accept-encoding"] = accept
	}
	for k, v := range hdr {
		req[k] = v
	}
	ctx, err := serve(mw, breeze.GET, "/data", req, func(c *breeze.Context) error {
		c.Status(status)
		for k, v := range headers {
			c.SetHeader(k, v)
		}
		c.Res.Body = body
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return ctx
}

func decode(t *testing.T, coding string, body []byte) []byte {
	t.Helper()
	var r io.Reader
	var err error
	switch coding {
	case "gzip":
		r, err = gzip.NewReader(bytes.NewReader(body))
	case "br":
		r = brotli.NewReader(bytes.NewReader(body))
	case "deflate":
		r, err = zlib.NewReader(bytes.NewReader(body))
	default:
		t.Fatalf("unknown coding %q", coding)
	}
	if err != nil {
		t.Fatalf("%s: %v", coding, err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("%s: %v", coding, err)
	}
	return out
}

func TestCompressionEncodesAndRoundTrips(t *testing.T) {
	mw := CompressionMiddleware()
	for accept, want := range map[string]string{"br": "br", "gzip": "gzip", "deflate": "deflate", "gzip, deflate, br": "br"} {
		ctx := compressRequest(t, mw, accept, 200, compressible, map[string]string{"Content-Type": "application/json"}, nil)
		if got := ctx.GetHeader("Content-Encoding"); got != want {
			t.Errorf("Accept-Encoding %q: Content-Encoding = %q, want %q", accept, got, want)
			continue
		}
		if len(ctx.Res.Body) >= len(compressible) {
			t.Errorf("%s: body did not shrink: %d >= %d", want, len(ctx.Res.Body), len(compressible))
		}
		if got := decode(t, want, ctx.Res.Body); !bytes.Equal(got, compressible) {
			t.Errorf("%s: round trip differs", want)
		}
		if ctx.GetHeader("Vary") != "Accept-Encoding" {
			t.Errorf("%s: Vary = %q", want, ctx.GetHeader("Vary"))
		}
	}
}

func TestCompressionDeflateIsTheZlibFormat(t *testing.T) {
	// RFC 9110: the "deflate" content coding is the zlib format of RFC 1950. A raw
	// DEFLATE stream is what this middleware sent before, and strict clients reject it.
	ctx := compressRequest(t, CompressionMiddleware(), "deflate", 200, compressible, nil, nil)
	b := ctx.Res.Body
	if len(b) < 2 || b[0]&0x0f != 8 || (uint(b[0])<<8|uint(b[1]))%31 != 0 {
		t.Fatalf("body does not start with a valid zlib header: % x", b[:min(len(b), 4)])
	}
}

func TestCompressionHonoursTheClientsRanking(t *testing.T) {
	mw := CompressionMiddleware()
	for _, c := range []struct{ accept, want string }{
		{"br;q=0.4, gzip;q=0.9", "gzip"},             // the client prefers gzip
		{"gzip;q=0.4, br;q=0.9, deflate", "deflate"}, // deflate is q=1
		{"br, gzip", "br"},                           // a tie goes to the server's preference
		{"gzip, deflate", "gzip"},
		{"*;q=0.5, gzip;q=0.1", "br"},            // br via the wildcard outranks the explicit gzip
		{"br;q=0, gzip;q=0, deflate", "deflate"}, // refused codings are never used
	} {
		ctx := compressRequest(t, mw, c.accept, 200, compressible, nil, nil)
		if got := ctx.GetHeader("Content-Encoding"); got != c.want {
			t.Errorf("Accept-Encoding %q: chose %q, want %q", c.accept, got, c.want)
		}
	}
	for _, accept := range []string{"", "identity", "br;q=0, gzip;q=0, deflate;q=0", "compress, zstd"} {
		ctx := compressRequest(t, mw, accept, 200, compressible, nil, nil)
		if got := ctx.GetHeader("Content-Encoding"); got != "" {
			t.Errorf("Accept-Encoding %q: compressed with %q", accept, got)
		}
		if !bytes.Equal(ctx.Res.Body, compressible) {
			t.Errorf("Accept-Encoding %q: body was changed", accept)
		}
	}
}

func TestCompressionLeavesAlreadyCompressedTypesAlone(t *testing.T) {
	mw := CompressionMiddleware()
	skipped := []string{
		"image/png", "image/jpeg", "image/webp", "IMAGE/GIF", "video/mp4", "audio/mpeg",
		"application/zip", "application/gzip", "application/pdf", "font/woff2",
		"application/zstd", "application/x-7z-compressed",
	}
	for _, ct := range skipped {
		ctx := compressRequest(t, mw, "gzip", 200, compressible, map[string]string{"Content-Type": ct}, nil)
		if got := ctx.GetHeader("Content-Encoding"); got != "" {
			t.Errorf("%s was compressed (%s)", ct, got)
		}
	}
	compressed := []string{
		"application/json", "application/json; charset=utf-8", "text/html; charset=utf-8", "text/plain",
		"image/svg+xml", "image/bmp", "image/x-icon", "application/javascript", "application/wasm",
		"application/xml", "text/event-stream", "application/octet-stream", "",
	}
	for _, ct := range compressed {
		h := map[string]string{}
		if ct != "" {
			h["Content-Type"] = ct
		}
		ctx := compressRequest(t, mw, "gzip", 200, compressible, h, nil)
		if got := ctx.GetHeader("Content-Encoding"); got != "gzip" {
			t.Errorf("%q was not compressed", ct)
		}
	}
}

func TestCompressionSkipsResponsesThatMustNotBeTransformed(t *testing.T) {
	mw := CompressionMiddleware()
	cases := []struct {
		name    string
		status  int
		headers map[string]string
	}{
		{"partial content", 206, map[string]string{"Content-Range": "bytes 0-999/5000"}},
		{"content-range without 206", 200, map[string]string{"Content-Range": "bytes 0-999/5000"}},
		{"no-transform", 200, map[string]string{"Cache-Control": "public, no-transform"}},
		{"no-transform with other directives", 200, map[string]string{"Cache-Control": "max-age=60, No-Transform, private"}},
		{"already encoded", 200, map[string]string{"Content-Encoding": "gzip"}},
		{"not modified", 304, nil},
		{"no content", 204, nil},
	}
	for _, c := range cases {
		ctx := compressRequest(t, mw, "gzip", c.status, compressible, c.headers, nil)
		got := ctx.GetHeader("Content-Encoding")
		if c.name == "already encoded" {
			if got != "gzip" || !bytes.Equal(ctx.Res.Body, compressible) {
				t.Errorf("%s: the existing encoding was disturbed (%q)", c.name, got)
			}
			continue
		}
		if got != "" || !bytes.Equal(ctx.Res.Body, compressible) {
			t.Errorf("%s: response was compressed (%q)", c.name, got)
		}
	}
	// A different Cache-Control still compresses.
	ctx := compressRequest(t, mw, "gzip", 200, compressible, map[string]string{"Cache-Control": "public, max-age=60"}, nil)
	if ctx.GetHeader("Content-Encoding") != "gzip" {
		t.Error("a Cache-Control without no-transform blocked compression")
	}
}

func TestCompressionNeverMakesABodyLarger(t *testing.T) {
	mw := CompressionMiddleware() // MinSize 0: the case that used to compress everything
	for _, body := range []string{"x", "hello", `{"ok":true}`, "short body"} {
		ctx := compressRequest(t, mw, "gzip, br", 200, []byte(body), nil, nil)
		if got := ctx.GetHeader("Content-Encoding"); got != "" || string(ctx.Res.Body) != body {
			t.Errorf("a %d-byte body was replaced by a %d-byte %s body", len(body), len(ctx.Res.Body), got)
		}
	}
	// Incompressible data of some size: random-looking bytes.
	noise := make([]byte, 4096)
	x := uint32(2463534242)
	for i := range noise {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		noise[i] = byte(x)
	}
	ctx := compressRequest(t, mw, "gzip", 200, noise, nil, nil)
	if ctx.GetHeader("Content-Encoding") != "" || !bytes.Equal(ctx.Res.Body, noise) {
		t.Error("an incompressible body was sent encoded and larger")
	}
}

func TestCompressionMinSize(t *testing.T) {
	mw := CompressionMiddlewareWith(CompressionOptions{MinSize: 1000})
	small := bytes.Repeat([]byte("a"), 999)
	if ctx := compressRequest(t, mw, "gzip", 200, small, nil, nil); ctx.GetHeader("Content-Encoding") != "" {
		t.Error("a body under MinSize was compressed")
	}
	if ctx := compressRequest(t, mw, "gzip", 200, append(small, 'a'), nil, nil); ctx.GetHeader("Content-Encoding") != "gzip" {
		t.Error("a body at MinSize was not compressed")
	}
}

func TestCompressionSkipHook(t *testing.T) {
	mw := CompressionMiddlewareWith(CompressionOptions{Skip: func(c *breeze.Context) bool {
		return strings.HasPrefix(c.Req.Path, "/data")
	}})
	if ctx := compressRequest(t, mw, "gzip", 200, compressible, nil, nil); ctx.GetHeader("Content-Encoding") != "" {
		t.Error("Skip returned true and the response was compressed anyway")
	}
	mw = CompressionMiddlewareWith(CompressionOptions{Skip: func(*breeze.Context) bool { return false }})
	if ctx := compressRequest(t, mw, "gzip", 200, compressible, nil, nil); ctx.GetHeader("Content-Encoding") != "gzip" {
		t.Error("Skip returned false and the response was not compressed")
	}
}

func TestCompressionKeepsExistingVaryMembers(t *testing.T) {
	ctx := compressRequest(t, CompressionMiddleware(), "gzip", 200, compressible, map[string]string{"Vary": "Origin"}, nil)
	if got := ctx.GetHeader("Vary"); got != "Origin, Accept-Encoding" {
		t.Errorf("Vary = %q, want Origin kept and Accept-Encoding added", got)
	}
	ctx = compressRequest(t, CompressionMiddleware(), "gzip", 200, compressible, map[string]string{"Vary": "accept-encoding, Origin"}, nil)
	if got := ctx.GetHeader("Vary"); got != "accept-encoding, Origin" {
		t.Errorf("Vary = %q, want it left alone when Accept-Encoding is already listed (any case)", got)
	}
	ctx = compressRequest(t, CompressionMiddleware(), "gzip", 200, compressible, map[string]string{"Vary": "*"}, nil)
	if got := ctx.GetHeader("Vary"); got != "*" {
		t.Errorf("Vary = %q, want * left alone", got)
	}
}

func TestCompressionLevels(t *testing.T) {
	// A body whose size depends visibly on the level: repetitive but with enough
	// variety that the encoders' search effort matters.
	var sb strings.Builder
	for i := 0; i < 3000; i++ {
		sb.WriteString(`{"id":`)
		sb.WriteString(strings.Repeat("7", i%13+1))
		sb.WriteString(`,"v":"item-`)
		sb.WriteString(strings.Repeat("ab", i%29))
		sb.WriteString("\"},")
	}
	body := []byte(sb.String())

	size := func(opts CompressionOptions, accept string) int {
		ctx := compressRequest(t, CompressionMiddlewareWith(opts), accept, 200, body, nil, nil)
		if ctx.GetHeader("Content-Encoding") == "" {
			t.Fatalf("not compressed with %+v", opts)
		}
		// Every level must still produce a valid stream.
		if got := decode(t, ctx.GetHeader("Content-Encoding"), ctx.Res.Body); !bytes.Equal(got, body) {
			t.Fatalf("round trip differs with %+v", opts)
		}
		return len(ctx.Res.Body)
	}
	if fast, best := size(CompressionOptions{GzipLevel: 1}, "gzip"), size(CompressionOptions{GzipLevel: 9}, "gzip"); fast <= best {
		t.Errorf("gzip level 1 (%d bytes) should be larger than level 9 (%d bytes)", fast, best)
	}
	if fast, best := size(CompressionOptions{BrotliLevel: 1}, "br"), size(CompressionOptions{BrotliLevel: 11}, "br"); fast <= best {
		t.Errorf("brotli level 1 (%d bytes) should be larger than level 11 (%d bytes)", fast, best)
	}
	if fast, best := size(CompressionOptions{DeflateLevel: 1}, "deflate"), size(CompressionOptions{DeflateLevel: 9}, "deflate"); fast <= best {
		t.Errorf("deflate level 1 (%d bytes) should be larger than level 9 (%d bytes)", fast, best)
	}
	// Out-of-range levels fall back to the default instead of failing.
	def := size(CompressionOptions{}, "gzip")
	for _, l := range []int{-5, 0, 10, 99} {
		if got := size(CompressionOptions{GzipLevel: l}, "gzip"); got != def {
			t.Errorf("GzipLevel %d produced %d bytes, want the default's %d", l, got, def)
		}
	}
}

func TestIncompressibleType(t *testing.T) {
	for ct, want := range map[string]bool{
		"": false, "text/html": false, "application/json": false, "image/png": true,
		"image/svg+xml; charset=utf-8": false, "Image/PNG": true, "video/webm": true,
		"application/pdf": true, "application/PDF; x=y": true, "font/woff2": true,
		"application/x-www-form-urlencoded": false, " application/zip ": true,
	} {
		if got := incompressibleType(ct); got != want {
			t.Errorf("incompressibleType(%q) = %v, want %v", ct, got, want)
		}
	}
}

func TestHeaderHasTokenAndVaryListed(t *testing.T) {
	if !headerHasToken("public, max-age=60, no-transform", "no-transform") ||
		!headerHasToken("NO-TRANSFORM", "no-transform") ||
		headerHasToken("max-age=60", "no-transform") ||
		headerHasToken("no-transform-ish", "no-transform") {
		t.Error("headerHasToken wrong")
	}
	if !varyListed("Origin, accept-encoding", "Accept-Encoding") || varyListed("Origin", "Accept-Encoding") ||
		!varyListed("*", "Anything") || varyListed("Accept-Encoding-X", "Accept-Encoding") {
		t.Error("varyListed wrong")
	}
	for _, f := range []func(){
		func() { varyListed("Origin, Accept-Language, Accept-Encoding", "Accept-Encoding") },
		func() { headerHasToken("public, max-age=60, no-transform", "no-transform") },
	} {
		if n := testing.AllocsPerRun(200, f); n != 0 {
			t.Errorf("header token scan allocates %v times", n)
		}
	}
}

func TestCompressionBufferPoolDropsHugeBuffers(t *testing.T) {
	// A multi-megabyte response must not leave a multi-megabyte buffer in the pool.
	big := make([]byte, 6<<20)
	for i := range big {
		big[i] = byte(i * 7 % 251) // compressible but not trivially so
	}
	_ = defaultEncoders.compress("gzip", big)
	for i := 0; i < 8; i++ {
		b := bufferPool.Get().(*bytes.Buffer)
		if b.Cap() > maxPooledBuffer {
			t.Fatalf("a %d-byte buffer is in the pool, limit %d", b.Cap(), maxPooledBuffer)
		}
	}
}
