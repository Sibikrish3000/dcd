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
	stages, edges := recordStages(t, multistageSource)
	vertices := parseFixture(t, "multistage.rawjson")

	got := Match(stages, edges, vertices)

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
	stages, edges := recordStages(t, src)

	// Vertices only for builder and runtime, as a --target=runtime build would
	// actually produce: "unrelated" is never entered.
	vertices := []Vertex{
		{Digest: "d1", Name: "[builder 1/2] FROM alpine:3.20", Index: 1, Total: 2, Stage: "builder"},
		{Digest: "d2", Name: "[builder 2/2] RUN echo build", Index: 2, Total: 2, Stage: "builder", Cached: true},
		{Digest: "d3", Name: "[runtime 2/2] COPY --from=builder /etc/hostname ./h", Index: 2, Total: 2, Stage: "runtime"},
	}

	got := Match(stages, edges, vertices)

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
	stages, edges := recordStages(t, src)

	// The vertex for step 3 ("RUN echo three") is missing, but steps 1 and 2
	// are present — the stage obviously ran, this is not a --target gap, and
	// builder's base is not shared with anything, so dedup cannot explain it.
	vertices := []Vertex{
		{Digest: "d1", Name: "[builder 1/4] FROM alpine:3.20", Index: 1, Total: 4, Stage: "builder", Cached: true},
		{Digest: "d2", Name: "[builder 2/4] RUN echo one", Index: 2, Total: 4, Stage: "builder", Cached: true},
		{Digest: "d3", Name: "[builder 3/4] RUN echo two", Index: 3, Total: 4, Stage: "builder"},
		// position 4 deliberately absent
	}

	got := Match(stages, edges, vertices)
	builder := findStage(t, got, "builder")

	if o := builder.Steps[0].Observation; o != snapshot.ObservedRan {
		t.Errorf("step 1 observation = %q, want ran", o)
	}
	if o := builder.Steps[3].Observation; o != snapshot.ObservedMissing {
		t.Errorf("step 4 observation = %q, want %q — a real model/DAG divergence must not read as ordinary", o, snapshot.ObservedMissing)
	}
}

// sharedWorkdirSource is the exact Dockerfile that produced
// testdata/shared-workdir.rawjson: two stages sharing alpine:3.20 and an
// identical WORKDIR /app, plus a CMD in runtime. Captured to check two things
// found by running a real build rather than by reading the code: BuildKit
// folds a repeated WORKDIR the same way it folds a repeated FROM, and CMD
// never gets a vertex at all, in any build.
const sharedWorkdirSource = `FROM alpine:3.20 AS builder
WORKDIR /app
RUN echo build > /app/out.txt

FROM alpine:3.20 AS runtime
WORKDIR /app
COPY --from=builder /app/out.txt ./out.txt
RUN cat out.txt
CMD ["cat", "out.txt"]
`

// TestMatchGeneralizesDedupBeyondFrom is the case that motivated moving the
// dedup rule from a FROM-only special case to a chain-value lookup: WORKDIR
// /app in runtime never has its own vertex, for the same reason runtime's own
// FROM doesn't — its full input history is byte-identical to builder's, so
// BuildKit folded the two. A FROM-only rule would have called this
// ObservedMissing and Tier 3 would report a "model diverged" finding on an
// extremely common Dockerfile shape.
func TestMatchGeneralizesDedupBeyondFrom(t *testing.T) {
	stages, edges := recordStages(t, sharedWorkdirSource)
	vertices := parseFixture(t, "shared-workdir.rawjson")

	got := Match(stages, edges, vertices)

	builder := findStage(t, got, "builder")
	builderWorkdir := builder.Steps[1]
	if builderWorkdir.Instr != "WORKDIR" {
		t.Fatalf("expected builder's second step to be WORKDIR, got %s", builderWorkdir.Instr)
	}
	if builderWorkdir.Observation != snapshot.ObservedRan {
		t.Fatalf("builder WORKDIR observation = %q, want ran (it has its own vertex in the fixture)",
			builderWorkdir.Observation)
	}

	runtime := findStage(t, got, "runtime")
	runtimeWorkdir := runtime.Steps[1]
	if runtimeWorkdir.Instr != "WORKDIR" {
		t.Fatalf("expected runtime's second step to be WORKDIR, got %s", runtimeWorkdir.Instr)
	}
	if runtimeWorkdir.Observation != snapshot.ObservedDeduplicated {
		t.Errorf("runtime WORKDIR observation = %q, want %q", runtimeWorkdir.Observation, snapshot.ObservedDeduplicated)
	}
	if runtimeWorkdir.ObservedCached != builderWorkdir.ObservedCached {
		t.Errorf("deduplicated WORKDIR's cached state (%v) does not match the vertex it borrowed from (%v)",
			runtimeWorkdir.ObservedCached, builderWorkdir.ObservedCached)
	}

	// The FROM case must still hold: this is a generalization, not a
	// replacement that happens to lose the original.
	if runtime.Steps[0].Observation != snapshot.ObservedDeduplicated {
		t.Errorf("runtime FROM observation = %q, want %q", runtime.Steps[0].Observation, snapshot.ObservedDeduplicated)
	}
}

// TestMatchClassifiesAMetadataOnlyInstruction is CMD in the same fixture: it
// never gets a vertex, in any build, which is not a divergence and must never
// read as one. Before this classification existed, this was ObservedMissing —
// meaning nearly every real Dockerfile, almost none of which omit a CMD or
// ENTRYPOINT, produced a spurious "dcd's step model diverged" finding on every
// single build.
func TestMatchClassifiesAMetadataOnlyInstruction(t *testing.T) {
	stages, edges := recordStages(t, sharedWorkdirSource)
	vertices := parseFixture(t, "shared-workdir.rawjson")

	got := Match(stages, edges, vertices)

	runtime := findStage(t, got, "runtime")
	cmd := runtime.Steps[len(runtime.Steps)-1]
	if cmd.Instr != "CMD" {
		t.Fatalf("expected runtime's last step to be CMD, got %s", cmd.Instr)
	}
	if cmd.Observation != snapshot.ObservedMetadataOnly {
		t.Errorf("CMD observation = %q, want %q", cmd.Observation, snapshot.ObservedMetadataOnly)
	}
	if cmd.ObservedCached {
		t.Errorf("CMD has no vertex to have hit; ObservedCached must stay false, got true")
	}
}

// TestMetadataOnlyInstructionsAreNeverGenuinelyMissing is the direct guard on
// the false-positive: every listed instruction, unmatched, in a stage that
// clearly ran, must classify as ObservedMetadataOnly and never fall through to
// ObservedMissing.
func TestMetadataOnlyInstructionsAreNeverGenuinelyMissing(t *testing.T) {
	src := "FROM alpine:3.20\n" +
		"ARG FOO=bar\n" +
		"ENV NODE_ENV=production\n" +
		"LABEL maintainer=\"x\"\n" +
		"EXPOSE 8080\n" +
		"USER nobody\n" +
		"VOLUME /data\n" +
		"STOPSIGNAL SIGTERM\n" +
		"SHELL [\"/bin/sh\", \"-c\"]\n" +
		"RUN echo hi\n" +
		"ENTRYPOINT [\"cat\"]\n" +
		"CMD [\"/tmp/x\"]\n"
	stages, edges := recordStages(t, src)

	// Only FROM and RUN get vertices, matching what a real build of this
	// exact shape produced (see capture note above).
	vertices := []Vertex{
		{Digest: "d1", Name: "[1/2] FROM alpine:3.20", Index: 1, Total: 2, Stage: "", Cached: true},
		{Digest: "d2", Name: "[2/2] RUN echo hi", Index: 2, Total: 2, Stage: ""},
	}
	got := Match(stages, edges, vertices)

	for _, s := range got[0].Steps {
		switch s.Instr {
		case "FROM", "RUN":
			if s.Observation != snapshot.ObservedRan {
				t.Errorf("%s observation = %q, want ran", s.Instr, s.Observation)
			}
		default:
			if s.Observation != snapshot.ObservedMetadataOnly {
				t.Errorf("%s observation = %q, want %q", s.Instr, s.Observation, snapshot.ObservedMetadataOnly)
			}
		}
	}
}

// TestMatchAlignsPositionsAcrossAnInterleavedMetadataInstruction is the
// regression this whole rewrite exists for, and it was found only by running
// a real build: `ENV FOO=bar` between FROM and the first RUN. BuildKit's own
// numbering never reserves a slot for ENV at all — the real capture in
// testdata/interleaved-env.rawjson shows "[2/4] RUN echo hi" immediately after
// "[1/4] FROM", with a total of 4 (FROM, RUN, COPY, RUN — ENV contributes
// nothing to the count). dcd's own step list, by contrast, numbers ENV as
// position 2 and the first RUN as position 3.
//
// Position-matching on dcd's raw index against BuildKit's own number would
// look up stagePos{"", 3} for that RUN and find nothing there — not a
// cosmetic mislabel but silently wrong data: the RUN would read as
// ObservedMissing (or worse, could pick up whatever vertex BuildKit happened
// to report at position 3, which is really COPY's). Every step after the
// first metadata-only instruction in a stage would misalign this way — and an
// ENV or ARG before a RUN is an extremely ordinary Dockerfile shape, not an
// edge case.
func TestMatchAlignsPositionsAcrossAnInterleavedMetadataInstruction(t *testing.T) {
	src := "FROM alpine:3.20\nENV FOO=bar\nRUN echo hi > /tmp/x\nCOPY Dockerfile /tmp/df\nRUN echo two > /tmp/y\n"
	stages, edges := recordStages(t, src)
	vertices := parseFixture(t, "interleaved-env.rawjson")

	got := Match(stages, edges, vertices)
	steps := got[0].Steps

	want := []struct {
		instr string
		obs   snapshot.Observation
	}{
		{"FROM", snapshot.ObservedRan},
		{"ENV", snapshot.ObservedMetadataOnly},
		{"RUN", snapshot.ObservedRan},
		{"COPY", snapshot.ObservedRan},
		{"RUN", snapshot.ObservedRan},
	}
	if len(steps) != len(want) {
		t.Fatalf("got %d steps, want %d", len(steps), len(want))
	}
	for i, w := range want {
		if steps[i].Instr != w.instr {
			t.Fatalf("step %d instr = %q, want %q", i+1, steps[i].Instr, w.instr)
		}
		if steps[i].Observation != w.obs {
			t.Errorf("step %d (%s %q) observation = %q, want %q — a real vertex exists at this "+
				"BuildKit position and dcd's raw index must not be matched against it directly",
				i+1, w.instr, steps[i].Text, steps[i].Observation, w.obs)
		}
	}

	// The two RUNs must not be swapped with each other or with COPY: each
	// must carry the duration BuildKit actually reported for that exact line,
	// not for whichever line happened to land on the same raw index.
	firstRun, copyStep, secondRun := steps[2], steps[3], steps[4]
	if firstRun.DurationMS == 0 || copyStep.DurationMS == 0 || secondRun.DurationMS == 0 {
		t.Fatalf("expected all three real steps to carry a nonzero duration from the fixture: "+
			"run1=%d copy=%d run2=%d", firstRun.DurationMS, copyStep.DurationMS, secondRun.DurationMS)
	}
}

// unnamedFinalStageSource is the exact Dockerfile that produced
// testdata/unnamed-final-stage.rawjson: a named builder feeding an unnamed
// final stage, real captured output showing BuildKit prefixes that final
// stage's vertices "stage-1" — a synthesized name dcd's own Stage.Name (empty
// for an unnamed stage) does not carry at all.
const unnamedFinalStageSource = `FROM alpine:3.20 AS builder
RUN echo build > /app/out.txt

FROM alpine:3.20
COPY --from=builder /app/out.txt ./out.txt
RUN cat out.txt
`

// TestMatchFindsAnUnnamedNonFirstStagesVertices is the regression this fixture
// exists for, and it is severe: before vertexStageKey existed, every lookup
// for the second stage used the empty string as its key, never matched
// anything (BuildKit's real prefix is "stage-1", not ""), and the entire
// stage read as ObservedNotRun — "this never ran" — on the exact build where
// it was the actual target. A final, unnamed production stage is an ordinary
// Dockerfile shape, not a rare one, so this made dcd blind to real cache
// status for a very common case.
func TestMatchFindsAnUnnamedNonFirstStagesVertices(t *testing.T) {
	stages, edges := recordStages(t, unnamedFinalStageSource)
	vertices := parseFixture(t, "unnamed-final-stage.rawjson")

	got := Match(stages, edges, vertices)
	if len(got) != 2 {
		t.Fatalf("got %d stages, want 2", len(got))
	}
	final := got[1]
	if final.Name != "" {
		t.Fatalf("expected the second stage to be unnamed, got %q", final.Name)
	}

	// FROM is deduplicated with builder's (same base, same chain) — the two
	// fixes compose. COPY and RUN both have their own real vertices.
	if final.Steps[0].Observation != snapshot.ObservedDeduplicated {
		t.Errorf("unnamed stage's FROM = %q, want %q", final.Steps[0].Observation, snapshot.ObservedDeduplicated)
	}
	for i, want := range []string{"COPY", "RUN"} {
		s := final.Steps[i+1]
		if s.Instr != want {
			t.Fatalf("step %d instr = %q, want %q", i+2, s.Instr, want)
		}
		if s.Observation != snapshot.ObservedRan {
			t.Errorf("unnamed stage's %s observation = %q, want ran — its real vertex "+
				"(prefixed \"stage-1\" by BuildKit) must not read as never having run",
				want, s.Observation)
		}
	}
}

// TestASingleUnnamedStageStillHasNoPrefix guards the boundary vertexStageKey
// has to respect: a build with only *one* stage gets vertex names with no
// stage prefix at all, and "stage-0" must never be invented for it.
func TestASingleUnnamedStageStillHasNoPrefix(t *testing.T) {
	stages, edges := recordStages(t, "FROM alpine:3.20\nRUN echo hi\n")
	vertices := []Vertex{
		{Digest: "d1", Name: "[1/2] FROM alpine:3.20", Index: 1, Total: 2, Stage: "", Cached: true},
		{Digest: "d2", Name: "[2/2] RUN echo hi", Index: 2, Total: 2, Stage: ""},
	}
	got := Match(stages, edges, vertices)
	for i, s := range got[0].Steps {
		if s.Observation != snapshot.ObservedRan {
			t.Errorf("step %d observation = %q, want ran", i+1, s.Observation)
		}
	}
}

// stageRootedFromSource is the exact Dockerfile that produced
// testdata/stage-rooted-from.rawjson: `derived`'s FROM names another stage,
// not an image. Real captured output shows `derived`'s reported total as 2,
// not 3 — the FROM occupies no position slot at all, the same as a
// metadata-only instruction, but for a structurally different reason (its
// content already exists from having built `builder`, not because it is a
// config-only directive).
const stageRootedFromSource = `FROM alpine:3.20 AS builder
RUN echo build > /app/out.txt

FROM builder AS derived
RUN mkdir -p /app/dep
RUN cat /app/out.txt
`

// TestMatchClassifiesAStageRootedFrom is the fourth position-prediction
// surprise found by running dcd against real repositories, and the one that
// motivated deriving the exclusion from Edges (already computed by
// record.Stages) rather than adding a fourth ad hoc rule. Before this
// existed, `derived`'s FROM predicted position 1 in dcd's own numbering,
// silently colliding with the vertex that really belongs to "RUN mkdir -p
// /app/dep" — the FROM would borrow that RUN's cached/duration data, and the
// RUN itself would then read as missing. Every step downstream of a
// stage-rooted FROM was misaligned by exactly one position.
func TestMatchClassifiesAStageRootedFrom(t *testing.T) {
	stages, edges := recordStages(t, stageRootedFromSource)
	vertices := parseFixture(t, "stage-rooted-from.rawjson")

	got := Match(stages, edges, vertices)
	derived := findStage(t, got, "derived")

	from := derived.Steps[0]
	if from.Instr != "FROM" {
		t.Fatalf("expected derived's first step to be FROM, got %s", from.Instr)
	}
	if from.Observation != snapshot.ObservedInherited {
		t.Errorf("stage-rooted FROM observation = %q, want %q", from.Observation, snapshot.ObservedInherited)
	}
	if from.ObservedCached {
		t.Error("a stage-rooted FROM has no vertex to have hit; ObservedCached must stay false")
	}

	mkdir := derived.Steps[1]
	if mkdir.Instr != "RUN" || mkdir.Text != "RUN mkdir -p /app/dep" {
		t.Fatalf("expected derived's second step to be the mkdir RUN, got %s %q", mkdir.Instr, mkdir.Text)
	}
	if mkdir.Observation != snapshot.ObservedRan {
		t.Errorf("mkdir RUN observation = %q, want ran — its real vertex must not be borrowed by the "+
			"FROM ahead of it", mkdir.Observation)
	}

	cat := derived.Steps[2]
	if cat.Instr != "RUN" || cat.Text != "RUN cat /app/out.txt" {
		t.Fatalf("expected derived's third step to be the cat RUN, got %s %q", cat.Instr, cat.Text)
	}
	if cat.Observation != snapshot.ObservedRan {
		t.Errorf("cat RUN observation = %q, want ran", cat.Observation)
	}
}

// TestVerifyPositionsDistrustsAStageWhoseCountDisagrees is the safety net for
// every exclusion list above being incomplete. It simulates a hypothetical
// third kind of position-less instruction that neither metadataOnly nor
// stageRootedFromSteps knows about: dcd predicts 3 real steps for the stage,
// but the vertex data (Total: 2, as an unknown BuildKit behavior might
// report) says otherwise. Match must not trust position-based lookup for
// that stage at all — every step must fall back to chain-dedup or an honest
// ObservedMissing, never a value silently borrowed from the wrong line.
func TestVerifyPositionsDistrustsAStageWhoseCountDisagrees(t *testing.T) {
	stages, edges := recordStages(t, "FROM alpine:3.20\nRUN echo one\nRUN echo two\n")

	// BuildKit (hypothetically) reports only 2 real slots for this stage, but
	// dcd's own model predicts 3 (FROM + 2 RUNs, none excluded). The vertex
	// for "echo two" claims to be at position 2 with Total 2 — position 2 is
	// where dcd would expect "echo one", not "echo two".
	vertices := []Vertex{
		{Digest: "d1", Name: "[1/2] FROM alpine:3.20", Index: 1, Total: 2, Stage: "", Cached: true},
		{Digest: "d2", Name: "[2/2] RUN echo two", Index: 2, Total: 2, Stage: "", DurationMS: 999},
	}

	got := Match(stages, edges, vertices)
	steps := got[0].Steps

	// The FROM must not claim the vertex at position 1 as if the count
	// agreed — with the mismatch flagged, direct position lookup is skipped
	// for the whole stage.
	if steps[0].Observation == snapshot.ObservedRan {
		t.Error("FROM was matched by position despite the stage's reported total disagreeing with " +
			"dcd's prediction — the safety net did not engage")
	}
	// Neither RUN may silently borrow the vertex meant for a different line.
	for i, s := range steps[1:] {
		if s.Observation == snapshot.ObservedRan && s.DurationMS == 999 {
			t.Errorf("step %d borrowed the mismatched vertex's data (999ms) instead of being left "+
				"unmatched", i+2)
		}
	}
}

// TestMatchOnASingleUnnamedStage covers the no-stage-name case: vertex names
// carry no stage prefix at all, and Step.Stage is "".
func TestMatchOnASingleUnnamedStage(t *testing.T) {
	stages, edges := recordStages(t, "FROM alpine:3.20\nRUN echo hi\n")
	vertices := []Vertex{
		{Digest: "d1", Name: "[1/2] FROM alpine:3.20", Index: 1, Total: 2, Stage: ""},
		{Digest: "d2", Name: "[2/2] RUN echo hi", Index: 2, Total: 2, Stage: "", Cached: true, DurationMS: 12},
	}

	got := Match(stages, edges, vertices)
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
	stages, edges := recordStages(t, "FROM alpine:3.20\nRUN echo hi\n")
	before := stages[0].Steps[1].Observation

	_ = Match(stages, edges, nil)

	if stages[0].Steps[1].Observation != before {
		t.Error("Match mutated the input stages")
	}
}

// --- helpers -------------------------------------------------------------

func recordStages(t *testing.T, src string) ([]snapshot.Stage, []snapshot.Edge) {
	t.Helper()
	f, err := dockerfile.Parse([]byte(src), dockerfile.ParseOptions{Path: "Dockerfile"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	stages, edges, err := record.Stages(f, nil, func(_ *dockerfile.Stage, ins *dockerfile.Instruction) (*snapshot.Fileset, error) {
		return nil, nil
	})
	if err != nil {
		t.Fatalf("record.Stages: %v", err)
	}
	return stages, edges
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
