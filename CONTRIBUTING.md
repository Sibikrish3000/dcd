# Contributing to dcd

Thanks for taking an interest! We welcome bug reports, feature suggestions, and pull requests.

## Reporting issues

If you've found a bug:

1. Check the [issues](https://github.com/sibikrish3000/dcd/issues) to see if it's already reported.
2. If not, open a new issue with:
   - A clear description of the problem
   - Steps to reproduce (if applicable)
   - What you expected vs. what happened
   - Your environment (OS, Docker/buildx version, Go version if building from source)

For security issues, see [SECURITY.md](SECURITY.md).

## Suggesting features

Have an idea? Open an issue describing:

- What you want to do and why
- How you'd expect dcd to behave
- Any relevant examples or context

Discussion happens there before implementation.

## Contributing code

### Setup

```bash
export PATH=/opt/homebrew/bin:$PATH  # Go 1.27 is at /opt/homebrew/bin/go
go build ./...
go vet ./...
go test ./... -count=1
```

For Docker-dependent tests (the M1 oracle gate, verifying file walks):

```bash
docker buildx create --name dcd-oracle --driver docker-container --bootstrap
go test -tags docker ./internal/buildctx -run Oracle
```

### Before you start

- Check [issues](https://github.com/sibikrish3000/dcd/issues) to see if someone's already working on it.
- If it's a significant change, open an issue first so we can discuss the approach.
- Read [CLAUDE.md](CLAUDE.md) for the architecture and design constraints — dcd has strong opinions about diagnosis (evidence, no guessing) and about what renderers can and can't do.

### Code style

- Run `gofmt -w internal cmd/dcd` before committing.
- No per-file license headers.
- Tests are table-driven and fixture-driven where possible; mock as little as possible.
- Comments should explain *why*, not *what* (code names say what; comments say why).

### Testing discipline

- **Prove the test is real:** new tests should fail on the original code and pass on the fix.
- **Mutation-verify critical gates:** the project mutation-tests its own test suite. New gates should survive mutation (verify with a targeted `sed` revert).
- **Fixture-driven:** hand-written snapshot pairs are preferred to mocking. See `internal/diff/*_test.go` for examples.

### Commit messages

- One clear statement of what changed and why.
- Reference issues if applicable (`fixes #123`).
- No need for a Co-Authored-By line unless you're collaborating with someone in real-time.

### Pull requests

- Keep the scope focused (one feature or fix per PR).
- Include a clear description of what and why.
- Tests must pass: `go build ./...`, `go vet ./...`, `go test ./... -count=1`.
- No need to update CHANGELOG.md — that's maintained at release time.

## Code of Conduct

Please be respectful. See [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md).

## Questions?

Open an issue or start a discussion. We're here to help.
