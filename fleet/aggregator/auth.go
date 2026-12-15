package aggregator

import (
	"encoding/base64"
	"strings"

	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/internal/authguard"
)

// readAuth is intentionally Basic Auth rather than the dashboard's cookie
// session. Aggregator read endpoints are primarily consumed by the dashboard's
// server-side proxy, which can keep these credentials off the browser entirely.
func readAuth(cfg Config) breeze.HandlerFunc {
	if !cfg.AuthEnabled() {
		return func(ctx *breeze.Context) error { return ctx.Next() }
	}
	// The configured credentials are digested once, here, so a request pays for
	// digesting only what it presented. See authguard.Secret.
	wantUser := authguard.NewSecret(cfg.Username)
	wantPass := authguard.NewSecret(cfg.Password)
	return func(ctx *breeze.Context) error {
		raw := ctx.Req.Header["authorization"]
		parts := strings.Fields(raw)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Basic") {
			decoded, err := base64.StdEncoding.DecodeString(parts[1])
			if err == nil {
				if split := strings.IndexByte(string(decoded), ':'); split >= 0 {
					// Both halves are always compared: stopping at a wrong username
					// would tell a caller which half of the pair it got right.
					userOK := wantUser.MatchBytes(decoded[:split])
					passOK := wantPass.MatchBytes(decoded[split+1:])
					if userOK && passOK {
						return ctx.Next()
					}
				}
			}
		}
		ctx.Res = &breeze.HTTPResponse{Status: 401, Headers: map[string]string{
			"Content-Type":     "application/json",
			"WWW-Authenticate": `Basic realm="Breeze Fleet"`,
		}, Body: []byte(`{"error":"unauthorized"}`)}
		ctx.Abort()

		return nil
	}
}

func ingestAuthorized(ctx *breeze.Context, token string) bool {
	if token == "" {
		return true
	}
	return authguard.Equal(ctx.Req.Header["x-fleet-token"], token)
}
