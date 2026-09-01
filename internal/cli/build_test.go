package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sibikrish3000/dcd/internal/invoke"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// dcd build is the M3 acceptance surface: check the engine, run the build with
// live-streamed output and the exact exit code, and still record what
// happened even when the build failed. These tests exercise that whole path
// with fake Process/Runner implementations — no real docker/buildx involved —
// against a Dockerfile whose rawjson is real captured BuildKit output (see
// internal/invoke/testdata/single-cached.rawjson).

const singleStageDockerfile = "FROM alpine:3.20\nRUN echo hello\n"

const buildTestMetadata = `{
  "buildx.build.provenance": {
    "materials": [
      {"uri": "pkg:docker/alpine@3.20?platform=linux%2Farm64", "digest": {"sha256": "d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"}}
    ]
  }
}`

// fakeProcess simulates a buildx invocation without a real subprocess. See
// internal/invoke's own build_test.go for the same pattern; it is redefined
// here rather than exported, since it exists purely to satisfy the two
// interfaces this package depends on.
type fakeProcess struct {
	stderr       string
	exitCode     int
	metadataBody string
	started      bool
	// seenArgs is the argv dcd constructed. Path resolution is only visible
	// here: whether -f points at the context's Dockerfile or at whatever
	// happens to sit in the working directory is a property of the command
	// line, not of anything dcd records afterwards.
	seenArgs []string
}

func (f *fakeProcess) Start(name string, args []string, stdout, stderr io.Writer) (invoke.ProcessHandle, error) {
	f.started = true
	f.seenArgs = append([]string(nil), args...)
	if path, _, ok := invoke.ExtractFlag(args, "metadata-file"); ok && f.metadataBody != "" {
		if err := os.WriteFile(path, []byte(f.metadataBody), 0o644); err != nil {
			return nil, err
		}
	}
	if _, err := stderr.Write([]byte(f.stderr)); err != nil {
		return nil, err
	}
	return fakeHandle{code: f.exitCode}, nil
}

type fakeHandle struct{ code int }

func (h fakeHandle) Wait() (int, error) { return h.code, nil }

// fakeEngineRunner scripts `docker buildx version` / `docker buildx inspect`
// so CheckEngine passes without a real builder.
type fakeEngineRunner struct{ driver string } // "" means: report a driver that fails the check

func (f fakeEngineRunner) Run(name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	switch cmd {
	case "docker buildx version":
		return "github.com/docker/buildx v0.36.1\n", nil
	case "docker buildx inspect":
		driver := f.driver
		if driver == "" {
			driver = "docker-container"
		}
		return "Driver:        " + driver + "\n", nil
	}
	return "", errors.New("fakeEngineRunner: no response scripted for " + cmd)
}

type refusingEngineRunner struct{}

func (refusingEngineRunner) Run(name string, args ...string) (string, error) {
	return "", errors.New("docker: command not found")
}

func buildContext(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "repo")
	write(t, root, "Dockerfile", singleStageDockerfile)
	return root
}

func TestBuildRecordsASnapshotOnSuccess(t *testing.T) {
	ctx := buildContext(t)
	store := t.TempDir()
	proc := &fakeProcess{stderr: rawjsonSample(t), metadataBody: buildTestMetadata, exitCode: 0}

	out := runBuild(t, proc, fakeEngineRunner{}, store, ctx)
	if !strings.Contains(out, "recorded") || !strings.Contains(out, "1 stages") {
		t.Fatalf("build output = %q, want a recorded confirmation naming 1 stage", out)
	}
	if strings.Contains(out, "degraded") {
		t.Errorf("output claims degraded observation on a full rawjson run: %q", out)
	}

	snap := newestRecordOnDisk(t, store, ctx)
	if snap.Stages[0].ChainFinal == "" {
		t.Error("recorded snapshot has no chain")
	}
	if snap.ExitCode != 0 || snap.Degraded {
		t.Errorf("clean build recorded ExitCode=%d Degraded=%v, want 0/false", snap.ExitCode, snap.Degraded)
	}
	if baselineSnapshot(t, store, ctx) == nil {
		t.Error("a clean, fully observed record was not offered as a baseline")
	}
	if snap.Bases[0].Digest == "" {
		t.Error("recorded snapshot has no resolved base digest; --metadata-file was not wired through")
	}
	if snap.Stages[0].Steps[1].Observation != snapshot.ObservedRan {
		t.Errorf("RUN step observation = %q, want ran: the rawjson vertex should have matched", snap.Stages[0].Steps[1].Observation)
	}
	if !snap.Stages[0].Steps[1].ObservedCached {
		t.Error("RUN step not recorded as cached, but the fixture's vertex has cached:true")
	}
}

// TestBuildStillRecordsOnFailureAndPropagatesExitCode is the direct claim:
// a failed build still produces a snapshot, and dcd's own exit code is
// buildx's, not a generic 1.
func TestBuildStillRecordsOnFailureAndPropagatesExitCode(t *testing.T) {
	ctx := buildContext(t)
	store := t.TempDir()
	proc := &fakeProcess{stderr: rawjsonSample(t), metadataBody: buildTestMetadata, exitCode: 17}

	_, err := runBuildErr(t, proc, fakeEngineRunner{}, store, ctx)
	if err == nil {
		t.Fatal("build command succeeded despite buildx exiting 17")
	}
	if !IsBuildExit(err) {
		t.Fatalf("err = %v, want a propagated build exit", err)
	}
	if code := ExitCode(err); code != 17 {
		t.Errorf("ExitCode = %d, want 17", code)
	}

	// The evidence must still be there: a snapshot was written despite the
	// nonzero exit.
	snap := newestRecordOnDisk(t, store, ctx)
	if snap.Stages[0].ChainFinal == "" {
		t.Error("no snapshot recorded for a failed build; the evidence was discarded")
	}
	if snap.ExitCode != 17 {
		t.Errorf("recorded ExitCode = %d, want 17: the outcome must reach the record", snap.ExitCode)
	}

	// ...and it must not be offered as a baseline. Both halves matter: the
	// record is kept for its evidence, and refused for diffing, because every
	// step after the failure never ran.
	if base := baselineSnapshot(t, store, ctx); base != nil {
		t.Errorf("a failed build was offered as a baseline (run %s)", base.Run)
	}
}

// TestBuildRefusesBeforeInvokingWhenEngineCheckFails is Tier 0's first check,
// applied before anything else: no process should even start.
func TestBuildRefusesBeforeInvokingWhenEngineCheckFails(t *testing.T) {
	ctx := buildContext(t)
	store := t.TempDir()
	proc := &fakeProcess{exitCode: 0}

	_, err := runBuildErr(t, proc, refusingEngineRunner{}, store, ctx)
	if err == nil {
		t.Fatal("build succeeded despite a failing engine check")
	}
	if !strings.Contains(err.Error(), "BuildKit") {
		t.Errorf("error %q does not explain that dcd requires BuildKit", err)
	}
	if proc.started {
		t.Error("the process was started despite the engine check failing")
	}
	if IsBuildExit(err) {
		t.Error("engine refusal was reported as a propagated build exit, not a dcd-side refusal")
	}
	if code := ExitCode(err); code != 1 {
		t.Errorf("ExitCode = %d, want 1 for a dcd-side refusal", code)
	}
}

// TestBuildHonoursExplicitProgressPassthrough confirms a user-typed
// --progress after `--` reaches invoke.Build unmodified and that dcd is
// honest about the resulting degraded observation, rather than silently
// switching back to rawjson.
func TestBuildHonoursExplicitProgressPassthrough(t *testing.T) {
	ctx := buildContext(t)
	store := t.TempDir()
	proc := &fakeProcess{stderr: "#1 [1/2] FROM alpine\n#2 [2/2] RUN echo hello\n", exitCode: 0}

	out := runBuild(t, proc, fakeEngineRunner{}, store, ctx, "--", "--progress=plain")
	if !strings.Contains(out, "degraded observation") {
		t.Errorf("output = %q, want it to disclose degraded observation for --progress=plain", out)
	}

	// The disclosure must reach the record too, not just stdout: baseline
	// selection reads the snapshot, and a future run has no access to this
	// terminal output.
	snap := newestRecordOnDisk(t, store, ctx)
	if !snap.Degraded {
		t.Error("recorded Degraded = false for a --progress=plain run")
	}
	if snap.DegradedReason == "" {
		t.Error("recorded DegradedReason is empty; the renderer would have nothing to print")
	}

	// Degraded is still usable as a baseline when nothing better exists — its
	// chains are complete, only its observations are missing.
	if baselineSnapshot(t, store, ctx) == nil {
		t.Error("a degraded-but-complete record was refused as a baseline; it is the documented fallback")
	}
}

// dcd build --fail-on-waste is M7: a CI gate over Build.WastedMS, with one
// mandatory safeguard — no_baseline and cache_unavailable must never fail it,
// or the first push to every new branch fails CI. interleavedEnvDockerfile
// (real captured genuine misses with real durations, in
// internal/invoke/testdata/interleaved-env.rawjson) is what supplies real,
// nonzero waste for these tests without needing a fourth fixture.
const interleavedEnvDockerfile = "FROM alpine:3.20\nENV FOO=bar\nRUN echo hi > /tmp/x\nCOPY Dockerfile /tmp/df\nRUN echo two > /tmp/y\n"

func interleavedEnvSample(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgDir, "..", "invoke", "testdata", "interleaved-env.rawjson"))
	if err != nil {
		t.Fatalf("read shared rawjson fixture: %v", err)
	}
	return string(b)
}

// TestFailOnWasteSkipsOnNoBaseline is the mandatory safeguard, tested
// directly: a first build has real, nonzero waste (every step in this
// fixture genuinely missed) and no baseline to have judged it against. The
// gate must not fire regardless of the threshold, or every first push to a
// new branch fails CI before the tool has recorded anything to compare
// against.
func TestFailOnWasteSkipsOnNoBaseline(t *testing.T) {
	ctx := filepath.Join(t.TempDir(), "repo")
	write(t, ctx, "Dockerfile", interleavedEnvDockerfile)
	store := t.TempDir()
	proc := &fakeProcess{stderr: interleavedEnvSample(t), exitCode: 0}

	out, err := runBuildErr(t, proc, fakeEngineRunner{}, store, ctx, "--fail-on-waste", "1ms")
	if err != nil {
		t.Fatalf("dcd build --fail-on-waste on a first build failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "skipped") {
		t.Errorf("output does not disclose that the gate was skipped: %q", out)
	}
}

// TestFailOnWasteFailsWhenThresholdExceeded is the gate actually firing.
// Building the identical Dockerfile twice with the identical (genuine-miss)
// fixture gives the second build a real baseline whose chain is byte-for-byte
// the same — Tier 2 finds nothing, so the verdict is unexplained_miss, which
// is not one of the two exempt codes, and Build.WastedMS is honestly nonzero
// from the real observed durations. That combination must fail the gate.
func TestFailOnWasteFailsWhenThresholdExceeded(t *testing.T) {
	// detectCI reads these from the ambient environment, not from anything
	// this test controls — on a real CI runner (GitHub Actions sets CI=true)
	// they would otherwise leak in, halt Tier 0 on "no --cache-from in CI",
	// and make the gate never see the waste this test means to exercise.
	t.Setenv("CI", "")
	t.Setenv("GITHUB_ACTIONS", "")
	t.Setenv("GITLAB_CI", "")

	ctx := filepath.Join(t.TempDir(), "repo")
	write(t, ctx, "Dockerfile", interleavedEnvDockerfile)
	store := t.TempDir()

	runBuild(t, &fakeProcess{stderr: interleavedEnvSample(t), exitCode: 0}, fakeEngineRunner{}, store, ctx)

	out, err := runBuildErr(t, &fakeProcess{stderr: interleavedEnvSample(t), exitCode: 0},
		fakeEngineRunner{}, store, ctx, "--fail-on-waste", "1ms")
	if err == nil {
		t.Fatalf("dcd build --fail-on-waste 1ms succeeded despite real observed waste:\n%s", out)
	}
	if IsBuildExit(err) {
		t.Error("the waste gate's failure must not be reported as a propagated build exit — the " +
			"build itself succeeded")
	}
	if code := ExitCode(err); code == 0 {
		t.Errorf("ExitCode = %d, want nonzero", code)
	}
	if !strings.Contains(out, "--fail-on-waste") || !strings.Contains(out, "exceeds threshold") {
		t.Errorf("output does not explain why the gate fired: %q", out)
	}
}

// TestGitHubActionsOutputIsEmittedUnderCI: the same "chain identical, missed
// anyway" pair as TestFailOnWasteFailsWhenThresholdExceeded produces a real
// Tier 3 finding, and under GITHUB_ACTIONS that finding must reach both of
// the GitHub-specific channels dcd writes on top of the ordinary report — an
// inline `::error`/`::warning` workflow command on stdout, and the markdown
// job summary appended to whatever file GITHUB_STEP_SUMMARY names.
func TestGitHubActionsOutputIsEmittedUnderCI(t *testing.T) {
	ctx := filepath.Join(t.TempDir(), "repo")
	write(t, ctx, "Dockerfile", interleavedEnvDockerfile)
	store := t.TempDir()
	summaryPath := filepath.Join(t.TempDir(), "summary.md")

	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryPath)

	runBuild(t, &fakeProcess{stderr: interleavedEnvSample(t), exitCode: 0}, fakeEngineRunner{}, store, ctx)
	out := runBuild(t, &fakeProcess{stderr: interleavedEnvSample(t), exitCode: 0}, fakeEngineRunner{}, store, ctx)

	if !strings.Contains(out, "::error") && !strings.Contains(out, "::warning") && !strings.Contains(out, "::notice") {
		t.Errorf("no GitHub Actions annotation was written to stdout:\n%s", out)
	}

	summary, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("GITHUB_STEP_SUMMARY was not written: %v", err)
	}
	if len(summary) == 0 {
		t.Error("GITHUB_STEP_SUMMARY was created but left empty")
	}
}

// TestGitHubActionsAnnotationsAreSkippedUnderJSON: --json's stdout is a
// machine-parsed stream, and an interleaved `::error::` workflow command
// would make it invalid JSON for its one consumer — annotations must not
// appear there, even though the job summary (a separate file) still should.
func TestGitHubActionsAnnotationsAreSkippedUnderJSON(t *testing.T) {
	ctx := filepath.Join(t.TempDir(), "repo")
	write(t, ctx, "Dockerfile", interleavedEnvDockerfile)
	store := t.TempDir()
	summaryPath := filepath.Join(t.TempDir(), "summary.md")

	t.Setenv("GITHUB_ACTIONS", "true")
	t.Setenv("GITHUB_STEP_SUMMARY", summaryPath)

	runBuild(t, &fakeProcess{stderr: interleavedEnvSample(t), exitCode: 0}, fakeEngineRunner{}, store, ctx)
	out := runBuild(t, &fakeProcess{stderr: interleavedEnvSample(t), exitCode: 0}, fakeEngineRunner{}, store, ctx, "--json")

	if strings.Contains(out, "::error") || strings.Contains(out, "::warning") || strings.Contains(out, "::notice") {
		t.Errorf("a workflow-command annotation leaked into --json's machine-parsed stdout:\n%s", out)
	}
	jsonStart := strings.Index(out, "{")
	if jsonStart < 0 {
		t.Fatalf("no JSON object found in stdout:\n%s", out)
	}
	var rep map[string]any
	if err := json.NewDecoder(strings.NewReader(out[jsonStart:])).Decode(&rep); err != nil {
		t.Errorf("stdout's report is not valid JSON: %v\n%s", err, out)
	}

	if info, err := os.Stat(summaryPath); err != nil || info.Size() == 0 {
		t.Error("GITHUB_STEP_SUMMARY should still be written under --json")
	}
}

// TestFailOnWasteInvalidDurationErrorsBeforeBuilding: a malformed duration is
// a usage error, caught before a real build runs — not a silent no-op
// discovered only after paying for the build it was meant to gate.
func TestFailOnWasteInvalidDurationErrorsBeforeBuilding(t *testing.T) {
	ctx := buildContext(t)
	store := t.TempDir()
	proc := &fakeProcess{stderr: rawjsonSample(t), exitCode: 0}

	_, err := runBuildErr(t, proc, fakeEngineRunner{}, store, ctx, "--fail-on-waste", "not-a-duration")
	if err == nil {
		t.Fatal("a malformed --fail-on-waste value was accepted")
	}
	if proc.started {
		t.Error("the build ran despite a malformed --fail-on-waste; validation must happen first")
	}
}

// --- helpers -------------------------------------------------------------

// pkgDir is this package's directory, captured before any test changes the
// working directory.
//
// paths_test.go runs from a third directory on purpose, so a testdata path
// resolved against the *current* directory breaks — which is the -f bug
// reproduced inside the test suite, and a fair demonstration that the trap
// works. Package-level initialization runs before any test, and `go test`
// starts in the package directory, so this is the one place the original is
// still available.
var pkgDir = func() string {
	wd, err := os.Getwd()
	if err != nil {
		panic("cli tests: cannot determine the package directory: " + err.Error())
	}
	return wd
}()

func rawjsonSample(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(pkgDir, "..", "invoke", "testdata", "single-cached.rawjson"))
	if err != nil {
		t.Fatalf("read shared rawjson fixture: %v", err)
	}
	return string(b)
}

func seriesOf(t *testing.T, storeRoot, ctxRoot string) (*snapshot.Store, string) {
	t.Helper()
	abs, err := filepath.Abs(ctxRoot)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	st, err := snapshot.Open(storeRoot)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return st, snapshot.BuildID(abs, "Dockerfile", "", "")
}

// newestRecordOnDisk reads the most recent record written for the series,
// bypassing Store.Latest entirely.
//
// The distinction matters: Latest answers "what can serve as a baseline" and
// deliberately refuses a record from a failed build. A test asserting that a
// failed build still *wrote* its evidence has to look at the file, or it would
// be asserting the opposite of what it means.
func newestRecordOnDisk(t *testing.T, storeRoot, ctxRoot string) *snapshot.Snapshot {
	t.Helper()
	st, buildID := seriesOf(t, storeRoot, ctxRoot)
	metas, err := st.List(buildID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) == 0 {
		t.Fatal("no snapshot recorded")
	}
	body, err := os.ReadFile(metas[0].Path)
	if err != nil {
		t.Fatalf("read %s: %v", metas[0].Path, err)
	}
	var snap snapshot.Snapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		t.Fatalf("decode %s: %v", metas[0].Path, err)
	}
	return &snap
}

// baselineSnapshot is what the diff engine would actually get. It may be nil,
// which is the no_baseline case and a legitimate assertion.
func baselineSnapshot(t *testing.T, storeRoot, ctxRoot string) *snapshot.Snapshot {
	t.Helper()
	st, buildID := seriesOf(t, storeRoot, ctxRoot)
	snap, err := st.Latest(buildID)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	return snap
}

func runBuild(t *testing.T, proc invoke.Process, runner invoke.Runner, store, ctx string, extra ...string) string {
	t.Helper()
	out, err := runBuildErr(t, proc, runner, store, ctx, extra...)
	if err != nil {
		t.Fatalf("dcd build: %v\n%s", err, out)
	}
	return out
}

func runBuildErr(t *testing.T, proc invoke.Process, runner invoke.Runner, store, ctx string, extra ...string) (string, error) {
	t.Helper()
	root := newRoot(proc, runner)
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	args := append([]string{"--store", store, "build", ctx}, extra...)
	root.SetArgs(args)
	err := root.Execute()
	return buf.String(), err
}
