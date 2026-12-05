# examples/banking

Synthetic banking fixtures: fixture knowledge, retrieval and execution corpora,
and recorded evidence. The real `dipjyotimetia/distributed-systems` repository
is a read-only evidence source. Do not change it.

- Everything here is test data. Files under `scripts/` directories are indexed
  as untrusted bytes and must never be executed.
- Keep the data synthetic. Do not add customer data, real account numbers or
  production payloads.
- The corpora feed exact assertions in `internal/demo` and the evaluation gates.
  Run those tests after any change here.

Test: `go test -count=1 ./internal/demo -run '^TestBankingLearningCycle$'` and
`make demo-v2` (both need PostgreSQL). See `README.md` here and
`docs/runbooks/banking-showcase.md`.
