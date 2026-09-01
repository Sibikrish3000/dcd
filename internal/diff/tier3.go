package diff

import (
	"fmt"

	"github.com/sibikrish3000/dcd/internal/model"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Tier 3 is the tier that exists to stop dcd from lying.
//
// Every step reaching it has a cache key dcd computed as unchanged, and rebuilt
// anyway. dcd's chain hash is deliberately not BuildKit's cache key — the whole
// design rests on not reproducing it — so a disagreement here is expected
// occasionally and is not something to explain away. The rule is to say so and
// dump the evidence, never to reach back into Tier 2's vocabulary and invent a
// Dockerfile reason the model cannot actually support.
//
// It runs only on stages no earlier tier claimed, and only when per-step
// observation exists: "identical but not cached" is a claim about two things,
// and a degraded record has only one of them.

// evalTier3 reports steps that should have hit and did not.
func evalTier3(p *pass) tierResult {
	if p.base == nil || !p.observed {
		return tierResult{}
	}
	baseStages := indexStages(p.base)
	claimed := p.claimedSet()

	var res tierResult
	for i := range p.cur.Stages {
		curStage := &p.cur.Stages[i]
		id := stageIdentity(curStage)
		if claimed[id] {
			continue
		}
		baseStage, ok := baseStages[id]
		if !ok {
			continue // a new stage; Tier 2 owns it
		}

		unexplained, divergent := unexplainedSteps(baseStage, curStage)
		if len(unexplained) > 0 {
			res.Findings = append(res.Findings, p.unexplainedFinding(id, unexplained))
		}
		if len(divergent) > 0 {
			res.Findings = append(res.Findings, p.modelDivergenceFinding(id, divergent))
		}
	}
	return res
}

// unexplainedSteps splits a stage's steps into the two Tier 3 populations:
// steps whose chain is identical and which missed anyway, and steps BuildKit
// never emitted a vertex for at all.
//
// The two are not the same problem and must not share a finding. A missed step
// with an identical chain is a disagreement about a cache key. An
// ObservedMissing step is a disagreement about the *shape of the graph* —
// dcd's static step model and BuildKit's DAG have drifted — and it is the only
// signal that dcd's own accounting has gone wrong. Collapsing them would bury
// the second inside the first forever.
func unexplainedSteps(baseStage, curStage *snapshot.Stage) (unexplained, divergent []snapshot.Step) {
	for idx := range curStage.Steps {
		step := curStage.Steps[idx]
		if step.Observation == snapshot.ObservedMissing {
			divergent = append(divergent, step)
			continue
		}
		if idx >= len(baseStage.Steps) {
			continue
		}
		was := baseStage.Steps[idx]
		if was.Instr != step.Instr || was.Chain != step.Chain {
			continue
		}
		// missedCacheableWork, not a local predicate: Tier 3's premise is
		// "this could have been restored and was not", which is the same
		// question waste attribution asks. A FROM is excluded there and must
		// be excluded here, or every unchanged rebuild reports its FROM as an
		// unexplained miss.
		if missedCacheableWork(step) {
			unexplained = append(unexplained, step)
		}
	}
	return unexplained, divergent
}

func (p *pass) unexplainedFinding(stage string, steps []snapshot.Step) model.Finding {
	ns, wasted := stepNumbers(steps)
	return model.Finding{
		Rule:     "unexplained_miss",
		Tier:     3,
		Severity: model.SeverityWarning,
		// Likely, not Certain: this is a hypothesis about a disagreement, and
		// the spec reserves Certain for tiers whose evidence is deterministic.
		Confidence: model.Likely,
		Title:      fmt.Sprintf("%s in stage %s missed with no input change", plural(len(steps), "step", "steps"), stage),
		Detail: fmt.Sprintf(
			"Every input dcd tracks for %s is byte-identical to the baseline — instruction text, build "+
				"args in scope, context files, and the stages it reads — yet BuildKit rebuilt %s. dcd "+
				"computes its own chain hash and deliberately does not reproduce BuildKit's cache key, so "+
				"it will not invent a Dockerfile reason for this. The usual real causes are a cache entry "+
				"that expired or was evicted between the two builds, a different builder instance from the "+
				"one that wrote the cache, or an input BuildKit keys on that dcd does not model.",
			stepList(ns), oneOrThem(len(steps))),
		Location: p.stepLocation(stage, steps[0]),
		Evidence: model.Evidence{
			Kind:   model.EvStatic,
			Key:    "chain_identical",
			Before: strPtr(steps[0].Chain),
			After:  strPtr(steps[0].Chain),
			Note: fmt.Sprintf("chain hash unchanged at %s; observed cached=false with a %s baseline",
				shortHash(steps[0].Chain), baselineQuality(p.base)),
		},
		Impact: model.Impact{Steps: ns, WastedMS: wasted},
	}
}

// modelDivergenceFinding reports dcd's own accounting drifting from BuildKit's
// DAG. It is deliberately not a cache finding: nothing here says the build
// wasted time, only that dcd cannot fully account for what BuildKit did.
func (p *pass) modelDivergenceFinding(stage string, steps []snapshot.Step) model.Finding {
	ns, _ := stepNumbers(steps)
	return model.Finding{
		Rule:       "step_model_divergence",
		Tier:       3,
		Severity:   model.SeverityInfo,
		Confidence: model.Likely,
		Title:      fmt.Sprintf("dcd could not match %s in stage %s to a build step", plural(len(steps), "step", "steps"), stage),
		Detail: fmt.Sprintf(
			"Stage %s produced build output, but %s had no vertex of %s own and is not the shared-base "+
				"deduplication case dcd knows about. That means dcd's static step model and BuildKit's "+
				"DAG disagree about the shape of this build. It is reported rather than hidden because "+
				"it is the only signal that dcd's own step accounting has drifted — the cache numbers "+
				"for this stage may be incomplete.",
			stage, stepList(ns), possessive(len(steps))),
		Location: p.stepLocation(stage, steps[0]),
		Evidence: model.Evidence{
			Kind: model.EvStatic, Key: "observation",
			Note: fmt.Sprintf("observation=%s for %s", snapshot.ObservedMissing, stepList(ns)),
		},
		Impact: model.Impact{Steps: ns},
	}
}

func stepNumbers(steps []snapshot.Step) ([]int, int64) {
	ns := make([]int, 0, len(steps))
	var wasted int64
	for _, s := range steps {
		ns = append(ns, s.N)
		wasted += s.DurationMS
	}
	return ns, wasted
}

func baselineQuality(base *snapshot.Snapshot) string {
	if base.Degraded {
		return "degraded"
	}
	return "fully observed"
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}
