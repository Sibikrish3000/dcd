package rules

import (
	"fmt"
	"strings"

	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/model"
)

func init() { Register(manifestCopiedWithSource{}) }

// manifestCopiedWithSource is rule 1: COPY . . (or any copy whose set
// includes the manifest) precedes a dependency install. Detected per stage:
// if the stage's install RUN is preceded by a broad copy and no earlier copy
// was already manifest-scoped, the install layer is glued to every source
// edit instead of only to a manifest change.
//
// The one hazard this rule has to get right is workspace monorepos — see
// checkWorkspace below.
type manifestCopiedWithSource struct{}

func (manifestCopiedWithSource) Name() string { return "manifest_copied_with_source" }

func (r manifestCopiedWithSource) Check(in Input) []model.Finding {
	if len(in.Ecosystems) == 0 || in.Dockerfile == nil {
		return nil
	}
	var out []model.Finding
	for _, st := range in.Dockerfile.Stages {
		if f := r.checkStage(in, st); f != nil {
			out = append(out, *f)
		}
	}
	return out
}

func (r manifestCopiedWithSource) checkStage(in Input, st dockerfile.Stage) *model.Finding {
	installIdx, eco := findInstall(st, in.Ecosystems)
	if installIdx < 0 {
		return nil
	}

	var narrowSeen bool
	var lastBroad *dockerfile.Instruction
	for i := 0; i < installIdx; i++ {
		ins := &st.Steps[i]
		if ins.Cmd != "COPY" && ins.Cmd != "ADD" {
			continue
		}
		if copyIsManifestOnly(eco, ins.Sources) {
			narrowSeen = true
			continue
		}
		if copyIsBroad(eco, ins.Sources) {
			lastBroad = ins
		}
	}
	if narrowSeen || lastBroad == nil {
		return nil
	}

	if in.Context.Workspace {
		return r.workspaceFinding(eco, in.Context.WorkspaceHint, lastBroad, st.Name, in.Context.Dockerfile)
	}
	return r.plainFinding(eco, lastBroad, st.Name, in.Context.Dockerfile)
}

func (manifestCopiedWithSource) plainFinding(eco Ecosystem, broad *dockerfile.Instruction, stage, file string) *model.Finding {
	manifests := strings.Join(eco.Manifests[:min(2, len(eco.Manifests))], "/")
	return &model.Finding{
		Rule:     "manifest_copied_with_source",
		Tier:     4,
		Severity: model.SeverityWarning,
		Title:    "Manifest copied together with source",
		Detail: fmt.Sprintf(
			"%s pulls in %s along with the rest of the source, so the dependency install layer "+
				"is invalidated on every source edit, not only when %s actually changes. "+
				"Copy the manifest alone first, install, then copy the rest.",
			broad.Text, manifests, manifests),
		Location: &model.Location{File: file, Line: broad.Line, EndLine: broad.EndLine, Stage: stage, Step: broad.N},
		Evidence: model.Evidence{Kind: model.EvStatic, Key: eco.Name, Note: strings.Join(eco.Manifests, ", ")},
		Impact:   model.Impact{Steps: []int{broad.N}},
		Fix: &model.Fix{
			Kind: model.FixReorder,
			// Fix.Safe is forced to false for every Tier 4 finding by
			// rules.Run regardless of what is set here — instruction
			// reordering can never be auto-applied, since dcd cannot know
			// statically what a RUN reads.
			Safe: false,
		},
	}
}

// workspaceFinding is the honest version for a monorepo: the mechanical
// three-line reorder is not available, because the install needs every
// package's manifest across the tree, not just the root's. Lower severity,
// no mechanical fix — this is advice to think about, not a patch to apply.
func (manifestCopiedWithSource) workspaceFinding(eco Ecosystem, hint string, broad *dockerfile.Instruction, stage, file string) *model.Finding {
	return &model.Finding{
		Rule:     "manifest_copied_with_source",
		Tier:     4,
		Severity: model.SeverityInfo,
		Title:    "Manifest copied together with source (workspace detected)",
		Detail: fmt.Sprintf(
			"%s looks like a %s workspace (%s), so a single-manifest reorder is not the fix: "+
				"the install needs every package's manifest across the tree, not just the root's. "+
				"The harder but cache-correct pattern is to copy every package manifest by glob "+
				"first — e.g. COPY package.json pnpm-lock.yaml packages/*/package.json ./packages/ — "+
				"install, then copy the rest of the source. Worth doing only if the install step is "+
				"actually expensive; for a small workspace COPY . . may simply be the pragmatic answer.",
			eco.Name, eco.Name, hint),
		Location: &model.Location{File: file, Line: broad.Line, EndLine: broad.EndLine, Stage: stage, Step: broad.N},
		Evidence: model.Evidence{Kind: model.EvStatic, Key: eco.Name, Note: hint},
		Impact:   model.Impact{Steps: []int{broad.N}},
		// No Fix: there is no single mechanical patch for an arbitrary
		// workspace layout, and offering one anyway would be exactly the kind
		// of confident-but-wrong advice that costs this rule its credibility
		// with the audience most likely to already have opinions about it.
	}
}

// findInstall returns the index of the stage's first install RUN and the
// ecosystem it matched, or (-1, zero) if none.
func findInstall(st dockerfile.Stage, ecosystems []Ecosystem) (int, Ecosystem) {
	for i, ins := range st.Steps {
		if ins.Cmd != "RUN" {
			continue
		}
		for _, eco := range ecosystems {
			if matchesInstall(ins.Norm, eco) {
				return i, eco
			}
		}
	}
	return -1, Ecosystem{}
}

func copyIsManifestOnly(eco Ecosystem, sources []string) bool {
	if len(sources) == 0 {
		return false
	}
	for _, s := range sources {
		if !isManifestSource(eco, s) {
			return false
		}
	}
	return true
}

// copyIsBroad reports whether a copy glues the manifest together with
// broader source, the way COPY . . does.
//
// This is narrower than "copies a directory": COPY src ./src touches no
// manifest at all and is unrelated to this rule's concern, so it must not be
// flagged just because it names a path with no glob in it — that was this
// function's first version, and it would have flagged an ordinary source
// copy as if it were COPY . .. What actually matters is a whole-context copy,
// or one instruction that names a manifest alongside something that is not
// one — package.json src ./ invalidates exactly like COPY . . would, even
// though neither source alone is suspicious.
func copyIsBroad(eco Ecosystem, sources []string) bool {
	if len(sources) == 0 {
		return false
	}
	for _, s := range sources {
		trimmed := strings.TrimSuffix(strings.TrimPrefix(s, "./"), "/")
		if trimmed == "." || trimmed == "" {
			return true
		}
	}

	hasManifest, hasOther := false, false
	for _, s := range sources {
		if isManifestSource(eco, s) {
			hasManifest = true
		} else {
			hasOther = true
		}
	}
	return hasManifest && hasOther
}
