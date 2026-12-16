package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The supported database baseline (ADR 0027). The preflight refuses anything
// else.
const (
	// MinPostgresMajor and MaxPostgresMajor bound the PostgreSQL major
	// versions CI tests and the preflight accepts.
	MinPostgresMajor = 17
	MaxPostgresMajor = 19
	// MinPgvectorVersion is the oldest pgvector the preflight accepts.
	MinPgvectorVersion = "0.8.7"
)

// PreflightTimeout bounds a whole preflight, so a hosted start or a migration
// job never hangs on an unreachable or overloaded database.
const PreflightTimeout = 15 * time.Second

// preflightStatementTimeout bounds each catalog query.
const preflightStatementTimeout = "5s"

// defaultTextSearchConfig mirrors index.DefaultTextSearchConfig. This package
// cannot import index (index imports it).
const defaultTextSearchConfig = "english"

// preflightRLSTables must exist with row-level security enabled, forced and
// at least one policy. They hold the publication pointer, control state,
// audit history and the served index: a database without their policies must
// not serve. The catalog-wide check below covers every other table with a
// workspace_id column.
var preflightRLSTables = []string{
	"workspaces",
	"audit_events",
	"knowledge_search_index",
	"knowledge_releases",
	"publication_operations",
	"publication_candidates",
	"publication_receipts",
	"publication_control_events",
	"release_quarantines",
	"source_access_state",
}

// PreflightOptions configures (*DB).Preflight.
type PreflightOptions struct {
	// TextSearchConfig is the workspace's configured text-search
	// configuration. Empty means the default, english.
	TextSearchConfig string
	// Migrations are the migration files this build ships. On an installer
	// pool a non-nil value checks that each is applied with the same
	// checksum, and requires the extensions to be installed. Nil is the check
	// before migrating: an extension that is not installed yet passes when the
	// server offers a version that is new enough. A runtime pool ignores it:
	// the runtime role cannot read schema_migrations.
	Migrations fs.FS
}

// PreflightCheck is one named check and its outcome.
type PreflightCheck struct {
	Name   string
	OK     bool
	Detail string
}

// PreflightReport lists every check that ran.
type PreflightReport struct {
	Checks []PreflightCheck
}

// Err joins the failed checks, or returns nil when all passed.
func (r PreflightReport) Err() error {
	var failed []string
	for _, c := range r.Checks {
		if !c.OK {
			failed = append(failed, c.Name+": "+c.Detail)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	return fmt.Errorf("database preflight failed: %s", strings.Join(failed, "; "))
}

func (r *PreflightReport) add(name string, ok bool, detail string) {
	r.Checks = append(r.Checks, PreflightCheck{Name: name, OK: ok, Detail: detail})
}

// Preflight checks that the database is the supported baseline before a
// hosted process serves or a migration job runs: PostgreSQL 17 to 19, pgvector
// 0.8.7 or later and pg_trgm, the configured text-search configuration, and
// then by pool kind:
//
//   - installer pool with opts.Migrations: every shipped migration is applied
//     unchanged (a newer schema from a later build is accepted, so an older
//     image can run against it during a rollout);
//   - runtime pool: the role is not a superuser, does not bypass row-level
//     security and is not the operator; the critical tables have forced
//     row-level security with a policy; every table with a workspace_id
//     column has forced row-level security; and the runtime role cannot
//     rewrite the audit log or write quarantines.
//
// It only reads the catalog, in one read-only transaction, bounded by
// PreflightTimeout. A failed check is in the report; the error is for a
// query that could not run. Messages name versions and objects, never a
// connection string.
func (db *DB) Preflight(ctx context.Context, opts PreflightOptions) (PreflightReport, error) {
	ctx, cancel := context.WithTimeout(ctx, PreflightTimeout)
	defer cancel()
	var report PreflightReport
	err := pgx.BeginTxFunc(ctx, db.pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`, preflightStatementTimeout); err != nil {
			return fmt.Errorf("set statement timeout: %w", err)
		}
		requireInstalled := !db.installer || opts.Migrations != nil
		steps := []func(context.Context, pgx.Tx, *PreflightReport) error{
			checkServerVersion,
			func(ctx context.Context, tx pgx.Tx, r *PreflightReport) error {
				return checkExtension(ctx, tx, r, "vector", MinPgvectorVersion, requireInstalled)
			},
			func(ctx context.Context, tx pgx.Tx, r *PreflightReport) error {
				return checkExtension(ctx, tx, r, "pg_trgm", "", requireInstalled)
			},
			func(ctx context.Context, tx pgx.Tx, r *PreflightReport) error {
				return checkTextSearchConfig(ctx, tx, r, opts.TextSearchConfig)
			},
		}
		switch {
		case db.installer && opts.Migrations != nil:
			steps = append(steps, func(ctx context.Context, tx pgx.Tx, r *PreflightReport) error {
				return checkSchema(ctx, tx, r, opts.Migrations)
			})
		case !db.installer:
			steps = append(steps, checkRuntimeRole, checkRowLevelSecurity, checkRuntimePrivileges)
		}
		for _, step := range steps {
			if err := step(ctx, tx, &report); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return report, fmt.Errorf("database preflight: %w", err)
	}
	return report, nil
}

func checkServerVersion(ctx context.Context, tx pgx.Tx, r *PreflightReport) error {
	var num int
	var version string
	if err := tx.QueryRow(ctx, `SELECT current_setting('server_version_num')::int, current_setting('server_version')`).Scan(&num, &version); err != nil {
		return fmt.Errorf("server version: %w", err)
	}
	major := num / 10000
	if major < MinPostgresMajor || major > MaxPostgresMajor {
		r.add("postgres version", false, fmt.Sprintf(
			"server is PostgreSQL %s; the factory supports PostgreSQL %d to %d (ADR 0027). For a local database that matches CI, run: docker compose -f deployments/compose.yaml up -d postgres (or make demo-postgres)",
			version, MinPostgresMajor, MaxPostgresMajor))
		return nil
	}
	r.add("postgres version", true, "PostgreSQL "+version)
	return nil
}

func checkExtension(ctx context.Context, tx pgx.Tx, r *PreflightReport, name, minVersion string, requireInstalled bool) error {
	label := "extension " + name
	var installed *string
	err := tx.QueryRow(ctx, `SELECT extversion FROM pg_extension WHERE extname = $1`, name).Scan(&installed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%s: %w", label, err)
	}
	if installed != nil {
		if minVersion != "" && !versionAtLeast(*installed, minVersion) {
			r.add(label, false, fmt.Sprintf("%s %s is installed; %s or later is required (install it on the server, then run ALTER EXTENSION %s UPDATE as the installer)", name, *installed, minVersion, name))
			return nil
		}
		r.add(label, true, name+" "+*installed+" installed")
		return nil
	}
	if requireInstalled {
		r.add(label, false, fmt.Sprintf("%s is not installed in this database; run kfactory init with the installer connection, or have an administrator run CREATE EXTENSION %s", name, name))
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT version FROM pg_available_extension_versions WHERE name = $1`, name)
	if err != nil {
		return fmt.Errorf("%s available: %w", label, err)
	}
	available, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("%s available: %w", label, err)
	}
	best := ""
	for _, v := range available {
		if minVersion == "" || versionAtLeast(v, minVersion) {
			if best == "" || versionAtLeast(v, best) {
				best = v
			}
		}
	}
	if best == "" {
		want := name
		if minVersion != "" {
			want += " " + minVersion + " or later"
		}
		r.add(label, false, fmt.Sprintf("the server does not offer %s; enable it with the provider (for example its extension allowlist) before migrating", want))
		return nil
	}
	r.add(label, true, fmt.Sprintf("%s %s available; the first migration creates it", name, best))
	return nil
}

func checkTextSearchConfig(ctx context.Context, tx pgx.Tx, r *PreflightReport, name string) error {
	if name == "" {
		name = defaultTextSearchConfig
	}
	var found bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_ts_config c JOIN pg_namespace n ON n.oid = c.cfgnamespace
		WHERE n.nspname = 'pg_catalog' AND c.cfgname = $1)`, name).Scan(&found); err != nil {
		return fmt.Errorf("text search config: %w", err)
	}
	if !found {
		r.add("text search config", false, fmt.Sprintf("the server has no pg_catalog text-search configuration %q; choose one the server installs (SEARCH_TEXT_SEARCH_CONFIG) rather than fall back", name))
		return nil
	}
	r.add("text search config", true, name)
	return nil
}

func checkSchema(ctx context.Context, tx pgx.Tx, r *PreflightReport, files fs.FS) error {
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('public.schema_migrations') IS NOT NULL`).Scan(&exists); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	if !exists {
		r.add("schema", false, "no migrations are applied; run kfactory init with the installer connection")
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT version, checksum FROM schema_migrations`)
	if err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	applied := map[string]string{}
	var version, sum string
	if _, err := pgx.ForEachRow(rows, []any{&version, &sum}, func() error {
		applied[version] = sum
		return nil
	}); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return fmt.Errorf("read migrations: %w", err)
	}
	var missing, changed []string
	shipped := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		shipped[name] = true
		body, err := fs.ReadFile(files, name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		digest := sha256.Sum256(body)
		stored, ok := applied[name]
		switch {
		case !ok:
			missing = append(missing, name)
		case stored != hex.EncodeToString(digest[:]):
			changed = append(changed, name)
		}
	}
	if len(changed) > 0 {
		r.add("schema", false, "migrations changed after they were applied: "+strings.Join(changed, ", "))
		return nil
	}
	if len(missing) > 0 {
		r.add("schema", false, "migrations not applied: "+strings.Join(missing, ", ")+"; run kfactory init with the installer connection")
		return nil
	}
	var newer []string
	for name := range applied {
		if !shipped[name] {
			newer = append(newer, name)
		}
	}
	sort.Strings(newer)
	detail := fmt.Sprintf("%d migrations applied", len(shipped))
	if len(newer) > 0 {
		detail += "; the database also has later migrations " + strings.Join(newer, ", ") + " (a newer build's additive schema)"
	}
	r.add("schema", true, detail)
	return nil
}

func checkRuntimeRole(ctx context.Context, tx pgx.Tx, r *PreflightReport) error {
	var super, bypass, operator bool
	if err := tx.QueryRow(ctx, `SELECT rolsuper, rolbypassrls,
		CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'akf_operator')
			THEN pg_has_role(current_user, 'akf_operator', 'MEMBER') ELSE false END
		FROM pg_roles WHERE rolname = current_user`).Scan(&super, &bypass, &operator); err != nil {
		return fmt.Errorf("runtime role: %w", err)
	}
	switch {
	case super:
		r.add("runtime role", false, "the role is a superuser; serve with the akf_app role")
	case bypass:
		r.add("runtime role", false, "the role bypasses row-level security; serve with the akf_app role")
	case operator:
		r.add("runtime role", false, "the role is a member of akf_operator; the serving role must not hold publication control")
	default:
		r.add("runtime role", true, "not a superuser, does not bypass row-level security, not the operator")
	}
	return nil
}

func checkRowLevelSecurity(ctx context.Context, tx pgx.Tx, r *PreflightReport) error {
	// Every table in public that has a workspace_id column, plus the named
	// critical tables, with whether it exists, enables and forces row-level
	// security, and has a policy.
	rows, err := tx.Query(ctx, `
		WITH wanted AS (
			SELECT unnest($1::text[]) AS relname
			UNION
			SELECT c.relname FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'workspace_id' AND NOT a.attisdropped
			WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p')
		)
		SELECT w.relname, c.oid IS NOT NULL,
			COALESCE(c.relrowsecurity, false), COALESCE(c.relforcerowsecurity, false),
			EXISTS (SELECT 1 FROM pg_policy p WHERE p.polrelid = c.oid)
		FROM wanted w
		LEFT JOIN pg_namespace n ON n.nspname = 'public'
		LEFT JOIN pg_class c ON c.relname = w.relname AND c.relnamespace = n.oid
		ORDER BY w.relname`, preflightRLSTables)
	if err != nil {
		return fmt.Errorf("row-level security: %w", err)
	}
	var problems []string
	count := 0
	var name string
	var exists, enabled, forced, policy bool
	if _, err := pgx.ForEachRow(rows, []any{&name, &exists, &enabled, &forced, &policy}, func() error {
		count++
		switch {
		case !exists:
			problems = append(problems, name+" is missing")
		case !enabled || !forced:
			problems = append(problems, name+" does not enable and force row-level security")
		case !policy:
			problems = append(problems, name+" has no policy")
		}
		return nil
	}); err != nil {
		return fmt.Errorf("row-level security: %w", err)
	}
	if len(problems) > 0 {
		r.add("row-level security", false, strings.Join(problems, ", ")+"; the schema is not the factory's or was altered")
		return nil
	}
	r.add("row-level security", true, strconv.Itoa(count)+" tables enable and force row-level security")
	return nil
}

func checkRuntimePrivileges(ctx context.Context, tx pgx.Tx, r *PreflightReport) error {
	var read, auditWrite, quarantine bool
	// A missing table is reported by the row-level security check; here it
	// counts as no privilege rather than an error.
	if err := tx.QueryRow(ctx, `WITH t AS (SELECT
			to_regclass('public.workspaces') AS ws, to_regclass('public.knowledge_search_index') AS idx,
			to_regclass('public.audit_events') AS audit, to_regclass('public.release_quarantines') AS q)
		SELECT
			COALESCE(has_table_privilege(ws, 'SELECT') AND has_table_privilege(idx, 'SELECT'), false),
			COALESCE(has_table_privilege(audit, 'UPDATE') OR has_table_privilege(audit, 'DELETE'), false),
			COALESCE(has_table_privilege(q, 'INSERT'), false)
		FROM t`).Scan(&read, &auditWrite, &quarantine); err != nil {
		return fmt.Errorf("runtime privileges: %w", err)
	}
	switch {
	case !read:
		r.add("runtime privileges", false, "the role cannot read workspaces or the search index; run kfactory init with the installer connection to grant akf_app")
	case auditWrite:
		r.add("runtime privileges", false, "the role can update or delete audit events; the audit log must be append-only for the serving role")
	case quarantine:
		r.add("runtime privileges", false, "the role can write release quarantines; that is the operator's capability")
	default:
		r.add("runtime privileges", true, "reads the index; cannot rewrite the audit log or write quarantines")
	}
	return nil
}

// versionAtLeast compares dotted numeric versions such as 0.8.7. A part that
// is not a number (0.8.7-dev) compares by its leading digits.
func versionAtLeast(have, want string) bool {
	h, w := versionParts(have), versionParts(want)
	for i := 0; i < len(h) || i < len(w); i++ {
		var a, b int
		if i < len(h) {
			a = h[i]
		}
		if i < len(w) {
			b = w[i]
		}
		if a != b {
			return a > b
		}
	}
	return true
}

func versionParts(v string) []int {
	var out []int
	for part := range strings.SplitSeq(v, ".") {
		end := 0
		for end < len(part) && part[end] >= '0' && part[end] <= '9' {
			end++
		}
		n, _ := strconv.Atoi(part[:end]) // an empty prefix is 0
		out = append(out, n)
	}
	return out
}

// RequirePreflight runs Preflight and returns one error for a failed check or
// a query that could not run.
func (db *DB) RequirePreflight(ctx context.Context, opts PreflightOptions) error {
	report, err := db.Preflight(ctx, opts)
	if err != nil {
		return err
	}
	return report.Err()
}
