// Package snapshot defines the on-disk record of one build's cache-relevant
// inputs, plus the store that reads, writes, prunes and transports them.
//
// Everything in this file is plain serializable data with no behavior. The
// chain hash that turns these values into a diffable fingerprint is computed
// by functions in chain.go, never by methods on these types.
package snapshot

import "time"

// SchemaVersion is written into every snapshot. Bump it only for a change that
// older readers cannot tolerate; the store refuses to diff across versions.
const SchemaVersion = 1

// EntryCap is the maximum number of fileset entries stored verbatim. Beyond
// this, Fileset keeps SetHash plus a sample so a fat context cannot balloon
// the store.
const EntryCap = 2000

// Snapshot is one recorded build.
type Snapshot struct {
	Schema      int       `json:"schema"`
	ToolVersion string    `json:"tool_version"`
	BuildID     string    `json:"build_id"` // series identity, stable across runs
	Run         string    `json:"run"`      // ULID, unique to this run
	TS          time.Time `json:"ts"`
	DurationMS  int64     `json:"duration_ms"`

	Env    Env     `json:"env"`
	Bases  []Base  `json:"bases"`
	Stages []Stage `json:"stages"`
	Edges  []Edge  `json:"edges"`
}

// Env is the invocation environment. Tier 0 reads nothing but this.
type Env struct {
	BuildxVersion string     `json:"buildx_version"`
	Driver        string     `json:"driver"` // docker | docker-container | remote | ...
	CacheFrom     []CacheRef `json:"cache_from"`
	CacheTo       []CacheRef `json:"cache_to"`
	Platform      string     `json:"platform"`
	Target        string     `json:"target"`

	// BuildArgs holds values, not just keys: an ARG value change is a Tier 2
	// root cause. Values matching *_TOKEN|*_SECRET|*_KEY|*_PASSWORD are
	// replaced with RedactedValue before the snapshot is written.
	BuildArgs map[string]string `json:"build_args"`

	NoCache bool `json:"no_cache"`
	Pull    bool `json:"pull"`

	// CI is set when a recognized CI environment is detected; it gates the
	// GitHub Actions renderer and the --fail-on-waste safeguard.
	CI string `json:"ci,omitempty"` // "" | github_actions | gitlab | other
}

// RedactedValue replaces any build-arg value whose key looks secret.
const RedactedValue = "«redacted»"

// CacheRef is one parsed --cache-from/--cache-to value. Mode is kept separate
// from Attrs because Tier 0's most-triggered rule turns on it, and an absent
// mode means min, not unknown.
type CacheRef struct {
	Type  string            `json:"type"`           // gha | registry | local | inline | s3 | ...
	Mode  string            `json:"mode,omitempty"` // "" (=min) | min | max
	Attrs map[string]string `json:"attrs,omitempty"`
	Raw   string            `json:"raw"`
}

// Base is a stage's resolved base image. Storing Digest against a stable Ref
// is what makes "upstream republished the tag" detectable.
type Base struct {
	Stage  string `json:"stage"`
	Ref    string `json:"ref"`
	Digest string `json:"digest"`
	// Pinned is true when Ref already carries a digest, in which case a move
	// is impossible and mutable_base_tag must not fire.
	Pinned bool `json:"pinned"`
}

// Stage is one Dockerfile stage in declaration order.
type Stage struct {
	Name  string `json:"name"` // "" for an unnamed stage; index still identifies it
	Index int    `json:"index"`
	Steps []Step `json:"steps"`

	// ChainFinal is the chain hash of the last step. A stage entered via
	// COPY --from seeds its chain from the dependency's ChainFinal, which is
	// what folds cross-stage edges into root-cause attribution.
	ChainFinal string `json:"chain_final"`
}

// Step is one instruction. N is the build-wide step number as printed, so a
// finding's step reference matches what the user sees.
type Step struct {
	N       int    `json:"n"`
	Stage   string `json:"stage"`
	Instr   string `json:"instr"` // FROM | RUN | COPY | ADD | ENV | ARG | ...
	Norm    string `json:"norm"`  // post-ARG-expansion, canonicalized; hashed
	Text    string `json:"text"`  // display form, as written
	Line    int    `json:"line"`  // from the BuildKit AST, never a regex guess
	EndLine int    `json:"end_line"`

	// Fileset is non-nil only for instructions that read the build context.
	Fileset *Fileset `json:"fileset,omitempty"`

	// Mounts records RUN --mount flags. Semantics that must be preserved:
	// type=cache and type=secret do not affect the cache key; type=bind,from=
	// does, and creates a cross-stage edge.
	Mounts []Mount `json:"mounts,omitempty"`

	// ArgsUsed lists build args in scope that this step's key depends on,
	// so an ARG change can be attributed to the exact steps it invalidated.
	ArgsUsed []string `json:"args_used,omitempty"`

	Chain          string `json:"chain"`
	ObservedCached bool   `json:"observed_cached"`
	Skipped        bool   `json:"skipped"` // never ran (unused stage, short-circuit)
	DurationMS     int64  `json:"duration_ms"`
}

// Fileset is the set of context files an instruction would send.
//
// SetHash and Entries deliberately do not share a source. SetHash and Count
// describe the complete set from the walk; Entries is a truncated, sorted list
// kept for human-readable evidence. Deriving the hash from Entries would make a
// change to file 2001 invisible, and dcd would report "nothing changed" while
// the build rebuilt — the worst failure this tool has. Construct with
// NewFileset, which is the only place the two are computed together.
type Fileset struct {
	Count     int     `json:"count"`
	SetHash   string  `json:"set_hash"`
	Truncated bool    `json:"truncated"` // more entries than the cap; Entries is a sample
	Entries   []Entry `json:"entries,omitempty"`
}

// Entry hashes content, mode and path. mtime is excluded deliberately, matching
// BuildKit's content-based cache; including it produces constant phantom findings.
//
// The encoding is a contract shared with the diff engine and the renderers: a
// directory's Path ends in "/" and its Hash is empty, and a symlink has
// Mode "symlink" and Hash "link:<target>" — the link is recorded, never
// followed.
type Entry struct {
	Path string `json:"path"`
	Mode string `json:"mode"` // octal, e.g. "0644", or "symlink"
	Hash string `json:"hash"`
}

// IsDir reports whether the entry is a directory, per the path encoding above.
func (e Entry) IsDir() bool { return len(e.Path) > 0 && e.Path[len(e.Path)-1] == '/' }

// IsSymlink reports whether the entry is a symlink.
func (e Entry) IsSymlink() bool { return e.Mode == "symlink" }

// Mount is one RUN --mount.
type Mount struct {
	Type   string `json:"type"` // cache | secret | bind | tmpfs | ssh
	Target string `json:"target,omitempty"`
	From   string `json:"from,omitempty"`
	ID     string `json:"id,omitempty"`
	// AffectsKey is false for cache/secret/tmpfs/ssh and true for bind.
	AffectsKey bool `json:"affects_key"`
}

// Edge is a dependency between stages, used to walk the DAG to a root cause.
type Edge struct {
	From string `json:"from"` // producing stage
	To   string `json:"to"`   // consuming stage
	Via  string `json:"via"`  // "COPY --from" | "FROM" | "RUN --mount=type=bind,from"
	Step int    `json:"step"` // consuming step number
}
