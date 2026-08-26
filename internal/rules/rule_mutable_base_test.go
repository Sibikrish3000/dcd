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
