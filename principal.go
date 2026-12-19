package breeze

// principal.go — the authenticated identity of a request.
//
// Authentication middlewares (JWT, API keys, signed requests) all end in the same
// place: "this request was made by X". Before this file that answer went into the
// typed store (Context.Set), which allocates its map on the first write of every
// request. An authenticated API pays that on every call, for a value whose shape the
// framework already knows. A dedicated field costs nothing.
//
// The value is whatever the middleware that authenticated the request stored;
// middleware.PrincipalFrom reads the *middleware.Principal the built-in
// authenticators store. A request that was not authenticated has a nil principal.

// SetPrincipal records the authenticated identity of the request. It replaces any
// value stored before it, so the last authenticator in the chain wins.
//
// The value must not be modified afterwards: authenticators may share one immutable
// principal between requests made with the same credential.
func (ctx *Context) SetPrincipal(p any) {
	ctx.principal = p
}

// Principal returns the identity SetPrincipal recorded, or nil for a request no
// authenticator accepted.
func (ctx *Context) Principal() any {
	if ctx == nil {
		return nil
	}
	return ctx.principal
}
