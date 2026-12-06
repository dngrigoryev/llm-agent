package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestQueuePersistsAndDoesNotRetryExpiredTask(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agent #1.db")
	first, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()

	firstID, err := first.Enqueue(ctx, "conversation", "first")
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := first.Enqueue(ctx, "conversation", "second")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	task, err := first.Claim(ctx, "conversation", 0, now)
	if err != nil || task == nil || task.ID != firstID {
		t.Fatalf("first claim = %+v, %v", task, err)
	}
	if next, err := second.Claim(ctx, "conversation", 0, now); err != nil || next != nil {
		t.Fatalf("another worker claimed a task in the same conversation: %+v, %v", next, err)
	}
	if err := first.Extend(ctx, *task, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	afterExpiry := now.Add(LeasePeriod + 2*time.Second)
	if next, err := second.Claim(ctx, "conversation", firstID, afterExpiry); err != nil || next != nil {
		t.Fatalf("worker waiting for the first task claimed a later one: %+v, %v", next, err)
	}
	next, err := second.Claim(ctx, "conversation", 0, afterExpiry)
	if err != nil || next == nil || next.ID != secondID {
		t.Fatalf("claim after expiration = %+v, %v", next, err)
	}
	if err := first.Finish(ctx, *task, Failed, "", "stale worker", nil, nil, afterExpiry); err == nil {
		t.Fatal("expired worker finished a task")
	}
	if err := second.Finish(ctx, *next, Done, "answer", "", nil, nil, afterExpiry); err == nil {
		t.Fatal("task was completed without its history")
	}
	snapshot, turn := []byte(`{"summary":"old facts"}`), []byte(`[{"role":"user","content":"second"}]`)
	if err := second.Finish(ctx, *next, Done, "answer", "", snapshot, turn, afterExpiry); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if task, err := reopened.Task(ctx, firstID); err != nil || task.Status != Interrupted {
		t.Fatalf("expired task = %+v, %v", task, err)
	}
	if task, err := reopened.Task(ctx, secondID); err != nil || task.Status != Done || task.Result != "answer" {
		t.Fatalf("completed task = %+v, %v", task, err)
	}
	if state, err := reopened.Snapshot(ctx, "conversation"); err != nil || string(state) != string(snapshot) {
		t.Fatalf("restored snapshot = %q, %v", state, err)
	}
	var archived string
	if err := reopened.db.QueryRowContext(ctx, `SELECT messages FROM turns WHERE task_id=?`, secondID).Scan(&archived); err != nil || archived != string(turn) {
		t.Fatalf("archived turn = %q, %v", archived, err)
	}
}

func TestHybridMemorySearch(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	const preference = "Предпочитаю травяной настой"
	const project = "Проект Сириус хранится в hello.txt"
	if err := database.PutMemory(ctx, preference, "model-a", []float32{7, 0}); err != nil {
		t.Fatal(err)
	}
	if err := database.PutMemory(ctx, project, "model-b", []float32{9, 0}); err != nil {
		t.Fatal(err)
	}
	if err := database.PutMemory(ctx, preference, "model-a", []float32{2, 0}); err != nil {
		t.Fatal(err)
	}
	semantic, err := database.SearchMemory(ctx, "любимые напитки", "model-a", []float32{5, 0}, 4)
	if err != nil || !reflect.DeepEqual(semantic, []string{preference}) {
		t.Fatalf("semantic search = %v, %v", semantic, err)
	}
	hybrid, err := database.SearchMemory(ctx, `где "hello.txt"?`, "model-a", []float32{5, 0}, 4)
	if err != nil || !reflect.DeepEqual(hybrid, []string{preference, project}) {
		t.Fatalf("hybrid search = %v, %v", hybrid, err)
	}
	lexical, err := database.SearchMemory(ctx, "проект сириус", "", nil, 4)
	if err != nil || !reflect.DeepEqual(lexical, []string{project}) {
		t.Fatalf("lexical search = %v, %v", lexical, err)
	}
}
