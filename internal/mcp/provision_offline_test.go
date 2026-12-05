package mcp

// provision_offline_test.go — the offline build shape, run as written, offline.
//
// The offline Dockerfile claims that nothing in it consults the module proxy. That is
// the property the whole shape exists for, and this is where it is falsifiable: a
// real project generated through the real provisioning path — real source copy, real
// `go mod vendor` on the host — and then the Dockerfile's own build steps run against
// the produced context with GOPROXY=off, so any resolution that tried the network
// would fail loudly instead of succeeding quietly through it.
//
// Docker is not involved. What this proves is that the daemon adds nothing but
// downloads: the base images. What it cannot prove — that the image starts, answers
// on both ports, refuses the tokenless handshake — is the live tests' subject, and
// they need a daemon.
//
// It skips under -short for the same reason the live tests do: it compiles the whole
// framework three times, which is minutes, and a `go test ./...` that takes minutes
// stops being run.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestProvisionedBuildContextBuildsOffline — the offline shape, executed as written.
func TestProvisionedBuildContextBuildsOffline(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping: this compiles the framework three times, which takes minutes (-short)")
	}
	goBinary, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("skipping: %v", err)
	}

	// A real generated project, through the real provisioning path: the source copy and
	// the host-side vendoring this test is about both happen inside it.
	orch := newOrchestrator("v0.0.0-offline-test")
	cfg, err := (configInput{Config: map[string]any{"module": "example.com/offline-e2e"}}).resolve()
	if err != nil {
		t.Fatal(err)
	}
	projectDir, remove, notes, err := orch.generateProject("offline-e2e", "api", cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(remove)

	// This test is about the offline shape; a machine that could not vendor has no
	// offline build to check, and the fallback it produced instead is pinned in
	// tools_provision_test.go.
	dockerfileBytes, err := os.ReadFile(filepath.Join(projectDir, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(dockerfileBytes)
	if strings.Contains(dockerfile, "RUN go mod tidy") {
		t.Skipf("skipping: this machine could not vendor the build's dependencies, so the "+
			"offline shape was not generated. notes: %v", notes)
	}
	if !strings.Contains(dockerfile, "-mod=vendor") {
		t.Fatalf("the Dockerfile neither tidies nor vendors, which is no known shape:\n%s", dockerfile)
	}

	// The vendor trees the offline shape rests on: both modules, not only the
	// project's, because breeze-mcp and the Fleet Aggregator are built inside
	// breeze-src.
	for _, modulesTxt := range []string{
		filepath.Join(projectDir, "vendor", "modules.txt"),
		filepath.Join(projectDir, vendoredBreezeDir, "vendor", "modules.txt"),
	} {
		if _, err := os.Stat(modulesTxt); err != nil {
			t.Errorf("no vendor tree where the offline Dockerfile needs one (%s), so its "+
				"-mod=vendor builds rest on nothing: %v", modulesTxt, err)
		}
	}

	// The build stage's steps, replayed in order against the context as produced. The
	// runtime stage (after the second FROM) is copies and chmod, not builds, so the
	// replay stops there. WORKDIR /src and /src/breeze-src are the image's spellings of
	// the project directory and the copied-in module; apk and chmod are skipped — they
	// download, they do not resolve modules.
	workdirs := map[string]string{
		"/src":                      projectDir,
		"/src/" + vendoredBreezeDir: filepath.Join(projectDir, vendoredBreezeDir),
	}

	outDir := t.TempDir()
	stage := 0
	current := ""
	ran := 0
	for _, line := range strings.Split(dockerfile, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "FROM "):
			stage++

		case stage == 1 && strings.HasPrefix(line, "WORKDIR "):
			dir := strings.TrimSpace(strings.TrimPrefix(line, "WORKDIR "))
			mapped, ok := workdirs[dir]
			if !ok {
				t.Fatalf("the offline Dockerfile WORKDIRs into %q, which this replay does not know", dir)
			}
			current = mapped

		case stage == 1 && strings.HasPrefix(line, "RUN "):
			command := strings.TrimPrefix(line, "RUN ")
			if !strings.Contains(command, "go build") {
				continue
			}
			if current == "" {
				t.Fatalf("a build step ran before any WORKDIR: %q", command)
			}
			runOfflineBuildStep(t, goBinary, current, outDir, command)
			ran++
		}
	}
	if ran != 3 {
		t.Fatalf("the replay ran %d build steps, want the three binaries", ran)
	}
}

// runOfflineBuildStep runs one RUN step of the offline Dockerfile against the produced
// context, with the network the step must not need switched off: GOPROXY=off makes
// any module resolution that tried the proxy a hard error rather than a silent
// success through it, and GOTOOLCHAIN=local is what the golang base images set.
func runOfflineBuildStep(t *testing.T, goBinary, dir, outDir, command string) {
	t.Helper()

	// The step is split the way the shell that would run it splits it: a
	// double-quoted segment is one field, quotes removed.
	fields := splitQuotedStep(command)
	if len(fields) < 3 || fields[0] != "CGO_ENABLED=0" {
		t.Fatalf("the build step is not in the shape this replay knows: %q", command)
	}

	// The image's /out/ is a host temp directory here, so the replay works the same on
	// a host that has no /out.
	argv := make([]string, 0, len(fields)-1)
	for _, field := range fields[1:] {
		if strings.HasPrefix(field, "/out/") {
			field = filepath.Join(outDir, strings.TrimPrefix(field, "/out/"))
		}
		argv = append(argv, field)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	cmd := exec.CommandContext(ctx, goBinary, argv[1:]...)
	cmd.Dir = dir
	// prepareChild scrubs the environment the way it is scrubbed for every child this
	// server runs, kills the whole process group on timeout, and captures what the
	// step printed.
	captured := prepareChild(cmd,
		"CGO_ENABLED=0",
		"GO111MODULE=on",
		"GOFLAGS=",
		"GOPROXY=off",
		"GOTOOLCHAIN=local",
		"GOWORK=off",
	)

	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("the offline build step timed out:\n$ %s", command)
	}
	if err != nil {
		t.Fatalf("the offline build step failed, so the vendored graph is not complete as it lies:\n$ %s\n%s",
			command, captured.String())
	}
}

// splitQuotedStep splits a RUN step the way the shell that runs it does: a
// double-quoted segment is one field, with the quotes themselves removed.
func splitQuotedStep(line string) []string {
	var fields []string
	var current strings.Builder
	quoted := false
	for _, r := range line {
		switch {
		case r == '"':
			quoted = !quoted
		case r == ' ' && !quoted:
			if current.Len() > 0 {
				fields = append(fields, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(r)
		}
	}
	if current.Len() > 0 {
		fields = append(fields, current.String())
	}
	return fields
}
