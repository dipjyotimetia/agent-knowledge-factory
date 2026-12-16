// Package sources is the source registry and the single permission state that
// indexing, serving, evaluation and rollback consult (source connectors). It stores
// provider-neutral snapshots, changes and checkpoints, keeps reverse links
// from published knowledge to the exact sources behind it, and withdraws
// knowledge when a source stops being shareable.
//
// Trust model. The current trust decision is authoritative. An approved Git
// commit does not make old material servable once its source is revoked, and
// nothing here reconstructs revoked content from Git. If the links of the
// active release are incomplete when a source is revoked, the workspace is
// held and retrieval is disabled.
package sources

import (
	"errors"
	"time"
)

// Errors. Messages are safe to return and log.
var (
	// ErrVersionConflict means a version already stored with another digest
	// was fetched again. The stored row is never updated.
	ErrVersionConflict = errors.New("source version conflict: same version, different digest")
	// ErrIdentityChanged means a configured source id now names another
	// provider connection. Use a new id.
	ErrIdentityChanged = errors.New("source identity changed")
	// ErrUnknownSource means the source is not registered in this workspace.
	ErrUnknownSource = errors.New("source is not registered")
	// ErrOperatorRevoked means an operator denied the whole source. A
	// successful provider check does not lift it; only Store.Restore does.
	ErrOperatorRevoked = errors.New("source was revoked by an operator")
	// ErrNotOperatorRevoked means Store.Restore found no operator denial to
	// clear.
	ErrNotOperatorRevoked = errors.New("source is not under an operator revocation")
	// ErrCheckpointMoved means another run advanced the checkpoint first.
	ErrCheckpointMoved = errors.New("source checkpoint moved")
	// ErrNotShareable means the source is not workspace-shareable.
	ErrNotShareable = errors.New("source is not workspace-shareable")
	// ErrDenied means the permission decision is deny.
	ErrDenied = errors.New("source access denied")
)

// Connection is a registered source.
type Connection struct {
	ID               string
	SourceID         string
	Provider         string
	ConnectionRef    string
	Mode             string
	Classification   string
	Shareable        bool
	ShareableUntil   *time.Time
	TTL              time.Duration
	PollInterval     time.Duration
	WithdrawOnDelete bool
	Retired          bool
	Scope            Scope
}

// Scope is the allowlisted territory persisted with a connection. It carries
// no credential.
type Scope struct {
	Owner      string   `json:"owner,omitempty"`
	Repo       string   `json:"repo,omitempty"`
	AllowPaths []string `json:"allow_paths,omitempty"`
	Roots      []string `json:"roots,omitempty"`
	Channel    string   `json:"channel,omitempty"`
	Host       string   `json:"host,omitempty"`
}

// Ref names a source object.
type Ref struct {
	SourceID string
	Location string
	// Version is the revision a resource cited, when it names one.
	Version string
}

// Decision is the permission decision for one source object.
type Decision struct {
	Allowed bool
	// Reason is a stable code: ok, unregistered, not-shareable, attestation-expired,
	// retired, no-check, denied, unknown, expired, deleted.
	Reason string
}
