package diag

// redact.go — keeping credentials out of text a report did not write.
//
// The package comment gives probes one rule: report a secret by presence or by
// size, never by value. That covers every field a probe chooses to put in a
// report. It does not cover text the probe merely passes along — the message of an
// error from a driver or an HTTP client, a URL somebody configured — because the
// probe did not write that text and cannot vouch for what is in it:
//
//	Get "https://api.example.com/v1/rates?api_key=sk_live_9f2c": dial tcp: i/o timeout
//	pq: password authentication failed for "postgres://app:s3cret@db:5432/app"
//
// Both are ordinary error strings, and both would otherwise go out through the
// dashboard endpoint — which is unauthenticated under `breeze add dashboard
// --no-auth` — and into an agent's context window through the MCP tools.
//
// These helpers are deliberately conservative in one direction. They mask a value
// whose *key* names a secret, an authorization header's credential, and the
// password in a URL's userinfo; they do not try to recognise a secret by its
// shape. A false positive costs a masked word in a diagnostic line, a false
// negative writes a credential into a document that is read by people and models.

import (
	"net/url"
	"regexp"
	"strings"
)

// redacted replaces every masked value, regardless of its length, so the mask
// itself cannot be used to infer anything about the secret.
const redacted = "REDACTED"

var (
	// reUserinfo matches scheme://user:password@ anywhere in a string.
	reUserinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.\-]*://)([^\s/@:?#]*):([^\s/@?#]+)@`)

	// reQueryParam matches one ?name=value / &name=value / ;name=value pair. Whether
	// the name is a secret is decided in code, by sensitiveName, because a single
	// regular expression cannot express "contains one of these words" legibly.
	reQueryParam = regexp.MustCompile(`([?&;])([A-Za-z0-9_.\-]+)=([^&\s"'<>]*)`)

	// reAuthScheme matches an Authorization-style credential: "Bearer abc...",
	// "Basic dXNlcjpwYXNz". Eight characters, so ordinary prose ("a bearer token
	// is required") is left alone.
	reAuthScheme = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=\-]{8,}`)

	// reKeyValue matches secret=value pairs as a DSN or a log line writes them:
	// host=db user=app password=s3cret.
	reKeyValue = regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|client[_-]?secret)=("[^"]*"|'[^']*'|[^\s,;&]+)`)

	// reJSONSecret matches "password": "value" as a JSON fragment in an error body.
	reJSONSecret = regexp.MustCompile(`(?i)("(?:password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|client[_-]?secret)"\s*:\s*)"[^"]*"`)
)

// sensitiveNames are substrings that mark a query-string key as a secret.
var sensitiveNames = []string{
	"token", "secret", "password", "passwd", "credential", "signature", "session",
	"apikey", "api_key", "api-key", "authorization", "auth", "jwt", "bearer", "otp", "private",
}

// sensitiveName reports whether a query-string key names a secret.
//
// "key", "sig" and "code" are exact matches only: as substrings they would catch
// "keyword", "signal" and "barcode", which are not secrets, while as whole names
// they are — ?key= is an API key, ?code= is an OAuth authorisation code.
func sensitiveName(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case "key", "sig", "code", "pass", "pwd", "sas":
		return true
	}
	if strings.HasSuffix(n, "key") {
		return true
	}
	for _, s := range sensitiveNames {
		if strings.Contains(n, s) {
			return true
		}
	}
	return false
}

// Redact returns s with the credentials it carries masked: the password of a
// scheme://user:password@host URL, the value of a query parameter whose name
// is a secret, a Bearer or Basic credential, and password=… style pairs.
//
// It is for text a probe did not write — an error message, a configured address.
// Text a probe wrote itself should not need it, and a probe that does is reporting
// something it should have reported by presence instead.
func Redact(s string) string {
	if s == "" {
		return s
	}
	s = reUserinfo.ReplaceAllString(s, "${1}${2}:xxxxx@")
	s = reQueryParam.ReplaceAllStringFunc(s, func(m string) string {
		sub := reQueryParam.FindStringSubmatch(m)
		if len(sub) == 4 && sensitiveName(sub[2]) {
			return sub[1] + sub[2] + "=" + redacted
		}
		return m
	})
	s = reAuthScheme.ReplaceAllString(s, "${1} "+redacted)
	s = reKeyValue.ReplaceAllString(s, "${1}="+redacted)
	s = reJSONSecret.ReplaceAllString(s, `${1}"`+redacted+`"`)
	return s
}

// RedactURL returns raw with everything in it that can authenticate removed: the
// password of the userinfo, the value of every query parameter whose name is a
// secret, and the fragment (an OAuth implicit-flow redirect carries its token
// there). Host, port and path — the parts a reader needs to know which service is
// meant — are kept.
//
// A string that is not a URL goes through [Redact] instead, so a caller can pass
// whatever an operator configured without checking it first.
func RedactURL(raw string) string {
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return Redact(raw)
	}
	if u.User != nil {
		if _, has := u.User.Password(); has {
			u.User = url.UserPassword(u.User.Username(), "xxxxx")
		}
	}
	u.Fragment, u.RawFragment = "", ""
	if u.RawQuery != "" {
		q := u.Query()
		changed := false
		for k := range q {
			if sensitiveName(k) {
				q.Set(k, redacted)
				changed = true
			}
		}
		if changed {
			u.RawQuery = q.Encode()
		}
	}
	return u.String()
}
