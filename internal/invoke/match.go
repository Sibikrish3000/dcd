package invoke

import (
	"fmt"

	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Match folds parsed rawjson vertices into a build's recorded stages, filling
// in each step's Observation, ObservedCached and DurationMS.
//
// The vertex name BuildKit emits carries a position, "[stage N/M]" — but N is
// not this step's index in dcd's own Steps list, because BuildKit's own
// per-stage numbering counts only instructions that occupy a real execution
// slot. Two kinds of instruction never do, confirmed against real BuildKit
// 0.36 output:
//
//   - A metadata-only instruction — CMD, ENTRYPOINT, ENV, LABEL, EXPOSE, USER,
//     VOLUME, STOPSIGNAL, SHELL, ARG, ONBUILD, HEALTHCHECK, MAINTAINER — is
//     folded directly into the image config. `FROM alpine\nENV X=Y\nRUN echo
//     hi` builds as "[1/2] FROM" then "[2/2] RUN": RUN is BuildKit's position
//     2, not dcd's raw position 3, and ENV contributes no slot at all
//     (testdata/interleaved-env.rawjson).
//   - A stage-rooted FROM (`FROM builder AS runtime`) inherits the producing
//     stage's already-materialized filesystem state, so there is no fresh
//     operation to slot in either — BuildKit does not even reserve a position
//     for it. `FROM alpine AS builder\nRUN one\nFROM builder AS
//     derived\nRUN two\nRUN three` gives `derived` a reported total of 2, not
//     3 (testdata/stage-rooted-from.rawjson): the FROM is invisible to
//     BuildKit's own count, exactly like a metadata-only instruction.
//
// Both are excluded from realPos, which computes the position BuildKit
// actually uses before any lookup happens. Naming these two exclusions is not
// the fragile part — the Dockerfile grammar's metadata directives and the
// "rooted on a stage" seam (visible directly in Edges, no guessing) are both
// stable, structural facts, not implementation trivia BuildKit could change
// without notice. The fragile move would be trusting the *count* that falls
// out of them blindly forever. It doesn't have to: every vertex already
// carries BuildKit's own reported Total for its stage, so realPos's
// prediction is checked against it before a single lookup happens
// (verifyPositions). A third, not-yet-known exclusion would make the two
// disagree, and a disagreement makes Match distrust position-based lookup for
// that stage entirely rather than risk attributing one step's real
// cached/duration data to a different line — the failure this file exists to
// prevent. The stage still gets a diagnosis: chain-based dedup first, an
// honest ObservedMissing after that, never a silent misattribution.
//
// A step with no matching vertex is not automatically "skipped" beyond that.
// Four things can explain a missing vertex without indicating anything wrong:
//
//   - The stage produced no vertices at all, because it is not in the target's
//     dependency graph. This is ObservedNotRun.
//   - The instruction is metadata-only, per above: ObservedMetadataOnly.
//   - The instruction is a stage-rooted FROM, per above: ObservedInherited.
//   - Another step elsewhere in the build has the identical Chain value, and
//     that step *does* have a vertex. Two steps sharing a chain hash are, by
//     construction, the same content-addressed operation over the same
//     inputs, so if BuildKit only emitted one vertex for that content, every
//     other occurrence was folded into it rather than genuinely missing. This
//     is ObservedDeduplicated: two stages sharing a base image is the common
//     example (testdata/multistage.rawjson — "[runtime 1/3] FROM
//     alpine:3.20" never appears at all), but the same fusion happens at any
//     position where two steps' full input history coincides —
//     testdata/shared-workdir.rawjson has a `WORKDIR /app` repeated in a
//     second stage sharing the same base, folded exactly the same way.
//
// Anything else — including every step in a stage whose position prediction
// verifyPositions has flagged as untrustworthy — is ObservedMissing: the
// stage clearly ran, this step is none of the above, and dcd's static step
// model has diverged from BuildKit's actual DAG for a reason dcd does not
// understand. That must surface as a Tier 3 condition, never as a silently
// absent finding — a real divergence hiding behind the same bit as an
// ordinary, explained absence is a bug that gets harder to find the longer it
// stays invisible.
//
// One more naming seam sits underneath all of this: dcd's own identity for an
// unnamed stage is empty (snapshot.Stage.Name == ""), but BuildKit's vertex
// prefix for one is not always empty. In a single-stage build there is no
// prefix at all — "[1/2] FROM alpine" — which is the case
// TestMatchOnASingleUnnamedStage pins. In a *multi*-stage build, an unnamed
// stage gets a synthesized "stage-<index>" prefix instead, confirmed against
// real BuildKit 0.36 output in testdata/unnamed-final-stage.rawjson — a very
// ordinary shape (a final, unnamed production stage) that was silently
// invisible before this fix: every real lookup for that stage missed, so the
// whole stage read as ObservedNotRun — "this never ran" — on the build where
// it was the actual target. vertexStageKey computes the key BuildKit itself
// would use, once, so every lookup in this function agrees with it.
func Match(stages []snapshot.Stage, edges []snapshot.Edge, vertices []Vertex) []snapshot.Stage {
	byPosition := map[stagePos]Vertex{}
	for _, v := range vertices {
		if v.Internal || v.Index == 0 {
			continue
		}
		byPosition[stagePos{v.Stage, v.Index}] = v
	}

	stageRootedFrom := stageRootedFromSteps(edges)

	out := make([]snapshot.Stage, len(stages))
	// realPos[i][j] is the position BuildKit's own numbering assigns to stage
	// i's step j — 1-based, counting only instructions that occupy a real
	// slot. 0 for a metadata-only or stage-rooted-FROM step, which occupies no
	// position at all.
	realPos := make([][]int, len(stages))
	stageRan := make([]bool, len(stages))
	multiStage := len(stages) > 1

	for i, s := range stages {
		out[i] = s
		out[i].Steps = append([]snapshot.Step(nil), s.Steps...)

		realPos[i] = make([]int, len(s.Steps))
		n := 0
		for j, step := range s.Steps {
			if metadataOnly[step.Instr] || stageRootedFrom[step.N] {
				continue
			}
			n++
			realPos[i][j] = n
		}
		key := vertexStageKey(s, multiStage)
		for _, pos := range realPos[i] {
			if pos == 0 {
				continue
			}
			if _, ok := byPosition[stagePos{key, pos}]; ok {
				stageRan[i] = true
				break
			}
		}
	}

	untrusted := verifyPositions(stages, realPos, byPosition, multiStage)
	chainToVertex := observedChains(stages, realPos, byPosition, multiStage)

	for i, s := range stages {
		key := vertexStageKey(s, multiStage)
		for j := range out[i].Steps {
			step := &out[i].Steps[j]

			if !stageRan[i] {
				step.Observation = snapshot.ObservedNotRun
				continue
			}

			if metadataOnly[step.Instr] {
				step.Observation = snapshot.ObservedMetadataOnly
				continue
			}
			if stageRootedFrom[step.N] {
				step.Observation = snapshot.ObservedInherited
				continue
			}

			if !untrusted[i] {
				if v, ok := byPosition[stagePos{key, realPos[i][j]}]; ok {
					step.Observation = snapshot.ObservedRan
					step.ObservedCached = v.Cached
					step.DurationMS = v.DurationMS
					continue
				}
			}

			if v, ok := chainToVertex[step.Chain]; ok {
				step.Observation = snapshot.ObservedDeduplicated
				step.ObservedCached = v.Cached
				step.DurationMS = v.DurationMS
				continue
			}

			step.Observation = snapshot.ObservedMissing
		}
	}
	return out
}

type stagePos struct {
	stage string
	index int
}

// stageRootedFromSteps is the set of build-wide step numbers that are a
// stage-rooted FROM (`FROM builder AS runtime`), read directly off the
// cross-stage edges record.Stages already computed — no new field, no
// guessing: Edge.Via == "FROM" is exactly this seam, and Edge.Step is the
// step number it lives on.
func stageRootedFromSteps(edges []snapshot.Edge) map[int]bool {
	out := map[int]bool{}
	for _, e := range edges {
		if e.Via == "FROM" {
			out[e.Step] = true
		}
	}
	return out
}

// vertexStageKey is the stage prefix BuildKit itself uses in a vertex name for
// s. A named stage's own name is always it. An unnamed stage's is empty only
// when it is the build's one and only stage; otherwise BuildKit disambiguates
// it from its siblings with "stage-<index>", 0-based, matching Stage.Index.
func vertexStageKey(s snapshot.Stage, multiStage bool) string {
	if s.Name != "" {
		return s.Name
	}
	if multiStage {
		return fmt.Sprintf("stage-%d", s.Index)
	}
	return ""
}

// verifyPositions checks realPos's prediction for each stage against
// BuildKit's own reported Total for that stage, and returns which stages
// disagree.
//
// This is the safety net for the exclusion list above being incomplete. The
// two named exclusions (metadata-only, stage-rooted FROM) are the only ones
// known today, but "known today" is not a guarantee BuildKit will never add a
// third kind of position-less instruction. If it does, realPos's predicted
// count for that stage will no longer match what BuildKit itself reports,
// and every vertex already carries that true count — no extra data needed.
// A caller that trusted the position lookup anyway could silently attribute
// one step's real cached/duration state to a different, adjacent line. A
// caller that doesn't is limited to an honest "missing" for the steps it
// cannot otherwise explain — worse information, but never wrong information.
func verifyPositions(stages []snapshot.Stage, realPos [][]int, byPosition map[stagePos]Vertex, multiStage bool) []bool {
	untrusted := make([]bool, len(stages))
	for i, s := range stages {
		predicted := 0
		for _, pos := range realPos[i] {
			if pos > predicted {
				predicted = pos
			}
		}
		key := vertexStageKey(s, multiStage)
		reported := -1
		for _, pos := range realPos[i] {
			if pos == 0 {
				continue
			}
			if v, ok := byPosition[stagePos{key, pos}]; ok {
				reported = v.Total
				break
			}
		}
		if reported >= 0 && reported != predicted {
			untrusted[i] = true
		}
	}
	return untrusted
}

// observedChains maps a chain value to the vertex BuildKit actually reported
// for it, for every step that has one. A later lookup miss on the same chain
// value is therefore a fold, not a divergence — see the ObservedDeduplicated
// case in Match's doc comment. First-writer-wins on a duplicate is arbitrary
// but harmless: every step sharing a chain value is, by definition, the same
// operation, so any of their vertices carries the same cached/duration state.
func observedChains(stages []snapshot.Stage, realPos [][]int, byPosition map[stagePos]Vertex, multiStage bool) map[string]Vertex {
	out := map[string]Vertex{}
	for i, s := range stages {
		key := vertexStageKey(s, multiStage)
		for j, step := range s.Steps {
			pos := realPos[i][j]
			if pos == 0 {
				continue
			}
			v, ok := byPosition[stagePos{key, pos}]
			if !ok {
				continue
			}
			if _, exists := out[step.Chain]; !exists {
				out[step.Chain] = v
			}
		}
	}
	return out
}

// metadataOnly are the instructions BuildKit folds directly into the image
// config, in every build, with no vertex of their own — see
// ObservedMetadataOnly. Confirmed against real BuildKit 0.36 output.
var metadataOnly = map[string]bool{
	"ARG":         true,
	"CMD":         true,
	"ENTRYPOINT":  true,
	"ENV":         true,
	"EXPOSE":      true,
	"HEALTHCHECK": true,
	"LABEL":       true,
	"MAINTAINER":  true,
	"ONBUILD":     true,
	"SHELL":       true,
	"STOPSIGNAL":  true,
	"USER":        true,
	"VOLUME":      true,
}
