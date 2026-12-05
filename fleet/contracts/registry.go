package contracts

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2/client"
	"github.com/nelthaarion/breeze/v2/scalar"
)

const maxOpenAPIDocument = 8 << 20

const (
	// maxSchemaDocs and maxSchemaBytes bound what the registry keeps. A document is
	// capped at 8 MiB on the wire, but decoded into Go structures it is several times
	// that, and one is held per service: without a bound, a heartbeat flood of invented
	// service names, each pointing at a large document, is a memory bill with no ceiling.
	// When either limit is passed the least recently fetched documents are dropped.
	maxSchemaDocs  = 512
	maxSchemaBytes = 256 << 20

	// minRefreshInterval is the least time between two fetch attempts for one service,
	// whatever happened the first time. A service whose reported hash changes on every
	// heartbeat (one derived from a timestamp, say) would otherwise be fetched, and its
	// document decoded, every five seconds for as long as it ran.
	minRefreshInterval = 10 * time.Second

	// refreshBackoffBase and maxRefreshBackoff govern retries after a failed fetch of the
	// same hash. Failed fetches used to be retried on every heartbeat from every
	// instance, and each failure was logged.
	refreshBackoffBase = 30 * time.Second
	maxRefreshBackoff  = 10 * time.Minute

	maxRefreshRecords = 2048
)

type schemaEntry struct {
	hash string
	doc  scalar.OpenAPI

	// size is the length of the fetched document, the unit maxSchemaBytes is counted in.
	size int
	// fetched orders the entries for eviction.
	fetched time.Time
}

// refreshAttempt remembers the last try for one service.
type refreshAttempt struct {
	at    time.Time
	hash  string
	fails int
}

// SchemaRegistry caches each service's generated OpenAPI document by heartbeat
// hash. Fetch is explicit and context-bounded; callers run it off ingestion.
type SchemaRegistry struct {
	mu     sync.RWMutex
	docs   map[string]schemaEntry
	tries  map[string]*refreshAttempt
	bytes  int
	client *client.Client
	guard  func(url string) error

	// now is the clock, replaceable so tests need not sleep through backoffs.
	now func() time.Time
}

// SetURLGuard installs a check run on every URL before it is fetched. The URL
// arrives in a heartbeat, which is untrusted input.
func (r *SchemaRegistry) SetURLGuard(g func(url string) error) {
	r.mu.Lock()
	r.guard = g
	r.mu.Unlock()
}

func NewSchemaRegistry(c *client.Client) *SchemaRegistry {
	if c == nil {
		// Cap the body at the document limit instead of the client's 32 MiB
		// default, so an oversized "schema" is refused while being read rather
		// than after it is all in memory.
		c = client.New(client.Config{MaxResponseBytes: maxOpenAPIDocument + 1})
	}
	return &SchemaRegistry{docs: make(map[string]schemaEntry), tries: make(map[string]*refreshAttempt), client: c, now: time.Now}
}

// Refresh fetches the service's OpenAPI document when its reported hash is new.
//
// It reports whether a new document was stored. An attempt skipped because the service
// was fetched too recently, or failed too recently for the same hash, returns (false,
// nil): the caller has nothing to act on and nothing to log, and the next heartbeat
// asks again once the wait is over.
func (r *SchemaRegistry) Refresh(ctx context.Context, service, hash, url string) (bool, error) {
	if service == "" || hash == "" || url == "" {
		return false, nil
	}
	r.mu.RLock()
	old, ok := r.docs[service]
	r.mu.RUnlock()
	if ok && old.hash == hash {
		return false, nil
	}
	attempt, allowed := r.beginAttempt(service, hash)
	if !allowed {
		return false, nil
	}

	r.mu.RLock()
	guard := r.guard
	r.mu.RUnlock()
	if guard != nil {
		if err := guard(url); err != nil {
			r.endAttempt(attempt, false)
			return false, fmt.Errorf("openapi url refused: %w", err)
		}
	}
	req := client.NewRequest("GET", url, nil).WithContext(ctx)
	resp, err := r.client.Do(req)
	if err != nil {
		r.endAttempt(attempt, false)
		return false, err
	}
	if resp == nil {
		r.endAttempt(attempt, false)
		return false, errors.New("openapi fetch returned no response")
	}
	if resp.Status < 200 || resp.Status >= 300 {
		r.endAttempt(attempt, false)
		return false, errors.New("openapi fetch returned status " + fmt.Sprint(resp.Status))
	}
	body := resp.Body
	if len(body) > maxOpenAPIDocument {
		r.endAttempt(attempt, false)
		return false, errors.New("openapi document exceeds 8 MiB")
	}
	var doc scalar.OpenAPI
	if err := json.Unmarshal(body, &doc); err != nil {
		r.endAttempt(attempt, false)
		return false, err
	}

	now := r.now()
	r.mu.Lock()
	if prev, ok := r.docs[service]; ok {
		r.bytes -= prev.size
	}
	r.docs[service] = schemaEntry{hash: hash, doc: doc, size: len(body), fetched: now}
	r.bytes += len(body)
	r.evictLocked(service)
	r.mu.Unlock()
	r.endAttempt(attempt, true)
	return true, nil
}

// beginAttempt decides whether a fetch for this service may start now, and records
// that one has.
func (r *SchemaRegistry) beginAttempt(service, hash string) (*refreshAttempt, bool) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()

	a := r.tries[service]
	if a != nil {
		wait := minRefreshInterval
		// A new hash resets the failure count: the service has changed, so what failed
		// before says nothing about this document. Only the minimum interval applies.
		if a.hash == hash && a.fails > 0 {
			wait = refreshBackoff(a.fails)
		}
		if now.Sub(a.at) < wait {
			return nil, false
		}
	} else {
		if len(r.tries) >= maxRefreshRecords {
			r.pruneTriesLocked(now)
		}
		a = &refreshAttempt{}
		r.tries[service] = a
	}
	if a.hash != hash {
		a.fails = 0
	}
	a.at, a.hash = now, hash
	return a, true
}

func (r *SchemaRegistry) endAttempt(a *refreshAttempt, ok bool) {
	r.mu.Lock()
	if ok {
		a.fails = 0
	} else {
		a.fails++
	}
	r.mu.Unlock()
}

// refreshBackoff is 30s after the first failure, doubling to ten minutes.
func refreshBackoff(fails int) time.Duration {
	d := refreshBackoffBase
	for i := 1; i < fails && d < maxRefreshBackoff; i++ {
		d *= 2
	}
	if d > maxRefreshBackoff {
		d = maxRefreshBackoff
	}
	return d
}

// pruneTriesLocked forgets attempt records old enough to no longer throttle anything,
// and everything if that is not enough.
func (r *SchemaRegistry) pruneTriesLocked(now time.Time) {
	for k, a := range r.tries {
		if now.Sub(a.at) > maxRefreshBackoff {
			delete(r.tries, k)
		}
	}
	if len(r.tries) >= maxRefreshRecords {
		r.tries = make(map[string]*refreshAttempt)
	}
}

// evictLocked drops the least recently fetched documents until the registry is within
// its limits, never the one just stored.
func (r *SchemaRegistry) evictLocked(keep string) {
	for len(r.docs) > maxSchemaDocs || r.bytes > maxSchemaBytes {
		var (
			victim string
			oldest time.Time
			found  bool
		)
		for name, e := range r.docs {
			if name == keep {
				continue
			}
			if !found || e.fetched.Before(oldest) {
				victim, oldest, found = name, e.fetched, true
			}
		}
		if !found {
			return
		}
		r.bytes -= r.docs[victim].size
		delete(r.docs, victim)
	}
}

func (r *SchemaRegistry) Operation(service, route, method string) (scalar.Operation, bool) {
	r.mu.RLock()
	entry, ok := r.docs[service]
	r.mu.RUnlock()
	if !ok {
		return scalar.Operation{}, false
	}
	route = normalizeRoute(route)
	item, ok := entry.doc.Paths[route]
	if !ok {
		return scalar.Operation{}, false
	}
	op, ok := item[strings.ToLower(method)]
	return op, ok
}

func normalizeRoute(route string) string {
	parts := strings.Split(route, "/")
	for i, p := range parts {
		if strings.HasPrefix(p, ":") && len(p) > 1 {
			parts[i] = "{" + p[1:] + "}"
		}
	}
	return strings.Join(parts, "/")
}
