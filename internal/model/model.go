// Package model is the output contract: the exact shape the --json renderer
// emits and the terminal and GitHub Actions renderers read.
//
// It exists as its own package for one structural reason: the diff engine
// produces Findings and so does the rule engine, and the diff engine invokes
// the rule engine. Putting Finding in either of them creates an import cycle.
// Everything here is plain data with no behavior; rendering lives in report.
package model

import "github.com/sibikrish3000/dcd/internal/snapshot"

// SchemaVersion is the --json contract version. Consumers read verdict and
// findings and ignore the rest, so additive fields do not bump it.
const SchemaVersion = 1

// Report is one complete analysis.
type Report struct {
	Schema      int       `json:"schema"`
	ToolVersion string    `json:"tool_version"`
	Build       Build     `json:"build"`
	Verdict     Verdict   `json:"verdict"`
	Findings    []Finding `json:"findings"`
	Steps       []Step    `json:"steps"`
	Env         Env       `json:"env"`
}

// Build identifies the run and leads with cost, because "78s wasted" is what
// earns the next twenty lines of attention.
type Build struct {
	ID           string  `json:"id"`  // series id, not this run
	Run          string  `json:"run"` // ULID, this run
	Target       string  `json:"target"`
	Platform     string  `json:"platform"`
	DurationMS   int64   `json:"duration_ms"`
	WastedMS     int64   `json:"wasted_ms"`      // sum of steps that could have been cached
	BaselineRun  *string `json:"baseline_run"`   // nil on first run
	BaselineAgeS *int64  `json:"baseline_age_s"` // nil on first run
}

// VerdictCode is a closed set. Consumers switch on it.
type VerdictCode string

const (
	VerdictFullyCached        VerdictCode = "fully_cached"
	VerdictCacheInvalidated   VerdictCode = "cache_invalidated"
	VerdictCacheUnavailable   VerdictCode = "cache_unavailable"
	VerdictCacheMisconfigured VerdictCode = "cache_misconfigured"
	VerdictNoBaseline         VerdictCode = "no_baseline"
	VerdictUnexplainedMiss    VerdictCode = "unexplained_miss"
)

// Confidence is part of the output, not the consumer's judgment: certain
// findings may gate a build, advisory ones must never fail CI.
type Confidence string

const (
	Certain  Confidence = "certain"  // Tier 0-2, deterministic
	Likely   Confidence = "likely"   // Tier 3, a hypothesis
	Advisory Confidence = "advisory" // Tier 4, static advice
)

type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
)

// Verdict is the single answer to "why". Findings scroll; a verdict does not.
type Verdict struct {
	Code       VerdictCode `json:"code"`
	Tier       int         `json:"tier"`
	Confidence Confidence  `json:"confidence"`
	Summary    string      `json:"summary"`
	RootCause  *string     `json:"root_cause"` // finding id, nil if none

	// Roots is how many independent root causes were found.
	//
	// RootCause stays singular deliberately — it is a pointer to the one
	// representative worth leading with, not the answer itself, and the full
	// set is already in findings[] with per-step attribution in steps[].cause.
	// This count exists so a consumer can implement a CI policy stricter than
	// dcd's own without re-deriving it by filtering findings: "more than one
	// root" is a meaningful signal on its own, and a build can carry a second
	// root that costs nothing today and real time as soon as the first is
	// fixed.
	Roots int `json:"roots"`
}

// Finding is one piece of evidence-backed reasoning. Never accuse without
// evidence: Evidence is not optional.
type Finding struct {
	ID         string     `json:"id"` // "f_01", stable within a report
	Rule       string     `json:"rule"`
	Tier       int        `json:"tier"`
	Severity   Severity   `json:"severity"`
	Confidence Confidence `json:"confidence"`
	Title      string     `json:"title"`
	Detail     string     `json:"detail"`
	Location   *Location  `json:"location"` // nil for env/context findings
	Evidence   Evidence   `json:"evidence"`
	Impact     Impact     `json:"impact"`
	Fix        *Fix       `json:"fix"`
}

// Location is always derived from the BuildKit AST.
type Location struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	EndLine int    `json:"end_line"`
	Stage   string `json:"stage,omitempty"`
	Step    int    `json:"step,omitempty"`
}

// EvidenceKind is a closed set; each kind fixes which Evidence fields are populated.
type EvidenceKind string

const (
	EvBuildArg        EvidenceKind = "build_arg"        // Key, Before, After
	EvFileset         EvidenceKind = "fileset"          // Files, Changed, Total
	EvInstructionText EvidenceKind = "instruction_text" // Before, After
	EvBaseDigest      EvidenceKind = "base_digest"      // Key (ref), Before, After
	EvCacheConfig     EvidenceKind = "cache_config"     // CacheTo, CacheFrom, Key
	EvStatic          EvidenceKind = "static"           // Key, Note
)

// Evidence is a flat discriminated record rather than an interface, so it
// round-trips through JSON without custom unmarshaling.
type Evidence struct {
	Kind EvidenceKind `json:"kind"`

	Key    string  `json:"key,omitempty"`
	Before *string `json:"before,omitempty"`
	After  *string `json:"after,omitempty"`

	// kind=fileset
	Files   []FileChange `json:"files,omitempty"`
	Changed int          `json:"changed,omitempty"`
	Total   int          `json:"total,omitempty"`
	// BuildOutputChanged is how many of Changed are build artifacts. It is a
	// field rather than something a renderer sums, because "308 of these are
	// build artifacts that don't belong in the image" is the sentence that
	// makes the highest-value finding land, and classifying a path as build
	// output needs the ecosystem detector — which is diagnosis, not formatting.
	BuildOutputChanged int `json:"build_output_changed,omitempty"`

	// kind=cache_config
	CacheFrom []snapshot.CacheRef `json:"cache_from,omitempty"`
	CacheTo   []snapshot.CacheRef `json:"cache_to,omitempty"`

	// kind=static
	Note string `json:"note,omitempty"`
}

// ChangeKind classifies a file change so the renderer can group build output
// separately from real source edits.
type ChangeKind string

const (
	ChangeAdded   ChangeKind = "added"
	ChangeRemoved ChangeKind = "removed"
	ChangeContent ChangeKind = "content"
	ChangeMode    ChangeKind = "mode" // mode-only: invisible unless named
)

// FileChange is one entry in a fileset diff. Path may be a directory rollup
// when many files under it changed together.
type FileChange struct {
	Path        string     `json:"path"`
	Kind        ChangeKind `json:"kind"`
	Count       int        `json:"count,omitempty"` // >1 when Path is a rollup
	Before      string     `json:"before,omitempty"`
	After       string     `json:"after,omitempty"`
	BuildOutput bool       `json:"build_output,omitempty"` // dist/, .next/, target/, ...
}

// Impact is what makes one problem stop reading as eleven.
type Impact struct {
	Steps    []int `json:"steps"`
	WastedMS int64 `json:"wasted_ms"`
}

// FixKind is a closed set of structured patches, never prose.
type FixKind string

const (
	FixAppendLines FixKind = "append_lines"
	FixCreateFile  FixKind = "create_file"
	FixReplaceFlag FixKind = "replace_flag" // buildx invocation, not a file
	FixReorder     FixKind = "reorder"      // always Safe=false
)

// Fix is a proposal. Safe=false is mandatory on every instruction reordering,
// because you cannot know statically what a RUN reads.
type Fix struct {
	Kind  FixKind  `json:"kind"`
	File  string   `json:"file,omitempty"`
	Lines []string `json:"lines,omitempty"`
	Safe  bool     `json:"safe"`
}

// Cause distinguishes the origin of a bust from its downstream fallout.
type Cause string

const (
	CauseRoot       Cause = "root"
	CauseCollateral Cause = "collateral"
)

type Status string

const (
	StatusCached  Status = "cached"
	StatusMiss    Status = "miss"
	StatusSkipped Status = "skipped"
)

// Step is the rendered view of a build step: what the step table prints.
type Step struct {
	N           int    `json:"n"`
	Stage       string `json:"stage"`
	Instruction string `json:"instruction"`
	Text        string `json:"text"`
	Line        int    `json:"line"`
	Status      Status `json:"status"`
	Cause       *Cause `json:"cause"` // nil when cached
	DurationMS  int64  `json:"duration_ms"`
}

// Env mirrors the invocation, with digest_changed folded in so a consumer does
// not need the baseline snapshot to see that a tag moved.
type Env struct {
	BuildxVersion string              `json:"buildx_version"`
	Driver        string              `json:"driver"`
	CacheFrom     []snapshot.CacheRef `json:"cache_from"`
	CacheTo       []snapshot.CacheRef `json:"cache_to"`
	Bases         []BaseView          `json:"bases"`
}

type BaseView struct {
	Stage         string `json:"stage"`
	Ref           string `json:"ref"`
	Digest        string `json:"digest"`
	DigestChanged bool   `json:"digest_changed"`
}
