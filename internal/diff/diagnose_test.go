package diff

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sibikrish3000/dcd/internal/model"
	"github.com/sibikrish3000/dcd/internal/rules"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// TestTierOrderIsTheProduct pins the registration order itself.
//
// The behavioral guards below cover what the order buys, but they can only
// catch reorderings that change one of the scenarios they happen to encode.
// This asserts the order directly, so any future reordering fails here first
// and explicitly, rather than silently changing what dcd tells people.
func TestTierOrderIsTheProduct(t *testing.T) {
	want := []struct {
		n    int
		name string
	}{
		{0, "cache_possible"},
		{1, "base_moved"},
		{2, "chain_diverged"},
		{3, "unexplained_miss"},
	}
	if len(tiers) != len(want) {
		t.Fatalf("registered %d tiers, want %d — a new tier needs a documented position", len(tiers), len(want))
	}
	for i, w := range want {
		if tiers[i].N != w.n || tiers[i].Name != w.name {
			t.Errorf("tier at position %d is %d/%q, want %d/%q", i, tiers[i].N, tiers[i].Name, w.n, w.name)
		}
		if tiers[i].Eval == nil {
			t.Errorf("tier %q has no evaluator", tiers[i].Name)
		}
	}
}

// TestCacheConfigBeatsAChangedInstruction is what the ordering is for.
//
// Both problems are present at once: --cache-to exports mode=min, and the RUN
// instruction was edited. Diagnosing the instruction here would be plausible,
// authoritative and wrong — no intermediate step could have been restored from
// that export whatever the Dockerfile said, so "you edited step 3" sends
// someone to fix a line that was never the reason.
func TestCacheConfigBeatsAChangedInstruction(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build --verbose"`, "bf:2")
	cur.Env.CacheTo = []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}}
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 9000)

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code != model.VerdictCacheMisconfigured {
		t.Errorf("verdict = %q, want cache_misconfigured: mode=min must be reported before the instruction",
			rep.Verdict.Code)
	}
	if rep.Verdict.Tier != 0 {
		t.Errorf("verdict tier = %d, want 0", rep.Verdict.Tier)
	}
	for _, f := range rep.Findings {
		if f.Tier > 0 {
			t.Errorf("a tier-%d finding (%s) survived a Tier 0 halt: %q", f.Tier, f.Rule, f.Title)
		}
	}
	if len(rep.Findings) != 1 {
		t.Fatalf("got %d findings, want exactly the one Tier 0 finding", len(rep.Findings))
	}
	if rep.Findings[0].Fix == nil || !strings.Contains(rep.Findings[0].Fix.Lines[0], "mode=max") {
		t.Errorf("finding has no pasteable mode=max fix: %+v", rep.Findings[0].Fix)
	}
	// The verdict must still point at the finding it is talking about.
	if rep.Verdict.RootCause == nil || *rep.Verdict.RootCause != rep.Findings[0].ID {
		t.Errorf("RootCause = %v, want %q", rep.Verdict.RootCause, rep.Findings[0].ID)
	}
}

// TestTier0StaysQuietOnAFullyCachedBuild is the other half of the gate: the
// same mode=min configuration, but nothing missed. Locally BuildKit's own cache
// serves intermediate steps regardless of what the export writes, so reporting
// a misconfiguration here would be a lecture about a problem that did not
// happen.
func TestTier0StaysQuietOnAFullyCachedBuild(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build"`, "bf:1")
	cur.Env.CacheTo = []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}}
	for i := range cur.Stages[0].Steps {
		cur.Stages[0].Steps[i] = cached(cur.Stages[0].Steps[i])
	}

	rep := Diagnose(Input{Base: base, Current: cur})
	if rep.Verdict.Code != model.VerdictFullyCached {
		t.Errorf("verdict = %q, want fully_cached", rep.Verdict.Code)
	}
	if len(rep.Findings) != 0 {
		t.Errorf("got %d findings on a fully cached build: %+v", len(rep.Findings), rep.Findings)
	}
	if rep.Build.WastedMS != 0 {
		t.Errorf("WastedMS = %d, want 0", rep.Build.WastedMS)
	}
}

// TestAbsentModeReadsAsMin is the Tier 0 predicate people get backwards, and
// the one dcd will fire most often in CI. min is buildx's default, so omitting
// mode= entirely has exactly the effect of asking for it.
func TestAbsentModeReadsAsMin(t *testing.T) {
	cases := []struct {
		mode        string
		exportsAll  bool
		description string
	}{
		{"max", true, "mode=max"},
		{"min", false, "mode=min"},
		{"", false, "no mode at all — min is the default"},
		{"future-mode", true, "an unrecognized mode from a newer buildx"},
	}
	for _, tc := range cases {
		ref := snapshot.CacheRef{Type: "gha", Mode: tc.mode}
		if got := exportsIntermediateLayers(ref); got != tc.exportsAll {
			t.Errorf("exportsIntermediateLayers(%s) = %v, want %v", tc.description, got, tc.exportsAll)
		}
	}

	if ok, offending := cacheWritesAreRestorable([]snapshot.CacheRef{{Type: "gha"}}); ok || offending == nil {
		t.Error("a lone mode-less cache-to was reported as restorable")
	}
	// One usable export is enough.
	mixed := []snapshot.CacheRef{{Type: "gha"}, {Type: "registry", Mode: "max"}}
	if ok, _ := cacheWritesAreRestorable(mixed); !ok {
		t.Error("a max export alongside a min one was reported as unrestorable")
	}
	// Exporting nothing at all is a different finding — "writing nowhere" —
	// and must not be reported as a mode problem.
	if ok, _ := cacheWritesAreRestorable(nil); !ok {
		t.Error("an absent cache-to was reported as a mode problem")
	}
}

// TestNoCacheFromInCIIsNotReportedLocally: the same empty cache configuration
// is a real problem on a fresh runner and a non-problem on a developer's
// machine, where BuildKit's own state is the cache.
func TestNoCacheFromInCIIsNotReportedLocally(t *testing.T) {
	build := func(ci string) model.Report {
		base := oneStage(`RUN "npm run build"`, "bf:1")
		cur := oneStage(`RUN "npm run build"`, "bf:1")
		cur.Env.CI = ci
		cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 4000)
		return Diagnose(Input{Base: base, Current: cur})
	}

	if got := build("github_actions").Verdict.Code; got != model.VerdictCacheUnavailable {
		t.Errorf("in CI: verdict = %q, want cache_unavailable", got)
	}
	if got := build("").Verdict.Code; got == model.VerdictCacheUnavailable {
		t.Error("locally: a missing --cache-from was reported as the cause, " +
			"but the local daemon's own cache needs no --cache-from")
	}
}

// TestProvenanceGapDoesNotBecomeAFullyCachedVerdict is the confidently-wrong
// case this check exists to prevent.
//
// A `dcd record` baseline (no resolved digests) against a `dcd build` current
// (digests resolved) makes every chain differ for reasons that have nothing to
// do with the Dockerfile. Without a Tier 0 halt, Tier 2 claims every stage as
// collateral-of-nothing, emits no roots, and the verdict falls through to
// fully_cached on a build that rebuilt from scratch.
func TestProvenanceGapDoesNotBecomeAFullyCachedVerdict(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	base.Bases[0].Digest = "" // as `dcd record` writes it
	cur := oneStage(`RUN "npm run build"`, "bf:2")
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 12000)

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code == model.VerdictFullyCached {
		t.Fatal("an incomparable baseline produced a fully_cached verdict on a build that rebuilt")
	}
	if rep.Verdict.Code != model.VerdictCacheUnavailable {
		t.Errorf("verdict = %q, want cache_unavailable", rep.Verdict.Code)
	}
	if len(rep.Findings) != 1 || rep.Findings[0].Tier != 0 {
		t.Fatalf("want exactly one Tier 0 finding, got %+v", rep.Findings)
	}
	if !strings.Contains(rep.Findings[0].Detail, "dcd build") {
		t.Error("the finding does not tell the user how to get a comparable baseline")
	}
}

// TestNoBaselineIsAVerdictNotAnError: the ordinary state of a first build.
func TestNoBaselineIsAVerdictNotAnError(t *testing.T) {
	rep := Diagnose(Input{Current: oneStage(`RUN "npm run build"`, "bf:1")})

	if rep.Verdict.Code != model.VerdictNoBaseline {
		t.Errorf("verdict = %q, want no_baseline", rep.Verdict.Code)
	}
	if rep.Build.BaselineRun != nil || rep.Build.BaselineAgeS != nil {
		t.Error("baseline fields are set despite there being no baseline")
	}
	if len(rep.Findings) != 0 {
		t.Errorf("got findings with no baseline to compare against: %+v", rep.Findings)
	}
	if len(rep.Steps) == 0 {
		t.Error("no step table on a first run; the build still happened and is worth showing")
	}
}

// TestDegradedRunDoesNotClaimAConfirmedCacheHit.
//
// A --progress=plain run has complete chains and no observations. Saying
// "fully cached" off the inputs alone would be an overclaim about the one thing
// that was not measured. The verdict code is a closed set with no word for
// "probably", so Confidence carries the doubt and the summary has to say it out
// loud — a reader sees the sentence long before they see the field.
func TestDegradedRunDoesNotClaimAConfirmedCacheHit(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build"`, "bf:1")
	cur.Degraded, cur.DegradedReason = true, "--progress=plain"

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Confidence != model.Likely {
		t.Errorf("confidence = %q, want likely on a degraded run", rep.Verdict.Confidence)
	}
	if !strings.Contains(rep.Verdict.Summary, "not observed") {
		t.Errorf("summary %q does not disclose that nothing was observed", rep.Verdict.Summary)
	}
	// And a degraded record must not manufacture waste out of missing timings.
	if rep.Build.WastedMS != 0 {
		t.Errorf("WastedMS = %d on a record with no observations, want 0", rep.Build.WastedMS)
	}
	for _, s := range rep.Steps {
		if s.Status != model.StatusSkipped {
			t.Errorf("step %d status = %q, want skipped: nothing was observed", s.N, s.Status)
		}
	}
}

// --- Tier 1 --------------------------------------------------------------

// TestSharedBaseMoveClaimsEveryStageOnThatRef is the dedup case.
//
// Two stages share FROM node:20, so BuildKit emits one FROM vertex and the
// second stage's own FROM never appears under its own name. If attribution
// followed observation rather than the ref, node:20 would be reported as
// busting `builder` while `runtime` showed up as an unexplained miss — and
// Tier 3 would fire on a stage Tier 1 had already fully explained.
func TestSharedBaseMoveClaimsEveryStageOnThatRef(t *testing.T) {
	base := sharedBaseSnapshot("sha256:node-a")
	cur := sharedBaseSnapshot("sha256:node-b")
	// `runtime`'s FROM is the deduplicated one: its vertex was merged into
	// `builder`'s, which is exactly the real-world shape.
	cur.Stages[0].Steps[0] = observed(cur.Stages[0].Steps[0], 3000)
	cur.Stages[0].Steps[1] = observed(cur.Stages[0].Steps[1], 20000)
	cur.Stages[1].Steps[0].Observation = snapshot.ObservedDeduplicated
	cur.Stages[1].Steps[1] = observed(cur.Stages[1].Steps[1], 8000)

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code != model.VerdictCacheInvalidated {
		t.Fatalf("verdict = %q, want cache_invalidated", rep.Verdict.Code)
	}
	moved := findingsByRule(rep, "base_image_moved")
	if len(moved) != 1 {
		t.Fatalf("got %d base_image_moved findings, want 1 per distinct ref: %+v", len(moved), moved)
	}
	if !strings.Contains(moved[0].Detail, "builder") || !strings.Contains(moved[0].Detail, "runtime") {
		t.Errorf("the finding names only some of the stages on this ref: %q", moved[0].Detail)
	}
	// Every step that missed must be accounted for by the one finding — the
	// RUN in each of the two stages on this ref, 20000 + 8000.
	//
	// Not 31000: the FROM's own 3000ms re-pull is excluded, because
	// missedCacheableWork excludes every FROM uniformly. That under-reports a
	// base move by the pull it caused, and it is the deliberate price of not
	// having a phantom finding on every build — see
	// TestAFromVertexReportingUncachedIsNotWaste. Do not "fix" this number by
	// special-casing Tier 1: that breaks the subset invariant --fail-on-waste
	// relies on.
	if got := moved[0].Impact.WastedMS; got != 28000 {
		t.Errorf("Impact.WastedMS = %d, want 28000 (the RUN in both stages on the moved ref)", got)
	}
	// The FROM is still attributed, even though its time is not counted: Tier 1
	// has positive evidence for exactly that step.
	if moved[0].Impact.Steps == nil {
		t.Error("no steps attributed to the base move")
	}
	// And nothing may be left over for Tier 3 to invent a story about.
	if leftover := findingsByRule(rep, "unexplained_miss"); len(leftover) > 0 {
		t.Errorf("Tier 3 fired on a stage Tier 1 already explained: %+v", leftover)
	}
	if leftover := findingsByRule(rep, "cache_invalidated"); len(leftover) > 0 {
		t.Errorf("Tier 2 re-diagnosed a stage Tier 1 claimed: %+v", leftover)
	}
}

// TestABaseMoveInOneStageDoesNotHideARootInAnother is the stage-scoped half of
// "stop at first hit". Tier 1 claims the stages on the moved ref; Tier 2 still
// runs on everything else.
func TestABaseMoveInOneStageDoesNotHideARootInAnother(t *testing.T) {
	base := twoBaseSnapshot("sha256:node-a", `RUN "npm run build"`, "bf:1", "af:1")
	cur := twoBaseSnapshot("sha256:node-b", `RUN "npm run build --prod"`, "bf:2", "af:2")
	cur.Stages[0].Steps[1] = observed(cur.Stages[0].Steps[1], 5000)
	cur.Stages[1].Steps[1] = observed(cur.Stages[1].Steps[1], 30000)

	rep := Diagnose(Input{Base: base, Current: cur})

	if got := len(findingsByRule(rep, "base_image_moved")); got != 1 {
		t.Errorf("got %d base moves, want 1 (only `builder` is on node:20)", got)
	}
	roots := findingsByRule(rep, "cache_invalidated")
	if len(roots) != 1 {
		t.Fatalf("got %d Tier 2 roots, want 1 — the edited RUN in `assets` is independent: %+v", len(roots), roots)
	}
	if roots[0].Location.Stage != "assets" {
		t.Errorf("Tier 2 root landed on stage %q, want assets", roots[0].Location.Stage)
	}
	if rep.Verdict.Roots != 2 {
		t.Errorf("Verdict.Roots = %d, want 2 independent roots", rep.Verdict.Roots)
	}
	if !strings.Contains(rep.Verdict.Summary, "2 independent places") {
		t.Errorf("summary does not carry the multiplicity: %q", rep.Verdict.Summary)
	}
	// The representative is the lowest tier, so the base move leads.
	rootCause := findingByID(t, rep, *rep.Verdict.RootCause)
	if rootCause.Tier != 1 {
		t.Errorf("RootCause points at a tier-%d finding, want the tier-1 one", rootCause.Tier)
	}
}

// TestAPinnedBaseIsNeverReportedAsMoved: a ref carrying a digest cannot move,
// and advising someone to pin something already pinned is the kind of wrong
// that costs trust.
func TestAPinnedBaseIsNeverReportedAsMoved(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	base.Bases[0] = snapshot.Base{Ref: "node@sha256:aaa", Digest: "sha256:aaa", Pinned: true}
	cur := oneStage(`RUN "npm run build"`, "bf:1")
	cur.Bases[0] = snapshot.Base{Ref: "node@sha256:aaa", Digest: "sha256:bbb", Pinned: true}
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 5000)

	rep := Diagnose(Input{Base: base, Current: cur})
	if got := findingsByRule(rep, "base_image_moved"); len(got) > 0 {
		t.Errorf("a pinned base was reported as having moved: %+v", got)
	}
}

// TestAStageRootedAtAnotherStageIsNotAnImageMove: `FROM builder AS runtime`
// records Base.Ref as the stage name. Treating that as an image ref would
// compare a digest that never existed.
func TestAStageRootedAtAnotherStageIsNotAnImageMove(t *testing.T) {
	mk := func(digest, runtimeFinal string) *snapshot.Snapshot {
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Bases: []snapshot.Base{
				{Stage: "builder", Ref: "node:20", Digest: digest},
				{Stage: "runtime", Ref: "builder"},
			},
			Stages: []snapshot.Stage{
				stage("builder", 0, "bf:"+digest, step(1, "FROM", "FROM node:20", "")),
				stage("runtime", 1, runtimeFinal, step(2, "FROM", "FROM builder", "")),
			},
			Edges: []snapshot.Edge{{From: "builder", To: "runtime", Via: "FROM", Step: 2}},
		}
	}
	rep := Diagnose(Input{Base: mk("sha256:a", "rf:1"), Current: mk("sha256:b", "rf:2")})

	moved := findingsByRule(rep, "base_image_moved")
	if len(moved) != 1 {
		t.Fatalf("got %d base moves, want exactly 1 (node:20): %+v", len(moved), moved)
	}
	if moved[0].Evidence.Key != "node:20" {
		t.Errorf("base move reported for ref %q, want node:20", moved[0].Evidence.Key)
	}
}

// --- Tier 2 evidence -----------------------------------------------------

// TestAnExpandedArgIsNamedRatherThanTheInstruction. Norm is post-ARG-expansion,
// so a changed --build-arg moves the key while the line in the file is
// identical. Blaming the instruction would be technically true and useless.
func TestAnExpandedArgIsNamedRatherThanTheInstruction(t *testing.T) {
	mk := func(version, final string) *snapshot.Snapshot {
		s := snapshot.Step{
			N: 2, Instr: "RUN", Text: "RUN npm ci --registry=$REGISTRY",
			Norm: `RUN "npm ci --registry=` + version + `"`, ArgsUsed: []string{"REGISTRY", "NODE_ENV"},
			Chain: "c:" + version,
		}
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Bases:  []snapshot.Base{{Ref: "node:20", Digest: "sha256:node"}},
			Env: snapshot.Env{BuildArgs: map[string]string{
				"REGISTRY": version, "NODE_ENV": "production",
			}},
			Stages: []snapshot.Stage{stage("", 0, final, step(1, "FROM", "FROM node:20", ""), s)},
		}
	}
	cur := mk("mirror-b", "f:2")
	cur.Stages[0].Steps[1] = observed(cur.Stages[0].Steps[1], 11000)

	rep := Diagnose(Input{Base: mk("mirror-a", "f:1"), Current: cur})

	roots := findingsByRule(rep, "cache_invalidated")
	if len(roots) != 1 {
		t.Fatalf("got %d roots, want 1: %+v", len(roots), roots)
	}
	if roots[0].Evidence.Kind != model.EvBuildArg || roots[0].Evidence.Key != "REGISTRY" {
		t.Errorf("evidence = %+v, want the changed build arg REGISTRY named", roots[0].Evidence)
	}
	if roots[0].Evidence.Before == nil || *roots[0].Evidence.Before != "mirror-a" {
		t.Errorf("evidence before = %v, want the old value", roots[0].Evidence.Before)
	}
}

// TestARedactedArgFallsBackToTheInstructionRatherThanAccusingTheWrongOne.
// Both sides read «redacted», so they compare equal — dcd cannot see which
// credential moved and must not name one it did not verify.
func TestARedactedArgFallsBackToTheInstructionRatherThanAccusingTheWrongOne(t *testing.T) {
	mk := func(norm, final string) *snapshot.Snapshot {
		s := snapshot.Step{
			N: 2, Instr: "RUN", Text: "RUN npm ci", Norm: norm,
			ArgsUsed: []string{"NPM_TOKEN"}, Chain: "c:" + norm,
		}
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Bases:  []snapshot.Base{{Ref: "node:20", Digest: "sha256:node"}},
			Env: snapshot.Env{BuildArgs: map[string]string{
				"NPM_TOKEN": snapshot.RedactedValue,
			}},
			Stages: []snapshot.Stage{stage("", 0, final, step(1, "FROM", "FROM node:20", ""), s)},
		}
	}
	cur := mk(`RUN "npm ci b"`, "f:2")
	cur.Stages[0].Steps[1] = observed(cur.Stages[0].Steps[1], 4000)

	rep := Diagnose(Input{Base: mk(`RUN "npm ci a"`, "f:1"), Current: cur})
	roots := findingsByRule(rep, "cache_invalidated")
	if len(roots) != 1 {
		t.Fatalf("got %d roots, want 1", len(roots))
	}
	if roots[0].Evidence.Kind == model.EvBuildArg {
		t.Error("a redacted arg was named as the changed value; its two sides are identical strings")
	}
	if roots[0].Evidence.Kind != model.EvInstructionText {
		t.Errorf("evidence kind = %q, want instruction_text as the honest fallback", roots[0].Evidence.Kind)
	}
}

// TestAChangedFilesetNamesTheFiles.
func TestAChangedFilesetNamesTheFiles(t *testing.T) {
	mk := func(setHash string, entries []snapshot.Entry, final string) *snapshot.Snapshot {
		copyStep := step(2, "COPY", `COPY [".","."]`, setHash)
		copyStep.Text = "COPY . ."
		copyStep.Fileset = &snapshot.Fileset{Count: 3, SetHash: setHash, Entries: entries}
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Bases:  []snapshot.Base{{Ref: "node:20", Digest: "sha256:node"}},
			Stages: []snapshot.Stage{stage("", 0, final, step(1, "FROM", "FROM node:20", ""), copyStep)},
		}
	}
	was := []snapshot.Entry{
		{Path: "src/a.ts", Mode: "0644", Hash: "h1"},
		{Path: "src/b.ts", Mode: "0644", Hash: "h2"},
		{Path: "gone.ts", Mode: "0644", Hash: "h3"},
	}
	now := []snapshot.Entry{
		{Path: "src/a.ts", Mode: "0644", Hash: "h1"},
		{Path: "src/b.ts", Mode: "0644", Hash: "CHANGED"},
		{Path: "src/c.ts", Mode: "0644", Hash: "h4"},
		{Path: "run.sh", Mode: "0755", Hash: "h5"},
	}
	cur := mk("set:2", now, "f:2")
	cur.Stages[0].Steps[1] = observed(cur.Stages[0].Steps[1], 7000)

	rep := Diagnose(Input{Base: mk("set:1", was, "f:1"), Current: cur})
	roots := findingsByRule(rep, "cache_invalidated")
	if len(roots) != 1 {
		t.Fatalf("got %d roots, want 1", len(roots))
	}
	ev := roots[0].Evidence
	if ev.Kind != model.EvFileset {
		t.Fatalf("evidence kind = %q, want fileset", ev.Kind)
	}
	if ev.Changed != 4 {
		t.Errorf("Changed = %d, want 4 (one edit, one removal, two additions)", ev.Changed)
	}
	byPath := map[string]model.ChangeKind{}
	for _, fc := range ev.Files {
		byPath[fc.Path] = fc.Kind
	}
	for path, want := range map[string]model.ChangeKind{
		"src/b.ts": model.ChangeContent,
		"gone.ts":  model.ChangeRemoved,
		"src/c.ts": model.ChangeAdded,
		"run.sh":   model.ChangeAdded,
	} {
		if byPath[path] != want {
			t.Errorf("%s classified as %q, want %q", path, byPath[path], want)
		}
	}
	if _, named := byPath["src/a.ts"]; named {
		t.Error("an unchanged file was listed as a change")
	}
}

// TestAModeOnlyChangeIsNamedAsSuch. Entries hash mode alongside content, so
// chmod +x busts the cache with no visible diff. "Nothing changed but it
// rebuilt" would be the report if this were dropped.
func TestAModeOnlyChangeIsNamedAsSuch(t *testing.T) {
	was := &snapshot.Fileset{Count: 1, SetHash: "s1", Entries: []snapshot.Entry{
		{Path: "run.sh", Mode: "0644", Hash: "h1"},
	}}
	now := &snapshot.Fileset{Count: 1, SetHash: "s2", Entries: []snapshot.Entry{
		{Path: "run.sh", Mode: "0755", Hash: "h1"},
	}}
	changes, complete, total, _ := (&pass{}).filesetChanges(was, now)
	if !complete || total != 1 || len(changes) != 1 {
		t.Fatalf("changes=%+v complete=%v total=%d", changes, complete, total)
	}
	if changes[0].Kind != model.ChangeMode {
		t.Errorf("kind = %q, want mode", changes[0].Kind)
	}
	if changes[0].Before != "0644" || changes[0].After != "0755" {
		t.Errorf("before/after = %q/%q, want the two modes", changes[0].Before, changes[0].After)
	}
}

// TestATruncatedEntryListWillNotBeCounted. SetHash covers every file, so the
// divergence is certain — but Entries is a sample past EntryCap, and a count
// derived from a sample is a number dcd cannot stand behind.
func TestATruncatedEntryListWillNotBeCounted(t *testing.T) {
	was := &snapshot.Fileset{Count: 5000, SetHash: "s1", Truncated: true,
		Entries: []snapshot.Entry{{Path: "a", Hash: "h1"}}}
	now := &snapshot.Fileset{Count: 5000, SetHash: "s2", Truncated: true,
		Entries: []snapshot.Entry{{Path: "a", Hash: "h2"}}}

	_, complete, total, _ := (&pass{}).filesetChanges(was, now)
	if complete {
		t.Fatal("a truncated fileset diff reported itself as complete")
	}
	if total == 0 {
		t.Error("the sampled changes were dropped entirely; they are still evidence")
	}

	p := &pass{}
	_, detail, ev := p.filesetEvidence(localCause{
		Stage: "s", Current: snapshot.Step{N: 2, Instr: "COPY", Fileset: now}, Base: snapshot.Step{Fileset: was},
	})
	if ev.Changed != 0 {
		t.Errorf("Changed = %d on a truncated diff, want 0 rather than a number from a sample", ev.Changed)
	}
	if !strings.Contains(detail, "sample") {
		t.Errorf("detail does not disclose that the list is partial: %q", detail)
	}
}

// TestManyChangedFilesInOneDirectoryBecomeOneLine. Four hundred changed paths
// are one problem; four hundred lines make it read as four hundred. The
// directory rollup is what turns the count into the message.
func TestManyChangedFilesInOneDirectoryBecomeOneLine(t *testing.T) {
	was := &snapshot.Fileset{Count: 400, SetHash: "s1"}
	now := &snapshot.Fileset{Count: 400, SetHash: "s2"}
	for i := 0; i < 400; i++ {
		p := fmt.Sprintf("src/f%03d.ts", i)
		was.Entries = append(was.Entries, snapshot.Entry{Path: p, Hash: "old"})
		now.Entries = append(now.Entries, snapshot.Entry{Path: p, Hash: "new"})
	}
	changes, complete, total, buildOutput := (&pass{}).filesetChanges(was, now)
	if !complete {
		t.Fatal("a complete-but-large diff reported itself as truncated")
	}
	if total != 400 {
		t.Errorf("total = %d, want the true count of 400", total)
	}
	if buildOutput != 0 {
		t.Errorf("buildOutput = %d, want 0: no ecosystem was supplied to classify with", buildOutput)
	}
	if len(changes) != 1 {
		t.Fatalf("got %d entries, want 1 rollup: %+v", len(changes), changes)
	}
	if changes[0].Path != "src/" || changes[0].Count != 400 {
		t.Errorf("rollup = %q x%d, want src/ x400", changes[0].Path, changes[0].Count)
	}
}

// TestShardedTreesRollUpPastTheImmediateParent is issue #2: content-addressed
// trees put a few files in each of many subdirectories, so no single parent
// says what happened. Covers shards both under and over the threshold.
func TestShardedTreesRollUpPastTheImmediateParent(t *testing.T) {
	for _, perShard := range []int{1, 12} {
		was := &snapshot.Fileset{SetHash: "s1"}
		now := &snapshot.Fileset{SetHash: "s2"}
		for shard := 0; shard < 50; shard++ {
			for i := 0; i < perShard; i++ {
				now.Entries = append(now.Entries, snapshot.Entry{
					Path: fmt.Sprintf("web/.cache/objects/%02x/%d", shard, i), Hash: "new"})
			}
		}
		// A lone edit elsewhere must stay named.
		now.Entries = append(now.Entries, snapshot.Entry{Path: "web/app.ts", Hash: "new"})

		changes, _, _, _ := (&pass{}).filesetChanges(was, now)
		if len(changes) != 2 || changes[0].Path != "web/.cache/objects/" ||
			changes[0].Count != 50*perShard || changes[1].Path != "web/app.ts" {
			t.Errorf("%d per shard: got %+v, want web/.cache/objects/ x%d and web/app.ts",
				perShard, changes, 50*perShard)
		}
	}
}

// TestAShardedSubtreeDoesNotSwallowTheEditsBesideIt: files and subdirectories
// are counted separately, so hand edits next to a churning tree stay named.
func TestAShardedSubtreeDoesNotSwallowTheEditsBesideIt(t *testing.T) {
	now := &snapshot.Fileset{SetHash: "s2"}
	for _, path := range []string{
		".git/HEAD", ".git/index", ".git/logs/x", ".git/refs/y",
		".git/objects/aa/1", ".git/objects/bb/2", ".git/objects/cc/3", ".git/objects/dd/4",
	} {
		now.Entries = append(now.Entries, snapshot.Entry{Path: path, Hash: "new"})
	}

	changes, _, _, _ := (&pass{}).filesetChanges(&snapshot.Fileset{SetHash: "s1"}, now)

	var got []string
	for _, c := range changes {
		got = append(got, c.Path)
	}
	want := ".git/objects/ .git/HEAD .git/index .git/logs/x .git/refs/y"
	if strings.Join(got, " ") != want {
		t.Errorf("entries = %v, want %s", got, want)
	}
}

// TestBuildOutputIsRolledUpAndCounted is the spec's highest-value layout: the
// `.dockerignore` variant, where the count and the classification are what make
// it actionable. Both are model fields, because a renderer cannot classify.
func TestBuildOutputIsRolledUpAndCounted(t *testing.T) {
	was := &snapshot.Fileset{Count: 1847, SetHash: "s1"}
	now := &snapshot.Fileset{Count: 1847, SetHash: "s2"}
	add := func(path, oldHash, newHash string) {
		if oldHash != "" {
			was.Entries = append(was.Entries, snapshot.Entry{Path: path, Hash: oldHash})
		}
		if newHash != "" {
			now.Entries = append(now.Entries, snapshot.Entry{Path: path, Hash: newHash})
		}
	}
	for i := 0; i < 308; i++ {
		add(fmt.Sprintf("dist/chunk-%03d.js", i), "old", "new")
	}
	for i := 0; i < 3; i++ {
		add(fmt.Sprintf(".next/cache/%d.pack", i), "old", "new")
	}
	add("src/api/client.ts", "old", "new")
	add("README.md", "old", "new")

	p := &pass{outputDirs: outputDirsFrom([]string{"dist", ".next/", ".next/cache"})}
	changes, complete, total, buildOutput := p.filesetChanges(was, now)

	if !complete {
		t.Fatal("reported truncated")
	}
	if total != 313 {
		t.Errorf("total = %d, want 313", total)
	}
	if buildOutput != 311 {
		t.Errorf("buildOutputChanged = %d, want 311 (308 in dist/ plus 3 in .next/cache/)", buildOutput)
	}

	byPath := map[string]model.FileChange{}
	for _, c := range changes {
		byPath[c.Path] = c
	}
	// The deepest matching output dir wins, so .next/cache/ absorbs its files
	// rather than the shallower .next/.
	if got := byPath[".next/cache/"]; got.Count != 3 || !got.BuildOutput {
		t.Errorf(".next/cache/ = %+v, want 3 files marked build output", got)
	}
	if _, wrong := byPath[".next/"]; wrong {
		t.Error(".next/ was used as the rollup instead of the more specific .next/cache/")
	}
	if got := byPath["dist/"]; got.Count != 308 || !got.BuildOutput {
		t.Errorf("dist/ = %+v, want 308 files marked build output", got)
	}
	// A build-output directory absorbs its files however few changed, but two
	// ordinary source edits stay named: those are the paths worth reading.
	for _, want := range []string{"src/api/client.ts", "README.md"} {
		c, ok := byPath[want]
		if !ok {
			t.Errorf("%s was rolled away; a single source edit must stay named", want)
			continue
		}
		if c.BuildOutput {
			t.Errorf("%s marked as build output", want)
		}
	}
	// Biggest first, so the line that carries the message leads.
	if changes[0].Path != "dist/" {
		t.Errorf("first entry = %q, want dist/ (the largest)", changes[0].Path)
	}
}

// TestASiblingDirectoryIsNotMistakenForBuildOutput. Prefix matching on "dist"
// would swallow "dist-old/" and "distribution/", and reporting someone's source
// directory as a build artifact next to a "safe to auto-apply" .dockerignore fix
// is how a tool deletes work.
func TestASiblingDirectoryIsNotMistakenForBuildOutput(t *testing.T) {
	was := &snapshot.Fileset{Count: 3, SetHash: "s1", Entries: []snapshot.Entry{
		{Path: "dist-old/keep.js", Hash: "a"},
		{Path: "distribution/keep.js", Hash: "a"},
		{Path: "dist/out.js", Hash: "a"},
	}}
	now := &snapshot.Fileset{Count: 3, SetHash: "s2", Entries: []snapshot.Entry{
		{Path: "dist-old/keep.js", Hash: "b"},
		{Path: "distribution/keep.js", Hash: "b"},
		{Path: "dist/out.js", Hash: "b"},
	}}

	p := &pass{outputDirs: outputDirsFrom([]string{"dist"})}
	changes, _, total, buildOutput := p.filesetChanges(was, now)
	if total != 3 {
		t.Fatalf("total = %d, want 3", total)
	}
	if buildOutput != 1 {
		t.Errorf("buildOutputChanged = %d, want 1: only dist/ is build output", buildOutput)
	}
	for _, c := range changes {
		if c.BuildOutput && c.Path != "dist/" {
			t.Errorf("%q marked as build output", c.Path)
		}
	}
}

// TestADirectoryEntryIsNotCountedAsAFile. A directory's Path ends in "/" with an
// empty Hash, and it participates in SetHash — but counting it would inflate a
// number printed as "N files".
func TestADirectoryEntryIsNotCountedAsAFile(t *testing.T) {
	was := &snapshot.Fileset{Count: 1, SetHash: "s1", Entries: []snapshot.Entry{
		{Path: "src/", Mode: "0755"},
	}}
	now := &snapshot.Fileset{Count: 1, SetHash: "s2", Entries: []snapshot.Entry{
		{Path: "src/", Mode: "0755"},
		{Path: "newdir/", Mode: "0755"},
		{Path: "a.txt", Hash: "h"},
	}}
	_, _, total, _ := (&pass{}).filesetChanges(was, now)
	if total != 1 {
		t.Errorf("total = %d, want 1: an added empty directory is a real invalidation "+
			"but it is not a changed file", total)
	}
}

// --- Tier 3 --------------------------------------------------------------

// TestUnexplainedMissIsSaidPlainlyRatherThanExplainedAway.
func TestUnexplainedMissIsSaidPlainlyRatherThanExplainedAway(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build"`, "bf:1") // identical inputs
	cur.Stages[0].Steps[0] = cached(cur.Stages[0].Steps[0])
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 22000)
	// A registry cache source, so Tier 0's eviction check stays silent: a
	// registry cache persists until something deletes the tag.
	cur.Env.CacheFrom = []snapshot.CacheRef{{Type: "registry", Raw: "type=registry,ref=x"}}

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code != model.VerdictUnexplainedMiss {
		t.Fatalf("verdict = %q, want unexplained_miss", rep.Verdict.Code)
	}
	if rep.Verdict.Confidence != model.Likely {
		t.Errorf("confidence = %q, want likely: Tier 3 is a hypothesis", rep.Verdict.Confidence)
	}
	if rep.Verdict.Roots != 0 {
		t.Errorf("Roots = %d, want 0: dcd found no root, which is the point", rep.Verdict.Roots)
	}
	found := findingsByRule(rep, "unexplained_miss")
	if len(found) != 1 {
		t.Fatalf("got %d unexplained_miss findings, want 1: %+v", len(found), found)
	}
	if found[0].Confidence != model.Likely {
		t.Errorf("finding confidence = %q, want likely", found[0].Confidence)
	}
	if got := found[0].Impact.WastedMS; got != 22000 {
		t.Errorf("Impact.WastedMS = %d, want 22000", got)
	}
	// The cached step must not be dragged in.
	if len(found[0].Impact.Steps) != 1 || found[0].Impact.Steps[0] != 3 {
		t.Errorf("Impact.Steps = %v, want just the step that missed", found[0].Impact.Steps)
	}
}

// TestAGHACacheSourceReadsAsEvictionRatherThanAsUnexplained. Same shape as the
// test above, but the only cache source expires on someone else's schedule.
// That is a Tier 0 answer with an action ("nothing to fix here"), not a Tier 3
// shrug.
func TestAGHACacheSourceReadsAsEvictionRatherThanAsUnexplained(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build"`, "bf:1")
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 22000)
	cur.Env.CacheFrom = []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}}
	cur.Env.CacheTo = []snapshot.CacheRef{{Type: "gha", Mode: "max", Raw: "type=gha,mode=max"}}

	rep := Diagnose(Input{Base: base, Current: cur})
	if rep.Verdict.Code != model.VerdictCacheUnavailable {
		t.Errorf("verdict = %q, want cache_unavailable (eviction)", rep.Verdict.Code)
	}
	if got := findingsByRule(rep, "unexplained_miss"); len(got) > 0 {
		t.Errorf("Tier 3 fired despite Tier 0 explaining the miss: %+v", got)
	}
}

// TestAFromVertexReportingUncachedIsNotWaste is a phantom-finding guard, and it
// was found by running the real binary, not by reading the code.
//
// BuildKit's FROM vertex reports cached=false routinely — it is image
// resolution and pull, not a restorable layer step, and
// internal/invoke/testdata/single-cached.rawjson has exactly that shape
// (cached=true on the RUN, false on the FROM). Counting it as a miss makes
// *every* build look like it wasted time, which has three consequences, all
// bad and all permanent:
//
//   - Tier 0's "did anything miss" gate is true on every build, so a mode=min
//     --cache-to gets reported on builds whose real steps all hit.
//   - Build.WastedMS is never zero, so --fail-on-waste fires forever.
//   - Tier 3 emits unexplained_miss for the FROM on every unchanged rebuild.
//
// This is the same class of mistake as hashing mtime into a fileset: a signal
// that is always on carries no information and destroys trust in the ones that
// mean something. A moved base image is Tier 1's job, with real evidence.
func TestAFromVertexReportingUncachedIsNotWaste(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build"`, "bf:1")
	// The steady state after any rebuild: FROM uncached, real work cached.
	cur.Stages[0].Steps[0] = observed(cur.Stages[0].Steps[0], 1200)
	cur.Stages[0].Steps[1] = cached(cur.Stages[0].Steps[1])
	cur.Stages[0].Steps[2] = cached(cur.Stages[0].Steps[2])
	// A mode-less --cache-to, which is what most CI configs actually have.
	cur.Env.CI = "github_actions"
	cur.Env.CacheFrom = []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}}
	cur.Env.CacheTo = []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}}

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code != model.VerdictFullyCached {
		t.Errorf("verdict = %q, want fully_cached: every real step hit, and a FROM "+
			"reporting uncached is the normal steady state", rep.Verdict.Code)
	}
	if len(rep.Findings) != 0 {
		t.Errorf("got %d findings on a build whose only 'miss' was the FROM: %+v",
			len(rep.Findings), rep.Findings)
	}
	if rep.Build.WastedMS != 0 {
		t.Errorf("Build.WastedMS = %d, want 0 — otherwise --fail-on-waste fires on every build",
			rep.Build.WastedMS)
	}
	// The observation itself is still reported honestly; it just carries no
	// attribution, because dcd is not claiming anyone wasted that time.
	from := rep.Steps[0]
	if from.Status != model.StatusMiss {
		t.Errorf("FROM status = %q, want the observed miss reported as-is", from.Status)
	}
	if from.Cause != nil {
		t.Errorf("FROM cause = %v, want nil: nothing was attributed to it", *from.Cause)
	}
}

// TestModeMinIsDiagnosedBeforeEviction is the ordering claim *inside* Tier 0.
//
// Both signals are present: the only cache source is gha, which does expire on
// someone else's schedule, and every input is identical. But cache-to exports
// mode=min, so no intermediate layer was ever written — there is nothing there
// to have been evicted. Reporting eviction first would blame GitHub's retention
// policy for a one-flag configuration bug and send the user to argue with the
// wrong system.
func TestModeMinIsDiagnosedBeforeEviction(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build"`, "bf:1")
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 18000)
	cur.Env.CacheFrom = []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}}
	cur.Env.CacheTo = []snapshot.CacheRef{{Type: "gha", Raw: "type=gha"}} // no mode = min

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code != model.VerdictCacheMisconfigured {
		t.Errorf("verdict = %q, want cache_misconfigured: an export that never wrote "+
			"intermediate layers has nothing to evict", rep.Verdict.Code)
	}
	if len(rep.Findings) != 1 {
		t.Fatalf("got %d findings, want 1: %+v", len(rep.Findings), rep.Findings)
	}
	if strings.Contains(rep.Findings[0].Title, "evict") {
		t.Errorf("eviction was reported ahead of the mode=min misconfiguration: %q", rep.Findings[0].Title)
	}
}

// TestAnUnmatchedStepIsReportedSeparatelyFromAMiss. An ObservedMissing step is
// a disagreement about the shape of the graph, not about a cache key. Folding
// it into unexplained_miss would bury dcd's only signal that its own step
// accounting has drifted from BuildKit's DAG.
func TestAnUnmatchedStepIsReportedSeparatelyFromAMiss(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build"`, "bf:1")
	cur.Stages[0].Steps[0] = cached(cur.Stages[0].Steps[0])
	cur.Stages[0].Steps[2].Observation = snapshot.ObservedMissing
	cur.Env.CacheFrom = []snapshot.CacheRef{{Type: "registry", Raw: "type=registry,ref=x"}}

	rep := Diagnose(Input{Base: base, Current: cur})

	if got := findingsByRule(rep, "step_model_divergence"); len(got) != 1 {
		t.Fatalf("got %d step_model_divergence findings, want 1: %+v", len(got), got)
	}
	if got := findingsByRule(rep, "unexplained_miss"); len(got) > 0 {
		t.Errorf("an unmatched step was also reported as a cache miss: %+v", got)
	}
	// It says nothing about wasted time, because it does not know any.
	if got := findingsByRule(rep, "step_model_divergence")[0].Impact.WastedMS; got != 0 {
		t.Errorf("Impact.WastedMS = %d, want 0: an unmatched step has no measured cost", got)
	}
}

// TestADivergedStageWithNoCauseIsReportedRatherThanCalledFullyCached is the
// backstop. Every known cause of this is caught by an earlier tier, so reaching
// it means dcd's own model has a hole — and without a finding the stage is
// claimed as collateral, contributes no root, and the verdict falls through to
// fully_cached on a build that rebuilt.
func TestADivergedStageWithNoCauseIsReportedRatherThanCalledFullyCached(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build"`, "bf:1")
	// Identical steps, but the stage's ChainFinal moved: nothing in the model
	// can explain it.
	cur.Stages[0].ChainFinal = "bf:mystery"
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 6000)
	cur.Env.CacheFrom = []snapshot.CacheRef{{Type: "registry", Raw: "type=registry,ref=x"}}

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code == model.VerdictFullyCached {
		t.Fatal("a stage whose chain moved unexplained produced a fully_cached verdict")
	}
	found := findingsByRule(rep, "unexplained_divergence")
	if len(found) != 1 {
		t.Fatalf("got %d unexplained_divergence findings, want 1: %+v", len(found), found)
	}
	if found[0].Confidence == model.Certain {
		t.Error("dcd claimed certainty about something it just said it cannot name")
	}
}

// --- report assembly -----------------------------------------------------

// TestStepCausesComeFromTheTiersNotFromPosition. A root is not necessarily the
// first miss in its stage, and the renderer's bold-MISS versus dim-miss
// distinction depends entirely on reading the computed cause.
func TestStepCausesComeFromTheTiersNotFromPosition(t *testing.T) {
	mk := func(runNorm, final string) *snapshot.Snapshot {
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Bases: []snapshot.Base{
				{Stage: "builder", Ref: "node:20", Digest: "sha256:node"},
				{Stage: "runtime", Ref: "alpine", Digest: "sha256:alpine"},
			},
			Stages: []snapshot.Stage{
				stage("builder", 0, "bf:"+final,
					step(1, "FROM", "FROM node:20", ""),
					step(2, "RUN", runNorm, ""),
				),
				stage("runtime", 1, "rf:"+final,
					step(3, "FROM", "FROM alpine", ""),
					step(4, "COPY", `COPY --from=builder ["/dist","./"]`, ""),
					step(5, "RUN", `RUN "npm start"`, ""),
				),
			},
			Edges: []snapshot.Edge{{From: "builder", To: "runtime", Via: "COPY --from", Step: 4}},
		}
	}
	cur := mk(`RUN "npm run build --prod"`, "2")
	cur.Stages[0].Steps[0] = cached(cur.Stages[0].Steps[0])
	cur.Stages[0].Steps[1] = observed(cur.Stages[0].Steps[1], 30000)
	cur.Stages[1].Steps[0] = cached(cur.Stages[1].Steps[0])
	cur.Stages[1].Steps[1] = observed(cur.Stages[1].Steps[1], 500)
	cur.Stages[1].Steps[2] = observed(cur.Stages[1].Steps[2], 800)

	rep := Diagnose(Input{Base: mk(`RUN "npm run build"`, "1"), Current: cur})

	byN := map[int]model.Step{}
	for _, s := range rep.Steps {
		byN[s.N] = s
	}
	if byN[2].Cause == nil || *byN[2].Cause != model.CauseRoot {
		t.Errorf("step 2 cause = %v, want root", byN[2].Cause)
	}
	// Step 4 is the first miss in `runtime`, and it is collateral, not a root.
	if byN[4].Cause == nil || *byN[4].Cause != model.CauseCollateral {
		t.Errorf("step 4 cause = %v, want collateral: it is the first miss in its stage but not a root",
			byN[4].Cause)
	}
	for _, n := range []int{1, 3} {
		if byN[n].Status != model.StatusCached || byN[n].Cause != nil {
			t.Errorf("step %d: status=%q cause=%v, want cached with no cause", n, byN[n].Status, byN[n].Cause)
		}
	}
	if rep.Build.WastedMS != 31300 {
		t.Errorf("Build.WastedMS = %d, want 31300", rep.Build.WastedMS)
	}
}

// TestPerRootWasteOverlapsAndDoesNotSumToTheBuildTotal pins the consequence of
// counterfactual attribution, so a future reader does not "fix" it. A root's
// figure answers "what does this cost me"; the build's answers "what did this
// build waste". Only the second is a total.
func TestPerRootWasteOverlapsAndDoesNotSumToTheBuildTotal(t *testing.T) {
	mk := func(a, b, final string) *snapshot.Snapshot {
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Bases:  []snapshot.Base{{Ref: "node:20", Digest: "sha256:node"}},
			Stages: []snapshot.Stage{stage("", 0, final,
				step(1, "FROM", "FROM node:20", ""),
				step(2, "RUN", a, ""),
				step(3, "RUN", b, ""),
			)},
		}
	}
	cur := mk(`RUN "a2"`, `RUN "b2"`, "f:2")
	cur.Stages[0].Steps[0] = cached(cur.Stages[0].Steps[0])
	cur.Stages[0].Steps[1] = observed(cur.Stages[0].Steps[1], 10000)
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 5000)

	rep := Diagnose(Input{Base: mk(`RUN "a1"`, `RUN "b1"`, "f:1"), Current: cur})
	roots := findingsByRule(rep, "cache_invalidated")
	if len(roots) != 2 {
		t.Fatalf("got %d roots, want 2 independent local causes: %+v", len(roots), roots)
	}
	if roots[0].Impact.WastedMS != 15000 {
		t.Errorf("primary charged %d, want 15000 (its own step onward)", roots[0].Impact.WastedMS)
	}
	if roots[1].Impact.WastedMS != 5000 {
		t.Errorf("secondary charged %d, want 5000 — what it costs once the primary is fixed, not 0",
			roots[1].Impact.WastedMS)
	}
	if rep.Build.WastedMS != 15000 {
		t.Errorf("Build.WastedMS = %d, want 15000: the build's real waste, not the sum of roots",
			rep.Build.WastedMS)
	}
}

// TestTheRepresentativeIsChosenByTheDocumentedTieBreak. RootCause is singular,
// so which finding it points at has to be deterministic or goldens move.
func TestTheRepresentativeIsChosenByTheDocumentedTieBreak(t *testing.T) {
	p := &pass{stages: map[string]*snapshot.Stage{
		"early": {Name: "early", Index: 0},
		"late":  {Name: "late", Index: 5},
	}}
	loc := func(stageName string, n int) *model.Location {
		return &model.Location{Stage: stageName, Step: n}
	}
	cases := []struct {
		name string
		a, b model.Finding
		want string // the ID that must win
	}{
		{
			name: "lowest tier wins even with less waste",
			a:    model.Finding{ID: "f_01", Tier: 1, Impact: model.Impact{WastedMS: 10}, Location: loc("late", 9)},
			b:    model.Finding{ID: "f_02", Tier: 2, Impact: model.Impact{WastedMS: 9999}, Location: loc("early", 1)},
			want: "f_01",
		},
		{
			name: "within a tier, the most waste wins",
			a:    model.Finding{ID: "f_01", Tier: 2, Impact: model.Impact{WastedMS: 10}, Location: loc("early", 1)},
			b:    model.Finding{ID: "f_02", Tier: 2, Impact: model.Impact{WastedMS: 20}, Location: loc("late", 9)},
			want: "f_02",
		},
		{
			name: "tied on waste, the earlier stage wins",
			a:    model.Finding{ID: "f_01", Tier: 2, Impact: model.Impact{WastedMS: 10}, Location: loc("late", 1)},
			b:    model.Finding{ID: "f_02", Tier: 2, Impact: model.Impact{WastedMS: 10}, Location: loc("early", 9)},
			want: "f_02",
		},
		{
			name: "tied on stage, the earlier step wins",
			a:    model.Finding{ID: "f_01", Tier: 2, Impact: model.Impact{WastedMS: 10}, Location: loc("early", 9)},
			b:    model.Finding{ID: "f_02", Tier: 2, Impact: model.Impact{WastedMS: 10}, Location: loc("early", 3)},
			want: "f_02",
		},
		{
			name: "fully tied, the lower ID wins so the order is total",
			a:    model.Finding{ID: "f_01", Tier: 2, Impact: model.Impact{WastedMS: 10}, Location: loc("early", 3)},
			b:    model.Finding{ID: "f_02", Tier: 2, Impact: model.Impact{WastedMS: 10}, Location: loc("early", 3)},
			want: "f_01",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.a.Rule, tc.b.Rule = "cache_invalidated", "cache_invalidated"
			// Both orderings, so the answer cannot depend on input order.
			for _, findings := range [][]model.Finding{{tc.a, tc.b}, {tc.b, tc.a}} {
				got := p.representative(findings)
				if got == nil {
					t.Fatal("no representative chosen")
				}
				if *got != tc.want {
					t.Errorf("representative = %q, want %q", *got, tc.want)
				}
			}
		})
	}
}

// TestAdviceIsSuppressedOnlyWhenThereIsNothingToExplain wires the Tier 4 gate
// to the real verdict. The FullyCached proxy it replaced is gone, not kept as a
// fallback: two sources for one fact drift.
func TestAdviceIsSuppressedOnlyWhenThereIsNothingToExplain(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")

	fullyCached := oneStage(`RUN "npm run build"`, "bf:1")
	for i := range fullyCached.Stages[0].Steps {
		fullyCached.Stages[0].Steps[i] = cached(fullyCached.Stages[0].Steps[i])
	}
	if rep := Diagnose(Input{Base: base, Current: fullyCached, Advice: adviceInput()}); len(rep.Findings) != 0 {
		t.Errorf("advice printed on a fully cached build: %+v", rep.Findings)
	}
	// ...unless the user asked for it.
	forced := Diagnose(Input{Base: base, Current: fullyCached, Advice: adviceInput(), ForceAdvice: true})
	if len(forced.Findings) == 0 {
		t.Error("--show-advice was ignored on a fully cached build")
	}
	for _, f := range forced.Findings {
		if f.Confidence != model.Advisory {
			t.Errorf("advice finding %q has confidence %q; Tier 4 must never be able to fail CI",
				f.Rule, f.Confidence)
		}
	}
	// On a first run, advice is the only thing dcd has to say.
	first := Diagnose(Input{Current: fullyCached, Advice: adviceInput()})
	if len(first.Findings) == 0 {
		t.Error("no advice on a first run, where static analysis is the whole output")
	}
}

// TestAnomaliesBecomeFindingsRatherThanDisappearing.
func TestAnomaliesBecomeFindingsRatherThanDisappearing(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build"`, "bf:2")
	// An edge naming a stage that does not exist — what an imported bundle from
	// another dcd can contain.
	cur.Edges = []snapshot.Edge{{From: "ghost", To: "0", Via: "COPY --from", Step: 3}}
	cur.Stages[0].Steps[2].Instr = "COPY"
	cur.Stages[0].Steps[2].Norm = `COPY --from=ghost ["/x","./"]`
	base.Stages[0].Steps[2].Instr = "COPY"
	base.Stages[0].Steps[2].Norm = `COPY --from=ghost ["/x","./"]`
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 100)
	cur.Env.CacheFrom = []snapshot.CacheRef{{Type: "registry", Raw: "type=registry,ref=x"}}

	rep := Diagnose(Input{Base: base, Current: cur})
	found := findingsByRule(rep, "diagnosis_anomaly")
	if len(found) == 0 {
		t.Fatal("an unresolvable edge vanished instead of being reported")
	}
	if !strings.Contains(found[0].Detail, "ghost") {
		t.Errorf("the anomaly does not name the missing stage: %q", found[0].Detail)
	}
}

// TestBuildSectionCarriesBaselineIdentity.
func TestBuildSectionCarriesBaselineIdentity(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	base.Run, base.TS = "01BASELINE", time.Date(2026, 8, 26, 10, 0, 0, 0, time.UTC)
	cur := oneStage(`RUN "npm run build"`, "bf:1")
	cur.Run, cur.TS = "01CURRENT", base.TS.Add(90*time.Second)
	cur.BuildID, cur.DurationMS = "series-abc", 12345

	rep := Diagnose(Input{Base: base, Current: cur, ToolVersion: "0.2.0"})
	if rep.Schema != model.SchemaVersion || rep.ToolVersion != "0.2.0" {
		t.Errorf("schema/version = %d/%q", rep.Schema, rep.ToolVersion)
	}
	if rep.Build.ID != "series-abc" || rep.Build.Run != "01CURRENT" || rep.Build.DurationMS != 12345 {
		t.Errorf("build identity not carried: %+v", rep.Build)
	}
	if rep.Build.BaselineRun == nil || *rep.Build.BaselineRun != "01BASELINE" {
		t.Errorf("BaselineRun = %v, want 01BASELINE", rep.Build.BaselineRun)
	}
	if rep.Build.BaselineAgeS == nil || *rep.Build.BaselineAgeS != 90 {
		t.Errorf("BaselineAgeS = %v, want 90", rep.Build.BaselineAgeS)
	}
}

// TestEnvSectionFoldsInDigestChanged, so a --json consumer does not need the
// baseline snapshot to see that a tag moved.
func TestEnvSectionFoldsInDigestChanged(t *testing.T) {
	base := sharedBaseSnapshot("sha256:node-a")
	cur := sharedBaseSnapshot("sha256:node-b")
	cur.Env.Driver, cur.Env.BuildxVersion = "docker-container", "v0.36.1"

	rep := Diagnose(Input{Base: base, Current: cur})
	if rep.Env.Driver != "docker-container" || rep.Env.BuildxVersion != "v0.36.1" {
		t.Errorf("env not carried: %+v", rep.Env)
	}
	if len(rep.Env.Bases) != 2 {
		t.Fatalf("got %d base views, want 2", len(rep.Env.Bases))
	}
	for _, b := range rep.Env.Bases {
		if !b.DigestChanged {
			t.Errorf("stage %s: DigestChanged = false, but the shared ref moved", b.Stage)
		}
	}
	// Sorted, so a golden does not depend on map order.
	if rep.Env.Bases[0].Stage != "builder" || rep.Env.Bases[1].Stage != "runtime" {
		t.Errorf("base views are not in stable order: %+v", rep.Env.Bases)
	}
}

// TestACacheHitContradictsAStaticDivergenceRatherThanBecomingAVerdict is the
// mirror image of Tier 3's "chain identical, yet missed" backstop: a step
// whose tracked inputs changed, per the baseline comparison, that BuildKit
// nonetheless served from cache in this build (a shared --cache-from, a
// branch switched back and forth, or a chain input dcd weighs more strictly
// than BuildKit's actual key are the ordinary real-world causes).
//
// Before this gate existed, Tier 2's local-cause classification was purely
// static and never consulted the current build's own observation, so it
// would confidently report "Cache broke at step 3" — cache_invalidated,
// Severity Error, a named root — on a build whose own Build.WastedMS is
// honestly 0 and whose own step table says that exact step is CACHED. A
// reader who checked either number found the headline was wrong on a build
// that, in reality, hit its cache completely.
func TestACacheHitContradictsAStaticDivergenceRatherThanBecomingAVerdict(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build --prod"`, "bf:2") // Norm genuinely differs
	cur.Stages[0].Steps[0] = cached(cur.Stages[0].Steps[0])
	cur.Stages[0].Steps[1] = cached(cur.Stages[0].Steps[1])
	cur.Stages[0].Steps[2] = cached(cur.Stages[0].Steps[2]) // yet BuildKit served it from cache

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code != model.VerdictFullyCached {
		t.Errorf("verdict = %q, want fully_cached: nothing was actually wasted", rep.Verdict.Code)
	}
	if rep.Verdict.Roots != 0 {
		t.Errorf("Verdict.Roots = %d, want 0 — a contradicted cause must not count as a root",
			rep.Verdict.Roots)
	}
	if rep.Build.WastedMS != 0 {
		t.Errorf("Build.WastedMS = %d, want 0", rep.Build.WastedMS)
	}
	if got := findingsByRule(rep, "cache_invalidated"); len(got) != 0 {
		t.Errorf("a contradicted static divergence was still reported as cache_invalidated: %+v", got)
	}

	found := findingsByRule(rep, "cache_hit_despite_divergence")
	if len(found) != 1 {
		t.Fatalf("got %d cache_hit_despite_divergence findings, want 1: %+v", len(found), found)
	}
	f := found[0]
	if f.Severity != model.SeverityInfo {
		t.Errorf("severity = %q, want info — this must never look like a build failure", f.Severity)
	}
	if f.Impact.WastedMS != 0 {
		t.Errorf("Impact.WastedMS = %d, want 0: nothing was wasted", f.Impact.WastedMS)
	}
	if !strings.Contains(f.Detail, "cache anyway") && !strings.Contains(f.Detail, "cache regardless") &&
		!strings.Contains(f.Detail, "served this step from cache") {
		t.Errorf("detail does not explain the cache hit: %q", f.Detail)
	}

	// The step table must agree: CACHED, no cause, exactly what a renderer
	// would need to *not* recompute the same wrong verdict on its own.
	step3 := rep.Steps[2]
	if step3.Status != model.StatusCached {
		t.Errorf("step 3 status = %q, want cached", step3.Status)
	}
	if step3.Cause != nil {
		t.Errorf("step 3 cause = %v, want nil: it was not treated as a root", *step3.Cause)
	}
}

// TestAGenuineMissIsUnaffectedByTheContradictionGate makes sure the new gate
// is narrow: a step that really did miss must still report as a normal root,
// exactly as before.
func TestAGenuineMissIsUnaffectedByTheContradictionGate(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build --prod"`, "bf:2")
	cur.Stages[0].Steps[0] = cached(cur.Stages[0].Steps[0])
	cur.Stages[0].Steps[1] = cached(cur.Stages[0].Steps[1])
	cur.Stages[0].Steps[2] = observed(cur.Stages[0].Steps[2], 9000) // a real miss

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code != model.VerdictCacheInvalidated {
		t.Errorf("verdict = %q, want cache_invalidated", rep.Verdict.Code)
	}
	if got := findingsByRule(rep, "cache_hit_despite_divergence"); len(got) != 0 {
		t.Errorf("a genuine miss was routed through the contradiction gate: %+v", got)
	}
	if got := findingsByRule(rep, "cache_invalidated"); len(got) != 1 {
		t.Fatalf("got %d cache_invalidated findings, want 1", len(got))
	}
}

// TestADegradedRecordHasNothingToContradictTheStaticModelWith: with no
// per-step observation at all, the gate must not fire — there is no evidence
// to contradict the static divergence with, so the ordinary cache_invalidated
// verdict (at Likely confidence, per the degraded-run rule) still stands.
func TestADegradedRecordHasNothingToContradictTheStaticModelWith(t *testing.T) {
	base := oneStage(`RUN "npm run build"`, "bf:1")
	cur := oneStage(`RUN "npm run build --prod"`, "bf:2")
	cur.Degraded, cur.DegradedReason = true, "--progress=plain"
	// Steps are left with the zero Observation value: nothing was observed.

	rep := Diagnose(Input{Base: base, Current: cur})

	if rep.Verdict.Code != model.VerdictCacheInvalidated {
		t.Errorf("verdict = %q, want cache_invalidated: a degraded record has nothing to contradict "+
			"the static model with", rep.Verdict.Code)
	}
	if got := findingsByRule(rep, "cache_hit_despite_divergence"); len(got) != 0 {
		t.Errorf("the contradiction gate fired with no observation to contradict anything: %+v", got)
	}
}

// TestNilCurrentIsSafe: Diagnose is called from a path where a snapshot may
// have failed to assemble.
func TestNilCurrentIsSafe(t *testing.T) {
	rep := Diagnose(Input{})
	if len(rep.Findings) != 0 || len(rep.Steps) != 0 {
		t.Errorf("nil input produced output: %+v", rep)
	}
}

// --- helpers -------------------------------------------------------------

// oneStage is the simplest diffable snapshot: one unnamed stage, FROM/WORKDIR/RUN.
func oneStage(runNorm, final string) *snapshot.Snapshot {
	return &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Bases:  []snapshot.Base{{Ref: "node:20", Digest: "sha256:node"}},
		Stages: []snapshot.Stage{stage("", 0, final,
			step(1, "FROM", "FROM node:20", ""),
			step(2, "WORKDIR", `WORKDIR "/app"`, ""),
			withText(step(3, "RUN", runNorm, ""), runNorm),
		)},
	}
}

// sharedBaseSnapshot is the deduplication shape: two stages on one base ref.
func sharedBaseSnapshot(digest string) *snapshot.Snapshot {
	return &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Bases: []snapshot.Base{
			{Stage: "builder", Ref: "node:20", Digest: digest},
			{Stage: "runtime", Ref: "node:20", Digest: digest},
		},
		Stages: []snapshot.Stage{
			stage("builder", 0, "bf:"+digest,
				step(1, "FROM", "FROM node:20", ""),
				step(2, "RUN", `RUN "npm run build"`, ""),
			),
			stage("runtime", 1, "rf:"+digest,
				step(3, "FROM", "FROM node:20", ""),
				step(4, "RUN", `RUN "npm ci --omit=dev"`, ""),
			),
		},
	}
}

// twoBaseSnapshot has one stage on node:20 and an independent one on alpine, so
// a move in the first cannot explain a change in the second.
func twoBaseSnapshot(nodeDigest, assetsRun, builderFinal, assetsFinal string) *snapshot.Snapshot {
	return &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Bases: []snapshot.Base{
			{Stage: "builder", Ref: "node:20", Digest: nodeDigest},
			{Stage: "assets", Ref: "alpine:3.20", Digest: "sha256:alpine"},
		},
		Stages: []snapshot.Stage{
			stage("builder", 0, builderFinal,
				step(1, "FROM", "FROM node:20", ""),
				step(2, "RUN", `RUN "npm run build"`, ""),
			),
			stage("assets", 1, assetsFinal,
				step(3, "FROM", "FROM alpine:3.20", ""),
				withText(step(4, "RUN", assetsRun, ""), assetsRun),
			),
		},
	}
}

func withText(s snapshot.Step, text string) snapshot.Step {
	s.Text = text
	return s
}

// adviceInput is a minimal Tier 4 input: enough for at least one rule to fire,
// so the gate is exercised against real findings rather than an empty slice.
func adviceInput() *rules.Input {
	return &rules.Input{
		Dockerfile: nil,
		Context:    rules.ContextSummary{Root: "/repo", Dockerfile: "Dockerfile"},
		Bases: map[string]rules.BaseInfo{
			"": {Ref: "node:20", Digest: "sha256:node"},
		},
	}
}

func findingsByRule(rep model.Report, rule string) []model.Finding {
	var out []model.Finding
	for _, f := range rep.Findings {
		if f.Rule == rule {
			out = append(out, f)
		}
	}
	return out
}

func findingByID(t *testing.T, rep model.Report, id string) model.Finding {
	t.Helper()
	for _, f := range rep.Findings {
		if f.ID == id {
			return f
		}
	}
	t.Fatalf("no finding with id %q in %+v", id, rep.Findings)
	return model.Finding{}
}
