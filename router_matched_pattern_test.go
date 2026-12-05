package breeze

import "testing"

// MatchedPattern must name the route dispatch picks, including when several
// routes could match: the lowest registration index wins, exactly as Find does.
func TestRouterMatchedPattern(t *testing.T) {
	r := NewRouter()
	h := func(*Context) error { return nil }
	r.Handle(GET, "/health", h)
	r.Handle(GET, "/users/:id", h)
	r.Handle(GET, "/users/me", h) // shadowed by the earlier :id route, as in dispatch
	r.Handle(POST, "/orders/:id/items/:item", h)
	r.Handle(GET, "/files/*path", h)
	r.Handle(GET, "/", h)

	cases := []struct {
		method Method
		path   string
		want   string
	}{
		{GET, "/health", "/health"},
		{GET, "/health/", "/health"},
		{GET, "/users/42", "/users/:id"},
		{GET, "/users/me", "/users/:id"},
		{POST, "/orders/7/items/9", "/orders/:id/items/:item"},
		{GET, "/files/a/b/c.txt", "/files/*path"},
		{GET, "/", "/"},
		{GET, "/nope", ""},
		{POST, "/health", ""}, // wrong method
		{POST, "/orders/7", ""},
	}
	for _, c := range cases {
		req := &HTTPRequest{Method: c.method, Path: c.path}
		got := r.MatchedPattern(req)
		if got != c.want {
			t.Errorf("%s %s: MatchedPattern = %q, want %q", c.method, c.path, got, c.want)
		}
		// Agreement with dispatch is the whole point.
		if rt, _, _ := r.lookup(req); rt != nil && rt.pattern != got {
			t.Errorf("%s %s: lookup chose %q but MatchedPattern said %q", c.method, c.path, rt.pattern, got)
		}
	}
}

func TestRouterMatchedPatternToleratesNil(t *testing.T) {
	var r *Router
	if got := r.MatchedPattern(&HTTPRequest{Method: GET, Path: "/"}); got != "" {
		t.Errorf("nil router = %q", got)
	}
	if got := NewRouter().MatchedPattern(nil); got != "" {
		t.Errorf("nil request = %q", got)
	}
}

func TestRouterMatchedPatternDoesNotAllocate(t *testing.T) {
	r := NewRouter()
	h := func(*Context) error { return nil }
	r.Handle(GET, "/users/:id/orders/:order", h)
	r.Handle(GET, "/static", h)
	req := &HTTPRequest{Method: GET, Path: "/users/42/orders/7"}
	static := &HTTPRequest{Method: GET, Path: "/static"}
	if n := testing.AllocsPerRun(200, func() { _ = r.MatchedPattern(req); _ = r.MatchedPattern(static) }); n != 0 {
		t.Errorf("MatchedPattern allocates %.1f times per call pair, want 0", n)
	}
}
