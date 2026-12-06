package agent

import (
	"context"
	"encoding/json"
	"fmt"

	"lab1/internal/sandbox"
)

func (w *Workspace) ShellTool() (Tool, error) {
	runner, err := sandbox.NewRunner(w.root.Name())
	if err != nil {
		return Tool{}, fmt.Errorf("prepare shell sandbox: %w", err)
	}
	return typedTool("shell",
		"Run a Bash or PowerShell 7+ script in an isolated Linux container. The workspace is read-only, /tmp is writable, and network access is disabled. Choose a relative workspace directory if needed.",
		`{"type":"object","properties":{"command":{"type":"string","minLength":1},"shell":{"type":"string","enum":["bash","pwsh"]},"workdir":{"type":"string"}},"required":["command"],"additionalProperties":false}`,
		func(ctx context.Context, request sandbox.Request) (string, error) {
			if request.WorkDir == "" {
				request.WorkDir = "."
			}
			path, info, err := w.localInfo(request.WorkDir)
			if err != nil {
				return "", err
			}
			if !info.IsDir() {
				return "", fmt.Errorf("workdir is not a directory: %s", path)
			}
			request.WorkDir = path
			result, err := runner.Run(ctx, request)
			if err != nil {
				return "", err
			}
			data, err := json.Marshal(result)
			return string(data), err
		}), nil
}
