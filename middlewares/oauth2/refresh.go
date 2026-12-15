package oauth2

import (
	"context"
	"sync"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

// Refresh returns a middleware that transparently refreshes an access token
// that is expired (or within ClockSkew of expiring) using the stored refresh
// token, then rotates the session cookie with the new token. If there is no
// session or no refresh token it behaves like Optional (continues without
// blocking) so it can be layered in front of Auth.
//
// Typical usage places Refresh before Auth on protected routes:
//
//	app.Router.Handle(breeze.GET, "/dashboard",
//	    DashboardHandler,
//	    oauth2.Refresh(cfg),
//	    oauth2.Auth(cfg),
//	)
func Refresh(cfg Config) breeze.HandlerFunc {
	c, counts := prepareConfig(cfg)

	return func(ctx *breeze.Context) error {
		s, err := readSession(ctx, c)
		if err != nil {
			// No session to refresh; let downstream (e.g. Auth) decide — including
			// whatever error it reports.
			return ctx.Next()
		}
		counts.sessionsRead.Add(1)

		// Only refresh when we have a refresh token AND the access token is
		// (near) expired. This keeps the common case allocation- and
		// network-free.
		if s.Token != nil && s.Token.RefreshToken != "" && needsRefresh(c, s.Token) {
			reqCtx, cancel := reqContext()
			newTok, rerr := refreshOnce(reqCtx, c, s.Token.RefreshToken)
			cancel()
			if rerr == nil && newTok != nil {
				// Providers often omit the refresh token on refresh responses;
				// carry the previous one forward so the session stays
				// refreshable.
				if newTok.RefreshToken == "" {
					newTok.RefreshToken = s.Token.RefreshToken
				}
				s.Token = newTok
				_ = writeSession(ctx, c, s.User, s.Token) // rotate cookie
				publishRefreshed(c, s.User, s.Token)
			}
		}

		setContext(ctx, s)
		return ctx.Next()
	}
}

// needsRefresh reports whether the token is expired or will expire within the
// configured clock-skew window.
func needsRefresh(c *Config, tok *Token) bool {
	if tok.Expiry.IsZero() {
		return false // no expiry info: nothing to refresh
	}
	// expired or within ClockSkew of expiry.
	return !tok.Expiry.After(nowPlus(c.ClockSkew))
}

// refreshCall is one refresh of one refresh token: in flight, or finished within
// refreshGrace.
type refreshCall struct {
	done chan struct{} // closed when tok and err are set
	tok  *Token
	err  error
}

var refreshCalls = struct {
	sync.Mutex
	m map[string]*refreshCall
}{m: map[string]*refreshCall{}}

// refreshOnce is c.driver.Refresh for one refresh token, performed once however many
// requests ask for it at the same time.
//
// A browser whose access token has just expired typically fires several requests in the
// same instant, all carrying the same session cookie. Refreshing for each would ask the
// provider to spend one refresh token N times, and a provider that rotates refresh
// tokens answers the second use with invalid_grant — or, if it treats reuse as theft,
// revokes the session. So the first caller refreshes and the others wait for its answer;
// requests that arrive up to refreshGrace later with the same, now replaced, token get
// the same answer instead of a second use.
//
// The key is the refresh token itself, which the caller already holds. A failed refresh
// is shared with the callers already waiting for it, but not kept: it may be transient,
// and the next request should be free to try again.
//
// Each caller gets its own copy of the token: they go on to modify it.
func refreshOnce(ctx context.Context, c *Config, refreshToken string) (*Token, error) {
	refreshCalls.Lock()
	call, shared := refreshCalls.m[refreshToken]
	if !shared {
		call = &refreshCall{done: make(chan struct{})}
		refreshCalls.m[refreshToken] = call
	}
	refreshCalls.Unlock()

	if !shared {
		call.tok, call.err = c.driver.Refresh(ctx, c, refreshToken)
		close(call.done)
		forget := func() {
			refreshCalls.Lock()
			if refreshCalls.m[refreshToken] == call {
				delete(refreshCalls.m, refreshToken)
			}
			refreshCalls.Unlock()
		}
		if call.err != nil || call.tok == nil {
			// Callers already waiting share the failure, but it is not kept: a timeout
			// or a 503 from the provider is worth retrying on the next request, and
			// only a success has a replaced token that late requests must not reuse.
			forget()
		} else {
			// Forget it after the grace period. A timer per refresh is cheap: refreshes
			// happen once per access-token lifetime per session.
			time.AfterFunc(refreshGrace, forget)
		}
	} else {
		select {
		case <-call.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if call.err != nil || call.tok == nil {
		return nil, call.err
	}
	cp := *call.tok
	return &cp, nil
}
