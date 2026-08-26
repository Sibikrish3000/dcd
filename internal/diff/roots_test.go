package diff

import (
	"testing"
	"time"

	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// These tests are built from hand-written snapshot pairs, with no Docker and
// no filesystem: that is the whole point of keeping findRoots free of I/O and
// of the model package.

// step builds one snapshot step. norm carries the instruction identity that
// the chain hashes; setHash is empty for a step that reads no context.
func step(n int, instr, norm, setHash string) snapshot.Step {
	s := snapshot.Step{N: n, Instr: instr, Norm: norm, Chain: "chain:" + norm + setHash}
	if setHash != "" {
		s.Fileset = &snapshot.Fileset{Count: 1, SetHash: setHash}
	}
	return s
}

func stage(name string, index int, final string, steps ...snapshot.Step) snapshot.Stage {
	return snapshot.Stage{Name: name, Index: index, Steps: steps, ChainFinal: final}
}

// threeStageSnapshot is the shape from the multi-root scenario: builder and
// assets are independent, runtime consumes both.
//
//	builder  N=1..4   FROM alpine / WORKDIR / COPY . . / RUN build
//	assets   N=5..8   FROM alpine / WORKDIR / COPY assets/ / RUN gzip
//	runtime  N=9..12  FROM node / COPY --from=builder / COPY --from=assets / RUN npm ci
func threeStageSnapshot(builderRun, assetsSet, builderFinal, assetsFinal, runtimeFinal string) *snapshot.Snapshot {
	return &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Bases:  []snapshot.Base{{Stage: "builder", Ref: "alpine", Digest: "sha256:alpine"}},
		Stages: []snapshot.Stage{
			stage("builder", 0, builderFinal,
				step(1, "FROM", "FROM alpine", ""),
				step(2, "WORKDIR", `WORKDIR "/app"`, ""),
				step(3, "RUN", builderRun, ""),
				step(4, "COPY", `COPY [".","."]`, "set:src"),
			),
			stage("assets", 1, assetsFinal,
				step(5, "FROM", "FROM alpine", ""),
				step(6, "WORKDIR", `WORKDIR "/a"`, ""),
				step(7, "COPY", `COPY ["assets/","./"]`, assetsSet),
				step(8, "RUN", `RUN "gzip -r ."`, ""),
			),
			stage("runtime", 2, runtimeFinal,
				step(9, "FROM", "FROM node:20-alpine", ""),
				step(10, "COPY", `COPY --from=builder ["/app/dist","./dist"]`, ""),
				step(11, "COPY", `COPY --from=assets ["/a/out","./out"]`, ""),
				step(12, "RUN", `RUN "npm ci --omit=dev"`, ""),
			),
		},
		Edges: []snapshot.Edge{
			{From: "builder", To: "runtime", Via: "COPY --from", Step: 10},
			{From: "assets", To: "runtime", Via: "COPY --from", Step: 11},
		},
	}
}

// TestTwoIndependentStagesAreTwoRoots is the scenario the multi-root design
// exists for: builder busts at its RUN, assets busts at its COPY, and the two
// are unrelated. Reporting one as collateral of the other would attribute one
// bust's fallout to the other's cause.
func TestTwoIndependentStagesAreTwoRoots(t *testing.T) {
	base := threeStageSnapshot(`RUN "npm run build"`, "set:assets-v1", "bf:1", "af:1", "rf:1")
	cur := threeStageSnapshot(`RUN "npm run build --prod"`, "set:assets-v2", "bf:2", "af:2", "rf:2")

	got := findRoots(base, cur)

	if len(got.Roots) != 2 {
		t.Fatalf("got %d roots, want 2: %+v", len(got.Roots), got.Roots)
	}
	if got.Roots[0].Stage != "builder" || got.Roots[0].StepIdx != 2 || got.Roots[0].Kind != causeNorm {
		t.Errorf("root 0 = %+v, want builder step index 2 via norm", got.Roots[0])
	}
	if got.Roots[1].Stage != "assets" || got.Roots[1].StepIdx != 2 || got.Roots[1].Kind != causeFileset {
		t.Errorf("root 1 = %+v, want assets step index 2 via fileset", got.Roots[1])
	}
	for _, r := range got.Roots {
		if !r.Primary {
			t.Errorf("root %+v is not Primary; each is the first cause in its own stage", r)
		}
	}

	// runtime consumed both busted producers and has no local cause of its
	// own, so it is pure collateral — not a third root.
	rt := stageByName(t, got, "runtime")
	if len(rt.Local) != 0 {
		t.Errorf("runtime has %d local causes, want 0: %+v", len(rt.Local), rt.Local)
	}
	if !rt.Diverged {
		t.Error("runtime's ChainFinal did not move, but it consumes two stages that did")
	}
	if len(rt.Upstream) != 2 {
		t.Fatalf("runtime has %d upstream attributions, want 2: %+v", len(rt.Upstream), rt.Upstream)
	}
	// Each collateral step names its own specific producer, so a report can
	// say which one rather than a vague "downstream".
	if rt.Upstream[0].Producer != "builder" || rt.Upstream[0].StepIdx != 1 {
		t.Errorf("upstream 0 = %+v, want builder at step index 1", rt.Upstream[0])
	}
	if rt.Upstream[1].Producer != "assets" || rt.Upstream[1].StepIdx != 2 {
		t.Errorf("upstream 1 = %+v, want assets at step index 2", rt.Upstream[1])
	}
}

// TestConsumerWithItsOwnChangeIsAlsoARoot is the case an elimination pass
// would have destroyed. runtime is collateral of builder AND has its own
// independent change; fixing builder does not fix the latter, so suppressing
// it would make dcd's diagnosis incomplete on the very next build.
func TestConsumerWithItsOwnChangeIsAlsoARoot(t *testing.T) {
	base := threeStageSnapshot(`RUN "npm run build"`, "set:assets", "bf:1", "af:1", "rf:1")
	cur := threeStageSnapshot(`RUN "npm run build --prod"`, "set:assets", "bf:2", "af:1", "rf:2")
	// runtime's last step changes independently of anything upstream.
	cur.Stages[2].Steps[3] = step(12, "RUN", `RUN "npm ci --omit=dev --ignore-scripts"`, "")

	got := findRoots(base, cur)

	if len(got.Roots) != 2 {
		t.Fatalf("got %d roots, want 2 (builder's and runtime's own): %+v", len(got.Roots), got.Roots)
	}
	if got.Roots[0].Stage != "builder" {
		t.Errorf("root 0 = %+v, want builder", got.Roots[0])
	}

	rtRoot := got.Roots[1]
	if rtRoot.Stage != "runtime" || rtRoot.StepIdx != 3 || rtRoot.Kind != causeNorm {
		t.Errorf("root 1 = %+v, want runtime step index 3 via norm", rtRoot)
	}
	if !rtRoot.Primary {
		t.Error("runtime's own change is its first local cause, so it is that stage's primary")
	}

	// It is a root *and* the stage still records why its earlier step moved.
	rt := stageByName(t, got, "runtime")
	if len(rt.Upstream) != 1 || rt.Upstream[0].Producer != "builder" {
		t.Errorf("runtime upstream = %+v, want one attribution to builder", rt.Upstream)
	}
	// assets did not move, so runtime's COPY --from=assets is not collateral.
	for _, u := range rt.Upstream {
		if u.Producer == "assets" {
			t.Error("runtime attributed collateral to assets, whose ChainFinal never moved")
		}
	}
}

// TestSecondLocalCauseInOneStageIsAlsoARoot: the first cause carries the
// waste, but a later independent one is still real and still needs fixing.
func TestSecondLocalCauseInOneStageIsAlsoARoot(t *testing.T) {
	base := threeStageSnapshot(`RUN "npm run build"`, "set:assets", "bf:1", "af:1", "rf:1")
	cur := threeStageSnapshot(`RUN "npm run build --prod"`, "set:assets", "bf:2", "af:1", "rf:1")
	// builder's COPY fileset also moves, after its RUN already did.
	cur.Stages[0].Steps[3] = step(4, "COPY", `COPY [".","."]`, "set:src-v2")

	got := findRoots(base, cur)

	builder := stageByName(t, got, "builder")
	if len(builder.Local) != 2 {
		t.Fatalf("builder has %d local causes, want 2: %+v", len(builder.Local), builder.Local)
	}
	if !builder.Local[0].Primary {
		t.Error("the first local cause in a stage must be Primary: it carries the waste")
	}
	if builder.Local[1].Primary {
		t.Error("a later local cause must not be Primary: its marginal waste this build is zero")
	}
	if builder.Local[1].Kind != causeFileset {
		t.Errorf("second cause kind = %q, want fileset", builder.Local[1].Kind)
	}
}

// TestNormChangeOnAnEdgeStepIsALocalCause: a COPY --from whose own text
// changed is a local cause whether or not its producer also moved. Making this
// conditional on the producer being unchanged would lose one of two real,
// simultaneous causes.
func TestNormChangeOnAnEdgeStepIsALocalCause(t *testing.T) {
	base := threeStageSnapshot(`RUN "npm run build"`, "set:assets", "bf:1", "af:1", "rf:1")
	// builder moves AND runtime's COPY --from gains a --chown.
	cur := threeStageSnapshot(`RUN "npm run build --prod"`, "set:assets", "bf:2", "af:1", "rf:2")
	cur.Stages[2].Steps[1] = step(10, "COPY", `COPY --from=builder --chown=app ["/app/dist","./dist"]`, "")

	got := findRoots(base, cur)

	rt := stageByName(t, got, "runtime")
	if len(rt.Local) != 1 {
		t.Fatalf("runtime has %d local causes, want 1 (the edited COPY --from): %+v", len(rt.Local), rt.Local)
	}
	if rt.Local[0].StepIdx != 1 || rt.Local[0].Kind != causeNorm {
		t.Errorf("runtime local cause = %+v, want step index 1 via norm", rt.Local[0])
	}
	// The step is a local cause, so it is not also counted as collateral.
	for _, u := range rt.Upstream {
		if u.StepIdx == 1 {
			t.Error("the edited COPY --from was counted as both a local cause and collateral")
		}
	}
}

// TestPureCollateralStageHasNoRoots: a stage whose only divergence comes from
// upstream must never enter the root set. This is what makes an elimination
// pass unnecessary rather than merely redundant.
func TestPureCollateralStageHasNoRoots(t *testing.T) {
	base := threeStageSnapshot(`RUN "npm run build"`, "set:assets", "bf:1", "af:1", "rf:1")
	cur := threeStageSnapshot(`RUN "npm run build --prod"`, "set:assets", "bf:2", "af:1", "rf:2")

	got := findRoots(base, cur)

	if len(got.Roots) != 1 {
		t.Fatalf("got %d roots, want exactly 1 (builder): %+v", len(got.Roots), got.Roots)
	}
	if got.Roots[0].Stage != "builder" {
		t.Errorf("root = %+v, want builder", got.Roots[0])
	}
}

// TestAnInsertedInstructionIsAShapeCauseAndStopsTheWalk: past a structural
// difference the two step lists describe different instructions, so continuing
// to compare Norms would report a cause at every remaining position.
func TestAnInsertedInstructionIsAShapeCauseAndStopsTheWalk(t *testing.T) {
	base := &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Stages: []snapshot.Stage{stage("builder", 0, "bf:1",
			step(1, "FROM", "FROM alpine", ""),
			step(2, "RUN", `RUN "one"`, ""),
			step(3, "RUN", `RUN "two"`, ""),
		)},
	}
	cur := &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Stages: []snapshot.Stage{stage("builder", 0, "bf:2",
			step(1, "FROM", "FROM alpine", ""),
			step(2, "COPY", `COPY ["x","."]`, "set:x"), // inserted here
			step(3, "RUN", `RUN "one"`, ""),
			step(4, "RUN", `RUN "two"`, ""),
		)},
	}

	got := findRoots(base, cur)

	if len(got.Roots) != 1 {
		t.Fatalf("got %d roots, want exactly 1 shape cause, not one per shifted step: %+v",
			len(got.Roots), got.Roots)
	}
	if got.Roots[0].Kind != causeShape || got.Roots[0].StepIdx != 1 {
		t.Errorf("root = %+v, want a shape cause at step index 1", got.Roots[0])
	}
}

// TestStepsAreMatchedByIndexNotByN: inserting an instruction renumbers every
// later N, so matching on N would report the whole tail as changed.
func TestStepsAreMatchedByIndexNotByN(t *testing.T) {
	base := &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Stages: []snapshot.Stage{
			stage("first", 0, "ff:1", step(1, "FROM", "FROM alpine", ""), step(2, "RUN", `RUN "a"`, "")),
			stage("second", 1, "sf:1", step(3, "FROM", "FROM alpine", ""), step(4, "RUN", `RUN "b"`, "")),
		},
	}
	// A step added to `first` shifts second's N from 3,4 to 4,5 while second
	// itself is untouched.
	cur := &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Stages: []snapshot.Stage{
			stage("first", 0, "ff:2",
				step(1, "FROM", "FROM alpine", ""), step(2, "RUN", `RUN "a"`, ""), step(3, "RUN", `RUN "new"`, "")),
			stage("second", 1, "sf:1", step(4, "FROM", "FROM alpine", ""), step(5, "RUN", `RUN "b"`, "")),
		},
	}

	got := findRoots(base, cur)

	second := stageByName(t, got, "second")
	if len(second.Local) != 0 {
		t.Errorf("stage `second` reported %d local causes despite being untouched: %+v",
			len(second.Local), second.Local)
	}
	if second.Diverged {
		t.Error("stage `second` reported as diverged; its ChainFinal is identical")
	}
}

// TestEdgeFromAnIndexResolvesToTheNamedStage: Edge.From carries the literal
// --from= text, so `COPY --from=0` against a stage declared `AS builder`
// records "0". Resolving it is what makes the producer lookup agree with the
// stage map.
func TestEdgeFromAnIndexResolvesToTheNamedStage(t *testing.T) {
	mk := func(builderRun, builderFinal, runtimeFinal string) *snapshot.Snapshot {
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Stages: []snapshot.Stage{
				stage("builder", 0, builderFinal, step(1, "FROM", "FROM alpine", ""), step(2, "RUN", builderRun, "")),
				stage("runtime", 1, runtimeFinal,
					step(3, "FROM", "FROM alpine", ""),
					step(4, "COPY", `COPY --from=0 ["/x","./x"]`, ""),
				),
			},
			Edges: []snapshot.Edge{{From: "0", To: "runtime", Via: "COPY --from", Step: 4}},
		}
	}
	got := findRoots(mk(`RUN "a"`, "bf:1", "rf:1"), mk(`RUN "b"`, "bf:2", "rf:2"))

	rt := stageByName(t, got, "runtime")
	if len(rt.Local) != 0 {
		t.Errorf("runtime reported a local cause; its COPY --from=0 is collateral: %+v", rt.Local)
	}
	if len(rt.Upstream) != 1 || rt.Upstream[0].Producer != "builder" {
		t.Fatalf("runtime upstream = %+v, want one attribution resolved to builder", rt.Upstream)
	}
	for _, a := range got.Anomalies {
		t.Errorf("unexpected anomaly: %s", a)
	}
}

// TestAnUnresolvableEdgeIsAnAnomalyNotACrash: COPY --from=nginx:latest names
// an external image, not a stage. It must not be dereferenced as one.
func TestAnUnresolvableEdgeIsAnAnomalyNotACrash(t *testing.T) {
	mk := func(final string) *snapshot.Snapshot {
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Stages: []snapshot.Stage{stage("runtime", 0, final,
				step(1, "FROM", "FROM alpine", ""),
				step(2, "COPY", `COPY --from=nginx:latest ["/etc/nginx.conf","."]`, ""),
			)},
			Edges: []snapshot.Edge{{From: "nginx:latest", To: "runtime", Via: "COPY --from", Step: 2}},
		}
	}
	got := findRoots(mk("rf:1"), mk("rf:2"))

	if len(got.Roots) != 0 {
		t.Errorf("got %d roots for an unresolvable edge, want 0: %+v", len(got.Roots), got.Roots)
	}
	if len(got.Anomalies) == 0 {
		t.Error("an edge naming a producer that is not a stage produced no anomaly")
	}
}

// TestProvenanceMismatchIsReported: a baseline recorded by dcd build (digests
// resolved) against a current recorded by dcd record (none) makes every chain
// differ with no local cause and no edge. Saying so beats reporting a
// build-wide bust nobody caused.
func TestProvenanceMismatchIsReported(t *testing.T) {
	withDigest := &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Bases:  []snapshot.Base{{Stage: "builder", Ref: "alpine", Digest: "sha256:resolved"}},
		Stages: []snapshot.Stage{stage("builder", 0, "bf:1", step(1, "FROM", "FROM alpine", ""))},
	}
	withoutDigest := &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Bases:  []snapshot.Base{{Stage: "builder", Ref: "alpine"}},
		Stages: []snapshot.Stage{stage("builder", 0, "bf:2", step(1, "FROM", "FROM alpine", ""))},
	}

	got := findRoots(withDigest, withoutDigest)
	if len(got.Anomalies) == 0 {
		t.Fatal("no anomaly reported for a provenance mismatch")
	}

	// Two records of the same provenance must not trip it.
	clean := findRoots(withDigest, withDigest)
	for _, a := range clean.Anomalies {
		t.Errorf("provenance anomaly reported for two comparable records: %s", a)
	}
}

// TestIdenticalSnapshotsHaveNoRoots is the fully-cached case: nothing moved,
// so there is nothing to report and no verdict to invent.
func TestIdenticalSnapshotsHaveNoRoots(t *testing.T) {
	snap := threeStageSnapshot(`RUN "npm run build"`, "set:assets", "bf:1", "af:1", "rf:1")
	got := findRoots(snap, snap)

	if len(got.Roots) != 0 {
		t.Errorf("got %d roots for identical snapshots: %+v", len(got.Roots), got.Roots)
	}
	for _, sd := range got.Stages {
		if sd.Diverged {
			t.Errorf("stage %s reported diverged against itself", sd.Stage)
		}
		if len(sd.Upstream) != 0 {
			t.Errorf("stage %s reported collateral against itself: %+v", sd.Stage, sd.Upstream)
		}
	}
}

// TestANewStageIsAnAnomalyNotARoot: a stage absent from the baseline has
// nothing to diff against, and inventing a cause for it would be a guess.
func TestANewStageIsAnAnomalyNotARoot(t *testing.T) {
	base := &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Stages: []snapshot.Stage{stage("builder", 0, "bf:1", step(1, "FROM", "FROM alpine", ""))},
	}
	cur := &snapshot.Snapshot{
		Schema: snapshot.SchemaVersion,
		Stages: []snapshot.Stage{
			stage("builder", 0, "bf:1", step(1, "FROM", "FROM alpine", "")),
			stage("extra", 1, "ef:1", step(2, "FROM", "FROM alpine", "")),
		},
	}

	got := findRoots(base, cur)
	if len(got.Roots) != 0 {
		t.Errorf("a new stage produced %d roots, want 0: %+v", len(got.Roots), got.Roots)
	}
	extra := stageByName(t, got, "extra")
	if !extra.Added {
		t.Error("the new stage is not marked Added")
	}
	if len(got.Anomalies) == 0 {
		t.Error("a new stage produced no anomaly")
	}
}

// TestNilSnapshotsAreSafe: no_baseline reaches here as a nil, and it must not
// panic — it is the normal state of a first run.
func TestNilSnapshotsAreSafe(t *testing.T) {
	snap := threeStageSnapshot(`RUN "a"`, "set:x", "bf:1", "af:1", "rf:1")
	for _, tc := range []struct {
		name      string
		base, cur *snapshot.Snapshot
	}{
		{"both nil", nil, nil},
		{"nil baseline", nil, snap},
		{"nil current", snap, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := findRoots(tc.base, tc.cur); len(got.Roots) != 0 {
				t.Errorf("got %d roots, want 0", len(got.Roots))
			}
		})
	}
}

// observed marks a step as having run and missed, with a duration. Waste
// attribution reads exactly these three fields.
func observed(s snapshot.Step, ms int64) snapshot.Step {
	s.Observation = snapshot.ObservedRan
	s.ObservedCached = false
	s.DurationMS = ms
	return s
}

// cached marks a step as having run and hit.
func cached(s snapshot.Step) snapshot.Step {
	s.Observation = snapshot.ObservedRan
	s.ObservedCached = true
	return s
}

// TestSecondaryRootCarriesCounterfactualWaste is the property the gate depends
// on. A secondary root contributes ~0ms *this* build, because the steps it owns
// were already rebuilding on the primary's account. Reporting zero would make a
// real cache bug look free and keep it invisible until someone fixed the
// primary. It is charged what it will cost once that happens.
func TestSecondaryRootCarriesCounterfactualWaste(t *testing.T) {
	mk := func(runNorm, copyNorm string) *snapshot.Snapshot {
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Stages: []snapshot.Stage{stage("builder", 0, "bf:"+runNorm+copyNorm,
				cached(step(1, "FROM", "FROM alpine", "")),
				observed(step(2, "RUN", runNorm, ""), 40_000),
				observed(step(3, "RUN", `RUN "middle"`, ""), 5_000),
				observed(step(4, "COPY", copyNorm, "set:x"), 1_000),
			)},
		}
	}
	base := mk(`RUN "build"`, `COPY ["a","."]`)
	cur := mk(`RUN "build --prod"`, `COPY ["a","b","."]`)

	got := findRoots(base, cur)
	if len(got.Roots) != 2 {
		t.Fatalf("got %d roots, want 2: %+v", len(got.Roots), got.Roots)
	}

	primary, secondary := got.Roots[0], got.Roots[1]
	if !primary.Primary || secondary.Primary {
		t.Fatalf("primary flags wrong: %+v / %+v", primary, secondary)
	}

	// The primary owns its own step and everything after it: 40s + 5s + 1s.
	if primary.WastedMS != 46_000 {
		t.Errorf("primary WastedMS = %d, want 46000 (its step onward)", primary.WastedMS)
	}
	// The secondary owns only from its own position: 1s. Not zero, which is
	// what it actually contributed this build.
	if secondary.WastedMS != 1_000 {
		t.Errorf("secondary WastedMS = %d, want 1000 (what it costs once the primary is fixed)",
			secondary.WastedMS)
	}
	if secondary.WastedMS == 0 {
		t.Error("a secondary root charged zero: a pure time threshold would never see it")
	}
}

// TestRootWasteIncludesDownstreamCollateral: a root in a producing stage is
// also responsible for the consuming stage rebuilding, which is most of what
// makes a multi-stage bust expensive.
func TestRootWasteIncludesDownstreamCollateral(t *testing.T) {
	mk := func(runNorm, builderFinal, runtimeFinal string) *snapshot.Snapshot {
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Stages: []snapshot.Stage{
				stage("builder", 0, builderFinal,
					cached(step(1, "FROM", "FROM alpine", "")),
					observed(step(2, "RUN", runNorm, ""), 30_000),
				),
				stage("runtime", 1, runtimeFinal,
					cached(step(3, "FROM", "FROM alpine", "")),
					observed(step(4, "COPY", `COPY --from=builder ["/x","."]`, ""), 200),
					observed(step(5, "RUN", `RUN "npm ci"`, ""), 7_000),
				),
			},
			Edges: []snapshot.Edge{{From: "builder", To: "runtime", Via: "COPY --from", Step: 4}},
		}
	}
	got := findRoots(mk(`RUN "a"`, "bf:1", "rf:1"), mk(`RUN "b"`, "bf:2", "rf:2"))

	if len(got.Roots) != 1 {
		t.Fatalf("got %d roots, want 1: %+v", len(got.Roots), got.Roots)
	}
	root := got.Roots[0]
	// 30s in builder + 0.2s + 7s of runtime collateral.
	if root.WastedMS != 37_200 {
		t.Errorf("WastedMS = %d, want 37200 (own stage plus downstream collateral)", root.WastedMS)
	}
	wantSteps := []int{2, 4, 5}
	if len(root.Steps) != len(wantSteps) {
		t.Fatalf("Steps = %v, want %v", root.Steps, wantSteps)
	}
	for i, n := range wantSteps {
		if root.Steps[i] != n {
			t.Errorf("Steps = %v, want %v", root.Steps, wantSteps)
			break
		}
	}
}

// TestCachedAndUnobservedStepsCostNothing: a step that hit, or that has no
// usable observation, must not be charged. A degraded record has no timings at
// all, and inventing one would put a fabricated number in front of a user.
func TestCachedAndUnobservedStepsCostNothing(t *testing.T) {
	mk := func(runNorm string) *snapshot.Snapshot {
		notRun := step(4, "RUN", `RUN "never"`, "")
		notRun.Observation = snapshot.ObservedNotRun
		notRun.DurationMS = 9_999 // must be ignored: it never ran

		degraded := step(5, "RUN", `RUN "unobserved"`, "")
		degraded.DurationMS = 8_888 // Observation is the zero value: unknown

		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Stages: []snapshot.Stage{stage("builder", 0, "bf:"+runNorm,
				cached(step(1, "FROM", "FROM alpine", "")),
				observed(step(2, "RUN", runNorm, ""), 1_000),
				cached(step(3, "RUN", `RUN "hit"`, "")),
				notRun,
				degraded,
			)},
		}
	}
	got := findRoots(mk(`RUN "a"`), mk(`RUN "b"`))

	if len(got.Roots) != 1 {
		t.Fatalf("got %d roots, want 1: %+v", len(got.Roots), got.Roots)
	}
	if got.Roots[0].WastedMS != 1_000 {
		t.Errorf("WastedMS = %d, want 1000: only the observed miss counts", got.Roots[0].WastedMS)
	}
	if len(got.Roots[0].Steps) != 1 || got.Roots[0].Steps[0] != 2 {
		t.Errorf("Steps = %v, want [2]", got.Roots[0].Steps)
	}
}

// TestIndependentRootsDoNotChargeEachOther: two unrelated stages must not
// inherit one another's cost, or "78s wasted" would be double-counted and the
// bigger of two independent problems would be indistinguishable.
func TestIndependentRootsDoNotChargeEachOther(t *testing.T) {
	mk := func(aNorm, bNorm string) *snapshot.Snapshot {
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Stages: []snapshot.Stage{
				stage("alpha", 0, "af:"+aNorm,
					cached(step(1, "FROM", "FROM alpine", "")),
					observed(step(2, "RUN", aNorm, ""), 10_000),
				),
				stage("beta", 1, "bf:"+bNorm,
					cached(step(3, "FROM", "FROM alpine", "")),
					observed(step(4, "RUN", bNorm, ""), 3_000),
				),
			},
		}
	}
	got := findRoots(mk(`RUN "a1"`, `RUN "b1"`), mk(`RUN "a2"`, `RUN "b2"`))

	if len(got.Roots) != 2 {
		t.Fatalf("got %d roots, want 2: %+v", len(got.Roots), got.Roots)
	}
	if got.Roots[0].WastedMS != 10_000 {
		t.Errorf("alpha root WastedMS = %d, want 10000", got.Roots[0].WastedMS)
	}
	if got.Roots[1].WastedMS != 3_000 {
		t.Errorf("beta root WastedMS = %d, want 3000 (not alpha's cost too)", got.Roots[1].WastedMS)
	}
}

// TestWasteAttributionTerminatesOnACyclicEdgeSet: record cannot emit a cycle,
// but Import validates only the schema, so a foreign bundle has never promised
// acyclicity. The traversal must terminate rather than hang.
func TestWasteAttributionTerminatesOnACyclicEdgeSet(t *testing.T) {
	mk := func(norm string) *snapshot.Snapshot {
		return &snapshot.Snapshot{
			Schema: snapshot.SchemaVersion,
			Stages: []snapshot.Stage{
				stage("a", 0, "af:"+norm, observed(step(1, "RUN", norm, ""), 1_000)),
				stage("b", 1, "bf:1", observed(step(2, "RUN", `RUN "b"`, ""), 2_000)),
			},
			// Hand-forged cycle: a feeds b and b feeds a.
			Edges: []snapshot.Edge{
				{From: "a", To: "b", Via: "COPY --from", Step: 2},
				{From: "b", To: "a", Via: "COPY --from", Step: 1},
			},
		}
	}
	done := make(chan rootSet, 1)
	go func() { done <- findRoots(mk(`RUN "a1"`), mk(`RUN "a2"`)) }()

	select {
	case got := <-done:
		if len(got.Roots) == 0 {
			t.Fatal("no roots found")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waste attribution did not terminate on a cyclic edge set")
	}
}

// TestDownstreamOfExcludesTheStageItself pins what the visited set uniquely
// provides. The hop cap already guarantees termination, and because callers key
// missed steps by step number a stage counted twice contributes the same total
// either way — so this is the only observable behaviour that would change if
// the visited set were dropped.
func TestDownstreamOfExcludesTheStageItself(t *testing.T) {
	// a -> b -> a: a cycle a foreign bundle could carry.
	consumers := map[string][]string{"a": {"b"}, "b": {"a"}}

	got := downstreamOf("a", consumers, 8)
	for _, s := range got {
		if s == "a" {
			t.Errorf("downstreamOf(a) = %v, includes a: a stage is not downstream of itself", got)
		}
	}
	if len(got) != 1 || got[0] != "b" {
		t.Errorf("downstreamOf(a) = %v, want [b]", got)
	}
}

func stageByName(t *testing.T, rs rootSet, name string) stageDiff {
	t.Helper()
	for _, sd := range rs.Stages {
		if sd.Stage == name {
			return sd
		}
	}
	t.Fatalf("no stage %q in %+v", name, rs.Stages)
	return stageDiff{}
}
