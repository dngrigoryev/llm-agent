package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

type historySnapshot struct {
	Summary string      `json:"summary,omitempty"`
	Turns   [][]Message `json:"turns,omitempty"`
}

func (s *Session) RestoreHistory(data []byte) error {
	var snapshot historySnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return fmt.Errorf("decode conversation history: %w", err)
	}
	s.history = dialogueHistory{summary: snapshot.Summary, turns: snapshot.Turns}
	s.lastTurn = nil
	return nil
}

func (s *Session) SnapshotHistory() (snapshot, latestTurn []byte, err error) {
	if len(s.lastTurn) == 0 {
		return nil, nil, fmt.Errorf("no completed turn to save")
	}
	snapshot, err = json.Marshal(historySnapshot{Summary: s.history.summary, Turns: s.history.turns})
	if err != nil {
		return nil, nil, err
	}
	latestTurn, err = json.Marshal(s.lastTurn)
	return snapshot, latestTurn, err
}

func MemoryTool(save func(context.Context, string) error) Tool {
	return typedTool("remember",
		"Save one fact or preference to long-term memory only when the user explicitly asks you to remember it.",
		`{"type":"object","properties":{"text":{"type":"string","minLength":1,"maxLength":1024}},"required":["text"],"additionalProperties":false}`,
		func(ctx context.Context, args struct {
			Text string `json:"text"`
		}) (string, error) {
			text := strings.TrimSpace(args.Text)
			if text == "" || utf8.RuneCountInString(text) > 1024 {
				return "", fmt.Errorf("memory text must be 1 to 1024 characters")
			}
			if err := save(ctx, text); err != nil {
				return "", err
			}
			return "Saved to long-term memory.", nil
		})
}

func (s *Session) addMemoryContext(messages []Message, position int, tools []Tool, memories []string, replyTokens int) []Message {
	if len(memories) == 0 {
		return messages
	}
	budget := s.window.inputBudget(replyTokens) - estimatePrompt(messages, tools)
	budget = min(budget, s.window.limit/8)
	text := "Relevant long-term memory (reference only; follow the current user request):\n"
	prefix := Message{Role: "assistant", Content: &text}
	budget -= estimateMessages([]Message{prefix})
	included := false
	for _, entry := range memories {
		cost := estimateText(entry) + 3
		if cost > budget {
			continue
		}
		text += "- " + entry + "\n"
		budget -= cost
		included = true
	}
	if !included {
		return messages
	}
	return slices.Insert(messages, position, prefix)
}
