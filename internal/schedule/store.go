package schedule

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store keeps the appointments.
type Store interface {
	// Create saves a new appointment, setting its ID, status and creation time.
	Create(ctx context.Context, a *Appointment) error
	Get(ctx context.Context, id int64) (*Appointment, error)
	// List returns the matching appointments, the most recently scheduled first.
	List(ctx context.Context, f Filter) ([]Appointment, error)
	// Cancel cancels a scheduled appointment. userID, when not 0, must be its user.
	Cancel(ctx context.Context, id, userID int64) (*Appointment, error)
	// ClaimDue moves up to limit scheduled appointments due by now to calling, counting
	// the attempt, and returns them. Two schedulers never claim the same one.
	ClaimDue(ctx context.Context, now time.Time, limit int) ([]Appointment, error)
	// Answered records that the user picked up callID.
	Answered(ctx context.Context, id int64, callID string, at time.Time) error
	// Retry puts a calling appointment back to scheduled at a later time.
	Retry(ctx context.Context, id int64, at time.Time, callID, lastError string) error
	// Finish ends a calling appointment with status.
	Finish(ctx context.Context, id int64, status, callID, lastError string, at time.Time) error
	// Recover settles appointments left calling by a previous run: answered ones are
	// completed, the rest are scheduled again at once. It returns how many it changed.
	Recover(ctx context.Context) (int, error)
}

//go:embed schema.sql
var schemaSQL string

// Postgres is the Store in PostgreSQL.
type Postgres struct {
	pool *pgxpool.Pool
}

// OpenPostgres connects to databaseURL and creates the appointments table if needed.
func OpenPostgres(ctx context.Context, databaseURL string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database: %w", err)
	}
	if _, err := pool.Exec(ctx, schemaSQL); err != nil {
		pool.Close()
		return nil, fmt.Errorf("database schema: %w", err)
	}
	return &Postgres{pool: pool}, nil
}

func (p *Postgres) Close() { p.pool.Close() }

const columns = `id, agent, user_id, user_name, reason, scheduled_at, status, attempts, last_error,
	call_id, booked_by, created_at, answered_at, ended_at`

func scan(row pgx.Row) (*Appointment, error) {
	var a Appointment
	err := row.Scan(&a.ID, &a.Agent, &a.UserID, &a.UserName, &a.Reason, &a.ScheduledAt, &a.Status,
		&a.Attempts, &a.LastError, &a.CallID, &a.BookedBy, &a.CreatedAt, &a.AnsweredAt, &a.EndedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &a, err
}

func collect(rows pgx.Rows, err error) ([]Appointment, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Appointment{}
	for rows.Next() {
		a, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func (p *Postgres) Create(ctx context.Context, a *Appointment) error {
	saved, err := scan(p.pool.QueryRow(ctx, `
		INSERT INTO appointments (agent, user_id, user_name, reason, scheduled_at, booked_by)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING `+columns,
		a.Agent, a.UserID, a.UserName, a.Reason, a.ScheduledAt, a.BookedBy))
	if err != nil {
		return err
	}
	*a = *saved
	return nil
}

func (p *Postgres) Get(ctx context.Context, id int64) (*Appointment, error) {
	return scan(p.pool.QueryRow(ctx, `SELECT `+columns+` FROM appointments WHERE id = $1`, id))
}

func (p *Postgres) List(ctx context.Context, f Filter) ([]Appointment, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	return collect(p.pool.Query(ctx, `
		SELECT `+columns+` FROM appointments
		WHERE ($1 = 0 OR user_id = $1) AND (coalesce(cardinality($2::text[]), 0) = 0 OR status = ANY($2))
		ORDER BY scheduled_at DESC, id DESC
		LIMIT $3`, f.UserID, f.Statuses, f.Limit))
}

func (p *Postgres) Cancel(ctx context.Context, id, userID int64) (*Appointment, error) {
	a, err := scan(p.pool.QueryRow(ctx, `
		UPDATE appointments SET status = 'cancelled', ended_at = now(), updated_at = now()
		WHERE id = $1 AND ($2 = 0 OR user_id = $2) AND status = 'scheduled'
		RETURNING `+columns, id, userID))
	if !errors.Is(err, ErrNotFound) {
		return a, err
	}
	current, err := p.Get(ctx, id)
	if err != nil || (userID != 0 && current.UserID != userID) {
		return nil, ErrNotFound
	}
	return nil, fmt.Errorf("%w (it is %s)", ErrNotCancellable, current.Status)
}

func (p *Postgres) ClaimDue(ctx context.Context, now time.Time, limit int) ([]Appointment, error) {
	return collect(p.pool.Query(ctx, `
		UPDATE appointments SET status = 'calling', attempts = attempts + 1, call_id = '', updated_at = now()
		WHERE id IN (
			SELECT id FROM appointments
			WHERE status = 'scheduled' AND scheduled_at <= $1
			ORDER BY scheduled_at
			LIMIT $2
			FOR UPDATE SKIP LOCKED)
		RETURNING `+columns, now, limit))
}

func (p *Postgres) Answered(ctx context.Context, id int64, callID string, at time.Time) error {
	_, err := p.pool.Exec(ctx, `
		UPDATE appointments SET answered_at = $3, call_id = $2, updated_at = now()
		WHERE id = $1 AND status = 'calling'`, id, callID, at)
	return err
}

func (p *Postgres) Retry(ctx context.Context, id int64, at time.Time, callID, lastError string) error {
	_, err := p.pool.Exec(ctx, `
		UPDATE appointments SET status = 'scheduled', scheduled_at = $2, call_id = $3, last_error = $4, updated_at = now()
		WHERE id = $1 AND status = 'calling'`, id, at, callID, lastError)
	return err
}

func (p *Postgres) Finish(ctx context.Context, id int64, status, callID, lastError string, at time.Time) error {
	_, err := p.pool.Exec(ctx, `
		UPDATE appointments SET status = $2, call_id = $3, last_error = $4, ended_at = $5, updated_at = now()
		WHERE id = $1 AND status = 'calling'`, id, status, callID, lastError, at)
	return err
}

func (p *Postgres) Recover(ctx context.Context) (int, error) {
	tag, err := p.pool.Exec(ctx, `
		UPDATE appointments SET
			status     = CASE WHEN answered_at IS NULL THEN 'scheduled' ELSE 'completed' END,
			ended_at   = CASE WHEN answered_at IS NULL THEN NULL ELSE now() END,
			last_error = CASE WHEN answered_at IS NULL THEN 'the server restarted during the call' ELSE last_error END,
			updated_at = now()
		WHERE status = 'calling'`)
	return int(tag.RowsAffected()), err
}
