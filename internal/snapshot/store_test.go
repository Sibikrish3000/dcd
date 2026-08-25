package snapshot

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteThenLatestRoundTrips(t *testing.T) {
	s := openTemp(t)
	want := sample("series-a", "run-1", day(1))
	want.Stages[0].Steps[0].Fileset = NewFileset([]Entry{
		{Path: "package.json", Mode: "0644", Hash: "sha256:abc"},
	}, 0)

	if err := s.Write(want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := s.Latest("series-a")
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if got == nil {
		t.Fatal("Latest returned nil for a series that was just written")
	}
	if got.Run != want.Run || got.BuildID != want.BuildID {
		t.Errorf("identity lost: %+v", got)
	}
	if got.Stages[0].ChainFinal != want.Stages[0].ChainFinal {
		t.Error("chain did not survive the round trip; the diff engine reads exactly this")
	}
	if got.Stages[0].Steps[0].Fileset.SetHash != want.Stages[0].Steps[0].Fileset.SetHash {
		t.Error("fileset hash did not survive the round trip")
	}
	if !got.TS.Equal(want.TS) {
		t.Errorf("TS = %v, want %v", got.TS, want.TS)
	}
}

// TestLatestOnEmptySeriesIsNotAnError is the no_baseline path. A first run must
// produce a verdict, not a failure — and a `--fail-on-waste` gate keyed on an
// error here would fail every first push to a new branch.
func TestLatestOnEmptySeriesIsNotAnError(t *testing.T) {
	s := openTemp(t)
	got, err := s.Latest("never-seen")
	if err != nil {
		t.Fatalf("Latest on an unknown series returned an error: %v", err)
	}
	if got != nil {
		t.Errorf("Latest returned %+v for an unknown series", got)
	}
}

func TestLatestPicksNewestRegardlessOfWriteOrder(t *testing.T) {
	s := openTemp(t)
	// Written out of order on purpose: the store must order by recorded time,
	// not by the order files happened to arrive — which is what an import of a
	// bundle does.
	for _, spec := range []struct {
		run string
		day int
	}{{"run-3", 3}, {"run-1", 1}, {"run-2", 2}} {
		if err := s.Write(sample("series-a", spec.run, day(spec.day))); err != nil {
			t.Fatalf("Write %s: %v", spec.run, err)
		}
	}

	got, err := s.Latest("series-a")
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if got.Run != "run-3" {
		t.Errorf("Latest = %s, want run-3", got.Run)
	}
}

func TestPruneKeepsTheNewestFive(t *testing.T) {
	s := openTemp(t)
	for i := 1; i <= 9; i++ {
		if err := s.Write(sample("series-a", runName(i), day(i))); err != nil {
			t.Fatalf("Write %d: %v", i, err)
		}
	}

	metas, err := s.List("series-a")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(metas) != KeepPerSeries {
		t.Fatalf("kept %d snapshots, want %d", len(metas), KeepPerSeries)
	}
	// Newest first, and the survivors are runs 9 down to 5.
	for i, m := range metas {
		want := runName(9 - i)
		if m.Run != want {
			t.Errorf("survivor %d = %s, want %s", i, m.Run, want)
		}
	}
}

// TestPruneTrimsABacklogInOneCall exercises Prune against an accumulated
// series rather than one that was trimmed on every write.
//
// Writing nine snapshots through Write cannot distinguish "keep the newest
// five" from "drop the oldest one each time" — both end at five. A backlog
// arises for real after an Import of a large bundle, or after a dcd that did
// not prune, so the bulk path needs its own coverage.
func TestPruneTrimsABacklogInOneCall(t *testing.T) {
	s := openTemp(t)
	dir := filepath.Join(s.Root(), "series-a")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Planted directly on disk so no pruning happens along the way.
	for i := 1; i <= 9; i++ {
		snap := sample("series-a", runName(i), day(i))
		body, err := jsonBytes(snap)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, fileName(snap.TS, snap.Run)), body, 0o644); err != nil {
			t.Fatalf("plant: %v", err)
		}
	}

	before, err := s.List("series-a")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(before) != 9 {
		t.Fatalf("planted %d snapshots, want 9", len(before))
	}

	if err := s.Prune("series-a"); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	after, err := s.List("series-a")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(after) != KeepPerSeries {
		t.Fatalf("after one Prune of a 9-deep backlog: %d snapshots, want %d", len(after), KeepPerSeries)
	}
	for i, m := range after {
		if want := runName(9 - i); m.Run != want {
			t.Errorf("survivor %d = %s, want %s", i, m.Run, want)
		}
	}
}

func TestPruneIsPerSeries(t *testing.T) {
	s := openTemp(t)
	for i := 1; i <= 7; i++ {
		if err := s.Write(sample("series-a", runName(i), day(i))); err != nil {
			t.Fatalf("Write a%d: %v", i, err)
		}
	}
	if err := s.Write(sample("series-b", "only", day(1))); err != nil {
		t.Fatalf("Write b: %v", err)
	}

	b, err := s.List("series-b")
	if err != nil {
		t.Fatalf("List b: %v", err)
	}
	if len(b) != 1 {
		t.Errorf("series-b has %d snapshots, want 1: pruning one series must not touch another", len(b))
	}
}

// TestExportImportRestoresABaseline is the CI story end to end: a runner exports
// its series, a fresh runner with an empty store imports it, and the next build
// has a baseline to diff against.
func TestExportImportRestoresABaseline(t *testing.T) {
	origin := openTemp(t)
	for i := 1; i <= 3; i++ {
		if err := origin.Write(sample("series-a", runName(i), day(i))); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	var buf bytes.Buffer
	if err := origin.Export("series-a", &buf); err != nil {
		t.Fatalf("Export: %v", err)
	}

	fresh := openTemp(t)
	if got, err := fresh.Latest("series-a"); err != nil || got != nil {
		t.Fatalf("fresh store is not empty: %v %v", got, err)
	}

	n, err := fresh.Import(&buf)
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	if n != 3 {
		t.Errorf("imported %d snapshots, want 3", n)
	}

	got, err := fresh.Latest("series-a")
	if err != nil {
		t.Fatalf("Latest after import: %v", err)
	}
	if got == nil || got.Run != runName(3) {
		t.Fatalf("Latest after import = %+v, want run-3", got)
	}
	if got.Stages[0].ChainFinal == "" {
		t.Error("imported snapshot lost its chain; a restored baseline that cannot be diffed is worthless")
	}
}

func TestExportOfAnUnknownSeriesFails(t *testing.T) {
	s := openTemp(t)
	var buf bytes.Buffer
	if err := s.Export("never-seen", &buf); err == nil {
		t.Error("Export of an empty series succeeded; a silently empty bundle would restore nothing in CI and look fine")
	}
}

func TestImportRejectsAForeignBundleSchema(t *testing.T) {
	s := openTemp(t)
	body := `{"schema":99,"snapshots":[]}`
	if _, err := s.Import(strings.NewReader(body)); err == nil {
		t.Error("Import accepted a bundle from an incompatible dcd")
	}
}

// TestIncompatibleRecordIsSkippedNotFatal covers the version-bump path: after
// SchemaVersion moves, an old snapshot on disk must read as "no baseline"
// rather than crashing every build until someone clears the store by hand.
func TestIncompatibleRecordIsSkippedNotFatal(t *testing.T) {
	s := openTemp(t)
	old := sample("series-a", "ancient", day(1))
	old.Schema = SchemaVersion + 1
	if err := s.Write(old); err != nil {
		t.Fatalf("Write: %v", err)
	}

	got, err := s.Latest("series-a")
	if err != nil {
		t.Fatalf("Latest returned an error for an unreadable record: %v", err)
	}
	if got != nil {
		t.Errorf("Latest returned a snapshot written under schema %d", old.Schema)
	}

	// A compatible record alongside it is still found.
	if err := s.Write(sample("series-a", "current", day(2))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err = s.Latest("series-a")
	if err != nil || got == nil || got.Run != "current" {
		t.Errorf("Latest = %+v, %v; want the readable record", got, err)
	}
}

// TestCorruptFileDoesNotHideAnOlderBaseline: a truncated write from a killed CI
// job must cost one build's history, not the whole series.
func TestCorruptFileDoesNotHideAnOlderBaseline(t *testing.T) {
	s := openTemp(t)
	if err := s.Write(sample("series-a", "good", day(1))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	corrupt := filepath.Join(s.Root(), "series-a", fileName(day(2), "broken"))
	if err := os.WriteFile(corrupt, []byte("{not json"), 0o644); err != nil {
		t.Fatalf("plant corrupt file: %v", err)
	}

	got, err := s.Latest("series-a")
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if got == nil || got.Run != "good" {
		t.Errorf("Latest = %+v, want the older readable snapshot", got)
	}
}

func TestWriteRejectsIncompleteIdentity(t *testing.T) {
	s := openTemp(t)
	if err := s.Write(sample("", "run", day(1))); err == nil {
		t.Error("Write accepted a snapshot with no BuildID; it would be unfindable")
	}
	if err := s.Write(sample("series-a", "", day(1))); err == nil {
		t.Error("Write accepted a snapshot with no Run")
	}
}

// TestRunIDCannotEscapeItsSeriesDirectory: run ids arrive from imported bundles
// written elsewhere, so they are untrusted input to a path.
func TestRunIDCannotEscapeItsSeriesDirectory(t *testing.T) {
	s := openTemp(t)
	snap := sample("series-a", "../../escaped", day(1))
	if err := s.Write(snap); err != nil {
		t.Fatalf("Write: %v", err)
	}

	entries, err := os.ReadDir(filepath.Join(s.Root(), "series-a"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("series dir holds %d files, want 1", len(entries))
	}
	if strings.Contains(entries[0].Name(), "..") || strings.ContainsRune(entries[0].Name(), os.PathSeparator) {
		t.Errorf("file name %q still carries path syntax", entries[0].Name())
	}
}

func TestDefaultRootHonoursXDGAndStaysOutOfTheRepo(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/tmp/xdg-example")
	got, err := DefaultRoot()
	if err != nil {
		t.Fatalf("DefaultRoot: %v", err)
	}
	if got != filepath.Join("/tmp/xdg-example", "dcd") {
		t.Errorf("DefaultRoot = %q, want the XDG path", got)
	}

	t.Setenv("XDG_STATE_HOME", "")
	got, err = DefaultRoot()
	if err != nil {
		t.Fatalf("DefaultRoot: %v", err)
	}
	if !strings.HasSuffix(got, filepath.Join(".local", "state", "dcd")) {
		t.Errorf("DefaultRoot = %q, want ~/.local/state/dcd", got)
	}
	if cwd, _ := os.Getwd(); strings.HasPrefix(got, cwd) {
		t.Errorf("DefaultRoot %q is inside the working tree", got)
	}
}

// --- helpers -------------------------------------------------------------

func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func day(n int) time.Time {
	return time.Date(2026, 8, n, 12, 0, 0, 0, time.UTC)
}

func runName(n int) string { return "run-" + string(rune('0'+n)) }

func sample(buildID, run string, ts time.Time) *Snapshot {
	return &Snapshot{
		Schema:      SchemaVersion,
		ToolVersion: "0.2.0",
		BuildID:     buildID,
		Run:         run,
		TS:          ts,
		Env: Env{
			Platform:  "linux/arm64",
			BuildArgs: map[string]string{"NODE_ENV": "production"},
		},
		Bases: []Base{{Stage: "builder", Ref: "node:20", Digest: "sha256:base"}},
		Stages: []Stage{{
			Name:  "builder",
			Index: 0,
			Steps: []Step{{
				N: 1, Stage: "builder", Instr: "FROM", Norm: "FROM node:20",
				Chain: "sha256:step1", ObservedCached: true,
			}},
			ChainFinal: "sha256:final",
		}},
	}
}

func jsonBytes(snap *Snapshot) ([]byte, error) {
	b, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
