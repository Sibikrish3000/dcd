# Releasing dcd

This document describes how to release dcd as a new version with binaries for all platforms.

## Prerequisites

- All changes committed and pushed to `main` or `master` branch
- All tests passing locally: `make ci-test`
- Version number decided (e.g., `v0.1.0`, following [Semantic Versioning](https://semver.org))

## Release Process

### Step 1: Local verification (optional)

Build release binaries locally to verify everything works:

```bash
# Build binaries for all platforms with version v0.1.0
./scripts/build-releases.sh v0.1.0

# Verify the binaries
dist/dcd-v0.1.0-darwin-amd64 version  # Should print: dcd v0.1.0
dist/dcd-v0.1.0-linux-amd64 version   # (or use the macOS binary on macOS)
```

### Step 2: Create Git tag

Create an annotated tag with a release message:

```bash
git tag -a v0.1.0 -m "Release v0.1.0: [brief description of features/fixes]"
```

Example with more detail:

```bash
git tag -a v0.1.0 -m "Release v0.1.0

- Feature 1: description
- Feature 2: description
- Fix: description
"
```

### Step 3: Push tag to GitHub

This triggers the Release workflow:

```bash
git push origin v0.1.0
```

Or push all tags at once:

```bash
git push origin --tags
```

### Step 4: Monitor release workflow

The GitHub Actions Release workflow will:

1. **Run all tests** on the tagged commit
2. **Build binaries** for all 7 targets (Linux amd64/arm64/386, macOS amd64/arm64, Windows amd64/386)
3. **Create release archives** (tar.gz for Unix, zip for Windows)
4. **Generate GitHub release** with:
   - Binary downloads
   - Checksums for verification
   - Auto-generated release notes
5. **Stamp CHANGELOG.md** with the version and date, pushed to the default
   branch as one bot commit (see the caveat below — the tag itself does not
   contain its own entry)

You can monitor progress at:
```
https://github.com/sibikrish3000/dcd/actions/workflows/release.yml
```

## What the workflow does

### Build stage

For each platform combination:
- Sets Go version to 1.27
- Runs `go test ./...` to verify the tag passes all tests
- Builds binary with:
  ```bash
  GOOS=$OS GOARCH=$ARCH CGO_ENABLED=0 go build \
    -ldflags="-s -w -X github.com/sibikrish3000/dcd/internal/cli.Version=v0.1.0" \
    -o dist/dcd ./cmd/dcd
  ```
  This ensures the `dcd version` command returns the correct version
- Creates archives (tar.gz or zip depending on platform)
- Uploads to workflow artifacts

**The runner is chosen for where the tests are meaningful, not for where the
binary will run.** With `CGO_ENABLED=0` Go cross-compiles every target from
any host, so both Windows binaries are built on `ubuntu-latest`. Building them
on `windows-latest` would run `go test ./...` against NTFS — the exact
environment `test.yml` excludes — and fail the release for a reason the test
matrix already declared out of scope.

### Release stage

- Downloads all built artifacts
- Generates release notes with:
  - Installation instructions
  - Platform matrix (which binaries are available)
  - Checksums for verification
  - Link to CHANGELOG.md
- Creates GitHub Release with all binaries and notes

### CHANGELOG stamping, and what it does *not* do

The `changelog` job runs after the release is published. It stamps
`## [vX.Y.Z](…) - YYYY-MM-DD` above `## Unreleased` on the **default branch**
and pushes that one commit.

**The tag itself therefore does not contain its own CHANGELOG entry.** Anyone
reading `CHANGELOG.md` inside the released tarball, or at the tag, sees the
changes listed under `## Unreleased`. That is inherent to stamping after the
tag exists, not a bug to fix in the job — the only way to have the tag contain
its own entry is to edit and commit `CHANGELOG.md` *before* tagging. If you
want that, do it in step 1 and the job's idempotency guard will make the
post-release run a no-op.

The stamping logic lives in `scripts/stamp-changelog.py` rather than inline in
the workflow, for two reasons worth keeping:

- **It is testable.** `scripts/stamp_changelog_test.py` covers it, runs in
  `make ci-test`, and is mutation-verified. A heredoc inside a YAML block
  scalar cannot be tested at all, which is how its predecessor shipped three
  defects at once.
- **Nothing is interpolated into the script body.** The tag arrives as the
  `VERSION` environment variable. GitHub expands `${{ }}` *textually* before
  the shell starts, so a tag name pasted into a script is live code — and
  `git check-ref-format` accepts `"`, backticks and `$()` in a tag name. The
  script additionally refuses any tag that is not `vX.Y.Z`.

The job fails loudly if the push is rejected (branch protection, say). It is a
separate job from `release`, so its failure cannot be mistaken for a failed
publish — and the previous `git push || true` is gone, because that swallowed
the "not currently on a branch" fatal and reported success on every release
while doing nothing at all.

## Verifying a release

After the workflow completes:

1. Visit [Releases page](https://github.com/sibikrish3000/dcd/releases)
2. Verify the correct version tag is listed
3. Verify binaries are present for all platforms:
   - `dcd-vX.Y.Z-linux-amd64.tar.gz`
   - `dcd-vX.Y.Z-linux-arm64.tar.gz`
   - `dcd-vX.Y.Z-linux-386.tar.gz`
   - `dcd-vX.Y.Z-darwin-amd64.tar.gz`
   - `dcd-vX.Y.Z-darwin-arm64.tar.gz`
   - `dcd-vX.Y.Z-windows-amd64.zip`
   - `dcd-vX.Y.Z-windows-386.zip`

   There is no `darwin-386`: Apple dropped 32-bit and Go removed the target
   in 1.15, so its absence is correct rather than a missing job.

4. Download and test a binary:
   ```bash
   tar xzf dcd-vX.Y.Z-linux-amd64.tar.gz
   ./dcd version    # Should print: dcd vX.Y.Z
   ./dcd build --help  # Should show help text
   ```

## Troubleshooting

### Release workflow failed

Check the workflow logs:
1. Go to GitHub Actions → Release workflow
2. Find the failed run
3. Click on the failed job (e.g., "Build linux-amd64")
4. Check the build logs for error details

Common issues:
- **Test failure**: Fix the code, commit, force-delete the tag, and retry
  ```bash
  git tag -d v0.1.0
  git push origin :refs/tags/v0.1.0
  # Fix code, commit, re-tag, and push again
  ```
- **Binary size larger than expected**: This is normal; Go's static binaries include runtime
- **Version not set in binary**: Check that ldflags path matches the actual variable location

### Undoing a release

If you need to undo a release (incorrect binaries, bad version, etc.):

```bash
# Delete local tag
git tag -d v0.1.0

# Delete remote tag
git push origin --delete v0.1.0

# Delete the GitHub Release
# (via GitHub web UI: go to Releases, click "Delete" on the release)

# Fix code if needed
# Commit, tag again, and push
```

## Version numbering

Follow [Semantic Versioning](https://semver.org):

- **MAJOR.MINOR.PATCH** (e.g., `v1.0.0`, `v0.1.5`)
- **MAJOR**: Breaking changes
- **MINOR**: New features (backward compatible)
- **PATCH**: Bug fixes (backward compatible)

Examples:
- `v0.1.0`: Initial release
- `v0.1.1`: Bug fix
- `v0.2.0`: New feature
- `v1.0.0`: Stable release

## Automation

### Continuous Integration

Every push to `main`/`master` triggers:
- `test.yml`: Tests on Linux and macOS with Go 1.27. Windows is excluded
  deliberately — see the comment in the workflow: dcd's chain hash assumes
  Unix mode bits and forward-slash paths, which NTFS does not provide.

### Continuous Delivery

Every tag matching `v*` triggers:
- `release.yml`: Build, package, and publish release

## Local release testing

To test the release process locally without pushing to GitHub:

```bash
# Simulate what the release workflow does
make ci-test          # Run all checks
./scripts/build-releases.sh v0.1.0  # Build all binaries
dist/dcd-v0.1.0-darwin-amd64 version  # Test binary version
```

## Documentation

After releasing, consider:

1. Updating [CHANGELOG.md](../CHANGELOG.md) with detailed release notes
2. Updating [README.md](../README.md) if major features were added
3. Adding release announcement in project discussions/issues if significant

## Questions?

See [CONTRIBUTING.md](../CONTRIBUTING.md) for general contribution guidelines.
