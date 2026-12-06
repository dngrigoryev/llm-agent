package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCompactionPreservesCurrentToolExchange(t *testing.T) {
	const oldTranscript = "marker North-17; "
	oldResult := oldTranscript + strings.Repeat("x", 2800)
	currentResult := strings.Repeat("y", 1600)
	oldCall := testToolCall("old", "lookup", `{"key":"marker"}`)
	currentCall := testToolCall("current", "lookup", `{"key":"file"}`)
	client := NewClient("test-key")
	session := NewSession(client, nil, Tool{
		Name:       "lookup",
		Parameters: json.RawMessage(`{"type":"object"}`),
		Run: func(context.Context, string) (string, error) {
			return currentResult, nil
		},
	})
	if err := session.SetContextLimit(2048); err != nil {
		t.Fatal(err)
	}
	session.history = dialogueHistory{
		summary: "Prior reference.",
		turns: [][]Message{
			{UserMessage("Remember this"), {Role: "assistant", ToolCalls: []ToolCall{oldCall}},
				ToolResult("old", oldResult), assistantText("Recorded.")},
			{UserMessage("Recent one"), assistantText("One.")},
			{UserMessage("Recent two"), assistantText("Two.")},
		},
	}

	var requests []completionRequest
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var payload completionRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		requests = append(requests, payload)
		if len(requests) > 3 {
			t.Fatal("unexpected model request")
		}
		replies := []Message{
			{Role: "assistant", ToolCalls: []ToolCall{currentCall}},
			assistantText("Prior reference. The marker is North-17."),
			assistantText("North-17."),
		}
		return completionWithChoice(t, replies[len(requests)-1], "stop"), nil
	})

	reply, err := session.RunTurn(context.Background(), "Look up the file and remind me of the marker.")
	if err != nil || reply != "North-17." || len(requests) != 3 {
		t.Fatalf("reply = %q, err = %v, requests = %d", reply, err, len(requests))
	}
	if requests[0].MaxTokens != 512 || requests[2].MaxTokens != 512 {
		t.Fatal("ordinary calls did not reserve the configured output limit")
	}

	summaryCall := requests[1]
	summaryInput := messageText(summaryCall.Messages[len(summaryCall.Messages)-1])
	if len(summaryCall.Tools) != 0 || summaryCall.ReasoningEffort != "none" || summaryCall.MaxTokens != 128 ||
		!strings.Contains(summaryInput, "Prior reference.") || !strings.Contains(summaryInput, oldTranscript) ||
		!strings.Contains(summaryInput, "Tool call old:") || strings.Contains(summaryInput, currentResult) {
		t.Fatal("wrong context or tool configuration for the summary request")
	}

	followup := requests[2].Messages
	if !strings.HasPrefix(messageText(followup[0]), summaryPrefix) || !strings.Contains(messageText(followup[0]), "North-17") ||
		slices.ContainsFunc(followup, func(msg Message) bool { return msg.ToolCallID == "old" }) {
		t.Fatal("follow-up did not replace the old turn with its summary")
	}
	assertMessage(t, followup[1], "user", "", "Recent one")
	assertMessage(t, followup[3], "user", "", "Recent two")
	call, result := followup[len(followup)-2], followup[len(followup)-1]
	if len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != "current" {
		t.Fatal("current assistant tool call was changed")
	}
	assertMessage(t, result, "tool", "current", currentResult)
	if len(session.history.turns) != 3 || !strings.Contains(session.history.summary, "North-17") {
		t.Fatal("compacted state was not saved")
	}
}

func TestFailedCompactionLeavesHistoryIntact(t *testing.T) {
	client := NewClient("test-key")
	session := NewSession(client, nil)
	if err := session.SetContextLimit(2048); err != nil {
		t.Fatal(err)
	}
	turn := []Message{UserMessage(strings.Repeat("x", 3000)), assistantText("Recorded.")}
	session.history = dialogueHistory{summary: "Existing summary.", turns: [][]Message{turn}}
	requests := 0
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		return completionWithChoice(t, assistantText("Partial summary."), "length"), nil
	})
	_, err := session.RunTurn(context.Background(), strings.Repeat("y", 1600))
	if err == nil || !strings.Contains(err.Error(), "output token limit") || requests != 1 {
		t.Fatalf("compaction error = %v, requests = %d", err, requests)
	}
	if session.history.summary != "Existing summary." || len(session.history.turns) != 1 ||
		!reflect.DeepEqual(session.history.turns[0], turn) {
		t.Fatal("failed compaction changed the saved conversation")
	}
}

func TestOversizedToolDefinitionsAreRejectedBeforeRequest(t *testing.T) {
	client := NewClient("test-key")
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		t.Fatal("oversized request reached the model")
		return nil, nil
	})
	session := NewSession(client, nil, Tool{Description: strings.Repeat("x", 6000)})
	if err := session.SetContextLimit(2048); err != nil {
		t.Fatal(err)
	}
	_, err := session.RunTurn(context.Background(), "Hello")
	if err == nil || !strings.Contains(err.Error(), "current turn exceeds the context limit") {
		t.Fatalf("oversized request error = %v", err)
	}
}

func TestLargeCurrentToolResultUsesSmallerReplyReserve(t *testing.T) {
	const input = "Проверочный код этой беседы — Север-17"
	call := testToolCall("current", "lookup", `{"key":"marker"}`)
	toolReply := Message{Role: "assistant", ToolCalls: []ToolCall{call}}
	tool := Tool{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}
	base := estimatePrompt([]Message{UserMessage(input), toolReply, ToolResult("current", "")}, []Tool{tool})
	result := strings.Repeat("x", (6153-base)*3)
	tool.Run = func(context.Context, string) (string, error) { return result, nil }

	client := NewClient("test-key")
	session := NewSession(client, nil, tool)
	session.history = dialogueHistory{turns: [][]Message{{UserMessage("Привет!"), assistantText("Привет!")}}}
	requests := 0
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var payload completionRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		requests++
		switch requests {
		case 1:
			if payload.MaxTokens != 2048 {
				t.Fatalf("ordinary reply limit = %d; want 2048", payload.MaxTokens)
			}
			return completionWithChoice(t, toolReply, "tool_calls"), nil
		case 2:
			if payload.MaxTokens < 512 || payload.MaxTokens >= 2048 ||
				estimatePrompt(payload.Messages, []Tool{tool}) > session.window.inputBudget(payload.MaxTokens) {
				t.Fatalf("invalid adjusted reply limit: %d", payload.MaxTokens)
			}
			assertMessage(t, payload.Messages[0], "user", "", "Привет!")
			assertMessage(t, payload.Messages[2], "user", "", input)
			if calls := payload.Messages[3].ToolCalls; len(calls) != 1 || calls[0].ID != "current" {
				t.Fatalf("current tool call changed: %+v", calls)
			}
			assertMessage(t, payload.Messages[4], "tool", "current", result)
			return completionWithChoice(t, assistantText("Север-17."), "stop"), nil
		default:
			t.Fatal("unexpected model request")
			return nil, nil
		}
	})
	reply, err := session.RunTurn(context.Background(), input)
	if err != nil || reply != "Север-17." || requests != 2 {
		t.Fatalf("reply = %q, err = %v, requests = %d", reply, err, requests)
	}
}

func TestOversizedToolLoopKeepsArchiveAndEndsWithoutTools(t *testing.T) {
	const input = "Проверочный код этой беседы — Север-17"
	result := strings.Repeat("x", 28000)
	tool := Tool{
		Name:       "lookup",
		Parameters: json.RawMessage(`{"type":"object"}`),
		Run: func(context.Context, string) (string, error) {
			return result, nil
		},
	}
	client := NewClient("test-key")
	session := NewSession(client, nil, tool)
	requests := 0
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var payload completionRequest
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
		requests++
		if requests > maxModelRequests {
			t.Fatal("model request limit was exceeded")
		}
		tools := []Tool{tool}
		if len(payload.Tools) == 0 {
			tools = nil
		}
		if estimatePrompt(payload.Messages, tools) > session.window.inputBudget(payload.MaxTokens) {
			t.Fatal("oversized tool output reached the model")
		}
		for i := 1; i < requests; i++ {
			callID := fmt.Sprintf("call-%d", i)
			call, output := payload.Messages[i*2-1], payload.Messages[i*2]
			if len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != callID || output.ToolCallID != callID ||
				!strings.HasSuffix(messageText(output), shortenedToolOutput) {
				t.Fatalf("tool exchange %d was lost or not shortened", i)
			}
		}
		if requests == maxModelRequests {
			if len(payload.Tools) != 0 || payload.ReasoningEffort != "none" {
				t.Fatal("the last request still allows tools")
			}
			return completionWithChoice(t, assistantText("Принято: Север-17."), "stop"), nil
		}
		call := testToolCall(fmt.Sprintf("call-%d", requests), "lookup", `{"key":"file"}`)
		return completionWithChoice(t, Message{Role: "assistant", ToolCalls: []ToolCall{call}}, "tool_calls"), nil
	})

	reply, err := session.RunTurn(context.Background(), input)
	if err != nil || reply != "Принято: Север-17." || requests != maxModelRequests {
		t.Fatalf("reply = %q, err = %v, requests = %d", reply, err, requests)
	}
	snapshot, rawTurn, err := session.SnapshotHistory()
	if err != nil {
		t.Fatal(err)
	}
	var rolling historySnapshot
	var archived []Message
	if err := json.Unmarshal(snapshot, &rolling); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rawTurn, &archived); err != nil {
		t.Fatal(err)
	}
	assertMessage(t, archived[2], "tool", "call-1", result)
	if !strings.HasSuffix(messageText(rolling.Turns[0][2]), shortenedToolOutput) {
		t.Fatal("the rolling history contains the oversized raw result")
	}
}

func TestSplitTranscriptKeepsUTF8(t *testing.T) {
	text := "Север 🌊\nследующая строка"
	first, rest := splitTranscript(text, 9)
	if first == "" || rest == "" || first+rest != text || !utf8.ValidString(first) || !utf8.ValidString(rest) || estimateText(first) > 9 {
		t.Fatalf("invalid split into %q and %q", first, rest)
	}
}

func completionWithChoice(t *testing.T, message Message, reason string) *http.Response {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": message, "finish_reason": reason}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}
}

func assistantText(text string) Message {
	return Message{Role: "assistant", Content: &text}
}
