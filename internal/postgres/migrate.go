// Package postgres keeps functions, their versions, secrets and executions.
package postgres

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/baseveo/baseveo-go/migrate"
)

const schema = "baseveo_functions"

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migrate applies, in file-name order, every migration not yet recorded in
// baseveo_functions.schema_migrations. All pending migrations run in one transaction.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	files, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return fmt.Errorf("open migrations: %w", err)
	}
	return migrate.Run(ctx, pool, migrate.Plan{Schema: schema, Files: files})
}
