package runtime

import (
	"context"
	"fmt"
	"io/fs"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
)

// PreflightOptions builds the database preflight options of this process: the
// text-search configuration the ranking environment selects, and the
// migration files when the check is the installer's after migrating (nil
// before migrating and for a runtime pool).
func PreflightOptions(lookup func(string) string, migrations fs.FS) (postgres.PreflightOptions, error) {
	ranking, err := retrieval.FromEnv(lookup)
	if err != nil {
		return postgres.PreflightOptions{}, fmt.Errorf("search configuration: %w", err)
	}
	return postgres.PreflightOptions{TextSearchConfig: ranking.TextSearchConfig, Migrations: migrations}, nil
}

// RequireDatabasePreflight runs the database preflight on db with this
// process's options. factoryd, factory-worker and kfactory init call it when
// AKF_DB_PREFLIGHT is on, so a hosted deployment refuses to serve or migrate
// on anything but the supported baseline.
func RequireDatabasePreflight(ctx context.Context, db *postgres.DB, lookup func(string) string, migrations fs.FS) error {
	opts, err := PreflightOptions(lookup, migrations)
	if err != nil {
		return err
	}
	return db.RequirePreflight(ctx, opts)
}
