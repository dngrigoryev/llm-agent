package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type TelegramReply struct {
	UpdateID int64
	ChatID   int64
	TaskID   int64
	Status   string
	Result   string
	Error    string
	NextPart int
	Trace    TaskTrace
}

func (s *Store) EnqueueTelegram(ctx context.Context, conversation string, botID, updateID, chatID int64, input string) (int64, error) {
	started := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	taskID, err := enqueue(ctx, tx, conversation, input)
	if err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO telegram_updates (bot_id, update_id, chat_id, task_id)
		VALUES (?,?,?,?) ON CONFLICT(bot_id,update_id) DO NOTHING`, botID, updateID, chatID, taskID)
	if err != nil {
		return 0, err
	}
	added, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if added == 0 {
		if err := tx.Rollback(); err != nil {
			return 0, err
		}
		err := s.db.QueryRowContext(ctx, `SELECT task_id FROM telegram_updates WHERE bot_id=? AND update_id=?`,
			botID, updateID).Scan(&taskID)
		return taskID, err
	}
	return taskID, commitEnqueue(ctx, tx, taskID, "telegram", started)
}

func (s *Store) NextTelegramReply(ctx context.Context, conversation string, botID, chatID int64) (*TelegramReply, error) {
	var reply TelegramReply
	err := s.db.QueryRowContext(ctx, `SELECT u.update_id,u.chat_id,u.task_id,t.status,t.result,t.error,u.next_part,
		COALESCE(o.traceparent,''), COALESCE(o.tracestate,'')
		FROM telegram_updates u JOIN tasks t ON t.id=u.task_id
		LEFT JOIN task_telemetry o ON o.task_id=t.id
		WHERE u.bot_id=? AND u.chat_id=? AND u.delivery='pending' AND t.conversation=?
		AND t.status IN ('done','failed','interrupted') ORDER BY t.id LIMIT 1`, botID, chatID, conversation).
		Scan(&reply.UpdateID, &reply.ChatID, &reply.TaskID, &reply.Status, &reply.Result, &reply.Error, &reply.NextPart,
			&reply.Trace.Parent, &reply.Trace.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &reply, nil
}

func (s *Store) AdvanceTelegramReply(ctx context.Context, botID int64, reply TelegramReply, delivery string) error {
	if delivery != "pending" && delivery != "sent" && delivery != "failed" {
		return fmt.Errorf("invalid Telegram delivery state %q", delivery)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE telegram_updates SET next_part=next_part+1, delivery=?
		WHERE bot_id=? AND update_id=? AND next_part=? AND delivery='pending'`,
		delivery, botID, reply.UpdateID, reply.NextPart)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return fmt.Errorf("Telegram reply state changed")
	}
	return nil
}
