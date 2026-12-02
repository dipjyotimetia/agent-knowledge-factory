// Package ingestion defines the provider-neutral source connector contract
// (KF-31). The contract types live in sdk/go/akfsource so a connector author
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
	"fmt"
	"strings"
	"unicode/utf8"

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
// sent to a model. NUL bytes and invalid UTF-8 are rejected, and content is
// only ever treated as data.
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
