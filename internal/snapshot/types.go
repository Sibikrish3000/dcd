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

	// ExitCode is the exit code of the build that produced this snapshot:
	// buildx's own, propagated unchanged.
	//
	// The polarity is deliberate and load-bearing. Zero means "clean", and it
	// is also what a snapshot recorded without invoking a build (dcd record)
	// carries, and what every snapshot written before this field existed
	// decodes to. A bool named the other way round — BuildOK, zero-valued
	// false — would make every record already on disk read as a failed build
	// and silently vanish from the baseline pool on upgrade.
	//
	// A nonzero code means the build stopped part-way, so this record
	// describes only the steps that ran: every step after the failure carries
	// Observation ObservedNotRun. Store.Latest refuses it as a baseline for
	// exactly that reason — diffing against it would report steps that never
	// ran as changes that never happened.
	ExitCode int `json:"exit_code"`

	// Degraded marks a snapshot whose observation is incomplete: a --progress
	// mode other than rawjson, or a rawjson stream that did not parse. The
	// record is still diffable — chains are computed statically, from the
	// Dockerfile and the context — but per-step cache status and timings are
	// absent, so a verdict derived from it cannot be certain. Baseline
	// selection prefers a non-degraded record and falls back to this one,
	// lowering confidence rather than reporting no_baseline.
	Degraded       bool   `json:"degraded,omitempty"`
	DegradedReason string `json:"degraded_reason,omitempty"`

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

	Chain          string      `json:"chain"`
	Observation    Observation `json:"observation"`
	ObservedCached bool        `json:"observed_cached"` // meaningful only when Observation == ObservedRan or ObservedDeduplicated
	DurationMS     int64       `json:"duration_ms"`     // meaningful only when Observation == ObservedRan or ObservedDeduplicated
}

// Observation classifies why a step does or does not have an observed status,
// which is not the same question as whether it was cached.
//
// The distinction that matters: a step BuildKit never ran because dcd's static
// step model and BuildKit's own DAG disagree (ObservedMissing) must not look
// identical to a step BuildKit never ran for a well-understood reason
// (ObservedNotRun, ObservedDeduplicated, ObservedMetadataOnly). Collapsing
// them into one "skipped" bit hides a real model divergence behind ordinary,
// harmless cases forever — dcd would silently stop noticing when its own step
// accounting had drifted from what BuildKit actually does. ObservedMissing is
// a Tier 3 condition: evidence to dump, never a verdict to invent.
type Observation string

const (
	// ObservedRan means a vertex was found and matched to this step; Cached
	// and DurationMS come from it directly.
	ObservedRan Observation = "ran"
	// ObservedNotRun means the whole stage produced no vertices at all, which
	// happens when --target selects a stage that does not depend on this one.
	// Expected and harmless.
	ObservedNotRun Observation = "not_run"
	// ObservedDeduplicated means this step's stage clearly ran, but BuildKit
	// merged this step's vertex with an identical one elsewhere in the build.
	// Two steps sharing a Chain value are, by construction, the same
	// content-addressed operation over the same inputs, so if BuildKit only
	// emitted one vertex for that content it folded every other occurrence
	// into it — the common case is two stages sharing a base image (one FROM
	// vertex for both), but it is not special to FROM: a plain `WORKDIR /app`
	// repeated verbatim in a second stage that starts from the same base gets
	// folded the same way, and any instruction can, in principle. Cached and
	// DurationMS are borrowed from the vertex that stands in for it, because
	// the underlying operation really did run (or hit) exactly once.
	ObservedDeduplicated Observation = "deduplicated"
	// ObservedMetadataOnly means this instruction is one BuildKit folds
	// directly into the image config and never gives its own vertex, ever —
	// not "usually", not "when cached": CMD, ENTRYPOINT, ENV, LABEL, EXPOSE,
	// USER, VOLUME, STOPSIGNAL, SHELL, ARG, ONBUILD, HEALTHCHECK and the
	// deprecated MAINTAINER, confirmed against real BuildKit 0.36 output.
	// Reaching this state is not a divergence: it is the expected, permanent
	// shape of these instructions, and reporting it as ObservedMissing would
	// make a Tier-3 "model diverged" finding fire on nearly every Dockerfile
	// in existence, since almost none omit a CMD or ENTRYPOINT — the same
	// class of always-on false positive as counting a FROM vertex as waste.
	ObservedMetadataOnly Observation = "metadata_only"
	// ObservedInherited means this step is a stage-rooted FROM (`FROM builder
	// AS runtime`): the producing stage's filesystem state is already
	// materialized, so there is no fresh operation for BuildKit to run and no
	// vertex is ever emitted for it — confirmed against real BuildKit 0.36
	// output, where such a stage's reported step total does not even reserve
	// a slot for it. Same shape as ObservedMetadataOnly (an expected,
	// permanent absence, not a divergence), kept as its own value because the
	// reason is structurally different: a config directive is never executed
	// at all, while a stage-rooted FROM's content did run, just as part of an
	// earlier stage.
	ObservedInherited Observation = "inherited"
	// ObservedMissing means the stage otherwise produced vertices, this step's
	// did not, it is not the dedup case, and it is not a metadata-only
	// instruction. dcd's step model and BuildKit's DAG have diverged for a
	// reason dcd does not understand.
	ObservedMissing Observation = "missing"
)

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
