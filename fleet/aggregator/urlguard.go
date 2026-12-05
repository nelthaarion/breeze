package aggregator

import (
	"context"
	"errors"
	"net"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The aggregator dereferences URLs that arrive inside heartbeats: openapi_url is
// fetched to build the contract registry, and the log fan-out derives a service's
// dashboard address from it and sends the ServiceToken there. A heartbeat is
// unauthenticated unless IngestToken is configured, so without a guard anyone who
// can reach the ingest port can aim the aggregator at an address of their choice
// (server-side request forgery) and, for the fan-out, receive the token.
//
// Private and loopback targets are deliberately still allowed: services living
// on RFC 1918 addresses is the normal deployment. What is refused is the set of
// addresses that are never a service — link-local (which covers the cloud
// metadata endpoint 169.254.169.254), unspecified and multicast — plus
// non-http(s) schemes and embedded credentials. FetchAllowedHosts narrows
// further when the operator knows the fleet.

var numericHost = regexp.MustCompile(`^(0[xX][0-9a-fA-F]+|[0-9]+)(\.(0[xX][0-9a-fA-F]+|[0-9]+))*$`)

var blockedHostnames = map[string]struct{}{
	"metadata.google.internal": {},
	"metadata":                 {},
	"instance-data":            {},
}

// lookupIPs is replaced in tests.
var lookupIPs = func(ctx context.Context, host string) ([]net.IP, error) {
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		out = append(out, a.IP)
	}
	return out, nil
}

// metadataIPs are cloud metadata endpoints that are not link-local, so the range
// checks above do not catch them. Each is a single address: the ranges around them
// are ordinary (CGNAT is used by Tailscale and some clusters, fd00::/8 is the unique
// local range services legitimately live in) and cannot be blocked wholesale.
var metadataIPs = []net.IP{
	net.IPv4(100, 100, 100, 200), // Alibaba Cloud
	net.IPv4(168, 63, 129, 16),   // Azure's WireServer, which hands out VM secrets
	net.ParseIP("fd00:ec2::254"), // AWS instance metadata over IPv6
	net.ParseIP("fd00:ec2::23"),  // AWS Route 53 resolver endpoint over IPv6
}

func forbiddenIP(ip net.IP) bool {
	if ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return true
	}
	for _, m := range metadataIPs {
		if ip.Equal(m) {
			return true
		}
	}
	return false
}

// verdictTTL is how long a URL's verdict is reused. The check resolves the host, and
// the log fan-out used to run it for every service of every trace-log request, one
// after another, each with a one-second resolution timeout — a trace crossing ten
// services spent up to ten seconds in DNS before fetching a single log line.
//
// Short enough that a host re-pointed at a forbidden address is caught again within
// the minute, which is also the most the check's own TOCTOU gap could be exploited for.
const verdictTTL = 30 * time.Second

// maxVerdicts bounds the cache; URLs come from heartbeats, so it must not grow with them.
const maxVerdicts = 4096

type verdict struct {
	err error
	at  time.Time
}

type verdictCache struct {
	mu sync.Mutex
	m  map[string]verdict
}

func newVerdictCache() *verdictCache { return &verdictCache{m: make(map[string]verdict)} }

// check returns the cached verdict for raw, or runs fn and remembers its result.
func (c *verdictCache) check(raw string, allowedHosts []string, fn func(string, []string) error) error {
	key := raw
	if len(allowedHosts) > 0 {
		key += "\x00" + strings.Join(allowedHosts, ",")
	}
	now := time.Now()
	c.mu.Lock()
	if v, ok := c.m[key]; ok && now.Sub(v.at) < verdictTTL {
		c.mu.Unlock()
		return v.err
	}
	c.mu.Unlock()

	err := fn(raw, allowedHosts)

	c.mu.Lock()
	if len(c.m) >= maxVerdicts {
		for k, v := range c.m {
			if now.Sub(v.at) >= verdictTTL {
				delete(c.m, k)
			}
		}
		if len(c.m) >= maxVerdicts {
			c.m = make(map[string]verdict)
		}
	}
	c.m[key] = verdict{err: err, at: now}
	c.mu.Unlock()
	return err
}

// checkFetch is checkFetchURL with a short-lived memory of the answer, for the paths
// that ask about the same few addresses over and over.
func (a *Aggregator) checkFetch(raw string) error {
	if a.verdicts == nil {
		return checkFetchURL(raw, a.cfg.FetchAllowedHosts)
	}
	return a.verdicts.check(raw, a.cfg.FetchAllowedHosts, checkFetchURL)
}

// checkFetchURL reports why the aggregator must not fetch raw, or nil.
func checkFetchURL(raw string, allowedHosts []string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("unparseable url")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("url scheme must be http or https")
	}
	if u.User != nil {
		return errors.New("url must not embed credentials")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return errors.New("url has no host")
	}
	if len(allowedHosts) > 0 {
		ok := false
		for _, h := range allowedHosts {
			h = strings.ToLower(strings.TrimSpace(h))
			if h == host || h == strings.ToLower(u.Host) {
				ok = true
				break
			}
		}
		if !ok {
			return errors.New("host is not in the aggregator's allowed hosts")
		}
	}
	if _, bad := blockedHostnames[host]; bad {
		return errors.New("host is a cloud metadata name")
	}
	if ip := net.ParseIP(host); ip != nil {
		if forbiddenIP(ip) {
			return errors.New("address is link-local, unspecified or multicast")
		}
		return nil
	}
	// "2852039166" and "0xA9FEA9FE" are not IPs to net.ParseIP but are to a C
	// resolver, and both mean 169.254.169.254.
	if numericHost.MatchString(host) {
		return errors.New("numeric host forms are not accepted")
	}
	// Resolve and check what the name points at. This narrows DNS tricks but is
	// not airtight (the name can change between this check and the dial); it is
	// the reason the allowlist exists.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ips, err := lookupIPs(ctx, host)
	if err != nil {
		return nil // unresolvable: the fetch itself will fail
	}
	for _, ip := range ips {
		if forbiddenIP(ip) {
			return errors.New("host resolves to a link-local, unspecified or multicast address")
		}
	}
	return nil
}
