package invoke

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// This is Tier 0's first check, ahead of --cache-to mode=min and every other
// question in the spec's diagnosis order: is dcd actually driving BuildKit at
// all?
//
// dcd's entire model — the chain formula, the deliberate mtime exclusion,
// Mount.AffectsKey, cache_from/cache_to with mode= — describes BuildKit's
// content-addressed cache specifically. Buildah's layer cache, which is what a
// bare `podman build` uses, does not work that way: it has no --cache-to
// mode=, no BuildKit mount types, no rawjson progress, and its cache
// invalidation is not content-based in the way the chain hash assumes. dcd
// wraps `docker buildx build`, and buildx always launches genuine BuildKit
// regardless of which driver or which daemon it talks to underneath — that is
// true of docker-container against a Podman socket too, and was verified
// byte-for-byte against real dockerd in M1's oracle test. So Podman as a host
// is not the risk.
//
// The risk is narrower and specific: something intercepting the `docker`
// binary or the `buildx build` invocation before it reaches real buildx —
// most concretely, a Docker-compatibility shim that translates the command
// into a native Buildah build instead of running the buildx CLI plugin. If
// that happens silently, dcd would diagnose a cache model that was never in
// effect, which is worse than refusing outright: a wrong answer that looks
// authoritative is the specific failure mode the honesty rule in this project
// exists to prevent. So this check fails closed — any ambiguity is a refusal,
// not a downgraded confidence.

// buildKitDrivers is the closed set of buildx drivers that actually launch
// BuildKit. Anything else — including an empty or unrecognized value — is not
// assumed to be one of them.
var buildKitDrivers = map[string]bool{
	"docker":           true,
	"docker-container": true,
	"kubernetes":       true,
	"remote":           true,
}

// Runner executes an external command and returns its combined output. It is
// the seam that lets engine detection, and later the build invocation itself,
// be tested without a real docker/buildx binary on PATH.
type Runner interface {
	Run(name string, args ...string) (output string, err error)
}

// NewRunner returns the real implementation, shelling out via os/exec.
func NewRunner() Runner { return execRunner{} }

type execRunner struct{}

func (execRunner) Run(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return string(out), err
}

// EngineStatus is the result of checking whether the active builder is
// genuine BuildKit.
type EngineStatus struct {
	OK bool
	// Reason is set when OK is false, worded to print directly: it is the
	// message dcd shows instead of a diagnosis.
	Reason        string
	Driver        string
	BuildxVersion string
}

// CheckEngine verifies that `docker buildx build` will actually run through
// BuildKit, before dcd invokes it for real.
//
// Two checks, both required: buildx itself must be present and must identify
// itself as buildx, and the currently active builder's driver must be one that
// launches BuildKit. Passing both is necessary but the caller should still
// treat a build that produces zero rawjson vertices as suspect after the fact
// — see ProgressLooksLikeBuildKit — since a static check here cannot rule out
// a translation layer that mimics buildx's CLI surface convincingly enough to
// pass it.
func CheckEngine(r Runner) EngineStatus {
	out, err := r.Run("docker", "buildx", "version")
	if err != nil {
		return EngineStatus{Reason: "docker buildx is not available: " + firstLine(out, err)}
	}
	if !strings.Contains(out, "buildx") {
		return EngineStatus{Reason: "`docker buildx version` did not identify itself as buildx: " + firstLine(out, nil) +
			" — dcd requires BuildKit and cannot verify it is present"}
	}
	version := strings.TrimSpace(firstLine(out, nil))

	inspectOut, err := r.Run("docker", "buildx", "inspect")
	if err != nil {
		return EngineStatus{Reason: "could not inspect the active buildx builder: " + firstLine(inspectOut, err),
			BuildxVersion: version}
	}
	driver := parseDriverField(inspectOut)
	if driver == "" {
		return EngineStatus{Reason: "could not determine the active builder's driver from `docker buildx inspect`",
			BuildxVersion: version}
	}
	if !buildKitDrivers[driver] {
		return EngineStatus{
			Reason: fmt.Sprintf("active builder uses driver %q, which does not run BuildKit; "+
				"dcd requires BuildKit and does not model Buildah's cache — wrapping podman build is unsupported", driver),
			Driver: driver, BuildxVersion: version,
		}
	}
	return EngineStatus{OK: true, Driver: driver, BuildxVersion: version}
}

func parseDriverField(inspectOutput string) string {
	for _, line := range strings.Split(inspectOutput, "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "Driver:"); ok {
			return strings.TrimSpace(after)
		}
	}
	return ""
}

func firstLine(out string, err error) string {
	s := strings.TrimSpace(out)
	if s == "" && err != nil {
		return err.Error()
	}
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return s
}

// ProgressLooksLikeBuildKit is the structural belt-and-suspenders check: even
// with the driver checks above satisfied, a build that produced literally no
// rawjson vertices is not evidence dcd should reason over. BuildKit's solver
// wire format is internal and not something a compatibility shim would bother
// replicating exactly, so its absence — on a build that clearly did
// something — is itself a signal, and treating it as anything but "unverified"
// would let a wrong answer through the one door the driver check cannot see.
func ProgressLooksLikeBuildKit(vertices []Vertex) bool {
	for _, v := range vertices {
		if !v.Internal {
			return true
		}
	}
	return false
}

// ContainerignoreHint appends a message fragment when the context looks
// Podman-native: a .containerignore exists and no .dockerignore does.
//
// This is a hint folded into a refusal message, never a standalone verdict.
// Podman itself honors .containerignore even when genuinely driven through
// buildx and BuildKit — verified against a live Podman socket in M1 — so its
// presence alone proves nothing about which builder actually ran. It is worth
// surfacing only alongside an engine check that already failed or was
// inconclusive.
func ContainerignoreHint(contextRoot string) string {
	_, containerErr := os.Stat(filepath.Join(contextRoot, ".containerignore"))
	_, dockerErr := os.Stat(filepath.Join(contextRoot, ".dockerignore"))
	if containerErr == nil && dockerErr != nil {
		return " (this context has a .containerignore and no .dockerignore, which is a Podman-native project layout)"
	}
	return ""
}
