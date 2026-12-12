package akfsource

import (
	"context"
	"errors"
	"time"
)

// ChangeKind is the closed set of observed change kinds.
type ChangeKind string

// Change kinds.
const (
	ChangeUpsert           ChangeKind = "upsert"
	ChangeDelete           ChangeKind = "delete"
	ChangePermissionChange ChangeKind = "permission-change"
)

// Valid reports whether k is a known kind.
func (k ChangeKind) Valid() bool {
	return k == ChangeUpsert || k == ChangeDelete || k == ChangePermissionChange
}

// Cursor is an opaque provider position. It is stored only on the server and
// is never logged, returned by an API or placed in workflow history.
type Cursor string

// Scope is the allowlisted territory of one source. Roots are provider
// specific: path prefixes for GitHub, page IDs for Notion, a channel for
// Slack, a site or library id for SharePoint.
type Scope struct {
	SourceID string
	Roots    []string
}

// Change is one observed difference. Version is the immutable provider
// version (a commit SHA, a last-edited time, a message timestamp or an etag).
type Change struct {
	SourceID   string
	Location   string
	Version    string
	Kind       ChangeKind
	ObservedAt time.Time
	// ContentID is the provider's identity of the content (a Git blob SHA, a
	// last-edited time, an etag). Equal content IDs mean unchanged content, so
	// a rescan does not fetch what it already has. Empty means the version.
	ContentID string
	// Detail is a short safe code such as "renamed-from" or "archived". It
	// never carries content.
	Detail string
	// AuthzTags, when non-nil, is the provider's principal set for this
	// change. Nil means the change carries no ACL claim.
	AuthzTags []string
}

// ChangePage is one bounded page of changes.
type ChangePage struct {
	Changes []Change
	// Next is the cursor to pass to the following Discover call. Persisting it
	// is the caller's job, and only after the page's effects are committed.
	// Use [Checkpoint.Advance].
	Next Cursor
	// More is true when Next continues the same scan.
	More bool
	// Full is true when the scan lists every object in scope. The caller may
	// then treat a known object that no page listed as deleted, but only for a
	// provider that sets ListsAll.
	Full bool
	// ListsAll is true when absence from a Full scan proves deletion. It is
	// false for a provider whose listing can have gaps (Slack), and false for
	// an incremental delta that is not a full enumeration.
	ListsAll bool
	// Flag is a safe code that explains an unusual scan, for example
	// "non-fast-forward".
	Flag string
	// Head is the resolved immutable head the scan observed (a commit SHA).
	Head string
}

// SourceRef names an object without a version.
type SourceRef struct {
	SourceID string
	Location string
}

// ImmutableSourceRef names exactly one version of one object.
type ImmutableSourceRef struct {
	SourceID string
	Location string
	Version  string
}

// PermissionStatus is the outcome of a permission check.
type PermissionStatus string

// Permission statuses. Unknown is a deny, never an allow.
const (
	PermissionGranted PermissionStatus = "granted"
	PermissionDenied  PermissionStatus = "denied"
	PermissionUnknown PermissionStatus = "unknown"
)

// PermissionProof says what supports a granted status.
type PermissionProof string

// Permission proofs.
const (
	ProofProvider    PermissionProof = "provider"
	ProofAttestation PermissionProof = "attestation"
	ProofNone        PermissionProof = "none"
)

// PermissionState is a provider's current answer about access to an object.
type PermissionState struct {
	Status    PermissionStatus
	Proof     PermissionProof
	CheckedAt time.Time
	// Code is a safe reason ("ok", "not-found", "forbidden", "unreachable").
	Code string
	// AuthzTags are workspace-relative principals. Nil means the connector
	// makes no ACL claim and the object stays untagged. An empty non-nil
	// slice means the connector looked and found nobody. Tags are ids, never
	// display names or addresses.
	AuthzTags []string
}

// Metadata is non-content information about an object.
type Metadata struct {
	Location string
	Version  string
	Kind     string
	Size     int64
	Archived bool
	Extra    map[string]string
}

// Snapshot is one immutable version of one object. Digest is the digest of
// the sanitised Content that is stored. OriginalDigest is the digest of the
// bytes as fetched and is set only when policy permits.
type Snapshot struct {
	SourceID       string
	Location       string
	Version        string
	Content        []byte
	Digest         string
	OriginalDigest string
	Metadata       map[string]string
	Classification string
	Permission     PermissionState
	FetchedAt      time.Time
}

// Connector is the provider contract. Implementations are read-only.
// Discover pages with an opaque cursor. Fetch pins one version. Metadata
// does not return a body. Permissions answers access, and unknown is not an
// allow.
type Connector interface {
	Discover(ctx context.Context, scope Scope, cursor Cursor, limit int) (ChangePage, error)
	Fetch(ctx context.Context, ref ImmutableSourceRef) (Snapshot, error)
	Metadata(ctx context.Context, ref SourceRef) (Metadata, error)
	Permissions(ctx context.Context, ref SourceRef) (PermissionState, error)
}

// RequestBudget reserves one unit before every outbound HTTP request,
// including pages, retries and redirects. A reservation that fails prevents
// the call.
type RequestBudget interface {
	Reserve(ctx context.Context) error
}

// Errors shared by connectors. Their text is safe to log and store.
var (
	// ErrNotAllowlisted means the object is outside the configured scope.
	ErrNotAllowlisted = errors.New("source object is not allowlisted")
	// ErrNotFound means the provider reports the object is gone or hidden.
	ErrNotFound = errors.New("source object not found")
	// ErrUnauthorized means the credential was refused.
	ErrUnauthorized = errors.New("source credential was refused")
	// ErrUnavailable means a transient provider or network failure. It is
	// never evidence of deletion.
	ErrUnavailable = errors.New("source provider unavailable")
	// ErrRateLimited means the provider asked the client to stop.
	ErrRateLimited = errors.New("source provider rate limit")
	// ErrContentRejected means policy refused the content. It is never stored.
	ErrContentRejected = errors.New("source content rejected by policy")
	// ErrVersionMoved means the provider no longer serves the requested
	// version (the object changed after discovery). The next scan sees the
	// new version. It is not a deletion.
	ErrVersionMoved = errors.New("source version moved")
	// ErrBudgetExhausted means the request budget is spent.
	ErrBudgetExhausted = errors.New("source request budget exhausted")
	// ErrUnpinned means a snapshot is missing the identity required to store it.
	ErrUnpinned = errors.New("source snapshot is not pinned")
	// ErrNoPinnedFetch means the provider's connector has no pinned fetch
	// ([PinnedFetcher]): its sources run in tracked mode only.
	ErrNoPinnedFetch = errors.New("source provider has no pinned fetch, use mode: tracked")
)
