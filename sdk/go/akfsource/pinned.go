package akfsource

import "context"

// Pinned is one object a pinned source names, read for an investigation.
// Content is the sanitised bytes and Digest their digest (sha256:<hex>), the
// same bytes and digest Fetch returns for the version. It has no
// classification: what a source is an authority for is operator
// configuration, never the connector's answer.
type Pinned struct {
	Location string
	Version  string
	Digest   string
	Content  []byte
}

// PinnedFetcher is the optional capability of a connector whose source can
// run in pinned mode: it reads the objects the source configuration names
// (HostConfig.Paths) for one investigation, through the same allowlisted,
// budgeted transport as its other reads. A connector without it supports
// tracked mode only, and a pinned source of its provider fails with
// [ErrNoPinnedFetch].
type PinnedFetcher interface {
	// PinnedRequests is the number of requests FetchPinned plans to make.
	// The caller checks it against the request budget before any request
	// leaves the process. Requests past the plan (further pages, retries,
	// redirects) still reserve the budget when they happen.
	PinnedRequests() int
	// FetchPinned reads the configured objects. It performs no write.
	FetchPinned(ctx context.Context) ([]Pinned, error)
}
