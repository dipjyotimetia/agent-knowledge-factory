# internal/mcpserver

MCP tools over stdio and Streamable HTTP (OAuth 2.1, `remote.go`).

- The MCP surface has no Git write tools and no publication control. Do not
  add either.
- Search, context, get and list results set `UntrustedContent` and `Notice`.
  Gap status and gap list results set them too, with `domain.GapNotice`, and
  an agent's read of another agent's canonical gap carries no report text.
  A `kb://` resource read carries the same marker in each content's `_meta`
  (`untrusted_content`, `notice`). The HTTP API (`internal/api/knowledge.go`)
  and `sdk/go/akf` carry the same marker. Change all three together.
- Tool errors start with a stable code (`code: message`, or
  `<noun> rejected: code` for a refused input). `sdk/go/akf` parses them in
  `parseToolError` and maps each code to the REST status. Add a new code to
  both. Never put caller input in the text.
- The agent key for gap writes and reads comes from `gaps.AgentKey`. Only
  stdio may pass a fallback.
- Results come only from the workspace's active release, never from an open
  pull request.

Test: `go test -count=1 ./internal/mcpserver/` (needs PostgreSQL). See
`docs/runbooks/remote-mcp.md`.
