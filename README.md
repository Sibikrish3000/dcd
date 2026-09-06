# dcd

[![Test](https://github.com/sibikrish3000/dcd/workflows/Test/badge.svg)](https://github.com/sibikrish3000/dcd/actions/workflows/test.yml)
[![Release](https://github.com/sibikrish3000/dcd/workflows/Release/badge.svg)](https://github.com/sibikrish3000/dcd/releases)

`dcd` wraps `docker buildx build`, remembers a snapshot of everything that
affects your build's cache, and on the next build tells you **why** a layer
didn't come from cache — with file-level evidence and a root-cause vs.
collateral-damage split. BuildKit's own progress output tells you *that* a
step ran; it never tells you why.

![dcd build diagnosing a cache miss, root cause and file evidence included](docs/demo.gif)

The recording above is real: a `node:20-alpine` build, run twice against a
real BuildKit builder. The first run has no baseline. The second edits one
source file, and dcd names the exact step that broke, the exact file that
changed, and the one downstream step that rebuilt because of it — not a
mocked-up report, the actual diff engine reading two actual snapshots.

## Why this exists

BuildKit's cache is a black box from the outside: a build either hits it or
it doesn't, and the only thing you get back is a boolean per step. When a
`RUN npm install` you expected to be cached reruns on CI, you're left
guessing — did a manifest change? Did the base image move? Did someone edit
an unrelated line above it? `dcd` answers that question by keeping its own
history and diffing against it, independently of whatever BuildKit's cache
key actually was.

## Install

### Binary (recommended)

Download a prebuilt binary for your platform from [releases](https://github.com/sibikrish3000/dcd/releases):

```bash
# Linux/macOS: extract and add to PATH
tar xzf dcd-v0.1.0-linux-amd64.tar.gz
sudo mv dcd /usr/local/bin/

# Windows: extract ZIP and add to PATH
```

Or build from source:

```bash
go install github.com/sibikrish3000/dcd/cmd/dcd@latest
```

**Requirements:** A BuildKit-backed `docker buildx` (the default on any reasonably
current Docker install). `dcd` refuses to run rather than guess if it can't
confirm the builder is genuine BuildKit — see [Honest scope](#honest-scope).

## Usage

```bash
# First build: nothing to compare against yet, but you already get the
# Tier 4 static advice (unpinned base images, broad COPYs, etc.)
dcd build .

# Edit your Dockerfile or source, then build again:
dcd build .
```

```
✗ Cache broke at step 5 of 6 steps — 1 later step rebuilt as a result.

  0
     1  FROM node:20-alpine   miss       3ms
     2  WORKDIR /app          CACHED
     3  COPY package.json .   CACHED
     4  RUN npm install       CACHED
     5  COPY . .              MISS      15ms   ← root cause
     6  RUN npm run build     miss     103ms

  Why step 5 changed
    COPY  —  1 of 2 files changed

      index.js                       1 file   816b4930… → 6126c1ea…

    The files step 5 sends changed, so it rebuilt and so did every step after it
    in stage 0.
```

Other commands:

| Command | What it does |
|---|---|
| `dcd build [context]` | Runs the real build via `docker buildx build`, streams its output live, records what happened, diagnoses against the last successful build. Exits with buildx's own code. |
| `dcd record [context]` | Walks the context and computes the chain hashes without invoking Docker — useful to seed history without a build, or to check what dcd *would* hash. |
| `dcd list [context]` | Shows the recorded history for a series, newest first, and marks which ones are eligible as a baseline. |
| `dcd export [context] -o bundle.json` | Writes a series' history to a portable JSON bundle — see [CI usage](#ci-usage). |
| `dcd import -i bundle.json` | Reads a bundle into the local history store. |

Anything after `--` is forwarded to `docker buildx build` verbatim
(`dcd build . -- --platform linux/arm64 --secret id=npmrc,src=.npmrc`).

Flags on `dcd build`:

- `--json` — machine-readable report instead of the terminal one.
- `-v` / `--verbose` — always show the full per-step table (default: only on a miss).
- `--show-advice` — force the Tier 4 static checks to print even on a full cache hit.
- `--fail-on-waste 30s` — exit nonzero when dcd attributes more than this duration to
  missed cacheable work. Downgrades to a warning (exit 0) on `no_baseline` or
  `cache_unavailable`, so a new branch's first push never fails CI for having no history yet.

## CI usage

A snapshot lives in local history, and CI runners are usually ephemeral —
without restoring history from somewhere, `dcd` is permanently stuck
diagnosing against nothing. `dcd export`/`dcd import` move a series' history
as one JSON bundle, meant to be paired with `actions/cache` (or your CI's
equivalent) keyed on the same series.

A composite GitHub Action does exactly that:

```yaml
- uses: docker/setup-buildx-action@v3

- uses: sibikrish3000/dcd/.github/actions/dcd-build@master  # pin to a released tag once one exists
  with:
    context: .
    file: Dockerfile
    fail-on-waste: 30s
    # cache-from: |
    #   type=gha
    # cache-to: |
    #   type=gha,mode=max
```

It restores the previous run's history bundle via `actions/cache`, imports
it, runs `dcd build`, then exports and saves the updated bundle regardless of
whether the build succeeded — a failed build's evidence is exactly the point,
and is itself worth keeping as history. Under `GITHUB_ACTIONS`, `dcd build`
also writes inline `::error`/`::warning` annotations on the root-cause step
and a full report to the job summary, on top of the terminal output in the
log.

See [`.github/actions/dcd-build/action.yml`](.github/actions/dcd-build/action.yml)
for the full set of inputs (build args, `--cache-from`/`--cache-to`, target,
platform, extra buildx flags).

## How it works, briefly

Every build gets a snapshot: the parsed Dockerfile (after `ARG` expansion),
one content hash per `COPY`/`ADD`'s file set, and a chain hash per step
folding in the previous step's chain plus this step's own inputs — seeded
from the base image's resolved digest. Two snapshots of the same series diff
step-by-step: a step whose own inputs changed is a local cause; a step whose
producer moved is collateral; a stage whose chain is identical yet still
missed is flagged as an unexplained miss rather than guessed at. None of this
reproduces BuildKit's actual cache key — it's a parallel, independent model
built specifically to be diffable and explainable, which is not something a
cache hit/miss boolean can ever be.

## Honest scope

**What `dcd` will tell you:** which step broke your cache, whether that's
your fault (an edited instruction, a changed file) or a moved base image,
whether the miss was even possible to avoid (`--no-cache`, no `--cache-from`
in CI, `mode=min` never writing the intermediate layers you're expecting
back), and — when none of the above explains it — an honest "unexplained
miss" with the raw evidence rather than an invented reason.

**What it deliberately does not do:**

- **It does not reproduce BuildKit's actual cache keys.** dcd's chain hash is
  an independent, parallel model, diffed against its own history — not a
  reimplementation of BuildKit's internal key derivation. The two usually
  agree; when they don't, dcd says "unexplained miss" rather than
  confidently making something up.
- **It never auto-applies a fix that isn't provably safe.** Reordering
  instructions, splitting a `COPY`, pinning a digest — all of these are
  suggestions with a diff attached, never a write. The one exception is
  appending a line to `.dockerignore`, which cannot break a build; even that
  is currently conservative rather than automatic.
- **It doesn't rewrite Dockerfiles, run a daemon, or phone home.** It's a
  local CLI with a local history store (`~/.local/state/dcd`, or
  `XDG_STATE_HOME`) and nothing else.
- **It only supports genuine BuildKit**, reached through
  `docker buildx build` (`docker`, `docker-container`, `kubernetes`, or
  `remote` driver). Podman *hosting* real BuildKit through the
  `docker-container` driver works and is tested against; a bare
  `podman build`/Buildah does not, and isn't a supported target — dcd's whole
  correctness model (content-based chain hashing, `mode=` cache semantics,
  BuildKit mount rules) doesn't describe Buildah's cache, and pretending
  otherwise would just be a second, wrong diagnosis engine wearing the same
  flags. `dcd` checks for this and refuses to run rather than guess.
- **It has no notion of "fix my CI for me."** `--fail-on-waste` is a gate you
  opt into with a number you choose; dcd never picks a threshold for you or
  fails a build on its own judgment.

## Known rough edges

- **[#1](https://github.com/Sibikrish3000/dcd/issues/1)** —
  `dockerignore_gap` doesn't suggest ignoring `.git`, even though a sent
  `.git` directory is one of the most common causes of `COPY . .` busting
  every commit.
- **[#2](https://github.com/Sibikrish3000/dcd/issues/2)** — fileset evidence
  rollup stops at the immediate parent, so deep-sharded trees (like
  `.git/objects/<xx>/`) print as a wall of individual paths instead of one
  rolled-up entry.

## Development

```bash
go build ./...
go vet ./...
go test ./... -count=1
```

Docker-dependent tests are behind a build tag and skipped by default —
`go test -tags docker ./internal/buildctx -run Oracle` verifies dcd's
file-walk still matches what BuildKit actually receives, against a real
builder. See [`CLAUDE.md`](CLAUDE.md) for the full architecture writeup.
