package snapshot

import (
	"fmt"
	"testing"
)

// TestSetHashCoversEntriesBeyondTheCap is the trap this file was split out to
// prevent. If SetHash were derived from the stored entry list, a change to a
// file past the cap would hash identically, dcd would report "nothing changed",
// and the build would rebuild anyway — a confident wrong answer, which is worse
// than no answer.
func TestSetHashCoversEntriesBeyondTheCap(t *testing.T) {
	const cap = 5
	all := entries(20)

	before := NewFileset(all, cap)
	if !before.Truncated || len(before.Entries) != cap {
		t.Fatalf("Entries=%d Truncated=%v, want %d and true", len(before.Entries), before.Truncated, cap)
	}
	if before.Count != 20 {
		t.Errorf("Count = %d, want 20: the count describes the whole set, not the stored sample", before.Count)
	}

	// Change a file well past the cap.
	modified := entries(20)
	modified[17].Hash = "sha256:changed"

	after := NewFileset(modified, cap)
	if after.SetHash == before.SetHash {
		t.Error("SetHash unchanged after editing entry 18 of 20 with a cap of 5; the hash is reading the truncated list")
	}
	// The stored samples are identical, which is exactly why the hash must not
	// come from them.
	if len(after.Entries) != len(before.Entries) || after.Entries[0] != before.Entries[0] {
		t.Fatal("test is not exercising what it claims: the samples should be identical")
	}
}

// TestSetHashIsIndependentOfCap pins the other half: raising or lowering the
// storage cap must not change a set's identity, or every snapshot written under
// a different cap would look like a bust.
func TestSetHashIsIndependentOfCap(t *testing.T) {
	all := entries(50)
	small := NewFileset(all, 3).SetHash
	large := NewFileset(all, 1000).SetHash
	if small != large {
		t.Errorf("SetHash depends on the cap: %s (cap 3) vs %s (cap 1000)", small, large)
	}
}

// TestFilesetHashIgnoresInputOrder is the map-iteration trap. Go randomizes map
// iteration, so a hash built by ranging over a map differs between runs and the
// resulting phantom busts are intermittent — the worst kind of bug to chase.
//
// Both inputs here are built from independently-constructed maps, so their slice
// order is whatever the runtime chose this run.
func TestFilesetHashIgnoresInputOrder(t *testing.T) {
	source := map[string]Entry{}
	for _, e := range entries(200) {
		source[e.Path] = e
	}

	// Two independent maps with the same contents, each drained in its own
	// iteration order.
	first := drain(clone(source))
	second := drain(clone(source))

	if sameOrder(first, second) {
		t.Log("both drains happened to produce the same order; the assertion below still holds")
	}
	if a, b := FilesetHash(first), FilesetHash(second); a != b {
		t.Errorf("FilesetHash depends on input order:\n  %s\n  %s", a, b)
	}
}

func TestArgScopeHashIgnoresMapOrder(t *testing.T) {
	scope := map[string]string{}
	for i := 0; i < 100; i++ {
		scope[fmt.Sprintf("ARG_%03d", i)] = fmt.Sprintf("value-%d", i)
	}
	first := ArgScopeHash(clone2(scope))
	second := ArgScopeHash(clone2(scope))
	if first != second {
		t.Errorf("ArgScopeHash is not stable across maps: %s vs %s", first, second)
	}

	// And it must still notice a changed value, or the ARG sub-case of Tier 2
	// would never fire.
	changed := clone2(scope)
	changed["ARG_042"] = "different"
	if ArgScopeHash(changed) == first {
		t.Error("ArgScopeHash unchanged after a value change")
	}
}

// TestArgScopeHashNoticesAppearanceAndDisappearance covers the case the
// value-change test cannot: a key that is not there at all.
//
// The spec's own Tier 2 example is NPM_FLAGS going from unset to
// --legacy-peer-deps, and the reverse — an ARG dropped from the invocation — is
// just as real. A hash can satisfy "changed value produces a different hash"
// while being blind to a key that vanished, which would make dcd say nothing
// changed on a build that legitimately rebuilt everything.
func TestArgScopeHashNoticesAppearanceAndDisappearance(t *testing.T) {
	withArg := map[string]string{"NODE_ENV": "production", "NPM_FLAGS": "--legacy-peer-deps"}
	without := map[string]string{"NODE_ENV": "production"}

	if ArgScopeHash(withArg) == ArgScopeHash(without) {
		t.Error("removing NPM_FLAGS entirely did not change the hash")
	}

	// Declared-but-empty is not the same as never declared. An ARG with no
	// value still participates in the cache key of every step below it, so the
	// two states must be distinguishable.
	empty := map[string]string{"NODE_ENV": "production", "NPM_FLAGS": ""}
	if ArgScopeHash(empty) == ArgScopeHash(without) {
		t.Error("an ARG declared with an empty value hashes the same as an absent one")
	}
	if ArgScopeHash(empty) == ArgScopeHash(withArg) {
		t.Error("an empty value hashes the same as a set one")
	}

	// The encoding must not let a key and a value run together, or
	// {"AB": "C"} and {"A": "BC"} would collide and an ARG rename would go
	// unnoticed.
	if ArgScopeHash(map[string]string{"AB": "C"}) == ArgScopeHash(map[string]string{"A": "BC"}) {
		t.Error("key and value are ambiguously concatenated in the hash input")
	}

	// The same ambiguity across entries: two args must not hash like one.
	pair := map[string]string{"A": "1", "B": "2"}
	joined := map[string]string{"A": "1\nB\x002"}
	if ArgScopeHash(pair) == ArgScopeHash(joined) {
		t.Error("entry separator is ambiguous; two args collide with one")
	}
}

// TestFilesetHashDistinguishesModeAndDirectories guards the two changes users
// cannot see for themselves: a mode-only edit, and an added empty directory.
func TestFilesetHashDistinguishesModeAndDirectories(t *testing.T) {
	base := entries(5)

	modeChanged := entries(5)
	modeChanged[2].Mode = "0755"
	if FilesetHash(base) == FilesetHash(modeChanged) {
		t.Error("mode change did not alter the hash; a CI checkout mode flip would be invisible")
	}

	withDir := append(entries(5), Entry{Path: "newdir/", Mode: "0755"})
	if FilesetHash(base) == FilesetHash(withDir) {
		t.Error("added empty directory did not alter the hash")
	}
	if got := NewFileset(withDir, 0).Count; got != 5 {
		t.Errorf("Count = %d, want 5: a directory is hashed but not counted as a file", got)
	}
}

// --- helpers -------------------------------------------------------------

func entries(n int) []Entry {
	out := make([]Entry, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, Entry{
			Path: fmt.Sprintf("src/file%03d.ts", i),
			Mode: "0644",
			Hash: fmt.Sprintf("sha256:%064d", i),
		})
	}
	return out
}

func clone(m map[string]Entry) map[string]Entry {
	out := make(map[string]Entry, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func clone2(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// drain returns a map's values in whatever order the runtime hands them over.
func drain(m map[string]Entry) []Entry {
	out := make([]Entry, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func sameOrder(a, b []Entry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Path != b[i].Path {
			return false
		}
	}
	return true
}
