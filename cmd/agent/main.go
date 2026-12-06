package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"lab1/internal/agent"
	"lab1/internal/mcp"
	"lab1/internal/observability"
	"lab1/internal/store"
	"lab1/internal/telegram"
	"lab1/internal/worker"
)

func main() {
	path := flag.String("workspace", ".", "workspace directory")
	mcpConfig := flag.String("mcp-config", "", "MCP servers JSON config")
	contextTokens := flag.Int("context-tokens", agent.DefaultContextTokens, "context window limit in tokens")
	database := flag.String("db", "", "SQLite path (default in the user config directory)")
	telegramMode := flag.Bool("telegram", false, "run the Telegram bot instead of the terminal")
	flag.Parse()
	slog.SetDefault(observability.NewLogger(os.Stderr))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, *path, *mcpConfig, *database, *contextTokens, *telegramMode); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, path, mcpConfig, database string, contextTokens int, telegramMode bool) error {
	shutdown, err := observability.Configure(ctx)
	if err != nil {
		return fmt.Errorf("configure OpenTelemetry: %w", err)
	}
	defer shutdown()
	var bot *telegram.Client
	var ownerID int64
	if telegramMode {
		var err error
		bot, err = telegram.NewClient(os.Getenv("TELEGRAM_BOT_TOKEN"))
		if err != nil {
			return err
		}
		ownerID, err = strconv.ParseInt(strings.TrimSpace(os.Getenv("TELEGRAM_OWNER_ID")), 10, 64)
		if err != nil || ownerID <= 0 {
			return fmt.Errorf("set TELEGRAM_OWNER_ID to your numeric Telegram user ID")
		}
	}
	apiKey := strings.TrimSpace(os.Getenv("LITELLM_API_KEY"))
	if apiKey == "" {
		return fmt.Errorf("set LITELLM_API_KEY to a LiteLLM virtual key")
	}
	if apiKey == strings.TrimSpace(os.Getenv("LITELLM_MASTER_KEY")) {
		return fmt.Errorf("LITELLM_API_KEY must be a virtual key, not the master key")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	conversation, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return err
	}
	workspace, err := agent.OpenWorkspace(conversation)
	if err != nil {
		return err
	}
	defer workspace.Close()

	shell, err := workspace.ShellTool()
	if err != nil {
		return err
	}
	tools := []agent.Tool{shell}
	if mcpConfig != "" {
		servers, err := mcp.ReadConfig(mcpConfig)
		if err != nil {
			return err
		}
		usedNames := make(map[string]bool)
		for _, name := range slices.Sorted(maps.Keys(servers)) {
			client, definitions, err := mcp.Connect(ctx, servers[name], os.Stderr)
			if ctx.Err() != nil {
				if client != nil {
					client.Close()
				}
				return nil
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "MCP %s: %v\n", name, err)
				continue
			}
			defer client.Close()
			tools = append(tools, mcp.AgentTools(name, client, definitions, usedNames)...)
		}
	}

	if database == "" {
		database, err = store.DefaultPath()
		if err != nil {
			return err
		}
	}
	state, err := store.Open(ctx, database)
	if err != nil {
		return err
	}
	defer state.Close()
	jobs, err := worker.New(state, agent.NewClient(apiKey), workspace, conversation, contextTokens, tools...)
	if err != nil {
		return err
	}
	if bot != nil {
		return telegram.Run(ctx, bot, state, jobs, conversation, ownerID)
	}
	return runCLI(ctx, jobs, os.Stdin, os.Stdout, os.Stderr)
}

func runCLI(ctx context.Context, jobs *worker.Worker, input io.Reader, output, errors io.Writer) error {
	if err := jobs.Resume(ctx, func(task store.Task) {
		if task.Status == store.Done {
			fmt.Fprintf(output, "[task %d] %s\n", task.ID, task.Result)
		} else {
			fmt.Fprintf(errors, "[task %d] %s\n", task.ID, task.Error)
		}
	}); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	lines := make(chan string)
	var scanErr error
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(input)
		scanner.Buffer(make([]byte, 4096), 1024*1024)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
		scanErr = scanner.Err()
	}()

	for {
		fmt.Fprint(output, "> ")
		var text string
		var ok bool
		select {
		case <-ctx.Done():
			return nil
		case text, ok = <-lines:
			if !ok {
				return scanErr
			}
		}
		command := strings.TrimSpace(text)
		switch command {
		case "/exit":
			return nil
		case "/queue":
			fmt.Fprintln(errors, "Usage: /queue <request>")
			continue
		case "":
			continue
		}
		if queued, ok := strings.CutPrefix(command, "/queue "); ok {
			id, err := jobs.Enqueue(ctx, strings.TrimSpace(queued))
			if err != nil {
				fmt.Fprintln(errors, err)
			} else {
				fmt.Fprintf(output, "Queued task %d\n", id)
			}
			continue
		}

		reply, err := jobs.RunTurn(ctx, text)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			fmt.Fprintln(errors, err)
			continue
		}
		fmt.Fprintln(output, reply)
	}
}
