package rules

import (
	"strings"
	"testing"
)

// TestMutableBaseTagDedupesByRefNotByStage is the exact minor note this rule
// exists to satisfy: a multi-stage Dockerfile where every stage shares the
// same mutable base must produce one finding, not one per stage, or this
// rule would dominate the finding list by count while being the least
// actionable of the five.
func TestMutableBaseTagDedupesByRefNotByStage(t *testing.T) {
	in := Input{Bases: map[string]BaseInfo{
		"builder": {Ref: "node:20", Digest: "sha256:aaa"},
		"tester":  {Ref: "node:20", Digest: "sha256:aaa"},
		"runtime": {Ref: "node:20", Digest: "sha256:aaa"},
	}}
	got := (mutableBaseTag{}).Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings for 3 stages sharing one ref, want 1", len(got))
	}
}

func TestMutableBaseTagOneFindingPerDistinctRef(t *testing.T) {
	in := Input{Bases: map[string]BaseInfo{
		"builder": {Ref: "node:20"},
		"runtime": {Ref: "alpine:3.20"},
	}}
	got := (mutableBaseTag{}).Check(in)
	if len(got) != 2 {
		t.Fatalf("Check = %d findings for 2 distinct refs, want 2", len(got))
	}
}

func TestMutableBaseTagSkipsPinnedRefs(t *testing.T) {
	in := Input{Bases: map[string]BaseInfo{
		"builder": {Ref: "node:20@sha256:aaaa", Digest: "sha256:aaaa", Pinned: true},
	}}
	if got := (mutableBaseTag{}).Check(in); len(got) != 0 {
		t.Errorf("Check = %v, want no findings for an already-pinned base", got)
	}
}

func TestMutableBaseTagIsInfoSeverityNotPreachy(t *testing.T) {
	in := Input{Bases: map[string]BaseInfo{"builder": {Ref: "node:20"}}}
	got := (mutableBaseTag{}).Check(in)
	if len(got) != 1 || got[0].Severity != "info" {
		t.Errorf("Severity = %v, want info: pinning is a trade-off, not a mistake", got)
	}
}

func TestMutableBaseTagMentionsAllSharingStages(t *testing.T) {
	in := Input{Bases: map[string]BaseInfo{
		"builder": {Ref: "node:20"},
		"runtime": {Ref: "node:20"},
	}}
	got := (mutableBaseTag{}).Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want 1", len(got))
	}
	d := got[0].Detail
	if !strings.Contains(d, "builder") || !strings.Contains(d, "runtime") {
		t.Errorf("Detail = %q, want both stage names mentioned", d)
	}
}

// TestMutableBaseTagIgnoresAStageRootedFrom is a regression found by running
// dcd against a real Dockerfile (docker/awesome-compose's
// nginx-golang-postgres, whose `dev-envs` stage is `FROM builder`) rather than
// by reading the code. `FROM builder AS dev-envs` puts a Base entry keyed by
// "dev-envs" with Ref="builder" — the stage name, not an image — and before
// this exclusion existed the rule confidently warned that "builder" was a
// mutable tag that could be "republished upstream", which is meaningless for
// a stage seam.
func TestMutableBaseTagIgnoresAStageRootedFrom(t *testing.T) {
	f := parseForTest(t, "FROM node:20 AS builder\nRUN echo hi\nFROM builder AS dev-envs\n")
	in := Input{
		Dockerfile: f,
		Bases: map[string]BaseInfo{
			"builder":  {Ref: "node:20", Digest: "sha256:aaaa"},
			"dev-envs": {Ref: "builder"},
		},
	}
	got := (mutableBaseTag{}).Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want exactly 1 (node:20 only): %+v", len(got), got)
	}
	if got[0].Evidence.Key != "node:20" {
		t.Errorf("finding is about %q, want node:20 — the stage seam must not be reported as a mutable tag",
			got[0].Evidence.Key)
	}
}

// TestMutableBaseTagIgnoresScratch is the same class of regression: `scratch`
// is BuildKit's reserved empty-base pseudo-image, not a registry pull, and
// nothing about it can ever be "republished upstream".
func TestMutableBaseTagIgnoresScratch(t *testing.T) {
	f := parseForTest(t, "FROM node:20 AS builder\nRUN echo hi\nFROM scratch\nCOPY --from=builder /x /x\n")
	in := Input{
		Dockerfile: f,
		Bases: map[string]BaseInfo{
			"builder": {Ref: "node:20", Digest: "sha256:aaaa"},
			"1":       {Ref: "scratch"},
		},
	}
	got := (mutableBaseTag{}).Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want exactly 1 (node:20 only): %+v", len(got), got)
	}
	if got[0].Evidence.Key != "node:20" {
		t.Errorf("finding is about %q, want node:20 — scratch must not be reported as a mutable tag",
			got[0].Evidence.Key)
	}
}

// TestNoDigestHintCoversBothCauses is a phrasing regression found by running
// dcd against a real Dockerfile with `dcd build --target`: the final stage's
// base was never resolved because --target excluded that stage, and the old
// wording ("Run dcd build, not dcd record, to capture the resolved digest.")
// confidently told the user to do the exact thing they had just done. The
// rule cannot tell "this was dcd record" apart from "this stage was outside
// --target" from Input alone, so the hint must name both rather than assume
// the first.
func TestNoDigestHintCoversBothCauses(t *testing.T) {
	in := Input{Bases: map[string]BaseInfo{"builder": {Ref: "node:20"}}}
	got := (mutableBaseTag{}).Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want 1", len(got))
	}
	d := got[0].Detail
	if strings.Contains(d, "Run dcd build, not dcd record") {
		t.Errorf("detail still names only the dcd-record cause: %q", d)
	}
	if !strings.Contains(d, "--target") {
		t.Errorf("detail does not mention --target as a second cause: %q", d)
	}
}

func TestMutableBaseTagWithoutADigestStillFires(t *testing.T) {
	// dcd record has no daemon, so no digest is resolved; the rule must still
	// fire, just without a currently-resolved digest to quote.
	in := Input{Bases: map[string]BaseInfo{"builder": {Ref: "node:20"}}}
	got := (mutableBaseTag{}).Check(in)
	if len(got) != 1 {
		t.Fatalf("Check = %d findings, want 1", len(got))
	}
	if got[0].Evidence.Before != nil {
		t.Errorf("Evidence.Before = %v, want nil with no resolved digest", *got[0].Evidence.Before)
	}
}
