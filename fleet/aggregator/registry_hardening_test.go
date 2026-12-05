package aggregator

import (
	"fmt"
	"testing"
	"time"

	"github.com/nelthaarion/breeze/v2/fleet"
)

func TestRegistryRefusesLiveServicesBeyondItsCap(t *testing.T) {
	r := NewServiceRegistry(Config{})
	now := time.Now()
	for i := 0; i < maxRegistryServices+500; i++ {
		r.Observe(fleet.Heartbeat{Service: fmt.Sprintf("svc-%d", i), InstanceID: "a"}, now)
	}
	if got := r.Count(); got != maxRegistryServices {
		t.Errorf("%d services, want the cap of %d", got, maxRegistryServices)
	}
	if r.Rejected() != 500 {
		t.Errorf("rejected = %d, want 500", r.Rejected())
	}
	// A known service keeps reporting.
	r.Observe(fleet.Heartbeat{Service: "svc-0", InstanceID: "a", Version: "2"}, now.Add(time.Second))
	if info, ok := r.Service("svc-0", now.Add(time.Second)); !ok || len(info.Versions) != 1 || info.Versions[0] != "2" {
		t.Errorf("a registered service could no longer update: %+v", info)
	}
}

// Stale services make room; live ones are never displaced by a flood of new names.
func TestRegistryMakesRoomOnlyByForgettingServicesThatWentSilent(t *testing.T) {
	r := NewServiceRegistry(Config{ServiceTTL: 15 * time.Second})
	t0 := time.Now()
	for i := 0; i < maxRegistryServices; i++ {
		r.Observe(fleet.Heartbeat{Service: fmt.Sprintf("old-%d", i), InstanceID: "a"}, t0.Add(time.Duration(i)*time.Millisecond))
	}
	// Everything is live: a newcomer is refused.
	r.Observe(fleet.Heartbeat{Service: "newcomer", InstanceID: "a"}, t0.Add(time.Second))
	if _, ok := r.Service("newcomer", t0.Add(time.Second)); ok {
		t.Fatal("a live service was displaced by a new name")
	}
	// A minute later they are all silent: the newcomer evicts the longest-silent one.
	later := t0.Add(time.Minute)
	r.Observe(fleet.Heartbeat{Service: "newcomer", InstanceID: "a"}, later)
	if _, ok := r.Service("newcomer", later); !ok {
		t.Fatal("no room was made although every service had gone silent")
	}
	if got := r.Count(); got != maxRegistryServices {
		t.Errorf("%d services after eviction, want %d", got, maxRegistryServices)
	}
	forgotten := r.Forgotten(later)
	if len(forgotten) != 1 || forgotten[0].Name != "old-0" {
		t.Errorf("forgotten = %+v, want the longest-silent service (old-0)", forgotten)
	}
}

func TestRegistryBoundsInstancesPerService(t *testing.T) {
	r := NewServiceRegistry(Config{})
	now := time.Now()
	for i := 0; i < maxInstancesPerService+300; i++ {
		r.Observe(fleet.Heartbeat{Service: "orders", InstanceID: fmt.Sprintf("pod-%d", i)}, now)
	}
	info, ok := r.Service("orders", now)
	if !ok || info.Instances != maxInstancesPerService {
		t.Errorf("instances = %d, want %d", info.Instances, maxInstancesPerService)
	}
	if r.Rejected() != 300 {
		t.Errorf("rejected = %d, want 300", r.Rejected())
	}
	// Silent replicas make room for new ones, so a long-running deployment that
	// replaces its pods never fills the registry with the dead.
	later := now.Add(time.Minute)
	r.Observe(fleet.Heartbeat{Service: "orders", InstanceID: "pod-new"}, later)
	if info, _ := r.Service("orders", later); info.Instances != 1 {
		t.Errorf("live instances = %d, want just the new pod", info.Instances)
	}
}
