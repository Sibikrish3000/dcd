package invoke

import (
	"strings"

	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// Cache configuration is read from the flags dcd was given, never from build
// output. dcd runs the build, so it already knows what it passed — and Tier 0,
// which gates every other verdict, turns entirely on these values.

// ParseCacheRefs parses repeated --cache-from / --cache-to values.
func ParseCacheRefs(values []string) []snapshot.CacheRef {
	var out []snapshot.CacheRef
	for _, v := range values {
		if ref, ok := parseCacheRef(v); ok {
			out = append(out, ref)
		}
	}
	return out
}

func parseCacheRef(v string) (snapshot.CacheRef, bool) {
	raw := strings.TrimSpace(v)
	if raw == "" {
		return snapshot.CacheRef{}, false
	}
	ref := snapshot.CacheRef{Raw: raw, Attrs: map[string]string{}}

	for _, field := range strings.Split(raw, ",") {
		key, value, hasValue := strings.Cut(field, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)

		if !hasValue {
			// The shorthand form: `--cache-from myimage:cache` means a
			// registry ref with no type= at all.
			if ref.Type == "" {
				ref.Type = "registry"
				ref.Attrs["ref"] = key
			}
			continue
		}
		switch key {
		case "type":
			ref.Type = value
		case "mode":
			ref.Mode = value
		default:
			ref.Attrs[key] = value
		}
	}
	if ref.Type == "" {
		ref.Type = "registry"
	}
	if len(ref.Attrs) == 0 {
		ref.Attrs = nil
	}
	return ref, true
}

// What a parsed cache ref *means* — whether mode=min makes intermediate hits
// impossible, whether a gha source can have been evicted — is Tier 0
// diagnosis, and it lives in internal/diff alongside the rest of that tier.
// This package's job stops at turning flag text into values: invoke knows what
// dcd passed, diff decides what it implies. Since diff must not import invoke,
// keeping a copy of the predicate on this side of that line would be two
// sources for one fact.
