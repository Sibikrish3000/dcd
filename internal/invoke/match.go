package invoke

import "github.com/sibikrish3000/dcd/internal/snapshot"

// Match folds parsed rawjson vertices into a build's recorded stages, filling
// in each step's Observation, ObservedCached and DurationMS.
//
// A step with no matching vertex is not automatically "skipped". Two things
// can explain a missing vertex without indicating anything wrong:
//
//   - The stage produced no vertices at all, because it is not in the target's
//     dependency graph. This is ObservedNotRun.
//   - The step is a FROM whose stage shares an identical base image with
//     another stage, so BuildKit unified the two into a single vertex and
//     names it after whichever stage it first encountered. This is
//     ObservedDeduplicated, and is the case verified against real BuildKit
//     0.32 output in testdata/multistage.rawjson: "[runtime 1/3] FROM
//     alpine:3.20" never appears at all — the digest instead surfaces only as
//     "[builder 1/4] FROM alpine:3.20", reused as an input to runtime's COPY.
//
// Anything else is ObservedMissing: the stage clearly ran, this step is not
// the shared-base case, and dcd's static step model has diverged from
// BuildKit's actual DAG for a reason dcd does not understand. That must
// surface as a Tier 3 condition, never as a silently absent finding — a real
// divergence hiding behind the same bit as an ordinary short-circuited stage
// is a bug that gets harder to find the longer it stays invisible.
func Match(stages []snapshot.Stage, vertices []Vertex) []snapshot.Stage {
	byPosition := map[stagePos]Vertex{}
	for _, v := range vertices {
		if v.Internal || v.Index == 0 {
			continue
		}
		byPosition[stagePos{v.Stage, v.Index}] = v
	}

	out := make([]snapshot.Stage, len(stages))
	stageRan := make([]bool, len(stages))
	for i, s := range stages {
		out[i] = s
		out[i].Steps = append([]snapshot.Step(nil), s.Steps...)
		for pos := 1; pos <= len(s.Steps); pos++ {
			if _, ok := byPosition[stagePos{s.Name, pos}]; ok {
				stageRan[i] = true
				break
			}
		}
	}

	sameBase := sharedBaseIndex(stages)

	for i, s := range stages {
		for j := range out[i].Steps {
			step := &out[i].Steps[j]
			pos := j + 1

			if v, ok := byPosition[stagePos{s.Name, pos}]; ok {
				step.Observation = snapshot.ObservedRan
				step.ObservedCached = v.Cached
				step.DurationMS = v.DurationMS
				continue
			}

			if !stageRan[i] {
				step.Observation = snapshot.ObservedNotRun
				continue
			}

			if pos == 1 && step.Instr == "FROM" {
				if donor, ok := sameBase[i]; ok {
					if v, ok := byPosition[stagePos{stages[donor].Name, 1}]; ok {
						step.Observation = snapshot.ObservedDeduplicated
						step.ObservedCached = v.Cached
						step.DurationMS = v.DurationMS
						continue
					}
				}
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

// sharedBaseIndex maps a stage's index to the index of an earlier stage with
// an identical resolved base, when one exists. "Identical" means the same
// digest when both are known, otherwise the same reference text — BuildKit
// unifies the FROM vertex either way, since an unresolved reference that
// matches textually resolves to the same image within one build.
func sharedBaseIndex(stages []snapshot.Stage) map[int]int {
	out := map[int]int{}
	seen := map[string]int{}
	for i, s := range stages {
		key := baseIdentity(s)
		if key == "" {
			continue
		}
		if donor, ok := seen[key]; ok {
			out[i] = donor
		} else {
			seen[key] = i
		}
	}
	return out
}

func baseIdentity(s snapshot.Stage) string {
	if len(s.Steps) == 0 || s.Steps[0].Instr != "FROM" {
		return ""
	}
	// Norm already carries the canonical, ARG-expanded FROM text, which is
	// exactly the string two stages must agree on for BuildKit to treat their
	// base as the same image.
	return s.Steps[0].Norm
}
