package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type Tool struct {
	Name        string                                        `json:"name"`
	Description string                                        `json:"description"`
	Parameters  json.RawMessage                               `json:"parameters"`
	Run         func(context.Context, string) (string, error) `json:"-"`
}

type functionTool struct {
	Type     string `json:"type"`
	Function Tool   `json:"function"`
}

func typedTool[Args any](name, description, schema string, run func(context.Context, Args) (string, error)) Tool {
	return Tool{
		Name:        name,
		Description: description,
		Parameters:  json.RawMessage(schema),
		Run: func(ctx context.Context, arguments string) (string, error) {
			var args *Args
			decoder := json.NewDecoder(strings.NewReader(arguments))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&args); err != nil {
				return "", fmt.Errorf("decode %s arguments: %w", name, err)
			}
			if args == nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
				return "", fmt.Errorf("%s arguments must be a single JSON object", name)
			}
			return run(ctx, *args)
		},
	}
}
