package mcp

// live_environment_test.go — telling a machine's limits from a code failure.
//
// The live provisioning tests already skip when Docker itself is missing, for the
// reason stated at the top of tools_provision_live_test.go: a test that cannot run
// where it is must say so, rather than fail as though something in the repository
// were broken. A daemon that is running but cannot reach what its builds need is the
// same situation with a less obvious signature — a filtered connection, a registry
// that refuses or does not resolve, a module proxy that does not answer — and it
// fails at exactly the step that says nothing about the code: the docker build.
//
// The distinction matters because everything else about a failed build *is* a code
// failure. A compile error in the generated project, a bad Dockerfile line, a broken
// entrypoint: those fail the tests, as they must. So this file recognises the specific
// phrases Docker, BuildKit, apk and the Go toolchain write when the network — not the
// code — is what failed, and nothing else.
//
// The full failure text always reaches the skip message, so a misclassification can
// be seen for what it is rather than trusted.

import (
	"strings"
	"testing"
)

// environmentalSignatures are the phrases a failed docker build carries when the
// machine could not reach what the build needed. Each is written by the component
// that failed, not invented here; keeping them verbatim is what keeps the classifier
// honest.
var environmentalSignatures = []string{
	// DNS: the registry, the module proxy, or a configured mirror did not resolve.
	"no such host",
	// musl's two DNS failures, on alpine's apk and wget.
	"temporary failure",
	"bad address",
	// BuildKit's wrapper for a registry request that could not be made at all.
	"failed to do request",
	// Sockets that were reachable in principle but not in fact.
	"i/o timeout",
	"connection refused",
	"connection reset",
	"connection timed out",
	"network is unreachable",
	// A proxy the daemon is configured through and could not connect past.
	"proxyconnect",
	"tls handshake timeout",
	// Docker Hub's pull rate limit. Environmental in the same way: nothing in this
	// repository can fix it, and waiting or authenticating can.
	"toomanyrequests",
	// A clock or a TLS interception gone wrong; never a property of the code built.
	"x509:",
}

// environmentalProvisionFailure reports whether a provisioning failure text says the
// machine could not support the build, rather than that the build is wrong. The
// signature it matched is returned, so a skip can quote what the decision was made
// from.
func environmentalProvisionFailure(text string) (string, bool) {
	lower := strings.ToLower(text)
	for _, signature := range environmentalSignatures {
		if strings.Contains(lower, signature) {
			return signature, true
		}
	}
	return "", false
}

// skipIfEnvironmentalBuildFailure turns a provisioning failure that is the machine's,
// not the code's, into a skip that says so and says what would make the test run for
// real.
//
// It is for the failure text of a provision attempt — the tool result — and nothing
// else: a reachability failure ("connection refused" against a port that should have
// been listening) is a code failure this classifier would misread, and the live tests
// deliberately keep those on the t.Fatalf path.
//
// The full failure text goes into the skip message unchanged. The decision is one
// signature long; the reader must be able to check it against everything Docker said.
func skipIfEnvironmentalBuildFailure(t *testing.T, tool, text string) {
	t.Helper()

	signature, environmental := environmentalProvisionFailure(text)
	if !environmental {
		return
	}

	t.Skipf("%s failed, but not in a way this repository can fix: the build could not "+
		"reach the network (%q). The image build needs its base images from a registry "+
		"and, when the dependencies were not vendored on the orchestrator's machine, "+
		"the module proxy — this machine has neither reachable right now, so nothing "+
		"was built and nothing was asserted. Pre-pull the base images once (docker pull "+
		"%s, docker pull alpine:3.22) or point the daemon at a reachable registry mirror "+
		"(daemon.json; Docker Desktop: Settings → Docker Engine), then re-run; these "+
		"tests will build for real. The build's own message, so this reading can be "+
		"checked against it:\n%s",
		tool, signature, buildImageTag(), text)
}

// TestEnvironmentalProvisionFailureRecognisesNetworkOutages — each fixture is the
// shape of a real failure as the component that failed writes it, and each must be
// read as the machine's limit.
func TestEnvironmentalProvisionFailureRecognisesNetworkOutages(t *testing.T) {
	fixtures := []struct {
		name string
		text string
	}{
		{
			// The daemon could not pull the builder's base image: BuildKit's summary
			// carries the DNS text verbatim.
			"registry DNS",
			"building breeze-provisioned/live-gateway-ab12cd34:latest: docker build failed: " +
				"ERROR: failed to solve: failed to resolve source metadata for " +
				"docker.io/library/golang:1.27.4-alpine: failed to do request: Head " +
				"\"https://registry-1.docker.io/v2/library/golang/manifests/1.27.4-alpine\": " +
				"dial tcp: lookup registry-1.docker.io: no such host",
		},
		{
			// The image built past its FROM step, and the tidy inside it could not
			// reach the module proxy.
			"module proxy",
			"docker build failed: #9 2.431 go: downloading github.com/x/y@v1.2.3: dial tcp: " +
				"lookup proxy.golang.org: no such host\n" +
				"ERROR: failed to solve: process \"/bin/sh -c go mod tidy\" did not complete " +
				"successfully: exit code: 1",
		},
		{
			// A pull the registry answered with a rate limit rather than an image.
			"pull rate limit",
			"docker build failed: ERROR: failed to solve: golang:1.27.4-alpine: " +
				"toomanyrequests: You have reached your pull rate limit.",
		},
		{
			// A proxy the daemon is configured through and cannot connect past.
			"proxy",
			"docker build failed: ERROR: failed to solve: golang:1.27.4-alpine: " +
				"failed to do request: Head \"https://registry-1.docker.io/v2/\": " +
				"proxyconnect tcp: dial tcp: lookup proxy.corp.example: no such host",
		},
		{
			// alpine's package step, whose DNS failure is musl's phrasing.
			"apk DNS",
			"docker build failed: #6 0.812 fetch " +
				"https://dl-cdn.alpinelinux.org/alpine/v3.22/main/x86_64/APKINDEX.tar.gz: " +
				"Temporary failure resolving dl-cdn.alpinelinux.org\n" +
				"ERROR: failed to solve: process \"/bin/sh -c apk add --no-cache " +
				"ca-certificates wget\" did not complete successfully: exit code: 1",
		},
	}

	for _, fixture := range fixtures {
		if _, environmental := environmentalProvisionFailure(fixture.text); !environmental {
			t.Errorf("%s was not read as environmental, but no fix to this repository can make "+
				"the machine reach its network", fixture.name)
		}
	}
}

// TestEnvironmentalProvisionFailureLeavesRealFailuresAlone — everything here is a
// failure this repository can and must fix, and none of it may be skipped away.
func TestEnvironmentalProvisionFailureLeavesRealFailuresAlone(t *testing.T) {
	fixtures := []struct {
		name string
		text string
	}{
		{
			// A compile error in the generated project: the Dockerfile ran, the
			// toolchain ran, and the code is wrong.
			"compile error",
			"docker build failed: #8 1.204 RUN go build .: main.go:7:2: undefined: statusRespons\n" +
				"ERROR: failed to solve: process \"/bin/sh -c go build .\" did not complete " +
				"successfully: exit code: 1",
		},
		{
			// Bad build inputs, not a bad network.
			"missing go.sum entry",
			"docker build failed: go: github.com/x/y@v1.0.0: missing go.sum entry; to add it:\n" +
				"\tgo mod download github.com/x/y",
		},
		{
			// A Dockerfile this code generated wrong.
			"dockerfile parse error",
			"docker build failed: ERROR: failed to solve: Dockerfile parse error line 12: " +
				"unknown instruction: FORM",
		},
		{
			// A crash after a successful build and start — what the live tests exist
			// to catch.
			"unhealthy container",
			"live-users-ab12cd34 never became healthy: unhealthy",
		},
	}

	for _, fixture := range fixtures {
		if _, environmental := environmentalProvisionFailure(fixture.text); environmental {
			t.Errorf("%s was read as environmental, but it is a failure this repository must "+
				"fix: %s", fixture.name, fixture.text)
		}
	}
}
