package worker

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"lab1/internal/store"
)

func TestQueuedTurnAndMemorySurviveRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state.db")
	database, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	first := Worker{store: database, conversation: "test-project", client: fixedEmbedding{}}
	if err := first.remember(ctx, "I prefer herbal tea."); err != nil {
		database.Close()
		t.Fatal(err)
	}
	taskID, err := first.Enqueue(ctx, "What should I drink?")
	if closeErr := database.Close(); closeErr != nil || err != nil {
		t.Fatalf("enqueue = %v, close = %v", err, closeErr)
	}

	reopened, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	session := &recordedDialogue{}
	second := Worker{store: reopened, conversation: "test-project", client: fixedEmbedding{}, session: session}
	var finished []store.Task
	if err := second.Resume(ctx, func(task store.Task) { finished = append(finished, task) }); err != nil {
		t.Fatal(err)
	}
	if len(finished) != 1 || finished[0].ID != taskID || finished[0].Status != store.Done ||
		finished[0].Result != "Herbal tea." || session.input != "What should I drink?" ||
		!reflect.DeepEqual(session.memories, []string{"I prefer herbal tea."}) {
		t.Fatalf("resume = %+v, dialogue = %+v", finished, session)
	}
	if _, err := second.RunTurn(ctx, "Can you repeat that?"); err != nil {
		t.Fatal(err)
	}
	if session.restored != `{"summary":"Herbal tea."}` {
		t.Fatalf("next turn restored %q", session.restored)
	}
}

type fixedEmbedding struct{}

func (fixedEmbedding) Embed(context.Context, string) (string, []float32, error) {
	return "test-model", []float32{2, 1}, nil
}

type recordedDialogue struct {
	restored string
	input    string
	memories []string
}

func (r *recordedDialogue) RestoreHistory(data []byte) error {
	r.restored = string(data)
	return nil
}

func (r *recordedDialogue) RunTurnWithMemory(_ context.Context, text string, memories []string) (string, error) {
	r.input, r.memories = text, memories
	return "Herbal tea.", nil
}

func (r *recordedDialogue) SnapshotHistory() ([]byte, []byte, error) {
	return []byte(`{"summary":"Herbal tea."}`), []byte(`[{"role":"assistant","content":"Herbal tea."}]`), nil
}
