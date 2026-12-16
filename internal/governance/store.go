// Package governance is the database side of knowledge lifecycle: the
// claim and conflict scan, the review and expiry scheduler, the operator
// withdrawal overlay and its lifting by a remediation release. The pure rules
// are in internal/knowledge/lifecycle and internal/knowledge/claims.
//
// Withdrawal is read by every retrieval path through the database functions
// knowledge_withdrawn and knowledge_lifecycle_ok, in the same statement as the
// read. Source revocation (source connectors) stays the single permission decision for
// sources: this package adds the overlay for a URI and records the transitions,
// and does not decide source access a second time.
package governance

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/claims"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Errors.
var (
	// ErrNoRelease means the workspace has no active release to read.
	ErrNoRelease = errors.New("the workspace has no active release")
	// ErrStale means the active release changed while a scan ran. Nothing was
	// written; run the scan again.
	ErrStale = errors.New("the active release changed during the scan")
	// ErrOperatorRequired means the connection lacks the operator role.
	ErrOperatorRequired = errors.New("withdrawal requires the operator role")
	// ErrInvalid is a malformed URI, reason or filter.
	ErrInvalid = errors.New("invalid lifecycle input")
	// ErrUnknownItem means no release of the workspace has that URI.
	ErrUnknownItem = errors.New("no such knowledge item")
	// ErrNotFound means no such conflict or task in this workspace.
	ErrNotFound = errors.New("not found")
)

// Actors recorded on automatic transitions.
const (
	ActorScan      = "knowledge-scan"
	ActorScheduler = "knowledge-scheduler"
	ActorPromotion = "publication"
)

var (
	reasonRE = regexp.MustCompile(`^[a-z][a-z0-9-]{2,47}$`)
	uriRE    = regexp.MustCompile(`^kb://[A-Za-z0-9._~/@:+%-]{1,490}$`)
	actorRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@:-]{0,127}$`)
)

// ValidURI reports whether s is a knowledge URI.
func ValidURI(s string) bool { return uriRE.MatchString(s) }

// Store is the lifecycle store of one workspace.
type Store struct {
	DB        *postgres.DB
	Workspace string
	Policy    lifecycle.Policy
	// Now is the trusted clock. Nil means the real clock.
	Now func() time.Time
	// Proposer is the optional bounded model that proposes claim tuples. Nil
	// disables it. Its output is a lead and never carries rank.
	Proposer claims.Proposer
	// Vectorizer is the optional embedding pass over claim statements. Nil
	// disables it. A similar pair is escalated and is not a correction.
	Vectorizer claims.Vectorizer
	// SimilarMin is the cosine threshold. Zero uses the default.
	SimilarMin float64
	// ScanLimit bounds the items one Scan or Schedule reads. Zero means
	// MaxScanItems. A run that hits it is reported as truncated.
	ScanLimit int
	// BeforeCommit and AfterLoad are test hooks. AfterLoad runs between a
	// scan's read and its write, BeforeCommit before the write commits.
	BeforeCommit func() error
	AfterLoad    func()
}

func (s Store) limit() int {
	if s.ScanLimit > 0 {
		return s.ScanLimit
	}
	return MaxScanItems
}

func (s Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Event is one lifecycle transition.
type Event struct {
	URI        string
	Kind       string
	From, To   string
	Reason     string
	Actor      string
	ReleaseID  string
	SourceID   string
	Dedupe     string
	Generation int64
}

// recordEvent appends a lifecycle event once per dedupe key.
func recordEvent(ctx context.Context, tx pgx.Tx, workspace, policyVersion string, ev Event) (bool, error) {
	var gen any
	if ev.Generation > 0 {
		gen = ev.Generation
	}
	var dedupe any
	if ev.Dedupe != "" {
		dedupe = ev.Dedupe
	}
	tag, err := tx.Exec(ctx, `INSERT INTO knowledge_lifecycle_events(workspace_id,id,knowledge_uri,event_kind,from_state,to_state,reason_code,actor,release_id,source_id,policy_version,generation,dedupe_key)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,'')::uuid,NULLIF($10,''),$11,$12,$13)
		ON CONFLICT (workspace_id, dedupe_key) WHERE dedupe_key IS NOT NULL DO NOTHING`,
		workspace, uuid.NewString(), ev.URI, ev.Kind, ev.From, ev.To, ev.Reason, ev.Actor, ev.ReleaseID, ev.SourceID, policyVersion, gen, dedupe)
	return err == nil && tag.RowsAffected() == 1, err
}

// wrapErr adds the operation name to a non-nil error and keeps nil as nil.
// Sentinels stay matchable with errors.Is.
func wrapErr(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", op, err)
}
