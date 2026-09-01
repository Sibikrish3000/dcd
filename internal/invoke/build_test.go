package invoke

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeProcess simulates a buildx invocation without a real subprocess: it
// writes canned bytes to the caller's stdout/stderr writers — exercising the
// same tee path a real process would use — writes a metadata file if asked to,
// and returns a scripted exit code. Fast, deterministic, and it lets these
// tests assert on the exact bytes forwarded to the user.
type fakeProcess struct {
	stdout       string
	stderr       string
	exitCode     int
	metadataBody string // if set, written to whatever path Build's --metadata-file names
	startErr     error
	waitErr      error
}

func (f *fakeProcess) Start(name string, args []string, stdout, stderr io.Writer) (ProcessHandle, error) {
	if f.startErr != nil {
		return nil, f.startErr
	}
	if path, _, ok := ExtractFlag(args, "metadata-file"); ok && f.metadataBody != "" {
		if err := os.WriteFile(path, []byte(f.metadataBody), 0o644); err != nil {
			return nil, err
		}
	}
	if _, err := io.WriteString(stdout, f.stdout); err != nil {
		return nil, err
	}
	if _, err := io.WriteString(stderr, f.stderr); err != nil {
		return nil, err
	}
	return &fakeHandle{code: f.exitCode, err: f.waitErr}, nil
}

type fakeHandle struct {
	code int
	err  error
}

func (h *fakeHandle) Wait() (int, error) { return h.code, h.err }

const fakeMetadataJSON = `{
  "buildx.build.provenance": {
    "materials": [
      {"uri": "pkg:docker/alpine@3.20?platform=linux%2Farm64", "digest": {"sha256": "aaaa"}}
    ]
  }
}`

func rawjsonFixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "single-cached.rawjson"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return string(b)
}

// TestBuildForwardsExitCodeExactly: dcd wraps the build, so the exit code it
// hands back must be buildx's own — not 1, not swallowed into a generic
// failure, not normalized to 0 because dcd itself ran fine.
func TestBuildForwardsExitCodeExactly(t *testing.T) {
	for _, code := range []int{0, 1, 2, 17, 125} {
		fp := &fakeProcess{stderr: rawjsonFixture(t), exitCode: code}
		result, err := Build(fp, BuildOptions{Context: "."})

		if code == 0 {
			if err != nil {
				t.Errorf("code %d: unexpected error %v", code, err)
			}
		} else {
			var buildErr *BuildError
			if !errors.As(err, &buildErr) {
				t.Fatalf("code %d: err = %v, want *BuildError", code, err)
			}
			if buildErr.ExitCode != code {
				t.Errorf("BuildError.ExitCode = %d, want %d", buildErr.ExitCode, code)
			}
		}
		if result == nil {
			t.Fatalf("code %d: Result is nil; evidence from a completed run must not be discarded", code)
		}
		if result.ExitCode != code {
			t.Errorf("Result.ExitCode = %d, want %d", result.ExitCode, code)
		}
	}
}

// TestBuildStillReturnsEvidenceOnFailure is the case named directly: a build
// that fails partway through must still hand back what it observed about the
// steps that did run, so "step 9 failed after steps 1-8 rebuilt" is answerable.
func TestBuildStillReturnsEvidenceOnFailure(t *testing.T) {
	fp := &fakeProcess{stderr: rawjsonFixture(t), exitCode: 1, metadataBody: fakeMetadataJSON}
	result, err := Build(fp, BuildOptions{Context: "."})

	var buildErr *BuildError
	if !errors.As(err, &buildErr) {
		t.Fatalf("err = %v, want *BuildError", err)
	}
	if len(result.Vertices) == 0 {
		t.Error("no vertices observed on a failed build; the evidence for steps that did run was discarded")
	}
	if result.Metadata == nil {
		t.Error("metadata not read on a failed build")
	}
}

// TestBuildTeesStderrRatherThanConsumingIt: the progress stream must reach the
// user's own terminal in full, in real time, at the same time it is parsed —
// not one or the other.
func TestBuildTeesStderrRatherThanConsumingIt(t *testing.T) {
	raw := rawjsonFixture(t)
	fp := &fakeProcess{stderr: raw, exitCode: 0}

	var userStderr bytes.Buffer
	result, err := Build(fp, BuildOptions{Context: ".", Stderr: &userStderr})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if userStderr.String() != raw {
		t.Error("user-facing stderr does not match what buildx produced; the tee dropped or altered bytes")
	}
	if len(result.Vertices) == 0 {
		t.Error("no vertices parsed even though the same bytes were forwarded to the user")
	}
}

// TestBuildForwardsStdoutLive confirms stdout (image export data etc.) is
// forwarded too, not just stderr's progress stream.
func TestBuildForwardsStdoutLive(t *testing.T) {
	fp := &fakeProcess{stdout: "exported image data\n", exitCode: 0}
	var userStdout bytes.Buffer
	if _, err := Build(fp, BuildOptions{Context: ".", Stdout: &userStdout}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if userStdout.String() != "exported image data\n" {
		t.Errorf("Stdout = %q, want it forwarded verbatim", userStdout.String())
	}
}

// TestBuildOwnsAndCleansUpItsOwnMetadataFile is the default path: the user did
// not ask for --metadata-file, so dcd creates one, reads it, and removes it —
// nothing left behind for the user to clean up or accidentally commit.
func TestBuildOwnsAndCleansUpItsOwnMetadataFile(t *testing.T) {
	var seenArgs []string
	rec := &recordingProcess{fakeProcess: fakeProcess{metadataBody: fakeMetadataJSON, exitCode: 0}, seen: &seenArgs}

	result, err := Build(rec, BuildOptions{Context: "."})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if result.Metadata == nil || len(result.Metadata.Images()) == 0 {
		t.Fatal("metadata not read from the temp file dcd should have created")
	}

	path, _, ok := ExtractFlag(seenArgs, "metadata-file")
	if !ok {
		t.Fatal("no --metadata-file in the constructed argv")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("temp metadata file %s was not cleaned up", path)
	}
}

// TestBuildHonoursAUserSuppliedMetadataFile is the exact case flagged: dcd must
// not clobber a --metadata-file the user already asked for. It reads that
// path, and it must leave the file in place afterward — it belongs to the
// user's invocation.
func TestBuildHonoursAUserSuppliedMetadataFile(t *testing.T) {
	dir := t.TempDir()
	userPath := filepath.Join(dir, "their-metadata.json")

	fp := &fakeProcess{metadataBody: fakeMetadataJSON, exitCode: 0}
	result, err := Build(fp, BuildOptions{Context: ".", MetadataFile: userPath})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if result.Metadata == nil {
		t.Fatal("metadata not read from the user-supplied path")
	}
	if _, err := os.Stat(userPath); err != nil {
		t.Errorf("user-supplied metadata file was removed or never written: %v", err)
	}
}

// TestBuildDoesNotEmitMetadataFileTwice guards the mechanism directly: exactly
// one --metadata-file flag reaches the argv, carrying the path Build decided
// on (the user's, if given).
func TestBuildDoesNotEmitMetadataFileTwice(t *testing.T) {
	var seenArgs []string
	rec := &recordingProcess{fakeProcess: fakeProcess{exitCode: 0}, seen: &seenArgs}

	dir := t.TempDir()
	userPath := filepath.Join(dir, "meta.json")
	os.WriteFile(userPath, []byte(fakeMetadataJSON), 0o644)

	if _, err := Build(rec, BuildOptions{Context: ".", MetadataFile: userPath}); err != nil {
		t.Fatalf("Build: %v", err)
	}

	count := 0
	for _, a := range seenArgs {
		if a == "--metadata-file" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("--metadata-file appears %d times in argv %v, want exactly 1", count, seenArgs)
	}
	val, _, ok := ExtractFlag(seenArgs, "metadata-file")
	if !ok || val != userPath {
		t.Errorf("--metadata-file value = %q, want the user's path %q", val, userPath)
	}
}

// TestBuildHonoursAUserSuppliedProgressMode: dcd must not silently override
// --progress either.
func TestBuildHonoursAUserSuppliedProgressMode(t *testing.T) {
	var seenArgs []string
	rec := &recordingProcess{fakeProcess: fakeProcess{exitCode: 0}, seen: &seenArgs}

	if _, err := Build(rec, BuildOptions{Context: ".", ProgressMode: "plain"}); err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !contains(seenArgs, "--progress=plain") {
		t.Errorf("argv %v does not contain --progress=plain", seenArgs)
	}
}

// TestPlainProgressIsHonestlyDegraded is the scope boundary named directly:
// plain output does not carry reliable per-step timing, so the Result must say
// so rather than let a caller derive a confident wasted_ms from line-arrival
// times.
func TestPlainProgressIsHonestlyDegraded(t *testing.T) {
	fp := &fakeProcess{stderr: "#1 [1/2] FROM alpine\n#1 CACHED\n#2 [2/2] RUN echo hi\n", exitCode: 0}
	result, err := Build(fp, BuildOptions{Context: ".", ProgressMode: "plain"})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if !result.Degraded {
		t.Error("Degraded = false for --progress=plain")
	}
	if result.DegradedReason == "" {
		t.Error("no DegradedReason given")
	}
	if result.Vertices != nil {
		t.Error("Vertices populated from a plain-progress run; nothing should have parsed it as rawjson")
	}
}

// TestUnparseableRawjsonIsDegradedNotFatal: dcd must not crash the wrapper over
// a stream it cannot read; it must say the resulting observation is
// untrustworthy and let the caller proceed with a first-run-shaped snapshot.
func TestUnparseableRawjsonIsDegradedNotFatal(t *testing.T) {
	// A reader that errors immediately is out of scope for ParseProgress's own
	// unit tests (which use strings.Reader), so this exercises Build's handling
	// of that failure specifically via a stderr that never closes cleanly —
	// simulated here by an oversized single line exceeding ParseProgress's
	// scanner buffer, which is a real failure mode, not a contrived one.
	huge := strings.Repeat("x", 9*1024*1024)
	fp := &fakeProcess{stderr: `{"vertexes":[{"digest":"a","name":"` + huge + `"}]}` + "\n", exitCode: 0}

	result, err := Build(fp, BuildOptions{Context: "."})
	if err != nil {
		t.Fatalf("Build returned an error instead of a degraded result: %v", err)
	}
	if !result.Degraded {
		t.Error("Degraded = false for an unparseable rawjson stream")
	}
}

func TestExtractFlagBothForms(t *testing.T) {
	cases := []struct {
		args      []string
		flag      string
		wantValue string
		wantFound bool
		wantLeft  []string
	}{
		{[]string{"--progress", "plain", "."}, "progress", "plain", true, []string{"."}},
		{[]string{"--progress=plain", "."}, "progress", "plain", true, []string{"."}},
		{[]string{"."}, "progress", "", false, []string{"."}},
		{[]string{"--metadata-file", "/tmp/x.json", "--pull", "."}, "metadata-file", "/tmp/x.json", true, []string{"--pull", "."}},
	}
	for _, tc := range cases {
		val, left, found := ExtractFlag(tc.args, tc.flag)
		if val != tc.wantValue || found != tc.wantFound || !equalSlices(left, tc.wantLeft) {
			t.Errorf("ExtractFlag(%v, %q) = (%q, %v, %v), want (%q, %v, %v)",
				tc.args, tc.flag, val, left, found, tc.wantValue, tc.wantLeft, tc.wantFound)
		}
	}
}

func TestBuildArgsPlacesContextLastAndArgsSorted(t *testing.T) {
	args := buildArgs(BuildOptions{
		Context:    "/repo",
		Dockerfile: "docker/Dockerfile",
		Target:     "runtime",
		Platform:   "linux/arm64",
		BuildArgs:  map[string]string{"Z_LAST": "1", "A_FIRST": "2"},
		CacheFrom:  []string{"type=gha"},
		CacheTo:    []string{"type=gha,mode=max"},
	}, "rawjson", "/tmp/meta.json")

	if args[len(args)-1] != "/repo" {
		t.Errorf("last arg = %q, want the context path", args[len(args)-1])
	}
	ai := indexOf(args, "A_FIRST=2")
	zi := indexOf(args, "Z_LAST=1")
	if ai < 0 || zi < 0 || ai > zi {
		t.Errorf("build-arg order not deterministic: A_FIRST at %d, Z_LAST at %d", ai, zi)
	}
	if !contains(args, "--progress=rawjson") || !contains(args, "--metadata-file") {
		t.Errorf("missing required flags: %v", args)
	}
}

// TestDockerfileIsResolvedAgainstTheContextNotTheWorkingDirectory.
//
// The docker CLI resolves -f relative to the process's working directory, but
// dcd's own snapshot resolves the Dockerfile relative to the *context* root
// (record and buildctx both join it onto the context path). Passing the
// relative path through untouched makes the two disagree whenever cwd is not
// the context — which `dcd build /path/to/repo` from anywhere else always is.
//
// The failure mode that matters is not the error. If some unrelated Dockerfile
// happens to exist in the working directory, buildx builds *that* one while dcd
// snapshots and diagnoses the other: a report describing a file the build never
// read, with nothing anywhere saying so. Found by running the real binary from
// outside the context, not by reading the code.
func TestDockerfileIsResolvedAgainstTheContextNotTheWorkingDirectory(t *testing.T) {
	cases := []struct {
		name       string
		context    string
		dockerfile string
		want       string
	}{
		{"relative is joined onto the context", "/repo", "Dockerfile", "/repo/Dockerfile"},
		{"a nested relative path too", "/repo", "docker/Dockerfile", "/repo/docker/Dockerfile"},
		{"an absolute path is left alone", "/repo", "/elsewhere/Dockerfile", "/elsewhere/Dockerfile"},
		{"stdin is not a directory to join onto", "-", "Dockerfile", "Dockerfile"},
		{"a remote context is not a local path", "https://github.com/x/y.git", "Dockerfile", "Dockerfile"},
		{"no context to resolve against", "", "Dockerfile", "Dockerfile"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := buildArgs(BuildOptions{Context: tc.context, Dockerfile: tc.dockerfile},
				"rawjson", "/tmp/meta.json")
			i := indexOf(args, "-f")
			if i < 0 || i+1 >= len(args) {
				t.Fatalf("no -f in %v", args)
			}
			if got := args[i+1]; got != tc.want {
				t.Errorf("-f %q, want %q", got, tc.want)
			}
		})
	}

	// An empty Dockerfile means "let buildx use its own default", which must
	// stay absent rather than become the context directory itself.
	args := buildArgs(BuildOptions{Context: "/repo"}, "rawjson", "/tmp/meta.json")
	if contains(args, "-f") {
		t.Errorf("-f emitted for an unset Dockerfile: %v", args)
	}
}

// --- helpers -------------------------------------------------------------

// recordingProcess wraps fakeProcess and captures the argv Build constructed,
// so tests can assert on the exact command line without a real subprocess.
type recordingProcess struct {
	fakeProcess
	seen *[]string
	mu   sync.Mutex
}

func (r *recordingProcess) Start(name string, args []string, stdout, stderr io.Writer) (ProcessHandle, error) {
	r.mu.Lock()
	*r.seen = append([]string(nil), args...)
	r.mu.Unlock()
	return r.fakeProcess.Start(name, args, stdout, stderr)
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func indexOf(list []string, v string) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return -1
}

func equalSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
