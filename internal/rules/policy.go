package rules

import "github.com/sibikrish3000/dcd/internal/model"

// ShowInput is what deciding whether to surface Tier 4 findings needs to know.
//
// It used to carry HasBaseline and FullyCached — two proxies standing in for a
// verdict that did not exist yet. Both are gone rather than kept as fallbacks:
// model.VerdictNoBaseline says what HasBaseline said, and the diff engine's
// verdict says what FullyCached approximated, with real evidence behind it and
// the ability to tell "the cache hit" apart from "nothing was observed" and
// "the cache was misconfigured". Keeping either alongside the verdict would be
// two sources for one fact, which is how they drift.
type ShowInput struct {
	// Verdict is the Tier 0-3 answer for this build.
	Verdict model.VerdictCode
	// Forced is whether the user asked to see Tier 4 regardless, e.g. a
	// --show-advice flag.
	Forced bool
}

// ShouldShow decides whether Tier 4 findings belong in this run's output.
//
// A fully cached build printing three style suggestions is a lecture nobody
// asked for: the tool's entire job on that run was to say "nothing wasted", and
// burying that under advisory noise is also what blows the annotation budget in
// CI. Every other verdict earns the advice — including no_baseline, where static
// analysis is the only thing dcd has to offer on a first run, and
// cache_unavailable, where it is the only part of the output anyone can act on.
//
// The logic is this small because the verdict already carries what three
// separate fields were approximating. That is the point of replacing them, not
// an argument that the gate was never needed.
func ShouldShow(in ShowInput) bool {
	if in.Forced {
		return true
	}
	return in.Verdict != model.VerdictFullyCached
}
