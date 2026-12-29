#!/usr/bin/env python3
"""Stamp a released version and date into CHANGELOG.md's Unreleased section.

Reads everything from the environment, never from argv or from text pasted
into this file by a workflow templating pass:

    VERSION   the release tag, e.g. v0.1.0            (required)
    DATE      ISO date to stamp, e.g. 2026-09-02      (required)
    REPO_URL  https://github.com/owner/repo           (optional, for the link)
    CHANGELOG path to the file                        (optional, default CHANGELOG.md)

This lives in a file rather than in a workflow heredoc for two reasons. The
original was `python3 << 'PYTHON_SCRIPT'` with `${{ github.ref_name }}` pasted
directly into the script body -- GitHub expands `${{ }}` textually before the
shell ever starts, so a tag name containing a double quote closed the string
literal and executed the remainder as Python. `git check-ref-format` accepts
`"`, `` ` `` and `$()` in a tag name, so that was reachable by anyone who can
push a tag. The second reason is plainer: a heredoc cannot be tested, and this
file can -- see TestStampChangelog in scripts/stamp_changelog_test.py.

Exit codes: 0 on success or on a no-op re-run, 1 on any refusal. Failing
loudly is the point; the predecessor swallowed every error it produced.
"""

import os
import re
import sys

# A tag is only ever stamped if it looks like a version. This is defence in
# depth rather than the primary control (the env-var boundary above is that),
# but it also refuses a mistyped tag rather than writing it into the file that
# is supposed to be the project's durable history.
VERSION_RE = re.compile(r"^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$")

UNRELEASED = "## Unreleased"


def fail(msg):
    print(f"stamp-changelog: {msg}", file=sys.stderr)
    sys.exit(1)


def main():
    version = os.environ.get("VERSION", "")
    date = os.environ.get("DATE", "")
    repo_url = os.environ.get("REPO_URL", "").rstrip("/")
    path = os.environ.get("CHANGELOG", "CHANGELOG.md")

    if not VERSION_RE.match(version):
        fail(f"VERSION {version!r} is not a vX.Y.Z tag; refusing to stamp it")
    if not re.match(r"^\d{4}-\d{2}-\d{2}$", date):
        # The predecessor wrote a literal "$DATE" here, because it referenced a
        # shell variable from inside a quoted heredoc where nothing expands.
        fail(f"DATE {date!r} is not YYYY-MM-DD (did it reach the process at all?)")

    try:
        with open(path, encoding="utf-8") as f:
            content = f.read()
    except OSError as e:
        fail(f"cannot read {path}: {e}")

    heading = f"## [{version}]"
    if heading in content:
        # Re-running a release, or re-pushing a tag, must not stamp twice. A
        # second heading would make the file claim the version shipped twice.
        print(f"stamp-changelog: {version} is already stamped in {path}; nothing to do")
        return

    if UNRELEASED not in content:
        fail(f"{path} has no {UNRELEASED!r} section to stamp")

    if repo_url:
        link = f"## [{version}]({repo_url}/releases/tag/{version}) - {date}"
    else:
        # Never emit `## [v0.1.0](v0.1.0)`, which is what the predecessor
        # produced: a relative link to a path that does not exist.
        link = f"## {version} - {date}"

    # Stamp directly below Unreleased: the notes collected there now belong to
    # this version, Unreleased is left empty for the next one, and newer
    # versions sit above older ones. Only the first occurrence is touched.
    content = content.replace(UNRELEASED, f"{UNRELEASED}\n\n{link}", 1)

    try:
        with open(path, "w", encoding="utf-8") as f:
            f.write(content)
    except OSError as e:
        fail(f"cannot write {path}: {e}")

    print(f"stamp-changelog: stamped {version} ({date}) into {path}")


if __name__ == "__main__":
    main()
