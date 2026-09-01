package diff

import (
	"fmt"
	"sort"

	"github.com/sibikrish3000/dcd/internal/model"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Tier 2 is the multi-root DAG walk in roots.go, turned into findings.
//
// It claims every stage whose ChainFinal moved — including the pure-collateral
// ones with no local cause of their own, which are fully explained by their
// producer. That is what stops Tier 3 from firing on a stage whose miss Tier 2
// has already accounted for: "chain identical but not cached" is only a
// question for a stage whose chain is in fact identical.

// evalTier2 runs the root walk over the stages no earlier tier has claimed.
func evalTier2(p *pass) tierResult {
	if p.base == nil {
		return tierResult{}
	}
	rs := findRootsExcluding(p.base, p.cur, p.claimedSet())
	p.roots = rs.Roots

	res := tierResult{Anomalies: rs.Anomalies}
	for _, sd := range rs.Stages {
		if sd.Diverged {
			res.Claimed = append(res.Claimed, sd.Stage)
		}
	}
	for i := range rs.Roots {
		p.rootSteps[rs.Roots[i].Current.N] = true
		res.Findings = append(res.Findings, p.rootFinding(rs.Roots[i]))
	}
	for _, sd := range rs.Stages {
		switch {
		case sd.Added:
			res.Findings = append(res.Findings, p.stageAddedFinding(sd))
		case sd.Diverged && len(sd.Local) == 0 && len(sd.Upstream) == 0 && len(sd.Contradicted) == 0:
			res.Findings = append(res.Findings, p.unexplainedDivergenceFinding(sd))
		}
		for _, c := range sd.Contradicted {
			res.Findings = append(res.Findings, p.cacheHitDespiteDivergenceFinding(c))
		}
	}
	return res
}

// cacheHitDespiteDivergenceFinding is Tier 2's own honesty gate, the mirror
// image of Tier 3's "chain identical, yet missed" backstop: a step whose
// tracked inputs changed, per the baseline, that BuildKit nonetheless served
// from cache in this build.
//
// It is Info severity and excluded from isRootRule on purpose — it is never
// counted toward Verdict.Roots or a cache_invalidated verdict, and
// Impact.WastedMS is always 0, because nothing was wasted. Reporting this as
// a bust ("Cache broke at step N") would contradict the very report it sits
// in: the build's own Build.WastedMS and this step's own CACHED status are
// both right there, and a reader who checks either one finds the "root
// cause" line was confidently wrong. The tracked-input change is still real
// and still worth a sentence — a shared --cache-from, a branch switched back
// and forth, or a chain input dcd weighs more strictly than BuildKit's actual
// key are the ordinary explanations — which is why this is reported at all
// rather than silently dropped.
func (p *pass) cacheHitDespiteDivergenceFinding(c localCause) model.Finding {
	title, detail, evidence := p.causeEvidence(c)
	detail += " BuildKit served this step from cache anyway, so nothing was wasted here: this is " +
		"informational, not a diagnosis of broken caching."
	return model.Finding{
		Rule:       "cache_hit_despite_divergence",
		Tier:       2,
		Severity:   model.SeverityInfo,
		Confidence: model.Likely,
		Title:      title,
		Detail:     detail,
		Location:   p.stepLocation(c.Stage, c.Current),
		Evidence:   evidence,
		Impact:     model.Impact{Steps: []int{c.Current.N}, WastedMS: 0},
	}
}

// unexplainedDivergenceFinding is the honesty backstop for the one case the
// classification cannot account for: a stage whose chain moved while none of
// its own inputs did and no producer it consumes moved either.
//
// Every known cause of this is caught earlier — a moved base digest by Tier 1,
// an incomparable baseline by Tier 0's provenance gap — so reaching here means
// dcd's own model has a hole in it. Without this finding such a stage produces
// no output at all: it is claimed as collateral, contributes no root, and the
// verdict falls through to `fully_cached` on a build that rebuilt. Reporting a
// gap dcd cannot explain is the whole point of having a tier system that
// refuses to invent reasons.
func (p *pass) unexplainedDivergenceFinding(sd stageDiff) model.Finding {
	steps, wasted := p.missedInStages([]string{sd.Stage})
	return model.Finding{
		Rule:       "unexplained_divergence",
		Tier:       2,
		Severity:   model.SeverityWarning,
		Confidence: model.Likely,
		Title:      fmt.Sprintf("stage %s changed for a reason dcd cannot name", sd.Stage),
		Detail: fmt.Sprintf("Stage %s has a different chain hash than the baseline, but none of its "+
			"instructions, context files or build args changed and no stage it reads from moved either. "+
			"dcd will not guess: this is a gap in its own model rather than something in your Dockerfile, "+
			"and the evidence is the chain hash itself.", sd.Stage),
		Location: p.fromLocation(sd.Stage),
		Evidence: model.Evidence{
			Kind: model.EvStatic, Key: "chain_final",
			Before: strPtr(p.baseChainFinal(sd.Stage)),
			After:  strPtr(p.curChainFinal(sd.Stage)),
			Note:   "chain moved with no local cause and no upstream producer to attribute it to",
		},
		Impact: model.Impact{Steps: steps, WastedMS: wasted},
	}
}

func (p *pass) baseChainFinal(stage string) string {
	if s, ok := indexStages(p.base)[stage]; ok {
		return s.ChainFinal
	}
	return ""
}

func (p *pass) curChainFinal(stage string) string {
	if s, ok := p.stages[stage]; ok {
		return s.ChainFinal
	}
	return ""
}

// rootFinding renders one local cause. Every local cause becomes a finding,
// not only the first per stage: a secondary root is a real, separately
// actionable bust, and its counterfactual waste is what it will cost the
// moment the primary ahead of it is fixed.
func (p *pass) rootFinding(c localCause) model.Finding {
	title, detail, evidence := p.causeEvidence(c)
	if !c.Primary {
		detail += " This is a second, independent break in the same stage: fixing the one above it " +
			"will not fix this one, and the time attributed here is what it costs once that happens."
	}
	return model.Finding{
		Rule:       "cache_invalidated",
		Tier:       2,
		Severity:   model.SeverityError,
		Confidence: model.Certain,
		Title:      title,
		Detail:     detail,
		Location:   p.stepLocation(c.Stage, c.Current),
		Evidence:   evidence,
		Impact:     model.Impact{Steps: c.Steps, WastedMS: c.WastedMS},
	}
}

// causeEvidence renders the title, detail and evidence shared by every
// consumer of a localCause — a real root (rootFinding, Error severity, the
// counterfactual Impact attributeWaste computed) and a contradicted one
// (cacheHitDespiteDivergenceFinding, Info severity, no waste) both describe
// the *same underlying change*; only the verdict drawn from it differs.
func (p *pass) causeEvidence(c localCause) (string, string, model.Evidence) {
	switch c.Kind {
	case causeShape:
		return p.shapeEvidence(c)
	case causeFileset:
		return p.filesetEvidence(c)
	default:
		return p.normEvidence(c)
	}
}

// normEvidence explains a step whose normalized instruction text moved.
//
// The interesting case is the one where the *written* text did not change: Norm
// is post-ARG-expansion, so `COPY $DIR .` with a different --build-arg DIR is a
// genuine key change with an identical line in the file. Blaming the
// instruction there would be technically true and useless. ArgsUsed exists
// precisely so the build arg can be named instead.
func (p *pass) normEvidence(c localCause) (string, string, model.Evidence) {
	if c.Base.Text == c.Current.Text {
		if ev, key, ok := p.argEvidence(c.Current); ok {
			return fmt.Sprintf("build arg %s changed", key),
				fmt.Sprintf("Build arg %s changed, and step %d is in its scope. The instruction text is "+
					"identical — it is the expanded value that moved, so this step and everything after it "+
					"in stage %s rebuilt.", key, c.Current.N, c.Stage),
				ev
		}
	}
	return fmt.Sprintf("step %d's instruction changed", c.Current.N),
		fmt.Sprintf("The instruction at step %d changed, so its cache key and every key after it in "+
			"stage %s changed with it.", c.Current.N, c.Stage),
		model.Evidence{
			Kind:   model.EvInstructionText,
			Key:    c.Current.Instr,
			Before: strPtr(c.Base.Text),
			After:  strPtr(c.Current.Text),
		}
}

// argEvidence names the in-scope build arg whose value moved.
//
// A redacted value is invisible here by design: both sides read «redacted», so
// they compare equal and this returns false rather than naming a credential
// whose change it cannot actually see. The caller falls back to the
// instruction, which is a weaker answer but never a wrong one.
func (p *pass) argEvidence(step snapshot.Step) (model.Evidence, string, bool) {
	keys := append([]string(nil), step.ArgsUsed...)
	sort.Strings(keys)
	for _, k := range keys {
		was, now := p.base.Env.BuildArgs[k], p.cur.Env.BuildArgs[k]
		if was == now {
			continue
		}
		return model.Evidence{
			Kind: model.EvBuildArg, Key: k,
			Before: strPtr(was), After: strPtr(now),
		}, k, true
	}
	return model.Evidence{}, "", false
}

func (p *pass) filesetEvidence(c localCause) (string, string, model.Evidence) {
	changes, complete, total, buildOutput := p.filesetChanges(c.Base.Fileset, c.Current.Fileset)
	ev := model.Evidence{
		Kind:               model.EvFileset,
		Key:                c.Current.Instr,
		Files:              changes,
		Changed:            total,
		Total:              filesetCount(c.Current.Fileset),
		BuildOutputChanged: buildOutput,
	}

	detail := fmt.Sprintf("The files step %d sends changed, so it rebuilt and so did every step after "+
		"it in stage %s.", c.Current.N, c.Stage)
	if buildOutput > 0 {
		detail += fmt.Sprintf(" %d of the %d changed paths are build artifacts that do not belong "+
			"in the image at all; excluding them would have kept this step cached.", buildOutput, total)
	}
	if !complete {
		// EntryCap truncated one side's stored entry list, so the named files
		// are a sample of a set dcd hashed in full. Saying "3 files changed"
		// off a sample would be a number dcd cannot stand behind.
		detail += " The file list stored with these snapshots was truncated, so the paths below are a " +
			"sample rather than the complete set of changes."
		ev.Changed = 0
	}
	return fmt.Sprintf("step %d's build context changed", c.Current.N), detail, ev
}

func (p *pass) shapeEvidence(c localCause) (string, string, model.Evidence) {
	if c.Base.Instr == "" {
		return fmt.Sprintf("step %d is a new instruction", c.Current.N),
			fmt.Sprintf("Stage %s has an instruction at position %d that the baseline does not, so every "+
				"key from there on is new.", c.Stage, c.StepIdx+1),
			model.Evidence{
				Kind: model.EvInstructionText, Key: c.Current.Instr,
				After: strPtr(c.Current.Text),
			}
	}
	return fmt.Sprintf("stage %s was edited at step %d", c.Stage, c.Current.N),
		fmt.Sprintf("Position %d of stage %s held a %s in the baseline and holds a %s now, so an "+
			"instruction was inserted, removed or retyped. dcd stops comparing this stage here: past a "+
			"structural change the two step lists describe different instructions, and comparing them "+
			"pairwise would report a cause at every remaining position.",
			c.StepIdx+1, c.Stage, c.Base.Instr, c.Current.Instr),
		model.Evidence{
			Kind: model.EvInstructionText, Key: c.Current.Instr,
			Before: strPtr(c.Base.Text), After: strPtr(c.Current.Text),
		}
}

func (p *pass) stageAddedFinding(sd stageDiff) model.Finding {
	steps, wasted := p.missedInStages([]string{sd.Stage})
	return model.Finding{
		Rule:       "stage_added",
		Tier:       2,
		Severity:   model.SeverityWarning,
		Confidence: model.Certain,
		Title:      fmt.Sprintf("stage %s is new since the baseline", sd.Stage),
		Detail: fmt.Sprintf("Stage %s did not exist in the baseline, so it has no history to be "+
			"cached against and every step in it necessarily ran.", sd.Stage),
		Location: p.fromLocation(sd.Stage),
		Evidence: model.Evidence{Kind: model.EvInstructionText, Key: "FROM"},
		Impact:   model.Impact{Steps: steps, WastedMS: wasted},
	}
}
