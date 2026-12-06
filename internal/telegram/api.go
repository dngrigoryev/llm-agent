package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const longPollSeconds = 25

type Client struct {
	botID   int64
	baseURL string
	http    *http.Client
}

type update struct {
	ID      int64    `json:"update_id"`
	Message *message `json:"message"`
}

type message struct {
	From *struct {
		ID int64 `json:"id"`
	} `json:"from"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
	Text string `json:"text"`
}

type apiError struct {
	method     string
	code       int
	retryAfter time.Duration
}

func NewClient(token string) (*Client, error) {
	prefix, secret, found := strings.Cut(strings.TrimSpace(token), ":")
	botID, err := strconv.ParseInt(prefix, 10, 64)
	if !found || err != nil || botID <= 0 || secret == "" || strings.IndexFunc(secret, func(char rune) bool {
		return !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' ||
			char >= '0' && char <= '9' || char == '_' || char == '-')
	}) >= 0 {
		return nil, fmt.Errorf("set TELEGRAM_BOT_TOKEN to the token from BotFather")
	}
	return &Client{
		botID: botID, baseURL: "https://api.telegram.org/bot" + prefix + ":" + secret,
		http: &http.Client{
			Timeout: (longPollSeconds + 15) * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *Client) getUpdates(ctx context.Context, offset int64) ([]update, error) {
	request := struct {
		Offset  int64    `json:"offset,omitempty"`
		Timeout int      `json:"timeout"`
		Allowed []string `json:"allowed_updates"`
	}{Offset: offset, Timeout: longPollSeconds, Allowed: []string{"message"}}
	var updates []update
	err := c.call(ctx, "getUpdates", request, &updates)
	return updates, err
}

func (c *Client) sendMessage(ctx context.Context, chatID int64, text string) error {
	request := struct {
		ChatID int64  `json:"chat_id"`
		Text   string `json:"text"`
	}{ChatID: chatID, Text: text}
	return c.call(ctx, "sendMessage", request, nil)
}

func (c *Client) call(ctx context.Context, method string, params, result any) error {
	payload, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("Telegram %s: cannot encode request", method)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/"+method, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("Telegram %s: cannot create request", method)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &apiError{method: method}
	}
	defer response.Body.Close()
	var body struct {
		OK         bool            `json:"ok"`
		Result     json.RawMessage `json:"result"`
		Code       int             `json:"error_code"`
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(response.Body, 4*1024*1024)).Decode(&body)
	if response.StatusCode != http.StatusOK || !body.OK {
		code := body.Code
		if code == 0 && response.StatusCode != http.StatusOK {
			code = response.StatusCode
		}
		seconds := body.Parameters.RetryAfter
		if seconds <= 0 {
			seconds, _ = strconv.Atoi(response.Header.Get("Retry-After"))
		}
		var retryAfter time.Duration
		if seconds > 0 && seconds <= 86400 {
			retryAfter = time.Duration(seconds) * time.Second
		}
		return &apiError{method: method, code: code, retryAfter: retryAfter}
	}
	if decodeErr != nil || result != nil && json.Unmarshal(body.Result, result) != nil {
		return &apiError{method: method}
	}
	return nil
}

func (e *apiError) Error() string {
	switch e.code {
	case 0:
		return fmt.Sprintf("Telegram %s: network or response error", e.method)
	case http.StatusUnauthorized, http.StatusNotFound:
		return fmt.Sprintf("Telegram %s: bot token rejected (HTTP %d)", e.method, e.code)
	case http.StatusConflict:
		return fmt.Sprintf("Telegram %s: another poller or a webhook is active (HTTP 409)", e.method)
	default:
		return fmt.Sprintf("Telegram %s failed (HTTP %d)", e.method, e.code)
	}
}

func (e *apiError) temporary() bool {
	return e.code == 0 || e.code == http.StatusTooManyRequests || e.code >= 500
}
