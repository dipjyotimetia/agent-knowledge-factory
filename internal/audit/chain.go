// Package audit appends hash-chained records. Each row commits to the previous
// row in the same workspace, so a deleted or rewritten event breaks the chain.
//
// Hash versions:
//
//   - legacy: unhashed rows. They have chain_seq 0 and empty hashes, may only
//     precede the first hashed row, and may number at most the legacy_rows of
//     the workspace in audit_chain_genesis. Nothing writes that table, so a
//     workspace has no genesis row and no unhashed row verifies.
//   - 1: unkeyed SHA-256 over prev, id, actor, action, object and details.
//   - 2: SHA-256, or HMAC-SHA256 when hash_key_id names a key, over a
//     length-prefixed encoding that also covers the workspace, chain_seq,
//     request_id, created_at and the key id.
//
// Once a keyed row appears every later row must be keyed. Tail truncation is
// only detectable against an external checkpoint (see Checkpoint).
package audit

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// HashVersion is the version Append writes.
const HashVersion = 2

// Event is one audit record. Details must already be redacted.
type Event struct {
	Actor      string
	RequestID  string
	Action     string
	ObjectType string
	ObjectID   string
	Revision   string
	Details    any
}

// row is one stored audit record in hash form.
type row struct {
	workspace, id, requestID, actor, action, objectType, objectID, revision string
	details                                                                 []byte
	prev, hash, keyID                                                       string
	seq                                                                     int64
	version                                                                 int
	createdAt                                                               time.Time
}

// Append inserts one event and links it to the previous hash.
func Append(ctx context.Context, tx pgx.Tx, workspaceID string, event Event) (string, error) {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "audit:"+workspaceID); err != nil {
		return "", err
	}
	var prev string
	var seq int64
	err := tx.QueryRow(ctx, `
		SELECT event_hash, chain_seq FROM audit_events
		WHERE workspace_id = $1
		ORDER BY chain_seq DESC, created_at DESC
		LIMIT 1
	`, workspaceID).Scan(&prev, &seq)
	if errors.Is(err, pgx.ErrNoRows) {
		prev = ""
	} else if err != nil {
		return "", err
	}
	// The transaction timestamp is what the column default would have stored.
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return "", err
	}
	details, err := canonicalJSON(event.Details)
	if err != nil {
		return "", err
	}
	id := uuid.NewString()
	if event.RequestID == "" {
		event.RequestID = id
	}
	keyID, key := keyring().signing()
	r := row{
		workspace: workspaceID, id: id, requestID: event.RequestID, actor: event.Actor, action: event.Action,
		objectType: event.ObjectType, objectID: event.ObjectID, revision: event.Revision, details: details,
		prev: prev, keyID: keyID, seq: seq + 1, version: HashVersion, createdAt: now.UTC().Truncate(time.Microsecond),
	}
	r.hash = r.compute(key)
	_, err = tx.Exec(ctx, `
		INSERT INTO audit_events (
			id, workspace_id, actor, request_id, action, object_type, object_id, object_revision, details,
			prev_hash, event_hash, chain_seq, created_at, hash_version, hash_key_id
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)
	`, r.id, r.workspace, r.actor, r.requestID, r.action, r.objectType, r.objectID, r.revision, r.details,
		r.prev, r.hash, r.seq, r.createdAt, r.version, r.keyID)
	if err != nil {
		return "", err
	}
	return r.hash, nil
}

// Report summarises a verified chain.
type Report struct {
	Rows       int64  `json:"rows"`
	LegacyRows int64  `json:"legacy_rows"`
	KeyedRows  int64  `json:"keyed_rows"`
	HeadSeq    int64  `json:"head_seq"`
	HeadHash   string `json:"head_hash"`
}

// Verify checks the whole chain of one workspace. See VerifyReport.
func Verify(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	_, err := VerifyReport(ctx, tx, workspaceID)
	return err
}

// VerifyReport checks the whole chain of one workspace. It fails with
// ErrBrokenChain when a hash, link or sequence number does not match, when an
// unhashed row is not a counted legacy row, or when an unkeyed row follows a
// keyed one, and with ErrUnknownKey when a row names a key this process lacks.
func VerifyReport(ctx context.Context, tx pgx.Tx, workspaceID string) (Report, error) {
	var allowedLegacy int64
	err := tx.QueryRow(ctx, `SELECT legacy_rows FROM audit_chain_genesis WHERE workspace_id = $1`, workspaceID).Scan(&allowedLegacy)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Report{}, err
	}
	rows, err := tx.Query(ctx, `
		SELECT id, request_id, actor, action, object_type, object_id, object_revision, details,
		       prev_hash, event_hash, chain_seq, created_at, hash_version, hash_key_id
		FROM audit_events
		WHERE workspace_id = $1
		ORDER BY chain_seq, id
	`, workspaceID)
	if err != nil {
		return Report{}, err
	}
	defer rows.Close()
	var rep Report
	keys := keyring()
	keyed := false
	for rows.Next() {
		r := row{workspace: workspaceID}
		var version int16
		if err := rows.Scan(&r.id, &r.requestID, &r.actor, &r.action, &r.objectType, &r.objectID, &r.revision, &r.details,
			&r.prev, &r.hash, &r.seq, &r.createdAt, &version, &r.keyID); err != nil {
			return Report{}, err
		}
		r.version = int(version)
		rep.Rows++
		if r.hash == "" {
			// Legacy rows come first (chain_seq 0 sorts first), are unlinked,
			// and are bounded by the count recorded when hashing became strict.
			if rep.HeadSeq != 0 || r.seq != 0 || r.prev != "" || r.keyID != "" || rep.LegacyRows >= allowedLegacy {
				return Report{}, broken(r.seq, "unhashed row is not a recorded legacy row")
			}
			rep.LegacyRows++
			continue
		}
		if r.seq != rep.HeadSeq+1 {
			return Report{}, broken(r.seq, "sequence gap")
		}
		if r.prev != rep.HeadHash {
			return Report{}, broken(r.seq, "previous hash does not match")
		}
		var key []byte
		switch {
		case r.version == 1 && r.keyID == "":
		case r.version == 2 && r.keyID == "":
		case r.version == 2:
			k, ok := keys.lookup(r.keyID)
			if !ok {
				return Report{}, fmt.Errorf("%w %q at chain_seq %d", ErrUnknownKey, r.keyID, r.seq)
			}
			key = k
		default:
			return Report{}, broken(r.seq, "unknown hash version")
		}
		if keyed && key == nil {
			return Report{}, broken(r.seq, "unkeyed row after a keyed row")
		}
		canon, err := canonicalJSON(json.RawMessage(r.details))
		if err != nil {
			return Report{}, err
		}
		r.details = canon
		r.createdAt = r.createdAt.UTC()
		if !hmac.Equal([]byte(r.compute(key)), []byte(r.hash)) {
			return Report{}, broken(r.seq, "hash does not match")
		}
		if key != nil {
			keyed = true
			rep.KeyedRows++
		}
		rep.HeadSeq, rep.HeadHash = r.seq, r.hash
	}
	if err := rows.Err(); err != nil {
		return Report{}, err
	}
	return rep, nil
}

func broken(seq int64, why string) error {
	return fmt.Errorf("%w at chain_seq %d: %s", ErrBrokenChain, seq, why)
}

// compute returns the hex hash of r under its version. key is nil for an
// unkeyed row.
func (r row) compute(key []byte) string {
	if r.version == 1 {
		sum := sha256.Sum256([]byte(hashMaterialV1(r.prev, r.id, r.actor, r.action, r.objectType, r.objectID, r.revision, r.details)))
		return hex.EncodeToString(sum[:])
	}
	var h hash.Hash
	if key != nil {
		h = hmac.New(sha256.New, key)
	} else {
		h = sha256.New()
	}
	writeFields(h, "akf-audit/v2", r.workspace, strconv.FormatInt(r.seq, 10), r.id, r.requestID,
		r.createdAt.UTC().Format(timeLayout), r.actor, r.action, r.objectType, r.objectID, r.revision,
		string(r.details), r.prev, r.keyID)
	return hex.EncodeToString(h.Sum(nil))
}

// timeLayout is fixed width with microseconds, the precision PostgreSQL stores.
const timeLayout = "2006-01-02T15:04:05.000000Z"

// writeFields writes each field as <length>:<bytes>\n so no field boundary is
// ambiguous, whatever the field holds.
func writeFields(h hash.Hash, fields ...string) {
	var b strings.Builder
	for _, f := range fields {
		b.WriteString(strconv.Itoa(len(f)))
		b.WriteByte(':')
		b.WriteString(f)
		b.WriteByte('\n')
	}
	_, _ = h.Write([]byte(b.String()))
}

func canonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, err
	}
	return json.Marshal(decoded)
}

func hashMaterialV1(prev, id, actor, action, objectType, objectID, revision string, details []byte) string {
	return prev + "\n" + id + "\n" + actor + "\n" + action + "\n" + objectType + "\n" + objectID + "\n" + revision + "\n" + string(details)
}

// ErrBrokenChain is returned when Verify finds a mismatched audit hash.
var ErrBrokenChain = errors.New("audit hash chain is broken")

// ErrUnknownKey is returned when a row names an HMAC key that is not
// configured. Configure the key (audit.verify_key_refs) and verify again.
var ErrUnknownKey = errors.New("audit hash key is not configured")
