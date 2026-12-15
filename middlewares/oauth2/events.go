package oauth2

import (
	"time"

	"github.com/nelthaarion/breeze/v2/events"
)

// The OAuth events are published to Config.Events when it is set, and only when
// something would receive them (events.HasAudienceBus), so a bus nobody listens on costs
// one lookup per flow step. A listener's panic is contained: telling the application
// about a login must never be what breaks it.

func publishStarted(c *Config) {
	if c.Events == nil || !events.HasAudienceBus[events.OAuthStarted](c.Events) {
		return
	}
	defer func() { _ = recover() }()
	_ = events.EmitBus(c.Events, events.OAuthStarted{
		Provider: c.Provider.String(),
		// State is deliberately empty: it is the flow's CSRF token.
		Scopes: append([]string(nil), c.Scopes...),
	})
}

func publishSucceeded(c *Config, user *User) {
	if c.Events == nil || !events.HasAudienceBus[events.OAuthSucceeded](c.Events) {
		return
	}
	defer func() { _ = recover() }()
	ev := events.OAuthSucceeded{Provider: c.Provider.String()}
	if user != nil {
		ev.UserID, ev.Email = user.ID, user.Email
	}
	_ = events.EmitBus(c.Events, ev)
}

func publishFailed(c *Config, err error) {
	if c.Events == nil || !events.HasAudienceBus[events.OAuthFailed](c.Events) {
		return
	}
	defer func() { _ = recover() }()
	reason := "oauth2 flow failed"
	if err != nil {
		reason = err.Error()
	}
	_ = events.EmitBus(c.Events, events.OAuthFailed{Provider: c.Provider.String(), Reason: reason, Err: err})
}

func publishRefreshed(c *Config, user *User, tok *Token) {
	if c.Events == nil || !events.HasAudienceBus[events.TokenRefreshed](c.Events) {
		return
	}
	defer func() { _ = recover() }()
	ev := events.TokenRefreshed{Provider: c.Provider.String()}
	if user != nil {
		ev.UserID = user.ID
	}
	if tok != nil {
		ev.ExpiresAt = tok.Expiry
	}
	_ = events.EmitBus(c.Events, ev)
}

// refreshGrace is how long the result of a refresh is kept for requests that arrive with
// the refresh token it replaced.
//
// Providers that rotate refresh tokens invalidate the old one when they issue the new, and
// some treat any later use of the old one as theft and revoke the whole family. A browser
// that fires several requests at once when the access token expires sends all of them with
// the same session cookie; the first refreshes, and requests sent before its response set
// the new cookie still carry the old token. Without a grace, every one of those would be a
// second use of a rotated token.
const refreshGrace = 10 * time.Second
