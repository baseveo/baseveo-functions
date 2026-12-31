package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/baseveo/baseveo-functions/internal/functions"
)

// MaximumQueued is how many asynchronous calls of one function may wait.
const MaximumQueued = 10_000

// MaximumQueuedBytes is how much the waiting asynchronous calls of one function may hold. Anyone can
// send some to a function with "access": "public": they must not fill the disk of the project.
const MaximumQueuedBytes = 256 << 20

// Queued is a call to run without anyone waiting for its answer.
type Queued struct {
	ID        string
	Function  string
	Trigger   string
	RunAt     time.Time
	KeyID     *string
	Sealed    []byte
	Payload   []byte
	Schedule  *string
	UserID    *string
	RequestID *string
}

// Enqueue keeps an asynchronous call.
func (store *Store) Enqueue(ctx context.Context, call Queued) error {
	tag, err := store.pool.Exec(ctx, `
		INSERT INTO baseveo_functions.executions (id, function, trigger, status, run_at, key_id, sealed, user_id, request_id)
		SELECT $1, $2, 'async', 'queued', $3, $4, $5, $6, $7
		WHERE (SELECT count(*) < $8 AND coalesce(sum(size), 0) < $9 FROM (
			SELECT octet_length(sealed) AS size FROM baseveo_functions.executions WHERE function = $2 AND status = 'queued' LIMIT $8) AS waiting)`,
		call.ID, call.Function, call.RunAt, call.KeyID, call.Sealed, call.UserID, call.RequestID, MaximumQueued, MaximumQueuedBytes)
	if err != nil {
		return missingFunction(err)
	}
	if tag.RowsAffected() == 0 {
		return functions.ErrFull
	}
	return nil
}

// EnqueueSchedule keeps the call of a schedule for one minute. It is kept once, whatever the number
// of instances, and not at all while the call before it still waits or runs.
func (store *Store) EnqueueSchedule(ctx context.Context, id, function, schedule string, minute time.Time, payload []byte) error {
	_, err := store.pool.Exec(ctx, `
		INSERT INTO baseveo_functions.executions (id, function, trigger, status, run_at, schedule, payload)
		SELECT $1, $2, 'schedule', 'queued', $4, $3, $5
		WHERE NOT EXISTS (
			SELECT FROM baseveo_functions.executions
			WHERE function = $2 AND schedule = $3 AND trigger = 'schedule' AND status IN ('queued', 'running'))
		ON CONFLICT DO NOTHING`, id, function, schedule, minute, payload)
	return missingFunction(err)
}

// Claim takes up to limit calls that are due, for this instance alone. A call is taken once: when
// its instance stops, it is failed and never run again.
func (store *Store) Claim(ctx context.Context, limit int, except []string, lease time.Duration) ([]Queued, error) {
	rows, err := store.pool.Query(ctx, `
		WITH due AS (
			SELECT e.id FROM baseveo_functions.executions e
			JOIN baseveo_functions.functions f ON f.name = e.function
			WHERE e.status = 'queued' AND e.run_at <= now() AND f.enabled AND f.active_version IS NOT NULL
			  AND NOT e.function = ANY ($2)
			ORDER BY e.run_at, e.id
			LIMIT $1 FOR UPDATE OF e SKIP LOCKED),
		taken AS (
			UPDATE baseveo_functions.executions e
			SET status = 'running', started_at = now(), lease_until = now() + $3::interval
			FROM due WHERE e.id = due.id RETURNING e.*)
		SELECT id, function, trigger, run_at, key_id, sealed, payload, schedule, user_id, request_id FROM taken ORDER BY run_at, id`,
		limit, except, lease)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Queued])
}

// PutBack returns a call that did not start to the queue.
func (store *Store) PutBack(ctx context.Context, id string, delay time.Duration) error {
	_, err := store.pool.Exec(ctx, `
		UPDATE baseveo_functions.executions
		SET status = 'queued', started_at = NULL, lease_until = NULL, run_at = CASE WHEN trigger = 'schedule' THEN run_at ELSE now() + $2::interval END
		WHERE id = $1 AND status = 'running'`, id, delay)
	return err
}

// FailLost ends the calls whose instance stopped: they may have done part of their work.
func (store *Store) FailLost(ctx context.Context) (int64, error) {
	tag, err := store.pool.Exec(ctx, `
		UPDATE baseveo_functions.executions
		SET status = 'failed', failure = 'function_crashed', finished_at = now(), lease_until = NULL, sealed = NULL, key_id = NULL, payload = NULL
		WHERE status = 'running' AND lease_until < now()`)
	return tag.RowsAffected(), err
}

// Finished is the end of a call.
type Finished struct {
	ID, Function, Trigger string
	Version               int
	Failure               string
	Status                int
	UserID, RequestID     string
	Cold                  bool
	Waited, Duration, CPU time.Duration
	Memory                int64
	Output                string
	StartedAt             time.Time
}

func optional[Value comparable](value Value) *Value {
	var empty Value
	if value == empty {
		return nil
	}
	return &value
}

// Record keeps the end of calls: of those already there, and of the requests worth a look.
func (store *Store) Record(ctx context.Context, calls []Finished) error {
	batch := &pgx.Batch{}
	for _, call := range calls {
		status := functions.StatusSucceeded
		if call.Failure != "" {
			status = functions.StatusFailed
		}
		// A function deleted in the meantime keeps no record: hence the SELECT.
		batch.Queue(`
			INSERT INTO baseveo_functions.executions (id, function, trigger, status, version, failure, response_status, user_id, request_id,
				cold, waited_ms, duration_ms, cpu_ms, memory_bytes, output, run_at, created_at, started_at, finished_at)
			SELECT $1, name, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $16, $16, now()
			FROM baseveo_functions.functions WHERE name = $2
			ON CONFLICT (id) DO UPDATE SET status = excluded.status, version = excluded.version, failure = excluded.failure,
				response_status = excluded.response_status, cold = excluded.cold, waited_ms = excluded.waited_ms,
				duration_ms = excluded.duration_ms, cpu_ms = excluded.cpu_ms, memory_bytes = excluded.memory_bytes,
				output = excluded.output, started_at = excluded.started_at, finished_at = excluded.finished_at,
				lease_until = NULL, sealed = NULL, key_id = NULL, payload = NULL
			WHERE executions.status = 'running'`,
			call.ID, call.Function, call.Trigger, status, optional(call.Version), optional(call.Failure), optional(call.Status),
			optional(call.UserID), optional(call.RequestID), call.Cold, milliseconds(call.Waited), milliseconds(call.Duration),
			milliseconds(call.CPU), call.Memory, optional(call.Output), call.StartedAt)
	}
	return store.pool.SendBatch(ctx, batch).Close()
}

// Forget removes the calls that ended before the retention, and for each function those beyond the
// newest maximum.
func (store *Store) Forget(ctx context.Context, retention time.Duration, maximum int) error {
	if _, err := store.pool.Exec(ctx, `DELETE FROM baseveo_functions.executions WHERE finished_at < now() - $1::interval`, retention); err != nil {
		return err
	}
	_, err := store.pool.Exec(ctx, `
		DELETE FROM baseveo_functions.executions e
		USING (SELECT f.name, (
				SELECT created_at FROM baseveo_functions.executions
				WHERE function = f.name AND finished_at IS NOT NULL
				ORDER BY created_at DESC OFFSET $1 LIMIT 1) AS oldest
			FROM baseveo_functions.functions f) AS kept
		WHERE e.function = kept.name AND e.finished_at IS NOT NULL AND e.created_at <= kept.oldest`, maximum)
	return err
}

const executionColumns = `id, function, trigger, status, version, failure, response_status, user_id, request_id,
	cold, waited_ms, duration_ms, cpu_ms, memory_bytes, output, run_at, created_at, started_at, finished_at`

// Execution gives one call.
func (store *Store) Execution(ctx context.Context, id string) (functions.Execution, error) {
	rows, err := store.pool.Query(ctx, `SELECT `+executionColumns+` FROM baseveo_functions.executions WHERE id = $1`, id)
	if err != nil {
		return functions.Execution{}, err
	}
	execution, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[functions.Execution])
	return execution, notFound(err)
}

// Filter chooses executions.
type Filter struct {
	Function, Status, Trigger string
	// Before is the last execution of the page before.
	Before string
	Limit  int
}

// Executions gives calls, the newest first, without their output.
func (store *Store) Executions(ctx context.Context, filter Filter) ([]functions.Execution, error) {
	conditions, arguments := []string{"true"}, []any{filter.Limit}
	add := func(condition string, value string) {
		if value != "" {
			arguments = append(arguments, value)
			conditions = append(conditions, fmt.Sprintf(condition, len(arguments)))
		}
	}
	add("function = $%d", filter.Function)
	add("status = $%d", filter.Status)
	add("trigger = $%d", filter.Trigger)
	add("(created_at, id) < (SELECT created_at, id FROM baseveo_functions.executions WHERE id = $%d)", filter.Before)
	rows, err := store.pool.Query(ctx, `
		SELECT `+strings.Replace(executionColumns, "output", "NULL::text", 1)+`
		FROM baseveo_functions.executions WHERE `+strings.Join(conditions, " AND ")+`
		ORDER BY created_at DESC, id DESC LIMIT $1`, arguments...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[functions.Execution])
}
