package mcp

// docker_test.go — the output-shaping helpers of docker.go.
//
// dockerErrorLine exists because of a failure that was reported as its own banner:
// a build that died pulling the builder image, or resolving a module inside it,
// surfaced as `docker build failed: #0 building with "default" instance using
// docker driver` — a sentence in which the only proper noun is the string
// "docker driver". The tests pin the shape of real BuildKit output, so the fix
// cannot quietly regress into quoting the banner again.

import "testing"

// buildkitFailure is real-shaped BuildKit output for a build whose go mod tidy
// could not reach the proxy: a banner first, step progress, a per-vertex error,
// and the summary last. The line that answers "why did this fail" is the last
// one; the first is the one that answers nothing.
const buildkitFailure = "#0 building with \"default\" instance using docker driver\n" +
	"\n" +
	"#1 [internal] load build definition from Dockerfile\n" +
	"#1 transferring dockerfile: 2.42kB done\n" +
	"#1 DONE 0.0s\n" +
	"#2 [internal] load metadata for docker.io/library/golang:1.27.4-alpine\n" +
	"#2 ERROR: failed to resolve source metadata for docker.io/library/golang:1.27.4-alpine: " +
	"failed to do request: Head \"https://registry-1.docker.io/v2/library/golang/manifests/1.27.4-alpine\": " +
	"dial tcp: lookup registry-1.docker.io: no such host\n" +
	"ERROR: failed to solve: failed to resolve source metadata for " +
	"docker.io/library/golang:1.27.4-alpine\n"

func TestDockerErrorLineReportsTheBuildKitSummary(t *testing.T) {
	want := "ERROR: failed to solve: failed to resolve source metadata for " +
		"docker.io/library/golang:1.27.4-alpine"
	if got := dockerErrorLine(buildkitFailure); got != want {
		t.Errorf("dockerErrorLine picked %q from BuildKit output, want the summary %q", got, want)
	}
}

func TestDockerErrorLineFallsBackToTheFirstLine(t *testing.T) {
	// Errors that never reach BuildKit — the daemon down, an unknown flag —
	// put their whole diagnostic on the first line, and there is no ERROR:
	// anywhere in the output to prefer.
	daemonDown := "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. " +
		"Is the docker daemon running?\n"
	want := "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. " +
		"Is the docker daemon running?"
	if got := dockerErrorLine(daemonDown); got != want {
		t.Errorf("dockerErrorLine picked %q, want the daemon message %q", got, want)
	}
}

func TestDockerFirstLineIsUnchanged(t *testing.T) {
	// The first-line behaviour docker run and docker inspect rely on — the
	// container id, the one-line inspect document — must not have been
	// dragged along by the error-path change.
	if got := dockerFirstLine("\n\ncontainer-id-123\nother output"); got != "container-id-123" {
		t.Errorf("dockerFirstLine returned %q, want the first non-empty line", got)
	}
	if got := dockerErrorLine(""); got != "" {
		t.Errorf("dockerErrorLine returned %q for empty output, want empty", got)
	}
}
