package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"lab1/internal/observability"

	"go.opentelemetry.io/otel/attribute"
)

const maxModelRequests = 8

type Session struct {
	client    *Client
	workspace *Workspace
	tools     []Tool
	history   dialogueHistory
	lastTurn  []Message
	window    contextWindow
}

func NewSession(client *Client, workspace *Workspace, tools ...Tool) *Session {
	return &Session{
		client: client, workspace: workspace, tools: slices.Clone(tools),
		window: contextWindow{limit: DefaultContextTokens},
	}
}

func (s *Session) RunTurn(ctx context.Context, input string) (string, error) {
	return s.RunTurnWithMemory(ctx, input, nil)
}

func (s *Session) RunTurnWithMemory(ctx context.Context, input string, memories []string) (string, error) {
	var turn *workspaceTurn
	var instructions []Message
	tools := s.tools
	if s.workspace != nil {
		var prompt string
		var err error
		turn, prompt, err = s.workspace.beginTurn()
		if err != nil {
			return "", err
		}
		instructions = []Message{{Role: "system", Content: &prompt}}
		tools = append(turn.tools(), s.tools...)
	}
	history := s.history
	current := []Message{UserMessage(input)}
	modelTurn := slices.Clone(current)
	protectedResults := make(map[int]bool)

	requestsLeft := maxModelRequests
	for requestsLeft > 0 {
		requestTools := tools
		if requestsLeft == 1 {
			requestTools = nil
		}
		s.window.fitToolOutput(instructions, modelTurn, requestTools, protectedResults)
		messages, replyTokens, err := s.fitContext(ctx, &history, instructions, modelTurn, requestTools, &requestsLeft)
		if err != nil {
			return "", err
		}
		reasoningEffort := ""
		if requestsLeft == 1 {
			requestTools = nil
			reasoningEffort = "none"
		}
		messages = s.addMemoryContext(messages, len(instructions), requestTools, memories, replyTokens)

		requestsLeft--
		reply, err := s.client.complete(ctx, messages, requestTools, replyTokens, reasoningEffort)
		if err != nil {
			return "", err
		}
		if turn != nil {
			turn.markInstructionsSent()
		}
		current = append(current, reply)
		modelTurn = append(modelTurn, reply)

		if len(reply.ToolCalls) == 0 {
			if reply.Content == nil || strings.TrimSpace(*reply.Content) == "" {
				return "", fmt.Errorf("model returned no text or tool calls")
			}
			history.turns = append(history.turns, modelTurn)
			s.history = history
			s.lastTurn = current
			return *reply.Content, nil
		}
		if requestsLeft == 0 {
			break
		}
		if err := validateCallIDs(reply.ToolCalls); err != nil {
			return "", err
		}

		for _, call := range reply.ToolCalls {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			content, err := runTool(ctx, tools, call)
			if err != nil {
				content = "Error: " + err.Error()
			}
			if turn != nil && turn.preserveToolOutput(call.Function.Name, content) {
				protectedResults[len(modelTurn)] = true
			}
			result := ToolResult(call.ID, content)
			current = append(current, result)
			modelTurn = append(modelTurn, result)
		}
	}
	return "", fmt.Errorf("model request limit reached (%d)", maxModelRequests)
}

func validateCallIDs(calls []ToolCall) error {
	seen := make(map[string]bool, len(calls))
	for _, call := range calls {
		if strings.TrimSpace(call.ID) == "" {
			return fmt.Errorf("tool call %q has no ID", call.Function.Name)
		}
		if seen[call.ID] {
			return fmt.Errorf("duplicate tool call ID %q", call.ID)
		}
		seen[call.ID] = true
	}
	return nil
}

func runTool(ctx context.Context, tools []Tool, call ToolCall) (_ string, err error) {
	started := time.Now()
	ctx, _ = observability.Start(ctx, "tool.execute")
	name := "unknown"
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = "failed"
		}
		observability.End(ctx, slog.Default(), "tool execution", started, outcome, err != nil,
			attribute.String("tool", name))
	}()
	if call.Type != "function" {
		return "", fmt.Errorf("unsupported tool call type %q", call.Type)
	}
	for _, tool := range tools {
		if tool.Name == call.Function.Name {
			name = tool.Name
			return tool.Run(ctx, call.Function.Arguments)
		}
	}
	return "", fmt.Errorf("unknown tool %q", call.Function.Name)
}
