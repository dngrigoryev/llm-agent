package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"lab1/internal/agent"
)

const maxToolNameLength = 64

var invalidToolName = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

func (c *Client) listTools(ctx context.Context) ([]Tool, error) {
	var tools []Tool
	cursors := make(map[string]bool)
	names := make(map[string]bool)
	params := make(map[string]string)
	for {
		var page struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := c.call(ctx, "tools/list", params, &page); err != nil {
			return nil, err
		}
		for _, tool := range page.Tools {
			if tool.Name == "" || names[tool.Name] || !isJSONObject(tool.InputSchema) {
				return nil, fmt.Errorf("invalid or duplicate MCP tool definition %q", tool.Name)
			}
			names[tool.Name] = true
			tools = append(tools, tool)
		}
		if page.NextCursor == "" {
			return tools, nil
		}
		if cursors[page.NextCursor] {
			return nil, fmt.Errorf("MCP tools/list repeated a page cursor")
		}
		cursors[page.NextCursor] = true
		params["cursor"] = page.NextCursor
	}
}

func AgentTools(server string, client *Client, definitions []Tool, usedNames map[string]bool) []agent.Tool {
	tools := make([]agent.Tool, 0, len(definitions))
	for _, tool := range definitions {
		tools = append(tools, agent.Tool{
			Name:        agentToolName(server, tool.Name, usedNames),
			Description: tool.Description,
			Parameters:  tool.InputSchema,
			Run: func(ctx context.Context, arguments string) (string, error) {
				return client.callTool(ctx, tool.Name, json.RawMessage(arguments))
			},
		})
	}
	return tools
}

func agentToolName(server, tool string, used map[string]bool) string {
	base := invalidToolName.ReplaceAllString("mcp_"+server+"_"+tool, "_")
	suffix := ""
	for index := 2; ; index++ {
		name := base[:min(len(base), maxToolNameLength-len(suffix))] + suffix
		if !used[name] {
			used[name] = true
			return name
		}
		suffix = "_" + strconv.Itoa(index)
	}
}

func (c *Client) callTool(ctx context.Context, name string, arguments json.RawMessage) (string, error) {
	if !isJSONObject(arguments) {
		return "", fmt.Errorf("MCP tool arguments must be a JSON object")
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	}
	params := struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{name, arguments}
	if err := c.call(ctx, "tools/call", params, &result); err != nil {
		return "", err
	}
	var parts []string
	for _, content := range result.Content {
		if content.Type == "text" {
			parts = append(parts, content.Text)
		}
	}
	if isJSONObject(result.StructuredContent) {
		parts = append(parts, string(result.StructuredContent))
	}
	text := strings.Join(parts, "\n")
	if result.IsError {
		if text == "" {
			text = "server returned a tool error"
		}
		return "", fmt.Errorf("MCP tool %s: %s", name, text)
	}
	if len(parts) == 0 && len(result.Content) > 0 {
		return "", fmt.Errorf("MCP tool %s returned no supported content", name)
	}
	return text, nil
}

func isJSONObject(data []byte) bool {
	data = bytes.TrimSpace(data)
	return len(data) > 0 && data[0] == '{' && json.Valid(data)
}
