// Package postgres stores operational state. Approved knowledge content stays
// in Git; this package keeps the rebuildable index and the gap history.
package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned when a workspace-scoped read matches nothing.
// Row-level security makes another tenant's row indistinguishable from a
// missing row.
var ErrNotFound = errors.New("not found")

// DB is a connection pool. Only a pool from OpenInstaller is the installer:
// it may migrate, grant roles and create tenants. The flag is fixed when the
// pool is opened, so the HTTP server's pool cannot be switched into the
// installer and a request handler cannot create tenants or skip row-level
// security.
type DB struct {
	pool             *pgxpool.Pool
	installer        bool
	StatementTimeout time.Duration
	// Retention is the per-class retention policy EnforceRetention applies
	// when its options carry none. The zero value is the historical behavior
	// plus release pruning and the embedding purge at their defaults.
	Retention RetentionPolicy
}

// Options configures a pool.
type Options struct {
	MaxConns         int32
	StatementTimeout time.Duration
}

// Open connects to Postgres with the historical pool size.
func Open(ctx context.Context, databaseURL string) (*DB, error) {
	return OpenWith(ctx, databaseURL, Options{MaxConns: 8})
}

// OpenInstaller connects with the historical pool size and marks the pool as
// the installer for migration and bootstrap. Use it only for the migration
// role, never for a pool that serves requests.
func OpenInstaller(ctx context.Context, databaseURL string) (*DB, error) {
	db, err := Open(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	db.installer = true
	return db, nil
}

// OpenWith connects to Postgres with an explicit pool size and statement timeout.
func OpenWith(ctx context.Context, databaseURL string, opts Options) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database url: %w", err)
	}
	if opts.MaxConns <= 0 {
		opts.MaxConns = 8
	}
	cfg.MaxConns = opts.MaxConns
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &DB{pool: pool, StatementTimeout: opts.StatementTimeout}, nil
}

type statementTimeoutKey struct{}

// noStatementTimeout is the timeout workspaceTx receives for an explicit
// WithStatementTimeout(ctx, 0): it sets statement_timeout to 0. A plain zero
// timeout keeps the session's value.
const noStatementTimeout time.Duration = -1

// WithStatementTimeout overrides the pool statement timeout for one call.
// Zero (or a negative value) disables it, whatever the session's value.
func WithStatementTimeout(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, statementTimeoutKey{}, d)
}

// Close releases the pool.
func (db *DB) Close() {
	if db != nil && db.pool != nil {
		db.pool.Close()
	}
}

// Ping reports readiness.
func (db *DB) Ping(ctx context.Context) error {
	return db.pool.Ping(ctx)
}

// CheckUnprivileged fails when the current role is a superuser or bypasses
// row-level security. The API and the worker must not use such a role.
func (db *DB) CheckUnprivileged(ctx context.Context) error {
	var privileged bool
	if err := db.pool.QueryRow(ctx, `SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user`).Scan(&privileged); err != nil {
		return fmt.Errorf("role check: %w", err)
	}
	if privileged {
		return errors.New("database role is superuser or bypasses row-level security")
	}
	return nil
}

// ErrSchemaMissing means the factory schema has not been installed in this
// database: kfactory init (or an installer-role migration) has not run.
var ErrSchemaMissing = errors.New("the factory schema is not installed; run kfactory init with AKF_INSTALLER_DATABASE_URL first")

// RequireSchema fails with ErrSchemaMissing when the factory tables do not
// exist. It needs no privilege on them, so the app role can call it.
func (db *DB) RequireSchema(ctx context.Context) error {
	var present bool
	if err := db.pool.QueryRow(ctx, `SELECT to_regclass('public.workspaces') IS NOT NULL`).Scan(&present); err != nil {
		return fmt.Errorf("schema check: %w", err)
	}
	if !present {
		return ErrSchemaMissing
	}
	return nil
}

type transactionFenceKey struct{}

type authzTagsKey struct{}

// WithAuthzTags returns a context whose workspace transactions present tags
// to source_access_allowed. Empty tags are the workspace reader.
func WithAuthzTags(ctx context.Context, tags []string) context.Context {
	cp := append([]string(nil), tags...)
	return context.WithValue(ctx, authzTagsKey{}, cp)
}

// workspaceSettingsSQL sets every transaction-local setting a workspace
// transaction needs in one round trip: the row-level security workspace, the
// caller's source authorization tags and the statement timeout. An empty
// timeout keeps the session's value; "0" disables it.
const workspaceSettingsSQL = `SELECT set_config('akf.workspace_id', $1, true),
	set_config('akf.authz_tags', $2, true),
	set_config('statement_timeout', CASE WHEN $3::text = '' THEN current_setting('statement_timeout') ELSE $3::text END, true)`

// workspaceTx is the one preamble of every workspace transaction. It begins a
// transaction with opts, applies workspaceSettingsSQL, runs the fence check
// when there is one, then fn, and commits. Every setting is local to the
// transaction.
func (db *DB) workspaceTx(ctx context.Context, opts pgx.TxOptions, workspaceID string, timeout time.Duration,
	check func(context.Context, pgx.Tx, string) error, fn func(ctx context.Context, tx pgx.Tx) error) error {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer rollbackDetached(ctx, tx)
	var tags, ms string
	if t, ok := ctx.Value(authzTagsKey{}).([]string); ok {
		tags = strings.Join(t, ",")
	}
	switch {
	case timeout > 0:
		ms = strconv.FormatInt(timeout.Milliseconds(), 10)
	case timeout == noStatementTimeout:
		ms = "0"
	}
	if _, err := tx.Exec(ctx, workspaceSettingsSQL, workspaceID, tags, ms); err != nil {
		return fmt.Errorf("set workspace: %w", err)
	}
	if check != nil {
		if err := check(ctx, tx, workspaceID); err != nil {
			return err
		}
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// rollbackTimeout bounds the rollback of a transaction whose context may
// already be cancelled.
const rollbackTimeout = 5 * time.Second

// rollbackDetached rolls tx back with a context that ignores the caller's
// cancellation, so a cancelled request still returns its connection to the
// pool instead of closing it. After Commit it is a no-op.
func rollbackDetached(ctx context.Context, tx pgx.Tx) {
	rb, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rb)
}

// statementTimeout is the pool's statement timeout, or the context override.
func (db *DB) statementTimeout(ctx context.Context) time.Duration {
	if override, ok := ctx.Value(statementTimeoutKey{}).(time.Duration); ok {
		if override <= 0 {
			return noStatementTimeout
		}
		return override
	}
	return db.StatementTimeout
}

// transactionFence is the context's lease check, if any.
func transactionFence(ctx context.Context) func(context.Context, pgx.Tx, string) error {
	check, _ := ctx.Value(transactionFenceKey{}).(func(context.Context, pgx.Tx, string) error)
	return check
}

// WithTransactionFence applies a lease check inside each workspace transaction.
func WithTransactionFence(ctx context.Context, check func(context.Context, pgx.Tx, string) error) context.Context {
	return context.WithValue(ctx, transactionFenceKey{}, check)
}

// WithWorkspace runs fn inside a transaction whose row-level security setting
// is the authenticated workspace. The setting is local to the transaction.
func (db *DB) WithWorkspace(ctx context.Context, workspaceID string, fn func(ctx context.Context, tx pgx.Tx) error) error {
	return db.workspaceTx(ctx, pgx.TxOptions{}, workspaceID, db.statementTimeout(ctx), transactionFence(ctx), fn)
}

// Migrate applies embedded SQL files in order. It must run with a role that
// can create extensions and tables. That role is not the API role.
// Files are executed with the simple query protocol so a migration can
// contain more than one statement, including DO blocks.
func (db *DB) Migrate(ctx context.Context, files fs.FS) error {
	if !db.installer {
		return errors.New("migrations require the installer database connection")
	}
	conn, err := db.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtext('akf:migrate'))`); err != nil {
		return fmt.Errorf("migration lock: %w", err)
	}
	defer func() {
		unlockCtx := context.WithoutCancel(ctx)
		if _, err := conn.Exec(unlockCtx, `SELECT pg_advisory_unlock(hashtext('akf:migrate'))`); err != nil {
			// Closing the session releases its advisory lock, so a pooled
			// connection never keeps the migration lock.
			slog.WarnContext(unlockCtx, "migration unlock failed; closing the connection", "error", err)
			_ = conn.Conn().Close(unlockCtx) // best effort: the pool discards a closed connection
		}
	}()
	if err := execSimple(ctx, conn.Conn(), `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			checksum TEXT NOT NULL
		)`); err != nil {
		return fmt.Errorf("schema_migrations: %w", err)
	}
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	type pendingMigration struct {
		name string
		body []byte
		sum  string
	}
	var pending []pendingMigration
	highest := ""
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		name := entry.Name()
		if strings.ContainsAny(name, "'\\") {
			return fmt.Errorf("migration name %q is not safe to record", name)
		}
		body, err := fs.ReadFile(files, name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		digest := sha256.Sum256(body)
		sum := hex.EncodeToString(digest[:])
		var stored string
		err = conn.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version = $1`, name).Scan(&stored)
		if errors.Is(err, pgx.ErrNoRows) {
			pending = append(pending, pendingMigration{name: name, body: body, sum: sum})
			continue
		}
		if err != nil {
			return fmt.Errorf("migration status %s: %w", name, err)
		}
		if stored != sum {
			return fmt.Errorf("migration %s changed after it was applied", name)
		}
		if name > highest {
			highest = name
		}
	}
	for _, migration := range pending {
		if highest != "" && migration.name < highest {
			return fmt.Errorf("out-of-order migration %s", migration.name)
		}
		script := "BEGIN;\n" + string(migration.body) + "\nINSERT INTO schema_migrations (version, checksum) VALUES ('" + migration.name + "', '" + migration.sum + "');\nCOMMIT;\n"
		if err := execSimple(ctx, conn.Conn(), script); err != nil {
			_ = execSimple(ctx, conn.Conn(), "ROLLBACK") // best effort: the apply error is the one to report
			return fmt.Errorf("apply %s: %w", migration.name, err)
		}
	}
	return nil
}

func execSimple(ctx context.Context, conn *pgx.Conn, sql string) error {
	result := conn.PgConn().Exec(ctx, sql)
	if _, err := result.ReadAll(); err != nil {
		return err
	}
	return result.Close()
}

// GrantAppRole lets the non-superuser API role use the migrated tables.
// schema_migrations stays installer-only.
func (db *DB) GrantAppRole(ctx context.Context, role string) error {
	if !db.installer {
		return errors.New("grants require the installer database connection")
	}
	if role != "akf_app" {
		return fmt.Errorf("refusing to grant unexpected role %q", role)
	}
	statements := []string{
		"GRANT USAGE ON SCHEMA public TO akf_app",
		`GRANT SELECT, INSERT, UPDATE, DELETE ON
			workspaces, source_connections, source_snapshots, knowledge_items,
			knowledge_search_index, agent_runs, gap_reports, gap_events,
			evidence_links, proposals, validation_runs, evaluation_cases,
			evaluation_runs, feedback, webhook_deliveries
		TO akf_app`,
		// Read attribution is append-only for the runtime role: retention and
		// erasure delete rows, nothing rewrites one. The REVOKE clears an UPDATE
		// grant an earlier build gave; the query_logs_guard trigger refuses
		// UPDATE for every role.
		"GRANT SELECT, INSERT, DELETE ON query_logs TO akf_app",
		"REVOKE UPDATE ON query_logs FROM akf_app",
		// The audit log is append-only for the runtime role: no UPDATE or DELETE.
		"GRANT SELECT, INSERT ON audit_events TO akf_app",
		"GRANT SELECT, INSERT, UPDATE ON publication_operations TO akf_app",
		"GRANT SELECT, INSERT, DELETE ON publication_candidates TO akf_app",
		"GRANT SELECT, INSERT ON publication_receipts, knowledge_releases, proposal_merge_links, gap_retrieval_cases TO akf_app",
		"GRANT SELECT, INSERT, UPDATE ON investigation_attempts, operation_ledger TO akf_app",
		// Lease-fenced batch jobs (ADR 0027): rows are registered, claimed and
		// finished by the worker, never deleted by it.
		"GRANT SELECT, INSERT, UPDATE ON scheduled_jobs TO akf_app",
		"GRANT SELECT, INSERT ON attempt_evidence, attempt_feedback TO akf_app",
		// The runtime role reads control state, may record a hold and may record
		// proof. Quarantine rows and every other control event need the
		// operator role. The database triggers enforce the event kinds.
		"GRANT SELECT ON release_quarantines TO akf_app",
		"GRANT SELECT, INSERT ON publication_control_events, gap_release_effects TO akf_app",
		"GRANT DELETE ON attempt_feedback TO akf_app",
		// experience ingestion experience events are append-only for the app role: no UPDATE.
		"GRANT SELECT, INSERT, DELETE ON experience_events, experience_knowledge_links, ingestion_receipts TO akf_app",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON experience_run_summaries TO akf_app",
		// learning discovery learning candidates. Candidates and links are never deleted by
		// the application except by retention, and a linked candidate cannot be
		// deleted because the link references it.
		"GRANT SELECT, INSERT, UPDATE, DELETE ON learning_candidates, detector_checkpoints TO akf_app",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON candidate_signals TO akf_app",
		"GRANT SELECT, INSERT, UPDATE ON candidate_gap_links TO akf_app",
		// the agentic curator ledger. Actions and decisions are append-only for the
		// app role. Budgets move forward by UPDATE under a guard trigger.
		// Replay payloads expire by DELETE under retention.
		"GRANT SELECT, INSERT, UPDATE ON curator_budgets TO akf_app",
		"GRANT SELECT, INSERT ON curator_actions, curator_decisions TO akf_app",
		"GRANT SELECT, INSERT, DELETE ON curator_payloads TO akf_app",
		"GRANT SELECT, INSERT, DELETE ON trace_records TO akf_app",
		// source connectors and the source access state. Changes, the
		// manifest, revocation events and drift details are append-only for
		// the app role. Links are updated only to record a revocation.
		"GRANT SELECT, INSERT, UPDATE ON source_checkpoints, source_objects, source_sync_runs, source_access_state TO akf_app",
		"GRANT SELECT, INSERT ON source_changes, release_source_manifests, revocation_events, learning_candidate_drift TO akf_app",
		"GRANT SELECT, INSERT ON source_webhook_receipts, source_sync_requests TO akf_app",
		"GRANT UPDATE ON source_sync_requests TO akf_app",
		"GRANT SELECT, INSERT, UPDATE ON knowledge_source_links TO akf_app",
		"GRANT DELETE ON source_changes, source_sync_runs, knowledge_source_links, source_objects TO akf_app",
		"GRANT EXECUTE ON FUNCTION source_access_allowed(text, text, text) TO akf_app",
		"GRANT EXECUTE ON FUNCTION akf_authz_tags_ok(text[]) TO akf_app",
		// PostgreSQL requires UPDATE privilege on at least one column for
		// FOR KEY SHARE. The status check permits only its existing value.
		"GRANT UPDATE (status) ON trace_records TO akf_app",
		"REVOKE ALL ON schema_migrations FROM akf_app",
		// Release notification outbox. Promotion inserts; the worker's
		// delivery loop fans out, records delivery state and prunes old rows.
		"GRANT SELECT, INSERT, DELETE ON release_notifications TO akf_app",
		"GRANT SELECT, INSERT, UPDATE, DELETE ON release_notification_deliveries TO akf_app",
	}
	// Every grant is applied in one transaction, so a failure leaves the
	// previous privileges in place rather than a partial set. The lock keeps
	// two installers from granting at once.
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin grants: %w", err)
	}
	defer rollbackDetached(ctx, tx) // a no-op after Commit
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('akf:grant'))`); err != nil {
		return fmt.Errorf("grant lock: %w", err)
	}
	for _, statement := range statements {
		if _, err := tx.Exec(ctx, statement); err != nil {
			return fmt.Errorf("grant: %w", err)
		}
	}
	if err := grantFeedback(ctx, tx); err != nil {
		return err
	}
	if err := grantProcedures(ctx, tx); err != nil {
		return err
	}
	if err := grantLifecycle(ctx, tx); err != nil {
		return err
	}
	if err := grantRetrieval(ctx, tx); err != nil {
		return err
	}
	if err := grantExecutionReplay(ctx, tx); err != nil {
		return err
	}
	if err := grantRetention(ctx, tx); err != nil {
		return err
	}
	if err := grantOperator(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit grants: %w", err)
	}
	return nil
}

// execer is what the grant helpers need: a pool or a transaction.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// grantFeedback is the feedback classification block. It is kept apart from the main statement
// list so the grants of other specs merge independently. Feedback text may only
// be removed by retention, so the runtime role loses table-wide UPDATE and keeps
// two columns. Classifications are append-only: no UPDATE and no DELETE.
func grantFeedback(ctx context.Context, q execer) error {
	for _, statement := range []string{
		"REVOKE UPDATE ON feedback FROM akf_app",
		"GRANT UPDATE (observation, content_removed_at) ON feedback TO akf_app",
		"GRANT SELECT, INSERT ON feedback_classifications TO akf_app",
		"GRANT SELECT ON feedback_current TO akf_app",
		"GRANT SELECT, INSERT, UPDATE ON proposal_feedback_links TO akf_app",
		"GRANT SELECT, INSERT ON review_corrections TO akf_app",
	} {
		if _, err := q.Exec(ctx, statement); err != nil {
			return fmt.Errorf("grant feedback: %w", err)
		}
	}
	return nil
}

// grantProcedures is the procedure mining block. Run links are deleted by retention. The
// runtime role cannot resolve a counterexample: the guard trigger needs the
// operator role. Receipts are never deleted by the application.
func grantProcedures(ctx context.Context, q execer) error {
	for _, statement := range []string{
		"GRANT SELECT, INSERT, UPDATE, DELETE ON procedure_run_links, procedure_candidates TO akf_app",
		"GRANT SELECT, INSERT, UPDATE ON procedure_synthesis_receipts TO akf_app",
	} {
		if _, err := q.Exec(ctx, statement); err != nil {
			return fmt.Errorf("grant procedures: %w", err)
		}
	}
	return nil
}

// grantLifecycle is the knowledge lifecycle block. Claims and review tasks are derived state
// the runtime role maintains. Conflicts are upserted by scans and moved by
// reviewers. Lifecycle events are append-only. A withdrawal is inserted only by
// the operator role (see grantOperator) and the runtime role may only lift one
// by naming a remediation release: the guard trigger rejects any other update.
func grantLifecycle(ctx context.Context, q execer) error {
	for _, statement := range []string{
		"GRANT SELECT, INSERT, UPDATE, DELETE ON knowledge_claims TO akf_app",
		"GRANT SELECT, INSERT, UPDATE ON claim_conflicts, review_tasks TO akf_app",
		"GRANT SELECT, INSERT ON knowledge_lifecycle_events TO akf_app",
		"GRANT SELECT ON knowledge_withdrawals TO akf_app",
		"GRANT UPDATE (active, lifted_at, lifted_release_id, lift_reason) ON knowledge_withdrawals TO akf_app",
		"GRANT EXECUTE ON FUNCTION knowledge_content_digest(text, text, text), knowledge_lifecycle_ok(jsonb, timestamptz), knowledge_withdrawn(text, text, text, text, text, boolean) TO akf_app",
	} {
		if _, err := q.Exec(ctx, statement); err != nil {
			return fmt.Errorf("grant lifecycle: %w", err)
		}
	}
	return nil
}

// grantRetrieval is the section retrieval block. Sections and knowledge edges (ADR 0024)
// are derived from an indexed item and are written and removed with it.
// Embeddings are a cache the runtime role may fill and prune. No table is ever
// updated in place.
func grantRetrieval(ctx context.Context, q execer) error {
	for _, statement := range []string{
		"GRANT SELECT, INSERT, DELETE ON knowledge_sections, knowledge_edges, knowledge_embeddings, knowledge_ann_embeddings TO akf_app",
	} {
		if _, err := q.Exec(ctx, statement); err != nil {
			return fmt.Errorf("grant retrieval: %w", err)
		}
	}
	return nil
}

// grantExecutionReplay is the execution replay block. Every replay table is append-only
// for the runtime role: it can read and insert and can neither update nor
// delete a dataset, a case, a link, a comparison, a trial, a check, a
// reservation or a receipt.
func grantExecutionReplay(ctx context.Context, q execer) error {
	if _, err := q.Exec(ctx, `GRANT SELECT, INSERT ON execution_datasets, execution_cases, gap_evaluation_links,
		execution_comparisons, execution_trials, trial_checks, execution_reservations, execution_receipts TO akf_app`); err != nil {
		return fmt.Errorf("grant execution replay: %w", err)
	}
	return nil
}

// grantOperator lets the optional akf_operator role use the same tables as the
// runtime role plus the control tables. The runtime role is never made a member.
func grantOperator(ctx context.Context, q execer) error {
	_, err := q.Exec(ctx, `DO $$ BEGIN
		IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'akf_operator') THEN
			GRANT akf_app TO akf_operator;
			GRANT INSERT, UPDATE ON release_quarantines TO akf_operator;
			GRANT UPDATE ON gap_release_effects TO akf_operator;
			GRANT INSERT ON knowledge_withdrawals TO akf_operator;
			-- Erasure scrubs the free text of an experience event. The
			-- runtime role keeps no UPDATE on experience_events.
			GRANT UPDATE (correction_text, attributes) ON experience_events TO akf_operator;
		END IF;
	END $$`)
	if err != nil {
		return fmt.Errorf("grant operator: %w", err)
	}
	return nil
}

// Workspace is a tenant boundary.
type Workspace struct {
	ID            string
	DisplayName   string
	KnowledgeRepo string
	KnowledgeRoot string
	PublishedSHA  string
	RetentionDays int
}

// EnsureWorkspace creates the workspace, or confirms that the stored one
// names the same knowledge repository (compared case-insensitively, as
// publication does) and root. It reports whether a row was created.
// `kfactory init` runs on every install and upgrade, so a workspace that
// already exists is not an error; one that points somewhere else is.
//
// On an existing workspace it applies a changed display name, and a changed
// retention window when ws.RetentionDays is set (zero keeps the stored one),
// and returns one line per change ("retention_days 30 -> 90"). It never
// changes the repository, root, published pointer or any control state. A
// legal hold does not block the change: while it is set, retention deletes
// nothing whatever the window.
func (db *DB) EnsureWorkspace(ctx context.Context, ws Workspace) (created bool, changed []string, err error) {
	if !db.installer {
		return false, nil, errors.New("create workspace requires the installer database connection")
	}
	retention := ws.RetentionDays
	if retention == 0 {
		retention = 30
	}
	err = pgx.BeginFunc(ctx, db.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			INSERT INTO workspaces (
				id, display_name, knowledge_repo, knowledge_root, published_sha, retention_days
			) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO NOTHING
		`, ws.ID, ws.DisplayName, ws.KnowledgeRepo, ws.KnowledgeRoot, ws.PublishedSHA, retention)
		if err != nil {
			return fmt.Errorf("insert workspace: %w", err)
		}
		if tag.RowsAffected() == 1 {
			created = true
			return nil
		}
		var repo, root, display string
		var days int
		if err := tx.QueryRow(ctx, `SELECT knowledge_repo, knowledge_root, display_name, retention_days FROM workspaces WHERE id = $1 FOR UPDATE`,
			ws.ID).Scan(&repo, &root, &display, &days); err != nil {
			return fmt.Errorf("read workspace: %w", err)
		}
		if !strings.EqualFold(repo, ws.KnowledgeRepo) || root != ws.KnowledgeRoot {
			return fmt.Errorf("workspace %s already exists with knowledge repository %q and root %q; the configuration names %q and %q", ws.ID, repo, root, ws.KnowledgeRepo, ws.KnowledgeRoot)
		}
		if ws.DisplayName != "" && ws.DisplayName != display {
			changed = append(changed, fmt.Sprintf("display_name %q -> %q", display, ws.DisplayName))
			display = ws.DisplayName
		}
		if ws.RetentionDays != 0 && ws.RetentionDays != days {
			changed = append(changed, fmt.Sprintf("retention_days %d -> %d", days, ws.RetentionDays))
			days = ws.RetentionDays
		}
		if len(changed) == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET display_name = $2, retention_days = $3 WHERE id = $1`, ws.ID, display, days); err != nil {
			return fmt.Errorf("update workspace: %w", err)
		}
		return nil
	})
	if err != nil {
		return false, nil, err
	}
	return created, changed, nil
}

// CreateWorkspace inserts a tenant. Only the installer connection may call it.
func (db *DB) CreateWorkspace(ctx context.Context, ws Workspace) error {
	if !db.installer {
		return errors.New("create workspace requires the installer database connection")
	}
	if ws.RetentionDays == 0 {
		ws.RetentionDays = 30
	}
	_, err := db.pool.Exec(ctx, `
		INSERT INTO workspaces (
			id, display_name, knowledge_repo, knowledge_root, published_sha, retention_days
		) VALUES ($1, $2, $3, $4, $5, $6)
	`, ws.ID, ws.DisplayName, ws.KnowledgeRepo, ws.KnowledgeRoot, ws.PublishedSHA, ws.RetentionDays)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return fmt.Errorf("workspace %s already exists", ws.ID)
		}
		return fmt.Errorf("insert workspace: %w", err)
	}
	return nil
}

// GetWorkspace reads one workspace under row-level security.
func (db *DB) GetWorkspace(ctx context.Context, id string) (Workspace, error) {
	var ws Workspace
	err := db.WithWorkspace(ctx, id, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, display_name, knowledge_repo, knowledge_root, published_sha, retention_days
			FROM workspaces
			WHERE id = $1
		`, id).Scan(&ws.ID, &ws.DisplayName, &ws.KnowledgeRepo, &ws.KnowledgeRoot, &ws.PublishedSHA, &ws.RetentionDays)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return Workspace{}, ErrNotFound
	}
	if err != nil {
		return Workspace{}, fmt.Errorf("get workspace: %w", err)
	}
	return ws, nil
}
