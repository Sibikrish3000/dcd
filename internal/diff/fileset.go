package diff

import (
	"sort"
	"strings"

	"github.com/sibikrish3000/dcd/internal/model"
	"github.com/sibikrish3000/dcd/internal/snapshot"
)

// A fileset diff is the one place where "one problem, not eleven" is decided by
// arithmetic rather than by wording, so it is decided here and not in a
// renderer.
//
// `COPY . .` in a repository whose dist/ was rebuilt changes three hundred
// paths. Listed one per line that reads as three hundred problems; rolled up as
// `dist/  308 files  ← build output` it reads as one, and as the *fixable* one.
// Getting there needs two things a renderer must not have: a rule for when a
// directory stands in for its files, and the ecosystem detector's notion of what
// counts as build output.

const (
	// rollupThreshold is how many changed files under one directory it takes
	// before the directory is named instead of the files. Three individually
	// named source edits are more informative than "src/ 3 files"; thirty are
	// not.
	rollupThreshold = 4

	// maxNamedFiles caps the entries one finding carries. A source edit that
	// touches four hundred files is one problem, and four hundred lines make it
	// read as four hundred.
	maxNamedFiles = 20
)

// filesetChanges diffs two stored entry lists into displayable, rolled-up file
// changes.
//
// complete is false when either side's list was truncated at EntryCap. The set
// *hash* still covers every file — that is the whole reason SetHash and Entries
// do not share a source — so the divergence is certain; only the enumeration is
// partial, and a caller must not print a count derived from a sample.
func (p *pass) filesetChanges(base, cur *snapshot.Fileset) (changes []model.FileChange, complete bool, total, buildOutput int) {
	if base == nil || cur == nil {
		return nil, base == nil && cur == nil, 0, 0
	}
	complete = !base.Truncated && !cur.Truncated

	raw := rawChanges(base, cur)
	total = len(raw)
	for _, c := range raw {
		if p.isBuildOutput(c.Path) {
			buildOutput++
		}
	}
	return p.rollUp(raw), complete, total, buildOutput
}

// rawChanges is the unaggregated per-path diff, sorted by path so the result
// never depends on map iteration.
func rawChanges(base, cur *snapshot.Fileset) []model.FileChange {
	was, now := entryMap(base), entryMap(cur)

	paths := make([]string, 0, len(was)+len(now))
	seen := make(map[string]bool, len(was)+len(now))
	for _, m := range []map[string]snapshot.Entry{was, now} {
		for path := range m {
			if !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
	}
	sort.Strings(paths)

	out := make([]model.FileChange, 0, len(paths))
	for _, path := range paths {
		before, hadBefore := was[path]
		after, hadAfter := now[path]
		if change, ok := entryChange(path, before, hadBefore, after, hadAfter); ok {
			out = append(out, change)
		}
	}
	return out
}

// rollUp collapses changed paths into directory entries where a directory says
// more than its files do.
//
// Two passes, in this order on purpose. Build-output directories absorb
// everything beneath them however deep and regardless of how few files changed,
// because `dist/` is the answer whether it moved 3 files or 300 — the point is
// that it should not be in the context at all. Everything else goes through
// rollDir, which leaves a handful of real source edits named: those are the
// paths someone actually wants to see.
func (p *pass) rollUp(raw []model.FileChange) []model.FileChange {
	byOutputDir := map[string]int{}
	var rest []model.FileChange

	for _, c := range raw {
		if dir := p.outputDirFor(c.Path); dir != "" {
			byOutputDir[dir]++
			continue
		}
		rest = append(rest, c)
	}

	out := rollDir("", rest)
	for dir, n := range byOutputDir {
		out = append(out, model.FileChange{
			Path: dir, Kind: model.ChangeContent, Count: n, BuildOutput: true,
		})
	}
	// Biggest first, since the count is what makes a finding land, then by
	// path for a total order that keeps goldens stable.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Path < out[j].Path
	})
	if len(out) > maxNamedFiles {
		out = out[:maxNamedFiles]
	}
	return out
}

// outputDirFor returns the build-output directory a path lives under, or empty.
// The longest match wins, so `.next/cache/x` rolls up under `.next/cache/`
// rather than `.next/` when both are known.
func (p *pass) outputDirFor(path string) string {
	best := ""
	for _, dir := range p.outputDirs {
		if strings.HasPrefix(path, dir) && len(dir) > len(best) {
			best = dir
		}
	}
	return best
}

func (p *pass) isBuildOutput(path string) bool { return p.outputDirFor(path) != "" }

// rollDir walks down from dir (empty, or ending in "/") and names the highest
// directory with rollupThreshold or more changed things directly in it, files
// and subdirectories alike. Counting subdirectories is what catches sharded
// trees such as .git/objects/<xx>/, where no single parent holds enough files.
// The context root is never rolled up.
func rollDir(dir string, changes []model.FileChange) []model.FileChange {
	children := map[string][]model.FileChange{} // key ends in "/" for a subdirectory
	for _, c := range changes {
		name := c.Path[len(dir):]
		if i := strings.IndexByte(name, '/'); i >= 0 {
			name = name[:i+1]
		}
		children[name] = append(children[name], c)
	}

	if dir != "" && len(children) >= rollupThreshold {
		return []model.FileChange{{Path: dir, Kind: model.ChangeContent, Count: len(changes)}}
	}

	// Map order does not matter: rollUp sorts the result by a total order.
	var out []model.FileChange
	for name, group := range children {
		if strings.HasSuffix(name, "/") {
			out = append(out, rollDir(dir+name, group)...)
		} else {
			out = append(out, group...)
		}
	}
	return out
}

func entryChange(path string, before snapshot.Entry, hadBefore bool, after snapshot.Entry, hadAfter bool) (model.FileChange, bool) {
	switch {
	case !hadBefore:
		return model.FileChange{Path: path, Kind: model.ChangeAdded, After: after.Hash}, true
	case !hadAfter:
		return model.FileChange{Path: path, Kind: model.ChangeRemoved, Before: before.Hash}, true
	case before.Hash != after.Hash:
		return model.FileChange{Path: path, Kind: model.ChangeContent, Before: before.Hash, After: after.Hash}, true
	case before.Mode != after.Mode:
		// Mode-only changes are invisible in a diff and bust the cache anyway,
		// because entries hash mode alongside content. Naming the kind is what
		// keeps "nothing changed but it rebuilt" from being the report.
		return model.FileChange{Path: path, Kind: model.ChangeMode, Before: before.Mode, After: after.Mode}, true
	}
	return model.FileChange{}, false
}

func entryMap(f *snapshot.Fileset) map[string]snapshot.Entry {
	out := make(map[string]snapshot.Entry, len(f.Entries))
	for _, e := range f.Entries {
		// Directory entries participate in SetHash but are not files; rolling
		// them into a count printed as "N files" would inflate it.
		if e.IsDir() {
			continue
		}
		out[e.Path] = e
	}
	return out
}

func filesetCount(f *snapshot.Fileset) int {
	if f == nil {
		return 0
	}
	return f.Count
}

// outputDirsFrom flattens the detected ecosystems' build-output directories,
// normalized to a trailing slash so prefix matching cannot match a sibling
// (`dist-old/` must not match `dist/`).
//
// Empty when no Tier 4 input was supplied: dcd then reports the paths without
// classifying them, which is a weaker finding but never a wrong one.
func outputDirsFrom(dirs []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		d = strings.TrimPrefix(strings.TrimSpace(d), "./")
		if d == "" {
			continue
		}
		if !strings.HasSuffix(d, "/") {
			d += "/"
		}
		if !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}
