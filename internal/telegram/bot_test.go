package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"lab1/internal/store"
)

func TestOwnerUpdateIsQueuedOnceAndCLIResultIsDelivered(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agent.db")
	botStore, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer botStore.Close()
	cliStore, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer cliStore.Close()
	sent := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var payload struct {
			ChatID int64  `json:"chat_id"`
			Text   string `json:"text"`
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil ||
			request.Method != http.MethodPost || request.URL.Path != "/bot123:local_test/sendMessage" || payload.ChatID != 42 {
			t.Errorf("unexpected Telegram request: %s %s, chat %d, error %v",
				request.Method, request.URL.Path, payload.ChatID, err)
		}
		select {
		case sent <- payload.Text:
		default:
			t.Error("too many Telegram messages")
		}
		fmt.Fprint(writer, `{"ok":true,"result":{"message_id":1}}`)
	}))
	defer server.Close()
	client, err := NewClient("123:local_test")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL + "/bot123:local_test"

	b := bot{client: client, store: botStore, ownerID: 42, conversation: "workspace"}
	for _, updateJSON := range []string{
		`{"update_id":1,"message":{"from":{"id":99},"chat":{"id":99,"type":"private"},"text":"foreign user"}}`,
		`{"update_id":2,"message":{"from":{"id":42},"chat":{"id":-430,"type":"group"},"text":"group message"}}`,
		`{"update_id":3,"message":{"from":{"id":42},"chat":{"id":42,"type":"private"},"text":"/start"}}`,
		`{"update_id":4,"message":{"from":{"id":42},"chat":{"id":42,"type":"private"},"text":"remember the marker"}}`,
		`{"update_id":4,"message":{"from":{"id":42},"chat":{"id":42,"type":"private"},"text":"remember the marker"}}`,
	} {
		var incoming update
		if err := json.Unmarshal([]byte(updateJSON), &incoming); err != nil {
			t.Fatal(err)
		}
		if err := b.accept(ctx, incoming); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	task, err := cliStore.Claim(ctx, "workspace", 0, now)
	if err != nil || task == nil || task.Input != "remember the marker" {
		t.Fatalf("shared queue task = %+v, %v", task, err)
	}
	if pending, err := cliStore.HasPending(ctx, "workspace"); err != nil || pending {
		t.Fatalf("unexpected duplicate or unauthorized pending task: %v, %v", pending, err)
	}
	text := strings.Repeat("ж", 4094) + "🙂🙂"
	if err := cliStore.Finish(ctx, *task, store.Done, text, "", []byte(`{}`), []byte(`[]`), now); err != nil {
		t.Fatal(err)
	}
	if reply, err := botStore.NextTelegramReply(ctx, "other workspace", 123, 42); err != nil || reply != nil {
		t.Fatalf("reply escaped its workspace: %+v, %v", reply, err)
	}
	for part := range 2 {
		reply, err := botStore.NextTelegramReply(ctx, "workspace", 123, 42)
		if err != nil || reply == nil || reply.TaskID != task.ID || reply.NextPart != part {
			t.Fatalf("reply part %d = %+v, %v", part, reply, err)
		}
		if err := b.deliverPart(ctx, *reply); err != nil {
			t.Fatal(err)
		}
	}
	close(sent)
	var received strings.Builder
	for part := range sent {
		if len(utf16.Encode([]rune(part))) > maxMessageUnits {
			t.Fatal("sent a part beyond the Bot API limit")
		}
		received.WriteString(part)
	}
	if received.String() != text {
		t.Fatal("Telegram reply lost part of the text")
	}
	if reply, err := botStore.NextTelegramReply(ctx, "workspace", 123, 42); err != nil || reply != nil {
		t.Fatalf("delivered reply remained pending: %+v, %v", reply, err)
	}
}

func TestGetUpdatesUsesOffsetsAndHandlesRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var params struct {
			Offset  int64    `json:"offset"`
			Timeout int      `json:"timeout"`
			Allowed []string `json:"allowed_updates"`
		}
		if err := json.NewDecoder(request.Body).Decode(&params); err != nil ||
			params.Offset != 5 || params.Timeout != longPollSeconds || len(params.Allowed) != 1 || params.Allowed[0] != "message" {
			t.Errorf("unexpected getUpdates params: %+v, %v", params, err)
		}
		writer.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(writer, `{"ok":false,"error_code":429,"parameters":{"retry_after":3}}`)
	}))
	defer server.Close()
	client, err := NewClient("123:local_test")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	_, err = client.getUpdates(context.Background(), 5)
	var apiErr *apiError
	if !errors.As(err, &apiErr) || !apiErr.temporary() || apiErr.retryAfter != 3*time.Second {
		t.Fatalf("unexpected rate limit error: %v", err)
	}
}

func TestRejectedTokenStopsBeforeStartingWorker(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/getMe" {
			t.Errorf("unexpected Telegram request: %s", request.URL.Path)
		}
		writer.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(writer, `{"ok":false,"error_code":401,"description":"123:local_test"}`)
	}))
	defer server.Close()
	client, err := NewClient("123:local_test")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL
	err = Run(context.Background(), client, nil, nil, "", 42)
	if err == nil || !strings.Contains(err.Error(), "bot token rejected") || strings.Contains(err.Error(), "local_test") {
		t.Fatalf("unexpected Telegram startup error: %v", err)
	}
}
