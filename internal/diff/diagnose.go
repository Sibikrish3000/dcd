package diff

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/sibikrish3000/dcd/internal/model"
	"github.com/sibikrish3000/dcd/internal/rules"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// The diagnosis tiers, in the order they must run.
//
// This is a slice walked by index rather than a sequence of if blocks, and the
// distinction is not stylistic. The tier order *is* the product: checking a
// Dockerfile instruction before checking `--cache-to mode=min` produces a
// confident, plausible, wrong answer in the most common CI case there is. A
// flat function that happens to be in the right order today is one well-meaning
// refactor away from being in the wrong order, and the failure is silent —
// nobody gets an error, they get a misdiagnosis that reads like an answer.
// Registering the order as data means reordering it breaks
// TestTierOrderIsTheProduct instead of breaking users.
var tiers = []tierDef{
	{N: 0, Name: "cache_possible", Eval: evalTier0},
	{N: 1, Name: "base_moved", Eval: evalTier1},
	{N: 2, Name: "chain_diverged", Eval: evalTier2},
	{N: 3, Name: "unexplained_miss", Eval: evalTier3},
}

// tierDef is one registered tier.
type tierDef struct {
	N    int
	Name string
	Eval func(*pass) tierResult
}

// tierResult is what one tier contributes.
//
// Claimed and Halt are two different kinds of "stop at first hit", and both are
// needed. Claimed is the stage-scoped form: this tier has explained these
// stages, later tiers must leave them alone, but they still run on everything
// else — so a base move in one trivial stage cannot hide a real root in an
// unrelated one. Halt is the global form, used only by Tier 0: when caching was
// impossible there is no per-stage Dockerfile reason worth stating at all.
type tierResult struct {
	Findings []model.Finding
	Claimed  []string
	Halt     bool
	// Code is the verdict a halting tier dictates. Ignored unless Halt.
	Code      model.VerdictCode
	Anomalies []string
}

// Input is everything the diagnosis reads. No I/O happens here: two snapshots
// and, optionally, the precomputed Tier 4 input, which needs the parsed
// Dockerfile and the walked context the caller already has.
type Input struct {
	// Base is the baseline snapshot, or nil when the series has none. A nil
	// baseline is the ordinary state of a first build, never an error.
	Base    *snapshot.Snapshot
	Current *snapshot.Snapshot

	// DockerfilePath is what findings report as their file. Snapshots do not
	// record it — BuildID hashes it but does not keep it — so the caller
	// supplies it; empty defaults to "Dockerfile".
	DockerfilePath string
	ToolVersion    string

	// Advice is the Tier 4 rule input. Nil skips Tier 4 entirely.
	Advice *rules.Input
	// ForceAdvice shows Tier 4 findings regardless of the verdict.
	ForceAdvice bool
}

// Diagnose runs the tiers in order and assembles the report.
func Diagnose(in Input) model.Report {
	p := newPass(in)
	report := model.Report{
		Schema:      model.SchemaVersion,
		ToolVersion: in.ToolVersion,
		Build:       p.build(),
		Env:         p.env(),
	}
	if p.cur == nil {
		return report
	}

	if p.base != nil {
		p.run()
	}
	verdict := p.verdict()

	findings := p.findings
	if in.Advice != nil && rules.ShouldShow(rules.ShowInput{Verdict: verdict.Code, Forced: in.ForceAdvice}) {
		findings = append(findings, rules.Run(*in.Advice)...)
	}
	findings = append(findings, p.anomalyFindings()...)
	assignIDs(findings)

	verdict.RootCause = p.representative(findings)
	report.Verdict = verdict
	report.Findings = findings
	report.Steps = p.steps()
	return report
}

// pass is one diagnosis in progress: the shared lookups every tier needs, plus
// what the tiers have concluded so far.
type pass struct {
	base, cur  *snapshot.Snapshot
	dockerfile string

	stages    map[string]*snapshot.Stage
	consumers map[string][]string
	// missed maps a build-wide step number to the time it spent rebuilding
	// when it could have been restored.
	missed map[int]int64
	// observed is whether this record has usable per-step observation at all.
	// A degraded record has complete chains and no observations, so every
	// question of the form "identical, yet not cached" is unanswerable.
	observed bool

	// outputDirs are the detected ecosystems' build-output directories, used to
	// classify a changed path as an artifact. Empty when no Tier 4 input was
	// supplied, which weakens a fileset finding without making it wrong.
	outputDirs []string

	claimed  map[string]int // stage identity -> the tier that explained it
	findings []model.Finding
	// rootSteps are the step numbers that are causes rather than consequences.
	// Renderers must read this rather than re-deriving "the first miss in the
	// stage": a root is not necessarily the first miss.
	rootSteps map[int]bool
	roots     []localCause
	anomalies []string
	haltedAt  int
	haltCode  model.VerdictCode
}

func newPass(in Input) *pass {
	p := &pass{
		base:       in.Base,
		cur:        in.Current,
		dockerfile: in.DockerfilePath,
		missed:     map[int]int64{},
		claimed:    map[string]int{},
		rootSteps:  map[int]bool{},
		haltedAt:   -1,
	}
	if p.dockerfile == "" {
		p.dockerfile = "Dockerfile"
	}
	if in.Advice != nil {
		var dirs []string
		for _, eco := range in.Advice.Ecosystems {
			dirs = append(dirs, eco.Outputs...)
		}
		p.outputDirs = outputDirsFrom(dirs)
	}
	if p.cur == nil {
		return p
	}
	p.stages = indexStages(p.cur)
	p.consumers = reverseEdges(p.cur)
	for i := range p.cur.Stages {
		for _, s := range p.cur.Stages[i].Steps {
			switch s.Observation {
			case snapshot.ObservedRan, snapshot.ObservedDeduplicated:
				p.observed = true
			}
			collectMissed(p.missed, s)
		}
	}
	return p
}

// run walks the tiers in registration order, stopping at the first hit.
func (p *pass) run() {
	for _, t := range tiers {
		res := t.Eval(p)
		p.findings = append(p.findings, res.Findings...)
		p.anomalies = append(p.anomalies, res.Anomalies...)
		for _, stage := range res.Claimed {
			if _, already := p.claimed[stage]; !already {
				p.claimed[stage] = t.N
			}
		}
		if res.Halt {
			p.haltedAt, p.haltCode = t.N, res.Code
			return
		}
	}
}

// halt wraps a finding that ends the whole walk.
func (p *pass) halt(code model.VerdictCode, f model.Finding) tierResult {
	return tierResult{Findings: []model.Finding{f}, Halt: true, Code: code}
}

func (p *pass) claimedSet() map[string]bool {
	out := make(map[string]bool, len(p.claimed))
	for stage := range p.claimed {
		out[stage] = true
	}
	return out
}

func (p *pass) anyMissed() bool { return len(p.missed) > 0 }

func (p *pass) anyChainMoved() bool {
	if p.base == nil {
		return false
	}
	was := chainFinals(p.base)
	for i := range p.cur.Stages {
		id := stageIdentity(&p.cur.Stages[i])
		prev, known := was[id]
		if !known || prev != p.cur.Stages[i].ChainFinal {
			return true
		}
	}
	return false
}

// missedInStages totals the missed time across whole stages, for a cause whose
// blast radius is a set of stages rather than a step range — a moved base image
// invalidates a stage from its FROM onward, which is all of it.
func (p *pass) missedInStages(ids []string) ([]int, int64) {
	missed := map[int]int64{}
	for _, id := range ids {
		stage, ok := p.stages[id]
		if !ok {
			continue
		}
		for _, s := range stage.Steps {
			collectMissed(missed, s)
		}
	}
	return tally(missed)
}

func (p *pass) dockerfilePath() string { return p.dockerfile }

func (p *pass) stepLocation(stage string, step snapshot.Step) *model.Location {
	return &model.Location{
		File: p.dockerfile, Line: step.Line, EndLine: step.EndLine,
		Stage: stage, Step: step.N,
	}
}

// --- verdict -------------------------------------------------------------

// verdict resolves the single answer. It is derived from what the tiers
// concluded, never from a second inspection of the snapshots: two sources for
// one fact is how they drift.
func (p *pass) verdict() model.Verdict {
	switch {
	case p.base == nil:
		return model.Verdict{
			Code: model.VerdictNoBaseline, Tier: 0, Confidence: model.Certain,
			Summary: "No baseline for this series yet, so there is nothing to compare against. " +
				"This build's snapshot becomes the baseline for the next one.",
		}
	case p.haltedAt == 0:
		return model.Verdict{
			Code: p.haltCode, Tier: 0, Confidence: model.Certain, Roots: 1,
			Summary: p.findings[0].Title + ".",
		}
	}

	roots := p.rootFindings()
	if len(roots) > 0 {
		return model.Verdict{
			Code: model.VerdictCacheInvalidated, Tier: lowestTier(roots),
			Confidence: p.confidence(model.Certain), Roots: len(roots),
			Summary: p.invalidatedSummary(roots),
		}
	}
	if unexplained := p.findingsWithRule("unexplained_miss"); len(unexplained) > 0 {
		return model.Verdict{
			Code: model.VerdictUnexplainedMiss, Tier: 3, Confidence: model.Likely,
			Summary: fmt.Sprintf("%s rebuilt with no input change dcd can find. "+
				"dcd does not reproduce BuildKit's cache key and will not invent a reason; "+
				"the evidence is below.", plural(len(p.missed), "step", "steps")),
		}
	}
	return model.Verdict{
		Code: model.VerdictFullyCached, Tier: 0,
		Confidence: p.confidence(model.Certain),
		Summary:    p.fullyCachedSummary(),
	}
}

// confidence downgrades a would-be-certain verdict when this build's own
// observation was degraded. The chains are complete either way — they are
// computed statically — so the conclusion stands; what is missing is the
// confirmation that BuildKit agreed.
func (p *pass) confidence(want model.Confidence) model.Confidence {
	if p.cur.Degraded || p.base.Degraded || !p.observed {
		return model.Likely
	}
	return want
}

func (p *pass) fullyCachedSummary() string {
	if p.observed && !p.cur.Degraded {
		return "Nothing changed and nothing rebuilt: every step was restored from cache."
	}
	// Saying "fully cached" off inputs alone would be an overclaim, and the
	// verdict code is a closed set that has no word for "probably". Confidence
	// carries the doubt; the summary has to name it out loud, because a reader
	// sees the sentence long before they see the field.
	return "No tracked input changed since the baseline. Per-step cache status was not observed on " +
		"this run, so this is inferred from the inputs alone rather than confirmed against the build."
}

// invalidatedSummary is the one line that has to land, so it is built here
// rather than in a renderer: "step 4 of 11" and "7 later steps rebuilt as a
// result" are counts, and a renderer that computed them would be a second
// diagnosis engine whose arithmetic can disagree with this one's.
//
// The collateral count is what stops the report reading as eleven problems, so
// it is stated before any step table is drawn.
func (p *pass) invalidatedSummary(roots []model.Finding) string {
	total := p.totalSteps()
	collateral := p.collateralCount()

	if len(roots) == 1 {
		return fmt.Sprintf("Cache broke at %s of %s%s",
			p.stepRef(roots[0]), plural(total, "step", "steps"), collateralClause(collateral))
	}
	where := make([]string, 0, len(roots))
	for _, f := range roots {
		where = append(where, rootLabel(p.stepRef(f), f))
	}
	return fmt.Sprintf("Cache broke in %d independent places: %s%s",
		len(roots), strings.Join(where, "; "), collateralClause(collateral))
}

func collateralClause(collateral int) string {
	if collateral == 0 {
		return "."
	}
	return fmt.Sprintf(" — %s rebuilt as a result.", plural(collateral, "later step", "later steps"))
}

// stepRef is "step 4" when the finding is anchored to one, and its title
// otherwise (a moved base image is about a ref, not a line).
func (p *pass) stepRef(f model.Finding) string {
	if f.Location != nil && f.Location.Step > 0 {
		return fmt.Sprintf("step %d", f.Location.Step)
	}
	return f.Title
}

func rootLabel(ref string, f model.Finding) string {
	if f.Location != nil && f.Location.Stage != "" {
		return fmt.Sprintf("%s (%s)", ref, f.Location.Stage)
	}
	return ref
}

func (p *pass) totalSteps() int {
	n := 0
	for i := range p.cur.Stages {
		n += len(p.cur.Stages[i].Steps)
	}
	return n
}

// collateralCount is the missed steps no root owns: the fallout. Roots are
// counted out by step number, which is why rootSteps is a set and not a
// position rule.
func (p *pass) collateralCount() int {
	n := 0
	for step := range p.missed {
		if !p.rootSteps[step] {
			n++
		}
	}
	return n
}

// rootFindings are the findings that name an independent root cause, as
// opposed to evidence, advice or an anomaly.
func (p *pass) rootFindings() []model.Finding {
	var out []model.Finding
	for _, f := range p.findings {
		switch f.Rule {
		case "base_image_moved", "cache_invalidated", "stage_added", "unexplained_divergence":
			out = append(out, f)
		}
	}
	return out
}

func (p *pass) findingsWithRule(rule string) []model.Finding {
	var out []model.Finding
	for _, f := range p.findings {
		if f.Rule == rule {
			out = append(out, f)
		}
	}
	return out
}

func lowestTier(fs []model.Finding) int {
	tier := fs[0].Tier
	for _, f := range fs[1:] {
		if f.Tier < tier {
			tier = f.Tier
		}
	}
	return tier
}

// representative picks the one finding Verdict.RootCause points at.
//
// RootCause is singular deliberately: it is a pointer into findings[], not the
// answer, and the full multi-root picture is already in findings[] plus
// per-step causes. The tie-break is documented and total so that golden output
// does not move when two findings are equally severe: lowest tier, then highest
// wasted time, then earliest position in the file, then finding ID.
func (p *pass) representative(findings []model.Finding) *string {
	best := -1
	for i := range findings {
		if !isRootRule(findings[i].Rule) {
			continue
		}
		if best < 0 || p.outranks(findings[i], findings[best]) {
			best = i
		}
	}
	if best < 0 {
		return nil
	}
	return &findings[best].ID
}

func (p *pass) outranks(a, b model.Finding) bool {
	if a.Tier != b.Tier {
		return a.Tier < b.Tier
	}
	if a.Impact.WastedMS != b.Impact.WastedMS {
		return a.Impact.WastedMS > b.Impact.WastedMS
	}
	as, bs := p.position(a), p.position(b)
	if as[0] != bs[0] {
		return as[0] < bs[0]
	}
	if as[1] != bs[1] {
		return as[1] < bs[1]
	}
	return a.ID < b.ID
}

// position orders a finding by (stage declaration index, step number), which is
// stable within a report. Step.N is used only as the within-stage tiebreak; it
// is never compared across two snapshots, where an inserted instruction
// renumbers it.
func (p *pass) position(f model.Finding) [2]int {
	if f.Location == nil {
		return [2]int{1 << 30, 1 << 30}
	}
	stageIdx := 1 << 30
	if s, ok := p.stages[f.Location.Stage]; ok {
		stageIdx = s.Index
	}
	return [2]int{stageIdx, f.Location.Step}
}

func isRootRule(rule string) bool {
	switch rule {
	case "cache_not_possible", "base_image_moved", "cache_invalidated", "stage_added", "unexplained_divergence":
		return true
	}
	return false
}

func assignIDs(findings []model.Finding) {
	for i := range findings {
		findings[i].ID = fmt.Sprintf("f_%02d", i+1)
	}
}

// anomalyFindings surfaces the degenerate conditions the tiers collected. They
// are findings rather than errors because every one of them is something the
// user needs to see: a baseline recorded by a different command, an edge naming
// a stage that no longer exists. Abandoning the diagnosis over them would trade
// a partial answer for none.
func (p *pass) anomalyFindings() []model.Finding {
	seen := map[string]bool{}
	var out []model.Finding
	for _, note := range p.anomalies {
		if seen[note] {
			continue
		}
		seen[note] = true
		out = append(out, model.Finding{
			Rule:       "diagnosis_anomaly",
			Tier:       3,
			Severity:   model.SeverityInfo,
			Confidence: model.Likely,
			Title:      "dcd found something it could not fully account for",
			Detail:     note,
			Evidence:   model.Evidence{Kind: model.EvStatic, Key: "anomaly", Note: note},
		})
	}
	return out
}

// --- report sections -----------------------------------------------------

func (p *pass) build() model.Build {
	var b model.Build
	if p.cur == nil {
		return b
	}
	_, wasted := tally(p.missed)
	b = model.Build{
		ID:         p.cur.BuildID,
		Run:        p.cur.Run,
		Target:     p.cur.Env.Target,
		Platform:   p.cur.Env.Platform,
		DurationMS: p.cur.DurationMS,
		WastedMS:   wasted,
	}
	if p.base != nil {
		run := p.base.Run
		b.BaselineRun = &run
		age := int64(p.cur.TS.Sub(p.base.TS).Seconds())
		b.BaselineAgeS = &age
	}
	return b
}

func (p *pass) env() model.Env {
	if p.cur == nil {
		return model.Env{}
	}
	out := model.Env{
		BuildxVersion: p.cur.Env.BuildxVersion,
		Driver:        p.cur.Env.Driver,
		CacheFrom:     p.cur.Env.CacheFrom,
		CacheTo:       p.cur.Env.CacheTo,
	}
	var wasDigest map[string]snapshot.Base
	if p.base != nil {
		wasDigest, _ = basesByStage(p.base)
	}
	curBases, _ := basesByStage(p.cur)

	ids := make([]string, 0, len(curBases))
	for id := range curBases {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		b := curBases[id]
		view := model.BaseView{Stage: id, Ref: b.Ref, Digest: b.Digest}
		if was, ok := wasDigest[id]; ok && was.Digest != "" && b.Digest != "" {
			view.DigestChanged = was.Digest != b.Digest
		}
		out.Bases = append(out.Bases, view)
	}
	return out
}

// steps projects the current snapshot into the step table.
//
// Cause is read from what the tiers computed, never re-derived from position.
// A root is not necessarily the first miss in its stage — a stage can consume a
// busted producer and carry its own independent change further down — and the
// bold-MISS-versus-dim-miss distinction the renderer draws depends on getting
// that right.
func (p *pass) steps() []model.Step {
	if p.cur == nil {
		return nil
	}
	var out []model.Step
	for i := range p.cur.Stages {
		stage := &p.cur.Stages[i]
		id := stageIdentity(stage)
		for _, s := range stage.Steps {
			out = append(out, model.Step{
				N: s.N, Stage: id, Instruction: s.Instr, Text: s.Text, Line: s.Line,
				Status: statusOf(s), Cause: p.causeOf(s), DurationMS: s.DurationMS,
			})
		}
	}
	return out
}

func statusOf(s snapshot.Step) model.Status {
	switch s.Observation {
	case snapshot.ObservedRan, snapshot.ObservedDeduplicated:
		if s.ObservedCached {
			return model.StatusCached
		}
		return model.StatusMiss
	default:
		return model.StatusSkipped
	}
}

// causeOf attributes a missed step, or returns nil when dcd is not claiming
// anyone caused it.
//
// A step that is not missedCacheableWork gets no cause even when its observed
// status is a miss — a FROM reporting uncached is honest to display and wrong
// to blame. The one exception is a FROM that Tier 1 marked as a root, where
// there is positive evidence (a moved digest) for exactly that attribution.
func (p *pass) causeOf(s snapshot.Step) *model.Cause {
	if p.rootSteps[s.N] {
		cause := model.CauseRoot
		return &cause
	}
	if !missedCacheableWork(s) {
		return nil
	}
	cause := model.CauseCollateral
	return &cause
}

// --- small shared helpers ------------------------------------------------

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

func oneOrThem(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

func possessive(n int) string {
	if n == 1 {
		return "its"
	}
	return "their"
}

// stepList renders step numbers for prose: "step 4", "steps 4 and 5",
// "steps 4, 5 and 9".
func stepList(ns []int) string {
	switch len(ns) {
	case 0:
		return "no steps"
	case 1:
		return fmt.Sprintf("step %d", ns[0])
	}
	parts := make([]string, 0, len(ns))
	for _, n := range ns {
		parts = append(parts, strconv.Itoa(n))
	}
	return "steps " + strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

func humanMS(ms int64) string {
	switch {
	case ms <= 0:
		return "No measurable time"
	case ms < 1000:
		return fmt.Sprintf("%dms", ms)
	case ms < 60_000:
		return fmt.Sprintf("%.1fs", float64(ms)/1000)
	default:
		return fmt.Sprintf("%dm%02ds", ms/60_000, (ms%60_000)/1000)
	}
}
