package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	protocolVersion = "2025-11-25"
	requestTimeout  = 15 * time.Second
	shutdownTimeout = 500 * time.Millisecond
	maxMessageBytes = 1024 * 1024
)

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type Client struct {
	command   *exec.Cmd
	input     *os.File
	output    *os.File
	exited    chan struct{}
	closed    chan struct{}
	responses chan rpcMessage
	readErr   error
	closeOnce sync.Once
	writeMu   sync.Mutex
	requestMu sync.Mutex
	nextID    int
}

func Connect(ctx context.Context, config ServerConfig, stderr io.Writer) (*Client, []Tool, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	client, err := start(config, stderr)
	if err != nil {
		return nil, nil, err
	}
	if err := client.initialize(ctx); err != nil {
		client.Close()
		return nil, nil, err
	}
	tools, err := client.listTools(ctx)
	if err != nil {
		client.Close()
		return nil, nil, err
	}
	return client, tools, nil
}

func start(config ServerConfig, stderr io.Writer) (*Client, error) {
	serverInput, clientInput, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer serverInput.Close()

	clientOutput, serverOutput, err := os.Pipe()
	if err != nil {
		clientInput.Close()
		return nil, err
	}
	defer serverOutput.Close()

	command := exec.Command(config.Command, config.Args...)
	command.Stdin, command.Stdout, command.Stderr = serverInput, serverOutput, stderr
	command.Env = slices.DeleteFunc(command.Environ(), func(variable string) bool {
		name, _, _ := strings.Cut(variable, "=")
		return strings.EqualFold(name, "LITELLM_MASTER_KEY") || strings.EqualFold(name, "LITELLM_API_KEY") ||
			strings.EqualFold(name, "TELEGRAM_BOT_TOKEN")
	})
	command.WaitDelay = shutdownTimeout
	if err := command.Start(); err != nil {
		clientInput.Close()
		clientOutput.Close()
		return nil, fmt.Errorf("start MCP server: %w", err)
	}

	client := &Client{
		command:   command,
		input:     clientInput,
		output:    clientOutput,
		exited:    make(chan struct{}),
		closed:    make(chan struct{}),
		responses: make(chan rpcMessage, 1),
	}
	go func() {
		command.Wait()
		close(client.exited)
	}()
	go client.receive()
	return client, nil
}

func (c *Client) Close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.input.Close()
		timer := time.NewTimer(shutdownTimeout)
		defer timer.Stop()
		select {
		case <-c.exited:
		case <-timer.C:
			c.command.Process.Kill()
			<-c.exited
		}
		c.output.Close()
	})
}

func (c *Client) initialize(ctx context.Context) error {
	var info struct {
		ProtocolVersion string `json:"protocolVersion"`
		Capabilities    struct {
			Tools *struct{} `json:"tools"`
		} `json:"capabilities"`
	}
	params := map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "lab1-agent", "version": "0.1.0"},
	}
	if err := c.call(ctx, "initialize", params, &info); err != nil {
		return err
	}
	switch info.ProtocolVersion {
	case protocolVersion, "2025-06-18", "2025-03-26", "2024-11-05":
	default:
		return fmt.Errorf("unsupported MCP protocol version %q", info.ProtocolVersion)
	}
	if info.Capabilities.Tools == nil {
		return fmt.Errorf("MCP server does not advertise tools")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	return c.send(ctx, rpcMessage{JSONRPC: "2.0", Method: "notifications/initialized"})
}

func (c *Client) call(ctx context.Context, method string, params any, result any) error {
	c.requestMu.Lock()
	defer c.requestMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	c.nextID++
	id := json.RawMessage(strconv.Itoa(c.nextID))
	err := c.send(ctx, rpcMessage{JSONRPC: "2.0", ID: id, Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("MCP %s: %w", method, err)
	}
	select {
	case <-ctx.Done():
		c.Close()
		return fmt.Errorf("MCP %s: %w", method, ctx.Err())
	case <-c.closed:
		return fmt.Errorf("MCP %s: connection closed", method)
	case response, ok := <-c.responses:
		if !ok {
			c.Close()
			return fmt.Errorf("MCP %s: %w", method, c.readErr)
		}
		if string(response.ID) != string(id) {
			c.Close()
			return fmt.Errorf("MCP %s: unexpected response ID %s", method, response.ID)
		}
		if response.Error != nil {
			return fmt.Errorf("MCP %s: %s (%d)", method, response.Error.Message, response.Error.Code)
		}
		if err := json.Unmarshal(response.Result, result); err != nil {
			return fmt.Errorf("decode MCP %s result: %w", method, err)
		}
		return nil
	}
}

func (c *Client) send(ctx context.Context, message rpcMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		done <- json.NewEncoder(c.input).Encode(message)
	}()
	select {
	case <-ctx.Done():
		c.Close()
		return ctx.Err()
	case <-c.closed:
		return fmt.Errorf("MCP connection closed")
	case err := <-done:
		if err != nil {
			c.Close()
		}
		return err
	}
}

func (c *Client) receive() {
	defer close(c.responses)
	scanner := bufio.NewScanner(c.output)
	scanner.Buffer(make([]byte, 4096), maxMessageBytes)
	for scanner.Scan() {
		var message rpcMessage
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			c.readErr = fmt.Errorf("decode MCP message: %w", err)
			return
		}
		if message.JSONRPC != "2.0" {
			c.readErr = fmt.Errorf("unexpected MCP JSON-RPC version %q", message.JSONRPC)
			return
		}
		if message.Method != "" {
			if len(message.ID) > 0 {
				c.replyToServer(message)
			}
			continue
		}
		select {
		case c.responses <- message:
		case <-c.closed:
			c.readErr = io.EOF
			return
		}
	}
	c.readErr = scanner.Err()
	if c.readErr == nil {
		c.readErr = io.EOF
	}
}

func (c *Client) replyToServer(message rpcMessage) {
	response := rpcMessage{JSONRPC: "2.0", ID: message.ID}
	if message.Method == "ping" {
		response.Result = json.RawMessage(`{}`)
	} else {
		response.Error = &rpcError{Code: -32601, Message: "Unsupported method: " + message.Method}
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	c.send(ctx, response)
}
