package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"lab1/internal/observability"

	"go.opentelemetry.io/otel/trace"
)

const embeddingModel = "memory-embedding"

func (c *Client) Embed(ctx context.Context, text string) (_ string, _ []float32, err error) {
	started := time.Now()
	ctx, _ = observability.Start(ctx, "litellm.embedding", trace.WithSpanKind(trace.SpanKindClient))
	var response *http.Response
	var result struct {
		responseMetadata
		Data []struct {
			Vector []float32 `json:"embedding"`
		} `json:"data"`
	}
	defer func() {
		c.logGatewayCall(ctx, "LiteLLM embedding", embeddingModel, started, response, &result.responseMetadata, err)
	}()
	params := struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}{Model: embeddingModel, Input: text}
	response, err = c.postJSON(ctx, gatewayBase+"/embeddings", params)
	if err != nil {
		return "", nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", nil, readGatewayError(response)
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		return "", nil, fmt.Errorf("decode LiteLLM embedding: %w", err)
	}
	if len(result.Data) != 1 || len(result.Data[0].Vector) == 0 {
		return "", nil, fmt.Errorf("LiteLLM returned no usable embedding")
	}
	modelID := response.Header.Get("x-litellm-model-id")
	if modelID == "" {
		modelID = result.Model
	}
	if modelID == "" {
		modelID = embeddingModel
	}
	return modelID, result.Data[0].Vector, nil
}
