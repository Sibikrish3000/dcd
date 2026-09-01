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

### Renderers format; they do not diagnose. Every number in every output comes from `model.Report`

The terminal, `--json` and GitHub Actions outputs must all be pure functions of one `model.Report`. A renderer may group, sort, colour, truncate and phrase. It may **not** sum a duration, decide what is collateral, pick a representative root, count what fraction of a fileset is build output, or classify anything — those are diagnosis, and a renderer that does them is a second diagnosis engine that will disagree with the first. The `--json` consumer is the one who notices, because their number is the one nobody eyeballed.

The practical consequence, and the reason this is settled *before* the renderers: anything the spec's layouts print has to exist as a field. That is why `diff` computes the step-count and collateral-count phrasing into `Verdict.Summary`, and why `model.Evidence` carries `Changed`, `Total` and `BuildOutputChanged` plus per-entry `Count`/`BuildOutput` rollups rather than leaving the renderer to work them out from a path list.

Guarded two ways. Mechanically, `go list -deps ./internal/report | grep dcd` prints only `report`, `model` and `snapshot` — with no access to `dockerfile`, `rules`, `buildctx` or `invoke`, a renderer has nothing to diagnose *with*. Behaviourally, `TestRenderersTrustTheReportRatherThanRecomputing` renders a deliberately self-inconsistent Report (a `WastedMS` that does not match the steps, a `Cause` that contradicts position) and asserts every renderer prints the stated value. A renderer that recomputed would print the consistent answer and fail.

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

Tier 0 (was caching possible at all: `--no-cache`, an incomparable baseline, platform mismatch, missing `--cache-from` in CI, `mode=min`, remote-cache eviction) gates everything. Then Tier 1 base image moved, Tier 2 chain divergence, Tier 3 chain identical but observed miss, Tier 4 static rules. **The ordering is the product** — checking Dockerfile instructions before checking `mode=min` confidently misdiagnoses the most common CI case.

**The order is data, not control flow.** `internal/diff`'s `tiers` is a `[]tierDef` walked by index, and that is deliberate rather than stylistic: a flat function that happens to be in the right order today is one well-meaning refactor away from being in the wrong order, and the failure is silent — nobody gets an error, they get a misdiagnosis that reads like an answer. `TestTierOrderIsTheProduct` asserts the registration order explicitly, so a reordering breaks a test instead of breaking users. `TestCacheConfigBeatsAChangedInstruction` is the behavioural half: a build with *both* `mode=min` and an edited `RUN` must report the export, not the instruction.

The same rule applies *inside* Tier 0, where the checks are also ordered and also load-bearing — `TestModeMinIsDiagnosedBeforeEviction` pins the one that matters most. An export that never wrote intermediate layers has nothing to have been evicted, so diagnosing eviction ahead of `mode=min` blames someone else's retention policy for a one-flag bug. (That gap was found by a mutation surviving, not by inspection.)

**"Stop at first hit" comes in two forms, and `tierResult` carries both.** `Claimed` is the stage-scoped form: Tier 1 claims the stages whose base digest moved plus their transitive downstream, Tier 2 runs on the remainder, Tier 3 on what neither claimed. A base move in one trivial stage must not hide a real root in an unrelated one. `Halt` is the global form and **only Tier 0 uses it**: when caching was impossible, every stage missed for the same reason and per-stage attribution would dress one environment problem up as N code problems.

Never invent a Dockerfile reason for a miss the model cannot explain: emit `unexplained_miss` and dump evidence. Every finding carries structured evidence (file, field, before/after) and a `confidence` of `certain | likely | advisory`; `advisory` must never fail CI.

### Tier 0 reads `snapshot.Env` and nothing else, which is why `cli` has to populate it

`evalTier0` is a pure function of the recorded environment: `NoCache`, `Platform`, `CacheFrom`, `CacheTo`, `CI`. That boundary is what makes it table-testable from literals, and it means a snapshot with those fields empty simply *cannot* be diagnosed for the most common CI cause there is. `cli.recordFromResult` fills them from `recordEnv`; every zero value is the benign "unknown" case, which is also what a record written before they existed decodes to (`CI: ""` reads as not-CI, so the `--cache-from` rule stays silent rather than firing on every old record).

Two details in that wiring:

- **Cache flags are peeked at, not extracted.** `invoke.PeekFlagValues` collects `--cache-from`/`--cache-to` from the `--` passthrough *without removing them*, because they are repeatable (so `ExtractFlag` would silently drop all but the first) and because buildx must still receive them verbatim. Without this, `-- --cache-from type=gha` would produce "no `--cache-from` in CI" against a build that had one.
- **The `--cache-from`-missing rule is CI-gated.** A developer's machine has a warm local BuildKit cache and needs no `--cache-from`; telling them otherwise is a confident false accusation. `detectCI` is the gate.

**Tier 0 fires only when something actually missed** — except for the two checks that invalidate the *comparison* rather than explain a miss (platform mismatch and the provenance gap), which halt regardless. `mode=min` on a build that hit its cache in full is not that build's problem: locally, BuildKit's own cache serves intermediate steps whatever the export writes, so a misconfiguration finding there is a lecture about a thing that did not happen.

**The provenance gap has to halt, and has to halt before the miss gate.** A `dcd record` baseline (no resolved digests) against a `dcd build` current makes every chain differ for reasons unrelated to the Dockerfile. Without the halt, Tier 2 claims every stage as collateral-of-nothing, emits no roots, and the verdict falls through to `fully_cached` **on a build that rebuilt from scratch** — the most confidently wrong output dcd could produce. `TestProvenanceGapDoesNotBecomeAFullyCachedVerdict` guards it.

`exportsIntermediateLayers` and `cacheWritesAreRestorable` live in `internal/diff`, not `internal/invoke`, and moved there in M5. `invoke` parses the flags dcd passes; `diff` decides what those values mean. `diff` may not import `invoke`, and keeping a copy of the predicate on both sides of that line is how two sources for one fact start to drift.

### A `FROM` vertex reporting `cached=false` is the normal steady state, and must never count as waste

`missedCacheableWork` in `roots.go` is the **single** definition of waste — `Build.WastedMS`, every tier's `Impact`, Tier 0's "did anything miss" gate and Tier 3's entire premise all read it — and it excludes every `FROM`.

BuildKit's FROM vertex is image resolution and pull, not a restorable layer step, and it genuinely reports `cached=false` on ordinary rebuilds. Both real captured fixtures show this directly: `single-cached.rawjson` has `cached=true` on the RUN and `false` on the FROM; `multistage.rawjson` has `cached=true` on its FROM. Either is normal.

Counting it produced three simultaneous permanent false positives, all found by running the real binary and none visible by reading the code: Tier 0's gate opened on *every* build so a `mode=min --cache-to` was reported on builds whose real steps all hit; `Build.WastedMS` was never zero so `--fail-on-waste` would fire forever; and Tier 3 emitted `unexplained_miss` for the FROM on every unchanged rebuild. Same shape as hashing mtime into a fileset — a signal that is always on carries no information and spends the credibility of the ones that mean something.

The accepted cost: Tier 1 under-reports a base move by the re-pull it caused. **Do not "fix" that by counting FROM time for Tier 1 only.** `--fail-on-waste` depends on a root's step set being a subset of the build's missed steps; a root could then charge more than the build reports wasting, and the gate would pass while the report showed a bigger number. One rule everywhere beats a few seconds of precision on one tier. `TestAFromVertexReportingUncachedIsNotWaste` and the comment on `TestSharedBaseMoveClaimsEveryStageOnThatRef`'s 28000 both pin this.

A FROM's *observed* status is still reported honestly in the step table — it just carries no `cause`, because dcd is not claiming anyone wasted that time. The one exception is a FROM that Tier 1 marked as a root, where a moved digest is positive evidence for exactly that attribution.

### Path resolution: everything joins onto the context root, and `cwd ≠ context` is a tested dimension

`-f` used to be forwarded relative. The docker CLI resolves it against its own working directory while `record` and `buildctx` join the Dockerfile onto the context root, so the two disagreed for every invocation whose cwd is not the context — which `dcd build /path/to/repo` from anywhere else always is. `invoke.dockerfileArg` now joins it (leaving absolute paths, `-`, and remote contexts alone).

**The error was not the dangerous part.** If an unrelated `Dockerfile` happens to sit in the working directory, buildx builds *that* one while dcd snapshots and diagnoses the other — a confident report about a file the build never read, with nothing anywhere saying so. That is the single failure mode dcd exists to prevent, arrived at from the inside.

Every unit test had passed, and the reason is structural rather than an oversight: they all built the context and ran from the same place, so *what a path is resolved against* was an entirely untested dimension, not an under-tested one. The fix is a test that varies it. `internal/cli/paths_test.go` runs with cwd, context and store root all distinct and the cwd booby-trapped with decoys — a 4-instruction `Dockerfile`, a `.dockerignore` excluding a file the context keeps, a `package.json` with a `workspaces` key, a `turbo.json`. `buildctx`'s `TestTheWalkReadsOnlyTheContextRootNotTheWorkingDirectory` does the same one layer down, where workspace detection lives (it is not persisted, so `cli` cannot reach it). Six mutations cover the class: N/N2 (`-f`), O/O2 (ignore file), P (workspace markers), Q (context not absolutized), R (the snapshot's own Dockerfile read).

The audit of every path both dcd and buildx touch, so the next addition can be checked against it:

| file | dcd resolves against | buildx resolves against |
|---|---|---|
| context argument | `filepath.Abs` in `cli.series`, before `buildctx.Walk` **and** `invoke.Build` | the absolute value dcd passes |
| Dockerfile | `Join(context, dockerfile)` | same, via `invoke.dockerfileArg` |
| `.dockerignore`, `<dockerfile>.dockerignore` | `Join(context, …)` in `buildctx.loadIgnore` | the context root |
| `.containerignore` | `Join(context, …)` in `ContainerignoreHint` | (Podman) the context root |
| workspace markers | `Join(context, …)` in `detectWorkspace` | n/a, dcd-only |
| `--metadata-file` (dcd's) | an absolute temp path it owns | same |
| `--metadata-file` (user's) | the shared cwd | the shared cwd |
| relative paths inside `--` passthrough | **never resolved** — recorded verbatim | the shared cwd |

Two invariants in that table are implicit and easy to break:

- **`invoke` must not set `cmd.Dir`.** A user-supplied relative `--metadata-file` works only because buildx writes it and dcd reads it against the *same* working directory. Setting `cmd.Dir` to the context — a reasonable-looking change — would make buildx write into the context while dcd reads from the cwd, finding nothing: every base digest goes missing, Tier 1 goes quiet and Tier 0's provenance gap fires, with no error anywhere. `TestARelativeMetadataFileRoundTrips` pins it.
- **dcd must not start resolving passthrough paths.** `--cache-to type=local,dest=./cache` has exactly one correct interpretation (buildx's cwd) precisely because dcd records the string and never touches it. `TestPassthroughPathsAreNotRewritten` pins that too.

The context argument being absolutized in `cli.series` before *both* consumers is why `-f` was the only live bug of this class — everything else was already joined onto an absolute root.

### Tier 1 attributes a moved base to the *ref*, never to the stage whose vertex happened to be emitted

When two stages share a base image, BuildKit emits exactly one FROM vertex and reuses it as an input to the second stage's dependent step — the second stage's own FROM never appears under its own name (`internal/invoke/testdata/multistage.rawjson`; grep for `"runtime 1/3"` and there is nothing there). So attribution cannot follow observation. `evalTier1` groups `Bases` by `Ref`, emits **one finding per distinct ref naming every stage on it**, and claims all of them plus their transitive downstream.

Get this wrong and a `node:20` bump reports as busting `builder` while `runtime` shows up as unexplained collateral — and Tier 3 then fires spuriously on a stage Tier 1 had already fully explained. `TestSharedBaseMoveClaimsEveryStageOnThatRef` pins it. Same grouping as `mutable_base_tag`, for a related reason.

Three bases a digest comparison must skip, all in `comparableImageBase`: a stage rooted at another stage (`Base.Ref` is a stage name, not an image), a ref already pinned by digest (it cannot move), and a side with no resolved digest at all (that is the provenance gap, reported once for the whole record rather than once per image).

`Bases` is paired with `Stages` **by position**, not by `Base.Stage` — that field holds `Stage.Name`, which is empty for every unnamed stage and would collapse all of them into one entry. `basesByStage` verifies the pairing rather than assuming it, and disagreement becomes an anomaly.

### Tier 3, and the two backstops that keep `fully_cached` honest

Tier 3 runs only on unclaimed stages and only when per-step observation exists — "identical, yet not cached" is a claim about two things, and a degraded record has only one of them. It splits its steps into two populations that must never share a finding: `unexplained_miss` (chain identical, missed anyway — a disagreement about a cache key) and `step_model_divergence` (`ObservedMissing`: a disagreement about the shape of the graph, and dcd's only signal that its own step accounting has drifted from BuildKit's DAG). Folding the second into the first would bury it forever.

`unexplained_divergence` (emitted by Tier 2) is the other backstop: a stage whose `ChainFinal` moved with no local cause *and* no upstream producer to attribute it to. Every known cause of that is caught earlier, so reaching it means dcd's model has a hole — and without the finding the stage is claimed as collateral, contributes no root, and the verdict again falls through to `fully_cached` on a build that rebuilt.

### The verdict is derived from what the tiers concluded, never from a second look at the snapshots

`pass.verdict()` reads `haltedAt`/`haltCode` and the finding list. It does not re-inspect the snapshots to decide whether the cache hit — that would be two sources for one fact.

- `Verdict.Roots` counts independent root causes; a Tier 0 halt is one root (the environment), Tier 3 is zero (dcd found no root, which is the point).
- **A degraded run must not claim a confirmed cache hit.** Chains are complete (computed statically) but nothing was observed, so `Confidence` drops to `Likely` *and* the summary says so out loud — a reader sees the sentence long before they see the field. The `VerdictCode` set is closed and has no word for "probably", so `Confidence` plus prose is the honest encoding rather than a new code. `WastedMS` stays 0: a record with no timings must not manufacture one.
- `rules.ShouldShow` now takes the real verdict.

### `rules.ShouldShow` takes the verdict; the `FullyCached` proxy is deleted, not kept as a fallback

`ShowInput` used to carry `HasBaseline` and `FullyCached`, two proxies standing in for a verdict that did not exist. Both are gone: `VerdictNoBaseline` says what `HasBaseline` said, and the diff engine's verdict says what `FullyCached` approximated — with real evidence, and able to tell "the cache hit" apart from "nothing was observed" and "the cache was misconfigured". Keeping either alongside the verdict would be two sources for one fact.

The function collapsed to `Forced || Verdict != VerdictFullyCached`. That is the point of the replacement, not evidence the gate was unnecessary: a fully cached build printing three style suggestions is still a lecture nobody asked for, and it is still what blows the annotation budget in CI.

`rules` is the only place built for extension — rules self-register via `init()` and `All()` sorts by name so goldens do not depend on map order. Elsewhere prefer a plain switch.

## Testing discipline

**The M1 gate is oracle-produced, not hand-written.** Expectations in `internal/buildctx/testdata/golden/` come from BuildKit itself: the oracle builds `FROM scratch` + the COPY under test with `--output type=local`, and that export is projected into a golden. The no-daemon test asserts the walker reproduces it; the tagged oracle test fails if BuildKit's semantics move. Never hand-edit a golden — regenerate with `-update` and read the diff.

Fixtures live in `testdata/fixtures/<name>/` as `files/` plus a `fixture.json` manifest declaring the three things git cannot store: empty directories, symlinks, and exact modes. They are materialized into a temp dir per test, so they are identical on a fresh clone under any umask.

Everything else is fixture-driven with no Docker: the diff engine gets table-driven tests over hand-written snapshot pairs, and renderers get golden files. When a new gate passes on the first run, mutate the implementation to confirm the test actually fails before trusting it.

### A surviving mutation has three explanations, and "coverage gap" is only one of them

Mutation testing needs its own validation step, because a mutation result is evidence about the tests *only if the mutant is a real, compiling behavioural change*. Three failure modes have now bitten in this project, each producing a confident wrong reading:

- **The mutant is a no-op.** Mutation J survived twice. Both times the finding was that it was not a mutation: a `return` placed inside the inner loop escaped both loops, turning an intended per-stage rule into a global one that computes the same answer as the original on every fixture. A no-op reads as "well covered" or "coverage gap" depending on which way it happens to fall, and both readings are wrong — the honest conclusion is "this told me nothing".
- **The mutant does not compile.** Mutation G reported CAUGHT for three consecutive runs while never building at all (deleting a block left a variable declared and unused). A harness that greps output for `FAIL` cannot tell a build failure from a caught mutation, so the property it was supposed to verify — that Tier 3 skips stages an earlier tier claimed — was unverified the whole time while the scoreboard said otherwise. **This is the same error the harness exists to catch, wearing a different costume.**
- **The canary is mis-named.** The mutation is real and something fails, but not the test the mutation was written to exercise — which means the intended property still is not pinned.

So the harness gates in this order: build and vet first (`BUILDFAIL` is not evidence), then the declared canary (`CAUGHT`), then the whole package (`MISTARGETED`), and only then `AMBIGUOUS` — which explicitly refuses to conclude either way and demands proof that the mutant differs from the original on *some* input before anyone files a coverage gap. The generalisation worth keeping: **before drawing any conclusion from a mutation's outcome, verify the mutation.** An unfalsifiable experiment that returns a clean-looking result is worse than no experiment.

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

`internal/invoke` has: rawjson parsing (`ParseProgress`) folding deltas into `Vertex` by digest; `--metadata-file` parsing (`ReadMetadata`/`Images`/`MatchImage`) for resolved base digests, which is Tier 1's only input; cache-flag parsing (`ParseCacheRefs`, plus `PeekFlagValues` for the repeatable flags dcd records but must forward untouched) feeding Tier 0's most-triggered rule, whose predicate lives in `diff`; step↔vertex matching (`Match`) that fills in `snapshot.Step.Observation`/`ObservedCached`/`DurationMS`; the Tier 0 engine gate (`CheckEngine`, `ProgressLooksLikeBuildKit`); and `Build`, the actual invocation (`Process`/`ProcessHandle`, live stdout/stderr streaming, exact exit-code propagation). `record.NewRun` replaced the nanosecond counter with a monotonic ULID. `cli.buildCmd` wires all of it together with `record.New`.

### `invoke.Build` is a transparent wrapper, and that constrains its shape

Three things follow directly from "dcd invokes the build, so it must not get in the way":

- **Exit code and streams are never buffered or normalized.** `Process.Start` writes stdout/stderr to the caller's own writers as the child produces them, and `Build` returns buildx's real exit code as `Result.ExitCode`, plus a `*BuildError` carrying it when nonzero — never rewritten to a generic failure.
- **A failed build still returns a `*Result`.** `dcd build` writes a snapshot for whatever ran even when buildx exits nonzero, because "step 9 failed after steps 1-8 rebuilt unnecessarily" is exactly the situation someone wants explained. Only a genuine invocation failure (the binary won't start) returns `(nil, err)` with nothing to record.
- **`--progress` and `--metadata-file` are never silently overridden.** `BuildOptions.ProgressMode`/`MetadataFile` default to dcd's own choices (`rawjson`, a self-owned temp file it deletes afterward) only when empty; `cli.buildCmd` uses `invoke.ExtractFlag` to pull either flag out of the user's `--` passthrough first; a metadata path the user supplied is read as-is and never deleted, since it is not dcd's file. A `--progress` value other than `rawjson` — most commonly `plain`, honored exactly rather than rejected — cannot yield reliable per-step timing, so `Result.Degraded`/`DegradedReason` say so instead of a caller inventing a confident `wasted_ms` from line-arrival times.

**The stderr tee must always drain to EOF, not just on the happy path.** `Build` pipes stderr through `io.MultiWriter` to both the caller's writer and `ParseProgress`; if the parser returns early (an oversized single line trips its scanner's `ErrTooLong` before reaching the stream's actual end, say), nothing else was reading the pipe, and the still-writing child process blocks on it forever — the whole invocation hangs with no error, which is worse than any wrong diagnosis. `Build`'s goroutine unconditionally runs `io.Copy(io.Discard, pr)` after the parse attempt regardless of outcome, so this can't happen. Caught by an actual timeout during development, not by inspection — worth remembering as a general shape: any early return from the reader side of a live-process pipe needs an unconditional drain after it, or the process on the other end can hang. It is also invisible reviewing either half alone: the parser returning early is correct in isolation, the pipe needing a drain is correct in isolation, and the bug lives only in the seam between two correct components.

M4 is complete: the five Tier 4 static rules, self-registered in `internal/rules`, plus the shared ecosystem detector (`Detect`) and workspace detector (`buildctx` writes `ContextSummary.Workspace`/`WorkspaceHint`).

**M5 is complete.** `diff.Diagnose(Input) model.Report` is the whole engine: the `tiers` registry walked in index order, Tier 0's cache-possible gate, Tier 1's ref-grouped base-move detection, Tier 2's `findRoots` turned into findings with evidence, Tier 3's two unexplained populations, the verdict resolution, the step table, and the Tier 4 gate reading the real verdict. `cli` now populates the `snapshot.Env` fields Tier 0 depends on (cache refs from both dcd's own flags and the `--` passthrough, buildx version, driver, CI).

**M7 is complete: `--fail-on-waste` on `dcd build`.** A duration flag (`30s`, `2m`) parsed before anything else runs; after the report renders, `checkWasteGate` compares `Build.WastedMS` against it and exits nonzero only when exceeded, skipping (with an explained stderr line, exit 0) whenever `Verdict.Code` is `no_baseline` or `cache_unavailable` — the M7 safeguard so a new branch's first push, or a cache genuinely unavailable to CI, never fails the gate for a reason unrelated to the Dockerfile. A gate failure and a real `buildx` failure are distinguishable to a caller via `IsBuildExit`/`ExitCode` (see below) precisely because they are different error types, not the same one reused.

**M6 is complete, including wiring.** `internal/report` renders terminal, `--json`, and GitHub Actions annotations/summary from one `model.Report`, none of them computing anything the diff engine didn't already. `dcd build` now calls `diff.Diagnose` and prints the report after recording: `--json` switches to machine output, `-v`/`--verbose` always shows the step table, `--show-advice` forces Tier 4 regardless of verdict. The baseline is read via `store.Latest` **before** the current build is written — reading it after would hand `Diagnose` the build it is trying to diagnose as its own baseline. Color is gated on the output genuinely being an unredirected terminal (`wantColor`), never guessed from other signals.

### A real-world validation pass found five bugs mutation testing could not, and they all trace to one mistake

M6's own test suite was green, mutation-verified, and exercised against real BuildKit fixtures — and still shipped with defects that surfaced on the *first* real, unmodified Dockerfile pulled from a public repository (`docker/awesome-compose`). The reason is structural, not a testing gap: every fixture up to that point was written by hand or captured from a Dockerfile deliberately shaped to exercise one known case. Nobody had pointed dcd at a Dockerfile someone else wrote for a real reason, with instructions in combinations nobody anticipated. That is the argument for the exercise itself, independent of what it found: mutation testing proves the code does what the tests say it should; only running it proves the tests said the right thing.

The single root cause, found across four of the five bugs: `invoke.Match` inferred BuildKit's own vertex numbering from *which instructions dcd recognized by name*, rather than deriving it. Each individual case was patched as found —

- **Metadata-only instructions occupy no position at all.** `ENV`, `ARG`, `CMD`, `LABEL`, and nine others are folded straight into the image config; BuildKit never reserves them a slot in a stage's own count, confirmed against `testdata/interleaved-env.rawjson` (`ENV` between `FROM` and the first `RUN` shifts every later position by one). Matching on dcd's raw step index silently attributed one step's real cached/duration data to a different line.
- **Vertex fusion is not FROM-specific.** Any two steps sharing a chain value get folded into one vertex by BuildKit — a repeated `WORKDIR /app` across stages sharing a base folds exactly like a repeated `FROM` (`testdata/shared-workdir.rawjson`), which the original FROM-only special case had no way to know.
- **An unnamed non-first stage gets a synthesized `stage-<index>` vertex prefix**, not the empty string dcd's own `Stage.Name` uses for it — confirmed in `testdata/unnamed-final-stage.rawjson`, where the *entire* final stage (commonly the actual build target) read as `ObservedNotRun` because every lookup used the wrong key.
- **A stage-rooted `FROM builder AS runtime` occupies no position either** — its content is already materialized from the producing stage, so BuildKit reserves it no slot, exactly like a metadata-only instruction but for a structurally different reason (`testdata/stage-rooted-from.rawjson`).

After the third of these, the pattern was named directly rather than patched a fourth time: **`invoke.Match` now derives BuildKit's per-stage position count instead of predicting it from an instruction-name list, and verifies its own prediction against ground truth before trusting a single lookup.** Two exclusions from `realPos` remain — metadata-only instructions (a closed, stable fact of the Dockerfile grammar, not implementation trivia) and stage-rooted FROM (read directly off `Edges`, which `record.Stages` already computes — no new field, no name matching). What changed is the failure mode for a *third*, not-yet-known exclusion: `verifyPositions` compares dcd's predicted per-stage step count against `Vertex.Total`, which BuildKit reports on every real vertex. A disagreement means some instruction is being excluded by BuildKit for a reason dcd's two rules don't cover — and rather than trust a lookup built on a wrong count, `Match` distrusts position-based matching for that whole stage and falls back to chain-dedup, then an honest `ObservedMissing`. A future fifth case becomes a spurious-but-safe `step_model_divergence`, never a silent misattribution — the same property the FROM-waste fix protects, applied to the matching layer itself. `ObservedInherited` is the new state for a stage-rooted FROM, distinct from `ObservedMetadataOnly` because the *reason* differs (executed elsewhere vs. never executed at all) even though the observable shape is the same.

The fifth bug was independent, in `record.Stages`: `COPY --from=<external-image>` — BuildKit's own documented fallback, used to pull files from an unrelated image rather than a prior stage — hard-failed the *entire* record with "step N reads stage %q before it is built", because `stageInput` reported any non-empty `--from=` value as a stage dependency regardless of whether one existed. `dcd build` produced no snapshot at all for an ordinary, sanctioned Dockerfile pattern (`docker/awesome-compose`'s `nginx-golang-postgres`, which does exactly this to pull Docker CLI tooling from `gloursdocker/docker`). Fixed by checking a `--from=` value against `stageIdentities(f)` — every real stage name and index in the file — before treating it as an edge; anything else is the same "neither stage nor context" case an ordinary instruction with no dependency already falls into. A genuine forward reference to a real stage (which BuildKit itself forbids) still errors, pinned by `TestAForwardStageReferenceStillErrors` alongside the fix's own `TestCopyFromAnExternalImageIsNotAStageDependency`.

Two smaller, real findings came from the same repositories: `mutable_base_tag` fired on a stage-rooted `FROM builder` and on the literal `scratch` pseudo-image, neither of which can ever be "republished upstream" — fixed by excluding both from consideration the same way `diff`'s `comparableImageBase` already does, via a `stageIdentitySet` derived from `Input.Dockerfile`. And the rule's "no resolved digest" hint assumed the only cause was `dcd record`; it is also the ordinary result of `--target` excluding a stage from the build, and confidently telling someone who just ran `dcd build --target` to "run dcd build" is wrong on its face — the hint now names both causes rather than guessing one.

### Tier 2 must gate on observation, or a correct static model can still produce a self-contradicting report

The sixth and most serious finding: Tier 2's local-cause classification compares only recorded `Norm`/`Fileset.SetHash` against the baseline — it never once consulted the *current build's own observation*. So a step whose tracked inputs genuinely changed, per the static comparison, but which BuildKit served from cache anyway (a shared `--cache-from`, a branch switched back and forth, a chain input dcd weighs more strictly than BuildKit's actual key — all ordinary, not bugs) still produced `verdict.code: cache_invalidated`, `"Cache broke at step N"`, Severity Error, a named root — on a build whose own `Build.WastedMS` was honestly `0` and whose own step table said that exact step was `CACHED`. Every rule this project holds about evidence and confidence exists to prevent exactly this: two numbers in the same report contradicting each other, and the wrong one leading.

The fix is a narrow gate, `cachedDespiteStaticDivergence`, applied only to `causeNorm` and `causeFileset` (not `causeShape`, a structural break that stops the walk before this question is reached): when the step's own `Observation` is `Ran`/`Deduplicated` and `ObservedCached` is true, the cause moves from `stageDiff.Local` to a new `stageDiff.Contradicted`, and becomes a Tier 2 finding at **Info severity**, rule `cache_hit_despite_divergence` — excluded from `isRootRule` and `Verdict.Roots` on purpose, so it can never produce a `cache_invalidated` verdict or a false root. `Impact.WastedMS` is always `0`, because nothing was. This is the mirror image of Tier 3's existing "chain identical, yet missed" backstop (`unexplained_miss`), and the same discipline applies: dcd states what it can prove, not what the model predicts, whenever the two disagree. The gate does nothing to a degraded record (no observation exists to contradict the static model with — `TestADegradedRecordHasNothingToContradictTheStaticModelWith`) and nothing to a genuine miss (`TestAGenuineMissIsUnaffectedByTheContradictionGate`); it fires only when real evidence directly falsifies the static claim (`TestACacheHitContradictsAStaticDivergenceRatherThanBecomingAVerdict`).

### Path resolution audit, part two: renderers get no filesystem access at all, so the class cannot recur there

The `-f` bug's root cause was a boundary that let two components disagree about what a relative path meant. `report`'s import list — `model` and `snapshot` only — makes that whole class structurally impossible for renderers: nothing in the package can call `os.Open` or `filepath.Join` against anything, because nothing it imports gives it a reason to. Enforced by `go list -deps ./internal/report | grep dcd`.

### Every fileset rollup and build-output classification lives in `diff`, not in a renderer

The spec's highest-value layout — `dist/  308 files  ← build output` — needs two things a renderer must not have: a rule for when a directory stands in for its files, and the ecosystem detector's notion of what counts as an artifact. Both are computed once, in `internal/diff/fileset.go`'s `rollUp`/`outputDirFor`, and carried on `model.Evidence` as `Files`/`Changed`/`Total`/`BuildOutputChanged` — fields a renderer reads, never derives. Two passes, in a specific order: build-output directories absorb everything beneath them regardless of how few files changed (the point is the directory shouldn't be in the context at all), then everything else rolls up only past `rollupThreshold`, so a handful of real source edits stay named. Longest-prefix matching (`.next/cache/` over `.next/`) and a `strings.HasPrefix` guard against `dist-old/`/`distribution/` matching `dist/` are both mutation-verified — a naive match would misclassify someone's source directory as disposable right next to a `safe: true` `.dockerignore` fix, which is how a tool deletes work.

### `TestRenderersTrustTheReportRatherThanRecomputing` is the mechanical proof of the whole package's contract

A `model.Report` fed to it is deliberately self-inconsistent: `WastedMS` doesn't match the steps' durations, the declared root cause is the *second* miss rather than the first, and `Verdict.Summary` states counts that contradict the step list. Every renderer must print the stated values verbatim — a renderer that recomputed any of them would produce the internally consistent answer instead, and would then disagree with the sibling renderer that didn't recompute. This is what "renderers format, they do not diagnose" means as an executable check rather than a comment.

### A mutation that "does nothing on this canary" still needs proving, not filing

M6 added `annotatable`'s `Severity == SeverityInfo` exclusion, whose purpose is that an Info-severity finding (currently only `step_model_divergence`, Tier 3) is an observation, not a problem, and must never look like a build failure on the diff. The first mutation removing that check was pointed at `TestCollateralStepsGetNoAnnotation`, whose fixture has no Tier-3 Info finding at all — so the mutant changed nothing on that input and reported `AMBIGUOUS`. Per the harness's own rule, that is not evidence of a coverage gap until the mutant is shown to differ from the original on *some* input. It did — constructing a report with a `step_model_divergence` finding and no root cause produced a new, wrong annotation under the mutant and none under the original — which meant the mutation was real and the *test* was the gap, not the code. `TestInfoSeverityFindingsAreNeverAnnotated` is the correct canary. Same discipline as the `-f` bug: prove the failure mode exists before writing the fix, and prove the fix's test actually exercises it.

Two decisions carried into the assembly, not to be relitigated: `model.Verdict.RootCause` **stays singular** (`*string`) — it is a pointer into `findings[]`, not the answer, and multi-root detail is already fully carried by `findings[]` plus per-step `model.Step.Cause`, so widening it to an array would break the shipped `--json` schema for information already in the payload. Multiplicity goes in the free-text `Summary` ("Cache broke in 2 independent places: ..."). The representative is chosen by a documented tie-break so goldens stay stable: lowest `Tier`, then highest `Impact.WastedMS`, then earliest (stage index, step index), then lexicographic finding ID — implemented in `pass.outranks`, and pinned in both input orderings by `TestTheRepresentativeIsChosenByTheDocumentedTieBreak`.

Also deferred deliberately: **coalescing findings by evidence identity**. Two unrelated stages both running `COPY . .` when one source file changed are two correct independent roots but *one* fix, and that reads as two problems. The fix belongs at the evidence layer (same changed build arg, overlapping changed paths → one finding with multiple locations and a union `impact.steps`), applied *after* root-finding — not in the DAG walk, which cannot see it.

### `rules.Run` forces `Confidence: Advisory` and `Fix.Safe: false` on every finding, overriding whatever a rule set

The whole `rules` package is Tier 4, and the spec requires Tier 4 to never fail CI. That must not depend on every rule author remembering to set `Confidence` correctly forever — the same reasoning that put build-arg redaction in `record.New` rather than trusting every caller. `dockerignore_gap`'s fix still sets `Safe: true` on itself, documenting the spec's one designated auto-appliable case (append-lines to `.dockerignore` cannot break a build) even though `Run` currently overrides it to `false` regardless — so that intent survives if the blanket override is ever narrowed to something more targeted than "everything, unconditionally."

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

### M7's `--fail-on-waste` needs its own error type, not a reused exit code

`checkWasteGate` reads `Verdict.Code` before it reads `Build.WastedMS`, and for the same reason as everywhere else in this codebase that a degraded or baseline-less verdict gets special-cased: `no_baseline` and `cache_unavailable` have nothing to hold a threshold to, so the gate prints why it is skipping and returns false rather than comparing a zero-valued `WastedMS` against the threshold and passing by accident. Duration parsing happens **before** context resolution or the build runs — a malformed `--fail-on-waste` value is a usage error, and a usage error should never be discovered only after a real `docker buildx build` has already run.

The gate's failure needed a distinct error type, `wasteGateError`, not a reuse of `exitCodeError{code: 1}` — caught by `TestFailOnWasteFailsWhenThresholdExceeded` asserting `!IsBuildExit(err)`. Both paths originally returned the same `exitCodeError`, so `IsBuildExit` (which exists specifically so a caller can print "the build already explained itself, don't repeat the message") could not tell "buildx itself failed" apart from "buildx succeeded but the gate caught excess waste" — the identical two-sources-for-one-fact mistake this project's own conventions call out elsewhere (`BuildOK bool`, `FullyCached` proxy). `ExitCode` still maps it to `1` via the default case; `IsBuildExit` returns `false` for it automatically, since it only recognizes `*exitCodeError`.

### Non-goals

Non-goals: reproducing BuildKit's cache keys, auto-applying any fix with `safe: false` (instruction reordering can never be auto-applied), rewriting Dockerfiles, a daemon or telemetry, the legacy non-BuildKit builder, **and Buildah/`podman build` as a builder** — not for effort reasons but because dcd's correctness model (content-based chain hashing, `mode=`, BuildKit mount semantics) does not describe Buildah's cache at all; supporting it would be a second diagnosis engine, not a flag.
