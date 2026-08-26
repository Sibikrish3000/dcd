package rules

import (
	"fmt"
	"sort"
	"strings"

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
	byRef := map[string][]string{} // ref -> stage identities using it
	digestByRef := map[string]string{}
	for id, b := range in.Bases {
		if b.Pinned || b.Ref == "" {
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
		detail += " (Run dcd build, not dcd record, to capture the resolved digest.)"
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
