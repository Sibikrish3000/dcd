# Security Policy

## Reporting a vulnerability

If you discover a security vulnerability in dcd, **please do not open a public issue**. Instead:

1. Email the maintainers directly with:
   - A description of the vulnerability
   - Steps to reproduce (if applicable)
   - Potential impact
   - Your contact information (so we can follow up)

2. Allow a reasonable time for the maintainers to investigate and prepare a fix before public disclosure.

## Scope

Security issues in dcd's own code are in scope. Vulnerabilities in dependencies (Go libraries) should be reported to those projects directly; you can also report them here and we'll escalate.

## What to expect

- Acknowledgment of your report within 48 hours
- A timeline for a fix or mitigation plan
- Credit for the discovery (if you wish)

## Security practices

- dcd is a local CLI with no network I/O, no daemon, and no telemetry.
- All data is stored locally in `~/.local/state/dcd` or `XDG_STATE_HOME`.
- dcd does not write credentials, secrets, or passwords to logs or snapshots.
  - Build args and other flags are recorded for history, but redacted in snapshots (see `CLAUDE.md`).
  - If a build arg contains a secret (e.g., `--build-arg NPM_TOKEN=...`), it's excluded from the snapshot.
- dcd runs `docker buildx build` directly — it's a transparent wrapper, not a sanitizer. Anything buildx logs, dcd logs.

## Recommendations for users

- Treat the history store (`~/.local/state/dcd`) as sensitive: it contains snapshots of your build context, including source code and file paths.
- If you're running dcd in CI with `dcd export`/`dcd import` and `actions/cache`:
  - The bundle is a JSON file with snapshots of your context and build configuration.
  - Treat it like any other cached build artifact — consider who has access and whether it should be private.
  - On GitHub, `actions/cache` is scoped to the current branch and workflow, so cross-branch leaks are not possible.

## Contact

For security issues, reach out directly rather than opening an issue. Contact information can be found in the repository.
