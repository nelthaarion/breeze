package aggregator

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/nelthaarion/go-json-plus"

	"github.com/nelthaarion/breeze/v2/dashboard"
	"github.com/nelthaarion/breeze/v2/fleet"
)

func TestCloudMetadataAddressesAreRefused(t *testing.T) {
	for _, raw := range []string{
		"http://169.254.169.254/latest/meta-data",
		"http://[fd00:ec2::254]/latest/meta-data", // AWS, over IPv6
		"http://[fd00:ec2::23]/",
		"http://168.63.129.16/machine?comp=goalstate", // Azure WireServer
		"http://100.100.100.200/latest/meta-data",     // Alibaba
	} {
		if err := checkFetchURL(raw, nil); err == nil {
			t.Errorf("%s was allowed", raw)
		}
	}
	// Ordinary private addresses are where services live, and stay allowed.
	for _, raw := range []string{"http://10.1.2.3/dashboard", "http://[fd00::1]/dashboard", "http://192.168.1.5:8080/", "http://100.64.0.7/"} {
		if err := checkFetchURL(raw, nil); err != nil {
			t.Errorf("%s was refused: %v", raw, err)
		}
	}
}

func stubDNS(t *testing.T, answer map[string][]net.IP) (lookups func() []string) {
	t.Helper()
	orig := lookupIPs
	t.Cleanup(func() { lookupIPs = orig })
	var mu sync.Mutex
	var seen []string
	lookupIPs = func(_ context.Context, host string) ([]net.IP, error) {
		mu.Lock()
		seen = append(seen, host)
		mu.Unlock()
		return answer[host], nil
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func TestFetchVerdictsAreRememberedBriefly(t *testing.T) {
	lookups := stubDNS(t, map[string][]net.IP{"orders.svc": {net.ParseIP("10.0.0.5")}})
	a := &Aggregator{cfg: Config{}, verdicts: newVerdictCache()}

	for i := 0; i < 5; i++ {
		if err := a.checkFetch("http://orders.svc/dashboard"); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(lookups()); n != 1 {
		t.Errorf("%d DNS lookups for five checks of one address, want 1", n)
	}

	// A refusal is remembered too: it is the answer most worth not recomputing.
	stubDNS(t, map[string][]net.IP{"evil.svc": {net.ParseIP("169.254.169.254")}})
	for i := 0; i < 3; i++ {
		if err := a.checkFetch("http://evil.svc/dashboard"); err == nil {
			t.Fatal("a host resolving to the metadata address was allowed")
		}
	}

	// And it expires: a host re-pointed somewhere forbidden is caught again.
	lookups2 := stubDNS(t, map[string][]net.IP{"orders.svc": {net.ParseIP("169.254.169.254")}})
	a.verdicts.mu.Lock()
	for k, v := range a.verdicts.m {
		v.at = time.Now().Add(-2 * verdictTTL)
		a.verdicts.m[k] = v
	}
	a.verdicts.mu.Unlock()
	if err := a.checkFetch("http://orders.svc/dashboard"); err == nil {
		t.Error("a stale verdict outlived its lifetime: the re-pointed host was still allowed")
	}
	if len(lookups2()) != 1 {
		t.Errorf("expected a fresh lookup after expiry, got %v", lookups2())
	}
}

func TestVerdictCacheIsBounded(t *testing.T) {
	c := newVerdictCache()
	for i := 0; i < maxVerdicts*2; i++ {
		_ = c.check("http://h/"+string(rune('a'+i%26))+time.Duration(i).String(), nil, func(string, []string) error { return nil })
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) > maxVerdicts {
		t.Errorf("%d cached verdicts, limit %d", len(c.m), maxVerdicts)
	}
}

// A trace crossing a handful of services must not make the aggregator resolve, or
// summarise, every service in the fleet.
func TestLogEndpointsOnlyConsidersServicesInTheTrace(t *testing.T) {
	lookups := stubDNS(t, map[string][]net.IP{
		"a.svc": {net.ParseIP("10.0.0.1")}, "b.svc": {net.ParseIP("10.0.0.2")}, "c.svc": {net.ParseIP("10.0.0.3")},
	})
	cfg := DefaultConfig()
	cfg.IngestToken = "t"
	a := &Aggregator{cfg: cfg, registry: NewServiceRegistry(cfg), verdicts: newVerdictCache()}
	now := time.Now()
	for _, s := range []string{"a", "b", "c"} {
		a.registry.Observe(fleet.Heartbeat{Service: s, InstanceID: "1", DashboardURL: "http://" + s + ".svc/dashboard"}, now)
	}

	got := a.logEndpoints([]string{"a", "c"})
	if len(got) != 2 || got["a"] != "http://a.svc/dashboard" || got["c"] != "http://c.svc/dashboard" {
		t.Fatalf("endpoints = %v", got)
	}
	for _, host := range lookups() {
		if host == "b.svc" {
			t.Error("a service outside the trace was resolved")
		}
	}
}

// The five tabs of one service are independent reads. Fetched one after another a
// service that took 120 ms per request cost 600 ms; together it costs about one request.
func TestLogTabsOfOneServiceAreFetchedTogether(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		_ = json.NewEncoder(w).Encode([]dashboard.LogEntry{})
	}))
	defer srv.Close()
	f := newLogFanout("tok")
	start := time.Now()
	got := f.Collect(context.Background(), Trace{TraceID: "abc", Services: []string{"slow"}}, map[string]string{"slow": srv.URL + "/dashboard"})
	elapsed := time.Since(start)
	if len(got.Sources) != 1 || !got.Sources[0].Available {
		t.Fatalf("sources = %+v", got.Sources)
	}
	if elapsed > 450*time.Millisecond {
		t.Errorf("fetching five tabs took %v, want about one request's latency (120ms), not five", elapsed)
	}
}
