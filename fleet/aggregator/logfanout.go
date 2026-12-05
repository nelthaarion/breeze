package aggregator

// Trace-correlated log stitching (§9C.2): given a trace id, return the log
// lines every service in that trace emitted while handling it, merged into one
// timestamp-ordered stream.
//
// # Why the aggregator stores no logs
//
// The obvious design is to ship log bodies alongside spans. It is also the
// wrong one. Every service already keeps its own bounded log ring buffer with
// its own search, and duplicating that here would mean carrying the fleet's
// entire log volume over the network, storing it twice, and inventing a second
// retention policy that disagrees with the first. Instead this file is a
// router: it asks each service that appears in the trace for its own logs for
// that trace id, and merges the answers. Storage stays where it already is, and
// a log line is only ever moved when someone actually looks at it.
//
// # Why partial results are a feature
//
// A fan-out over N services will sometimes find one of them gone — that is the
// normal state of affairs during exactly the incident someone is using this
// page to debug. Failing the whole panel because one service is unreachable
// would withhold the evidence from the services that *did* answer, at the
// moment it is most needed. Every response therefore carries a per-service
// status, and an unreachable service is reported as unavailable next to the
// logs that did arrive (§9C.4's resilience principle, applied per-source).

import (
	"context"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2/client"
	"github.com/nelthaarion/breeze/v2/dashboard"
)

// logFanoutTimeout bounds one service's log fetch.
//
// Deliberately short: this is a UI-blocking request against N services in
// parallel, so the user waits for the slowest one. A service that cannot answer
// in two seconds is more useful reported as unavailable than waited on — the
// panel renders, and the row says which source is missing.
const logFanoutTimeout = 2 * time.Second

// maxLogsPerService bounds how many lines one service may contribute.
//
// Without a cap, a single service logging in a tight loop inside one request
// would dominate the merged view and push every other service's lines off the
// end, which inverts the purpose of a cross-service panel.
const maxLogsPerService = 200

// TraceLog is one log line, tagged with the service it came from.
//
// dashboard.LogEntry is embedded rather than copied field-by-field so the shape
// the SPA already knows how to render stays identical — the only addition is
// attribution, which the per-service pages never needed because there the
// service was implicit.
type TraceLog struct {
	dashboard.LogEntry
	Service string `json:"service"`
}

// LogSource reports one service's participation in a fan-out.
//
// Present for every service in the trace, including the ones that answered, so
// the UI can distinguish "this service logged nothing for this request" from
// "this service could not be reached" — two very different facts that look
// identical if you only ship the lines that arrived.
type LogSource struct {
	Service string `json:"service"`

	// Available is false when the fetch failed for any reason. Error carries
	// the reason for display; it is not machine-interpreted.
	Available bool   `json:"available"`
	Error     string `json:"error,omitempty"`

	// Count is how many lines this service contributed.
	Count int `json:"count"`
}

// TraceLogs is the GET /fleet/api/traces/:id/logs response.
type TraceLogs struct {
	TraceID string     `json:"trace_id"`
	Logs    []TraceLog `json:"logs"`

	// Sources is per-service status, sorted by name. Always populated, even
	// when Logs is empty, because "who did we ask and what did they say" is
	// the part that makes an empty result interpretable.
	Sources []LogSource `json:"sources"`

	// Truncated is set when any service hit maxLogsPerService, so the UI can
	// say so rather than implying these are all the lines that exist.
	Truncated bool `json:"truncated,omitempty"`

	// Disabled explains why no fan-out was attempted, when none was.
	//
	// A separate field from an empty Logs list because the two mean opposite
	// things to someone debugging: "nobody logged anything for this request"
	// is a fact about the request, while "this feature is not configured" is
	// a fact about the deployment, and showing the second as the first sends
	// them looking for a missing log line that was never going to be there.
	Disabled string `json:"disabled,omitempty"`
}

// logFanout fetches and merges logs for one trace.
//
// Holds no state beyond its HTTP client and the token, so it can be built once
// at install and shared by every request.
type logFanout struct {
	client *client.Client

	// token is sent as X-Fleet-Token. The service side compares it against
	// dashboard.Config.ServiceToken in constant time and refuses log bodies
	// without it (§11.2) — logs are the most sensitive thing this feature
	// moves, so an unauthenticated fan-out is not offered as an option.
	token string
}

func newLogFanout(token string) *logFanout {
	return &logFanout{
		client: client.New(client.Config{Timeout: logFanoutTimeout}),
		token:  token,
	}
}

// Collect asks every service in the trace for its logs and merges them.
//
// Services are queried concurrently: serially, a five-service trace with one
// dead service would take five timeouts to render. Concurrently it takes one.
func (f *logFanout) Collect(ctx context.Context, trace Trace, endpoints map[string]string) TraceLogs {
	out := TraceLogs{TraceID: trace.TraceID, Logs: []TraceLog{}, Sources: []LogSource{}}
	if len(trace.Services) == 0 {
		return out
	}

	var (
		mu   sync.Mutex
		wg   sync.WaitGroup
		logs []TraceLog
		srcs []LogSource
	)
	for _, service := range trace.Services {
		endpoint, ok := endpoints[service]
		if !ok || endpoint == "" {
			// A service in the trace that never heartbeated an address,
			// or whose heartbeat carried no OpenAPI URL to derive one
			// from. Reported rather than skipped: silently omitting it
			// would read as "this service logged nothing".
			//
			// Locked even though this runs on the calling goroutine: the
			// fetch goroutines for services earlier in the loop are
			// already running and appending to this same slice, so an
			// unlocked append here races them and can drop an entry.
			mu.Lock()
			srcs = append(srcs, LogSource{
				Service: service,
				Error:   "no known dashboard address for this service",
			})
			mu.Unlock()
			continue

		}

		wg.Add(1)
		go func(service, endpoint string) {
			defer wg.Done()
			lines, err := f.fetch(ctx, endpoint, trace.TraceID)

			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				srcs = append(srcs, LogSource{Service: service, Error: err.Error()})
				return
			}
			if len(lines) > maxLogsPerService {
				lines = lines[:maxLogsPerService]
				out.Truncated = true
			}
			for _, line := range lines {
				logs = append(logs, TraceLog{LogEntry: line, Service: service})
			}
			srcs = append(srcs, LogSource{Service: service, Available: true, Count: len(lines)})
		}(service, endpoint)
	}
	wg.Wait()

	// Oldest-first: the panel sits under a waterfall that reads left to
	// right in time, and logs running the other way would fight it.
	sort.SliceStable(logs, func(i, j int) bool { return logs[i].Time.Before(logs[j].Time) })
	sort.Slice(srcs, func(i, j int) bool { return srcs[i].Service < srcs[j].Service })
	if logs != nil {
		out.Logs = logs
	}
	if srcs != nil {
		out.Sources = srcs
	}
	return out
}

// fanoutLogTabs are the dashboard's log tabs. A service keeps one buffer per tab and
// files a line on exactly one of them: application lines under app, request lines under
// http, failures under error or panic.
//
// The fan-out reads all of them. It used to send no level, which the endpoint answers
// with app, so the merged panel showed what each service did and never what went wrong:
// the line that says why a request failed is filed under error. A panel built to explain
// an incident that leaves out the failure is the opposite of what it is for.
var fanoutLogTabs = []string{"app", "http", "error", "panic", "warning"}

// fetch retrieves one service's logs for a trace id, from every tab, oldest first.
//
// One request per tab rather than a single request for all of them, because the
// endpoint has no such option and a service running an older dashboard would answer an
// unknown level with an empty list, which is indistinguishable from a trace that logged
// nothing. Any tab failing fails the service: a half-read answer reported as complete is
// exactly the evidence gap this exists to close.
func (f *logFanout) fetch(ctx context.Context, endpoint, traceID string) ([]dashboard.LogEntry, error) {
	// The tabs are independent reads, so they are issued together: one after another a
	// slow service cost five round trips, and the panel waited for all of them.
	type tabResult struct {
		entries []dashboard.LogEntry
		err     error
	}
	results := make([]tabResult, len(fanoutLogTabs))
	var wg sync.WaitGroup
	for i, tab := range fanoutLogTabs {
		wg.Add(1)
		go func(i int, tab string) {
			defer wg.Done()
			results[i].entries, results[i].err = f.fetchTab(ctx, endpoint, traceID, tab)
		}(i, tab)
	}
	wg.Wait()

	var all []dashboard.LogEntry
	for _, r := range results { // in tab order, so the error reported is deterministic
		if r.err != nil {
			return nil, r.err
		}
		all = append(all, r.entries...)
	}

	// Each tab arrives oldest first on its own; together they have no order until
	// sorted.
	sort.SliceStable(all, func(i, j int) bool { return all[i].Time.Before(all[j].Time) })
	return all, nil
}

// fetchTab retrieves one tab of one service's logs for a trace id.
func (f *logFanout) fetchTab(ctx context.Context, endpoint, traceID, tab string) ([]dashboard.LogEntry, error) {
	target := strings.TrimSuffix(endpoint, "/") + "/api/logs?trace_id=" + url.QueryEscape(traceID) +
		"&level=" + url.QueryEscape(tab)
	req := client.NewRequest("GET", target, nil).WithContext(ctx)
	if f.token != "" {
		req.SetHeader("X-Fleet-Token", f.token)
	}

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, err
	}
	if !resp.OK() {
		// The status is surfaced verbatim rather than mapped: 401 here
		// means the tokens disagree, which is a configuration mistake
		// worth showing plainly instead of flattening into "failed".
		return nil, &fanoutStatusError{status: resp.Status}
	}

	var entries []dashboard.LogEntry
	if err := json.Unmarshal(resp.Body, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

// fanoutStatusError is a non-2xx response from a service's log endpoint.
type fanoutStatusError struct{ status int }

func (e *fanoutStatusError) Error() string {
	switch e.status {
	case 401, 403:
		return "unauthorized (check service_token matches this service's dashboard config)"
	case 404:
		return "no log endpoint (is the dashboard installed on this service?)"
	default:
		return "log endpoint returned status " + strconv.Itoa(e.status)
	}
}

// logEndpoints works out each service's dashboard base URL from its heartbeat.
//
// A heartbeat can carry dashboard_url, the address the service gives for its own dashboard,
// and that is used when it is there. Before it existed the only address was openapi_url
// (§8.1.2), carried for the schema registry, and the dashboard was assumed to sit on the
// same origin under /dashboard; that is still the fallback for a service that sends no
// dashboard_url, so a fleet that has not been regenerated is read as it always was.
func (a *Aggregator) logEndpoints(services []string) map[string]string {
	if len(services) == 0 {
		return nil
	}
	want := make(map[string]struct{}, len(services))
	for _, s := range services {
		want[s] = struct{}{}
	}

	// The address comes from a heartbeat, and the fetch sends ServiceToken to
	// it. When heartbeats are unauthenticated that is a token-exfiltration
	// primitive, so it is only done for an authenticated fleet or an explicit
	// host allowlist.
	if a.cfg.IngestToken == "" && len(a.cfg.FetchAllowedHosts) == 0 {
		return nil
	}

	now := time.Now()

	// Only the services in the trace are looked at: building the whole registry snapshot
	// (every service, every instance, sorted) to pick out a handful was the cost of each
	// log request.
	type candidate struct {
		name, base string
		err        error
	}
	var candidates []candidate
	for name := range want {
		info, ok := a.registry.Service(name, now)
		if !ok {
			continue
		}
		if base := dashboardBase(info); base != "" {
			candidates = append(candidates, candidate{name: name, base: base})
		}
	}

	// Checked together: the guard resolves each host, and doing that one service at a time
	// put every unresolved name's latency in front of the first log line.
	var wg sync.WaitGroup
	for i := range candidates {
		wg.Add(1)
		go func(c *candidate) {
			defer wg.Done()
			c.err = a.checkFetch(c.base)
		}(&candidates[i])
	}
	wg.Wait()

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].name < candidates[j].name })
	out := make(map[string]string, len(candidates))
	for _, c := range candidates {
		if c.err != nil {
			if a.cfg.Logger != nil {
				a.cfg.Logger("warning", "log fan-out skipped "+c.name+": "+c.err.Error(), "fleet")
			}
			continue
		}
		out[c.name] = c.base
	}
	return out
}

// dashboardBase is the address to read a service's logs at: the one its heartbeat gave for its
// dashboard, or, where it gave none, the one derived from its OpenAPI URL.
func dashboardBase(info ServiceInfo) string {
	if base := normalizeDashboardURL(info.DashboardURL); base != "" {
		return base
	}
	return dashboardBaseFromOpenAPI(info.OpenAPIURL)
}

// normalizeDashboardURL cleans an address a heartbeat gave: an http or https URL with a host, its
// base path kept, without a query, a fragment, credentials or a trailing slash. Anything else is
// not an address, and the caller falls back.
func normalizeDashboardURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u.String()
}

// dashboardBaseFromOpenAPI turns "http://host/openapi.json" into
// "http://host/dashboard".
//
// Assumes the dashboard's default base path, which is what every service that
// has not deliberately moved it uses. A service that did move it will report as
// unavailable rather than being silently queried at the wrong path — a visible
// gap beats a confusing 404 attributed to the wrong cause.
func dashboardBaseFromOpenAPI(openapiURL string) string {
	if openapiURL == "" {
		return ""
	}
	u, err := url.Parse(openapiURL)
	if err != nil || u.Host == "" {
		return ""
	}
	u.Path = "/dashboard"
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
