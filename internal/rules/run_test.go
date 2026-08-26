package rules

import (
	"testing"

	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/model"
)

// confidenceSentinelStage is a Dockerfile stage name no real fixture would
// ever use. sentinelRule only fires when it sees this exact name, so it stays
// completely inert in every other test in this package — a global rule
// registered here must not add a stray finding to any other rule's
// table-driven Check() assertions.
const confidenceSentinelStage = "confidence-sentinel-stage"

// sentinelRule exists only to prove rules.Run overrides Confidence and
// Fix.Safe regardless of what a rule sets — by deliberately setting the wrong
// values and asserting Run corrects them anyway.
type sentinelRule struct{}

func (sentinelRule) Name() string { return "zz_confidence_sentinel" }

func (sentinelRule) Check(in Input) []model.Finding {
	if in.Dockerfile == nil || len(in.Dockerfile.Stages) == 0 || in.Dockerfile.Stages[0].Name != confidenceSentinelStage {
		return nil
	}
	return []model.Finding{
		{
			Rule:       "zz_confidence_sentinel",
			Tier:       4,
			Confidence: model.Certain,                                      // deliberately wrong
			Fix:        &model.Fix{Kind: model.FixAppendLines, Safe: true}, // deliberately wrong
		},
		{
			Rule:       "zz_confidence_sentinel",
			Tier:       4,
			Confidence: model.Likely, // also wrong, a different wrong value
			Fix:        nil,
		},
	}
}

func init() { Register(sentinelRule{}) }

// TestRunForcesAdvisoryRegardlessOfWhatARuleSets is the single property this
// whole engine boundary exists for: the spec requires Tier 4 to never fail
// CI, and that must not depend on every rule author remembering to set
// Confidence correctly forever.
func TestRunForcesAdvisoryRegardlessOfWhatARuleSets(t *testing.T) {
	in := Input{Dockerfile: sentinelFile(t)}
	findings := Run(in)

	var seen int
	for _, f := range findings {
		if f.Rule != "zz_confidence_sentinel" {
			continue
		}
		seen++
		if f.Confidence != model.Advisory {
			t.Errorf("finding confidence = %q, want %q regardless of what the rule set", f.Confidence, model.Advisory)
		}
	}
	if seen != 2 {
		t.Fatalf("sentinel rule contributed %d findings, want 2 — the harness itself is broken", seen)
	}
}

// TestRunForcesFixUnsafeRegardlessOfWhatARuleSets is the second half: a rule
// that ships Fix.Safe: true must still come out of the engine unsafe to
// auto-apply, until that override is deliberately narrowed.
func TestRunForcesFixUnsafeRegardlessOfWhatARuleSets(t *testing.T) {
	in := Input{Dockerfile: sentinelFile(t)}
	findings := Run(in)

	found := false
	for _, f := range findings {
		if f.Rule != "zz_confidence_sentinel" || f.Fix == nil {
			continue
		}
		found = true
		if f.Fix.Safe {
			t.Error("Fix.Safe = true came out of rules.Run; the rule set true and nothing corrected it")
		}
	}
	if !found {
		t.Fatal("no finding with a Fix reached the assertion — the harness itself is broken")
	}
}

// TestRunDoesNotForceConfidenceOnUnrelatedFindings guards against a
// ham-fisted fix: forcing Advisory must not be a no-op disguised as a
// property test. A finding a rule never emits (no sentinel stage present)
// must not appear at all.
func TestRunDoesNotForceConfidenceOnUnrelatedFindings(t *testing.T) {
	in := Input{Dockerfile: parseForTest(t, "FROM alpine\nRUN echo hi\n")}
	for _, f := range Run(in) {
		if f.Rule == "zz_confidence_sentinel" {
			t.Fatal("sentinel rule fired without its sentinel stage name present")
		}
	}
}

func sentinelFile(t *testing.T) *dockerfile.File {
	t.Helper()
	return parseForTest(t, "FROM alpine AS "+confidenceSentinelStage+"\nRUN echo hi\n")
}

func parseForTest(t *testing.T, src string) *dockerfile.File {
	t.Helper()
	f, err := dockerfile.Parse([]byte(src), dockerfile.ParseOptions{Path: "Dockerfile"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return f
}
