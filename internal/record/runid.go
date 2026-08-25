package record

import (
	"crypto/rand"
	"io"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"
)

// Run identity is a ULID, not a timestamp counter.
//
// Three properties matter here, and a nanosecond counter has only the first:
//
//   - Lexicographically sortable by time, so a listing is chronological.
//   - Unique across machines. Runs arrive in imported bundles from other
//     runners, and two CI jobs starting in the same nanosecond on different
//     hosts must not produce the same id.
//   - Fixed width and path-safe, so a run id never needs escaping in a
//     filename or a URL.

var (
	entropyMu sync.Mutex
	// Monotonic entropy guarantees strictly increasing ids inside one
	// millisecond, so two runs recorded back to back still sort in the order
	// they happened.
	entropy io.Reader = ulid.Monotonic(rand.Reader, 0)
)

// NewRun mints a run identifier for a build starting at now.
func NewRun(now time.Time) string {
	entropyMu.Lock()
	defer entropyMu.Unlock()
	return ulid.MustNew(ulid.Timestamp(now.UTC()), entropy).String()
}

// RunTime recovers the instant encoded in a run id. It is best-effort: ids from
// an older dcd are not ULIDs, and a caller must fall back to the snapshot's own
// timestamp rather than treating this as authoritative.
func RunTime(run string) (time.Time, bool) {
	id, err := ulid.ParseStrict(run)
	if err != nil {
		return time.Time{}, false
	}
	return ulid.Time(id.Time()).UTC(), true
}
