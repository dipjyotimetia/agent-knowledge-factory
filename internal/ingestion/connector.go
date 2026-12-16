// Package ingestion defines the provider-neutral source connector contract
// (source connectors). The contract types live in sdk/go/akfsource so a connector author
// can implement them without importing this module's internals. The aliases
// below are the same types: GitHub, Notion and Slack already implement the
// SDK interface.
//
// A connector discovers changes in an allowlisted scope, fetches an immutable
// version of one object, and reports whether the workspace may still share
// it. It never writes to a source, never executes what it fetches, and never
// follows a URL it was not configured with.
package ingestion

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// Aliases of the SDK contract. Method sets match, so a connector written
// against these names is an akfsource.Connector.
type (
	ChangeKind         = akfsource.ChangeKind
	Cursor             = akfsource.Cursor
	Scope              = akfsource.Scope
	Change             = akfsource.Change
	ChangePage         = akfsource.ChangePage
	SourceRef          = akfsource.SourceRef
	ImmutableSourceRef = akfsource.ImmutableSourceRef
	PermissionStatus   = akfsource.PermissionStatus
	PermissionProof    = akfsource.PermissionProof
	PermissionState    = akfsource.PermissionState
	Metadata           = akfsource.Metadata
	Snapshot           = akfsource.Snapshot
	SourceConnector    = akfsource.Connector
)

// Change kinds.
const (
	ChangeUpsert           = akfsource.ChangeUpsert
	ChangeDelete           = akfsource.ChangeDelete
	ChangePermissionChange = akfsource.ChangePermissionChange
)

// Permission statuses. Unknown is a deny, never an allow.
const (
	PermissionGranted = akfsource.PermissionGranted
	PermissionDenied  = akfsource.PermissionDenied
	PermissionUnknown = akfsource.PermissionUnknown
)

// Permission proofs.
const (
	ProofProvider    = akfsource.ProofProvider
	ProofAttestation = akfsource.ProofAttestation
	ProofNone        = akfsource.ProofNone
)

// Errors shared by connectors. Their text is safe to log and store. These
// are the SDK sentinels, so errors.Is matches either name.
var (
	ErrNotAllowlisted  = akfsource.ErrNotAllowlisted
	ErrNotFound        = akfsource.ErrNotFound
	ErrUnauthorized    = akfsource.ErrUnauthorized
	ErrUnavailable     = akfsource.ErrUnavailable
	ErrRateLimited     = akfsource.ErrRateLimited
	ErrContentRejected = akfsource.ErrContentRejected
	ErrVersionMoved    = akfsource.ErrVersionMoved
	ErrBudgetExhausted = akfsource.ErrBudgetExhausted
	ErrUnpinned        = akfsource.ErrUnpinned
	ErrNoPinnedFetch   = akfsource.ErrNoPinnedFetch
)

// Budget reserves one unit before every outbound HTTP request, including
// pages, retries and redirects. A reservation that fails prevents the call.
// It is the SDK's RequestBudget, so a host budget passes straight through.
type Budget = akfsource.RequestBudget

// Flags a connector sets on a ChangePage. The sync compares them by value and
// stores them, so the strings are stable.
const (
	// FlagTreeTruncated marks a listing that is not the whole tree. The sync
	// never infers a deletion from it.
	FlagTreeTruncated = "tree-truncated"
	// FlagNonFastForward marks a history rewrite that forced a full rescan.
	FlagNonFastForward = "non-fast-forward"
	// FlagDiffTruncated marks a diff too large to trust, replaced by a rescan.
	FlagDiffTruncated = "diff-truncated"
)

// UTCNow returns now(), or the wall clock when now is nil, in UTC. It is the
// clock seam every connector and the source registry share.
func UTCNow(now func() time.Time) time.Time {
	if now != nil {
		return now().UTC()
	}
	return time.Now().UTC()
}

// CountBudget is an in-memory Budget. Zero or negative limits reserve nothing.
// It is safe for concurrent use.
type CountBudget struct {
	Limit int

	mu   sync.Mutex
	used int
}

// Reserve implements Budget.
func (b *CountBudget) Reserve(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used >= b.Limit {
		return ErrBudgetExhausted
	}
	b.used++
	return nil
}

// Used is the number of reservations made.
func (b *CountBudget) Used() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// MapTransportErr maps an error from safehttp.Client to the shared
// sentinels. A rate limit is ErrRateLimited, a policy refusal
// ErrNotAllowlisted, an oversized response ErrContentRejected. Budget
// exhaustion and context errors pass through unchanged. Anything else is
// ErrUnavailable wrapping the cause, which safehttp keeps free of URLs and
// tokens.
func MapTransportErr(err error) error {
	var rl *safehttp.RateLimitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &rl):
		return ErrRateLimited
	case errors.Is(err, safehttp.ErrNotAllowed):
		return fmt.Errorf("%w: %w", ErrNotAllowlisted, err)
	case errors.Is(err, safehttp.ErrTooLarge):
		return fmt.Errorf("%w: response size", ErrContentRejected)
	case errors.Is(err, ErrBudgetExhausted), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// Redacted is the fmt form of a connector configuration that holds a
// resolved credential: the type, the source id and whether a token is set,
// never its value. Configuration types return it from String and GoString
// so %v, %+v and %#v cannot print the token.
func Redacted(typ, sourceID, token string) string {
	state := "unset"
	if token != "" {
		state = "redacted"
	}
	return fmt.Sprintf("%s{SourceID:%q Token:[%s]}", typ, sourceID, state)
}

// MapStatus maps an HTTP status that no connector-specific rule claimed to a
// shared sentinel: 401 and 403 are ErrUnauthorized, 429 is ErrRateLimited,
// and anything else is ErrUnavailable. A 404 is deliberately not mapped to
// ErrNotFound here: whether it means a vanished object or a wrong endpoint is
// the connector's decision, and ErrNotFound can skip an object or, from a
// permission probe, count as a denial. what names the provider call; it must
// not hold a URL or token.
func MapStatus(what string, status int) error {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%s: status %d: %w", what, status, ErrUnauthorized)
	case http.StatusTooManyRequests:
		return fmt.Errorf("%s: %w", what, ErrRateLimited)
	}
	return fmt.Errorf("%s: status %d: %w", what, status, ErrUnavailable)
}

// ClassifyPermission turns the failed probe of a Permissions call into a
// state. err must be non-nil. denied reports whether err is the provider's
// confirmed refusal (a not-found or forbidden answer for this credential).
//
// The order is the contract: a transient or local failure (rate limit,
// budget, cancellation) is returned as an error and is never a denial,
// whatever else it wraps, because two denials in a row purge the source. A
// confirmed refusal is PermissionDenied. Any other ErrUnauthorized is
// returned. Everything else is PermissionUnknown, which also denies.
func ClassifyPermission(state PermissionState, err error, denied bool) (PermissionState, error) {
	switch {
	case errors.Is(err, ErrRateLimited), errors.Is(err, ErrBudgetExhausted),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return state, err
	case denied:
		state.Status, state.Proof, state.Code = PermissionDenied, ProofProvider, "not-found"
		return state, nil
	case errors.Is(err, ErrUnauthorized):
		return state, err
	}
	state.Status, state.Proof, state.Code = PermissionUnknown, ProofNone, "unreachable"
	return state, nil
}

// Sanitize applies the content policy to fetched bytes. Content that contains
// a credential is rejected so it is never stored, hashed into a receipt or
// sent to a model. NUL bytes and invalid UTF-8 are rejected, and content is
// only ever treated as data.
func Sanitize(raw []byte, limit int) (clean []byte, originalDigest, digest string, err error) {
	if limit > 0 && len(raw) > limit {
		return nil, "", "", fmt.Errorf("%w: larger than %d bytes", ErrContentRejected, limit)
	}
	text := string(raw)
	if strings.ContainsRune(text, 0) || !utf8.Valid(raw) {
		return nil, "", "", fmt.Errorf("%w: not text", ErrContentRejected)
	}
	if len(policy.ScanSecrets("content", text)) != 0 {
		return nil, "", "", fmt.Errorf("%w: credential pattern", ErrContentRejected)
	}
	// Anything that matches a secret rule was rejected above, so the content
	// is stored unchanged and both digests describe the same bytes.
	d := DigestOf(raw)
	return raw, d, d, nil
}

// DigestOf is the canonical content digest.
func DigestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
