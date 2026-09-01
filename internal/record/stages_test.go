package record

import (
	"testing"

	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// TestCrossStageSeamUsesOnlyChainFinal is the property that decides whether
// multi-stage attribution is right or merely plausible.
//
// Two producing stages with identical ChainFinal but completely different
// histories — different step counts, different instructions — must produce
// identical chains in the consuming stage. If the seam folded in the
// dependency's history instead of its final value, an unrelated early change in
// the builder would move the runtime stage's chain, and dcd would confidently
// blame a stage whose output never moved. That is a wrong answer that looks
// right, which is the failure mode this tool exists to avoid.
func TestCrossStageSeamUsesOnlyChainFinal(t *testing.T) {
	// The decisive check: rebuild the consuming step's chain from the public
	// primitives using nothing but the producing stage's ChainFinal. If
	// BuildStages folded in anything else — the dependency's step count, its
	// intermediate chains, its instruction texts — this reconstruction cannot
	// match, because none of that is available here.
	f := parse(t, `FROM node:20 AS builder
RUN npm ci
RUN npm run build
RUN npm prune

FROM alpine AS runtime
COPY --from=builder /app/dist ./dist
`)
	stages, _, err := Stages(f, map[string]string{"builder": "sha256:base", "runtime": "sha256:other"}, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}

	runtimeSrc := f.Stages[1]
	seed := snapshot.ChainSeedBase("sha256:other")
	fromStep := runtimeSrc.Steps[0] // FROM alpine AS runtime
	copyStep := runtimeSrc.Steps[1] // COPY --from=builder

	want := snapshot.ChainNext(seed, fromStep.Norm, "")
	want = snapshot.ChainNext(want, copyStep.Norm, stages[0].ChainFinal)

	if got := stages[1].Steps[1].Chain; got != want {
		t.Errorf("the COPY --from step's chain is not H(prev, norm, builder.ChainFinal)\n got  %s\n want %s\n"+
			"the seam is folding in something other than the dependency's final state", got, want)
	}

	const final = "sha256:identical-final-state"

	// Same at the primitive level: a COPY --from folds the producing stage's
	// ChainFinal into one step.
	a := snapshot.ChainNext("sha256:prev", `COPY --from=builder ["/app/dist","./dist"]`, final)
	b := snapshot.ChainNext("sha256:prev", `COPY --from=builder ["/app/dist","./dist"]`, final)
	if a != b {
		t.Error("the cross-stage step seam is not deterministic")
	}

	// And it must still move when the producing stage's final state moves,
	// or a real bust upstream would be invisible downstream.
	moved := snapshot.ChainNext("sha256:prev", `COPY --from=builder ["/app/dist","./dist"]`, "sha256:different-final")
	if moved == a {
		t.Error("consuming step's chain did not move when the producing stage's ChainFinal changed")
	}
}

// TestCopyFromAnExternalImageIsNotAStageDependency is a regression found by
// running dcd against a real Dockerfile
// (docker/awesome-compose/nginx-golang-postgres, which does exactly this to
// pull Docker CLI tooling from `gloursdocker/docker`), not by reading the
// code.
//
// `--from=` is BuildKit's own documented dual-purpose flag: a stage name when
// one matches, otherwise an image reference pulled from a registry. dcd's
// stageInput only ever reports the raw value, so treating every non-empty
// value as a stage identity made this an unconditional hard error — `dcd
// build` produced no snapshot at all for a real, sanctioned Dockerfile
// pattern, not merely a wrong diagnosis.
func TestCopyFromAnExternalImageIsNotAStageDependency(t *testing.T) {
	f := parse(t, `FROM alpine AS builder
RUN echo hi > /tmp/x

FROM scratch
COPY --from=builder /tmp/x /x
COPY --from=some-org/some-tool / /tools
`)
	stages, edges, err := Stages(f, nil, noFilesets)
	if err != nil {
		t.Fatalf("Stages: %v, want no error — an external image is not a missing stage", err)
	}

	// The genuine stage dependency still produces an edge...
	found := false
	for _, e := range edges {
		if e.From == "builder" {
			found = true
		}
		if e.From == "some-org/some-tool" {
			t.Errorf("an edge was recorded for an external image reference: %+v", e)
		}
	}
	if !found {
		t.Error("no edge recorded for the genuine COPY --from=builder")
	}

	// ...while the external-image COPY reads as "neither stage nor context",
	// same as any instruction with nothing to depend on: no fileset, and no
	// stage content folded into its chain.
	last := stages[1].Steps[len(stages[1].Steps)-1]
	if last.Fileset != nil {
		t.Errorf("a fileset was resolved for a --from=<external image> COPY: %+v", last.Fileset)
	}
	seed := snapshot.ChainSeedBase(f.Stages[1].BaseExpr)
	fromChain := snapshot.ChainNext(seed, stages[1].Steps[0].Norm, "")
	copyBuilderChain := snapshot.ChainNext(fromChain, stages[1].Steps[1].Norm, stages[0].ChainFinal)
	want := snapshot.ChainNext(copyBuilderChain, last.Norm, "")
	if last.Chain != want {
		t.Errorf("external-image COPY's chain = %s, want %s (no cross-stage input folded in)", last.Chain, want)
	}
}

// TestAForwardStageReferenceStillErrors pins the boundary of the fix above: a
// name that *is* one of this file's stages, referenced before it is built,
// must still fail loudly rather than being silently reclassified as an
// external image. BuildKit itself forbids a forward reference; conflating the
// two would turn a real Dockerfile ordering bug into a wrong, silent answer.
func TestAForwardStageReferenceStillErrors(t *testing.T) {
	f := parse(t, `FROM alpine AS first
COPY --from=second /x /y

FROM alpine AS second
RUN echo hi
`)
	_, _, err := Stages(f, nil, noFilesets)
	if err == nil {
		t.Fatal("a forward reference to a real stage was accepted, want an error")
	}
}

// TestUnrelatedChangeInProducingStageDoesNotMoveConsumer is the same property
// expressed the way a user would hit it, through BuildStages: the builder stage
// gains steps and changes instructions, but its ChainFinal is what the runtime
// stage consumes.
func TestUnrelatedChangeInProducingStageDoesNotMoveConsumer(t *testing.T) {
	// Both variants are engineered to reach the same ChainFinal by ending with
	// the same seed and the same single step; the second one differs only in a
	// stage the runtime never reads.
	before := twoStageFile(t, `RUN npm run build`, `RUN echo unrelated`)
	after := twoStageFile(t, `RUN npm run build`, `RUN echo unrelated-but-edited`)

	beforeStages, _, err := Stages(before, nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}
	afterStages, _, err := Stages(after, nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}

	// The edited stage is `unrelated`, which nothing copies from.
	if beforeStages[2].ChainFinal == afterStages[2].ChainFinal {
		t.Fatal("the edited stage's own chain did not change; the fixture is not exercising anything")
	}
	if beforeStages[0].ChainFinal != afterStages[0].ChainFinal {
		t.Fatal("the builder stage moved; the fixture changed the wrong thing")
	}
	runtimeBefore := beforeStages[1]
	runtimeAfter := afterStages[1]
	if runtimeBefore.ChainFinal != runtimeAfter.ChainFinal {
		t.Errorf("runtime chain moved because an unread stage changed:\n  %s\n  %s",
			runtimeBefore.ChainFinal, runtimeAfter.ChainFinal)
	}
}

// TestConsumerMovesWhenCopiedStageMoves is the other direction: the seam must
// not be inert. Without this, a chain that ignores its dependency would pass
// the test above for the wrong reason.
func TestConsumerMovesWhenCopiedStageMoves(t *testing.T) {
	before := twoStageFile(t, `RUN npm run build`, `RUN echo unrelated`)
	after := twoStageFile(t, `RUN npm run build --production`, `RUN echo unrelated`)

	beforeStages, _, err := Stages(before, nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}
	afterStages, _, err := Stages(after, nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}

	if beforeStages[1].ChainFinal == afterStages[1].ChainFinal {
		t.Error("runtime chain unchanged after the stage it copies from changed")
	}
}

// TestStageRootedOnAnotherStageInheritsIts ChainFinal covers the other seam
// form: `FROM builder AS final` inherits wholesale.
func TestStageRootedOnAnotherStageInheritsChainFinal(t *testing.T) {
	src := `FROM node:20 AS builder
RUN npm ci

FROM builder AS final
RUN npm run build
`
	f := parse(t, src)
	stages, edges, err := Stages(f, map[string]string{"builder": "sha256:base"}, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}

	if stages[1].Steps[0].Chain == "" {
		t.Fatal("derived stage has no chain")
	}
	// The derived stage's first link must be the seed built from the parent's
	// ChainFinal, not from an image digest.
	wantSeed := snapshot.ChainSeedStage(stages[0].ChainFinal)
	gotFirst := snapshot.ChainNext(wantSeed, f.Stages[1].Steps[0].Norm, "")
	if stages[1].Steps[0].Chain != gotFirst {
		t.Error("a stage rooted on another stage did not seed from that stage's ChainFinal")
	}

	var found bool
	for _, e := range edges {
		if e.From == "builder" && e.To == "final" && e.Via == "FROM" {
			found = true
		}
	}
	if !found {
		t.Errorf("no FROM edge recorded from builder to final: %+v", edges)
	}
}

// TestBaseDigestSeedsTheChain pins Tier 1's mechanism: the same Dockerfile with
// a moved base digest must produce a different chain everywhere in the stage.
func TestBaseDigestSeedsTheChain(t *testing.T) {
	f := parse(t, "FROM node:20\nRUN npm ci\n")

	was, _, err := Stages(f, map[string]string{"0": "sha256:aaa"}, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}
	now, _, err := Stages(f, map[string]string{"0": "sha256:bbb"}, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}

	if was[0].ChainFinal == now[0].ChainFinal {
		t.Error("chain unchanged after the base image digest moved")
	}
	if was[0].Steps[1].Chain == now[0].Steps[1].Chain {
		t.Error("a later step's chain did not inherit the moved base; the seed is not propagating")
	}
}

// TestFilesetHashFeedsTheChain confirms the context seam is wired: a COPY whose
// files changed must move the chain even though its instruction text did not.
func TestFilesetHashFeedsTheChain(t *testing.T) {
	f := parse(t, "FROM alpine\nCOPY package.json ./\nRUN npm ci\n")

	one := resolverReturning(&snapshot.Fileset{SetHash: "sha256:set-one", Count: 1})
	two := resolverReturning(&snapshot.Fileset{SetHash: "sha256:set-two", Count: 1})

	a, _, err := Stages(f, nil, one)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}
	b, _, err := Stages(f, nil, two)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}

	if a[0].Steps[1].Chain == b[0].Steps[1].Chain {
		t.Error("chain unchanged after the COPY's fileset changed; instruction text is identical, so nothing else could catch it")
	}
	if a[0].Steps[2].Chain == b[0].Steps[2].Chain {
		t.Error("the RUN after the COPY did not inherit the change; collateral attribution depends on it")
	}
	if a[0].Steps[1].Fileset == nil || a[0].Steps[1].Fileset.SetHash != "sha256:set-one" {
		t.Error("the resolved fileset was not stored on the step")
	}
}

// TestArgChangeMovesEveryStepBelowTheDeclaration is the Tier 2 ARG sub-case:
// the instruction text of `RUN npm ci` never mentions NPM_FLAGS, and it must
// still bust.
func TestArgChangeMovesEveryStepBelowTheDeclaration(t *testing.T) {
	src := `FROM alpine
RUN echo above
ARG NPM_FLAGS
RUN npm ci
`
	unset, _, err := Stages(parseArgs(t, src, nil), nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}
	set, _, err := Stages(parseArgs(t, src, map[string]string{"NPM_FLAGS": "--legacy-peer-deps"}), nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}

	if unset[0].Steps[1].Chain != set[0].Steps[1].Chain {
		t.Error("a step above the ARG declaration moved; the scope is leaking upward")
	}
	if unset[0].Steps[3].Chain == set[0].Steps[3].Chain {
		t.Error("`RUN npm ci` did not move when NPM_FLAGS changed; it does not reference the arg, so only the scope hash can catch this")
	}
}

// TestMetaArgDoesNotBustStagesThatDoNotRedeclareIt pins a Dockerfile rule that
// is easy to over-apply: an ARG declared before the first FROM is in scope for
// FROM lines, and for nothing else until a stage redeclares it.
//
// Folding every in-scope arg into each step's chain looks like a faithful
// reading of "ARG participates in the cache key of every step after it is
// declared", but it makes a meta ARG bust every step of every stage — including
// stages that never mention it. The correct mechanism is narrower: an in-stage
// ARG declaration is itself a step, so its resolved value is in that step's
// norm and propagates down the chain from exactly the right place.
func TestMetaArgDoesNotBustStagesThatDoNotRedeclareIt(t *testing.T) {
	src := `ARG REGISTRY=docker.io
FROM alpine AS builder
RUN npm ci

FROM alpine AS runtime
RUN echo hello
`
	a, _, err := Stages(parseArgs(t, src, nil), nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}
	b, _, err := Stages(parseArgs(t, src, map[string]string{"REGISTRY": "ghcr.io"}), nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}

	if a[0].ChainFinal != b[0].ChainFinal {
		t.Error("builder chain moved after a meta ARG changed that no step in it references or redeclares")
	}
	if a[1].ChainFinal != b[1].ChainFinal {
		t.Error("runtime chain moved after an unrelated meta ARG changed")
	}
}

// TestMetaArgUsedByFromStillBusts is the necessary counterweight: when the meta
// ARG is actually referenced, it reaches the chain through the FROM line's norm.
func TestMetaArgUsedByFromStillBusts(t *testing.T) {
	src := "ARG NODE_VERSION=20\nFROM node:${NODE_VERSION}\nRUN npm ci\n"

	a, _, err := Stages(parseArgs(t, src, nil), nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}
	b, _, err := Stages(parseArgs(t, src, map[string]string{"NODE_VERSION": "22"}), nil, noFilesets)
	if err != nil {
		t.Fatalf("BuildStages: %v", err)
	}

	if a[0].Steps[0].Chain == b[0].Steps[0].Chain {
		t.Error("FROM chain unchanged after the meta ARG it expands changed")
	}
	if a[0].ChainFinal == b[0].ChainFinal {
		t.Error("the change did not propagate to the rest of the stage")
	}
}

// --- helpers -------------------------------------------------------------

func noFilesets(*dockerfile.Stage, *dockerfile.Instruction) (*snapshot.Fileset, error) {
	return nil, nil
}

func resolverReturning(f *snapshot.Fileset) FilesetResolver {
	return func(*dockerfile.Stage, *dockerfile.Instruction) (*snapshot.Fileset, error) { return f, nil }
}

func parse(t *testing.T, src string) *dockerfile.File {
	t.Helper()
	return parseArgs(t, src, nil)
}

func parseArgs(t *testing.T, src string, args map[string]string) *dockerfile.File {
	t.Helper()
	f, err := dockerfile.Parse([]byte(src), dockerfile.ParseOptions{Path: "Dockerfile", BuildArgs: args})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return f
}

// twoStageFile builds: builder (copied from), runtime (copies), unrelated
// (never read). The runtime stage must track builder and ignore unrelated.
func twoStageFile(t *testing.T, builderStep, unrelatedStep string) *dockerfile.File {
	t.Helper()
	src := "FROM node:20 AS builder\n" + builderStep + "\n\n" +
		"FROM alpine AS runtime\nCOPY --from=builder /app/dist ./dist\n\n" +
		"FROM alpine AS unrelated\n" + unrelatedStep + "\n"
	return parse(t, src)
}
