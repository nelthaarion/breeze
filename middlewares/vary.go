package middleware

import (
	"strings"

	"github.com/nelthaarion/breeze/v2"
)

// addVary adds field to the response's Vary header, keeping what is already there.
//
// Several middlewares make the response depend on a request header — CORS on Origin,
// compression on Accept-Encoding, locale on Accept-Language — and each must say so, or a
// shared cache will serve one client's variant to another. Context.SetHeader replaces a
// header's value, so a middleware that simply set "Vary" would erase the field the
// previous one added. This reads the current value first, adds field only if it is not
// already listed, and writes nothing when nothing changes.
func addVary(ctx *breeze.Context, field string) {
	cur := ctx.GetHeader("Vary")
	switch {
	case cur == "":
		ctx.SetHeader("Vary", field)
	case !varyListed(cur, field):
		ctx.SetHeader("Vary", cur+", "+field)
	}
}

// varyListed reports whether the comma-separated header value list names field, ignoring
// case, or is the catch-all "*". It does not allocate.
func varyListed(list, field string) bool {
	for len(list) > 0 {
		var item string
		if i := strings.IndexByte(list, ','); i >= 0 {
			item, list = list[:i], list[i+1:]
		} else {
			item, list = list, ""
		}
		item = strings.TrimSpace(item)
		if item == "*" || strings.EqualFold(item, field) {
			return true
		}
	}
	return false
}
