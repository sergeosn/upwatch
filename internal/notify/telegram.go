package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// defaultRetryAfter is used for HTTP 429 without parameters.retry_after (FR-21 AC2).
	defaultRetryAfter = 30 * time.Second
	// maxResponseBytes bounds how much of a Telegram response is read.
	maxResponseBytes = 64 << 10
	redactedToken    = "<redacted>"
)

// Telegram delivers notifications through the Bot API sendMessage method
// (SPEC §9.2, FR-20). The send timeout comes from the caller's context
// (TELEGRAM_TIMEOUT is applied by the dispatcher).
type Telegram struct {
	apiURL string
	token  string
	chatID string
	client *http.Client
}

var _ Notifier = (*Telegram)(nil)

// NewTelegram returns a Telegram notifier for chatID. apiURL is the Bot API base
// URL (TELEGRAM_API_URL) without the /bot<token> part; a trailing slash is
// ignored. A nil client means a new http.Client with default settings.
func NewTelegram(apiURL, token, chatID string, client *http.Client) (*Telegram, error) {
	if token == "" || chatID == "" {
		return nil, errors.New("notify: telegram needs a bot token and a chat id")
	}
	u, err := url.Parse(apiURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("notify: telegram api url must be an absolute http(s) URL, got %q", apiURL)
	}
	if client == nil {
		client = &http.Client{}
	}
	return &Telegram{
		apiURL: strings.TrimRight(apiURL, "/"),
		token:  token,
		chatID: chatID,
		client: client,
	}, nil
}

type sendMessageRequest struct {
	ChatID             string             `json:"chat_id"`
	Text               string             `json:"text"`
	ParseMode          string             `json:"parse_mode"`
	LinkPreviewOptions linkPreviewOptions `json:"link_preview_options"`
}

type linkPreviewOptions struct {
	IsDisabled bool `json:"is_disabled"`
}

type apiResponse struct {
	OK          bool   `json:"ok"`
	Description string `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

// Send posts text to the configured chat. It maps the response per SPEC §9.2:
// 200 with ok=true → nil; 429 → *RetryAfterError; 400, 401, 403, 404 →
// *PermanentError; anything else (other status, ok=false, network error,
// timeout) → a retryable error. No returned error text contains the token (NFR-9).
func (t *Telegram) Send(ctx context.Context, text string) error {
	body, err := json.Marshal(sendMessageRequest{
		ChatID:             t.chatID,
		Text:               text,
		ParseMode:          "HTML",
		LinkPreviewOptions: linkPreviewOptions{IsDisabled: true},
	})
	if err != nil {
		return fmt.Errorf("telegram: encode request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiURL+"/bot"+t.token+"/sendMessage", bytes.NewReader(body))
	if err != nil {
		return t.redactErr("telegram: build request", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := t.client.Do(req)
	if err != nil {
		return t.redactErr("telegram: send", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return t.redactErr(fmt.Sprintf("telegram %d: read response", resp.StatusCode), err)
	}
	var r apiResponse
	decodeErr := json.Unmarshal(raw, &r)

	switch code := resp.StatusCode; {
	case code == http.StatusOK && decodeErr == nil && r.OK:
		return nil
	case code == http.StatusTooManyRequests:
		after := defaultRetryAfter
		if r.Parameters.RetryAfter > 0 {
			after = time.Duration(r.Parameters.RetryAfter) * time.Second
		}
		return &RetryAfterError{After: after}
	case code == http.StatusBadRequest, code == http.StatusUnauthorized,
		code == http.StatusForbidden, code == http.StatusNotFound:
		return &PermanentError{Status: code, Description: t.redact(t.description(code, r, decodeErr))}
	default:
		return fmt.Errorf("telegram %d: %s", code, t.redact(t.description(code, r, decodeErr)))
	}
}

// description is the API's description, or a fallback when it has none.
func (t *Telegram) description(code int, r apiResponse, decodeErr error) string {
	switch {
	case r.Description != "":
		return r.Description
	case decodeErr != nil:
		return "invalid response body"
	case code == http.StatusOK:
		return "response not ok"
	default:
		return http.StatusText(code)
	}
}

// redact replaces the bot token, raw and path-escaped, with <redacted> (NFR-9).
func (t *Telegram) redact(s string) string {
	s = strings.ReplaceAll(s, t.token, redactedToken)
	if esc := url.PathEscape(t.token); esc != t.token {
		s = strings.ReplaceAll(s, esc, redactedToken)
	}
	return s
}

// redactErr wraps err so that its text is redacted while errors.Is/As still
// see the cause (for example context.DeadlineExceeded).
func (t *Telegram) redactErr(prefix string, err error) error {
	return &redactedError{msg: prefix + ": " + t.redact(err.Error()), err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }
