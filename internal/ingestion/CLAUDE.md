# internal/ingestion

Source connectors (GitHub, Notion, Slack, SharePoint) behind one
provider-neutral contract.

- All outbound HTTP goes through `safehttp`: https to an allowlisted host,
  no cross-origin redirects, no private or metadata addresses, capped bodies,
  and errors with no URL or token. Do not build an `http.Client` that bypasses
  it. See "One outbound path" in `docs/security.md`.
- Connectors read allowlisted content only and never write to the source.
- Fetched documents and scripts are untrusted bytes. Never execute them.
- Credentials are references such as `env:NAME`, never literal values.
- Pinned evidence is read only through the source registry: a connector that
  supports pinned mode implements `akfsource.PinnedFetcher`. Do not add a
  provider switch in `internal/workflows`.
- Tests use `httptest` servers and recorded responses, never the live network.

Test: `go test -count=1 ./internal/ingestion/...` (no database).
