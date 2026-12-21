package mcp

// live.go — the shared transport for the tools that read a running service.
//
// Everything above this file works on source: it parses a tree, runs the
// generator, reports what it found. The tools built on this file are different in
// kind — they ask a process that is already serving traffic what it is currently
// doing. That difference is worth isolating, because it brings failure modes the
// source tools do not have, and each one needs an answer an agent can act on.
//
// Four failures matter, and the message for each has to distinguish them:
//
//   - Nothing is listening. The agent should start the service, not retry.
//   - Something is listening and it is not this. A wrong port produces a
//     perfectly valid response full of the wrong shape; the caller has to be
//     told that, or it will report the absence of routes as a finding.
//   - The endpoint exists but is protected. That is a configuration answer
//     (a token), not a reason to conclude the feature is missing.
//   - The feature is not installed. `breeze add dashboard` is the fix, and that
//     is a different sentence from any of the above.
//
// The client is the framework's own, from package client. Using net/http here
// would mean this repository's own tooling did not exercise the client it ships,
// and the gnet loop is exactly what a Breeze service is being served by.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2/client"
	"github.com/nelthaarion/breeze/v2/internal/livesource"
)

// liveTimeout bounds one call to a service.
//
// Short on purpose: these tools sit in an interactive loop, and a caller waiting
// thirty seconds to be told a port is closed has been given the answer far too
// late to be useful. A service that cannot answer an inspection endpoint in five
// seconds is itself the finding.
const liveTimeout = 5 * time.Second

// liveRequest is one call to a running service.
type liveRequest struct {
	// baseURL is the service root as the caller gave it, e.g. http://127.0.0.1:8080.
	baseURL string
	// path is the absolute path to fetch, including any query.
	path string
	// apiPath is the endpoint below the dashboard's /api, without the base and without
	// the query: the name an in-process reader knows the endpoint by.
	apiPath string
	// local, when set, answers the call from this process's own dashboard collector
	// instead of over HTTP. It is set only by an embedded server, for a call that named
	// no service_url; see embedded_live.go. Everything else about the request (what is
	// asked, how the answer is decoded and shaped) is unchanged.
	local livesource.Reader
	// token, when set, is sent as X-Fleet-Token. Only the endpoints wrapped by
	// the dashboard's wrapService accept it — the logs endpoint is the one that
	// matters here — and the Fleet aggregator uses the same header.
	token string
	// username and password, when set, are sent as HTTP Basic.
	//
	// Both mechanisms are carried because the dashboard does not accept one
	// credential everywhere: its ordinary API endpoints (routes, requests,
	// performance) go through an auth middleware that takes a session cookie or
	// Basic, and will reject a service token outright, while the logs endpoint
	// additionally takes the token. A caller told to "pass the token" for
	// breeze_get_routes would get a 401 it could not explain.
	username string
	password string
	// feature names the thing being read, so a 404 can say which feature is
	// missing rather than only which path was not found.
	feature string
	// notFound overrides the 404 message.
	//
	// The default reading of a 404 — "this feature is not installed" — is right
	// for a collection endpoint and wrong for one that addresses a single
	// record. The aggregator returns 404 for a trace that has aged out of its
	// retention window, and telling an agent that Fleet is not installed when
	// the trace was merely too old would send it to reinstall a working
	// feature. Endpoints that can legitimately 404 set this instead.
	notFound string
}

// liveError is a failed call, kept as a type so a tool can add its own context
// without losing the distinction between the four failures above.
type liveError struct {
	// Kind is one of unreachable, unauthorized, missing, malformed, rate_limited, status.
	Kind string
	// Message is written for the agent that has to act on it.
	Message string
}

func (e *liveError) Error() string { return e.Message }

// liveServiceAllowlist is the operator's allowlist of hosts for the live inspection
// tools, read once when the package is initialised; see loadLiveServiceAllowlist.
var liveServiceAllowlist = loadLiveServiceAllowlist()

// loadLiveServiceAllowlist reads an operator-controlled allowlist once. The safe
// default is loopback only; remote MCP callers must not be able to turn a live
// inspection tool into an arbitrary SSRF/credential-forwarding primitive.
func loadLiveServiceAllowlist() map[string]bool {
	out := map[string]bool{}
	for _, raw := range strings.Split(os.Getenv("BREEZE_MCP_LIVE_ALLOWLIST"), ",") {
		h := strings.ToLower(strings.TrimSpace(raw))
		if h != "" {
			out[h] = true
		}
	}
	return out
}

// normaliseBaseURL turns what a caller is likely to pass into something that can
// be joined with a path.
//
// A bare host:port is accepted because that is what a person reads off a startup
// log, and rejecting it would be pedantry. A trailing slash is trimmed so that
// joining never produces a double slash, which some routers treat as a different
// path.
func normaliseBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("a service URL is required, for example http://127.0.0.1:8080")
	}

	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%q is not a usable URL: %w", raw, err)
	}
	if parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" || parsed.RawQuery != "" {
		return "", fmt.Errorf("%q is not a safe service base URL", raw)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("%q uses scheme %q; only http and https can be inspected", raw, parsed.Scheme)
	}
	host := strings.ToLower(parsed.Hostname())
	hostAllowed := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if ip := net.ParseIP(host); ip != nil {
		hostAllowed = ip.IsLoopback()
	}
	if !hostAllowed && !liveServiceAllowlist[strings.ToLower(parsed.Host)] && !liveServiceAllowlist[host] {
		return "", fmt.Errorf("service URL %q is outside the loopback live-service allowlist; add its exact host to BREEZE_MCP_LIVE_ALLOWLIST to permit it", raw)
	}

	return strings.TrimSuffix(parsed.Scheme+"://"+parsed.Host+parsed.Path, "/"), nil
}

// fetchLiveJSON performs one GET and decodes the body into dst.
//
// dst is decoded strictly enough to catch the wrong-service case: a response that
// is not JSON at all means whatever answered is not one of these endpoints, and
// saying so is far more useful than reporting an empty result.
func fetchLiveJSON(req liveRequest, dst any) *liveError {
	if req.local != nil {
		return fetchLocalJSON(req, dst)
	}

	base, err := normaliseBaseURL(req.baseURL)
	if err != nil {
		return &liveError{Kind: "malformed", Message: err.Error()}
	}

	c := client.New(client.Config{Timeout: liveTimeout})
	defer c.Close()

	target := base + req.path

	r := client.NewRequest("GET", target, nil)
	// Asked for explicitly, because the dashboard decides between an HTML login
	// page and a JSON 401 by looking at this header. Without it a protected
	// endpoint returns a page, and the decoder below would report "not JSON"
	// for what is really an auth failure.
	r.SetHeader("Accept", "application/json")
	if req.token != "" {
		r.SetHeader("X-Fleet-Token", req.token)
	}
	if req.username != "" || req.password != "" {
		r.SetHeader("Authorization", "Basic "+
			base64.StdEncoding.EncodeToString([]byte(req.username+":"+req.password)))
	}

	resp, callErr := c.Do(r)
	if callErr != nil {
		return &liveError{
			Kind: "unreachable",
			Message: fmt.Sprintf("could not reach %s: %v. Start the service, or check the host and port; "+
				"nothing was read, so this says nothing about the service's state.", target, callErr),
		}
	}

	switch {
	case resp.Status == 401 || resp.Status == 403:
		return &liveError{
			Kind: "unauthorized",
			Message: fmt.Sprintf("%s returned %d. This endpoint is protected. Pass username and password: "+
				"both the dashboard's API endpoints and the Fleet aggregator's read endpoints authenticate "+
				"with HTTP Basic. The token argument is a different credential — it is the service token, "+
				"which the dashboard's logs endpoint accepts and the aggregator requires for span ingestion, "+
				"and it will not authorise a read. The feature is installed; this is a credentials answer, "+
				"not a missing one.", target, resp.Status),
		}

	case resp.Status == 404:
		if req.notFound != "" {
			return &liveError{Kind: "missing", Message: req.notFound}
		}
		return &liveError{
			Kind: "missing",
			Message: fmt.Sprintf("%s returned 404. Either the %s feature is not installed in this service "+
				"(add it with breeze_add), or it is mounted under a different base path than the default.",
				target, req.feature),
		}

	case resp.Status == 429:
		// Not a fault in the request and not a missing feature: the service's own limiter
		// said no. The dashboard's API is mounted on the same router as the application's
		// routes, so it sits behind the same limiter, and it is rejected exactly when the
		// service is being asked for more than it allows, which is when this is wanted.
		// "returned 429" alone sends a reader to check credentials and URLs that are fine.
		retry := ""
		if after := resp.Header.Get("Retry-After"); after != "" {
			retry = " Retry-After: " + after + "."
		}
		return &liveError{
			Kind: "rate_limited",
			Message: fmt.Sprintf("%s returned 429: %s.%s The service's own rate limiter rejected this call: the "+
				"dashboard's API is behind the same limiter as the application's routes, so it is refused when the "+
				"service is being asked for more than it allows. Wait for the window to reset and retry. Where the "+
				"service has an in-process MCP endpoint, call this tool on that endpoint with no service_url: it "+
				"reads the dashboard's collector in memory and is not rate limited, and neither is "+
				"breeze_diagnose_service, whose ratelimit subsystem reports how many requests were rejected.", target, bodyExcerpt(resp.Body), retry),
		}

	case resp.Status < 200 || resp.Status > 299:
		return &liveError{
			Kind:    "status",
			Message: fmt.Sprintf("%s returned %d: %s", target, resp.Status, bodyExcerpt(resp.Body)),
		}
	}

	if err := json.Unmarshal(resp.Body, dst); err != nil {
		// The most likely cause by far is the wrong port — an unrelated server, or
		// this project's own frontend. Guessing that out loud saves a round of
		// confusion, because the alternative reading ("the service is broken") is
		// both more alarming and less often true.
		return &liveError{
			Kind: "malformed",
			Message: fmt.Sprintf("%s answered with %d but the body is not the JSON this endpoint returns (%v). "+
				"Whatever is listening on this port is probably not the %s endpoint of a Breeze service. "+
				"First bytes: %s", target, resp.Status, err, req.feature, bodyExcerpt(resp.Body)),
		}
	}

	return nil
}

// fetchLocalJSON answers a call from the collector in this process and decodes the
// payload into dst the way the HTTP path decodes a response body.
//
// The value is marshalled and unmarshalled rather than copied into dst because that is
// what makes the two transports one: the HTTP path decodes the JSON an endpoint wrote, and
// so does this, with the same types, so a field the mirror types do not declare (an event's
// payload, left out on purpose) is left out here too. The cost is one encode and one decode
// of a value already in memory, on a tool an agent calls a few times a minute.
//
// None of the HTTP failures can happen here: there is no listener to be closed, no
// credential to be wrong, and no limiter to refuse the call. A reader that cannot answer
// says so with the status the endpoint would have used.
func fetchLocalJSON(req liveRequest, dst any) *liveError {
	var values url.Values
	if i := strings.IndexByte(req.path, '?'); i >= 0 {
		parsed, err := url.ParseQuery(req.path[i+1:])
		if err != nil {
			return &liveError{Kind: "malformed", Message: fmt.Sprintf("the query %q is not valid: %v", req.path[i+1:], err)}
		}
		values = parsed
	}

	payload, err := req.local.Read(req.apiPath, values)
	if err != nil {
		var rerr *livesource.Error
		if errors.As(err, &rerr) && rerr.Status == 404 {
			if req.notFound != "" {
				return &liveError{Kind: "missing", Message: req.notFound}
			}
			return &liveError{Kind: "missing", Message: fmt.Sprintf("this process's dashboard has no %s endpoint: %s",
				req.feature, rerr.Message)}
		}
		return &liveError{Kind: "status", Message: fmt.Sprintf("reading %s from this process's dashboard: %v", req.apiPath, err)}
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return &liveError{Kind: "malformed", Message: fmt.Sprintf("this process's dashboard produced %s data that cannot be encoded: %v", req.apiPath, err)}
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return &liveError{Kind: "malformed", Message: fmt.Sprintf("this process's dashboard produced %s data in a shape this tool does not read: %v", req.apiPath, err)}
	}
	return nil
}

// bodyExcerpt returns a short, single-line excerpt of a response body for an
// error message.
//
// Named for what it produces rather than "firstLine", which is what it was
// called: it takes the first line *and* truncates it *and* substitutes a
// placeholder for an empty body, and the name promising only the first of those
// invited a reader to assume it matched scalar.firstLine. That one really is just
// a first line, and the two are not interchangeable — swapping them here would
// paste an entire HTML error page into a tool result.
//
// Bodies here can be a whole HTML page, and pasting one into a tool result buries
// the sentence that matters.
func bodyExcerpt(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return "(empty body)"
	}
	if idx := strings.IndexAny(text, "\r\n"); idx >= 0 {
		text = text[:idx]
	}
	const limit = 160
	if len(text) > limit {
		return text[:limit] + "…"
	}
	return text
}

// liveResultError converts a transport failure into a tool result.
//
// These are real failures — the caller asked for live state and did not get it —
// so IsError is set, unlike a check that ran and found violations.
func liveResultError(what string, err *liveError) toolCallResult {
	return structuredErrorResult(what+": "+err.Message, map[string]any{
		"error":  err.Kind,
		"detail": err.Message,
	})
}
