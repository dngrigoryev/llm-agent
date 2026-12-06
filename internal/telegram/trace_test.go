package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"lab1/internal/agent"
	"lab1/internal/observability"
	"lab1/internal/store"
	"lab1/internal/worker"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace/noop"
)

func TestTraceFollowsTelegramTaskAcrossStores(t *testing.T) {
	ctx := context.Background()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(noop.NewTracerProvider())
		if err := provider.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(t.TempDir(), "agent.db")
	botStore, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer botStore.Close()
	workerStore, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer workerStore.Close()

	const file = "trace-example.txt"
	const content = "private content for trace test"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	workspace, err := agent.OpenWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.Close()

	gateway := &traceGateway{fallback: http.DefaultTransport, t: t}
	http.DefaultTransport = gateway
	defer func() { http.DefaultTransport = gateway.fallback }()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":1}}`)
	}))
	defer server.Close()
	client, err := NewClient("123:local_test")
	if err != nil {
		t.Fatal(err)
	}
	client.baseURL = server.URL

	b := bot{client: client, store: botStore, ownerID: 42, conversation: dir}
	var incoming update
	if err := json.Unmarshal([]byte(`{"update_id":4,"message":{"from":{"id":42},"chat":{"id":42,"type":"private"},"text":"Read trace-example.txt"}}`), &incoming); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.accept(ctx, incoming); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := worker.New(workerStore, agent.NewClient("gateway-test-key"), workspace, dir, agent.DefaultContextTokens)
	if err != nil {
		t.Fatal(err)
	}
	if err := jobs.Resume(ctx, nil); err != nil {
		t.Fatal(err)
	}
	reply, err := botStore.NextTelegramReply(ctx, dir, client.botID, 42)
	if err != nil || reply == nil || reply.Result != content {
		t.Fatalf("reply = %+v, %v", reply, err)
	}
	if err := b.deliverPart(ctx, *reply); err != nil {
		t.Fatal(err)
	}

	spans := recorder.Ended()
	var names []string
	for _, span := range spans {
		names = append(names, span.Name())
	}
	want := []string{"task.enqueue", "task.queue", "memory.lookup", "litellm.completion", "tool.execute", "litellm.completion", "task.execute", "telegram.deliver"}
	if !slices.Equal(names, want) {
		t.Fatalf("spans = %v; want %v", names, want)
	}
	traceID := spans[0].SpanContext().TraceID()
	for _, span := range spans {
		attrs := span.Attributes()
		if span.SpanContext().TraceID() != traceID ||
			!slices.Contains(attrs, attribute.Int64("task_id", reply.TaskID)) ||
			!slices.Contains(attrs, attribute.String("channel", "telegram")) {
			t.Errorf("%s lost trace or task context: %v", span.Name(), attrs)
		}
		if strings.Contains(fmt.Sprint(attrs), content) || strings.Contains(fmt.Sprint(attrs), file) {
			t.Errorf("%s recorded dialogue data", span.Name())
		}
	}
	if !spans[1].Parent().IsRemote() || spans[1].Parent().SpanID() != spans[0].SpanContext().SpanID() ||
		spans[7].Parent().SpanID() != spans[0].SpanContext().SpanID() {
		t.Fatal("SQLite did not preserve the producer span for the worker and delivery")
	}
	if !slices.Contains(spans[4].Attributes(), attribute.String("tool", "read_file")) {
		t.Fatal("the read_file span has no tool name")
	}
	for i, span := range []sdktrace.ReadOnlySpan{spans[3], spans[5]} {
		if span.Parent().SpanID() != spans[6].SpanContext().SpanID() ||
			!slices.Contains(span.Attributes(), attribute.String("request_id", fmt.Sprintf("call-%d", i+1))) ||
			!slices.Contains(span.Attributes(), attribute.Int64("prompt_tokens", 50)) {
			t.Errorf("missing gateway correlation on model call %d: %v", i+1, span.Attributes())
		}
	}
	var logs strings.Builder
	logCtx := reply.Trace.Continue(ctx, reply.TaskID, "telegram")
	observability.NewLogger(&logs).InfoContext(logCtx, "correlation")
	if !strings.Contains(logs.String(), traceID.String()) || !strings.Contains(logs.String(), `"channel":"telegram"`) ||
		!strings.Contains(logs.String(), fmt.Sprintf(`"task_id":%d`, reply.TaskID)) {
		t.Fatalf("missing JSON log correlation: %s", logs.String())
	}
}

type traceGateway struct {
	fallback http.RoundTripper
	t        *testing.T
	requests int
}

func (g *traceGateway) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "127.0.0.1:4001" {
		return g.fallback.RoundTrip(req)
	}
	g.requests++
	if req.Header.Get("traceparent") == "" {
		g.t.Error("gateway request has no traceparent")
	}
	body := `{"model":"assistant","usage":{"prompt_tokens":50,"completion_tokens":12,"total_tokens":62},"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"read","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"trace-example.txt\"}"}}]},"finish_reason":"tool_calls"}]}`
	if g.requests == 2 {
		body = `{"model":"assistant","usage":{"prompt_tokens":50,"completion_tokens":12,"total_tokens":62},"choices":[{"message":{"role":"assistant","content":"private content for trace test"},"finish_reason":"stop"}]}`
	}
	if g.requests > 2 {
		return nil, fmt.Errorf("unexpected gateway call %d", g.requests)
	}
	response := httptest.NewRecorder()
	response.Header().Set("X-LiteLLM-Call-ID", fmt.Sprintf("call-%d", g.requests))
	fmt.Fprint(response, body)
	return response.Result(), nil
}
