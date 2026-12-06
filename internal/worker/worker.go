package worker

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"lab1/internal/agent"
	"lab1/internal/observability"
	"lab1/internal/store"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const pollInterval = 250 * time.Millisecond

type dialogue interface {
	RestoreHistory([]byte) error
	RunTurnWithMemory(context.Context, string, []string) (string, error)
	SnapshotHistory() ([]byte, []byte, error)
}

type embedder interface {
	Embed(context.Context, string) (string, []float32, error)
}

type Worker struct {
	store        *store.Store
	client       embedder
	session      dialogue
	conversation string
}

func New(database *store.Store, client *agent.Client, workspace *agent.Workspace, conversation string, contextTokens int, tools ...agent.Tool) (*Worker, error) {
	worker := &Worker{store: database, client: client, conversation: conversation}
	tools = append(slices.Clone(tools), agent.MemoryTool(worker.remember))
	session := agent.NewSession(client, workspace, tools...)
	if err := session.SetContextLimit(contextTokens); err != nil {
		return nil, err
	}
	worker.session = session
	return worker, nil
}

func (w *Worker) Enqueue(ctx context.Context, text string) (int64, error) {
	if strings.TrimSpace(text) == "" {
		return 0, fmt.Errorf("cannot queue an empty request")
	}
	return w.store.Enqueue(ctx, w.conversation, text)
}

func (w *Worker) Resume(ctx context.Context, report func(store.Task)) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		task, err := w.processNext(ctx, 0)
		if err != nil {
			return err
		}
		if task != nil {
			if report != nil {
				report(*task)
			}
			continue
		}
		pending, err := w.store.HasPending(ctx, w.conversation)
		if err != nil || !pending {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (w *Worker) RunTurn(ctx context.Context, text string) (string, error) {
	id, err := w.Enqueue(ctx, text)
	if err != nil {
		return "", err
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		task, err := w.store.Task(ctx, id)
		if err != nil {
			return "", err
		}
		switch task.Status {
		case store.Done:
			return task.Result, nil
		case store.Failed, store.Interrupted:
			return "", fmt.Errorf("task %d: %s", id, task.Error)
		}
		processed, err := w.processNext(ctx, id)
		if err != nil {
			return "", err
		}
		if processed != nil {
			continue
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func (w *Worker) processNext(ctx context.Context, lastID int64) (*store.Task, error) {
	task, err := w.store.Claim(ctx, w.conversation, lastID, time.Now())
	if err != nil || task == nil {
		return nil, err
	}
	started := time.Now()
	ctx = task.Trace.Continue(ctx, task.ID, task.Channel)
	var timing []attribute.KeyValue
	if !task.QueuedAt.IsZero() {
		queuedAt := task.QueuedAt
		if queuedAt.After(started) {
			queuedAt = started
		}
		timing = append(timing, attribute.Int64("queue_ms", started.Sub(queuedAt).Milliseconds()))
		var queue trace.Span
		ctx, queue = observability.Start(ctx, "task.queue", trace.WithTimestamp(queuedAt), trace.WithAttributes(timing...))
		queue.End(trace.WithTimestamp(started))
	}
	ctx, _ = observability.Start(ctx, "task.execute", trace.WithSpanKind(trace.SpanKindConsumer), trace.WithTimestamp(started))
	taskContext, cancelTask := context.WithCancelCause(ctx)
	defer cancelTask(nil)
	stopRenewing := make(chan struct{})
	renewingDone := make(chan struct{})
	go func() {
		defer close(renewingDone)
		w.keepLease(taskContext, *task, stopRenewing, cancelTask)
	}()

	output, snapshot, turn, runErr := w.execute(taskContext, *task)
	close(stopRenewing)
	<-renewingDone

	task.Status, task.Result = store.Done, output
	if runErr != nil {
		task.Status, task.Result, task.Error = store.Failed, "", runErr.Error()
	}
	if cause := context.Cause(taskContext); cause != nil {
		task.Status, task.Result, task.Error = store.Interrupted, "", cause.Error()
	}
	finishContext, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelFinish()
	saveErr := w.store.Finish(finishContext, *task, task.Status, task.Result, task.Error, snapshot, turn, time.Now())
	outcome := task.Status
	if saveErr != nil {
		outcome = "save_failed"
	}
	observability.End(ctx, slog.Default(), "task execution", started, outcome, outcome != store.Done, timing...)
	if saveErr != nil {
		return nil, fmt.Errorf("finish task %d: %w", task.ID, saveErr)
	}
	return task, nil
}

func (w *Worker) keepLease(ctx context.Context, task store.Task, stop <-chan struct{}, cancel context.CancelCauseFunc) {
	ticker := time.NewTicker(store.LeasePeriod / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
			if err := w.store.Extend(ctx, task, time.Now()); err != nil {
				cancel(fmt.Errorf("extend task lease: %w", err))
				return
			}
		}
	}
}

func (w *Worker) execute(ctx context.Context, task store.Task) (string, []byte, []byte, error) {
	data, err := w.store.Snapshot(ctx, task.Conversation)
	if err != nil {
		return "", nil, nil, err
	}
	if err := w.session.RestoreHistory(data); err != nil {
		return "", nil, nil, err
	}
	memories, err := w.relevantMemory(ctx, task.Input)
	if err != nil {
		return "", nil, nil, err
	}
	output, err := w.session.RunTurnWithMemory(ctx, task.Input, memories)
	if err != nil {
		return "", nil, nil, err
	}
	snapshot, latestTurn, err := w.session.SnapshotHistory()
	return output, snapshot, latestTurn, err
}

func (w *Worker) remember(ctx context.Context, text string) error {
	embeddingContext, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	model, vector, err := w.client.Embed(embeddingContext, text)
	if err != nil {
		return fmt.Errorf("cannot save memory: %w", err)
	}
	return w.store.PutMemory(ctx, text, model, vector)
}

func (w *Worker) relevantMemory(ctx context.Context, input string) (_ []string, err error) {
	started := time.Now()
	ctx, _ = observability.Start(ctx, "memory.lookup")
	mode := "empty"
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = "failed"
		}
		observability.End(ctx, slog.Default(), "memory lookup", started, outcome, err != nil, attribute.String("search_mode", mode))
	}()
	hasMemories, err := w.store.HasMemories(ctx)
	if !hasMemories || err != nil {
		return nil, err
	}
	runes := []rune(input)
	query := string(runes[:min(len(runes), 2048)])
	embeddingContext, cancel := context.WithTimeout(ctx, 15*time.Second)
	model, vector, err := w.client.Embed(embeddingContext, query)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		mode = "text"
		slog.WarnContext(ctx, "memory embedding unavailable; using text search")
		return w.store.SearchMemory(ctx, query, "", nil, 4)
	}
	mode = "hybrid"
	return w.store.SearchMemory(ctx, query, model, vector, 4)
}
