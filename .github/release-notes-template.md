## What's New in __VERSION__

See [CHANGELOG.md](CHANGELOG.md) for full details.

### Installation

Download a binary for your platform below, extract it, and put `dcd` on your
`PATH`. Or build from source:

```bash
go install github.com/sibikrish3000/dcd/cmd/dcd@__VERSION__
```

### What is dcd?

dcd wraps `docker buildx build`, snapshots every build's cache-relevant inputs,
and on the next build diffs against that snapshot to explain **why** a layer was
not cached — with file-level evidence and root-cause vs. collateral attribution.

BuildKit tells you *that* a step was cached. It never tells you why not.

### Features

- **dcd build** — wrap buildx, record a snapshot, diagnose against the baseline
- **dcd record / list / export / import** — offline history management
- **GitHub Actions composite action** — CI support with `actions/cache`
- **`--fail-on-waste`** — CI gate on wasted build time, with first-run safeguards
- **Multi-root diagnosis** — independent cache misses are reported as separate
  roots, because a build is a DAG rather than one chain
- **Evidence-driven** — every finding carries file-level evidence and a
  confidence level; `advisory` findings never fail CI

### Requirements

A BuildKit-backed `docker buildx`. dcd refuses to run rather than guess if it
cannot confirm the builder is genuine BuildKit.

### Supported platforms

| OS | Architectures |
|---|---|
| Linux | amd64 (x64), arm64, 386 (x86 32-bit) |
| macOS | amd64 (Intel), arm64 (Apple Silicon) |
| Windows | amd64 (x64), 386 (x86 32-bit) |

There is no macOS 386 build: Apple dropped 32-bit support and Go removed the
target in 1.15.
