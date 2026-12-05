# internal/mcpserver

MCP tools over stdio and Streamable HTTP (OAuth 2.1, `remote.go`).

- The MCP surface has no Git write tools and no publication control. Do not
  add either.
- Search, context and get results set `UntrustedContent` and `Notice`. The HTTP
  API (`internal/api/knowledge.go`) and `sdk/go/akf` carry the same marker.
  Change all three together.
- Results come only from the workspace's active release, never from an open
  pull request.

Test: `go test -count=1 ./internal/mcpserver/` (needs PostgreSQL). See
`docs/runbooks/remote-mcp.md`.
