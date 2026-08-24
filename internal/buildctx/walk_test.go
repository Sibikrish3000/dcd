package buildctx

import (
	"strings"
	"testing"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// TestAnchoringHappensInTheReader pins which layer owns leading-slash
// anchoring, because getting this wrong is invisible: the code still runs, and
// only the diagnosis is wrong. patternmatcher never sees a leading slash in
// practice — ignorefile.ReadAll has already stripped it — so a pattern handed
// to it raw matches nothing and dcd would under-report what is ignored.
func TestAnchoringHappensInTheReader(t *testing.T) {
	const pattern, target = "/tmp", "tmp/scratch.txt"

	raw, err := patternmatcher.New([]string{pattern})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got, _ := raw.MatchesOrParentMatches(target); got {
		t.Errorf("patternmatcher now handles a leading slash itself; the reader stage may be redundant")
	}

	normalized, err := ignorefile.ReadAll(strings.NewReader(pattern))
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(normalized) != 1 || normalized[0] != "tmp" {
		t.Fatalf("ReadAll(%q) = %v, want [tmp]", pattern, normalized)
	}
	pm, err := patternmatcher.New(normalized)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got, _ := pm.MatchesOrParentMatches(target); !got {
		t.Errorf("normalized %v does not ignore %q; anchoring is broken", normalized, target)
	}
}

// TestFilesetMatchesDockerGolden is the M1 exit test.
//
// For every fixture and every COPY case, the fileset dcd computes must equal
// the set BuildKit actually materialized. No daemon is needed here: the
// expectation was produced by one (see fixture_test.go) and checked in, so this
// gate runs on every machine and in CI.
func TestFilesetMatchesDockerGolden(t *testing.T) {
	for _, f := range allFixtures(t) {
		for _, c := range f.Cases {
			t.Run(f.Name+"/"+c.Name, func(t *testing.T) {
				want := readGolden(t, f.Name, c.Name)
				if want.Key != c.Key {
					t.Fatalf("golden key %q disagrees with fixture case key %q; regenerate", want.Key, c.Key)
				}

				root := f.materialize(t)
				ctx, err := Walk(Options{Root: root, Dockerfile: "Dockerfile"})
				if err != nil {
					t.Fatalf("Walk: %v", err)
				}
				fset, err := ctx.Fileset(CopySpec{Sources: c.Sources})
				if err != nil {
					t.Fatalf("Fileset(%v): %v", c.Sources, err)
				}
				if fset == nil {
					t.Fatalf("Fileset(%v) returned nil for a context read", c.Sources)
				}

				got := projectFileset(fset, c.Key)
				if d := diffEntries(want.Entries, got); d != "" {
					t.Errorf("fileset for COPY %s %s does not match what docker sent\n"+
						"why this case exists: %s\n%s",
						strings.Join(c.Sources, " "), c.Dest, c.Why, d)
				}
			})
		}
	}
}

// TestFilesetIsNilForStageSource guards a distinction the diff engine depends
// on: COPY --from reads a stage, not the context, so it has no fileset and must
// never be attributed to a context change.
func TestFilesetIsNilForStageSource(t *testing.T) {
	f := loadFixture(t, "node")
	root := f.materialize(t)
	ctx, err := Walk(Options{Root: root, Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	fset, err := ctx.Fileset(CopySpec{Sources: []string{"/app/dist"}, From: "builder"})
	if err != nil {
		t.Fatalf("Fileset: %v", err)
	}
	if fset != nil {
		t.Errorf("COPY --from=builder produced a context fileset (%d entries); it reads a stage", fset.Count)
	}
}

// TestCountExcludesDirectoriesAndCountsSymlinks pins what Fileset.Count means,
// because it is the number the report prints as "312 of 1,847 files changed".
// Directory entries participate in the set hash — adding an empty directory
// does change BuildKit's key — but a directory is not a file the user edited,
// and counting it makes every reported number slightly wrong.
func TestCountExcludesDirectoriesAndCountsSymlinks(t *testing.T) {
	f := loadFixture(t, "node")
	root := f.materialize(t)
	ctx, err := Walk(Options{Root: root, Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	fset, err := ctx.Fileset(CopySpec{Sources: []string{"."}})
	if err != nil {
		t.Fatalf("Fileset: %v", err)
	}

	var dirs, files, links int
	for _, e := range fset.Entries {
		switch kindOf(e) {
		case "dir":
			dirs++
		case "symlink":
			links++
		default:
			files++
		}
	}
	if dirs == 0 {
		t.Errorf("no directory entries: an added empty directory would be invisible to the chain hash")
	}
	if links == 0 {
		t.Errorf("no symlink entry: the node fixture has one, and a followed symlink is a wrong hash")
	}
	if fset.Count != files+links {
		t.Errorf("Count = %d, want %d (files+symlinks, directories excluded)", fset.Count, files+links)
	}
}

// TestSetHashIgnoresMtime is the trap the spec calls out by name. Two walks of
// the same tree with different modification times must produce the same hash,
// or dcd reports phantom busts forever.
func TestSetHashIgnoresMtime(t *testing.T) {
	f := loadFixture(t, "node")

	first := hashOfFullSet(t, f.materialize(t))
	second := hashOfFullSet(t, f.materialize(t)) // fresh temp dir, fresh mtimes

	if first != second {
		t.Errorf("set hash changed across two identical trees: %s vs %s\n"+
			"something in the hash depends on mtime or on the absolute path", first, second)
	}
}

// TestModeChangeChangesSetHash is the other half: a mode-only change is a real
// invalidation, and it is invisible to the user unless dcd says so.
func TestModeChangeChangesSetHash(t *testing.T) {
	f := loadFixture(t, "node")
	root := f.materialize(t)

	before := hashOfFullSet(t, root)
	chmod(t, root+"/src/index.ts", 0o755)
	after := hashOfFullSet(t, root)

	if before == after {
		t.Errorf("set hash unchanged after a mode change on src/index.ts; mode must be hashed")
	}
}

// TestDockerignoreParity documents .dockerignore semantics against the real
// two-stage pipeline: ignorefile.ReadAll normalizes the file, patternmatcher
// matches. It asserts nothing about dcd — it is a tripwire on the assumptions
// dcd is built from, so a library upgrade that changes them fails here with an
// explanation instead of failing in a user's build.
//
// Both stages are exercised together on purpose. Normalization is not cosmetic:
// the leading slash in "/tmp" is what anchors it to the context root, and it is
// ReadAll that strips it. Feeding raw lines straight to patternmatcher, as an
// obvious-looking test would, silently tests a pipeline dcd does not run — see
// TestAnchoringHappensInTheReader.
func TestDockerignoreParity(t *testing.T) {
	cases := []struct {
		name     string
		patterns []string
		path     string
		ignored  bool
		note     string
	}{
		{
			name:     "bare dir name matches its contents",
			patterns: []string{"node_modules"}, path: "node_modules/left-pad/index.js",
			ignored: true, note: "no trailing slash needed; parent match propagates",
		},
		{
			name:     "trailing slash also matches contents",
			patterns: []string{".venv/"}, path: ".venv/lib/site.py",
			ignored: true,
		},
		{
			name:     "leading slash anchors to the context root",
			patterns: []string{"/tmp"}, path: "tmp/scratch.txt",
			ignored: true,
		},
		{
			name:     "anchored pattern does not match the same name deeper",
			patterns: []string{"/tmp"}, path: "sub/tmp/keepme.txt",
			ignored: false, note: "the single most common .dockerignore misreading",
		},
		{
			name:     "double star matches at any depth",
			patterns: []string{"**/*.log"}, path: "logs/debug.log",
			ignored: true,
		},
		{
			name:     "double star also matches at the root",
			patterns: []string{"**/*.log"}, path: "build.log",
			ignored: true,
		},
		{
			name:     "later exception re-includes",
			patterns: []string{"**/*.log", "!keep.log"}, path: "keep.log",
			ignored: false, note: "last match wins, and this is why order is preserved",
		},
		{
			name:     "earlier exception loses to a later ignore",
			patterns: []string{"!keep.log", "**/*.log"}, path: "keep.log",
			ignored: true, note: "same two lines, opposite result: order is not cosmetic",
		},
		{
			name:     "single star does not cross a separator",
			patterns: []string{"*.log"}, path: "logs/debug.log",
			ignored: false, note: "filepath.Match semantics, not shell globstar",
		},
		{
			name:     "star matches a dotfile",
			patterns: []string{"*.log"}, path: ".hidden.log",
			ignored: true, note: "unlike a shell, dot is not special here",
		},
		{
			name:     "exception inside an ignored directory",
			patterns: []string{"dist", "!dist/keep.txt"}, path: "dist/keep.txt",
			ignored: false, note: "a re-include under an excluded directory does work",
		},
		{
			name:     "path separators are always forward slashes",
			patterns: []string{"src/api"}, path: "src/api/client.ts",
			ignored: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, err := ignorefile.ReadAll(strings.NewReader(strings.Join(tc.patterns, "\n")))
			if err != nil {
				t.Fatalf("ignorefile.ReadAll(%v): %v", tc.patterns, err)
			}
			pm, err := patternmatcher.New(normalized)
			if err != nil {
				t.Fatalf("patternmatcher.New(%v): %v", normalized, err)
			}
			got, err := pm.MatchesOrParentMatches(tc.path)
			if err != nil {
				t.Fatalf("MatchesOrParentMatches(%q): %v", tc.path, err)
			}
			if got != tc.ignored {
				t.Errorf("patterns %v against %q: ignored=%v, want %v\n%s",
					tc.patterns, tc.path, got, tc.ignored, tc.note)
			}
		})
	}
}

// --- helpers -------------------------------------------------------------

// projectFileset converts a production Fileset into the same comparable shape
// the golden holds. The encoding it decodes is part of the Fileset contract: a
// directory's path ends in "/" and carries no hash, and a symlink has mode
// "symlink" and a "link:<target>" hash.
func projectFileset(f *snapshot.Fileset, key string) []oracleEntry {
	var out []oracleEntry
	for _, e := range f.Entries {
		kind := kindOf(e)
		if key == "base" && kind == "dir" {
			continue
		}
		k := strings.TrimSuffix(e.Path, "/")
		if key == "base" {
			if i := strings.LastIndex(k, "/"); i >= 0 {
				k = k[i+1:]
			}
		}
		out = append(out, oracleEntry{Key: k, Kind: kind, Mode: e.Mode, Hash: e.Hash})
	}
	sortEntries(out)
	return out
}

func kindOf(e snapshot.Entry) string {
	switch {
	case e.Mode == "symlink":
		return "symlink"
	case strings.HasSuffix(e.Path, "/"):
		return "dir"
	default:
		return "file"
	}
}

func hashOfFullSet(t *testing.T, root string) string {
	t.Helper()
	ctx, err := Walk(Options{Root: root, Dockerfile: "Dockerfile"})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	fset, err := ctx.Fileset(CopySpec{Sources: []string{"."}})
	if err != nil {
		t.Fatalf("Fileset: %v", err)
	}
	return fset.SetHash
}
