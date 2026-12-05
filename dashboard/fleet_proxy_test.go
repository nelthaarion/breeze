package dashboard

// Tests for the Fleet View proxy: what the dashboard forwards to the aggregator and,
// more to the point, what it will and will not pass back to the browser.

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2"
)

// One Collector serves every test in this file. Install allocates the stores a real
// dashboard needs — about a megabyte that the package's tests, which share a process,
// keep reachable afterwards — and a separate one per test pushed the whole package
// over the heap bound TestGOMEMLIMIT_CausesMemoryReturnToOS checks. The proxy reads
// c.cfg on every request, so a test points the shared collector at its own aggregator
// by setting the fields it cares about; tests in this file do not run in parallel.
var (
	fleetProxyOnce      sync.Once
	fleetProxyRouter    *breeze.Router
	fleetProxyCollector *Collector
)

func newFleetProxyDashboard(t *testing.T, aggregatorURL string, mutate func(*Config)) *breeze.Router {
	t.Helper()
	fleetProxyOnce.Do(func() {
		fleetProxyRouter = breeze.NewRouter()
		cfg := DefaultConfig()
		cfg.DisableAuth = true
		// The Fleet routes are only registered when an aggregator is configured at install
		// time; every test replaces this placeholder with its own server.
		cfg.FleetAggregatorURL = "http://127.0.0.1:1"
		fleetProxyCollector = Install(nil, fleetProxyRouter, cfg)
	})
	c := fleetProxyCollector
	prev := c.cfg
	cfg := prev
	cfg.FleetAggregatorURL = aggregatorURL
	cfg.FleetAggregatorUsername, cfg.FleetAggregatorPassword = "", ""
	if mutate != nil {
		mutate(&cfg)
	}
	c.cfg = cfg
	// The proxy's client keeps connections to the previous test's server; start clean.
	if cl := c.fleetHTTP.Swap(nil); cl != nil {
		cl.CloseIdleConnections()
	}
	t.Cleanup(func() {
		c.cfg = prev
		if cl := c.fleetHTTP.Swap(nil); cl != nil {
			cl.CloseIdleConnections()
		}
	})
	return fleetProxyRouter
}

func jsonServer(t *testing.T, h func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The SPA treats every 401 as "your session ended" and sends the user to the login page.
// Passing the aggregator's 401 through put a user whose session was fine into a login
// loop, with nothing saying that the dashboard's aggregator credentials were the problem.
func TestFleetProxyDoesNotPassTheAggregatorsAuthFailureToTheBrowser(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		})
		router := newFleetProxyDashboard(t, srv.URL+"/fleet", nil)
		ctx := invokeAPI(t, router, "/dashboard/api/fleet/services")
		if ctx.Res.Status != 502 {
			t.Errorf("aggregator %d reached the browser as %d, want 502", status, ctx.Res.Status)
		}
		if !strings.Contains(string(ctx.Res.Body), "rejected the dashboard's credentials") {
			t.Errorf("the error does not say what is wrong: %s", ctx.Res.Body)
		}
	}
}

func TestFleetProxyForwardsCredentialsQueryAndStatus(t *testing.T) {
	var gotAuth, gotPath, gotQuery string
	srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath, gotQuery = r.Header.Get("Authorization"), r.URL.Path, r.URL.RawQuery
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"trace not found"}`))
	})
	router := newFleetProxyDashboard(t, srv.URL+"/fleet/", func(c *Config) {
		c.FleetAggregatorUsername, c.FleetAggregatorPassword = "viewer", "s3cret"
	})
	ctx := invokeAPI(t, router, "/dashboard/api/fleet/traces/abc?limit=5&tag=order_id%3A7")

	if ctx.Res.Status != 404 || !strings.Contains(string(ctx.Res.Body), "trace not found") {
		t.Errorf("a 404 from the aggregator was not passed on: %d %s", ctx.Res.Status, ctx.Res.Body)
	}
	if gotPath != "/fleet/api/traces/abc" {
		t.Errorf("aggregator saw path %q", gotPath)
	}
	if !strings.Contains(gotQuery, "limit=5") || !strings.Contains(gotQuery, "tag=order_id%3A7") {
		t.Errorf("query not forwarded: %q", gotQuery)
	}
	if !strings.HasPrefix(gotAuth, "Basic ") {
		t.Errorf("the aggregator credentials were not sent: %q", gotAuth)
	}
}

func TestFleetProxyRefusesAnAnswerLargerThanItWillForward(t *testing.T) {
	srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"x":"` + strings.Repeat("a", fleetProxyMaxBody+10) + `"}`))
	})
	router := newFleetProxyDashboard(t, srv.URL, nil)
	ctx := invokeAPI(t, router, "/dashboard/api/fleet/traces")
	if ctx.Res.Status != 502 || !strings.Contains(string(ctx.Res.Body), "too large") {
		t.Errorf("an oversized answer was forwarded truncated: %d (%d bytes)", ctx.Res.Status, len(ctx.Res.Body))
	}
}

// The log fan-out takes up to its own timeout plus a margin when a service is slow. One
// budget for every endpoint cut it off and called the aggregator unreachable.
func TestFleetProxyGivesTheLogsEndpointLongerThanTheOthers(t *testing.T) {
	origRead, origLogs := fleetReadTimeout, fleetLogsTimeout
	fleetReadTimeout, fleetLogsTimeout = 150*time.Millisecond, 1500*time.Millisecond
	t.Cleanup(func() { fleetReadTimeout, fleetLogsTimeout = origRead, origLogs })

	srv := jsonServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	router := newFleetProxyDashboard(t, srv.URL, nil)

	if ctx := invokeAPI(t, router, "/dashboard/api/fleet/services"); ctx.Res.Status != 502 {
		t.Errorf("a slow ordinary endpoint was not cut off: %d", ctx.Res.Status)
	}
	if ctx := invokeAPI(t, router, "/dashboard/api/fleet/traces/abc/logs"); ctx.Res.Status != 200 {
		t.Errorf("the logs endpoint was cut off at the ordinary budget: %d %s", ctx.Res.Status, ctx.Res.Body)
	}
}

func TestFleetProxyDoesNotFollowRedirectsOrPassHTML(t *testing.T) {
	var elsewhereHit atomic.Bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhereHit.Store(true)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"leaked":true}`))
	}))
	defer elsewhere.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/html") {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<script>alert(1)</script>`))
			return
		}
		http.Redirect(w, r, elsewhere.URL, http.StatusFound)
	}))
	defer srv.Close()
	router := newFleetProxyDashboard(t, srv.URL, func(c *Config) {
		c.FleetAggregatorUsername, c.FleetAggregatorPassword = "u", "p"
	})

	if ctx := invokeAPI(t, router, "/dashboard/api/fleet/redirect"); ctx.Res.Status != 502 || elsewhereHit.Load() {
		t.Errorf("a redirect was followed or passed on: status=%d followed=%v", ctx.Res.Status, elsewhereHit.Load())
	}
	if ctx := invokeAPI(t, router, "/dashboard/api/fleet/html"); ctx.Res.Status != 502 || strings.Contains(string(ctx.Res.Body), "<script>") {
		t.Errorf("HTML was served under the dashboard's origin: %d %s", ctx.Res.Status, ctx.Res.Body)
	}
}

// A Fleet poll makes several requests at once. With the default transport's two idle
// connections per host, every poll closed and reopened the rest.
func TestFleetProxyKeepsConnectionsToTheAggregatorBetweenPolls(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(60 * time.Millisecond) // long enough that the four requests overlap
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	router := newFleetProxyDashboard(t, srv.URL, nil)

	poll := func() {
		var wg sync.WaitGroup
		for _, p := range []string{"services", "topology", "incidents", "traces"} {
			wg.Add(1)
			go func(p string) {
				defer wg.Done()
				invokeAPI(t, router, "/dashboard/api/fleet/"+p)
			}(p)
		}
		wg.Wait()
	}
	poll()
	poll()
	poll()
	if got := conns.Load(); got > 4 {
		t.Errorf("%d connections opened for three four-request polls, want the first poll's four reused", got)
	}
}
