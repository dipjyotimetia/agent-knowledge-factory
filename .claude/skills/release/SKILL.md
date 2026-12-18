---
name: release
description: Prepare a tagged release of the factory (the v* tag, changelog, release checklist evidence). Use when asked to cut, prepare or check a release.
---

# Prepare a release

The goal is a release pull request that a person can tag from: a changelog
entry, and the release checklist filled in with evidence that was actually
produced. A person pushes the tag; `.github/workflows/release.yml` builds
from it. Claude does not push tags or create GitHub releases (the usual
forms of both are denied in `.claude/settings.json`), because a published tag cannot be taken
back from the people who pulled it.

1. Read `docs/release-checklist.md`. It is the gate. Copy its unticked tables
   into the pull request body; do not tick the file itself.
2. Since the previous tag (or the first commit), list the merged pull
   requests and confirm a person merged each one. Do not count an open one.
3. Run the commands in its section 4 and record, next to each result, where
   it ran (machine, PostgreSQL and Temporal versions). A skipped test is a
   recorded gap, never a pass. A live Temporal server needs
   `TEMPORAL_ADDRESS`; without one, say the live rows were not run.
4. `git diff <previous-tag> -- migrations/` must show only added files. From
   `v0.1.0` on, files 001 to 008 never change.
5. Move `CHANGELOG.md` "Unreleased" under the new version, and check that it
   names every configuration key, chart value and schema change.
6. Leave every box that needs a person (security review, human merges,
   production decisions, section 5) unticked and say so in the pull request.
