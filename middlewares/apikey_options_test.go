package middleware

import (
	"strings"
	"testing"
)

// TestAPIKeyMiddlewareNamesTheOptionItRejects: APIKeyMiddleware panics at startup on
// options that cannot work, and the panic is all an operator sees of the mistake. It
// has to say which field of which options struct is wrong, not a bare "Store".
func TestAPIKeyMiddlewareNamesTheOptionItRejects(t *testing.T) {
	cases := []struct {
		name string
		opts APIKeyOptions
		want string
	}{
		{"no store", APIKeyOptions{}, "APIKeyOptions.Store is required"},
		{"short pepper", APIKeyOptions{Store: NewMemoryAPIKeyStore(1), Pepper: []byte("short")}, "APIKeyOptions.Pepper must be at least 32 bytes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				msg, _ := r.(string)
				if !strings.Contains(msg, tc.want) {
					t.Fatalf("panic = %v, want it to contain %q", r, tc.want)
				}
			}()
			APIKeyMiddleware(tc.opts)
		})
	}
}
