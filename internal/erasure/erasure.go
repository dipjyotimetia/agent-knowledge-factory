// Package erasure removes a data subject's or a takedown target's content from
// operational state, records a ledger row that holds a salted digest of the
// target (never the value), and reports what still quotes it in Git.
//
// It is an operator capability: every entry point requires the akf_operator
// database role and refuses a workspace under a legal hold. Git is the source
// of truth for approved knowledge and is never written here. The report lists
// the knowledge items and paths that still quote the target, so a human can
// open a pull request or run the manual history-rewrite procedure in
// docs/runbooks/erasure.md.
package erasure

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/experience"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Target kinds, as stored in erasure_requests.kind.
const (
	KindSourceObject = "source-object"
	KindTerm         = "term"
)

// Limits. A term shorter than MinTermRunes would match too much to be a
// targeted erasure. An erasure that touches more than MaxRowsPerTable rows of
// one table is refused as too broad and changes nothing.
const (
	MinTermRunes    = 4
	MaxTermBytes    = 200
	MaxRowsPerTable = 10000
)

var (
	// ErrInput is an invalid erasure request.
	ErrInput = errors.New("invalid erasure request")
	// ErrTooBroad refuses an erasure that matches too many rows.
	ErrTooBroad = errors.New("erasure matches too many rows: narrow the target")
	errDryRun   = errors.New("erasure: dry run")
	reasonCode  = regexp.MustCompile(`^[a-z][a-z0-9-]{2,47}$`)
)

// Request names exactly one target: a source object (SourceID and Location)
// or a free-text Term.
type Request struct {
	SourceID, Location string
	Term               string
	Reason             string
	Actor              string
	// DryRun computes the report and changes nothing.
	DryRun bool
}

// Quote is a knowledge item that still contains or cites the target.
type Quote struct {
	URI    string `json:"uri"`
	Path   string `json:"path"`
	GitSHA string `json:"git_sha"`
	Active bool   `json:"active"`
}

// Report is the outcome of one erasure. It never contains the target value.
type Report struct {
	ID           string           `json:"id"`
	Kind         string           `json:"kind"`
	TargetDigest string           `json:"target_digest"`
	DryRun       bool             `json:"dry_run"`
	Counts       map[string]int64 `json:"counts"`
	// Quoting are items in retained releases that still quote the target.
	Quoting []Quote `json:"quoting"`
	// ReviewRecords counts review and derived rows (proposals, gaps, curator
	// decisions, claim conflicts, learning and procedure candidates, feedback
	// classification notes) that contain a term. They are kept as the review
	// record and listed so a human can decide on them.
	ReviewRecords map[string]int64 `json:"review_records,omitempty"`
	// Notice says what erasure cannot remove by itself. It holds no value.
	Notice string `json:"notice,omitempty"`
}

// ServedNotice is the report notice of a term erasure whose target is still
// quoted by an active item. Search serves Git content, so lexical search keeps
// returning the text until a Git change that removes it is published. The
// erased section digests stay in the ledger, and the re-embed pass never sends
// them to an embedding provider again.
const ServedNotice = "the active release still quotes the term: search serves that text until a Git change that removes it is published; " +
	"its section embeddings are deleted and will not be recreated"

// targets are the row keys an erasure touched, by table. Ids and digests only.
type targets map[string][]string

func (r Request) validate() (kind, value string, err error) {
	if !reasonCode.MatchString(r.Reason) {
		return "", "", fmt.Errorf("%w: reason must match %s", ErrInput, reasonCode)
	}
	if r.Actor == "" || len(r.Actor) > 128 {
		return "", "", fmt.Errorf("%w: the operator actor is required", ErrInput)
	}
	term := strings.TrimSpace(r.Term)
	source := r.SourceID != "" || r.Location != ""
	switch {
	case source && term != "":
		return "", "", fmt.Errorf("%w: name a source object or a term, not both", ErrInput)
	case source:
		if r.SourceID == "" || r.Location == "" || len(r.Location) > 1000 || strings.ContainsRune(r.SourceID+r.Location, 0x1f) {
			return "", "", fmt.Errorf("%w: a source object needs --source-id and --location", ErrInput)
		}
		return KindSourceObject, r.SourceID + "\x1f" + r.Location, nil
	case term != "":
		if utf8.RuneCountInString(term) < MinTermRunes || len(term) > MaxTermBytes || !utf8.ValidString(term) {
			return "", "", fmt.Errorf("%w: a term must be %d to %d bytes of text", ErrInput, MinTermRunes, MaxTermBytes)
		}
		return KindTerm, term, nil
	}
	return "", "", fmt.Errorf("%w: name a source object or a term", ErrInput)
}

// digestOf is hex(sha256(salt || kind || 0x1f || value)). A term is compared
// lower-cased, as it is matched. The SQL in sourceByDigest computes the same.
func digestOf(salt, kind, value string) string {
	if kind == KindTerm {
		value = strings.ToLower(value)
	}
	sum := sha256.Sum256([]byte(salt + kind + "\x1f" + value))
	return hex.EncodeToString(sum[:])
}

func newSalt() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Apply erases one target in a single transaction under the operator role.
func Apply(ctx context.Context, db *postgres.DB, workspace string, req Request) (Report, error) {
	kind, value, err := req.validate()
	if err != nil {
		return Report{}, err
	}
	salt, err := newSalt()
	if err != nil {
		return Report{}, err
	}
	rep := Report{ID: uuid.NewString(), Kind: kind, TargetDigest: digestOf(salt, kind, value), DryRun: req.DryRun, Counts: map[string]int64{}}
	err = db.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockForErasure(ctx, tx, workspace); err != nil {
			return err
		}
		found := targets{}
		var err error
		if kind == KindTerm {
			err = eraseTerm(ctx, tx, workspace, strings.TrimSpace(req.Term), found, &rep)
		} else {
			err = eraseSource(ctx, tx, workspace, req, found, &rep)
		}
		if err != nil {
			return err
		}
		if req.DryRun {
			return errDryRun
		}
		if _, err := tx.Exec(ctx, `INSERT INTO erasure_requests(workspace_id,id,kind,target_salt,target_digest,reason_code,actor,targets,counts)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, workspace, rep.ID, kind, salt, rep.TargetDigest, req.Reason, req.Actor, found, ledgerCounts(rep)); err != nil {
			return err
		}
		_, err = audit.Append(ctx, tx, workspace, audit.Event{Actor: req.Actor, Action: "erasure-applied", ObjectType: "erasure", ObjectID: rep.ID,
			Details: map[string]any{"kind": kind, "reason": req.Reason, "target_digest": rep.TargetDigest, "counts": rep.Counts, "quoting_items": len(rep.Quoting)}})
		return err
	})
	if errors.Is(err, errDryRun) {
		err = nil
	}
	return rep, err
}

func ledgerCounts(rep Report) map[string]any {
	out := map[string]any{}
	for k, v := range rep.Counts {
		out[k] = v
	}
	out["quoting_items"] = len(rep.Quoting)
	return out
}

func lockForErasure(ctx context.Context, tx pgx.Tx, workspace string) error {
	if err := postgres.RequireOperatorTx(ctx, tx); err != nil {
		return err
	}
	var held bool
	if err := tx.QueryRow(ctx, `SELECT legal_hold FROM workspaces WHERE id=$1 FOR UPDATE`, workspace).Scan(&held); err != nil {
		return err
	}
	if held {
		return postgres.ErrLegalHold
	}
	return nil
}

// collect runs a key query and refuses an overly broad match.
func collect(ctx context.Context, tx pgx.Tx, found targets, table, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	if len(keys) > MaxRowsPerTable {
		return nil, fmt.Errorf("%w (%s)", ErrTooBroad, table)
	}
	if len(keys) > 0 {
		found[table] = append(found[table], keys...)
		slices.Sort(found[table])
	}
	return keys, nil
}

const termMatch = `strpos(lower(%s), lower($2)) > 0`

func match(column string) string { return fmt.Sprintf(termMatch, column) }

// metadataMatch matches the term in the string and number values of an
// item's metadata, never its key names or JSON syntax, and on the values as
// stored rather than JSON-escaped, like eventMatch for event attributes.
const metadataMatch = `EXISTS (SELECT 1 FROM jsonb_path_query(ki.metadata, 'strict $.**') AS v
	WHERE jsonb_typeof(v) IN ('string','number') AND strpos(lower(v #>> '{}'), lower($2)) > 0)`

// eventMatch matches an experience event's correction text or the value of
// one of its attributes. Attributes are a flat JSON object with a fixed set
// of names, so the names are not matched: a term such as "model" would
// otherwise match nearly every event.
func eventMatch(alias string) string {
	return match(alias+".correction_text") + ` OR EXISTS (SELECT 1 FROM jsonb_each_text(` + alias + `.attributes) a WHERE ` + match("a.value") + `)`
}

func eraseTerm(ctx context.Context, tx pgx.Tx, ws, term string, found targets, rep *Report) error {
	queries := []struct{ table, sql string }{
		{"source_snapshots", `SELECT id::text FROM source_snapshots WHERE workspace_id=$1 AND content<>'' AND ` + match("content")},
		{"query_logs", `SELECT id::text FROM query_logs WHERE workspace_id=$1 AND ` + match("query_redacted")},
		{"curator_payloads", `SELECT attempt_id::text||':'||seq::text FROM curator_payloads WHERE workspace_id=$1 AND ` + match("payload::text")},
		{"trace_records", `SELECT id::text FROM trace_records WHERE workspace_id=$1 AND ` + match("sanitised_payload::text")},
		{"feedback", `SELECT id::text FROM feedback WHERE workspace_id=$1 AND observation<>'' AND ` + match("observation")},
		{"experience_events", `SELECT e.id::text FROM experience_events e WHERE e.workspace_id=$1 AND (` + eventMatch("e") + `)`},
		// A run summary copies the run's start and completion attributes. It
		// is reduced again from the scrubbed events, or scrubbed in place when
		// no event of the run is left. run_id is unique in a workspace.
		{"experience_run_summaries", `SELECT s.run_id FROM experience_run_summaries s WHERE s.workspace_id=$1 AND (` +
			match("s.agent_version") + ` OR ` + match("s.model") + ` OR ` + match("s.tool_config_version") + ` OR ` +
			match("s.active_revision") + ` OR ` + match("coalesce(s.check_ref,'')") + ` OR EXISTS (SELECT 1 FROM experience_events e
			WHERE (e.workspace_id, e.actor_id, e.run_id)=(s.workspace_id, s.actor_id, s.run_id) AND (` + eventMatch("e") + `)))`},
		{"embeddings", `SELECT DISTINCT body_digest FROM knowledge_sections WHERE workspace_id=$1 AND ` + match("body")},
		// Claims are derived from served knowledge and rebuilt by the next
		// governance scan, so a matching row is deleted rather than kept.
		{"knowledge_claims", `SELECT release_id::text||':'||id::text FROM knowledge_claims WHERE workspace_id=$1 AND (` +
			match("entity") + ` OR ` + match("normalized_value") + `)`},
	}
	for _, q := range queries {
		if _, err := collect(ctx, tx, found, q.table, q.sql, ws, term); err != nil {
			return err
		}
	}
	if err := purge(ctx, tx, ws, found, rep.Counts); err != nil {
		return err
	}
	// An item quotes the term when its title, description, body, URI, path
	// or indexed metadata holds it. Metadata is the part of the frontmatter
	// the index keeps: aliases, which search matches as a name, and the
	// typed contract, sources and lifecycle statements an agent is handed
	// with a result.
	quotes, err := quoting(ctx, tx, `SELECT DISTINCT ki.uri, ki.path, ki.git_sha, ki.git_sha=w.published_sha FROM knowledge_items ki JOIN workspaces w ON w.id=ki.workspace_id
		WHERE ki.workspace_id=$1 AND ki.git_sha NOT LIKE 'candidate:%' AND (`+match("ki.body")+` OR `+match("ki.title")+` OR `+match("ki.description")+` OR `+match("ki.uri")+` OR `+match("ki.path")+` OR `+metadataMatch+`)
		ORDER BY 4 DESC, 3, 2`, ws, term)
	if err != nil {
		return err
	}
	rep.Quoting = quotes
	for _, q := range quotes {
		if q.Active {
			rep.Notice = ServedNotice
			break
		}
	}
	rep.ReviewRecords = map[string]int64{}
	for table, sql := range map[string]string{
		"proposals":         `SELECT count(*) FROM proposals WHERE workspace_id=$1 AND (` + match("diff") + ` OR ` + match("edits::text") + `)`,
		"gap_reports":       `SELECT count(*) FROM gap_reports WHERE workspace_id=$1 AND (` + match("summary") + ` OR ` + match("observed") + ` OR ` + match("expected") + ` OR ` + match("suggested_edit::text") + `)`,
		"curator_decisions": `SELECT count(*) FROM curator_decisions WHERE workspace_id=$1 AND (` + match("summary") + ` OR ` + match("claims::text") + `)`,
		"claim_conflicts":   `SELECT count(*) FROM claim_conflicts WHERE workspace_id=$1 AND ` + match("entity"),
		"learning_candidates": `SELECT count(*) FROM learning_candidates WHERE workspace_id=$1 AND (` + match("entity") + ` OR ` +
			match("coalesce(dismiss_note,'')") + `)`,
		"procedure_candidates": `SELECT count(*) FROM procedure_candidates WHERE workspace_id=$1 AND (` + match("steps::text") + ` OR ` +
			match("array_to_string(entities, chr(31))") + `)`,
		"feedback_classifications": `SELECT count(*) FROM feedback_classifications WHERE workspace_id=$1 AND note<>'' AND ` + match("note"),
	} {
		var n int64
		if err := tx.QueryRow(ctx, sql, ws, term).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			rep.ReviewRecords[table] = n
		}
	}
	return nil
}

func eraseSource(ctx context.Context, tx pgx.Tx, ws string, req Request, found targets, rep *Report) error {
	snapshots, err := collect(ctx, tx, found, "source_snapshots", `SELECT id::text FROM source_snapshots WHERE workspace_id=$1 AND source_id=$2 AND location=$3`, ws, req.SourceID, req.Location)
	if err != nil {
		return err
	}
	if _, err := collect(ctx, tx, found, "embeddings", `SELECT DISTINCT s.body_digest FROM knowledge_sections s
		JOIN knowledge_items ki ON (ki.workspace_id, ki.id)=(s.workspace_id, s.knowledge_item_id)
		WHERE s.workspace_id=$1 AND ki.uri IN (SELECT knowledge_uri FROM knowledge_source_links WHERE workspace_id=$1 AND source_id=$2 AND location=$3)`,
		ws, req.SourceID, req.Location); err != nil {
		return err
	}
	if _, err := collect(ctx, tx, found, "curator_payloads", `SELECT DISTINCT p.attempt_id::text||':'||p.seq::text FROM curator_payloads p
		JOIN attempt_evidence e ON (e.workspace_id, e.attempt_id)=(p.workspace_id, p.attempt_id)
		WHERE p.workspace_id=$1 AND e.snapshot_id::text = ANY($2::text[])`, ws, snapshots); err != nil {
		return err
	}
	// The source decision: the object's links are revoked for every release,
	// the object is remembered as revoked, the generation moves and retained
	// bodies are purged. A revocation is permanent and audited by itself.
	res, err := sources.RevokeTx(ctx, tx, ws, sources.RevokeRequest{SourceID: req.SourceID, Location: req.Location, Kind: sources.KindOperator,
		Reason: req.Reason, Actor: req.Actor, Purge: true})
	if err != nil {
		return err
	}
	rep.Counts["revoked_items"] = int64(res.AffectedItems)
	if err := purge(ctx, tx, ws, found, rep.Counts); err != nil {
		return err
	}
	quotes, err := quoting(ctx, tx, `SELECT DISTINCT ki.uri, ki.path, ki.git_sha, ki.git_sha=w.published_sha FROM knowledge_items ki
		JOIN workspaces w ON w.id=ki.workspace_id
		JOIN knowledge_source_links l ON l.workspace_id=ki.workspace_id AND l.knowledge_uri=ki.uri
		JOIN knowledge_releases r ON (r.workspace_id, r.id)=(l.workspace_id, l.release_id) AND r.git_sha=ki.git_sha
		WHERE ki.workspace_id=$1 AND l.source_id=$2 AND l.location=$3 ORDER BY 4 DESC, 3, 2`, ws, req.SourceID, req.Location)
	if err != nil {
		return err
	}
	rep.Quoting = quotes
	return nil
}

// purge removes or scrubs the rows named in found. It is idempotent, so a
// re-apply after a backup restore runs the same statements.
func purge(ctx context.Context, tx pgx.Tx, ws string, found targets, counts map[string]int64) error {
	statements := []struct{ table, sql string }{
		{"source_snapshots", `UPDATE source_snapshots SET content='', purged_at=coalesce(purged_at, clock_timestamp()),
			purge_reason=CASE WHEN purged_at IS NULL THEN 'erasure' ELSE purge_reason END
			WHERE workspace_id=$1 AND id::text = ANY($2::text[]) AND (content<>'' OR purged_at IS NULL)`},
		{"query_logs", `DELETE FROM query_logs WHERE workspace_id=$1 AND id::text = ANY($2::text[])`},
		{"curator_payloads", `DELETE FROM curator_payloads WHERE workspace_id=$1 AND attempt_id::text||':'||seq::text = ANY($2::text[])`},
		{"trace_records", `DELETE FROM trace_records WHERE workspace_id=$1 AND id::text = ANY($2::text[])`},
		{"feedback", `UPDATE feedback SET observation='', content_removed_at=coalesce(content_removed_at, clock_timestamp())
			WHERE workspace_id=$1 AND id::text = ANY($2::text[]) AND observation<>''`},
		// The event stays, so event and correction counts still match it; its
		// free text and attributes are removed. Only the operator role may
		// UPDATE it. The run summaries are reduced again after this loop.
		{"experience_events", `UPDATE experience_events SET correction_text=NULL, attributes='{}'::jsonb
			WHERE workspace_id=$1 AND id::text = ANY($2::text[]) AND (correction_text IS NOT NULL OR attributes<>'{}'::jsonb)`},
		{"knowledge_claims", `DELETE FROM knowledge_claims WHERE workspace_id=$1 AND release_id::text||':'||id::text = ANY($2::text[])`},
	}
	for _, s := range statements {
		keys := found[s.table]
		if len(keys) == 0 {
			continue
		}
		tag, err := tx.Exec(ctx, s.sql, ws, keys)
		if err != nil {
			return fmt.Errorf("erase %s: %w", s.table, err)
		}
		counts[s.table] += tag.RowsAffected()
	}
	if err := scrubSummaries(ctx, tx, ws, found["experience_run_summaries"], counts); err != nil {
		return fmt.Errorf("erase experience_run_summaries: %w", err)
	}
	if keys := found["source_snapshots"]; len(keys) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE evidence_links SET verification_state='rejected' WHERE workspace_id=$1 AND snapshot_id::text = ANY($2::text[])
			AND verification_state<>'rejected'`, ws, keys); err != nil {
			return err
		}
	}
	n, err := index.DeleteEmbeddingsTx(ctx, tx, ws, found["embeddings"])
	if err != nil {
		return err
	}
	counts["embeddings"] += n
	return nil
}

// scrubSummaries reduces each named run again from its events, after the
// events were scrubbed, so the summary no longer carries an erased attribute
// and a later reduction of the run gives the same result. A summary whose run
// has no event left is scrubbed in place to the reducer's absent values:
// "unknown" start attributes, no check reference, and the agent-reported
// outcome in place of an independent check. Only summaries that changed are
// counted, so a re-apply counts what it removed again.
func scrubSummaries(ctx context.Context, tx pgx.Tx, ws string, runs []string, counts map[string]int64) error {
	const content = `(to_jsonb(s) - 'updated_at' - 'reducer_version')::text`
	now := time.Now().UTC()
	for _, run := range runs {
		var actor, before string
		err := tx.QueryRow(ctx, `SELECT s.actor_id, `+content+` FROM experience_run_summaries s WHERE s.workspace_id=$1 AND s.run_id=$2`,
			ws, run).Scan(&actor, &before)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if err := experience.ReduceRunTx(ctx, tx, ws, actor, run, now); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE experience_run_summaries s SET agent_version=$3, model=$3, tool_config_version=$3, active_revision=$3,
			check_ref=NULL,
			outcome=CASE WHEN outcome_source='independent_check' THEN reported_outcome ELSE outcome END,
			outcome_source=CASE WHEN outcome_source<>'independent_check' THEN outcome_source
				WHEN reported_outcome<>'unknown' THEN 'agent_reported' ELSE 'none' END,
			updated_at=clock_timestamp()
			WHERE s.workspace_id=$1 AND s.run_id=$2 AND NOT EXISTS (SELECT 1 FROM experience_events e
				WHERE (e.workspace_id, e.actor_id, e.run_id)=(s.workspace_id, s.actor_id, s.run_id))`, ws, run, experience.Unknown); err != nil {
			return err
		}
		var changed bool
		if err := tx.QueryRow(ctx, `SELECT `+content+` IS DISTINCT FROM $3 FROM experience_run_summaries s WHERE s.workspace_id=$1 AND s.run_id=$2`,
			ws, run, before).Scan(&changed); err != nil {
			return err
		}
		if changed {
			counts["experience_run_summaries"]++
		}
	}
	return nil
}

func quoting(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]Quote, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Quote, error) {
		var q Quote
		err := row.Scan(&q.URI, &q.Path, &q.GitSHA, &q.Active)
		return q, err
	})
}

// Entry is one exported ledger row. It holds no target value.
type Entry struct {
	ID           string              `json:"id"`
	Kind         string              `json:"kind"`
	TargetSalt   string              `json:"target_salt"`
	TargetDigest string              `json:"target_digest"`
	Reason       string              `json:"reason"`
	Actor        string              `json:"actor"`
	Targets      map[string][]string `json:"targets"`
	Counts       map[string]any      `json:"counts"`
	CreatedAt    time.Time           `json:"created_at"`
}

// Export returns the workspace ledger, oldest first. It needs the operator
// role, because the row keys are the map of what was erased.
func Export(ctx context.Context, db *postgres.DB, workspace string) ([]Entry, error) {
	var out []Entry
	err := db.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := postgres.RequireOperatorTx(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id::text,kind,target_salt,target_digest,reason_code,actor,targets,counts,created_at
			FROM erasure_requests WHERE workspace_id=$1 ORDER BY created_at, id`, workspace)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) {
			var e Entry
			err := row.Scan(&e.ID, &e.Kind, &e.TargetSalt, &e.TargetDigest, &e.Reason, &e.Actor, &e.Targets, &e.Counts, &e.CreatedAt)
			return e, err
		})
		return err
	})
	return out, err
}

var (
	hexDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
	hexSalt   = regexp.MustCompile(`^[a-f0-9]{32}$`)
)

func (e Entry) validate() error {
	if _, err := uuid.Parse(e.ID); err != nil {
		return fmt.Errorf("%w: ledger entry id", ErrInput)
	}
	if (e.Kind != KindSourceObject && e.Kind != KindTerm) || !hexSalt.MatchString(e.TargetSalt) || !hexDigest.MatchString(e.TargetDigest) ||
		!reasonCode.MatchString(e.Reason) || e.Actor == "" || len(e.Actor) > 128 {
		return fmt.Errorf("%w: ledger entry %s", ErrInput, e.ID)
	}
	for table, keys := range e.Targets {
		if len(keys) > MaxRowsPerTable {
			return fmt.Errorf("%w: ledger entry %s has too many %s keys", ErrInput, e.ID, table)
		}
	}
	return nil
}

// ReapplyResult counts what a re-apply removed again.
type ReapplyResult struct {
	Entries  int              `json:"entries"`
	Inserted int              `json:"inserted"`
	Revoked  int              `json:"revoked"`
	Counts   map[string]int64 `json:"counts"`
}

// Reapply re-runs exported ledger entries, for example after a database is
// restored from a backup taken before an erasure. Each entry is inserted if
// the restored ledger lacks it, its recorded row keys are purged again, and a
// source-object entry re-revokes the object whose salted digest matches. It
// runs in one transaction under the operator role and is idempotent.
func Reapply(ctx context.Context, db *postgres.DB, workspace, actor string, entries []Entry) (ReapplyResult, error) {
	res := ReapplyResult{Entries: len(entries), Counts: map[string]int64{}}
	if actor == "" {
		return res, fmt.Errorf("%w: the operator actor is required", ErrInput)
	}
	for _, e := range entries {
		if err := e.validate(); err != nil {
			return res, err
		}
	}
	err := db.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockForErasure(ctx, tx, workspace); err != nil {
			return err
		}
		for _, e := range entries {
			if e.Targets == nil {
				e.Targets = map[string][]string{}
			}
			if e.Counts == nil {
				e.Counts = map[string]any{}
			}
			tag, err := tx.Exec(ctx, `INSERT INTO erasure_requests(workspace_id,id,kind,target_salt,target_digest,reason_code,actor,targets,counts,created_at)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT (workspace_id,id) DO NOTHING`,
				workspace, e.ID, e.Kind, e.TargetSalt, e.TargetDigest, e.Reason, e.Actor, e.Targets, e.Counts, e.CreatedAt)
			if err != nil {
				return err
			}
			res.Inserted += int(tag.RowsAffected())
			if e.Kind == KindSourceObject {
				revoked, err := rerevoke(ctx, tx, workspace, actor, e)
				if err != nil {
					return err
				}
				if revoked {
					res.Revoked++
				}
			}
			// A backup older than the events' expiry restores events the
			// erasure never saw, so the ledger does not name them. The term
			// is not stored, so every event of a listed run is scrubbed before
			// purge reduces the run again; otherwise they rebuild the term.
			if runs := e.Targets["experience_run_summaries"]; len(runs) > 0 {
				tag, err := tx.Exec(ctx, `UPDATE experience_events SET correction_text=NULL, attributes='{}'::jsonb
					WHERE workspace_id=$1 AND run_id = ANY($2::text[]) AND (correction_text IS NOT NULL OR attributes<>'{}'::jsonb)`, workspace, runs)
				if err != nil {
					return fmt.Errorf("erase experience_events: %w", err)
				}
				res.Counts["experience_events"] += tag.RowsAffected()
			}
			if err := purge(ctx, tx, workspace, targets(e.Targets), res.Counts); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE erasure_requests SET reapplied_at=clock_timestamp() WHERE workspace_id=$1 AND id=$2`, workspace, e.ID); err != nil {
				return err
			}
		}
		_, err := audit.Append(ctx, tx, workspace, audit.Event{Actor: actor, Action: "erasure-reapplied", ObjectType: "erasure",
			Details: map[string]any{"entries": res.Entries, "inserted": res.Inserted, "revoked": res.Revoked, "counts": res.Counts}})
		return err
	})
	return res, err
}

// rerevoke finds the source object whose salted digest matches the entry and
// revokes it again unless it is already revoked. The value is never stored:
// candidates are read from the registry tables and hashed in the statement.
func rerevoke(ctx context.Context, tx pgx.Tx, ws, actor string, e Entry) (bool, error) {
	var sourceID, location, state string
	err := tx.QueryRow(ctx, `WITH objects AS (
			SELECT source_id, location FROM source_objects WHERE workspace_id=$1
			UNION SELECT source_id, location FROM knowledge_source_links WHERE workspace_id=$1
			UNION SELECT source_id, location FROM source_snapshots WHERE workspace_id=$1 AND source_id IS NOT NULL
		)
		SELECT o.source_id, o.location, coalesce(so.state,'')
		FROM objects o LEFT JOIN source_objects so ON (so.workspace_id, so.source_id, so.location)=($1, o.source_id, o.location)
		WHERE encode(sha256(convert_to($2 || $3 || chr(31) || o.source_id || chr(31) || o.location, 'UTF8')), 'hex') = $4
		LIMIT 1`, ws, e.TargetSalt, KindSourceObject, e.TargetDigest).Scan(&sourceID, &location, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var unpurged bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM source_snapshots WHERE workspace_id=$1 AND source_id=$2 AND location=$3 AND content<>'')`,
		ws, sourceID, location).Scan(&unpurged); err != nil {
		return false, err
	}
	if state == "revoked" && !unpurged {
		return false, nil
	}
	if _, err := sources.RevokeTx(ctx, tx, ws, sources.RevokeRequest{SourceID: sourceID, Location: location, Kind: sources.KindOperator,
		Reason: e.Reason, Actor: actor, Purge: true}); err != nil {
		return false, err
	}
	return true, nil
}
