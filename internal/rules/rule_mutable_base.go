package rules

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/model"
)

func init() { Register(mutableBaseTag{}) }

// mutableBaseTag is rule 3: FROM node:20 names a tag that can move upstream.
// Info severity only — pinning is a real trade-off against security updates,
// and this rule is not here to be preachy about it, only to make sure the
// tradeoff was made knowingly, with the current digest in hand.
//
// Reported once per distinct base ref, not once per stage. A multi-stage
// Dockerfile commonly has every stage sharing FROM node:20, and one finding
// per stage would make this rule dominate the finding list by sheer count
// while being the least actionable of the five — pinning is one decision per
// image, not one per place it happens to appear.
type mutableBaseTag struct{}

func (mutableBaseTag) Name() string { return "mutable_base_tag" }

func (mutableBaseTag) Check(in Input) []model.Finding {
	stageIDs := stageIdentitySet(in.Dockerfile)

	byRef := map[string][]string{} // ref -> stage identities using it
	digestByRef := map[string]string{}
	for id, b := range in.Bases {
		if b.Pinned || b.Ref == "" {
			continue
		}
		// Two refs a mutable-tag warning cannot mean anything about: a stage
		// rooted at another stage (`FROM builder AS runtime` — Base.Ref holds
		// the stage name, not an image, so "republished upstream" is
		// meaningless), and the literal `scratch` pseudo-image, which is not
		// a registry pull at all and never has anything to move. Found by
		// running dcd against a real multi-stage Dockerfile
		// (docker/awesome-compose's nginx-golang-postgres, whose `dev-envs`
		// stage is `FROM builder` and whose final stage is `FROM scratch`) —
		// both fired here before this exclusion existed.
		if stageIDs[b.Ref] || strings.EqualFold(b.Ref, "scratch") {
			continue
		}
		byRef[b.Ref] = append(byRef[b.Ref], id)
		if b.Digest != "" {
			digestByRef[b.Ref] = b.Digest
		}
	}
	if len(byRef) == 0 {
		return nil
	}

	refs := make([]string, 0, len(byRef))
	for ref := range byRef {
		refs = append(refs, ref)
	}
	sort.Strings(refs)

	out := make([]model.Finding, 0, len(refs))
	for _, ref := range refs {
		stages := byRef[ref]
		sort.Strings(stages)
		out = append(out, mutableBaseFinding(in, ref, stages, digestByRef[ref]))
	}
	return out
}

// stageIdentitySet is every valid stage identity in the Dockerfile — name and
// index alike, matching the convention `record` and `diff` both use for
// keying Bases. It is what lets this rule tell a real image ref apart from a
// `FROM <stage>` seam, which resolves to a Base entry with the same shape
// (Ref set, Pinned false, Digest usually empty) but means something entirely
// different. Nil-safe: Input.Dockerfile is not guaranteed non-nil by the
// package contract.
func stageIdentitySet(f *dockerfile.File) map[string]bool {
	if f == nil {
		return nil
	}
	out := make(map[string]bool, len(f.Stages)*2)
	for i := range f.Stages {
		if f.Stages[i].Name != "" {
			out[f.Stages[i].Name] = true
		}
		out[fmt.Sprint(f.Stages[i].Index)] = true
	}
	return out
}

func mutableBaseFinding(in Input, ref string, stages []string, digest string) model.Finding {
	where := "every stage"
	if len(stages) == 1 {
		where = "stage " + stages[0]
	} else {
		where = fmt.Sprintf("stages %s", strings.Join(stages, ", "))
	}

	detail := fmt.Sprintf(
		"FROM %s names a mutable tag; when it is republished upstream, %s rebuilds from scratch "+
			"and nothing about your Dockerfile changed. dcd will catch the move when it happens. "+
			"Pinning by digest is a real trade-off against picking up security updates automatically — "+
			"this is information, not a recommendation.",
		ref, where)
	if digest != "" {
		detail = fmt.Sprintf("Currently resolves to %s. ", digest) + detail
	} else {
		// An unresolved digest has two ordinary causes, and this rule cannot
		// tell them apart from Input alone: `dcd record` never invokes
		// buildx, so nothing is ever resolved, and `dcd build --target X`
		// resolves a digest only for a stage the target actually depends on
		// — a stage this ref belongs to can be skipped that way too. Naming
		// only the first cause is confidently wrong on the second: found by
		// running `dcd build --target` against a real Dockerfile whose final
		// stage was outside the target and still got told to "run dcd
		// build", which is exactly what had just been run.
		detail += " (No resolved digest is available for this build — either it was `dcd record`, " +
			"which never invokes buildx, or this stage was outside the current --target.)"
	}

	var before *string
	if digest != "" {
		before = &digest
	}

	return model.Finding{
		Rule:     "mutable_base_tag",
		Tier:     4,
		Severity: model.SeverityInfo,
		Title:    fmt.Sprintf("FROM %s uses a mutable tag", ref),
		Detail:   detail,
		Location: &model.Location{File: in.Context.Dockerfile, Stage: stages[0]},
		Evidence: model.Evidence{Kind: model.EvBaseDigest, Key: ref, Before: before},
	}
}
