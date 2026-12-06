package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"lab1/internal/observability"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	Pending     = "pending"
	Running     = "running"
	Done        = "done"
	Failed      = "failed"
	Interrupted = "interrupted"
	LeasePeriod = 30 * time.Second
)

type Task struct {
	ID           int64
	Conversation string
	Input        string
	Status       string
	Result       string
	Error        string
	Channel      string
	QueuedAt     time.Time
	Trace        TaskTrace
	leaseToken   string
}

type TaskTrace struct {
	Parent string
	State  string
}

const taskQuery = `SELECT t.id,t.conversation,t.input,t.status,t.result,t.error,
	CASE WHEN u.task_id IS NULL THEN 'cli' ELSE 'telegram' END,
	o.queued_at,COALESCE(o.traceparent,''),COALESCE(o.tracestate,'')
	FROM tasks t LEFT JOIN task_telemetry o ON o.task_id=t.id
	LEFT JOIN telegram_updates u ON u.task_id=t.id WHERE t.id=?`

func (t TaskTrace) Continue(ctx context.Context, taskID int64, channel string) context.Context {
	ctx = observability.WithTask(ctx, taskID, channel)
	ctx = trace.ContextWithSpanContext(ctx, trace.SpanContext{})
	return observability.Propagator.Extract(ctx, propagation.MapCarrier{"traceparent": t.Parent, "tracestate": t.State})
}

func (s *Store) Enqueue(ctx context.Context, conversation, input string) (int64, error) {
	started := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	id, err := enqueue(ctx, tx, conversation, input)
	if err != nil {
		return 0, err
	}
	return id, commitEnqueue(ctx, tx, id, "cli", started)
}

func commitEnqueue(ctx context.Context, tx *sql.Tx, id int64, channel string, started time.Time) (err error) {
	ctx, _ = observability.Start(observability.WithTask(ctx, id, channel), "task.enqueue",
		trace.WithSpanKind(trace.SpanKindProducer), trace.WithTimestamp(started))
	defer func() {
		outcome := "pending"
		if err != nil {
			outcome = "failed"
		}
		observability.End(ctx, slog.Default(), "task enqueue", started, outcome, err != nil)
	}()
	carrier := propagation.MapCarrier{}
	observability.Propagator.Inject(ctx, carrier)
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_telemetry (task_id,queued_at,traceparent,tracestate) VALUES (?,?,?,?)`,
		id, time.Now().UnixNano(), carrier.Get("traceparent"), carrier.Get("tracestate")); err != nil {
		return err
	}
	return tx.Commit()
}

func enqueue(ctx context.Context, tx *sql.Tx, conversation, input string) (int64, error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO conversations (id) VALUES (?) ON CONFLICT DO NOTHING`, conversation); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO tasks (conversation,input,status) VALUES (?,?,'pending')`, conversation, input)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

func (s *Store) Task(ctx context.Context, id int64) (Task, error) {
	return scanTask(s.db.QueryRowContext(ctx, taskQuery, id))
}

func scanTask(row *sql.Row) (Task, error) {
	var task Task
	var queuedAt sql.NullInt64
	err := row.Scan(&task.ID, &task.Conversation, &task.Input, &task.Status, &task.Result, &task.Error,
		&task.Channel, &queuedAt, &task.Trace.Parent, &task.Trace.State)
	if queuedAt.Valid {
		task.QueuedAt = time.Unix(0, queuedAt.Int64)
	}
	return task, err
}

func (s *Store) HasPending(ctx context.Context, conversation string) (bool, error) {
	var pending bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE conversation=? AND status='pending')`, conversation).
		Scan(&pending)
	return pending, err
}

func (s *Store) Claim(ctx context.Context, conversation string, lastID int64, now time.Time) (*Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status='interrupted',
		error='task lease expired; it was not retried', lease_token='', lease_until=0
		WHERE conversation=? AND status='running' AND lease_until<=?`, conversation, now.UnixMilli()); err != nil {
		return nil, err
	}
	token := rand.Text()
	var id int64
	err = tx.QueryRowContext(ctx, `UPDATE tasks SET status='running', lease_token=?, lease_until=?
		WHERE id=(SELECT id FROM tasks WHERE conversation=? AND status='pending' AND (?=0 OR id<=?) ORDER BY id LIMIT 1)
		AND NOT EXISTS (SELECT 1 FROM tasks WHERE conversation=? AND status='running')
		RETURNING id`, token, now.Add(LeasePeriod).UnixMilli(), conversation, lastID, lastID, conversation).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	task, err := scanTask(tx.QueryRowContext(ctx, taskQuery, id))
	if err != nil {
		return nil, err
	}
	task.leaseToken = token
	return &task, tx.Commit()
}

func (s *Store) Extend(ctx context.Context, task Task, now time.Time) error {
	result, err := s.db.ExecContext(ctx, `UPDATE tasks SET lease_until=? 
		WHERE id=? AND status='running' AND lease_token=? AND lease_until>?`,
		now.Add(LeasePeriod).UnixMilli(), task.ID, task.leaseToken, now.UnixMilli())
	return checkLease(result, err)
}

func (s *Store) Snapshot(ctx context.Context, conversation string) ([]byte, error) {
	var snapshot []byte
	err := s.db.QueryRowContext(ctx, `SELECT snapshot FROM conversations WHERE id=?`, conversation).Scan(&snapshot)
	return snapshot, err
}

func (s *Store) Finish(ctx context.Context, task Task, status, output, failure string, snapshot, turn []byte, now time.Time) error {
	if status != Done && status != Failed && status != Interrupted {
		return fmt.Errorf("invalid finished task status %q", status)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET status=?, result=?, error=?, lease_token='', lease_until=0
		WHERE id=? AND status='running' AND lease_token=? AND lease_until>?`,
		status, output, failure, task.ID, task.leaseToken, now.UnixMilli())
	if err := checkLease(result, err); err != nil {
		return err
	}
	if status == Done {
		if len(turn) == 0 || len(snapshot) == 0 {
			return fmt.Errorf("completed task requires a turn and a snapshot")
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO turns (task_id,conversation,messages) VALUES (?,?,?)`,
			task.ID, task.Conversation, turn); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE conversations SET snapshot=? WHERE id=?`, snapshot, task.Conversation); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func checkLease(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("task lease was lost")
	}
	return nil
}
