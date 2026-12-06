package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

func TestCompleteReportsGatewayLimitsWithoutResponseBody(t *testing.T) {
	for _, test := range []struct {
		name        string
		status      int
		kind        string
		bodyType    string
		wantMessage string
	}{
		{"budget", http.StatusUnprocessableEntity, "budget_exceeded", "budget_exceeded", "budget exhausted"},
		{"budget with 429", http.StatusTooManyRequests, "budget_exceeded", "budget_exceeded", "budget exhausted"},
		{"rate limit", http.StatusTooManyRequests, "rate_limit", "throttling_error", "rate limit reached"},
		{"invalid key", http.StatusUnauthorized, "unauthorized", "auth_error", "virtual key rejected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			const secret = "private gateway error payload"
			var logs strings.Builder
			client := NewClient("test-key")
			client.logger = slog.New(slog.NewJSONHandler(&logs, nil))
			requests := 0
			client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
				requests++
				if got := request.Header.Get("Authorization"); got != "Bearer test-key" {
					t.Fatal("missing virtual key authorization")
				}
				return &http.Response{
					StatusCode: test.status,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"` + test.bodyType + `","message":"` + secret + `"}}`)),
				}, nil
			})

			_, err := client.Complete(context.Background(), []Message{UserMessage("test")}, nil)
			if err == nil || !strings.Contains(err.Error(), test.wantMessage) || requests != 1 {
				t.Fatalf("response error = %v, requests = %d", err, requests)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(logs.String(), secret) {
				t.Fatal("raw gateway error leaked")
			}
			if !strings.Contains(logs.String(), `"error_kind":"`+test.kind+`"`) {
				t.Errorf("unexpected gateway logs: %s", logs.String())
			}
		})
	}
}

func TestEmbedUsesLiteLLMGateway(t *testing.T) {
	client := NewClient("test-key")
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		var body map[string]string
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if request.URL.String() != gatewayBase+"/embeddings" ||
			request.Header.Get("Authorization") != "Bearer test-key" || body["model"] != "memory-embedding" ||
			body["input"] != "Любимый напиток: чай" {
			t.Fatalf("wrong embedding request: %s, %v", request.URL, body)
		}
		headers := make(http.Header)
		headers.Set("X-Litellm-Model-Id", "tested-embedding")
		return &http.Response{StatusCode: http.StatusOK, Header: headers,
			Body: io.NopCloser(strings.NewReader(`{"model":"memory-embedding","data":[{"embedding":[3,4]}]}`))}, nil
	})
	model, vector, err := client.Embed(context.Background(), "Любимый напиток: чай")
	if err != nil || model != "tested-embedding" || len(vector) != 2 || vector[0] != 3 || vector[1] != 4 {
		t.Fatalf("embedding = %s, %v, %v", model, vector, err)
	}
}

func TestCompleteDoesNotFollowGatewayRedirect(t *testing.T) {
	client := NewClient("test-key")
	requests := 0
	client.http.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		headers := make(http.Header)
		headers.Set("Location", "https://provider.invalid/v1/chat/completions")
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     headers,
			Body:       http.NoBody,
		}, nil
	})
	_, err := client.Complete(context.Background(), []Message{UserMessage("test")}, nil)
	if err == nil || requests != 1 {
		t.Fatalf("redirect: error = %v, requests = %d; wanted one failed call", err, requests)
	}
}
