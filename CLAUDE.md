# Claude Code

@AGENTS.md

## Claude Code specifics

- `.claude/settings.json` (committed) holds the guardrails that must hold even
  if this file is lost after a compaction: deny rules for destructive Git
  commands, merges, the usual forms of a push to `main` or of a tag push, and
  `.env` reads; a hook that
  runs `gofmt` after each Go edit; and a Stop hook that runs
  `scripts/check.sh` before a cloud session finishes. Claude's file tools are denied
  on that file, the hooks and `scripts/check.sh`, because they decide what
  passes; change them only when a person asks, and say so in the pull request. Personal overrides go in `.claude/settings.local.json`,
  which Git ignores. Start Claude Code from the repository root, or the
  project settings do not load.
- Machine-wide trust (auto mode rules, the sandbox) belongs in
  `~/.claude/settings.json`, not here; `docs/runbooks/local-development.md`
  has a starting point.
- Before changing a subsystem, read its line in `docs/codebase-map.md` and the
  directory's `CLAUDE.md`. When mapping it means reading across many files
  whose contents you will not need afterwards, a read-only subagent can do the
  reading and return the map.
- `/verify` (`.claude/skills/verify`) runs the binaries against a published
  test workspace; `/release` prepares a release pull request.
- Before opening a pull request, give the `reviewer` subagent
  (`.claude/agents/reviewer.md`) the task and the base revision, then check
  its findings against the code yourself. One round.
- If a session shows that a rule here or in a directory `CLAUDE.md` is wrong
  or missing, propose the fix in the same pull request.
