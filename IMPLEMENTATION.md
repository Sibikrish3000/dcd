# dcd — Implementation Brief

## What dcd is

A CLI that wraps `docker buildx build`, records a snapshot of every build's cache-relevant inputs, and on the next build diffs against that snapshot to explain **why** a layer was not cached — with file-level evidence, root-cause vs. collateral attribution, and a correct answer in CI.

**The core insight to preserve:** BuildKit reports *that* a step was cached, never *why not*. The entire product is the local history store plus the diff. Do not attempt to reproduce BuildKit's internal cache keys — compute an independent chain hash and diff snapshots.

## Why this matters

Cache misses are universal, hit daily, and cost measurable CI minutes. The tool identifies:
- Which layer broke cache and why (Tiers 0–3)
- When the Dockerfile is fine but caching is misconfigured (Tier 0)
- When base images move upstream (`FROM node:20` → new digest)
- Across-stage root causes in multi-stage builds
- What to fix, with evidence and confidence levels
- When to remain silent rather than accuse

## Language: Go

Non-negotiable. Two hard sub-problems require authoritative Go libraries:

- `github.com/moby/patternmatcher` — the extracted, canonical `.dockerignore` implementation. `.dockerignore` is not `.gitignore` (Go `filepath.Match` semantics, `**`, last-match-wins with `!` exceptions, paths relative to context root). A false accusation about which files busted a step loses the user immediately.
- `github.com/moby/buildkit/frontend/dockerfile/parser` + `.../instructions` — the real Dockerfile AST. Gives correct line numbers, escape directives, heredocs, `ARG` scoping, line continuations, JSON-array forms. Every static rule must report a line number from this AST, never a regex guess.

Ship a single static binary. Go 1.22+. Cobra for CLI is fine; avoid heavier frameworks.

## Design principles

Apply these; skip the ceremony that doesn't earn its place.

**Single Responsibility, enforced at package boundaries.** Four subsystems — invoke, snapshot, diff, report — must not know about each other's internals. The diff engine takes two `Snapshot` values and returns `[]Finding`; it must not touch filesystem, invoke Docker, or format output. This is what makes the diff engine testable with hand-written fixtures, which is the only defense against complexity.

**Dependency Inversion where it buys testability, nowhere else.** Define narrow interfaces for exactly three things: the filesystem/context walker, the clock, and the Docker invoker. Inject them. Everything else takes concrete types. Do not build a DI container.

**Open/Closed for the rule engine only.** Static rules implement a `Rule` interface and register themselves via `init()`; adding a rule must not require editing a switch statement. Elsewhere, prefer a plain switch over a plugin architecture.

**Data-oriented core.** `Snapshot`, `Step`, `Finding` are plain serializable structs with no behavior. Logic lives in functions that transform them. Rendering belongs in the report package, not in `Finding.Explain()` methods.

**Errors: never guess.** Every finding carries structured evidence (file, field, before/after) and a confidence of `certain | likely | advisory`. If the model says a step should have hit and it didn't, emit `unexplained_miss` and dump evidence — do not invent a Dockerfile reason. This honesty is a feature; violating it is the failure mode that kills the tool.

## Package layout

```
cmd/dcd/                 main, CLI wiring
internal/cli/            command implementations (record, build, list, export, import)
internal/dockerfile/     BuildKit AST wrapper, ARG expansion, stage DAG extraction
internal/buildctx/       context walk, .dockerignore filtering, fileset hashing
internal/snapshot/       Snapshot types, chain hashing, store (read/write/prune/export)
internal/invoke/         buildx wrapper, --progress=rawjson parsing, env capture
internal/record/         assembly: combine Dockerfile + context → Snapshot
internal/diff/           tier engine, root-cause walk, produces []Finding
internal/model/          Finding, Report, Verdict, Step (pure data, no behavior)
internal/rules/          Tier 4 static rules, self-registering via init()
internal/report/         terminal, --json, GitHub Actions renderers
```

Dependency direction is strictly downward: `report` and `diff` never import `invoke` or `buildctx`. `snapshot` is a leaf: `diff`, `rules`, `buildctx` depend on it; nothing else imports those three.

## Data model

**Series identity:**
```
build_id = sha256(abs_context_path, dockerfile_relpath, target_stage, platform)
```
Dockerfile contents and build-arg *values* are deliberately excluded — those are what you diff. Including them gives every build its own series and no baseline ever exists.

**Chain hash:**
```
chain[i]  = H(chain[i-1], norm[i], fileset_hash[i])
chain[-1] = base image digest                 // first step in a stage
chain[-1] = H(dep_stage.chain_final)          // stage entered via COPY --from
```
The first index where `chain[i]` diverges from baseline is the bust origin; everything after is collateral. Folding the cross-stage edge into the chain gives multi-stage root-cause attribution for free.

**Hashing rules — these are load-bearing:**
- Hash **content + mode + path**. **Exclude mtime deliberately.** BuildKit's content-based cache ignores mtime; including it produces constant phantom findings.
- `norm` is the instruction text *after* ARG expansion, canonicalized (flags sorted, arguments JSON-quoted).
- Cap `entries` at ~2000 files; beyond that store `set_hash` plus a sample. Never hash a truncated list or a change in file 2001 becomes invisible.
- Redact build-arg values matching `*_TOKEN|*_SECRET|*_KEY|*_PASSWORD` before writing.
- All hashing is a pure function of sorted input. Never range over a map to build hash input (Go randomizes iteration).
- Every hash field is length-prefixed. Delimiter encodings are forgeable: newlines are legal in filenames and arbitrary in build-arg values.

**Storage:**
- Location: `~/.local/state/dcd/<build_id>/`
- Naming: `<root>/<build_id>/<unixnano>-<run>.json`, newest-first so listing never parses timestamps
- Retention: last 5 snapshots per series, oldest deleted on prune
- Writes are write-then-rename; reads skip corrupt files in favor of an older one
- A missing or unreadable baseline is never an error

**Snapshot record structure:**
```jsonc
{
  "schema": 1,
  "ts": "2026-09-02T04:00:00Z",
  "duration_ms": 94200,
  "exit_code": 0,              // zero=clean; exit_code field must exist for old records
  "degraded": false,            // no resolved digests: true when --progress != rawjson

  "env": {
    "buildx_version": "0.17.1",
    "driver": "docker-container",
    "cache_from": ["type=gha"],
    "cache_to": [{"type":"gha","mode":"min"}],
    "platform": "linux/arm64",
    "build_args": {"NODE_ENV": "production"},
    "ci": "gha"                 // "gha" | "circle" | "" (not CI)
  },

  "bases": [
    {"stage": "builder", "ref": "node:20", "digest": "sha256:c7e9f4a2…"}
  ],

  "stages": [{
    "name": "builder", "index": 0,
    "target": false,
    "steps": [{
      "n": 3,
      "instr": "COPY",
      "norm": "COPY [\"package.json\",\"./\"]",
      "fileset": {
        "count": 2,
        "set_hash": "sha256:...",
        "entries": [
          {"path":"package.json", "mode":"0644", "hash":"sha256:..."},
          {"path":"package-lock.json", "mode":"0644", "hash":"sha256:..."}
        ]
      },
      "chain": "sha256:...",
      "args_in_scope": ["NODE_ENV"],
      "mounts": [{"type": "cache", "target": "/app/.npm"}],
      "observed_cached": true,
      "observed_duration_ms": 12
    }]
  }],

  "edges": [{"from": "builder", "to": "runtime", "step": 8}]
}
```

## Diagnosis tiers (in strict order, stopping at first hit)

**Tier 0 — was caching even possible?** No verdict about the Dockerfile is valid until these checks pass. Checks run in index order; the ranking is the product.

- **Is this BuildKit?** `docker buildx version` and `docker buildx inspect` driver check. BuildKit reports via rawjson wire format; dcd's cache model is BuildKit-specific.
- **Was the export degraded?** `--progress=rawjson` gives per-step timing; `plain` does not. Chains are computed statically but without observation, confidence drops.
- **No `--cache-from` in CI.** Docker-container driver on a fresh runner has no inherited cache. Nothing else matters.
- **`--cache-to` has `mode=min`.** Only exports final layer; intermediate steps cannot hit. Extremely common footgun.
- **`cache_to` present but no `cache_from`.** Writing but never reading.
- **Platform mismatch.** Snapshot platform ≠ current platform — different cache namespace.
- **Cache eviction.** GHA backend at 10GB limit or baseline >7 days old.

If any check fires, emit finding with severity Error, confidence Certain, then **halt**. No per-stage attribution; one environment problem produces N false per-step accusations if Tier 2 runs.

**Tier 1 — base image moved.** Any `bases[].digest` differs from baseline while `ref` string is identical → upstream tag republished. Report as root cause; claim affected stage(s) and transitive downstream. Info severity (users must trade off security updates). Group bases by `ref` for shared bases across multiple stages.

**Tier 2 — chain divergence in unclaimed stages.** Walk stages in DAG order, find first divergent `chain[i]`, then classify:

- **`norm` changed** → instruction text itself changed. Sub-case: only an ARG value changed (surprises people who don't realize ARG participates in the key of every step after it).
- **`fileset.set_hash` changed** → diff entries. Classify changes: (a) handful of source files; (b) build output that should be in `.dockerignore`; (c) mode-only change (hits people on CI checkout).
- **An edge step's producer moved** → collateral, attributed to that specific producer.
- **Structural difference** (step count mismatch, `Instr` at position differs) → `step_model_divergence`. Stop walking that stage.

Every local cause is reported, not just the first per stage, each charged counterfactually (waste from this root onward plus transitive downstream). Per-root waste overlaps; it does not sum to `Build.WastedMS`.

**Tier 3 — chain identical but `observed_cached` is false.** Model says it should have hit and it didn't. Don't invent a Dockerfile reason. Emit at Info severity as `unexplained_miss`. This is a backend problem: eviction, `--no-cache`/`--pull`, cache-mount id collision, or dcd's model incomplete. Dump evidence rather than a verdict.

**Tier 4 — static advice, no history required.** Carries the first run. Rules self-register via `init()` and `All()` sorts by name so goldens don't depend on map order.

1. **`manifest_copied_with_source`** — `COPY . .` (or any copy whose set includes manifest files) precedes dependency install. Detect ecosystem from install command, name the exact files: `package.json`/`package-lock.json`, `requirements.txt`, `pyproject.toml`+`poetry.lock`, `go.mod`+`go.sum`, `Cargo.toml`+`Cargo.lock`, `Gemfile`+`Gemfile.lock`. Fix: reorder into separate COPY. Severity: Error. Confidence: Certain. Safe: False (instruction reordering).

2. **`missing_dockerignore` / `dockerignore_gap`** — no `.dockerignore`, or one that omits build-output dirs for detected ecosystem (`node_modules/`, `dist/`, `.next/`, `build/`, `target/`, `__pycache__/`, `.venv/`, `.git/`). Report actual file count: "308 files" is what makes it land. Severity: Warning. Confidence: Certain. Safe: True (append-only).

3. **`mutable_base_tag`** — `FROM node:20` (unpinned tag). Include currently resolved digest so message is useful now. Note that dcd will catch the move. Severity: Info. Confidence: Certain. Safe: False (pinning is a real trade-off against security updates).

4. **`unpinned_package_install`** — `apt-get install` / `apk add` / `pip install` without version constraints. For apt, also flag `apt-get update` in separate `RUN` from install (classic stale-index bug) and missing `--no-install-recommends`. Severity: Warning. Confidence: Certain. Safe: False.

5. **`unversioned_remote_fetch`** — `curl … | sh`, `wget … | bash`, `ADD https://…` where URL has no version or digest. Contents change silently upstream; layer caches forever then abruptly doesn't. Note: `ADD` with remote URL participates in cache key by URL, not content (surprising). Severity: Warning. Confidence: Certain. Safe: False.

**Rules must never:**
- Stat, read, or shell out (rules do zero I/O)
- Report without a line number from the real BuildKit AST
- Assume build arg values were resolved (text heuristics only)
- Conflate "package.json is present" with "this is a Node project" (use `ContextSummary.Workspace`)

**All findings carry:**
- Structured evidence (file, field, before/after) as a closed-set `kind` enum
- Confidence: `certain | likely | advisory`
- Severity: `error | warning | info`
- A `Fix` struct when applicable (kind, file, lines, safe: bool)

## Verdict codes

Derived from tier results and finding list, never from a second look at snapshots:

- **`fully_cached`** — nothing missed
- **`cache_invalidated`** — Tier 0–2 found root cause(s)
- **`cache_unavailable`** — Tier 0 halted (environment problem)
- **`no_baseline`** — first run; only Tier 4 advice available
- **`unexplained_miss`** — Tier 3 only (model/backend disagreement)

When observation is degraded (no timings), confidence drops to `Likely` and summary says so. Degraded records are skipped as baselines; only returned as fallback when nothing cleaner exists.

## Milestone status (all complete)

**M1 — Parse and walk.** Dockerfile AST → stages, steps, DAG edges. Context walk with `.dockerignore` filtering → filesets with hashes. Verified against oracle-produced golden files from real BuildKit.

**M2 — Snapshot store.** Chain hashing, write/read/prune, `dcd export` / `dcd import` for CI baseline restore. Retention: newest clean record preferred, fallback to newest degraded if none clean, old failed records skipped.

**M3 — Invoke.** Wrap buildx with `--progress=rawjson`, parse step statuses and durations, capture env (buildx version, driver, parsed `--cache-from`/`--cache-to` including `mode=`, platform, resolved base digests from `--metadata-file`). Never parse pasted TTY output. Fall back to `--progress=plain` with `Degraded: true` if buildx predates rawjson.

**M4 — Static rules (Tier 4).** Five rules above, all ship-ready. One shared ecosystem detector used by all of them. Detects Node, Python, Go, Rust, Ruby; checks for workspace setup at root only.

**M5 — Diff engine (Tiers 0–3).** All tiers implemented in strict order. `diff.Diagnose(Input) → model.Report` is the whole engine. Tier 0's gate is load-bearing; a tool that checks instructions before `mode=min` misdiagnoses the most common CI case.

**M6 — Renderers.** Terminal, `--json`, GitHub Actions. Terminal output matches spec layouts including bold-`MISS` for root, dim-`miss` for collateral (communicates collateral before any text is read). Renderers are pure functions of one `model.Report`; they compute nothing themselves — all diagnosis is in diff.

**M7 — `--fail-on-waste`.** Duration flag (`30s`, `2m`) parsed before anything runs. After report renders, compare `Build.WastedMS` against threshold, exit nonzero if exceeded. Mandatory safeguard: when verdict is `no_baseline` or `cache_unavailable`, downgrade to warning and exit 0 regardless of flags (otherwise first push to new branch always fails CI and tool gets removed).

## Output formats

**Terminal (default):**
```
dcd  builder→runtime  linux/arm64  ·  94.2s (78.1s wasted)

  ✗ Cache broke at step 4 of 11 — 7 later steps rebuilt as a result.

  builder
    1  FROM node:20                                   CACHED
    2  WORKDIR /app                                   CACHED
    3  COPY package*.json ./                          CACHED
    4  RUN npm ci                                     MISS   41.3s   ← root cause
    5  COPY . .                                       miss    0.4s
    6  RUN npm run build                              miss   28.9s
  runtime
    7  FROM node:20-alpine                            CACHED
    8  COPY --from=builder /app/dist ./dist           miss    0.2s
    9  RUN npm ci --omit=dev                          miss    7.3s

  Why step 4 changed
    build arg NPM_FLAGS changed:  (unset)  →  --legacy-peer-deps

    ARG participates in the cache key of every step after it is declared.
    Steps 5–9 are collateral; there is nothing wrong with them.

  Compared against build 3 hours ago (a4f21c8)
```

**Terminal (degraded or early run):**
```
dcd  runtime  linux/amd64  ·  112.7s

  ⚠ No steps could have been cached — this isn't your Dockerfile.

    --cache-to type=gha,mode=min

    mode=min exports only the final layer. Intermediate steps are never
    written, so they can never be restored. This is the default, and it
    is almost never what you want in CI.

    Fix:
      --cache-to type=gha,mode=max

  Everything below this line is advisory only.
  ─────────────────────────────────────────────────────────────────

  2 static findings

    Dockerfile:12   COPY . .  precedes  RUN pip install -r requirements.txt
                    Copy requirements.txt alone first, install, then copy source.

    Dockerfile:8    apt-get install -y curl  (unpinned)
                    Contents change silently upstream.
```

**`--json` schema:**
```jsonc
{
  "schema": 1,
  "tool_version": "0.3.1",
  "build": {
    "id": "a4f21c8…",              // series id
    "run": "01J8X…",               // ULID, this run
    "target": "runtime",
    "platform": "linux/arm64",
    "duration_ms": 94200,
    "wasted_ms": 78100,
    "baseline_run": "01J8W…",      // null on first run
    "baseline_age_s": 10800
  },

  "verdict": {
    "code": "cache_invalidated",
    "tier": 2,
    "confidence": "certain",
    "summary": "Cache broke at step 4 of 11; 7 later steps rebuilt as a result.",
    "root_cause": "f_01"
  },

  "findings": [{
    "id": "f_01",
    "rule": "build_arg_changed",
    "tier": 2,
    "severity": "error",
    "confidence": "certain",
    "title": "Build arg NPM_FLAGS changed",
    "detail": "ARG participates in the cache key of every step after it is declared.",
    "location": {
      "file": "Dockerfile",
      "line": 11,
      "stage": "builder",
      "step": 4
    },
    "evidence": {
      "kind": "build_arg",
      "key": "NPM_FLAGS",
      "before": null,
      "after": "--legacy-peer-deps"
    },
    "impact": {
      "steps": [4, 5, 6, 8, 9],
      "wasted_ms": 78100
    },
    "fix": null
  }],

  "steps": [{
    "n": 4,
    "stage": "builder",
    "instruction": "RUN",
    "text": "npm ci",
    "line": 15,
    "status": "miss",
    "cause": "root",
    "duration_ms": 41300
  }]
}
```

**GitHub Actions:**
- Annotations: root cause only, max 3 per job (prevents noise)
- Summary: full markdown report in `$GITHUB_STEP_SUMMARY`, 1MB budget
- Never fail a PR on cold cache (new branch, no baseline → downgrade to warning)
- Baseline restore via `dcd export`/`import` around `actions/cache` is essential for CI

## Testing

**Fixture-driven, not Docker-driven.** The diff engine takes two `Snapshot` structs; vast majority of tests are table-driven over hand-written snapshot pairs with no Docker. Only M1 and M3 need real daemon, gated behind `--tags docker` build tag.

**Golden files for all rendered output.** Terminal, JSON, and Actions renderers each get golden fixtures. `TestRenderersTrustTheReportRatherThanRecomputing` asserts renderers print stated values verbatim, never recompute (two sources for one fact is the failure mode).

**`.dockerignore` parity suite.** Table of pattern/path pairs asserted against `patternmatcher` directly. Cheap and protects the thing most likely to produce a wrong accusation.

**Acceptance tests per report case:** bust with collateral, `mode=min` misconfiguration, first run, base image moved, unexplained miss — these are the contract.

**When a mutation survives**, verify it before filing a coverage gap:
1. The mutant actually compiles (a `BUILDFAIL` is not evidence)
2. It differs from the original on *some* input (not a no-op)
3. It's the test you intended to exercise (not `MISTARGETED`)

A mutation that "changes nothing on this input" still needs proving, not filing.

## Commands

- `dcd record [context]` — snapshot a build context (no invocation)
- `dcd build [context]` — invoke `docker buildx build`, record, diagnose, report
- `dcd list [context]` — show series newest-first with baseline eligibility
- `dcd export <build_id>` / `dcd import <file>` — baseline transfer for CI
- `--json` — machine-readable output
- `-v` / `--verbose` — full step table always
- `--show-advice` — force Tier 4 regardless of verdict
- `--fail-on-waste <duration>` — exit nonzero if waste exceeds threshold

## Non-goals — do not build these

- Reproducing BuildKit's actual cache keys (you can't; dcd doesn't need to)
- Auto-applying any fix with `safe: false` (instruction reordering needs human judgment)
- Rewriting Dockerfiles
- A daemon, a server, or telemetry
- Supporting the legacy (non-BuildKit) builder
- **Buildah/`podman build` as a builder** — dcd's correctness model (content-based chain hashing, `mode=`, BuildKit mount semantics) doesn't describe Buildah's cache at all

## Definition of done for v1

`dcd build .` on a repo where one dependency-manifest file changed prints the correct root cause with the specific filename, marks downstream steps as collateral, and finishes analysis in under 500ms on top of build time. The same command in GitHub Actions with `mode=min` set reports the misconfiguration and refuses to blame the Dockerfile.

## Path resolution audit

Every path both dcd and buildx touch, and how they're resolved:

| file | dcd resolves against | buildx resolves against |
|---|---|---|
| context argument | `filepath.Abs` in `cli.series`, before build | the absolute value dcd passes |
| Dockerfile | `Join(context, dockerfile)` | same, via `invoke.dockerfileArg` |
| `.dockerignore`, `<dockerfile>.dockerignore` | `Join(context, …)` in `buildctx.loadIgnore` | the context root |
| `.containerignore` | `Join(context, …)` in `ContainerignoreHint` | (Podman) the context root |
| workspace markers | `Join(context, …)` in `detectWorkspace` | n/a, dcd-only |
| `--metadata-file` (dcd's) | an absolute temp path it owns | same |
| `--metadata-file` (user's) | the shared cwd | the shared cwd |
| relative paths inside `--` passthrough | **never resolved** — recorded verbatim | the shared cwd |

Two invariants easy to break:
- **`invoke` must not set `cmd.Dir`.** User-supplied relative `--metadata-file` works only because buildx writes it and dcd reads it from the *same* cwd.
- **dcd must not start resolving passthrough paths.** `--cache-to type=local,dest=./cache` has exactly one correct interpretation (buildx's cwd).

## Future roadmap — ideas, not commitments

Everything below is post-v1 and deliberately *not* built. The **Non-goals**
section above still wins: a roadmap item that quietly reverses one of those is
not a roadmap item, it's a rewrite. Items are roughly ordered by value over
effort, and each notes why it was deferred rather than skipped — a deferral
with no recorded reason gets re-litigated every time someone reads the code.

### 1. Coalesce findings by evidence identity

Two unrelated stages both running `COPY . .` when one source file changed are
two correct independent roots but **one** fix. The report reads as two
problems, which spends credibility the same way a permanent false positive
does.

The fix belongs at the evidence layer, applied *after* root-finding: same
changed build arg, or overlapping changed paths → one finding with multiple
locations and a union `impact.steps`. It must **not** go in the DAG walk, which
cannot see it (the stages are genuinely unrelated) and which would delete a
real root if it tried. Deferred because it needs a defensible identity
predicate for "the same fix", and a wrong one merges two problems into one
report line — strictly worse than the duplication it removes.

### 2. Narrow `rules.Run`'s blanket `Fix.Safe = false` override

`dockerignore_gap` already sets `Safe: true` on its own fix, documenting the
spec's one designated auto-appliable case: appending lines to `.dockerignore`
cannot break a build. `rules.Run` overrides it to `false` regardless, because
Tier 4 must never fail CI and that property must not depend on every future
rule author remembering to set `Confidence` correctly.

The narrowing — an allowlist of rule IDs whose fixes are genuinely safe, rather
than "everything, unconditionally" — is the prerequisite for any `dcd fix`
subcommand. Note the ordering: the allowlist has to exist *before* the command,
or the command becomes the thing deciding what is safe, which is exactly the
inversion the blanket override was protecting against.

### 3. Step alignment beyond the first structural difference

`causeShape` stops a stage's walk when step counts differ or `Instr` differs at
a position, because continuing would compare a `RUN`'s `Norm` against a
`COPY`'s and manufacture a cause at every remaining position. Correct, and
cheap, but it means one inserted instruction hides every real cause below it in
that stage.

A proper LCS alignment over `(Instr, Norm)` would recover them. Deferred
because the failure mode of a *wrong* alignment is worse than the current
honest truncation: a plausible-looking cause attributed to the wrong line.
Any implementation needs the mutation-verified test discipline applied to the
alignment itself, not just to the causes it produces.

### 4. More CI renderers

`detectCI` already distinguishes `github_actions`, `gitlab` and `other`, and
Tier 0's `--cache-from` rule is gated on it — but only GitHub gets native
output (annotations + job summary). GitLab CI (Code Quality JSON), CircleCI
and Jenkins are all mechanical additions **provided the contract holds**: a
renderer formats, it does not diagnose, and `go list -deps ./internal/report`
must keep printing only `report`, `model` and `snapshot`. A new renderer that
needs a new field is a signal to add the field to `model.Report`, never to let
that one renderer compute it.

### 5. Extended evidence: mounts, secrets, network

`Mount.AffectsKey` already records the one thing users get backwards
(`type=bind` participates in the cache key; `type=cache`, `type=secret`,
`tmpfs` and `ssh` do not). The unbuilt half is *evidence* about them: a cache
mount whose contents changed between builds explains a `RUN` that reran
without any tracked input moving — currently a Tier 3 `unexplained_miss`,
which is honest but unhelpful.

This is the highest-value item on the list and also the one most likely to
violate a design principle, because most ways of observing mount contents mean
I/O from somewhere that currently has none. Any design has to say plainly
which package does the reading, and it is not `rules` (zero I/O) or `diff`
(pure function of two snapshots).

### 6. Confirm remote-cache eviction instead of inferring it

Tier 0 reports suspected eviction of a remote cache from the flags alone. A
registry HEAD against the cache manifest would turn a suspicion into a fact.
Deferred on principle rather than effort: it introduces dcd's first outbound
network call, and "no daemon, no telemetry" is a promise users can currently
verify by reading the import list. If this is ever built it must be
opt-in-by-flag, never a silent default, and it must degrade to today's
inference — not an error — when the registry is unreachable.

### 7. Walk performance on large contexts

Content hashing for sent files is where the walk's time goes. A local cache
keyed on `(path, size, mtime) → content hash` would make repeated builds of a
big context substantially cheaper.

**The trap is one line away from the fix.** mtime may be a cache *key* for
looking up a previously computed hash; it must never enter the hash itself.
`TestSetHashIgnoresMtime` (`internal/buildctx/walk_test.go`) exists because
hashing mtime produces constant phantom findings, and a "performance
optimization" is exactly the shape of change that reintroduces it while every
test still passes. Any implementation adds a test that a touched-but-unmodified
file produces an identical `SetHash`.

### 8. Snapshot schema migration

`Latest` currently skips records whose `SchemaVersion` doesn't match, so a
bump silently empties the baseline pool for one build cycle. That is the
correct honest behaviour and much better than reinterpreting old records — but
a migration path would preserve history across a bump instead of discarding it.

Worth building only when a bump is actually needed. Until then the field
orientation rule in `CLAUDE.md` ("the zero value must mean *old record*, never
*condemned*") has avoided every bump so far, which is the cheaper answer.

### Explicitly *not* on this roadmap

To save the next reader the trip: reproducing BuildKit's cache keys, Buildah /
`podman build` as a builder, auto-applying any `safe: false` fix, Dockerfile
rewriting, and a daemon or telemetry are not deferred — they are refused. See
**Non-goals**. Each has a reason recorded there, and none of the reasons is
effort.
