// Package rules holds the Tier 4 static rules — the analysis that needs no
// history and therefore carries the first run.
//
// This is the one place in dcd built for extension: rules self-register, so
// adding one never means editing a switch. Everywhere else, prefer a switch.
package rules

import (
	"fmt"
	"sort"

	"github.com/sibikrish3000/dcd/internal/dockerfile"
	"github.com/sibikrish3000/dcd/internal/model"
)

// Rule is a static check over one parsed Dockerfile and its context summary.
// Findings must carry a Location with a line number from the AST.
type Rule interface {
	// Name is the stable identifier written to model.Finding.Rule.
	Name() string
	// Check reports findings, or nil. It must not touch the filesystem or
	// invoke Docker: everything it may read is in Input.
	Check(Input) []model.Finding
}

// Input is everything a static rule is allowed to see. It is a value, fully
// precomputed by the caller: a rule that stats a file, reads a directory or
// shells out is a bug. That constraint is what keeps every rule table-testable
// from a literal.
type Input struct {
	Dockerfile *dockerfile.File
	// Ecosystems is produced by one shared detector, reused across rules, so
	// there is a single notion of "this is a Node project".
	Ecosystems []Ecosystem
	Context    ContextSummary
	// Bases carries resolved digests when available, so mutable_base_tag can
	// print a useful digest now instead of a promise.
	Bases map[string]BaseInfo // keyed by stage name, "" for unnamed
}

// Ecosystem is a detected toolchain, with the manifest files that should be
// copied before a dependency install.
type Ecosystem struct {
	Name      string   // node | python | go | rust | ruby | php | java
	Manifests []string // package.json, package-lock.json, ... — for display
	// ManifestGlobs is what a rule matches a COPY source against to decide
	// whether it is manifest-scoped. Separate from Manifests because a COPY
	// commonly names a glob ("package*.json") rather than every file; keeping
	// the match patterns apart from the display names means widening one
	// never silently changes the other.
	ManifestGlobs []string
	Outputs       []string // dist/, .next/, target/, __pycache__/, ...
	// InstallCmds are the command substrings that indicate a dependency
	// install, matched against a RUN instruction's normalized text.
	InstallCmds []string
}

// ContextSummary is the complete set of filesystem facts available to static
// rules, produced in a single walk by the buildctx package.
//
// The central design choice: every count comes in a Present/Sent pair, where
// Sent is post-.dockerignore. Rules therefore never evaluate an ignore pattern
// themselves — "is dist/ already covered?" is answered by Sent == 0, not by
// re-implementing last-match-wins. Pattern matching lives in exactly one
// place, behind patternmatcher.
//
// Maps are keyed by slash-separated paths relative to Root, with no leading or
// trailing slash. Rules must sort keys before emitting findings; map order is
// not stable and golden output depends on it.
type ContextSummary struct {
	// Root is the absolute context path, for messages only. Opening anything
	// under it from a rule is forbidden.
	Root string
	// Dockerfile is the Dockerfile path relative to Root, so findings report a
	// consistent file field. Empty when the Dockerfile lives outside the
	// context.
	Dockerfile string

	// Workspace is set when the context root looks like a monorepo workspace
	// — an npm/yarn/pnpm "workspaces" key, a pnpm-workspace.yaml, a
	// turbo.json, or a Cargo [workspace] table. manifest_copied_with_source
	// reads this: in a workspace, COPY . . before install is often the
	// pragmatic correct answer, because the install needs every package's
	// manifest across the tree, not just the root's. WorkspaceHint names
	// which signal fired, for the finding's own wording.
	Workspace     bool
	WorkspaceHint string

	HasDockerignore bool
	// DockerignorePath is ".dockerignore", or "<dockerfile>.dockerignore" when
	// that per-Dockerfile variant is the one BuildKit actually used.
	DockerignorePath string
	// DockerignoreLines are the significant lines as written, comments and
	// blanks removed, order preserved. Display and phrasing only — "it covers
	// node_modules but not build output" is a sentence, not a decision. Never
	// match against these.
	DockerignoreLines []string

	// Totals over the whole context. Bytes count regular file content.
	PresentFiles int
	PresentBytes int64
	SentFiles    int
	SentBytes    int64

	// Dirs holds one entry per directory the walk observed, to a depth of 4,
	// plus every directory at any depth classified as build output, so
	// .next/cache is present even when deeper than the cutoff.
	Dirs map[string]DirStat

	// Files holds entries only for paths on a fixed interest list: every
	// ecosystem manifest and lockfile, .dockerignore, Dockerfile*, and the
	// build-output marker files. It is not the whole context and must not be
	// used to count anything — that is what Dirs and the totals are for.
	Files map[string]FileStat

	// Truncated is set when the walk stopped early on a pathological context.
	// Counts are then genuinely short: a rule that would print a number must
	// degrade to a qualitative message instead.
	Truncated bool

	// DirsTruncated is set when the depth cutoff dropped a directory that was
	// sending files, so Dirs is an incomplete enumeration.
	//
	// It is a separate signal from Truncated on purpose, because the two
	// degrade different things. Files are counted into every ancestor
	// regardless of depth, so a hidden deep directory leaves the totals and
	// every retained directory's counts exact — what is missing is the ability
	// to name that directory. A rule that prints a count may proceed; a rule
	// that enumerates directories (listing which build-output dirs to add to
	// .dockerignore, say) must not present its list as exhaustive.
	//
	// Conflating the two would be worse than either: any repository with a
	// path five levels deep would permanently suppress the counts that make
	// findings land.
	DirsTruncated bool
	// HiddenDirs is how many such directories were dropped, for a rule that
	// wants to say "and 3 more".
	HiddenDirs int
}

// DirStat is one directory's census. Counts are recursive over regular files at
// or below the directory, which is what makes "dist/  308 files" printable.
type DirStat struct {
	PresentFiles int
	PresentBytes int64
	SentFiles    int
	SentBytes    int64
	// BuildOutput is set by the shared ecosystem detector, not by each rule
	// guessing at directory names.
	BuildOutput bool
	// IgnoredWholly is true when the directory exists and nothing under it is
	// sent. It answers "is this already in .dockerignore", and is the reason
	// rules need no matcher.
	IgnoredWholly bool
}

// FileStat is one interest-list file.
type FileStat struct {
	Present bool
	Sent    bool
	Mode    string // octal, e.g. "0644"
	Size    int64
	// Symlink is the link target when the path is a symlink, else empty. A
	// manifest that is a symlink is worth not asserting things about.
	Symlink string
}

// BaseInfo is a resolved base image.
type BaseInfo struct {
	Ref    string
	Digest string
	Pinned bool
}

var registry = map[string]Rule{}

// Register adds a rule. Call it from an init function in the rule's own file.
// A duplicate name is a programming error and panics at startup, not silently
// at analysis time.
func Register(r Rule) {
	if _, dup := registry[r.Name()]; dup {
		panic(fmt.Sprintf("rules: duplicate registration %q", r.Name()))
	}
	registry[r.Name()] = r
}

// All returns the registered rules in deterministic name order, so golden
// output does not depend on map iteration.
func All() []Rule {
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]Rule, 0, len(names))
	for _, n := range names {
		out = append(out, registry[n])
	}
	return out
}

// Run executes every registered rule and returns their findings in rule-name
// order. IDs are assigned by the caller, which owns the report's numbering.
//
// Every finding's Confidence is forced to Advisory, and every Fix's Safe is
// forced to false, here — after a rule runs, not trusted from what it set.
// The whole engine is Tier 4: "no history required" advice, and the spec is
// explicit that advisory findings must never fail CI. Depending on every rule
// author to set Confidence correctly forever is exactly the kind of thing
// that goes right for years and then ships one rule with Certain, and a
// --fail-on-waste gate turns a style suggestion into a broken pipeline. This
// is the same move as redacting build-arg secrets in record.New rather than
// trusting every caller to remember: put the safety property where nothing
// downstream can forget it.
func Run(in Input) []model.Finding {
	var out []model.Finding
	for _, r := range All() {
		for _, f := range r.Check(in) {
			f.Confidence = model.Advisory
			if f.Fix != nil {
				f.Fix.Safe = false
			}
			out = append(out, f)
		}
	}
	return out
}
