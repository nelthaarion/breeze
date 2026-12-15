package middleware

// compression_bench_test.go — the compression middleware on a typical JSON response.
//
// Run:
//
//	go test ./middlewares/ -run XXX -bench 'BenchmarkCompression' -benchmem -count 6

import (
	"strings"
	"testing"

	"github.com/nelthaarion/breeze/v2"
)

var benchJSONBody = []byte(strings.Repeat(`{"id":1234,"name":"example","tags":["a","b","c"],"active":true},`, 30))

func benchCompression(b *testing.B, mw breeze.HandlerFunc, accept string) {
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		ctx := breeze.NewContext(breeze.GET, "/api/users")
		ctx.Req.Header["accept-encoding"] = accept
		ctx.SetMiddlewareChain([]breeze.HandlerFunc{mw}, func(c *breeze.Context) error {
			c.Res = &breeze.HTTPResponse{Status: 200, Body: benchJSONBody}
			return nil
		})
		if err := ctx.Next(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCompressionGzip(b *testing.B) { benchCompression(b, CompressionMiddleware(), "gzip") }
func BenchmarkCompressionBrotli(b *testing.B) {
	benchCompression(b, CompressionMiddleware(), "br, gzip")
}
func BenchmarkCompressionNotAccepted(b *testing.B) { benchCompression(b, CompressionMiddleware(), "") }

// BenchmarkCompressionBrotliLevel4 shows what the BrotliLevel option buys: the default
// is 6, and level 4 is the usual choice for responses built per request.
func BenchmarkCompressionBrotliLevel4(b *testing.B) {
	benchCompression(b, CompressionMiddlewareWith(CompressionOptions{BrotliLevel: 4}), "br")
}

func BenchmarkCompressionGzipLevel1(b *testing.B) {
	benchCompression(b, CompressionMiddlewareWith(CompressionOptions{GzipLevel: 1}), "gzip")
}
