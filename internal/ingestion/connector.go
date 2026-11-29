// Package ingestion defines the provider-neutral source connector contract
// (KF-31). A connector discovers changes in an allowlisted scope, fetches an
// immutable version of one object, and reports whether the workspace may
// still share it. It never writes to a source, never executes what it
// fetches, and never follows a URL it was not configured with.
package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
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
// Slack.
type Scope struct {
	SourceID string
	Roots    []string
}

// Change is one observed difference. Version is the immutable provider
// version (a commit SHA, a last-edited time or a message timestamp).
type Change struct {
	SourceID   string
	Location   string
	Version    string
	Kind       ChangeKind
	ObservedAt time.Time
	// ContentID is the provider's identity of the content (a Git blob SHA, a
	// last-edited time). Equal content IDs mean unchanged content, so a
	// rescan does not fetch what it already has. Empty means the version.
	ContentID string
	// Detail is a short safe code such as "renamed-from" or "archived". It
	// never carries content.
	Detail string
}

// ChangePage is one bounded page of changes.
type ChangePage struct {
	Changes []Change
	// Next is the cursor to pass to the following Discover call. Persisting it
	// is the caller's job, and only after the page's effects are committed.
	Next Cursor
	// More is true when Next continues the same scan.
	More bool
	// Full is true when the scan lists every object in scope. The caller may
	// then treat a known object that no page listed as deleted, but only for a
	// provider that sets ListsAll.
	Full bool
	// ListsAll is true when absence from a Full scan proves deletion. It is
	// false for a provider whose listing can have gaps (Slack).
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

// SourceConnector is the provider contract. Implementations are read-only.
type SourceConnector interface {
	Discover(ctx context.Context, scope Scope, cursor Cursor, limit int) (ChangePage, error)
	Fetch(ctx context.Context, ref ImmutableSourceRef) (Snapshot, error)
	Metadata(ctx context.Context, ref SourceRef) (Metadata, error)
	Permissions(ctx context.Context, ref SourceRef) (PermissionState, error)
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
)

// Budget reserves one unit before every outbound HTTP request, including
// pages, retries and redirects. A reservation that fails prevents the call.
type Budget interface {
	Reserve(ctx context.Context) error
}

// CountBudget is an in-memory Budget. Zero or negative limits reserve nothing.
type CountBudget struct {
	Limit int
	used  int
}

// Reserve implements Budget.
func (b *CountBudget) Reserve(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.used >= b.Limit {
		return ErrBudgetExhausted
	}
	b.used++
	return nil
}

// Used is the number of reservations made.
func (b *CountBudget) Used() int { return b.used }

// Sanitize applies the content policy to fetched bytes. Content that contains
// a credential is rejected so it is never stored, hashed into a receipt or
// sent to a model. Other sensitive patterns are redacted. NUL bytes and
// invalid UTF-8 are rejected, and content is only ever treated as data.
func Sanitize(raw []byte, max int) (clean []byte, originalDigest, digest string, err error) {
	if max > 0 && len(raw) > max {
		return nil, "", "", fmt.Errorf("%w: larger than %d bytes", ErrContentRejected, max)
	}
	text := string(raw)
	if strings.ContainsRune(text, 0) || !utf8.Valid(raw) {
		return nil, "", "", fmt.Errorf("%w: not text", ErrContentRejected)
	}
	if len(policy.ScanSecrets("content", text)) != 0 {
		return nil, "", "", fmt.Errorf("%w: credential pattern", ErrContentRejected)
	}
	redacted := policy.Redact(text)
	return []byte(redacted), DigestOf(raw), DigestOf([]byte(redacted)), nil
}

// DigestOf is the canonical content digest.
func DigestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
