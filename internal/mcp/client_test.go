package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDemoToolOverStdio(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "mcp-demo.exe")
	build := exec.Command("go", "build", "-o", binary, "../../cmd/mcp-demo")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build demo: %v\n%s", err, output)
	}

	ctx := context.Background()
	client, definitions, err := Connect(ctx, ServerConfig{Command: binary}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	tools := AgentTools("text", client, definitions, make(map[string]bool))
	if len(tools) != 1 || tools[0].Name != "mcp_text_count_words" ||
		!strings.Contains(string(tools[0].Parameters), `"required":["text"]`) {
		t.Fatalf("unexpected tool registration: %+v", tools)
	}

	tool := tools[0]
	if _, err := tool.Run(ctx, `{}`); err == nil || !strings.Contains(err.Error(), "text is required") {
		t.Fatalf("expected tool error, got %v", err)
	}
	if result, err := tool.Run(ctx, `{"text":"one\nдва three"}`); err != nil || result != "Word count: 3" {
		t.Fatalf("tool result = %q, %v", result, err)
	}

	client.Close()
	if _, err := tool.Run(ctx, `{"text":"test"}`); err == nil {
		t.Fatal("expected a closed connection error")
	}
}

func TestTimedOutRequestClosesServer(t *testing.T) {
	const childArg = "mcp-stalled-process"
	if os.Args[len(os.Args)-1] == childArg {
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client, err := start(ServerConfig{Command: executable, Args: []string{
		"-test.run=^TestTimedOutRequestClosesServer$", "--", childArg,
	}}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var result json.RawMessage
	if err := client.call(ctx, "ping", nil, &result); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("request error = %v; want deadline exceeded", err)
	}
	select {
	case <-client.exited:
	default:
		t.Fatal("server process was not reaped after timeout")
	}
}
