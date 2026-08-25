package record

import (
	"sort"
	"strings"
	"testing"
	"time"
)

func TestRunIDsSortChronologicallyAsStrings(t *testing.T) {
	// The store orders a series by filename, and a run id is part of that
	// name; if ids did not sort with time, listing would need to parse every
	// record just to find the newest.
	base := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	var ids []string
	for i := 0; i < 20; i++ {
		ids = append(ids, NewRun(base.Add(time.Duration(i)*time.Second)))
	}

	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	for i := range ids {
		if ids[i] != sorted[i] {
			t.Fatalf("run ids do not sort chronologically:\n  minted %v\n  sorted %v", ids, sorted)
		}
	}
}

// TestRunIDsAreUniqueWithinAMillisecond is what a nanosecond counter also gave
// us, and what plain random-per-millisecond ULIDs would not: two runs recorded
// back to back must be distinct and ordered.
func TestRunIDsAreUniqueWithinAMillisecond(t *testing.T) {
	at := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	seen := map[string]bool{}
	var prev string
	for i := 0; i < 1000; i++ {
		id := NewRun(at)
		if seen[id] {
			t.Fatalf("duplicate run id %s after %d mints in the same millisecond", id, i)
		}
		if prev != "" && id <= prev {
			t.Fatalf("run id %s does not follow %s", id, prev)
		}
		seen[id] = true
		prev = id
	}
}

func TestRunIDIsPathSafeAndFixedWidth(t *testing.T) {
	id := NewRun(time.Now())
	if len(id) != 26 {
		t.Errorf("run id %q is %d chars, want 26", id, len(id))
	}
	for _, r := range id {
		isUpper := r >= 'A' && r <= 'Z'
		isDigit := r >= '0' && r <= '9'
		if !isUpper && !isDigit {
			t.Errorf("run id %q contains %q, which is not path-safe base32", id, r)
		}
	}
	// The store sanitizes run ids from imported bundles; a freshly minted one
	// must pass through untouched, or stored names would not match the ids in
	// a bundle.
	if strings.ContainsAny(id, "/.\\ ") {
		t.Errorf("run id %q carries path syntax", id)
	}
}

func TestRunTimeRecoversTheInstantAndRejectsOldIDs(t *testing.T) {
	at := time.Date(2026, 8, 25, 12, 0, 0, 0, time.UTC)
	got, ok := RunTime(NewRun(at))
	if !ok {
		t.Fatal("RunTime rejected an id it just minted")
	}
	// ULID timestamps have millisecond resolution.
	if diff := got.Sub(at); diff < -time.Millisecond || diff > time.Millisecond {
		t.Errorf("RunTime = %v, want within a millisecond of %v", got, at)
	}

	// A run id written by the pre-ULID dcd is a decimal nanosecond counter.
	// It must be reported as unparseable rather than decoded into a nonsense
	// instant, since old snapshots still sit in people's stores.
	if _, ok := RunTime("1787624757034807000"); ok {
		t.Error("RunTime accepted a legacy nanosecond run id")
	}
}
