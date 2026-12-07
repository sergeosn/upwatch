//go:build e2e

// Package e2e runs the whole service in-process (app.Run) against a
// testcontainers PostgreSQL database and a controllable target server
// (SPEC §13.1, §13.3).
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sergeosn/upwatch/internal/app"
	"github.com/sergeosn/upwatch/internal/config"
	"github.com/sergeosn/upwatch/internal/storage/postgres/pgtest"
)

const (
	// startTimeout bounds the time from app.Run to the started hook.
	startTimeout = 30 * time.Second
	// stopTimeout bounds the time app.Run may take to return after cancel.
	stopTimeout = 15 * time.Second
	// requestTimeout bounds every API request made by the client.
	requestTimeout = 5 * time.Second
	// pollInterval is how often waitFor re-evaluates its condition.
	pollInterval = 20 * time.Millisecond
)

var testDB *pgtest.DB

func TestMain(m *testing.M) { os.Exit(pgtest.Main(m, &testDB)) }

// testInfo is the build information the in-process service reports.
var testInfo = app.BuildInfo{Version: "e2e", Commit: "none", Date: "unknown"}

// syncBuffer collects the service's log lines; app.Run writes from several
// goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// e2eConfig is the common configuration of SPEC §13.3. It is built from the
// defaults without Validate, so scenarios may use values that config.Load
// would reject (PLAN S-1). Flapping keys are added here by the task that
// introduces them. The SSRF guard is off because every target runs
// on 127.0.0.1; E2E-7 turns it back on.
func e2eConfig() config.Config {
	cfg := config.Defaults()
	cfg.SSRFAllowPrivate = true
	cfg.DatabaseURL = testDB.DSN()
	cfg.MigrateOnStart = true
	cfg.HTTPAddr = "127.0.0.1:0"
	cfg.MinInterval = time.Second
	cfg.DefaultTimeout = time.Second
	cfg.CheckRetries = 0
	cfg.FailureThreshold = 3
	cfg.RecoveryThreshold = 2
	cfg.FlapThreshold = 0 // SPEC §13: flapping off except in E2E-5
	// The dispatcher re-polls an empty outbox at the lowest allowed interval
	// so delivery adds at most 100 ms to the NFR-18 detection budget.
	cfg.NotifyPollInterval = 100 * time.Millisecond
	return cfg
}

// service is one running instance of the application.
type service struct {
	api      *apiClient
	telegram *fakeTelegram // receives every notification of this instance
	addr     string        // host:port the HTTP server is bound to
	logs     *syncBuffer
	// stop cancels the run context and waits up to stopTimeout for app.Run
	// to return, then returns its result. Later calls return the same result.
	stop func() error
}

// startApp resets the database, starts a fake Telegram server, runs app.Run
// in a goroutine with the common e2e configuration pointed at that server
// (changed by mutate when it is not nil) and opts, waits until the service
// is started and registers a cleanup that stops it. The service's logs are
// printed when the test fails.
func startApp(t *testing.T, mutate func(*config.Config), opts ...app.Option) *service {
	t.Helper()
	testDB.Reset(t)

	// Started before app.Run so its cleanup (server close) runs after the
	// service has stopped.
	tgm := newFakeTelegram(t)
	cfg := e2eConfig()
	cfg.TelegramAPIURL = tgm.URL()
	cfg.TelegramBotToken = fakeTelegramToken
	cfg.TelegramChatID = fakeTelegramChatID
	if mutate != nil {
		mutate(&cfg)
	}

	logs := &syncBuffer{}
	addrs := make(chan net.Addr, 1)
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	errc := make(chan error, 1)
	opts = append([]app.Option{
		app.WithLogWriter(logs),
		app.WithStartedHook(func(a net.Addr) { addrs <- a }),
	}, opts...)
	go func() { errc <- app.Run(ctx, cfg, testInfo, opts...) }()

	stop := sync.OnceValue(func() error {
		cancel()
		select {
		case err := <-errc:
			return err
		case <-time.After(stopTimeout):
			return fmt.Errorf("app.Run did not return within %v after cancel", stopTimeout)
		}
	})
	t.Cleanup(func() {
		if err := stop(); err != nil {
			t.Errorf("stopping the service: %v", err)
		}
		if t.Failed() {
			t.Logf("service logs:\n%s", logs.String())
		}
	})

	select {
	case a := <-addrs:
		return &service{
			api:      &apiClient{t: t, base: "http://" + a.String()},
			telegram: tgm,
			addr:     a.String(),
			logs:     logs,
			stop:     stop,
		}
	case err := <-errc:
		errc <- err // let the cleanup see the same result
		t.Fatalf("app.Run returned before start: %v", err)
	case <-time.After(startTimeout):
		t.Fatalf("service did not start within %v", startTimeout)
	}
	return nil
}

// waitFor polls cond until it returns true; the test fails when timeout
// passes first. Tests never use fixed sleeps (SPEC §13.5).
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v", timeout)
		}
		select {
		case <-tick.C:
		case <-t.Context().Done():
			t.Fatalf("test context done while waiting: %v", t.Context().Err())
		}
	}
}

// target is an HTTP server whose response status code can be switched while
// the service checks it.
type target struct {
	status atomic.Int64
	hits   atomic.Int64
	server *httptest.Server
}

// newTarget starts a target answering 200 until SetStatus changes it.
func newTarget(t *testing.T) *target {
	t.Helper()
	tg := &target{}
	tg.status.Store(http.StatusOK)
	tg.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tg.hits.Add(1)
		w.WriteHeader(int(tg.status.Load()))
	}))
	t.Cleanup(tg.server.Close)
	return tg
}

// URL is the address sites use to reach the target.
func (tg *target) URL() string { return tg.server.URL + "/" }

// SetStatus makes every following request answer with code.
func (tg *target) SetStatus(code int) { tg.status.Store(int64(code)) }

const (
	// fakeTelegramToken is the bot token the service is configured with; the
	// fake answers only on /bot<token>/sendMessage.
	fakeTelegramToken = "123456:e2e-fake-token" //nolint:gosec // G101: fake token for tests.
	// fakeTelegramChatID is the chat every message must be addressed to.
	fakeTelegramChatID = "-1001234567890"
)

// telegramMessage is one message the fake Telegram accepted.
type telegramMessage struct {
	Text string
	At   time.Time // when the fake accepted it
}

// fakeTelegram is an httptest Bot API server (SPEC §9.2). It accepts
// sendMessage requests while its status is 200 and records the messages; any
// other status answers every request with that code and records nothing.
// Requests that break the Bot API contract are recorded as protocol errors
// and fail the test at cleanup.
type fakeTelegram struct {
	status atomic.Int64
	failed atomic.Int64 // requests answered with a status other than 200

	mu       sync.Mutex
	messages []telegramMessage
	protoErr []string

	server *httptest.Server
}

// newFakeTelegram starts a fake Telegram that answers 200 until SetStatus
// changes it.
func newFakeTelegram(t *testing.T) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{}
	f.status.Store(http.StatusOK)
	f.server = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(func() {
		f.server.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, e := range f.protoErr {
			t.Errorf("fake Telegram: %s", e)
		}
	})
	return f
}

func (f *fakeTelegram) serveHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChatID             string `json:"chat_id"`
		Text               string `json:"text"`
		ParseMode          string `json:"parse_mode"`
		LinkPreviewOptions struct {
			IsDisabled bool `json:"is_disabled"`
		} `json:"link_preview_options"`
	}
	wantPath := "/bot" + fakeTelegramToken + "/sendMessage"
	switch {
	case r.Method != http.MethodPost || r.URL.Path != wantPath:
		f.protocolError(w, fmt.Sprintf("request %s %s, want POST %s", r.Method, r.URL.Path, wantPath))
		return
	case json.NewDecoder(r.Body).Decode(&req) != nil:
		f.protocolError(w, "request body is not JSON")
		return
	case req.ChatID != fakeTelegramChatID || req.ParseMode != "HTML" || !req.LinkPreviewOptions.IsDisabled || req.Text == "":
		f.protocolError(w, fmt.Sprintf("request body %+v breaks SPEC §9.2", req))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if code := int(f.status.Load()); code != http.StatusOK {
		f.failed.Add(1)
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, `{"ok":false,"error_code":%d,"description":"fake outage"}`, code)
		return
	}
	f.mu.Lock()
	f.messages = append(f.messages, telegramMessage{Text: req.Text, At: time.Now()})
	f.mu.Unlock()
	_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
}

// protocolError records msg and answers 400 so the service gives the message up.
func (f *fakeTelegram) protocolError(w http.ResponseWriter, msg string) {
	f.mu.Lock()
	f.protoErr = append(f.protoErr, msg)
	f.mu.Unlock()
	http.Error(w, msg, http.StatusBadRequest)
}

// URL is the TELEGRAM_API_URL of the fake.
func (f *fakeTelegram) URL() string { return f.server.URL }

// SetStatus makes every following sendMessage answer with code; 200 accepts.
func (f *fakeTelegram) SetStatus(code int) { f.status.Store(int64(code)) }

// Failed is the number of sendMessage requests answered with a non-200 code.
func (f *fakeTelegram) Failed() int64 { return f.failed.Load() }

// Messages returns a copy of the accepted messages, in arrival order.
func (f *fakeTelegram) Messages() []telegramMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]telegramMessage(nil), f.messages...)
}

// waitMessages waits until at least n messages were accepted and returns them.
func (f *fakeTelegram) waitMessages(t *testing.T, timeout time.Duration, n int) []telegramMessage {
	t.Helper()
	var msgs []telegramMessage
	waitFor(t, timeout, func() bool {
		msgs = f.Messages()
		return len(msgs) >= n
	})
	return msgs
}

// messageKind maps a message to its notification kind by its first line
// (SPEC §9.3), or returns the first line itself when it matches no kind.
func messageKind(text string) string {
	first, _, _ := strings.Cut(text, "\n")
	for prefix, kind := range map[string]string{
		"🔴 <b>DOWN</b> · ":     "down",
		"🟢 <b>UP</b> · ":       "up",
		"🟠 <b>FLAPPING</b> · ": "flapping_start",
		"🔵 <b>STABLE</b> · ":   "flapping_end",
	} {
		if strings.HasPrefix(first, prefix) {
			return kind
		}
	}
	return first
}

// messageKinds returns the kinds of msgs in order.
func messageKinds(msgs []telegramMessage) []string {
	kinds := make([]string, len(msgs))
	for i, m := range msgs {
		kinds[i] = messageKind(m.Text)
	}
	return kinds
}

// site is the subset of the site object (SPEC §7.4.1) the scenarios read.
type site struct {
	ID                   int64      `json:"id"`
	URL                  string     `json:"url"`
	Status               string     `json:"status"`
	ConsecutiveFailures  int        `json:"consecutive_failures"`
	ConsecutiveSuccesses int        `json:"consecutive_successes"`
	StatusChangedAt      *string    `json:"status_changed_at"`
	LastCheck            *siteCheck `json:"last_check"`
}

// siteCheck is the last_check object of a site.
type siteCheck struct {
	ID         int64  `json:"id"`
	CheckedAt  string `json:"checked_at"`
	Success    bool   `json:"success"`
	StatusCode *int   `json:"status_code"`
}

// apiClient calls the service's JSON API and fails the test on transport
// errors or unexpected status codes.
type apiClient struct {
	t    *testing.T
	base string
}

// do sends a request with an optional JSON body and returns the status code
// and the response body.
func (c *apiClient) do(method, path string, body any) (int, []byte) {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatalf("encode request body: %v", err)
		}
		rd = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(c.t.Context(), requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		c.t.Fatalf("build %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("%s %s: read body: %v", method, path, err)
	}
	return resp.StatusCode, b
}

// decodeJSON fails the test when b is not the JSON form of v.
func (c *apiClient) decodeJSON(b []byte, v any) {
	c.t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		c.t.Fatalf("decode %s: %v", strings.TrimSpace(string(b)), err)
	}
}

// CreateSite posts req to /api/v1/sites and expects 201 Created.
func (c *apiClient) CreateSite(req map[string]any) site {
	c.t.Helper()
	code, b := c.do(http.MethodPost, "/api/v1/sites", req)
	if code != http.StatusCreated {
		c.t.Fatalf("POST /api/v1/sites = %d, want 201: %s", code, b)
	}
	var s site
	c.decodeJSON(b, &s)
	return s
}

// GetSite fetches /api/v1/sites/{id} and expects 200 OK.
func (c *apiClient) GetSite(id int64) site {
	c.t.Helper()
	path := fmt.Sprintf("/api/v1/sites/%d", id)
	code, b := c.do(http.MethodGet, path, nil)
	if code != http.StatusOK {
		c.t.Fatalf("GET %s = %d, want 200: %s", path, code, b)
	}
	var s site
	c.decodeJSON(b, &s)
	return s
}

// dbPool opens a pgx pool on the e2e database for direct assertions and
// closes it when the test ends.
func dbPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), requestTimeout)
	defer cancel()
	pool, err := pgxpool.New(ctx, testDB.DSN())
	if err != nil {
		t.Fatalf("open database pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Fatalf("ping database: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}
