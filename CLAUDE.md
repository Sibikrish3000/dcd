# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What dcd is

A CLI that wraps `docker buildx build`, snapshots every build's cache-relevant inputs, and on the next build diffs against that snapshot to explain **why** a layer was not cached — with file-level evidence and root-cause vs. collateral attribution.

The core insight the whole design rests on: BuildKit reports *that* a step was cached, never *why not*. The product is the local history store plus the diff. Do **not** attempt to reproduce BuildKit's internal cache keys; dcd computes an independent chain hash and diffs its own snapshots.

## Specification documents

- `IMPLEMENTATION.md` — the engineering brief: package layout, design principles, milestone order (M1–M7), non-goals. Where it disagrees with the design conversation, **this brief wins**.
- `claude-chat.md` — the full design spec: tier system, snapshot schema, terminal report layouts, `--json` schema, Tier 4 static rule set. Git-ignored (private), so it may be absent in a fresh clone; the brief references it heavily.

## Commands

Go is at `/opt/homebrew/bin/go` (Go 1.27). Prepend `export PATH=/opt/homebrew/bin:$PATH` if `go` is not found.

```bash
go build ./...
go vet ./...
go test ./... -count=1                        # -count=1 defeats the test cache
go test ./internal/dockerfile -run TestArgScope -v   # one test
gofmt -w internal/                            # run before committing; CI-relevant
```

Docker-dependent tests are behind a build tag and are skipped by default:

```bash
go test -tags docker ./internal/buildctx -run Oracle           # verify goldens still match BuildKit
go test -tags docker ./internal/buildctx -run Oracle -update   # regenerate goldens
go vet -tags docker ./internal/buildctx                        # tagged files are invisible to plain vet
```

The oracle needs a BuildKit-capable builder. The default `docker` driver cannot export to a local directory, so a container-driver builder is created once and reused:

```bash
docker buildx create --name dcd-oracle --driver docker-container --bootstrap
```

This works against a Podman socket as well as dockerd — the socket only launches the container, and the BuildKit inside it is genuine. The test creates the builder itself if it is missing, and skips (not fails) when no daemon or no buildx is available.

A buildx builder is bound to the endpoint of the docker context active when it was created, so verifying the same goldens against a different daemon means a different builder name:

```bash
DCD_ORACLE_BUILDER=dcd-oracle-dockerd go test -tags docker ./internal/buildctx -run Oracle
```

The checked-in goldens were generated through Podman-launched BuildKit and then verified byte-identical against real dockerd (Docker 29.5.2, Ubuntu 24.04, overlayfs, via colima). Re-verify on a Linux runner with dockerd whenever a fixture or the buildx version changes.

## Architecture

### Dependency direction is enforced by hand

```
cmd/dcd  → cli
cli      → record, buildctx, dockerfile, snapshot   (+ invoke, diff, report later)
record   → dockerfile, buildctx, snapshot           (assembly: AST + filesets → Snapshot)
diff     → snapshot, model, rules
rules    → dockerfile, model
buildctx → snapshot, rules                          (constructs rules.ContextSummary)
report   → model
snapshot → nothing internal                         (leaf; keep it that way)
```

`snapshot` is the data spine — types, hashes, store — and it is a **leaf** so that `diff`, `rules` and `report` can depend on it cheaply. Assembly is a separate responsibility with a much wider footprint, so it lives in `record`: `record.New(Options)` takes a parsed Dockerfile plus a walked context and returns a `*snapshot.Snapshot`, and `cmd/dcd` hands that to the store. Putting `BuildStages` in `snapshot` would drag the BuildKit AST behind every import of a plain struct. `go list -deps ./internal/snapshot | grep dcd` must print only `snapshot` itself.

`report` and `diff` must never import `invoke` or `buildctx`. The diff engine takes two `snapshot.Snapshot` values and returns `[]model.Finding` — it does no I/O, invokes no Docker, formats nothing. That is what makes it testable from hand-written fixtures, which is the project's main defense against complexity.

Two deviations from the layout in `IMPLEMENTATION.md`, both deliberate:

- **`internal/model` exists** and holds `Report`, `Verdict`, `Finding`, `Evidence`, `Fix`, `Step`. The brief puts `Finding` in `diff`, but `diff` invokes the Tier 4 rule engine and `rules` emit Findings, so `Finding` in either package is an import cycle. `model` is pure data.
- **`internal/buildctx`, not `internal/context`** — a package named `context` shadows the standard library in every file importing both.

### The four spine types

`snapshot.Snapshot` (on-disk record), `snapshot.Step`, `model.Finding`, `rules.Rule`. All are plain serializable structs with no behavior; logic lives in functions that transform them. Do not add an `Explain()` method to `Finding` — rendering belongs to `report`.

### Hashing rules that must not drift

- Entries hash **content + mode + path**. **mtime is excluded on purpose** — BuildKit's cache is content-based, and hashing mtime produces constant phantom findings. `TestSetHashIgnoresMtime` guards this.
- **All hashing lives in `internal/snapshot/hash.go`, and every hash is a pure function of sorted input.** Never range over a map to build hash input: Go randomizes map iteration, so the resulting phantom busts are intermittent across runs and near-impossible to chase. `ArgScopeHash` sorts keys for exactly this reason; `FilesetHash` sorts entries.
- **`SetHash` and `Entries` must never share a source.** `Entries` is capped for storage (`EntryCap`, ~2000); `SetHash` and `Count` describe the *complete* set from the walk. A hash derived from the stored list would be blind to a change in file 2001 — dcd would report "nothing changed" while the build rebuilt, which is the worst failure this tool has. `snapshot.NewFileset(all, cap)` is the only correct constructor: it takes the full list, hashes and counts it, then truncates. `TestSetHashCoversEntriesBeyondTheCap` and `TestSetHashIsIndependentOfCap` guard both directions.
- `Fileset` entry encoding is a contract consumed by tests and downstream packages: a directory's `Path` ends with `/` and carries an empty `Hash`; a symlink has `Mode == "symlink"` and `Hash == "link:<target>"` (the link is recorded, never followed). Directories participate in `SetHash` — an added empty directory is a real invalidation — but are excluded from `Fileset.Count`, which is the number the report prints.
- `Norm` is the instruction text after ARG expansion, canonicalized: flags sorted, arguments JSON-quoted, so the same COPY written in shell and exec form produces one string.
- Chain: `chain[i] = H(chain[i-1], norm[i], fileset_hash[i])`, seeded from the base image digest, or from `H(dep_stage.chain_final)` for a stage entered via `COPY --from`. Folding the cross-stage edge into the chain is what gives multi-stage root-cause attribution; `Stage.ChainFinal` exists for that seed.
- `build_id = sha256(abs_context_path, dockerfile_relpath, target_stage, platform)`. Dockerfile contents and build-arg *values* are excluded deliberately — those are what gets diffed. Include them and every build is its own series with no baseline.

### Adding a field to a persisted struct: the zero value must mean "old record", never "condemned"

Every new field on `snapshot.Snapshot` (or anything else the store writes) is read back from JSON that predates it, where the key is simply absent and Go fills in the zero value. So the zero value is not a default you get to choose freely — it is the value **every record already on disk** will report.

Two rules, both learned from a near-miss in M5, and both due again in M6 and M7 as those milestones add fields:

- **Orient the field so its zero value is the benign, "assume fine / unknown" case.** `ExitCode int` zero-valued is `0` = clean, which is correct for old records *and* for `dcd record`. The `BuildOK bool` this replaced would have zero-valued to `false` = failed, silently emptying every existing user's baseline pool on upgrade — no error, no log line, just `no_baseline` for a build cycle while the tool looks like it is working normally. That class of bug is invisible precisely because nothing fails.
- **The decode test must plant raw JSON with the key absent** — a literal in the test file, not a struct built by a helper with the field left unset. A struct-based test passes trivially because the field exists in memory either way; only the JSON literal exercises the path a real upgrade takes. `TestLatestAcceptsARecordWrittenBeforeTheOutcomeFieldsExisted` is the pattern to copy.

When a field genuinely cannot be oriented that way, bump `SchemaVersion` instead and let `Latest` skip the old records honestly. Silently reinterpreting them is the one option that is never acceptable.

### Semantics that are easy to get backwards

- **Mount key participation**: `type=bind` affects the cache key; `type=cache`, `type=secret`, `tmpfs` and `ssh` do not. Users believe the opposite. Stored as `Mount.AffectsKey` so the decision is made once.
- **`instructions.GetMounts` is half-parsed at parse time.** Without calling `cmd.Expand(expander)` first, BuildKit defers every mount field except `from` and leaves `Type` at its default `bind` — a cache mount then reads as a bind mount and lands in the key. `internal/dockerfile/parse.go` expands before reading mounts.
- **`.dockerignore` anchoring lives in `ignorefile.ReadAll`, not `patternmatcher`.** ReadAll strips the leading `/`, which is what anchors `/tmp` to the context root. Feeding raw lines straight to `patternmatcher` tests a pipeline dcd does not run; `TestAnchoringHappensInTheReader` pins this.
- **Ignored directories are never pruned during the walk.** A later `!` exception can re-include a path under an excluded directory, so pruning drops files BuildKit actually sends. Content is hashed for sent files only, which is where the time goes.
- **ARG scope**: meta ARGs (before the first `FROM`) are in scope for `FROM` lines; a stage ARG must be redeclared to be in scope and does not cross stages. An ARG participates in the cache key of every step *after its declaration*, not only the steps that reference it — hence `Instruction.ArgsInScope` and `ArgScope`.
- **`ContextSummary` is the zero-I/O boundary for static rules.** Every count is a Present/Sent pair (Sent is post-`.dockerignore`), so a rule answers "is `dist/` already ignored?" with `SentFiles == 0` rather than re-implementing last-match-wins. Rules must not stat, read, or shell out; `DockerignoreLines` is for phrasing sentences, never for matching. Sort map keys before emitting findings — golden output depends on it.
- **`Truncated` and `DirsTruncated` degrade different things and must stay separate.** `Truncated` means the walk stopped early, so counts are genuinely short and a rule must fall back to a qualitative message. `DirsTruncated` means the depth-4 cutoff hid a directory that was sending files, so `Dirs` is an incomplete *enumeration* — but every count stays exact, because files are attributed to all ancestors regardless of depth. Conflating them would suppress counts in any repository with a five-level path, which is most of them.

### Diagnosis tiers run in strict order, stopping at first hit — but the stop is stage-scoped, not global

Tier 0 (was caching possible at all: `mode=min`, missing `--cache-from`, platform mismatch, GHA eviction) gates everything. Then Tier 1 base image moved, Tier 2 chain divergence, Tier 3 chain identical but observed miss, Tier 4 static rules. **The ordering is the product** — checking Dockerfile instructions before checking `mode=min` confidently misdiagnoses the most common CI case.

**"Stop at first hit" applies per stage, not to the whole build.** Tier 1 claims the stages whose base digest moved (plus their transitive downstream) and Tier 2 runs on the remainder — rather than a single Tier 1 hit anywhere suppressing Tier 2 everywhere. A base move in one trivial stage must not hide a real root in an unrelated one. The tiers still stop in order *within* a stage.

Never invent a Dockerfile reason for a miss the model cannot explain: emit `unexplained_miss` and dump evidence. Every finding carries structured evidence (file, field, before/after) and a `confidence` of `certain | likely | advisory`; `advisory` must never fail CI.

`rules` is the only place built for extension — rules self-register via `init()` and `All()` sorts by name so goldens do not depend on map order. Elsewhere prefer a plain switch.

## Testing discipline

**The M1 gate is oracle-produced, not hand-written.** Expectations in `internal/buildctx/testdata/golden/` come from BuildKit itself: the oracle builds `FROM scratch` + the COPY under test with `--output type=local`, and that export is projected into a golden. The no-daemon test asserts the walker reproduces it; the tagged oracle test fails if BuildKit's semantics move. Never hand-edit a golden — regenerate with `-update` and read the diff.

Fixtures live in `testdata/fixtures/<name>/` as `files/` plus a `fixture.json` manifest declaring the three things git cannot store: empty directories, symlinks, and exact modes. They are materialized into a temp dir per test, so they are identical on a fresh clone under any umask.

Everything else is fixture-driven with no Docker: the diff engine gets table-driven tests over hand-written snapshot pairs, and renderers get golden files. When a new gate passes on the first run, mutate the implementation to confirm the test actually fails before trusting it.

## Store and chain facts worth knowing before touching M3

- **The chain is the spec's formula and nothing more**: `H(chain[i-1], norm[i], fileset[i])`. Build args are *not* a fourth input. An in-stage `ARG` is itself a step, its resolved value is in that step's `Norm`, and every later step inherits it through `chain[i-1]` — which is both sufficient and more precise. Hashing the in-scope arg map instead also folds in meta ARGs (in scope for `FROM` lines only) and busts every stage whenever any of them changes; `TestMetaArgDoesNotBustStagesThatDoNotRedeclareIt` guards this. `ArgScopeHash` still exists, for diff *evidence* only — display and correctness deliberately do not share a mechanism.
- **Two cross-stage seams, different on purpose.** `FROM builder AS runtime` seeds the stage from `builder.ChainFinal`; `COPY --from=builder` folds `ChainFinal` into *that one step*, which is what puts attribution on the COPY line rather than the consuming stage's FROM. Both use `ChainFinal` only — never the dependency's chain history, or an early change upstream moves a downstream chain whose actual input never moved.
- **Every hash field is length-prefixed** (`writeField`). Delimiter encodings are forgeable here: newlines are legal in Linux filenames and arbitrary in build-arg values, and `{"A":"1","B":"2"}` once collided with `{"A":"1\nB\x002"}`.
- **Store layout**: `<root>/<build_id>/<unixnano>-<run>.json`, newest-first by filename so listing never parses timestamps or trusts mtime (which export/import would not preserve). Writes are write-then-rename. `KeepPerSeries = 5`.
- **A missing or unreadable baseline is never an error.** `Latest` returns `(nil, nil)` for an unknown series, skips records with a mismatched schema, and skips corrupt files in favour of an older one. `--fail-on-waste` keyed on an error here would fail every first push to a new branch.
- Run ids arrive from bundles written on other machines, so they are untrusted path input — `sanitize` keeps them inside their series directory.

### Not every recorded snapshot can serve as a baseline

`dcd build` writes a record even when the build failed (its evidence is the whole point) and even when observation was degraded. Neither is sound to diff against, so `Latest` filters where the other store methods do not:

- **A nonzero `ExitCode` is skipped outright.** That record describes only the steps that ran — everything after the failure carries `ObservedNotRun` — so diffing against it reports steps that never ran as changes that never happened. It also makes Tier 3 meaningless: "chain identical but not cached" says nothing about a step that never executed.
- **A `Degraded` record is a fallback, not a skip.** Its chains are complete (they are computed statically); only its observations are missing. `Latest` prefers any clean record, even an older one, and returns a degraded one only when nothing better exists — the caller lowers confidence by reading `snap.Degraded` off the returned record, so there is no second return value to drift.
- **`ExitCode`'s polarity is load-bearing.** Zero means clean, and it is also what `dcd record` produces and what every record written before the field existed decodes to. A `BuildOK bool` would have zero-valued to `false`, making every snapshot already on disk read as a failed build and silently emptying the baseline pool on upgrade. `TestLatestAcceptsARecordWrittenBeforeTheOutcomeFieldsExisted` plants a raw JSON literal with no `exit_code` key at all, which is the only form of that test that actually proves anything.
- **`Prune` retains the newest *usable* record** on top of the newest `KeepPerSeries`. Recency alone would let five consecutive failures evict the last clean baseline — exactly when someone is rebuilding repeatedly and most wants an explanation — silently defeating the selection `Latest` just did. Worst case is one extra file.
- **The filter lives only in `Latest`.** `Export` stays unfiltered because it transports *history*: filtering would hard-error `"nothing to export"` for a series whose last five builds failed, and would destroy the receiver's ability to see that they failed (the receiver's own `Latest` filters anyway). `List` stays unfiltered for a decisive reason rather than a judgment call — **`Prune` calls `List`**, so a filtered `List` would make failed records unprunable and grow the series directory without bound. `dcd list` labels each record's baseline eligibility instead, because "list shows five runs but dcd says no baseline" is otherwise an unanswerable support ticket.

### Tier 2 is multi-root: a build is a DAG, not one chain

Independent stages build concurrently, so a bust in `builder` and a bust in an unrelated `assets` stage are **two roots**, not one root plus collateral. `internal/diff`'s `findRoots` classifies per stage, walking steps by **index within the stage** (never by `Step.N`, which renumbers when an instruction is inserted):

- `Norm` differs → local cause, checked **unconditionally, including on a `COPY --from` step**. An edited `--chown` on a line whose producer also moved is two real simultaneous causes, not one.
- `Fileset.SetHash` differs → local cause. A `--from` step never has a fileset, so the two cases are mutually exclusive by construction.
- An edge step whose producer's `ChainFinal` moved → collateral, attributed to that specific producer (so a report names *which* stage, not a vague "downstream").
- A structural difference (step count, or `Instr` at a position) → `causeShape`, and the walk **stops** for that stage. Continuing would compare a `RUN`'s `Norm` against a `COPY`'s and report a cause at every remaining position.

**There is deliberately no "eliminate origins downstream of another origin" pass, and adding one would be a regression.** A pure-collateral stage has zero local causes and never becomes a candidate, so elimination has nothing to remove; but a stage that consumes a busted producer *and* has its own independent change is downstream of that producer, so elimination would delete a genuine, separately-actionable root. `TestConsumerWithItsOwnChangeIsAlsoARoot` pins this.

**Every local cause is reported, not just the first per stage**, and each is charged **counterfactually**. `localCause.WastedMS` is the missed time from that root's own step onward plus every stage transitively downstream of it — so a secondary root carries what it will cost *once the primary ahead of it is fixed*, not the zero it contributes today. Reporting zero would make a real cache bug look free and keep it invisible until someone fixed the primary and it abruptly appeared.

The consequence to hold onto: **per-root waste deliberately overlaps and does not sum to `Build.WastedMS`.** A secondary charges for a subset of its primary's steps, and two producers feeding one consumer both charge for that consumer's steps. They answer different questions — a root's figure is "what does this cost me", the build's is "what did this build actually waste". Only the latter is a total.

This is also why `--fail-on-waste` needs no extra predicate beyond its threshold: a root's step set is always a subset of the build's missed steps, so `Build.WastedMS` already covers anything a root could charge. `Verdict.Roots` is exposed in the JSON for consumers who want a stricter policy of their own ("fail if more than one root"), not because dcd's own gate needs it. The M7 safeguard still stands on top: `no_baseline` and `cache_unavailable` downgrade to a warning and exit 0 regardless of flags.

**A root is therefore not necessarily the first miss in its stage.** Renderers and `model.Step.Cause` assignment must read the computed cause, never re-derive it from position — that is what the bold-`MISS`-vs-dim-`miss` distinction depends on.

Two snapshot details `findRoots` has to respect, both easy to get wrong:

- **`Edge.From` is not canonical stage identity.** `Edge.To` is `identity()`'s output, but `Edge.From` holds the literal `--from=` text or base expression, and because `record` keys its stage table by *both* name and index, `COPY --from=0` against a stage declared `AS builder` records `Edge.From == "0"`. `resolveProducer` resolves name-first, then index. An unresolvable value (`COPY --from=nginx:latest`, an external image) is an anomaly, never a nil dereference.
- **`snapshot.Step` has no `From` field**, so `Edge{To, Step}` is the only structured record of a cross-stage consumption; edges are indexed by `Step.N`, which is build-wide unique.

`findRoots` returns no `error`, deliberately: every input is in memory, and every degenerate case (a vanished stage, an unresolvable edge, a baseline recorded by `dcd record` against a current from `dcd build` so digests are resolved on only one side) is an *anomaly the user needs to see*, not a reason to abandon the diagnosis.

## Milestone status

M1 (Dockerfile AST + context walk with `.dockerignore` filtering) and M2 (chain hashing, snapshot store with prune, export/import) are complete and green, including the oracle gate.

M2 ships four commands, none of which contact a daemon: `dcd record [context]` walks and snapshots, `dcd list` shows a series newest-first, and `dcd export` / `dcd import` move a series between machines. Try it end to end with `XDG_STATE_HOME=$(mktemp -d) go run ./cmd/dcd record .`.

M1-M4 are complete. M3: `dcd build [context]` invokes `docker buildx build` for real, streams its output live, records a snapshot, and exits with buildx's own code. Verified end to end against the real podman-backed `dcd-oracle` builder, not just fakes.

`internal/invoke` has: rawjson parsing (`ParseProgress`) folding deltas into `Vertex` by digest; `--metadata-file` parsing (`ReadMetadata`/`Images`/`MatchImage`) for resolved base digests, which is Tier 1's only input; cache-flag parsing (`ParseCacheRefs`, `ExportsIntermediateLayers`) for Tier 0's most-triggered rule; step↔vertex matching (`Match`) that fills in `snapshot.Step.Observation`/`ObservedCached`/`DurationMS`; the Tier 0 engine gate (`CheckEngine`, `ProgressLooksLikeBuildKit`); and `Build`, the actual invocation (`Process`/`ProcessHandle`, live stdout/stderr streaming, exact exit-code propagation). `record.NewRun` replaced the nanosecond counter with a monotonic ULID. `cli.buildCmd` wires all of it together with `record.New`.

### `invoke.Build` is a transparent wrapper, and that constrains its shape

Three things follow directly from "dcd invokes the build, so it must not get in the way":

- **Exit code and streams are never buffered or normalized.** `Process.Start` writes stdout/stderr to the caller's own writers as the child produces them, and `Build` returns buildx's real exit code as `Result.ExitCode`, plus a `*BuildError` carrying it when nonzero — never rewritten to a generic failure.
- **A failed build still returns a `*Result`.** `dcd build` writes a snapshot for whatever ran even when buildx exits nonzero, because "step 9 failed after steps 1-8 rebuilt unnecessarily" is exactly the situation someone wants explained. Only a genuine invocation failure (the binary won't start) returns `(nil, err)` with nothing to record.
- **`--progress` and `--metadata-file` are never silently overridden.** `BuildOptions.ProgressMode`/`MetadataFile` default to dcd's own choices (`rawjson`, a self-owned temp file it deletes afterward) only when empty; `cli.buildCmd` uses `invoke.ExtractFlag` to pull either flag out of the user's `--` passthrough first; a metadata path the user supplied is read as-is and never deleted, since it is not dcd's file. A `--progress` value other than `rawjson` — most commonly `plain`, honored exactly rather than rejected — cannot yield reliable per-step timing, so `Result.Degraded`/`DegradedReason` say so instead of a caller inventing a confident `wasted_ms` from line-arrival times.

**The stderr tee must always drain to EOF, not just on the happy path.** `Build` pipes stderr through `io.MultiWriter` to both the caller's writer and `ParseProgress`; if the parser returns early (an oversized single line trips its scanner's `ErrTooLong` before reaching the stream's actual end, say), nothing else was reading the pipe, and the still-writing child process blocks on it forever — the whole invocation hangs with no error, which is worse than any wrong diagnosis. `Build`'s goroutine unconditionally runs `io.Copy(io.Discard, pr)` after the parse attempt regardless of outcome, so this can't happen. Caught by an actual timeout during development, not by inspection — worth remembering as a general shape: any early return from the reader side of a live-process pipe needs an unconditional drain after it, or the process on the other end can hang. It is also invisible reviewing either half alone: the parser returning early is correct in isolation, the pipe needing a drain is correct in isolation, and the bug lives only in the seam between two correct components.

M4 is complete: the five Tier 4 static rules, self-registered in `internal/rules`, plus the shared ecosystem detector (`Detect`) and workspace detector (`buildctx` writes `ContextSummary.Workspace`/`WorkspaceHint`). Not yet wired into `cmd/dcd` — that lands with M6's renderer, since there is no report package yet to print a `[]model.Finding` to a terminal.

M5 is in progress. Landed so far: build-outcome fields on the snapshot (`ExitCode`/`Degraded`/`DegradedReason`) with baseline selection and `Prune` honouring them, and `internal/diff`'s `findRoots` — the multi-root Tier 2 walk. Still to come in M5: Tier 0's cache-possible checks, Tier 1 base-move detection, Tier 3 unexplained-miss, and assembling a `rootSet` into `[]model.Finding` and a `model.Report`.

When that assembly lands, two decisions are already made and should not be relitigated: `model.Verdict.RootCause` **stays singular** (`*string`) — it is a pointer into `findings[]`, not the answer, and multi-root detail is already fully carried by `findings[]` plus per-step `model.Step.Cause`, so widening it to an array would break the shipped `--json` schema for information already in the payload. Multiplicity goes in the free-text `Summary` ("Cache broke in 2 independent places: ..."). The representative is chosen by a documented tie-break so goldens stay stable: lowest `Tier`, then highest `Impact.WastedMS`, then earliest (stage index, step index), then lexicographic finding ID.

Also deferred deliberately: **coalescing findings by evidence identity**. Two unrelated stages both running `COPY . .` when one source file changed are two correct independent roots but *one* fix, and that reads as two problems. The fix belongs at the evidence layer (same changed build arg, overlapping changed paths → one finding with multiple locations and a union `impact.steps`), applied *after* root-finding — not in the DAG walk, which cannot see it.

### `rules.Run` forces `Confidence: Advisory` and `Fix.Safe: false` on every finding, overriding whatever a rule set

The whole `rules` package is Tier 4, and the spec requires Tier 4 to never fail CI. That must not depend on every rule author remembering to set `Confidence` correctly forever — the same reasoning that put build-arg redaction in `record.New` rather than trusting every caller. `dockerignore_gap`'s fix still sets `Safe: true` on itself, documenting the spec's one designated auto-appliable case (append-lines to `.dockerignore` cannot break a build) even though `Run` currently overrides it to `false` regardless — so that intent survives if the blanket override is ever narrowed to something more targeted than "everything, unconditionally."

### `rules.ShouldShow` is the gate, but `FullyCached` is a proxy for a verdict that doesn't exist yet

A build that hit its baseline in full and printed three style suggestions is a lecture nobody asked for. `ShouldShow(ShowInput{HasBaseline, FullyCached, Forced})` always shows on `no_baseline` (nothing else to say on a first run) and always when forced, otherwise only when there was waste to explain. `FullyCached` today can only mean "every observed step reported cached" — the real Tier 0-3 verdict (`model.VerdictFullyCached` vs `unexplained_miss` vs `cache_unavailable`) doesn't exist until M5's diff engine ships. Swap the source the moment it does; don't keep both checks alive.

### Two false positives a table test caught before they shipped, not after

- **`matchesInstall` used to be a plain substring check**, and `"cargo build"` contains `"go build"` as a literal substring (`car` + `go build`). A Rust project's `cargo build` was silently detected as a Go project too. Fixed with `\b`-anchored word-boundary regexes, one compiled per install-command phrase across every ecosystem, shared by `Detect` and `rule_manifest.go`'s `findInstall` so there is exactly one place this match happens.
- **`copyIsBroad`'s first version flagged any directory-shaped COPY source** (`COPY src ./src`) as if it were `COPY . .`. It isn't: a copy that touches no manifest at all doesn't glue the manifest to source and is unrelated to this rule's concern. The corrected definition is narrower — a whole-context copy, or one instruction that names a manifest alongside something that isn't one (`COPY package.json src ./`) — which is what actually reproduces `COPY . .`'s caching problem.
- Also: `pip install -e .` was flagging `.` itself as an unpinned package. `pipFinding` now excludes local-path installs (`.`, `..`, `./…`, `../…`, `/…`) from the bare-package list, alongside the pre-existing `-r`/`--requirement` exclusion.

### `matchesInstall`/`findInstall` read `ins.Text`, not `ins.Norm`, deliberately

`Norm` is JSON-quoted for hashing — `RUN "apt-get update && apt-get install curl"` — and reliably stripping that wrapping back off (telling the literal leading `RUN "` apart from a real shell token) is exactly the fragile text surgery these heuristics exist to avoid. `Text` is the instruction as written, with no such wrapping. The cost is that an ARG-substituted package name is invisible to these rules — an accepted false negative, never a false accusation, which is the standing rule for every heuristic in this package.

### Workspace detection is content-inspection, and it runs once, in `buildctx`, not in a rule

`ContextSummary.Workspace` exists because a bare "package.json is present" says nothing — almost every Node project has one — and `manifest_copied_with_source` cannot read file content itself (rules do zero I/O). `buildctx.detectWorkspace` reads exactly four root-level candidates after the walk: `pnpm-workspace.yaml` and `turbo.json` by presence alone (neither file has a reason to exist outside a workspace setup), `package.json`'s top-level `"workspaces"` key (non-empty array or object — `{}`/`[]`/absent all read as no signal), and `Cargo.toml` for a literal `[workspace]` line (a text heuristic, not a TOML parse — deliberately, to avoid a dependency for one boolean). A *nested* `packages/app/package.json` with its own `"workspaces"` key must not count — only root-level (depth 1) candidates are read. Detection stops at the first signal found, and respects `.dockerignore`: an excluded manifest is never opened, matching what BuildKit itself would never see.

### Resolved digests come from `--metadata-file`, not from progress output or vertex names

`docker buildx build --metadata-file out.json` writes `buildx.build.provenance.materials[]` as `{"uri": "pkg:docker/alpine@3.20?platform=...", "digest": {"sha256": "..."}}` — structured and queryable. The digest is also visible inside a rawjson vertex name (`[builder 1/4] FROM alpine:3.20@sha256:...`), but that path is not just fragile, it is sometimes **absent**: when two stages resolve to the same base image, BuildKit emits exactly one FROM vertex and reuses its digest as an input to the second stage's dependent step, so the second stage's own FROM vertex never appears under its own name at all. `internal/invoke/testdata/multistage.rawjson` is real captured output showing this — grep it for `"runtime 1/3"` and there is nothing there. The metadata file has no such gap.

### `snapshot.Observation` is not a `Skipped` bool, on purpose

A step with no matching vertex can mean three different things, and collapsing them loses a real bug forever: `ObservedNotRun` (the whole stage produced zero vertices — `--target` did not reach it, harmless), `ObservedDeduplicated` (the stage clearly ran, but this step's vertex was merged into an identical one elsewhere — the shared-base FROM case above; `ObservedCached`/`DurationMS` are borrowed from the vertex that stands in for it), and `ObservedMissing` (the stage ran, this is not the shared-base case, and dcd's static step model has genuinely diverged from BuildKit's DAG — a Tier 3 condition to dump as evidence, never to hide). `internal/invoke/match.go` classifies in that order; `TestMatchClassifiesTheRealSharedBaseDedup` runs it against the real fixture above.

### Tier 0's first check is not in the spec's original list: is this even BuildKit

`internal/invoke/engine.go`'s `CheckEngine` gates everything else. dcd's whole model — content-addressed chain hashing, `Mount.AffectsKey`, `cache_from`/`cache_to` with `mode=` — describes BuildKit specifically; Buildah's cache (what a bare `podman build` uses) works differently and has no analogue for any of it. Podman *hosting* BuildKit through `docker buildx build --driver docker-container` is fully supported and was verified byte-identical to real dockerd in M1 — the risk is not the daemon underneath, it is something intercepting the invocation before it reaches real buildx (a compatibility shim translating `buildx build` into a native Buildah build). `CheckEngine` checks `docker buildx version` identifies itself and `docker buildx inspect`'s `Driver:` is in the known BuildKit-driver set (`docker`, `docker-container`, `kubernetes`, `remote`); `ProgressLooksLikeBuildKit` is a second, structural check for after a build actually runs, since BuildKit's rawjson wire format is not something a shim would bother replicating. Any ambiguity refuses rather than downgrades confidence — a wrong diagnosis that looks authoritative is worse than no diagnosis. `ContainerignoreHint` is a message enrichment only, never a standalone signal: Podman honors `.containerignore` even under genuine BuildKit.

Non-goals: reproducing BuildKit's cache keys, auto-applying any fix with `safe: false` (instruction reordering can never be auto-applied), rewriting Dockerfiles, a daemon or telemetry, the legacy non-BuildKit builder, **and Buildah/`podman build` as a builder** — not for effort reasons but because dcd's correctness model (content-based chain hashing, `mode=`, BuildKit mount semantics) does not describe Buildah's cache at all; supporting it would be a second diagnosis engine, not a flag.
