package oauth2

import (
	"net/url"

	"github.com/nelthaarion/breeze/v2"
)

// Login returns a handler that begins the OAuth2 authorization-code flow:
//
//  1. generate a cryptographically random state (+ nonce, + PKCE verifier),
//  2. persist them in a short-lived, signed, HttpOnly cookie,
//  3. redirect the browser to the provider's authorization URL.
//
// The developer wires it with a single line:
//
//	app.Router.Handle(breeze.GET, "/login/google", oauth2.Login(cfg))
//
// No manual redirect construction, state generation or PKCE handling is needed.
func Login(cfg Config) breeze.HandlerFunc {
	c, counts := prepareConfig(cfg)

	return func(ctx *breeze.Context) error {
		var verifier, challenge string
		if c.pkceEnabled() {
			p := newPKCE()
			verifier, challenge = p.Verifier, p.Challenge
		}

		fs := newFlowState(c, verifier)

		// Allow the caller to pass ?redirect=/somewhere to override where the
		// user lands after login (validated as a local path to prevent open
		// redirects).
		if r := ctx.Query("redirect"); isLocalRedirect(r) {
			fs.Redirect = r
		}

		fs.save(ctx, c)

		authURL := c.driver.AuthURL(c, fs.State, fs.Nonce, challenge)
		redirect(ctx, authURL)

		// Counted after the redirect is set, so the count is of logins actually
		// begun. A login started with no callback later is the signature of a
		// redirect-URL mismatch — see the oauth2 diagnostic probe.
		counts.loginsStarted.Add(1)
		publishStarted(c)

		return nil
	}
}

// isLocalRedirect reports whether p is a safe same-site path ("/foo"). It
// rejects absolute URLs and protocol-relative URLs ("//evil.com") to prevent
// open-redirect abuse.
//
// A browser does not parse a Location value the way a string comparison would. It
// treats a backslash as a slash, so "/\evil.com" is "//evil.com"; and it strips tab,
// carriage return and line feed from a URL before parsing it, so "/\t/evil.com" is
// too. Both begin with a single "/" followed by something that is not "/", which is
// all the original check looked at. No same-site path has a use for a backslash or a
// control character (a space is not valid in a raw path either), so any of them,
// anywhere in the value, refuses it.
func isLocalRedirect(p string) bool {
	if len(p) < 1 || p[0] != '/' {
		return false
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c <= ' ' || c == 0x7f || c == '\\' {
			return false
		}
	}
	if len(p) >= 2 && p[1] == '/' {
		return false // protocol-relative //host
	}
	// What is left should parse as a path and nothing more. This cannot disagree with
	// the checks above on a value they accepted, but it is the check that keeps the
	// function honest if they are ever loosened.
	u, err := url.Parse(p)
	return err == nil && u.Scheme == "" && u.Host == "" && u.User == nil
}
