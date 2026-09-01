package diff

import (
	"fmt"
	"strings"

	"github.com/sibikrish3000/dcd/internal/model"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Tier 0 asks the only question that can honestly come first: was reusing
// cache possible at all on this run? Checking a Dockerfile instruction before
// checking `--cache-to mode=min` produces a confident, authoritative, wrong
// answer in the most common CI case there is — the instruction did not change,
// the export never carried intermediate layers, and dcd would blame the
// instruction anyway.
//
// Two structural properties of this tier, both deliberate:
//
//   - It halts the whole walk rather than claiming stages. When caching was
//     impossible, no per-stage Dockerfile reason is worth stating: every stage
//     missed for the same reason, and per-stage attribution would dress one
//     environment problem up as N code problems.
//   - It fires only when something actually missed. mode=min on a build that
//     hit its cache in full is not this run's problem — locally, BuildKit's own
//     cache serves intermediate steps regardless of what the export writes —
//     and reporting a misconfiguration on a fully cached build is a lecture
//     about a thing that did not happen.
//
// The cache-mode predicates live here rather than in invoke because they are
// diagnosis, not invocation: invoke parses the flags dcd passes, and diff
// decides what those values mean. diff must not import invoke, and duplicating
// the predicate on both sides of that line is how two sources for one fact
// start to drift.

// evalTier0 runs the cache-possible checks in their own fixed order.
//
// The order within the tier matters for the same reason the tier order does.
// Two checks come before the "did anything actually miss" gate, because they
// invalidate the *comparison* rather than explain a miss: a baseline from a
// different platform, or one recorded by a command that resolves base digests
// when this one does not, makes every downstream conclusion meaningless whether
// or not something rebuilt. Everything after the gate explains misses, and an
// eviction diagnosis comes last of all — there is nothing to evict from an
// export that never wrote intermediate layers, so claiming eviction ahead of
// the mode=min check would pin a fixable misconfiguration on someone else's
// retention policy.
func evalTier0(p *pass) tierResult {
	if note := p.provenanceGap(); note != nil {
		return p.halt(model.VerdictCacheUnavailable, *note)
	}
	if note := p.platformMismatch(); note != nil {
		return p.halt(model.VerdictCacheUnavailable, *note)
	}
	if !p.anyMissed() {
		return tierResult{}
	}
	env := p.cur.Env

	if env.NoCache {
		return p.halt(model.VerdictCacheUnavailable, p.tier0Finding(
			model.SeverityInfo,
			"--no-cache was passed, so nothing could be reused",
			"This build ran with --no-cache, which disables the cache entirely. Every step rebuilding is "+
				"the flag doing its job, not a caching problem — dcd has nothing to diagnose here.",
			model.Evidence{Kind: model.EvCacheConfig, Key: "--no-cache"},
			nil,
		))
	}

	if len(env.CacheFrom) == 0 && env.CI != "" {
		detail := "No --cache-from was passed, so there was no cache to restore from. A CI runner starts " +
			"with an empty BuildKit state, so every step necessarily rebuilds regardless of what the " +
			"Dockerfile does."
		if len(env.CacheTo) > 0 {
			detail += " This build does pass --cache-to, so it is writing a cache that nothing reads: " +
				"adding the matching --cache-from is the whole fix."
		}
		return p.halt(model.VerdictCacheUnavailable, p.tier0Finding(
			model.SeverityError,
			"no --cache-from in CI, so nothing could be restored",
			detail,
			model.Evidence{Kind: model.EvCacheConfig, Key: "cache_from", CacheTo: env.CacheTo},
			&model.Fix{Kind: model.FixReplaceFlag, Lines: []string{"--cache-from type=registry,ref=<your-cache-ref>"}},
		))
	}

	if ok, offending := cacheWritesAreRestorable(env.CacheTo); !ok {
		return p.halt(model.VerdictCacheMisconfigured, p.tier0Finding(
			model.SeverityError,
			fmt.Sprintf("--cache-to %s exports only the final layer", modeOf(*offending)),
			"mode=min exports the final image layer and nothing else, so no intermediate step can ever be "+
				"restored from this cache — and min is the default, which means omitting mode= entirely has "+
				"the same effect as asking for it. Until this is mode=max, a step missing says nothing about "+
				"the Dockerfile.",
			model.Evidence{
				Kind: model.EvCacheConfig, Key: "cache_to",
				CacheFrom: env.CacheFrom, CacheTo: env.CacheTo,
				Before: strPtr(offending.Raw),
				After:  strPtr(withMaxMode(offending.Raw)),
			},
			&model.Fix{Kind: model.FixReplaceFlag, Lines: []string{"--cache-to " + withMaxMode(offending.Raw)}},
		))
	}

	if ref, evicted := p.looksEvicted(); evicted {
		return p.halt(model.VerdictCacheUnavailable, p.tier0Finding(
			model.SeverityWarning,
			"the remote cache appears to have been evicted",
			"Nothing about this build's inputs moved — every stage's chain hash is identical to the "+
				"baseline — yet steps rebuilt anyway, and the only cache source is "+ref.Type+", which "+
				"evicts on its own schedule and quota rather than on your changes. That is eviction, not a "+
				"Dockerfile problem: there is nothing here to fix in the build.",
			model.Evidence{Kind: model.EvCacheConfig, Key: ref.Type, CacheFrom: env.CacheFrom, CacheTo: env.CacheTo},
			nil,
		))
	}

	return tierResult{}
}

// platformMismatch reports a baseline recorded for a different platform.
//
// Within one series this should be unreachable: BuildID hashes the platform, so
// two platforms are two series that never see each other's records. It is
// checked anyway because a series can be populated by `dcd import` from another
// machine — a CI runner on amd64 feeding a developer's arm64 checkout at the
// same path — and BuildKit's cache is per-platform, so a cross-platform
// baseline explains every miss on its own. Diagnosing the Dockerfile in that
// situation would be confidently wrong about a build that never had a chance.
func (p *pass) platformMismatch() *model.Finding {
	if p.base == nil {
		return nil
	}
	was, now := p.base.Env.Platform, p.cur.Env.Platform
	if was == now {
		return nil
	}
	f := p.tier0Finding(
		model.SeverityWarning,
		"the baseline was built for a different platform",
		fmt.Sprintf("The baseline snapshot was recorded for platform %q and this build targets %q. "+
			"BuildKit's cache is per-platform, so nothing from that baseline could have been reused and "+
			"no comparison against it means anything. This normally indicates an imported bundle from a "+
			"differently-shaped runner.", displayPlatform(was), displayPlatform(now)),
		model.Evidence{Kind: model.EvCacheConfig, Key: "platform", Before: strPtr(was), After: strPtr(now)},
		nil,
	)
	return &f
}

// provenanceGap reports a baseline that cannot be compared against this build
// because one of the two records resolved its base image digests and the other
// did not — a `dcd record` snapshot diffed against a `dcd build` one.
//
// This has to halt rather than produce findings, and it has to halt *before*
// the "did anything miss" gate. A stage seeded from a resolved digest and the
// same stage seeded from the base reference text produce different chains for
// an identical Dockerfile, so without this check every stage in the build
// diverges with no local cause and no edge to explain it. Tier 2 would then
// claim all of them as collateral-of-nothing and emit no roots, and the verdict
// would come out `fully_cached` on a build that rebuilt from scratch — the most
// confidently wrong output dcd could produce.
func (p *pass) provenanceGap() *model.Finding {
	if p.base == nil {
		return nil
	}
	note := provenanceMismatch(p.base, p.cur)
	if note == "" {
		return nil
	}
	f := p.tier0Finding(
		model.SeverityWarning,
		"the baseline is not comparable to this build",
		"One of these two records resolved its base image digests and the other did not, which is what "+
			"`dcd record` and `dcd build` differ in. The chain hash is seeded from the base, so every "+
			"stage's chain differs for reasons that have nothing to do with your Dockerfile, and no "+
			"comparison between them means anything. Record both ends of the comparison with `dcd build`.",
		model.Evidence{Kind: model.EvBaseDigest, Key: "provenance", Note: note},
		nil,
	)
	return &f
}

// looksEvicted reports a remote cache that lost its entries: every input
// identical to the baseline, steps rebuilt anyway, and the cache source is one
// that expires on quota rather than on content.
//
// It is checked after the configuration rules on purpose. An export that never
// wrote intermediate layers has nothing to evict, so claiming eviction ahead of
// the mode=min check would pin a fixable misconfiguration on someone else's
// retention policy.
func (p *pass) looksEvicted() (snapshot.CacheRef, bool) {
	if p.base == nil || p.anyChainMoved() {
		return snapshot.CacheRef{}, false
	}
	for _, ref := range p.cur.Env.CacheFrom {
		if evictingCacheTypes[strings.ToLower(ref.Type)] {
			return ref, true
		}
	}
	return snapshot.CacheRef{}, false
}

// evictingCacheTypes are backends whose entries disappear on someone else's
// schedule — a quota, a retention window, a branch deletion — rather than
// because an input changed. A registry cache is excluded: it persists until
// something deletes the tag, so a miss against one is a real question.
var evictingCacheTypes = map[string]bool{
	"gha": true,
	"s3":  true,
}

// tier0Finding stamps the tier-wide fields so an individual check cannot get
// its own tier or confidence wrong. Tier 0 is deterministic — it reads the
// flags dcd itself passed — so it is always Certain.
func (p *pass) tier0Finding(sev model.Severity, title, detail string, ev model.Evidence, fix *model.Fix) model.Finding {
	steps, wasted := tally(p.missed)
	return model.Finding{
		Rule:       "cache_not_possible",
		Tier:       0,
		Severity:   sev,
		Confidence: model.Certain,
		Title:      title,
		Detail:     detail,
		Evidence:   ev,
		Impact:     model.Impact{Steps: steps, WastedMS: wasted},
		Fix:        fix,
	}
}

// exportsIntermediateLayers reports whether a --cache-to entry writes the
// layers intermediate steps need in order to hit.
//
// An absent mode reads as min, not as unknown: min is buildx's default, so
// omitting mode= entirely has exactly the effect of asking for it. This is the
// single check users most often have backwards.
func exportsIntermediateLayers(ref snapshot.CacheRef) bool {
	switch strings.ToLower(ref.Mode) {
	case "max":
		return true
	case "min", "":
		// inline is min-only by construction; naming it separately here would
		// imply the mode were configurable for it.
		return false
	default:
		// An unrecognized mode from a newer buildx: assume it does the useful
		// thing rather than accuse the user of a misconfiguration dcd invented.
		return true
	}
}

// cacheWritesAreRestorable reports whether the cache-to configuration as a
// whole can produce intermediate hits, naming the entry that cannot when none
// can.
func cacheWritesAreRestorable(refs []snapshot.CacheRef) (ok bool, offending *snapshot.CacheRef) {
	if len(refs) == 0 {
		// Exporting nothing at all is a different finding, handled by the
		// cache_from check above; it is not a mode misconfiguration.
		return true, nil
	}
	for i := range refs {
		if exportsIntermediateLayers(refs[i]) {
			return true, nil
		}
	}
	return false, &refs[0]
}

func modeOf(ref snapshot.CacheRef) string {
	if ref.Mode == "" {
		return "mode=min (the default, because mode= was omitted)"
	}
	return "mode=" + ref.Mode
}

// withMaxMode rewrites a cache-to value to export intermediate layers, so the
// fix is a flag the user can paste rather than a sentence about modes.
func withMaxMode(raw string) string {
	fields := strings.Split(raw, ",")
	for i, f := range fields {
		if key, _, ok := strings.Cut(f, "="); ok && strings.EqualFold(strings.TrimSpace(key), "mode") {
			fields[i] = "mode=max"
			return strings.Join(fields, ",")
		}
	}
	return raw + ",mode=max"
}

func displayPlatform(p string) string {
	if p == "" {
		return "(unspecified)"
	}
	return p
}

func strPtr(s string) *string { return &s }
