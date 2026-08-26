package snapshot

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The store is a directory per series and a file per run:
//
//	<root>/<build_id>/<sortable-ts>-<run>.json
//
// It lives outside the user's repository — dirtying someone's working tree with
// tool state is how a tool gets uninstalled — and it keeps the last few runs per
// series so dcd can say "this broke two builds ago" rather than only comparing
// against the immediately previous run.

// KeepPerSeries is how many snapshots survive a prune. Five is enough to name
// which of the last few builds introduced a bust, and small enough that a fat
// context does not accumulate.
const KeepPerSeries = 5

// BundleSchema is the version of the export/import envelope. It is separate
// from SchemaVersion: the envelope can gain fields without the snapshot record
// changing, and a CI job may be running a different dcd than the one that
// exported.
const BundleSchema = 1

// ErrSchemaMismatch is returned when a stored snapshot was written by a dcd
// whose record format this build cannot read. Refusing is deliberate: diffing
// across schema versions produces findings that are wrong in ways nobody can
// see.
var ErrSchemaMismatch = errors.New("snapshot: incompatible schema")

// Store is a local history of builds.
type Store struct{ root string }

// DefaultRoot is ~/.local/state/dcd, honouring XDG_STATE_HOME. Never a path
// inside the repository being built.
func DefaultRoot() (string, error) {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "dcd"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("snapshot: locate state directory: %w", err)
	}
	return filepath.Join(home, ".local", "state", "dcd"), nil
}

// Open returns a store rooted at root, creating it if needed. An empty root
// means DefaultRoot.
func Open(root string) (*Store, error) {
	if root == "" {
		d, err := DefaultRoot()
		if err != nil {
			return nil, err
		}
		root = d
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("snapshot: create store %s: %w", root, err)
	}
	return &Store{root: root}, nil
}

// Root is where the store keeps its files.
func (s *Store) Root() string { return s.root }

// Meta describes one stored snapshot without reading all of it.
type Meta struct {
	BuildID string
	Run     string
	TS      time.Time
	Schema  int
	Path    string

	// ExitCode and Degraded mirror the snapshot's own fields so that dcd list
	// can show why a record Latest passed over is not serving as a baseline.
	// Without them, "list shows five runs but dcd says no baseline" is an
	// unexplainable support ticket — this is what makes the skip discoverable.
	ExitCode int
	Degraded bool
}

// Write stores a snapshot and prunes the series to KeepPerSeries.
func (s *Store) Write(snap *Snapshot) error {
	if snap == nil {
		return errors.New("snapshot: Write(nil)")
	}
	if snap.BuildID == "" {
		return errors.New("snapshot: Write requires a BuildID")
	}
	if snap.Run == "" {
		return errors.New("snapshot: Write requires a Run")
	}
	if snap.Schema == 0 {
		snap.Schema = SchemaVersion
	}

	dir := filepath.Join(s.root, snap.BuildID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("snapshot: create series dir: %w", err)
	}

	body, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return fmt.Errorf("snapshot: encode: %w", err)
	}

	// Write-then-rename: a crash mid-write must not leave a half-parsed
	// snapshot that later reads as a corrupt baseline.
	final := filepath.Join(dir, fileName(snap.TS, snap.Run))
	tmp, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return fmt.Errorf("snapshot: temp file: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(body, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("snapshot: write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("snapshot: close: %w", err)
	}
	if err := os.Rename(tmp.Name(), final); err != nil {
		return fmt.Errorf("snapshot: commit: %w", err)
	}

	return s.Prune(snap.BuildID)
}

// fileName sorts chronologically as a string, so listing a directory in name
// order is listing it in time order — no parsing, and no reliance on mtime,
// which export/import would not preserve.
func fileName(ts time.Time, run string) string {
	return fmt.Sprintf("%020d-%s.json", ts.UTC().UnixNano(), sanitize(run))
}

// sanitize keeps a run id from escaping its directory or colliding with the
// separator. Run ids come from outside this package, including from an imported
// bundle written by another machine.
func sanitize(run string) string {
	var b strings.Builder
	for _, r := range run {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 {
		return "run"
	}
	return b.String()
}

// List returns the series' snapshots, newest first.
func (s *Store) List(buildID string) ([]Meta, error) {
	dir := filepath.Join(s.root, buildID)
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("snapshot: list %s: %w", buildID, err)
	}

	var out []Meta
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		m, err := readMeta(filepath.Join(dir, e.Name()))
		if err != nil {
			// A single unreadable file must not make the whole series
			// unusable; the caller falls back to an older baseline.
			continue
		}
		m.BuildID = buildID
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path > out[j].Path })
	return out, nil
}

// Latest returns the most recent snapshot of a series that can serve as a
// baseline, or nil when the series has none — which is the no_baseline case,
// not an error.
//
// Three kinds of record are passed over, for three different reasons:
//
//   - An incompatible schema. After a version bump the honest answer is "no
//     baseline", not a crash.
//   - An unreadable file. A truncated write from a killed CI job costs one
//     build's history, not the whole series.
//   - A build that exited nonzero. Its record describes only the steps that
//     ran, so diffing against it reports every step it never reached as a
//     change that never happened — a confident accusation built on absence.
//     It also makes Tier 3 meaningless: "chain identical but not cached" says
//     nothing against a baseline where the step never executed.
//
// A degraded record is different in kind and is not skipped: its chains are
// complete (they are computed statically), only its observations are missing.
// It is used only when nothing better exists, and the caller lowers the
// verdict's confidence on the strength of the returned snapshot's own Degraded
// field — the record carries its own provenance, so there is no second return
// value that can drift from it.
//
// One pass, not two: List is already newest-first, so remembering the first
// degraded candidate while scanning on for a clean one avoids re-decoding
// every file when the fallback is taken.
func (s *Store) Latest(buildID string) (*Snapshot, error) {
	metas, err := s.List(buildID)
	if err != nil {
		return nil, err
	}
	var degraded *Snapshot
	for _, m := range metas {
		if m.Schema != SchemaVersion {
			continue
		}
		snap, err := readSnapshot(m.Path)
		if err != nil {
			continue
		}
		if snap.ExitCode != 0 {
			continue
		}
		if !snap.Degraded {
			return snap, nil
		}
		if degraded == nil {
			degraded = snap
		}
	}
	return degraded, nil
}

// Prune trims a series to the newest KeepPerSeries snapshots, plus the newest
// record that could still serve as a baseline.
//
// The extra retention exists because recency alone is the wrong criterion here.
// Five consecutive failed builds — precisely the situation where someone is
// rebuilding over and over and most wants an explanation — would otherwise
// evict the last clean record and drop the series to no_baseline, which
// silently defeats the selection Latest just did. Worst case is one extra file.
func (s *Store) Prune(buildID string) error {
	metas, err := s.List(buildID)
	if err != nil {
		return err
	}
	if len(metas) <= KeepPerSeries {
		return nil
	}

	kept, doomed := metas[:KeepPerSeries], metas[KeepPerSeries:]

	// Only rescue a record when the ordinary cut leaves no usable baseline
	// behind; in the common case this costs nothing beyond the kept set.
	rescue := ""
	if newestUsable(kept) == "" {
		rescue = newestUsable(doomed)
	}

	for _, m := range doomed {
		if m.Path == rescue {
			continue
		}
		if err := os.Remove(m.Path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("snapshot: prune: %w", err)
		}
	}
	return nil
}

// newestUsable returns the path of the newest record Latest would accept as a
// baseline, or "" when there is none. Candidates are newest-first, as List
// returns them.
func newestUsable(candidates []Meta) string {
	for _, m := range candidates {
		if m.Schema != SchemaVersion {
			continue
		}
		snap, err := readSnapshot(m.Path)
		if err != nil || snap.ExitCode != 0 {
			continue
		}
		return m.Path
	}
	return ""
}

// Bundle is the export/import envelope.
type Bundle struct {
	Schema      int         `json:"schema"`
	ToolVersion string      `json:"tool_version,omitempty"`
	BuildID     string      `json:"build_id,omitempty"`
	Snapshots   []*Snapshot `json:"snapshots"`
}

// Export writes a series as a single JSON bundle.
//
// This ships in M2 rather than later for one reason: CI runners are ephemeral,
// and without a restored baseline dcd is permanently in first-run mode there —
// which is exactly where the tool is supposed to earn its place. Plain JSON, not
// an archive: it is one file to hand to actions/cache, and it compresses on the
// way in.
func (s *Store) Export(buildID string, w io.Writer) error {
	metas, err := s.List(buildID)
	if err != nil {
		return err
	}
	b := Bundle{Schema: BundleSchema, BuildID: buildID}
	for _, m := range metas {
		snap, err := readSnapshot(m.Path)
		if err != nil {
			continue
		}
		b.Snapshots = append(b.Snapshots, snap)
		if b.ToolVersion == "" {
			b.ToolVersion = snap.ToolVersion
		}
	}
	if len(b.Snapshots) == 0 {
		return fmt.Errorf("snapshot: nothing to export for %s", buildID)
	}

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(b); err != nil {
		return fmt.Errorf("snapshot: export: %w", err)
	}
	return nil
}

// Import reads a bundle into the store and returns how many snapshots were
// written. Snapshots are filed under their own BuildID, so an imported baseline
// lands in the series a later build will look for.
func (s *Store) Import(r io.Reader) (int, error) {
	var b Bundle
	if err := json.NewDecoder(r).Decode(&b); err != nil {
		return 0, fmt.Errorf("snapshot: import: %w", err)
	}
	if b.Schema != BundleSchema {
		return 0, fmt.Errorf("%w: bundle schema %d, want %d", ErrSchemaMismatch, b.Schema, BundleSchema)
	}

	n := 0
	for _, snap := range b.Snapshots {
		if snap == nil || snap.BuildID == "" || snap.Run == "" {
			continue
		}
		if snap.Schema != SchemaVersion {
			// Skip rather than fail the whole import: a bundle written by a
			// newer dcd may still contain records this one can use.
			continue
		}
		if err := s.Write(snap); err != nil {
			return n, err
		}
		n++
	}
	if n == 0 {
		return 0, fmt.Errorf("%w: bundle contained no readable snapshots", ErrSchemaMismatch)
	}
	return n, nil
}

// --- reading -------------------------------------------------------------

func readSnapshot(path string) (*Snapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var snap Snapshot
	if err := json.NewDecoder(f).Decode(&snap); err != nil {
		return nil, fmt.Errorf("snapshot: decode %s: %w", path, err)
	}
	if snap.Schema != SchemaVersion {
		return nil, fmt.Errorf("%w: file schema %d, want %d", ErrSchemaMismatch, snap.Schema, SchemaVersion)
	}
	return &snap, nil
}

// readMeta decodes only the header fields, so listing a series does not parse
// every fileset in it.
func readMeta(path string) (Meta, error) {
	f, err := os.Open(path)
	if err != nil {
		return Meta{}, err
	}
	defer f.Close()

	var head struct {
		Schema   int       `json:"schema"`
		Run      string    `json:"run"`
		TS       time.Time `json:"ts"`
		ExitCode int       `json:"exit_code"`
		Degraded bool      `json:"degraded"`
	}
	if err := json.NewDecoder(f).Decode(&head); err != nil {
		return Meta{}, err
	}
	return Meta{
		Run:      head.Run,
		TS:       head.TS,
		Schema:   head.Schema,
		Path:     path,
		ExitCode: head.ExitCode,
		Degraded: head.Degraded,
	}, nil
}
