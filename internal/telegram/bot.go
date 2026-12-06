package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"

	"lab1/internal/observability"
	"lab1/internal/store"
	"lab1/internal/worker"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	idleInterval    = time.Second
	requestBackoff  = 2 * time.Second
	maxMessageUnits = 4096
)

type bot struct {
	client       *Client
	store        *store.Store
	jobs         *worker.Worker
	conversation string
	ownerID      int64
}

func Run(ctx context.Context, client *Client, database *store.Store, jobs *worker.Worker, conversation string, ownerID int64) error {
	for {
		err := client.call(ctx, "getMe", struct{}{}, nil)
		if err == nil {
			break
		}
		if err := retryTelegram(ctx, err); err != nil {
			return err
		}
	}
	slog.InfoContext(ctx, "Telegram bot connected")
	b := bot{client: client, store: database, jobs: jobs, conversation: conversation, ownerID: ownerID}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	loops := []func(context.Context) error{b.poll, b.work, b.deliver}
	results := make(chan error, len(loops))
	for _, loop := range loops {
		go func() { results <- loop(ctx) }()
	}
	err := <-results
	cancel()
	for range len(loops) - 1 {
		<-results
	}
	return err
}

func (b *bot) poll(ctx context.Context) error {
	var offset int64
	for {
		updates, err := b.client.getUpdates(ctx, offset)
		if err != nil {
			if err := retryTelegram(ctx, err); err != nil {
				return err
			}
			continue
		}
		offset = 0
		for _, update := range updates {
			if update.ID > 0 {
				if err := b.accept(ctx, update); err != nil {
					return err
				}
				offset = max(offset, update.ID+1)
			}
		}
	}
}

func (b *bot) accept(ctx context.Context, update update) error {
	msg := update.Message
	if msg == nil || msg.From == nil || msg.From.ID != b.ownerID || msg.Chat.ID != b.ownerID || msg.Chat.Type != "private" {
		return nil
	}
	text := strings.TrimSpace(msg.Text)
	command, _, _ := strings.Cut(text, " ")
	if text == "" || command == "/start" || strings.HasPrefix(command, "/start@") {
		return nil
	}
	_, err := b.store.EnqueueTelegram(ctx, b.conversation, b.client.botID, update.ID, msg.Chat.ID, text)
	return err
}

func (b *bot) work(ctx context.Context) error {
	for {
		if err := b.jobs.Resume(ctx, nil); err != nil {
			return err
		}
		if err := wait(ctx, idleInterval); err != nil {
			return err
		}
	}
}

func (b *bot) deliver(ctx context.Context) error {
	for {
		reply, err := b.store.NextTelegramReply(ctx, b.conversation, b.client.botID, b.ownerID)
		if err != nil {
			return err
		}
		if reply == nil {
			if err := wait(ctx, idleInterval); err != nil {
				return err
			}
			continue
		}
		if err := b.deliverPart(ctx, *reply); err != nil {
			return err
		}
	}
}

func (b *bot) deliverPart(ctx context.Context, reply store.TelegramReply) (err error) {
	started := time.Now()
	ctx, _ = observability.Start(reply.Trace.Continue(ctx, reply.TaskID, "telegram"),
		"telegram.deliver", trace.WithSpanKind(trace.SpanKindClient))
	outcome := "failed"
	var status int
	defer func() {
		if err != nil && outcome != "retry" {
			outcome = "failed"
		}
		fields := []attribute.KeyValue{attribute.Int("part", reply.NextPart+1)}
		if status != 0 {
			fields = append(fields, attribute.Int("status", status))
		}
		observability.End(ctx, slog.Default(), "Telegram delivery", started, outcome,
			outcome == "failed" || outcome == "retry", fields...)
	}()
	text := reply.Result
	if reply.Status != store.Done {
		text = fmt.Sprintf("Задача %d завершилась с ошибкой: %s", reply.TaskID, reply.Error)
	}
	parts := splitMessage(text)
	if reply.NextPart >= len(parts) {
		return fmt.Errorf("invalid Telegram reply offset for task %d", reply.TaskID)
	}
	if err := b.client.sendMessage(ctx, reply.ChatID, parts[reply.NextPart]); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			status = apiErr.code
			if status == http.StatusBadRequest || status == http.StatusForbidden {
				return b.store.AdvanceTelegramReply(ctx, b.client.botID, reply, "failed")
			}
			if apiErr.temporary() {
				outcome = "retry"
			}
		}
		return retryTelegram(ctx, err)
	}
	outcome = "pending"
	if reply.NextPart+1 == len(parts) {
		outcome = "sent"
	}
	saveContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return b.store.AdvanceTelegramReply(saveContext, b.client.botID, reply, outcome)
}

func splitMessage(text string) []string {
	if text == "" {
		return []string{"Задача завершилась без текста."}
	}
	var parts []string
	start, units := 0, 0
	for offset, char := range text {
		size := utf16.RuneLen(char)
		if units+size > maxMessageUnits {
			parts = append(parts, text[start:offset])
			start, units = offset, 0
		}
		units += size
	}
	return append(parts, text[start:])
}

func retryTelegram(ctx context.Context, err error) error {
	var apiErr *apiError
	if !errors.As(err, &apiErr) || !apiErr.temporary() {
		return err
	}
	slog.WarnContext(ctx, "Telegram request will be retried", "method", apiErr.method, "status", apiErr.code)
	delay := apiErr.retryAfter
	if delay <= 0 {
		delay = requestBackoff
	}
	return wait(ctx, delay)
}

func wait(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
