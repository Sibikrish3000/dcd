# dcd — Implementation Brief

## Context

Read `./claude-chat.md` first. It contains the full design conversation: the diagnosis
tier system, storage schema, report layouts, JSON schema, and static rule set. That
document is the specification. This file is the engineering brief for building it.

Where this brief and `claude-chat.md` disagree, this brief wins — it resolves things the
conversation left open.

## What dcd is

A CLI that wraps `docker buildx build`, records a snapshot of every build's cache-relevant
inputs, and on the next build diffs against that snapshot to explain **why** a layer was
not cached — with file-level evidence, root-cause vs. collateral attribution, and a
correct answer in CI.

**The core insight to preserve:** BuildKit reports *that* a step was cached, never *why
not*. The entire product is the local history store plus the diff. Do not attempt to
reproduce BuildKit's internal cache keys — compute an independent chain hash and diff
snapshots.

## Language: Go

Non-negotiable, and for one reason: two hard sub-problems have authoritative Go libraries
that would otherwise be reimplemented badly.

- `github.com/moby/patternmatcher` — the extracted, canonical `.dockerignore`
  implementation. Do **not** hand-roll this. `.dockerignore` is not `.gitignore`
  (Go `filepath.Match` semantics, `**`, last-match-wins with `!` exceptions,
  paths always relative to context root). A false accusation about which files
  busted a step is the fastest way to lose a user.
- `github.com/moby/buildkit/frontend/dockerfile/parser` + `.../instructions` — the real
  Dockerfile AST. Gives correct line numbers, escape directives, heredocs, `ARG`
  scoping, line continuations, JSON-array forms. Every static rule must report a line
  number from this AST, never a regex guess.

Ship a single static binary. Go 1.22+. Cobra for the CLI is fine; avoid heavier
frameworks.

## Design principles

Apply these; skip the ceremony that doesn't earn its place.

**Single Responsibility, enforced at package boundaries.** The four subsystems —
invoke, snapshot, diff, report — must not know about each other's internals. The diff
engine takes two `Snapshot` values and returns `[]Finding`; it must not touch the
filesystem, invoke Docker, or format output. This is what makes the diff engine testable
with hand-written fixtures, which is the only way this project stays sane.

**Dependency Inversion where it buys testability, nowhere else.** Define narrow
interfaces for exactly three things: the filesystem/context walker, the clock, and the
Docker invoker. Inject them. Everything else takes concrete types. Do not build a DI
container.

**Open/Closed for the rule engine only.** Static rules implement a `Rule` interface and
register themselves; adding a rule must not require editing a switch statement. This is
the one place extension pressure is real. Elsewhere, prefer a plain switch over a
plugin architecture.

**Interface segregation is just "small interfaces" in Go.** One to three methods. Define
them at the consumer, not next to the implementation.

**Liskov is largely inapplicable** without inheritance. Don't force it.

**Data-oriented core.** `Snapshot`, `Step`, `Finding` are plain serializable structs with
no behavior. Logic lives in functions that transform them. Resist putting an
`Explain()` method on `Finding` — rendering belongs in the report package.

**Errors: never guess.** Every finding carries structured evidence (file, field,
before/after) and a `confidence` of `certain | likely | advisory`. If the model says a
step should have hit and it didn't, emit `unexplained_miss` and dump evidence — do not
invent a Dockerfile reason. This honesty is a feature; violating it is the failure mode
that kills the tool.

## Package layout

```
cmd/dcd/                 main, flag wiring
internal/dockerfile/     BuildKit AST wrapper, ARG expansion, stage DAG extraction
internal/context/        context walk, .dockerignore filtering, fileset hashing
internal/snapshot/       Snapshot types, chain hashing, store (read/write/prune/export)
internal/invoke/         buildx wrapper, --progress=rawjson parsing, env capture
internal/diff/           tier engine, root-cause walk, produces []Finding
internal/rules/          Tier 4 static rules, self-registering
internal/report/         terminal renderer, JSON renderer, GH Actions renderer
```

Dependency direction is strictly downward: `report` and `diff` never import `invoke` or
`context`.

## Data model

Implement the snapshot record from `claude-chat.md` verbatim, including `schema: 1`.

**Series identity:**
```
build_id = sha256(abs_context_path, dockerfile_relpath, target_stage, platform)
```
Dockerfile contents and build-arg *values* are deliberately excluded — those are what
you diff. Including them gives every build its own series and no baseline ever exists.

**Chain hash:**
```
chain[i]  = H(chain[i-1], norm[i], fileset_hash[i])
chain[-1] = base image digest                 // first step in a stage
chain[-1] = H(dep_stage.chain_final)          // stage entered via COPY --from
```
The first index where `chain[i]` diverges from baseline is the bust origin; everything
after is collateral. Folding the cross-stage edge into the chain is what gives
multi-stage root-cause attribution for free.

**Hashing rules — get these exactly right:**
- Hash content + mode + path. **Exclude mtime deliberately.** BuildKit's content-based
  cache ignores mtime; including it produces constant phantom findings.
- `norm` is the instruction text *after* ARG expansion, canonicalized.
- Cap `entries` at ~2000 files; beyond that store `set_hash` plus a sample.
- Redact build-arg values matching `*_TOKEN|*_SECRET|*_KEY|*_PASSWORD` before writing.

**Storage:** `~/.local/state/dcd/<build_id>/`, last 5 snapshots per series, never inside
the user's repo.

## Build order

Each milestone must be independently runnable and tested before moving on.

**M1 — Parse and walk.** Dockerfile AST → stages, steps, DAG edges. Context walk with
`.dockerignore` filtering → filesets with hashes. No Docker invocation yet.
*Exit test:* on a fixture repo, the file set dcd computes for each COPY matches what
`docker build` actually sends. Verify by diffing against a build with a `RUN ls -R`.
This is the correctness foundation — do not proceed until it matches.

**M2 — Snapshot store.** Chain hashing, write/read/prune, `dcd export` / `dcd import`.
Export/import in M2, not later: the tool is worthless in CI without baseline restore, and
retrofitting it is painful.

**M3 — Invoke.** Wrap buildx with `--progress=rawjson`, parse step statuses and
durations, capture env (buildx version, driver, parsed `--cache-from`/`--cache-to`
including `mode=`, platform, resolved base digests).
Never parse pasted TTY output — dcd controls the flags because dcd runs the build.
Fall back to `--progress=plain` if the buildx version predates rawjson.

**M4 — Static rules (Tier 4).** Ship rules 1–5 from `claude-chat.md`. One shared
ecosystem detector used by all of them. This milestone alone makes the first run useful,
which is why it comes before the diff engine.

**M5 — Diff engine (Tiers 0–3).** Implement the tiers **in strict order, stopping at
first hit.** The ordering is the product: a tool that checks Dockerfile instructions
before checking `mode=min` will confidently misdiagnose the single most common CI case.
Tier 0 (was caching possible at all) gates everything.

**M6 — Renderers.** Terminal, `--json`, GitHub Actions. Terminal output must match the
layouts in `claude-chat.md`, including the bold-`MISS`-vs-dim-`miss` distinction that
communicates collateral before any text is read.

**M7 — `--fail-on-waste`.** With the mandatory safeguard: when the verdict is
`no_baseline` or `cache_unavailable`, downgrade to warning and exit 0 regardless of
flags. Otherwise every first push to a new branch fails CI and the tool gets removed.

## Testing

**Fixture-driven, not Docker-driven.** The diff engine takes two `Snapshot` structs;
the vast majority of tests are table-driven over hand-written snapshot pairs with no
Docker involved. Only M1 and M3 need a real daemon, gated behind a build tag.

**Golden files for all rendered output.** Terminal, JSON, and Actions renderers each get
golden fixtures. Report formatting will churn; goldens make that safe.

**`.dockerignore` parity suite.** A table of pattern/path pairs asserted against
`patternmatcher` directly. Cheap, and it protects the thing most likely to produce a
wrong accusation.

**One end-to-end acceptance test per report case** from `claude-chat.md`: bust with
collateral, `mode=min` misconfiguration, first run, base image moved, unexplained miss.
These are the contract.

## Non-goals — do not build these

- Reproducing BuildKit's actual cache keys.
- Auto-applying any fix with `safe: false`. Instruction reordering can never be
  auto-applied; you cannot know statically what a `RUN` reads.
- Rewriting Dockerfiles.
- A daemon, a server, or telemetry.
- Supporting the legacy (non-BuildKit) builder.

## Definition of done for v1

`dcd build .` on a repo where one dependency-manifest file changed prints the correct
root cause with the specific filename, marks downstream steps as collateral, and
finishes analysis in under 500ms on top of build time. The same command in GitHub
Actions with `mode=min` set reports the misconfiguration and refuses to blame the
Dockerfile.

## Working style for this build

Start by reading `claude-chat.md` in full, then propose the concrete Go type definitions
for `Snapshot`, `Step`, `Finding`, and `Rule` **before writing implementation code** —
those four types are the spine, and getting them wrong is expensive to unwind. Wait for
confirmation on the types, then proceed milestone by milestone, running tests at each
boundary.