package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

type ServerConfig struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

func ReadConfig(path string) (map[string]ServerConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read MCP config: %w", err)
	}
	var config struct {
		Servers map[string]ServerConfig `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("decode MCP config: %w", err)
	}
	if config.Servers == nil {
		return nil, fmt.Errorf("MCP config must contain an mcpServers object")
	}
	for name, server := range config.Servers {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(server.Command) == "" {
			return nil, fmt.Errorf("MCP server %q requires a name and a command", name)
		}
	}
	return config.Servers, nil
}
