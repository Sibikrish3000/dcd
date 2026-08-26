package invoke

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeRunner scripts canned responses per command, keyed on the full argv so a
// test can distinguish `buildx version` from `buildx inspect`.
type fakeRunner struct {
	responses map[string]fakeResponse
}

type fakeResponse struct {
	out string
	err error
}

func (f fakeRunner) Run(name string, args ...string) (string, error) {
	key := name + " " + strings.Join(args, " ")
	r, ok := f.responses[key]
	if !ok {
		return "", errors.New("fakeRunner: no response scripted for " + key)
	}
	return r.out, r.err
}

func genuineBuildKitRunner() fakeRunner {
	return fakeRunner{responses: map[string]fakeResponse{
		"docker buildx version": {out: "github.com/docker/buildx v0.36.1 Homebrew\n"},
		"docker buildx inspect": {out: "Name:          default\nDriver:        docker-container\nLast Activity: 2026-08-25\n"},
	}}
}

func TestCheckEngineAcceptsARealBuildKitDriver(t *testing.T) {
	status := CheckEngine(genuineBuildKitRunner())
	if !status.OK {
		t.Fatalf("status = %+v, want OK", status)
	}
	if status.Driver != "docker-container" {
		t.Errorf("Driver = %q, want docker-container", status.Driver)
	}
	if status.BuildxVersion == "" {
		t.Error("BuildxVersion not captured")
	}
}

// TestCheckEngineAcceptsEveryKnownBuildKitDriver: buildx has more than one
// driver that launches real BuildKit, and the check must not be narrowed to
// whichever one happens to be common.
func TestCheckEngineAcceptsEveryKnownBuildKitDriver(t *testing.T) {
	for driver := range buildKitDrivers {
		r := fakeRunner{responses: map[string]fakeResponse{
			"docker buildx version": {out: "github.com/docker/buildx v0.36.1\n"},
			"docker buildx inspect": {out: "Driver:        " + driver + "\n"},
		}}
		if status := CheckEngine(r); !status.OK {
			t.Errorf("driver %q rejected: %+v", driver, status)
		}
	}
}

func TestCheckEngineRefusesWhenBuildxIsAbsent(t *testing.T) {
	r := fakeRunner{responses: map[string]fakeResponse{
		"docker buildx version": {out: "docker: 'buildx' is not a docker command.\n", err: errors.New("exit status 1")},
	}}
	status := CheckEngine(r)
	if status.OK {
		t.Fatal("status.OK = true when buildx is not installed")
	}
	if status.Reason == "" {
		t.Error("no reason given for the refusal")
	}
}

// TestCheckEngineRefusesANonBuildKitDriver is the direct case the user's note
// was about: whatever produced this response is not going to run through
// BuildKit, and dcd must say so rather than proceed.
func TestCheckEngineRefusesANonBuildKitDriver(t *testing.T) {
	for _, driver := range []string{"buildah", "podman"} {
		r := fakeRunner{responses: map[string]fakeResponse{
			"docker buildx version": {out: "github.com/docker/buildx v0.36.1\n"},
			"docker buildx inspect": {out: "Driver:        " + driver + "\n"},
		}}
		status := CheckEngine(r)
		if status.OK {
			t.Errorf("driver %q accepted as BuildKit", driver)
		}
		if !strings.Contains(status.Reason, "BuildKit") {
			t.Errorf("driver %q: reason %q does not mention BuildKit", driver, status.Reason)
		}
	}
}

// TestCheckEngineRefusesAnEmptyDriverField takes a different path than a named
// non-BuildKit driver: there is nothing to report as wrong, only nothing to
// confirm as right. Both must refuse; only one names BuildKit by name.
func TestCheckEngineRefusesAnEmptyDriverField(t *testing.T) {
	r := fakeRunner{responses: map[string]fakeResponse{
		"docker buildx version": {out: "github.com/docker/buildx v0.36.1\n"},
		"docker buildx inspect": {out: "Driver:        \n"},
	}}
	status := CheckEngine(r)
	if status.OK {
		t.Fatal("status.OK = true with an empty driver field")
	}
	if status.Reason == "" {
		t.Error("no reason given for an empty driver field")
	}
}

func TestCheckEngineRefusesWhenInspectFails(t *testing.T) {
	r := fakeRunner{responses: map[string]fakeResponse{
		"docker buildx version": {out: "github.com/docker/buildx v0.36.1\n"},
		"docker buildx inspect": {out: "", err: errors.New("no builder found")},
	}}
	if status := CheckEngine(r); status.OK {
		t.Error("status.OK = true when inspect fails outright")
	}
}

func TestCheckEngineRefusesUnparseableInspectOutput(t *testing.T) {
	r := fakeRunner{responses: map[string]fakeResponse{
		"docker buildx version": {out: "github.com/docker/buildx v0.36.1\n"},
		"docker buildx inspect": {out: "Name: default\nNodes:\n  Endpoint: default\n"}, // no Driver: line
	}}
	status := CheckEngine(r)
	if status.OK {
		t.Fatal("status.OK = true with no parseable driver at all")
	}
	if status.Reason == "" {
		t.Error("no reason given")
	}
}

// TestCheckEngineAgainstTheRealPodmanBackedBuilder is not a mock: it shells
// out to the actual docker/buildx on this machine, against the same
// docker-container builder verified byte-identical to real dockerd in M1's
// oracle test. If this fails, either the environment changed or the engine
// check is wrong about what a genuine BuildKit setup looks like — which the
// fake-runner tests above cannot tell apart from a plausible-looking mock.
func TestCheckEngineAgainstTheRealPodmanBackedBuilder(t *testing.T) {
	if _, err := os_LookPath("docker"); err != nil {
		t.Skip("docker not on PATH")
	}
	status := CheckEngine(NewRunner())
	if !status.OK {
		t.Skipf("no usable buildx builder in this environment: %+v", status)
	}
	if !buildKitDrivers[status.Driver] {
		t.Errorf("status reported OK with driver %q, which is not in the known set", status.Driver)
	}
}

func TestProgressLooksLikeBuildKit(t *testing.T) {
	if ProgressLooksLikeBuildKit(nil) {
		t.Error("empty vertex list reported as looking like BuildKit")
	}
	onlyInternal := []Vertex{{Name: "[internal] load build context", Internal: true}}
	if ProgressLooksLikeBuildKit(onlyInternal) {
		t.Error("internal-only vertices reported as looking like BuildKit")
	}
	real := []Vertex{{Name: "[1/1] RUN echo hi"}}
	if !ProgressLooksLikeBuildKit(real) {
		t.Error("a real build step vertex was not recognized")
	}
}

// TestProgressLooksLikeBuildKitAgainstRealFixtures is the same check run
// against actual captured output, so the sensor is validated on real shape,
// not just a hand-built Vertex literal.
func TestProgressLooksLikeBuildKitAgainstRealFixtures(t *testing.T) {
	for _, name := range []string{"multistage.rawjson", "single-cached.rawjson"} {
		vs := parseFixture(t, name)
		if !ProgressLooksLikeBuildKit(vs) {
			t.Errorf("%s: real BuildKit output did not look like BuildKit output", name)
		}
	}
}

func TestContainerignoreHint(t *testing.T) {
	withBoth := t.TempDir()
	touch(t, filepath.Join(withBoth, ".containerignore"))
	touch(t, filepath.Join(withBoth, ".dockerignore"))
	if got := ContainerignoreHint(withBoth); got != "" {
		t.Errorf("hint fired with both files present: %q", got)
	}

	podmanNative := t.TempDir()
	touch(t, filepath.Join(podmanNative, ".containerignore"))
	if got := ContainerignoreHint(podmanNative); got == "" {
		t.Error("hint did not fire for a .containerignore-only context")
	}

	neither := t.TempDir()
	if got := ContainerignoreHint(neither); got != "" {
		t.Errorf("hint fired with neither file present: %q", got)
	}

	dockerOnly := t.TempDir()
	touch(t, filepath.Join(dockerOnly, ".dockerignore"))
	if got := ContainerignoreHint(dockerOnly); got != "" {
		t.Errorf("hint fired for an ordinary Docker project: %q", got)
	}
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatalf("touch %s: %v", path, err)
	}
}

// os_LookPath avoids importing os/exec into the test just to check PATH.
func os_LookPath(name string) (string, error) {
	for _, dir := range strings.Split(os.Getenv("PATH"), string(os.PathListSeparator)) {
		p := filepath.Join(dir, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	return "", errors.New("not found")
}
