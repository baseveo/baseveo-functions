package postgres

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/baseveo/baseveo-functions/internal/functions"
)

// KeptVersions is how many versions of a function stay, the active one included.
const KeptVersions = 10

// Store reads and writes the schema baseveo_functions.
type Store struct {
	pool *pgxpool.Pool
}

// NewStore returns a store on pool, whose role owns the schema.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Upload is a checked version, ready to be kept.
type Upload struct {
	Digest     []byte
	Settings   functions.Settings
	Bundle     []byte
	TypeScript bool
	Sources    map[string]string
	Assets     map[string][]byte
	Size       int
}

// Expected is the active version a change was made against.
type Expected struct {
	// Any accepts whatever is active.
	Any bool
	// Version is nil when none must be active.
	Version *int
}

func (expected Expected) matches(active *int) bool {
	if expected.Any {
		return true
	}
	return (expected.Version == nil) == (active == nil) && (active == nil || *active == *expected.Version)
}

const functionColumns = `f.name, f.active_version, f.enabled, f.revision, f.created_at, f.updated_at, v.settings`

func scanFunction(row pgx.CollectableRow) (functions.Function, error) {
	var function functions.Function
	var settings []byte
	if err := row.Scan(&function.Name, &function.ActiveVersion, &function.Enabled, &function.Revision, &function.CreatedAt, &function.UpdatedAt, &settings); err != nil {
		return function, err
	}
	if settings != nil {
		return function, json.Unmarshal(settings, &function.Settings)
	}
	return function, nil
}

// List gives every function, by name.
func (store *Store) List(ctx context.Context) ([]functions.Function, error) {
	rows, err := store.pool.Query(ctx, `SELECT `+functionColumns+`
		FROM baseveo_functions.functions f
		LEFT JOIN baseveo_functions.versions v ON v.function = f.name AND v.number = f.active_version
		ORDER BY f.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanFunction)
}

// Get gives one function.
func (store *Store) Get(ctx context.Context, name string) (functions.Function, error) {
	rows, err := store.pool.Query(ctx, `SELECT `+functionColumns+`
		FROM baseveo_functions.functions f
		LEFT JOIN baseveo_functions.versions v ON v.function = f.name AND v.number = f.active_version
		WHERE f.name = $1`, name)
	if err != nil {
		return functions.Function{}, err
	}
	function, err := pgx.CollectExactlyOneRow(rows, scanFunction)
	return function, notFound(err)
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return functions.ErrNotFound
	}
	return err
}

// lock reads the state of a function and keeps others from changing it until the transaction ends.
func lock(ctx context.Context, transaction pgx.Tx, name string) (active *int, err error) {
	err = transaction.QueryRow(ctx, `SELECT active_version FROM baseveo_functions.functions WHERE name = $1 FOR UPDATE`, name).Scan(&active)
	return active, notFound(err)
}

// Deploy keeps a version and makes it active, in one transaction. An upload already kept is that
// version again.
func (store *Store) Deploy(ctx context.Context, name string, upload Upload, expected Expected) (number int, err error) {
	settings, err := json.Marshal(upload.Settings)
	if err != nil {
		return 0, err
	}
	sources, err := json.Marshal(upload.Sources)
	if err != nil {
		return 0, err
	}
	assets, err := json.Marshal(upload.Assets)
	if err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, store.pool, func(transaction pgx.Tx) error {
		if _, err := transaction.Exec(ctx, `INSERT INTO baseveo_functions.functions (name) VALUES ($1) ON CONFLICT DO NOTHING`, name); err != nil {
			return err
		}
		active, err := lock(ctx, transaction, name)
		if err != nil {
			return err
		}
		err = transaction.QueryRow(ctx, `SELECT number FROM baseveo_functions.versions WHERE function = $1 AND digest = $2`, name, upload.Digest).Scan(&number)
		switch {
		case err == nil && active != nil && *active == number:
			// The same upload again, perhaps because its answer was lost: nothing to change.
			return nil
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return err
		case !expected.matches(active):
			return functions.ErrConflict
		case errors.Is(err, pgx.ErrNoRows):
			if err := transaction.QueryRow(ctx, `UPDATE baseveo_functions.functions SET last_version = last_version + 1 WHERE name = $1 RETURNING last_version`, name).Scan(&number); err != nil {
				return err
			}
			if _, err := transaction.Exec(ctx, `
				INSERT INTO baseveo_functions.versions (function, number, digest, settings, bundle, typescript, sources, assets, size)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
				name, number, upload.Digest, settings, upload.Bundle, upload.TypeScript, sources, assets, upload.Size); err != nil {
				return err
			}
		}
		if err := activate(ctx, transaction, name, number); err != nil {
			return err
		}
		_, err = transaction.Exec(ctx, `
			DELETE FROM baseveo_functions.versions
			WHERE function = $1 AND number <> $2 AND number NOT IN (
				SELECT number FROM baseveo_functions.versions WHERE function = $1 AND number <> $2 ORDER BY number DESC LIMIT $3)`,
			name, number, KeptVersions-1)
		return err
	})
	return number, err
}

func activate(ctx context.Context, transaction pgx.Tx, name string, number int) error {
	_, err := transaction.Exec(ctx, `
		UPDATE baseveo_functions.functions
		SET active_version = $2, revision = nextval('baseveo_functions.revisions'), updated_at = now() WHERE name = $1`, name, number)
	return err
}

// Activate makes a kept version active.
func (store *Store) Activate(ctx context.Context, name string, number int, expected Expected) error {
	return pgx.BeginFunc(ctx, store.pool, func(transaction pgx.Tx) error {
		active, err := lock(ctx, transaction, name)
		if err != nil {
			return err
		}
		if active != nil && *active == number {
			return nil
		}
		if !expected.matches(active) {
			return functions.ErrConflict
		}
		var kept bool
		if err := transaction.QueryRow(ctx, `SELECT EXISTS (SELECT FROM baseveo_functions.versions WHERE function = $1 AND number = $2)`, name, number).Scan(&kept); err != nil {
			return err
		}
		if !kept {
			return functions.ErrNotFound
		}
		return activate(ctx, transaction, name, number)
	})
}

// SetEnabled stops or restores the calls of a function.
func (store *Store) SetEnabled(ctx context.Context, name string, enabled bool) error {
	return store.one(ctx, `
		UPDATE baseveo_functions.functions
		SET enabled = $2, updated_at = now(),
		    revision = CASE WHEN enabled = $2 THEN revision ELSE nextval('baseveo_functions.revisions') END
		WHERE name = $1`, name, enabled)
}

// Delete removes a function with its versions, secrets and executions.
func (store *Store) Delete(ctx context.Context, name string) error {
	return store.one(ctx, `DELETE FROM baseveo_functions.functions WHERE name = $1`, name)
}

func (store *Store) one(ctx context.Context, sql string, arguments ...any) error {
	tag, err := store.pool.Exec(ctx, sql, arguments...)
	if err == nil && tag.RowsAffected() == 0 {
		return functions.ErrNotFound
	}
	return err
}

// Versions gives the kept versions, the newest first.
func (store *Store) Versions(ctx context.Context, name string) ([]functions.Version, error) {
	if _, err := store.Get(ctx, name); err != nil {
		return nil, err
	}
	rows, err := store.pool.Query(ctx, `
		SELECT number, digest, settings, size, created_at FROM baseveo_functions.versions WHERE function = $1 ORDER BY number DESC`, name)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (functions.Version, error) {
		var version functions.Version
		var digest, settings []byte
		if err := row.Scan(&version.Number, &digest, &settings, &version.Size, &version.CreatedAt); err != nil {
			return version, err
		}
		version.Digest = hex.EncodeToString(digest)
		return version, json.Unmarshal(settings, &version.Settings)
	})
}

// Content gives what was uploaded as a version.
func (store *Store) Content(ctx context.Context, name string, number int) (Upload, error) {
	var upload Upload
	var settings, sources, assets []byte
	err := store.pool.QueryRow(ctx, `
		SELECT digest, settings, bundle, typescript, sources, assets, size
		FROM baseveo_functions.versions WHERE function = $1 AND number = $2`, name, number).
		Scan(&upload.Digest, &settings, &upload.Bundle, &upload.TypeScript, &sources, &assets, &upload.Size)
	if err != nil {
		return upload, notFound(err)
	}
	return upload, errors.Join(json.Unmarshal(settings, &upload.Settings), json.Unmarshal(sources, &upload.Sources), json.Unmarshal(assets, &upload.Assets))
}

// SealedSecret is a secret as the database keeps it.
type SealedSecret struct {
	Function, Name, KeyID, Fingerprint string
	Sealed                             []byte
}

// maximumSecrets bounds what one function can hold.
const maximumSecrets = 100

// ChangeSecrets keeps and removes secrets of a function, all or none. A function is made for the
// first secret, so that its first version finds what it needs.
func (store *Store) ChangeSecrets(ctx context.Context, name string, kept []SealedSecret, removed []string) error {
	return pgx.BeginFunc(ctx, store.pool, func(transaction pgx.Tx) error {
		if len(kept) > 0 {
			if _, err := transaction.Exec(ctx, `INSERT INTO baseveo_functions.functions (name) VALUES ($1) ON CONFLICT DO NOTHING`, name); err != nil {
				return err
			}
		}
		if _, err := lock(ctx, transaction, name); err != nil {
			return err
		}
		if _, err := transaction.Exec(ctx, `DELETE FROM baseveo_functions.secrets WHERE function = $1 AND name = ANY ($2)`, name, removed); err != nil {
			return err
		}
		for _, secret := range kept {
			if _, err := transaction.Exec(ctx, `
				INSERT INTO baseveo_functions.secrets (function, name, key_id, sealed, fingerprint) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (function, name) DO UPDATE
				SET key_id = excluded.key_id, sealed = excluded.sealed, fingerprint = excluded.fingerprint, updated_at = now()`,
				name, secret.Name, secret.KeyID, secret.Sealed, secret.Fingerprint); err != nil {
				return err
			}
		}
		var count int
		if err := transaction.QueryRow(ctx, `SELECT count(*) FROM baseveo_functions.secrets WHERE function = $1`, name).Scan(&count); err != nil {
			return err
		}
		if count > maximumSecrets {
			return &functions.InvalidError{Parameter: "secrets", Message: fmt.Sprintf("a function holds at most %d secrets", maximumSecrets)}
		}
		// A new revision replaces the processes.
		_, err := transaction.Exec(ctx, `
			UPDATE baseveo_functions.functions
			SET revision = nextval('baseveo_functions.revisions'), updated_at = now() WHERE name = $1`, name)
		return err
	})
}

// Secrets gives what can be shown of the secrets of a function.
func (store *Store) Secrets(ctx context.Context, name string) ([]functions.Secret, error) {
	if _, err := store.Get(ctx, name); err != nil {
		return nil, err
	}
	rows, err := store.pool.Query(ctx, `SELECT name, fingerprint, updated_at FROM baseveo_functions.secrets WHERE function = $1 ORDER BY name`, name)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[functions.Secret])
}

// SealedSecrets gives the secrets a process needs.
func (store *Store) SealedSecrets(ctx context.Context, name string) ([]SealedSecret, error) {
	rows, err := store.pool.Query(ctx, `SELECT function, name, key_id, fingerprint, sealed FROM baseveo_functions.secrets WHERE function = $1`, name)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[SealedSecret])
}

// KeyIDs lists the keys that encrypted something the database still holds.
func (store *Store) KeyIDs(ctx context.Context) ([]string, error) {
	rows, err := store.pool.Query(ctx, `
		SELECT key_id FROM baseveo_functions.secrets
		UNION SELECT key_id FROM baseveo_functions.executions WHERE key_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Reencrypt gives one secret that another key encrypted to change, and keeps the result. It tells
// whether there was one: stopped and started again, it goes on where it was.
func (store *Store) Reencrypt(ctx context.Context, activeKey string, change func(SealedSecret) (SealedSecret, error)) (found bool, err error) {
	err = pgx.BeginFunc(ctx, store.pool, func(transaction pgx.Tx) error {
		rows, err := transaction.Query(ctx, `
			SELECT function, name, key_id, fingerprint, sealed FROM baseveo_functions.secrets
			WHERE key_id <> $1 LIMIT 1 FOR UPDATE`, activeKey)
		if err != nil {
			return err
		}
		secret, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[SealedSecret])
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		if secret, err = change(secret); err != nil {
			return err
		}
		_, err = transaction.Exec(ctx, `
			UPDATE baseveo_functions.secrets SET key_id = $3, sealed = $4, fingerprint = $5 WHERE function = $1 AND name = $2`,
			secret.Function, secret.Name, secret.KeyID, secret.Sealed, secret.Fingerprint)
		return err
	})
	return found, err
}

// Ping tells whether the database answers.
func (store *Store) Ping(ctx context.Context) error { return store.pool.Ping(ctx) }

// missingFunction names what an insert gets when its function was just deleted.
func missingFunction(err error) error {
	if refused, ok := errors.AsType[*pgconn.PgError](err); ok && refused.Code == "23503" {
		return functions.ErrNotFound
	}
	return err
}

// milliseconds keeps a duration readable in SQL.
func milliseconds(duration time.Duration) float64 {
	return float64(duration.Microseconds()) / 1000
}
