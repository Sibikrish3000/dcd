package invoke

import (
	"testing"

	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/record"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// multistageSource is the exact Dockerfile that produced
// testdata/multistage.rawjson — see the capture note in invoke_test.go. Both
// stages resolve to alpine:3.20, which is what made BuildKit unify their FROM
// vertices in the real capture.
const multistageSource = `FROM alpine:3.20 AS builder
WORKDIR /app
COPY src ./src
RUN echo build > /app/out.txt

FROM alpine:3.20 AS runtime
COPY --from=builder /app/out.txt ./out.txt
RUN cat out.txt
`

// TestMatchClassifiesTheRealSharedBaseDedup is the case this file exists for:
// runtime's FROM step has no vertex of its own in real captured BuildKit
// output, because both stages share alpine:3.20 and BuildKit only ever emits
// one vertex for it. That must read as ObservedDeduplicated, carrying the
// borrowed cached/duration state from builder's FROM — not as a silent
// "skipped", and not as ObservedMissing, which would mean something is wrong.
func TestMatchClassifiesTheRealSharedBaseDedup(t *testing.T) {
	stages := recordStages(t, multistageSource)
	vertices := parseFixture(t, "multistage.rawjson")

	got := Match(stages, vertices)

	runtime := findStage(t, got, "runtime")
	fromStep := runtime.Steps[0]
	if fromStep.Instr != "FROM" {
		t.Fatalf("expected runtime's first step to be FROM, got %s", fromStep.Instr)
	}
	if fromStep.Observation != snapshot.ObservedDeduplicated {
		t.Errorf("runtime FROM observation = %q, want %q", fromStep.Observation, snapshot.ObservedDeduplicated)
	}

	builder := findStage(t, got, "builder")
	builderFrom := builder.Steps[0]
	if builderFrom.Observation != snapshot.ObservedRan {
		t.Fatalf("builder FROM observation = %q, want ran (it has its own vertex in the fixture)", builderFrom.Observation)
	}
	if fromStep.ObservedCached != builderFrom.ObservedCached {
		t.Errorf("deduplicated step's cached state (%v) does not match the vertex it borrowed from (%v)",
			fromStep.ObservedCached, builderFrom.ObservedCached)
	}
	if fromStep.DurationMS != builderFrom.DurationMS {
		t.Errorf("deduplicated step's duration (%d) does not match the vertex it borrowed from (%d)",
			fromStep.DurationMS, builderFrom.DurationMS)
	}

	// Every other step in both stages has a real vertex in this fixture.
	for _, stageName := range []string{"builder", "runtime"} {
		stage := findStage(t, got, stageName)
		for i, s := range stage.Steps {
			if i == 0 && stageName == "runtime" {
				continue // the dedup case just checked
			}
			if s.Observation != snapshot.ObservedRan {
				t.Errorf("%s step %d (%s %s) observation = %q, want ran", stageName, i+1, s.Instr, s.Text, s.Observation)
			}
		}
	}
}

// TestMatchMarksAWholeStageNotRun covers --target: a stage the target does not
// depend on produces zero vertices, and every one of its steps must read as
// ObservedNotRun rather than ObservedMissing, since nothing about it is
// unexpected.
func TestMatchMarksAWholeStageNotRun(t *testing.T) {
	src := `FROM alpine:3.20 AS builder
RUN echo build

FROM alpine:3.20 AS unrelated
RUN echo never

FROM alpine:3.20 AS runtime
COPY --from=builder /etc/hostname ./h
`
	stages := recordStages(t, src)

	// Vertices only for builder and runtime, as a --target=runtime build would
	// actually produce: "unrelated" is never entered.
	vertices := []Vertex{
		{Digest: "d1", Name: "[builder 1/2] FROM alpine:3.20", Index: 1, Total: 2, Stage: "builder"},
		{Digest: "d2", Name: "[builder 2/2] RUN echo build", Index: 2, Total: 2, Stage: "builder", Cached: true},
		{Digest: "d3", Name: "[runtime 2/2] COPY --from=builder /etc/hostname ./h", Index: 2, Total: 2, Stage: "runtime"},
	}

	got := Match(stages, vertices)

	unrelated := findStage(t, got, "unrelated")
	for _, s := range unrelated.Steps {
		if s.Observation != snapshot.ObservedNotRun {
			t.Errorf("unrelated step %s observation = %q, want %q", s.Instr, s.Observation, snapshot.ObservedNotRun)
		}
	}

	// runtime's own FROM (position 1) has no vertex here either, but unlike
	// "unrelated" its stage clearly ran (the COPY at position 2 matched) and
	// it shares a base with builder — so it must be deduplicated, not missing
	// and not not_run.
	runtime := findStage(t, got, "runtime")
	if got := runtime.Steps[0].Observation; got != snapshot.ObservedDeduplicated {
		t.Errorf("runtime FROM observation = %q, want %q", got, snapshot.ObservedDeduplicated)
	}
}

// TestMatchFlagsAGenuineDivergenceAsMissing is the case the whole Observation
// split exists to preserve: a step in a stage that clearly ran, with no vertex,
// that is not the shared-base case. That must never look the same as a
// well-understood absence.
func TestMatchFlagsAGenuineDivergenceAsMissing(t *testing.T) {
	src := `FROM alpine:3.20 AS builder
RUN echo one
RUN echo two
RUN echo three
`
	stages := recordStages(t, src)

	// The vertex for step 3 ("RUN echo three") is missing, but steps 1 and 2
	// are present — the stage obviously ran, this is not a --target gap, and
	// builder's base is not shared with anything, so dedup cannot explain it.
	vertices := []Vertex{
		{Digest: "d1", Name: "[builder 1/4] FROM alpine:3.20", Index: 1, Total: 4, Stage: "builder", Cached: true},
		{Digest: "d2", Name: "[builder 2/4] RUN echo one", Index: 2, Total: 4, Stage: "builder", Cached: true},
		{Digest: "d3", Name: "[builder 3/4] RUN echo two", Index: 3, Total: 4, Stage: "builder"},
		// position 4 deliberately absent
	}

	got := Match(stages, vertices)
	builder := findStage(t, got, "builder")

	if o := builder.Steps[0].Observation; o != snapshot.ObservedRan {
		t.Errorf("step 1 observation = %q, want ran", o)
	}
	if o := builder.Steps[3].Observation; o != snapshot.ObservedMissing {
		t.Errorf("step 4 observation = %q, want %q — a real model/DAG divergence must not read as ordinary", o, snapshot.ObservedMissing)
	}
}

// TestMatchOnASingleUnnamedStage covers the no-stage-name case: vertex names
// carry no stage prefix at all, and Step.Stage is "".
func TestMatchOnASingleUnnamedStage(t *testing.T) {
	stages := recordStages(t, "FROM alpine:3.20\nRUN echo hi\n")
	vertices := []Vertex{
		{Digest: "d1", Name: "[1/2] FROM alpine:3.20", Index: 1, Total: 2, Stage: ""},
		{Digest: "d2", Name: "[2/2] RUN echo hi", Index: 2, Total: 2, Stage: "", Cached: true, DurationMS: 12},
	}

	got := Match(stages, vertices)
	if len(got) != 1 || len(got[0].Steps) != 2 {
		t.Fatalf("unexpected shape: %+v", got)
	}
	for i, s := range got[0].Steps {
		if s.Observation != snapshot.ObservedRan {
			t.Errorf("step %d observation = %q, want ran", i+1, s.Observation)
		}
	}
	if !got[0].Steps[1].ObservedCached || got[0].Steps[1].DurationMS != 12 {
		t.Errorf("step 2 = %+v, want cached=true duration=12", got[0].Steps[1])
	}
}

// TestMatchDoesNotMutateItsInput protects the caller: a diff engine comparing
// against a stored baseline must never have that baseline silently rewritten by
// the act of matching a later build against it.
func TestMatchDoesNotMutateItsInput(t *testing.T) {
	stages := recordStages(t, "FROM alpine:3.20\nRUN echo hi\n")
	before := stages[0].Steps[1].Observation

	_ = Match(stages, nil)

	if stages[0].Steps[1].Observation != before {
		t.Error("Match mutated the input stages")
	}
}

// --- helpers -------------------------------------------------------------

func recordStages(t *testing.T, src string) []snapshot.Stage {
	t.Helper()
	f, err := dockerfile.Parse([]byte(src), dockerfile.ParseOptions{Path: "Dockerfile"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	stages, _, err := record.Stages(f, nil, func(_ *dockerfile.Stage, ins *dockerfile.Instruction) (*snapshot.Fileset, error) {
		return nil, nil
	})
	if err != nil {
		t.Fatalf("record.Stages: %v", err)
	}
	return stages
}

func findStage(t *testing.T, stages []snapshot.Stage, name string) snapshot.Stage {
	t.Helper()
	for _, s := range stages {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("no stage named %q in %+v", name, stages)
	return snapshot.Stage{}
}
