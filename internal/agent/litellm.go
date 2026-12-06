package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"lab1/internal/observability"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	gatewayBase = "http://127.0.0.1:4001/v1"
	model       = "assistant"
)

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type Message struct {
	Role             string     `json:"role"`
	Content          *string    `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
}

func UserMessage(text string) Message {
	return Message{Role: "user", Content: &text}
}

func ToolResult(id, text string) Message {
	return Message{Role: "tool", ToolCallID: id, Content: &text}
}

type completionRequest struct {
	Model           string         `json:"model"`
	Messages        []Message      `json:"messages"`
	Tools           []functionTool `json:"tools,omitempty"`
	Temperature     int            `json:"temperature"`
	MaxTokens       int            `json:"max_tokens,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
}

type completionResponse struct {
	responseMetadata
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
}

type responseMetadata struct {
	Model string      `json:"model"`
	Usage *tokenUsage `json:"usage"`
}

type tokenUsage struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Total      int64 `json:"total_tokens"`
}

type Client struct {
	url    string
	apiKey string
	http   *http.Client
	logger *slog.Logger
}

func NewClient(apiKey string) *Client {
	return &Client{
		url:    gatewayBase + "/chat/completions",
		apiKey: apiKey,
		http: &http.Client{
			Timeout: 5 * time.Minute,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		logger: slog.Default(),
	}
}

func (c *Client) Complete(ctx context.Context, messages []Message, tools []Tool) (Message, error) {
	return c.complete(ctx, messages, tools, 0, "")
}

func (c *Client) complete(ctx context.Context, messages []Message, tools []Tool, maxTokens int, reasoningEffort string) (_ Message, err error) {
	started := time.Now()
	ctx, _ = observability.Start(ctx, "litellm.completion", trace.WithSpanKind(trace.SpanKindClient))
	var response *http.Response
	var result completionResponse
	defer func() {
		c.logGatewayCall(ctx, "LiteLLM completion", model, started, response, &result.responseMetadata, err)
	}()

	definitions := make([]functionTool, 0, len(tools))
	for _, tool := range tools {
		definitions = append(definitions, functionTool{Type: "function", Function: tool})
	}

	response, err = c.postJSON(ctx, c.url, completionRequest{
		Model:           model,
		Messages:        messages,
		Tools:           definitions,
		Temperature:     0,
		MaxTokens:       maxTokens,
		ReasoningEffort: reasoningEffort,
	})
	if err != nil {
		return Message{}, err
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return Message{}, readGatewayError(response)
	}

	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return Message{}, fmt.Errorf("decode LiteLLM response: %w", err)
	}
	if len(result.Choices) == 0 {
		return Message{}, fmt.Errorf("LiteLLM response has no choices")
	}
	choice := result.Choices[0]
	if choice.FinishReason == "length" {
		return Message{}, fmt.Errorf("LiteLLM reached the output token limit")
	}
	if choice.Message.Role != "assistant" {
		return Message{}, fmt.Errorf("expected an assistant message, got role %q", choice.Message.Role)
	}
	return choice.Message, nil
}

func (c *Client) postJSON(ctx context.Context, url string, input any) (*http.Response, error) {
	payload, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("encode LiteLLM request: %w", err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create LiteLLM request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.apiKey)
	observability.Propagator.Inject(ctx, propagation.HeaderCarrier(request.Header))
	response, err := c.http.Do(request)
	if err != nil {
		return response, fmt.Errorf("connect to LiteLLM: %w", err)
	}
	return response, nil
}

type gatewayHTTPError struct {
	status  int
	kind    string
	message string
}

func (e *gatewayHTTPError) Error() string {
	return fmt.Sprintf("LiteLLM HTTP %d: %s", e.status, e.message)
}

func readGatewayError(response *http.Response) *gatewayHTTPError {
	var body struct {
		Error struct {
			Type        string `json:"type"`
			LiteLLMType string `json:"litellm_error_type"`
		} `json:"error"`
	}
	status := response.StatusCode
	if err := json.NewDecoder(io.LimitReader(response.Body, 8192)).Decode(&body); err == nil &&
		(body.Error.Type == "budget_exceeded" || body.Error.LiteLLMType == "budget_exceeded") {
		return &gatewayHTTPError{status, "budget_exceeded", "key budget exhausted"}
	}
	switch status {
	case http.StatusTooManyRequests:
		return &gatewayHTTPError{status, "rate_limit", "rate limit reached; retry after the current window"}
	case http.StatusUnauthorized:
		return &gatewayHTTPError{status, "unauthorized", "virtual key rejected"}
	case http.StatusForbidden:
		return &gatewayHTTPError{status, "forbidden", "access denied for this key"}
	default:
		return &gatewayHTTPError{status, "http_error", "gateway request failed"}
	}
}

func (c *Client) logGatewayCall(ctx context.Context, event, requestedModel string, started time.Time, response *http.Response, result *responseMetadata, err error) {
	attrs := []attribute.KeyValue{attribute.String("model", requestedModel)}
	if response != nil {
		attrs = append(attrs, attribute.Int("status", response.StatusCode))
		for _, field := range []struct{ name, header string }{
			{"request_id", "x-litellm-call-id"},
			{"model_group", "x-litellm-model-group"},
			{"deployment_id", "x-litellm-model-id"},
		} {
			if value := response.Header.Get(field.header); value != "" {
				attrs = append(attrs, attribute.String(field.name, value))
			}
		}
		if count, err := strconv.Atoi(response.Header.Get("x-litellm-attempted-fallbacks")); err == nil {
			attrs = append(attrs, attribute.Int("fallback_attempts", count))
		}
	}
	if result.Model != "" {
		attrs = append(attrs, attribute.String("response_model", result.Model))
	}
	if result.Usage != nil {
		attrs = append(attrs,
			attribute.Int64("prompt_tokens", result.Usage.Prompt),
			attribute.Int64("completion_tokens", result.Usage.Completion),
			attribute.Int64("total_tokens", result.Usage.Total))
	}
	outcome := "ok"
	if err != nil {
		outcome = "failed"
		kind := "request_failed"
		var httpErr *gatewayHTTPError
		if errors.As(err, &httpErr) {
			kind = httpErr.kind
		}
		attrs = append(attrs, attribute.String("error_kind", kind))
	}
	observability.End(ctx, c.logger, event, started, outcome, err != nil, attrs...)
}
