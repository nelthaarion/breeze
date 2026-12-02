package mcp

import "testing"

// TestIsLoopbackHost: it was exactly three spellings, so an endpoint bound to 127.0.0.2 or
// [::1] was reported as "reachable from the network" — a warning that is wrong the day it is
// shown teaches a reader to ignore it on the day it is right.
func TestIsLoopbackHost(t *testing.T) {
	tests := map[string]bool{
		"127.0.0.1": true, "127.0.0.2": true, "127.255.255.254": true, "::1": true, "[::1]": true,
		"localhost": true, "LOCALHOST": true, " 127.0.0.1 ": true,
		"": false, "0.0.0.0": false, "::": false, "10.0.0.5": false, "192.168.1.10": false,
		"example.com": false, "127.0.0.1.example.com": false, "::ffff:10.0.0.5": false,
	}
	for host, want := range tests {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}
