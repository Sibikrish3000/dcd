// Package buildctx walks a build context, applies .dockerignore through
// moby/patternmatcher, and produces the filesets that COPY and ADD would send.
//
// It is the only package permitted to evaluate an ignore pattern. Everything
// downstream consumes its output: snapshot filesets for the diff engine, and a
// precomputed census for the static rules, which perform no I/O of their own.
//
// Package name is buildctx rather than context so that files importing both it
// and the standard library's context do not have to rename one of them.
package buildctx

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/sibikrish3000/dcd/internal/rules"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// walkCap bounds a pathological context. It is not the entry cap: entries are
// trimmed for storage, this is the point at which the walk itself gives up and
// says so, so that no count is ever printed from a partial traversal.
const walkCap = 200_000

// ErrOutsideContext is returned for a source that escapes the context root.
// BuildKit refuses these too; dcd must not silently resolve them.
var ErrOutsideContext = errors.New("buildctx: source path escapes the build context")

// FS is the filesystem seam, injected so the walker is testable without a real
// tree. Three methods, defined here at the consumer.
type FS interface {
	WalkDir(root string, fn fs.WalkDirFunc) error
	Open(name string) (io.ReadCloser, error)
	// Readlink returns a symlink's target. The walker never follows links: a
	// link's target string is hashed, matching what BuildKit sends.
	Readlink(name string) (string, error)
}

// Options configures a walk.
type Options struct {
	// Root is the absolute context path.
	Root string
	// Dockerfile is the Dockerfile path relative to Root, used to look for the
	// per-Dockerfile "<dockerfile>.dockerignore" variant that BuildKit
	// prefers when present. May be empty.
	Dockerfile string
	// FS defaults to the real filesystem when nil.
	FS FS
	// MaxEntries caps the entries stored verbatim in a Fileset. Zero means
	// snapshot.EntryCap.
	MaxEntries int
}

// Context is a walked, filtered build context: the single source for both
// filesets and the rule census. It holds no open file handles.
type Context struct {
	root       string
	dockerfile string
	maxEntries int
	// entries are every path the walk observed, sorted by path, each already
	// marked sent or ignored.
	entries []walkEntry
	// ignoreLines are the significant .dockerignore lines, as written.
	ignoreLines []string
	ignorePath  string
	hasIgnore   bool
	truncated   bool

	workspace     bool
	workspaceHint string
}

// walkEntry is one observed path.
type walkEntry struct {
	// Path is slash-separated, relative to the context root, and carries no
	// trailing slash even for a directory — Dir says that instead. The
	// trailing slash appears only in emitted snapshot entries, where it is
	// part of the wire contract.
	Path string
	Mode string
	Hash string
	Size int64
	Dir  bool
	Link string
	Sent bool
}

// CopySpec is one instruction's read of the context.
type CopySpec struct {
	// Sources are the source arguments as written, after ARG expansion,
	// relative to the context root.
	Sources []string
	// From is the --from value. When non-empty the instruction reads a stage,
	// not the context, and Fileset returns nil.
	From string
}

// Walk reads the context once and returns everything derived from it.
func Walk(opts Options) (*Context, error) {
	if opts.Root == "" {
		return nil, errors.New("buildctx: Root is required")
	}
	fsys := opts.FS
	if fsys == nil {
		fsys = OS()
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = snapshot.EntryCap
	}

	c := &Context{
		root:       opts.Root,
		dockerfile: filepath.ToSlash(opts.Dockerfile),
		maxEntries: maxEntries,
	}

	patterns, err := c.loadIgnore(fsys)
	if err != nil {
		return nil, err
	}
	pm, err := patternmatcher.New(patterns)
	if err != nil {
		return nil, fmt.Errorf("buildctx: parse %s: %w", c.ignorePath, err)
	}

	if err := c.walk(fsys, pm); err != nil {
		return nil, err
	}
	sort.Slice(c.entries, func(i, j int) bool { return c.entries[i].Path < c.entries[j].Path })

	if err := c.detectWorkspace(fsys); err != nil {
		return nil, err
	}
	return c, nil
}

// loadIgnore reads the ignore file BuildKit would use: the per-Dockerfile
// variant first, then the context-root one. Parsing is delegated to
// ignorefile.ReadAll, which is the same reader the builder uses — comments,
// blank lines, whitespace and BOM handling are not ours to reinvent.
func (c *Context) loadIgnore(fsys FS) ([]string, error) {
	candidates := []string{".dockerignore"}
	if c.dockerfile != "" {
		candidates = []string{c.dockerfile + ".dockerignore", ".dockerignore"}
	}
	for _, rel := range candidates {
		f, err := fsys.Open(filepath.Join(c.root, filepath.FromSlash(rel)))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("buildctx: open %s: %w", rel, err)
		}
		defer f.Close()
		lines, err := ignorefile.ReadAll(f)
		if err != nil {
			return nil, fmt.Errorf("buildctx: read %s: %w", rel, err)
		}
		c.hasIgnore = true
		c.ignorePath = rel
		c.ignoreLines = lines
		return lines, nil
	}
	return nil, nil
}

func (c *Context) walk(fsys FS, pm *patternmatcher.PatternMatcher) error {
	// Directories are never pruned on a match. A later "!" exception can
	// re-include a path under an excluded directory, so pruning would drop
	// files BuildKit actually sends. The cost is a stat-only traversal:
	// content is hashed for sent files only, which is where the time goes.
	return fsys.WalkDir(c.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(c.root, p)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if len(c.entries) >= walkCap {
			c.truncated = true
			return fs.SkipAll
		}

		ignored, err := pm.MatchesOrParentMatches(rel)
		if err != nil {
			return fmt.Errorf("buildctx: match %s: %w", rel, err)
		}

		e, keep, err := c.describe(fsys, p, rel, d, !ignored)
		if err != nil {
			return err
		}
		if keep {
			c.entries = append(c.entries, e)
		}
		return nil
	})
}

// describe turns one observed path into an entry. Content is hashed only when
// the path is sent; an ignored tree costs a stat and nothing more.
func (c *Context) describe(fsys FS, abs, rel string, d fs.DirEntry, sent bool) (walkEntry, bool, error) {
	info, err := d.Info()
	if err != nil {
		return walkEntry{}, false, err
	}

	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := fsys.Readlink(abs)
		if err != nil {
			return walkEntry{}, false, err
		}
		// The link, not its target: following it would hash the wrong bytes
		// and would loop on a cycle.
		return walkEntry{Path: rel, Mode: "symlink", Hash: "link:" + target, Link: target, Sent: sent}, true, nil

	case d.IsDir():
		return walkEntry{Path: rel, Mode: octalMode(info.Mode()), Dir: true, Sent: sent}, true, nil

	case !info.Mode().IsRegular():
		// Sockets, fifos and devices are not part of any real build context
		// and BuildKit does not send them. Recording one would produce a
		// finding about a file the user cannot act on.
		return walkEntry{}, false, nil
	}

	e := walkEntry{Path: rel, Mode: octalMode(info.Mode()), Size: info.Size(), Sent: sent}
	if !sent {
		return e, true, nil
	}
	h, err := hashFile(fsys, abs)
	if err != nil {
		return walkEntry{}, false, err
	}
	e.Hash = h
	return e, true, nil
}

func hashFile(fsys FS, abs string) (string, error) {
	f, err := fsys.Open(abs)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// octalMode formats permission bits. mtime is absent from every entry by
// design: BuildKit's cache is content-based, and hashing mtime would report a
// phantom change on every fresh checkout.
func octalMode(m os.FileMode) string { return fmt.Sprintf("%04o", m.Perm()) }

// Fileset resolves one COPY or ADD against the walked context and returns the
// set of files it would send. It returns nil for a spec that does not read the
// context, so a caller can store the result directly in a snapshot.Step.
func (c *Context) Fileset(spec CopySpec) (*snapshot.Fileset, error) {
	if spec.From != "" {
		return nil, nil
	}

	selected := make(map[string]bool, len(c.entries))
	for _, src := range spec.Sources {
		norm, whole, err := normalizeSource(src)
		if err != nil {
			return nil, err
		}
		if whole {
			for _, e := range c.entries {
				if e.Sent {
					selected[e.Path] = true
				}
			}
			continue
		}
		if err := c.selectSource(norm, selected); err != nil {
			return nil, err
		}
	}

	// Every selected entry, uncapped. The cap is applied by NewFileset, after
	// the hash and the count have been taken from this complete list — the two
	// must not share a source, or a change beyond the cap is invisible.
	all := make([]snapshot.Entry, 0, len(selected))
	byPath := c.index()
	for p := range selected {
		e := byPath[p]
		entry := snapshot.Entry{Path: e.Path, Mode: e.Mode, Hash: e.Hash}
		if e.Dir {
			// The trailing slash is how a directory is recognized downstream,
			// and a directory carries no hash: its identity is its path and
			// mode.
			entry.Path += "/"
		}
		all = append(all, entry)
	}
	return snapshot.NewFileset(all, c.maxEntries), nil
}

// normalizeSource cleans one COPY source. whole is true for the whole-context
// forms, which are common enough to be worth not routing through the matcher.
func normalizeSource(src string) (norm string, whole bool, err error) {
	s := filepath.ToSlash(src)
	s = strings.TrimPrefix(s, "./")
	s = strings.TrimSuffix(s, "/")
	if s == "" || s == "." || s == "/" {
		return "", true, nil
	}
	s = strings.TrimPrefix(s, "/")
	cleaned := path.Clean(s)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false, fmt.Errorf("%w: %s", ErrOutsideContext, src)
	}
	return cleaned, false, nil
}

// selectSource adds everything one source argument resolves to. A matched
// directory contributes its whole subtree, which is what makes `COPY src /src/`
// recursive.
func (c *Context) selectSource(pattern string, selected map[string]bool) error {
	var dirRoots []string
	for _, e := range c.entries {
		if !e.Sent {
			continue
		}
		matched := e.Path == pattern
		if !matched {
			ok, err := path.Match(pattern, e.Path)
			if err != nil {
				return fmt.Errorf("buildctx: bad source pattern %q: %w", pattern, err)
			}
			matched = ok
		}
		if !matched {
			continue
		}
		selected[e.Path] = true
		if e.Dir {
			dirRoots = append(dirRoots, e.Path+"/")
		}
	}
	if len(dirRoots) == 0 {
		return nil
	}
	for _, e := range c.entries {
		if !e.Sent {
			continue
		}
		for _, r := range dirRoots {
			if strings.HasPrefix(e.Path, r) {
				selected[e.Path] = true
				break
			}
		}
	}
	return nil
}

func (c *Context) index() map[string]walkEntry {
	m := make(map[string]walkEntry, len(c.entries))
	for _, e := range c.entries {
		m[e.Path] = e
	}
	return m
}

// Sent reports every context path that would be sent, sorted. Used by the exit
// test and by dcd explain.
func (c *Context) Sent() []snapshot.Entry {
	var out []snapshot.Entry
	for _, e := range c.entries {
		if !e.Sent {
			continue
		}
		p := e.Path
		if e.Dir {
			p += "/"
		}
		out = append(out, snapshot.Entry{Path: p, Mode: e.Mode, Hash: e.Hash})
	}
	return out
}

// Summary is the census handed to the static rule engine. Every count is a
// Present/Sent pair so that no rule ever has to evaluate an ignore pattern.
func (c *Context) Summary(eco []rules.Ecosystem) rules.ContextSummary {
	s := rules.ContextSummary{
		Root:              c.root,
		Dockerfile:        c.dockerfile,
		HasDockerignore:   c.hasIgnore,
		DockerignorePath:  c.ignorePath,
		DockerignoreLines: c.ignoreLines,
		Dirs:              map[string]rules.DirStat{},
		Files:             map[string]rules.FileStat{},
		Truncated:         c.truncated,
		Workspace:         c.workspace,
		WorkspaceHint:     c.workspaceHint,
	}

	outputs := buildOutputDirs(eco)
	interest := interestFiles(eco, c.dockerfile)

	for _, e := range c.entries {
		if !e.Dir {
			s.PresentFiles++
			s.PresentBytes += e.Size
			if e.Sent {
				s.SentFiles++
				s.SentBytes += e.Size
			}
			for _, anc := range ancestors(e.Path) {
				d := s.Dirs[anc]
				d.PresentFiles++
				d.PresentBytes += e.Size
				if e.Sent {
					d.SentFiles++
					d.SentBytes += e.Size
				}
				s.Dirs[anc] = d
			}
		} else if _, seen := s.Dirs[e.Path]; !seen {
			// A directory with no files under it still exists, and an empty
			// dist/ is worth nothing to report but an empty ignored one should
			// not look absent either.
			s.Dirs[e.Path] = rules.DirStat{}
		}

		if interest[path.Base(e.Path)] || interest[e.Path] {
			s.Files[e.Path] = rules.FileStat{
				Present: true,
				Sent:    e.Sent,
				Mode:    e.Mode,
				Size:    e.Size,
				Symlink: e.Link,
			}
		}
	}

	for p, d := range s.Dirs {
		d.BuildOutput = outputs[path.Base(p)]
		d.IgnoredWholly = d.PresentFiles > 0 && d.SentFiles == 0
		if depth(p) > dirDepthCutoff && !d.BuildOutput {
			// The files under this directory are still counted in every
			// ancestor, so no total becomes wrong here — only the list of
			// directories becomes incomplete. Say so when the dropped
			// directory was actually sending something, so a rule that
			// enumerates directories does not present its list as exhaustive.
			if d.SentFiles > 0 {
				s.DirsTruncated = true
				s.HiddenDirs++
			}
			delete(s.Dirs, p)
			continue
		}
		s.Dirs[p] = d
	}
	return s
}

// dirDepthCutoff bounds the directory census. Build-output directories are
// exempt at any depth, because ".next/cache  3 files" is a line the report
// needs to be able to print.
const dirDepthCutoff = 4

// ancestors lists every directory containing a path, nearest last.
func ancestors(p string) []string {
	var out []string
	for dir := path.Dir(p); dir != "." && dir != "/"; dir = path.Dir(dir) {
		out = append(out, dir)
	}
	return out
}

func depth(p string) int { return strings.Count(p, "/") + 1 }

// buildOutputDirs is keyed by base name, from the shared ecosystem detector, so
// no rule carries its own list of what "build output" means.
func buildOutputDirs(eco []rules.Ecosystem) map[string]bool {
	m := map[string]bool{}
	for _, e := range eco {
		for _, o := range e.Outputs {
			m[strings.Trim(o, "/")] = true
		}
	}
	return m
}

func interestFiles(eco []rules.Ecosystem, dockerfile string) map[string]bool {
	m := map[string]bool{".dockerignore": true, "Dockerfile": true}
	if dockerfile != "" {
		m[dockerfile] = true
		m[path.Base(dockerfile)] = true
	}
	for _, e := range eco {
		for _, man := range e.Manifests {
			m[man] = true
		}
	}
	return m
}

// --- real filesystem -----------------------------------------------------

type osFS struct{}

// OS returns the real filesystem.
func OS() FS { return osFS{} }

func (osFS) WalkDir(root string, fn fs.WalkDirFunc) error { return filepath.WalkDir(root, fn) }

func (osFS) Open(name string) (io.ReadCloser, error) { return os.Open(name) }

func (osFS) Readlink(name string) (string, error) { return os.Readlink(name) }
