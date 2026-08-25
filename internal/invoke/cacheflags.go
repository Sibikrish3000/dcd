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

// ExportsIntermediateLayers reports whether a --cache-to entry writes the layers
// that intermediate steps need in order to hit.
//
// This is the most-triggered rule dcd will have in CI, and the one people get
// backwards: mode=min exports only the final layer, so *no* intermediate step
// can ever be restored — and min is the default, so omitting mode entirely has
// the same effect as asking for it. An absent mode therefore reads as min here,
// not as unknown.
func ExportsIntermediateLayers(ref snapshot.CacheRef) bool {
	switch strings.ToLower(ref.Mode) {
	case "max":
		return true
	case "min", "":
		// `inline` is min-only by construction; naming it separately would
		// suggest the mode were configurable.
		return false
	default:
		// An unrecognized mode from a newer buildx: assume it does the useful
		// thing rather than accuse the user of a misconfiguration dcd invented.
		return true
	}
}

// CacheWritesAreRestorable reports whether the cache-to configuration as a whole
// can produce intermediate hits, and names the entry that cannot when it cannot.
func CacheWritesAreRestorable(refs []snapshot.CacheRef) (ok bool, offending *snapshot.CacheRef) {
	if len(refs) == 0 {
		return true, nil // nothing exported is a different finding, not this one
	}
	for i := range refs {
		if ExportsIntermediateLayers(refs[i]) {
			return true, nil
		}
	}
	return false, &refs[0]
}
