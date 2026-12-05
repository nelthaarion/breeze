package dashboard

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/nelthaarion/go-json-plus"
	"github.com/nelthaarion/breeze/v2"
	"github.com/nelthaarion/breeze/v2/scalar"
)

// jsonUnmarshal is the one place the dashboard's handlers decode a request body.
func jsonUnmarshal(body []byte, v any) error {
	return json.Unmarshal(body, v)
}

// jsonError writes {"error": message} with a status and returns it as the
// handler's result.
//
// Modelled on aggregator.writeJSON: one function so that every refusal from this
// package has the same shape, because the SPA reads `.error` off every failed
// response and a handler that answered with a bare string or a differently-named
// field would show up as an empty error box rather than a missing one.
//
// Only for single-key errors. Several sites here add a second field — the
// aggregator URL that could not be reached, the list of registered subsystems —
// and those are more useful than a uniform shape, so they build their own map.
// Widening this to accept extra keys would make the common call read worse to
// serve the exception.
func jsonError(ctx *breeze.Context, status int, message string) error {
	ctx.Status(status)
	return ctx.JSON(map[string]string{"error": message})
}

// API installs all dashboard HTTP routes on the given router.
//
// Route layout (under cfg.BasePath, default "/dashboard"):
//
//	GET  /dashboard                  → SPA shell
//	GET  /dashboard/assets/*         → static assets (CSS/JS embedded in SPA)
//	GET  /dashboard/api/overview     → Overview metrics
//	GET  /dashboard/api/routes       → Routes explorer
//	GET  /dashboard/api/api-explorer → API explorer route list
//	POST /dashboard/api/api-explorer → Execute an API request from the explorer
//	GET  /dashboard/api/requests     → Live requests (paginated)
//	GET  /dashboard/api/queries      → ORM query monitor
//	GET  /dashboard/api/cache        → Cache monitor
//	POST /dashboard/api/cache/clear  → Clear cache (optional prefix)
//	GET  /dashboard/api/queue        → Queue monitor
//	POST /dashboard/api/queue/retry  → Retry a failed job (needs SetJobRetrier)
//	GET  /dashboard/api/scheduler    → Scheduler
//	GET  /dashboard/api/logs         → Logs (level param)
//	GET  /dashboard/api/logs/counts  → Lines held per log tab
//	GET  /dashboard/api/db/tables    → Database Browser (needs SetDBInspector)
//	GET  /dashboard/api/health       → Health checks
//	GET  /dashboard/api/performance  → Runtime performance
//	GET  /dashboard/api/traffic      → Exact request counts by route and status class
//	GET  /dashboard/api/timeline     → Recent timelines
//	GET  /dashboard/api/timeline/:id → Single timeline by ID
//	GET  /dashboard/api/diagnostics  → Every subsystem's diagnostic report
//
// All routes are wrapped by AuthMiddleware.
//
// Split into four helpers below rather than one long body. The split is by
// dependency, not by length: the view routes need the extracted template
// directory and cannot be registered if extraction failed, the API routes need
// neither, and the WebSocket route needs the *Breeze rather than the *Router. Each
// helper takes exactly what it uses, which is what makes the failure branch below
// obviously correct — the API surface stays up when templates cannot be written.
func (c *Collector) registerRoutes(router *breeze.Router, app *breeze.Breeze) {
	// Every dashboard route is registered with HandleBlocking, never
	// Handle. The view routes render templates (a cache miss parses from
	// disk under a write lock), the DB routes issue SQL round trips, and
	// the API-explorer route makes an outbound HTTP request. None of that
	// may run on a gnet event-loop goroutine, where it would stall every
	// connection pinned to that reactor.
	//
	// Nothing is lost by it: the dashboard is an operator tool measured in
	// requests per minute, and the worker-pool hop it costs is invisible
	// next to the work these handlers actually do.
	base := strings.TrimSuffix(c.cfg.BasePath, "/")
	if base == "" {
		base = "/dashboard"
	}

	c.sessions = newSessionStore()
	auth := AuthMiddleware(c.cfg, c.sessions)

	// Templates are extracted to a temp directory because the Breeze
	// TemplateEngine reads from the filesystem. A failure here disables the
	// HTML half only: the API routes below still serve, which is what an
	// operator debugging the failure needs.
	dir, err := writeTemplates()
	if err != nil {
		router.HandleBlocking(breeze.GET, base, func(ctx *breeze.Context) error {
			ctx.Status(500)
			return ctx.WriteString("dashboard: failed to extract templates: " + err.Error())
		})
	} else {
		c.engine = templateEngine(dir)
		router.ServeStatic(base+"/assets", dir+"/public")
		c.registerAuthRoutes(router, base, dir)
		c.registerPageRoutes(router, base, auth)
	}

	c.registerAPIRoutes(router, base, auth)

	// ── WebSocket endpoint for real-time updates ──────────────────────────
	if app != nil {
		app.WebSocketWithGuard(base+"/ws", c.wsGuard, &wsHandler{hub: c.hub})
	}
}

// registerAuthRoutes installs the login page, the login POST and logout.
//
// These are the only dashboard routes that are not behind auth — they cannot be,
// since they are how a session is obtained — and they use their own template
// engine because the login page has a different layout from every other view.
func (c *Collector) registerAuthRoutes(router *breeze.Router, base, dir string) {
	loginEngine := breeze.NewTemplateEngine(breeze.TemplateConfig{
		ViewsDir:      dir + "/views",
		ComponentsDir: dir + "/components",
		LayoutFile:    dir + "/views/login_layout.html",
		DevMode:       false,
	})

	redirect := func(ctx *breeze.Context, loc string) error {
		ctx.Res = &breeze.HTTPResponse{
			Status:  302,
			Headers: map[string]string{"Location": loc},
			Body:    []byte("redirecting..."),
		}
		return nil
	}

	router.HandleBlocking(breeze.GET, base+"/login", func(ctx *breeze.Context) error {
		// Where to go once signed in: the page the person was heading for, when it is a
		// page of this dashboard, and the dashboard's home otherwise.
		next := safeNext(base, ctx.Query("next"))
		dest := base
		if next != "" {
			dest = next
		}
		// Authentication is switched off: there is nothing to sign in to.
		if c.cfg.DisableAuth {
			return redirect(ctx, dest)
		}
		// If already logged in, redirect to dashboard.
		cookie := ctx.Req.Header["cookie"]
		token := extractCookieValue(cookie, sessionCookieName)
		if _, ok := c.sessions.valid(token); ok {
			return redirect(ctx, dest)
		}
		data := map[string]any{
			"BasePath":   base,
			"LoginPath":  base + "/login",
			"PageTitle":  "Login",
			"Next":       next,
			"Configured": c.authConfigured(),
		}
		loginEngine.RenderView(ctx, "login", data)
		if ctx.Res != nil {
			setSecurityHeaders(ctx)
		}

		return nil
	})

	// ── Login POST — validates credentials, sets session cookie ────────
	router.HandleBlocking(breeze.POST, base+"/login", func(ctx *breeze.Context) error {
		defer func() {
			if ctx.Res != nil {
				setSecurityHeaders(ctx)
			}
		}()
		fail := func(status int, message string) error {
			ctx.Status(status)
			return ctx.JSON(map[string]any{"ok": false, "error": message})
		}
		if !requestOriginOK(ctx, false) {
			return fail(http.StatusForbidden, "cross-origin request blocked")
		}
		if c.cfg.DisableAuth {
			return ctx.JSON(map[string]any{"ok": true, "redirect": base})
		}
		if !c.authConfigured() {
			// With no credentials configured the comparison below would be between two
			// empty strings, and an empty username and password would sign in.
			return fail(http.StatusServiceUnavailable, "dashboard authentication is not configured")
		}
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
			Next     string `json:"next"`
		}
		body := ctx.Req.Body
		if err := jsonUnmarshal(body, &req); err != nil {
			return fail(http.StatusBadRequest, "invalid request body")
		}
		// The login endpoint is the primary brute-force target and was the one
		// path with no throttle at all (only the Basic-auth fallback had one).
		peer := dashboardPeer(ctx)
		if !c.sessions.allowLogin(peer, time.Now()) {
			ctx.SetHeader("Retry-After", strconv.Itoa(int(loginBlockDuration.Seconds())))
			return fail(http.StatusTooManyRequests, "too many failed attempts")
		}
		if !credentialsMatch(hashPass(c.cfg.Username), hashPass(c.cfg.Password), req.Username, req.Password) {
			c.sessions.recordLoginFailure(peer, time.Now())
			return fail(http.StatusUnauthorized, "invalid username or password")
		}
		c.sessions.clearLoginFailures(peer)
		token, err := c.sessions.create(req.Username)
		if err != nil {
			return fail(http.StatusInternalServerError, "could not create login session")
		}
		dest := base
		if next := safeNext(base, req.Next); next != "" {
			dest = next
		}
		// Build the response manually so Set-Cookie is included.
		// (ctx.JSON then ctx.SetHeader doesn't work because JSON
		// creates a response with shared headers that SetHeader
		// would copy-on-write, but the cookie needs to be on the
		// final response.)
		respBody, _ := json.Marshal(map[string]any{"ok": true, "redirect": dest})
		ctx.Res = &breeze.HTTPResponse{
			Status: 200,
			Headers: map[string]string{
				"Content-Type": "application/json",
				"Set-Cookie":   buildSessionCookie(token, base, int(sessionDuration.Seconds()), requestIsSecure(ctx)),
			},
			Body: respBody,
		}

		return nil
	})

	// ── Logout — destroys session, redirects to login ─────────────────
	router.HandleBlocking(breeze.GET, base+"/logout", func(ctx *breeze.Context) error {
		cookie := ctx.Req.Header["cookie"]
		token := extractCookieValue(cookie, sessionCookieName)
		c.sessions.destroy(token)
		ctx.Res = &breeze.HTTPResponse{
			Status: 302,
			Headers: map[string]string{
				"Location":   base + "/login",
				"Set-Cookie": buildSessionCookie("", base, 0, requestIsSecure(ctx)),
			},
			Body: []byte("redirecting..."),
		}

		return nil
	})
}

// registerPageRoutes installs one HTML route per dashboard page.
//
// Every page renders the same way, so the list is data and the handler is written
// once. auth is run inline through authorize rather than through c.wrap because a view
// route answers an unauthenticated request with a redirect to the login page, while
// wrap's callers are JSON endpoints that answer with a 401. Either way the page renders
// only when authorize says the request was let through: it used to render for every
// answer the middleware gave except a 302 or 401, which included the 429 and 503 refusals.
func (c *Collector) registerPageRoutes(router *breeze.Router, base string, auth breeze.HandlerFunc) {
	pages := []string{
		"overview", "routes", "api", "requests", "queries",
		"cache", "logs",
		"health", "performance", "timeline", "architecture",
		"events", "video", "database", "queue", "scheduler",
	}
	if c.cfg.FleetAggregatorURL != "" {
		pages = append(pages, "fleet")
	}

	serve := func(page string) breeze.HandlerFunc {
		return func(ctx *breeze.Context) error {
			ok, err := authorize(auth, ctx)
			if err != nil {
				return err
			}
			if !ok {
				if ctx.Res != nil {
					setSecurityHeaders(ctx)
				}
				return nil
			}
			c.renderPage(ctx, page)

			return nil
		}
	}

	// Index route — auth + render overview
	router.HandleBlocking(breeze.GET, base, serve("overview"))
	for _, page := range pages {
		router.HandleBlocking(breeze.GET, base+"/"+page, serve(page))
	}
}

// registerAPIRoutes installs the JSON API under base+"/api".
//
// Registered whether or not template extraction succeeded, which is the reason
// this is a separate function: the API is what a script, the fleet aggregator and
// the MCP live tools read, and none of them need the HTML.
func (c *Collector) registerAPIRoutes(router *breeze.Router, base string, auth breeze.HandlerFunc) {
	api := base + "/api"

	router.HandleBlocking(breeze.GET, api+"/overview", c.wrap(auth, c.handleOverview))
	router.HandleBlocking(breeze.GET, api+"/routes", c.wrap(auth, c.handleRoutes))
	router.HandleBlocking(breeze.GET, api+"/api-explorer", c.wrap(auth, c.handleAPIExplorerList))
	router.HandleBlocking(breeze.POST, api+"/api-explorer", c.wrap(auth, c.handleAPIExplorerExec))
	router.HandleBlocking(breeze.GET, api+"/requests", c.wrap(auth, c.handleRequests))
	router.HandleBlocking(breeze.GET, api+"/queries", c.wrap(auth, c.handleQueries))
	router.HandleBlocking(breeze.GET, api+"/cache", c.wrap(auth, c.handleCache))
	router.HandleBlocking(breeze.POST, api+"/cache/clear", c.wrap(auth, c.handleCacheClear))
	router.HandleBlocking(breeze.GET, api+"/logs", c.wrapService(auth, c.handleLogs))
	router.HandleBlocking(breeze.GET, api+"/logs/counts", c.wrap(auth, c.handleLogCounts))
	router.HandleBlocking(breeze.GET, api+"/queue", c.wrap(auth, c.handleQueue))
	router.HandleBlocking(breeze.POST, api+"/queue/retry", c.wrap(auth, c.handleQueueRetry))
	router.HandleBlocking(breeze.GET, api+"/scheduler", c.wrap(auth, c.handleScheduler))

	router.HandleBlocking(breeze.GET, api+"/health", c.wrap(auth, c.handleHealth))
	router.HandleBlocking(breeze.GET, api+"/performance", c.wrap(auth, c.handlePerformance))
	router.HandleBlocking(breeze.GET, api+"/traffic", c.wrap(auth, c.handleTraffic))
	router.HandleBlocking(breeze.GET, api+"/timeline", c.wrap(auth, c.handleTimelineList))
	router.HandleBlocking(breeze.GET, api+"/timeline/:id", c.wrap(auth, c.handleTimelineGet))
	router.HandleBlocking(breeze.GET, api+"/architecture", c.wrap(auth, c.handleArchitecture))
	router.HandleBlocking(breeze.GET, api+"/events", c.wrap(auth, c.handleEvents))
	router.HandleBlocking(breeze.GET, api+"/video", c.wrap(auth, c.handleVideo))
	router.HandleBlocking(breeze.GET, api+"/capabilities", c.wrap(auth, c.handleCapabilities))
	// Diagnostics is wrapService, not wrap: the fleet aggregator fans out to it on
	// a human's behalf when assembling a cross-service picture, exactly as it does
	// for logs, and it has no session cookie to present.
	router.HandleBlocking(breeze.GET, api+"/diagnostics", c.wrapService(auth, c.handleDiagnostics))
	if c.cfg.FleetAggregatorURL != "" {
		router.HandleBlocking(breeze.GET, api+"/fleet/*path", c.wrap(auth, c.handleFleetProxy))
	}

	router.HandleBlocking(breeze.GET, api+"/db/tables", c.wrap(auth, c.handleDBTables))
	router.HandleBlocking(breeze.GET, api+"/db/tables/:name", c.wrap(auth, c.handleDBTableData))
	router.HandleBlocking(breeze.POST, api+"/db/tables/:name/rows", c.wrap(auth, c.handleDBTableInsert))
	router.HandleBlocking(breeze.PUT, api+"/db/tables/:name/rows/:pk", c.wrap(auth, c.handleDBTableUpdate))
	router.HandleBlocking(breeze.DELETE, api+"/db/tables/:name/rows/:pk", c.wrap(auth, c.handleDBTableDelete))
}

// viewData builds the template data passed to every dashboard view.
// It includes the current page name, the base path for URL construction,
// the assets path, and the page title.
func (c *Collector) viewData(ctx *breeze.Context, page string) map[string]any {
	style, script := assetNames(c.cfg.DevMode)
	return map[string]any{
		"Page":         page,
		"BasePath":     strings.TrimSuffix(c.cfg.BasePath, "/"),
		"AssetsPath":   strings.TrimSuffix(c.cfg.BasePath, "/") + "/assets",
		"StyleFile":    style,
		"ScriptFile":   script,
		"PageTitle":    pageLabelFor(page),
		"FleetEnabled": c.cfg.FleetAggregatorURL != "",
		"VideoEnabled": c.VideoAttached(),
	}
}

// pageLabelFor returns the human-readable title for a dashboard page.
func pageLabelFor(page string) string {
	titles := map[string]string{
		"overview":     "Overview",
		"routes":       "Routes",
		"api":          "API Explorer",
		"requests":     "Live Requests",
		"queries":      "Database Queries",
		"cache":        "Cache",
		"logs":         "Logs",
		"health":       "Health",
		"performance":  "Performance",
		"timeline":     "Timeline",
		"architecture": "Architecture",
		"events":       "Events",
		"video":        "Video Streaming",
		"fleet":        "Fleet View",
	}

	if t, ok := titles[page]; ok {
		return t
	}
	return page
}

// wrap runs the auth middleware then the given handler.
//
// The handler runs only when authorize reports that the middleware let the request through.
// Every other outcome — a redirect, a 401, a 429 from the login throttle, a 503 because no
// credentials are configured, a 500 — is the middleware's finished answer, and is returned
// as it is. (The previous check recognised 401, 403 and 302 and treated anything else as
// "authenticated", so the throttle and the "not configured" refusals ran the handler and
// returned the dashboard's data under their status code.)
func (c *Collector) wrap(auth breeze.HandlerFunc, h breeze.HandlerFunc) breeze.HandlerFunc {
	return func(ctx *breeze.Context) error {
		ok, err := authorize(auth, ctx)
		if err != nil {
			return err
		}
		if ok {
			_ = h(ctx)
		}
		if ctx.Res != nil {
			setSecurityHeaders(ctx)
		}

		return nil
	}
}

// wrapService is wrap plus a service-to-service path, for endpoints the fleet
// aggregator fans out to on a human's behalf (§9C.2).
//
// The aggregator has no session cookie and no dashboard password — giving it one
// would mean putting the credential a person logs in with into another process's
// config. It instead presents ServiceToken, and this wrapper accepts that in
// place of a session. Order matters: the token is checked first, so a valid
// service call never depends on the browser auth path it cannot satisfy.
//
// When ServiceToken is unset there is no service path at all and this behaves
// exactly like wrap. That is what keeps the feature opt-in: an operator who
// never configures a token has not silently opened a second way in.
func (c *Collector) wrapService(auth breeze.HandlerFunc, h breeze.HandlerFunc) breeze.HandlerFunc {
	return func(ctx *breeze.Context) error {
		if token := ctx.Req.Header["x-fleet-token"]; token != "" {
			if c.cfg.ServiceToken == "" ||
				subtle.ConstantTimeCompare(hashPass(token), hashPass(c.cfg.ServiceToken)) != 1 {
				// A presented-but-wrong token is rejected outright
				// rather than falling through to session auth. Falling
				// through would turn a token typo into a confusing
				// login redirect instead of the 401 that names the
				// actual problem.
				ctx.Status(401)
				_ = ctx.JSON(map[string]any{"error": "unauthorized"})
				setSecurityHeaders(ctx)
				return nil
			}
			_ = h(ctx)
			if ctx.Res != nil {
				setSecurityHeaders(ctx)
			}
			return nil
		}

		return c.wrap(auth, h)(ctx)
	}
}

// ─── Handlers ────────────────────────────────────────────────────────────

func (c *Collector) handleOverview(ctx *breeze.Context) error {
	m := c.Metrics()
	// The count only. This used to copy every captured request (up to MaxRequests
	// records) to take len() of the copy.
	recent := c.requests.Len()
	history := c.MetricsHistory(60)
	return ctx.JSON(map[string]any{
		"metrics":        m,
		"history":        history,
		"routes":         len(c.RouteStats()),
		"requests":       recent,
		"cache":          c.CacheStats(),
		"collector":      c.cfg.Enabled,
		"total_views":    c.requestsTotal.Load(),
		"unique_viewers": c.UniqueIPCount(),
		"today_viewers":  c.TodayCount(),
		"daily_counts":   c.DailyCounts(),
		"storage_type":   c.cfg.StorageType,
	})
}

// handleRoutes serves the routing table with live statistics and, for each
// route, the description its author wrote.
//
// # Why the descriptions are joined here
//
// The two facts live in different places and neither side can produce both. The
// collector knows what traffic a route has seen and nothing about what it is for;
// the Scalar registry knows the sentence the developer wrote and nothing about
// traffic. Joining them at read time is the only place both are in scope, and it
// costs one map build per request to this endpoint — an operator-facing page
// measured in requests per minute.
//
// The alternative would have been to copy the summary into the route accumulator
// at registration, which sounds cheaper and is worse: it would put a second copy
// of the documentation in a hot-path struct, and a route that gained a Doc
// wrapper after its first request would keep reporting the old one forever.
//
// # Why documented is reported explicitly
//
// A route with no Doc wrapper is absent from the OpenAPI document, which to
// anything consuming that document means "this endpoint does not exist". That is
// a real defect and it is invisible from the outside, so the join reports which
// routes it could not find rather than silently returning blank summaries.
func (c *Collector) handleRoutes(ctx *breeze.Context) error {
	return ctx.JSON(c.routesPayload())
}

// routesPayload is what the routes endpoint serves: every application route with
// its documentation and, where it has been measured, its traffic.
//
// A function of its own, not the body of the handler, because the handler is no
// longer the only reader. An MCP endpoint embedded in this process answers the same
// question from this function (see local.go), so the shaping is written once and the
// two transports cannot describe the same service differently.
func (c *Collector) routesPayload() []RouteStat {
	base := strings.TrimSuffix(c.cfg.BasePath, "/")
	if base == "" {
		base = "/dashboard"
	}

	// Keyed by "METHOD /openapi/{path}", which is the form the registry stores.
	// Route patterns are converted to match rather than the other way round: the
	// registry is the side that also feeds the OpenAPI document, and rewriting it
	// here would be inventing a second normalisation.
	docs := make(map[string]scalar.RouteDoc, 16)
	for _, r := range scalar.Routes() {
		docs[strings.ToUpper(r.Method)+" "+r.Path] = r.Doc
	}

	stats := c.RouteStats()
	for i := range stats {
		describeRoute(&stats[i], docs)
	}

	// Merge with the static route table so routes that haven't been hit
	// yet still appear in the explorer. Skip dashboard's own routes —
	// they're not application routes and would just add noise.
	seen := make(map[string]bool, len(stats))
	for _, s := range stats {
		seen[s.Method+" "+s.Pattern] = true
	}
	for _, rt := range c.router.RoutesInfo() {
		pattern := rt.Pattern()
		// Skip dashboard's own routes.
		if pattern == base || strings.HasPrefix(pattern, base+"/") {
			continue
		}
		// Skip static file serving routes.
		if strings.HasSuffix(pattern, "/*filepath") {
			continue
		}
		key := string(rt.Method()) + " " + pattern
		if !seen[key] {
			stat := RouteStat{
				Method:     string(rt.Method()),
				Pattern:    pattern,
				Controller: "",
				Requests:   0,
			}
			describeRoute(&stat, docs)
			stats = append(stats, stat)
		}
	}
	return stats
}

// describeRoute fills a RouteStat's documentation fields from the registry.
//
// Takes a pointer rather than returning a copy because it is called in a loop
// over a slice the caller owns, and copying a struct with three slices in it per
// route to achieve the same effect would be noise.
func describeRoute(stat *RouteStat, docs map[string]scalar.RouteDoc) {
	doc, found := docs[strings.ToUpper(stat.Method)+" "+breezeToOpenAPIPath(stat.Pattern)]
	if !found {
		return
	}
	stat.Documented = true
	stat.Summary = doc.Title
	stat.Description = doc.Description
	stat.Tags = doc.Tags
}

func (c *Collector) handleRequests(ctx *breeze.Context) error {
	return ctx.JSON(c.requestsPayload(ctx))
}

// requestsPayload is what the requests endpoint serves, filtered by the query.
func (c *Collector) requestsPayload(q query) []RequestRecord {
	n := atoiDefault(q.Query("limit"), 200)
	method := q.Query("method")
	status := q.Query("status")
	route := q.Query("route")
	user := q.Query("user")
	all := c.Requests(n)
	out := make([]RequestRecord, 0, len(all))
	for _, r := range all {
		if method != "" && r.Method != method {
			continue
		}
		if status != "" && !statusMatch(status, r.Status) {
			continue
		}
		if route != "" && !strings.Contains(r.Route, route) && !strings.Contains(r.Path, route) {
			continue
		}
		if user != "" && !strings.EqualFold(r.User, user) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func (c *Collector) handleQueries(ctx *breeze.Context) error {
	return ctx.JSON(c.queriesPayload(ctx))
}

// queriesPayload is what the queries endpoint serves: the most recent queries within the limit
// (the window that is searched, not the number returned), oldest first, narrowed to the slow ones
// and to those whose statement contains q.
//
// Only what the application pushed is here. The framework does not record a query itself: the
// application's data layer has to call PushQuery, so an empty list says that nothing was pushed.
// The arguments of a query are held and are deliberately not served.
func (c *Collector) queriesPayload(params query) []queryEvent {
	n := atoiDefault(params.Query("limit"), 200)
	if n < 1 {
		n = 1
	}
	if n > c.cfg.MaxQueries {
		n = c.cfg.MaxQueries
	}
	slowOnly := params.Query("slow") == "1" || strings.EqualFold(params.Query("slow"), "true")
	search := strings.TrimSpace(params.Query("q"))
	all := c.Queries(n)
	searchLower := strings.ToLower(search)
	out := make([]queryEvent, 0, len(all))
	for _, q := range all {
		if slowOnly && !q.Slow {
			continue
		}
		if searchLower != "" && !strings.Contains(strings.ToLower(q.SQL), searchLower) {
			continue
		}
		out = append(out, queryEvent{
			ID: q.ID, Time: q.Time.UTC().Format(time.RFC3339Nano), SQL: q.SQL,
			DurationUS: q.Duration, Rows: q.Rows, File: q.File, Line: q.Line,
			Slow: q.Slow, Error: q.Error,
		})
	}
	return out
}

func (c *Collector) handleCache(ctx *breeze.Context) error {
	return ctx.JSON(c.CacheStats())
}

func (c *Collector) handleLogs(ctx *breeze.Context) error {
	return ctx.JSON(c.logsPayload(ctx))
}

// logsPayload is what the logs endpoint serves: one tab, newest lines within the
// limit, narrowed by a substring and/or a trace id.
func (c *Collector) logsPayload(params query) []LogEntry {
	level := params.Query("level")

	if level == "" {
		level = "app"
	}
	n := atoiDefault(params.Query("limit"), 500)
	q := params.Query("q")
	traceID := params.Query("trace_id")
	all := c.Logs(level, n)
	if all == nil {
		// A level nobody recognises: an empty list, not JSON null, which the page cannot map over.
		all = []LogEntry{}
	}
	if q == "" && traceID == "" {
		return all
	}
	needle := strings.ToLower(q)
	out := make([]LogEntry, 0, len(all))
	for _, e := range all {
		if traceID != "" && e.TraceID != traceID {
			continue
		}
		if needle == "" || strings.Contains(strings.ToLower(e.Message), needle) {
			out = append(out, e)
		}
	}
	return out
}

func (c *Collector) handleCapabilities(ctx *breeze.Context) error {
	return ctx.JSON(c.capabilitiesPayload())
}

// redactURL drops any credentials embedded in a URL, so it can be shown in an error.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.User = nil
	return u.String()
}

// handleFleetProxy keeps aggregator credentials and topology off the browser.
// Only GET is registered: Fleet View is observability and must not mutate the
// aggregator through the dashboard seam.
//
// What it forwards is deliberately narrow, because it attaches the dashboard's aggregator
// credentials to a request whose path comes from the browser: the path must be plain URL
// path characters with no dot segments (so it cannot climb out of /api/ to something the
// credentials were never meant for), a redirect is returned rather than followed, and only a
// JSON answer is passed back, so a page the aggregator (or something it proxies) serves cannot
// be rendered under the dashboard's origin.
func (c *Collector) handleFleetProxy(ctx *breeze.Context) error {
	path := strings.TrimPrefix(ctx.GetParam("path"), "/")
	base := strings.TrimSuffix(c.cfg.FleetAggregatorURL, "/")
	if !validFleetPath(path) {
		return jsonError(ctx, http.StatusBadRequest, "invalid fleet path")
	}
	u := base + "/api/" + path
	if raw := ctx.Req.Query.Encode(); raw != "" {
		u += "?" + raw
	}
	shown := redactURL(base)

	reqCtx, cancel := context.WithTimeout(context.Background(), fleetProxyTimeout(path))
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u, nil)
	if err != nil {
		ctx.Status(502)
		return ctx.JSON(map[string]any{"error": "fleet aggregator unreachable", "url": shown})
	}
	if c.cfg.FleetAggregatorUsername != "" && c.cfg.FleetAggregatorPassword != "" {
		req.SetBasicAuth(c.cfg.FleetAggregatorUsername, c.cfg.FleetAggregatorPassword)
	}
	resp, err := c.fleetClient().Do(req)
	if err != nil {
		ctx.Status(502)
		return ctx.JSON(map[string]any{"error": "fleet aggregator unreachable", "url": shown})
	}
	defer resp.Body.Close()

	// The aggregator refused the dashboard's own credentials. That must not reach the browser
	// as a 401: the SPA answers every 401 by sending the user to the login page, which accepts
	// their (valid) session and returns them here, to the same 401 — a login loop that never
	// says what is wrong. It is a gateway problem, reported as one.
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		ctx.Status(502)
		return ctx.JSON(map[string]any{
			"error": "fleet aggregator rejected the dashboard's credentials (check fleet_aggregator_username and fleet_aggregator_password)",
			"url":   shown,
		})
	}

	// One byte past the limit is read so that an answer over it is recognised: truncating
	// at the limit passed on a cut-off document that the browser then failed to parse.
	body, err := io.ReadAll(io.LimitReader(resp.Body, fleetProxyMaxBody+1))
	if err != nil {
		ctx.Status(502)
		return ctx.JSON(map[string]any{"error": "fleet aggregator response unreadable"})
	}
	if len(body) > fleetProxyMaxBody {
		ctx.Status(502)
		return ctx.JSON(map[string]any{"error": "fleet aggregator response too large to forward"})
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); !strings.HasPrefix(ct, "application/json") {
		ctx.Status(502)
		return ctx.JSON(map[string]any{"error": "fleet aggregator answered with something other than JSON"})
	}
	ctx.Res = &breeze.HTTPResponse{Status: resp.StatusCode, Headers: map[string]string{"Content-Type": "application/json"}, Body: body}

	return nil
}

// fleetProxyMaxBody is the largest aggregator answer the proxy passes on.
const fleetProxyMaxBody = 8 << 20

// fleetProxyTimeout is how long one proxied request may take.
//
// The trace-logs endpoint fans out to every service in the trace, each given two seconds, so
// it can legitimately take that long plus the aggregator's own margin; every other endpoint
// answers from memory in milliseconds. One two-second budget for all of them cut the logs
// request off exactly when a service was slow or down, which is the case that panel is for,
// and reported it as "aggregator unreachable".
func fleetProxyTimeout(path string) time.Duration {
	if strings.HasSuffix(path, "/logs") {
		return fleetLogsTimeout
	}
	return fleetReadTimeout
}

// The two budgets, variables only so a test need not wait seconds to see one expire.
var (
	fleetReadTimeout = 2 * time.Second
	fleetLogsTimeout = 6 * time.Second
)

// fleetClient returns the proxy's HTTP client, building it on first use.
//
// A client of its own rather than http.DefaultClient: the default transport keeps two idle
// connections per host, and the Fleet page makes four requests at a time, so every poll
// closed and reopened connections to the aggregator. Redirects are returned, not followed,
// so a reply cannot point the dashboard's credentials at some other address.
func (c *Collector) fleetClient() *http.Client {
	if cl := c.fleetHTTP.Load(); cl != nil {
		return cl
	}
	cl := &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:          16,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 6 * time.Second,
			ForceAttemptHTTP2:     true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if c.fleetHTTP.CompareAndSwap(nil, cl) {
		return cl
	}
	return c.fleetHTTP.Load()
}

func (c *Collector) handleHealth(ctx *breeze.Context) error {
	return ctx.JSON(c.RunHealthChecks())
}

func (c *Collector) handlePerformance(ctx *breeze.Context) error {
	return ctx.JSON(c.performancePayload())
}

// performancePayload is what the performance endpoint serves: the runtime's numbers
// now, and the sampled history behind them.
func (c *Collector) performancePayload() map[string]any {
	hist := c.MetricsHistory(120)
	pm := buildPerfMetrics(c)
	return map[string]any{
		"current": pm,
		"history": hist,
	}
}

func (c *Collector) handleTimelineList(ctx *breeze.Context) error {
	return ctx.JSON(c.timelineListPayload(ctx))
}

// timelineListPayload is what the timeline endpoint serves: the most recent timelines within
// the limit, oldest first.
//
// A timeline exists only for a request that ran while a browser had the dashboard open
// (Middleware attaches the recorder before the handler runs, and only then), so an empty list
// is the ordinary answer of a dashboard nobody was watching, not a sign that nothing was slow.
func (c *Collector) timelineListPayload(q query) []Timeline {
	return c.Timelines(atoiDefault(q.Query("limit"), 50))
}

func (c *Collector) handleTimelineGet(ctx *breeze.Context) error {
	t, ok := c.timelineByID(ctx.Param("id"))
	if !ok {
		return jsonError(ctx, 404, "timeline not found")
	}
	return ctx.JSON(t)
}

// timelineByID is what the timeline/:id endpoint serves: the timeline of one request, found by
// the id of that request.
func (c *Collector) timelineByID(id string) (Timeline, bool) {
	return c.timelines.Find(func(t *Timeline) bool { return t.ID == id })
}

func (c *Collector) handleArchitecture(ctx *breeze.Context) error {
	return ctx.JSON(c.architecturePayload())
}

// architecturePayload is what the architecture endpoint serves: the connections the
// application declared, with their status, and the counts by status.
func (c *Collector) architecturePayload() map[string]any {
	conns := c.Connections()
	for i := range conns {
		conns[i] = c.redactConnection(conns[i])
	}

	// Aggregate stats
	total := len(conns)
	connected := 0
	degraded := 0
	disconnected := 0
	unknown := 0
	for _, conn := range conns {
		switch conn.Status {
		case StatusConnected:
			connected++
		case StatusDegraded:
			degraded++
		case StatusDisconnected:
			disconnected++
		default:
			unknown++
		}
	}

	return map[string]any{
		"connections":  conns,
		"total":        total,
		"connected":    connected,
		"degraded":     degraded,
		"disconnected": disconnected,
		"unknown":      unknown,
	}
}

func (c *Collector) handleDBTables(ctx *breeze.Context) error {
	inspector := c.DBInspector()
	if inspector == nil {
		return ctx.JSON(map[string]any{"tables": []TableInfo{}})
	}
	tables, err := inspector.Tables()
	if err != nil {
		ctx.Status(500)
		return ctx.JSON(map[string]any{"error": err.Error()})
	}
	return ctx.JSON(map[string]any{"tables": tables})
}

func (c *Collector) handleDBTableData(ctx *breeze.Context) error {
	inspector := c.DBInspector()
	if inspector == nil {
		return ctx.JSON(TableData{Table: ctx.Param("name"), Page: 1, PageSize: 50, Total: 0, Rows: []map[string]any{}, Columns: []TableColumn{}})
	}
	// Reads name a table too, and the inspector is the application's code: it may well put the
	// name into a statement. Only a table the inspector itself lists is browsable, which is the
	// rule the write path already applied (so a request cannot ask for sqlite_master or a
	// system catalogue the application never meant to expose).
	table := ctx.Param("name")
	if listed, err := tableListed(inspector, table); err != nil {
		ctx.Status(500)
		return ctx.JSON(map[string]any{"error": err.Error()})
	} else if !listed {
		return jsonError(ctx, 404, "unknown table: "+table)
	}
	page, pageSize := clampPage(atoiDefault(ctx.Query("page"), 1), atoiDefault(ctx.Query("page_size"), 50))
	search := ctx.Query("search")
	if len(search) > maxDBSearch {
		search = strings.ToValidUTF8(search[:maxDBSearch], "")
	}
	data, err := inspector.TableData(table, page, pageSize, search)
	if err != nil {
		ctx.Status(500)
		return ctx.JSON(map[string]any{"error": err.Error()})
	}
	data.Writable = c.cfg.AllowWrites && c.DBWriter() != nil
	return ctx.JSON(data)
}

// tableListed reports whether the inspector lists a table by that name.
func tableListed(inspector DBInspector, name string) (bool, error) {
	tables, err := inspector.Tables()
	if err != nil {
		return false, err
	}
	for _, t := range tables {
		if t.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// writableGuard checks that the Database Browser's write path is enabled
// (Config.AllowWrites + a configured DBWriter) and that table is a table
// the inspector actually reports, so writes can't target an unlisted or
// hand-crafted table name. On failure it writes the appropriate error
// response to ctx and returns ok=false; callers must return immediately.
func (c *Collector) writableGuard(ctx *breeze.Context, table string) (DBWriter, bool) {
	if !c.cfg.AllowWrites {
		ctx.Status(403)
		ctx.JSON(map[string]any{"error": "writes are not enabled"})
		return nil, false
	}
	writer := c.DBWriter()
	inspector := c.DBInspector()
	if writer == nil || inspector == nil {
		ctx.Status(403)
		ctx.JSON(map[string]any{"error": "writes are not enabled"})
		return nil, false
	}
	listed, err := tableListed(inspector, table)
	if err != nil {
		ctx.Status(500)
		ctx.JSON(map[string]any{"error": err.Error()})
		return nil, false
	}
	if !listed {
		ctx.Status(400)
		ctx.JSON(map[string]any{"error": "unknown table: " + table})
		return nil, false
	}
	return writer, true
}

// badWrite answers a write request that failed validation.
func badWrite(ctx *breeze.Context, err error) error {
	ctx.Status(400)
	return ctx.JSON(map[string]any{"error": err.Error()})
}

func (c *Collector) handleDBTableInsert(ctx *breeze.Context) error {
	table := ctx.Param("name")
	writer, ok := c.writableGuard(ctx, table)
	if !ok {
		return nil
	}
	var req struct {
		Values map[string]any `json:"values"`
	}
	if err := jsonUnmarshal(ctx.Req.Body, &req); err != nil {
		ctx.Status(400)
		return ctx.JSON(map[string]any{"error": "invalid request body"})
	}
	if err := validateWriteKeys(tableColumns(c.DBInspector(), table), req.Values, nil, false); err != nil {
		return badWrite(ctx, err)
	}
	row, err := writer.InsertRow(table, req.Values)
	if err != nil {
		ctx.Status(400)
		return ctx.JSON(map[string]any{"error": err.Error()})
	}
	c.invalidateTableCache(table)
	c.RecordLog("app", LogEntry{Time: now(), Source: "dashboard",
		Message: fmt.Sprintf("db write: insert into %s (by %s)", table, auditUser(ctx))})
	ctx.Status(201)
	return ctx.JSON(row)
}

func (c *Collector) handleDBTableUpdate(ctx *breeze.Context) error {
	table := ctx.Param("name")
	writer, ok := c.writableGuard(ctx, table)
	if !ok {
		return nil
	}
	pk, err := parsePKStrict(ctx.Param("pk"))
	if err != nil {
		return badWrite(ctx, err)
	}
	var req struct {
		Values map[string]any `json:"values"`
	}
	if err := jsonUnmarshal(ctx.Req.Body, &req); err != nil {
		ctx.Status(400)
		return ctx.JSON(map[string]any{"error": "invalid request body"})
	}
	if err := validateWriteKeys(tableColumns(c.DBInspector(), table), req.Values, pk, true); err != nil {
		return badWrite(ctx, err)
	}
	err = writer.UpdateRow(table, pk, req.Values)
	if errors.Is(err, ErrRowNotFound) {
		ctx.Status(404)
		return ctx.JSON(map[string]any{"error": "row not found"})
	}
	if err != nil {
		ctx.Status(400)
		return ctx.JSON(map[string]any{"error": err.Error()})
	}
	c.invalidateTableCache(table)
	c.RecordLog("app", LogEntry{Time: now(), Source: "dashboard",
		Message: fmt.Sprintf("db write: update %s pk=%s (by %s)", table, ctx.Param("pk"), auditUser(ctx))})
	return ctx.JSON(map[string]any{"ok": true})
}

func (c *Collector) handleDBTableDelete(ctx *breeze.Context) error {
	table := ctx.Param("name")
	writer, ok := c.writableGuard(ctx, table)
	if !ok {
		return nil
	}
	pk, err := parsePKStrict(ctx.Param("pk"))
	if err != nil {
		return badWrite(ctx, err)
	}
	if err := validateWriteKeys(tableColumns(c.DBInspector(), table), nil, pk, true); err != nil {
		return badWrite(ctx, err)
	}
	err = writer.DeleteRow(table, pk)
	if errors.Is(err, ErrRowNotFound) {
		ctx.Status(404)
		return ctx.JSON(map[string]any{"error": "row not found"})
	}
	if err != nil {
		ctx.Status(400)
		return ctx.JSON(map[string]any{"error": err.Error()})
	}
	c.invalidateTableCache(table)
	c.RecordLog("app", LogEntry{Time: now(), Source: "dashboard",
		Message: fmt.Sprintf("db write: delete from %s pk=%s (by %s)", table, ctx.Param("pk"), auditUser(ctx))})
	ctx.Status(204)

	return nil
}

// ─── Helpers ──────────────────────────────────────────────────────────────

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}

// statusMatch supports both exact ("200") and range ("5xx", "4xx") filters.
func statusMatch(filter string, status int) bool {
	if filter == "" {
		return true
	}
	filter = strings.ToLower(strings.TrimSpace(filter))
	if strings.HasSuffix(filter, "xx") {
		prefix := filter[:len(filter)-2]
		class, err := strconv.Atoi(prefix)
		if err != nil {
			return false
		}
		return status/100 == class
	}
	v, err := strconv.Atoi(filter)
	if err != nil {
		return false
	}
	return v == status
}

// buildPerfMetrics assembles a detailed runtime performance snapshot from a
// FRESH runtime.ReadMemStats() call.
//
// We do NOT reuse the cached MetricsSnapshot from the sampler because:
//  1. The sampler runs at 1Hz, so the cached value could be up to 1s stale.
//  2. The Performance page should show current data when the user opens it.
//  3. The sampler's MetricsSnapshot doesn't store all MemStats fields
//     (e.g. MSpanInuse, MCacheInuse, BuckHashSys) — we need the full
//     runtime.MemStats struct.
//
// Every field is mapped directly from runtime.MemStats with the correct
// semantics:
//
//	HeapAlloc    → HeapStats.Alloc      (live heap bytes, DROPS after GC)
//	TotalAlloc   → HeapStats.TotalAlloc (cumulative, only grows)
//	HeapSys      → HeapStats.Sys        (heap bytes from OS)
//	HeapIdle     → HeapStats.Idle       (idle heap bytes)
//	HeapInuse    → HeapStats.Inuse      (in-use heap bytes)
//	HeapReleased → HeapStats.Released   (bytes returned to OS)
//	HeapObjects  → HeapStats.Objects    (live heap object count)
//	Mallocs      → HeapStats.Mallocs    (cumulative count, only grows)
//	Frees        → HeapStats.Frees      (cumulative count, only grows)
//
//	StackInuse → StackStats.InUse
//	StackSys   → StackStats.Sys
//
//	NumGC        → GCStats.NumGC
//	LastGC       → GCStats.LastGC
//	NextGC       → GCStats.NextGC
//	PauseTotalNs → GCStats.PauseTotalNS (cumulative, only grows)
//	PauseNs[(NumGC-1)%256] → GCStats.PauseNS (most recent pause)
//	GCCPUFraction → GCStats.CPUFraction
//
//	Sys (MemStats.Sys) → MemoryStats.Sys (total from OS)
//	HeapAlloc           → MemoryStats.HeapInUse (live heap)
//
// NEVER confuse:
//   - TotalAlloc with HeapAlloc (TotalAlloc is cumulative, HeapAlloc is current)
//   - HeapSys with HeapAlloc (HeapSys is from OS, HeapAlloc is live objects)
//   - PauseTotalNs with PauseNs (PauseTotalNs is cumulative, PauseNs is latest)
func buildPerfMetrics(c *Collector) PerfMetrics {
	// Fresh read — never reuse.
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	// Most recent GC pause from the circular buffer.
	var lastPauseNs uint64
	if ms.NumGC > 0 {
		lastPauseNs = ms.PauseNs[(ms.NumGC-1+256)%256]
	}

	// CPU times for the CPU stats section.
	userTime, sysTime := cpuTimes()

	return PerfMetrics{
		Time:       time.Now(),
		Goroutines: runtime.NumGoroutine(),

		Heap: HeapStats{
			Alloc:      ms.HeapAlloc,  // live heap — DROPS after GC
			TotalAlloc: ms.TotalAlloc, // cumulative — only grows
			Sys:        ms.HeapSys,    // heap bytes from OS
			Idle:       ms.HeapIdle,
			Inuse:      ms.HeapInuse,
			Released:   ms.HeapReleased,
			Objects:    ms.HeapObjects,
			Lookups:    ms.Lookups,
			Mallocs:    ms.Mallocs, // cumulative
			Frees:      ms.Frees,   // cumulative
		},

		Stack: StackStats{
			InUse: ms.StackInuse,
			Sys:   ms.StackSys,
		},

		OffHeap: OffHeapStats{
			MSpanInuse:  ms.MSpanInuse,
			MSpanSys:    ms.MSpanSys,
			MCacheInuse: ms.MCacheInuse,
			MCacheSys:   ms.MCacheSys,
			BuckHashSys: ms.BuckHashSys,
			OtherSys:    ms.OtherSys,
		},

		GC: GCStats{
			NumGC:        ms.NumGC,
			LastGC:       time.Unix(0, int64(ms.LastGC)),
			NextGC:       ms.NextGC,
			PauseTotalNS: ms.PauseTotalNs, // cumulative
			PauseNS:      lastPauseNs,     // most recent pause
			CPUFraction:  ms.GCCPUFraction,
			Enabled:      debugGCPercent() >= 0,
		},

		Allocs: AllocStats{
			TotalAlloc: ms.TotalAlloc, // cumulative bytes allocated
			Mallocs:    ms.Mallocs,    // cumulative count
			Frees:      ms.Frees,      // cumulative count
			BytesPerOp: ms.TotalAlloc / (ms.Mallocs + 1),
		},

		Memory: MemoryStats{
			Sys:          ms.Sys,          // total from OS (MemStats.Sys)
			HeapInUse:    ms.HeapAlloc,    // live heap bytes
			HeapIdle:     ms.HeapIdle,     // idle heap bytes
			HeapReleased: ms.HeapReleased, // bytes returned to OS
			StackInUse:   ms.StackInuse,
			Other:        ms.Sys - ms.HeapAlloc - ms.StackInuse,
			UsagePct:     float64(ms.HeapAlloc) / float64(ms.Sys+1) * 100.0,
		},

		CPU: CPUStats{
			NumCPU:       runtime.NumCPU(),
			GOMAXPROCS:   runtime.GOMAXPROCS(0),
			CGOCalls:     runtime.NumCgoCall(),
			UsagePct:     c.Metrics().CPUUsage, // from sampler (computed delta)
			UserTimeNS:   userTime.Nanoseconds(),
			SystemTimeNS: sysTime.Nanoseconds(),
		},

		Network: NetworkStats{
			Connections:   0,
			WebSocketOpen: 0,
		},

		RuntimeTuning: RuntimeTuning{
			GOGC:       debugGCPercent(),
			GOMEMLIMIT: debugMemoryLimit(),
		},
	}
}
