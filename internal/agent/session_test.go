package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

func TestRunTurnKeepsToolResultsAndHistory(t *testing.T) {
	type reply struct {
		status int
		body   string
	}
	replies := []reply{
		{http.StatusOK, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[
			{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}},
			{"id":"call_2","type":"function","function":{"name":"missing","arguments":"{}"}}
		]}}],"usage":{"prompt_tokens":12,"completion_tokens":8,"total_tokens":20}}`},
		{http.StatusOK, `{"choices":[{"message":{"role":"assistant","content":"Found it."}}],
			"model":"ollama_chat/qwen3.5:4b","usage":{"prompt_tokens":27,"completion_tokens":3,"total_tokens":30}}`},
		{http.StatusServiceUnavailable, `{"error":"offline"}`},
		{http.StatusOK, `{"choices":[{"message":{"role":"assistant","content":"Yes."}}]}`},
	}

	var requests []completionRequest
	var logs strings.Builder
	client := NewClient("test-key")
	client.logger = slog.New(slog.NewJSONHandler(&logs, nil))
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var payload completionRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		if len(requests) >= len(replies) {
			t.Fatal("unexpected model request")
		}
		response := replies[len(requests)]
		requests = append(requests, payload)
		headers := make(http.Header)
		if len(requests) == 2 {
			headers.Set("X-Litellm-Model-Group", "assistant-fallback")
			headers.Set("X-Litellm-Model-Id", "ollama-qwen3.5-4b")
			headers.Set("X-Litellm-Attempted-Fallbacks", "1")
		}
		return &http.Response{
			StatusCode: response.status,
			Header:     headers,
			Body:       io.NopCloser(strings.NewReader(response.body)),
		}, nil
	})
	session := NewSession(client, nil, Tool{
		Name:       "lookup",
		Parameters: json.RawMessage(`{"type":"object"}`),
		Run: func(_ context.Context, args string) (string, error) {
			if args != "{}" {
				t.Errorf("lookup arguments = %q", args)
			}
			return "result", nil
		},
	})

	ctx := context.Background()
	if text, err := session.RunTurn(ctx, "Look it up."); err != nil || text != "Found it." {
		t.Fatalf("first turn: text = %q, err = %v", text, err)
	}
	if _, err := session.RunTurn(ctx, "Failed request."); err == nil {
		t.Fatal("expected a gateway error")
	}
	if text, err := session.RunTurn(ctx, "Did you find it?"); err != nil || text != "Yes." {
		t.Fatalf("follow-up: text = %q, err = %v", text, err)
	}

	if len(requests[0].Tools) != 1 || requests[0].Tools[0].Function.Name != "lookup" {
		t.Fatalf("unexpected tool definitions: %+v", requests[0].Tools)
	}
	for _, request := range requests {
		if request.Model != "assistant" {
			t.Errorf("request model = %q; want assistant", request.Model)
		}
	}
	messages := requests[1].Messages
	if len(messages) != 4 || len(messages[1].ToolCalls) != 2 || messages[1].Content != nil {
		t.Fatalf("unexpected tool-call history: %+v", messages)
	}
	assertMessage(t, messages[2], "tool", "call_1", "result")
	assertMessage(t, messages[3], "tool", "call_2", `Error: unknown tool "missing"`)

	history := requests[3].Messages
	if len(history) != 6 {
		t.Fatalf("follow-up sent %d messages; want 6", len(history))
	}
	assertMessage(t, history[0], "user", "", "Look it up.")
	assertMessage(t, history[4], "assistant", "", "Found it.")
	assertMessage(t, history[5], "user", "", "Did you find it?")

	records := json.NewDecoder(strings.NewReader(logs.String()))
	for _, tokens := range []int{20, 30} {
		var line struct {
			TotalTokens      int    `json:"total_tokens"`
			ModelGroup       string `json:"model_group"`
			DeploymentID     string `json:"deployment_id"`
			FallbackAttempts int    `json:"fallback_attempts"`
		}
		if err := records.Decode(&line); err != nil || line.TotalTokens != tokens {
			t.Fatalf("log = %+v, %v; want %d tokens", line, err, tokens)
		}
		if tokens == 30 && (line.ModelGroup != "assistant-fallback" || line.DeploymentID != "ollama-qwen3.5-4b" || line.FallbackAttempts != 1) {
			t.Errorf("missing fallback details: %+v", line)
		}
	}
	if strings.Contains(logs.String(), "Look it up.") || strings.Contains(logs.String(), "Found it.") ||
		strings.Contains(logs.String(), "test-key") {
		t.Fatal("dialogue content or key leaked to the log")
	}
}

func assertMessage(t *testing.T, message Message, role, callID, content string) {
	t.Helper()
	if message.Role != role || message.ToolCallID != callID || message.Content == nil || *message.Content != content {
		t.Errorf("message = %+v; want role %q, call ID %q and content %q", message, role, callID, content)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	defer request.Body.Close()
	return fn(request)
}
