package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
)

// Hashing lives here, apart from the walker and the diff engine, for one
// reason: every hash dcd computes must be a pure function of sorted input.
//
// Two failure modes this file exists to prevent, both of which look like
// phantom cache busts and neither of which is reproducible on demand:
//
//   - Ranging over a map to build hash input. Go randomizes map iteration, so
//     the same inputs hash differently between runs. Every function here takes
//     a slice, and the two that accept a map sort its keys first.
//   - Hashing the stored entry list instead of the complete one. Entries is
//     capped for storage; a hash computed from it would be blind to a change in
//     file 2001, and dcd would report "nothing changed" while the build rebuilt.
//     FilesetHash takes the full list, and NewFileset is the only constructor,
//     so the capped list cannot be the hash's source by accident.

// SortEntries orders entries by path. Callers do not need to call it before
// hashing — the hash functions sort defensively — but the stored list should be
// sorted too, so that a diff of two snapshots reads in path order.
func SortEntries(entries []Entry) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
}

// FilesetHash is the identity of a complete file set.
//
// It must be given every entry the walk produced, not the truncated list stored
// in a Fileset. The parameter is named accordingly and NewFileset is the
// intended caller.
func FilesetHash(all []Entry) string {
	sorted := make([]Entry, len(all))
	copy(sorted, all)
	SortEntries(sorted)

	h := sha256.New()
	for _, e := range sorted {
		// Path, mode and hash — never mtime, and never the entry's position,
		// so an unchanged set hashes the same however it was walked.
		writeField(h, e.Path)
		writeField(h, e.Mode)
		writeField(h, e.Hash)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// writeField length-prefixes one value into the hash input.
//
// Delimiter-based encoding is ambiguous here: a path may legally contain a
// newline on Linux, and a build-arg value may contain anything at all, so any
// separator byte can be forged inside a field to look like a record boundary.
// Two distinct sets would then hash identically and dcd would report "nothing
// changed" on a build that really did change. A length prefix removes the
// class of bug rather than betting on which bytes cannot occur.
func writeField(h io.Writer, s string) {
	fmt.Fprintf(h, "%d:%s", len(s), s)
}

// NewFileset builds a Fileset from the complete entry list, capping what is
// stored while hashing and counting everything.
//
// This is the only correct way to construct a Fileset with a SetHash. The
// invariant it enforces: SetHash and Count describe the whole set, Entries is a
// display list that may be shorter. They come from the same input here and
// nowhere else, so no later edit can quietly make the hash depend on the cap.
func NewFileset(all []Entry, maxEntries int) *Fileset {
	if maxEntries <= 0 {
		maxEntries = EntryCap
	}
	sorted := make([]Entry, len(all))
	copy(sorted, all)
	SortEntries(sorted)

	f := &Fileset{SetHash: FilesetHash(sorted)}
	for _, e := range sorted {
		if !e.IsDir() {
			// Directories are in the hash — an added empty directory is a real
			// invalidation — but out of Count, which is the number the report
			// prints as "312 of 1,847 files changed".
			f.Count++
		}
	}
	if len(sorted) > maxEntries {
		f.Entries = sorted[:maxEntries]
		f.Truncated = true
	} else {
		f.Entries = sorted
	}
	return f
}

// BuildID is the identity of a *series* of builds, not of one build.
//
// Dockerfile contents and build-arg values are excluded deliberately: those are
// precisely what gets diffed. Include them and every build lands in its own
// series, no baseline ever exists, and dcd is permanently in first-run mode.
// What does belong here is anything that makes two builds incomparable — a
// different context, a different Dockerfile path, a different target stage, a
// different platform.
func BuildID(absContextPath, dockerfileRelPath, targetStage, platform string) string {
	h := sha256.New()
	writeField(h, "build")
	writeField(h, absContextPath)
	writeField(h, dockerfileRelPath)
	writeField(h, targetStage)
	writeField(h, platform)
	return hex.EncodeToString(h.Sum(nil))
}

// ArgScopeHash hashes the build args in scope at a step.
//
// An ARG participates in the cache key of every step after its declaration,
// even a step that never references it, so this feeds the chain hash. Keys are
// sorted: ranging over the scope map directly would produce a different chain
// on every run.
func ArgScopeHash(scope map[string]string) string {
	keys := make([]string, 0, len(scope))
	for k := range scope {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	h := sha256.New()
	for _, k := range keys {
		writeField(h, k)
		writeField(h, scope[k])
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
