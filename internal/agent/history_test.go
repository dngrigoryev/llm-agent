package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestRestoredUserStatementIsAvailableForFollowup(t *testing.T) {
	const earlier = "У моего кота кличка Барсик."
	const question = "Как зовут моего кота, о котором я написал ранее?"
	client := NewClient("test-key")
	session := NewSession(client, openTestWorkspace(t, t.TempDir()))
	snapshot, err := json.Marshal(historySnapshot{Turns: [][]Message{{
		UserMessage(earlier), assistantText("Понял."),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.RestoreHistory(snapshot); err != nil {
		t.Fatal(err)
	}
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var payload completionRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Messages) != 4 || payload.Messages[0].Role != "system" ||
			!strings.Contains(messageText(payload.Messages[0]), "shared by CLI and Telegram") {
			t.Fatalf("unexpected follow-up context: %+v", payload.Messages)
		}
		assertMessage(t, payload.Messages[1], "user", "", earlier)
		assertMessage(t, payload.Messages[2], "assistant", "", "Понял.")
		assertMessage(t, payload.Messages[3], "user", "", question)
		return completionWithChoice(t, assistantText("Барсик."), "stop"), nil
	})
	if reply, err := session.RunTurn(context.Background(), question); err != nil || reply != "Барсик." {
		t.Fatalf("reply = %q, err = %v", reply, err)
	}
}
