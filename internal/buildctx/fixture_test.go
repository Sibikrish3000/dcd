package buildctx

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
)

// The M1 gate, and the reason this file exists before the walker does.
//
// The question that decides whether dcd is a tool or a highlighter is: for a
// given COPY, does dcd know exactly which context files Docker sent? Nothing
// downstream can be trusted if that answer is wrong, because a wrong answer
// means naming the wrong file as the cause of a rebuild.
//
// There is only one authority on that question, and it is not this codebase:
// it is BuildKit. So the expectations here are not written by hand. They are
// produced by building `FROM scratch` + the COPY under test with
// `--output type=local`, which makes BuildKit itself materialize the exact set
// of paths, modes and contents it resolved — .dockerignore applied, globs
// expanded, symlinks preserved. That export is projected into a golden file.
//
// Two tests then run against those goldens:
//
//   - TestFilesetMatchesDockerGolden (no daemon, always runs) asserts the
//     walker reproduces the golden. This is the gate.
//   - TestOracleGoldensAreCurrent (tag `docker`) regenerates the goldens and
//     fails if they moved, so an upgrade of BuildKit that changes context
//     semantics surfaces as a failing test rather than as a wrong accusation
//     in someone's terminal.
//
// Regenerate with:  go test -tags docker ./internal/buildctx -run Oracle -update

// fixture is testdata/fixtures/<name>/fixture.json.
//
// Files live under files/. Four things git cannot represent are declared
// instead of stored: empty directories, symlinks, the exact mode of a
// non-executable-bit file, and any path with a ".git" component (git's own
// nested-repository protection silently refuses to track those, no matter
// what the content is — a golden ".git/HEAD" for the ignore-matcher tests has
// to go through Files instead of files/). Materializing from a manifest also
// means the fixture is identical on a fresh clone with any umask.
type fixture struct {
	Name     string            `json:"name"`
	Comment  string            `json:"comment"`
	Dirs     []string          `json:"dirs"`
	Symlinks map[string]string `json:"symlinks"`
	Modes    map[string]string `json:"modes"`
	Files    map[string]string `json:"files"`
	Cases    []fixtureCase     `json:"cases"`

	dir string // testdata/fixtures/<name>
}

// fixtureCase is one COPY under test.
type fixtureCase struct {
	Name    string   `json:"name"`
	Sources []string `json:"sources"`
	Dest    string   `json:"dest"`
	// Key selects how an exported path is compared to a walked path:
	//
	//   "path" — the export's paths are the context's paths verbatim. Only
	//            true for `COPY . /`, and it is the strongest assertion
	//            available, so every fixture has one.
	//   "base" — the COPY flattens or reroots, so the export cannot tell us
	//            which source path a file came from without re-deriving the
	//            very mapping under test. Compare the multiset of
	//            (basename, mode, content) instead. That still catches a wrong
	//            glob and a wrongly applied ignore rule; it cannot distinguish
	//            two identical files with the same name, which is harmless.
	Key string `json:"key"`
	Why string `json:"why"`
}

// oracleEntry is one comparable path. It is deliberately not snapshot.Entry:
// this is a test projection, and coupling it to the production type would let a
// change in the production type quietly change what the gate asserts.
type oracleEntry struct {
	Key  string `json:"key"`
	Kind string `json:"kind"` // file | dir | symlink
	Mode string `json:"mode"` // octal permission bits, or "symlink"
	Hash string `json:"hash"` // "sha256:<hex>", "link:<target>", or "" for a dir
}

// golden is the checked-in expectation for one case.
type golden struct {
	Fixture string        `json:"fixture"`
	Case    string        `json:"case"`
	Key     string        `json:"key"`
	Source  string        `json:"source"` // how it was produced
	Entries []oracleEntry `json:"entries"`
}

func loadFixture(t *testing.T, name string) fixture {
	t.Helper()
	dir := filepath.Join("testdata", "fixtures", name)
	b, err := os.ReadFile(filepath.Join(dir, "fixture.json"))
	if err != nil {
		t.Fatalf("read fixture manifest: %v", err)
	}
	var f fixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("parse fixture manifest: %v", err)
	}
	f.dir = dir
	return f
}

func allFixtures(t *testing.T) []fixture {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join("testdata", "fixtures"))
	if err != nil {
		t.Fatalf("list fixtures: %v", err)
	}
	var out []fixture
	for _, e := range ents {
		if e.IsDir() {
			out = append(out, loadFixture(t, e.Name()))
		}
	}
	return out
}

// materialize copies the fixture into a temp directory and applies the parts of
// it git cannot store. The returned path is a real context root.
func (f fixture) materialize(t *testing.T) string {
	t.Helper()
	src := filepath.Join(f.dir, "files")
	root := filepath.Join(t.TempDir(), "ctx")

	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(root, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
	if err != nil {
		t.Fatalf("materialize %s: %v", f.Name, err)
	}

	for _, d := range f.Dirs {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatalf("materialize dir %s: %v", d, err)
		}
	}
	for link, target := range f.Symlinks {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatalf("materialize symlink %s: %v", link, err)
		}
	}
	for p, content := range f.Files {
		dst := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("materialize file %s: %v", p, err)
		}
		if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
			t.Fatalf("materialize file %s: %v", p, err)
		}
	}
	for p, mode := range f.Modes {
		m, err := strconv.ParseUint(mode, 8, 32)
		if err != nil {
			t.Fatalf("fixture %s: bad mode %q for %s", f.Name, mode, p)
		}
		if err := os.Chmod(filepath.Join(root, p), os.FileMode(m)); err != nil {
			t.Fatalf("materialize mode %s: %v", p, err)
		}
	}
	return root
}

// projectTree walks a materialized tree — either a fixture context or a
// BuildKit local export — into comparable entries.
func projectTree(t *testing.T, root, key string) []oracleEntry {
	t.Helper()
	var out []oracleEntry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		e, err := projectPath(p, filepath.ToSlash(rel))
		if err != nil {
			return err
		}
		if key == "base" && e.Kind == "dir" {
			// A base-keyed comparison cannot say anything about directories:
			// the exporter creates whatever the destination path implies.
			return nil
		}
		if key == "base" {
			e.Key = filepath.Base(e.Key)
		}
		out = append(out, e)
		return nil
	})
	if err != nil {
		t.Fatalf("project %s: %v", root, err)
	}
	sortEntries(out)
	return out
}

func projectPath(abs, rel string) (oracleEntry, error) {
	fi, err := os.Lstat(abs)
	if err != nil {
		return oracleEntry{}, err
	}
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(abs)
		if err != nil {
			return oracleEntry{}, err
		}
		// The target string is the payload, not the file it points at:
		// BuildKit sends the link, and dcd must hash the link.
		return oracleEntry{Key: rel, Kind: "symlink", Mode: "symlink", Hash: "link:" + target}, nil
	case fi.IsDir():
		return oracleEntry{Key: rel, Kind: "dir", Mode: octal(fi.Mode())}, nil
	case !fi.Mode().IsRegular():
		return oracleEntry{}, fmt.Errorf("%s: unsupported file type %v", rel, fi.Mode())
	}
	f, err := os.Open(abs)
	if err != nil {
		return oracleEntry{}, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return oracleEntry{}, err
	}
	return oracleEntry{
		Key:  rel,
		Kind: "file",
		Mode: octal(fi.Mode()),
		Hash: "sha256:" + hex.EncodeToString(h.Sum(nil)),
	}, nil
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func octal(m os.FileMode) string {
	return fmt.Sprintf("%04o", m.Perm())
}

// sortEntries orders by key then hash, so a base-keyed multiset with repeated
// names still compares deterministically.
func sortEntries(e []oracleEntry) {
	sort.Slice(e, func(i, j int) bool {
		if e[i].Key != e[j].Key {
			return e[i].Key < e[j].Key
		}
		return e[i].Hash < e[j].Hash
	})
}

func goldenPath(fixtureName, caseName string) string {
	return filepath.Join("testdata", "golden", fixtureName+"."+caseName+".json")
}

func readGolden(t *testing.T, fixtureName, caseName string) golden {
	t.Helper()
	p := goldenPath(fixtureName, caseName)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read golden %s: %v\n"+
			"Goldens are produced by BuildKit, not by hand. Generate with:\n"+
			"  go test -tags docker ./internal/buildctx -run Oracle -update", p, err)
	}
	var g golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatalf("parse golden %s: %v", p, err)
	}
	return g
}

func writeGolden(t *testing.T, g golden) {
	t.Helper()
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		t.Fatalf("marshal golden: %v", err)
	}
	p := goldenPath(g.Fixture, g.Case)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir golden: %v", err)
	}
	if err := os.WriteFile(p, append(b, '\n'), 0o644); err != nil {
		t.Fatalf("write golden %s: %v", p, err)
	}
}

// diffEntries renders the difference in the terms the tool itself must speak:
// which path, and what about it differs. A test failure here should read like a
// dcd finding, because the failure and the finding are the same claim.
func diffEntries(want, got []oracleEntry) string {
	index := func(e []oracleEntry) map[string]oracleEntry {
		m := make(map[string]oracleEntry, len(e))
		for _, x := range e {
			k := x.Key
			if _, dup := m[k]; dup {
				k = x.Key + "\x00" + x.Hash
			}
			m[k] = x
		}
		return m
	}
	w, g := index(want), index(got)
	var msg string
	keys := map[string]bool{}
	for k := range w {
		keys[k] = true
	}
	for k := range g {
		keys[k] = true
	}
	var sorted []string
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	for _, k := range sorted {
		we, wok := w[k]
		ge, gok := g[k]
		name := k
		switch {
		case wok && !gok:
			msg += fmt.Sprintf("  missing   %s  (docker sent it, dcd did not)\n", name)
		case !wok && gok:
			msg += fmt.Sprintf("  extra     %s  (dcd claims it, docker did not send it)\n", name)
		case we.Mode != ge.Mode:
			msg += fmt.Sprintf("  mode      %s  %s -> %s\n", name, we.Mode, ge.Mode)
		case we.Hash != ge.Hash:
			msg += fmt.Sprintf("  content   %s  %s -> %s\n", name, we.Hash, ge.Hash)
		case we.Kind != ge.Kind:
			msg += fmt.Sprintf("  kind      %s  %s -> %s\n", name, we.Kind, ge.Kind)
		}
	}
	return msg
}

func mkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
