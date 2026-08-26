package cli

import (
	"bytes"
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
}

func (f *fakeProcess) Start(name string, args []string, stdout, stderr io.Writer) (invoke.ProcessHandle, error) {
	f.started = true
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

	snap := latestSnapshot(t, store, ctx)
	if snap.Stages[0].ChainFinal == "" {
		t.Error("recorded snapshot has no chain")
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
	snap := latestSnapshot(t, store, ctx)
	if snap.Stages[0].ChainFinal == "" {
		t.Error("no snapshot recorded for a failed build; the evidence was discarded")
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
}

// --- helpers -------------------------------------------------------------

func rawjsonSample(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "invoke", "testdata", "single-cached.rawjson"))
	if err != nil {
		t.Fatalf("read shared rawjson fixture: %v", err)
	}
	return string(b)
}

func latestSnapshot(t *testing.T, storeRoot, ctxRoot string) *snapshot.Snapshot {
	t.Helper()
	abs, err := filepath.Abs(ctxRoot)
	if err != nil {
		t.Fatalf("abs: %v", err)
	}
	buildID := snapshot.BuildID(abs, "Dockerfile", "", "")
	st, err := snapshot.Open(storeRoot)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	snap, err := st.Latest(buildID)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if snap == nil {
		t.Fatal("no snapshot recorded")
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
