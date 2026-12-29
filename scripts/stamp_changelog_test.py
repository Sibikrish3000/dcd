#!/usr/bin/env python3
"""Tests for stamp-changelog.py. Run: python3 scripts/stamp_changelog_test.py

Each case corresponds to a defect proven in the predecessor implementation, so
a regression reintroduces a failing test rather than a silent misbehaviour.
"""

import os
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "stamp-changelog.py")

SAMPLE = "# Changelog\n\n## Unreleased\n\n- a change\n"

failures = []


def run(env, content=SAMPLE):
    """Run the script against a temp CHANGELOG, returning (rc, out, err, text)."""
    with tempfile.TemporaryDirectory() as d:
        path = os.path.join(d, "CHANGELOG.md")
        with open(path, "w", encoding="utf-8") as f:
            f.write(content)
        full = {**os.environ, "CHANGELOG": path, **env}
        p = subprocess.run([sys.executable, SCRIPT], env=full,
                           capture_output=True, text=True)
        with open(path, encoding="utf-8") as f:
            return p.returncode, p.stdout, p.stderr, f.read()


def check(name, cond, detail=""):
    if cond:
        print(f"  PASS {name}")
    else:
        print(f"  FAIL {name} {detail}")
        failures.append(name)


OK = {"VERSION": "v0.1.0", "DATE": "2026-09-02",
      "REPO_URL": "https://github.com/o/r"}

print("stamp-changelog tests")

# The date must actually arrive. The predecessor read $DATE from inside a
# quoted heredoc, where nothing expands, and wrote the literal string "$DATE".
rc, out, err, text = run(OK)
check("stamps a real date", rc == 0 and "2026-09-02" in text, repr(text))
check("never writes a literal $DATE", "$DATE" not in text, repr(text))

# The link must resolve. The predecessor emitted [v0.1.0](v0.1.0).
check("link is absolute",
      "(https://github.com/o/r/releases/tag/v0.1.0)" in text, repr(text))
check("Unreleased survives for the next release", "## Unreleased" in text)

# The notes being released must end up under the new version, not stay under
# Unreleased, and newer versions must sit above older ones.
rc, out, err, text = run(
    {**OK, "VERSION": "v0.2.0"},
    content="## Unreleased\n\n- new change\n\n## [v0.1.0](x) - 2026-01-01\n\n- old\n")
marks = [text.find(s) for s in
         ("## Unreleased", "## [v0.2.0]", "- new change", "## [v0.1.0]", "- old")]
check("released notes move under the new version",
      -1 not in marks and marks == sorted(marks), repr(text))

# A tag name is not code. Every one of these is accepted by git
# check-ref-format, and the predecessor pasted them into a Python source line.
for bad in ['v9"+1+"', "v9$(id)", "v9`id`", "v1.0", "not-a-tag", "", "v1.2.3.4"]:
    rc, out, err, text = run({**OK, "VERSION": bad})
    check(f"refuses non-version tag {bad!r}",
          rc == 1 and text == SAMPLE, f"rc={rc} text={text!r}")

# A malformed date is a refusal, not a stamped placeholder.
for bad in ["$DATE", "", "2026-9-2", "yesterday"]:
    rc, out, err, text = run({**OK, "DATE": bad})
    check(f"refuses bad date {bad!r}", rc == 1 and text == SAMPLE, f"rc={rc}")

# Re-running a release must not stamp the same version twice.
stamped = ("# Changelog\n\n## [v0.1.0](https://github.com/o/r/releases/tag/v0.1.0)"
           " - 2026-09-02\n\n## Unreleased\n\n- a change\n")
rc, out, err, text = run(OK, content=stamped)
check("idempotent on re-run", rc == 0 and text == stamped and "already" in out,
      f"rc={rc} out={out!r}")

# A file with no Unreleased section is a loud error, not a silent no-op.
rc, out, err, text = run(OK, content="# Changelog\n\nnothing here\n")
check("errors when there is no Unreleased section", rc == 1 and "Unreleased" in err,
      f"rc={rc} err={err!r}")

# Without REPO_URL the heading degrades to plain text rather than a broken link.
rc, out, err, text = run({"VERSION": "v0.1.0", "DATE": "2026-09-02"})
check("degrades to plain heading with no REPO_URL",
      rc == 0 and "## v0.1.0 - 2026-09-02" in text and "](" not in text, repr(text))

print()
if failures:
    print(f"{len(failures)} FAILED: {', '.join(failures)}")
    sys.exit(1)
print("all stamp-changelog tests passed")
