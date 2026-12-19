package middleware

import (
	"fmt"
	"sync/atomic"

	"github.com/nelthaarion/breeze/v2/diag"
)

// auth_diag.go — diagnostics for JWTVerifyMiddleware, APIKeyMiddleware and
// HMACSignatureMiddleware. Same conventions as diag_probes.go: counters are gated,
// facts are copied out at construction, and no probe can reach a key or a secret.

const (
	diagJWTVerify = "jwt_verify"
	diagAPIKey    = "apikey"
	diagHMACSig   = "hmac_signature"
)

var (
	jwtVerifyCounter diag.Counter
	apiKeyCounter    diag.Counter
	hmacSigCounter   diag.Counter

	hmacNonceHandle atomic.Pointer[nonceCache]
)

// jwtVerifyFacts is what the jwt_verify probe reports: configuration shape only.
type jwtVerifyFacts struct {
	Algorithms     []string
	Issuers        int
	Audiences      int
	Leeway         string
	MaxTokenAge    string
	ExpectedType   string
	RequiredScopes []string
	CacheSize      int
	CustomClaims   bool
	KeySource      string
	cache          *tokenCache
	headers        *headerCache
}

type keySourceHolder struct{ src KeySource }

func factsFor(opts *JWTVerifyOptions, v *asymVerifier) *jwtVerifyFacts {
	f := &jwtVerifyFacts{
		Issuers:        len(v.issuers),
		Audiences:      len(v.audiences),
		Leeway:         opts.Leeway.String(),
		MaxTokenAge:    opts.MaxTokenAge.String(),
		ExpectedType:   v.expectedType,
		RequiredScopes: append([]string(nil), v.scopes...),
		CacheSize:      opts.CacheSize,
		CustomClaims:   opts.Claims != nil,
		KeySource:      fmt.Sprintf("%T", opts.Keys),
		cache:          v.cache,
		headers:        &v.headers,
	}
	for a := algEdDSA; a < algCount; a++ {
		if v.allowed[a] {
			f.Algorithms = append(f.Algorithms, a.String())
		}
	}
	return f
}

func init() {
	diag.Register(diagJWTVerify, jwtVerifyProbe)
	diag.Register(diagAPIKey, apiKeyProbe)
	diag.Register(diagHMACSig, hmacSignatureProbe)
}

func jwtVerifyProbe() diag.Report {
	if !jwtVerifyInstalled.Load() {
		return diag.Off("JWTVerifyMiddleware is not installed")
	}
	snap := jwtVerifyCounter.Snapshot()
	detail := counterDetail(snap, "accepted", "rejected")
	var notes []string
	if !snap.Counting {
		notes = append(notes, notCountingNote)
	}
	degraded := false
	if f := jwtVerifyFactsHandle.Load(); f != nil {
		detail["algorithms"] = f.Algorithms
		detail["issuers_checked"] = f.Issuers
		detail["audiences_checked"] = f.Audiences
		detail["leeway"] = f.Leeway
		detail["max_token_age"] = f.MaxTokenAge
		detail["expected_type"] = f.ExpectedType
		detail["required_scopes"] = f.RequiredScopes
		detail["custom_claims_hook"] = f.CustomClaims
		detail["key_source"] = f.KeySource
		if f.cache != nil {
			detail["cached_tokens"] = f.cache.entries()
			detail["cache_size"] = f.CacheSize
		}
		detail["cached_headers"] = f.headers.entries()
		if f.Audiences == 0 {
			notes = append(notes, "No Audiences are configured: a token the same issuer minted for another "+
				"application verifies here. Set JWTVerifyOptions.Audiences.")
		}
		if f.Issuers == 0 {
			notes = append(notes, "No Issuers are configured: any issuer whose key the key source holds is accepted.")
		}
	}
	if h := jwtVerifySourceHandle.Load(); h != nil {
		if j, ok := h.src.(*JWKSKeySource); ok {
			st := j.Stats()
			detail["jwks_url"] = st.URL
			detail["jwks_keys"] = st.Keys
			detail["jwks_refreshes"] = st.Refreshes
			detail["jwks_failures"] = st.Failures
			detail["jwks_not_modified"] = st.NotModified
			detail["jwks_unknown_kids"] = st.UnknownKIDs
			detail["jwks_consecutive_failures"] = st.ConsecutiveFails
			if !st.FetchedAt.IsZero() {
				detail["jwks_fetched_at"] = st.FetchedAt
				detail["jwks_fresh_until"] = st.FreshUntil
			}
			if !st.UsableUntil.IsZero() {
				detail["jwks_usable_until"] = st.UsableUntil
			}
			if st.LastError != "" {
				detail["jwks_last_error"] = st.LastError
			}
			if st.Keys == 0 {
				degraded = true
				notes = append(notes, "The JWKS key source holds no keys: every token is refused until a fetch succeeds.")
			} else if st.ConsecutiveFails > 0 {
				degraded = true
				notes = append(notes, fmt.Sprintf("The last %d JWKS refreshes failed; tokens are verified against the "+
					"last good set until it goes stale.", st.ConsecutiveFails))
			}
		}
	}
	summary := fmt.Sprintf("installed; %d token(s) accepted, %d rejected", snap.Hits, snap.Misses)
	if degraded {
		return diag.Degraded(summary, detail).WithNotes(notes...)
	}
	return diag.OK(summary, detail).WithNotes(notes...)
}

func apiKeyProbe() diag.Report {
	return countedReport(apiKeyInstalled.Load(), "APIKeyMiddleware is not installed",
		"key(s) accepted", "accepted", "rejected", &apiKeyCounter)
}

func hmacSignatureProbe() diag.Report {
	if !hmacSigInstalled.Load() {
		return diag.Off("HMACSignatureMiddleware is not installed")
	}
	snap := hmacSigCounter.Snapshot()
	detail := counterDetail(snap, "accepted", "rejected")
	if c := hmacNonceHandle.Load(); c != nil {
		detail["live_nonces"] = c.len()
		detail["nonce_capacity"] = c.perShard * len(c.shards)
	}
	r := diag.OK(fmt.Sprintf("installed; %d signed request(s) accepted, %d rejected", snap.Hits, snap.Misses), detail)
	if !snap.Counting {
		return r.WithNotes(notCountingNote)
	}
	return r
}
