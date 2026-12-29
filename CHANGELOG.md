# Changelog

All notable changes to dcd are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

## [v0.1.1](https://github.com/Sibikrish3000/dcd/releases/tag/v0.1.1) - 2026-12-29

### Fixed

- `dockerignore_gap` now flags a `.git/` directory that is sent in the build
  context, with or without a detected ecosystem
  ([#1](https://github.com/Sibikrish3000/dcd/issues/1)).
- Fileset evidence rolls up deep-sharded trees such as `.git/objects/<xx>/`
  into one entry instead of listing each file or shard
  ([#2](https://github.com/Sibikrish3000/dcd/issues/2)).

## [v0.1.0](https://github.com/Sibikrish3000/dcd/releases/tag/v0.1.0) - 2026-09-01

### Completed Milestones

**M1–M7 Complete:** Full feature set implemented, tested against real BuildKit builders,
and verified end-to-end. See [IMPLEMENTATION.md](IMPLEMENTATION.md) for the full roadmap
and design rationale.

- **M1:** Dockerfile AST parsing and context walk with `.dockerignore` filtering.
- **M2:** Snapshot store with chain hashing, export/import for CI baseline restore.
- **M3:** Live build invocation via `docker buildx build` with rawjson progress parsing.
- **M4:** Tier 4 static rules (unpinned base images, broad COPYs, etc.).
- **M5:** Diff engine (Tiers 0–3) with multi-root diagnosis and evidence.
- **M6:** Terminal, JSON, and GitHub Actions renderers.
- **M7:** `--fail-on-waste` CI gate with safeguards for first-run and unavailable cache.

### Features

- `dcd build`: Wrap buildx, record snapshots, diagnose against baseline.
- `dcd record`: Walk context and compute hashes without invoking Docker.
- `dcd list`: Show recorded history for a series.
- `dcd export` / `dcd import`: Move history between machines for CI.
- GitHub Actions composite action (`.github/actions/dcd-build`) with `actions/cache` integration.
- Inline annotations and job summary for GitHub Actions workflows.
- `--json` machine-readable output.
- `-v` / `--verbose` full step table and `--show-advice` static guidance options.
- `--fail-on-waste` duration gate for CI pipelines.

### Architecture Highlights

- **Independent diagnosis model:** dcd computes its own chain hash, independent of
  BuildKit's internal cache key, and diffs against its own snapshots. Never guesses.
- **Evidence-driven:** every finding includes file-level evidence, before/after hashes,
  and confidence levels. Renderers format; they do not diagnose.
- **Multi-root Tier 2:** stages are a DAG, not a single chain; independent cache misses
  are correctly attributed as separate roots with independent waste costs.
- **Tier order is load-bearing:** Tier 0 (was caching possible at all) gates everything.
  Checking Dockerfile changes before checking `mode=min` would confidently misdiagnose
  the most common CI case.

### Testing

- 100+ table-driven test cases over hand-written snapshot pairs.
- Mutation-verified critical gates (prove tests fail on broken code).
- Fixture-driven architecture, not mock-driven.
- Real BuildKit oracle tests (M1, M3) gated behind `docker` build tag.
- Verified end-to-end against `docker/awesome-compose`, `nginx-golang-postgres`,
  and other real-world multi-stage Dockerfiles.

### Fixed

- `invoke.Match` derived BuildKit's per-stage vertex position instead of
  predicting it from an instruction-name list, fixing misattributed
  cached/duration data on metadata-only instructions, fused vertices sharing
  a base, unnamed non-first stages, and stage-rooted `FROM`.
- `record.Stages` no longer hard-fails a build when `COPY --from=` names an
  external image rather than a stage (`docker/awesome-compose`'s
  `nginx-golang-postgres` pattern).
- Tier 2 no longer reports `cache_invalidated` for a step whose tracked
  inputs diverged from the baseline but which BuildKit served from cache
  anyway; it's now an Info-severity `cache_hit_despite_divergence` finding
  that carries no root and no wasted time.

### Non-goals

See [HONEST SCOPE](README.md#honest-scope) for a full list. In short:

- Does not reproduce BuildKit's actual cache keys.
- Does not auto-apply fixes (only suggests with evidence).
- Does not support Buildah or `podman build` (checks and refuses).
- No daemon, server, or telemetry.
- No license headers in files (not required for Apache 2.0).

## Future

Future versions may include:

- Named releases and semantic versioning.
- More granular CI output formats.
- Integration with other CI systems (GitLab, CircleCI, etc.).
- Extended evidence (e.g., network access during steps, secret use).

See [IMPLEMENTATION.md](IMPLEMENTATION.md) for detailed non-goals and out-of-scope features.
