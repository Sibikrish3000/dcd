package rules

// ShowInput is what deciding whether to surface Tier 4 findings needs to know.
//
// FullyCached is a proxy, not the real verdict: the actual answer — was this
// build's cache fully hit — belongs to the Tier 0-3 diff engine once it
// exists (model.VerdictFullyCached), which can tell "hit" apart from "no
// baseline" and "unexplained miss" with real evidence. Until then, "every
// observed step reported cached" is the best signal available and a
// reasonable stand-in: replace this field's source with the real verdict the
// moment M5 lands, rather than keeping both checks alive.
type ShowInput struct {
	// HasBaseline is whether a prior snapshot existed for this series before
	// this run.
	HasBaseline bool
	// FullyCached is whether every observed step hit the cache.
	FullyCached bool
	// Forced is whether the user asked to see Tier 4 regardless, e.g. a
	// --show-advice flag.
	Forced bool
}

// ShouldShow decides whether Tier 4 findings belong in this run's output.
//
// Three rules, applied in order: always on a first run, because static
// advice is what carries the empty first invocation and there is nothing
// else to say; always when the user asked; otherwise only when there was
// waste to explain. A fully cached build with a baseline printing three style
// suggestions is a lecture nobody asked for — the tool's entire job on that
// run was to say "nothing wasted," and burying that under advisory noise is
// also what blows the annotation budget in CI.
func ShouldShow(in ShowInput) bool {
	if !in.HasBaseline {
		return true
	}
	if in.Forced {
		return true
	}
	return !in.FullyCached
}
