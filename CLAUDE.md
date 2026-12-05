# Claude Code

@AGENTS.md

## Claude Code specifics

- `.claude/settings.json` (committed) runs `gofmt` after each Go edit and
  blocks reads of `.env` files and build output. Personal overrides go in
  `.claude/settings.local.json`, which Git ignores.
- To understand a subsystem before you change it, have a read-only subagent
  map it with `docs/codebase-map.md` and the directory's `CLAUDE.md`, then
  make the edit in the main session.
- If a session shows that a rule here or in a directory `CLAUDE.md` is wrong
  or missing, propose the fix in the same pull request.
