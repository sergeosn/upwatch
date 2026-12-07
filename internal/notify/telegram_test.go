package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	testToken  = "123456:AAE-secret_Token" //nolint:gosec // G101: fake token for tests.
	testChatID = "-100123"
)

// fakeTelegram starts a server that answers every request with status and body,
// and records the last request path and decoded JSON body.
type fakeTelegram struct {
	srv  *httptest.Server
	path chan string
	body chan map[string]any
}

func newFakeTelegram(t *testing.T, status int, respBody string) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{path: make(chan string, 1), body: make(chan map[string]any, 1)}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &got)
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			got = map[string]any{"bad_request": r.Method + " " + r.Header.Get("Content-Type")}
		}
		f.path <- r.URL.Path
		f.body <- got
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, respBody)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func newTestTelegram(t *testing.T, apiURL string, client *http.Client) *Telegram {
	t.Helper()
	tg, err := NewTelegram(apiURL, testToken, testChatID, client)
	if err != nil {
		t.Fatalf("NewTelegram: %v", err)
	}
	return tg
}

func assertNoToken(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), testToken) {
		t.Errorf("error text contains the bot token: %q", err.Error())
	}
}

// FR-20 AC3: exact request body and path.
func TestTelegramRequest(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t, http.StatusOK, `{"ok":true,"result":{}}`)
	tg := newTestTelegram(t, f.srv.URL+"/", nil) // trailing slash is ignored

	text := "🔴 <b>DOWN</b> · A &amp; B\nhttps://example.com"
	if err := tg.Send(context.Background(), text); err != nil {
		t.Fatalf("Send() = %v, want nil", err)
	}
	if got, want := <-f.path, "/bot"+testToken+"/sendMessage"; got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	want := map[string]any{
		"chat_id":              testChatID,
		"text":                 text,
		"parse_mode":           "HTML",
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if got := <-f.body; !reflect.DeepEqual(got, want) {
		t.Errorf("body = %#v, want %#v", got, want)
	}
}

func TestTelegramResponseMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		status    int
		body      string
		wantNil   bool
		wantPerm  *PermanentError
		wantAfter time.Duration
		wantText  string // for retryable errors
	}{
		{name: "200 ok", status: 200, body: `{"ok":true}`, wantNil: true},
		{name: "200 ok false", status: 200, body: `{"ok":false,"description":"weird"}`, wantText: "telegram 200: weird"},
		{name: "200 invalid json", status: 200, body: `not json`, wantText: "telegram 200: invalid response body"},
		{name: "429 with retry_after", status: 429, body: `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 7","parameters":{"retry_after":7}}`, wantAfter: 7 * time.Second},
		{name: "429 without retry_after", status: 429, body: `{"ok":false,"error_code":429}`, wantAfter: 30 * time.Second},
		{name: "429 empty body", status: 429, body: ``, wantAfter: 30 * time.Second},
		{name: "400", status: 400, body: `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`, wantPerm: &PermanentError{Status: 400, Description: "Bad Request: chat not found"}},
		{name: "401", status: 401, body: `{"ok":false,"error_code":401,"description":"Unauthorized"}`, wantPerm: &PermanentError{Status: 401, Description: "Unauthorized"}},
		{name: "403 no description", status: 403, body: `{"ok":false}`, wantPerm: &PermanentError{Status: 403, Description: "Forbidden"}},
		{name: "404 html body", status: 404, body: `<html>`, wantPerm: &PermanentError{Status: 404, Description: "invalid response body"}},
		{name: "500", status: 500, body: `{"ok":false,"error_code":500,"description":"Internal Server Error"}`, wantText: "telegram 500: Internal Server Error"},
		{name: "502 empty", status: 502, body: ``, wantText: "telegram 502: invalid response body"},
		{name: "302 other status", status: 302, body: `{}`, wantText: "telegram 302: Found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newFakeTelegram(t, tt.status, tt.body)
			err := newTestTelegram(t, f.srv.URL, nil).Send(context.Background(), "hi")
			assertNoToken(t, err)

			var perm *PermanentError
			var ra *RetryAfterError
			switch {
			case tt.wantNil:
				if err != nil {
					t.Fatalf("Send() = %v, want nil", err)
				}
			case tt.wantPerm != nil:
				if !errors.As(err, &perm) || *perm != *tt.wantPerm {
					t.Fatalf("Send() = %#v, want %#v", err, tt.wantPerm)
				}
			case tt.wantAfter != 0:
				if !errors.As(err, &ra) || ra.After != tt.wantAfter {
					t.Fatalf("Send() = %#v, want RetryAfterError{%s}", err, tt.wantAfter)
				}
			default:
				if err == nil || errors.As(err, &perm) || errors.As(err, &ra) {
					t.Fatalf("Send() = %#v, want a plain retryable error", err)
				}
				if err.Error() != tt.wantText {
					t.Errorf("Error() = %q, want %q", err.Error(), tt.wantText)
				}
			}
		})
	}
}

func TestTelegramTimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := newTestTelegram(t, srv.URL, nil).Send(ctx, "hi")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send() = %v, want context.DeadlineExceeded", err)
	}
	var perm *PermanentError
	var ra *RetryAfterError
	if errors.As(err, &perm) || errors.As(err, &ra) {
		t.Fatalf("timeout must be retryable, got %#v", err)
	}
	if !strings.Contains(err.Error(), "bot<redacted>/sendMessage") {
		t.Errorf("Error() = %q, want the redacted URL", err.Error())
	}
	assertNoToken(t, err)
}

// NFR-9: errors from a closed port and from a 500 response hide the token.
func TestTelegramRedaction(t *testing.T) {
	t.Parallel()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedURL := "http://" + ln.Addr().String()
	_ = ln.Close()

	sendErr := newTestTelegram(t, closedURL, nil).Send(context.Background(), "hi")
	if sendErr == nil {
		t.Fatal("Send() to a closed port = nil, want an error")
	}
	assertNoToken(t, sendErr)
	if !strings.Contains(sendErr.Error(), "bot<redacted>") {
		t.Errorf("Error() = %q, want bot<redacted> in the URL", sendErr.Error())
	}

	// A server that echoes the token back in its description.
	f := newFakeTelegram(t, http.StatusInternalServerError, `{"ok":false,"description":"bad token `+testToken+`"}`)
	sendErr = newTestTelegram(t, f.srv.URL, nil).Send(context.Background(), "hi")
	assertNoToken(t, sendErr)
	if want := "telegram 500: bad token <redacted>"; sendErr == nil || sendErr.Error() != want {
		t.Errorf("Error() = %v, want %q", sendErr, want)
	}

	f = newFakeTelegram(t, http.StatusUnauthorized, `{"ok":false,"description":"token `+testToken+` revoked"}`)
	sendErr = newTestTelegram(t, f.srv.URL, nil).Send(context.Background(), "hi")
	assertNoToken(t, sendErr)
}

func TestTelegramRedactEscaped(t *testing.T) {
	t.Parallel()
	tg := &Telegram{token: "a/b c"}
	if got := tg.redact("x a/b c y a%2Fb%20c z"); got != "x <redacted> y <redacted> z" {
		t.Errorf("redact = %q", got)
	}
}

func TestNewTelegramValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, apiURL, token, chat string
	}{
		{"empty token", "https://api.telegram.org", "", testChatID},
		{"empty chat", "https://api.telegram.org", testToken, ""},
		{"relative url", "/api", testToken, testChatID},
		{"bad scheme", "ftp://api.telegram.org", testToken, testChatID},
		{"unparsable", "http://[::1", testToken, testChatID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewTelegram(tt.apiURL, tt.token, tt.chat, nil)
			if err == nil {
				t.Fatal("NewTelegram() = nil error, want an error")
			}
			if tt.token != "" && strings.Contains(err.Error(), tt.token) {
				t.Errorf("error contains the token: %v", err)
			}
		})
	}
	if _, err := NewTelegram("https://api.telegram.org", testToken, "@channel", http.DefaultClient); err != nil {
		t.Errorf("valid config: %v", err)
	}
}
