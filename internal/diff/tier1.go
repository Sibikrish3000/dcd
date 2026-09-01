package diff

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sibikrish3000/dcd/internal/model"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Tier 1 is the one cause that is nobody's fault: the base image's tag was
// republished, so the same Dockerfile now sits on different bytes. Every stage
// on that image rebuilds from its FROM onward, and no amount of reading the
// instructions will explain it — which is exactly why it is checked before
// Tier 2 rather than discovered by it.
//
// Grouping by ref, not by stage, is load-bearing here, and for a subtler
// reason than avoiding duplicate findings.
//
// When two stages share a base image, BuildKit emits exactly one FROM vertex
// for it and reuses that vertex as an input to the second stage's dependent
// step — the second stage's own FROM never appears under its own name at all
// (internal/invoke/testdata/multistage.rawjson is real captured output showing
// this; grep it for "runtime 1/3" and there is nothing there). Attribution
// therefore cannot follow observation: it has to follow the *ref*. A
// digest-keyed comparison that claimed only the stage whose vertex happened to
// be emitted would report `node:20` as busting `builder` while `runtime`
// showed up as unexplained collateral — and Tier 3 would then fire spuriously
// on a stage whose miss Tier 1 had already fully explained.
//
// The resolved digests themselves come from --metadata-file, which has no such
// gap: it lists provenance materials for the whole build regardless of vertex
// deduplication. So `Bases` carries a digest for every stage; it is the
// *claiming* that has to be group-wide.

// evalTier1 detects base images whose digest moved under an unchanged ref.
func evalTier1(p *pass) tierResult {
	if p.base == nil {
		return tierResult{}
	}

	curBases, curNote := basesByStage(p.cur)
	baseBases, baseNote := basesByStage(p.base)
	res := tierResult{Anomalies: nonEmpty(curNote, baseNote)}

	stageRefs := stageIdentitySet(p.cur)
	byRef := map[string][]string{}
	curDigest := map[string]string{}
	for id, b := range curBases {
		if !comparableImageBase(b, stageRefs) {
			continue
		}
		byRef[b.Ref] = append(byRef[b.Ref], id)
		curDigest[b.Ref] = b.Digest
	}
	baseDigest := map[string]string{}
	for _, b := range baseBases {
		if comparableImageBase(b, stageRefs) {
			baseDigest[b.Ref] = b.Digest
		}
	}

	refs := make([]string, 0, len(byRef))
	for ref := range byRef {
		refs = append(refs, ref)
	}
	sort.Strings(refs)

	for _, ref := range refs {
		// An absent baseline digest is a `dcd record` baseline, not a move;
		// Tier 0's provenance gap reports that once for the whole record
		// rather than once per base image.
		if was, now := baseDigest[ref], curDigest[ref]; was != "" && was != now {
			p.claimMovedRef(&res, ref, was, now, byRef[ref])
		}
	}
	return res
}

// claimMovedRef records one moved base image: the finding, the stages it
// explains, and the FROM steps that are its cause rather than its consequence.
func (p *pass) claimMovedRef(res *tierResult, ref, was, now string, stages []string) {
	sort.Strings(stages)
	claimed := p.claimWithDownstream(stages)
	res.Claimed = append(res.Claimed, claimed...)

	// The FROM step of each stage on this ref is the cause; everything after
	// it, in that stage and downstream, is consequence.
	for _, id := range stages {
		if s, ok := p.stages[id]; ok && len(s.Steps) > 0 {
			p.rootSteps[s.Steps[0].N] = true
		}
	}
	res.Findings = append(res.Findings, p.baseMovedFinding(ref, was, now, stages, claimed))
}

// comparableImageBase filters out the bases a digest comparison cannot say
// anything about: a stage rooted at another stage (whose "ref" is a stage
// name, not an image), a ref pinned by digest (which cannot move by
// definition), and a stage with no resolved digest on this side.
func comparableImageBase(b snapshot.Base, stageRefs map[string]bool) bool {
	return b.Ref != "" && !b.Pinned && !stageRefs[b.Ref] && b.Digest != ""
}

func (p *pass) baseMovedFinding(ref, was, now string, stages, claimed []string) model.Finding {
	where := "stage " + stages[0]
	if len(stages) > 1 {
		where = "stages " + strings.Join(stages, ", ")
	}
	detail := fmt.Sprintf(
		"%s was republished upstream: the tag is unchanged but it now resolves to a different image. "+
			"%s rebuilds from its FROM onward, and nothing in your Dockerfile caused it. "+
			"This is the expected cost of tracking a mutable tag; pinning by digest trades it against "+
			"picking up security updates automatically.",
		ref, capitalize(where))
	if len(claimed) > len(stages) {
		detail += fmt.Sprintf(" %d further stage(s) rebuilt as a consequence.", len(claimed)-len(stages))
	}

	steps, wasted := p.missedInStages(claimed)
	return model.Finding{
		Rule:       "base_image_moved",
		Tier:       1,
		Severity:   model.SeverityWarning,
		Confidence: model.Certain,
		Title:      fmt.Sprintf("base image %s moved upstream", ref),
		Detail:     detail,
		Location:   p.fromLocation(stages[0]),
		Evidence: model.Evidence{
			Kind: model.EvBaseDigest, Key: ref,
			Before: strPtr(was), After: strPtr(now),
		},
		Impact: model.Impact{Steps: steps, WastedMS: wasted},
	}
}

// fromLocation points at a stage's FROM line. Every stage records a FROM step
// first, so this is the line a reader would look at to see the moved ref.
func (p *pass) fromLocation(stage string) *model.Location {
	s, ok := p.stages[stage]
	if !ok || len(s.Steps) == 0 {
		return nil
	}
	from := s.Steps[0]
	return &model.Location{
		File: p.dockerfilePath(), Line: from.Line, EndLine: from.EndLine,
		Stage: stage, Step: from.N,
	}
}

// claimWithDownstream expands a set of stages to include everything
// transitively consuming them, which is what stops a later tier from
// re-diagnosing collateral that this tier has already explained.
func (p *pass) claimWithDownstream(stages []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, id := range stages {
		add(id)
	}
	for _, id := range stages {
		for _, d := range downstreamOf(id, p.consumers, len(p.cur.Stages)) {
			add(d)
		}
	}
	sort.Strings(out)
	return out
}

// basesByStage pairs the Bases slice with the Stages slice by position, which
// is how record writes them: both are projected from the same parsed
// Dockerfile in declaration order.
//
// Base.Stage cannot be the key — it holds Stage.Name, which is empty for every
// unnamed stage, so keying on it would collapse all of them into one entry.
// The positional pairing is verified rather than assumed, because an imported
// bundle was written by another dcd and only its schema was validated.
func basesByStage(snap *snapshot.Snapshot) (map[string]snapshot.Base, string) {
	out := make(map[string]snapshot.Base, len(snap.Bases))
	n := min(len(snap.Bases), len(snap.Stages))
	anomaly := ""
	if len(snap.Bases) != len(snap.Stages) {
		anomaly = fmt.Sprintf("record %s lists %d base images for %d stages, so base-image "+
			"attribution is incomplete", snap.Run, len(snap.Bases), len(snap.Stages))
	}
	for i := 0; i < n; i++ {
		if snap.Bases[i].Stage != snap.Stages[i].Name {
			anomaly = fmt.Sprintf("record %s pairs base %q with stage %q, which do not agree; "+
				"base-image attribution may be wrong", snap.Run, snap.Bases[i].Stage, snap.Stages[i].Name)
			continue
		}
		out[stageIdentity(&snap.Stages[i])] = snap.Bases[i]
	}
	return out, anomaly
}

func stageIdentitySet(snap *snapshot.Snapshot) map[string]bool {
	out := make(map[string]bool, len(snap.Stages)*2)
	for i := range snap.Stages {
		out[stageIdentity(&snap.Stages[i])] = true
		if snap.Stages[i].Name != "" {
			// record double-keys its stage table by name and index, and a
			// FROM can name either.
			out[fmt.Sprint(snap.Stages[i].Index)] = true
		}
	}
	return out
}

func nonEmpty(ss ...string) []string {
	var out []string
	for _, s := range ss {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
