// Package diff is the Tier 0-3 diagnosis engine: two snapshots in,
// []model.Finding out. It performs no I/O, invokes no Docker and formats
// nothing, which is what makes it testable from hand-written snapshot pairs.
package diff

import (
	"fmt"
	"sort"
	"strconv"

	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Tier 2 finds where the cache broke. The subtlety the single-chain mental
// model gets wrong is that a multi-stage build is a DAG, not one chain:
// independent stages build concurrently, so a bust in `builder` and a bust in
// an unrelated `assets` stage are two roots, not one root plus collateral.
//
// The algorithm is per-stage local-cause classification, and there is
// deliberately no "eliminate origins that are downstream of another origin"
// pass. Once a step's divergence is classified as either local (its own inputs
// moved) or edge-explained (a producer stage's ChainFinal moved), a
// pure-collateral stage has zero local causes and never becomes a candidate —
// so elimination has nothing to remove. Worse, an elimination pass would
// actively delete a genuine root: a stage that both consumes a busted producer
// *and* has its own independent local change is downstream of that producer,
// and dropping it would silently lose a real, separately-actionable bust.
//
// Every step's chain has exactly three inputs (chain[i-1], Norm, and one
// depInput that is either empty, a fileset hash, or a producer's ChainFinal),
// so the classification below is exhaustive over what can actually move.

// causeKind is why one step's own inputs moved.
type causeKind string

const (
	// causeNorm: the instruction text itself changed, after ARG expansion.
	causeNorm causeKind = "norm"
	// causeFileset: the context files this step reads changed.
	causeFileset causeKind = "fileset"
	// causeShape: an instruction was inserted, removed or retyped here, so the
	// baseline and current steps at this position are not the same step.
	causeShape causeKind = "shape"
)

// localCause is one step whose own inputs moved — as opposed to a step that
// moved because something upstream of it did.
type localCause struct {
	// Stage is the canonical stage identity: Name, or Index as a string when
	// the stage is unnamed. Never snapshot.Step.Stage, which is empty for an
	// unnamed stage.
	Stage    string
	StageIdx int
	// StepIdx is the index within Stage.Steps, not the build-wide Step.N: one
	// inserted instruction renumbers every later N in the file, so the index
	// is the stable way to line two snapshots up.
	StepIdx int
	Kind    causeKind
	Base    snapshot.Step // zero when Kind == causeShape and the step is new
	Current snapshot.Step
	// Primary marks the first local cause in its stage. Later causes in the
	// same stage are equally real roots — fixing the primary will not fix
	// them — they just are not what is costing time right now.
	Primary bool

	// WastedMS is what this root costs, counted counterfactually: the missed
	// time from its own step onward, plus the missed time in every stage
	// transitively downstream of it.
	//
	// For a secondary root that is what it will cost *once the primary ahead
	// of it is fixed*, not the zero it contributes today — the steps after an
	// earlier divergence would have rebuilt anyway. Reporting zero there
	// would make a real cache bug look free, and it would stay invisible
	// until someone fixed the primary and it suddenly appeared.
	//
	// Two roots therefore deliberately overlap in the steps they charge for,
	// and per-root totals do not sum to the build's actual waste. They answer
	// different questions: this one is "what does this cost me", the build's
	// is "what did this build waste".
	WastedMS int64
	// Steps is the build-wide step numbers this root explains, sorted.
	Steps []int
}

// upstream is one step whose divergence is fully explained by a producer stage.
type upstream struct {
	Stage    string
	StepIdx  int
	Producer string // resolved through the stage alias map, "" when unresolvable
	Via      string // Edge.Via verbatim, so a report can say COPY --from
}

// stageDiff is the per-stage outcome of the Tier 2 walk.
type stageDiff struct {
	Stage    string
	Index    int
	Diverged bool // ChainFinal moved
	// Local is empty while Diverged is true for a pure-collateral stage:
	// nothing about it changed, it just consumes something that did.
	Local    []localCause
	Upstream []upstream
	// Contradicted holds a static local cause whose own step's real
	// observation directly falsifies it: the tracked input changed, per the
	// baseline comparison, and BuildKit served it from cache anyway. That is
	// not a bust — it is legitimate (a shared --cache-from, a branch switched
	// back and forth, a chain input dcd tracks more strictly than BuildKit's
	// actual key) — so it is kept out of Local, where it would otherwise
	// report "so it rebuilt" on a step the log says did not.
	Contradicted []localCause
	// Added marks a stage present in current but absent from the baseline.
	Added bool
}

// rootSet is the Tier 2 result: independent roots, and who owns each
// collateral step.
type rootSet struct {
	Stages []stageDiff
	// Roots is every local cause across every stage, ordered by
	// (stage index, step index), which is stable across an N renumber.
	Roots []localCause
	// Anomalies are conditions the user needs to see but that are not roots:
	// an unresolvable edge, a provenance mismatch between the two records.
	// They become findings; they are never a reason to abandon the diagnosis.
	Anomalies []string
}

// findRoots classifies every divergence between two snapshots of one series.
//
// There is no error return, deliberately. Every input is already in memory,
// and every degenerate case — a stage that vanished, an edge naming a producer
// that does not exist, two records with incomparable provenance — is a finding
// the user needs to see rather than a reason to give up on the diagnosis. The
// house rule is that a missing or unusable baseline is never an error; the same
// applies to a baseline that is merely strange.
func findRoots(base, cur *snapshot.Snapshot) rootSet {
	return findRootsExcluding(base, cur, nil)
}

// findRootsExcluding is findRoots restricted to the stages an earlier tier has
// not already claimed.
//
// A skipped stage is left out of Stages entirely, so it contributes no roots
// and no collateral attribution — but it is still visible to waste
// attribution as a *downstream* stage, because a stage that rebuilt because of
// a Tier 1 base move genuinely did rebuild, and a Tier 2 root feeding it still
// costs whatever that stage spends.
func findRootsExcluding(base, cur *snapshot.Snapshot, skip map[string]bool) rootSet {
	out := rootSet{}
	if base == nil || cur == nil {
		return out
	}

	baseStages := indexStages(base)
	baseFinals := chainFinals(base)
	curFinals := chainFinals(cur)
	edges := indexEdges(cur)

	if note := provenanceMismatch(base, cur); note != "" {
		out.Anomalies = append(out.Anomalies, note)
	}

	for i := range cur.Stages {
		curStage := &cur.Stages[i]
		id := stageIdentity(curStage)
		if skip[id] {
			continue
		}

		sd := stageDiff{Stage: id, Index: curStage.Index}
		baseStage, ok := baseStages[id]
		if !ok {
			sd.Added = true
			sd.Diverged = true
			out.Stages = append(out.Stages, sd)
			out.Anomalies = append(out.Anomalies,
				fmt.Sprintf("stage %q is new since the baseline", id))
			continue
		}
		sd.Diverged = baseStage.ChainFinal != curStage.ChainFinal

		w := &stageWalk{
			id: id, stageIdx: curStage.Index,
			baseStage: baseStage, curStage: curStage,
			baseSnap: base, curSnap: cur,
			edges: edges, baseFinals: baseFinals, curFinals: curFinals,
		}
		w.walk()

		sd.Local, sd.Upstream, sd.Contradicted = w.local, w.ups, w.contradicted
		out.Anomalies = append(out.Anomalies, w.anomalies...)
		out.Stages = append(out.Stages, sd)
	}

	for _, sd := range out.Stages {
		out.Roots = append(out.Roots, sd.Local...)
	}
	attributeWaste(&out, cur)
	return out
}

// attributeWaste fills in each root's counterfactual cost: the missed time
// from its own step onward, plus the missed time in every stage transitively
// downstream of it.
//
// Roots overlap by design — a secondary root charges for a subset of its
// primary's steps, and two producers feeding one consumer both charge for that
// consumer's steps. That is what makes a masked root's cost visible instead of
// zero; the build's own WastedMS remains the only figure that describes this
// build's actual waste.
func attributeWaste(rs *rootSet, cur *snapshot.Snapshot) {
	consumers := reverseEdges(cur)
	stages := indexStages(cur)

	for i := range rs.Roots {
		root := &rs.Roots[i]
		if stage, ok := stages[root.Stage]; ok {
			missed := missedFor(root, stage, stages, consumers, len(cur.Stages))
			root.Steps, root.WastedMS = tally(missed)
		}
	}
}

// missedFor collects the missed steps one root explains: its own stage from
// its position onward, then every stage downstream of it, whole.
func missedFor(
	root *localCause,
	stage *snapshot.Stage,
	stages map[string]*snapshot.Stage,
	consumers map[string][]string,
	hopCap int,
) map[int]int64 {
	missed := map[int]int64{}
	for idx := root.StepIdx; idx < len(stage.Steps); idx++ {
		collectMissed(missed, stage.Steps[idx])
	}
	for _, id := range downstreamOf(root.Stage, consumers, hopCap) {
		s, ok := stages[id]
		if !ok {
			continue
		}
		for _, st := range s.Steps {
			collectMissed(missed, st)
		}
	}
	return missed
}

// tally turns a step -> duration map into a sorted step list and a total, so
// the result does not depend on map iteration order.
func tally(missed map[int]int64) ([]int, int64) {
	steps := make([]int, 0, len(missed))
	var total int64
	for n, ms := range missed {
		steps = append(steps, n)
		total += ms
	}
	sort.Ints(steps)
	return steps, total
}

// collectMissed records a step that was observed to rebuild when it could have
// been cached. A step with no usable observation contributes nothing rather
// than a guess: a degraded record has no timings, and a step that never ran
// wasted no time.
func collectMissed(into map[int]int64, s snapshot.Step) {
	if !missedCacheableWork(s) {
		return
	}
	into[s.N] = s.DurationMS
}

// missedCacheableWork reports a step that both rebuilt and could meaningfully
// have been restored instead. It is the single definition of "waste" — every
// tier's impact figure, Build.WastedMS and Tier 3's whole premise read it —
// because a second definition anywhere would drift from this one.
//
// A FROM is excluded, and that exclusion is the load-bearing part. BuildKit's
// FROM vertex is image resolution and pull, not a restorable layer step, and it
// reports cached=false routinely: internal/invoke/testdata/single-cached.rawjson
// has cached=true on the RUN and false on the FROM, from a real build. Counting
// it would make every build in existence report wasted time — Tier 0's gate
// would open on every run, Build.WastedMS would never be zero so
// --fail-on-waste would fire forever, and Tier 3 would emit unexplained_miss
// for the FROM on every unchanged rebuild. That is the same failure as hashing
// mtime into a fileset: a signal that is always on carries no information and
// spends the credibility of the signals that mean something.
//
// The cost is that Tier 1 slightly under-reports a base move, since the re-pull
// it causes is real time this will not count. That is deliberate. The
// alternative — counting FROM time for Tier 1 but not for the build total —
// would break the invariant --fail-on-waste depends on, that a root's step set
// is always a subset of the build's missed steps; a root could then charge more
// than the build reports wasting, and the gate would pass while the report
// showed a bigger number. One rule everywhere is worth a few seconds of
// precision on one tier.
func missedCacheableWork(s snapshot.Step) bool {
	switch s.Observation {
	case snapshot.ObservedRan, snapshot.ObservedDeduplicated:
	default:
		return false
	}
	return !s.ObservedCached && s.Instr != "FROM"
}

// reverseEdges maps a producing stage to the stages that consume it.
func reverseEdges(snap *snapshot.Snapshot) map[string][]string {
	out := map[string][]string{}
	for _, e := range snap.Edges {
		producer, ok := resolveProducer(e.From, snap, snap)
		if !ok {
			continue
		}
		out[producer] = append(out[producer], e.To)
	}
	return out
}

// downstreamOf returns every stage transitively consuming the given one,
// excluding the stage itself.
//
// Two separate guards, doing two separate jobs — worth stating precisely,
// because a mutation test showed the obvious reading is wrong:
//
//   - The hop cap is what guarantees termination. record cannot emit a cycle
//     (its stage table only ever holds already-completed stages), but that
//     invariant lives in another package and Import validates nothing but the
//     schema, so a foreign bundle has never promised it.
//   - The visited set is what keeps a stage out of its own downstream list and
//     stops redundant re-walks. It is *not* load-bearing for the waste total:
//     callers key missed steps by step number, so a stage counted twice
//     contributes the same figure either way.
func downstreamOf(stage string, consumers map[string][]string, hopCap int) []string {
	seen := map[string]bool{stage: true}
	var out []string
	queue := []string{stage}

	for hops := 0; len(queue) > 0 && hops <= hopCap; hops++ {
		next := queue[0]
		queue = queue[1:]
		for _, c := range consumers[next] {
			if seen[c] {
				continue
			}
			seen[c] = true
			out = append(out, c)
			queue = append(queue, c)
		}
	}
	sort.Strings(out)
	return out
}

// stageWalk is one stage's comparison in progress. It exists so the per-step
// classification reads as three independent questions rather than one nested
// condition, and so the shared lookups are not threaded through a widening
// parameter list as Tier 1 and Tier 3 join this walk.
type stageWalk struct {
	id       string
	stageIdx int

	baseStage, curStage *snapshot.Stage
	baseSnap, curSnap   *snapshot.Snapshot

	edges      map[int]snapshot.Edge
	baseFinals map[string]string
	curFinals  map[string]string

	local        []localCause
	contradicted []localCause
	ups          []upstream
	anomalies    []string
}

// walkControl says whether the classification can continue past this step.
type walkControl bool

const (
	continueWalk walkControl = false
	stopWalk     walkControl = true
)

// walk classifies a stage's steps left to right.
func (w *stageWalk) walk() {
	for idx := range w.curStage.Steps {
		if w.classify(idx) == stopWalk {
			return
		}
	}
}

// classify decides why one step's chain moved: its own instruction text, its
// own context files, a producer stage, or a structural change that makes the
// remaining comparison meaningless.
func (w *stageWalk) classify(idx int) walkControl {
	curStep := &w.curStage.Steps[idx]

	baseStep, aligned := w.alignedStep(idx, curStep)
	if !aligned {
		w.addCause(idx, causeShape, baseStep, *curStep)
		return stopWalk
	}

	// Norm is checked unconditionally, including on a step that also consumes
	// another stage: a COPY --from whose --chown changed is a local cause
	// whether or not its producer moved too. Both can be true at once, and
	// both are real.
	if baseStep.Norm != curStep.Norm {
		w.recordCause(idx, causeNorm, baseStep, *curStep)
		return continueWalk
	}

	if w.classifyEdge(idx, curStep) {
		return continueWalk
	}

	if filesetMoved(baseStep.Fileset, curStep.Fileset) {
		w.recordCause(idx, causeFileset, baseStep, *curStep)
	}
	return continueWalk
}

// recordCause routes a static divergence to Local, unless this build's own
// observation of the step directly contradicts it — in which case it goes to
// Contradicted instead. The gate applies to causeNorm and causeFileset, the
// two "an input actually changed" causes; a causeShape structural break stops
// the walk before this is ever reached, and asking "was this cached anyway"
// about a genuinely different instruction is a different, much murkier
// question this gate does not try to answer.
//
// The gate is deliberately narrow: it only fires when a *positive*
// observation exists (Ran or Deduplicated) and it says cached. A degraded
// record, or a step BuildKit never ran, has nothing to contradict the static
// model with, so the cause is trusted exactly as before.
func (w *stageWalk) recordCause(idx int, kind causeKind, base, cur snapshot.Step) {
	if cachedDespiteStaticDivergence(cur) {
		w.contradicted = append(w.contradicted, localCause{
			Stage: w.id, StageIdx: w.stageIdx, StepIdx: idx,
			Kind: kind, Base: base, Current: cur,
		})
		return
	}
	w.addCause(idx, kind, base, cur)
}

// cachedDespiteStaticDivergence reports a step whose tracked inputs moved,
// per the baseline comparison, but which BuildKit nonetheless served from
// cache in this build. Reporting "so it rebuilt" on a step the log says was
// cached is confidently wrong on the one number a reader can check for
// themselves in the same report — Build.WastedMS, or the step table two
// lines below the claim.
func cachedDespiteStaticDivergence(s snapshot.Step) bool {
	switch s.Observation {
	case snapshot.ObservedRan, snapshot.ObservedDeduplicated:
		return s.ObservedCached
	default:
		return false
	}
}

// alignedStep returns the baseline step at this position, and whether the two
// snapshots still describe the same instruction there.
//
// Past the first structural difference the two step lists have diverged, so
// comparing a RUN's Norm against a COPY's would report a cause at every
// remaining position — eleven problems instead of the one edit that caused
// them. The zero step is returned for a position the baseline does not have.
func (w *stageWalk) alignedStep(idx int, curStep *snapshot.Step) (snapshot.Step, bool) {
	if idx >= len(w.baseStage.Steps) {
		return snapshot.Step{}, false
	}
	baseStep := w.baseStage.Steps[idx]
	return baseStep, baseStep.Instr == curStep.Instr
}

// classifyEdge records a step that consumes another stage, and reports whether
// this step was such a step at all. A cross-stage consumption is the only thing
// left that can move a chain once Norm and the fileset are ruled out.
func (w *stageWalk) classifyEdge(idx int, curStep *snapshot.Step) bool {
	edge, ok := w.edges[curStep.N]
	if !ok || edge.To != w.id {
		return false
	}
	producer, resolved := resolveProducer(edge.From, w.baseSnap, w.curSnap)
	if !resolved {
		w.anomalies = append(w.anomalies, fmt.Sprintf(
			"step %d consumes stage %q, which is not in this snapshot", curStep.N, edge.From))
		return true
	}
	if w.baseFinals[producer] != w.curFinals[producer] {
		w.ups = append(w.ups, upstream{
			Stage: w.id, StepIdx: idx, Producer: producer, Via: edge.Via,
		})
	}
	return true
}

// addCause appends a local cause. The first in a stage is Primary: it carries
// the stage's wasted time, and later ones are real roots whose marginal waste
// this build is zero.
func (w *stageWalk) addCause(idx int, kind causeKind, base, cur snapshot.Step) {
	w.local = append(w.local, localCause{
		Stage: w.id, StageIdx: w.stageIdx, StepIdx: idx,
		Kind: kind, Base: base, Current: cur,
		Primary: len(w.local) == 0,
	})
}

// filesetMoved compares two filesets by set hash. A step that reads another
// stage has no fileset at all, so nil on both sides is "nothing to compare",
// not "changed".
func filesetMoved(base, cur *snapshot.Fileset) bool {
	switch {
	case base == nil && cur == nil:
		return false
	case base == nil || cur == nil:
		return true
	default:
		return base.SetHash != cur.SetHash
	}
}

// stageIdentity is the canonical name for a stage: its name, or its index as a
// string when unnamed. This is what Edge.To carries and what the alias map
// resolves Edge.From into.
func stageIdentity(s *snapshot.Stage) string {
	if s.Name != "" {
		return s.Name
	}
	return strconv.Itoa(s.Index)
}

func indexStages(snap *snapshot.Snapshot) map[string]*snapshot.Stage {
	out := make(map[string]*snapshot.Stage, len(snap.Stages))
	for i := range snap.Stages {
		out[stageIdentity(&snap.Stages[i])] = &snap.Stages[i]
	}
	return out
}

func chainFinals(snap *snapshot.Snapshot) map[string]string {
	out := make(map[string]string, len(snap.Stages))
	for i := range snap.Stages {
		out[stageIdentity(&snap.Stages[i])] = snap.Stages[i].ChainFinal
	}
	return out
}

// indexEdges maps a consuming step's build-wide N to its edge. N is unique
// across a build, and every stage emits at least a synthetic FROM, so this is
// 1:1 for a locally recorded snapshot. Last-wins is defensive: an imported
// bundle was written by another dcd and only its schema was validated.
func indexEdges(snap *snapshot.Snapshot) map[int]snapshot.Edge {
	out := make(map[int]snapshot.Edge, len(snap.Edges))
	for _, e := range snap.Edges {
		out[e.Step] = e
	}
	return out
}

// resolveProducer turns an Edge.From into a canonical stage identity.
//
// Edge.From is not canonical: unlike Edge.To it holds the literal --from= text
// or base expression as written, and because record keys its stage table by
// both name and index, `COPY --from=0` against a stage declared `AS builder`
// records Edge.From as "0". Resolving by name first and index second is what
// makes the producer lookup agree with the stage map.
func resolveProducer(from string, base, cur *snapshot.Snapshot) (string, bool) {
	for _, snap := range []*snapshot.Snapshot{cur, base} {
		for i := range snap.Stages {
			if snap.Stages[i].Name != "" && snap.Stages[i].Name == from {
				return snap.Stages[i].Name, true
			}
		}
	}
	if idx, err := strconv.Atoi(from); err == nil {
		for _, snap := range []*snapshot.Snapshot{cur, base} {
			for i := range snap.Stages {
				if snap.Stages[i].Index == idx {
					return stageIdentity(&snap.Stages[i]), true
				}
			}
		}
	}
	// An external image reference (COPY --from=nginx:latest) lands here too,
	// and is correctly not a stage.
	return "", false
}

// provenanceMismatch reports two records that cannot be compared cleanly
// because one resolved its base digests and the other did not.
//
// A stage seeded from a resolved digest and the same stage seeded from the base
// reference text produce different chains for the same Dockerfile, so every
// stage looks moved with no local cause and no edge to explain it. That is a
// provenance problem, not a cache finding, and saying so beats reporting a
// build-wide bust nobody caused.
func provenanceMismatch(base, cur *snapshot.Snapshot) string {
	baseHas, curHas := anyDigest(base), anyDigest(cur)
	if baseHas == curHas {
		return ""
	}
	without := "the current build"
	if !baseHas {
		without = "the baseline"
	}
	return "base image digests are resolved in one record but not the other (" + without +
		" has none), so chains are not comparable; record both with dcd build rather than dcd record"
}

func anyDigest(snap *snapshot.Snapshot) bool {
	for _, b := range snap.Bases {
		if b.Digest != "" {
			return true
		}
	}
	return false
}
