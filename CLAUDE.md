# Claude Code

@AGENTS.md

## Claude Code specifics

- `.claude/settings.json` (committed) runs `gofmt` after each Go edit and
  blocks reads of `.env` files and build output. Personal overrides go in
  `.claude/settings.local.json`, which Git ignores.
- Before changing a subsystem, read `docs/codebase-map.md` and the
  directory's `CLAUDE.md`. When mapping it means reading across many files
  whose contents you will not need afterwards, a read-only subagent can do
  the reading and return the map; for a few files, read them yourself.
- If a session shows that a rule here or in a directory `CLAUDE.md` is wrong
  or missing, propose the fix in the same pull request.
